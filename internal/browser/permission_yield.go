// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"log"
	"maps"

	"papio/internal/job"
	"papio/internal/protocol"
)

// The offer ID fences route changes and reconnects. The worker's sequence
// fences permission changes during a single offer (park, resume, park again).
type permissionOffer struct {
	id      string
	seq     int64
	yielded bool
	// hold is diagnostic only. It lives here so it ends with the offer.
	hold queueHold
}

// PacingHeld excludes work the holder already owns from unattended focus.
// A tabless queue entry can still benefit from a focus. A permission park
// needs a grant, not another focus request. Explicit opens are unaffected.
//
// An offer stays in offered after its sign-in route ended on an error page, so
// that a later cancel still reaches the browser, but the browser runs nothing
// for it. Such a paper is held only for its hold: an open then would just raise
// the dead tab. The stored report decides, and it is read only for a paper that
// memory says is held.
func (b *Bridge) PacingHeld(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.focusPending[id] || b.materializationOffered[id].CandidateID != "" ||
		hasSettledDownload(b.pendingDownloads, id) {
		return true
	}
	driving := b.offered[id] && !b.queuedOffers[id]
	if !driving && !b.routeEnded[id] {
		return false
	}
	ended, lapsed, err := b.jobs.SignInRouteEndedReport(context.Background(), id, b.now())
	if err != nil {
		log.Printf("papio: reading the ended sign-in route of %s: %v", id, err)
		return true
	}
	if ended {
		return !lapsed
	}
	delete(b.routeEnded, id)
	return driving
}

// noteRouteEnded marks papers whose sign-in route ended for PacingHeld. The
// caller holds b.mu.
func (b *Bridge) noteRouteEnded(ids map[string]bool) {
	if len(ids) == 0 {
		return
	}
	if b.routeEnded == nil {
		b.routeEnded = map[string]bool{}
	}
	maps.Copy(b.routeEnded, ids)
}

func (b *Bridge) resumePermissionOffer(msg *protocol.BrowserMessage) {
	offer, ok := b.permissionOffers[msg.JobID]
	if ok && msg.Seq > offer.seq {
		offer.seq, offer.yielded = msg.Seq, false
		b.permissionOffers[msg.JobID] = offer
	}
}

// A permission park releases only a legacy scheduling slot. It does not
// settle work or authorize a new route. Reject stale replies before recording
// job_accept: the durable handoff projection also interprets queued accepts.
func (b *Bridge) yieldPermissionOffer(ctx context.Context, msg *protocol.BrowserMessage, offerID string) bool {
	id := msg.JobID
	offer := b.permissionOffers[id]
	if !b.offered[id] || offer.id != offerID || offer.yielded || msg.Seq <= offer.seq ||
		b.cancelSent[id] || hasSettledDownload(b.pendingDownloads, id) ||
		b.materializationGenerationUnavailable.Load() {
		return false
	}
	if r := b.nativeDownloads[id]; r != nil && !r.receiptOnly() &&
		(r.busy || r.observation != "" || r.record.ExpiresAtMS > b.now().UnixMilli()) {
		return false
	}
	if _, reserved := b.materializationOffered[id]; reserved {
		return false
	}
	busy, err := b.permissionOfferBusy(ctx, id)
	if err != nil {
		log.Printf("papio: checking permission yield for %s: %v", id, err)
		return false
	}
	if busy {
		return false
	}
	offer.seq, offer.yielded = msg.Seq, true
	b.permissionOffers[id] = offer
	return true
}

func (b *Bridge) permissionOfferBusy(ctx context.Context, id string) (bool, error) {
	row, err := b.jobs.Get(ctx, id)
	if err != nil || row.State != job.StateAwaitingHuman {
		return true, err
	}
	permit, err := b.jobs.LiveEffectPermit(ctx)
	if err != nil || permit != nil && permit.JobID == id {
		return true, err
	}
	attempt, err := b.jobs.MaterializationAttemptRevision(ctx, id)
	if err != nil {
		return true, err
	}
	claim, _, err := b.jobs.LiveMaterializationClaimForJob(ctx, id, attempt, b.arbitration.generation())
	return claim != nil, err
}
