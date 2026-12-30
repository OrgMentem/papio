// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"encoding/json"
	"slices"

	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/store"
)

// maxQueueHoldEvents bounds the reason changes recorded for one offer, so a
// paper that alternates between two waits cannot fill the event log.
const maxQueueHoldEvents = 32

// queueHold is the last notice recorded for one permissionOffer. seq orders
// notices inside the offer; recorded counts the events written for it.
type queueHold struct {
	seq      int64
	reason   string
	recorded int
}

// queueHoldNegotiated reports whether a session may send queue_hold_v1. The
// notice names an offer by the identity that handoff_permission_yield_v1
// tracks, so the peer and its native host need both features.
func (b *Bridge) queueHoldNegotiated(version string, peer, host []string) bool {
	if compareVersion(version, WideHelloAckMinExtensionVersion) < 0 {
		return false
	}
	for _, feature := range []string{protocol.HandoffPermissionYieldFeature, protocol.MsgQueueHoldV1} {
		if !slices.Contains(peer, feature) ||
			slices.Contains(b.hostRelayed, feature) && !slices.Contains(host, feature) {
			return false
		}
	}
	return true
}

// recordQueueHold records why the holder keeps an offer in its queue. It is a
// diagnostic only: it changes no offer, credit, schedule or job state, and it
// drops a notice that does not describe the current queued offer. The caller
// holds b.mu.
func (b *Bridge) recordQueueHold(ctx context.Context, sessionID string, msg *protocol.BrowserMessage) error {
	holder := b.arbitration.holderSession()
	if holder == nil || holder.ID != sessionID || holder.Outdated ||
		!b.queueHoldNegotiated(holder.ExtensionVersion, holder.Features, b.hostDeclared[sessionID].features) {
		return nil
	}
	id, p := msg.JobID, msg.Payload.(*protocol.QueueHoldV1Payload)
	offer, ok := b.permissionOffers[id]
	if !ok || offer.id != p.OfferID || msg.Seq <= offer.seq ||
		!b.offered[id] || !b.queuedOffers[id] && !offer.yielded ||
		b.rediscovering[id] || b.cancelSent[id] || hasSettledDownload(b.pendingDownloads, id) {
		return nil
	}
	hold := &offer.hold
	if hold.recorded > 0 && msg.Seq <= hold.seq {
		return nil
	}
	// A drive or a permission park after the last notice starts a new wait,
	// which is recorded even when its reason is the same.
	if hold.recorded == maxQueueHoldEvents || hold.reason == p.Reason && hold.seq > offer.seq {
		hold.seq = msg.Seq
		b.permissionOffers[id] = offer
		return nil
	}
	detail, err := json.Marshal(map[string]any{"reason": p.Reason})
	if err != nil {
		return err
	}
	// A retry can commit outside b.mu while the offer of the earlier attempt is
	// still marked. Check the attempt and append in one statement, reading only
	// this job's events after its latest offer.
	result, err := b.jobs.S.DB().ExecContext(ctx, `
		WITH offer AS (
			SELECT job_id, seq FROM events
			WHERE job_id = ? AND kind = 'browser.handoff_offered'
			ORDER BY seq DESC LIMIT 1
		)
		INSERT INTO events (job_id, at, kind, detail_json)
		SELECT o.job_id, ?, 'browser.queue_hold', ? FROM offer o JOIN jobs j ON j.id = o.job_id
		WHERE j.state = ?
		  AND NOT EXISTS (
			SELECT 1 FROM events e
			WHERE e.job_id = o.job_id AND e.seq > o.seq AND e.kind = 'job.retry_requested'
		  )`, id, store.Now(), string(detail), job.StateAwaitingHuman)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return err
	}
	hold.seq, hold.reason = msg.Seq, p.Reason
	hold.recorded++
	b.permissionOffers[id] = offer
	return nil
}
