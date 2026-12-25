// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"papio/internal/discovery"
	"papio/internal/watch"
	"papio/internal/work"
)

// An older CLI decodes strictly, so one follow watch must not add a field to
// any result of the original methods.
func TestOriginalWatchMethodsHideFollowFields(t *testing.T) {
	system := testSystem(t)
	router := Router(system)
	system.WatchRunner = &watch.Runner{Store: system.Watches, Discovery: discovery.NewMulti(discovery.NewWithOptions(discovery.Options{}))}
	input := watch.CreateInput{CadenceHours: 24, Mode: watch.ModeAlert, Filters: watch.Filters{AuthorID: "A1", YearFrom: 2025}}

	if rpcErr := callMethod(t, router, "watch.add", input, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
		t.Fatalf("watch.add with an author = %#v, want invalid_argument", rpcErr)
	}
	var created watch.Watch
	if rpcErr := callMethod(t, router, "watch.add_v2", watch.TaggedCreateInput{CreateInput: input, Tags: []string{"follow"}}, &created); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	from := 2024
	for _, tc := range []struct {
		older, newer string
		params       any
	}{
		{"watch.list", "watch.list_v2", struct{}{}},
		{"watch.edit_v1", "watch.edit_v2", watch.EditInput{ID: created.ID, YearFrom: &from}},
	} {
		var older, newer json.RawMessage
		if rpcErr := callMethod(t, router, tc.older, tc.params, &older); rpcErr != nil {
			t.Fatal(rpcErr)
		}
		if rpcErr := callMethod(t, router, tc.newer, tc.params, &newer); rpcErr != nil {
			t.Fatal(rpcErr)
		}
		if strings.Contains(string(older), "author_id") || !strings.Contains(string(older), `"source":"openalex"`) || strings.Contains(string(older), `"tags"`) || !strings.Contains(string(older), `"label":"author: A1"`) {
			t.Errorf("%s = %s", tc.older, older)
		}
		if !strings.Contains(string(newer), `"tags":["follow"]`) || !strings.Contains(string(newer), `"author_id":"A1"`) || !strings.Contains(string(newer), `"source":"openalex"`) {
			t.Errorf("%s = %s", tc.newer, newer)
		}
	}
	// Resume needs a disabled watch with a successful run behind it.
	disable := func() {
		if _, err := system.Watches.S.DB().Exec(`UPDATE watches SET enabled=0, consecutive_failures=0`); err != nil {
			t.Fatal(err)
		}
	}
	var older, newer json.RawMessage
	disable()
	if rpcErr := callMethod(t, router, "watch.resume", watch.IDInput{ID: created.ID}, &older); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	disable()
	if rpcErr := callMethod(t, router, "watch.resume_v2", watch.IDInput{ID: created.ID}, &newer); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if !strings.Contains(string(newer), `"tags":["follow"]`) || strings.Contains(string(older), "author_id") || !strings.Contains(string(newer), "author_id") {
		t.Errorf("resume = %s\nresume_v2 = %s", older, newer)
	}
}

func TestOriginalSearchMethodsHideFollowIDs(t *testing.T) {
	system := testSystem(t)
	system.Discovery = followSource{}
	router := Router(system)
	params := map[string]any{"query": "q", "limit": 5}
	for method, want := range map[string]bool{"discovery.search": false, "discovery.search_v2": true} {
		var raw json.RawMessage
		if rpcErr := callMethod(t, router, method, params, &raw); rpcErr != nil {
			t.Fatal(rpcErr)
		}
		if got := strings.Contains(string(raw), "author_ids") && strings.Contains(string(raw), "venue"); got != want {
			t.Errorf("%s = %s, follow IDs want %t", method, raw, want)
		}
	}
}

type followSource struct{}

func (followSource) Name() string { return "openalex" }

func (followSource) Search(context.Context, discovery.SearchParams) ([]discovery.DiscoveredWork, error) {
	return []discovery.DiscoveredWork{{
		Work: work.Work{DOI: "10.1000/a"}, AuthorIDs: []discovery.AuthorRef{{Name: "Ada Example", OpenAlexID: "A1"}},
		Venue: &discovery.VenueRef{Name: "Journal", OpenAlexID: "S1"},
	}}, nil
}
