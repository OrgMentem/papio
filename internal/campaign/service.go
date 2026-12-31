// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package campaign

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"papio/internal/batch"
	"papio/internal/config"
	"papio/internal/store"
)

// Errors the RPC layer classifies.
var (
	ErrNotFound = errors.New("campaign not found")
	ErrBusy     = errors.New("campaign is busy with another submission; try again when it finishes")
)

// States of a campaign's submission. They say nothing about whether the
// submitted papers were acquired; Status.Acquisition does.
const (
	StateReady         = "ready"
	StateWaiting       = "waiting_for_capacity"
	StatePaused        = "paused"
	StatePolicyChanged = "policy_changed"
	StateRetrying      = "retrying"
	StateAllSubmitted  = "all_submitted"
)

const (
	retryBase = time.Minute
	retryMax  = time.Hour
	lockWait  = 5 * time.Second
)

// Submission is how much of the campaign has been handed to the queue.
type Submission struct {
	Works              int  `json:"works"`
	Chunks             int  `json:"chunks"`
	ChunksAcknowledged int  `json:"chunks_acknowledged"`
	NextChunkWorks     int  `json:"next_chunk_works"`
	Complete           bool `json:"complete"`
}

// Acquisition is what became of the submitted jobs. Waiting jobs are parked on
// a person. Complete means that every chunk was submitted and every job
// finished, not that every paper was found.
type Acquisition struct {
	Jobs     int  `json:"jobs"`
	Active   int  `json:"active"`
	Waiting  int  `json:"waiting"`
	Finished int  `json:"finished"`
	Complete bool `json:"complete"`
}

// Status is the campaigns.start_v1 and campaigns.status_v1 result.
type Status struct {
	CampaignID    string      `json:"campaign_id"`
	State         string      `json:"state"`
	Detail        string      `json:"detail"`
	AutoAdvance   bool        `json:"auto_advance"`
	StartedAt     string      `json:"started_at,omitempty"`
	Paused        bool        `json:"paused"`
	ActiveWindow  int         `json:"active_window"`
	Submission    Submission  `json:"submission"`
	Acquisition   Acquisition `json:"acquisition"`
	LastError     string      `json:"last_error,omitempty"`
	NextAttemptAt string      `json:"next_attempt_at,omitempty"`
}

// Service advances started campaigns and reconciles durable milestones from
// submission receipts, including those written by manual runs.
type Service struct {
	Caller batch.Caller
	Store  *store.Store
	Paused func(context.Context) bool
	// Config is the configuration the daemon runs with. Its jobs and
	// ownership lookups use this one.
	Config config.Config
	// LoadConfig reads the configuration as it is now on disk. A campaign
	// advances only while both match it: the user may have changed the
	// sources without restarting the daemon. Nil skips the second check.
	LoadConfig func() (config.Config, error)
	Now        func() time.Time

	// Only the maintenance goroutine touches the fields below.
	failure error
	logged  map[string]string
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// checkPolicy returns ErrPolicyChanged, ErrModeNarrowed, or the reason the
// configuration could not be read.
func (s *Service) checkPolicy(manifest *Manifest) error {
	if err := PolicyMatches(s.Config, manifest); err != nil {
		return err
	}
	if s.LoadConfig == nil {
		return nil
	}
	current, err := s.LoadConfig()
	if err != nil {
		return fmt.Errorf("reading the current configuration: %w", err)
	}
	if err := PolicyMatches(current, manifest); err != nil {
		return err
	}
	// The daemon submits under the mode it started with. A mode the user has
	// since narrowed on disk must not be outrun.
	if mode := s.Config.AccessMode; mode != "" && current.NarrowAccessMode(current.AccessMode, mode) != mode {
		return ErrModeNarrowed
	}
	return nil
}

// RunDue submits at most one chunk of each started campaign that has room.
// It returns only failures that are new in this pass; MaintenanceFailure keeps
// reporting one until its campaign recovers.
func (s *Service) RunDue(ctx context.Context) error {
	entries, err := os.ReadDir(filepath.Join(s.Config.DataDir, "campaigns"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var fresh, standing []error
	logged := map[string]string{}
	paused := s.Paused != nil && s.Paused(ctx)
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || entry.IsDir() || !ValidID(id) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		started, err := s.advance(ctx, id, paused)
		if err == nil {
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err = fmt.Errorf("campaign %s: %w", id, err)
		logged[id] = err.Error()
		if s.logged[id] != logged[id] {
			fresh = append(fresh, err)
		}
		// A manifest that cannot be read proves no approval, so it is logged
		// once but does not mark the daemon as degraded.
		if started {
			standing = append(standing, err)
		}
	}
	s.logged, s.failure = logged, errors.Join(standing...)
	return errors.Join(fresh...)
}

// MaintenanceFailure reports the started campaigns whose last attempt failed.
func (s *Service) MaintenanceFailure() error { return s.failure }

// advance runs one campaign's step and reports whether it is a started one.
// Waiting, paused and policy-changed campaigns are not errors.
func (s *Service) advance(ctx context.Context, id string, paused bool) (bool, error) {
	path, err := Path(s.Config.DataDir, id)
	if err != nil {
		return false, err
	}
	// A pause gates submission only. Receipts are immutable: once there is
	// nothing to submit we can observe them without taking the writer lock.
	manifest, err := Load(path, id)
	if err != nil {
		return false, err
	}
	if paused || !manifest.due() {
		return manifest.AutoAdvance != nil, s.recordProgress(ctx, manifest)
	}
	unlock, locked, err := tryLock(path + ".lock")
	if err != nil {
		return true, err
	}
	if !locked {
		return true, nil // Another command is changing it; the next pass looks again.
	}
	defer unlock()
	// The approval, pause and receipts that count are those read under the lock.
	manifest, err = Load(path, id)
	if err != nil {
		return false, err
	}
	if manifest.due() {
		err = s.submit(ctx, manifest)
	}
	// Activity failures must never put an acknowledged chunk back on retry.
	return manifest.AutoAdvance != nil, errors.Join(err, s.recordProgress(ctx, manifest))
}

func (s *Service) submit(ctx context.Context, manifest *Manifest) error {
	if err := s.checkPolicy(manifest); errors.Is(err, ErrPolicyChanged) || errors.Is(err, ErrModeNarrowed) {
		return nil
	} else if err != nil {
		return err
	}
	auto := manifest.AutoAdvance
	if next, err := time.Parse(time.RFC3339Nano, auto.NextAttemptAt); err == nil && s.now().Before(next) {
		return errors.New(auto.LastError)
	}
	step, err := submitNext(ctx, s.Caller, s.Config, manifest, "scheduler")
	var full *WindowFullError
	if errors.As(err, &full) {
		if auto.LastError == "" {
			return nil
		}
		auto.ClearFailure() // Reading the jobs works again.
		return Write(s.Config.DataDir, manifest)
	}
	if err == nil && step != nil {
		err = step.Err()
	}
	// A daemon that is stopping interrupts the chunk; that is not a failure,
	// and the next start finishes it from its receipts.
	if err == nil || errors.Is(ctx.Err(), context.Canceled) {
		return err
	}
	auto.LastError = oneLine(err)
	auto.NextAttemptAt = store.FormatTime(s.now().Add(retryDelay(auto.Failures)))
	auto.Failures++
	if writeErr := Write(s.Config.DataDir, manifest); writeErr != nil {
		return errors.Join(errors.New(auto.LastError), writeErr)
	}
	return errors.New(auto.LastError)
}

// due reports whether the daemon has authority and work left to submit.
func (m *Manifest) due() bool {
	return m.AutoAdvance != nil && !m.Paused && m.NextChunk() >= 0
}

func retryDelay(failures int) time.Duration {
	if failures >= 6 {
		return retryMax
	}
	return retryBase << failures
}

func oneLine(err error) string {
	message := store.StripTerminalControls(strings.Join(strings.Fields(err.Error()), " "))
	if len(message) > 500 {
		message = strings.ToValidUTF8(message[:500], "")
	}
	return message
}

// Start records the approval to submit the remaining chunks unattended. It
// submits nothing itself. A pause stays in force.
func (s *Service) Start(ctx context.Context, id string) (*Status, error) {
	path, err := s.find(id)
	if err != nil {
		return nil, err
	}
	unlock, err := waitLock(ctx, path+".lock")
	if err != nil {
		return nil, err
	}
	defer unlock()
	manifest, err := Load(path, id)
	if err != nil {
		return nil, err
	}
	if manifest.NextChunk() < 0 {
		return s.status(ctx, manifest)
	}
	// A narrowed mode only holds submission: the approval is recorded, and the
	// restarted daemon acts on it without being asked again.
	if err := s.checkPolicy(manifest); err != nil && !errors.Is(err, ErrModeNarrowed) {
		return nil, err
	}
	if manifest.AutoAdvance == nil {
		manifest.AutoAdvance = &AutoAdvance{StartedAt: store.FormatTime(s.now())}
	}
	manifest.AutoAdvance.ClearFailure()
	// Build the reply first: a start that reports an error must not leave an
	// approval behind for the daemon to act on.
	status, err := s.status(ctx, manifest)
	if err != nil {
		return nil, err
	}
	if err := Write(s.Config.DataDir, manifest); err != nil {
		return nil, err
	}
	return status, nil
}

// Status describes one campaign without changing it.
func (s *Service) Status(ctx context.Context, id string) (*Status, error) {
	path, err := s.find(id)
	if err != nil {
		return nil, err
	}
	manifest, err := Load(path, id)
	if err != nil {
		return nil, err
	}
	return s.status(ctx, manifest)
}

func (s *Service) find(id string) (string, error) {
	path, err := Path(s.Config.DataDir, id)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return "", ErrNotFound
	} else if err != nil {
		return "", err
	}
	return path, nil
}

func (s *Service) status(ctx context.Context, manifest *Manifest) (*Status, error) {
	progress, err := CountJobs(ctx, s.Caller, s.Config.DataDir, manifest)
	if err != nil {
		return nil, err
	}
	next := manifest.NextChunk()
	status := &Status{
		CampaignID: manifest.ID, Paused: manifest.Paused, ActiveWindow: Window,
		Submission:  Submission{Works: len(manifest.Works), Chunks: len(manifest.Chunks), Complete: next < 0},
		Acquisition: progress.acquisition(next < 0),
	}
	for _, chunk := range manifest.Chunks {
		if chunk.State == ChunkAcknowledged {
			status.Submission.ChunksAcknowledged++
		}
	}
	auto := manifest.AutoAdvance
	if auto != nil {
		status.AutoAdvance, status.StartedAt = true, auto.StartedAt
		status.LastError, status.NextAttemptAt = auto.LastError, auto.NextAttemptAt
	}
	if next < 0 {
		status.State = StateAllSubmitted
		status.Detail = "every chunk is submitted; the report has each paper's outcome"
		return status, nil
	}
	chunk := manifest.Chunks[next]
	status.Submission.NextChunkWorks = chunk.End - chunk.Start
	policyErr := s.checkPolicy(manifest)
	switch {
	case manifest.Paused:
		status.State, status.Detail = StatePaused, "nothing more is submitted until the campaign is resumed"
	case errors.Is(policyErr, ErrPolicyChanged):
		status.State = StatePolicyChanged
		status.Detail = "the library configuration differs from the one the campaign was staged with, on disk or in the running daemon; restore it (and restart the daemon if it started with another one) to continue"
	case errors.Is(policyErr, ErrModeNarrowed):
		status.State, status.Detail = StatePolicyChanged, policyErr.Error()
	case policyErr != nil:
		return nil, policyErr
	case status.LastError != "":
		status.State, status.Detail = StateRetrying, "the last submission did not finish; the daemon tries again at next_attempt_at"
	case chunk.State == ChunkPending && progress.Active+status.Submission.NextChunkWorks > Window:
		status.State = StateWaiting
		status.Detail = fmt.Sprintf("the next chunk of %d needs %d of the %d unfinished works to finish; works waiting for you do not count", status.Submission.NextChunkWorks, progress.Active+status.Submission.NextChunkWorks-Window, progress.Active)
	case auto != nil:
		status.State, status.Detail = StateReady, "the daemon submits the next chunk within about a minute"
	default:
		status.State, status.Detail = StateReady, "run the campaign for one chunk, or start it to let the daemon submit the rest"
	}
	return status, nil
}

// waitLock takes the campaign lock, or gives up with ErrBusy: a submission in
// progress can hold it for longer than a command should wait.
func waitLock(ctx context.Context, path string) (func(), error) {
	deadline := time.Now().Add(lockWait)
	for {
		unlock, locked, err := tryLock(path)
		if err != nil {
			return nil, err
		}
		if locked {
			return unlock, nil
		}
		if time.Now().After(deadline) {
			return nil, ErrBusy
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}
