// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"time"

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
	evidence, shared, err := b.resolverEvidence(ctx, name, generation, b.now())
	if err != nil {
		return r, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.arbitration.generation() == generation && b.resolverSession(name, false, b.now()) == s && !b.materializationGenerationUnavailable.Load() {
		r.Evidence = evidence
		r.Shared = shared
	}
	return r, nil
}

func (b *Bridge) resolverEvidence(ctx context.Context, name string, generation int64, now time.Time) (job.ProfileEvidenceVerdict, string, error) {
	profile, err := b.jobs.InstitutionProfileByConfiguredName(ctx, resolverProfileKey(name))
	if err != nil || profile == nil || profile.TombstonedAt != "" {
		return "", "", err
	}
	o, found, err := b.jobs.CurrentProfileEvidence(ctx, profile.ID, profile.Revision, generation)
	if err != nil || !found {
		return "", "", err
	}
	expiry, err := time.Parse(time.RFC3339Nano, o.ExpiresAt)
	if err != nil || !expiry.After(now) {
		return "", "", err
	}
	if o.Verdict == job.ProfileEvidenceSignedOut && o.Source == job.ProfileEvidenceProbe {
		warm, err := b.jobs.WarmProbeAfterSignOut(ctx, o)
		if warm {
			return job.ProfileEvidenceWarmVerified, "", nil
		}
		return o.Verdict, "", err
	}
	if o.Verdict != job.ProfileEvidenceAuthReturned {
		return o.Verdict, "", nil
	}
	// The lease projection keeps the return above all probes. A later
	// signed-in page still counts for readiness, even without a shared lease.
	shared, err := b.jobs.SharedSignIn(ctx, profile.ID, profile.Revision)
	if err != nil || shared != "" {
		return o.Verdict, shared, err
	}
	warm, err := b.jobs.WarmProbeAfterReturn(ctx, o)
	if warm {
		return job.ProfileEvidenceWarmVerified, "", nil
	}
	return o.Verdict, "", err
}
