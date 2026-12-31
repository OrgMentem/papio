// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package bootstrap

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"papio/internal/app"
	"papio/internal/config"
	"papio/internal/daemon"
	"papio/internal/fetch"
	"papio/internal/hook"
	"papio/internal/job"
	"papio/internal/notify"
	"papio/internal/pdf"
	"papio/internal/protocol"
	"papio/internal/resolver"
	"papio/internal/store"
	"papio/internal/store/storetest"
	"papio/internal/work"
	"papio/internal/zotio"
)

func TestNewWiresCoreServices(t *testing.T) {
	cfg := config.Default()
	cfg.AccessMode = config.ModeConservative
	cfg.DataDir = storetest.DataDir(t)
	cfg.PDF.OCREnabled = false
	cfg.Zotio.AutoEnrich = false
	t.Setenv("PAPIO_TYPESAFE_API_KEY", "")
	system, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := system.Close(); err != nil {
			t.Errorf("close system: %v", err)
		}
	})
	// Resolver chain membership and order are pinned against the config
	// catalog by TestResolverChainMatchesCatalogAcquisitionRole; a second
	// hand-written order list here is exactly the drift this slice removed.
	if len(system.App.Resolvers) == 0 {
		t.Fatal("bootstrap left the resolver chain empty")
	}
	if system.Pulse == nil {
		t.Fatal("bootstrap left pulse service unwired")
	}
	pulseField := reflect.ValueOf(system.Browser).Elem().FieldByName("pulse")
	if !pulseField.IsValid() || pulseField.IsNil() {
		t.Fatal("bootstrap did not wire pulse service into browser bridge")
	}
	maintenance, ok := system.Scheduler.Config.Maintenance.(daemon.MaintenanceRunners)
	if !ok {
		t.Fatalf("maintenance = %T, want daemon.MaintenanceRunners", system.Scheduler.Config.Maintenance)
	}
	foundReminder := false
	for _, runner := range maintenance {
		if _, ok := runner.(*app.ActionReminder); ok {
			foundReminder = true
			break
		}
	}
	if !foundReminder {
		t.Fatal("bootstrap did not register the action reminder")
	}
	if system.Zotio.AutoEnrich {
		t.Fatal("bootstrap ignored zotio.auto_enrich=false")
	}
	if system.PDFCapability.PDFToPPM != "" || system.PDFCapability.Tesseract != "" {
		t.Fatal("OCR helpers remained enabled when pdf.ocr_enabled=false")
	}
}

func TestNewImportsEveryUnresolvedLegacyBrowserEffectBeforeAdmission(t *testing.T) {
	ctx := context.Background()
	cfg := config.Default()
	cfg.AccessMode = config.ModeConservative
	cfg.DataDir = storetest.DataDir(t)
	cfg.PDF.OCREnabled = false
	cfg.Zotio.AutoEnrich = false

	t.Setenv("PAPIO_TYPESAFE_API_KEY", "")
	first, err := New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	legacyJob := func(label string) string {
		id, createErr := first.Jobs.CreateRequest(
			ctx, label, work.Work{DOI: "10.1002/" + label}, "", "", job.Policy{
				AccessMode: config.ModeConservative, DesiredVersion: "any", FetchMaxBytes: 1 << 20,
			}, nil, job.PrincipalUnknown,
		)
		if createErr != nil {
			t.Fatalf("create %s job: %v", label, createErr)
		}
		return id
	}
	genericJob := legacyJob("legacy-effect-generic")
	if err := first.Jobs.RecordEvent(ctx, genericJob, "browser.provider_drive_epoch_started", map[string]any{
		"drive_attempt_id": "legacy-bootstrap-generic", "ordinal": int64(0),
		"strategy": "generic", "revision": "1", "safety_domain": "institution:generic",
	}); err != nil {
		first.Close()
		t.Fatal(err)
	}
	directJob := legacyJob("legacy-effect-direct")
	if err := first.Jobs.RecordEvent(ctx, directJob, "browser.direct_route", map[string]any{
		"phase": "offered", "drive_attempt_id": "legacy-bootstrap-direct", "ordinal": int64(1),
		"route_revision": "route-1", "safety_domain": "institution:direct",
	}); err != nil {
		first.Close()
		t.Fatal(err)
	}
	institutionalJob := legacyJob("legacy-effect-institutional")
	execSQL := func(query string, args ...any) {
		if _, err := first.Store.DB().ExecContext(ctx, query, args...); err != nil {
			first.Close()
			t.Fatalf("seed schema-33 browser state: %v", err)
		}
	}
	execSQL(`
		INSERT INTO institution_profiles
		  (id, configured_name, revision, authority_digest, authentication_claim_id, created_at, updated_at)
		VALUES ('legacy-bootstrap-profile', 'legacy profile', 1, 'digest', 'auth-claim',
		        '2026-08-13T00:00:00Z', '2026-08-13T00:00:00Z')`)
	execSQL(`
		INSERT INTO browser_candidates
		  (id, job_id, job_attempt_revision, institution_profile_id, institution_profile_revision,
		   route_revision, route_class, identifier_strategy, pre_route_safety_key, safety_domain_id,
		   adapter_revision, effect_contract_id, status, created_at, updated_at)
		VALUES ('legacy-bootstrap-candidate', ?, 1, 'legacy-bootstrap-profile', 1, 1, 'institutional', 'doi',
		        'pre-route', 'institution:institutional', 'adapter-1', 'effect-1', 'claimed',
		        '2026-08-13T00:00:00Z', '2026-08-13T00:00:00Z')`, institutionalJob)
	execSQL(`
		INSERT INTO materialization_claims
		  (id, candidate_id, browser_holder_generation, materialization_kind, binding_id,
		   phase, route_issuance_ordinal, effect_ordinal, created_at, updated_at)
		VALUES ('legacy-bootstrap-claim', 'legacy-bootstrap-candidate', 1, 'browser_tab', 'legacy-bootstrap-binding',
		        'route_issued', 2, 3, '2026-08-13T00:00:00Z', '2026-08-13T00:00:00Z')`)
	execSQL(`
		INSERT INTO pdf_grabs(id, url_host, title, state, created_at, updated_at)
		VALUES ('legacy-bootstrap-grab', 'example.test', 'legacy grab', 'awaiting_file',
		        '2026-08-13T00:00:00Z', '2026-08-13T00:00:00Z')`)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	restarted, err := New(ctx, cfg)
	if err != nil {
		t.Fatal("bootstrap rejected valid legacy state:", err)
	}
	defer restarted.Close()
	count, err := restarted.Jobs.UnresolvedLegacyEffectBlockerCount(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if count != 4 {
		t.Fatalf("startup imported %d unresolved browser effects, want four", count)
	}
	var generic, direct, grab, institutional int
	if err := restarted.Store.DB().QueryRowContext(ctx, `
		SELECT
		  COALESCE(SUM(effect_kind='generic_drive'),0),
		  COALESCE(SUM(effect_kind='direct_get'),0),
		  COALESCE(SUM(effect_kind='pdf_grab'),0),
		  COALESCE(SUM(effect_kind='institutional'),0)
		FROM legacy_effect_blockers WHERE status='unresolved'`).Scan(&generic, &direct, &grab, &institutional); err != nil {
		t.Fatal(err)
	}
	if generic != 1 || direct != 1 || grab != 1 || institutional != 1 {
		t.Fatalf("startup imported kinds generic=%d direct=%d grab=%d institutional=%d", generic, direct, grab, institutional)
	}
	freshJob, err := restarted.Jobs.CreateRequest(
		ctx, "post-import-admission", work.Work{DOI: "10.1002/post-import-admission"}, "", "",
		job.Policy{AccessMode: config.ModeDelegated, DesiredVersion: "any", FetchMaxBytes: 1 << 20},
		nil, job.PrincipalUnknown,
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.Jobs.Transition(ctx, freshJob, job.StateQueued, job.StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	if err := restarted.Jobs.Transition(ctx, freshJob, job.StateResolving, job.StateAwaitingHuman, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.Jobs.OpenHumanAction(ctx, freshJob, "openurl_handoff", "post-import admission", job.Access(true, "paywall")); err != nil {
		t.Fatal(err)
	}
	_, outcome, err := restarted.Jobs.AcquireEffectPermit(ctx, job.EffectPermitAcquireInput{
		Identity: job.EffectPermitIdentity{
			JobID: freshJob, Kind: job.EffectKindGenericDrive, DriveAttemptID: "new-attempt",
			Ordinal: 0, Strategy: "generic", Revision: "1",
		},
		JobAttemptRevision: 1, BrowserHolderGeneration: 1, SafetyDomainID: "institution:new",
		LeaseUntil:    time.Now().Add(time.Minute),
		Authorization: job.EffectPermitEvent{Kind: "effect.authorized"},
	})
	if !errors.Is(err, job.ErrEffectPermitBusy) || outcome != job.EffectPermitBusyOutcome {
		t.Fatalf("admission outcome=%v err=%v, want busy from imported blocker", outcome, err)
	}
}

func TestNewRejectsMalformedLegacyBrowserEffectBeforeBrowserConstruction(t *testing.T) {
	ctx := context.Background()
	cfg := config.Default()
	cfg.AccessMode = config.ModeConservative
	cfg.DataDir = storetest.DataDir(t)
	cfg.PDF.OCREnabled = false
	cfg.Zotio.AutoEnrich = false

	t.Setenv("PAPIO_TYPESAFE_API_KEY", "")
	first, err := New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := first.Jobs.CreateRequest(ctx, "legacy-effect-malformed", work.Work{DOI: "10.1002/malformed"}, "", "", job.Policy{
		AccessMode: config.ModeConservative, DesiredVersion: "any", FetchMaxBytes: 1 << 20,
	}, nil, job.PrincipalUnknown)
	if err != nil {
		first.Close()
		t.Fatal(err)
	}
	// A well-formed drive effect is imported first, so the later refusal of
	// the malformed grab has a written blocker to roll back: an import that
	// was not atomic would leave that blocker behind.
	if err := first.Jobs.RecordEvent(ctx, jobID, "browser.provider_drive_epoch_started", map[string]any{
		"drive_attempt_id": "legacy-bootstrap-wellformed", "ordinal": int64(0),
		"strategy": "generic", "revision": "1", "safety_domain": "institution:generic",
	}); err != nil {
		first.Close()
		t.Fatal(err)
	}
	if _, err := first.Store.DB().ExecContext(ctx, `
		INSERT INTO pdf_grabs(id, url_host, title, state, created_at, updated_at)
		VALUES ('legacy-bootstrap-malformed-grab', ' ', 'legacy grab', 'awaiting_file',
		        '2026-08-13T00:00:00Z', '2026-08-13T00:00:00Z')`); err != nil {
		first.Close()
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	restarted, err := New(ctx, cfg)
	if err == nil || restarted != nil {
		if restarted != nil {
			restarted.Close()
		}
		t.Fatalf("malformed legacy state bootstrap = system=%v err=%v, want fatal startup error", restarted, err)
	}
	if !strings.Contains(err.Error(), "importing legacy browser effects") ||
		!strings.Contains(err.Error(), "unclassifiable legacy PDF grab") {
		t.Fatalf("malformed bootstrap error = %v, want importer context", err)
	}
	// SQLite removes the WAL file when the last connection to the database
	// closes, so a WAL file left behind means the failed startup leaked its
	// store handle to the caller's process.
	if _, err := os.Stat(filepath.Join(cfg.DataDir, "papio.db-wal")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed startup left the database open: wal stat err=%v", err)
	}
	db, err := store.Open(ctx, cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var blockers int
	if err := db.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM legacy_effect_blockers`).Scan(&blockers); err != nil {
		t.Fatal(err)
	}
	if blockers != 0 {
		t.Fatalf("failed startup left %d imported blockers, want transaction rollback", blockers)
	}
}

type autoImporterFunc func(context.Context, string) (string, string, string, error)

func (f autoImporterFunc) PlanAndApply(ctx context.Context, jobID string) (string, string, string, error) {
	return f(ctx, jobID)
}

func TestSerialAutoImporterSerializesConcurrentCalls(t *testing.T) {
	var active, maxActive, calls atomic.Int32
	importer := autoImporterFunc(func(context.Context, string) (string, string, string, error) {
		calls.Add(1)
		current := active.Add(1)
		defer active.Add(-1)
		for {
			maximum := maxActive.Load()
			if current <= maximum || maxActive.CompareAndSwap(maximum, current) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
		if current > 1 {
			return "failed", "", "", errors.New("concurrent call")
		}
		return "attached", "parent", "attachment", nil
	})
	serial := newSerialAutoImporter(importer, 0)

	const workers = 20
	start := make(chan struct{})
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			status, _, _, err := serial.PlanAndApply(context.Background(), "job")
			if err != nil {
				errs <- err
				return
			}
			if status != "attached" {
				errs <- errors.New("unexpected status")
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if got := maxActive.Load(); got != 1 {
		t.Fatalf("maximum concurrent calls = %d, want 1", got)
	}
	if got := calls.Load(); got != workers {
		t.Fatalf("calls = %d, want %d", got, workers)
	}
}

func TestSerialAutoImporterRetriesOnce(t *testing.T) {
	var calls atomic.Int32
	importer := autoImporterFunc(func(context.Context, string) (string, string, string, error) {
		if calls.Add(1) == 1 {
			return "failed", "", "", errors.New("temporary failure")
		}
		return "attached", "parent", "attachment", nil
	})
	serial := newSerialAutoImporter(importer, 0)
	serial.backoff = time.Millisecond

	status, parentKey, attachmentKey, err := serial.PlanAndApply(context.Background(), "job")
	if err != nil {
		t.Fatal(err)
	}
	if status != "attached" || parentKey != "parent" || attachmentKey != "attachment" {
		t.Fatalf("result = (%q, %q, %q), want attached result", status, parentKey, attachmentKey)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("calls = %d, want 2", got)
	}
}
func TestSerialAutoImporterReleasesLockDuringRetryBackoff(t *testing.T) {
	firstFailed := make(chan struct{})
	otherStarted := make(chan struct{})
	var firstOnce, otherOnce sync.Once
	importer := autoImporterFunc(func(_ context.Context, jobID string) (string, string, string, error) {
		switch jobID {
		case "retry":
			firstOnce.Do(func() { close(firstFailed) })
			return "failed", "", "", errors.New("temporary failure")
		case "other":
			otherOnce.Do(func() { close(otherStarted) })
			return "attached", "parent", "attachment", nil
		default:
			t.Fatalf("unexpected job ID %q", jobID)
			return "", "", "", nil
		}
	})
	serial := newSerialAutoImporter(importer, 0)
	serial.backoff = time.Second
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	retryDone := make(chan error, 1)
	go func() {
		_, _, _, err := serial.PlanAndApply(ctx, "retry")
		retryDone <- err
	}()

	<-firstFailed
	otherDone := make(chan error, 1)
	go func() {
		_, _, _, err := serial.PlanAndApply(context.Background(), "other")
		otherDone <- err
	}()
	select {
	case <-otherStarted:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("other import remained blocked by retry backoff")
	}
	if err := <-otherDone; err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-retryDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("retry error = %v, want context cancellation", err)
	}
}

func TestSerialAutoImporterClassifiesFinalError(t *testing.T) {
	importer := autoImporterFunc(func(context.Context, string) (string, string, string, error) {
		return "failed", "", "", errors.New("zotio stderr: unknown item field at /Users/reader/private.json")
	})
	serial := newSerialAutoImporter(importer, 0)
	serial.backoff = time.Millisecond

	_, _, _, err := serial.PlanAndApply(context.Background(), "job")
	info := zotio.ErrorInfoFrom(err)
	if info.Class != zotio.ErrorClassZoteroFieldValidation || info.Hint != "unknown item field" {
		t.Fatalf("classified retry error = %+v", info)
	}
}

func TestSerialAutoImporterStopsRetryWhenContextCancelled(t *testing.T) {
	started := make(chan struct{})
	var startedOnce sync.Once
	var calls atomic.Int32
	importer := autoImporterFunc(func(context.Context, string) (string, string, string, error) {
		calls.Add(1)
		startedOnce.Do(func() { close(started) })
		return "failed", "", "", errors.New("temporary failure")
	})
	serial := newSerialAutoImporter(importer, 0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, _, _, err := serial.PlanAndApply(ctx, "job")
		result <- err
	}()

	<-started
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("retry backoff did not stop after context cancellation")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("calls = %d, want 1", got)
	}
}

// papio drives Zotero's desktop connector, which leaks one "Progress" window
// per invocation; ~78 back-to-back applies left 44+ stacked and blocked its main
// thread. The spacing is the guard, so it must hold between CONSECUTIVE applies
// and not merely delay the first.
func TestSerialAutoImporterPacesConsecutiveApplies(t *testing.T) {
	const interval = 40 * time.Millisecond
	var mu sync.Mutex
	var starts []time.Time
	importer := autoImporterFunc(func(context.Context, string) (string, string, string, error) {
		mu.Lock()
		starts = append(starts, time.Now())
		mu.Unlock()
		return "attached", "parent", "attachment", nil
	})
	serial := newSerialAutoImporter(importer, interval)

	for range 3 {
		if _, _, _, err := serial.PlanAndApply(context.Background(), "job"); err != nil {
			t.Fatal(err)
		}
	}
	if len(starts) != 3 {
		t.Fatalf("applies = %d, want 3", len(starts))
	}
	// The first apply is never delayed: a single import must not pay the price
	// that exists only to stop a batch from outrunning the app.
	for i := 1; i < len(starts); i++ {
		if gap := starts[i].Sub(starts[i-1]); gap < interval {
			t.Fatalf("gap between apply %d and %d = %v, want >= %v", i-1, i, gap, interval)
		}
	}
}

// A cancelled context must abandon the pause rather than serve out the full
// interval; an operator interrupting a wedging batch is the reason this exists.
func TestSerialAutoImporterPacingHonorsCancellation(t *testing.T) {
	importer := autoImporterFunc(func(context.Context, string) (string, string, string, error) {
		return "attached", "parent", "attachment", nil
	})
	serial := newSerialAutoImporter(importer, time.Hour)
	if _, _, _, err := serial.PlanAndApply(context.Background(), "job"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if _, _, _, err := serial.PlanAndApply(ctx, "job"); err == nil {
		t.Fatal("second apply returned nil error, want cancellation")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("cancelled pace waited %v", elapsed)
	}
}

type shutdownHookResolver struct{}

func (shutdownHookResolver) Name() string { return "shutdown-hook" }

func (shutdownHookResolver) Resolve(context.Context, work.Work) ([]resolver.Candidate, error) {
	return []resolver.Candidate{{
		Source: "shutdown-hook", URL: "https://example.test/shutdown-hook.pdf",
		Version: resolver.VersionPublished, AccessBasis: resolver.AccessOpen,
		ReuseLicense: "cc-by-4.0", ExpectedMIME: "application/pdf", Direct: true,
		IdentityConfidence: 1,
	}}, nil
}

func TestSystemCloseCancelsHookAndPersistsOutcome(t *testing.T) {
	ctx := context.Background()
	cfg := config.Default()
	cfg.AccessMode = config.ModeConservative
	cfg.DataDir = storetest.DataDir(t)
	cfg.Browser.AdoptionRoot = filepath.Join(cfg.DataDir, "adoptions")
	cfg.PDF.OCREnabled = false
	cfg.Zotio.Executable = ""
	cfg.Zotio.AutoEnrich = false
	cfg.Hooks.OnReady = "configured"
	cfg.Hooks.TimeoutSeconds = 1
	t.Setenv("PAPIO_TYPESAFE_API_KEY", "")
	system, err := New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	system.App.Config.Sources["shutdown-hook"] = config.Source{Enabled: true}
	system.App.Resolvers = []app.ResolverEntry{{
		Adapter: shutdownHookResolver{},
		Policy:  config.Source{Enabled: true},
	}}
	system.App.Fetch = func(_ context.Context, _ resolver.Candidate, path string) (fetch.Result, error) {
		body := append([]byte("%PDF-1.4\nshutdown\n"), make([]byte, pdf.MinimumPayloadBytes+100)...)
		body = append(body, []byte("\n%%EOF")...)
		if err := os.WriteFile(path, body, 0o600); err != nil {
			return fetch.Result{}, err
		}
		sum := sha256.Sum256(body)
		return fetch.Result{
			TempPath: path, SHA256: hex.EncodeToString(sum[:]), SizeBytes: int64(len(body)),
			SniffedMIME: "application/pdf", ContentType: "application/pdf", HTTPStatus: 200,
			FinalHost: "example.test",
		}, nil
	}
	system.App.Validate = func(context.Context, string, string, work.Work) (pdf.ValidationReport, error) {
		return pdf.ValidationReport{
			Payload:    pdf.PayloadReport{OK: true},
			Structural: pdf.StructuralReport{Valid: true, Pages: 1},
			Text:       pdf.TextReport{Chars: 1000},
			Identity:   pdf.IdentityDecision{Result: pdf.IdentityPass, Evidence: []string{"doi match"}},
		}, nil
	}
	started := make(chan struct{})
	system.App.ReadyHook = &hook.Runner{
		Command: "configured",
		Exec: func(ctx context.Context, _ string, _ []string) hook.Result {
			close(started)
			<-ctx.Done()
			return hook.Result{Ran: true, ExitCode: -1, Err: ctx.Err()}
		},
	}
	jobID, err := system.App.Submit(ctx, protocol.WorkRequest{
		SchemaVersion:  protocol.WorkRequestSchemaVersion,
		RequestID:      "wr_system_close_hook",
		Identifiers:    &protocol.Identifiers{DOI: "10.1000/system-close-hook"},
		DesiredVersion: "any",
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := system.Jobs.ClaimNext(ctx, "worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := system.App.Process(ctx, claimed); err != nil {
		t.Fatal(err)
	}
	<-started
	if err := system.Close(); err != nil {
		t.Fatal(err)
	}
	if err := system.Store.DB().PingContext(ctx); err == nil {
		t.Fatal("system store remained open after Close")
	}

	reopened, err := sql.Open("sqlite", "file:"+filepath.Join(cfg.DataDir, "papio.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	var raw string
	if err := reopened.QueryRowContext(ctx, `
		SELECT detail_json FROM events
		WHERE job_id = ? AND kind = 'hook.on_ready'
		ORDER BY seq DESC LIMIT 1`, jobID).Scan(&raw); err != nil {
		t.Fatalf("read persisted hook outcome after Close: %v", err)
	}
	var detail map[string]any
	if err := json.Unmarshal([]byte(raw), &detail); err != nil {
		t.Fatal(err)
	}
	if detail["status"] != "cancelled" || detail["trigger"] != "ready" {
		t.Fatalf("persisted hook outcome = %#v", detail)
	}
}

// Quiet hours can hold a "Zotero is closed" notice until after Zotero
// opened. The drain asks before it delivers a held or pending notice, and a
// notice whose papers no longer wait for that reason is superseded, never
// delivered. A notice whose papers still wait is kept.
func TestZoteroWaitingNoticeIsSupersededOnceNoPaperWaits(t *testing.T) {
	ctx := context.Background()
	cfg := config.Default()
	cfg.AccessMode = config.ModeConservative
	cfg.DataDir = storetest.DataDir(t)
	cfg.PDF.OCREnabled = false
	cfg.Zotio.AutoEnrich = false
	cfg.Notify.Enabled = false // no platform sender: the drain must not post a real notification
	t.Setenv("PAPIO_TYPESAFE_API_KEY", "")
	system, err := New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = system.Close() })
	now := time.Now().UTC()
	route := func(reason string) {
		t.Helper()
		message := "Zotero is closed. 1 paper is ready to add. Open Zotero and papio adds it."
		if err := system.Notify.Route(ctx, notify.Intent{
			EventKind: "zotio.import_waiting", Category: notify.CategorySystemDegraded,
			AggregateKey: "zotero:" + reason, Phase: notify.PhaseEpisode,
			WindowStart: now, HappenedAt: now, Message: message,
			Detail: notify.Event{Kind: "zotio.import_waiting", Message: message},
		}); err != nil {
			t.Fatal(err)
		}
	}
	desktopState := func(reason string) string {
		t.Helper()
		var state string
		if err := system.Store.DB().QueryRowContext(ctx,
			`SELECT desktop_state FROM notification_intents WHERE aggregate_key = ?`, "zotero:"+reason).Scan(&state); err != nil {
			t.Fatal(err)
		}
		return state
	}

	// One paper with a verified PDF still waits because Zotero is not running.
	if _, err := system.Store.DB().ExecContext(ctx, `
		INSERT INTO work_requests (id, created_at, title) VALUES ('wr_waiting', ?, 'Example paper')`, now.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if _, err := system.Store.DB().ExecContext(ctx, `
		INSERT INTO artifacts (sha256, size_bytes, mime, path, created_at)
		VALUES ('sha_waiting', 1, 'application/pdf', '/tmp/waiting.pdf', ?)`, now.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if _, err := system.Store.DB().ExecContext(ctx, `
		INSERT INTO jobs (id, work_request_id, state, policy_json, artifact_sha256, created_at, updated_at)
		VALUES ('job_waiting', 'wr_waiting', ?, '{"auto_import":true}', 'sha_waiting', ?, ?)`,
		job.StateReady, now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if _, err := system.Store.DB().ExecContext(ctx, `
		INSERT INTO job_artifacts (job_id, artifact_sha256, role, identity_result, created_at)
		VALUES ('job_waiting', 'sha_waiting', 'main', 'pass', ?)`, now.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if _, err := system.Store.DB().ExecContext(ctx, `
		INSERT INTO events (job_id, at, kind, detail_json)
		VALUES ('job_waiting', ?, 'zotio.auto_import', '{"status":"waiting","reason":"zotero_not_running"}')`,
		now.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	route("zotero_not_running")
	route("zotero_unresponsive")
	if err := system.Notify.RunDueAt(ctx, now.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := desktopState("zotero_not_running"); got == "superseded" {
		t.Fatal("the notice for a paper that still waits was superseded")
	}
	if got := desktopState("zotero_unresponsive"); got != "superseded" {
		t.Fatalf("notice for a condition no paper waits on = %q, want superseded", got)
	}
}

// A wedged Zotero must not hold a worker beyond the import deadline, and a
// timeout is not retried: the retry would pay the same wait again.
func TestSerialAutoImporterBoundsAWedgedImport(t *testing.T) {
	var calls atomic.Int32
	importer := autoImporterFunc(func(ctx context.Context, _ string) (string, string, string, error) {
		calls.Add(1)
		<-ctx.Done()
		return "failed", "", "", ctx.Err()
	})
	serial := newSerialAutoImporter(importer, 0)
	serial.deadline = 50 * time.Millisecond
	started := time.Now()
	if _, _, _, err := serial.PlanAndApply(context.Background(), "job"); err == nil {
		t.Fatal("wedged import returned no error")
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("wedged import held the caller for %v", elapsed)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("importer calls = %d, want 1 (a timeout is not retried)", n)
	}
}
