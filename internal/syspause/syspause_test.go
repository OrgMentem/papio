// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package syspause

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"papio/internal/job"
	"papio/internal/store"
	"papio/internal/store/storetest"
)

func openJobs(t *testing.T, dir string) (*job.Store, func()) {
	t.Helper()
	db, err := store.Open(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	return &job.Store{S: db}, func() { _ = db.Close() }
}

func TestPauseSurvivesARestartUntilResume(t *testing.T) {
	ctx := context.Background()
	dir := storetest.DataDir(t)
	jobs, closeDB := openJobs(t, dir)
	gate := New(jobs)
	if err := gate.Check(ctx); err != nil {
		t.Fatalf("a fresh store is paused: %v", err)
	}
	paused, err := gate.Pause(ctx, "  library\nis moving ")
	if err != nil || !paused.Paused || paused.Reason != "library is moving" || paused.PausedAt == "" {
		t.Fatalf("Pause = %+v, %v", paused, err)
	}
	closeDB()

	jobs, closeDB = openJobs(t, dir)
	defer closeDB()
	gate = New(jobs)
	if err := gate.Check(ctx); !errors.Is(err, ErrPaused) {
		t.Fatalf("Check after a restart = %v, want ErrPaused", err)
	}
	if state, err := gate.Status(ctx); err != nil || state != paused {
		t.Fatalf("Status after a restart = %+v, %v; want %+v", state, err, paused)
	}
	if state, err := gate.Resume(ctx); err != nil || state != (State{}) {
		t.Fatalf("Resume = %+v, %v", state, err)
	}
	if gate.Paused(ctx) {
		t.Fatal("still paused after resume")
	}
}

func TestRepeatedPauseAndResumeWriteNothingNew(t *testing.T) {
	ctx := context.Background()
	jobs, closeDB := openJobs(t, storetest.DataDir(t))
	defer closeDB()
	gate := New(jobs)
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	gate.Now = func() time.Time { return now }
	count := func(kind string) int {
		events, err := jobs.EventsOfKind(ctx, kind, 10)
		if err != nil {
			t.Fatal(err)
		}
		return len(events)
	}
	if _, err := gate.Resume(ctx); err != nil || count(ResumedEvent) != 0 {
		t.Fatalf("resume while running: err=%v events=%d", err, count(ResumedEvent))
	}
	first, err := gate.Pause(ctx, "travel")
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	if again, err := gate.Pause(ctx, ""); err != nil || again != first || count(PausedEvent) != 1 {
		t.Fatalf("second pause = %+v, %v (%d events); want the first one kept", again, err, count(PausedEvent))
	}
	changed, err := gate.Pause(ctx, "quota")
	if err != nil || changed.Reason != "quota" || changed.PausedAt != first.PausedAt {
		t.Fatalf("pause with a new reason = %+v, %v", changed, err)
	}
	if _, err := gate.Pause(ctx, strings.Repeat("x", MaxReasonRunes+1)); !errors.Is(err, ErrReasonTooLong) {
		t.Fatalf("long reason error = %v", err)
	}
}

// papio mcp opens the store itself, so the daemon's gate has to notice a pause
// another gate wrote.
func TestAPauseWrittenByAnotherGateIsSeen(t *testing.T) {
	ctx := context.Background()
	jobs, closeDB := openJobs(t, storetest.DataDir(t))
	defer closeDB()
	now := time.Now()
	daemon := New(jobs)
	daemon.Now = func() time.Time { return now }
	if daemon.Paused(ctx) {
		t.Fatal("paused before any pause")
	}
	if _, err := New(jobs).Pause(ctx, ""); err != nil {
		t.Fatal(err)
	}
	now = now.Add(refreshAfter)
	if !daemon.Paused(ctx) {
		t.Fatal("the other gate's pause was not seen")
	}
}

func TestAnUnreadableStoreKeepsTheLastAnswer(t *testing.T) {
	ctx := context.Background()
	jobs, closeDB := openJobs(t, storetest.DataDir(t))
	now := time.Now()
	running, unread := New(jobs), New(jobs)
	running.Now = func() time.Time { return now }
	if running.Paused(ctx) {
		t.Fatal("paused before any pause")
	}
	closeDB()
	now = now.Add(time.Minute)
	if running.Paused(ctx) {
		t.Fatal("a read failure paused a running gate")
	}
	if !unread.Paused(ctx) {
		t.Fatal("a gate that never read its state must not start work")
	}
}

func TestANilGateIsNeverPaused(t *testing.T) {
	var gate *Gate
	if err := gate.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
}
