// Copyright 2026 OrgMentem. Licensed under MIT.

package batch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"papio/internal/ipc"
	"papio/internal/job"
	"papio/internal/ownership"
	"papio/internal/protocol"
	"papio/internal/work"
	"papio/internal/zotio"
)

// Caller is the narrow daemon RPC contract used by every batch submitter.
type Caller interface {
	Call(context.Context, string, any, any) error
}

// SubmitOptions selects the standard batch acquisition policy.
type SubmitOptions struct {
	// IdentityScope binds a durable campaign to its own retry identity.
	// Empty retains the ordinary same-day batch identity.
	IdentityScope string
	AutoImport    *bool
	Collection    string
	// Tags are Zotero tags for every work, joined with the work's own tags.
	Tags         []string
	Label        string
	Resolver     string
	IncludeOwned bool
	// Holdings routes ownership through the generic holdings providers
	// (library.lookup_works) instead of zotio. The caller decides, because only it
	// knows whether zotio is configured; mixing the two is out of scope
	// (ADR-0008).
	Holdings bool
	// LibraryFingerprint binds generic holdings lookups to the config that
	// selected them, preventing a shared daemon from answering against another
	// client's sources.
	LibraryFingerprint string
	// Consumer names the submitting consumer on every work in the batch. One
	// name for the whole batch, because a batch is one caller's submission.
	Consumer string
	Now      time.Time
}

// Submission records a created or recovered acquisition job.
type Submission struct {
	RequestID string `json:"request_id"`
	JobID     string `json:"job_id"`
	State     string `json:"state"`
	Existing  bool   `json:"existing"`
}

// SubmitOutput describes one persisted batch submission.
type SubmitOutput struct {
	BatchID          string                 `json:"batch_id"`
	Submitted        []Submission           `json:"submitted"`
	SkippedOwned     []protocol.WorkRequest `json:"skipped_owned"`
	ExistingItem     []protocol.WorkRequest `json:"existing_item"`
	StalenessWarning string                 `json:"staleness_warning,omitempty"`
	Failed           int                    `json:"failed"`
	LineErrors       []LineError            `json:"line_errors,omitempty"`
}

type workInput struct {
	protocol.Identifiers
	Title          string   `json:"title,omitempty"`
	Authors        []string `json:"authors,omitempty"`
	Year           int      `json:"year,omitempty"`
	DesiredVersion string   `json:"desired_version,omitempty"`
	Container      string   `json:"container,omitempty"`
	Tags           []string `json:"tags,omitempty"`
}

// discoveredWorkEnvelope lists every field of discovery.DiscoveredWork, so a
// search row decodes while a misspelled field is still refused.
type discoveredWorkEnvelope struct {
	Work         json.RawMessage `json:"work"`
	OpenAlexID   json.RawMessage `json:"openalex_id"`
	IsOA         json.RawMessage `json:"is_oa"`
	OAURL        json.RawMessage `json:"oa_url"`
	CitedBy      json.RawMessage `json:"cited_by"`
	Abstract     json.RawMessage `json:"abstract"`
	Owned        json.RawMessage `json:"owned"`
	OwnedItemKey json.RawMessage `json:"owned_item_key"`
	Source       json.RawMessage `json:"source"`
	ISSN         json.RawMessage `json:"issn"`
	AuthorIDs    json.RawMessage `json:"author_ids"`
	Venue        json.RawMessage `json:"venue"`
	MatchScore   json.RawMessage `json:"match_score"`
	MatchKind    json.RawMessage `json:"match_kind"`
}

// ParseWork decodes a work-request/1, flat work or discovered-work envelope.
// Batch submitters use Input.AddWork to retain the source of the request ID.
func ParseWork(data json.RawMessage) (protocol.WorkRequest, error) {
	request, _, err := parseWork(data)
	return request, err
}

func parseWork(data json.RawMessage) (protocol.WorkRequest, bool, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(data, &envelope); err != nil {
		return protocol.WorkRequest{}, false, fmt.Errorf("decoding JSON object: %w", err)
	}
	if envelope == nil {
		return protocol.WorkRequest{}, false, fmt.Errorf("work must be a JSON object")
	}
	if _, ok := envelope["schema_version"]; ok {
		request, err := protocol.DecodeWorkRequest(data)
		if err != nil {
			return protocol.WorkRequest{}, false, err
		}
		// Match the daemon's canonical spelling for deduplication and recovery.
		if request.Identifiers != nil {
			request.Identifiers, err = identifiers(*request.Identifiers)
			if err != nil {
				return protocol.WorkRequest{}, false, err
			}
		}
		return *request, true, nil
	}
	_, discovered := envelope["work"]
	request, err := parseFlatWork(data, discovered)
	return request, false, err
}

func parseFlatWork(data json.RawMessage, enveloped bool) (protocol.WorkRequest, error) {
	if enveloped {
		var discovered discoveredWorkEnvelope
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&discovered); err != nil {
			return protocol.WorkRequest{}, fmt.Errorf("decoding discovered work: %w", err)
		}
		data = discovered.Work
	}
	var input workInput
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&input); err != nil {
		return protocol.WorkRequest{}, fmt.Errorf("decoding work: %w", err)
	}
	identifiers, err := identifiers(input.Identifiers)
	if err != nil {
		return protocol.WorkRequest{}, err
	}
	authors := protocol.JobAuthors(trimNonempty(append([]string(nil), input.Authors...)))
	desired := strings.TrimSpace(input.DesiredVersion)
	if desired == "" {
		desired = "any"
	}
	request := protocol.WorkRequest{
		SchemaVersion: protocol.WorkRequestSchemaVersion,
		RequestID:     batchRequestID(identifiers, input.Title, authors, input.Year),
		Identifiers:   identifiers, Title: strings.TrimSpace(input.Title), Authors: authors, Year: input.Year, DesiredVersion: desired,
		Tags: input.Tags,
	}
	if err := request.Validate(); err != nil {
		return protocol.WorkRequest{}, err
	}
	return request, nil
}

// CheckRequestIDs refuses a request set in which one request_id names two
// different works: the id is the caller's idempotency identity, so reusing it
// for another work is a conflict, not a duplicate.
func CheckRequestIDs(requests []protocol.WorkRequest) error {
	seen := make(map[string]string, len(requests))
	for _, request := range requests {
		identity := workIdentity(request)
		if prev, ok := seen[request.RequestID]; ok && prev != identity {
			return fmt.Errorf("request_id %q names two different works (%s and %s)", request.RequestID, prev, identity)
		}
		seen[request.RequestID] = identity
	}
	return nil
}

func identifiers(input protocol.Identifiers) (*protocol.Identifiers, error) {
	ids := &protocol.Identifiers{}
	var err error
	for _, field := range []struct {
		name  string
		raw   string
		value *string
		parse func(string) (string, error)
	}{
		{"doi", input.DOI, &ids.DOI, work.NormalizeDOI},
		{"pmid", input.PMID, &ids.PMID, work.NormalizePMID},
		{"pmcid", input.PMCID, &ids.PMCID, work.NormalizePMCID},
		{"arxiv", input.ArXiv, &ids.ArXiv, work.NormalizeArXiv},
		{"isbn", input.ISBN, &ids.ISBN, work.NormalizeISBN},
		{"openalex", input.OpenAlex, &ids.OpenAlex, work.NormalizeOpenAlex},
	} {
		if strings.TrimSpace(field.raw) == "" {
			continue
		}
		*field.value, err = field.parse(field.raw)
		if err != nil {
			return nil, fmt.Errorf("normalizing %s: %w", field.name, err)
		}
	}
	if ids.DOI == "" && ids.PMID == "" && ids.PMCID == "" && ids.ArXiv == "" && ids.ISBN == "" && ids.OpenAlex == "" {
		return nil, nil
	}
	return ids, nil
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

const batchIdentityHashBytes = 16

func batchRequestID(ids *protocol.Identifiers, title string, authors []string, year int) string {
	key := ""
	if ids != nil {
		switch {
		case ids.DOI != "":
			key = "doi:" + ids.DOI
		case ids.ArXiv != "":
			key = "arxiv:" + ids.ArXiv
		case ids.PMID != "":
			key = "pmid:" + ids.PMID
		case ids.ISBN != "":
			key = "isbn:" + ids.ISBN
		case ids.OpenAlex != "":
			key = "openalex:" + ids.OpenAlex
		// Last, so a work that already had a key keeps the same request id.
		case ids.PMCID != "":
			key = "pmcid:" + ids.PMCID
		}
	}
	if key == "" {
		key = fmt.Sprintf("title:%s\nauthors:%s\nyear:%d", strings.TrimSpace(title), strings.Join(authors, "\x00"), year)
	}
	sum := sha256.Sum256([]byte(key))
	return fmt.Sprintf("batch-%x", sum[:batchIdentityHashBytes])
}

// ApplyOwnership assigns the batch collection, skips complete owned works by
// default, and routes missing attachments through their existing Zotero parent.
func ApplyOwnership(requests []protocol.WorkRequest, ownership zotio.LookupWorksResult, collection string, includeOwned bool) ([]protocol.WorkRequest, int, error) {
	if len(ownership.Works) != len(requests) {
		return nil, 0, fmt.Errorf("Zotio ownership lookup returned %d results for %d works", len(ownership.Works), len(requests))
	}
	collection = strings.TrimSpace(collection)
	pending := make([]protocol.WorkRequest, 0, len(requests))
	skipped := 0
	for i, request := range requests {
		if collection != "" {
			request.Collection = collection
		}
		classification := ownership.Works[i]
		switch classification.Status {
		case zotio.OwnershipNotOwned:
			pending = append(pending, request)
		case zotio.OwnershipOwnedWithPDF:
			if includeOwned {
				pending = append(pending, request)
			} else {
				skipped++
			}
		case zotio.OwnershipOwnedMissingPDF:
			if strings.TrimSpace(classification.ItemKey) == "" {
				return nil, 0, fmt.Errorf("Zotio ownership result %d is missing its parent item key", i+1)
			}
			request.ZotioItemKey = classification.ItemKey
			pending = append(pending, request)
		default:
			return nil, 0, fmt.Errorf("Zotio ownership result %d has unknown status %q", i+1, classification.Status)
		}
	}
	return pending, skipped, nil
}

// submitParams is acquire.submit_v2's frozen wrapper (ADR-0010 Decision 1) and
// must not gain a key; consumerSubmitParams carries attribution to
// acquire.submit_v3 instead.
type submitParams struct {
	Request    protocol.WorkRequest `json:"request"`
	AutoImport *bool                `json:"auto_import,omitempty"`
}

type consumerSubmitParams struct {
	Request    protocol.WorkRequest `json:"request"`
	AutoImport *bool                `json:"auto_import,omitempty"`
	Consumer   string               `json:"consumer,omitempty"`
}

// unknownMethod reports the one error that justifies trying an older method: the
// daemon does not serve this name. Every other failure is the daemon's answer and
// must reach the caller unchanged.
func unknownMethod(err error) bool {
	var remote *ipc.RemoteError
	return errors.As(err, &remote) && remote.Code == "unknown_method"
}

// submitResult decodes the daemon's receipt, including live-job convergence.
type submitResult struct {
	JobID    string `json:"job_id"`
	Existing bool   `json:"existing"`
}

// submitOne sends one work of a batch through acquire.submit_batch_v1, so the
// daemon queues it behind requests somebody made for one paper. A daemon that
// predates the method gets the single-work methods in submitSingle, which only
// costs the batch its queue class.
func submitOne(ctx context.Context, caller Caller, request protocol.WorkRequest, autoImport *bool, consumer string) (submitResult, error) {
	var params any = submitParams{Request: request, AutoImport: autoImport}
	if consumer != "" {
		params = consumerSubmitParams{Request: request, AutoImport: autoImport, Consumer: consumer}
	}
	var submitted submitResult
	err := caller.Call(ctx, "acquire.submit_batch_v1", params, &submitted)
	if err == nil {
		return submitted, nil
	}
	if !unknownMethod(err) {
		return submitResult{}, err
	}
	return submitSingle(ctx, caller, request, autoImport, consumer)
}

// submitSingle prefers acquire.submit_v2 and falls back to the retained v1 method
// when the daemon predates it (v2 shipped in 0.13.0). A batch naming a consumer
// uses acquire.submit_v3, which carries attribution.
//
// The v1 fallback is not optional. A batch is one goroutine per work against a
// possibly older running daemon, and without it every work in a mixed-version
// batch records submission_failed with unknown_method. The single-work CLI path
// has carried this same fallback since v2 was introduced; batch must match it.
//
// The consumer path deliberately does NOT fall back: dropping the attribution to
// reach an older daemon would record the whole batch as nobody's work.
func submitSingle(ctx context.Context, caller Caller, request protocol.WorkRequest, autoImport *bool, consumer string) (submitResult, error) {
	var submitted submitResult
	if consumer != "" {
		params := consumerSubmitParams{Request: request, AutoImport: autoImport, Consumer: consumer}
		if err := caller.Call(ctx, "acquire.submit_v3", params, &submitted); err != nil {
			if unknownMethod(err) {
				return submitResult{}, fmt.Errorf("consumer attribution requires a daemon serving acquire.submit_v3; upgrade or restart the daemon from the same installation as this CLI")
			}
			return submitResult{}, err
		}
		return submitted, nil
	}
	// v2 always takes the {request, ...} wrapper; v1 additionally accepts a
	// bare WorkRequest, which is what it was sent before this fallback existed.
	err := caller.Call(ctx, "acquire.submit_v2", submitParams{Request: request, AutoImport: autoImport}, &submitted)
	if err == nil {
		return submitted, nil
	}
	if !unknownMethod(err) {
		return submitResult{}, err
	}
	var params any = request
	if autoImport != nil {
		params = submitParams{Request: request, AutoImport: autoImport}
	}
	var legacy submitResult
	if err := caller.Call(ctx, "acquire.submit", params, &legacy); err != nil {
		return submitResult{}, err
	}
	return legacy, nil
}

// jobDetail samples one field out of the jobs.get result. It decodes into raw
// messages on purpose: internal/ipc's client rejects unknown fields, and the
// daemon's result carries the whole job row plus events and actions. Declaring a
// narrow struct made every batch fail on the first field this client did not
// know about, so `papio acquire --batch` reported a decode error after
// successfully creating its jobs. A caller that reads one field must not be
// coupled to the shape of everything beside it.
type jobDetail struct {
	Job     json.RawMessage `json:"job"`
	Events  json.RawMessage `json:"events"`
	Actions json.RawMessage `json:"actions"`
}

// state reads the job state, leniently: unknown siblings inside the row are none
// of this caller's business.
func (d jobDetail) state() (string, bool) {
	if len(d.Job) == 0 || string(d.Job) == "null" {
		return "", false
	}
	var row struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(d.Job, &row); err != nil {
		return "", false
	}
	return row.State, true
}

// Submit runs the batch CLI's ownership lookup, asynchronous job submission,
// state lookup, and manifest write against a daemon caller.
func Submit(ctx context.Context, caller Caller, dataDir string, requests []protocol.WorkRequest, options SubmitOptions) (*SubmitOutput, error) {
	return Input{Requests: requests}.Submit(ctx, caller, dataDir, options)
}

// Submit routes only valid requests. The manifest and result also account for
// rejected identifiers, without ever sending them to the daemon.
func (in Input) Submit(ctx context.Context, caller Caller, dataDir string, options SubmitOptions) (*SubmitOutput, error) {
	if caller == nil {
		return nil, fmt.Errorf("batch RPC is not configured")
	}
	if err := in.Validate(); err != nil {
		return nil, err
	}
	if options.IdentityScope != "" && options.Consumer != "" {
		return nil, errors.New("scoped campaigns do not accept a consumer override")
	}
	requests := in.Requests
	if resolver := strings.TrimSpace(options.Resolver); resolver != "" {
		for i := range requests {
			requests[i].Resolver = resolver
		}
	}
	if err := protocol.ValidateTags("batch tags", options.Tags); err != nil {
		return nil, err
	}
	for i := range requests {
		if err := protocol.ValidateTags("tags", requests[i].Tags); err != nil {
			return nil, fmt.Errorf("batch work %d: %w", i+1, err)
		}
		requests[i].Tags = protocol.NormalizeTags(options.Tags, requests[i].Tags)
	}
	if options.Now.IsZero() {
		options.Now = time.Now()
	}
	if strings.TrimSpace(options.Collection) == "" {
		options.Collection = strings.TrimSpace(options.Label)
	}
	if err := CheckRequestIDs(requests); err != nil {
		return nil, err
	}
	seen := make(map[string]int, len(requests))
	for i, req := range requests {
		key := workIdentity(req)
		if prev, ok := seen[key]; ok {
			return nil, fmt.Errorf("batch contains duplicate work %q at positions %d and %d", key, in.position(prev)+1, in.position(i)+1)
		}
		seen[key] = i
	}
	if len(options.IdentityScope) > 128 {
		return nil, errors.New("batch identity scope exceeds 128 bytes")
	}
	manifest := in.manifest(options.Label, options.Collection, options.Now, options.IdentityScope)
	requestIndices := make(map[string]int, len(requests))
	for i := range requests {
		requests[i].RequestID = manifest.Works[in.position(i)].RequestID
		if _, exists := requestIndices[requests[i].RequestID]; exists {
			return nil, fmt.Errorf("duplicate batch request_id %q", requests[i].RequestID)
		}
		requestIndices[requests[i].RequestID] = i
	}
	// A killed CLI may have submitted jobs without reaching the manifest
	// write below. Reuse that durable association, including terminal jobs
	// which live-job deduplication no longer returns, instead of submitting
	// the same work again. Retry identity is same-day by construction: the
	// batch ID derives from the calendar date and the work set, so a retry
	// must run under the same clock to find this run; cross-day retries
	// mint new request IDs and remain a stated residual.
	priorJobs := make(map[string]string, len(manifest.Works))
	priorWorks := make(map[string]bool, len(manifest.Works))
	prior, loadErr := Load(dataDir, manifest.ID)
	priorExists := loadErr == nil
	switch {
	case priorExists:
		for _, entry := range prior.Works {
			priorWorks[entry.RequestID] = true
			if entry.RequestID != "" && entry.JobID != "" {
				priorJobs[entry.RequestID] = entry.JobID
			}
		}
	case errors.Is(loadErr, ErrManifestNotFound):
		// Persist the batch intent before any provider effect so a retry
		// can find this run. Fail closed: nothing has been submitted yet,
		// so aborting here creates no orphan work.
		if err := Write(dataDir, manifest); err != nil {
			return nil, fmt.Errorf("writing batch intent: %w", err)
		}
	default:
		// An unreadable manifest may describe submitted work. Never
		// overwrite it with a jobless intent; abort before any submit.
		return nil, fmt.Errorf("reading batch manifest for %s: %w", manifest.ID, loadErr)
	}
	// The store inspector closes the commit-before-reply window: a run
	// killed after the daemon committed but before the reply reached
	// recordJob leaves a jobless intent that no manifest entry can answer.
	// A missing store means no daemon ever committed here, so a jobless
	// intent is positively unsubmitted and may be submitted. Any other open
	// failure leaves the inspector nil, and the per-work rule below then
	// refuses every work a prior run may have submitted instead of risking
	// a duplicate provider effect.
	inspector, err := openStoreInspector(dataDir)
	storeAbsent := errors.Is(err, ErrBatchStoreNotFound)
	if err != nil {
		inspector = nil
	}
	if inspector != nil {
		defer inspector.close()
	}
	var manifestMu sync.Mutex
	recordJob := func(requestID, jobID string) error {
		manifestMu.Lock()
		defer manifestMu.Unlock()
		if index, ok := requestIndices[requestID]; ok {
			manifest.Works[in.position(index)].JobID = jobID
		}
		if err := Write(dataDir, manifest); err != nil {
			return fmt.Errorf("recording batch association for request %q: %w", requestID, err)
		}
		return nil
	}
	// Recover submissions before consulting current holdings. A newly filed PDF
	// must not turn an interrupted campaign's job receipt into skipped_owned.
	type recovery struct {
		jobID string
		state string
		err   error
	}
	recovered := make(map[string]recovery, len(requests))
	ownership := zotio.LookupWorksResult{Works: make([]zotio.WorkOwnership, len(requests))}
	var unsubmitted []protocol.WorkRequest
	for i, request := range requests {
		ownership.Works[i].Status = zotio.OwnershipNotOwned
		priorID := priorJobs[request.RequestID]
		// Keep even an unconfirmed receipt through other works' incremental writes.
		entry := &manifest.Works[in.position(i)]
		entry.JobID = priorID
		var found recovery
		if priorID != "" {
			var detail jobDetail
			if err := caller.Call(ctx, "jobs.get", map[string]string{"job_id": priorID}, &detail); err == nil {
				if state, ok := detail.state(); ok {
					found.jobID, found.state = priorID, state
				}
			}
		}
		if found.jobID == "" {
			switch {
			case inspector != nil:
				var exists bool
				switch {
				case options.IdentityScope != "":
					found.jobID, found.state, exists, found.err = inspector.jobForScopedRequest(ctx, request.RequestID)
				case in.callerIDs[i]:
					found.jobID, found.state, exists, found.err = inspector.jobForCallerRequest(ctx, request)
				default:
					found.jobID, found.state, exists, found.err = inspector.jobForRequest(ctx, request.RequestID)
				}
				if found.err != nil {
					found.err = fmt.Errorf("verifying prior submission for request %q: %w", request.RequestID, found.err)
				} else if !exists {
					entry.JobID = ""
				}
			case priorID != "" || (priorWorks[request.RequestID] && !storeAbsent):
				found.err = fmt.Errorf("cannot prove no prior submission for request %q; refusing to resubmit", request.RequestID)
			}
		}
		if found.jobID != "" || found.err != nil {
			recovered[request.RequestID] = found
			if found.jobID != "" {
				entry.JobID = found.jobID
			}
			continue
		}
		unsubmitted = append(unsubmitted, request)
	}
	if len(unsubmitted) != 0 {
		classified, err := classifyBatchOwnership(ctx, caller, unsubmitted, options)
		if err != nil {
			return nil, err
		}
		ownership.StalenessWarning = classified.StalenessWarning
		for i, request := range unsubmitted {
			ownership.Works[requestIndices[request.RequestID]] = classified.Works[i]
		}
	}
	output := &SubmitOutput{BatchID: manifest.ID, Submitted: make([]Submission, 0, len(requests)), StalenessWarning: ownership.StalenessWarning}
	for i, classification := range ownership.Works {
		entry := &manifest.Works[in.position(i)]
		switch classification.Status {
		case zotio.OwnershipNotOwned:
		case zotio.OwnershipOwnedWithPDF:
			if !options.IncludeOwned {
				entry.Status = "skipped_owned"
				output.SkippedOwned = append(output.SkippedOwned, entry.Work)
			}
		case zotio.OwnershipOwnedMissingPDF:
			entry.Status = "existing_item_attached"
			existing := entry.Work
			existing.ZotioItemKey = classification.ItemKey
			output.ExistingItem = append(output.ExistingItem, existing)
		default:
			return nil, fmt.Errorf("Zotio ownership result %d has unknown status %q", i+1, classification.Status)
		}
	}
	requests, _, err = ApplyOwnership(requests, ownership, options.Collection, options.IncludeOwned)
	if err != nil {
		return nil, err
	}

	results := make([]Submission, len(requests))
	errs := make([]error, len(requests))
	var group sync.WaitGroup
	for index, request := range requests {
		group.Add(1)
		go func(index int, request protocol.WorkRequest) {
			defer group.Done()
			// adopt records a job the daemon already owns and makes the
			// association durable before returning. If durability fails
			// the in-memory JobID is cleared, so the assembly below
			// files the work as submission_failed: output.Submitted
			// never names a job the manifest cannot prove.
			adopt := func(jobID, state string) {
				results[index].RequestID, results[index].JobID = request.RequestID, jobID
				results[index].State = state
				if err := recordJob(request.RequestID, jobID); err != nil {
					results[index].JobID = ""
					results[index].State = "unknown"
					errs[index] = err
				}
			}
			if found, ok := recovered[request.RequestID]; ok {
				if found.err != nil {
					errs[index] = found.err
					return
				}
				results[index].Existing = true
				adopt(found.jobID, found.state)
				return
			}
			var submitted submitResult
			var err error
			if options.IdentityScope != "" {
				err = caller.Call(ctx, "acquire.submit_once_v1", submitParams{Request: request, AutoImport: options.AutoImport}, &submitted)
			} else {
				submitted, err = submitOne(ctx, caller, request, options.AutoImport, options.Consumer)
			}
			if err != nil {
				errs[index] = err
				return
			}
			// Durable before the state read: a kill from here on must
			// leave the association behind for the next retry.
			results[index].Existing = submitted.Existing
			adopt(submitted.JobID, "")
			if errs[index] != nil {
				return
			}
			var detail jobDetail
			if err := caller.Call(ctx, "jobs.get", map[string]string{"job_id": submitted.JobID}, &detail); err != nil {
				results[index].State = "unknown"
				errs[index] = fmt.Errorf("getting state for %s: %w", submitted.JobID, err)
				return
			}
			state, ok := detail.state()
			if !ok {
				results[index].State = "unknown"
				errs[index] = fmt.Errorf("daemon returned no job for %s", submitted.JobID)
				return
			}
			results[index].State = state
		}(index, request)
	}
	group.Wait()

	var firstErr error
	for index, result := range results {
		requestIndex, ok := requestIndices[requests[index].RequestID]
		if !ok {
			return nil, fmt.Errorf("batch manifest is missing request %q", requests[index].RequestID)
		}
		manifestWorkIndex := in.position(requestIndex)
		manifestWork := &manifest.Works[manifestWorkIndex]
		if result.JobID == "" {
			output.Failed++
			manifestWork.Status = "submission_failed"
			manifestWork.Error = batchSubmitError(errs[index])
			if !isOnceConflictRefusal(errs[index]) && firstErr == nil {
				// Name the work by its position in the operator's input, not
				// its place among the works left after ownership filtering.
				label := batchWorkLabel(manifestWorkIndex+1, requests[index])
				if errs[index] == nil {
					firstErr = fmt.Errorf("submitting %s failed without a daemon error", label)
				} else {
					firstErr = fmt.Errorf("submitting %s: %w", label, errs[index])
				}
			}
			continue
		}
		manifestWork.JobID = result.JobID
		output.Submitted = append(output.Submitted, result)
		if firstErr == nil && errs[index] != nil {
			firstErr = errs[index]
		}
	}
	if err := Write(dataDir, manifest); err != nil {
		return nil, err
	}
	if output.Failed > 1 && firstErr != nil {
		firstErr = fmt.Errorf("%w; %d works failed — see papio batch report %s", firstErr, output.Failed, manifest.ID)
	}
	if len(in.lineErrors) != 0 {
		output.LineErrors = in.lineErrors
		output.Failed += len(in.lineErrors)
		firstErr = errors.Join(firstErr, in.identifierErrors())
	}
	return output, firstErr
}

// batchWorkLabel names a batch work by its 1-based input position and, when it
// has one, its DOI or title, so the operator can find the record in the file.
func batchWorkLabel(position int, request protocol.WorkRequest) string {
	switch {
	case request.Identifiers != nil && strings.TrimSpace(request.Identifiers.DOI) != "":
		return fmt.Sprintf("batch work %d (%s)", position, strings.TrimSpace(request.Identifiers.DOI))
	case strings.TrimSpace(request.Title) != "":
		return fmt.Sprintf("batch work %d (%q)", position, strings.TrimSpace(request.Title))
	default:
		return fmt.Sprintf("batch work %d", position)
	}
}

// batchSubmitError keeps the daemon's refusal text on the failed manifest
// work. A bare "submit" hides which work clashed and why; the once-only
// conflict names the live job, and that name is what the operator acts on.
// The text stays bounded: a refusal carries one line, never a dump.
func batchSubmitError(err error) string {
	if err == nil {
		return "submit"
	}
	message := strings.TrimSpace(err.Error())
	message = strings.ReplaceAll(message, "\r", " ")
	message = strings.ReplaceAll(message, "\n", " ")
	if message == "" {
		return "submit"
	}
	if len(message) > 500 {
		message = message[:500]
	}
	return message
}

// isOnceConflictRefusal reports whether err is the daemon's typed once-only
// refusal: the same canonical work is already in flight under another filing
// intent. That refusal is a terminal per-work outcome, not a chunk error: the
// work is recorded as submission_failed with the conflict text naming the
// live job, and the batch (or campaign chunk) still settles. Every other
// failure keeps today's retry behaviour. Both branches match on the one
// job.OnceConflictMarker: the typed error where it survives, and its text
// where only a string crosses (an IPC RemoteError after the daemon boundary,
// or a plain in-process caller).
func isOnceConflictRefusal(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, job.ErrOnceConflict) {
		return true
	}
	var remote *ipc.RemoteError
	if errors.As(err, &remote) {
		return remote.Code == "conflict" && strings.Contains(remote.Message, job.OnceConflictMarker)
	}
	return strings.Contains(err.Error(), job.OnceConflictMarker)
}

// classifyBatchOwnership resolves ownership for a batch through whichever
// provider owns the answer, and normalizes both onto the shape the rest of the
// batch pipeline already consumes.
func classifyBatchOwnership(ctx context.Context, caller Caller, requests []protocol.WorkRequest, options SubmitOptions) (*zotio.LookupWorksResult, error) {
	if options.Holdings {
		return classifyFromHoldings(ctx, caller, requests, options)
	}
	lookupRequest := zotio.LookupWorksRequest{Works: make([]zotio.LookupWork, len(requests))}
	for i, request := range requests {
		lookupRequest.Works[i] = zotio.LookupWorkFromIdentifiers(request.Identifiers)
	}
	var result zotio.LookupWorksResult
	if err := caller.Call(ctx, "zotio.lookup_works", lookupRequest, &result); err != nil {
		return nil, err
	}
	if len(result.Works) != len(requests) {
		return nil, fmt.Errorf("Zotio ownership lookup returned %d results for %d works", len(result.Works), len(requests))
	}
	// Zotio has no PMCID lookup, so it answers not_owned for such a work
	// without having looked. The work is still acquired; say it was not checked.
	unchecked := 0
	for _, request := range requests {
		ids := request.Identifiers
		if ids != nil && ids.PMCID != "" && ids.DOI == "" && ids.PMID == "" && ids.ArXiv == "" && ids.ISBN == "" {
			unchecked++
		}
	}
	if unchecked != 0 {
		warning := fmt.Sprintf("%d work(s) named only by PMCID were not checked against Zotero", unchecked)
		if result.StalenessWarning != "" {
			warning = result.StalenessWarning + "; " + warning
		}
		result.StalenessWarning = warning
	}
	return &result, nil
}

// classifyFromHoldings asks the generic holdings providers and maps their
// decisions onto the two statuses that can apply outside Zotero: skip, or
// acquire. owned_missing_pdf is deliberately unreachable here — it carries a
// Zotero parent key that a generic source cannot supply, and papio has no
// write-back protocol for attaching a file to another manager's existing record
// (ADR-0008 invariant 3).
func classifyFromHoldings(ctx context.Context, caller Caller, requests []protocol.WorkRequest, options SubmitOptions) (*zotio.LookupWorksResult, error) {
	queries := make([]ownership.Query, len(requests))
	for i, request := range requests {
		var doi, arxiv, pmid, pmcid string
		if request.Identifiers != nil {
			doi, arxiv, pmid, pmcid = request.Identifiers.DOI, request.Identifiers.ArXiv, request.Identifiers.PMID, request.Identifiers.PMCID
		}
		queries[i] = ownership.QueryFor(doi, arxiv, pmid, request.DesiredVersion, "").WithPMCID(pmcid)
	}
	var lookup ownership.Result
	if err := caller.Call(ctx, "library.lookup_works", libraryLookupParams{
		Works:               queries,
		ExpectedFingerprint: options.LibraryFingerprint,
	}, &lookup); err != nil {
		// An older daemon has no such method. Falling back keeps a mixed install
		// working, but it falls back to zotio's *own* semantics rather than
		// pretending the generic sources answered: with zotio unconfigured that
		// yields not-owned plus zotio's staleness warning, which is the honest
		// answer for a daemon that cannot consult the user's library at all.
		var remote *ipc.RemoteError
		if errors.As(err, &remote) && remote.Code == "unknown_method" {
			options.Holdings = false
			return classifyBatchOwnership(ctx, caller, requests, options)
		}
		return nil, fmt.Errorf("library ownership lookup: %w", err)
	}
	if len(lookup.Works) != len(requests) {
		return nil, fmt.Errorf("library ownership lookup returned %d results for %d works", len(lookup.Works), len(requests))
	}
	// A source papio could not read is not a source that holds nothing. Creating
	// jobs anyway would re-acquire the whole batch; the explicit override for
	// "proceed despite ownership uncertainty" is --include-owned.
	if incomplete := lookup.Incomplete(); len(incomplete) != 0 && !options.IncludeOwned {
		return nil, fmt.Errorf("library sources unavailable (%s); ownership could not be verified, so no jobs were created — fix the source or pass --include-owned to acquire anyway", strings.Join(incomplete, ", "))
	}

	result := &zotio.LookupWorksResult{Works: make([]zotio.WorkOwnership, len(requests))}
	for i := range requests {
		result.Works[i].Status = zotio.OwnershipNotOwned
		// RecordPresent alone must not skip: a citation without full text is
		// exactly what a backfill user wants acquired.
		if ownership.Decide(queries[i], lookup.Works[i]).Suppress {
			result.Works[i].Status = zotio.OwnershipOwnedWithPDF
		}
	}
	if incomplete := lookup.Incomplete(); len(incomplete) != 0 {
		result.StalenessWarning = fmt.Sprintf("library sources unavailable (%s); ownership classification is incomplete", strings.Join(incomplete, ", "))
	}
	return result, nil
}

// libraryLookupParams mirrors api.LibraryLookupWorksRequest without importing it
// (internal/api imports this package).
type libraryLookupParams struct {
	Works               []ownership.Query `json:"works"`
	ExpectedFingerprint string            `json:"expected_fingerprint"`
}
