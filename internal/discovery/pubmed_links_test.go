// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package discovery

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"
	"testing"
)

func pubmedHistory(pmid, link, env string) string {
	return fmt.Sprintf(`<eLinkResult><LinkSet><DbFrom>pubmed</DbFrom><IdList><Id>%s</Id></IdList>
<LinkSetDbHistory><DbTo>pubmed</DbTo><LinkName>%s</LinkName><QueryKey>7</QueryKey></LinkSetDbHistory>
<WebEnv>%s</WebEnv></LinkSet></eLinkResult>`, pmid, link, env)
}

func TestPubMedLinksFilterBeforePagingAndRefreshHistory(t *testing.T) {
	for _, tc := range []struct {
		params SearchParams
		link   string
	}{
		{SearchParams{Cites: "PMID:00042"}, "pubmed_pubmed_citedin"},
		{SearchParams{CitedBy: "42"}, "pubmed_pubmed_refs"},
		{SearchParams{RelatedTo: "https://pubmed.ncbi.nlm.nih.gov/42/"}, "pubmed_pubmed"},
	} {
		t.Run(tc.link, func(t *testing.T) {
			stub := pubmedFixtures(t)
			p := NewPubMedWithOptions(PubMedOptions{Client: stub, ContactEmail: "reader@example.test", APIKey: "synthetic-key"})
			params := tc.params
			params.Limit, params.Query, params.OAOnly = 1, "asthma[mh] OR wheeze", true
			params.YearFrom, params.YearTo = 2022, 2025
			var next string
			for i, env := range []string{"first", "renewed"} {
				stub.responses["elink.fcgi"] = pubmedHistory("42", tc.link, env)
				want := fmt.Sprint(90000001 + i)
				stub.responses["esearch.fcgi"] = esearchXML(2, want)
				page, err := p.SearchPage(context.Background(), params, next)
				if err != nil || len(page.Works) != 1 || page.Works[0].Work.PMID != want || !page.Works[0].IsOA {
					t.Fatalf("page %d = %+v, %v", i, page, err)
				}
				if (page.Next != "") != (i == 0) || len(stub.requests) != 3*(i+1) {
					t.Fatalf("page %d continuation %q, requests %v", i, page.Next, stub.requests)
				}
				next = page.Next
				calls := stub.requests[3*i:]
				for _, call := range calls {
					q := call.Query()
					if q.Get("db") != "pubmed" || q.Get("tool") != "papio" || q.Get("api_key") != "synthetic-key" || q.Get("email") != "reader@example.test" {
						t.Fatalf("incorrect E-utilities identity: %s", call)
					}
				}
				links, search := calls[0].Query(), calls[1].Query()
				if links.Get("linkname") != tc.link || links.Get("id") != "42" || links.Get("dbfrom") != "pubmed" || links.Get("cmd") != "neighbor_history" {
					t.Fatalf("incorrect link traversal: %v", links)
				}
				if search.Get("term") != "(#7 NOT 42[uid]) AND ((asthma[mh] OR wheeze) AND free full text[sb])" ||
					search.Get("WebEnv") != env || search.Get("usehistory") != "y" || search.Get("datetype") != "pdat" ||
					search.Get("mindate") != "2022" || search.Get("maxdate") != "2025" || search.Get("retmax") != "1" ||
					(i == 1 && search.Get("retstart") != "1") || calls[2].Query().Get("id") != want {
					t.Fatalf("wrong record selection: %v", calls)
				}
			}
		})
	}
}

// Use separate fixture answers for the seed and its neighbors, even though
// they share the ESearch and ESummary endpoints.
type doiSeedHTTP struct{ *pubmedStub }

func (c doiSeedHTTP) Do(req *http.Request) (*http.Response, error) {
	if path.Base(req.URL.Path) == "esearch.fcgi" && req.URL.Query().Has("WebEnv") {
		c.responses["esearch.fcgi"] = esearchXML(1, "90000002")
	}
	return c.pubmedStub.Do(req)
}

func TestPubMedDOILinkVerifiesTheUnfilteredSeed(t *testing.T) {
	stub := pubmedFixtures(t)
	stub.responses["esearch.fcgi"] = esearchXML(1, "90000001")
	stub.responses["elink.fcgi"] = pubmedHistory("90000001", "pubmed_pubmed_refs", "links")
	p := NewPubMedWithOptions(PubMedOptions{Client: doiSeedHTTP{stub}})
	works, err := p.Search(context.Background(), SearchParams{CitedBy: "https://doi.org/10.5555/Synthetic.001", YearTo: 2000, Slim: true})
	if err != nil || len(works) != 1 || works[0].Work.PMID != "90000002" || len(stub.requests) != 5 {
		t.Fatalf("references = %+v, %v; requests %v", works, err, stub.requests)
	}
	seed, links, result := stub.requests[0].Query(), stub.requests[2].Query(), stub.requests[3].Query()
	if seed.Get("term") != `"10.5555/synthetic.001"[AID]` || seed.Has("maxdate") || links.Get("id") != "90000001" || result.Get("maxdate") != "2000" || result.Has("sort") {
		t.Fatalf("selection leaked into seed resolution: %v", stub.requests)
	}
	for _, answer := range []string{esearchXML(2, "90000001", "90000002"), esearchXML(1, "90000002")} {
		stub.requests = nil
		stub.responses["esearch.fcgi"] = answer
		if _, err := p.Search(context.Background(), SearchParams{Cites: "10.5555/synthetic.001"}); err == nil || !strings.Contains(err.Error(), "PMID") || len(stub.requests) > 2 {
			t.Fatalf("followed ambiguous or mismatched DOI: %v, %v", stub.requests, err)
		}
	}
}

func TestPubMedLinksNeverFallBackToAnUnrestrictedSearch(t *testing.T) {
	for _, answer := range []string{
		`<eLinkResult><ERROR>invalid id</ERROR></eLinkResult>`,
		pubmedHistory("5", "pubmed_pubmed_citedin", "wrong-seed"),
		pubmedHistory("42", "pubmed_pubmed_refs", "wrong-direction"),
		pubmedHistory("42", "pubmed_pubmed_citedin", ""),
	} {
		stub := &pubmedStub{responses: map[string]string{"elink.fcgi": answer}}
		p := NewPubMedWithOptions(PubMedOptions{Client: stub})
		if _, err := p.Search(context.Background(), SearchParams{Cites: "42", Query: "asthma"}); err == nil || len(stub.requests) != 1 {
			t.Fatalf("bad ELink response advanced: %v, %v", stub.requests, err)
		}
	}
	stub := &pubmedStub{responses: map[string]string{"elink.fcgi": `<eLinkResult><LinkSet><DbFrom>pubmed</DbFrom><IdList><Id>42</Id></IdList></LinkSet></eLinkResult>`}}
	p := NewPubMedWithOptions(PubMedOptions{Client: stub})
	multi := NewMulti(NewWithOptions(Options{Client: stub, ContactEmail: "reader@example.test"}), p)
	params := SearchParams{Cites: "42"}
	if page, err := multi.SearchPages(context.Background(), params, nil); err != nil || len(page.Sources) != 1 || page.Sources[0].State != PageExhausted || len(stub.requests) != 1 {
		t.Fatalf("empty links = %+v, %v; requests %v", page, err, stub.requests)
	}
	if _, err := p.SearchPage(context.Background(), params, offsetPageToken("pubmed", SearchParams{Cites: "43"}, 1)); !errors.Is(err, ErrInvalidPageToken) || len(stub.requests) != 1 {
		t.Fatalf("resumed another seed's search: %v, %v", stub.requests, err)
	}
}
