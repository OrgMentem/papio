// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package accessgap

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"papio/internal/job"
	"papio/internal/store"
	"papio/internal/store/storetest"
	"papio/internal/work"
)

type fixture struct {
	t  *testing.T
	js *job.Store
	n  int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	s, err := store.Open(context.Background(), storetest.DataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return &fixture{t: t, js: &job.Store{S: s}}
}

func (f *fixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.js.S.DB().ExecContext(context.Background(), query, args...); err != nil {
		f.t.Fatal(err)
	}
}

// add creates one job and settles it; each job is a second newer than the last.
func (f *fixture) add(doi string, year int, resolver, state, terminal string, venue work.Venue) string {
	f.t.Helper()
	ctx := context.Background()
	f.n++
	request := fmt.Sprintf("wr_%02d", f.n)
	created, err := f.js.CreateRequestForWork(ctx, request, work.Work{DOI: doi, Title: "Paper " + doi, Authors: []string{"Ada Lovelace"}, Year: year},
		"", "", job.Policy{AccessMode: "delegated", DesiredVersion: "any", Resolver: resolver}, nil, job.Attribution{Principal: "test"}, true)
	if err != nil {
		f.t.Fatal(err)
	}
	f.exec(`UPDATE jobs SET state = ?, terminal_reason = NULLIF(?, ''), created_at = ? WHERE id = ?`,
		state, terminal, fmt.Sprintf("2026-08-01T00:00:%02d.000000000Z", f.n), created.JobID)
	row, err := f.js.Get(ctx, created.JobID) // a forced request gets its own id
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.js.RecordWorkRequestVenue(ctx, row.WorkRequestID, "unpaywall", venue); err != nil {
		f.t.Fatal(err)
	}
	return created.JobID
}

func (f *fixture) works(refusedOnly bool) []Gap {
	f.t.Helper()
	gaps, err := Works(context.Background(), f.js.S, refusedOnly)
	if err != nil {
		f.t.Fatal(err)
	}
	return gaps
}

var tests = work.Venue{Container: "The Journal of Tests & Trials", ISSN: "0317-8471"}

func TestWorksPreservesPMCIDOnlyRequests(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	id, err := f.js.CreateRequest(ctx, "wr_pmc", work.Work{PMCID: "PMC1234567"}, "", "", job.Policy{AccessMode: "delegated"}, nil, job.PrincipalCLI)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE jobs SET state = 'unavailable', terminal_reason = ? WHERE id = ?`, job.TerminalReasonNoLegalCandidates, id)
	gaps := f.works(false)
	if len(gaps) != 1 || gaps[0].Record().PMCID != "PMC1234567" {
		t.Fatalf("PMCID gap export = %+v", gaps)
	}
}

func TestWorksCountsOnlyAccessOutcomes(t *testing.T) {
	f := newFixture(t)
	refused := f.add("10.1/refused", 2001, "", job.StateUnavailable, string(job.TerminalReasonNoEntitlement), tests)
	delivery := f.add("10.1/dd", 2002, "", job.StateUnavailable, string(job.TerminalReasonDocumentDeliveryAvailable), tests)
	notAsked := f.add("10.1/open", 2003, "", job.StateUnavailable, string(job.TerminalReasonNoLegalCandidates), tests)
	for i, reason := range []job.TerminalReason{
		job.TerminalReasonBrowserRejected, job.TerminalReasonCandidatesExhausted,
		job.TerminalReasonTemporarySourceFailuresDidNotClear, job.TerminalReasonTemporaryCandidateFailuresDidNotClear,
		job.TerminalReasonNoIdentifier, job.TerminalReasonDOINotRegistered, job.TerminalReasonUserDismissed, "",
	} {
		f.add(fmt.Sprintf("10.1/other%d", i), 2004, "", job.StateUnavailable, string(reason), tests)
	}
	f.add("10.1/parked", 2005, "", job.StateAwaitingHuman, "", tests)
	f.add("10.1/cancelled", 2005, "", job.StateCancelled, string(job.TerminalReasonNoEntitlement), tests)

	type row struct {
		id, evidence string
		delivery     bool
	}
	var got []row
	for _, gap := range f.works(false) {
		got = append(got, row{gap.JobID, gap.Evidence, gap.DocumentDelivery})
	}
	if want := []row{{notAsked, NotAsked, false}, {delivery, Refused, true}, {refused, Refused, false}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("gaps = %+v, want %+v", got, want)
	}
	if gaps := f.works(true); len(gaps) != 2 || gaps[0].JobID != delivery || gaps[1].JobID != refused {
		t.Fatalf("refused only = %+v", gaps)
	}
}

func TestWorksCountsRefusalsHandedToDocumentDelivery(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	deliver := func(id string, refused bool, requestState string) {
		if refused {
			if err := f.js.RecordNoEntitlementRequeue(ctx, id, "no_entitlement"); err != nil {
				t.Fatal(err)
			}
		}
		f.exec(`INSERT INTO delivery_requests(job_id, institution_profile, provider, request_class, work_identity, idempotency_key, state, created_at, updated_at)
			VALUES (?, 'default', 'illiad', 'digital_journal_article', ?, ?, ?, '2026-08-01T00:00:00Z', '2026-08-01T00:00:00Z')`, id, id, id, requestState)
	}
	pending := f.add("10.1/pending", 2001, "", job.StateAwaitingHuman, "", tests)
	deliver(pending, true, "pending")
	borrowed := f.add("10.1/borrowed", 2001, "", job.StateReady, "", tests)
	deliver(borrowed, true, "fulfilled")
	// Obtained some other way, and never refused by the library.
	deliver(f.add("10.1/other-route", 2001, "", job.StateReady, "", tests), true, "cancelled")
	deliver(f.add("10.1/unasked", 2001, "", job.StateAwaitingHuman, "", tests), false, "pending")
	// Prefill opens only an action, no request row.
	prefill := f.add("10.1/prefill", 2001, "", job.StateAwaitingHuman, "", tests)
	if err := f.js.RecordNoEntitlementRequeue(ctx, prefill, "no_entitlement"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.js.OpenHumanAction(ctx, prefill, job.ActionKindDocumentDelivery, "", job.Access(false, "")); err != nil {
		t.Fatal(err)
	}

	gaps := f.works(false)
	if len(gaps) != 3 || gaps[0].JobID != prefill || gaps[1].JobID != borrowed || gaps[2].JobID != pending {
		t.Fatalf("gaps = %+v, want prefill, borrowed, pending", gaps)
	}
	for _, gap := range gaps {
		if gap.Evidence != Refused || !gap.DocumentDelivery || gap.Reason != "no_entitlement" {
			t.Errorf("gap = %+v, want a refusal with document delivery", gap)
		}
	}
}

func TestWorksCountsEachWorkOncePerProfile(t *testing.T) {
	f := newFixture(t)
	noEntitlement, noCopy := string(job.TerminalReasonNoEntitlement), string(job.TerminalReasonNoLegalCandidates)
	// The older job knew the journal; the newer recheck decides the row.
	f.add("10.1/again", 2001, "", job.StateUnavailable, noEntitlement, tests)
	newest := f.add("10.1/again", 2001, "", job.StateUnavailable, noEntitlement, work.Venue{})
	other := f.add("10.1/again", 2001, "second", job.StateUnavailable, noEntitlement, work.Venue{})
	// Obtained later: no longer a gap. Obtained earlier: still one.
	f.add("10.1/closed", 2001, "", job.StateUnavailable, noEntitlement, tests)
	f.add("10.1/closed", 2001, "", job.StateImported, "", tests)
	f.add("10.1/reopened", 2001, "", job.StateReady, "", tests)
	reopened := f.add("10.1/reopened", 2001, "", job.StateUnavailable, noEntitlement, tests)
	// A later open-only pass does not erase the refusal.
	refused := f.add("10.1/downgraded", 2001, "", job.StateUnavailable, noEntitlement, tests)
	f.add("10.1/downgraded", 2001, "", job.StateUnavailable, noCopy, tests)

	got := map[string]Gap{}
	for _, gap := range f.works(false) {
		got[gap.JobID] = gap
	}
	if len(got) != 4 {
		t.Fatalf("gaps = %+v, want 4", got)
	}
	for id, profile := range map[string]string{newest: "default", other: "second", reopened: "default", refused: "default"} {
		if got[id].Resolver != profile || got[id].Venue != tests || got[id].Evidence != Refused {
			t.Errorf("gap %s = %+v, want a refusal under %s with its journal", id, got[id], profile)
		}
	}
}

func TestJournalsGroupsByISSNThenTitleThenPrefix(t *testing.T) {
	gap := func(id, doi string, year int, evidence string, venue work.Venue) Gap {
		return Gap{JobID: id, Work: work.Work{DOI: doi, Year: year}, Venue: venue, Resolver: "default", Evidence: evidence, Reason: evidence}
	}
	got := Journals([]Gap{
		gap("j1", "10.1/a", 1999, NotAsked, tests),
		gap("j2", "10.1/b", 2000, Refused, work.Venue{Container: "journal of  tests and Trials"}),
		gap("j3", "10.1/c", 0, Refused, work.Venue{Container: "Renamed Journal", ISSN: tests.ISSN}),
		gap("j4", "10.2/d", 2011, Refused, work.Venue{}),
		gap("j5", "", 2011, NotAsked, work.Venue{}),
	})
	want := []Journal{
		{
			Journal: tests.Container, ISSN: tests.ISSN, Resolver: "default", Papers: 3, LibraryRefused: 2, LibraryNotAsked: 1,
			Reasons: []ReasonCount{{Refused, 2}, {NotAsked, 1}},
			Years: []YearBucket{
				{Papers: 1, LibraryRefused: 1},
				{From: 1990, To: 1999, Papers: 1, LibraryNotAsked: 1},
				{From: 2000, To: 2009, Papers: 1, LibraryRefused: 1},
			},
			ExampleJobID: "j2",
		},
		{
			DOIPrefix: "10.2", Resolver: "default", Papers: 1, LibraryRefused: 1, Reasons: []ReasonCount{{Refused, 1}},
			Years: []YearBucket{{From: 2010, To: 2019, Papers: 1, LibraryRefused: 1}}, ExampleJobID: "j4",
		},
		{
			Resolver: "default", Papers: 1, LibraryNotAsked: 1, Reasons: []ReasonCount{{NotAsked, 1}},
			Years: []YearBucket{{From: 2010, To: 2019, Papers: 1, LibraryNotAsked: 1}}, ExampleJobID: "j5",
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("journals =\n%+v\nwant\n%+v", got, want)
	}

	// Two ISSNs share a title: a title-only paper joins neither.
	ambiguous := Journals([]Gap{
		gap("a", "", 2000, Refused, work.Venue{Container: "Letters", ISSN: "0317-8471"}),
		gap("b", "", 2000, Refused, work.Venue{Container: "Letters", ISSN: "2434-561X"}),
		gap("c", "", 2000, Refused, work.Venue{Container: "Letters"}),
	})
	if len(ambiguous) != 3 {
		t.Fatalf("ambiguous title groups = %+v, want 3", ambiguous)
	}
}

func TestCSVIsSafeToHandOver(t *testing.T) {
	journals := Journals([]Gap{{
		JobID: "job_secret", Work: work.Work{DOI: "10.1/a", Year: 2001}, Resolver: "default", Evidence: Refused, DocumentDelivery: true,
		Venue: work.Venue{Container: `=HYPERLINK("x"), Annals`, ISSN: "0317-8471"},
	}})
	payload, err := CSV(journals)
	if err != nil {
		t.Fatal(err)
	}
	want := "journal,issn,doi_prefix,resolver,year_from,year_to,papers,library_refused,library_not_asked,document_delivery\n" +
		`"'=HYPERLINK(""x""), Annals",0317-8471,,default,2000,2009,1,1,0,1` + "\n"
	if string(payload) != want || strings.Contains(string(payload), "job_secret") {
		t.Fatalf("CSV = %q, want %q", payload, want)
	}
}
