// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"papio/internal/bootstrap"
	"papio/internal/config"
	"papio/internal/ipc"
	"papio/internal/job"
	"papio/internal/notify"
	"papio/internal/store/storetest"
	"papio/internal/work"
)

// configFileSystem builds a daemon system from a real config.toml whose
// webhook is a local receiver, and returns the receiver's request count.
func configFileSystem(t *testing.T) (*bootstrap.System, string, *atomic.Int64) {
	t.Helper()
	posts := &atomic.Int64{}
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(receiver.Close)
	dataDir := storetest.DataDir(t)
	path := filepath.Join(t.TempDir(), "config.toml")
	// Literal TOML strings, so a Windows path needs no escaping.
	content := fmt.Sprintf(`# hand-written
access_mode = "assisted"
data_dir = '%s'
[browser]
download_adoption_root = '%s'
[browser.resolvers.first]
openurl_base_url = "https://first.example.test/openurl"
[zotio]
executable = ""
[notify]
enabled = false
webhook_url = "%s/SECRET-hook"
webhook_secret = "SECRET-bearer"
`, dataDir, filepath.Join(dataDir, "adoptions"), receiver.URL)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return startFromFile(t, path), path, posts
}

func startFromFile(t *testing.T, path string) *bootstrap.System {
	t.Helper()
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	system, err := bootstrap.New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = system.Close() })
	return system
}

func currentRevision(t *testing.T, router ipc.Router) string {
	t.Helper()
	var snapshot ConfigSnapshotResult
	if rpcErr := callMethod(t, router, "config.snapshot_v1", struct{}{}, &snapshot); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	return snapshot.Revision
}

func applyConfig(t *testing.T, router ipc.Router, method, revision, patch string) (ConfigChangeResult, *ipc.RPCError) {
	t.Helper()
	var result ConfigChangeResult
	rpcErr := callMethod(t, router, method, ConfigPatchParams{Revision: revision, Patch: json.RawMessage(patch)}, &result)
	return result, rpcErr
}

func routeOutcome(t *testing.T, system *bootstrap.System, key string) {
	t.Helper()
	now := time.Now().UTC()
	err := system.Notify.Route(context.Background(), notify.Intent{
		EventKind: "job.ready", Category: notify.CategoryRequestOutcome, Phase: notify.PhaseTerminal,
		AggregateKey: "test:" + key, WindowStart: now, HappenedAt: now, Message: "done",
	})
	if err != nil {
		t.Errorf("route %s: %v", key, err)
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestConfigApplyChangesRoutingLiveAndDefersAnInstitution(t *testing.T) {
	system, path, posts := configFileSystem(t)
	router := Router(system)
	ctx := context.Background()

	jobID, err := system.Jobs.CreateRequest(ctx, "config-active", work.Work{DOI: "10.1000/config"}, "", "",
		job.Policy{AccessMode: config.ModeAssisted, DesiredVersion: "any", FetchMaxBytes: 1 << 20, Resolver: "first"}, nil, job.PrincipalCLI)
	if err != nil {
		t.Fatal(err)
	}
	if err := system.Jobs.Transition(ctx, jobID, job.StateQueued, job.StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	routeOutcome(t, system, "before")
	if posts.Load() != 1 {
		t.Fatalf("webhook posts before the change = %d, want 1", posts.Load())
	}

	// Work keeps reading the settings while they change; -race is the oracle.
	stop := make(chan struct{})
	var readers sync.WaitGroup
	readers.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				routeOutcome(t, system, fmt.Sprintf("during-%d", i))
				_ = system.RunningConfig().Notify.Categories["request_outcome"]
			}
		}
	})
	patch := `{"notify":{"preset":"quiet","webhook_format":"slack","categories":{"request_outcome":{"webhook":"off"}}},
		"actions":{"stale_after_seconds":60},
		"browser":{"resolvers":{"second":{"openurl_base_url":"https://second.example.test/openurl"}}}}`
	result, rpcErr := applyConfig(t, router, "config.apply_v1", currentRevision(t, router), patch)
	close(stop)
	readers.Wait()
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if !result.Saved || result.BackupPath == "" || result.Revision != currentRevision(t, router) {
		t.Fatalf("result = %+v", result)
	}
	if !slices.Contains(result.Changes, ConfigFieldChange{Path: "notify.preset", Applies: "live"}) ||
		!slices.Contains(result.Changes, ConfigFieldChange{Path: "browser.resolvers.second.openurl_base_url", Applies: "restart"}) {
		t.Fatalf("changes = %+v", result.Changes)
	}
	if !slices.Contains(result.Reloaded, "notify.preset") || slices.Contains(result.Reloaded, "browser.resolvers.second.openurl_base_url") {
		t.Fatalf("reloaded = %v", result.Reloaded)
	}
	if !slices.Contains(result.RestartPending, "browser.resolvers.second.openurl_base_url") {
		t.Fatalf("restart pending = %v", result.RestartPending)
	}

	// The running daemon routes by the new policy.
	posted := posts.Load()
	routeOutcome(t, system, "after")
	if posts.Load() != posted {
		t.Fatal("the webhook leg was still sent after its category was turned off")
	}
	if system.Notify.WebhookFormat() != "slack" {
		t.Fatalf("webhook format = %q", system.Notify.WebhookFormat())
	}
	var shown NotifyShowResult
	if rpcErr := callMethod(t, router, "notify.show_v1", struct{}{}, &shown); rpcErr != nil || shown.Preset != "quiet" {
		t.Fatalf("notify.show_v1 = %+v, %v", shown, rpcErr)
	}
	if system.RunningConfig().Actions.StaleAfterSeconds != 60 {
		t.Fatal("the stale threshold did not change")
	}
	// The institution waits, and the active job keeps its profile.
	if _, ok := system.App.Config.InstitutionFor("second"); ok {
		t.Fatal("a restart-only profile reached the running service")
	}
	row, err := system.Jobs.Get(ctx, jobID)
	if err != nil || row.State != job.StateResolving || row.Policy.Resolver != "first" {
		t.Fatalf("active job = %+v, %v", row, err)
	}

	// A restarted daemon has both, and nothing is pending any more.
	if err := system.Close(); err != nil {
		t.Fatal(err)
	}
	restarted := startFromFile(t, path)
	if _, ok := restarted.App.Config.InstitutionFor("second"); !ok {
		t.Fatal("the profile was not persisted")
	}
	var snapshot ConfigSnapshotResult
	if rpcErr := callMethod(t, Router(restarted), "config.snapshot_v1", struct{}{}, &snapshot); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if len(snapshot.ReloadPending)+len(snapshot.RestartPending) != 0 {
		t.Fatalf("pending after restart: %v %v", snapshot.ReloadPending, snapshot.RestartPending)
	}
}

func TestConfigWebhookEventsStartLiveAtTheCurrentTailAndSurviveRestart(t *testing.T) {
	system, path, posts := configFileSystem(t)
	ctx := context.Background()
	router := Router(system)
	jobID, err := system.Jobs.CreateRequest(ctx, "events-live", work.Work{DOI: "10.1000/live"}, "", "",
		job.Policy{AccessMode: config.ModeAssisted, DesiredVersion: "any", FetchMaxBytes: 1 << 20}, nil, job.PrincipalCLI)
	if err != nil {
		t.Fatal(err)
	}
	patch := `{"notify":{"webhook_events":["job.transition"]}}`
	revision := currentRevision(t, router)
	if _, rpcErr := applyConfig(t, router, "config.validate_v1", revision, patch); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if err := system.Jobs.Transition(ctx, jobID, job.StateQueued, job.StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	if err := system.Notify.RunDue(ctx); err != nil || posts.Load() != 0 {
		t.Fatalf("validation or the default policy sent history: %v, posts = %d", err, posts.Load())
	}
	result, rpcErr := applyConfig(t, router, "config.apply_v1", revision, patch)
	if rpcErr != nil || !slices.Contains(result.Reloaded, "notify.webhook_events") {
		t.Fatalf("apply: %+v, %v", result, rpcErr)
	}
	if err := system.Jobs.Transition(ctx, jobID, job.StateResolving, job.StateFailed, nil); err != nil {
		t.Fatal(err)
	}
	if err := system.Close(); err != nil {
		t.Fatal(err)
	}
	restarted := startFromFile(t, path)
	for range 2 {
		if err := restarted.Notify.RunDue(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if posts.Load() != 1 {
		t.Fatalf("expected only the terminal transition after restart, got %d posts", posts.Load())
	}
}

func TestConfigSnapshotIsStrictAndCarriesNoSecret(t *testing.T) {
	system, _, _ := configFileSystem(t)
	router := Router(system)
	raw, rpcErr := router.Handle(context.Background(), ipc.Request{Method: "config.snapshot_v1", Params: json.RawMessage(`{}`)})
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if strings.Contains(string(raw), "SECRET") {
		t.Fatal("the snapshot carries a literal secret")
	}
	var strict ConfigSnapshotResult
	if err := ipc.DecodeResult(raw, &strict); err != nil {
		t.Fatalf("the CLI could not decode the snapshot: %v", err)
	}
	if strict.SchemaVersion != 1 || !strict.Exists || len(strict.Fields) == 0 || len(strict.Templates) == 0 {
		t.Fatalf("snapshot = %+v", strict)
	}
}

func TestConfigRefusalsTouchNothing(t *testing.T) {
	system, path, _ := configFileSystem(t)
	router := Router(system)
	revision := currentRevision(t, router)
	before := mustRead(t, path)
	for name, test := range map[string]struct{ revision, patch, code string }{
		"stale revision":  {"sha256:00", `{"notify":{"preset":"quiet"}}`, "conflict"},
		"no revision":     {"", `{"notify":{"preset":"quiet"}}`, "invalid_argument"},
		"unknown field":   {revision, `{"notify":{"presett":"quiet"}}`, "invalid_argument"},
		"malformed value": {revision, `{"notify":{"preset":7}}`, "invalid_argument"},
		"invalid value":   {revision, `{"notify":{"preset":"loud"}}`, "invalid_argument"},
		"literal secret":  {revision, `{"notify":{"webhook_secret":"SECRET-new"}}`, "invalid_argument"},
		"half valid":      {revision, `{"notify":{"preset":"quiet"},"drive":{"max_opens_per_hour":999}}`, "invalid_argument"},
	} {
		t.Run(name, func(t *testing.T) {
			_, rpcErr := applyConfig(t, router, "config.apply_v1", test.revision, test.patch)
			if rpcErr == nil || rpcErr.Code != test.code {
				t.Fatalf("error = %v, want %s", rpcErr, test.code)
			}
			if strings.Contains(rpcErr.Message, "SECRET") {
				t.Fatalf("the error quotes a secret: %s", rpcErr.Message)
			}
		})
	}
	if result, rpcErr := applyConfig(t, router, "config.validate_v1", revision, `{"notify":{"preset":"quiet"}}`); rpcErr != nil || result.Saved || !slices.Equal(result.Reloaded, []string{"notify.preset"}) {
		t.Fatalf("validate = %+v, %v", result, rpcErr)
	}
	if result, rpcErr := applyConfig(t, router, "config.apply_v1", revision, `{"notify":{"preset":"milestones"}}`); rpcErr != nil || result.Saved || len(result.Changes) != 0 {
		t.Fatalf("a patch without a change = %+v, %v", result, rpcErr)
	}
	if mustRead(t, path) != before {
		t.Fatal("a refused or empty change rewrote config.toml")
	}
	if _, err := os.Stat(config.BackupPath(path)); !os.IsNotExist(err) {
		t.Fatalf("a refused change wrote a backup: %v", err)
	}
	if got := system.RunningConfig().Notify.Preset; got != "milestones" {
		t.Fatalf("running preset = %q", got)
	}
}

func TestConfigReloadAdoptsADirectEditAndRejectsABrokenOne(t *testing.T) {
	system, path, _ := configFileSystem(t)
	router := Router(system)
	stale := currentRevision(t, router)
	original := mustRead(t, path)
	edited := strings.Replace(original, "[notify]\n", "[notify]\npreset = \"verbose\"\n", 1) + "[hooks]\non_ready = \"true\"\n"
	if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, rpcErr := applyConfig(t, router, "config.apply_v1", stale, `{"notify":{"preset":"quiet"}}`); rpcErr == nil || rpcErr.Code != "conflict" {
		t.Fatalf("apply over a direct edit = %v, want conflict", rpcErr)
	}
	var result ConfigChangeResult
	if rpcErr := callMethod(t, router, "config.reload_v1", struct{}{}, &result); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if result.Saved || !slices.Equal(result.Reloaded, []string{"notify.preset"}) || !slices.Equal(result.RestartPending, []string{"hooks.on_ready"}) {
		t.Fatalf("reload = %+v", result)
	}
	if mustRead(t, path) != edited {
		t.Fatal("reload changed the file")
	}
	for name, content := range map[string]string{
		"unknown field":  edited + "nope = \"SECRET-value\"\n",
		"no access mode": strings.Replace(edited, "access_mode", "# access_mode", 1),
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		rpcErr := callMethod(t, router, "config.reload_v1", struct{}{}, nil)
		if rpcErr == nil || rpcErr.Code != "precondition_failed" || strings.Contains(rpcErr.Message, "SECRET") {
			t.Fatalf("%s: reload = %v", name, rpcErr)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if rpcErr := callMethod(t, router, "config.reload_v1", struct{}{}, nil); rpcErr == nil {
		t.Fatal("a missing file must not reset the daemon to defaults")
	}
	if got := system.RunningConfig().Notify.Preset; got != "verbose" {
		t.Fatalf("running preset = %q after refused reloads", got)
	}
}

// A system built without a file must never reach the user's default config.
func TestConfigMethodsNeedAFile(t *testing.T) {
	router := Router(testSystem(t))
	if rpcErr := callMethod(t, router, "config.snapshot_v1", struct{}{}, nil); rpcErr == nil || rpcErr.Code != "unavailable" {
		t.Fatalf("snapshot without a file = %v", rpcErr)
	}
	if _, rpcErr := applyConfig(t, router, "config.apply_v1", "absent", `{"access_mode":"assisted"}`); rpcErr == nil || rpcErr.Code != "unavailable" {
		t.Fatalf("apply without a file = %v", rpcErr)
	}
}

// setStaleAfter changes the running threshold, as a live reload does.
func setStaleAfter(system *bootstrap.System, seconds int) {
	cfg := system.RunningConfig()
	cfg.Actions.StaleAfterSeconds = seconds
	system.Live.Set(cfg)
}
