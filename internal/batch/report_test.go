// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package batch

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"papio/internal/job"
	"papio/internal/protocol"
)

type fakeJobs struct {
	rows       map[string]*job.Row
	events     map[string][]map[string]any
	actions    []job.HumanAction
	candidates map[string]*job.Candidate
}

func (f fakeJobs) Get(_ context.Context, id string) (*job.Row, error) { return f.rows[id], nil }
func (f fakeJobs) Events(_ context.Context, id string) ([]map[string]any, error) {
	return f.events[id], nil
}
func (f fakeJobs) ListHumanActions(_ context.Context, _ bool) ([]job.HumanAction, error) {
	return f.actions, nil
}

func (f fakeJobs) CandidateForArtifact(_ context.Context, id, _ string) (*job.Candidate, error) {
	return f.candidates[id], nil
}

func TestManifestWriteAndLoadPreservesBatchShape(t *testing.T) {
	requests := []protocol.WorkRequest{
		{SchemaVersion: protocol.WorkRequestSchemaVersion, Identifiers: &protocol.Identifiers{DOI: "10.1000/one"}},
		{SchemaVersion: protocol.WorkRequestSchemaVersion, Identifiers: &protocol.Identifiers{ArXiv: "2601.12345"}},
	}
	manifest := NewManifest(requests, "  literature review ", " Reading ", time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC))
	manifest.Works[0].JobID = "job_one"
	manifest.Works[1].Status = "skipped_owned"

	dataDir := t.TempDir()
	if err := Write(dataDir, manifest); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dataDir, "batches", manifest.ID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	// POSIX mode contract; Windows reports no group or other bits, and the data
	// directory's ACL is what keeps the manifest private there.
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("manifest mode = %v, want 0600", info.Mode().Perm())
	}
	raw, err := os.ReadFile(filepath.Join(dataDir, "batches", manifest.ID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var shape map[string]any
	if err := json.Unmarshal(raw, &shape); err != nil {
		t.Fatal(err)
	}
	works, ok := shape["works"].([]any)
	if !ok || shape["schema_version"] != SchemaVersion || len(works) != 2 {
		t.Fatalf("manifest JSON shape = %s", raw)
	}
	loaded, err := Load(dataDir, manifest.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.SchemaVersion != SchemaVersion || loaded.Label != "literature review" || loaded.Collection != "Reading" || len(loaded.Works) != 2 {
		t.Fatalf("manifest = %+v", loaded)
	}
	if loaded.Works[0].RequestID == "" || loaded.Works[0].JobID != "job_one" || loaded.Works[1].Status != "skipped_owned" {
		t.Fatalf("work records = %+v", loaded.Works)
	}
	if loaded.Works[0].RequestID == loaded.Works[1].RequestID {
		t.Fatalf("batch request IDs collided: %+v", loaded.Works)
	}
	if !strings.HasPrefix(loaded.Works[0].RequestID, loaded.ID+"-") || !strings.HasPrefix(loaded.Works[1].RequestID, loaded.ID+"-") {
		t.Fatalf("request IDs do not carry batch identity: %+v", loaded.Works)
	}
	latest, err := Load(dataDir, "latest")
	if err != nil || latest.ID != manifest.ID {
		t.Fatalf("latest = %+v, %v", latest, err)
	}
}

func TestWriteFailsEncodingBatchManifest(t *testing.T) {
	requests := []protocol.WorkRequest{
		{SchemaVersion: protocol.WorkRequestSchemaVersion, Identifiers: &protocol.Identifiers{DOI: "10.1000/one"}},
	}
	manifest := NewManifest(requests, "", "", time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC))
	nan := math.NaN()
	manifest.Works[0].Work.MaxCostUSD = &nan

	err := Write(t.TempDir(), manifest)
	if err == nil {
		t.Fatal("Write() = nil, want error")
	}
	if !strings.Contains(err.Error(), "encoding batch manifest:") {
		t.Fatalf("Write() error = %q, want encoding batch manifest context", err)
	}
}

func TestWriteFailsOnUnwritableManifestDestination(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission bits")
	}
	if runtime.GOOS == "windows" {
		t.Skip("a Windows directory's mode bits do not stop file creation inside it")
	}
	requests := []protocol.WorkRequest{
		{SchemaVersion: protocol.WorkRequestSchemaVersion, Identifiers: &protocol.Identifiers{DOI: "10.1000/one"}},
	}
	when := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)

	t.Run("creating batch manifest directory", func(t *testing.T) {
		manifest := NewManifest(requests, "", "", when)
		dataDir := t.TempDir()
		if err := os.Chmod(dataDir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dataDir, 0o700) })

		err := Write(dataDir, manifest)
		if err == nil {
			t.Fatal("Write() = nil, want error")
		}
		if !strings.Contains(err.Error(), "creating batch manifest directory:") {
			t.Fatalf("Write() error = %q, want creating batch manifest directory context", err)
		}
	})

	t.Run("creating batch manifest", func(t *testing.T) {
		manifest := NewManifest(requests, "", "", when)
		dataDir := t.TempDir()
		batchesDir := directory(dataDir)
		if err := os.MkdirAll(batchesDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(batchesDir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(batchesDir, 0o700) })

		err := Write(dataDir, manifest)
		if err == nil {
			t.Fatal("Write() = nil, want error")
		}
		if !strings.Contains(err.Error(), "creating batch manifest:") {
			t.Fatalf("Write() error = %q, want creating batch manifest context", err)
		}
	})

	t.Run("publishing batch manifest", func(t *testing.T) {
		manifest := NewManifest(requests, "", "", when)
		dataDir := t.TempDir()
		batchesDir := directory(dataDir)
		if err := os.MkdirAll(batchesDir, 0o700); err != nil {
			t.Fatal(err)
		}
		dest := path(dataDir, manifest.ID)
		if err := os.Mkdir(dest, 0o700); err != nil {
			t.Fatal(err)
		}

		err := Write(dataDir, manifest)
		if err == nil {
			t.Fatal("Write() = nil, want error")
		}
		if !strings.Contains(err.Error(), "publishing batch manifest:") {
			t.Fatalf("Write() error = %q, want publishing batch manifest context", err)
		}
		info, err := os.Stat(dest)
		if err != nil || !info.IsDir() {
			t.Fatalf("destination %s = %v, want existing directory unchanged", dest, err)
		}
		matches, err := filepath.Glob(filepath.Join(batchesDir, ".manifest-*.tmp"))
		if err != nil {
			t.Fatal(err)
		}
		if len(matches) != 0 {
			t.Fatalf("leftover temporary manifest files: %v", matches)
		}
	})
}

func TestLoadReadsLegacyManifestIDAndFindsLatest(t *testing.T) {
	const legacyID = "batch-deadbeef"
	manifest := &Manifest{
		SchemaVersion: SchemaVersion,
		ID:            legacyID,
		CreatedAt:     "2026-07-14T12:00:00Z",
		Works:         []ManifestWork{},
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dataDir, "batches"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "batches", legacyID+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}

	loaded, err := Load(dataDir, legacyID)
	if err != nil || loaded.ID != legacyID {
		t.Fatalf("Load(%q) = %+v, %v", legacyID, loaded, err)
	}
	latest, err := Load(dataDir, "latest")
	if err != nil || latest.ID != legacyID {
		t.Fatalf("Load(latest) = %+v, %v", latest, err)
	}
	if err := Write(dataDir, manifest); err == nil {
		t.Fatal("Write accepted a legacy manifest ID")
	}
}

func TestLibKeyAwaitingReasonIsInstitutional(t *testing.T) {
	actions := []job.HumanAction{{Kind: "openurl_handoff", Status: "open", Detail: job.LibKeyResolverDetail}}
	if got := awaitingReason(actions); got != "institutional" {
		t.Fatalf("library handoff classified as %q", got)
	}
}

func TestBuildReportClassifiesSeededJobsEventsAndActions(t *testing.T) {
	manifest := &Manifest{
		SchemaVersion: SchemaVersion, ID: "batch-deadbeef", CreatedAt: "2026-07-15T12:00:00Z", Label: "weekly", Collection: "Reading",
		Works: []ManifestWork{
			manifestWork("wr-import", "job-import", "submitted", "Imported paper"),
			manifestWork("wr-browser", "job-browser", "submitted", "Browser paper"),
			manifestWork("wr-institution", "job-institution", "submitted", "Institutional paper"),
			manifestWork("wr-oa", "job-oa", "submitted", "OA browser paper"),
			manifestWork("wr-terms", "job-terms", "submitted", "Terms paper"),
			manifestWork("wr-review", "job-review", "submitted", "Review paper"),
			manifestWork("wr-failed", "job-failed", "submitted", "Failed paper"),
			manifestWork("wr-owned", "", "skipped_owned", "Owned paper"),
			manifestWork("wr-attach", "job-attach", "existing_item_attached", "Attachment paper"),
		},
	}
	jobs := fakeJobs{
		rows: map[string]*job.Row{
			"job-import":      reportRow("job-import", job.StateReady, ""),
			"job-browser":     reportRow("job-browser", job.StateReady, ""),
			"job-institution": reportRow("job-institution", job.StateAwaitingHuman, ""),
			"job-oa":          reportRow("job-oa", job.StateAwaitingHuman, ""),
			"job-terms":       reportRow("job-terms", job.StateAwaitingHuman, ""),
			"job-review":      reportRow("job-review", job.StateNeedsReview, ""),
			"job-failed":      reportRow("job-failed", job.StateFailed, "network_exhausted"),
			"job-attach":      reportRow("job-attach", job.StateReady, ""),
		},
		events: map[string][]map[string]any{
			"job-import": {autoImportEvent("PA123", "AT456")},
			"job-browser": {
				{"kind": "browser.download_complete", "detail": map[string]any{}},
				autoImportEvent("PB123", "AB456"),
			},
			"job-attach": {autoImportEvent("PX123", "AX456")},
		},
		actions: []job.HumanAction{
			{JobID: "job-institution", Kind: "openurl_handoff", Status: "open", RequiresAuth: true, BlockedBy: "paywall", Detail: "institutional handoff"},
			{JobID: "job-oa", Kind: "openurl_handoff", Status: "open", RequiresAuth: false, BlockedBy: "anti_bot", Detail: "open-access fetch via browser\nhttps://example.test/paper.pdf"},
			{JobID: "job-terms", Kind: "terms_acceptance_required", Status: "open"},
		},
	}
	report, err := BuildReport(context.Background(), manifest, jobs)
	if err != nil {
		t.Fatal(err)
	}
	want := []struct{ outcome, reason, failure string }{
		{"imported", "", ""},
		{"browser_fetched_then_imported", "", ""},
		{"awaiting_human", "institutional", ""},
		{"awaiting_human", "oa_browser", ""},
		{"awaiting_human", "terms", ""},
		{"needs_review", "", ""},
		{"failed", "", "network_exhausted"},
		{"skipped_owned", "", ""},
		{"existing_item_attached", "", ""},
	}
	for i, expected := range want {
		got := report.Works[i]
		if got.Outcome != expected.outcome || got.Reason != expected.reason || got.FailureClass != expected.failure {
			t.Fatalf("work %d = %+v, want outcome=%s reason=%s failure=%s", i, got, expected.outcome, expected.reason, expected.failure)
		}
	}
	if got := report.Works[0]; got.ParentKey != "PA123" || got.AttachmentKey != "AT456" || got.Collection != "Reading" {
		t.Fatalf("import detail = %+v", got)
	}
	if report.Summary.Outcomes["awaiting_human"] != 3 || report.Summary.Outcomes["imported"] != 1 || report.Summary.Total != len(want) {
		t.Fatalf("summary = %+v", report.Summary)
	}
}

func importedTransitionEvent(parent, attachment string) map[string]any {
	return map[string]any{"kind": "job.transition", "detail": map[string]any{
		"from": job.StateReady, "to": job.StateImported, "parent_key": parent, "attachment_key": attachment,
	}}
}

func TestBuildReportClassifiesJobsInImportedState(t *testing.T) {
	// A job already in StateImported carries its Zotero keys on the latest
	// ready->imported transition, not on a zotio.auto_import event.
	manifest := &Manifest{
		SchemaVersion: SchemaVersion, ID: "batch-imported", CreatedAt: "2026-07-15T12:00:00Z", Collection: "Reading",
		Works: []ManifestWork{
			manifestWork("wr-direct", "job-direct", "submitted", "Direct import"),
			manifestWork("wr-browser-download", "job-browser-download", "submitted", "Browser download import"),
			manifestWork("wr-browser-source", "job-browser-source", "submitted", "Browser source import"),
			manifestWork("wr-reimport", "job-reimport", "submitted", "Re-imported paper"),
			manifestWork("wr-nokeys", "job-nokeys", "submitted", "Imported without keys"),
		},
	}
	jobs := fakeJobs{
		rows: map[string]*job.Row{
			"job-direct":           reportRow("job-direct", job.StateImported, ""),
			"job-browser-download": reportRow("job-browser-download", job.StateImported, ""),
			"job-browser-source":   reportRow("job-browser-source", job.StateImported, ""),
			"job-reimport":         reportRow("job-reimport", job.StateImported, ""),
			"job-nokeys":           reportRow("job-nokeys", job.StateImported, ""),
		},
		events: map[string][]map[string]any{
			"job-direct": {importedTransitionEvent("PD123", "AD456")},
			"job-browser-download": {
				{"kind": "browser.download_complete", "detail": map[string]any{}},
				importedTransitionEvent("PB123", "AB456"),
			},
			"job-browser-source": {
				{"kind": "state.transition", "detail": map[string]any{"source": "browser"}},
				importedTransitionEvent("PS123", "AS456"),
			},
			"job-reimport": {
				importedTransitionEvent("POLD1", "AOLD2"),
				{"kind": "zotio.auto_import", "detail": map[string]any{"status": "error", "error_class": "network"}},
				{"kind": "job.transition", "detail": map[string]any{"from": job.StateReady, "to": job.StateAwaitingHuman}},
				importedTransitionEvent("PNEW1", "ANEW2"),
				{"kind": "job.transition", "detail": map[string]any{"from": job.StateImported, "to": job.StateReady}},
			},
			"job-nokeys": {{"kind": "job.transition", "detail": map[string]any{"from": job.StateReady, "to": job.StateImported}}},
		},
	}
	report, err := BuildReport(context.Background(), manifest, jobs)
	if err != nil {
		t.Fatal(err)
	}
	want := []struct{ outcome, parent, attachment string }{
		{OutcomeImported, "PD123", "AD456"},
		{OutcomeBrowserFetchedThenImported, "PB123", "AB456"},
		{OutcomeBrowserFetchedThenImported, "PS123", "AS456"},
		{OutcomeImported, "PNEW1", "ANEW2"},
		{OutcomeImported, "", ""},
	}
	for i, expected := range want {
		got := report.Works[i]
		if got.Outcome != expected.outcome || got.ParentKey != expected.parent || got.AttachmentKey != expected.attachment || got.Collection != "Reading" {
			t.Fatalf("work %d = %+v, want outcome=%s parent=%s attachment=%s", i, got, expected.outcome, expected.parent, expected.attachment)
		}
	}
	if report.Summary.Outcomes[OutcomeImported] != 3 || report.Summary.Outcomes[OutcomeBrowserFetchedThenImported] != 2 || report.Summary.Outcomes[OutcomeInProgress] != 0 || report.Summary.Total != len(want) {
		t.Fatalf("summary = %+v", report.Summary)
	}
	if !report.Settled() {
		t.Fatalf("imported-state report is not settled: %+v", report.Summary)
	}
}

func TestMarkdownSeparatesRetrievalFromSubmissionAndImport(t *testing.T) {
	text := Markdown(&Report{Works: []ReportWork{
		{Outcome: OutcomeFailed, FailureClass: "invalid_identifier"},
		{Outcome: OutcomeFailed, FailureClass: "submission"},
		{Outcome: OutcomeFailed, FailureClass: "missing_job"},
		{Outcome: OutcomeInProgress, Reason: job.StateQueued},
		{Outcome: OutcomeFailed, FailureClass: string(job.TerminalReasonCancelledByUser)},
		{Outcome: OutcomeImportFailed, ErrorClass: "import_error", Provenance: Provenance{AccessBasis: "institutional"}},
		{Outcome: OutcomeNeedsReview},
	}})
	for _, want := range []string{
		"Records identified: 7", "Invalid records: 1", "Not started or missing a job: 3", "Cancelled: 1",
		"Retrieval attempted: 2", "Retrieved: 1 (1 institutional)", "Not retrieved: 0", "In progress or awaiting a decision: 1",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in retrieval flow:\n%s", want, text)
		}
	}
}

func TestMarkdownDigest(t *testing.T) {
	report := &Report{
		BatchID: "batch-deadbeef", Label: "weekly", Summary: ReportSummary{Total: 3, Outcomes: map[string]int{
			"imported": 1, "awaiting_human": 1, "failed": 1,
		}},
		Works: []ReportWork{
			{Outcome: "imported", JobID: "job-import", Work: protocol.WorkRequest{Title: "Imported"}, ParentKey: "PA123", AttachmentKey: "AT456", Collection: "Reading"},
			{Outcome: "awaiting_human", JobID: "job-human", Work: protocol.WorkRequest{Title: "Needs browser"}, Reason: "oa_browser"},
			{Outcome: "failed", JobID: "job-failed", Work: protocol.WorkRequest{Title: "Broken"}, FailureClass: "network_exhausted"},
		},
	}
	got := Markdown(report)
	for _, want := range []string{
		"3 works: 1 imported, 1 awaiting_human, 1 failed.",
		"Retrieval attempted: 3", "Retrieved: 1 (1 unknown)", "Not retrieved: 1 (1 network_exhausted)",
		"In progress or awaiting a decision: 1",
		"Imported (`job-import`): parent `PA123`; attachment `AT456`; collection `Reading`",
		"Needs browser (`job-human`): oa_browser", "Broken (`job-failed`): network_exhausted",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in Markdown:\n%s", want, got)
		}
	}
}

func TestBuildReportClassifiesLatestAutoImportOutcome(t *testing.T) {
	manifest := &Manifest{
		SchemaVersion: SchemaVersion,
		ID:            "batch-deadbeef",
		CreatedAt:     "2026-07-15T12:00:00Z",
		Works: []ManifestWork{
			manifestWork("wr-live-one", "e484422626", "submitted", "Failed auto import"),
			manifestWork("wr-live-two", "dddf9b73", "submitted", "Recovered auto import"),
			manifestWork("wr-missing-keys", "job-missing-keys", "submitted", "Incomplete applied result"),
			manifestWork("wr-duplicate", "job-duplicate", "submitted", "Duplicate import"),
		},
	}
	jobs := fakeJobs{
		rows: map[string]*job.Row{
			"e484422626":       reportRow("e484422626", job.StateReady, ""),
			"dddf9b73":         reportRow("dddf9b73", job.StateReady, ""),
			"job-missing-keys": reportRow("job-missing-keys", job.StateReady, ""),
			"job-duplicate":    reportRow("job-duplicate", job.StateReady, ""),
		},
		events: map[string][]map[string]any{
			"e484422626": {
				autoImportErrorEvent("zotero_field_validation", "unknown item field"),
			},
			"dddf9b73": {
				autoImportErrorEvent("network", "network connection failed"),
				autoImportEvent("PA123", "AT456"),
			},
			"job-missing-keys": {
				{"kind": "zotio.auto_import", "detail": map[string]any{"status": "applied", "parent_key": "PA123"}},
			},
			"job-duplicate": {
				autoImportErrorEvent("network", "network connection failed"),
				{"kind": "zotio.auto_import", "detail": map[string]any{"status": "duplicate", "parent_key": "PA123"}},
			},
		},
	}
	report, err := BuildReport(context.Background(), manifest, jobs)
	if err != nil {
		t.Fatal(err)
	}
	if got := report.Works[0]; got.Outcome != "import_failed" || got.ErrorClass != "zotero_field_validation" || got.ErrorHint != "unknown item field" {
		t.Fatalf("failed auto import = %+v", got)
	}
	if got := report.Works[1]; got.Outcome != "imported" || got.ParentKey != "PA123" || got.AttachmentKey != "AT456" {
		t.Fatalf("recovered auto import = %+v", got)
	}
	for _, index := range []int{2, 3} {
		if got := report.Works[index]; got.Outcome == "imported" || got.Outcome == "import_failed" {
			t.Fatalf("work %d falsely classified as imported failure = %+v", index, got)
		}
	}
	if report.Summary.Outcomes["import_failed"] != 1 {
		t.Fatalf("summary = %+v", report.Summary)
	}
}

func TestBuildReportClassifiesNoOpAsExistingItem(t *testing.T) {
	// A no_op auto-import means the work already exists in the library
	// (deduplicated by the exports ledger). It must report as a terminal
	// existing-item outcome, never as perpetually in-progress.
	manifest := &Manifest{
		SchemaVersion: SchemaVersion,
		ID:            "batch-noop",
		CreatedAt:     "2026-07-15T12:00:00Z",
		Works: []ManifestWork{
			manifestWork("wr-noop", "job-noop", "submitted", "Already in library"),
		},
	}
	jobs := fakeJobs{
		rows: map[string]*job.Row{
			"job-noop": reportRow("job-noop", job.StateReady, ""),
		},
		events: map[string][]map[string]any{
			"job-noop": {
				{"kind": "zotio.auto_import", "detail": map[string]any{"status": "no_op", "parent_key": "PA999"}},
			},
		},
	}
	report, err := BuildReport(context.Background(), manifest, jobs)
	if err != nil {
		t.Fatal(err)
	}
	if got := report.Works[0]; got.Outcome != OutcomeExistingItemAttached || got.ParentKey != "PA999" {
		t.Fatalf("no_op auto import = %+v, want existing_item_attached with parent PA999", got)
	}
	if report.Summary.Outcomes[OutcomeInProgress] != 0 {
		t.Fatalf("no_op misclassified as in_progress: %+v", report.Summary)
	}
}

func TestBuildReportReadyWithoutImportEventSettlesAcquired(t *testing.T) {
	// #4: RecordEvent errors in autoImportReady are best-effort, so a dropped
	// insert can leave a ready job with no auto_import event. Ready is terminal
	// for acquisition (the PDF is a validated artifact), so it must settle as
	// acquired, never perpetually in_progress.
	manifest := &Manifest{
		SchemaVersion: SchemaVersion, ID: "batch-acq", CreatedAt: "2026-07-15T12:00:00Z",
		Works: []ManifestWork{
			manifestWork("wr-dropped", "job-dropped", "submitted", "Import event dropped"),
			manifestWork("wr-skipped", "job-skipped", "submitted", "Zotio not configured"),
			manifestWork("wr-waiting", "job-waiting", "submitted", "Zotero desktop closed"),
			manifestWork("wr-queued", "job-queued", "submitted", "Zotero desktop opened"),
		},
	}
	autoImportRow := func(id string) *job.Row {
		return &job.Row{ID: id, State: job.StateReady, Policy: job.Policy{Collection: "Reading", AutoImport: true}}
	}
	jobs := fakeJobs{
		rows: map[string]*job.Row{"job-dropped": autoImportRow("job-dropped"), "job-skipped": autoImportRow("job-skipped"), "job-waiting": autoImportRow("job-waiting"), "job-queued": autoImportRow("job-queued")},
		events: map[string][]map[string]any{
			// job-dropped: no auto_import event at all (the insert was dropped).
			"job-skipped": {{"kind": "zotio.auto_import", "detail": map[string]any{"status": "skipped", "reason": "zotio_not_configured"}}},
			"job-waiting": {{"kind": "zotio.auto_import", "detail": map[string]any{"status": "waiting", "reason": "zotero_not_running"}}},
			"job-queued": {
				{"kind": "zotio.auto_import", "detail": map[string]any{"status": "waiting", "reason": "zotero_not_running"}},
				{"kind": "zotio.auto_import", "detail": map[string]any{"status": "queued", "reason": "zotero_ready"}},
			},
		},
	}
	report, err := BuildReport(context.Background(), manifest, jobs)
	if err != nil {
		t.Fatal(err)
	}
	if got := report.Works[0]; got.Outcome != OutcomeAcquired || got.Reason != "import_unconfirmed" {
		t.Fatalf("dropped-event ready job = %+v, want acquired/import_unconfirmed", got)
	}
	if got := report.Works[1]; got.Outcome != OutcomeAcquired || got.Reason != "import_skipped" {
		t.Fatalf("skipped ready job = %+v, want acquired/import_skipped", got)
	}
	// A wait for a closed Zotero is not an import failure.
	if got := report.Works[2]; got.Outcome != OutcomeAcquired || got.Reason != "import_waiting_for_zotero" {
		t.Fatalf("waiting ready job = %+v, want acquired/import_waiting_for_zotero", got)
	}
	// Zotero opened and the paper is queued behind the paced pass.
	if got := report.Works[3]; got.Outcome != OutcomeAcquired || got.Reason != "import_queued" {
		t.Fatalf("queued ready job = %+v, want acquired/import_queued", got)
	}
	if report.Summary.Outcomes[OutcomeInProgress] != 0 {
		t.Fatalf("ready job misclassified as in_progress: %+v", report.Summary)
	}
	if !report.Settled() {
		t.Fatal("acquired works must settle a batch wait")
	}
}

func TestMarkdownRendersImportFailedErrorClassAndHint(t *testing.T) {
	report := &Report{
		BatchID: "batch-deadbeef",
		Summary: ReportSummary{Total: 1, Outcomes: map[string]int{"import_failed": 1}},
		Works: []ReportWork{{
			Outcome: "import_failed", JobID: "e484422626", Work: protocol.WorkRequest{Title: "Failed import"},
			ErrorClass: "zotero_field_validation", ErrorHint: "unknown item field",
		}},
	}
	rendered := Markdown(report)
	for _, want := range []string{"## Import Failed (1)", "zotero_field_validation", "unknown item field"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("Markdown() missing %q:\\n%s", want, rendered)
		}
	}
}

func manifestWork(requestID, jobID, status, title string) ManifestWork {
	return ManifestWork{
		RequestID: requestID, JobID: jobID, Status: status,
		Work: protocol.WorkRequest{SchemaVersion: protocol.WorkRequestSchemaVersion, RequestID: requestID, Title: title, Authors: []string{"Ada"}, Year: 2026},
	}
}

func reportRow(id, state, terminalReason string) *job.Row {
	return &job.Row{ID: id, State: state, TerminalReason: terminalReason, Policy: job.Policy{Collection: "Reading"}}
}

func autoImportEvent(parent, attachment string) map[string]any {
	return map[string]any{"kind": "zotio.auto_import", "detail": map[string]any{"status": "applied", "parent_key": parent, "attachment_key": attachment}}
}

func autoImportErrorEvent(class, hint string) map[string]any {
	return map[string]any{
		"kind": "zotio.auto_import",
		"detail": map[string]any{
			"status": "error", "error_class": class, "error_hint": hint,
		},
	}
}

func collectionFilingEvent(status, class string) map[string]any {
	detail := map[string]any{"status": status, "collection": "Reading"}
	if class != "" {
		detail["error_class"] = class
	}
	return map[string]any{"kind": "zotio.collection_filing", "detail": detail}
}

func TestBuildReportSurfacesCollectionFilingOutcome(t *testing.T) {
	manifest := &Manifest{
		SchemaVersion: SchemaVersion, ID: "batch-deadbeef", CreatedAt: "2026-07-15T12:00:00Z", Collection: "Reading",
		Works: []ManifestWork{
			manifestWork("wr-filed", "job-filed", "submitted", "Filed paper"),
			manifestWork("wr-unfiled", "job-unfiled", "submitted", "Unfiled paper"),
		},
	}
	jobs := fakeJobs{
		rows: map[string]*job.Row{
			"job-filed":   reportRow("job-filed", job.StateReady, ""),
			"job-unfiled": reportRow("job-unfiled", job.StateReady, ""),
		},
		events: map[string][]map[string]any{
			"job-filed":   {autoImportEvent("PA1", "AT1"), collectionFilingEvent("applied", "")},
			"job-unfiled": {autoImportEvent("PB2", "AT2"), collectionFilingEvent("error", "zotero_field_validation")},
		},
	}
	report, err := BuildReport(context.Background(), manifest, jobs)
	if err != nil {
		t.Fatal(err)
	}
	filed, unfiled := report.Works[0], report.Works[1]
	if filed.Outcome != "imported" || filed.FilingStatus != "filed" || filed.FilingError != "" {
		t.Fatalf("filed work = %+v", filed)
	}
	if unfiled.Outcome != "imported" || unfiled.FilingStatus != "file_failed" || unfiled.FilingError != "zotero_field_validation" {
		t.Fatalf("unfiled work = %+v", unfiled)
	}
	rendered := Markdown(report)
	if !strings.Contains(rendered, "collection filing failed (zotero_field_validation)") {
		t.Fatalf("markdown missing filing failure note:\n%s", rendered)
	}
	if strings.Count(rendered, "collection filing failed") != 1 {
		t.Fatalf("filed work must not carry a failure note:\n%s", rendered)
	}
}

// Settled is the single source of truth for batch-wait completion: it settles
// only on canonical terminal outcomes emitted by buildWorkReport. A legacy or
// unknown token must NOT settle (regression for the stale hand-maintained list
// that treated legacy spellings like "browser_imported" as settled).
func TestReportSettledUsesCanonicalTerminalOutcomes(t *testing.T) {
	terminal := []string{
		OutcomeImported, OutcomeBrowserFetchedThenImported, OutcomeImportFailed,
		OutcomeExistingItemAttached, OutcomeAwaitingHuman, OutcomeNeedsReview,
		OutcomeFailed, OutcomeSkippedOwned,
	}
	for _, outcome := range terminal {
		report := &Report{Works: []ReportWork{{Outcome: outcome}}}
		if !report.Settled() {
			t.Fatalf("outcome %q should settle", outcome)
		}
	}
	nonTerminal := []string{OutcomeInProgress, "browser_imported", "browser-imported", "skipped", "existing-item attached", ""}
	for _, outcome := range nonTerminal {
		report := &Report{Works: []ReportWork{{Outcome: outcome}}}
		if report.Settled() {
			t.Fatalf("outcome %q must not settle", outcome)
		}
	}
	// A report settles only when every work is terminal.
	mixed := &Report{Works: []ReportWork{{Outcome: OutcomeImported}, {Outcome: OutcomeInProgress}}}
	if mixed.Settled() {
		t.Fatal("a report with an in-progress work must not settle")
	}
	if !(&Report{}).Settled() {
		t.Fatal("an empty report settles vacuously")
	}
}

func TestBatchReportRendersCitationMetadataWaitAndRetryTime(t *testing.T) {
	const retryAt = "2026-10-26T13:00:00.000000000Z"
	manifest := &Manifest{
		SchemaVersion: SchemaVersion, ID: "batch-metadata", CreatedAt: "2026-10-26T12:00:00Z",
		Works: []ManifestWork{manifestWork("wr-metadata", "job-metadata", "submitted", "Metadata outage")},
	}
	jobs := fakeJobs{
		rows: map[string]*job.Row{"job-metadata": {ID: "job-metadata", State: job.StateReady, Policy: job.Policy{AutoImport: true}}},
		events: map[string][]map[string]any{"job-metadata": {
			{"kind": "zotio.auto_import", "detail": map[string]any{"status": "queued", "reason": "citation_metadata_unavailable", "retry_at": retryAt}},
		}},
	}
	report, err := BuildReport(context.Background(), manifest, jobs)
	if err != nil {
		t.Fatal(err)
	}
	if item := report.Works[0]; item.Outcome != OutcomeAcquired || item.Reason != "citation_metadata_unavailable" {
		t.Fatalf("metadata outcome = %+v", item)
	}
	text := Markdown(report)
	if !strings.Contains(text, "citation metadata (source unavailable)") || !strings.Contains(text, retryAt) || strings.Contains(text, "Zotero desktop is ready") {
		t.Fatalf("batch report did not describe the metadata wait: %s", text)
	}
}
