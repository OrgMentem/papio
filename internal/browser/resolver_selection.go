// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"strings"

	"papio/internal/app"
	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/protocol"
)

func (b *Bridge) ResolverAvailability(ctx context.Context, names []string) map[string]int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.resolverAvailabilityLocked(ctx, names)
}

func (b *Bridge) routingContext(ctx context.Context) context.Context {
	names := b.cfg.ResolverNames()
	return app.WithResolverAvailability(ctx, b.resolverAvailabilityLocked(ctx, names))
}

// A warm observation belongs only to the holder and the exact profile revision.
// A pending session cannot borrow it, even if it serves the same resolver.
func (b *Bridge) resolverAvailabilityLocked(ctx context.Context, names []string) map[string]int {
	ranks := b.resolverConnectionsLocked(names)
	if len(names) < 2 || b.jobs == nil || b.materializationGenerationUnavailable.Load() {
		return ranks
	}
	now := b.now()
	for name, rank := range ranks {
		// Keep a connected, signed-out route above a disconnected one,
		// but below an untested shared browser.
		if rank == 3 {
			ranks[name] = 5
			continue
		}
		ranks[name] = rank + 1
		s := b.resolverSession(name, false, now)
		if s == nil || s != b.arbitration.holderSession() || s.affinity.declared && s.affinity.resolver != resolverProfileKey(name) {
			continue
		}
		evidence, shared, err := b.resolverEvidence(ctx, name, b.arbitration.generation(), now)
		if err != nil {
			continue
		}
		switch {
		case evidence == job.ProfileEvidenceWarmVerified || shared != "":
			ranks[name] = 4
		case evidence == job.ProfileEvidenceSignedOut:
			ranks[name] = 1
		}
	}
	return ranks
}

// The local publisher and library routes have already had their turn. A
// definitive refusal earns another profile, never a challenge or a timeout.
// fallbackResolverAfterPageFailure owns the diagnosed page failures.
func (b *Bridge) fallbackResolver(ctx context.Context, row job.Row, outcome string) (bool, error) {
	choices := row.Policy.ResolverChoices
	if len(choices) < 2 || b.cfg.EffectiveAccessMode(row.Policy.AccessMode) != config.ModeDelegated || !row.Work.HasInstitutionalIdentifier() {
		return false, nil
	}
	action, err := b.openHandoffForJob(ctx, row.ID)
	if err != nil || action == nil || action.Kind != handoffActionKind {
		return false, err
	}
	return b.advanceResolver(ctx, row, *action, outcome)
}

// fallbackResolverAfterPageFailure gives an unused institution its turn when
// the last library or publisher route of the current one reached a wrong work
// or a page papio could not drive. The caller has already tried the other
// routes of this institution and retired the finished binding, and passes the
// job's open actions. An explicit retry, an open-access route and any page
// that waits for the user stay put.
func (b *Bridge) fallbackResolverAfterPageFailure(ctx context.Context, row job.Row, actions []job.HumanAction, p *protocol.ProviderOutcomePayload) (bool, error) {
	if len(row.Policy.ResolverChoices) < 2 || b.cfg.EffectiveAccessMode(row.Policy.AccessMode) != config.ModeDelegated ||
		!row.Work.HasInstitutionalIdentifier() || pageFailureNeedsUser(p.Detail) ||
		b.cancelSent[row.ID] || b.queuedOffers[row.ID] || hasSettledDownload(b.pendingDownloads, row.ID) {
		return false, nil
	}
	var action *job.HumanAction
	signIn := false
	for i := range actions {
		switch actions[i].Kind {
		case handoffActionKind:
			action = &actions[i]
		case "human_auth_required":
			signIn = true
		default:
			return false, nil // terms or another step that belongs to the user
		}
	}
	if action == nil || action.Quiesced(b.now()) {
		return false, nil
	}
	if signIn {
		if done, err := b.signInCompleted(ctx, row.ID); err != nil || !done {
			return false, err
		}
	}
	switch action.Detail {
	case app.InstitutionalOpenURLHandoffDetail, job.OpenURLFallbackDetail, job.PublisherFirstHandoffDetail:
	default:
		return false, nil
	}
	if requeued, err := b.institutionalRouteRequeued(ctx, row.ID); err != nil || requeued {
		return false, err
	}
	if quiet, _, err := b.handoffQuiescedByEvidence(ctx, row.ID, *action); err != nil || quiet {
		return false, err
	}
	return b.advanceResolver(ctx, row, *action, p.Outcome)
}

// signInCompleted reports whether the job's last sign-in returned. The
// sign-in action itself stays open after the return, so its status cannot
// tell a finished step from one the user still owes.
func (b *Bridge) signInCompleted(ctx context.Context, jobID string) (bool, error) {
	events, err := b.jobs.Events(ctx, jobID)
	if err != nil {
		return false, err
	}
	done := false
	for _, event := range events {
		switch event["kind"] {
		case "browser.auth_returned":
			done = true
		case "browser.auth_pending":
			done = false
		case "browser.provider_outcome":
			detail, _ := event["detail"].(map[string]any)
			if stringDetail(detail, "outcome") == "human_auth_required" {
				done = false
			}
		}
	}
	return done, nil
}

// pageFailureNeedsUser reports a page failure whose diagnosis names a
// credential or security step. Another institution must not route around it.
func pageFailureNeedsUser(detail string) bool {
	lower := strings.ToLower(detail)
	for _, step := range [...]string{"captcha", "security", "challenge", "sign-in", "sign in", "login", "log in", "credential", "password", "authentication", "mfa"} {
		if strings.Contains(lower, step) {
			return true
		}
	}
	return false
}

// A daemon can start before any browser connects. Reconsider the cold choice
// only if no browser serves it and no offer has left the bridge.
func (b *Bridge) routeDisconnectedResolver(ctx context.Context, row job.Row, action job.HumanAction) error {
	if len(row.Policy.ResolverChoices) < 2 || !b.hasResolverAffinity() || b.cfg.EffectiveAccessMode(row.Policy.AccessMode) != config.ModeDelegated ||
		b.offered[row.ID] || b.focusPending[row.ID] || b.materializationTracked[row.ID] || b.materializationOffered[row.ID].CandidateID != "" ||
		action.Kind != handoffActionKind || action.Quiesced(b.now()) || !row.Work.HasInstitutionalIdentifier() || hasSettledDownload(b.pendingDownloads, row.ID) ||
		b.resolverSession(row.Policy.Resolver, false, b.now()) != nil {
		return nil
	}
	if _, oa := app.OABrowserHandoffURL(action.Detail); oa {
		return nil
	}
	for _, name := range row.Policy.ResolverChoices {
		if b.resolverSession(name, false, b.now()) != nil {
			_, err := b.advanceResolver(ctx, row, action, job.ResolverDisconnected)
			return err
		}
	}
	return nil
}

func (b *Bridge) advanceResolver(ctx context.Context, row job.Row, action job.HumanAction, outcome string) (bool, error) {
	current := row.Policy.Resolver
	choices := row.Policy.ResolverChoices
	remaining := make([]string, 0, len(choices)-1)
	for _, name := range choices {
		if name != current {
			remaining = append(remaining, name)
		}
	}
	next := b.svc.PreferredResolver(b.routingContext(ctx), row.Work, remaining)
	if next == "" {
		return false, nil
	}
	row.Policy.Resolver = next
	changed, err := b.jobs.AdvanceResolver(ctx, action, current, next, b.libraryDetail(row), outcome)
	if err != nil || !changed {
		return false, err
	}
	delete(b.offered, row.ID)
	delete(b.queuedOffers, row.ID)
	b.clearMaterializationTracking(row.ID)
	return true, nil
}
