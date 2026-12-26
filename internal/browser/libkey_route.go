// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"

	"papio/internal/app"
	"papio/internal/job"
)

func (b *Bridge) resolveHumanActionURL(action job.HumanAction, row job.Row) (string, bool) {
	target, ok, _ := b.selectRoute(context.Background(), row, &action, app.RoutePreview)
	return target, ok
}

// offerRoute binds only a real offer. Host checks, previews and a later
// background lookup must never change the class of an outstanding attempt.
func (b *Bridge) offerRoute(ctx context.Context, row job.Row, action *job.HumanAction) (string, bool, error) {
	if action.Kind != handoffActionKind || action.ID == 0 {
		target, ok := b.resolveHumanActionURL(*action, row)
		return target, ok, nil
	}
	return b.selectRoute(ctx, row, action, app.RouteOffer)
}

func (b *Bridge) selectRoute(ctx context.Context, row job.Row, action *job.HumanAction, mode app.ActionRouteMode) (string, bool, error) {
	if b.svc != nil && b.svc.LibKey != nil {
		return b.svc.ResolveActionURL(ctx, action, row, mode)
	}
	svc := app.Service{Config: b.cfg, Jobs: b.jobs}
	return svc.ResolveActionURL(ctx, action, row, mode)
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
