// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"papio/internal/config"
	"papio/internal/fetch"
	"papio/internal/job"
	"papio/internal/resolver"
	"papio/internal/resolvers/libkey"
	"papio/internal/work"
)

const (
	libKeyFullText = "https://libkey.io/libraries/1234/articles/987654/full-text-file"
	libKeyDelivery = "https://libkey.io/libraries/1234/10.1002/example/document-delivery-fulfillment"
)

type fakeLibKey struct {
	lookup libkey.Lookup
	asked  []work.Work
	cached bool
}

func (f *fakeLibKey) Resolve(_ context.Context, _ string, w work.Work) libkey.Lookup {
	out := f.lookup
	out.Fresh = !f.cached
	if out.Fresh {
		f.asked = append(f.asked, w)
	}
	f.cached = true
	return out
}

func (f *fakeLibKey) Cached(string, work.Work) (libkey.Lookup, bool) { return f.lookup, f.cached }

type recordedNotice struct {
	doi, pmid string
	natures   []string
}
type fakeNotices struct{ calls []recordedNotice }

func (f *fakeNotices) RecordReportedNotices(_ context.Context, doi, pmid, _ string, natures []string) error {
	f.calls = append(f.calls, recordedNotice{doi, pmid, natures})
	return nil
}

func resolvedLookup(res libkey.InstitutionResolution) *fakeLibKey {
	res.DOI = "10.1002/example"
	return &fakeLibKey{lookup: libkey.Lookup{Outcome: libkey.OutcomeResolved, Resolution: res}}
}

func libKeyOpenCandidate() *resolver.Candidate {
	return &resolver.Candidate{
		Source: config.SourceLibKey, URL: libKeyFullText, Landing: "https://doi.org/10.1002/example",
		Version: resolver.VersionUnknown, AccessBasis: resolver.AccessOpen, ReuseLicense: "unknown",
		ExpectedMIME: "application/pdf", Direct: true, IdentityConfidence: 1,
	}
}

func newLibKeyService(t *testing.T, mode string, router *fakeLibKey) (*Service, *job.Store) {
	t.Helper()
	svc, jobs := newTestService(t)
	svc.Config.AccessMode = mode
	svc.Config.Browser.OpenURLBase = "https://resolver.example.edu/openurl"
	svc.LibKey = router
	svc.Config.Browser.LibKeyMode, svc.Config.Browser.LibKeyLibraryID = config.LibKeyModeAPI, 1234
	svc.Fetch = func(context.Context, resolver.Candidate, string) (fetch.Result, error) {
		t.Fatal("no candidate should be fetched")
		return fetch.Result{}, nil
	}
	svc.Validate = passValidation()
	return svc, jobs
}

func processOne(t *testing.T, svc *Service, jobs *job.Store) *job.Row {
	t.Helper()
	ctx := context.Background()
	id, err := svc.Submit(ctx, doiRequest("wr_libkey_lookup_01"))
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.ClaimNext(ctx, "worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Process(ctx, row); err != nil {
		t.Fatal(err)
	}
	got, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// assertNoArticleID scans everything the job stored for the Third Iron id.
func assertNoArticleID(t *testing.T, jobs *job.Store, jobID string) {
	t.Helper()
	ctx := context.Background()
	events, err := jobs.Events(ctx, jobID)
	if err != nil {
		t.Fatal(err)
	}
	actions, err := jobs.ListOpenHumanActionsForJobs(ctx, []string{jobID})
	if err != nil {
		t.Fatal(err)
	}
	var candidates string
	if err := jobs.S.DB().QueryRowContext(ctx, `
		SELECT COALESCE(group_concat(url_redacted || ' ' || COALESCE(landing_redacted,'') || ' ' || COALESCE(rank_evidence,'')), '')
		FROM candidates WHERE job_id = ?`, jobID).Scan(&candidates); err != nil {
		t.Fatal(err)
	}
	stored, err := json.Marshal([]any{events, actions, candidates})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(stored), "987654") {
		t.Fatalf("a Third Iron article id was stored: %s", stored)
	}
}

func lookupEvents(t *testing.T, jobs *job.Store, jobID string) []map[string]any {
	t.Helper()
	events, err := jobs.Events(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, event := range events {
		if event["kind"] == libKeyLookupEventKind {
			detail, _ := event["detail"].(map[string]any)
			out = append(out, detail)
		}
	}
	return out
}

func TestLibKeyEntitledRouteUsesTheOrdinaryHandoff(t *testing.T) {
	router := resolvedLookup(libkey.InstitutionResolution{
		FullTextRoute:    &libkey.BrowserRoute{URL: libKeyFullText},
		IntegrityNotices: []string{libkey.NoticeRetraction, libkey.NoticeProblematicJournal},
	})
	svc, jobs := newLibKeyService(t, config.ModeDelegated, router)
	notices := &fakeNotices{}
	svc.IntegrityNotices = notices
	row := processOne(t, svc, jobs)
	if row.State != job.StateAwaitingHuman {
		t.Fatalf("state = %s, want the browser handoff: a notice never holds the job", row.State)
	}
	actions, err := jobs.ListOpenHumanActionsForJobs(context.Background(), []string{row.ID})
	if err != nil || len(actions) != 1 || actions[0].Kind != "openurl_handoff" || actions[0].Detail != job.LibKeyHandoffDetail || actions[0].RequiresAuth || actions[0].BlockedBy != "" {
		t.Fatalf("actions = %+v, %v", actions, err)
	}
	if len(router.asked) != 1 {
		t.Fatalf("lookups = %d, want one", len(router.asked))
	}
	events := lookupEvents(t, jobs, row.ID)
	if len(events) != 1 || events[0]["outcome"] != "resolved" || events[0]["full_text"] != true || events[0]["open_access"] != false {
		t.Fatalf("lookup events = %v", events)
	}
	if len(notices.calls) != 1 || notices.calls[0].doi != "10.1002/example" || strings.Join(notices.calls[0].natures, ",") != "retraction,problematic_journal" {
		t.Fatalf("notices = %+v, want both notices", notices.calls)
	}
	assertNoArticleID(t, jobs, row.ID)
}

func TestLibKeyPMIDOnlyNoticeAndWithdrawal(t *testing.T) {
	ctx := context.Background()
	router := &fakeLibKey{lookup: libkey.Lookup{
		Outcome:    libkey.OutcomeResolved,
		Resolution: libkey.InstitutionResolution{PMID: "12345678", IntegrityNotices: []string{libkey.NoticeRetraction}},
	}}
	svc, jobs := newLibKeyService(t, config.ModeAssisted, router)
	notices := &fakeNotices{}
	svc.IntegrityNotices = notices
	req := doiRequest("wr_libkey_pmid_01")
	req.Identifiers.DOI, req.Identifiers.PMID = "", "12345678"
	id, err := svc.Submit(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	svc.lookUpLibKey(ctx, row)
	router.cached = false
	router.lookup.Resolution.DOI = "10.1002/example"
	row.Work.DOI = router.lookup.Resolution.DOI
	router.lookup.Resolution.IntegrityNotices = nil
	svc.lookUpLibKey(ctx, row)
	if len(notices.calls) != 2 || notices.calls[0].pmid != "12345678" || notices.calls[0].doi != "" ||
		strings.Join(notices.calls[0].natures, ",") != libkey.NoticeRetraction ||
		notices.calls[1].pmid != "12345678" || notices.calls[1].doi != "10.1002/example" || len(notices.calls[1].natures) != 0 {
		t.Fatalf("want a retraction and withdrawal for the same PMID, got %+v", notices.calls)
	}
}

func TestLibKeyFailuresKeepTheOpenURLRoute(t *testing.T) {
	for _, outcome := range []libkey.Outcome{libkey.OutcomeNotFound, libkey.OutcomeUnavailable, libkey.OutcomeCredentialRejected, libkey.OutcomeRateLimited, libkey.OutcomeInvalidResponse} {
		t.Run(string(outcome), func(t *testing.T) {
			svc, jobs := newLibKeyService(t, config.ModeAssisted, &fakeLibKey{lookup: libkey.Lookup{Outcome: outcome}})
			notices := &fakeNotices{}
			svc.IntegrityNotices = notices
			row := processOne(t, svc, jobs)
			if row.State != job.StateAwaitingHuman {
				t.Fatalf("state = %s", row.State)
			}
			if events := lookupEvents(t, jobs, row.ID); len(events) != 1 || events[0]["outcome"] != string(outcome) || len(events[0]) != 1 {
				t.Fatalf("lookup events = %v", events)
			}
			if len(notices.calls) != 0 {
				t.Fatal("a failed lookup changed the integrity notices")
			}
		})
	}
}

func TestLibKeyOpenCopyIsFetchedWithoutABrowser(t *testing.T) {
	for _, mode := range []string{config.ModeConservative, config.ModeDelegated} {
		t.Run(mode, func(t *testing.T) {
			svc, jobs := newLibKeyService(t, mode, resolvedLookup(libkey.InstitutionResolution{OpenCandidate: libKeyOpenCandidate()}))
			fetches := 0
			svc.Fetch = fakeDownload(&fetches)
			row := processOne(t, svc, jobs)
			if row.State != job.StateReady || fetches != 1 {
				t.Fatalf("state = %s after %d fetches, want ready", row.State, fetches)
			}
			assertNoArticleID(t, jobs, row.ID)
		})
	}
}

func TestLibKeyIsAskedAfterEveryCandidateFailed(t *testing.T) {
	svc, jobs := newLibKeyService(t, config.ModeDelegated, resolvedLookup(libkey.InstitutionResolution{OpenCandidate: libKeyOpenCandidate()}))
	primary := primaryCandidate()
	svc.Resolvers = []ResolverEntry{{Adapter: &fakeResolver{name: "openalex", cands: []resolver.Candidate{primary}}, Policy: config.Source{Enabled: true}}}
	fetches := 0
	svc.Fetch = failingThen(primary.URL, &fetches)
	if row := processOne(t, svc, jobs); row.State != job.StateReady {
		t.Fatalf("state = %s, want ready from the LibKey copy", row.State)
	}
}

func TestBlockedLibKeyCopyHandsOverTheDOI(t *testing.T) {
	svc, jobs := newLibKeyService(t, config.ModeDelegated, resolvedLookup(libkey.InstitutionResolution{OpenCandidate: libKeyOpenCandidate()}))
	fetches := 0
	svc.Fetch = failingThen(libKeyFullText, &fetches)
	row := processOne(t, svc, jobs)
	actions, err := jobs.ListOpenHumanActionsForJobs(context.Background(), []string{row.ID})
	if err != nil || len(actions) != 1 {
		t.Fatalf("actions = %+v, %v", actions, err)
	}
	if target, ok := OABrowserHandoffURL(actions[0].Detail); !ok || target != "https://doi.org/10.1002/example" {
		t.Fatalf("handoff detail = %q, want the DOI", actions[0].Detail)
	}
	assertNoArticleID(t, jobs, row.ID)
}

func TestLibKeyRespectsTheJobsSourcePolicy(t *testing.T) {
	router := resolvedLookup(libkey.InstitutionResolution{})
	svc, _ := newLibKeyService(t, config.ModeDelegated, router)
	row := &job.Row{Work: work.Work{DOI: "10.1002/example"}, Policy: job.Policy{SourcesDeny: []string{config.SourceLibKey}}}
	svc.lookUpLibKey(context.Background(), row)
	if svc.refreshLibKeyRoute(context.Background(), row) || len(router.asked) != 0 {
		t.Fatal("a job that denies libkey still asked Third Iron")
	}
}

func TestHandoffRepairRenewsALostLibKeyRoute(t *testing.T) {
	router := resolvedLookup(libkey.InstitutionResolution{FullTextRoute: &libkey.BrowserRoute{URL: libKeyFullText}})
	svc, jobs := newLibKeyService(t, config.ModeDelegated, router)
	row := processOne(t, svc, jobs)
	router.cached = false // a daemon restart
	for range 2 {
		if err := svc.HandoffRepairer().RunDue(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(router.asked) != 2 {
		t.Fatalf("lookups = %d, want one more after the restart", len(router.asked))
	}
	if after, err := jobs.Get(context.Background(), row.ID); err != nil || after.State != job.StateAwaitingHuman {
		t.Fatalf("row = %+v, %v; renewing a route must not move the job", after, err)
	}
}

func TestLibKeyDeliveryPrefillOpensTheReportedForm(t *testing.T) {
	for name, test := range map[string]struct {
		kind  string
		route *libkey.DeliveryRoute
		want  string
	}{
		"reported form":             {"libkey", &libkey.DeliveryRoute{URL: libKeyDelivery}, libKeyDelivery},
		"no reported form":          {"libkey", nil, "https://forms.example.edu/ill"},
		"another kind is untouched": {"openurl", &libkey.DeliveryRoute{URL: libKeyDelivery}, "https://forms.example.edu/ill"},
	} {
		t.Run(name, func(t *testing.T) {
			svc, jobs, deliverySvc := newDeliveryTestService(t)
			svc.Delivery = deliverySvc
			svc.LibKey = resolvedLookup(libkey.InstitutionResolution{DeliveryRoute: test.route})
			svc.Config.Browser.DocumentDelivery = &config.DocumentDelivery{Kind: test.kind, BaseURL: "https://forms.example.edu/ill"}
			svc.Resolvers = deliveryTestResolvers()
			ctx := context.Background()
			id, err := svc.Submit(ctx, deliveryWorkRequest("wr_libkey_delivery", "10.1002/example"))
			if err != nil {
				t.Fatal(err)
			}
			row, err := jobs.ClaimNext(ctx, "worker", time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if err := svc.Process(ctx, row); err != nil {
				t.Fatal(err)
			}
			actions, err := jobs.ListOpenHumanActionsForJobs(ctx, []string{id})
			if err != nil || len(actions) != 1 || actions[0].Detail != DeliveryPrefillActionDetail(test.want) {
				t.Fatalf("actions = %+v, %v; want the form %s", actions, err, test.want)
			}
		})
	}
}
