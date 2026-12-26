// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package app

import (
	"context"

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
		if !duplicate {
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

// ResolveActionURL serves the bridge and explicit opens. Only an explicit
// non-preview request can warm an expired lookup outside the bridge lock.
func (s *Service) ResolveActionURL(ctx context.Context, action job.HumanAction, row job.Row, refresh bool) (string, bool) {
	target, ok := ResolveHumanActionURL(action, row, s.Config.InstitutionFor)
	if !ok || action.Detail == job.OpenURLFallbackDetail || job.IsPublisherHandoff(action) {
		return target, ok
	}
	inst, found := s.Config.InstitutionFor(row.Policy.Resolver)
	if !found || inst.LibKeyMode != config.LibKeyModeAPI || !row.Policy.SourceAllowed(config.SourceLibKey) || target != OpenURL(inst.OpenURLBase, row.Work) {
		return target, ok
	}
	if refresh {
		s.refreshLibKeyRoute(ctx, &row)
	}
	after := ""
	switch action.Detail {
	case job.LibKeyLandingDetail:
		after = job.LibKeyHandoffDetail
	case job.LibKeyResolverDetail:
		after = job.LibKeyLandingDetail
	}
	if _, route := s.LibraryRoute(row, after); route != "" {
		return route, true
	}
	return target, true
}
