// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"time"

	"papio/internal/app"
	"papio/internal/config"
	"papio/internal/job"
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
		if rank == 3 {
			ranks[name] = 4
			continue
		}
		if b.resolverSession(name, false, now) != b.arbitration.holderSession() {
			continue
		}
		profile, err := b.jobs.InstitutionProfileByConfiguredName(ctx, name)
		if err != nil || profile == nil {
			continue
		}
		evidence, ok, err := b.jobs.CurrentProfileEvidence(ctx, profile.ID, profile.Revision, int64(b.arbitration.generation()))
		if err != nil || !ok {
			continue
		}
		expiry, err := time.Parse(time.RFC3339Nano, evidence.ExpiresAt)
		if err != nil || !expiry.After(now) {
			continue
		}
		switch evidence.Verdict {
		case job.ProfileEvidenceWarmVerified, job.ProfileEvidenceAuthReturned:
			ranks[name] = 3
		case job.ProfileEvidenceSignedOut:
			ranks[name] = 1
		}
	}
	return ranks
}

// The local publisher and library routes have already had their turn. Only
// a definitive refusal earns another profile, never a challenge or a timeout.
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
