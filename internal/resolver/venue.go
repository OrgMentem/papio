// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package resolver

import (
	"context"

	"papio/internal/work"
)

type venueSinkKey struct{}

// WithVenueSink lets an adapter report the journal of the work it resolved
// into sink. A candidate cannot carry it: the works whose journal matters most
// (paywalled ones) yield no candidate at all. sink is written only during the
// Resolve call made with this context.
func WithVenueSink(ctx context.Context, sink *work.Venue) context.Context {
	return context.WithValue(ctx, venueSinkKey{}, sink)
}

// ReportVenue records a venue read from a record already verified to be about
// the requested work. Without a sink it does nothing.
func ReportVenue(ctx context.Context, venue work.Venue) {
	if sink, _ := ctx.Value(venueSinkKey{}).(*work.Venue); sink != nil {
		*sink = sink.Prefer(venue)
	}
}
