// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"database/sql"
	"errors"

	"papio/internal/app"
	"papio/internal/config"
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

// A permission error has no attempt or host. Only a live LibKey link
// can spend it. A diagnosed OA page failure instead starts the library
// route, not another publisher URL on the same broken site.
func (b *Bridge) fallbackBlockedHandoff(ctx context.Context, id, failure string) (bool, error) {
	action, err := b.openHandoffForJob(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || action == nil || action.Kind != handoffActionKind || action.Quiesced(b.now()) || b.cancelSent[id] || b.queuedOffers[id] {
		return false, err
	}
	oaURL, oa := app.OABrowserHandoffURL(action.Detail)
	permission := failure == "provider_permission_missing" || failure == "provider_permission_lost"
	if permission && action.Detail != job.LibKeyHandoffDetail || !permission && !oa {
		return false, nil
	}
	row, err := b.jobs.Get(ctx, id)
	if err != nil || row.State != job.StateAwaitingHuman || !row.Work.HasInstitutionalIdentifier() ||
		b.cfg.EffectiveAccessMode(row.Policy.AccessMode) != config.ModeDelegated {
		return false, err
	}
	inst, ok := b.cfg.InstitutionFor(row.Policy.Resolver)
	if !ok || inst.OpenURLBase == "" {
		return false, nil
	}
	next := *action
	if permission {
		if inst.LibKeyMode != config.LibKeyModeLink || !row.Policy.SourceAllowed(config.SourceLibKey) {
			return false, nil
		}
		next.SelectLibraryRoute(job.OpenURLFallbackDetail)
	} else {
		next.SelectLibraryRoute(b.libraryDetail(*row))
	}
	target, ok := b.resolveHumanActionURL(next, *row)
	if !ok || target == oaURL || permission && target == app.LibKeyURL(inst, row.Work) {
		return false, nil
	}
	for key := range b.pendingDownloads {
		if key.JobID == id {
			return false, nil
		}
	}
	if quiet, _, err := b.handoffQuiescedByEvidence(ctx, id, *action); err != nil || quiet {
		return false, err
	}
	if latched, err := b.browserOfferLatched(ctx, *row, next); err != nil || latched {
		return false, err
	}
	if awaiting, err := b.jobs.RouteFallbackAwaitingBrowser(ctx, id); err != nil || awaiting {
		return false, err
	}
	attempt, err := b.jobs.MaterializationAttemptRevision(ctx, id)
	if err != nil {
		return false, err
	}
	claim, _, err := b.jobs.LiveMaterializationClaimForJob(ctx, id, attempt, b.arbitration.generation())
	if err != nil {
		return false, err
	}
	binding := ""
	if claim != nil {
		if claim.Phase != "route_issued" && claim.Phase != "navigated" {
			return false, nil
		}
		binding = claim.BindingID
	} else if permission && !b.offered[id] {
		return false, nil
	}
	changed, err := b.jobs.AdvanceBlockedHandoff(ctx, *action, next.Detail, failure, binding)
	if err != nil || !changed {
		return false, err
	}
	delete(b.offered, id)
	delete(b.queuedOffers, id)
	b.clearMaterializationTracking(id)
	return true, nil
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
