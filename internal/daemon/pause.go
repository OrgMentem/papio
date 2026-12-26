// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package daemon

import "context"

// pausedRunner skips a maintenance runner while acquisition is paused.
type pausedRunner struct {
	MaintenanceRunner
	paused func(context.Context) bool
}

// UnlessPaused wraps a runner that sends requests or starts work, so its passes
// are skipped while paused reports true. The runner decides what is due from
// its own durable state, so the first pass after a resume catches up. Its
// diagnostic name and its last known health stay visible.
func UnlessPaused(r MaintenanceRunner, paused func(context.Context) bool) MaintenanceRunner {
	if r == nil || paused == nil {
		return r
	}
	return pausedRunner{MaintenanceRunner: r, paused: paused}
}

func (r pausedRunner) RunDue(ctx context.Context) error {
	if r.paused(ctx) {
		return nil
	}
	return r.MaintenanceRunner.RunDue(ctx)
}

func (r pausedRunner) MaintenanceFailure() error {
	return maintenanceFailure(r.MaintenanceRunner, nil)
}
