// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package watch

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"papio/internal/config"
	"papio/internal/discovery"
	"papio/internal/ownershipsnapshot"
	"papio/internal/work"
	"papio/internal/zotio"
)

// CollectionLister reads the DOIs of one Zotero collection, with or without
// PDFs. *zotio.Service implements it.
type CollectionLister interface {
	CollectionDOIs(context.Context, string) ([]string, error)
}

// seedResolver maps DOIs to the work IDs OpenAlex cites filters need.
type seedResolver interface {
	ResolveWorkIDs(context.Context, []string) (map[string]string, error)
}

// sourceLister reports which discovery backends are configured.
type sourceLister interface{ HasSource(string) bool }

// The daemon reaches both only by type-assertion.
var (
	_ seedResolver     = (*discovery.Multi)(nil)
	_ sourceLister     = (*discovery.Multi)(nil)
	_ CollectionLister = (*zotio.Service)(nil)
)

// hasFollowTarget reports a filter that only OpenAlex can answer.
func (filters Filters) hasFollowTarget() bool {
	return filters.AuthorID != "" || filters.SourceISSN != "" || filters.citesSet()
}

// citesSet reports a citation watch over a whole collection.
func (filters Filters) citesSet() bool {
	return filters.CitesLibrary != "" || filters.CitesCollection != ""
}

// UsesV2Fields reports whether the filters need the _v2 watch methods.
func (filters Filters) UsesV2Fields() bool { return filters != filters.v1() }

// v1 keeps only the filters that the original watch methods carry.
func (filters Filters) v1() Filters {
	filters.AuthorID, filters.SourceISSN, filters.CitesLibrary, filters.CitesCollection = "", "", "", ""
	return filters
}

// V1 is the watch as the original IPC methods return it. Their results are
// frozen: an older CLI rejects a response with a field it does not know, so
// one follow watch would break its whole `watch list`. The label still names
// the target.
func (w Watch) V1() Watch {
	w.Filters = w.Filters.v1()
	w.Tags = nil
	return w
}

// normalizeFollowFilters canonicalizes the follow targets and the pinned
// source. A follow target pins OpenAlex, because no other backend answers it.
func normalizeFollowFilters(filters *Filters) error {
	for _, field := range []*string{&filters.AuthorID, &filters.SourceISSN, &filters.CitesLibrary, &filters.CitesCollection, &filters.Source} {
		*field = strings.TrimSpace(*field)
	}
	var err error
	if filters.AuthorID != "" {
		if filters.AuthorID, err = discovery.NormalizeAuthorID(filters.AuthorID); err != nil {
			return invalidInput("%v", err)
		}
	}
	if filters.SourceISSN != "" {
		if filters.SourceISSN, err = discovery.NormalizeVenueID(filters.SourceISSN); err != nil {
			return invalidInput("%v", err)
		}
	}
	if filters.CitesCollection != "" && !zotio.ValidCollectionKey(filters.CitesCollection) {
		return invalidInput("%q is not a Zotero collection key (8 capital letters or digits, such as ABCD2345)", filters.CitesCollection)
	}
	if filters.hasFollowTarget() && filters.Source == "" {
		filters.Source = discovery.SourceOpenAlex
	}
	if filters.hasFollowTarget() && filters.Source != discovery.SourceOpenAlex {
		return invalidInput("only the openalex source can follow an author, a venue or a collection, not %s", filters.Source)
	}
	return nil
}

// watchTargetLabel names what a watch without a query follows.
func watchTargetLabel(filters Filters) string {
	var parts []string
	if filters.AuthorID != "" {
		parts = append(parts, "author: "+filters.AuthorID)
	}
	if filters.SourceISSN != "" {
		parts = append(parts, "venue: "+filters.SourceISSN)
	}
	switch {
	case filters.CitesLibrary != "":
		parts = append(parts, "cites library: "+filters.CitesLibrary)
	case filters.CitesCollection != "":
		parts = append(parts, "cites collection: "+filters.CitesCollection)
	case filters.citationSnowballCount() > 0:
		parts = append(parts, watchSnowballLabel(filters))
	}
	return strings.Join(parts, ", ")
}

// Add creates a watch after checking that this daemon can run it: the pinned
// discovery source, the library source and Zotio must be configured. Without
// the check a wrong name would only show as failed scheduled runs.
func (r *Runner) Add(ctx context.Context, input CreateInput) (*Watch, error) {
	if r == nil || r.Store == nil {
		return nil, errors.New("watch runner is not configured")
	}
	input, err := normalizeCreateInput(input)
	if err != nil {
		return nil, err
	}
	filters := input.Filters
	if sources, ok := r.Discovery.(sourceLister); ok && filters.Source != "" && !sources.HasSource(filters.Source) {
		return nil, fmt.Errorf("%w: this watch needs the %s discovery source; add it to discovery.sources", ErrNotConfigured, filters.Source)
	}
	if filters.CitesLibrary != "" {
		if _, err := r.librarySource(filters.CitesLibrary); err != nil {
			return nil, err
		}
	}
	if filters.CitesCollection != "" && r.Collections == nil {
		return nil, fmt.Errorf("%w: following a Zotero collection needs zotio; use a library source instead", ErrNotConfigured)
	}
	return r.Store.Create(ctx, input)
}

func (r *Runner) librarySource(name string) (config.LibrarySource, error) {
	for _, source := range r.LibrarySources {
		if source.Name == name {
			return source, nil
		}
	}
	return config.LibrarySource{}, invalidInput("library source %q is not configured", name)
}

// collectionDOIs takes a fresh, stable snapshot of the seed identities.
func (r *Runner) collectionDOIs(ctx context.Context, watch Watch) ([]string, string, error) {
	var dois []string
	name := ""
	if watch.Filters.CitesLibrary != "" {
		name = fmt.Sprintf("library source %q", watch.Filters.CitesLibrary)
		source, err := r.librarySource(watch.Filters.CitesLibrary)
		if err != nil {
			return nil, "", err
		}
		records, err := ownershipsnapshot.EnumerateLibraryRecords(ctx, source)
		if err != nil {
			return nil, "", err
		}
		for _, record := range records {
			dois = append(dois, record.DOI)
		}
	} else {
		name = "Zotero collection " + watch.Filters.CitesCollection
		if r.Collections == nil {
			return nil, "", errors.New("following a Zotero collection needs zotio, which is not configured")
		}
		var err error
		if dois, err = r.Collections.CollectionDOIs(ctx, watch.Filters.CitesCollection); err != nil {
			return nil, "", err
		}
	}
	normalized := dois[:0]
	for _, raw := range dois {
		if doi, err := work.NormalizeDOI(raw); err == nil {
			normalized = append(normalized, doi)
		}
	}
	// A stable order keeps the seed set, and so the stored scan position, the
	// same while the collection does not change.
	slices.Sort(normalized)
	return slices.Compact(normalized), name, nil
}

// collectionIDs caches only positive mappings. A missing DOI can appear
// later, and a failed lookup must never turn into a cached negative.
func (r *Runner) collectionIDs(ctx context.Context, resolver seedResolver, dois []string) ([]string, int, error) {
	var ids, missingDOIs []string
	for _, doi := range dois {
		if id := r.seedIDs[doi]; id != "" {
			ids = append(ids, id)
		} else {
			missingDOIs = append(missingDOIs, doi)
		}
	}
	var lookupErr error
	if len(missingDOIs) > 0 {
		var resolved map[string]string
		resolved, lookupErr = resolver.ResolveWorkIDs(ctx, missingDOIs)
		if r.seedIDs == nil {
			r.seedIDs = make(map[string]string)
		}
		for doi, id := range resolved {
			// Bound daemon memory even when the watched libraries change.
			if len(r.seedIDs) >= 10000 {
				clear(r.seedIDs)
			}
			r.seedIDs[doi] = id
			ids = append(ids, id)
		}
	}
	var missing int
	if lookupErr == nil {
		missing = len(dois) - len(ids)
	}
	slices.Sort(ids)
	return slices.Compact(ids), missing, lookupErr
}
