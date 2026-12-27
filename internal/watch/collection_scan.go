// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package watch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"

	"papio/internal/discovery"
)

// One watch_scan_coverage row holds the turn and all unfinished pages. A DOI
// boundary survives deletions before it. Through fences the sweep so that a
// growing tail cannot prevent a return to the beginning.
type collectionPosition struct {
	After   string                    `json:"after,omitempty"`
	Through string                    `json:"through,omitempty"`
	Pages   map[string]collectionPage `json:"pages,omitempty"`
}

// A batch alternates between its newest hits and its deeper cursor. Constant
// new citations must not keep the watch on page one indefinitely.
type collectionPage struct {
	Next string `json:"next"`
	Head bool   `json:"head,omitempty"`
}

func (pos *collectionPosition) remaining(dois []string) []string {
	start := sort.Search(len(dois), func(i int) bool { return dois[i] > pos.After })
	end := sort.Search(len(dois), func(i int) bool { return dois[i] > pos.Through })
	if start < end {
		return dois[start:end]
	}
	pos.After, pos.Through = "", dois[len(dois)-1]
	// Drop obsolete batch boundaries. Discovery also checks the fingerprint
	// of the actual IDs when resuming a page after a change of membership.
	for last := range pos.Pages {
		i, found := slices.BinarySearch(dois, last)
		if !found || (i+1 != len(dois) && (i+1)%discovery.OpenAlexSeedChunk != 0) {
			delete(pos.Pages, last)
		}
	}
	return dois
}

func (pos *collectionPosition) coverage() SourceCoverage {
	row := SourceCoverage{Source: discovery.SourceOpenAlex, State: string(discovery.PageExhausted)}
	if pos.After != pos.Through || len(pos.Pages) != 0 {
		data, _ := json.Marshal(pos) // strings and booleans only
		row.NextToken, row.State = string(data), string(discovery.PageMore)
	}
	return row
}

// scanCollection rotates a batch at a time, even when a popular group spends
// the whole run's output cap. Each group fits in one OpenAlex OR filter, so
// limiting its page to the free slots never drops a hit behind a cursor.
func (r *Runner) scanCollection(ctx context.Context, watch Watch, params discovery.SearchParams) (*discoveryScan, error) {
	dois, name, err := r.collectionDOIs(ctx, watch)
	if err != nil {
		return nil, err
	}
	scan := &discoveryScan{}
	if len(dois) == 0 {
		scan.limits = append(scan.limits, name+" has no paper with a DOI, so there are no citations to follow")
		return scan, nil
	}
	resolver, ok := r.Discovery.(seedResolver)
	if !ok {
		return nil, errors.New("the discovery source cannot resolve a collection's papers")
	}
	stored, err := r.Store.ScanCoverage(ctx, watch.ID)
	if err != nil {
		return nil, err
	}
	var pos collectionPosition
	previous := stored[discovery.SourceOpenAlex]
	// The old single page token cannot resume a different batch. Start a
	// fresh sweep; durable digest entries and submissions still deduplicate.
	if raw := previous.NextToken; len(raw) > 0 && raw[0] == '{' {
		if err := json.Unmarshal([]byte(raw), &pos); err != nil {
			return nil, fmt.Errorf("reading collection scan position: %w", err)
		}
	}
	remaining := pos.remaining(dois)
	window := remaining[:min(len(remaining), discovery.MaxCitesWorks)]
	seen := make(map[string]struct{})
	extra := ScanPagesPerSource - 1
	var attempted, missing, failed int
	var answered bool
	for batch := range slices.Chunk(window, discovery.OpenAlexSeedChunk) {
		if len(scan.fresh) == watch.PerRunCap {
			break
		}
		last := batch[len(batch)-1]
		ids, unknown, lookupErr := r.collectionIDs(ctx, resolver, batch)
		missing += unknown
		page := pos.Pages[last]
		if len(ids) > 0 {
			params.CitesWorks = ids
			walk, err := r.scanCitationBatch(ctx, watch, params, page, scan, seen, &extra)
			if err != nil {
				return nil, err
			}
			answered = answered || walk.answered
			// Keep hits even if only cached mappings were available, but
			// never replace a complete batch's cursor with a subset's.
			if lookupErr == nil {
				page = walk.page
			}
			lookupErr = errors.Join(lookupErr, walk.failure)
		} else if lookupErr == nil {
			page = collectionPage{}
		}
		if page.Next != "" {
			if pos.Pages == nil {
				pos.Pages = make(map[string]collectionPage)
			}
			pos.Pages[last] = page
		} else {
			delete(pos.Pages, last)
		}
		if lookupErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			scan.failures = append(scan.failures, discovery.BackendFailure{Source: discovery.SourceOpenAlex, Message: discovery.SanitizeError(lookupErr), At: r.now()})
			// Retry a budget cutoff first next time. A batch that fails even
			// in first place must yield its turn to the others.
			if attempted > failed {
				break
			}
			failed += len(batch)
		}
		attempted += len(batch)
		pos.After = last
	}
	if !answered && failed == len(dois) {
		return nil, errors.New(scan.detail())
	}
	if missing != 0 {
		scan.limits = append(scan.limits, fmt.Sprintf("OpenAlex does not know %d papers of %s; the watch will check them again", missing, name))
	}
	if attempted < len(dois) {
		scan.limits = append(scan.limits, fmt.Sprintf("%s: checked %d of %d distinct DOIs this run; the next run continues the rotation", name, attempted-failed, len(dois)))
	}
	if attempted == len(remaining) {
		pos.After, pos.Through = "", ""
	}
	scan.coverage = []SourceCoverage{pos.coverage()}
	if watch.Mode == ModeAcquire && len(scan.fresh) > 0 {
		// Restore the entire run's start on a partial submission. The runner
		// excludes already queued jobs before it counts the cap on replay.
		if previous.Source == "" {
			previous = SourceCoverage{Source: discovery.SourceOpenAlex, State: string(discovery.PageMore)}
		}
		scan.rereads = []SourceCoverage{previous}
	}
	return scan, nil
}

type citationWalk struct {
	page     collectionPage
	answered bool
	failure  error
}

// A remote failure leaves the batch pending; an ownership error aborts the
// run. The three extra page requests are shared across the whole window.
func (r *Runner) scanCitationBatch(ctx context.Context, watch Watch, params discovery.SearchParams, page collectionPage, scan *discoveryScan, seen map[string]struct{}, extra *int) (citationWalk, error) {
	walk := citationWalk{page: page}
	pager, paged := r.Discovery.(PagedDiscovery)
	params.Limit = min(watch.PerRunCap-len(scan.fresh), scanPageLimit)
	token := page.Next
	if page.Head {
		token = ""
	}
	for {
		var works []discovery.DiscoveredWork
		var next string
		if paged {
			result, err := pager.SearchPages(ctx, params, map[string]string{params.Source: token})
			source, found := sourcePage(result, params.Source)
			if token != "" && (errors.Is(err, discovery.ErrInvalidPageToken) || errors.Is(source.Err, discovery.ErrInvalidPageToken)) {
				token, walk.page = "", collectionPage{}
				continue
			}
			if err != nil {
				walk.failure = err
				return walk, nil
			}
			if !found || source.State == discovery.PageFailed {
				walk.failure = errors.New(pageFailure(source).Message)
				return walk, nil
			}
			works, next = result.Works, source.Next
		} else {
			var err error
			works, err = r.Discovery.Search(ctx, params)
			if err != nil {
				walk.failure = err
				return walk, nil
			}
		}
		walk.answered = true
		fresh, known, err := r.newWork(ctx, watch, works, seen)
		if err != nil {
			return walk, err
		}
		scan.known = append(scan.known, known...)
		if scan.take(fresh, watch.PerRunCap) < len(fresh) {
			return walk, nil
		}
		if token == "" && walk.page.Next != "" && next != "" {
			next = walk.page.Next // a first-page refresh must not rewind the walk
		}
		walk.page = collectionPage{Next: next, Head: token != ""}
		if next == "" || len(fresh) > 0 {
			return walk, nil
		}
		if *extra == 0 {
			const note = "openalex: more citations remain; the next sweep continues the search"
			if !slices.Contains(scan.limits, note) {
				scan.limits = append(scan.limits, note)
			}
			return walk, nil
		}
		*extra--
		token = next
		walk.page.Head = false // retry this exact page if the budget runs out
	}
}
