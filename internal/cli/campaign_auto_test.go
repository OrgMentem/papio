// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"papio/internal/api"
	"papio/internal/bootstrap"
	"papio/internal/campaign"
	"papio/internal/config"
	"papio/internal/daemon"
	"papio/internal/ipc"
	"papio/internal/job"
	"papio/internal/store/storetest"
)

// TestStartedCampaignCompletesWithOneApproval runs the real job store, RPC
// handlers and scheduler with a local processor in place of every resolver:
// 120 works, one start command, a restart and a pause on the way.
func TestStartedCampaignCompletesWithOneApproval(t *testing.T) {
	ctx := context.Background()
	cfg := config.Default()
	cfg.AccessMode = config.ModeConservative
	cfg.DataDir = storetest.DataDir(t)
	cfg.Browser.AdoptionRoot = filepath.Join(cfg.DataDir, "adoptions")
	cfg.Zotio.Executable = ""
	system, err := bootstrap.New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = system.Close() })

	command := func(result any, args ...string) {
		t.Helper()
		var out, errOut bytes.Buffer
		root := NewInProcessRoot(&out, &errOut, cfg, routerCall(api.Router(system)))
		root.SetArgs(append([]string{"--json", "campaign"}, args...))
		if err := root.ExecuteContext(ctx); err != nil {
			t.Fatalf("campaign %v: %v (%s)", args, err, errOut.String())
		}
		if err := json.Unmarshal(out.Bytes(), result); err != nil {
			t.Fatalf("campaign %v printed %q: %v", args, out.String(), err)
		}
	}

	var list strings.Builder
	for i := range 120 {
		fmt.Fprintf(&list, "10.1000/synthetic-%03d\n", i)
	}
	file := filepath.Join(t.TempDir(), "ids.txt")
	if err := os.WriteFile(file, []byte(list.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	var imported struct {
		Manifest campaignManifest `json:"manifest"`
	}
	command(&imported, "import", file)
	id := imported.Manifest.ID

	// A job finishes only while the gate is open. A closed gate leaves it
	// claimed again and again, still unfinished.
	var gate atomic.Bool
	system.Scheduler.Processor = daemon.ProcessorFunc(func(ctx context.Context, row *job.Row) error {
		// The campaign window already bounds the chunk. Do not consume
		// permits on retries of an interrupted transition.
		if !gate.Load() {
			select {
			case <-ctx.Done():
			case <-time.After(50 * time.Millisecond):
			}
			return nil
		}
		if row.State == job.StateQueued {
			if err := system.Jobs.Transition(ctx, row.ID, job.StateQueued, job.StateResolving, nil); err != nil {
				return err
			}
		}
		return system.Jobs.Transition(ctx, row.ID, job.StateResolving, job.StateReady, nil)
	})
	system.Scheduler.Config.Maintenance = nil // no other runner belongs in this test
	system.Scheduler.Config.MaintenanceInterval = 100 * time.Millisecond
	system.Scheduler.Config.PollInterval = 20 * time.Millisecond
	// A stopped scheduler leaves its leases to expire, as after a crash.
	system.Scheduler.Config.LeaseDuration = 2 * time.Second
	system.Scheduler.Config.HeartbeatInterval = 500 * time.Millisecond
	api.AttachCampaignAdvancer(system)
	runScheduler := func() (stop func()) {
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- system.Scheduler.Run(runCtx) }()
		return func() {
			t.Helper()
			cancel()
			if err := <-done; err != nil {
				t.Errorf("scheduler: %v", err)
			}
		}
	}
	status := func() campaign.Status {
		t.Helper()
		var got campaign.Status
		command(&got, "status", id)
		if got.Acquisition.Active > campaign.Window {
			t.Fatalf("%d active works, want at most %d", got.Acquisition.Active, campaign.Window)
		}
		return got
	}
	waitFor := func(what string, ok func(campaign.Status) bool) {
		t.Helper()
		deadline := time.Now().Add(60 * time.Second)
		for {
			got := status()
			if ok(got) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s: %+v", what, got)
			}
			time.Sleep(150 * time.Millisecond)
		}
	}

	stop := runScheduler()
	time.Sleep(300 * time.Millisecond)
	if got := status(); got.AutoAdvance || got.Acquisition.Jobs != 0 {
		t.Fatalf("an unapproved campaign submitted work: %+v", got)
	}
	var started campaign.Status
	command(&started, "start", id)
	if !started.AutoAdvance || started.State != campaign.StateReady {
		t.Fatalf("start = %+v", started)
	}
	waitFor("the first chunk", func(s campaign.Status) bool {
		return s.State == campaign.StateWaiting && s.Acquisition.Jobs == 50
	})

	stop()
	var paused campaignManifest
	command(&paused, "pause", id)
	stop = runScheduler()
	gate.Store(true)
	waitFor("the first chunk to finish", func(s campaign.Status) bool { return s.Acquisition.Finished == 50 })
	time.Sleep(300 * time.Millisecond)
	if got := status(); got.State != campaign.StatePaused || got.Acquisition.Jobs != 50 {
		t.Fatalf("a paused campaign advanced: %+v", got)
	}
	command(&paused, "resume", id)
	waitFor("the campaign to complete", func(s campaign.Status) bool { return s.Acquisition.Complete })
	stop()

	got := status()
	var rows int
	if err := system.Store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if got.State != campaign.StateAllSubmitted || got.Acquisition.Finished != 120 || rows != 120 {
		t.Fatalf("status = %+v with %d stored jobs, want 120 finished once each", got, rows)
	}
	var report struct {
		Summary map[string]int `json:"summary"`
	}
	command(&report, "report", id)
	if report.Summary["ready"] != 120 {
		t.Fatalf("report summary = %v", report.Summary)
	}
}

func TestCampaignStopWithdrawsApprovalWithoutADaemon(t *testing.T) {
	cfg, id := exportCampaignFixture(t)
	path, err := campaignPath(cfg.DataDir, id)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := campaign.Load(path, id)
	if err != nil {
		t.Fatal(err)
	}
	manifest.AutoAdvance = &campaign.AutoAdvance{StartedAt: "2026-01-01T00:00:00Z"}
	if err := campaign.Write(cfg.DataDir, manifest); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, error) {
		var out, errOut bytes.Buffer
		root := NewInProcessRoot(&out, &errOut, cfg, func(context.Context, string, any, any) error {
			return &ipc.RemoteError{Code: "unknown_method", Message: "unknown method"}
		})
		root.SetArgs(append([]string{"campaign"}, args...))
		err := root.ExecuteContext(context.Background())
		return out.String(), err
	}
	if out, err := run("list"); err != nil || !strings.Contains(out, "| started") {
		t.Fatalf("list = %q, %v", out, err)
	}
	if out, err := run("stop", id); err != nil || !strings.Contains(out, "stopped") {
		t.Fatalf("stop = %q, %v", out, err)
	}
	if manifest, err = campaign.Load(path, id); err != nil || manifest.AutoAdvance != nil {
		t.Fatalf("approval after stop = %+v, %v", manifest, err)
	}
	// An older daemon would never advance the campaign, so start must say so.
	if _, err := run("start", id); err == nil || !strings.Contains(err.Error(), "daemon stop") {
		t.Fatalf("start on an old daemon = %v", err)
	}
	if _, err := run("start", "campaign_missing"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("start of an unknown campaign = %v", err)
	}
}

// A 5,000-record export is imported and started by one command, and the daemon
// pass submits its first chunk with no further command.
func TestImportAutoStartsAFullSizeCampaign(t *testing.T) {
	ctx := context.Background()
	cfg := config.Default()
	cfg.AccessMode = config.ModeConservative
	cfg.DataDir = storetest.DataDir(t)
	cfg.Browser.AdoptionRoot = filepath.Join(cfg.DataDir, "adoptions")
	cfg.Zotio.Executable = ""
	system, err := bootstrap.New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = system.Close() })
	run := func(args ...string) string {
		t.Helper()
		var out, errOut bytes.Buffer
		root := NewInProcessRoot(&out, &errOut, cfg, routerCall(api.Router(system)))
		root.SetArgs(append([]string{"--json", "campaign"}, args...))
		if err := root.ExecuteContext(ctx); err != nil {
			t.Fatalf("campaign %v: %v (%s)", args, err, errOut.String())
		}
		return out.String()
	}
	var list strings.Builder
	for i := range campaign.Ceiling {
		fmt.Fprintf(&list, "10.1000/synthetic-%04d\n", i)
	}
	file := filepath.Join(t.TempDir(), "ids.txt")
	if err := os.WriteFile(file, []byte(list.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	var imported campaignStagePreview
	if err := json.Unmarshal([]byte(run("import", file, "--auto")), &imported); err != nil {
		t.Fatal(err)
	}
	if imported.Started == nil || !imported.Started.AutoAdvance || imported.Started.Submission.Works != campaign.Ceiling {
		t.Fatalf("import --auto = %+v, want a started campaign of %d works", imported.Started, campaign.Ceiling)
	}
	system.Scheduler.Config.Maintenance = nil
	api.AttachCampaignAdvancer(system)
	if err := system.Scheduler.Config.Maintenance.(daemon.MaintenanceRunners).RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	var status campaign.Status
	if err := json.Unmarshal([]byte(run("status", imported.Manifest.ID)), &status); err != nil {
		t.Fatal(err)
	}
	if status.Submission.ChunksAcknowledged != 1 || status.Acquisition.Active != campaign.Window {
		t.Fatalf("status = %+v, want the first chunk submitted", status)
	}
}

// A start through `papio mcp` must reach the daemon that runs the scheduler:
// the pass that follows it submits the campaign.
func TestStartThroughMCPSubmitsInTheDaemon(t *testing.T) {
	ctx := context.Background()
	cfg := mcpTestConfig(t)
	system, err := bootstrap.New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = system.Close() })
	system.Scheduler.Config.Maintenance = nil
	api.AttachCampaignAdvancer(system)
	c, _ := serveMCPDaemon(t, cfg, api.Router(system))
	file := filepath.Join(t.TempDir(), "ids.txt")
	if err := os.WriteFile(file, []byte("10.1000/mcp-one\n10.1000/mcp-two\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(name, args string) string {
		t.Helper()
		text, isError := callMCP(t, c, "papio_command_run", map[string]any{"name": name, "args": args})
		if isError {
			t.Fatalf("%s: %s", name, text)
		}
		return text
	}
	// The args string is split like a shell line, which eats Windows backslashes.
	run("campaign import", filepath.ToSlash(file))
	rows, err := listCampaigns(cfg.DataDir)
	if err != nil || len(rows) != 1 {
		t.Fatalf("campaigns = %+v, %v", rows, err)
	}
	run("campaign start", rows[0].ID)
	if _, err := system.Pause.Pause(ctx, "hold automatic submissions"); err != nil {
		t.Fatal(err)
	}
	if err := system.Scheduler.Config.Maintenance.(daemon.MaintenanceRunners).RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if held, err := listCampaigns(cfg.DataDir); err != nil || len(held) != 1 || held[0].ChunksAcknowledged != 0 {
		t.Fatalf("campaign advanced during system pause: %+v, %v", held, err)
	}
	if _, err := system.Pause.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	if err := system.Scheduler.Config.Maintenance.(daemon.MaintenanceRunners).RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if rows, err = listCampaigns(cfg.DataDir); err != nil || rows[0].ChunksAcknowledged != 1 {
		t.Fatalf("campaigns = %+v, %v; want the daemon to have submitted the chunk", rows, err)
	}
}
