// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"

	"papio/internal/app"
	"papio/internal/job"
)

func (b *Bridge) resolveHumanActionURL(action job.HumanAction, row job.Row) (string, bool) {
	if b.svc != nil && b.svc.LibKey != nil {
		return b.svc.ResolveActionURL(context.Background(), action, row, false)
	}
	return app.ResolveHumanActionURL(action, row, b.cfg.InstitutionFor)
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
