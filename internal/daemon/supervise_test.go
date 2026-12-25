// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestSuperviseRestartsUntilTheDaemonEndsCleanly(t *testing.T) {
	runs, failures := 0, 0
	Supervise(context.Background(), func(context.Context) error {
		runs++
		if runs < 3 {
			return errors.New("crashed")
		}
		return nil
	}, time.Millisecond, func(error) { failures++ })
	if runs != 3 || failures != 2 {
		t.Fatalf("runs = %d, failures = %d, want 3 and 2", runs, failures)
	}
}

func TestSuperviseEndsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	runs := 0
	Supervise(ctx, func(context.Context) error { runs++; return errors.New("crashed") }, time.Hour, func(error) { cancel() })
	if runs != 1 {
		t.Fatalf("runs = %d, want 1", runs)
	}
}

// TestSupervisedMarkOutlivesPhases pins that every later phase still says the
// service started the daemon: advance builds a new Status for each one.
func TestSupervisedMarkOutlivesPhases(t *testing.T) {
	dir := t.TempDir()
	instance, err := AcquireInstance(dir, filepath.Join(dir, "papio.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer instance.Release()
	if status, _ := ReadInstance(dir); status.Supervised {
		t.Fatal("an ordinary daemon reads as supervised")
	}
	instance.MarkSupervised()
	if err := instance.BeginStoreWork(PhaseCredentials); err != nil {
		t.Fatal(err)
	}
	instance.SetPhase(PhaseRunning)
	if status, held := ReadInstance(dir); !held || !status.Supervised || status.Phase != PhaseRunning {
		t.Fatalf("status = %+v, held %t", status, held)
	}
}
