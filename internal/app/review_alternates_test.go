// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package app

import (
	"context"
	"os"
	"testing"
	"time"

	"papio/internal/budget"
	"papio/internal/config"
	"papio/internal/fetch"
	"papio/internal/job"
	"papio/internal/pdf"
	"papio/internal/resolver"
	"papio/internal/resolvers/libkey"
	"papio/internal/work"
)

func TestReviewAlternates(t *testing.T) {
	const (
		direct  = "https://files.example.test/preprint.pdf"
		shared  = "https://files.example.test/abstract"
		other   = "https://journal.example.test/article"
		copyURL = "https://journal.example.test/published.pdf"
	)
	for _, tc := range []struct {
		name        string
		landingPDF  string
		conflicting bool
		volatile    bool
		headers     bool
		timeout     bool
		wantReady   bool
	}{
		{name: "uncertain_then_published", landingPDF: copyURL, wantReady: true},
		{name: "foreign_then_published", conflicting: true, landingPDF: copyURL, wantReady: true},
		{name: "both_foreign", conflicting: true, landingPDF: copyURL},
		{name: "alternate_checker_timeout", landingPDF: copyURL, timeout: true},
		{name: "no_alternative"},
		{name: "points_back", landingPDF: direct},
		{name: "changing_bytes", volatile: true, conflicting: true, wantReady: true},
		{name: "different_request", headers: true, wantReady: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			svc, jobs := newTestService(t)
			for i, source := range []string{"unpaywall", "openalex", "fixture"} {
				c := conclusiveQueueCandidate(direct, 1)
				c.Source, c.Landing, c.Version = source, shared, resolver.VersionPreprint
				if i == 2 {
					c.Landing, c.Version = other, resolver.VersionUnknown
					c.ReuseLicense = "cc-by-4.0"
					if tc.headers {
						c.RequestHeaders = map[string]string{"Accept": "application/pdf"}
					}
				}
				svc.Resolvers = append(svc.Resolvers, ResolverEntry{
					Adapter: &fakeResolver{name: source, cands: []resolver.Candidate{c}},
					Policy:  config.Source{Enabled: true},
				})
			}
			reader := &fakeLandingReader{pdfURLFor: map[string]string{shared: direct, other: tc.landingPDF}}
			svc.LandingReader = reader
			var downloads, validations int
			var files []fetch.Result
			download := fakeDownload(&downloads)
			svc.Fetch = func(ctx context.Context, c resolver.Candidate, path string) (fetch.Result, error) {
				if downloads >= 2 {
					want, license := copyURL, "unknown"
					if tc.volatile || tc.headers {
						want, license = direct, "cc-by-4.0"
					}
					if c.URL != want || c.Source != "fixture" || c.Version != resolver.VersionUnknown ||
						c.ReuseLicense != license || (len(c.RequestHeaders) > 0) != tc.headers {
						t.Fatalf("unexpected alternative: %+v", c)
					}
				}
				if tc.volatile || tc.headers {
					c.URL += c.Source // fakeDownload uses this label as the response body.
				}
				result, err := download(ctx, c, path)
				files = append(files, result)
				return result, err
			}
			svc.Validate = func(ctx context.Context, path, mime string, target work.Work) (pdf.ValidationReport, error) {
				validations++
				report, err := passValidation()(ctx, path, mime, target)
				switch {
				case validations == 3 && tc.timeout:
					return pdf.ValidationReport{Payload: pdf.PayloadReport{OK: true}},
						&pdf.CheckerInfrastructureError{Tool: "checker", Err: context.DeadlineExceeded}
				case validations == 3 && tc.wantReady:
					report.Text.Excerpt = "DOI: " + target.DOI
				case tc.conflicting:
					report.Text.Excerpt = "DOI: 10.9999/foreign"
					report.Identity = pdf.IdentityDecision{Result: pdf.IdentityReject, ForeignDOI: true}
				default:
					report.Identity = pdf.IdentityDecision{Result: pdf.IdentityReview}
				}
				return report, err
			}
			id, err := svc.Submit(ctx, doiRequest("wr_review_alternates"))
			if err != nil {
				t.Fatal(err)
			}
			row, err := jobs.ClaimNext(ctx, "worker", time.Minute)
			if err != nil || row == nil {
				t.Fatalf("claim = %+v, %v", row, err)
			}
			if err := svc.Process(ctx, row); err != nil {
				t.Fatal(err)
			}
			wantDownloads, wantReads := 2, 2
			if tc.landingPDF == copyURL || tc.volatile || tc.headers {
				wantDownloads++
			}
			if tc.volatile || tc.headers {
				wantReads = 0 // The third direct request wins before expansion.
			}
			if downloads != wantDownloads || validations != downloads || reader.calls != wantReads {
				t.Fatalf("downloads=%d validations=%d landing reads=%d; want %d/%d/%d", downloads, validations, reader.calls, wantDownloads, wantDownloads, wantReads)
			}
			got, err := jobs.Get(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			actions, err := jobs.ListHumanActions(ctx, true)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantReady {
				if got.State != job.StateReady || got.ArtifactSHA256 != files[2].SHA256 || len(actions) != 0 {
					t.Fatalf("expected validated alternative; job=%+v actions=%+v", got, actions)
				}
			} else {
				if got.State != job.StateNeedsReview || got.ArtifactSHA256 != "" || len(actions) != 1 ||
					actions[0].Kind != "verify_identity" || actions[0].QuarantinePath != files[0].TempPath ||
					actions[0].QuarantineSHA256 != files[0].SHA256 {
					t.Fatalf("lost original review; job=%+v actions=%+v", got, actions)
				}
				if sum, err := fileSHA256(files[0].TempPath); err != nil || sum != files[0].SHA256 {
					t.Fatalf("retained file digest=%q err=%v", sum, err)
				}
				files = files[1:]
			}
			for _, f := range files {
				if _, err := os.Stat(f.TempPath); !os.IsNotExist(err) {
					t.Fatalf("unexpected quarantine file %s: %v", f.TempPath, err)
				}
			}
		})
	}
}

func TestTemporaryLandingFailureBeforeReviewHops(t *testing.T) {
	for _, tc := range []struct {
		name        string
		review      bool
		sibling     bool
		wantState   string
		wantHops    int
		wantLookups int
	}{
		{"review tries sibling", true, true, job.StateReady, 1, 0},
		{"review tries LibKey after sibling miss", true, false, job.StateReady, 1, 1},
		{"retry precedes both hops without review", false, true, job.StateRetryWait, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := resolvedLookup(libkey.InstitutionResolution{OpenCandidate: libKeyOpenCandidate()})
			svc, jobs := newLibKeyService(t, config.ModeDelegated, router)
			primary := primaryCandidate()
			primary.Landing = "https://publisher.example/article"
			adapter := &fakeSiblingResolver{
				fakeResolver: fakeResolver{name: primary.Source, cands: []resolver.Candidate{primary}},
			}
			if tc.sibling {
				adapter.siblings = []resolver.Candidate{siblingCandidate()}
			}
			svc.Resolvers = []ResolverEntry{{Adapter: adapter, Policy: config.Source{Enabled: true}}}
			reader := &fakeLandingReader{err: &resolver.TemporaryError{
				Err: &fetch.Error{Class: fetch.ClassRetryable, HTTPStatus: 503},
			}}
			svc.LandingReader = reader
			var downloads int
			if tc.review {
				svc.Fetch = fakeDownload(&downloads)
				svc.Validate = func(ctx context.Context, path, mime string, target work.Work) (pdf.ValidationReport, error) {
					report, err := passValidation()(ctx, path, mime, target)
					if downloads == 1 {
						report.Identity = pdf.IdentityDecision{Result: pdf.IdentityReview}
					}
					return report, err
				}
			} else {
				// A missing file permits landing recovery. A blocked request
				// would bypass the landing and never exercise the 503.
				svc.Fetch = func(context.Context, resolver.Candidate, string) (fetch.Result, error) {
					return fetch.Result{}, &fetch.Error{Class: fetch.ClassInvalid, HTTPStatus: 404}
				}
			}
			got := processOne(t, svc, jobs)
			if got.State != tc.wantState || reader.calls != 1 || len(adapter.hopRequests) != tc.wantHops || len(router.asked) != tc.wantLookups {
				t.Fatalf("state=%s landing reads=%d sibling hops=%d LibKey lookups=%d; want %s/1/%d/%d",
					got.State, reader.calls, len(adapter.hopRequests), len(router.asked), tc.wantState, tc.wantHops, tc.wantLookups)
			}
		})
	}
}

func TestReviewAlternateDoesNotInheritPreprintClaims(t *testing.T) {
	svc, jobs := newTestService(t)
	parent := conclusiveQueueCandidate("https://archive.example.test/preprint.pdf", 1)
	parent.Source, parent.Landing = "unpaywall", "https://doi.org/10.1000/example"
	parent.Version, parent.ReuseLicense = resolver.VersionPreprint, "cc-by-4.0"
	svc.Resolvers = []ResolverEntry{{
		Adapter: &fakeResolver{name: parent.Source, cands: []resolver.Candidate{parent}},
		Policy:  config.Source{Enabled: true},
	}}
	const advertised = "https://journal.example.test/paper.pdf"
	svc.LandingReader = &fakeLandingReader{pdfURLFor: map[string]string{parent.Landing: advertised}}
	var downloads int
	svc.Fetch = fakeDownload(&downloads)
	svc.Validate = func(ctx context.Context, path, mime string, target work.Work) (pdf.ValidationReport, error) {
		report, err := passValidation()(ctx, path, mime, target)
		if downloads == 1 {
			report.Text.Excerpt = "DOI: 10.9999/foreign"
			report.Identity = pdf.IdentityDecision{Result: pdf.IdentityReject, ForeignDOI: true}
		}
		return report, err
	}
	got := processOnce(t, svc, jobs, doiRequest("wr_review_alternate_metadata"))
	if got.State != job.StateReady || downloads != 2 {
		t.Fatalf("state=%s downloads=%d; want ready from the advertised PDF", got.State, downloads)
	}
	selected, err := jobs.GetCandidate(t.Context(), got.SelectedCandidateID)
	if err != nil {
		t.Fatal(err)
	}
	if selected.URLRedacted != advertised || selected.Source != parent.Source ||
		selected.Version != resolver.VersionUnknown || selected.ReuseLicense != "unknown" {
		t.Fatalf("advertised PDF has unsupported provenance: %+v", selected)
	}
}

func TestReviewRejectedDownloadKeepsLaterSourceEligible(t *testing.T) {
	svc, jobs := newTestService(t)
	for _, source := range []string{"unpaywall", "openalex", "fixture", "sibling"} {
		c := conclusiveQueueCandidate("https://files.example.test/paper.pdf", 1)
		c.Source = source
		svc.Resolvers = append(svc.Resolvers, ResolverEntry{
			Adapter: &fakeResolver{name: source, cands: []resolver.Candidate{c}},
			Policy:  config.Source{Enabled: true},
		})
	}
	var downloads int
	download := fakeDownload(&downloads)
	svc.Fetch = func(ctx context.Context, c resolver.Candidate, path string) (fetch.Result, error) {
		// The first and third responses match. The second fails validation.
		switch downloads {
		case 1:
			c.URL += "/invalid"
		case 3:
			c.URL += "/published"
		}
		return download(ctx, c, path)
	}
	svc.Validate = func(ctx context.Context, path, mime string, target work.Work) (pdf.ValidationReport, error) {
		report, err := passValidation()(ctx, path, mime, target)
		switch downloads {
		case 1, 3:
			report.Identity = pdf.IdentityDecision{Result: pdf.IdentityReview}
		case 2:
			report.Structural.Valid = false
		}
		return report, err
	}
	got := processOnce(t, svc, jobs, doiRequest("wr_review_rejected_download"))
	if got.State != job.StateReady || downloads != 4 {
		t.Fatalf("state=%s downloads=%d; want ready from the fourth response", got.State, downloads)
	}
}

func TestReviewSharedLandingKeepsEligibleSource(t *testing.T) {
	for _, tc := range []struct {
		name          string
		siblingReview bool
		distinct      bool
	}{
		{name: "sibling_404"},
		{name: "sibling_review", siblingReview: true},
		{name: "distinct_landing_sibling_404", distinct: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, jobs := newTestService(t)
			svc.Budgets = budget.New(jobs.S)
			const landing = "https://journal.example.test/article"
			const advertised = "https://journal.example.test/advertised.pdf"
			first := conclusiveQueueCandidate("https://archive.example.test/first.pdf", 1)
			first.Landing = landing
			sibling := conclusiveQueueCandidate("https://archive.example.test/sibling.pdf", 0.8)
			sibling.Source, sibling.Landing = "sibling", landing
			wantReads := 1
			if tc.distinct {
				sibling.Landing = "https://repository.example.test/article"
				wantReads = 2
			}
			svc.Config.Sources[sibling.Source] = config.Source{Enabled: true}
			for _, c := range []resolver.Candidate{first, sibling} {
				svc.Resolvers = append(svc.Resolvers, ResolverEntry{
					Adapter: &fakeResolver{name: c.Source, cands: []resolver.Candidate{c}},
					Policy:  svc.Config.Sources[c.Source],
				})
			}
			reader := &fakeLandingReader{pdfURLFor: map[string]string{landing: advertised, sibling.Landing: advertised}}
			svc.LandingReader = reader
			var downloads int
			download := fakeDownload(&downloads)
			var winner string
			svc.Fetch = func(ctx context.Context, c resolver.Candidate, path string) (fetch.Result, error) {
				switch c.URL {
				case first.URL:
					if err := svc.Budgets.Defer(ctx, c.Source, svc.Config.Sources[c.Source], time.Now().Add(time.Hour)); err != nil {
						t.Fatal(err)
					}
				case sibling.URL:
					if !tc.siblingReview {
						return fetch.Result{}, &fetch.Error{Class: fetch.ClassInvalid, HTTPStatus: 404}
					}
				case advertised:
					if c.Source != sibling.Source {
						t.Fatalf("download through closed source %s", c.Source)
					}
					winner = path
				default:
					t.Fatalf("unexpected candidate: %+v", c)
				}
				return download(ctx, c, path)
			}
			svc.Validate = func(ctx context.Context, path, mime string, target work.Work) (pdf.ValidationReport, error) {
				report, err := passValidation()(ctx, path, mime, target)
				if path != winner {
					report.Identity = pdf.IdentityDecision{Result: pdf.IdentityReview}
				}
				return report, err
			}
			got := processOnce(t, svc, jobs, doiRequest("wr_review_shared_landing"))
			if got.State != job.StateReady || reader.calls != wantReads || winner == "" {
				t.Fatalf("state=%s reads=%d; want ready via sibling with %d landing reads", got.State, reader.calls, wantReads)
			}
		})
	}
}
