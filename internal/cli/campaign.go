// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"papio/internal/api"
	"papio/internal/batch"
	"papio/internal/bibparse"
	"papio/internal/campaign"
	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/store"

	"github.com/spf13/cobra"
)

const campaignCeiling = campaign.Ceiling
const campaignWindow = campaign.Window

type (
	campaignRecord   = campaign.Record
	campaignChunk    = campaign.Chunk
	campaignManifest = campaign.Manifest
)

// campaignIdentifierRecords reads a one-identifier-per-line file. A campaign
// record carries only DOI, PMID, PMCID and arXiv, so ISBN and OpenAlex lines are
// refused rather than silently dropped.
func campaignIdentifierRecords(data []byte) ([]bibparse.Record, error) {
	listed, err := parseIdentifierLines(data)
	if err != nil {
		return nil, err
	}
	records := make([]bibparse.Record, 0, len(listed))
	for _, item := range listed {
		if item.ids.ISBN != "" || item.ids.OpenAlex != "" {
			return nil, fmt.Errorf("identifier list line %d: campaign import accepts only DOI, arXiv, PMID and PMCID identifiers, not %q", item.line, item.text)
		}
		records = append(records, bibparse.Record{SourceKey: item.text, DOI: item.ids.DOI, PMID: item.ids.PMID, PMCID: item.ids.PMCID, ArXiv: item.ids.ArXiv})
	}
	return records, nil
}

func newCampaignCommand(opt *options) *cobra.Command {
	command := &cobra.Command{Use: "campaign", Short: "Stage a selected citation export in bounded acquisition chunks"}
	var collection, resolver string
	var tagValues []string
	var auto bool
	create := &cobra.Command{Use: "import <file>", Short: "Preview and persist up to 5,000 source records; --auto also starts the campaign", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		tags, err := parseTagFlag(tagValues)
		if err != nil {
			return err
		}
		file, err := os.Open(args[0])
		if err != nil {
			return err
		}
		defer file.Close()
		data, err := io.ReadAll(io.LimitReader(file, (8<<20)+1))
		if err != nil {
			return err
		}
		if len(data) > 8<<20 {
			return errors.New("campaign input exceeds 8 MiB")
		}
		format := bibparse.Detect(args[0], data)
		var records []bibparse.Record
		if format == bibparse.FormatJSONL && isIdentifierList(data) {
			records, err = campaignIdentifierRecords(data)
		} else {
			records, err = bibparse.ParseRecords(format, data)
		}
		if err != nil {
			return err
		}
		if len(records) == 0 || len(records) > campaignCeiling {
			return fmt.Errorf("campaign requires 1-%d records", campaignCeiling)
		}
		cfg, err := opt.loadConfig()
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		manifest := campaignManifest{Version: 1, ID: job.NewID("campaign"), CreatedAt: store.FormatTime(time.Now()), SourceDigest: hex.EncodeToString(sum[:]), Format: format, Collection: collection, Tags: tags, Resolver: resolver, LibraryFingerprint: cfg.LibraryFingerprint(), ZotioExecutable: cfg.Zotio.Executable, Records: []campaignRecord{}, Works: []protocol.WorkRequest{}, Chunks: []campaignChunk{}}
		indices := map[string]int{}
		for i, record := range records {
			source := campaignRecord{Ordinal: i + 1, SourceKey: record.SourceKey, Citation: record, WorkIndex: -1}
			if len(source.SourceKey) > 1024 {
				return fmt.Errorf("source key at record %d exceeds 1024 bytes", i+1)
			}
			encoded, _ := json.Marshal(map[string]any{"doi": record.DOI, "pmid": record.PMID, "pmcid": record.PMCID, "arxiv": record.ArXiv, "title": record.Title, "authors": record.Authors, "year": record.Year})
			request, err := batch.ParseWork(encoded)
			if err != nil {
				source.Error = err.Error()
			} else {
				index, exists := indices[request.RequestID]
				if !exists {
					index = len(manifest.Works)
					indices[request.RequestID] = index
					manifest.Works = append(manifest.Works, request)
				}
				source.WorkIndex = index
			}
			manifest.Records = append(manifest.Records, source)
		}
		created, _ := time.Parse(time.RFC3339Nano, manifest.CreatedAt)
		for start := 0; start < len(manifest.Works); start += 50 {
			end := min(start+50, len(manifest.Works))
			manifest.Chunks = append(manifest.Chunks, campaignChunk{Start: start, End: end, BatchID: batch.ScopedID(manifest.Works[start:end], created, manifest.ID), State: "pending"})
		}
		preview, err := campaignPreview(cmd.Context(), opt, cfg, &manifest)
		if err != nil {
			return err
		}
		if err := campaign.Write(cfg.DataDir, &manifest); err != nil {
			return err
		}
		if auto {
			// The same approval as `campaign start`, so there is one path to it.
			status, err := startCampaign(cmd.Context(), opt, manifest.ID)
			if err != nil {
				return fmt.Errorf("campaign %s is staged but not started; run `papio campaign start %s`: %w", manifest.ID, manifest.ID, err)
			}
			preview.Started = status
			return opt.printResult(preview, "Staged and started campaign %s: %d source record(s), %d work(s), %d chunk(s). The daemon submits them; follow it with `papio campaign status %s`.", manifest.ID, len(manifest.Records), len(manifest.Works), len(manifest.Chunks), manifest.ID)
		}
		return opt.printResult(preview, "Staged campaign %s: %d source record(s), %d work(s), %d chunk(s). Submit all of it with `papio campaign start %s`, or one chunk at a time with `papio campaign run %s`.", manifest.ID, len(manifest.Records), len(manifest.Works), len(manifest.Chunks), manifest.ID, manifest.ID)
	}}
	create.Flags().StringVar(&collection, "collection", "", "destination collection; automatic Zotero import stays off")
	addTagFlag(create, &tagValues, tagFlagUsage)
	create.Flags().StringVar(&resolver, "resolver", "", "institution resolver profile")
	create.Flags().BoolVar(&auto, "auto", false, "start the campaign too: the daemon submits every chunk with no further command")
	list := &cobra.Command{Use: "list", Short: "List staged campaigns: id, creation time, works, acknowledged chunks and paused state", Args: cobra.NoArgs, Annotations: map[string]string{"mcp:read-only": "true"}, RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := opt.loadConfig()
		if err != nil {
			return err
		}
		rows, err := listCampaigns(cfg.DataDir)
		if err != nil {
			return err
		}
		if opt.jsonOutput {
			return printPage(opt, "campaigns", rows, false)
		}
		if len(rows) == 0 {
			_, err := fmt.Fprintln(opt.out, "No campaigns.")
			return err
		}
		for _, row := range rows {
			state := ""
			if row.Paused {
				state = " | paused"
			}
			if row.AutoAdvance {
				state += " | started"
			}
			if row.Error != "" {
				state += " | error: " + store.StripTerminalControls(row.Error)
			}
			if _, err := fmt.Fprintf(opt.out, "%s | %s | %d works | %d/%d chunks acknowledged%s\n", row.ID, row.CreatedAt, row.Works, row.ChunksAcknowledged, row.Chunks, state); err != nil {
				return err
			}
		}
		return nil
	}}
	command.AddCommand(create, list)
	for _, verb := range []string{"preview", "run", "pause", "resume", "report"} {
		verb := verb
		var format string
		var markdown bool
		annotations := map[string]string{}
		if verb == "preview" || verb == "report" {
			annotations["mcp:read-only"] = "true"
		}
		sub := &cobra.Command{Use: verb + " <id>", Short: map[string]string{"preview": "Classify all campaign works without submitting", "run": "Submit at most one chunk within the 50-active-work window", "pause": "Prevent further staged submission", "resume": "Allow staged submission; only a started campaign then continues without another run", "report": "Return one outcome for every original source record"}[verb], Args: cobra.ExactArgs(1), Annotations: annotations, RunE: func(cmd *cobra.Command, args []string) error {
			asCSV, err := wantsCSVReport(opt, format, markdown)
			if err != nil {
				return err
			}
			cfg, err := opt.loadConfig()
			if err != nil {
				return err
			}
			path, err := campaignPath(cfg.DataDir, args[0])
			if err != nil {
				return err
			}
			// Check existence before the lock, which would create a stray
			// <id>.json.lock (or fail with a bare errno) for a mistyped id.
			if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("campaign %q not found in %s; ids look like campaign_… (run `papio campaign list` to see them)", args[0], filepath.Dir(path))
			}
			// Reuse the platform advisory lock used by other durable CLI journals.
			unlock, err := lockPendingCredentials(path + ".lock")
			if err != nil {
				return err
			}
			defer unlock()
			manifest, err := campaign.Load(path, args[0])
			if err != nil {
				return err
			}
			switch verb {
			case "pause", "resume":
				manifest.Paused = verb == "pause"
				if !manifest.Paused {
					manifest.AutoAdvance.ClearFailure()
				}
				if err := campaign.Write(cfg.DataDir, manifest); err != nil {
					return err
				}
				return opt.printResult(manifest, "Campaign %s %s.", manifest.ID, map[bool]string{true: "paused", false: "resumed"}[manifest.Paused])
			case "preview":
				preview, err := campaignPreview(cmd.Context(), opt, cfg, manifest)
				if err != nil {
					return err
				}
				return opt.printResult(preview, "Campaign %s: %d work(s) in %d chunk(s) classified; nothing submitted. Use --json for per-work detail.", manifest.ID, len(manifest.Works), len(manifest.Chunks))
			case "report":
				report, err := campaignReport(cmd.Context(), opt, cfg, manifest)
				if err != nil {
					return err
				}
				if asCSV {
					if !report.provenance {
						return errProvenanceNeedsCurrentDaemon
					}
					return writeReportCSV(opt.out, campaignCSVRows(report.Records))
				}
				if markdown {
					_, err := fmt.Fprintf(opt.out, "# papio campaign `%s`\n%s", manifest.ID, report.retrievalMarkdown())
					return err
				}
				prose := fmt.Sprintf("Campaign %s report covers %d source record(s). Use --json for per-record outcomes.", manifest.ID, len(manifest.Records))
				return opt.printResult(report, "%s", strings.Join(append([]string{prose}, report.Lines()...), "\n"))
			case "run":
				step, err := campaign.SubmitNext(cmd.Context(), optionCaller{opt}, cfg, manifest)
				if err != nil {
					return outdatedDaemon(err)
				}
				if step != nil {
					result := struct {
						CampaignID string              `json:"campaign_id"`
						Chunk      int                 `json:"chunk"`
						Window     int                 `json:"active_window"`
						Result     *batch.SubmitOutput `json:"result"`
					}{manifest.ID, step.Chunk, campaignWindow, step.Output}
					// Jobs may already be submitted: always report them, even when the
					// manifest write failed, so the operator can reconcile.
					var prose string
					switch {
					case step.Output != nil:
						prose = fmt.Sprintf("Campaign %s chunk %d: %s", manifest.ID, step.Chunk, searchAcquireProse(step.Works, step.Output))
					default:
						prose = fmt.Sprintf("Campaign %s chunk %d: the daemon returned no submission receipt.", manifest.ID, step.Chunk)
					}
					return errors.Join(opt.printResult(result, "%s", prose), step.Err())
				}
				return opt.printResult(map[string]any{"campaign_id": manifest.ID, "complete": true, "detail": "all selected chunks acknowledged; use report for acquisition outcomes"}, "Campaign %s complete: all selected chunks acknowledged; use report for acquisition outcomes.", manifest.ID)
			}
			return nil
		}}
		if verb == "report" {
			sub.Flags().StringVar(&format, "format", "", "report format: text (default) or csv, one row per original record")
			sub.Flags().BoolVar(&markdown, "markdown", false, "show the PRISMA retrieval flow for distinct campaign works")
		}
		command.AddCommand(sub)
	}
	command.AddCommand(newCampaignStartCommand(opt), newCampaignStopCommand(opt), newCampaignStatusCommand(opt))
	return command
}

// campaignStagePreview is what import and preview report. Started is set when
// import --auto also started the campaign.
type campaignStagePreview struct {
	Manifest   *campaignManifest `json:"manifest"`
	Ownership  []string          `json:"ownership"`
	Ceiling    int               `json:"record_ceiling"`
	Window     int               `json:"active_window"`
	AutoImport bool              `json:"auto_import"`
	CostPolicy string            `json:"cost_policy"`
	Started    *campaign.Status  `json:"started,omitempty"`
}

func campaignPreview(ctx context.Context, opt *options, cfg config.Config, manifest *campaignManifest) (*campaignStagePreview, error) {
	if err := campaign.PolicyMatches(cfg, manifest); err != nil {
		return nil, err
	}
	classifications := make([]string, len(manifest.Works))
	for _, chunk := range manifest.Chunks {
		result, err := batch.Preview(ctx, optionCaller{opt}, manifest.Works[chunk.Start:chunk.End], campaign.SubmitOptions(cfg, manifest))
		if err != nil {
			return nil, err
		}
		for i, item := range result.Works {
			classifications[chunk.Start+i] = item.Status
		}
	}
	return &campaignStagePreview{Manifest: manifest, Ownership: classifications, Ceiling: campaignCeiling, Window: campaignWindow, CostPolicy: "configured daemon budgets and default per-job cost policy; no override"}, nil
}
func campaignPath(dataDir, id string) (string, error) {
	path, err := campaign.Path(dataDir, id)
	if err != nil {
		return "", usagef("invalid campaign id %q; ids look like campaign_… (run `papio campaign list` to see them)", id)
	}
	return path, nil
}

// campaignSummary is one row of `papio campaign list`. Error is set, and the
// counts are zero, for a manifest that does not load.
type campaignSummary struct {
	ID                 string `json:"id"`
	CreatedAt          string `json:"created_at,omitempty"`
	Records            int    `json:"records"`
	Works              int    `json:"works"`
	Chunks             int    `json:"chunks"`
	ChunksAcknowledged int    `json:"chunks_acknowledged"`
	Paused             bool   `json:"paused"`
	AutoAdvance        bool   `json:"auto_advance,omitempty"`
	Error              string `json:"error,omitempty"`
}

func listCampaigns(dataDir string) ([]campaignSummary, error) {
	entries, err := os.ReadDir(filepath.Join(dataDir, "campaigns"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	rows := []campaignSummary{}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || entry.IsDir() || !campaign.ValidID(id) {
			continue
		}
		path, _ := campaignPath(dataDir, id)
		manifest, err := campaign.Load(path, id)
		if err != nil {
			rows = append(rows, campaignSummary{ID: id, Error: err.Error()})
			continue
		}
		row := campaignSummary{ID: id, CreatedAt: manifest.CreatedAt, Records: len(manifest.Records), Works: len(manifest.Works), Chunks: len(manifest.Chunks), Paused: manifest.Paused, AutoAdvance: manifest.AutoAdvance != nil}
		for _, chunk := range manifest.Chunks {
			if chunk.State == "acknowledged" {
				row.ChunksAcknowledged++
			}
		}
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].CreatedAt > rows[j].CreatedAt })
	return rows, nil
}

type campaignOutcome struct {
	campaignRecord
	SourceDigest   string          `json:"source_digest"`
	Format         bibparse.Format `json:"format"`
	Outcome        string          `json:"outcome"`
	JobID          string          `json:"job_id,omitempty"`
	ArtifactSHA256 string          `json:"artifact_sha256,omitempty"`
	Reason         string          `json:"reason,omitempty"`
	batch.Provenance
	archivedState string
}

// reasonToken splits Reason into the token the summary counts and free text.
// An unreadable record or a refused submission carries an error message, which
// differs per record and would make a useless breakdown.
func (o campaignOutcome) reasonToken() (token, detail string) {
	switch o.Outcome {
	case "invalid":
		return "invalid_record", o.Reason
	case "submission_failed":
		return "submission", o.Reason
	}
	return o.Reason, ""
}

type campaignReportResult struct {
	CampaignID string            `json:"campaign_id"`
	Paused     bool              `json:"paused"`
	Records    []campaignOutcome `json:"records"`
	Summary    map[string]int    `json:"summary"`
	batch.Counts
	Truncated bool `json:"truncated"`
	// provenance is false when an older daemon could not say where a PDF
	// came from; the source and access breakdowns are then left out.
	provenance bool
}

func (r *campaignReportResult) retrievalMarkdown() string {
	var flow batch.RetrievalFlow
	duplicates := 0
	seen := make(map[int]bool)
	for _, record := range r.Records {
		// Invalid source rows all have index -1, but are not duplicates.
		if record.WorkIndex >= 0 {
			if seen[record.WorkIndex] {
				duplicates++
				continue
			}
			seen[record.WorkIndex] = true
		}
		outcome := record.Outcome
		if record.archivedState != "" {
			outcome = record.archivedState
		}
		flow.Add(outcome, record.Reason, record.AccessBasis)
	}
	return flow.Markdown(duplicates)
}

func campaignReport(ctx context.Context, opt *options, cfg config.Config, manifest *campaignManifest) (*campaignReportResult, error) {
	report := &campaignReportResult{CampaignID: manifest.ID, Paused: manifest.Paused, provenance: true}
	byIndex := make(map[int]campaignOutcome, len(manifest.Works))
	for _, chunk := range manifest.Chunks {
		if chunk.State == "pending" {
			continue
		}
		stored, err := batch.Load(cfg.DataDir, chunk.BatchID)
		if errors.Is(err, batch.ErrManifestNotFound) && chunk.State == "inflight" {
			continue
		}
		if err != nil {
			return nil, err
		}
		if len(stored.Works) != chunk.End-chunk.Start {
			return nil, errors.New("batch source mapping is incomplete")
		}
		for i, item := range stored.Works {
			outcome := campaignOutcome{Outcome: item.Status, JobID: item.JobID, Reason: item.Error}
			if item.JobID == "" && chunk.State == "inflight" && (item.Status == "submitted" || item.Status == "existing_item_attached") {
				// The batch manifest is an intent record: every work is pre-marked
				// submitted, or existing_item_attached, before any submit RPC. A job-less row in an inflight chunk
				// is an unsubmitted row, matching batch report's failed/missing_job.
				outcome.Outcome = "failed"
				outcome.Reason = "missing_job"
			}
			if item.JobID != "" {
				var detail api.JobDetail
				if err := opt.call(ctx, "jobs.get", map[string]any{"job_id": item.JobID}, &detail); err != nil {
					return nil, err
				}
				if detail.Job == nil {
					return nil, errors.New("campaign job is missing")
				}
				outcome.Outcome = detail.Job.State
				outcome.ArtifactSHA256 = detail.Job.ArtifactSHA256
				outcome.Reason = detail.Job.TerminalReason
				var disposition job.DispositionResult
				if err := opt.call(ctx, "jobs.disposition", map[string]any{"job_id": item.JobID}, &disposition); err != nil {
					return nil, err
				}
				if disposition.Disposition == job.DispositionArchived {
					outcome.archivedState = outcome.Outcome
					outcome.Outcome = "archived"
				}
				if report.provenance && (detail.Job.State == job.StateReady || detail.Job.State == job.StateImported) {
					err := opt.call(ctx, "jobs.provenance_v1", api.JobProvenanceParams{JobID: item.JobID}, &outcome.Provenance)
					if isUnknownMethod(err) {
						report.provenance = false
					} else if err != nil {
						return nil, err
					}
				}
			}
			byIndex[chunk.Start+i] = outcome
		}
	}
	rows := make([]campaignOutcome, 0, len(manifest.Records))
	counts := map[string]int{}
	for _, record := range manifest.Records {
		outcome, ok := byIndex[record.WorkIndex]
		if !ok {
			outcome.Outcome = "not_submitted"
		}
		if record.WorkIndex < 0 {
			outcome.Outcome = "invalid"
			outcome.Reason = record.Error
		}
		outcome.campaignRecord = record
		outcome.SourceDigest = manifest.SourceDigest
		outcome.Format = manifest.Format
		rows = append(rows, outcome)
		counts[outcome.Outcome]++
		reason, _ := outcome.reasonToken()
		report.Add(outcome.Provenance, reason)
	}
	if !report.provenance {
		report.BySource, report.ByAccessBasis = nil, nil
	}
	report.Records, report.Summary = rows, counts
	return report, nil
}
