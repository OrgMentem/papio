// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package daemon

import (
	"context"
	"time"
)

// Supervise runs a daemon through run and runs it again when it fails, at
// most once every retry. It returns when run succeeds, which is how a daemon
// ends after 'papio daemon stop' or when another daemon owns the data
// directory, or when ctx ends. launchd and systemd do this themselves; the
// Windows Task Scheduler does not restart a program that exits with an error.
func Supervise(ctx context.Context, run func(context.Context) error, retry time.Duration, onFailure func(error)) {
	for {
		started := time.Now()
		err := run(ctx)
		if err == nil || ctx.Err() != nil {
			return
		}
		onFailure(err)
		timer := time.NewTimer(retry - time.Since(started))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
