// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package zotio

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"papio/internal/artifact"
	"papio/internal/bundle"
	"papio/internal/job"
	"papio/internal/redact"
	"papio/internal/store"
	"papio/internal/store/storetest"
	"papio/internal/work"
)

type planCLI struct {
	manifest string
	// resolveErr is the process error "import resolve" returns beside its
	// manifest: zotio exits non-zero when an entry's metadata lookup failed.
	resolveErr      error
	preview         string
	apply           string
	applyErr        error
	applyFn         func(context.Context) (json.RawMessage, error)
	enrichErr       error
	enrichOut       string
	resolveCalls    int
	syncCalls       int
	previewCalls    int
	applyCalls      int
	enrichCalls     int
	lastResolveAt   string
	collectionCalls int
	collectionErr   error
	collectionArgs  []string
	// collections answers "collections list"; empty means no collections.
	collections     string
	collectionLists int
	// found answers "items find"; empty means no item matches.
	found string
	// missing answers the missing-PDF queue; nil fails the call, as a CLI
	// that cannot read the queue does.
	missing    func() ([]MissingPDFItem, error)
	applyArgs  []string
	enrichArgs []string
	callOrder  []string
	// desktopDown makes DesktopStatus report a closed desktop;
	// desktopUnsupported makes it report ErrDesktopPresenceUnsupported, as an
	// older zotio without the presence commands does; parentGone makes
	// GetItem report a deleted item; getItemErr makes it fail transiently.
	desktopDown        bool
	desktopUnsupported bool
	parentGone         bool
	getItemErr         error
}

func (c *planCLI) Preflight(context.Context) (*PreflightResult, error) {
	return &PreflightResult{Executable: "zotio", Version: "1.0.0"}, nil
}
func (c *planCLI) MissingPDF(context.Context, string, int) ([]MissingPDFItem, error) {
	if c.missing != nil {
		return c.missing()
	}
	return nil, fmt.Errorf("unexpected MissingPDF")
}
func (c *planCLI) MissingPDFKeys(ctx context.Context, keys []string) ([]MissingPDFItem, error) {
	items, err := c.MissingPDF(ctx, "", 0)
	if err != nil {
		return nil, err
	}
	return missingForKeys(items, keys), nil
}
func (c *planCLI) GetItem(_ context.Context, key string) (*Item, error) {
	if c.getItemErr != nil {
		return nil, c.getItemErr
	}
	if c.parentGone {
		return nil, fmt.Errorf("Zotio item %s not found", key)
	}
	return &Item{Key: key}, nil
}

// DesktopStatus answers the optional presence capability: a desktop that
// answers, unless the test closes it or runs an older zotio.
func (c *planCLI) DesktopStatus(context.Context) (DesktopStatus, error) {
	if c.desktopUnsupported {
		return DesktopStatus{}, ErrDesktopPresenceUnsupported
	}
	if c.desktopDown {
		return DesktopStatus{State: "stopped"}, nil
	}
	return DesktopStatus{Running: true, ConnectorReachable: true, State: "ready"}, nil
}
func (c *planCLI) Sync(context.Context) error {
	c.syncCalls++
	return nil
}
func (c *planCLI) RunJSON(ctx context.Context, args ...string) (json.RawMessage, error) {
	joined := strings.Join(args, " ")
	switch {
	case strings.Contains(joined, "import resolve"):
		c.resolveCalls++
		c.lastResolveAt = args[len(args)-1]
		return json.RawMessage(c.manifest), c.resolveErr
	case strings.Contains(joined, "collections list"):
		c.collectionLists++
		if c.collections == "" {
			return json.RawMessage(`{"meta":{"source":"live"},"results":[]}`), nil
		}
		return json.RawMessage(c.collections), nil
	case strings.Contains(joined, "items find"):
		if c.found == "" {
			return json.RawMessage(`[]`), nil
		}
		return json.RawMessage(c.found), nil
	case strings.Contains(joined, "items add-to-collection"):
		c.collectionCalls++
		c.collectionArgs = append([]string(nil), args...)
		c.callOrder = append(c.callOrder, "collection")
		return json.RawMessage(`{"ok":true}`), c.collectionErr
	case strings.Contains(joined, "items enrich"):
		c.enrichCalls++
		c.enrichArgs = append([]string(nil), args...)
		c.callOrder = append(c.callOrder, "enrich")
		out := c.enrichOut
		if out == "" {
			out = `{"ok":true}`
		}
		return json.RawMessage(out), c.enrichErr
	case strings.Contains(joined, "--yes"):
		c.applyCalls++
		c.applyArgs = append([]string(nil), args...)
		if c.applyFn != nil {
			return c.applyFn(ctx)
		}
		return json.RawMessage(c.apply), c.applyErr
	default:
		c.previewCalls++
		return json.RawMessage(c.preview), nil
	}
}

// readyPlanService is readyPlanServiceWork with this file's canonical
// DOI-bearing fixture work, kept as one seam so the multi-step ready-job
// setup exists once.
func readyPlanService(t *testing.T, zotioKey string, cli CLI) (*Service, string) {
	t.Helper()
	return readyPlanServiceWork(t, zotioKey, cli, work.Work{
		DOI: "10.1002/example", Title: "Example Paper", Authors: []string{"Ada Lovelace"}, Year: 2024,
	})
}

func TestExistingItemPlanApplyIsConfirmedAndIdempotent(t *testing.T) {
	cli := &planCLI{
		preview: `{"ok":true,"mode":"preview","plan":{"summary":{"planned":1,"no_op":0,"invalid":0}},"result":null}`,
		apply:   `{"ok":true,"mode":"apply","plan":{"summary":{"planned":1}},"result":{"summary":{"applied":1,"no_op":0,"conflicts":0,"failed":0},"items":[{"key":"AB12CD34","status":"applied","reason":{"item_key":"AT56CH90","upload":"uploaded"}}]}}`,
	}
	service, jobID := readyPlanService(t, "AB12CD34", cli)
	plans, err := service.PlanJobs(context.Background(), []string{jobID})
	if err != nil {
		t.Fatal(err)
	}
	if len(plans) != 1 || plans[0].Route != "existing_item" || plans[0].ConfirmationSHA256 == "" || cli.syncCalls != 0 || cli.previewCalls != 1 {
		t.Fatalf("plans=%+v syncCalls=%d previewCalls=%d", plans, cli.syncCalls, cli.previewCalls)
	}
	repeated, err := service.PlanJobs(context.Background(), []string{jobID})
	if err != nil || repeated[0].ID != plans[0].ID || cli.previewCalls != 1 {
		t.Fatalf("repeated=%+v err=%v previewCalls=%d", repeated, err, cli.previewCalls)
	}
	if _, err := service.Apply(context.Background(), plans[0].ID, "sha256:wrong"); err == nil || cli.applyCalls != 0 {
		t.Fatalf("wrong confirmation err=%v applyCalls=%d", err, cli.applyCalls)
	}
	applied, err := service.Apply(context.Background(), plans[0].ID, plans[0].ConfirmationSHA256)
	if err != nil {
		t.Fatal(err)
	}
	if applied.ParentKey != "AB12CD34" || applied.AttachmentKey != "AT56CH90" || applied.Status != "applied" || cli.applyCalls != 1 {
		t.Fatalf("applied=%+v calls=%d", applied, cli.applyCalls)
	}
	replay, err := service.Apply(context.Background(), plans[0].ID, plans[0].ConfirmationSHA256)
	if err != nil || replay.AttachmentKey != "AT56CH90" || cli.applyCalls != 1 {
		t.Fatalf("replay=%+v err=%v calls=%d", replay, err, cli.applyCalls)
	}
	// M3: a durably recorded apply advances the acquisition lifecycle.
	row, err := service.Bundle.Jobs.Get(context.Background(), jobID)
	if err != nil || row.State != job.StateImported {
		t.Fatalf("job state after apply = %q, %v; want imported", row.State, err)
	}
	events, err := service.Bundle.Jobs.Events(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	importedEvent := false
	for _, event := range events {
		if event["kind"] != "job.transition" {
			continue
		}
		detail, _ := event["detail"].(map[string]any)
		if detail["to"] == job.StateImported {
			if detail["parent_key"] != "AB12CD34" || detail["attachment_key"] != "AT56CH90" || detail["status"] != "applied" {
				t.Fatalf("imported transition detail = %+v", detail)
			}
			importedEvent = true
		}
	}
	if !importedEvent {
		t.Fatal("missing ready->imported transition event with item keys")
	}
	var plansCount, appliesCount int
	_ = service.Store.DB().QueryRow(`SELECT count(*) FROM exports WHERE kind='zotio_plan'`).Scan(&plansCount)
	_ = service.Store.DB().QueryRow(`SELECT count(*) FROM exports WHERE kind='zotio_apply'`).Scan(&appliesCount)
	if plansCount != 1 || appliesCount != 1 {
		t.Fatalf("ledger plan=%d apply=%d", plansCount, appliesCount)
	}
}

func TestExistingItemPlanUsesConfiguredLinkedAttachmentMode(t *testing.T) {
	cli := &planCLI{
		preview: `{"ok":true,"mode":"preview","plan":{"summary":{"planned":1,"no_op":0,"invalid":0}},"result":null}`,
	}
	service, jobID := readyPlanService(t, "AB12CD34", cli)
	service.AttachmentMode = "linked-file"
	plans, err := service.PlanJobs(context.Background(), []string{jobID})
	if err != nil {
		t.Fatal(err)
	}
	plan := plans[0]
	if plan.AttachmentMode != "linked-file" ||
		!strings.Contains(strings.Join(plan.PreviewArgs, " "), "--mode linked-file") ||
		!strings.Contains(strings.Join(plan.ApplyArgs, " "), "--mode linked-file") {
		t.Fatalf("plan = %+v", plan)
	}
}

func TestPlanRejectsInvalidPersistedZotioItemKey(t *testing.T) {
	cli := &planCLI{}
	service, jobID := readyPlanService(t, "ab12CD34", cli)
	if _, err := service.PlanJobs(context.Background(), []string{jobID}); err == nil || !strings.Contains(err.Error(), `invalid Zotero item key "ab12CD34"`) {
		t.Fatalf("plan error = %v", err)
	}
	if cli.previewCalls != 0 {
		t.Fatalf("preview calls = %d, want 0", cli.previewCalls)
	}
}

func TestApplyRecoversAbandonedReservation(t *testing.T) {
	cli := &planCLI{
		preview: `{"ok":true,"mode":"preview","plan":{"summary":{"planned":1,"no_op":0,"invalid":0}},"result":null}`,
		apply:   `{"ok":true,"mode":"apply","plan":{"summary":{"planned":1}},"result":{"summary":{"applied":1,"no_op":0,"conflicts":0,"failed":0},"items":[{"key":"AB12CD34","status":"applied","reason":{"item_key":"AT56CH90","upload":"uploaded"}}]}}`,
	}
	service, jobID := readyPlanService(t, "AB12CD34", cli)
	plans, err := service.PlanJobs(context.Background(), []string{jobID})
	if err != nil {
		t.Fatal(err)
	}
	plan := plans[0]
	key := "zotio_apply:" + plan.ID + ":" + plan.ConfirmationSHA256
	if _, err := service.Store.DB().Exec(
		`INSERT INTO exports (job_id, kind, idempotency_key, created_at) VALUES (?, 'zotio_apply', ?, ?)`,
		plan.JobID, key, store.Now()); err != nil {
		t.Fatalf("reserving apply: %v", err)
	}

	applied, err := service.Apply(context.Background(), plan.ID, plan.ConfirmationSHA256)
	if err != nil {
		t.Fatal(err)
	}
	if applied.Status != "applied" || applied.AttachmentKey != "AT56CH90" || cli.applyCalls != 1 {
		t.Fatalf("applied=%+v applyCalls=%d", applied, cli.applyCalls)
	}
	replay, err := service.Apply(context.Background(), plan.ID, plan.ConfirmationSHA256)
	if err != nil || replay.AttachmentKey != "AT56CH90" || cli.applyCalls != 1 {
		t.Fatalf("replay=%+v err=%v applyCalls=%d", replay, err, cli.applyCalls)
	}
}

func TestClaimApplyReservesInProgressStatus(t *testing.T) {
	service, jobID := readyPlanService(t, "AB12CD34", &planCLI{})
	ctx := context.Background()
	key := "zotio_apply:claim-exclusive"

	claimed, err := service.claimApply(ctx, key, jobID, false)
	if err != nil {
		t.Fatal(err)
	}
	if !claimed {
		t.Fatal("first apply claim was not acquired")
	}
	var raw string
	if err := service.Store.DB().QueryRowContext(ctx,
		`SELECT result_json FROM exports WHERE kind = 'zotio_apply' AND idempotency_key = ?`, key,
	).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var claim struct {
		Status    string `json:"status"`
		ClaimedAt int64  `json:"claimed_at"`
	}
	if err := json.Unmarshal([]byte(raw), &claim); err != nil {
		t.Fatal(err)
	}
	if claim.Status != "in_progress" || claim.ClaimedAt == 0 {
		t.Fatalf("claim result_json = %q", raw)
	}
	claimed, err = service.claimApply(ctx, key, jobID, false)
	if err != nil {
		t.Fatal(err)
	}
	if claimed {
		t.Fatal("second apply claim acquired an in-progress reservation")
	}
}

// A cancelled apply is AMBIGUOUS: the Zotio child may have mutated Zotero
// before the context died, so it is not a definitive failure. The plan is
// retained and the ambiguous reservation blocks a silent retry that would
// duplicate attachments or library entries; reconciliation must verify Zotero's
// current state before the mutation may be re-issued. Failed applies remain
// definitive and invalidating (see TestFailedManifestApplyInvalidatesCachedDerivation).
func TestCancelledApplyFinalizesClaimAndReplans(t *testing.T) {
	var cancel context.CancelFunc
	cli := &planCLI{
		preview: `{"ok":true,"mode":"preview","plan":{"summary":{"planned":1,"no_op":0,"invalid":0}},"result":null}`,
		apply:   `{"ok":true,"mode":"apply","plan":{"summary":{"planned":1}},"result":{"summary":{"applied":1,"no_op":0,"conflicts":0,"failed":0},"items":[{"key":"AB12CD34","status":"applied","reason":{"item_key":"AT56CH90","upload":"uploaded"}}]}}`,
	}
	cli.applyFn = func(ctx context.Context) (json.RawMessage, error) {
		cancel()
		return nil, ctx.Err()
	}
	service, jobID := readyPlanService(t, "AB12CD34", cli)
	plans, err := service.PlanJobs(context.Background(), []string{jobID})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	plan := plans[0]
	if _, err := service.Apply(ctx, plan.ID, plan.ConfirmationSHA256); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled apply error = %v", err)
	}
	var raw string
	if err := service.Store.DB().QueryRow(
		`SELECT result_json FROM exports WHERE kind = 'zotio_apply' AND idempotency_key = ?`,
		"zotio_apply:"+plan.ID+":"+plan.ConfirmationSHA256,
	).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var recorded ApplyResult
	if err := json.Unmarshal([]byte(raw), &recorded); err != nil {
		t.Fatal(err)
	}
	if recorded.Status != "ambiguous" {
		t.Fatalf("cancelled apply record = %+v, want ambiguous", recorded)
	}
	// Plan is retained, not invalidated, so a silent retry cannot duplicate.
	if _, err := os.Stat(filepath.Join(service.DataDir, "zotio", "plans", plan.ID+".json")); err != nil {
		t.Fatalf("ambiguous apply deleted its plan: %v", err)
	}
	var planCount int
	if err := service.Store.DB().QueryRow(`SELECT count(*) FROM exports WHERE kind='zotio_plan'`).Scan(&planCount); err != nil {
		t.Fatal(err)
	}
	if planCount != 1 {
		t.Fatalf("plan rows after ambiguous = %d, want 1 retained", planCount)
	}
	// Re-applying the same plan must replay the ambiguous error, not re-issue
	// the mutation. A new PlanJobs for the same job converges on the same
	// retained plan, so it is also blocked.
	if _, err := service.Apply(context.Background(), plan.ID, plan.ConfirmationSHA256); !isUnconfirmed(err) {
		t.Fatalf("replayed ambiguous apply err = %v, want an unconfirmed-apply error", err)
	}
	if cli.applyCalls != 1 {
		t.Fatalf("ambiguous replay re-issued Zotio mutation: applyCalls=%d want 1", cli.applyCalls)
	}
	replanned, err := service.PlanJobs(context.Background(), []string{jobID})
	if err != nil {
		t.Fatal(err)
	}
	if replanned[0].ID != plan.ID {
		t.Fatalf("ambiguous apply should retain its plan: got %s want %s", replanned[0].ID, plan.ID)
	}
	if _, err := service.Apply(context.Background(), replanned[0].ID, replanned[0].ConfirmationSHA256); !isUnconfirmed(err) {
		t.Fatalf("replanned ambiguous apply err = %v, want an unconfirmed-apply error", err)
	}
	if cli.applyCalls != 1 {
		t.Fatalf("replanned ambiguous should not have re-issued: applyCalls=%d", cli.applyCalls)
	}
}

func TestMaterializePrivateFileCopiesSource(t *testing.T) {
	source := filepath.Join(t.TempDir(), "source.pdf")
	target := filepath.Join(t.TempDir(), "target.pdf")
	contents := []byte("immutable artifact contents")
	if err := os.WriteFile(source, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	expected := fmt.Sprintf("%x", sha256.Sum256(contents))
	if err := materializePrivateFile(source, target, expected); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("mutated staging file"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(contents) {
		t.Fatalf("source changed through staged file: %q", got)
	}
}

// A staged copy that does not match the artifact digest must not be left at the
// destination: the manifest treats a present target as the verified artifact,
// so a retained mismatch publishes corrupt bytes under a trusted name.
func TestMaterializePrivateFileRemovesTargetOnSHAMismatch(t *testing.T) {
	source := filepath.Join(t.TempDir(), "source.pdf")
	target := filepath.Join(t.TempDir(), "target.pdf")
	if err := os.WriteFile(source, []byte("artifact contents"), 0o600); err != nil {
		t.Fatal(err)
	}
	wrong := fmt.Sprintf("%x", sha256.Sum256([]byte("a different artifact")))
	err := materializePrivateFile(source, target, wrong)
	if err == nil {
		t.Fatal("mismatched digest accepted")
	}
	if _, statErr := os.Stat(target); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("target survived a failed verification: stat err = %v", statErr)
	}
}

// New-item creation must never reach zotio's "web" route in stored mode. That
// route uploads the attachment into Zotero's own file storage, which ignores
// the file storage the operator configured in Zotero: for a WebDAV user it
// silently consumes a storage plan they never chose to use, and when it fills,
// filing stops entirely with a bare HTTP 413. "auto" fell back to it whenever
// the desktop was closed or could not resolve the collection, so stored mode
// asks for "connector", which fails closed instead.
//
// A linked-file create goes through the Web API whatever "--via" says and
// uploads nothing, so it asks for no route and never waits for the desktop.
func TestNewItemPlanAsksForConnectorInStoredModeOnly(t *testing.T) {
	for _, tc := range []struct {
		mode, wantVia string
	}{{mode: "stored", wantVia: "connector"}, {mode: "linked-file"}} {
		t.Run(tc.mode, func(t *testing.T) {
			cli := &planCLI{
				manifest: `{"schema_version":2,"entries":[{"path":"paper.pdf","classification":"new","action":"create","identifier_type":"doi","identifier":"10.1002/example","status":"resolved","item":{"itemType":"journalArticle","title":"Example Paper","DOI":"10.1002/example"}}]}`,
				preview:  `{"ok":true,"mode":"preview","plan":{"summary":{"planned":1,"no_op":0,"invalid":0}},"result":null}`,
			}
			service, jobID := readyPlanService(t, "", cli)
			service.AttachmentMode = tc.mode
			plans, err := service.PlanJobs(context.Background(), []string{jobID})
			if err != nil {
				t.Fatal(err)
			}
			for name, args := range map[string][]string{
				"preview": plans[0].PreviewArgs,
				"apply":   plans[0].ApplyArgs,
			} {
				via := slices.Index(args, "--via")
				if tc.wantVia == "" {
					if via >= 0 {
						t.Fatalf("%s args = %v, want no --via", name, args)
					}
					continue
				}
				if via < 0 || via+1 >= len(args) || args[via+1] != tc.wantVia {
					t.Fatalf("%s args = %v, want --via %s", name, args, tc.wantVia)
				}
			}
		})
	}
}

// A cached plan is replayed verbatim, so anything that decides where the file
// lands must take part in its identity. Changing the route while the key
// ignored it left every already-planned paper — 159 of them on the machine
// where this was found — still pointed at Zotero's cloud storage, so the fix
// would have applied only to papers acquired afterwards.
func TestPlanIdempotencyKeyDistinguishesRoute(t *testing.T) {
	base := planIdempotencyKey("job_1", "sha", "stored", "", "auto")
	if base == planIdempotencyKey("job_1", "sha", "stored", "", "web") {
		t.Fatal("plan cache key ignores the route: a route change would reuse plans aimed at the old destination")
	}
	if !strings.Contains(base, "auto") {
		t.Fatalf("key = %q, want the route in it", base)
	}
	for name, other := range map[string]string{
		"job":             planIdempotencyKey("job_2", "sha", "stored", "", "auto"),
		"artifact":        planIdempotencyKey("job_1", "sha2", "stored", "", "auto"),
		"attachment mode": planIdempotencyKey("job_1", "sha", "linked-file", "", "auto"),
		"collection":      planIdempotencyKey("job_1", "sha", "stored", "COLL1234", "auto"),
	} {
		if base == other {
			t.Fatalf("plan cache key ignores the %s", name)
		}
	}
}

func TestFailedManifestApplyInvalidatesCachedDerivation(t *testing.T) {
	invalidManifest := `{"schema_version":2,"entries":[{"path":"paper.pdf","classification":"new","action":"create","identifier_type":"doi","identifier":"10.1002/example","status":"resolved","item":{"itemType":"document","title":"Example Paper","publicationTitle":"not allowed for document"}}]}`
	correctedManifest := `{"schema_version":2,"entries":[{"path":"paper.pdf","classification":"new","action":"create","identifier_type":"doi","identifier":"10.1002/example","status":"resolved","item":{"itemType":"journalArticle","title":"Example Paper","DOI":"10.1002/example"}}]}`
	validationError := "publicationTitle is not valid for itemType document"
	cli := &planCLI{
		manifest: invalidManifest,
		preview:  `{"ok":true,"mode":"preview","plan":{"summary":{"planned":1,"no_op":0,"invalid":0}},"result":null}`,
		apply:    `{"ok":false,"mode":"apply","plan":{"summary":{"planned":1}},"result":{"summary":{"applied":0,"no_op":0,"conflicts":0,"failed":1},"items":[{"status":"failed","reason":"` + validationError + `"}]}}`,
		applyErr: fmt.Errorf("mutation incomplete"),
	}
	service, jobID := readyPlanService(t, "", cli)
	plans, err := service.PlanJobs(context.Background(), []string{jobID})
	if err != nil {
		t.Fatal(err)
	}
	failedPlan := plans[0]
	failedManifestPath := failedPlan.ManifestPath
	failedPlanPath := filepath.Join(service.DataDir, "zotio", "plans", failedPlan.ID+".json")

	if _, err := service.Apply(context.Background(), failedPlan.ID, failedPlan.ConfirmationSHA256); err == nil || !strings.Contains(err.Error(), validationError) {
		t.Fatalf("initial apply error = %v", err)
	}
	if _, err := os.Stat(failedManifestPath); !os.IsNotExist(err) {
		t.Fatalf("failed manifest still exists: %v", err)
	}
	if _, err := os.Stat(failedPlanPath); !os.IsNotExist(err) {
		t.Fatalf("failed plan still exists: %v", err)
	}
	var planCount int
	if err := service.Store.DB().QueryRow(`SELECT count(*) FROM exports WHERE kind = 'zotio_plan'`).Scan(&planCount); err != nil {
		t.Fatal(err)
	}
	if planCount != 0 {
		t.Fatalf("cached plan rows = %d, want 0", planCount)
	}
	var recordedFailure string
	if err := service.Store.DB().QueryRow(`SELECT result_json FROM exports WHERE kind = 'zotio_apply'`).Scan(&recordedFailure); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(recordedFailure, `"status":"failed"`) || !strings.Contains(recordedFailure, validationError) {
		t.Fatalf("recorded failure = %s", recordedFailure)
	}

	cli.manifest = correctedManifest
	cli.apply = `{"ok":true,"mode":"apply","plan":{"summary":{"planned":1}},"result":{"summary":{"applied":1,"no_op":0,"conflicts":0,"failed":0},"items":[{"status":"applied","reason":{"via":"web","parent_key":"PA12RE34","attachment_key":"AT56CH90"}}]}}`
	cli.applyErr = nil
	replanned, err := service.PlanJobs(context.Background(), []string{jobID})
	if err != nil {
		t.Fatal(err)
	}
	if len(replanned) != 1 || replanned[0].ID == failedPlan.ID || cli.resolveCalls != 2 {
		t.Fatalf("replanned=%+v failedPlan=%+v resolveCalls=%d", replanned, failedPlan, cli.resolveCalls)
	}
	correctedPlan := replanned[0]
	stagedManifest, err := os.ReadFile(correctedPlan.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(stagedManifest) != correctedManifest+"\n" {
		t.Fatalf("staged manifest = %s", stagedManifest)
	}
	applied, err := service.Apply(context.Background(), correctedPlan.ID, correctedPlan.ConfirmationSHA256)
	if err != nil {
		t.Fatal(err)
	}
	if applied.Status != "applied" || applied.ParentKey != "PA12RE34" || applied.AttachmentKey != "AT56CH90" {
		t.Fatalf("applied = %+v", applied)
	}
	replay, err := service.Apply(context.Background(), correctedPlan.ID, correctedPlan.ConfirmationSHA256)
	if err != nil || replay.Status != "applied" || cli.applyCalls != 2 {
		t.Fatalf("replay=%+v err=%v applyCalls=%d", replay, err, cli.applyCalls)
	}
	manifestAfterReplay, err := os.ReadFile(correctedPlan.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(manifestAfterReplay) != string(stagedManifest) {
		t.Fatalf("successful replay changed manifest: before=%s after=%s", stagedManifest, manifestAfterReplay)
	}
}

func TestManifestCreatePlanStagesDOIAndReturnsBothKeys(t *testing.T) {
	cli := &planCLI{
		manifest: `{"schema_version":2,"entries":[{"path":"paper.pdf","classification":"new","action":"create","identifier_type":"doi","identifier":"10.1002/example","status":"resolved","item":{"itemType":"journalArticle","title":"Example Paper","DOI":"10.1002/example"}}]}`,
		preview:  `{"ok":true,"mode":"preview","plan":{"summary":{"planned":1,"no_op":0,"invalid":0}},"result":null}`,
		apply:    `{"ok":true,"mode":"apply","plan":{"summary":{"planned":1}},"result":{"summary":{"applied":1,"no_op":0,"conflicts":0,"failed":0},"items":[{"status":"applied","reason":{"via":"web","parent_key":"PA12RE34","attachment_key":"AT56CH90"}}]}}`,
	}
	service, jobID := readyPlanService(t, "", cli)
	plans, err := service.PlanJobs(context.Background(), []string{jobID})
	if err != nil {
		t.Fatal(err)
	}
	plan := plans[0]
	if plan.Route != "manifest_create" || cli.syncCalls != 1 || cli.resolveCalls != 1 || !strings.Contains(filepath.Base(plan.ManifestPath), plan.ArtifactSHA256) {
		t.Fatalf("plan=%+v syncCalls=%d resolveCalls=%d", plan, cli.syncCalls, cli.resolveCalls)
	}
	staged := filepath.Join(cli.lastResolveAt, "10.1002%2Fexample.pdf")
	if _, err := os.Stat(staged); err != nil {
		t.Fatalf("staged DOI PDF: %v", err)
	}
	result, err := service.Apply(context.Background(), plan.ID, plan.ConfirmationSHA256)
	if err != nil {
		t.Fatal(err)
	}
	if result.ParentKey != "PA12RE34" || result.AttachmentKey != "AT56CH90" {
		t.Fatalf("result = %+v", result)
	}
}

func TestManifestDuplicatePlanReturnsNoOpWithoutAttachment(t *testing.T) {
	cli := &planCLI{
		manifest: `{"schema_version":2,"entries":[{"classification":"duplicate","action":"skip","matched_key":"AB12CD34","identifier":"10.1002/example","status":"resolved"}]}`,
		missing:  func() ([]MissingPDFItem, error) { return nil, nil },
		preview:  `{"ok":true,"mode":"preview","plan":{"summary":{"planned":0,"no_op":1,"invalid":0}},"result":null}`,
		apply:    `{"ok":true,"mode":"apply","plan":{"summary":{"planned":0,"no_op":1}},"result":{"summary":{"applied":0,"no_op":1,"conflicts":0,"failed":0},"items":[{"key":"AB12CD34","status":"no_op"}]}}`,
	}
	service, jobID := readyPlanService(t, "", cli)
	plans, err := service.PlanJobs(context.Background(), []string{jobID})
	if err != nil {
		t.Fatal(err)
	}
	if cli.syncCalls != 1 {
		t.Fatalf("syncCalls=%d, want 1", cli.syncCalls)
	}
	result, err := service.Apply(context.Background(), plans[0].ID, plans[0].ConfirmationSHA256)
	if err != nil {
		t.Fatal(err)
	}
	if plans[0].Route != "manifest_duplicate" || result.Status != "no_op" || result.ParentKey != "AB12CD34" || result.AttachmentKey != "" {
		t.Fatalf("plan=%+v result=%+v", plans[0], result)
	}
}

func TestPlanAndApplyFilesPolicyCollectionWithoutRollingBackImport(t *testing.T) {
	cli := &planCLI{
		preview:       `{"ok":true,"mode":"preview","plan":{"summary":{"planned":1,"no_op":0,"invalid":0}},"result":null}`,
		apply:         `{"ok":true,"mode":"apply","plan":{"summary":{"planned":1}},"result":{"summary":{"applied":1,"no_op":0,"conflicts":0,"failed":0},"items":[{"key":"AB12CD34","status":"applied","reason":{"item_key":"AT56CH90","upload":"uploaded"}}]}}`,
		collectionErr: errors.New("collection service unavailable"),
		// The keyed skip reads the missing-PDF queue: the item still lacks
		// its PDF, so the attach this test exercises proceeds.
		missing: func() ([]MissingPDFItem, error) { return []MissingPDFItem{{Key: "AB12CD34"}}, nil },
	}
	service, jobID := readyPlanService(t, "AB12CD34", cli)
	row, err := service.Bundle.Jobs.Get(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	row.Policy.Collection = "Reading"
	policyJSON, err := json.Marshal(row.Policy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Store.DB().Exec(`UPDATE jobs SET policy_json = ? WHERE id = ?`, string(policyJSON), jobID); err != nil {
		t.Fatal(err)
	}

	status, parentKey, attachmentKey, err := service.PlanAndApply(context.Background(), jobID)
	if err != nil {
		t.Fatalf("collection filing must not fail import: %v", err)
	}
	if status != "applied" || parentKey != "AB12CD34" || attachmentKey != "AT56CH90" || cli.collectionCalls != 1 {
		t.Fatalf("result=(%q,%q,%q) collection calls=%d", status, parentKey, attachmentKey, cli.collectionCalls)
	}
	events, err := service.Bundle.Jobs.Events(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range events {
		if event["kind"] != "zotio.collection_filing" {
			continue
		}
		detail, _ := event["detail"].(map[string]any)
		if detail["collection"] == "Reading" && detail["status"] == "error" {
			if detail["error_class"] != ErrorClassUnknown || detail["error_type"] == "" {
				t.Fatalf("collection filing detail = %#v", detail)
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("collection filing failure was not recorded: %+v", events)
	}
}

func TestFileCollectionSkipsQueueCollectionKey(t *testing.T) {
	cli := &planCLI{}
	service := &Service{CLI: cli}
	if _, err := service.fileCollection(context.Background(),
		&Plan{Collection: "ZX98YU76", CollectionIsKey: true},
		&ApplyResult{ParentKey: "AB12CD34"},
	); err != nil {
		t.Fatal(err)
	}
	if cli.collectionCalls != 0 {
		t.Fatalf("collection calls = %d, want 0", cli.collectionCalls)
	}
}

func TestFileCollectionFilesKeyShapedNameWithoutItemKey(t *testing.T) {
	cli := &planCLI{}
	service, jobID := readyPlanService(t, "", cli)
	if _, err := service.fileCollection(context.Background(),
		&Plan{JobID: jobID, Collection: "PAPERS24"},
		&ApplyResult{ParentKey: "AB12CD34"},
	); err != nil {
		t.Fatal(err)
	}
	if cli.collectionCalls != 1 {
		t.Fatalf("collection calls = %d, want 1", cli.collectionCalls)
	}
}
func setPolicyCollection(t *testing.T, service *Service, jobID, collection string) {
	t.Helper()
	row, err := service.Bundle.Jobs.Get(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	row.Policy.Collection = collection
	policyJSON, err := json.Marshal(row.Policy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Store.DB().Exec(`UPDATE jobs SET policy_json = ? WHERE id = ?`, string(policyJSON), jobID); err != nil {
		t.Fatal(err)
	}
}

// A missing-PDF queue job carries a Zotero collection key while a direct
// acquisition's key-shaped collection is a name. PlanJobs derives which one
// it is from the job's item key so fileCollection files the name and skips
// the key; both directions are pinned here because dropping either half of
// the rule files into the wrong place while the suite stays green.
func TestPlanJobsDerivesCollectionIsKeyFromItemKey(t *testing.T) {
	ctx := context.Background()
	preview := `{"ok":true,"mode":"preview","plan":{"summary":{"planned":1,"no_op":0,"invalid":0}},"result":null}`
	apply := `{"ok":true,"mode":"apply","plan":{"summary":{"planned":1}},"result":{"summary":{"applied":1,"no_op":0,"conflicts":0,"failed":0},"items":[{"key":"AB12CD34","status":"applied","reason":{"item_key":"AT56CH90","upload":"uploaded"}}]}}`
	manifest := `{"schema_version":2,"entries":[{"path":"paper.pdf","classification":"new","action":"create","identifier_type":"doi","identifier":"10.1002/example","status":"resolved","item":{"itemType":"journalArticle","title":"Example Paper","DOI":"10.1002/example"}}]}`

	t.Run("queue job treats a key-shaped collection as a key", func(t *testing.T) {
		cli := &planCLI{preview: preview, apply: apply}
		service, jobID := readyPlanService(t, "AB12CD34", cli)
		setPolicyCollection(t, service, jobID, "ZX98YU76")
		plans, err := service.PlanJobs(ctx, []string{jobID})
		if err != nil {
			t.Fatal(err)
		}
		if len(plans) != 1 || !plans[0].CollectionIsKey {
			t.Fatalf("CollectionIsKey = %+v, want true for a queue job", plans)
		}
		if _, err := service.fileCollection(ctx, plans[0], &ApplyResult{ParentKey: "AB12CD34"}); err != nil {
			t.Fatal(err)
		}
		if cli.collectionCalls != 0 {
			t.Fatalf("collection calls = %d, want 0: a queue key is not a name", cli.collectionCalls)
		}
	})

	t.Run("direct acquisition files a key-shaped collection name", func(t *testing.T) {
		cli := &planCLI{preview: preview, manifest: manifest}
		service, jobID := readyPlanService(t, "", cli)
		setPolicyCollection(t, service, jobID, "PAPERS24")
		plans, err := service.PlanJobs(ctx, []string{jobID})
		if err != nil {
			t.Fatal(err)
		}
		if len(plans) != 1 || plans[0].CollectionIsKey {
			t.Fatalf("CollectionIsKey = %+v, want false without an item key", plans)
		}
		if _, err := service.fileCollection(ctx, plans[0], &ApplyResult{ParentKey: "PA12RE34"}); err != nil {
			t.Fatal(err)
		}
		if cli.collectionCalls != 1 {
			t.Fatalf("collection calls = %d, want 1: a name must be filed", cli.collectionCalls)
		}
	})
}

// Apply refuses a plan whose acquisition was archived after planning: the
// cached plan must not file a PDF for an acquisition the operator shelved.
func TestApplyRefusesArchivedAcquisition(t *testing.T) {
	ctx := context.Background()
	cli := &planCLI{
		preview: `{"ok":true,"mode":"preview","plan":{"summary":{"planned":1,"no_op":0,"invalid":0}},"result":null}`,
		apply:   `{"ok":true,"mode":"apply","plan":{"summary":{"planned":1}},"result":{"summary":{"applied":1,"no_op":0,"conflicts":0,"failed":0},"items":[{"key":"AB12CD34","status":"applied","reason":{"item_key":"AT56CH90","upload":"uploaded"}}]}}`,
	}
	service, jobID := readyPlanService(t, "AB12CD34", cli)
	plans, err := service.PlanJobs(ctx, []string{jobID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Bundle.Jobs.Archive(ctx, jobID, true); err != nil {
		t.Fatal(err)
	}
	_, err = service.Apply(ctx, plans[0].ID, plans[0].ConfirmationSHA256)
	if !errors.Is(err, job.ErrConflict) || !strings.Contains(err.Error(), "acquisition is archived; restore it before filing") {
		t.Fatalf("archived apply = %v, want the archived-acquisition refusal", err)
	}
	if cli.applyCalls != 0 {
		t.Fatalf("apply calls = %d, want 0: an archived acquisition files nothing", cli.applyCalls)
	}
}

// Apply re-verifies the artifact bytes the plan was confirmed against: a
// replaced or corrupted artifact must stop the apply before any Zotero write.
func TestApplyRefusesChangedArtifact(t *testing.T) {
	ctx := context.Background()
	cli := &planCLI{
		preview: `{"ok":true,"mode":"preview","plan":{"summary":{"planned":1,"no_op":0,"invalid":0}},"result":null}`,
		apply:   `{"ok":true,"mode":"apply","plan":{"summary":{"planned":1}},"result":{"summary":{"applied":1,"no_op":0,"conflicts":0,"failed":0},"items":[{"key":"AB12CD34","status":"applied","reason":{"item_key":"AT56CH90","upload":"uploaded"}}]}}`,
	}
	service, jobID := readyPlanService(t, "AB12CD34", cli)
	plans, err := service.PlanJobs(ctx, []string{jobID})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(plans[0].ArtifactPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plans[0].ArtifactPath, []byte("replaced after planning"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = service.Apply(ctx, plans[0].ID, plans[0].ConfirmationSHA256)
	if err == nil || !strings.Contains(err.Error(), "verifying planned artifact") {
		t.Fatalf("changed-artifact apply = %v, want an artifact verification failure", err)
	}
	if cli.applyCalls != 0 {
		t.Fatalf("apply calls = %d, want 0: a changed artifact files nothing", cli.applyCalls)
	}
}

func enablePlanAutoImport(t *testing.T, service *Service, jobID, collection string) {
	t.Helper()
	row, err := service.Bundle.Jobs.Get(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	row.Policy.AutoImport = true
	row.Policy.Collection = collection
	policyJSON, err := json.Marshal(row.Policy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Store.DB().Exec(`UPDATE jobs SET policy_json = ? WHERE id = ?`, string(policyJSON), jobID); err != nil {
		t.Fatal(err)
	}
}

func zotioEventDetail(t *testing.T, service *Service, jobID, kind string) map[string]any {
	t.Helper()
	events, err := service.Bundle.Jobs.Events(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event["kind"] == kind {
			detail, ok := event["detail"].(map[string]any)
			if !ok {
				t.Fatalf("%s detail = %#v", kind, event["detail"])
			}
			return detail
		}
	}
	t.Fatalf("no %s event in %#v", kind, events)
	return nil
}

func TestPlanAndApplyAutoEnrichesAppliedParentOnce(t *testing.T) {
	cli := &planCLI{
		preview: `{"ok":true,"mode":"preview","plan":{"summary":{"planned":1,"no_op":0,"invalid":0}},"result":null}`,
		apply:   `{"ok":true,"mode":"apply","plan":{"summary":{"planned":1}},"result":{"summary":{"applied":1,"no_op":0,"conflicts":0,"failed":0},"items":[{"key":"AB12CD34","status":"applied","reason":{"item_key":"AT56CH90","upload":"uploaded"}}]}}`,
		// The keyed skip reads the missing-PDF queue: the item still lacks
		// its PDF, so the attach this test exercises proceeds.
		missing: func() ([]MissingPDFItem, error) { return []MissingPDFItem{{Key: "AB12CD34"}}, nil },
	}
	service, jobID := readyPlanService(t, "AB12CD34", cli)
	service.AutoEnrich = true
	enablePlanAutoImport(t, service, jobID, "Reading")

	status, parentKey, attachmentKey, err := service.PlanAndApply(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	if status != "applied" || parentKey != "AB12CD34" || attachmentKey != "AT56CH90" {
		t.Fatalf("result = (%q, %q, %q)", status, parentKey, attachmentKey)
	}
	wantArgs := []string{"--agent", "--yes", "items", "enrich", "--missing-doi", "--missing-abstract", "--keys", "AB12CD34"}
	if cli.enrichCalls != 1 || !slices.Equal(cli.enrichArgs, wantArgs) {
		t.Fatalf("enrich calls=%d args=%q, want %q", cli.enrichCalls, cli.enrichArgs, wantArgs)
	}
	if len(cli.callOrder) < 2 || !slices.Equal(cli.callOrder[:2], []string{"collection", "enrich"}) {
		t.Fatalf("command order = %q, want collection before enrich", cli.callOrder)
	}
	detail := zotioEventDetail(t, service, jobID, "zotio.enrich")
	if detail["status"] != "applied" || detail["summary"] == "" {
		t.Fatalf("enrich event = %#v", detail)
	}
	filing := zotioEventDetail(t, service, jobID, "zotio.collection_filing")
	if filing["status"] != "applied" || filing["collection"] != "Reading" {
		t.Fatalf("collection filing event = %#v", filing)
	}

	if _, _, _, err := service.PlanAndApply(context.Background(), jobID); err != nil {
		t.Fatal(err)
	}
	if cli.enrichCalls != 1 {
		t.Fatalf("replayed apply enriched %d times, want 1", cli.enrichCalls)
	}
}

func TestPlanAndApplyAutoEnrichFailureLeavesImportApplied(t *testing.T) {
	cli := &planCLI{
		preview:   `{"ok":true,"mode":"preview","plan":{"summary":{"planned":1,"no_op":0,"invalid":0}},"result":null}`,
		apply:     `{"ok":true,"mode":"apply","plan":{"summary":{"planned":1}},"result":{"summary":{"applied":1,"no_op":0,"conflicts":0,"failed":0},"items":[{"key":"AB12CD34","status":"applied","reason":{"item_key":"AT56CH90","upload":"uploaded"}}]}}`,
		enrichErr: errors.New("enrichment unavailable"),
		// The keyed skip reads the missing-PDF queue: the item still lacks
		// its PDF, so the attach this test exercises proceeds.
		missing: func() ([]MissingPDFItem, error) { return []MissingPDFItem{{Key: "AB12CD34"}}, nil },
	}
	service, jobID := readyPlanService(t, "AB12CD34", cli)
	service.AutoEnrich = true
	enablePlanAutoImport(t, service, jobID, "")

	status, parentKey, attachmentKey, err := service.PlanAndApply(context.Background(), jobID)
	if err != nil {
		t.Fatalf("enrichment failure must not fail import: %v", err)
	}
	if status != "applied" || parentKey != "AB12CD34" || attachmentKey != "AT56CH90" {
		t.Fatalf("result = (%q, %q, %q)", status, parentKey, attachmentKey)
	}
	detail := zotioEventDetail(t, service, jobID, "zotio.enrich")
	if detail["status"] != "error" || detail["summary"] == "" || detail["error_type"] == "" || detail["error_class"] != ErrorClassUnknown {
		t.Fatalf("enrich failure event = %#v", detail)
	}
}

func TestPlanAndApplyAutoEnrichCanBeDisabled(t *testing.T) {
	cli := &planCLI{
		preview: `{"ok":true,"mode":"preview","plan":{"summary":{"planned":1,"no_op":0,"invalid":0}},"result":null}`,
		apply:   `{"ok":true,"mode":"apply","plan":{"summary":{"planned":1}},"result":{"summary":{"applied":1,"no_op":0,"conflicts":0,"failed":0},"items":[{"key":"AB12CD34","status":"applied","reason":{"item_key":"AT56CH90","upload":"uploaded"}}]}}`,
		// The keyed skip reads the missing-PDF queue: the item still lacks
		// its PDF, so the attach this test exercises proceeds.
		missing: func() ([]MissingPDFItem, error) { return []MissingPDFItem{{Key: "AB12CD34"}}, nil },
	}
	service, jobID := readyPlanService(t, "AB12CD34", cli)
	enablePlanAutoImport(t, service, jobID, "")

	if status, _, _, err := service.PlanAndApply(context.Background(), jobID); err != nil || status != "applied" {
		t.Fatalf("result = (%q, %v)", status, err)
	}
	if cli.enrichCalls != 0 {
		t.Fatalf("disabled auto-enrich calls = %d, want 0", cli.enrichCalls)
	}
}

// lockedCLI serializes planCLI access so concurrent Service calls exercise the
// exports-ledger conflict handling without racing the fake CLI's counters.
type lockedCLI struct {
	mu    sync.Mutex
	inner *planCLI
}

func (c *lockedCLI) Preflight(ctx context.Context) (*PreflightResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inner.Preflight(ctx)
}
func (c *lockedCLI) MissingPDF(ctx context.Context, collection string, limit int) ([]MissingPDFItem, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inner.MissingPDF(ctx, collection, limit)
}
func (c *lockedCLI) MissingPDFKeys(ctx context.Context, keys []string) ([]MissingPDFItem, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inner.MissingPDFKeys(ctx, keys)
}
func (c *lockedCLI) GetItem(ctx context.Context, key string) (*Item, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inner.GetItem(ctx, key)
}
func (c *lockedCLI) Sync(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inner.Sync(ctx)
}
func (c *lockedCLI) RunJSON(ctx context.Context, args ...string) (json.RawMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inner.RunJSON(ctx, args...)
}

func TestPlanJobsConcurrentSameJobConverge(t *testing.T) {
	inner := &planCLI{
		preview: `{"ok":true,"mode":"preview","plan":{"summary":{"planned":1,"no_op":0,"invalid":0}},"result":null}`,
	}
	service, jobID := readyPlanService(t, "AB12CD34", &lockedCLI{inner: inner})

	// Materialize the bundle artifact once up front: bundle export uses an
	// O_EXCL create that is not concurrency-safe for the same job, an FS concern
	// unrelated to the exports-ledger convergence under test. Warming it (idempotent
	// once the file exists) lets both goroutines reach recordPlan's ON CONFLICT path.
	if _, _, err := service.Bundle.Export(context.Background(), jobID, ""); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	plans := make([][]*Plan, 2)
	errs := make([]error, 2)
	start := make(chan struct{})
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			plans[i], errs[i] = service.PlanJobs(context.Background(), []string{jobID})
		}()
	}
	close(start)
	wg.Wait()

	for i := range 2 {
		if errs[i] != nil {
			t.Fatalf("PlanJobs[%d] err = %v", i, errs[i])
		}
		if len(plans[i]) != 1 || plans[i][0].ID == "" {
			t.Fatalf("PlanJobs[%d] = %+v", i, plans[i])
		}
	}
	// Both concurrent callers must converge on one canonical recorded plan
	// rather than one failing on the unique idempotency_key constraint.
	if plans[0][0].ID != plans[1][0].ID {
		t.Fatalf("plans diverged: %s vs %s", plans[0][0].ID, plans[1][0].ID)
	}
	var planRows int
	if err := service.Store.DB().QueryRow(`SELECT count(*) FROM exports WHERE kind='zotio_plan'`).Scan(&planRows); err != nil {
		t.Fatal(err)
	}
	if planRows != 1 {
		t.Fatalf("ledger zotio_plan rows = %d, want 1", planRows)
	}
}

func TestApplyInFlightReservationConflictIsRetryable(t *testing.T) {
	// A second Apply that finds another worker's reservation without a recorded
	// result must surface an explicit retryable conflict instead of (nil,nil):
	// the error wraps job.ErrConflict and classifies as a reservation conflict
	// so outer retry logic backs off rather than synthesizing a spurious failure
	// over an in-flight mutation. The write must not run a second time.
	cli := &planCLI{
		preview: `{"ok":true,"mode":"preview","plan":{"summary":{"planned":1,"no_op":0,"invalid":0}},"result":null}`,
		apply:   `{"ok":true,"mode":"apply","plan":{"summary":{"planned":1}},"result":{"summary":{"applied":1,"no_op":0,"conflicts":0,"failed":0},"items":[{"key":"AB12CD34","status":"applied","reason":{"item_key":"AT56CH90","upload":"uploaded"}}]}}`,
	}
	service, jobID := readyPlanService(t, "AB12CD34", cli)
	plans, err := service.PlanJobs(context.Background(), []string{jobID})
	if err != nil {
		t.Fatal(err)
	}
	plan := plans[0]
	// Take the reservation without recording a result: the state another
	// worker is in while its Zotero write is still running.
	claimed, err := service.claimApply(context.Background(), "zotio_apply:"+plan.ID+":"+plan.ConfirmationSHA256, jobID, false)
	if err != nil || !claimed {
		t.Fatalf("claimApply = %v, %v", claimed, err)
	}
	result, err := service.Apply(context.Background(), plan.ID, plan.ConfirmationSHA256)
	if result != nil {
		t.Fatalf("result = %+v, want nil", result)
	}
	if err == nil {
		t.Fatal("expected non-nil retryable conflict error")
	}
	if !errors.Is(err, job.ErrConflict) {
		t.Fatalf("error is not errors.Is job.ErrConflict: %v", err)
	}
	if info := ErrorInfoFrom(err); info.Class != ErrorClassReservationConflict {
		t.Fatalf("class = %q, want %q", info.Class, ErrorClassReservationConflict)
	}
	if !strings.Contains(err.Error(), "reservation for plan") || !strings.Contains(err.Error(), "is in progress") {
		t.Fatalf("message = %q", err.Error())
	}
	if cli.applyCalls != 0 {
		t.Fatalf("applyCalls = %d, want 0", cli.applyCalls)
	}
}

func TestDeadlineExceededApplyIsAmbiguousAndDistinctFromDefinitiveFailure(t *testing.T) {
	// Definitive failure: non-zero Zotio exit with known reason -> status failed, plan invalidated, retry re-derives.
	cli := &planCLI{
		preview:  `{"ok":true,"mode":"preview","plan":{"summary":{"planned":1,"no_op":0,"invalid":0}},"result":null}`,
		apply:    `{"ok":false,"mode":"apply","plan":{"summary":{"planned":1}},"result":{"summary":{"applied":0,"failed":1},"items":[{"status":"failed","reason":"quota exceeded"}]}}`,
		applyErr: errors.New("zotio import apply: quota exceeded"),
	}
	service, jobID := readyPlanService(t, "AB12CD34", cli)
	plans, err := service.PlanJobs(context.Background(), []string{jobID})
	if err != nil {
		t.Fatal(err)
	}
	plan := plans[0]
	if _, err := service.Apply(context.Background(), plan.ID, plan.ConfirmationSHA256); err == nil || !strings.Contains(err.Error(), "quota exceeded") {
		t.Fatalf("definitive apply err = %v", err)
	}
	var failedRaw string
	if err := service.Store.DB().QueryRow(`SELECT result_json FROM exports WHERE kind='zotio_apply'`).Scan(&failedRaw); err != nil {
		t.Fatal(err)
	}
	var failed ApplyResult
	if err := json.Unmarshal([]byte(failedRaw), &failed); err != nil {
		t.Fatal(err)
	}
	if failed.Status != "failed" {
		t.Fatalf("definitive failure status = %q, want failed", failed.Status)
	}
	if _, err := os.Stat(filepath.Join(service.DataDir, "zotio", "plans", plan.ID+".json")); !os.IsNotExist(err) {
		t.Fatalf("failed plan still exists: %v", err)
	}

	// Ambiguous: context deadline -> status ambiguous, plan retained, replay does not re-issue mutation.
	deadlineCLI := &planCLI{
		preview: `{"ok":true,"mode":"preview","plan":{"summary":{"planned":1,"no_op":0,"invalid":0}},"result":null}`,
	}
	deadlineCLI.applyFn = func(ctx context.Context) (json.RawMessage, error) {
		return json.RawMessage(`{"partial":true}`), context.DeadlineExceeded
	}
	service2, jobID2 := readyPlanService(t, "AB12CD34", deadlineCLI)
	plans2, err := service2.PlanJobs(context.Background(), []string{jobID2})
	if err != nil {
		t.Fatal(err)
	}
	plan2 := plans2[0]
	if _, err := service2.Apply(context.Background(), plan2.ID, plan2.ConfirmationSHA256); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline apply err = %v, want DeadlineExceeded", err)
	}
	var ambRaw string
	if err := service2.Store.DB().QueryRow(`SELECT result_json FROM exports WHERE kind='zotio_apply'`).Scan(&ambRaw); err != nil {
		t.Fatal(err)
	}
	var amb ApplyResult
	if err := json.Unmarshal([]byte(ambRaw), &amb); err != nil {
		t.Fatal(err)
	}
	if amb.Status != "ambiguous" {
		t.Fatalf("timeout status = %q, want ambiguous", amb.Status)
	}
	if _, err := os.Stat(filepath.Join(service2.DataDir, "zotio", "plans", plan2.ID+".json")); err != nil {
		t.Fatalf("ambiguous apply deleted its plan: %v", err)
	}
	if _, err := service2.Apply(context.Background(), plan2.ID, plan2.ConfirmationSHA256); !isUnconfirmed(err) {
		t.Fatalf("ambiguous replay err = %v, want an unconfirmed-apply error", err)
	}
	if deadlineCLI.applyCalls != 1 {
		t.Fatalf("ambiguous replay re-issued mutation: applyCalls=%d want 1", deadlineCLI.applyCalls)
	}
	// A failed apply is reclaimable by claimApply; an ambiguous one is not.
	if claimed, _ := service.claimApply(context.Background(), "zotio_apply:"+plan.ID+":"+plan.ConfirmationSHA256, jobID, false); !claimed {
		t.Fatal("failed apply should be reclaimable")
	}
	if claimed, _ := service2.claimApply(context.Background(), "zotio_apply:"+plan2.ID+":"+plan2.ConfirmationSHA256, jobID2, false); claimed {
		t.Fatal("ambiguous apply should not be reclaimable as failed")
	}
}

func TestMaterializePrivateFileConcurrentSameTargetConverges(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source.pdf")
	target := filepath.Join(dir, "staging", "job", "sha", "paper.pdf")
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	contents := []byte("%PDF concurrent staging")
	if err := os.WriteFile(source, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	expected := fmt.Sprintf("%x", sha256.Sum256(contents))
	var wg sync.WaitGroup
	errs := make([]error, 2)
	start := make(chan struct{})
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			errs[idx] = materializePrivateFile(source, target, expected)
		}(i)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("materialize[%d] err = %v", i, err)
		}
	}
	if err := verifyFileSHA256(target, expected); err != nil {
		t.Fatalf("target digest after concurrent materialize: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(contents) {
		t.Fatalf("target contents = %q, want %q", got, contents)
	}
}

func materializeLockCount() int {
	materializeLocks.Lock()
	defer materializeLocks.Unlock()
	return len(materializeLocks.locks)
}

func materializeLockEntry(path string) (*materializeLock, int) {
	materializeLocks.Lock()
	defer materializeLocks.Unlock()
	lock := materializeLocks.locks[path]
	if lock == nil {
		return nil, 0
	}
	return lock, lock.refs
}

func TestMaterializePrivateFileReleasesLockRegistryForUniqueTargets(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source.pdf")
	contents := []byte("%PDF unique staging targets")
	if err := os.WriteFile(source, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	expected := fmt.Sprintf("%x", sha256.Sum256(contents))
	const targets = 64
	var wg sync.WaitGroup
	errs := make([]error, targets)
	start := make(chan struct{})
	for i := range targets {
		// Staging targets are lifetime-unique: one job ID plus one digest each.
		target := filepath.Join(dir, fmt.Sprintf("job%d", i), strings.Repeat("a", 64), "paper.pdf")
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func(idx int, target string) {
			defer wg.Done()
			<-start
			errs[idx] = materializePrivateFile(source, target, expected)
		}(i, target)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("materialize[%d] err = %v", i, err)
		}
	}
	if n := materializeLockCount(); n != 0 {
		t.Fatalf("lock registry retained %d entries after %d unique targets, want 0", n, targets)
	}
}

func TestMaterializeLockWaiterAcquiresTheReleasedMutex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job", strings.Repeat("b", 64), "paper.pdf")
	releaseHolder := lockMaterializeTarget(path)
	holder, refs := materializeLockEntry(path)
	if holder == nil || refs != 1 {
		t.Fatalf("holder entry present=%t refs=%d, want one live entry", holder != nil, refs)
	}
	acquired := make(chan func(), 1)
	go func() { acquired <- lockMaterializeTarget(path) }()

	deadline := time.Now().Add(5 * time.Second)
	for {
		entry, refs := materializeLockEntry(path)
		if entry != holder {
			t.Fatalf("waiter registered against a second mutex for the same target")
		}
		if refs == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("waiter never registered: refs=%d", refs)
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case <-acquired:
		t.Fatal("waiter acquired the target while the holder still held it")
	case <-time.After(20 * time.Millisecond):
	}

	releaseHolder()
	var releaseWaiter func()
	select {
	case releaseWaiter = <-acquired:
	case <-time.After(5 * time.Second):
		t.Fatal("waiter never acquired the released lock")
	}
	entry, refs := materializeLockEntry(path)
	if entry != holder {
		t.Fatal("waiter holds a different mutex than the holder released")
	}
	if refs != 1 {
		t.Fatalf("refs after holder release = %d, want 1", refs)
	}
	releaseWaiter()
	if n := materializeLockCount(); n != 0 {
		t.Fatalf("lock registry retained %d entries after the last release, want 0", n)
	}
}

func TestPlanAndApplySkipsWhenLibraryAlreadyHasPDF(t *testing.T) {
	cli := &fakeCLI{
		find: map[string]json.RawMessage{
			"doi:10.1002/example": json.RawMessage(`[{"key":"AB12CD34","data":{}}]`),
		},
	}
	service, jobID := readyPlanService(t, "", cli)
	status, parent, attach, err := service.PlanAndApply(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	if status != "duplicate" || parent != "AB12CD34" || attach != "" {
		t.Fatalf("status=%q parent=%q attach=%q", status, parent, attach)
	}
	row, err := service.Bundle.Jobs.Get(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	if row.State != job.StateImported {
		t.Fatalf("state = %s, want imported", row.State)
	}
}

// A failed ownership lookup on the identifier route must not read as "not
// owned" and plan a create: the library may already hold the paper, and a
// blind create would duplicate it. The import errors for the retrier
// instead. On the old code the error was swallowed and the create ran.
func TestPlanAndApplyDefersUnkeyedItemWhenOwnershipLookupFails(t *testing.T) {
	ctx := context.Background()
	broken := &lookupFailCLI{}
	broken.manifest = reconcileManifest
	broken.preview = reconcilePreview
	broken.apply = reconcileCreated
	service, jobID := readyPlanService(t, "", broken)
	status, _, _, err := service.PlanAndApply(ctx, jobID)
	if err == nil {
		t.Fatal("PlanAndApply err = nil, want the ownership lookup failure to defer the import")
	}
	if status == "duplicate" || status == "applied" {
		t.Fatalf("status = %q, want no import outcome on an unknown library", status)
	}
	if broken.previewCalls != 0 || broken.applyCalls != 0 {
		t.Fatalf("preview=%d apply=%d, want no Zotero mutation planned on an unknown library", broken.previewCalls, broken.applyCalls)
	}
	row, err := service.Bundle.Jobs.Get(ctx, jobID)
	if err != nil {
		t.Fatal(err)
	}
	if row.State == job.StateImported {
		t.Fatal("job imported although library ownership could not be read")
	}
}

func TestPlanAndApplySkipsDOIOnlyReadyJobWhenLibraryAlreadyHasPDF(t *testing.T) {
	cli := &fakeCLI{
		find: map[string]json.RawMessage{
			"doi:10.1002/example": json.RawMessage(`[{"key":"AB12CD34","data":{}}]`),
		},
	}
	service, jobID := readyPlanService(t, "", cli)
	if _, err := service.Store.DB().Exec(`UPDATE work_requests SET title = '', authors_json = '[]' WHERE id = (SELECT work_request_id FROM jobs WHERE id = ?)`, jobID); err != nil {
		t.Fatal(err)
	}
	status, parent, _, err := service.PlanAndApply(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	if status != "duplicate" || parent != "AB12CD34" {
		t.Fatalf("status=%q parent=%q", status, parent)
	}
}

func readyPlanServiceWork(t *testing.T, zotioKey string, cli CLI, w work.Work) (*Service, string) {
	t.Helper()
	ctx := context.Background()
	dataDir := storetest.DataDir(t)
	db, err := store.Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	jobs := &job.Store{S: db}
	artifacts, err := artifact.New(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	requestID := "request_plan_" + job.NewID("wr")
	jobID, err := jobs.CreateRequest(ctx, requestID, w, zotioKey, "", job.Policy{AccessMode: "conservative", DesiredVersion: "any", FetchMaxBytes: 1 << 20}, nil, job.PrincipalUnknown)
	if err != nil {
		t.Fatal(err)
	}
	_, err = jobs.InsertCandidates(ctx, jobID, []job.Candidate{{
		JobID: jobID, Source: "unpaywall", URLRedacted: redact.URL("https://example.test/paper.pdf"), URLKey: "url-key",
		LandingRedacted: "https://example.test/article", Version: "published", AccessBasis: "open_access",
		ReuseLicense: "cc-by-4.0", ExpectedMIME: "application/pdf", Direct: true, IdentityConfidence: 1,
	}})
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := jobs.NextPendingCandidate(ctx, jobID)
	if err != nil || candidate == nil {
		t.Fatalf("candidate = %+v, %v", candidate, err)
	}
	if err := jobs.MarkCandidate(ctx, candidate.ID, "accepted"); err != nil {
		t.Fatal(err)
	}
	quarantine, err := artifacts.QuarantineDir(jobID)
	if err != nil {
		t.Fatal(err)
	}
	temp := filepath.Join(quarantine, "paper.tmp")
	body := []byte("%PDF-1.4\nfixture " + w.Describe() + "\n%%EOF")
	if err := os.WriteFile(temp, body, 0o600); err != nil {
		t.Fatal(err)
	}
	sha, _, err := artifact.HashFile(temp)
	if err != nil {
		t.Fatal(err)
	}
	artifactPath, _, err := artifacts.Promote(temp, sha)
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.UpsertArtifact(ctx, job.Artifact{
		SHA256: sha, SizeBytes: int64(len(body)), MIME: "application/pdf", PageCount: 1,
		TextChars: 1000, IdentityResult: "pass", Path: artifactPath,
	}); err != nil {
		t.Fatal(err)
	}
	for _, edge := range [][2]string{{job.StateQueued, job.StateResolving}, {job.StateResolving, job.StateFetching}, {job.StateFetching, job.StateValidating}} {
		if err := jobs.Transition(ctx, jobID, edge[0], edge[1], nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := jobs.Transition(ctx, jobID, job.StateValidating, job.StateReady, nil, job.WithCandidate(candidate.ID), job.WithArtifact(sha)); err != nil {
		t.Fatal(err)
	}
	exporter := &bundle.Exporter{Jobs: jobs, Artifacts: artifacts, DataDir: dataDir}
	return &Service{
		CLI: cli, Bundle: exporter, Store: db, DataDir: dataDir,
		Now: func() time.Time { return time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC) },
	}, jobID
}

func TestManifestCreatePlanStagesArXivWithoutDOI(t *testing.T) {
	cli := &planCLI{
		manifest: `{"schema_version":2,"entries":[{"path":"paper.pdf","classification":"new","action":"create","identifier_type":"arxiv","identifier":"2301.08745","status":"resolved","item":{"itemType":"journalArticle","title":"Example Paper"}}]}`,
		preview:  `{"ok":true,"mode":"preview","plan":{"summary":{"planned":1,"no_op":0,"invalid":0}},"result":null}`,
		apply:    `{"ok":true,"mode":"apply","plan":{"summary":{"planned":1}},"result":{"summary":{"applied":1,"no_op":0,"conflicts":0,"failed":0},"items":[{"status":"applied","reason":{"via":"web","parent_key":"PA12RE34","attachment_key":"AT56CH90"}}]}}`,
	}
	service, jobID := readyPlanServiceWork(t, "", cli, work.Work{
		ArXiv: "2301.08745", Title: "Example Paper", Authors: []string{"Ada Lovelace"}, Year: 2024,
	})
	plans, err := service.PlanJobs(context.Background(), []string{jobID})
	if err != nil {
		t.Fatal(err)
	}
	plan := plans[0]
	if plan.Route != "manifest_create" || cli.syncCalls != 1 || cli.resolveCalls != 1 {
		t.Fatalf("plan=%+v syncCalls=%d resolveCalls=%d", plan, cli.syncCalls, cli.resolveCalls)
	}
	staged := filepath.Join(cli.lastResolveAt, "arxiv-2301.08745.pdf")
	if _, err := os.Stat(staged); err != nil {
		t.Fatalf("staged arXiv PDF: %v", err)
	}
}

func TestPlanRejectsNewItemWithoutRoutingIdentifier(t *testing.T) {
	cli := &planCLI{}
	service, jobID := readyPlanServiceWork(t, "", cli, work.Work{
		Title: "Example Paper", Authors: []string{"Ada Lovelace"}, Year: 2024,
	})
	_, err := service.PlanJobs(context.Background(), []string{jobID})
	if err == nil || !strings.Contains(err.Error(), newItemRoutingRefusal) {
		t.Fatalf("plan error = %v, want %q", err, newItemRoutingRefusal)
	}
	if cli.previewCalls != 0 || cli.syncCalls != 0 {
		t.Fatalf("previewCalls=%d syncCalls=%d, want no Zotio calls", cli.previewCalls, cli.syncCalls)
	}
}

func TestPlanAndApplySkipsArXivOnlyReadyJobWhenLibraryAlreadyHasPDF(t *testing.T) {
	cli := &fakeCLI{
		find: map[string]json.RawMessage{
			"arxiv:2301.08745": json.RawMessage(`[{"key":"ARXIV001","data":{}}]`),
		},
	}
	service, jobID := readyPlanServiceWork(t, "", cli, work.Work{
		ArXiv: "2301.08745", Title: "Example Paper", Authors: []string{"Ada Lovelace"}, Year: 2024,
	})
	status, parent, attach, err := service.PlanAndApply(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	if status != "duplicate" || parent != "ARXIV001" || attach != "" {
		t.Fatalf("status=%q parent=%q attach=%q", status, parent, attach)
	}
}

func TestImportBackfillClassifiesNoRoutingIdentifier(t *testing.T) {
	ctx := context.Background()
	service, jobID := readyPlanServiceWork(t, "", &planCLI{}, work.Work{
		Title: "Example Paper", Authors: []string{"Ada Lovelace"}, Year: 2024,
	})
	class, reason, _, err := service.classifyImportBackfillJob(ctx, jobID, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if class != importBackfillExpectedFail || reason != newItemRoutingRefusal {
		t.Fatalf("class=%d reason=%q, want expected_fail and %q", class, reason, newItemRoutingRefusal)
	}
}

func TestStaleUnresolvedManifestReplansInsteadOfFailing(t *testing.T) {
	resolvedManifest := `{"schema_version":2,"entries":[{"path":"arxiv-2301.08745.pdf","classification":"new","action":"create","identifier_type":"arxiv","identifier":"2301.08745","status":"resolved","item":{"itemType":"journalArticle","title":"Example Paper"}}]}`
	unresolvedManifest := `{"schema_version":2,"entries":[{"path":"arxiv-2301.08745.pdf","classification":"new","action":"create","identifier_type":"arxiv","identifier":"2301.08745","status":"unresolved"}]}`
	cli := &planCLI{
		manifest: resolvedManifest,
		preview:  `{"ok":true,"mode":"preview","plan":{"summary":{"planned":1,"no_op":0,"invalid":0}},"result":null}`,
		apply:    `{"ok":true,"mode":"apply","plan":{"summary":{"planned":1}},"result":{"summary":{"applied":1,"no_op":0,"conflicts":0,"failed":0},"items":[{"status":"applied","reason":{"via":"web","parent_key":"PA12RE34","attachment_key":"AT56CH90"}}]}}`,
	}
	service, jobID := readyPlanServiceWork(t, "", cli, work.Work{
		ArXiv: "2301.08745", Title: "Example Paper", Authors: []string{"Ada Lovelace"}, Year: 2024,
	})
	plans, err := service.PlanJobs(context.Background(), []string{jobID})
	if err != nil {
		t.Fatal(err)
	}
	stalePlan := plans[0]
	if err := os.WriteFile(stalePlan.ManifestPath, []byte(unresolvedManifest+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	replanned, err := service.PlanJobs(context.Background(), []string{jobID})
	if err != nil {
		t.Fatalf("replan after stale unresolved manifest: %v", err)
	}
	if len(replanned) != 1 || replanned[0].ID == stalePlan.ID {
		t.Fatalf("replanned=%+v stalePlan=%+v resolveCalls=%d", replanned, stalePlan, cli.resolveCalls)
	}
	if cli.resolveCalls != 2 {
		t.Fatalf("resolveCalls=%d, want 2", cli.resolveCalls)
	}
	if _, err := os.Stat(filepath.Join(service.DataDir, "zotio", "plans", stalePlan.ID+".json")); !os.IsNotExist(err) {
		t.Fatalf("stale plan still exists: %v", err)
	}
	manifestBytes, err := os.ReadFile(replanned[0].ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(manifestBytes) != resolvedManifest+"\n" {
		t.Fatalf("replanned manifest = %s", manifestBytes)
	}
	applied, err := service.Apply(context.Background(), replanned[0].ID, replanned[0].ConfirmationSHA256)
	if err != nil {
		t.Fatal(err)
	}
	if applied.Status != "applied" || applied.ParentKey != "PA12RE34" {
		t.Fatalf("applied = %+v", applied)
	}
}

func TestAmbiguousApplyDoesNotInvalidateCachedPlan(t *testing.T) {
	cli := &planCLI{
		manifest: `{"schema_version":2,"entries":[{"path":"paper.pdf","classification":"new","action":"create","identifier_type":"doi","identifier":"10.1002/example","status":"resolved","item":{"itemType":"journalArticle","title":"Example Paper","DOI":"10.1002/example"}}]}`,
		preview:  `{"ok":true,"mode":"preview","plan":{"summary":{"planned":1,"no_op":0,"invalid":0}},"result":null}`,
	}
	cli.applyFn = func(ctx context.Context) (json.RawMessage, error) {
		return json.RawMessage(`{"partial":true}`), context.DeadlineExceeded
	}
	service, jobID := readyPlanService(t, "", cli)
	plans, err := service.PlanJobs(context.Background(), []string{jobID})
	if err != nil {
		t.Fatal(err)
	}
	plan := plans[0]
	manifestPath := plan.ManifestPath
	if _, err := service.Apply(context.Background(), plan.ID, plan.ConfirmationSHA256); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ambiguous apply err = %v", err)
	}
	if cli.applyCalls != 1 {
		t.Fatalf("applyCalls = %d, want 1", cli.applyCalls)
	}
	var ambRaw string
	if err := service.Store.DB().QueryRow(`SELECT result_json FROM exports WHERE kind='zotio_apply'`).Scan(&ambRaw); err != nil {
		t.Fatal(err)
	}
	var amb ApplyResult
	if err := json.Unmarshal([]byte(ambRaw), &amb); err != nil {
		t.Fatal(err)
	}
	if amb.Status != "ambiguous" {
		t.Fatalf("ambiguous apply status = %q, want ambiguous", amb.Status)
	}
	if _, err := os.Stat(filepath.Join(service.DataDir, "zotio", "plans", plan.ID+".json")); err != nil {
		t.Fatalf("ambiguous apply deleted plan: %v", err)
	}
	if _, err := os.Stat(manifestPath); err != nil {
		t.Fatalf("ambiguous apply deleted manifest: %v", err)
	}
	var planCount int
	if err := service.Store.DB().QueryRow(`SELECT count(*) FROM exports WHERE kind='zotio_plan'`).Scan(&planCount); err != nil {
		t.Fatal(err)
	}
	if planCount != 1 {
		t.Fatalf("plan rows after ambiguous apply = %d, want 1", planCount)
	}
	replanned, err := service.PlanJobs(context.Background(), []string{jobID})
	if err != nil {
		t.Fatal(err)
	}
	if replanned[0].ID != plan.ID {
		t.Fatalf("ambiguous apply invalidated plan: got %s want %s", replanned[0].ID, plan.ID)
	}
	if cli.resolveCalls != 1 {
		t.Fatalf("ambiguous apply triggered re-resolve: resolveCalls=%d", cli.resolveCalls)
	}
}

// Papio must ask for the connector route when the Zotero item already exists.
// The Web API route uploads into Zotero's own file storage and consumes that
// plan whatever the operator configured inside Zotero, and on a WebDAV library
// zotio refuses it outright, which left these papers with nowhere to go.
//
// "linked-file" uploads nothing, so there is no route to choose, and zotio
// ignores "--via" there silently rather than refusing. Sending it anyway would
// hide a mode mistake instead of surfacing it.
func TestExistingItemPlanAsksForConnectorInStoredModeOnly(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		wantVia bool
	}{{mode: "stored", wantVia: true}, {mode: "linked-file", wantVia: false}} {
		t.Run(tc.mode, func(t *testing.T) {
			cli := &planCLI{preview: `{"ok":true,"mode":"preview","plan":{"summary":{"planned":1,"no_op":0,"invalid":0}},"result":null}`}
			service, jobID := readyPlanService(t, "AB12CD34", cli)
			service.AttachmentMode = tc.mode
			plans, err := service.PlanJobs(context.Background(), []string{jobID})
			if err != nil {
				t.Fatal(err)
			}
			if len(plans) != 1 || plans[0].Route != "existing_item" {
				t.Fatalf("plans = %+v, want one existing_item plan", plans)
			}
			for name, args := range map[string][]string{"preview": plans[0].PreviewArgs, "apply": plans[0].ApplyArgs} {
				via := slices.Index(args, "--via")
				if tc.wantVia != (via >= 0) {
					t.Fatalf("%s args = %v, --via present = %v, want %v", name, args, via >= 0, tc.wantVia)
				}
				if tc.wantVia && (via+1 >= len(args) || args[via+1] != "connector") {
					t.Fatalf("%s args = %v, want --via connector", name, args)
				}
				if mode := slices.Index(args, "--mode"); mode < 0 || args[mode+1] != tc.mode {
					t.Fatalf("%s args = %v, want --mode %s", name, args, tc.mode)
				}
			}
			// A preview must create nothing, so it must never carry --yes.
			if slices.Contains(plans[0].PreviewArgs, "--yes") || !slices.Contains(plans[0].ApplyArgs, "--yes") {
				t.Fatalf("preview = %v, apply = %v, want --yes on the apply only", plans[0].PreviewArgs, plans[0].ApplyArgs)
			}
		})
	}
}

// A cached plan is replayed verbatim, so a route change must produce a new key.
// Before the connector route existed, every plan was keyed with the item-creation
// route, so reusing that key would replay the refused Web API argv forever.
func TestPlanIdempotencyKeyDistinguishesTheExistingItemRoute(t *testing.T) {
	const job, sha = "job_1", "sha256:abc"
	stored := planIdempotencyKey(job, sha, "stored", "", existingItemRoute("stored"))
	linked := planIdempotencyKey(job, sha, "linked-file", "", existingItemRoute("linked-file"))
	preChange := planIdempotencyKey(job, sha, "stored", "", "auto")
	if stored == preChange {
		t.Fatalf("key = %q, want the connector route to invalidate the pre-change plan", stored)
	}
	if stored == linked {
		t.Fatalf("stored and linked-file keys both %q, want distinct plans", stored)
	}
	if existingItemRoute("linked-file") != "" {
		t.Fatalf("linked-file route = %q, want no --via", existingItemRoute("linked-file"))
	}
}

// A failure that arrives after zotio reports the mutation applied must not
// invalidate the plan. Measured live 2026-08-22: every connector-route create
// returned "applied": 1 with an empty item key, and invalidating let PlanJobs
// derive a fresh manifest whose second create was caught only by zotio's own
// de-duplication - one missed match away from a duplicate paper in the
// operator's library. Reconciliation keeps the plan until the outcome settles.
func TestAppliedWithoutKeyKeepsPlanForReplay(t *testing.T) {
	const manifest = `{"schema_version":2,"entries":[{"path":"paper.pdf","classification":"new","action":"create","identifier_type":"doi","identifier":"10.1002/example","status":"resolved","item":{"itemType":"journalArticle","title":"Example Paper","DOI":"10.1002/example"}}]}`
	for _, tc := range []struct {
		name    string
		apply   string
		wantSam bool
	}{
		{
			name:    "applied without a key keeps the plan",
			apply:   `{"ok":true,"mode":"apply","plan":{"summary":{"planned":1}},"result":{"summary":{"applied":1,"no_op":0,"conflicts":0,"failed":0},"items":[{"key":"","status":"applied","reason":{"via":"connector"}}]}}`,
			wantSam: true,
		},
		{
			name:    "nothing applied without a key invalidates it",
			apply:   `{"ok":true,"mode":"apply","plan":{"summary":{"planned":1}},"result":{"summary":{"applied":0,"no_op":0,"conflicts":0,"failed":0},"items":[{"key":"","status":"skipped","reason":{"via":"connector"}}]}}`,
			wantSam: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cli := &planCLI{
				manifest: manifest,
				preview:  `{"ok":true,"mode":"preview","plan":{"summary":{"planned":1,"no_op":0,"invalid":0}},"result":null}`,
				apply:    tc.apply,
			}
			service, jobID := readyPlanService(t, "", cli)
			plans, err := service.PlanJobs(context.Background(), []string{jobID})
			if err != nil {
				t.Fatal(err)
			}
			first := plans[0]
			if _, err := service.Apply(context.Background(), first.ID, first.ConfirmationSHA256); err == nil {
				t.Fatal("apply without a parent key must fail")
			}
			planPath := filepath.Join(service.DataDir, "zotio", "plans", first.ID+".json")
			_, statErr := os.Stat(planPath)
			if tc.wantSam && statErr != nil {
				t.Fatalf("plan file removed after an applied mutation: %v", statErr)
			}
			if !tc.wantSam && statErr == nil {
				t.Fatal("plan file survived a mutation that never applied")
			}
			replanned, err := service.PlanJobs(context.Background(), []string{jobID})
			if err != nil {
				t.Fatal(err)
			}
			same := replanned[0].ID == first.ID
			if same != tc.wantSam {
				t.Fatalf("replanned id = %q, first = %q, want same = %v", replanned[0].ID, first.ID, tc.wantSam)
			}
		})
	}
}

// zotio titles an attachment from the filename it is handed, so papio's own
// artifact path made the visible title a 64-character SHA-256 - measured live
// 2026-08-22 on item Y2X7SALM, beside siblings the import route titled
// "Full Text PDF". The attach route therefore stages a readable copy, and a
// work with no title falls back to the identifier name the import route uses.
func TestExistingItemPlanStagesReadableAttachmentName(t *testing.T) {
	for _, tc := range []struct {
		name string
		work work.Work
		want string
	}{
		{
			name: "titled",
			work: work.Work{DOI: "10.1108/jhom-12-2019-0353", Title: "Exploring the potential for collective leadership"},
			want: "Exploring the potential for collective leadership.pdf",
		},
		{
			name: "titleless",
			work: work.Work{DOI: "10.1108/jhom-12-2019-0353"},
			want: "10.1108%2Fjhom-12-2019-0353.pdf",
		},
		{
			name: "separators in the title never escape one path component",
			work: work.Work{DOI: "10.1108/jhom-12-2019-0353", Title: "a/b\\c:d\ne"},
			want: "a-b-c-d e.pdf",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cli := &planCLI{preview: `{"ok":true,"mode":"preview","plan":{"summary":{"planned":1,"no_op":0,"invalid":0}},"result":null}`}
			service, jobID := readyPlanServiceWork(t, "AB12CD34", cli, tc.work)
			plans, err := service.PlanJobs(context.Background(), []string{jobID})
			if err != nil {
				t.Fatal(err)
			}
			if len(plans) != 1 || plans[0].Route != "existing_item" {
				t.Fatalf("plans = %+v, want one existing_item plan", plans)
			}
			staged := plans[0].ApplyArgs[slices.Index(plans[0].ApplyArgs, "add")+2]
			if filepath.Base(staged) != tc.want {
				t.Fatalf("staged basename = %q, want %q (argv %v)", filepath.Base(staged), tc.want, plans[0].ApplyArgs)
			}
			// The staged file must exist and hold the artifact bytes: apply runs
			// in a later process than preview.
			body, err := os.ReadFile(staged)
			if err != nil {
				t.Fatal(err)
			}
			if sha := sha256.Sum256(body); hex.EncodeToString(sha[:]) != plans[0].ArtifactSHA256 {
				t.Fatalf("staged bytes do not match the artifact digest")
			}
			if strings.Contains(filepath.Base(staged), plans[0].ArtifactSHA256) {
				t.Fatalf("staged basename still carries the content hash: %q", staged)
			}
		})
	}
}

func TestAttachStagingBasename(t *testing.T) {
	const suffix = ".pdf"
	multibyteTitle := "a" + strings.Repeat("界", 99) + "aa"
	if len(multibyteTitle) != 300 {
		t.Fatalf("multibyte test title is %d bytes, want 300", len(multibyteTitle))
	}

	// Each want encodes the rule it pins: the cap is a BYTE cap, so the ASCII
	// row's want is exactly attachTitleMaxBytes of payload, and the multibyte
	// row's want stops at the last whole rune that fits rather than splitting
	// one. Comparing the whole basename to want therefore already proves both
	// the cap and UTF-8 validity — a separate len() or utf8.ValidString() check
	// cannot fail unless this comparison already has.
	for _, tc := range []struct {
		name    string
		work    work.Work
		want    string
		wantErr string
	}{
		{
			name: "300-byte ASCII title stays within the component byte cap",
			work: work.Work{Title: strings.Repeat("a", 300)},
			want: strings.Repeat("a", attachTitleMaxBytes) + suffix,
		},
		{
			name: "300-byte multibyte title stays valid UTF-8 within the component byte cap",
			work: work.Work{Title: multibyteTitle},
			want: "a" + strings.Repeat("界", 59) + suffix,
		},
		{
			name: "title exactly at the byte cap is unchanged",
			work: work.Work{Title: strings.Repeat("a", attachTitleMaxBytes)},
			want: strings.Repeat("a", attachTitleMaxBytes) + suffix,
		},
		{
			name: "Windows-invalid characters become dashes",
			work: work.Work{DOI: "10.1000/x", Title: `Is it true? A <b> "quoted" | b * c`},
			want: "Is it true- A -b- -quoted- - b - c.pdf",
		},
		{
			name: "Windows reserved device name is prefixed",
			work: work.Work{DOI: "10.1000/x", Title: "CON"},
			want: "_CON.pdf",
		},
		{
			name:    "dots and spaces use the identifier fallback",
			work:    work.Work{DOI: "10.1108/jhom-12-2019-0353", Title: " ... "},
			want:    "10.1108%2Fjhom-12-2019-0353.pdf",
			wantErr: "",
		},
		{
			name:    "dots and spaces without an identifier refuse routing",
			work:    work.Work{Title: " ... "},
			wantErr: newItemRoutingRefusal,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := attachStagingBasename(tc.work)
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("attachStagingBasename() error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("attachStagingBasename() error = %v", err)
			}
			if got != tc.want {
				t.Fatalf("attachStagingBasename() = %q, want %q", got, tc.want)
			}
		})
	}
	for _, tc := range []struct {
		name string
		base string
		want bool
	}{
		{"CON", "CON", true},
		{"NUL with extension", "NUL.txt", true},
		{"COM1", "COM1", true},
		{"LPT9", "LPT9", true},
		{"ordinary title", "Is it true", false},
		{"COM10 is not reserved", "COM10", false},
		{"prefix of reserved", "CONCERT", false},
	} {
		t.Run("reserved/"+tc.name, func(t *testing.T) {
			if got := isWindowsReservedName(tc.base); got != tc.want {
				t.Fatalf("isWindowsReservedName(%q) = %t, want %t", tc.base, got, tc.want)
			}
		})
	}
}
