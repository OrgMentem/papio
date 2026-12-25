// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"papio/internal/api"
	"papio/internal/batch"
	"papio/internal/errcat"
	"papio/internal/ingest"
	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/work"
	"papio/internal/zotio"
)

func newAcquireCommand(opt *options) *cobra.Command {
	var doi, pmid, pmcid, arxivID, isbn, openalex string
	var title, requestID, zotioKey, collection, desiredVersion, accessMode, resolver, label, consumer string
	var authors, allowSources, denySources []string
	var year, queueLimit int
	var maxCost float64
	var wait, fromZotio, autoImport, includeOwned, force bool
	var fromDigest int64
	var batchPath string
	var digestKeys []string
	command := &cobra.Command{
		Use:   "acquire [identifier]",
		Short: "Submit one paper-acquisition request",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			fromDigestRequested := cmd.Flags().Changed("from-digest")
			if fromDigestRequested && cmd.Flags().Changed("batch") {
				return usagef("--from-digest cannot be combined with --batch")
			}
			if !fromDigestRequested && cmd.Flags().Changed("keys") {
				return usagef("--keys is supported only with --from-digest")
			}
			autoImportOverride := boolOverride(cmd, "auto-import", autoImport)
			if cmd.Flags().Changed("batch") {
				if batchPath == "" {
					return usagef("--batch requires a file path (JSONL, RIS, BibTeX, CSL-JSON, or NBIB) or - for standard input")
				}
				if err := validateBatchFlags(cmd, args, fromZotio, wait); err != nil {
					return err
				}
				return acquireBatch(cmd.Context(), cmd, opt, batchPath, autoImportOverride, strings.TrimSpace(collection), strings.TrimSpace(resolver), strings.TrimSpace(label), strings.TrimSpace(consumer), includeOwned)
			}
			if fromDigestRequested {
				if fromDigest <= 0 {
					return usagef("--from-digest requires a positive watch ID")
				}
				if fromZotio {
					return usagef("--from-digest cannot be combined with --from-zotio")
				}
				if len(args) != 0 {
					return usagef("--from-digest cannot be combined with a positional identifier")
				}
				for _, name := range []string{
					"doi", "pmid", "pmcid", "arxiv", "isbn", "openalex", "title", "author", "year", "request-id", "zotio-item-key",
				} {
					if cmd.Flags().Changed(name) {
						return usagef("--from-digest cannot be combined with one-work identity flags")
					}
				}
				for _, name := range []string{
					"wait", "auto-import", "collection", "desired-version", "access-mode", "resolver", "max-cost", "source", "deny-source", "limit", "include-owned", "label", "force", "consumer",
				} {
					if cmd.Flags().Changed(name) {
						return usagef("--%s is not supported with --from-digest", name)
					}
				}
				keys := trimNonempty(digestKeys)
				if cmd.Flags().Changed("keys") && len(keys) == 0 {
					return usagef("--keys requires at least one non-empty digest work key")
				}
				params := struct {
					ID   int64    `json:"id"`
					Keys []string `json:"keys,omitempty"`
				}{ID: fromDigest, Keys: keys}
				var result api.WatchDigestAcquireResult
				if err := opt.call(cmd.Context(), "watch.digest_acquire", params, &result); err != nil {
					return err
				}
				return opt.printResult(result, "Queued %d digest work(s)", result.Queued)
			}
			// --label defaults the target collection, exactly as in batch mode
			// (batch.Submit does the same when --collection is unset).
			if strings.TrimSpace(collection) == "" {
				collection = strings.TrimSpace(label)
			}
			if fromZotio {
				if len(args) != 0 || doi != "" || pmid != "" || pmcid != "" || arxivID != "" || isbn != "" || openalex != "" ||
					title != "" || requestID != "" || zotioKey != "" || len(authors) != 0 || year != 0 {
					return usagef("--from-zotio cannot be combined with one-work identity flags")
				}
				if wait {
					return usagef("--wait is not supported with --from-zotio; inspect the returned job IDs")
				}
				if autoImportOverride != nil {
					return usagef("--auto-import is not supported with --from-zotio")
				}
				if cmd.Flags().Changed("resolver") {
					return usagef("--resolver is not supported with --from-zotio")
				}
				if cmd.Flags().Changed("force") {
					return usagef("--force is not supported with --from-zotio")
				}
				if cmd.Flags().Changed("consumer") {
					return usagef("--consumer is not supported with --from-zotio")
				}
				options := zotio.QueueOptions{
					Collection:         strings.TrimSpace(collection),
					Limit:              queueLimit,
					DesiredVersion:     desiredVersion,
					AccessModeOverride: accessMode,
					SourcesAllow:       trimNonempty(allowSources),
					SourcesDeny:        trimNonempty(denySources),
				}
				if cmd.Flags().Changed("max-cost") {
					options.MaxCostUSD = &maxCost
				}
				var queued zotio.QueueResult
				if err := opt.call(cmd.Context(), "zotio.queue", options, &queued); err != nil {
					return err
				}
				return opt.printResult(queued, "Queued %d Zotio item(s); skipped %d", len(queued.Queued), len(queued.Skipped))
			}
			identifiers, err := normalizeIdentifiers(args, doi, pmid, pmcid, arxivID, isbn, openalex)
			if err != nil {
				return &usageError{err: err}
			}
			if requestID == "" {
				requestID = job.NewID("request")
			}
			request := protocol.WorkRequest{
				SchemaVersion:      protocol.WorkRequestSchemaVersion,
				RequestID:          requestID,
				Identifiers:        identifiers,
				Title:              strings.TrimSpace(title),
				Authors:            trimNonempty(authors),
				Year:               year,
				ZotioItemKey:       strings.TrimSpace(zotioKey),
				Collection:         strings.TrimSpace(collection),
				DesiredVersion:     desiredVersion,
				AccessModeOverride: accessMode,
				Resolver:           strings.TrimSpace(resolver),
				SourcesAllow:       trimNonempty(allowSources),
				SourcesDeny:        trimNonempty(denySources),
			}
			if cmd.Flags().Changed("max-cost") {
				request.MaxCostUSD = &maxCost
			}
			var submitted api.SubmitV2Result
			if err := submitAcquire(cmd.Context(), opt, request, autoImportOverride, force, strings.TrimSpace(consumer), &submitted); err != nil {
				return err
			}
			if !wait {
				if submitted.Existing {
					return opt.printResult(submitted, "Matched existing in-flight job %s, which keeps the settings it was queued with; use --force to queue a fresh attempt", submitted.JobID)
				}
				return opt.printResult(submitted, "Queued %s", submitted.JobID)
			}
			detail, err := waitForJob(cmd.Context(), opt, submitted.JobID)
			if err != nil {
				return err
			}
			prose := fmt.Sprintf("%s: %s", detail.Job.ID, detail.Job.State)
			if submitted.Existing {
				// Name the consequence, not just the match: a user who passed
				// --auto-import or --collection on this call needs to know the
				// in-flight job keeps its own settings, or they will assume the
				// options took effect and be surprised at import time.
				prose = fmt.Sprintf("Matched existing in-flight job %s, which keeps the settings it was queued with; use --force to queue a fresh attempt\n%s", submitted.JobID, prose)
			}
			if !opt.jsonOutput {
				cfg, _ := opt.loadConfig()
				reason := transitionReason(detail.Events, detail.Job.State)
				if g := errcat.WaitGuidanceWithOpenAction(detail.Job.State, reason, detail.Job.Policy.Resolver, detail.Job.Policy.AccessMode, bareActions(detail.Actions), cfg); g != "" {
					prose += "\n" + g
				}
				if steps := renderNextSteps(errcat.NextSteps(&detail.Job.Row, detail.Events, cfg)); steps != "" {
					prose += "\n" + strings.TrimSuffix(steps, "\n")
				}
			}
			return opt.printResult(acquireWaitResult{JobDetailV2: detail, Existing: submitted.Existing}, "%s", prose)
		},
	}
	flags := command.Flags()
	flags.StringVar(&doi, "doi", "", "DOI")
	flags.StringVar(&pmid, "pmid", "", "PubMed ID")
	flags.StringVar(&pmcid, "pmcid", "", "PubMed Central ID, e.g. PMC1234567")
	flags.StringVar(&arxivID, "arxiv", "", "arXiv ID")
	flags.StringVar(&isbn, "isbn", "", "ISBN")
	flags.StringVar(&openalex, "openalex", "", "OpenAlex work ID")
	flags.StringVar(&title, "title", "", "work title")
	flags.StringSliceVar(&authors, "author", nil, "author (repeatable)")
	flags.IntVar(&year, "year", 0, "publication year")
	flags.StringVar(&requestID, "request-id", "", "convergence key: resubmitting it returns the same still-live job; once that job finishes, the same key queues a fresh attempt")
	flags.StringVar(&zotioKey, "zotio-item-key", "", "existing Zotero item key")
	flags.StringVar(&collection, "collection", "", "target Zotero collection name (key when used with --from-zotio)")
	flags.StringVar(&desiredVersion, "desired-version", "any", "published, accepted, preprint, or any")
	flags.StringVar(&accessMode, "access-mode", "", "per-request access-mode override")
	flags.StringVar(&resolver, "resolver", "", "named institutional OpenURL resolver profile")
	flags.Float64Var(&maxCost, "max-cost", 0, "maximum paid-source cost in USD")
	flags.StringSliceVar(&allowSources, "source", nil, "allow only this source (repeatable)")
	flags.StringSliceVar(&denySources, "deny-source", nil, "deny this source (repeatable)")
	flags.BoolVar(&wait, "wait", false, "wait for a terminal or human-action state")
	flags.BoolVar(&fromZotio, "from-zotio", false, "queue zotio items missing an attached PDF")
	flags.IntVar(&queueLimit, "limit", 25, "maximum zotio items to queue")
	flags.Int64Var(&fromDigest, "from-digest", 0, "queue pending entries from an alert watch; queued works are set to import into Zotero automatically when ready")
	flags.StringArrayVar(&digestKeys, "keys", nil, "digest work key to queue (repeatable)")
	flags.StringVar(&batchPath, "batch", "", "submit works from a JSONL, RIS, BibTeX, CSL-JSON, MEDLINE/NBIB, or one-identifier-per-line file (or - for standard input)")
	flags.BoolVar(&includeOwned, "include-owned", false, "with --batch, submit works already carrying a PDF in zotio")
	flags.StringVar(&label, "label", "", "query context; also the default target collection when --collection is unset")
	flags.BoolVar(&autoImport, "auto-import", false, "plan and apply zotio import automatically when ready")
	flags.BoolVar(&force, "force", false, "create a fresh job even when this work is already in flight")
	flags.StringVar(&consumer, "consumer", "", "name the submitting consumer, for per-consumer accounting on a shared daemon")
	return command
}

// normalizeIdentifiers accepts a positional identifier or any combination of
// identifier flags. A work legitimately carries several identifiers at once
// (protocol.Identifiers, the identifiers table, and the batch parsers all
// model that), so several flags compose into one request; only mixing them
// with the positional form is ambiguous.
func normalizeIdentifiers(args []string, doi, pmid, pmcid, arxivID, isbn, openalex string) (*protocol.Identifiers, error) {
	explicit := false
	for _, value := range []string{doi, pmid, pmcid, arxivID, isbn, openalex} {
		if strings.TrimSpace(value) != "" {
			explicit = true
			break
		}
	}
	if len(args) != 0 && explicit {
		return nil, usagef("use either the positional identifier or identifier flags, not both")
	}
	ids := &protocol.Identifiers{}
	var err error
	if len(args) != 0 {
		raw := strings.TrimSpace(args[0])
		lower := strings.ToLower(raw)
		switch {
		case strings.HasPrefix(lower, "10."), strings.Contains(lower, "doi.org/"), strings.HasPrefix(lower, "doi:"):
			ids.DOI, err = work.NormalizeDOI(raw)
		case strings.HasPrefix(lower, "arxiv:"), strings.Contains(lower, "arxiv.org/"):
			ids.ArXiv, err = work.NormalizeArXiv(raw)
		case strings.HasPrefix(lower, "openalex:"), strings.Contains(lower, "openalex.org/"):
			ids.OpenAlex, err = work.NormalizeOpenAlex(raw)
		case strings.HasPrefix(lower, "pmid:"):
			ids.PMID, err = work.NormalizePMID(raw)
		case strings.HasPrefix(lower, "pmcid:"):
			ids.PMCID, err = work.NormalizePMCID(raw)
		case strings.HasPrefix(lower, "isbn:"):
			ids.ISBN, err = work.NormalizeISBN(strings.TrimSpace(raw[len("isbn:"):]))
		default:
			err = inferBareIdentifier(raw, ids)
		}
	} else {
		for _, item := range []struct {
			raw  string
			dst  *string
			norm func(string) (string, error)
		}{
			{doi, &ids.DOI, work.NormalizeDOI},
			{pmid, &ids.PMID, work.NormalizePMID},
			{pmcid, &ids.PMCID, work.NormalizePMCID},
			{arxivID, &ids.ArXiv, work.NormalizeArXiv},
			{isbn, &ids.ISBN, work.NormalizeISBN},
			{openalex, &ids.OpenAlex, work.NormalizeOpenAlex},
		} {
			if strings.TrimSpace(item.raw) == "" {
				continue
			}
			if *item.dst, err = item.norm(item.raw); err != nil {
				return nil, err
			}
		}
	}
	if err != nil {
		return nil, err
	}
	if ids.DOI == "" && ids.PMID == "" && ids.PMCID == "" && ids.ArXiv == "" && ids.ISBN == "" && ids.OpenAlex == "" {
		return nil, nil // a complete title/author/year tuple may identify the work
	}
	return ids, nil
}

// inferBareIdentifier classifies a positional argument that carries no scheme
// prefix, setting exactly one field on ids. It infers only from shapes that
// cannot name a different scheme, because a wrong guess here silently acquires
// the wrong work; anything ambiguous is refused in favour of an explicit flag.
//
// This is the only bare-string identifier classifier in the tree. Every other
// entry point — the identifier flags below, `papio batch`/MCP via
// batch.ParseWork, and the daemon's protocol.Identifiers ingress — receives
// named fields and normalizes each with the matching work.Normalize* function.
func inferBareIdentifier(raw string, ids *protocol.Identifiers) error {
	var err error
	switch {
	// A bare digit string is a PMID only below the ISBN-10 width. Ten digits is
	// a valid ISBN-10 (work.isbnDigitsRE accepts `[0-9]{9}[0-9Xx]`) *and* a
	// valid PMID (work.pmidRE accepts up to ten digits), so it names two
	// schemes at once and must stay an error telling the user to disambiguate.
	// Do not widen this to work.NormalizePMID's own regex: `--pmid` may take
	// ten digits because the flag already states the scheme, but this path
	// cannot. PMIDs are eight digits today, so nine leaves ample headroom.
	case allDigits(raw) && len(raw) <= 9:
		ids.PMID, err = work.NormalizePMID(raw)
	// `W` plus digits. Checked by normalizing rather than by prefix so that an
	// ordinary word beginning with W falls through to the actionable
	// "cannot infer" error instead of an OpenAlex-specific one.
	case isOpenAlexID(raw):
		ids.OpenAlex, err = work.NormalizeOpenAlex(raw)
	// `NNNN.NNNNN[vN]` or `archive[.SUB]/NNNNNNN[vN]`. Unambiguous against every
	// other scheme: a DOI starts `10.` and contains `/`, a PMID has no dot or
	// slash, and an ISBN has neither.
	case isArXivID(raw):
		ids.ArXiv, err = work.NormalizeArXiv(raw)
	// `PMC` plus digits, or a PMC or Europe PMC article URL. NormalizePMCID
	// refuses a bare number, so this cannot claim a PMID or an ISBN.
	case isPMCID(raw):
		ids.PMCID, err = work.NormalizePMCID(raw)
	default:
		return fmt.Errorf("cannot infer identifier type %q; use --doi, --arxiv, --pmid, --pmcid, --isbn, or --openalex", raw)
	}
	return err
}

func isOpenAlexID(raw string) bool {
	_, err := work.NormalizeOpenAlex(raw)
	return err == nil
}

func isPMCID(raw string) bool {
	_, err := work.NormalizePMCID(raw)
	return err == nil
}

func isArXivID(raw string) bool {
	_, err := work.NormalizeArXiv(raw)
	return err == nil
}

func allDigits(value string) bool {
	if value == "" {
		return false
	}
	_, err := strconv.ParseUint(value, 10, 64)
	return err == nil
}

func trimNonempty(values []string) []string {
	out := values[:0]
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			out = append(out, value)
		}
	}
	return out
}

type acquireSubmitParams struct {
	Request    protocol.WorkRequest `json:"request"`
	AutoImport *bool                `json:"auto_import,omitempty"`
}

// acquireSubmitV2Params mirrors the params ADR-0010 froze. Do not add a key: a
// consumer-bearing submission uses acquireSubmitV3Params instead.
type acquireSubmitV2Params struct {
	Request    protocol.WorkRequest `json:"request"`
	AutoImport *bool                `json:"auto_import,omitempty"`
	Force      bool                 `json:"force,omitempty"`
}

type acquireSubmitV3Params struct {
	Request    protocol.WorkRequest `json:"request"`
	AutoImport *bool                `json:"auto_import,omitempty"`
	Force      bool                 `json:"force,omitempty"`
	Consumer   string               `json:"consumer,omitempty"`
}

type acquireWaitResult struct {
	*api.JobDetailV2
	Existing bool `json:"existing,omitempty"`
}

type batchSubmission struct {
	JobID string `json:"job_id"`
	State string `json:"state"`
}

type batchSubmitResult struct {
	Jobs             []batchSubmission `json:"jobs"`
	BatchID          string            `json:"batch_id"`
	Submitted        int               `json:"submitted"`
	Skipped          int               `json:"skipped"`
	StalenessWarning string            `json:"staleness_warning,omitempty"`
	Failed           int               `json:"failed"`
}

func boolOverride(cmd *cobra.Command, name string, value bool) *bool {
	if !cmd.Flags().Changed(name) {
		return nil
	}
	return &value
}

func validateBatchFlags(cmd *cobra.Command, args []string, fromZotio, wait bool) error {
	if len(args) != 0 {
		return usagef("--batch cannot be combined with a positional identifier")
	}
	if fromZotio {
		return usagef("--batch cannot be combined with --from-zotio")
	}
	if wait {
		return usagef("--wait is not supported with --batch")
	}
	// --request-id names ONE work's convergence key, and a batch has one key per
	// work, derived from the batch identity and that work's identity
	// (batch.RequestID). So it is refused with the mechanism that replaces it,
	// not with the old advice to "put it in JSONL": the JSONL work decoder is
	// strict and has no request_id field, so following that suggestion produced
	// `unknown field "request_id"` and left the caller with no working option at
	// all.
	//
	// "convergence key", not "idempotency key" — ADR-0010 is explicit that a
	// request id converges on a LIVE job and that a terminal job plus the same id
	// creates a new one. And the reproduction is same-day only: batch.ID mixes in
	// the local calendar date, so the identical work set submitted tomorrow gets
	// different keys. Both qualifications are in the message, because a message
	// that overstates its mechanism is the defect this refusal exists to fix.
	if cmd.Flags().Changed("request-id") {
		return usagef("--request-id names a single work's convergence key and cannot key a batch; " +
			"batch works get deterministic per-work request ids derived from the batch and the work, " +
			"so resubmitting the same works on the same day reproduces them — see `papio batch report <batch-id>`")
	}
	for _, name := range []string{
		"doi", "pmid", "pmcid", "arxiv", "isbn", "openalex", "title", "author", "year", "desired-version",
	} {
		if cmd.Flags().Changed(name) {
			return usagef("--batch cannot be combined with --%s; set %q on each work in the JSONL instead", name, batchWorkField(name))
		}
	}
	if cmd.Flags().Changed("limit") {
		return usagef("--limit caps --from-zotio queueing and has no meaning with --batch")
	}
	// These are per-request policy, and a batch work carries only identity and
	// metadata: the strict JSONL decoder (batch.ParseWork) rejects any other
	// key. Telling the caller to "put per-work values in JSONL" sent them to an
	// `unknown field` error, and the likeliest way out of that was to drop the
	// cost cap or source restriction they meant to keep.
	for _, name := range []string{
		"zotio-item-key", "access-mode", "max-cost", "source", "deny-source", "force",
	} {
		if cmd.Flags().Changed(name) {
			return usagef("--batch cannot be combined with --%s, and batch JSONL has no field for it; "+
				"submit each work that needs it on its own with `papio acquire <identifier> --%s`", name, name)
		}
	}
	return nil
}

// batchWorkField names the JSONL work field that carries a one-work identity
// or metadata flag, as batch.ParseWork decodes it.
func batchWorkField(flag string) string {
	switch flag {
	case "author":
		return "authors"
	case "desired-version":
		return "desired_version"
	default:
		return flag
	}
}

func parseBatch(r io.Reader) ([]protocol.WorkRequest, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 4<<10), 1<<20)
	var requests []protocol.WorkRequest
	for line := 1; scanner.Scan(); line++ {
		data := []byte(strings.TrimSpace(scanner.Text()))
		if len(data) == 0 {
			continue
		}
		values := []json.RawMessage{data}
		if data[0] == '[' {
			if err := json.Unmarshal(data, &values); err != nil {
				return nil, fmt.Errorf("batch line %d: decoding JSON array: %w", line, err)
			}
		}
		for _, value := range values {
			request, err := parseBatchWork(value)
			if err != nil {
				return nil, fmt.Errorf("batch line %d: %w", line, err)
			}
			requests = append(requests, request)
			if len(requests) > 50 {
				return nil, fmt.Errorf("batch exceeds maximum of 50 works")
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("reading batch: %w", err)
	}
	if len(requests) == 0 {
		return nil, fmt.Errorf("batch contains no works")
	}
	return requests, nil
}

func parseBatchInput(path string, reader io.Reader) ([]protocol.WorkRequest, error) {
	data, err := io.ReadAll(io.LimitReader(reader, 8<<20+1))
	if err != nil {
		return nil, fmt.Errorf("reading batch: %w", err)
	}
	if len(data) > 8<<20 {
		return nil, fmt.Errorf("batch input exceeds 8 MiB")
	}
	format := ingest.Detect(path, data)
	if format == ingest.FormatJSONL {
		if isIdentifierList(data) {
			return parseIdentifierList(data)
		}
		return parseBatch(bytes.NewReader(bytes.TrimPrefix(data, []byte("\ufeff"))))
	}
	requests, err := ingest.Parse(format, data)
	if err != nil {
		return nil, err
	}
	if len(requests) > 50 {
		return nil, fmt.Errorf("batch exceeds maximum of 50 works")
	}
	if len(requests) == 0 {
		return nil, fmt.Errorf("batch contains no works")
	}
	return requests, nil
}

// parseIdentifierList turns a one-identifier-per-line file into work requests
// through the same batch.ParseWork canonicalization as every other format.
func parseIdentifierList(data []byte) ([]protocol.WorkRequest, error) {
	listed, err := parseIdentifierLines(data)
	if err != nil {
		return nil, err
	}
	if len(listed) == 0 {
		return nil, fmt.Errorf("batch contains no works")
	}
	if len(listed) > 50 {
		return nil, fmt.Errorf("batch exceeds maximum of 50 works")
	}
	requests := make([]protocol.WorkRequest, 0, len(listed))
	for _, item := range listed {
		encoded, err := json.Marshal(item.ids)
		if err != nil {
			return nil, err
		}
		request, err := parseBatchWork(encoded)
		if err != nil {
			return nil, fmt.Errorf("identifier list line %d: %w", item.line, err)
		}
		requests = append(requests, request)
	}
	return requests, nil
}

func parseBatchWork(data json.RawMessage) (protocol.WorkRequest, error) {
	return batch.ParseWork(data)
}

// submitAcquire prefers the narrowest method that can carry the request.
//
// A submission naming no consumer goes to the ratified acquire.submit_v2
// unchanged, so the ordinary path gains no new failure mode. A consumer-bearing
// submission needs acquire.submit_v3, and an older daemon answers unknown_method
// — reported as skew rather than retried without the attribution, because
// recording the batch as nobody's work is worse than failing.
//
// Keying the fallback on the METHOD name rather than on a rejected param also
// removes an ambiguity: a daemon rejecting unknown params and a daemon rejecting
// a genuinely invalid work request both answer invalid_argument, so param
// sniffing could report a real validation error as a version problem.
func submitAcquire(ctx context.Context, opt *options, request protocol.WorkRequest, autoImport *bool, force bool, consumer string, result *api.SubmitV2Result) error {
	if consumer != "" {
		params := acquireSubmitV3Params{Request: request, AutoImport: autoImport, Force: force, Consumer: consumer}
		if err := opt.call(ctx, "acquire.submit_v3", params, result); err != nil {
			if isUnknownMethod(err) {
				return daemonUpgradeRequired("acquire.submit_v3 (--consumer attribution)")
			}
			return err
		}
		return nil
	}
	v2Params := acquireSubmitV2Params{Request: request, AutoImport: autoImport, Force: force}
	err := opt.call(ctx, "acquire.submit_v2", v2Params, result)
	if err == nil {
		return nil
	}
	if !isUnknownMethod(err) {
		return err
	}
	if force {
		request.RequestID = job.NewID("request")
	}
	var legacy api.SubmitResult
	var params any = request
	if autoImport != nil {
		params = acquireSubmitParams{Request: request, AutoImport: autoImport}
	}
	if err := opt.call(ctx, "acquire.submit", params, &legacy); err != nil {
		return err
	}
	*result = api.SubmitV2Result{JobID: legacy.JobID}
	return nil
}

type socketBatchCaller struct {
	opt    *options
	socket string
}

func (c socketBatchCaller) Call(ctx context.Context, method string, params, result any) error {
	return c.opt.socketCall(ctx, c.socket, method, params, result)
}

func acquireBatch(ctx context.Context, cmd *cobra.Command, opt *options, path string, autoImport *bool, collection, resolver, label, consumer string, includeOwned bool) error {
	reader := cmd.InOrStdin()
	var file *os.File
	if path != "-" {
		var err error
		file, err = os.Open(path)
		if err != nil {
			return fmt.Errorf("opening batch %q: %w", path, err)
		}
		defer file.Close()
		reader = file
	}
	requests, err := parseBatchInput(path, reader)
	if err != nil {
		return err
	}
	cfg, err := opt.loadConfig()
	if err != nil {
		return err
	}
	socket := filepath.Join(cfg.DataDir, "papio.sock")
	starter := opt.autostarter(socket)
	starter.Args = []string{"--config", cfg.Path, "daemon", "--socket", socket}
	if err := starter.Ensure(ctx); err != nil {
		return err
	}
	// The CLI decides which ownership authority applies, because only it has the
	// config: generic holdings sources answer exactly when zotio does not.
	useHoldings := strings.TrimSpace(cfg.Zotio.Executable) == "" && len(cfg.Library.Sources) > 0
	libraryFingerprint := ""
	if useHoldings {
		libraryFingerprint = cfg.LibraryFingerprint()
	}
	output, submitErr := batch.Submit(ctx, socketBatchCaller{opt: opt, socket: socket}, cfg.DataDir, requests, batch.SubmitOptions{
		AutoImport: autoImport, Collection: collection, Resolver: resolver, Label: label, IncludeOwned: includeOwned,
		Holdings: useHoldings, LibraryFingerprint: libraryFingerprint, Consumer: consumer,
	})
	if output == nil {
		return submitErr
	}
	if output.StalenessWarning != "" {
		if _, err := fmt.Fprintf(opt.errOut, "warning: %s\n", output.StalenessWarning); err != nil {
			return err
		}
	}
	result := batchSubmitResult{
		Jobs:             make([]batchSubmission, 0, len(output.Submitted)),
		BatchID:          output.BatchID,
		Submitted:        len(output.Submitted),
		Skipped:          len(output.SkippedOwned),
		StalenessWarning: output.StalenessWarning,
		Failed:           output.Failed,
	}
	for _, submitted := range output.Submitted {
		result.Jobs = append(result.Jobs, batchSubmission{JobID: submitted.JobID, State: submitted.State})
	}
	if opt.jsonOutput {
		if err := opt.printJSON(result); err != nil {
			return err
		}
	} else {
		for _, submitted := range result.Jobs {
			if _, err := fmt.Fprintf(opt.out, "%s %s\n", submitted.JobID, submitted.State); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintf(opt.out, "Submitted %d job(s); skipped %d already in library; %d failed\n", result.Submitted, result.Skipped, result.Failed); err != nil {
			return err
		}
		if _, err := fmt.Fprintf(opt.out, "Batch %s\n", result.BatchID); err != nil {
			return err
		}
	}
	return submitErr
}

// waitForJob polls until the job reaches a terminal or human-blocked state.
//
// It reads through jobDetail so a wait renders the same shape a bare
// `papio jobs get` does — including the submitting consumer — rather than the
// two differing shapes one command would otherwise emit depending on --wait.
func waitForJob(ctx context.Context, opt *options, id string) (*api.JobDetailV2, error) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		detail, err := jobDetail(ctx, opt, id)
		if err != nil {
			return nil, err
		}
		if detail.Job == nil {
			return nil, fmt.Errorf("daemon returned no job for %s", id)
		}
		if job.Terminal(detail.Job.State) || detail.Job.State == job.StateAwaitingHuman || detail.Job.State == job.StateNeedsReview {
			return detail, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

// jobDetail prefers jobs.get_v2, which adds the submitting consumer and each
// action's staleness, and falls back to jobs.get against an older daemon. The
// fallback's rows simply carry no attribution, which is the truth: a daemon that
// predates the column recorded none.
func jobDetail(ctx context.Context, opt *options, id string) (*api.JobDetailV2, error) {
	params := map[string]string{"job_id": id}
	var detail api.JobDetailV2
	err := opt.call(ctx, "jobs.get_v2", params, &detail)
	if err == nil {
		return &detail, nil
	}
	if !isUnknownMethod(err) {
		return nil, err
	}
	var legacy api.JobDetail
	if err := opt.call(ctx, "jobs.get", params, &legacy); err != nil {
		return nil, err
	}
	out := api.JobDetailV2{Events: legacy.Events, Actions: make([]api.ActionRow, 0, len(legacy.Actions))}
	if legacy.Job != nil {
		out.Job = &api.JobRow{Row: *legacy.Job}
	}
	for _, action := range legacy.Actions {
		out.Actions = append(out.Actions, api.ActionRow{HumanAction: action})
	}
	return &out, nil
}

// bareActions drops the attribution wrapper for callers typed on the ratified
// row, so guidance and handoff selection keep one action type.
func bareActions(rows []api.ActionRow) []job.HumanAction {
	if len(rows) == 0 {
		return nil
	}
	out := make([]job.HumanAction, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.HumanAction)
	}
	return out
}
