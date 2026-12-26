// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"

	"papio/internal/app"
	"papio/internal/config"
	"papio/internal/job"
)

func (b *Bridge) resolveHumanActionURL(action job.HumanAction, row job.Row) (string, bool) {
	if b.svc != nil && b.svc.LibKey != nil {
		target, ok, _ := b.svc.ResolveActionURL(context.Background(), &action, row, app.RoutePreview)
		return target, ok
	}
	return app.ResolveHumanActionURL(action, row, b.cfg.InstitutionFor)
}

// offerRoute binds only a real offer. Host checks, previews and a later
// background lookup must never change the class of an outstanding attempt.
func (b *Bridge) offerRoute(ctx context.Context, row job.Row, action *job.HumanAction) (string, bool, error) {
	if action.Kind != handoffActionKind || action.ID == 0 {
		target, ok := b.resolveHumanActionURL(*action, row)
		return target, ok, nil
	}
	if b.svc != nil && b.svc.LibKey != nil {
		return b.svc.ResolveActionURL(ctx, action, row, app.RouteOffer)
	}
	inst, _ := b.cfg.InstitutionFor(row.Policy.Resolver)
	if !job.IsLibKeyHandoff(action.Detail) && inst.LibKeyMode != config.LibKeyModeLink {
		target, ok := app.ResolveHumanActionURL(*action, row, b.cfg.InstitutionFor)
		return target, ok, nil
	}
	svc := app.Service{Config: b.cfg, Jobs: b.jobs}
	return svc.ResolveActionURL(ctx, action, row, app.RouteOffer)
}

func (b *Bridge) libraryDetail(row job.Row) string {
	if b.svc != nil {
		return b.svc.LibraryHandoffDetail(row)
	}
	return app.InstitutionalOpenURLHandoffDetail
}

func (b *Bridge) advanceLibKey(ctx context.Context, row job.Row, action job.HumanAction, failure string) (bool, error) {
	next, _ := b.svc.LibraryRoute(row, action.Detail)
	if next == "" {
		next = job.OpenURLFallbackDetail
	}
	changed, err := b.jobs.AdvanceLibKey(ctx, action, next, failure)
	if err != nil || !changed {
		return false, err
	}
	delete(b.offered, row.ID)
	delete(b.queuedOffers, row.ID)
	delete(b.materializationTracked, row.ID)
	return true, nil
}
