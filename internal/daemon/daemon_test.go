package daemon

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"papio/internal/job"
	"papio/internal/store"
	"papio/internal/store/storetest"
	"papio/internal/work"
	"papio/internal/zotio"
)

type fakeLeaseStore struct {
	mu         sync.Mutex
	next       *job.Row
	claimed    bool
	recovered  int
	swept      int
	released   int
	owners     []string
	heartbeats chan struct{}
	closeErr   error
}

func (s *fakeLeaseStore) ClaimNext(_ context.Context, owner string, _ time.Duration) (*job.Row, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.claimed || s.next == nil {
		return nil, nil
	}
	s.claimed = true
	s.owners = append(s.owners, owner)
	return s.next, nil
}

func (s *fakeLeaseStore) Heartbeat(context.Context, string, string, time.Duration) error {
	select {
	case s.heartbeats <- struct{}{}:
	default:
	}
	return nil
}

func (s *fakeLeaseStore) Release(context.Context, string, string) error {
	s.mu.Lock()
	s.released++
	s.mu.Unlock()
	return nil
}

func (s *fakeLeaseStore) RecoverStale(context.Context) ([]string, error) {
	s.mu.Lock()
	s.recovered++
	s.mu.Unlock()
	return nil, nil
}

func (s *fakeLeaseStore) CloseStaleHumanActions(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.swept++
	return s.closeErr
}

func (s *fakeLeaseStore) counts() (recovered, swept, released int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recovered, s.swept, s.released
}

type fakeMaintenance struct{ calls chan struct{} }

func (m *fakeMaintenance) RunDue(context.Context) error {
	select {
	case m.calls <- struct{}{}:
	default:
	}
	return nil
}

type publicationRecoveryProcessor struct{ order chan<- string }

func (p publicationRecoveryProcessor) Process(ctx context.Context, _ *job.Row) error {
	<-ctx.Done()
	return nil
}

func (p publicationRecoveryProcessor) RecoverPreparedPublications(context.Context) error {
	p.order <- "publications"
	return nil
}

type publicationRecoveryStore struct{ order chan<- string }

func (s publicationRecoveryStore) ClaimNext(context.Context, string, time.Duration) (*job.Row, error) {
	return nil, nil
}

func (s publicationRecoveryStore) Heartbeat(context.Context, string, string, time.Duration) error {
	return nil
}

func (s publicationRecoveryStore) Release(context.Context, string, string) error { return nil }

func (s publicationRecoveryStore) RecoverStale(context.Context) ([]string, error) {
	s.order <- "stale"
	return nil, nil
}

func (s publicationRecoveryStore) CloseStaleHumanActions(context.Context) error { return nil }

func (s publicationRecoveryStore) SweepTerminalQuarantine(context.Context) error {
	s.order <- "sweep"
	return nil
}

func TestSchedulerRecoversPreparedPublicationsBeforeStaleRecoveryAndSweep(t *testing.T) {
	order := make(chan string, 3)
	scheduler, err := NewScheduler(publicationRecoveryStore{order: order}, publicationRecoveryProcessor{order: order}, SchedulerConfig{
		Owner: "test", Workers: 1, LeaseDuration: time.Minute, HeartbeatInterval: time.Second, PollInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- scheduler.Run(ctx) }()
	got := []string{<-order, <-order, <-order}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("scheduler run: %v", err)
	}
	if strings.Join(got, ",") != "publications,stale,sweep" {
		t.Fatalf("startup recovery order = %v, want publications before stale recovery and sweep", got)
	}
}

func TestAutostarterUsesExecutableCommandSeamOnce(t *testing.T) {
	var starts int
	var calls [][]string
	starter := &Autostarter{
		SocketPath:    filepath.Join(t.TempDir(), "papio.sock"),
		StartTimeout:  time.Second,
		RetryInterval: time.Millisecond,
		Executable:    func() (string, error) { return "/test/papio", nil },
		Command: func(name string, args ...string) *exec.Cmd {
			calls = append(calls, append([]string{name}, args...))
			return exec.Command(name, args...)
		},
		Start: func(_ context.Context, cmd *exec.Cmd) error {
			if cmd.Stdin == nil || cmd.Stdout == nil || cmd.Stderr == nil {
				t.Error("daemon stdio was not detached")
			}
			starts++
			return nil
		},
		Ready: func(context.Context, string) error {
			if starts == 0 {
				return errors.New("not ready")
			}
			return nil
		},
	}
	result, err := starter.EnsureWithResult(context.Background())
	if err != nil {
		t.Fatalf("EnsureWithResult: %v", err)
	}
	if !result.Started {
		t.Fatal("EnsureWithResult did not report the daemon it started")
	}
	result, err = starter.EnsureWithResult(context.Background())
	if err != nil {
		t.Fatalf("second EnsureWithResult: %v", err)
	}
	if result.Started {
		t.Fatal("EnsureWithResult reported an already-running daemon as started")
	}
	if starts != 1 || len(calls) != 1 {
		t.Fatalf("starts=%d command calls=%d, want one", starts, len(calls))
	}
	want := []string{"/test/papio", "daemon", "--socket", starter.SocketPath}
	if len(calls[0]) != len(want) {
		t.Fatalf("command args = %#v, want %#v", calls[0], want)
	}
	for i := range want {
		if calls[0][i] != want[i] {
			t.Fatalf("command args = %#v, want %#v", calls[0], want)
		}
	}
}

func TestAutostarterRoutesDaemonOutputToLog(t *testing.T) {
	// stdout/stderr must persist to the daemon log (not /dev/null) so swallowed
	// server-side errors stay diagnosable; stdin stays discarded.
	dir := t.TempDir()
	nullFile, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer nullFile.Close()
	logFile, err := os.CreateTemp(dir, "daemon-*.log")
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	started := false
	starter := &Autostarter{
		SocketPath:    filepath.Join(dir, "papio.sock"),
		StartTimeout:  time.Second,
		RetryInterval: time.Millisecond,
		Executable:    func() (string, error) { return "/test/papio", nil },
		Command:       func(name string, args ...string) *exec.Cmd { return exec.Command(name, args...) },
		OpenNull:      func() (*os.File, error) { return nullFile, nil },
		OpenLog:       func() (*os.File, error) { return logFile, nil },
		Start: func(_ context.Context, cmd *exec.Cmd) error {
			if cmd.Stdin != nullFile {
				t.Error("daemon stdin should be discarded to null")
			}
			if cmd.Stdout != logFile || cmd.Stderr != logFile {
				t.Error("daemon stdout/stderr should route to the log file, not null")
			}
			started = true
			return nil
		},
		Ready: func(context.Context, string) error {
			if !started {
				return errors.New("not ready")
			}
			return nil
		},
	}
	if err := starter.Ensure(context.Background()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if !started {
		t.Fatal("daemon was not started")
	}
}

func TestSchedulerProcessesQueuedJobAndHeartbeats(t *testing.T) {
	leaseStore := &fakeLeaseStore{
		next:       &job.Row{ID: "job_01"},
		heartbeats: make(chan struct{}, 1),
		closeErr:   errors.New("stale action cleanup unavailable"),
	}
	processed := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	scheduler, err := NewScheduler(leaseStore, ProcessorFunc(func(ctx context.Context, row *job.Row) error {
		if row.ID != "job_01" {
			t.Errorf("processed unexpected job %q", row.ID)
		}
		close(processed)
		select {
		case <-leaseStore.heartbeats:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}), SchedulerConfig{
		Owner:             "test-worker",
		LeaseDuration:     90 * time.Millisecond,
		HeartbeatInterval: 20 * time.Millisecond,
		PollInterval:      time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- scheduler.Run(ctx) }()
	select {
	case <-processed:
	case <-time.After(time.Second):
		t.Fatal("scheduler did not process queued job")
	}
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("scheduler did not stop after cancellation")
	}
	recovered, swept, released := leaseStore.counts()
	if recovered != 1 {
		t.Fatalf("RecoverStale calls = %d, want 1", recovered)
	}
	if swept != 1 {
		t.Fatalf("CloseStaleHumanActions calls = %d, want 1", swept)
	}
	if released == 0 {
		t.Fatal("scheduler did not release completed lease")
	}
}

func TestSchedulerRunsMaintenanceHookWithoutAffectingWorkers(t *testing.T) {
	maintenance := &fakeMaintenance{calls: make(chan struct{}, 1)}
	scheduler, err := NewScheduler(
		&fakeLeaseStore{heartbeats: make(chan struct{}, 1)},
		ProcessorFunc(func(context.Context, *job.Row) error { return nil }),
		SchedulerConfig{
			Owner: "maintenance-worker", LeaseDuration: time.Second, HeartbeatInterval: 100 * time.Millisecond,
			PollInterval: time.Millisecond, Maintenance: maintenance, MaintenanceInterval: time.Hour,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- scheduler.Run(ctx) }()
	select {
	case <-maintenance.calls:
	case <-time.After(time.Second):
		t.Fatal("scheduler did not run maintenance")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("scheduler did not stop after cancellation")
	}
}

type backgroundFunc func(context.Context)

func (f backgroundFunc) Run(ctx context.Context) { f(ctx) }

// A background runner owns a child process (the Zotero desktop waiter). Run
// must not return while it is still stopping, or the daemon closes its store
// and exits with the process still attached.
func TestSchedulerJoinsBackgroundRunnersBeforeReturning(t *testing.T) {
	started := make(chan struct{})
	var stopped atomic.Bool
	runner := backgroundFunc(func(ctx context.Context) {
		close(started)
		<-ctx.Done()
		time.Sleep(50 * time.Millisecond) // a waiter being reaped
		stopped.Store(true)
	})
	scheduler, err := NewScheduler(
		&fakeLeaseStore{heartbeats: make(chan struct{}, 1)},
		ProcessorFunc(func(context.Context, *job.Row) error { return nil }),
		SchedulerConfig{
			Owner: "background-worker", LeaseDuration: time.Second, HeartbeatInterval: 100 * time.Millisecond,
			PollInterval: time.Millisecond, Background: []BackgroundRunner{runner, nil},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- scheduler.Run(ctx) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("scheduler did not start its background runner")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("scheduler did not stop after cancellation")
	}
	if !stopped.Load() {
		t.Fatal("Run returned before its background runner stopped")
	}
}

func TestSchedulerRecoversExpiredLease(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, storetest.DataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	jobs := &job.Store{S: db}
	id, err := jobs.CreateRequest(ctx, "request_01", work.Work{DOI: "10.1000/example", Title: "Example", Year: 2020}, "", "", job.Policy{AccessMode: "conservative", DesiredVersion: "any", FetchMaxBytes: 1024}, nil, job.PrincipalUnknown)
	if err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}
	row, err := jobs.ClaimNext(ctx, "crashed-worker", 5*time.Millisecond)
	if err != nil || row == nil || row.ID != id {
		t.Fatalf("ClaimNext = %#v, %v", row, err)
	}
	if err := jobs.Transition(ctx, id, job.StateQueued, job.StateResolving, map[string]any{"reason": "test"}); err != nil {
		t.Fatalf("Transition: %v", err)
	}
	time.Sleep(15 * time.Millisecond)

	runCtx, cancel := context.WithCancel(context.Background())
	processed := make(chan struct{}, 1)
	scheduler, err := NewScheduler(jobs, ProcessorFunc(func(ctx context.Context, row *job.Row) error {
		if err := jobs.Transition(ctx, row.ID, job.StateResolving, job.StateFailed, map[string]any{"reason": "test"}, job.WithTerminalReason("test")); err != nil {
			return err
		}
		processed <- struct{}{}
		return nil
	}), SchedulerConfig{Owner: "new-worker", LeaseDuration: time.Second, HeartbeatInterval: 200 * time.Millisecond, PollInterval: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- scheduler.Run(runCtx) }()
	select {
	case <-processed:
	case <-time.After(time.Second):
		t.Fatal("scheduler did not reclaim recovered resolving job")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
	var owner sql.NullString
	if err := db.DB().QueryRowContext(ctx, `SELECT lease_owner FROM jobs WHERE id = ?`, id).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if owner.Valid {
		t.Fatalf("stale lease owner = %q, want cleared", owner.String)
	}
}

func TestSchedulerRejectsUnsafeHeartbeat(t *testing.T) {
	_, err := NewScheduler(&fakeLeaseStore{heartbeats: make(chan struct{}, 1)}, ProcessorFunc(func(context.Context, *job.Row) error { return nil }), SchedulerConfig{Owner: "worker", LeaseDuration: time.Second, HeartbeatInterval: 500 * time.Millisecond})
	if err == nil {
		t.Fatal("NewScheduler accepted heartbeat at half lease")
	}
}

func TestSchedulerRunUsesUniqueLeaseOwners(t *testing.T) {
	leaseStore := &fakeLeaseStore{heartbeats: make(chan struct{}, 1)}
	runOnce := func(jobID string) {
		t.Helper()
		leaseStore.mu.Lock()
		leaseStore.next = &job.Row{ID: jobID}
		leaseStore.claimed = false
		leaseStore.mu.Unlock()
		started := make(chan struct{})
		scheduler, err := NewScheduler(leaseStore, ProcessorFunc(func(ctx context.Context, _ *job.Row) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		}), SchedulerConfig{Owner: "daemon", LeaseDuration: 50 * time.Millisecond, HeartbeatInterval: 10 * time.Millisecond, PollInterval: time.Millisecond})
		if err != nil {
			t.Fatalf("NewScheduler: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- scheduler.Run(ctx) }()
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("scheduler did not claim the job")
		}
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("scheduler did not stop")
		}
	}
	runOnce("job_01")
	runOnce("job_02")
	leaseStore.mu.Lock()
	defer leaseStore.mu.Unlock()
	if len(leaseStore.owners) != 2 {
		t.Fatalf("lease owners = %#v, want two", leaseStore.owners)
	}
	if leaseStore.owners[0] == leaseStore.owners[1] {
		t.Fatalf("lease owners = %#v, want unique tokens per scheduler run", leaseStore.owners)
	}
}

type cancellationHeartbeatStore struct {
	mu               sync.Mutex
	row              *job.Row
	heartbeatStarted chan struct{}
}

func (s *cancellationHeartbeatStore) ClaimNext(context.Context, string, time.Duration) (*job.Row, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.row
	s.row = nil
	return row, nil
}

func (s *cancellationHeartbeatStore) Heartbeat(ctx context.Context, _ string, _ string, _ time.Duration) error {
	select {
	case s.heartbeatStarted <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return ctx.Err()
}

func (s *cancellationHeartbeatStore) Release(context.Context, string, string) error  { return nil }
func (s *cancellationHeartbeatStore) RecoverStale(context.Context) ([]string, error) { return nil, nil }
func (s *cancellationHeartbeatStore) CloseStaleHumanActions(context.Context) error {
	return nil
}

func TestSchedulerIgnoresHeartbeatCancellationAfterSuccess(t *testing.T) {
	store := &cancellationHeartbeatStore{row: &job.Row{ID: "job_01"}, heartbeatStarted: make(chan struct{}, 1)}
	processed := make(chan struct{})
	scheduler, err := NewScheduler(store, ProcessorFunc(func(context.Context, *job.Row) error {
		select {
		case <-store.heartbeatStarted:
			close(processed)
			return nil
		case <-time.After(time.Second):
			return errors.New("heartbeat did not begin")
		}
	}), SchedulerConfig{Owner: "worker", LeaseDuration: 30 * time.Millisecond, HeartbeatInterval: time.Millisecond, PollInterval: time.Millisecond})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- scheduler.Run(ctx) }()
	select {
	case <-processed:
	case <-time.After(time.Second):
		t.Fatal("scheduler did not process job")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("scheduler did not stop after cancellation")
	}
}

func TestSchedulerCancelledBeforeRecoveryReturnsNil(t *testing.T) {
	store := &fakeLeaseStore{heartbeats: make(chan struct{}, 1)}
	scheduler, err := NewScheduler(store, ProcessorFunc(func(context.Context, *job.Row) error { return nil }), SchedulerConfig{Owner: "worker"})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := scheduler.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
	recovered, _, _ := store.counts()
	if recovered != 0 {
		t.Fatalf("RecoverStale calls = %d, want 0", recovered)
	}
}

func TestAutostarterDoesNotSpawnAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	starts := 0
	starter := &Autostarter{
		SocketPath: filepath.Join(t.TempDir(), "papio.sock"),
		Ready:      func(context.Context, string) error { return errors.New("not ready") },
		Start: func(context.Context, *exec.Cmd) error {
			starts++
			return nil
		},
	}
	if err := starter.Ensure(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Ensure error = %v, want context.Canceled", err)
	}
	if starts != 0 {
		t.Fatalf("starts = %d, want 0", starts)
	}
}

func TestAutostarterDefaultCommandOutlivesCallerContext(t *testing.T) {
	started := false
	starter := &Autostarter{
		SocketPath: filepath.Join(t.TempDir(), "papio.sock"),
		Ready: func(context.Context, string) error {
			if started {
				return nil
			}
			return errors.New("not ready")
		},
		Start: func(_ context.Context, cmd *exec.Cmd) error {
			if cmd.Cancel != nil {
				t.Fatal("default daemon command is bound to the caller context")
			}
			started = true
			return nil
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err := starter.Ensure(ctx); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	cancel()
	if !started {
		t.Fatal("daemon command was not started")
	}
}

type heartbeatFailureStore struct {
	row       *job.Row
	claimed   bool
	failed    chan struct{}
	heartbeat error
}

func (s *heartbeatFailureStore) ClaimNext(context.Context, string, time.Duration) (*job.Row, error) {
	if s.claimed {
		return nil, nil
	}
	s.claimed = true
	return s.row, nil
}

func (s *heartbeatFailureStore) Heartbeat(context.Context, string, string, time.Duration) error {
	select {
	case s.failed <- struct{}{}:
	default:
	}
	return s.heartbeat
}

func (s *heartbeatFailureStore) Release(context.Context, string, string) error  { return nil }
func (s *heartbeatFailureStore) RecoverStale(context.Context) ([]string, error) { return nil, nil }
func (s *heartbeatFailureStore) CloseStaleHumanActions(context.Context) error   { return nil }

func TestSchedulerReturnsHeartbeatStorageFailure(t *testing.T) {
	want := errors.New("lease store unavailable")
	store := &heartbeatFailureStore{row: &job.Row{ID: "job_01"}, failed: make(chan struct{}, 1), heartbeat: want}
	scheduler, err := NewScheduler(store, ProcessorFunc(func(ctx context.Context, _ *job.Row) error {
		<-ctx.Done()
		return ctx.Err()
	}), SchedulerConfig{Owner: "worker", LeaseDuration: 30 * time.Millisecond, HeartbeatInterval: time.Millisecond, PollInterval: time.Millisecond})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	err = scheduler.Run(context.Background())
	if !errors.Is(err, want) {
		t.Fatalf("Run error = %v, want heartbeat failure %v", err, want)
	}
}

func TestAutostarterDoesNotStartAfterCommandFactoryCancels(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	starts := 0
	starter := &Autostarter{
		SocketPath: filepath.Join(t.TempDir(), "papio.sock"),
		Ready:      func(context.Context, string) error { return errors.New("not ready") },
		Command: func(name string, args ...string) *exec.Cmd {
			cancel()
			return exec.Command(name, args...)
		},
		Start: func(context.Context, *exec.Cmd) error {
			starts++
			return nil
		},
	}
	if err := starter.Ensure(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Ensure error = %v, want context.Canceled", err)
	}
	if starts != 0 {
		t.Fatalf("starts = %d, want 0", starts)
	}
}

type completionHeartbeatFailureStore struct {
	row              *job.Row
	claimed          bool
	heartbeatStarted chan struct{}
	heartbeat        error
}

func (s *completionHeartbeatFailureStore) ClaimNext(context.Context, string, time.Duration) (*job.Row, error) {
	if s.claimed {
		return nil, nil
	}
	s.claimed = true
	return s.row, nil
}

func (s *completionHeartbeatFailureStore) Heartbeat(ctx context.Context, _ string, _ string, _ time.Duration) error {
	select {
	case s.heartbeatStarted <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return s.heartbeat
}

func (s *completionHeartbeatFailureStore) Release(context.Context, string, string) error { return nil }
func (s *completionHeartbeatFailureStore) RecoverStale(context.Context) ([]string, error) {
	return nil, nil
}
func (s *completionHeartbeatFailureStore) CloseStaleHumanActions(context.Context) error { return nil }

func TestCancelledProcessorPreservesHeartbeatStorageFailure(t *testing.T) {
	want := errors.New("heartbeat storage failure")
	store := &completionHeartbeatFailureStore{
		row:              &job.Row{ID: "job_01"},
		heartbeatStarted: make(chan struct{}, 1),
		heartbeat:        want,
	}
	var scheduler Scheduler
	scheduler.Store = store
	scheduler.Config.HeartbeatInterval = time.Millisecond
	scheduler.Processor = ProcessorFunc(func(ctx context.Context, row *job.Row) error {
		select {
		case <-store.heartbeatStarted:
			scheduler.stopCancelled(row.ID)
			return ctx.Err()
		case <-time.After(time.Second):
			return errors.New("heartbeat did not start")
		}
	})
	if err := scheduler.processLease(context.Background(), store.row, "worker"); !errors.Is(err, want) {
		t.Fatalf("processLease error = %v, want %v", err, want)
	}
}

func TestSchedulerReportsHeartbeatFailureAfterProcessorCompletion(t *testing.T) {
	want := errors.New("heartbeat storage failure")
	store := &completionHeartbeatFailureStore{
		row:              &job.Row{ID: "job_01"},
		heartbeatStarted: make(chan struct{}, 1),
		heartbeat:        want,
	}
	scheduler, err := NewScheduler(store, ProcessorFunc(func(context.Context, *job.Row) error {
		select {
		case <-store.heartbeatStarted:
			return nil
		case <-time.After(time.Second):
			return errors.New("heartbeat did not start")
		}
	}), SchedulerConfig{Owner: "worker", LeaseDuration: 30 * time.Millisecond, HeartbeatInterval: time.Millisecond, PollInterval: time.Millisecond})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	if err := scheduler.Run(context.Background()); !errors.Is(err, want) {
		t.Fatalf("Run error = %v, want heartbeat failure %v", err, want)
	}
}

type claimFailureStore struct{ err error }

func (s claimFailureStore) ClaimNext(context.Context, string, time.Duration) (*job.Row, error) {
	return nil, s.err
}
func (claimFailureStore) Heartbeat(context.Context, string, string, time.Duration) error { return nil }
func (claimFailureStore) Release(context.Context, string, string) error                  { return nil }
func (claimFailureStore) RecoverStale(context.Context) ([]string, error)                 { return nil, nil }
func (claimFailureStore) CloseStaleHumanActions(context.Context) error                   { return nil }

func TestSchedulerReturnsQueuedWorkerFailure(t *testing.T) {
	want := errors.New("claim failure")
	scheduler, err := NewScheduler(claimFailureStore{err: want}, ProcessorFunc(func(context.Context, *job.Row) error { return nil }), SchedulerConfig{Owner: "worker"})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	if err := scheduler.Run(context.Background()); !errors.Is(err, want) {
		t.Fatalf("Run error = %v, want %v", err, want)
	}
}

type maintenanceFunc func(context.Context) error

func (f maintenanceFunc) RunDue(ctx context.Context) error { return f(ctx) }

func TestMaintenanceRunnersRunAllAndReturnFirstError(t *testing.T) {
	var order []string
	errFirst := errors.New("first failure")
	runners := MaintenanceRunners{
		maintenanceFunc(func(context.Context) error { order = append(order, "a"); return nil }),
		nil, // a nil runner is skipped, not a panic
		maintenanceFunc(func(context.Context) error { order = append(order, "b"); return errFirst }),
		maintenanceFunc(func(context.Context) error { order = append(order, "c"); return errors.New("second failure") }),
	}
	err := runners.RunDue(context.Background())
	if !errors.Is(err, errFirst) {
		t.Fatalf("RunDue error = %v, want first error %v", err, errFirst)
	}
	if len(order) != 3 || order[0] != "a" || order[1] != "b" || order[2] != "c" {
		t.Fatalf("run order = %v, want [a b c] (every runner runs despite an earlier error)", order)
	}
}

// releaseFailureStore hands out exactly one job and then fails every Release.
// The hazard is a job the supervisor believes is durably complete staying
// leased until expiry, where stale recovery reprocesses finished work.
type releaseFailureStore struct {
	mu            sync.Mutex
	row           *job.Row
	claimed       bool
	releaseErr    error
	releaseCalls  int
	releaseCtxErr error
}

func (s *releaseFailureStore) ClaimNext(context.Context, string, time.Duration) (*job.Row, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.claimed {
		return nil, nil
	}
	s.claimed = true
	return s.row, nil
}

func (s *releaseFailureStore) Heartbeat(context.Context, string, string, time.Duration) error {
	return nil
}

func (s *releaseFailureStore) Release(ctx context.Context, _ string, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.releaseCalls++
	s.releaseCtxErr = ctx.Err()
	return s.releaseErr
}

func (s *releaseFailureStore) RecoverStale(context.Context) ([]string, error) { return nil, nil }
func (s *releaseFailureStore) CloseStaleHumanActions(context.Context) error   { return nil }

func (s *releaseFailureStore) releases() (calls int, ctxErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.releaseCalls, s.releaseCtxErr
}

func TestSchedulerSurfacesLeaseReleaseFailure(t *testing.T) {
	releaseFailed := errors.New("lease release unavailable")
	processFailed := errors.New("processor rejected the job")
	tests := []struct {
		name string
		// processErr is what the processor returns for the single claimed job.
		processErr error
		wantErr    error
		// rejectErr must not appear in the returned chain.
		rejectErr   error
		wantMessage string
	}{
		{
			name:        "succeeded job reports the release failure",
			wantErr:     releaseFailed,
			wantMessage: "release job job_01",
		},
		{
			name:       "processor failure survives a failing release",
			processErr: processFailed,
			wantErr:    processFailed,
			rejectErr:  releaseFailed,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			leaseStore := &releaseFailureStore{row: &job.Row{ID: "job_01"}, releaseErr: releaseFailed}
			scheduler, err := NewScheduler(leaseStore, ProcessorFunc(func(context.Context, *job.Row) error {
				return tc.processErr
			}), SchedulerConfig{Owner: "worker", LeaseDuration: 30 * time.Millisecond, HeartbeatInterval: time.Millisecond, PollInterval: time.Millisecond})
			if err != nil {
				t.Fatalf("NewScheduler: %v", err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- scheduler.Run(ctx) }()
			var runErr error
			select {
			case runErr = <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("Run kept polling; a swallowed Release failure leaves the finished job leased until expiry")
			}
			if !errors.Is(runErr, tc.wantErr) {
				t.Fatalf("Run error = %v, want %v", runErr, tc.wantErr)
			}
			if tc.rejectErr != nil && errors.Is(runErr, tc.rejectErr) {
				t.Fatalf("Run error = %v, want the processor cause preserved rather than the release failure %v", runErr, tc.rejectErr)
			}
			if tc.wantMessage != "" && !strings.Contains(runErr.Error(), tc.wantMessage) {
				t.Fatalf("Run error = %q, want it to name the unreleased job (%q)", runErr, tc.wantMessage)
			}
			calls, ctxErr := leaseStore.releases()
			if calls != 1 {
				t.Fatalf("Release calls = %d, want 1 release for the one claimed job", calls)
			}
			// Process completion cancels the job context, so Release must get a
			// live context of its own or every completed job fails to release.
			if ctxErr != nil {
				t.Fatalf("Release context error = %v, want a live context after processing completed", ctxErr)
			}
		})
	}
}

type failingMaintenance struct {
	err error
}

func (m *failingMaintenance) RunDue(context.Context) error { return m.err }

// A failing maintenance runner must stay visible while workers keep running:
// every runner's error is named and kept until a clean pass clears it.
func TestMaintenanceFailuresNameFailingRunnersUntilACleanPass(t *testing.T) {
	boom := errors.New("intent store unavailable")
	scheduler, err := NewScheduler(
		&fakeLeaseStore{heartbeats: make(chan struct{}, 1)},
		ProcessorFunc(func(context.Context, *job.Row) error { return nil }),
		SchedulerConfig{
			Owner: "maintenance-health", LeaseDuration: time.Second, HeartbeatInterval: 100 * time.Millisecond,
			PollInterval: time.Millisecond,
			Maintenance: MaintenanceRunners{
				&failingMaintenance{err: boom},
				&fakeMaintenance{calls: make(chan struct{}, 1)},
			},
			MaintenanceInterval: time.Hour,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	scheduler.runMaintenancePass(context.Background())
	failures := scheduler.MaintenanceFailures()
	if len(failures) != 1 {
		t.Fatalf("failures = %v, want one named failure", failures)
	}
	for name, failure := range failures {
		if !strings.Contains(name, "failingMaintenance") {
			t.Fatalf("failure name = %q, want the failing runner type", name)
		}
		if !errors.Is(failure, boom) {
			t.Fatalf("failure = %v, want %v", failure, boom)
		}
	}
	if status := scheduler.MaintenanceStatus(); !strings.Contains(status, "degraded") {
		t.Fatalf("status = %q, want a degraded signal", status)
	}
	healthy, err := NewScheduler(
		&fakeLeaseStore{heartbeats: make(chan struct{}, 1)},
		ProcessorFunc(func(context.Context, *job.Row) error { return nil }),
		SchedulerConfig{
			Owner: "maintenance-health", LeaseDuration: time.Second, HeartbeatInterval: 100 * time.Millisecond,
			PollInterval: time.Millisecond,
			Maintenance: MaintenanceRunners{
				&fakeMaintenance{calls: make(chan struct{}, 1)},
			},
			MaintenanceInterval: time.Hour,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	healthy.maintenanceErr = scheduler.maintenanceErr
	healthy.runMaintenancePass(context.Background())
	if failures := healthy.MaintenanceFailures(); len(failures) != 0 {
		t.Fatalf("failures after a clean pass = %v, want none", failures)
	}
	if status := healthy.MaintenanceStatus(); status != "" {
		t.Fatalf("status after a clean pass = %q, want empty", status)
	}
}

func TestMaintenanceRetainsDeferredRetractionFailureWithoutLogging(t *testing.T) {
	for _, multi := range []bool{false, true} {
		name := "single"
		if multi {
			name = "multiple"
		}
		t.Run(name, func(t *testing.T) {
			db, err := store.Open(context.Background(), storetest.DataDir(t))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			now := time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)
			service := &zotio.Service{
				Store: db, CLI: &zotio.Client{}, RetractionTags: true,
				Now: func() time.Time { return now },
			}
			runner := service.RetractionTagReconciler()
			var maintenance MaintenanceRunner = runner
			if multi {
				maintenance = MaintenanceRunners{nil, runner}
			}
			scheduler := &Scheduler{Config: SchedulerConfig{Maintenance: maintenance}}
			var logs bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logs)
			t.Cleanup(func() { log.SetOutput(previous) })
			scheduler.runMaintenancePass(context.Background())
			if !strings.Contains(scheduler.MaintenanceStatus(), "enable the retraction_watch source") {
				t.Fatalf("initial maintenance status = %q, want the missing-source failure", scheduler.MaintenanceStatus())
			}
			if got := strings.Count(logs.String(), "papio: maintenance"); got != 1 {
				t.Fatalf("initial scheduler error logs = %d, want one", got)
			}
			logged := logs.String()
			now = now.Add(time.Minute)
			if err := runner.RunDue(context.Background()); err != nil {
				t.Fatalf("backoff pass returned a new error: %v", err)
			}
			scheduler.runMaintenancePass(context.Background())
			if !strings.Contains(scheduler.MaintenanceStatus(), "enable the retraction_watch source") || len(scheduler.MaintenanceFailures()) != 1 {
				t.Fatalf("backoff maintenance health = %q, want the retained failure", scheduler.MaintenanceStatus())
			}
			if logs.String() != logged {
				t.Fatalf("backoff pass added log output: %s", logs.String()[len(logged):])
			}
			service.RetractionTags = false
			now = now.Add(5 * time.Minute)
			scheduler.runMaintenancePass(context.Background())
			if status := scheduler.MaintenanceStatus(); status != "" || len(scheduler.MaintenanceFailures()) != 0 {
				t.Fatalf("recovered maintenance health = %q, want no failure", status)
			}
		})
	}
}

// Every runner in one pass reports under its own name, even for repeats.
func TestMaintenanceRunnersReportEveryOutcomeByName(t *testing.T) {
	first := &fakeMaintenance{calls: make(chan struct{}, 1)}
	second := &fakeMaintenance{calls: make(chan struct{}, 1)}
	runners := MaintenanceRunners{first, nil, second}
	errs := runners.RunDueAll(context.Background())
	if len(errs) != 2 {
		t.Fatalf("outcomes = %v, want two named outcomes", errs)
	}
	if _, ok := errs["*daemon.fakeMaintenance"]; !ok {
		t.Fatalf("outcomes = %v, want the base runner name", errs)
	}
	if _, ok := errs["*daemon.fakeMaintenance#2"]; !ok {
		t.Fatalf("outcomes = %v, want the repeated runner disambiguated", errs)
	}
}

func TestSingleMaintenanceRunnerGetsDeadline(t *testing.T) {
	var bounded bool
	s := Scheduler{Config: SchedulerConfig{Maintenance: maintenanceFunc(func(ctx context.Context) error {
		_, bounded = ctx.Deadline()
		return nil
	})}}
	s.runMaintenancePass(context.Background())
	if !bounded {
		t.Fatal("a single maintenance runner can block indefinitely")
	}
}

type blockingRunner struct{}

func (blockingRunner) RunDue(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

// A runner stuck on a wedged dependency must not hold the runners after it.
func TestMaintenanceRunnerDeadlineFreesLaterRunners(t *testing.T) {
	prev := maintenanceRunnerDeadline
	maintenanceRunnerDeadline = 50 * time.Millisecond
	t.Cleanup(func() { maintenanceRunnerDeadline = prev })
	after := &fakeMaintenance{calls: make(chan struct{}, 1)}
	done := make(chan map[string]error, 1)
	go func() { done <- MaintenanceRunners{blockingRunner{}, after}.RunDueAll(context.Background()) }()
	select {
	case errs := <-done:
		if !errors.Is(errs["daemon.blockingRunner"], context.DeadlineExceeded) {
			t.Fatalf("blocking runner outcome = %v, want deadline exceeded", errs)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a blocked runner held the runners after it")
	}
	select {
	case <-after.calls:
	default:
		t.Fatal("the runner after the blocked one never ran")
	}
}
