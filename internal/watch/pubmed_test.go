// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package watch

import (
	"context"
	"errors"
	"strings"
	"testing"

	"papio/internal/config"
	"papio/internal/discovery"
	"papio/internal/work"
)

func pubmedRecord(pmid, title string) discovery.DiscoveredWork {
	return discovery.DiscoveredWork{Work: work.Work{PMID: pmid, Title: title, Authors: []string{"Example, AB"}, Year: 2024}}
}

func pinnedHarness(t *testing.T, mode string, pager *fakePager) *pagedHarness {
	t.Helper()
	h := newPagedHarness(t, mode, pager, nil)
	h.watch = createWatch(t, h.watches, CreateInput{
		Kind: KindDiscovery, Mode: mode, Query: "asthma", CadenceHours: 24, PerRunCap: 10,
		Filters: Filters{Source: config.SourcePubMed},
	})
	return h
}

// A pinned watch asks only its own source, and queues a record PubMed knows by
// PMID alone, once.
func TestWatchPinnedToPubMedQueuesPMIDOnlyRecords(t *testing.T) {
	pager := &fakePager{order: []string{"openalex", "pubmed"}, results: map[string][]discovery.DiscoveredWork{
		"openalex": papers("other", 0, 3),
		"pubmed":   {pubmedRecord("90000001", "Authors' reply"), pubmedRecord("90000002", "Authors' reply")},
	}}
	h := pinnedHarness(t, ModeAcquire, pager)
	if stored := h.stored(t); stored.Filters.Source != "pubmed" {
		t.Fatalf("stored filters = %+v", stored.Filters)
	}
	if result := h.run(t); result.Queued != 2 || len(h.submitter.calls) != 2 {
		t.Fatalf("result = %+v, submitted = %+v; want both records", result, h.submitter.calls)
	}
	for i, want := range []string{"90000001", "90000002"} {
		if got := h.submitter.calls[i].Identifiers; got == nil || got.PMID != want {
			t.Fatalf("submission %d identifiers = %+v, want PMID %s", i, got, want)
		}
	}
	for _, call := range pager.calls {
		if call.source != "pubmed" {
			t.Fatalf("pinned watch searched %s", call.source)
		}
	}
}

func TestAlertWatchReportsPMIDOnlyRecordsOnce(t *testing.T) {
	pager := &fakePager{order: []string{"pubmed"}, results: map[string][]discovery.DiscoveredWork{
		"pubmed": {pubmedRecord("90000001", "Authors' reply"), pubmedRecord("90000002", "Authors' reply")},
	}}
	h := pinnedHarness(t, ModeAlert, pager)
	if result := h.run(t); result.Reported != 2 {
		t.Fatalf("result = %+v, want two records that share a title both reported", result)
	}
	entries, err := h.watches.Digest(context.Background(), h.watch.ID, 10)
	if err != nil || len(entries) != 2 {
		t.Fatalf("entries = %+v, err = %v", entries, err)
	}
	for _, entry := range entries {
		if entry.Identifiers == nil || entry.WorkKey != "pmid:"+entry.Identifiers.PMID {
			t.Fatalf("entry = %+v, want a PMID work key", entry)
		}
	}
	// The record gains a DOI later: still the same work.
	pager.results["pubmed"][0].Work.DOI = "10.5555/synthetic.001"
	if result := h.run(t); result.Reported != 0 || len(h.notifier.intents) != 1 {
		t.Fatalf("result = %+v, alerts = %d; want nothing reported twice", result, len(h.notifier.intents))
	}
	if queued, err := h.runner.AcquireDigest(context.Background(), h.watch.ID, []string{"pmid:90000002"}); err != nil || queued != 1 {
		t.Fatalf("queued = %d, err = %v", queued, err)
	}
	if got := h.submitter.calls[0].Identifiers; got == nil || got.PMID != "90000002" {
		t.Fatalf("submitted = %+v", got)
	}
}

func TestWatchSourceIsValidated(t *testing.T) {
	watches := testStore(t)
	for name, tc := range map[string]struct {
		input CreateInput
		want  string
	}{
		"unknown":           {CreateInput{Query: "asthma", CadenceHours: 24, Filters: Filters{Source: "unpaywall"}}, "unknown discovery source"},
		"citation snowball": {CreateInput{CadenceHours: 24, Filters: Filters{Source: "pubmed", Cites: "10.5555/seed"}}, "does not support citation snowballs"},
	} {
		_, err := watches.Create(context.Background(), tc.input)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
	if _, err := watches.Create(context.Background(), CreateInput{Query: "asthma", CadenceHours: 24, Filters: Filters{Source: "pubmed"}}); err != nil {
		t.Fatal(errors.Join(errors.New("a pubmed watch must be accepted"), err))
	}
}
