// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package watch

import (
	"context"
	"fmt"
	"net/http"
	"path"
	"testing"

	"papio/internal/discovery"
)

type linkedWatchHTTP struct{ runs int }

func (c *linkedWatchHTTP) Do(req *http.Request) (*http.Response, error) {
	q := req.URL.Query()
	switch path.Base(req.URL.Path) {
	case "elink.fcgi":
		if q.Get("id") == "42" && q.Get("linkname") == "pubmed_pubmed" {
			c.runs++
			return citationResponse(`<eLinkResult><LinkSet><DbFrom>pubmed</DbFrom><IdList><Id>42</Id></IdList><LinkSetDbHistory><DbTo>pubmed</DbTo><LinkName>pubmed_pubmed</LinkName><QueryKey>1</QueryKey></LinkSetDbHistory><WebEnv>example</WebEnv></LinkSet></eLinkResult>`), nil
		}
	case "esearch.fcgi":
		if q.Get("WebEnv") == "example" && q.Get("term") == "(#1 NOT 42[uid]) AND ((asthma[mh]) AND free full text[sb])" && !q.Has("sort") {
			return citationResponse(`<eSearchResult><Count>1</Count><IdList><Id>51</Id></IdList></eSearchResult>`), nil
		}
	case "esummary.fcgi":
		if q.Get("id") == "51" {
			return citationResponse(`{"result":{"51":{"title":"Test paper","articleids":[{"idtype":"pmc","value":"PMC510"}]}}}`), nil
		}
	}
	return nil, fmt.Errorf("unexpected request: %s", req.URL)
}

func TestPubMedCitationWatchRetainsPMCIDAndReportsOnlyOnce(t *testing.T) {
	ctx := context.Background()
	client := &linkedWatchHTTP{}
	r := &Runner{Store: testStore(t), Lookup: &doiOwnership{}, Discovery: discovery.NewMulti(discovery.NewPubMedWithOptions(discovery.PubMedOptions{Client: client}))}
	w, err := r.Add(ctx, CreateInput{Query: "asthma[mh]", Mode: ModeAlert, CadenceHours: 24, Filters: Filters{RelatedTo: "PMID:00042", OAOnly: true}})
	if err != nil || w.Filters.Source != "pubmed" || w.Filters.RelatedTo != "pmid:42" {
		t.Fatalf("watch = %+v, %v", w, err)
	}
	for _, count := range []int{1, 0} {
		if result, err := r.Run(ctx, w.ID); err != nil || result.Reported != count {
			t.Fatalf("run = %+v, %v; want %d new results", result, err, count)
		}
	}
	rows, err := r.Store.Digest(ctx, w.ID, 5)
	if err != nil || client.runs != 2 || len(rows) != 1 || rows[0].Identifiers == nil || rows[0].Identifiers.PMID != "51" || rows[0].Identifiers.PMCID != "PMC510" {
		t.Fatalf("digest = %+v, %v after %d runs", rows, err, client.runs)
	}
}
