// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"log"
	"time"

	"papio/internal/job"
)

// Only an absent profile is shared. A declared profile without a local
// resolver can serve a manual claim, but never an automatic offer.
type resolverAffinity struct {
	declared bool
	resolver string
}

func (b *Bridge) hasResolverAffinity() bool {
	if holder := b.arbitration.holderSession(); holder != nil && holder.affinity.declared {
		return true
	}
	for _, s := range b.arbitration.pending {
		if s.affinity.declared {
			return true
		}
	}
	return false
}

func (s *browserSession) routeKind() string {
	if s.manual {
		return "manual"
	}
	if !s.affinity.declared {
		return "shared"
	}
	if s.affinity.resolver == "" {
		return "unmapped"
	}
	return "resolver"
}

func focusCompatible(s *browserSession, now time.Time) bool {
	return s != nil && !s.Outdated && s.ID != legacySessionID && now.Sub(s.LastSyncAt) <= sessionStaleAfter &&
		compareVersion(s.ExtensionVersion, HandoffFocusMinExtensionVersion) >= 0
}

// Routing is local to the connected hosts. Nothing here asserts a sign-in,
// transfers a tab, or substitutes for the normal offer and claim gates.
// All callers hold b.mu.
func (b *Bridge) resolverSession(resolver string, focus bool, now time.Time) *browserSession {
	holder := b.arbitration.holderSession()
	usable := func(s *browserSession) bool {
		if focus {
			return focusCompatible(s, now)
		}
		return s != nil && !s.Outdated && now.Sub(s.LastSyncAt) <= sessionStaleAfter
	}
	target := resolverAffinity{declared: true, resolver: resolverProfileKey(resolver)}
	var shared, match *browserSession
	if holder != nil && now.Sub(holder.LastSyncAt) <= sessionStaleAfter && (holder.manual || holder.ID == legacySessionID && !holder.affinity.declared) {
		if !usable(holder) {
			return nil
		}
		return holder
	}
	if usable(holder) {
		if holder.affinity == target {
			return holder
		}
		if !holder.affinity.declared {
			shared = holder
		}
	}
	// Prefer the holder among equals, then the oldest connection. LastSyncAt
	// is a liveness check, not a score: it changes on every poll.
	older := func(s, prior *browserSession) bool {
		if prior == nil || prior == holder {
			return prior == nil
		}
		if s.HelloAt.Equal(prior.HelloAt) {
			return s.ID < prior.ID
		}
		return s.HelloAt.Before(prior.HelloAt)
	}
	for _, s := range b.arbitration.pending {
		if !usable(s) {
			continue
		}
		switch s.affinity {
		case target:
			if older(s, match) {
				match = s
			}
		case resolverAffinity{}:
			if older(s, shared) {
				shared = s
			}
		}
	}
	if match != nil {
		return match
	}
	return shared
}

// ResolverConnections ranks the browser routes available at submission.
// A connection says nothing about sign-in or entitlement.
func (b *Bridge) ResolverConnections(names []string) map[string]int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.resolverConnectionsLocked(names)
}

// Use the same selection as an offer, without claiming or promoting a session.
func (b *Bridge) resolverConnectionsLocked(names []string) map[string]int {
	now := b.now()
	var ranks map[string]int
	for _, name := range names {
		s := b.resolverSession(name, false, now)
		if s == nil {
			continue
		}
		if ranks == nil {
			ranks = make(map[string]int, len(names))
		}
		switch {
		case s.affinity.resolver != resolverProfileKey(name):
			ranks[name] = 1
		case s.manual:
			ranks[name] = 3
		default:
			ranks[name] = 2
		}
	}
	return ranks
}

func (b *Bridge) holderRoutes(row job.Row, focus bool) bool {
	if !b.hasResolverAffinity() {
		return true
	}
	// A late launcher must not take an existing surface from this browser.
	holder := b.arbitration.holderSession()
	if holder == nil {
		return false
	}
	return b.offered[row.ID] && !b.queuedOffers[row.ID] || !b.materializationOffered[row.ID].ExpiresAt.IsZero() ||
		b.resolverSession(row.Policy.Resolver, focus, b.now()) == holder
}

// Unlike a manual claim, an automatic switch must drain the old holder.
// Legacy queued accepts are explicitly tabless. A zero-expiry candidate is
// only a recovery marker; no browser received it yet.
func (b *Bridge) holderCanYield(ctx context.Context, now time.Time) bool {
	holder := b.arbitration.holderSession()
	if b.arbitration.reloadReserved(now) {
		return false
	}
	if holder == nil || now.Sub(holder.LastSyncAt) > sessionStaleAfter {
		return true
	}
	if holder.manual || holder.needsAck || holder.pendingDevReload != "" || b.pendingCaptures[holder.ID] != nil ||
		b.materializationScheduleInFlight || len(b.agentDecisions) != 0 {
		return false
	}
	for id := range b.offered {
		if !b.queuedOffers[id] && !b.cancelAnnounced[id] {
			return false
		}
	}
	for _, offer := range b.materializationOffered {
		if !offer.ExpiresAt.IsZero() {
			return false
		}
	}
	for id, tracked := range b.materializationTracked {
		if !tracked {
			continue
		}
		attempt, err := b.jobs.MaterializationAttemptRevision(ctx, id)
		if err != nil {
			return false
		}
		claim, _, err := b.jobs.LiveMaterializationClaimForJob(ctx, id, attempt, b.arbitration.generation())
		if err != nil || liveMaterializationClaim(claim, now) {
			return false
		}
	}
	for _, download := range b.pendingDownloads {
		if download.Adopting || now.Sub(download.ReceivedAt) <= deliveryContextTTL {
			return false
		}
	}
	permit, err := b.jobs.LiveEffectPermit(ctx)
	return err == nil && permit == nil
}

// A pending browser asks for the slot only on an empty poll. The holder
// filters its own offers using the same selection, including while draining.
// A pending extension cannot report authentication before its holder ack.
func (b *Bridge) routePendingBrowser(ctx context.Context, sessionID string, now time.Time) {
	s := b.arbitration.pending[sessionID]
	holder := b.arbitration.holderSession()
	if b.jobs == nil || holder == nil || holder.ID == legacySessionID || s.Outdated ||
		s.affinity.declared && s.affinity.resolver == "" {
		return
	}
	// Equal mappings are interchangeable only when the holder can serve
	// the request. Keep ordinary shared-browser arbitration unchanged.
	if s.affinity == holder.affinity && (!s.affinity.declared || !holder.Outdated && (len(b.focusPending) == 0 || focusCompatible(holder, now))) {
		return
	}
	if !b.holderCanYield(ctx, now) {
		return
	}
	// Focus can include a manual download or a paper outside the offer page.
	for id := range b.focusPending {
		row, err := b.jobs.Get(ctx, id)
		if err != nil || row.State != job.StateAwaitingHuman || b.resolverSession(row.Policy.Resolver, true, now) != s {
			continue
		}
		action, err := b.openHandoffForJob(ctx, id)
		if err == nil && action != nil && s.routedActions[id] != action.ID {
			b.routeBrowser(s, *action, now)
			return
		}
	}
	if b.pause.Paused(ctx) {
		return
	}
	page, _, err := b.jobs.ListOpenHandoffJobsPage(ctx, handoffPageLimit)
	if err != nil {
		log.Printf("papio: selecting a resolver browser: %v", err)
		return
	}
	for _, item := range page {
		row, action := item.Row, item.Action
		if s.routedActions[row.ID] == action.ID || b.focusPending[row.ID] || action.Quiesced(now) ||
			b.resolverSession(row.Policy.Resolver, false, now) != s || hasSettledDownload(b.pendingDownloads, row.ID) {
			continue
		}
		if _, ok := b.offerableAccessMode(row); !ok {
			continue
		}
		if quiet, _, err := b.handoffQuiescedByEvidence(ctx, row.ID, action); err != nil || quiet {
			continue
		}
		if terms, err := b.termsPendingJobs(ctx, []string{row.ID}); err != nil || terms[row.ID] {
			continue
		}
		if handoffNeedsSignIn(action) {
			if closed, err := b.jobs.OperatorClosedSurfaceJobs(ctx, []string{row.ID}); err != nil || closed[row.ID] {
				continue
			}
		}
		if latched, err := b.offerLatched(ctx, row, action, false); err != nil || latched {
			continue
		}
		b.routeBrowser(s, action, now)
		return
	}
}

// The caller has checked holderCanYield. Sync reconciles this transition
// before scheduling; out-of-band focus must reconcile it immediately.
func (b *Bridge) routeBrowser(s *browserSession, action job.HumanAction, now time.Time) {
	previous := b.arbitration.holderSession()
	transition := b.arbitration.promote(s, previous != nil && now.Sub(previous.LastSyncAt) > sessionStaleAfter)
	b.applyPromotion(transition, "resolver route for "+action.JobID)
	// A blocked or queued action must not make two idle browsers claim
	// the bridge back and forth. A new action or explicit open gets a turn.
	s.rememberRoute(action)
}

func (s *browserSession) rememberRoute(action job.HumanAction) {
	if s.routedActions == nil {
		s.routedActions = make(map[string]int64)
	}
	s.routedActions[action.JobID] = action.ID
}

// Record the first dispatch, not every refresh of an unclaimed candidate.
// The session prefix matches `browser sessions`; no profile or path is logged.
func (b *Bridge) noteBrowserOffer(action job.HumanAction, kind string) {
	if !b.hasResolverAffinity() {
		return
	}
	holder := b.arbitration.holderSession()
	holder.rememberRoute(action)
	log.Printf("papio: %s for %s via browser session %s (%s)", kind, action.JobID, shortSession(holder.ID), holder.routeKind())
}

// A return can release a legacy offer before the browser has usable evidence.
// If the browser queues it again, its once-only release marker must not swallow
// the subsequent confirmation. Reuse the existing paced sweep and every one of
// its eligibility gates. In particular, never redrive a working tab.
func (b *Bridge) resumeConfirmedQueue(ctx context.Context, profile string) error {
	if len(b.offered) == 0 || b.reofferSourceJobID[profile] == "" {
		return nil
	}
	inst, err := b.jobs.InstitutionProfileByConfiguredName(ctx, profile)
	if err != nil || inst == nil {
		return err
	}
	shared, err := b.jobs.SharedSignIn(ctx, inst.ID, inst.Revision)
	if err != nil || shared == "" {
		return err
	}
	page, _, err := b.jobs.ListOpenHandoffJobsPage(ctx, handoffPageLimit)
	if err != nil {
		return err
	}
	confirmed := b.confirmedQueue[profile]
	for _, item := range page {
		id := item.Action.ID
		if !b.authReleased[id] || confirmed[id] || !b.offered[item.Row.ID] || resolverProfileKey(item.Row.Policy.Resolver) != profile {
			continue
		}
		if confirmed == nil {
			if b.confirmedQueue == nil {
				b.confirmedQueue = make(map[string]map[int64]bool)
			}
			confirmed = make(map[int64]bool)
			b.confirmedQueue[profile] = confirmed
		}
		// The probe can beat the acknowledgement. Remember which offers
		// predate it; only a queued reply can spend this confirmation.
		confirmed[id] = false
	}
	// poll drains the existing profile pin, also when the confirmation
	// arrives inside the evidence throttle window.
	return nil
}

func (b *Bridge) resetSessionEvidence() {
	b.lastSessionEvidenceAt = map[string]time.Time{}
	b.lastSignInReturnAt = time.Time{}
	b.reofferSourceJobID = map[string]string{}
}
