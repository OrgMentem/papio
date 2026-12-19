// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package job

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"papio/internal/store"
)

// TestClaimNextSkipsLocallyHeldJobAfterWallClockJump pins papio-e1e6e896: a
// wall-clock jump (laptop sleep, NTP step) that expires a live holder's
// durable lease text must not hand the job to another local worker. The
// holder's heartbeat keeps working; after it releases, the job is claimable
// again.
func TestClaimNextSkipsLocallyHeldJobAfterWallClockJump(t *testing.T) {
	js := testStore(t)
	ctx := context.Background()
	id, err := js.CreateRequest(ctx, "wr_walljump_01", testWork(), "", "", testPolicy(), nil, PrincipalUnknown)
	if err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}
	held, err := js.ClaimNext(ctx, "worker-a", time.Minute)
	if err != nil || held == nil || held.ID != id {
		t.Fatalf("ClaimNext = %#v, %v; want the job for worker-a", held, err)
	}
	// Simulate the wall clock jumping past the lease while worker A is still
	// alive: the durable text reads expired although the holder never left.
	past := store.FormatTime(time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC))
	if _, err := js.S.DB().ExecContext(ctx, `UPDATE jobs SET lease_expires_at = ? WHERE id = ?`, past, id); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	if other, err := js.ClaimNext(ctx, "worker-b", time.Minute); err != nil || other != nil {
		t.Fatalf("ClaimNext for worker-b = %#v, %v; want nil (job still held by worker-a)", other, err)
	}
	if err := js.Heartbeat(ctx, id, "worker-a", time.Minute); err != nil {
		t.Fatalf("Heartbeat for worker-a: %v", err)
	}
	if err := js.Release(ctx, id, "worker-a"); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if other, err := js.ClaimNext(ctx, "worker-b", time.Minute); err != nil || other == nil || other.ID != id {
		t.Fatalf("ClaimNext after release = %#v, %v; want the job for worker-b", other, err)
	}
}

// TestClaimNextRejudgesStateAtTheDecisiveUpdate pins papio-578c58beda13ddac:
// a transition that commits between ClaimNext's candidate select and its
// lease update clears the lease, so the update must re-judge the state and
// retry_at too. Otherwise a job just backed off to a future retry_at, or just
// parked, is leased and dispatched at once.
func TestClaimNextRejudgesStateAtTheDecisiveUpdate(t *testing.T) {
	future := store.FormatTime(time.Now().Add(time.Hour))
	for _, tc := range []struct {
		name   string
		update string
		args   []any
	}{
		{"retry_wait not yet due", `UPDATE jobs SET state = 'retry_wait', retry_at = ?, lease_owner = NULL, lease_expires_at = NULL WHERE id = ?`, []any{future}},
		{"awaiting_human", `UPDATE jobs SET state = 'awaiting_human', lease_owner = NULL, lease_expires_at = NULL WHERE id = ?`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			js := testStore(t)
			ctx := context.Background()
			id, err := js.CreateRequest(ctx, "wr_claim_toctou_01", testWork(), "", "", testPolicy(), nil, PrincipalUnknown)
			if err != nil {
				t.Fatalf("CreateRequest: %v", err)
			}
			claimNextBeforeUpdateForTest = func(jobID string) {
				if _, err := js.S.DB().ExecContext(ctx, tc.update, append(tc.args, jobID)...); err != nil {
					t.Errorf("concurrent transition: %v", err)
				}
			}
			t.Cleanup(func() { claimNextBeforeUpdateForTest = nil })
			row, err := js.ClaimNext(ctx, "worker-a", time.Minute)
			if err != nil || row != nil {
				t.Fatalf("ClaimNext = %#v, %v; want nil (row no longer runnable)", row, err)
			}
			var owner sql.NullString
			if err := js.S.DB().QueryRowContext(ctx, `SELECT lease_owner FROM jobs WHERE id = ?`, id).Scan(&owner); err != nil {
				t.Fatalf("read lease: %v", err)
			}
			if owner.Valid {
				t.Fatalf("lease_owner = %q; want no lease on a row that left the runnable set", owner.String)
			}
		})
	}
}

// TestReleasingTransitionKeepsANewerClaimantsHold pins the owner-specific
// unhold: a lease-clearing transition by the old holder must not delete a
// hold that another claimant registered between that transition's commit and
// its unhold. Otherwise a wall-clock jump hands the new holder's job to a
// third worker.
func TestReleasingTransitionKeepsANewerClaimantsHold(t *testing.T) {
	js := testStore(t)
	ctx := context.Background()
	id, err := js.CreateRequest(ctx, "wr_unhold_owner_01", testWork(), "", "", testPolicy(), nil, PrincipalUnknown)
	if err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}
	if row, err := js.ClaimNext(ctx, "worker-a", time.Minute); err != nil || row == nil || row.ID != id {
		t.Fatalf("ClaimNext for worker-a = %#v, %v", row, err)
	}
	if err := js.Transition(ctx, id, StateQueued, StateResolving, nil); err != nil {
		t.Fatalf("to resolving: %v", err)
	}
	// Worker B registers its hold in the window after A's releasing commit
	// and before A's unhold runs.
	js.heldMu.Lock()
	js.held[id] = "worker-b"
	js.heldMu.Unlock()
	if err := js.Transition(ctx, id, StateResolving, StateRetryWait, nil, WithRetryAt(time.Now().Add(-time.Second))); err != nil {
		t.Fatalf("to retry_wait: %v", err)
	}
	// B's durable claim, then a wall-clock jump past its lease text.
	past := store.FormatTime(time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC))
	if _, err := js.S.DB().ExecContext(ctx, `UPDATE jobs SET lease_owner = 'worker-b', lease_expires_at = ? WHERE id = ?`, past, id); err != nil {
		t.Fatalf("simulate worker-b lease: %v", err)
	}
	if other, err := js.ClaimNext(ctx, "worker-c", time.Minute); err != nil || other != nil {
		t.Fatalf("ClaimNext for worker-c = %#v, %v; want nil (job held by worker-b)", other, err)
	}
}

// A due retry_wait job that a worker has just claimed is being dispatched.
// `jobs retry` must not move it to resolving and clear that live lease:
// another worker would then claim the unowned resolving row and run the job
// beside the first. Once the claimant lets go, retry works again.
func TestRetryRefusesADueRetryWaitJobUnderALiveClaim(t *testing.T) {
	js := testStore(t)
	ctx := context.Background()
	id, err := js.CreateRequest(ctx, "wr_retry_claimed_01", testWork(), "", "", testPolicy(), nil, PrincipalUnknown)
	if err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}
	if err := js.Transition(ctx, id, StateQueued, StateResolving, nil); err != nil {
		t.Fatalf("to resolving: %v", err)
	}
	if err := js.Transition(ctx, id, StateResolving, StateRetryWait, nil, WithRetryAt(time.Now().Add(-time.Second))); err != nil {
		t.Fatalf("to retry_wait: %v", err)
	}
	if row, err := js.ClaimNext(ctx, "worker-a", time.Minute); err != nil || row == nil || row.ID != id {
		t.Fatalf("ClaimNext for worker-a = %#v, %v", row, err)
	}
	if err := js.Retry(ctx, id); !errors.Is(err, ErrConflict) {
		t.Fatalf("Retry under a live claim = %v; want ErrConflict", err)
	}
	if other, err := js.ClaimNext(ctx, "worker-b", time.Minute); err != nil || other != nil {
		t.Fatalf("ClaimNext for worker-b = %#v, %v; want nil (job claimed by worker-a)", other, err)
	}
	row, err := js.Get(ctx, id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if row.State != StateRetryWait || row.LeaseOwner != "worker-a" {
		t.Fatalf("job = state %q lease %q; want retry_wait leased to worker-a", row.State, row.LeaseOwner)
	}
	if err := js.Release(ctx, id, "worker-a"); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := js.Retry(ctx, id); err != nil {
		t.Fatalf("Retry after release: %v", err)
	}
}

// A claim whose readback no longer shows the claimant's lease is no claim: a
// transition that committed between the lease write and the read cleared it.
func TestClaimedRowRefusesALeaseThatMovedOn(t *testing.T) {
	js := testStore(t)
	ctx := context.Background()
	id, err := js.CreateRequest(ctx, "wr_claim_readback_01", testWork(), "", "", testPolicy(), nil, PrincipalUnknown)
	if err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}
	if n, err := js.leaseRunnable(ctx, id, "worker-a", time.Minute); err != nil || n != 1 {
		t.Fatalf("leaseRunnable = %d, %v", n, err)
	}
	if _, err := js.S.DB().ExecContext(ctx,
		`UPDATE jobs SET state = 'resolving', lease_owner = NULL, lease_expires_at = NULL WHERE id = ?`, id); err != nil {
		t.Fatalf("concurrent lease-clearing transition: %v", err)
	}
	if row, err := js.claimedRow(ctx, id, "worker-a"); err != nil || row != nil {
		t.Fatalf("claimedRow = %#v, %v; want no claim", row, err)
	}
}
