// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"papio/internal/app"
	"papio/internal/bootstrap"
	"papio/internal/discovery"
	"papio/internal/protocol"
	"papio/internal/watch"
	"papio/internal/zotio"
)

// stubWatchBackend stands in for every dependency watch.Runner composes. The
// runner is a concrete struct, not an interface, so a handler-level failure
// test builds a real runner over the test's own store and swaps only the
// backends. Search is the first dependency a discovery run reaches, so its
// error is what the handler must classify; Lookup and Submitter exist to get
// past the runner's "dependencies are not configured" guard.
type stubWatchBackend struct {
	searchErr error
}

func (s stubWatchBackend) Search(context.Context, discovery.SearchParams) ([]discovery.DiscoveredWork, error) {
	return nil, s.searchErr
}

func (s stubWatchBackend) LookupWorks(context.Context, zotio.LookupWorksRequest) (*zotio.LookupWorksResult, error) {
	return &zotio.LookupWorksResult{}, nil
}

func (s stubWatchBackend) SubmitWithAutoImport(context.Context, protocol.WorkRequest, *bool) (string, error) {
	return "", errors.New("stub submitter must not be reached")
}

func (s stubWatchBackend) SubmitOnceWithAutoImport(context.Context, protocol.WorkRequest, *bool) (string, error) {
	return "", errors.New("stub submitter must not be reached")
}

// watchRunnerFixture returns a system whose WatchRunner is a real runner over
// the test's store with stubbed backends, plus one discovery watch to address.
func watchRunnerFixture(t *testing.T, searchErr error) (system *bootstrap.System, watchID int64) {
	t.Helper()
	sys := testSystem(t)
	created, err := sys.Watches.Create(context.Background(), watch.CreateInput{
		Query: "handler coverage", CadenceHours: 24, PerRunCap: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	backend := stubWatchBackend{searchErr: searchErr}
	sys.WatchRunner = &watch.Runner{
		Store:     sys.Watches,
		Discovery: backend,
		Lookup:    backend,
		Submitter: backend,
		DataDir:   sys.Config.DataDir,
	}
	return sys, created.ID
}

// TestWatchRunHandlerReportsInternalForBackendFailure pins watch.run's error
// taxonomy. A watch execution failure is never a routine 'not found': the
// handler routes through watchFailure, so even a missing watch row — whose
// underlying error IS sql.ErrNoRows — must surface as internal with the watch
// error class, not as the not_found the generic failure helper would produce.
func TestWatchRunHandlerReportsInternalForBackendFailure(t *testing.T) {
	system, watchID := watchRunnerFixture(t, errors.New("fixture discovery backend refused the request"))
	router := Router(system)

	for _, tc := range []struct {
		name    string
		id      int64
		message string
	}{
		{name: "backend failure", id: watchID, message: "watch execution failed"},
		{name: "missing watch row", id: watchID + 10_000, message: "watch 10001 not found; run `papio watch list` to see watch ids"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rpcErr := callMethod(t, router, "watch.run", map[string]any{"id": tc.id}, nil)
			if rpcErr == nil || rpcErr.Code != "internal" || rpcErr.Message != tc.message {
				t.Fatalf("watch.run = %#v, want internal/%q", rpcErr, tc.message)
			}
			if rpcErr.Detail == nil || rpcErr.Detail.ErrorClass != "watch_execution_failed" {
				t.Fatalf("watch.run detail = %#v, want watch_execution_failed class", rpcErr.Detail)
			}
		})
	}

	for _, params := range []map[string]any{
		{},
		{"id": 0},
		{"id": -1},
		{"id": watchID, "unexpected": true},
		{"id": "not-a-number"},
	} {
		if rpcErr := callMethod(t, router, "watch.run", params, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
			t.Fatalf("watch.run %v = %#v, want invalid_argument", params, rpcErr)
		}
	}

	// A daemon without a runner cannot answer at all, and that is a
	// precondition rather than a bad request or an execution failure.
	system.WatchRunner = nil
	if rpcErr := callMethod(t, router, "watch.run", map[string]any{"id": watchID}, nil); rpcErr == nil || rpcErr.Code != "precondition_failed" {
		t.Fatalf("watch.run without runner = %#v, want precondition_failed", rpcErr)
	}
}

// TestWatchDigestClearHandlerRejectsBadIDAndMissingRunner covers
// watch.digest_clear end to end: the parameter gate, the runner precondition,
// and the count it reports for a digest it really consumed.
func TestWatchDigestClearHandlerRejectsBadIDAndMissingRunner(t *testing.T) {
	system, watchID := watchRunnerFixture(t, errors.New("fixture discovery backend refused the request"))
	router := Router(system)

	for _, params := range []map[string]any{
		{},
		{"id": 0},
		{"id": -3},
		{"id": watchID, "keys": []string{"10.1000/one"}}, // digest_clear takes no keys
		{"id": "not-a-number"},
	} {
		if rpcErr := callMethod(t, router, "watch.digest_clear", params, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
			t.Fatalf("watch.digest_clear %v = %#v, want invalid_argument", params, rpcErr)
		}
	}

	recorded, err := system.Watches.RecordDigest(context.Background(), watchID, time.Now(), []watch.DigestEntry{
		{WorkKey: "10.1000/clear-one", Title: "Clear One", DOI: "10.1000/clear-one", Abstract: "Context"},
		{WorkKey: "10.1000/clear-two", Title: "Clear Two", DOI: "10.1000/clear-two", Abstract: "Context"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if recorded != 2 {
		t.Fatalf("recorded digest entries = %d, want 2", recorded)
	}

	var cleared WatchDigestClearResult
	if rpcErr := callMethod(t, router, "watch.digest_clear", map[string]any{"id": watchID}, &cleared); rpcErr != nil {
		t.Fatalf("watch.digest_clear = %#v", rpcErr)
	}
	if cleared.Cleared != recorded {
		t.Fatalf("cleared = %d, want %d", cleared.Cleared, recorded)
	}
	// Clearing is a consume, not a query: a second call finds nothing left and
	// still succeeds rather than reporting a missing digest.
	var again WatchDigestClearResult
	if rpcErr := callMethod(t, router, "watch.digest_clear", map[string]any{"id": watchID}, &again); rpcErr != nil {
		t.Fatalf("second watch.digest_clear = %#v", rpcErr)
	}
	if again.Cleared != 0 {
		t.Fatalf("second clear = %d, want 0", again.Cleared)
	}

	system.WatchRunner = nil
	if rpcErr := callMethod(t, router, "watch.digest_clear", map[string]any{"id": watchID}, nil); rpcErr == nil || rpcErr.Code != "precondition_failed" {
		t.Fatalf("watch.digest_clear without runner = %#v, want precondition_failed", rpcErr)
	}
}

// TestWatchResumeHandlerRequiresRecoveryRun drives the disable-repair-resume
// procedure through the router: five failed runs disable the watch, resume
// refuses until a forced run succeeds, and then restores the same watch.
func TestWatchResumeHandlerRequiresRecoveryRun(t *testing.T) {
	system, watchID := watchRunnerFixture(t, errors.New("fixture discovery backend refused the request"))
	router := Router(system)

	for _, params := range []map[string]any{
		{},
		{"id": 0},
		{"id": -2},
		{"id": watchID, "force": true},
		{"id": "not-a-number"},
	} {
		if rpcErr := callMethod(t, router, "watch.resume", params, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
			t.Fatalf("watch.resume %v = %#v, want invalid_argument", params, rpcErr)
		}
	}
	if rpcErr := callMethod(t, router, "watch.resume", map[string]any{"id": watchID + 10_000}, nil); rpcErr == nil || rpcErr.Code != "not_found" {
		t.Fatalf("watch.resume(missing) = %#v, want not_found", rpcErr)
	}
	rpcErr := callMethod(t, router, "watch.resume", map[string]any{"id": watchID}, nil)
	if rpcErr == nil || rpcErr.Code != "precondition_failed" || rpcErr.Detail == nil || rpcErr.Detail.ErrorClass != WatchResumeNotDisabledClass {
		t.Fatalf("watch.resume(enabled) = %#v, want precondition_failed/%s", rpcErr, WatchResumeNotDisabledClass)
	}

	for attempt := 1; attempt <= watch.DisableAfterFailures; attempt++ {
		if rpcErr := callMethod(t, router, "watch.run", map[string]any{"id": watchID}, nil); rpcErr == nil {
			t.Fatalf("watch.run attempt %d succeeded against a failing backend", attempt)
		}
	}
	disabled, err := system.Watches.Get(context.Background(), watchID)
	if err != nil {
		t.Fatal(err)
	}
	if disabled.Enabled {
		t.Fatalf("watch after %d failures = %+v, want disabled", watch.DisableAfterFailures, disabled)
	}
	rpcErr = callMethod(t, router, "watch.resume", map[string]any{"id": watchID}, nil)
	if rpcErr == nil || rpcErr.Code != "precondition_failed" || rpcErr.Detail == nil || rpcErr.Detail.ErrorClass != WatchResumeRecoveryNeededClass {
		t.Fatalf("watch.resume(before recovery) = %#v, want precondition_failed/%s", rpcErr, WatchResumeRecoveryNeededClass)
	}

	system.WatchRunner.Discovery = stubWatchBackend{}
	if rpcErr := callMethod(t, router, "watch.run", map[string]any{"id": watchID}, nil); rpcErr != nil {
		t.Fatalf("forced recovery watch.run = %#v", rpcErr)
	}
	var resumed watch.Watch
	if rpcErr := callMethod(t, router, "watch.resume", map[string]any{"id": watchID}, &resumed); rpcErr != nil {
		t.Fatalf("watch.resume(after recovery) = %#v", rpcErr)
	}
	if resumed.ID != watchID || !resumed.Enabled || resumed.ConsecutiveFailures != 0 {
		t.Fatalf("resumed watch = %+v, want watch %d enabled with no failures", resumed, watchID)
	}

	system.Watches = nil
	if rpcErr := callMethod(t, router, "watch.resume", map[string]any{"id": watchID}, nil); rpcErr == nil || rpcErr.Code != "precondition_failed" {
		t.Fatalf("watch.resume without store = %#v, want precondition_failed", rpcErr)
	}
}

// TestBrowserDevReloadHandlerRejectsUnknownFieldAndMissingHolder covers the
// only two answers browser.dev_reload can give without a live extension
// attached to the bridge. A latched reload needs a session that completed the
// bridge handshake and reports a dev-capable extension version, which no
// in-process test fixture can stand up, so success is deliberately untested
// here and belongs to internal/browser's own bridge tests.
func TestBrowserDevReloadHandlerRejectsUnknownFieldAndMissingHolder(t *testing.T) {
	router := Router(testSystem(t))

	// Only session_id is accepted; an invented field is refused
	// rather than ignored: a caller must never believe an unknown selector
	// scoped a reload to the intended session.
	if rpcErr := callMethod(t, router, "browser.dev_reload", map[string]any{"unexpected": true}, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
		t.Fatalf("browser.dev_reload with unknown field = %#v, want invalid_argument", rpcErr)
	}

	rpcErr := callMethod(t, router, "browser.dev_reload", map[string]any{}, nil)
	if rpcErr == nil || rpcErr.Code != "invalid_argument" {
		t.Fatalf("browser.dev_reload without holder = %#v, want invalid_argument", rpcErr)
	}
	if rpcErr.Message != "no browser session holds the bridge" {
		t.Fatalf("browser.dev_reload message = %q, want the bridge-holder refusal", rpcErr.Message)
	}
}

// TestExportBundleV2ReturnsPopulatedBundleAndWritesFile pins the one thing
// bundle.export_v2 exists for: the same export bundle.export performs, with the
// document returned inline. The written file is asserted too, because the file
// at Path — not the response body — is the canonical record either way.
func TestExportBundleV2ReturnsPopulatedBundleAndWritesFile(t *testing.T) {
	system, jobID, art := readyBundleSystem(t)
	router := Router(system)
	output := t.TempDir()

	for _, params := range []map[string]any{
		{},
		{"job_id": jobID},
		{"output_dir": output},
		{"job_id": "", "output_dir": output},
		{"job_id": jobID, "output_dir": output, "unexpected": true},
	} {
		if rpcErr := callMethod(t, router, "bundle.export_v2", params, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
			t.Fatalf("bundle.export_v2 %v = %#v, want invalid_argument", params, rpcErr)
		}
	}

	if rpcErr := callMethod(t, router, "bundle.export_v2", map[string]any{
		"job_id": "job-does-not-exist", "output_dir": output,
	}, nil); rpcErr == nil || rpcErr.Code != "not_found" {
		t.Fatalf("bundle.export_v2 for unknown job = %#v, want not_found", rpcErr)
	}

	var result BundleResult
	if rpcErr := callMethod(t, router, "bundle.export_v2", map[string]any{
		"job_id": jobID, "output_dir": output,
	}, &result); rpcErr != nil {
		t.Fatalf("bundle.export_v2 = %#v", rpcErr)
	}
	if want := filepath.Join(output, "bundle.json"); result.Path != want {
		t.Fatalf("path = %q, want %q", result.Path, want)
	}
	if result.Bundle == nil {
		t.Fatal("bundle.export_v2 returned a nil bundle body; the populated body is the whole reason this method exists")
	}
	if result.Bundle.JobID != jobID || result.Bundle.SchemaVersion == "" || result.Bundle.ProvenanceDigest == "" {
		t.Fatalf("bundle body = %+v", result.Bundle)
	}
	if result.Bundle.Artifact.SHA256 != art.SHA256 || result.Bundle.Artifact.SizeBytes != art.SizeBytes {
		t.Fatalf("bundle artifact = %+v, want sha %s size %d", result.Bundle.Artifact, art.SHA256, art.SizeBytes)
	}
	if result.Bundle.Validation.Identity != "pass" {
		t.Fatalf("bundle validation = %+v, want a passing identity", result.Bundle.Validation)
	}

	// The response is only a convenience; the export must exist on disk, and
	// the artifact it names must be there beside it.
	written, err := os.ReadFile(result.Path)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := protocol.DecodeAcquisitionBundle(written)
	if err != nil {
		t.Fatalf("written bundle.json does not decode: %v", err)
	}
	if decoded.JobID != result.Bundle.JobID || decoded.ProvenanceDigest != result.Bundle.ProvenanceDigest {
		t.Fatalf("written document %+v disagrees with the returned body %+v", decoded, result.Bundle)
	}
	artifactPath := filepath.Join(output, filepath.FromSlash(decoded.Artifact.Path))
	info, err := os.Stat(artifactPath)
	if err != nil {
		t.Fatalf("exported artifact missing: %v", err)
	}
	if info.Size() != decoded.Artifact.SizeBytes {
		t.Fatalf("exported artifact size = %d, want %d", info.Size(), decoded.Artifact.SizeBytes)
	}

	// bundle.export is the same export without the body, and that difference is
	// a wire contract: an older CLI decodes results with unknown fields
	// refused, so v1 must keep answering with a nil bundle.
	var v1 BundleResult
	if rpcErr := callMethod(t, router, "bundle.export", map[string]any{
		"job_id": jobID, "output_dir": t.TempDir(),
	}, &v1); rpcErr != nil {
		t.Fatalf("bundle.export = %#v", rpcErr)
	}
	if v1.Bundle != nil {
		t.Fatalf("bundle.export returned a body: %+v", v1.Bundle)
	}
}

// TestWatchRemoveV2RefusesPendingDigestAtomically covers watch.remove_v2 end
// to end: the parameter gate, the missing-watch mapping, the structured
// refusal when pending digest works exist without discard_digest (the watch
// stays), and removal with discard or an empty digest.
func TestWatchRemoveV2RefusesPendingDigestAtomically(t *testing.T) {
	system := testSystem(t)
	router := Router(system)
	created, err := system.Watches.Create(context.Background(), watch.CreateInput{
		Query: "remove v2 coverage", CadenceHours: 24, PerRunCap: 5,
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, params := range []map[string]any{
		{},
		{"id": 0},
		{"id": -1},
		{"id": created.ID, "discard_digest": "yes"},
		{"id": created.ID, "unexpected": true},
		{"id": "not-a-number"},
	} {
		if rpcErr := callMethod(t, router, "watch.remove_v2", params, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
			t.Fatalf("watch.remove_v2 %v = %#v, want invalid_argument", params, rpcErr)
		}
	}
	var missing WatchRemoveResult
	if rpcErr := callMethod(t, router, "watch.remove_v2", map[string]any{"id": created.ID + 4242}, &missing); rpcErr == nil || rpcErr.Code != "not_found" {
		t.Fatalf("watch.remove_v2 missing watch = %#v, want not_found", rpcErr)
	}

	if _, err := system.Watches.RecordDigest(context.Background(), created.ID, time.Now(), []watch.DigestEntry{
		{WorkKey: "10.1000/remove-v2-one", Title: "Remove V2 One", DOI: "10.1000/remove-v2-one"},
	}); err != nil {
		t.Fatal(err)
	}
	var refused WatchRemoveResult
	rpcErr := callMethod(t, router, "watch.remove_v2", map[string]any{"id": created.ID}, &refused)
	if rpcErr == nil || rpcErr.Code != "precondition_failed" {
		t.Fatalf("watch.remove_v2 with pending digest = %#v, want precondition_failed", rpcErr)
	}
	if rpcErr.Detail == nil || rpcErr.Detail.ErrorClass != WatchRemoveDigestPendingClass {
		t.Fatalf("watch.remove_v2 detail = %#v, want %s class", rpcErr.Detail, WatchRemoveDigestPendingClass)
	}
	if _, err := system.Watches.Get(context.Background(), created.ID); err != nil {
		t.Fatalf("refused remove deleted the watch: %v", err)
	}

	var removed WatchRemoveResult
	if rpcErr := callMethod(t, router, "watch.remove_v2", map[string]any{"id": created.ID, "discard_digest": true}, &removed); rpcErr != nil {
		t.Fatalf("watch.remove_v2 with discard = %#v", rpcErr)
	}
	if !removed.Removed || removed.ID != created.ID {
		t.Fatalf("removed = %+v, want the watch id marked removed", removed)
	}
}

func TestWatchEditAndBackfillReportInputMistakesAsInvalidArgument(t *testing.T) {
	system := testSystem(t)
	created, err := system.Watches.Create(context.Background(), watch.CreateInput{Query: "edit coverage", CadenceHours: 24, PerRunCap: 5})
	if err != nil {
		t.Fatal(err)
	}
	router := Router(system)
	two, ninetynine, year2025, year2020 := 2, 99, 2025, 2020
	for _, tc := range []struct {
		name   string
		method string
		params any
		code   string
		want   string
	}{
		{name: "no setting", method: "watch.edit_v1", params: watch.EditInput{ID: created.ID}, code: "invalid_argument", want: "--limit-per-run"},
		{name: "cap range", method: "watch.edit_v1", params: watch.EditInput{ID: created.ID, PerRunCap: &ninetynine}, code: "invalid_argument", want: "--limit-per-run must be 1-"},
		{name: "year order", method: "watch.edit_v1", params: watch.EditInput{ID: created.ID, YearFrom: &year2025, YearTo: &year2020}, code: "invalid_argument", want: "--year-from cannot exceed --year-to"},
		{name: "missing watch", method: "watch.edit_v1", params: watch.EditInput{ID: created.ID + 100, PerRunCap: &two}, code: "not_found", want: "watch 101 not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rpcErr := callMethod(t, router, tc.method, tc.params, nil)
			if rpcErr == nil || rpcErr.Code != tc.code || !strings.Contains(rpcErr.Message, tc.want) {
				t.Fatalf("%s = %#v, want %s containing %q", tc.method, rpcErr, tc.code, tc.want)
			}
		})
	}
}

func TestWatchSubmissionFailuresKeepCountsAndHideUnsafeCauses(t *testing.T) {
	leak := errors.New("job: create request: SQL logic error: no such table: secrets (1)")
	safe := &app.InvalidRequestError{Err: errors.New(`unknown resolver "x" (configured profiles: a)`)}
	for _, tc := range []struct {
		name  string
		cause error
		want  string
	}{
		{name: "safe", cause: safe, want: `all 5 watch submissions failed: unknown resolver "x" (configured profiles: a)`},
		{name: "store error", cause: leak, want: "all 5 watch submissions failed; see the daemon log for the cause"},
	} {
		t.Run("run "+tc.name, func(t *testing.T) {
			_, rpcErr := watchFailure(&watch.AllSubmissionsFailedError{Count: 5, Cause: tc.cause})
			if rpcErr == nil || rpcErr.Code != "internal" || rpcErr.Message != tc.want {
				t.Fatalf("watchFailure() = %#v, want message %q", rpcErr, tc.want)
			}
			if rpcErr.Detail == nil || rpcErr.Detail.ErrorHint != "" {
				t.Fatalf("detail = %#v, want no hint repeating the message", rpcErr.Detail)
			}
		})
	}
	if got := partialDigestMessage(&watch.DigestPartialError{Queued: 1, Total: 2, Cause: leak}); strings.Contains(got, "SQL") || !strings.Contains(got, "queued 1 of 2 digest works before failing; see the daemon log for the cause") {
		t.Fatalf("partialDigestMessage() = %q", got)
	}
	if got := partialDigestMessage(&watch.DigestPartialError{Queued: 0, Total: 2, Cause: safe}); got != `no digest works were queued: unknown resolver "x" (configured profiles: a)` {
		t.Fatalf("partialDigestMessage(safe) = %q", got)
	}
}

func TestSubmitNamesWhyTheRequestWasRefused(t *testing.T) {
	router := Router(testSystem(t))
	request := protocol.WorkRequest{
		SchemaVersion: protocol.WorkRequestSchemaVersion, RequestID: "request_api_resolver_01",
		Identifiers: &protocol.Identifiers{DOI: "10.1000/submit-message"}, Resolver: "instutute",
	}
	rpcErr := callMethod(t, router, "acquire.submit_v2", map[string]any{"request": request}, nil)
	if rpcErr == nil || rpcErr.Code != "invalid_argument" || !strings.Contains(rpcErr.Message, `unknown resolver "instutute"`) {
		t.Fatalf("acquire.submit_v2 = %#v, want invalid_argument naming the unknown resolver", rpcErr)
	}
}

// TestSubmitOnceSharesTheSubmitErrorContract pins the submit-once path to the
// same caller-facing codes as submit_v2: a bad resolver is invalid_argument
// with the actionable message, and the route stays internal-free.
func TestSubmitOnceSharesTheSubmitErrorContract(t *testing.T) {
	router := Router(testSystem(t))
	request := protocol.WorkRequest{
		SchemaVersion: protocol.WorkRequestSchemaVersion, RequestID: "request_api_once_bad_resolver_01",
		Identifiers: &protocol.Identifiers{DOI: "10.1000/submit-once-message"}, Resolver: "instutute",
	}
	rpcErr := callMethod(t, router, "acquire.submit_once_v1", map[string]any{"request": request}, nil)
	if rpcErr == nil || rpcErr.Code != "invalid_argument" || !strings.Contains(rpcErr.Message, `unknown resolver "instutute"`) {
		t.Fatalf("acquire.submit_once_v1 = %#v, want invalid_argument naming the unknown resolver", rpcErr)
	}
}

// TestSubmitOnceReportsRefusalsAsConflicts pins the once-only conflict code:
// replaying a durable request with changed work is a caller conflict, not a
// daemon internal, and the message names the clash instead of hiding it.
func TestSubmitOnceReportsRefusalsAsConflicts(t *testing.T) {
	system := testSystem(t)
	router := Router(system)
	first := protocol.WorkRequest{
		SchemaVersion: protocol.WorkRequestSchemaVersion, RequestID: "request_api_once_conflict_01",
		Identifiers: &protocol.Identifiers{DOI: "10.1000/submit-once-conflict"},
	}
	var out map[string]string
	if rpcErr := callMethod(t, router, "acquire.submit_once_v1", map[string]any{"request": first}, &out); rpcErr != nil {
		t.Fatalf("first submit_once_v1 = %#v", rpcErr)
	}
	changed := first
	changed.Identifiers = &protocol.Identifiers{DOI: "10.1000/submit-once-other"}
	rpcErr := callMethod(t, router, "acquire.submit_once_v1", map[string]any{"request": changed}, nil)
	if rpcErr == nil || rpcErr.Code != "conflict" {
		t.Fatalf("changed replay = %#v, want conflict", rpcErr)
	}
	if !strings.Contains(rpcErr.Message, "once-only request conflict") {
		t.Fatalf("conflict message = %q, want the once-only conflict named", rpcErr.Message)
	}
}

// TestSubmitOnceRefusesDuplicateWorkWithDifferentFilingIntent pins the
// campaign refusal: work already in flight under another filing intent is a
// visible conflict naming the live job, not a silent join and not a second
// job. The store holds one live job and no receipt for the refused request.
func TestSubmitOnceRefusesDuplicateWorkWithDifferentFilingIntent(t *testing.T) {
	system := testSystem(t)
	router := Router(system)
	plain := protocol.WorkRequest{
		SchemaVersion: protocol.WorkRequestSchemaVersion, RequestID: "request_api_once_plain_01",
		Identifiers: &protocol.Identifiers{DOI: "10.1000/submit-once-dup"},
	}
	var first SubmitV2Result
	if rpcErr := callMethod(t, router, "acquire.submit_v2", map[string]any{"request": plain}, &first); rpcErr != nil {
		t.Fatalf("submit_v2 = %#v", rpcErr)
	}
	campaign := protocol.WorkRequest{
		SchemaVersion: protocol.WorkRequestSchemaVersion, RequestID: "request_api_once_campaign_01",
		Identifiers: &protocol.Identifiers{DOI: "10.1000/submit-once-dup"}, Collection: "campaign_x",
	}
	rpcErr := callMethod(t, router, "acquire.submit_once_v1", map[string]any{"request": campaign}, nil)
	if rpcErr == nil || rpcErr.Code != "conflict" {
		t.Fatalf("campaign once-only = %#v, want conflict", rpcErr)
	}
	if !strings.Contains(rpcErr.Message, first.JobID) || !strings.Contains(rpcErr.Message, "filing intent differs") {
		t.Fatalf("conflict message = %q, want live job %q and the differing intent", rpcErr.Message, first.JobID)
	}
	var live int
	if err := system.Store.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM jobs WHERE state NOT IN ('cancelled','failed','ready','imported','unavailable')`).Scan(&live); err != nil || live != 1 {
		t.Fatalf("live jobs = %d, %v; want one live job, no duplicate", live, err)
	}
}

// TestSubmitOnceRequiresAccessMode pins the shared helper's other branch: an
// unset access mode is configuration_required, not internal, on the once path.
func TestSubmitOnceRequiresAccessMode(t *testing.T) {
	system := testSystem(t)
	system.Config.AccessMode = ""
	system.App.Config.AccessMode = ""
	router := Router(system)
	request := protocol.WorkRequest{
		SchemaVersion: protocol.WorkRequestSchemaVersion, RequestID: "request_api_once_no_mode_01",
		Identifiers: &protocol.Identifiers{DOI: "10.1000/submit-once-no-mode"},
	}
	rpcErr := callMethod(t, router, "acquire.submit_once_v1", map[string]any{"request": request}, nil)
	if rpcErr == nil || rpcErr.Code != "configuration_required" {
		t.Fatalf("acquire.submit_once_v1 without access mode = %#v, want configuration_required", rpcErr)
	}
}

func TestWatchAddAndPublicationHandlersClassifyErrors(t *testing.T) {
	system := testSystem(t)
	router := Router(system)
	// Caller refusals are invalid_argument.
	for _, tc := range []struct {
		method string
		params any
	}{
		{"watch.add", watch.CreateInput{Query: "q", CadenceHours: 0, PerRunCap: 5}},
		{"publication.watch_add_v1", map[string]any{"job_id": "", "cadence_hours": 24}},
		{"publication.watch_add_v1", map[string]any{"job_id": "job_missing", "cadence_hours": 24}},
	} {
		if rpcErr := callMethod(t, router, tc.method, tc.params, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
			t.Fatalf("%s %v = %#v, want invalid_argument", tc.method, tc.params, rpcErr)
		}
	}
	// A watch pinned to a backend this daemon did not build would fail every
	// run, so it is refused until discovery.sources lists that backend.
	pinned := watch.CreateInput{Query: "q", CadenceHours: 24, PerRunCap: 5, Filters: watch.Filters{Source: "pubmed"}}
	rpcErr := callMethod(t, router, "watch.add", pinned, nil)
	if rpcErr == nil || rpcErr.Code != "invalid_argument" || !strings.Contains(rpcErr.Message, "add it to discovery.sources") {
		t.Fatalf("watch.add pinned to an unconfigured source = %#v, want invalid_argument naming discovery.sources", rpcErr)
	}
	system.Config.Discovery.Sources = []string{"openalex", "pubmed"}
	var created watch.Watch
	if rpcErr := callMethod(t, router, "watch.add", pinned, &created); rpcErr != nil || created.Filters.Source != "pubmed" {
		t.Fatalf("watch.add pinned to pubmed = %+v, %#v", created, rpcErr)
	}
	// An unknown publication watch is not_found, not an empty page.
	if rpcErr := callMethod(t, router, "publication.notices_v1", map[string]any{"id": 9999}, nil); rpcErr == nil || rpcErr.Code != "not_found" {
		t.Fatalf("publication.notices_v1 unknown = %#v, want not_found", rpcErr)
	}
	// Backfill without configured holdings is a precondition, not internal.
	system.WatchRunner = &watch.Runner{Store: system.Watches, DataDir: system.Config.DataDir}
	if rpcErr := callMethod(t, router, "watch.backfill_add_v1", map[string]any{"source_name": "x", "cadence_hours": 24, "per_run_cap": 5}, nil); rpcErr == nil || rpcErr.Code != "precondition_failed" {
		t.Fatalf("watch.backfill_add_v1 without holdings = %#v, want precondition_failed", rpcErr)
	}
	// Storage failure is internal, never invalid_argument.
	if err := system.Watches.S.DB().Close(); err != nil {
		t.Fatal(err)
	}
	if rpcErr := callMethod(t, router, "watch.add", watch.CreateInput{Query: "q", CadenceHours: 24, PerRunCap: 5}, nil); rpcErr == nil || rpcErr.Code != "internal" {
		t.Fatalf("watch.add on a closed database = %#v, want internal", rpcErr)
	}
	if rpcErr := callMethod(t, router, "actions.resolve", map[string]any{"action_id": 1, "verdict": "reject", "expected_revision": 1}, nil); rpcErr == nil || rpcErr.Code != "internal" {
		t.Fatalf("actions.resolve on a closed database = %#v, want internal", rpcErr)
	}
	if rpcErr := callMethod(t, router, "actions.resolve", map[string]any{"action_id": 1, "verdict": "accept", "expected_revision": 1}, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
		t.Fatalf("actions.resolve accept without sha = %#v, want invalid_argument", rpcErr)
	}
}
