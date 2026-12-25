// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"papio/internal/app"
	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/resolvers/libkey"
	"papio/internal/work"
)

// libKeyRoutes is the read-only view of LibKey answers already in memory. The
// bridge never causes a lookup: it runs under its own lock, and a missing
// answer simply leaves the job on its OpenURL.
type libKeyRoutes interface {
	Cached(profile string, w work.Work) (libkey.Lookup, bool)
}

// SetLibKeyRoutes wires the daemon's LibKey answers (ADR-0016 api mode) after
// construction, preserving the existing NewBridge call signature.
func (b *Bridge) SetLibKeyRoutes(routes libKeyRoutes) { b.libKey = routes }

// institutionRouteURL is the address an institutional handoff opens: the route
// LibKey reported for this work, else the configured route. The address may
// carry a Third Iron article id, so callers must not store it.
//
// The job's safety domain stays the configured route's (actionSafetyDomain),
// because this one comes and goes with the daemon's memory.
func (b *Bridge) institutionRouteURL(inst config.Institution, row job.Row) string {
	if b.libKey != nil && inst.LibKeyMode == config.LibKeyModeAPI && row.Policy.SourceAllowed(config.SourceLibKey) {
		if lookup, ok := b.libKey.Cached(row.Policy.Resolver, row.Work); ok {
			if target := lookup.Resolution.BrowserURL(); target != "" {
				return target
			}
		}
	}
	return RouteURL(inst, row.Work)
}

// resolveHumanActionURL is app.ResolveHumanActionURL with the LibKey route in
// place of the institution's OpenURL, so a person's open and an automatic
// offer reach the same page.
func (b *Bridge) resolveHumanActionURL(action job.HumanAction, row job.Row) (string, bool) {
	target, ok := app.ResolveHumanActionURL(action, row, b.cfg.InstitutionFor)
	if !ok {
		return target, false
	}
	if inst, found := b.cfg.InstitutionFor(row.Policy.Resolver); found && target == RouteURL(inst, row.Work) {
		return b.institutionRouteURL(inst, row), true
	}
	return target, true
}
