// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package app

import (
	"context"
	"strings"

	"papio/internal/work"
)

type resolverSnapshotKey struct{}

// WithResolverAvailability carries an immutable snapshot for browser submissions.
// Calling the bridge back during a synchronous submission would lock it twice.
func WithResolverAvailability(ctx context.Context, ranks map[string]int) context.Context {
	return context.WithValue(ctx, resolverSnapshotKey{}, ranks)
}

// PreferredResolver ranks configured profiles only. Neither connectivity nor a
// past acquisition authorizes a request or proves current entitlement.
func (s *Service) PreferredResolver(ctx context.Context, w work.Work, names []string) string {
	ranks, ok := ctx.Value(resolverSnapshotKey{}).(map[string]int)
	if !ok && s.ResolverAvailability != nil {
		ranks = s.ResolverAvailability(ctx, names)
	}
	var success map[string]int
	if len(names) > 1 {
		// History is advisory. An unreadable witness must not block submission.
		success, _ = s.Jobs.ResolverSuccesses(ctx, w)
	}
	preferred := strings.TrimSpace(s.Config.Browser.DefaultResolver)
	best := ""
	for _, name := range names {
		if base, ok := s.Config.OpenURLBaseFor(name); !ok || base == "" {
			continue
		}
		switch {
		case best == "":
		case ranks[name] != ranks[best]:
			if ranks[name] < ranks[best] {
				continue
			}
		case success[name] != success[best]:
			if success[name] < success[best] {
				continue
			}
		case best == preferred:
			continue
		case name == preferred:
		case best == "default" || name != "default" && name > best:
			continue
		}
		best = name
	}
	return best
}
