// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package discovery

import (
	"context"
	"errors"
	"fmt"
	"papio/internal/work"
	"strconv"
	"testing"
)

type unownedFixture struct{ total, calls int }

func (f *unownedFixture) Name() string { return "fixture" }
func (f *unownedFixture) Search(context.Context, SearchParams) ([]DiscoveredWork, error) {
	return nil, errors.New("unpaged path must not run")
}
func (f *unownedFixture) SearchPage(_ context.Context, p SearchParams, token string) (Page, error) {
	f.calls++
	offset := 0
	if token != "" {
		var err error
		offset, err = strconv.Atoi(token)
		if err != nil {
			return Page{}, err
		}
	}
	end := min(offset+p.Limit, f.total)
	page := Page{State: PageExhausted, Works: []DiscoveredWork{}}
	for i := offset; i < end; i++ {
		page.Works = append(page.Works, DiscoveredWork{Work: work.Work{DOI: fmt.Sprintf("10.1234/%d", i), Title: fmt.Sprintf("Work %d", i)}})
	}
	if end < f.total {
		page.State = PageMore
		page.Next = strconv.Itoa(end)
	}
	return page, nil
}

func TestUnownedRejectsMissingFingerprint(t *testing.T) {
	source := &unownedFixture{total: 1}
	request := UnownedRequest{Search: SearchParams{Query: "fixture"}, Continuation: "du1.e30"} // {}
	if _, err := SearchUnowned(context.Background(), source, request, nil); !errors.Is(err, ErrInvalidPageToken) || source.calls != 0 {
		t.Fatalf("missing fingerprint: err=%v, backend calls=%d", err, source.calls)
	}
}

func TestUnownedCancellationIsNotARetryablePage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	source := cancellingPageSource{cancel: cancel}
	result, err := SearchUnowned(ctx, NewMulti(source), UnownedRequest{Search: SearchParams{Query: "fixture"}}, nil)
	if !errors.Is(err, context.Canceled) || result.Continuation != "" {
		t.Fatalf("cancelled search: err=%v, result=%+v", err, result)
	}
}

type cancellingPageSource struct {
	onePageSource
	cancel context.CancelFunc
}

func (s cancellingPageSource) SearchPage(ctx context.Context, _ SearchParams, _ string) (Page, error) {
	s.cancel()
	return Page{}, ctx.Err()
}

func TestUnownedSearchContinuesPastFiftyOwnedRows(t *testing.T) {
	source := &unownedFixture{total: 70}
	classifier := func(_ context.Context, rows []DiscoveredWork) error {
		for i := range rows {
			n, _ := strconv.Atoi(rows[i].Work.DOI[len("10.1234/"):])
			rows[i].Owned = n < 50
		}
		return nil
	}
	request := UnownedRequest{Search: SearchParams{Query: "fixture", Limit: 10}}
	result, err := SearchUnowned(context.Background(), source, request, classifier)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Works) != 10 || result.Scanned != 60 || result.Pages != 6 || result.Works[0].Work.DOI != "10.1234/50" || result.Works[9].Work.DOI != "10.1234/59" || result.Continuation == "" {
		t.Fatalf("first page: %+v", result)
	}
	request.Continuation = result.Continuation
	next, err := SearchUnowned(context.Background(), source, request, classifier)
	if err != nil {
		t.Fatal(err)
	}
	if len(next.Works) != 10 || next.Works[0].Work.DOI != "10.1234/60" || next.Continuation != "" || next.Truncated {
		t.Fatalf("resumed page: %+v", next)
	}
	request.Search.Query = "different"
	before := source.calls
	if _, err := SearchUnowned(context.Background(), source, request, classifier); !errors.Is(err, ErrInvalidPageToken) || source.calls != before {
		t.Fatalf("mismatched continuation performed a request: %v", err)
	}
}
func TestUnownedSearchDisclosesBudgetAndRefusesIncompleteOwnership(t *testing.T) {
	source := &unownedFixture{total: 120}
	classifier := func(_ context.Context, rows []DiscoveredWork) error {
		for i := range rows {
			n, _ := strconv.Atoi(rows[i].Work.DOI[len("10.1234/"):])
			rows[i].Owned = n < 100
		}
		return nil
	}
	request := UnownedRequest{Search: SearchParams{Query: "fixture", Limit: 10}}
	result, err := SearchUnowned(context.Background(), source, request, classifier)
	if err != nil || len(result.Works) != 0 || result.Pages != UnownedPageBudget || result.Continuation == "" || !result.Truncated {
		t.Fatalf("budget result: %+v %v", result, err)
	}
	request.Continuation = result.Continuation
	resumed, err := SearchUnowned(context.Background(), source, request, classifier)
	if err != nil || len(resumed.Works) != 10 || resumed.Works[0].Work.DOI != "10.1234/100" {
		t.Fatalf("resume: %+v %v", resumed, err)
	}
	failure := errors.New("feed unavailable")
	_, err = SearchUnowned(context.Background(), source, UnownedRequest{Search: request.Search}, func(context.Context, []DiscoveredWork) error { return failure })
	if !errors.Is(err, failure) {
		t.Fatalf("ownership failure hidden: %v", err)
	}
}

// A row without a deduplication key is still a result: ordinary search keeps
// it, so new-only search must not scan it and drop it.
func TestUnownedSearchKeepsRowsWithoutDeduplicationKey(t *testing.T) {
	row := DiscoveredWork{Work: work.Work{ArXiv: "2401.00001", Title: "Untitled Report"}}
	source := onePageSource{works: []DiscoveredWork{row, row}}
	result, err := SearchUnowned(context.Background(), source, UnownedRequest{Search: SearchParams{Query: "report", Limit: 5}}, func(context.Context, []DiscoveredWork) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if result.Scanned != 2 || len(result.Works) != 1 {
		t.Fatalf("scanned %d, returned %d; want 2 scanned and the repeated arXiv row returned once", result.Scanned, len(result.Works))
	}
}

type onePageSource struct{ works []DiscoveredWork }

func (s onePageSource) Name() string { return "one-page" }

func (s onePageSource) Search(context.Context, SearchParams) ([]DiscoveredWork, error) {
	return s.works, nil
}

func (s onePageSource) SearchPage(context.Context, SearchParams, string) (Page, error) {
	return Page{Works: s.works, State: PageExhausted}, nil
}
