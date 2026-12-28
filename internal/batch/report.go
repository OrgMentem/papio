// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Package batch owns durable CLI batch manifests and the joined batch digest.
package batch

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/store"
	"papio/internal/zotio"
)

const SchemaVersion = "papio-batch-manifest/1"

// generatedIDPattern guards writes. readableIDPattern additionally accepts
// v0.4.0's 8-hex manifest IDs when reading existing state.
var (
	generatedIDPattern = regexp.MustCompile(`^batch-[0-9a-f]{32}$`)
	readableIDPattern  = regexp.MustCompile(`^batch-[0-9a-f]{8}(?:[0-9a-f]{24})?$`)
)

// Sentinel errors let callers classify Load failures instead of treating every
// failure as a missing manifest. Other Load errors are unexpected (I/O, decode,
// corrupt manifest) and should surface as internal failures.
var (
	// ErrManifestNotFound means the requested batch (or any batch, for "latest")
	// does not exist.
	ErrManifestNotFound = errors.New("batch manifest not found")
	// ErrInvalidBatchID means the requested ID is not a well-formed batch ID.
	ErrInvalidBatchID = errors.New("invalid batch ID")
)

// Manifest records one batch submission independently of ephemeral daemon state.
type Manifest struct {
	SchemaVersion string         `json:"schema_version"`
	ID            string         `json:"id"`
	CreatedAt     string         `json:"created_at"`
	Label         string         `json:"label,omitempty"`
	Collection    string         `json:"collection,omitempty"`
	Works         []ManifestWork `json:"works"`
}

// ManifestWork records both the original work and how it entered the batch.
type ManifestWork struct {
	RequestID string               `json:"request_id"`
	JobID     string               `json:"job_id,omitempty"`
	Status    string               `json:"status"`
	Work      protocol.WorkRequest `json:"work"`
	Error     string               `json:"error,omitempty"`
	InputLine int                  `json:"input_line,omitempty"`
}

// Report is a live digest formed by joining a manifest with durable jobs/events.
type Report struct {
	BatchID    string        `json:"batch_id"`
	CreatedAt  string        `json:"created_at"`
	Label      string        `json:"label,omitempty"`
	Collection string        `json:"collection,omitempty"`
	Summary    ReportSummary `json:"summary"`
	Works      []ReportWork  `json:"works"`
}

type ReportSummary struct {
	Total    int            `json:"total"`
	Outcomes map[string]int `json:"outcomes"`
	Counts
}

// ReportWork carries a machine-readable outcome and only the durable detail
// needed for a user or agent to decide its next action.
type ReportWork struct {
	RequestID     string               `json:"request_id"`
	JobID         string               `json:"job_id,omitempty"`
	Work          protocol.WorkRequest `json:"work"`
	Outcome       string               `json:"outcome"`
	Reason        string               `json:"reason,omitempty"`
	FailureClass  string               `json:"failure_class,omitempty"`
	ErrorClass    string               `json:"error_class,omitempty"`
	ErrorHint     string               `json:"error_hint,omitempty"`
	ParentKey     string               `json:"parent_key,omitempty"`
	AttachmentKey string               `json:"attachment_key,omitempty"`
	Collection    string               `json:"collection,omitempty"`
	FilingStatus  string               `json:"filing_status,omitempty"`
	FilingError   string               `json:"filing_error,omitempty"`
	Provenance
}

// Outcome tokens are the only values buildWorkReport assigns to ReportWork.
// Outcome. They are the single source of truth for batch settlement.
const (
	OutcomeImported                   = "imported"
	OutcomeBrowserFetchedThenImported = "browser_fetched_then_imported"
	OutcomeImportFailed               = "import_failed"
	OutcomeExistingItemAttached       = "existing_item_attached"
	OutcomeAcquired                   = "acquired"
	OutcomeAwaitingHuman              = "awaiting_human"
	OutcomeNeedsReview                = "needs_review"
	OutcomeFailed                     = "failed"
	OutcomeSkippedOwned               = "skipped_owned"
	OutcomeInProgress                 = "in_progress"
)

// terminalOutcomes are the outcomes that will not change without human or
// operator action. OutcomeInProgress is the only non-terminal outcome
// buildWorkReport can emit, so a wait settles once no work is in progress.
var terminalOutcomes = map[string]bool{
	OutcomeImported:                   true,
	OutcomeBrowserFetchedThenImported: true,
	OutcomeImportFailed:               true,
	OutcomeExistingItemAttached:       true,
	OutcomeAcquired:                   true,
	OutcomeAwaitingHuman:              true,
	OutcomeNeedsReview:                true,
	OutcomeFailed:                     true,
	OutcomeSkippedOwned:               true,
}

// Settled reports whether every work has reached a terminal outcome, so a
// batch-wait loop can stop polling. It is the canonical settlement check.
func (r *Report) Settled() bool {
	for _, work := range r.Works {
		if !terminalOutcomes[work.Outcome] {
			return false
		}
	}
	return true
}

// Jobs is the narrow durable state dependency needed to build a report.
type Jobs interface {
	Get(context.Context, string) (*job.Row, error)
	Events(context.Context, string) ([]map[string]any, error)
	ListHumanActions(context.Context, bool) ([]job.HumanAction, error)
	Candidates
}

// NewManifest assigns deterministic IDs to a batch of generated requests.
func NewManifest(requests []protocol.WorkRequest, label, collection string, now time.Time) *Manifest {
	return Input{Requests: requests}.manifest(label, collection, now, "")
}

// NewWatchManifest isolates each watch's daily report from other watches and
// manual batches. Its request IDs stay stable across days and batch changes.
func NewWatchManifest(requests []protocol.WorkRequest, label, collection string, now time.Time, watchID int64) *Manifest {
	scope := fmt.Sprintf("watch-%d", watchID)
	now = now.UTC()
	return Input{Requests: requests}.buildManifest(label, collection, now, ScopedID(requests, now, scope), scope)
}

func (in Input) manifest(label, collection string, now time.Time, scope string) *Manifest {
	var id string
	if scope == "" {
		id = in.id(now)
	} else {
		id = ScopedID(in.Requests, now, scope)
	}
	return in.buildManifest(label, collection, now, id, id)
}

func (in Input) buildManifest(label, collection string, now time.Time, id, requestScope string) *Manifest {
	collection = strings.TrimSpace(collection)
	works := make([]ManifestWork, len(in.Requests)+len(in.lineErrors))
	for _, failure := range in.lineErrors {
		works[failure.position] = ManifestWork{Status: "submission_failed", InputLine: failure.Line, Error: failure.Error()}
	}
	for i, request := range in.Requests {
		if !in.callerIDs[i] {
			request.RequestID = RequestID(requestScope, request)
		}
		if collection != "" {
			request.Collection = collection
		}
		works[in.position(i)] = ManifestWork{RequestID: request.RequestID, Status: "submitted", Work: request}
	}
	return &Manifest{
		SchemaVersion: SchemaVersion,
		ID:            id,
		CreatedAt:     now.UTC().Format(time.RFC3339),
		Label:         strings.TrimSpace(label),
		Collection:    collection,
		Works:         works,
	}
}

// ID derives a deterministic identity from the local calendar date and the
// sorted set of canonical work identities. Duplicate inputs do not alter it.
func ID(requests []protocol.WorkRequest, now time.Time) string {
	return Input{Requests: requests}.id(now)
}

func (in Input) id(now time.Time) string {
	identities := make(map[string]struct{}, len(in.Requests))
	for i, request := range in.Requests {
		key := workIdentity(request)
		if in.callerIDs[i] {
			// Swapping two caller IDs must not recover the other paper's receipt.
			key = "request:" + request.RequestID + ":" + key
		}
		identities[key] = struct{}{}
	}
	values := make([]string, 0, len(identities))
	for identity := range identities {
		values = append(values, identity)
	}
	sort.Strings(values)
	sum := sha256.Sum256([]byte(now.Format("2006-01-02") + "\n" + strings.Join(values, "\n")))
	return "batch-" + hex.EncodeToString(sum[:batchIdentityHashBytes])
}

// RequestID supplies a deterministic, unique-within-batch idempotency key.
func RequestID(batchID string, request protocol.WorkRequest) string {
	sum := sha256.Sum256([]byte(workIdentity(request)))
	return batchID + "-" + hex.EncodeToString(sum[:batchIdentityHashBytes])
}

func workIdentity(request protocol.WorkRequest) string {
	if ids := request.Identifiers; ids != nil {
		parts := make([]string, 0, 5)
		if ids.DOI != "" {
			parts = append(parts, "doi:"+ids.DOI)
		}
		if ids.PMID != "" {
			parts = append(parts, "pmid:"+ids.PMID)
		}
		if ids.ArXiv != "" {
			parts = append(parts, "arxiv:"+ids.ArXiv)
		}
		if ids.ISBN != "" {
			parts = append(parts, "isbn:"+ids.ISBN)
		}
		if ids.OpenAlex != "" {
			parts = append(parts, "openalex:"+ids.OpenAlex)
		}
		// A PMCID names the work only when nothing else does. Adding it beside
		// another identifier would change the batch and request ids an earlier
		// papio derived for the same record.
		if ids.PMCID != "" && len(parts) == 0 {
			parts = append(parts, "pmcid:"+ids.PMCID)
		}
		if len(parts) != 0 {
			sort.Strings(parts)
			return strings.Join(parts, "\n")
		}
	}
	return fmt.Sprintf("title:%s\nauthors:%s\nyear:%d", strings.TrimSpace(request.Title), strings.Join(request.Authors, "\x00"), request.Year)
}

func directory(dataDir string) string { return filepath.Join(dataDir, "batches") }

func path(dataDir, id string) string { return filepath.Join(directory(dataDir), id+".json") }

// Write persists a private manifest atomically.
func Write(dataDir string, manifest *Manifest) error {
	if manifest == nil || !generatedIDPattern.MatchString(manifest.ID) || manifest.SchemaVersion != SchemaVersion {
		return errors.New("invalid batch manifest")
	}
	if err := os.MkdirAll(directory(dataDir), 0o700); err != nil {
		return fmt.Errorf("creating batch manifest directory: %w", err)
	}
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding batch manifest: %w", err)
	}
	data = append(data, '\n')
	temporary, err := os.CreateTemp(directory(dataDir), ".manifest-*.tmp")
	if err != nil {
		return fmt.Errorf("creating batch manifest: %w", err)
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("protecting batch manifest: %w", err)
	}
	if _, err := temporary.Write(data); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("writing batch manifest: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("closing batch manifest: %w", err)
	}
	if err := ReplaceFile(temporaryPath, path(dataDir, manifest.ID)); err != nil {
		return fmt.Errorf("publishing batch manifest: %w", err)
	}
	return nil
}

// Load reads one exact batch ID, or the most recently created manifest for
// "latest". IDs are deliberately constrained before building a filesystem path.
func Load(dataDir, requested string) (*Manifest, error) {
	requested = strings.TrimSpace(requested)
	if requested == "latest" {
		var latest *Manifest
		err := eachManifest(dataDir, func(manifest *Manifest) error {
			if latest == nil || manifest.CreatedAt > latest.CreatedAt || (manifest.CreatedAt == latest.CreatedAt && manifest.ID > latest.ID) {
				latest = manifest
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if latest == nil {
			return nil, fmt.Errorf("no batch manifests found: %w", ErrManifestNotFound)
		}
		return latest, nil
	}
	if !readableIDPattern.MatchString(requested) {
		return nil, fmt.Errorf("%w %q", ErrInvalidBatchID, requested)
	}
	return loadPath(path(dataDir, requested))
}

func eachManifest(dataDir string, visit func(*Manifest) error) error {
	entries, err := os.ReadDir(directory(dataDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("listing batch manifests: %w", err)
	}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if entry.IsDir() || !ok || !readableIDPattern.MatchString(id) {
			continue
		}
		manifest, err := loadPath(path(dataDir, id))
		if err != nil {
			return err
		}
		if err := visit(manifest); err != nil {
			return err
		}
	}
	return nil
}

// JobsByLabel combines the file receipts used by batches and campaigns with
// the browser's database cohorts. A job may belong to more than one receipt.
func JobsByLabel(ctx context.Context, s *store.Store, dataDir, label string) (map[string]bool, error) {
	ids := make(map[string]bool)
	err := eachManifest(dataDir, func(m *Manifest) error {
		if m.Label == label {
			for _, item := range m.Works {
				if item.JobID != "" {
					ids[item.JobID] = true
				}
			}
		}
		return ctx.Err()
	})
	if err != nil {
		return nil, err
	}
	rows, err := s.DB().QueryContext(ctx, `
		SELECT m.job_id FROM acquisition_batch_members m
		JOIN acquisition_batches b ON b.id = m.batch_id
		WHERE b.source_label = ? AND m.job_id IS NOT NULL
		  AND m.submission_outcome IN ('submitted', 'joined')`, label)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids[id] = true
	}
	return ids, rows.Err()
}

func loadPath(manifestPath string) (*Manifest, error) {
	data, err := readReplaced(manifestPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w", ErrManifestNotFound)
		}
		return nil, fmt.Errorf("reading batch manifest: %w", err)
	}
	var manifest Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("decoding batch manifest: %w", err)
	}
	if manifest.SchemaVersion != SchemaVersion || !readableIDPattern.MatchString(manifest.ID) {
		return nil, errors.New("invalid batch manifest")
	}
	return &manifest, nil
}

func readReplaced(path string) ([]byte, error) {
	file, err := OpenReplaced(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(file)
}

// BuildReport joins manifest entries against current durable job rows, events,
// and open actions. It never treats a missing job as a daemon failure: reports
// must remain usable after local database cleanup.
func BuildReport(ctx context.Context, manifest *Manifest, jobs Jobs) (*Report, error) {
	if manifest == nil || jobs == nil {
		return nil, errors.New("batch report requires a manifest and job store")
	}
	actions, err := jobs.ListHumanActions(ctx, false)
	if err != nil {
		return nil, err
	}
	actionsByJob := make(map[string][]job.HumanAction, len(actions))
	for _, action := range actions {
		actionsByJob[action.JobID] = append(actionsByJob[action.JobID], action)
	}
	report := &Report{
		BatchID: manifest.ID, CreatedAt: manifest.CreatedAt, Label: manifest.Label, Collection: manifest.Collection,
		Summary: ReportSummary{Total: len(manifest.Works), Outcomes: map[string]int{}},
		Works:   make([]ReportWork, 0, len(manifest.Works)),
	}
	for _, manifestWork := range manifest.Works {
		item, err := buildWorkReport(ctx, manifestWork, jobs, actionsByJob[manifestWork.JobID])
		if err != nil {
			return nil, err
		}
		report.Works = append(report.Works, item)
		report.Summary.Outcomes[item.Outcome]++
		report.Summary.Add(item.Provenance, item.PrimaryReason())
	}
	return report, nil
}

func buildWorkReport(ctx context.Context, manifestWork ManifestWork, jobs Jobs, actions []job.HumanAction) (ReportWork, error) {
	item := ReportWork{RequestID: manifestWork.RequestID, JobID: manifestWork.JobID, Work: manifestWork.Work, Collection: manifestWork.Work.Collection}
	switch manifestWork.Status {
	case "skipped_owned":
		item.Outcome = OutcomeSkippedOwned
		return item, nil
	case "submission_failed":
		item.Outcome, item.FailureClass = OutcomeFailed, "submission"
		if manifestWork.InputLine != 0 {
			item.FailureClass, item.ErrorHint = "invalid_identifier", manifestWork.Error
		}
		return item, nil
	case "submitted", "existing_item_attached":
	default:
		return item, fmt.Errorf("unknown manifest work status %q", manifestWork.Status)
	}
	if manifestWork.JobID == "" {
		item.Outcome, item.FailureClass = OutcomeFailed, "missing_job"
		return item, nil
	}
	row, err := jobs.Get(ctx, manifestWork.JobID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			item.Outcome, item.FailureClass = OutcomeFailed, "missing_job"
			return item, nil
		}
		return item, err
	}
	if row == nil {
		item.Outcome, item.FailureClass = OutcomeFailed, "missing_job"
		return item, nil
	}
	if row.Policy.Collection != "" {
		item.Collection = row.Policy.Collection
	}
	if item.Provenance, err = JobProvenance(ctx, jobs, row); err != nil {
		return item, err
	}
	events, err := jobs.Events(ctx, row.ID)
	if err != nil {
		return item, err
	}
	if filing := latestCollectionFiling(events); filing.Status != "" {
		item.FilingStatus, item.FilingError = filing.Status, filing.Error
	}
	autoImport := latestAutoImport(events)
	switch row.State {
	case job.StateReady:
		switch {
		case autoImport.Status == "error":
			item.Outcome = OutcomeImportFailed
			item.ErrorClass, item.ErrorHint = autoImport.ErrorClass, autoImport.ErrorHint
		case manifestWork.Status == "existing_item_attached":
			item.Outcome = OutcomeExistingItemAttached
		case autoImport.Status == "applied" && autoImport.ParentKey != "" && autoImport.AttachmentKey != "":
			item.ParentKey, item.AttachmentKey = autoImport.ParentKey, autoImport.AttachmentKey
			if browserFetched(events) {
				item.Outcome = OutcomeBrowserFetchedThenImported
			} else {
				item.Outcome = OutcomeImported
			}
		case autoImport.Status == "no_op" || autoImport.Status == "duplicate":
			// The apply mutated nothing: the work already exists in the library,
			// deduplicated by the exports-ledger idempotency key. That is a
			// terminal success ("already in your library"), not in-progress.
			item.Outcome = OutcomeExistingItemAttached
			item.ParentKey = autoImport.ParentKey
		case autoImport.Status == "waiting":
			// The import waits for a closed Zotero desktop and spent no
			// attempt; it is neither failed nor unconfirmed.
			item.Outcome, item.Reason = OutcomeAcquired, "import_waiting_for_zotero"
		case autoImport.Status == "queued":
			item.Outcome, item.Reason = OutcomeAcquired, "import_queued"
			if autoImport.Reason == "citation_metadata_unavailable" {
				item.Reason = autoImport.Reason
				item.ErrorHint = autoImport.ErrorHint
			}
		case autoImport.Status == "skipped" || !row.Policy.AutoImport:
			// Acquisition succeeded and import was not requested (auto-import
			// off) or could not run (zotio not configured). The PDF is a
			// validated artifact: a terminal success, not in-progress work.
			item.Outcome, item.Reason = OutcomeAcquired, "import_skipped"
		default:
			// Ready is terminal for acquisition: the PDF is a validated
			// artifact. A missing auto-import outcome (a dropped event insert,
			// or the import-retry pass has not yet re-driven it) must not read
			// as perpetually in_progress; it settles as acquired and a later
			// successful import event supersedes it on the next report.
			item.Outcome, item.Reason = OutcomeAcquired, "import_unconfirmed"
		}
	case job.StateAwaitingHuman:
		item.Outcome, item.Reason = OutcomeAwaitingHuman, awaitingReason(actions)
	case job.StateImported:
		// The imported transition event carries the keys, so reports need no
		// exports-table access through the narrow Jobs interface.
		item.ParentKey, item.AttachmentKey = importedKeys(events)
		if browserFetched(events) {
			item.Outcome = OutcomeBrowserFetchedThenImported
		} else {
			item.Outcome = OutcomeImported
		}
	case job.StateNeedsReview:
		item.Outcome = OutcomeNeedsReview
	case job.StateFailed, job.StateUnavailable, job.StateCancelled:
		item.Outcome = OutcomeFailed
		item.FailureClass = row.TerminalReason
		if item.FailureClass == "" {
			item.FailureClass = row.State
		}
	default:
		item.Outcome, item.Reason = OutcomeInProgress, row.State
	}
	return item, nil
}

type autoImportDetail struct {
	Status        string
	Reason        string
	ParentKey     string
	AttachmentKey string
	ErrorClass    string
	ErrorHint     string
}

// latestAutoImport returns the most recent durable auto-import event. A later
// applied or duplicate event therefore supersedes an earlier failure.
func latestAutoImport(events []map[string]any) autoImportDetail {
	var latest autoImportDetail
	for _, event := range events {
		if stringField(event, "kind") != "zotio.auto_import" {
			continue
		}
		detail, _ := event["detail"].(map[string]any)
		latest = autoImportDetail{
			Status:        stringField(detail, "status"),
			Reason:        stringField(detail, "reason"),
			ParentKey:     stringField(detail, "parent_key"),
			AttachmentKey: stringField(detail, "attachment_key"),
		}
		if class := stringField(detail, "error_class"); zotio.IsErrorClass(class) {
			latest.ErrorClass = class
		}
		latest.ErrorHint = zotio.SanitizeErrorHint(stringField(detail, "error_hint"))
		if latest.Status == "queued" && latest.Reason == "citation_metadata_unavailable" {
			latest.ErrorHint = store.ActivityText("zotio.auto_import", detail)
		}
	}
	if latest.Status == "error" && latest.ErrorClass == "" {
		latest.ErrorClass = zotio.ErrorClassUnknown
	}
	return latest
}

type collectionFilingDetail struct {
	Status string
	Error  string
}

// latestCollectionFiling returns the most recent collection-filing outcome.
// Filing is best-effort and runs after a durable import, so a failure is
// reported ("file_failed") without altering the work's import outcome.
func latestCollectionFiling(events []map[string]any) collectionFilingDetail {
	var latest collectionFilingDetail
	for _, event := range events {
		if stringField(event, "kind") != "zotio.collection_filing" {
			continue
		}
		detail, _ := event["detail"].(map[string]any)
		switch stringField(detail, "status") {
		case "applied":
			latest = collectionFilingDetail{Status: "filed"}
		case "error":
			class := stringField(detail, "error_class")
			if !zotio.IsErrorClass(class) {
				class = zotio.ErrorClassUnknown
			}
			latest = collectionFilingDetail{Status: "file_failed", Error: class}
		}
	}
	return latest
}

func browserFetched(events []map[string]any) bool {
	for _, event := range events {
		switch stringField(event, "kind") {
		case "browser.download_complete":
			return true
		case "state.transition":
			detail, _ := event["detail"].(map[string]any)
			if source, _ := detail["source"].(string); source == "browser" {
				return true
			}
		}
	}
	return false
}

func awaitingReason(actions []job.HumanAction) string {
	for _, action := range actions {
		if action.Status != "open" {
			continue
		}
		switch action.Kind {
		case "terms_acceptance_required":
			return "terms"
		case "openurl_handoff":
			if !action.RequiresAuth && !job.IsLibKeyHandoff(action.Detail) {
				return "oa_browser"
			}
			return "institutional"
		}
	}
	return "institutional"
}

// importedKeys reads the Zotero item keys from the latest ready->imported
// transition event.
func importedKeys(events []map[string]any) (parentKey, attachmentKey string) {
	for i := len(events) - 1; i >= 0; i-- {
		event := events[i]
		if stringField(event, "kind") != "job.transition" {
			continue
		}
		detail, _ := event["detail"].(map[string]any)
		if stringField(detail, "to") != job.StateImported {
			continue
		}
		return stringField(detail, "parent_key"), stringField(detail, "attachment_key")
	}
	return "", ""
}

func stringField(value map[string]any, key string) string {
	result, _ := value[key].(string)
	return result
}

// Markdown renders a stable, compact agent-facing digest.
func Markdown(report *Report) string {
	if report == nil {
		return ""
	}
	var out strings.Builder
	fmt.Fprintf(&out, "# papio batch `%s`\n\n", report.BatchID)
	if report.Label != "" {
		fmt.Fprintf(&out, "Label: %s\n\n", report.Label)
	}
	fmt.Fprintf(&out, "%d works: %s.\n", report.Summary.Total, summaryLine(report.Summary.Outcomes))
	if lines := report.Summary.Lines(); len(lines) != 0 {
		fmt.Fprintf(&out, "\n- %s\n", strings.Join(lines, "\n- "))
	}
	var flow RetrievalFlow
	groups := make(map[string][]ReportWork)
	for _, item := range report.Works {
		flow.Add(item.Outcome, item.PrimaryReason(), item.AccessBasis)
		groups[item.Outcome] = append(groups[item.Outcome], item)
	}
	out.WriteString(flow.Markdown(0))
	for _, outcome := range []string{"imported", "browser_fetched_then_imported", "existing_item_attached", "acquired", "import_failed", "awaiting_human", "needs_review", "failed", "skipped_owned", "in_progress"} {
		items := groups[outcome]
		if len(items) == 0 {
			continue
		}
		fmt.Fprintf(&out, "\n## %s (%d)\n", markdownHeading(outcome), len(items))
		for _, item := range items {
			fmt.Fprintf(&out, "- %s", describe(item.Work))
			if item.JobID != "" {
				fmt.Fprintf(&out, " (`%s`)", item.JobID)
			}
			detail := markdownDetail(item)
			if detail != "" {
				fmt.Fprintf(&out, ": %s", detail)
			}
			out.WriteByte('\n')
		}
	}
	return out.String()
}

func summaryLine(outcomes map[string]int) string {
	parts := make([]string, 0, len(outcomes))
	for _, outcome := range []string{"imported", "browser_fetched_then_imported", "existing_item_attached", "acquired", "import_failed", "awaiting_human", "needs_review", "failed", "skipped_owned", "in_progress"} {
		if count := outcomes[outcome]; count != 0 {
			parts = append(parts, fmt.Sprintf("%d %s", count, outcome))
		}
	}
	return strings.Join(parts, ", ")
}

func markdownHeading(outcome string) string {
	words := strings.Fields(strings.ReplaceAll(outcome, "_", " "))
	for i, w := range words {
		words[i] = strings.ToUpper(w[:1]) + w[1:]
	}
	return strings.Join(words, " ")
}

func markdownDetail(item ReportWork) string {
	parts := make([]string, 0, 9)
	if item.Reason != "" {
		parts = append(parts, item.Reason)
	}
	if item.FailureClass != "" {
		parts = append(parts, item.FailureClass)
	}
	if item.ErrorClass != "" {
		parts = append(parts, item.ErrorClass)
	}
	if item.ErrorHint != "" {
		parts = append(parts, item.ErrorHint)
	}
	if item.ParentKey != "" {
		parts = append(parts, "parent `"+item.ParentKey+"`")
	}
	if item.AttachmentKey != "" {
		parts = append(parts, "attachment `"+item.AttachmentKey+"`")
	}
	if item.Collection != "" {
		parts = append(parts, "collection `"+item.Collection+"`")
	}
	if item.FilingStatus == "file_failed" {
		note := "collection filing failed"
		if item.FilingError != "" {
			note += " (" + item.FilingError + ")"
		}
		parts = append(parts, note)
	}
	if item.Source != "" {
		parts = append(parts, "source `"+item.Source+"`", "access `"+item.AccessBasis+"`", "provider `"+item.Provider+"`")
	}
	return strings.Join(parts, "; ")
}

// describe renders one work for the human-readable Markdown report. Its only
// caller is Markdown, whose only caller prints straight to the terminal
// (`papio batch report --markdown`), so the third-party title and identifiers
// it returns get the same control-byte stripping as the plain-text renderer's
// reportWorkDescription. Both are stored with TrimSpace only, so an OSC or CSI
// sequence in a manifest title would otherwise reach the operator's terminal
// through this flag while the sibling text path was hardened against it.
func describe(request protocol.WorkRequest) string {
	return store.StripTerminalControls(describeRaw(request))
}

func describeRaw(request protocol.WorkRequest) string {
	if request.Title != "" {
		return request.Title
	}
	if request.Identifiers != nil {
		for _, value := range []string{request.Identifiers.DOI, request.Identifiers.ArXiv, request.Identifiers.PMID, request.Identifiers.PMCID, request.Identifiers.ISBN, request.Identifiers.OpenAlex} {
			if value != "" {
				return value
			}
		}
	}
	return request.RequestID
}
