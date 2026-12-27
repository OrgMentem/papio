// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"

	"papio/internal/job"
)

// ResolverReadiness describes a route without claiming a browser or opening a tab.
// Only the current holder can have sign-in evidence for its generation.
type ResolverReadiness struct {
	Route    string
	Holder   bool
	Mismatch bool
	Evidence job.ProfileEvidenceVerdict
	Shared   string
}

// ResolverReadiness reads evidence outside the session lock, then checks that
// the same browser would still receive the work.
func (b *Bridge) ResolverReadiness(ctx context.Context, name string) (ResolverReadiness, error) {
	b.mu.Lock()
	s := b.resolverSession(name, false, b.now())
	if s == nil {
		b.mu.Unlock()
		return ResolverReadiness{}, nil
	}
	r := ResolverReadiness{
		Route:    s.routeKind(),
		Holder:   s == b.arbitration.holderSession(),
		Mismatch: s.affinity.declared && s.affinity.resolver != resolverProfileKey(name),
	}
	generation := b.arbitration.generation()
	b.mu.Unlock()
	if !r.Holder || r.Mismatch || b.materializationGenerationUnavailable.Load() {
		return r, nil
	}
	profile, err := b.jobs.InstitutionProfileByConfiguredName(ctx, resolverProfileKey(name))
	if err != nil || profile == nil || profile.TombstonedAt != "" {
		return r, err
	}
	observation, found, err := b.jobs.CurrentProfileEvidence(ctx, profile.ID, profile.Revision, generation)
	if err != nil || !found {
		return r, err
	}
	// CurrentProfileEvidence deliberately ranks an auth return above a later
	// probe. A return alone is not a completed sign-in.
	var shared string
	if observation.Verdict == job.ProfileEvidenceAuthReturned {
		shared, err = b.jobs.SharedSignIn(ctx, profile.ID, profile.Revision)
		if err != nil {
			return r, err
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.arbitration.generation() == generation && b.resolverSession(name, false, b.now()) == s && !b.materializationGenerationUnavailable.Load() {
		r.Evidence = observation.Verdict
		r.Shared = shared
	}
	return r, nil
}
