// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"papio/internal/job"
	"papio/internal/syspause"
)

func TestSchedulerClaimsNothingWhilePaused(t *testing.T) {
	leases := &fakeLeaseStore{next: &job.Row{ID: "job_01"}, heartbeats: make(chan struct{}, 1)}
	var paused atomic.Bool
	paused.Store(true)
	asked := make(chan struct{}, 1)
	processed := make(chan struct{})
	scheduler, err := NewScheduler(leases, ProcessorFunc(func(context.Context, *job.Row) error {
		close(processed)
		// The pause arrived while the job ran: it stops between steps.
		return fmt.Errorf("resolving: %w", syspause.ErrPaused)
	}), SchedulerConfig{
		Owner: "w", LeaseDuration: time.Second, HeartbeatInterval: 100 * time.Millisecond, PollInterval: time.Millisecond,
		Paused: func(context.Context) bool {
			select {
			case asked <- struct{}{}:
			default:
			}
			return paused.Load()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- scheduler.Run(ctx) }()
	for range 3 {
		select {
		case <-asked:
		case <-time.After(5 * time.Second):
			t.Fatal("the worker stopped asking about the pause")
		}
	}
	leases.mu.Lock()
	claimed := leases.claimed
	leases.mu.Unlock()
	if claimed {
		t.Fatal("a paused scheduler claimed a job")
	}
	paused.Store(false)
	select {
	case <-processed:
	case <-time.After(5 * time.Second):
		t.Fatal("the job did not run after resume")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, _, released := leases.counts(); released == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a job stopped by the pause kept its lease")
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case err := <-done:
		t.Fatalf("a paused job stopped the scheduler: %v", err)
	default:
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

type countingRunner struct {
	runs   int
	health error
}

func (r *countingRunner) RunDue(context.Context) error { r.runs++; return nil }
func (r *countingRunner) MaintenanceFailure() error    { return r.health }

func TestUnlessPausedSkipsPassesAndKeepsNameAndHealth(t *testing.T) {
	paused := true
	runner := &countingRunner{health: errors.New("still failing")}
	gated := UnlessPaused(runner, func(context.Context) bool { return paused })
	if err := gated.RunDue(context.Background()); err != nil || runner.runs != 0 {
		t.Fatalf("paused pass: err=%v runs=%d", err, runner.runs)
	}
	if err := maintenanceFailure(gated, nil); !errors.Is(err, runner.health) {
		t.Fatalf("health behind the gate = %v", err)
	}
	if got, want := runnerName(gated), runnerName(runner); got != want {
		t.Fatalf("name = %q, want %q", got, want)
	}
	paused = false
	if err := gated.RunDue(context.Background()); err != nil || runner.runs != 1 {
		t.Fatalf("resumed pass: err=%v runs=%d", err, runner.runs)
	}
}
