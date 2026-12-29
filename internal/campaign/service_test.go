// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package campaign

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"papio/internal/batch"
	"papio/internal/bibparse"
	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/protocol"
)

// fakeDaemon is a local job queue: works are created queued and finish only
// when the test says so. No resolver or network is involved.
type fakeDaemon struct {
	mu        sync.Mutex
	jobs      map[string]string // job id -> state
	byRequest map[string]string
	submits   int
	failAfter int // refuse submissions past this many; 0 means never
	lookupErr error
	statesErr error
	peak      int
}

func newFakeDaemon() *fakeDaemon {
	return &fakeDaemon{jobs: map[string]string{}, byRequest: map[string]string{}}
}

func (d *fakeDaemon) active() int {
	n := 0
	for _, state := range d.jobs {
		if state == "queued" {
			n++
		}
	}
	return n
}

func (d *fakeDaemon) finish(n int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for id, state := range d.jobs {
		if n > 0 && state == "queued" {
			d.jobs[id] = "ready"
			n--
		}
	}
}

func (d *fakeDaemon) Call(ctx context.Context, method string, params, result any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	raw, _ := json.Marshal(params)
	d.mu.Lock()
	defer d.mu.Unlock()
	var reply any
	switch method {
	case "zotio.lookup_works":
		if d.lookupErr != nil {
			return d.lookupErr
		}
		var req struct {
			Works []json.RawMessage `json:"works"`
		}
		_ = json.Unmarshal(raw, &req)
		works := make([]map[string]any, len(req.Works))
		for i := range works {
			works[i] = map[string]any{"status": "not_owned"}
		}
		reply = map[string]any{"works": works}
	case "acquire.submit_once_v1":
		if d.failAfter > 0 && d.submits >= d.failAfter {
			return errors.New("injected submission failure")
		}
		d.submits++
		var req struct {
			Request protocol.WorkRequest `json:"request"`
		}
		_ = json.Unmarshal(raw, &req)
		if prior := d.byRequest[req.Request.RequestID]; prior != "" {
			return fmt.Errorf("request %s was submitted twice", req.Request.RequestID)
		}
		id := fmt.Sprintf("job_%d", d.submits)
		d.jobs[id], d.byRequest[req.Request.RequestID] = "queued", id
		d.peak = max(d.peak, d.active())
		reply = map[string]any{"job_id": id}
	case "jobs.get": // batch.Submit reads the job it was given
		var req struct {
			JobID string `json:"job_id"`
		}
		_ = json.Unmarshal(raw, &req)
		reply = map[string]any{"job": map[string]any{"state": d.jobs[req.JobID]}}
	case "jobs.states_v1":
		if d.statesErr != nil {
			return d.statesErr
		}
		var req struct {
			JobIDs []string `json:"job_ids"`
		}
		_ = json.Unmarshal(raw, &req)
		states := map[string]string{}
		for _, id := range req.JobIDs {
			states[id] = d.jobs[id]
		}
		reply = map[string]any{"states": states}
	default:
		return fmt.Errorf("unexpected method %q", method)
	}
	out, _ := json.Marshal(reply)
	return json.Unmarshal(out, result)
}

func stage(t *testing.T, cfg config.Config, id string, works int) string {
	t.Helper()
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	manifest := &Manifest{
		Version: 1, ID: id, CreatedAt: created.Format(time.RFC3339Nano), SourceDigest: "digest",
		Format: bibparse.FormatRIS, LibraryFingerprint: cfg.LibraryFingerprint(), ZotioExecutable: cfg.Zotio.Executable,
	}
	for i := range works {
		request, err := batch.ParseWork(fmt.Appendf(nil, `{"doi":"10.1000/w%03d","title":"Work %03d"}`, i, i))
		if err != nil {
			t.Fatal(err)
		}
		manifest.Works = append(manifest.Works, request)
		manifest.Records = append(manifest.Records, Record{Ordinal: i + 1, WorkIndex: i})
	}
	for start := 0; start < works; start += 50 {
		end := min(start+50, works)
		manifest.Chunks = append(manifest.Chunks, Chunk{Start: start, End: end, BatchID: batch.ScopedID(manifest.Works[start:end], created, id), State: ChunkPending})
	}
	if err := Write(cfg.DataDir, manifest); err != nil {
		t.Fatal(err)
	}
	return id
}

type harness struct {
	t      *testing.T
	cfg    config.Config
	disk   config.Config
	daemon *fakeDaemon
	clock  time.Time
	*Service
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.Zotio.Executable = "zotio"
	h := &harness{t: t, cfg: cfg, disk: cfg, daemon: newFakeDaemon(), clock: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)}
	h.restart()
	return h
}

// restart drops everything the service holds in memory.
func (h *harness) restart() {
	h.Service = &Service{Caller: h.daemon, Config: h.cfg,
		LoadConfig: func() (config.Config, error) { return h.disk, nil },
		Now:        func() time.Time { return h.clock }}
}

func (h *harness) pass() {
	h.t.Helper()
	if err := h.RunDue(context.Background()); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) want(id, state string, submits int) *Status {
	h.t.Helper()
	status, err := h.Status(context.Background(), id)
	if err != nil {
		h.t.Fatal(err)
	}
	if status.State != state || h.daemon.submits != submits {
		h.t.Fatalf("state %q after %d submissions, want %q after %d", status.State, h.daemon.submits, state, submits)
	}
	return status
}

func (h *harness) edit(id string, change func(*Manifest)) {
	h.t.Helper()
	path, _ := Path(h.cfg.DataDir, id)
	manifest, err := Load(path, id)
	if err != nil {
		h.t.Fatal(err)
	}
	change(manifest)
	if err := Write(h.cfg.DataDir, manifest); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) start(id string) {
	h.t.Helper()
	if _, err := h.Start(context.Background(), id); err != nil {
		h.t.Fatal(err)
	}
}

func TestStartedCampaignSubmitsEveryChunkAsCapacityFrees(t *testing.T) {
	h := newHarness(t)
	id := stage(t, h.cfg, "campaign_big", 120)
	h.pass()
	if status := h.want(id, StateReady, 0); status.AutoAdvance {
		t.Fatal("a staged campaign must not be approved by itself")
	}
	h.start(id)
	h.want(id, StateReady, 0) // start only records the approval
	h.pass()
	h.want(id, StateWaiting, 50)
	h.daemon.finish(49)
	h.pass()
	h.want(id, StateWaiting, 50) // one unfinished work leaves no room for 50
	h.daemon.finish(1)
	h.pass()
	h.want(id, StateWaiting, 100)
	h.daemon.finish(20)
	h.pass() // 30 active plus the last chunk of 20 fits exactly
	status := h.want(id, StateAllSubmitted, 120)
	if !status.Submission.Complete || status.Acquisition.Complete || status.Acquisition.Active != 50 {
		t.Fatalf("status = %+v, want submission complete and acquisition not", status)
	}
	h.daemon.finish(50)
	h.pass()
	if status := h.want(id, StateAllSubmitted, 120); !status.Acquisition.Complete || status.Acquisition.Finished != 120 {
		t.Fatalf("status = %+v, want acquisition complete", status)
	}
	if h.daemon.peak > Window {
		t.Fatalf("peak active works = %d, want at most %d", h.daemon.peak, Window)
	}
}

func TestPauseAndStopHoldSubmissionAcrossRestart(t *testing.T) {
	h := newHarness(t)
	id := stage(t, h.cfg, "campaign_pause", 60)
	h.start(id)
	h.pass()
	h.edit(id, func(m *Manifest) { m.Paused = true })
	h.daemon.finish(50)
	h.restart()
	h.pass()
	h.start(id) // approving again does not lift a pause
	h.pass()
	h.want(id, StatePaused, 50)
	h.edit(id, func(m *Manifest) { m.Paused, m.AutoAdvance = false, nil })
	h.pass()
	h.want(id, StateReady, 50)
	h.start(id)
	h.pass()
	h.want(id, StateAllSubmitted, 60)
}

func TestChangedOwnershipConfigurationHoldsSubmission(t *testing.T) {
	for name, change := range map[string]func(h *harness){
		"on disk only":           func(h *harness) { h.disk.Zotio.Executable = "other" },
		"in the running daemon":  func(h *harness) { h.cfg.Zotio.Executable = "other"; h.restart() },
		"different library file": func(h *harness) { h.disk.Library.Sources = []config.LibrarySource{{Name: "refs", Path: "/refs.bib"}} },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			original := h.cfg
			id := stage(t, h.cfg, "campaign_policy", 3)
			h.start(id)
			change(h)
			h.pass()
			h.want(id, StatePolicyChanged, 0)
			if _, err := h.Start(context.Background(), id); !errors.Is(err, ErrPolicyChanged) {
				t.Fatalf("start = %v, want ErrPolicyChanged", err)
			}
			h.cfg, h.disk = original, original
			h.restart()
			h.pass()
			h.want(id, StateAllSubmitted, 3)
		})
	}
}

func TestPartialAcknowledgementResumesFromReceipts(t *testing.T) {
	h := newHarness(t)
	id := stage(t, h.cfg, "campaign_partial", 50)
	h.start(id)
	h.daemon.failAfter = 20
	if err := h.RunDue(context.Background()); err == nil || !strings.Contains(err.Error(), "injected") {
		t.Fatalf("pass = %v, want the submission failure", err)
	}
	status := h.want(id, StateRetrying, 20)
	if status.LastError == "" || status.NextAttemptAt == "" || h.MaintenanceFailure() == nil {
		t.Fatalf("status = %+v, health = %v; want the failure to be visible", status, h.MaintenanceFailure())
	}
	h.daemon.failAfter = 0
	h.restart()
	_ = h.RunDue(context.Background()) // the retry time survives the restart
	h.want(id, StateRetrying, 20)
	h.clock = h.clock.Add(time.Minute)
	h.pass()
	// The fake refuses a request id it has already accepted, so 50 means the
	// first 20 receipts were reused.
	h.want(id, StateAllSubmitted, 50)
	if err := h.MaintenanceFailure(); err != nil {
		t.Fatalf("health after recovery = %v", err)
	}
}

func TestRepeatedFailureBacksOffAndIsReportedOnce(t *testing.T) {
	h := newHarness(t)
	id := stage(t, h.cfg, "campaign_backoff", 2)
	h.start(id)
	h.daemon.lookupErr = errors.New("library is\nunreachable")
	if err := h.RunDue(context.Background()); err == nil {
		t.Fatal("first failure must be returned")
	}
	for range 3 {
		h.clock = h.clock.Add(time.Hour)
		h.pass()
		if h.MaintenanceFailure() == nil {
			t.Fatal("a standing failure must stay visible")
		}
	}
	status := h.want(id, StateRetrying, 0)
	next, _ := time.Parse(time.RFC3339Nano, status.NextAttemptAt)
	if next.Sub(h.clock) != 8*time.Minute || status.LastError != "library is unreachable" {
		t.Fatalf("status = %+v at %s, want a one-line error and an 8 minute delay", status, h.clock)
	}
	if retryDelay(1000) != time.Hour {
		t.Fatalf("retry delay is not capped: %s", retryDelay(1000))
	}
}

func TestShutdownDuringSubmissionIsNotAFailure(t *testing.T) {
	h := newHarness(t)
	id := stage(t, h.cfg, "campaign_shutdown", 2)
	h.start(id)
	ctx, cancel := context.WithCancel(context.Background())
	h.Caller = callerFunc(func(callCtx context.Context, method string, params, result any) error {
		if method == "zotio.lookup_works" {
			cancel()
			return callCtx.Err()
		}
		return h.daemon.Call(callCtx, method, params, result)
	})
	if err := h.RunDue(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("pass = %v, want canceled", err)
	}
	h.restart()
	if status := h.want(id, StateReady, 0); status.LastError != "" {
		t.Fatalf("shutdown was recorded as a failure: %+v", status)
	}
	h.pass()
	h.want(id, StateAllSubmitted, 2)
}

type callerFunc func(context.Context, string, any, any) error

func (f callerFunc) Call(ctx context.Context, method string, params, result any) error {
	return f(ctx, method, params, result)
}

// While one submitter holds the lock, neither the daemon nor another command
// can submit, and the daemon does not block.
func TestLockedCampaignIsSkipped(t *testing.T) {
	h := newHarness(t)
	id := stage(t, h.cfg, "campaign_lock", 2)
	h.start(id)
	path, _ := Path(h.cfg.DataDir, id)
	unlock, locked, err := tryLock(path + ".lock")
	if err != nil || !locked {
		t.Fatalf("lock = %v, %v", locked, err)
	}
	h.pass()
	h.want(id, StateReady, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if _, err := h.Start(ctx, id); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("start under a held lock = %v, want the deadline", err)
	}
	unlock()
	var group sync.WaitGroup
	for range 4 {
		service := &Service{Caller: h.daemon, Config: h.cfg}
		group.Add(1)
		go func() { defer group.Done(); _ = service.RunDue(context.Background()) }()
	}
	group.Wait()
	h.want(id, StateAllSubmitted, 2)
}

func TestUnreadableManifestDoesNotStopOthersOrDegradeTheDaemon(t *testing.T) {
	h := newHarness(t)
	id := stage(t, h.cfg, "campaign_zfine", 1)
	h.start(id)
	broken, _ := Path(h.cfg.DataDir, "campaign_broken")
	if err := os.WriteFile(broken, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.RunDue(context.Background()); err == nil || !strings.Contains(err.Error(), "campaign_broken") {
		t.Fatalf("pass = %v, want the unreadable campaign named", err)
	}
	h.want(id, StateAllSubmitted, 1)
	h.pass()
	if err := h.MaintenanceFailure(); err != nil {
		t.Fatalf("health = %v, want none", err)
	}
}

func TestUnstartedManifestKeepsItsStoredShape(t *testing.T) {
	h := newHarness(t)
	id := stage(t, h.cfg, "campaign_shape", 1)
	path, _ := Path(h.cfg.DataDir, id)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(before), "auto_advance") {
		t.Fatal("an unstarted manifest must stay readable by earlier versions")
	}
	h.pass()
	if after, _ := os.ReadFile(path); !reflect.DeepEqual(before, after) {
		t.Fatal("a pass rewrote an unstarted campaign")
	}
	h.edit(id, func(m *Manifest) { m.AutoAdvance = &AutoAdvance{StartedAt: "yesterday"} })
	if _, err := Load(path, id); err == nil {
		t.Fatal("an invalid approval must be refused")
	}
}

func TestStartAndStatusNameUnknownCampaigns(t *testing.T) {
	h := newHarness(t)
	if _, err := h.Start(context.Background(), "campaign_none"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("start = %v", err)
	}
	if _, err := h.Status(context.Background(), "../x"); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("status = %v", err)
	}
}

func TestParkedWorkReleasesTheWindowButARetryDoesNot(t *testing.T) {
	h := newHarness(t)
	id := stage(t, h.cfg, "campaign_parked", 60)
	h.start(id)
	h.pass()
	set := func(state string) {
		for jobID := range h.daemon.jobs {
			h.daemon.jobs[jobID] = state
		}
	}
	// A retry is unfinished work papio is still doing.
	set(job.StateRetryWait)
	h.pass()
	h.want(id, StateWaiting, 50)
	set(job.StateAwaitingHuman)
	h.daemon.jobs["job_1"] = job.StateNeedsReview
	h.pass()
	status := h.want(id, StateAllSubmitted, 60)
	// The 50 parked works stay unfinished and visible.
	if status.Acquisition.Waiting != 50 || status.Acquisition.Active != 10 || status.Acquisition.Finished != 0 || status.Acquisition.Complete {
		t.Fatalf("acquisition = %+v, want 50 waiting and 10 active", status.Acquisition)
	}
}

// The daemon submits under the access mode it started with, so a mode the user
// narrowed on disk holds the next chunk until the daemon has loaded it.
func TestNarrowedAccessModeHoldsSubmissionUntilTheDaemonLoadsIt(t *testing.T) {
	h := newHarness(t)
	h.cfg.AccessMode, h.disk.AccessMode = config.ModeDelegated, config.ModeDelegated
	h.restart()
	id := stage(t, h.cfg, "campaign_mode", 3)
	h.disk.AccessMode = config.ModeConservative
	h.start(id) // the approval is recorded once; no second question later
	h.pass()
	h.want(id, StatePolicyChanged, 0)
	h.cfg = h.disk
	h.restart()
	h.pass()
	h.want(id, StateAllSubmitted, 3)
}

func TestStartThatCannotReportLeavesNoApproval(t *testing.T) {
	h := newHarness(t)
	id := stage(t, h.cfg, "campaign_unreadable", 60)
	h.start(id)
	h.pass()
	h.edit(id, func(m *Manifest) { m.AutoAdvance = nil })
	h.daemon.statesErr = errors.New("store is closed")
	if _, err := h.Start(context.Background(), id); err == nil {
		t.Fatal("start succeeded without a status")
	}
	h.edit(id, func(m *Manifest) {
		if m.AutoAdvance != nil {
			t.Fatalf("a failed start recorded approval %+v", m.AutoAdvance)
		}
	})
}

// A chunk whose acknowledgement was not stored is still inflight: the daemon's
// retry state is saved over it, and must not acknowledge it by the way.
func TestUnstoredAcknowledgementKeepsTheChunkInflight(t *testing.T) {
	h := newHarness(t)
	id := stage(t, h.cfg, "campaign_ack", 2)
	path, _ := Path(h.cfg.DataDir, id)
	manifest, err := Load(path, id)
	if err != nil {
		t.Fatal(err)
	}
	previous := AutoAdvance{StartedAt: manifest.CreatedAt, Failures: 3, LastError: "previous failure", NextAttemptAt: manifest.CreatedAt}
	manifest.AutoAdvance = &AutoAdvance{}
	*manifest.AutoAdvance = previous
	dir := filepath.Dir(path)
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	step, err := SubmitNext(context.Background(), callerFunc(func(ctx context.Context, method string, params, result any) error {
		if method == "acquire.submit_once_v1" {
			if err := os.Chmod(dir, 0o500); err != nil {
				return err
			}
		}
		return h.daemon.Call(ctx, method, params, result)
	}), h.cfg, manifest)
	if err != nil || step.PersistErr == nil {
		t.Skipf("cannot make the manifest directory read-only here: %v", err)
	}
	if manifest.Chunks[0].State != ChunkInflight {
		t.Fatalf("chunk state = %s, want %s", manifest.Chunks[0].State, ChunkInflight)
	}
	if *manifest.AutoAdvance != previous {
		t.Fatalf("failed acknowledgement reset the retry backoff: %+v", manifest.AutoAdvance)
	}
}
