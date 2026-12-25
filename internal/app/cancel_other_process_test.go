// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package app

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/store"
)

// cancellingRegistry cancels a job while the pass that owns it waits for the
// DOI registry.
type cancellingRegistry struct {
	registered bool
	cancel     func()
}

func (r *cancellingRegistry) Registered(context.Context, string) (bool, error) {
	r.cancel()
	return r.registered, nil
}

// `papio mcp` serves cancellation from its own process, so the daemon's worker
// learns about it from the store alone. A cancellation that lands after
// resolving, before the pass settles the exhausted job, wins; the pass must
// not report the lost transition as a processor failure, which stops the
// daemon.
func TestProcessAcceptsCancellationFromAnotherProcess(t *testing.T) {
	for name, registered := range map[string]bool{"parks": true, "ends unavailable": false} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			svc, jobs := exhaustionService(t)
			id, err := svc.Submit(ctx, protocol.WorkRequest{
				SchemaVersion: protocol.WorkRequestSchemaVersion, RequestID: "wr_cancel_elsewhere",
				Identifiers:    &protocol.Identifiers{DOI: "10.1016/j.cedpsych.2020.101860"},
				Title:          "Intrinsic and extrinsic motivation from a self-determination theory perspective",
				DesiredVersion: "any",
			})
			if err != nil {
				t.Fatal(err)
			}
			otherDB, err := store.Open(ctx, filepath.Dir(jobs.S.Path()))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = otherDB.Close() }()
			other := &job.Store{S: otherDB}
			svc.DOIRegistry = &cancellingRegistry{registered: registered, cancel: func() {
				if err := other.Cancel(ctx, id, job.TerminalReasonCancelledByUser); err != nil {
					t.Errorf("cancel: %v", err)
				}
			}}
			row, err := jobs.Claim(ctx, id, "worker", time.Minute)
			if err != nil || row == nil {
				t.Fatalf("claim = %+v, %v", row, err)
			}
			if err := svc.Process(ctx, row); err != nil {
				t.Errorf("Process = %v, want the cancellation accepted", err)
			}
			if got, err := jobs.Get(ctx, id); err != nil || got.State != job.StateCancelled {
				t.Errorf("job = %+v, %v; want cancelled", got, err)
			}
		})
	}
}
