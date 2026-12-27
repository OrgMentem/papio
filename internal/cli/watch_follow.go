// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"papio/internal/watch"
)

// callOrOlder calls method and, when the daemon predates it, older. The newer
// methods return author, venue and collection targets that the frozen results
// of the older ones cannot carry.
func (o *options) callOrOlder(ctx context.Context, method, older string, params, result any) error {
	err := o.call(ctx, method, params, result)
	if err != nil && isUnknownMethod(err) {
		return o.call(ctx, older, params, result)
	}
	return err
}

// watchFollowFlags are the `watch add` flags that only watch.add_v2 accepts.
type watchFollowFlags struct {
	author, venue, citesLibrary, citesCollection string
}

func (f *watchFollowFlags) register(command *cobra.Command) {
	flags := command.Flags()
	flags.StringVar(&f.author, "author", "", "follow an author: ORCID iD or OpenAlex author ID (A…)")
	flags.StringVar(&f.venue, "venue", "", "follow a journal or other venue: ISSN or OpenAlex source ID (S…)")
	flags.StringVar(&f.citesLibrary, "cites-library", "", "follow new citations of every paper in this configured library source")
	flags.StringVar(&f.citesCollection, "cites-collection", "", "follow new citations of every paper in this Zotero collection (8-character key; needs zotio)")
	command.MarkFlagsMutuallyExclusive("cites", "cited-by", "related-to", "cites-library", "cites-collection")
}

// hasTarget reports whether a flag replaces the query.
func (f *watchFollowFlags) hasTarget() bool {
	for _, value := range []string{f.author, f.venue, f.citesLibrary, f.citesCollection} {
		if strings.TrimSpace(value) != "" {
			return true
		}
	}
	return false
}

func (f *watchFollowFlags) apply(filters *watch.Filters) {
	filters.AuthorID, filters.SourceISSN = f.author, f.venue
	filters.CitesLibrary, filters.CitesCollection = f.citesLibrary, f.citesCollection
}

func addWatchCall(ctx context.Context, opt *options, input watch.CreateInput, created *watch.Watch) error {
	if !input.Filters.UsesV2Fields() {
		return opt.call(ctx, "watch.add", input, created)
	}
	err := opt.call(ctx, "watch.add_v2", input, created)
	if err != nil && isUnknownMethod(err) {
		return fmt.Errorf("%w: following an author, a venue or a collection requires a daemon running this papio version; run 'papio daemon stop' and retry", err)
	}
	return err
}

func watchFollowSummary(filters watch.Filters) []string {
	var parts []string
	for _, field := range []struct{ name, value string }{
		{"author", filters.AuthorID},
		{"venue", filters.SourceISSN},
		{"cites library", filters.CitesLibrary},
		{"cites collection", filters.CitesCollection},
		{"source", filters.Source},
	} {
		if field.value != "" {
			parts = append(parts, field.name+" "+field.value)
		}
	}
	return parts
}
