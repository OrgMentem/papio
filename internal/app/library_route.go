// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package app

import (
	"context"
	"strings"

	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/resolvers/libkey"
)

// LibraryRoute returns the first distinct remaining route. Never do network
// I/O here: the bridge also uses this inside its serialized offer path.
func (s *Service) LibraryRoute(row job.Row, after string) (detail, target string) {
	if s == nil || !row.Policy.SourceAllowed(config.SourceLibKey) || after == job.OpenURLFallbackDetail {
		return "", ""
	}
	inst, ok := s.Config.InstitutionFor(row.Policy.Resolver)
	if !ok {
		return "", ""
	}
	if inst.LibKeyMode == config.LibKeyModeLink && after == "" {
		if link := LibKeyURL(inst, row.Work); validActionURL(link) {
			return job.LibKeyHandoffDetail, link
		}
	}
	if inst.LibKeyMode != config.LibKeyModeAPI || s.LibKey == nil {
		return "", ""
	}
	lookup, ok := s.LibKey.Cached(row.Policy.Resolver, row.Work)
	if !ok || lookup.Outcome != libkey.OutcomeResolved {
		return "", ""
	}
	r := lookup.Resolution
	routes := [...]struct {
		detail string
		route  *libkey.BrowserRoute
	}{
		{job.LibKeyHandoffDetail, r.FullTextRoute},
		{job.LibKeyLandingDetail, r.LandingRoute},
		{job.LibKeyResolverDetail, r.ResolverRoute},
	}
	eligible := after == ""
	for i, entry := range routes {
		if !eligible {
			eligible = entry.detail == after
			continue
		}
		if entry.route == nil || !validActionURL(entry.route.URL) {
			continue
		}
		duplicate := false
		for _, prior := range routes[:i] {
			if prior.route != nil && prior.route.URL == entry.route.URL {
				duplicate = true
				break
			}
		}
		// A resolver sometimes returns the institution's own OpenURL.
		// Leave that URL for the final OpenURL attempt, not both attempts.
		if !duplicate && (entry.detail != job.LibKeyResolverDetail || entry.route.URL != OpenURL(inst.OpenURLBase, row.Work)) {
			return entry.detail, entry.route.URL
		}
	}
	return "", ""
}

func (s *Service) LibraryHandoffDetail(row job.Row) string {
	if detail, _ := s.LibraryRoute(row, ""); detail != "" {
		return detail
	}
	return InstitutionalOpenURLHandoffDetail
}

type ActionRouteMode int

const (
	RoutePreview ActionRouteMode = iota
	RouteOffer
	RouteRefresh
	RouteStage // Select on a local copy; the permit transaction binds the route.
)

// ResolveActionURL selects the target and its route class from one cache read.
// Only explicit opens may refresh. Previews (including reads inside a store
// transaction) never write, and a cache change alone cannot relabel a live tab.
func (s *Service) ResolveActionURL(ctx context.Context, action *job.HumanAction, row job.Row, mode ActionRouteMode) (string, bool, error) {
	if action.Kind == "manual_download" {
		if route, _, found := strings.Cut(action.Detail, "\n"); found && (job.IsLibKeyHandoff(route) || route == job.OpenURLFallbackDetail) {
			manual := *action
			manual.Detail = route
			action = &manual
		}
	}
	target, ok := ResolveHumanActionURL(*action, row, s.Config.InstitutionFor)
	if !ok || action.Detail == job.OpenURLFallbackDetail || action.Detail == InstitutionalBookOpenURLHandoffDetail || job.IsPublisherHandoff(*action) {
		return target, ok, nil
	}
	inst, found := s.Config.InstitutionFor(row.Policy.Resolver)
	if !found {
		return target, ok, nil
	}
	allowed := row.Policy.SourceAllowed(config.SourceLibKey)
	detail := action.Detail
	switch {
	case allowed && inst.LibKeyMode == config.LibKeyModeLink && target == LibKeyURL(inst, row.Work):
		detail = job.LibKeyHandoffDetail
	case allowed && inst.LibKeyMode == config.LibKeyModeAPI && target == OpenURL(inst.OpenURLBase, row.Work):
		if mode == RouteRefresh {
			s.refreshLibKeyRoute(ctx, &row)
		}
		after := ""
		switch action.Detail {
		case job.LibKeyLandingDetail:
			after = job.LibKeyHandoffDetail
		case job.LibKeyResolverDetail:
			after = job.LibKeyLandingDetail
		}
		if next, route := s.LibraryRoute(row, after); route != "" {
			detail, target = next, route
		} else if job.IsLibKeyHandoff(detail) {
			detail = InstitutionalOpenURLHandoffDetail
		}
	case job.IsLibKeyHandoff(detail):
		detail = InstitutionalOpenURLHandoffDetail
	default:
		return target, ok, nil
	}
	if mode == RouteStage && detail != action.Detail {
		action.SelectLibraryRoute(detail)
	}
	if action.Kind == "openurl_handoff" && (mode == RouteRefresh || mode == RouteOffer && detail != action.Detail) {
		if err := s.Jobs.BindLibraryRoute(ctx, action, detail); err != nil {
			return "", false, err
		}
	}
	return target, true, nil
}
