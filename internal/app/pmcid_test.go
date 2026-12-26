// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package app

import (
	"context"
	"errors"
	"strings"
	"testing"

	"papio/internal/fetch"
	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/resolver"
	"papio/internal/work"
)

const (
	pmcidOnly      = "PMC7000001"
	pmcidOnlyPMID  = "42000001"
	pmcidOnlyDOI   = "10.1234/synthetic.0001"
	pmcidOnlyTitle = "Synthetic cohort outcomes under a deterministic fixture protocol"
)

func pmcidRecord(openAccess string) string {
	return `{"hitCount":1,"resultList":{"result":[{"id":"` + pmcidOnlyPMID + `","source":"MED","pmid":"` + pmcidOnlyPMID +
		`","pmcid":"` + pmcidOnly + `","doi":"` + pmcidOnlyDOI + `","title":"` + pmcidOnlyTitle +
		`","authorString":"Example A, Sample B.","pubYear":"2021","isOpenAccess":"` + openAccess + `","hasPDF":"Y","license":"cc by"}]}}`
}

func pmcidRequest(id string) protocol.WorkRequest {
	return protocol.WorkRequest{
		SchemaVersion: protocol.WorkRequestSchemaVersion, RequestID: id,
		Identifiers: &protocol.Identifiers{PMCID: pmcidOnly}, DesiredVersion: "any",
	}
}

func pmcidArticle(title string) string {
	return title + "\nAlice Example, Bob Sample\n\nAbstract\n" + strings.Repeat("The synthetic cohort is described below. ", 40)
}

// The point of the identifier: an open-access PMC article is fetched and
// validated by the daemon, with no browser step.
func TestPMCIDOnlyOpenAccessWorkIsReadyWithoutABrowser(t *testing.T) {
	svc, jobs, queries := europePMCService(t, pmcidRecord("Y"))
	var fetched []string
	fetches := 0
	download := fakeDownload(&fetches)
	svc.Fetch = func(ctx context.Context, c resolver.Candidate, path string) (fetch.Result, error) {
		fetched = append(fetched, c.URL)
		return download(ctx, c, path)
	}
	var target work.Work
	svc.Validate = bookValidator(pmcidArticle(pmcidOnlyTitle), &target)

	got := processOnce(t, svc, jobs, pmcidRequest("wr_pmcid_ready"))
	if got.State != job.StateReady {
		t.Fatalf("state = %q (reason %q), want ready", got.State, got.TerminalReason)
	}
	if len(fetched) != 1 || fetched[0] != "https://europepmc.org/api/getPdf?pmcid="+pmcidOnly {
		t.Fatalf("fetched = %q, want Europe PMC's own PDF endpoint once", fetched)
	}
	if got.Work.PMCID != pmcidOnly || got.Work.DOI != pmcidOnlyDOI || got.Work.PMID != pmcidOnlyPMID {
		t.Fatalf("work = %+v, want the PMCID beside its own record's DOI and PMID", got.Work)
	}
	if target.DOI != "" || target.Title != pmcidOnlyTitle {
		t.Fatalf("validation target = %+v, want the record's title and no adopted DOI", target)
	}
	if q := queries(); len(q) == 0 || q[0] != "PMCID:"+pmcidOnly {
		t.Fatalf("queries = %q, want the PMCID lookup first", q)
	}
	actions, err := jobs.ListOpenHumanActionsForJobs(context.Background(), []string{got.ID})
	if err != nil || len(actions) != 0 {
		t.Fatalf("open actions = %+v, %v; want none", actions, err)
	}
	anchor, err := jobs.SubmittedIdentity(context.Background(), got.ID)
	if err != nil || anchor.Work.PMCID != pmcidOnly || anchor.Work.DOI != "" {
		t.Fatalf("anchor = %+v, %v; want the submitted PMCID only", anchor.Work, err)
	}
}

// Bytes that are a different paper must not pass on the strength of the PMCID.
func TestPMCIDDoesNotLoosenIdentityValidation(t *testing.T) {
	svc, jobs, _ := europePMCService(t, pmcidRecord("Y"))
	var target work.Work
	svc.Validate = bookValidator(pmcidArticle("An unrelated treatise about migratory waterfowl navigation"), &target)
	if got := processOnce(t, svc, jobs, pmcidRequest("wr_pmcid_wrong_bytes")); got.State == job.StateReady {
		t.Fatal("a file that does not print the record's title reached ready")
	}
}

// A free-to-read article outside the open-access subset is not fetched; it
// takes the ordinary browser route with the DOI of its own record.
func TestPMCIDOutsideOpenAccessSubsetKeepsTheBrowserRoute(t *testing.T) {
	svc, jobs, _ := europePMCService(t, pmcidRecord("N"))
	fetches := 0
	svc.Fetch = fakeDownload(&fetches)
	got := processOnce(t, svc, jobs, pmcidRequest("wr_pmcid_not_oa"))
	if got.State != job.StateAwaitingHuman || fetches != 0 {
		t.Fatalf("state = %q, fetches = %d; want awaiting_human and no fetch", got.State, fetches)
	}
	if rftID := handoffRFTID(t, svc, jobs, got); rftID != "info:doi/"+pmcidOnlyDOI {
		t.Fatalf("handoff rft_id = %q, want the adopted DOI", rftID)
	}
}

// An OpenURL cannot carry a PMCID, so a work no record explains must end
// rather than open an empty institutional sign-in.
func TestUnknownPMCIDIsNotAnInstitutionalHandoff(t *testing.T) {
	svc, jobs, _ := europePMCService(t, `{"hitCount":0,"resultList":{"result":[]}}`)
	got := processOnce(t, svc, jobs, pmcidRequest("wr_pmcid_unknown"))
	if got.State != job.StateUnavailable || got.TerminalReason != string(job.TerminalReasonNoIdentifier) {
		t.Fatalf("state = %q reason = %q, want unavailable/no_identifier", got.State, got.TerminalReason)
	}
}

func TestPMCIDJobsConvergeAndSurviveRecheck(t *testing.T) {
	svc, jobs := exhaustionService(t)
	ctx := context.Background()
	first, err := svc.Submit(ctx, pmcidRequest("wr_pmcid_first"))
	if err != nil {
		t.Fatal(err)
	}
	lower := pmcidRequest("wr_pmcid_second")
	second, err := svc.Submit(ctx, lower)
	if err != nil || second != first {
		t.Fatalf("second submit = %q, %v; want the live job %q", second, err, first)
	}
	row, err := jobs.Get(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	if ids := unavailableWorkRequest(row).Identifiers; ids == nil || ids.PMCID != pmcidOnly {
		t.Fatalf("recheck identifiers = %+v, want the PMCID kept", ids)
	}
}

// A caller can put paper B's PMCID beside paper A's DOI. A later request for B
// by PMCID must not be answered with A's job; a PMCID whose record names the
// same DOI does name the job.
func TestOnlyAConfirmedPMCIDJoinsAJobSubmittedWithADOI(t *testing.T) {
	for _, test := range []struct {
		name, doi string
		joins     bool
	}{
		{"the record names another DOI", "10.1234/another.paper", false},
		{"the record names the same DOI", pmcidOnlyDOI, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			svc, jobs, _ := europePMCService(t, pmcidRecord("Y"))
			// A download that fails for now keeps the first job live.
			svc.Fetch = func(context.Context, resolver.Candidate, string) (fetch.Result, error) {
				return fetch.Result{}, &resolver.TemporaryError{Err: errors.New("synthetic outage")}
			}
			request := pmcidRequest("wr_pmcid_beside_doi")
			request.Identifiers.DOI = test.doi
			first := processOnce(t, svc, jobs, request)
			if job.Terminal(first.State) {
				t.Fatalf("first job = %q, want it live", first.State)
			}
			second, err := svc.Submit(context.Background(), pmcidRequest("wr_pmcid_alone"))
			if err != nil {
				t.Fatal(err)
			}
			if (second == first.ID) != test.joins {
				t.Fatalf("joined = %t, want %t", second == first.ID, test.joins)
			}
		})
	}
}
