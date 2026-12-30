// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"papio/internal/artifact"
	"papio/internal/config"
	"papio/internal/fetch"
	"papio/internal/job"
	"papio/internal/pdf"
	"papio/internal/resolver"
	"papio/internal/store"
	"papio/internal/work"
)

// exhaustingService returns a service whose single direct candidate always fails
// with an invalid-payload fetch error, so processing reaches the
// candidates_exhausted boundary.
func exhaustingService(t *testing.T, mode, openURLBase string) (*Service, *job.Store) {
	t.Helper()
	svc, jobs := newTestService(t)
	svc.Config.AccessMode = mode
	svc.Config.Browser.OpenURLBase = openURLBase
	adapter := &fakeResolver{name: "fixture", cands: []resolver.Candidate{{
		Source: "fixture", URL: "https://example.test/paper.pdf",
		ResolvedWork: work.Work{DOI: "10.1002/example"},
		Version:      resolver.VersionPublished, AccessBasis: resolver.AccessOpen, ReuseLicense: "unknown",
		ExpectedMIME: "application/pdf", Direct: true, IdentityConfidence: 1,
	}}}
	svc.Resolvers = []ResolverEntry{{Adapter: adapter, Policy: config.Source{Enabled: true}}}
	svc.Fetch = func(context.Context, resolver.Candidate, string) (fetch.Result, error) {
		return fetch.Result{}, &fetch.Error{Class: fetch.ClassInvalid, Msg: "wrong payload"}
	}
	svc.Validate = passValidation()
	return svc, jobs
}

func processToEnd(t *testing.T, svc *Service, jobs *job.Store, reqID string) *job.Row {
	t.Helper()
	ctx := context.Background()
	id, err := svc.Submit(ctx, doiRequest(reqID))
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.ClaimNext(ctx, "worker", time.Minute)
	if err != nil || row == nil {
		t.Fatalf("claim = %+v, %v", row, err)
	}
	if err := svc.Process(ctx, row); err != nil {
		t.Fatalf("process: %v", err)
	}
	out, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func openActionKinds(t *testing.T, jobs *job.Store, jobID string) map[string]bool {
	t.Helper()
	actions, err := jobs.ListHumanActions(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]bool{}
	for _, a := range actions {
		if a.JobID == jobID {
			kinds[a.Kind] = true
		}
	}
	return kinds
}

func TestExhaustedCandidatesRouteToInstitutionalHandoff(t *testing.T) {
	for _, mode := range []string{config.ModeAssisted, config.ModeDelegated} {
		t.Run(mode, func(t *testing.T) {
			svc, jobs := exhaustingService(t, mode, "https://openurl.example.edu/resolve")
			row := processToEnd(t, svc, jobs, "wr_handoff_"+mode)
			if row.State != job.StateAwaitingHuman {
				t.Fatalf("state = %s, want awaiting_human", row.State)
			}
			actions, err := jobs.ListHumanActions(context.Background(), true)
			if err != nil {
				t.Fatal(err)
			}
			for _, action := range actions {
				if action.JobID == row.ID && action.Kind == "openurl_handoff" {
					if !action.RequiresAuth || action.BlockedBy != "paywall" {
						t.Fatalf("handoff access = requires_auth %t, blocked_by %q, want true/paywall", action.RequiresAuth, action.BlockedBy)
					}
					return
				}
			}
			t.Fatal("missing institutional handoff")
		})
	}
}

// publicHostResolver answers every host with one public address, so the real
// downloader's destination policy admits a fixture host. The transport below
// never dials it.
type publicHostResolver struct{}

func (publicHostResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
}

// handlerTransport serves every request from an in-process handler.
type handlerTransport struct{ handler http.Handler }

func (t handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	t.handler.ServeHTTP(recorder, r)
	return recorder.Result(), nil
}

func TestBotBlockedOACandidateRoutesToBrowserHandoff(t *testing.T) {
	const oaURL = "https://oa.example.org/articles/blocked-paper.pdf"
	// An AWS WAF challenge answers 202 with an empty body. A gold open-access
	// paper's repository copy answered exactly that on 2026-09-24, papio called
	// the candidate invalid, and the paper went to the institution's resolver,
	// which it never needed. This case runs the production downloader.
	wafChallenge, err := fetch.New(fetch.DefaultPolicy(), publicHostResolver{}, handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=UTF-8")
		w.Header().Set("X-Amzn-Waf-Action", "challenge")
		w.WriteHeader(http.StatusAccepted)
	})})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		fetch FetchFunc
	}{
		{"forbidden", func(context.Context, resolver.Candidate, string) (fetch.Result, error) {
			return fetch.Result{}, &fetch.Error{Class: fetch.ClassInvalid, HTTPStatus: 403, Msg: "permanent HTTP response"}
		}},
		{"aws waf challenge", func(ctx context.Context, candidate resolver.Candidate, path string) (fetch.Result, error) {
			return wafChallenge.DownloadWithHeaders(ctx, candidate.URL, candidate.RequestHeaders, path)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, jobs := newTestService(t)
			svc.Config.AccessMode = config.ModeDelegated
			svc.Config.Browser.OpenURLBase = "https://openurl.example.edu/resolve"
			svc.Resolvers = []ResolverEntry{{
				Adapter: &fakeResolver{name: "openalex", cands: []resolver.Candidate{{
					Source: "openalex", URL: oaURL, ResolvedWork: work.Work{DOI: "10.1002/example"},
					Version: resolver.VersionPublished, AccessBasis: resolver.AccessOpen, ReuseLicense: "unknown",
					ExpectedMIME: "application/pdf", Direct: true, IdentityConfidence: 1,
				}}},
				Policy: config.Source{Enabled: true},
			}}
			svc.Fetch = tc.fetch
			svc.Validate = passValidation()

			row := processToEnd(t, svc, jobs, "wr_oa_bot_block")
			if row.State != job.StateAwaitingHuman {
				t.Fatalf("state = %s, want awaiting_human", row.State)
			}
			actions, err := jobs.ListHumanActions(context.Background(), true)
			if err != nil {
				t.Fatal(err)
			}
			for _, action := range actions {
				if action.JobID == row.ID && action.Kind == "openurl_handoff" {
					if action.Detail != OABrowserHandoffActionDetail(oaURL) {
						t.Fatalf("handoff detail = %q, want OA browser marker and URL", action.Detail)
					}
					if action.RequiresAuth || action.BlockedBy != "anti_bot" {
						t.Fatalf("handoff access = requires_auth %t, blocked_by %q, want false/anti_bot", action.RequiresAuth, action.BlockedBy)
					}
					return
				}
			}
			t.Fatal("missing OA browser handoff")
		})
	}
}

func TestForbiddenNonOACandidateKeepsInstitutionalHandoff(t *testing.T) {
	svc, jobs := newTestService(t)
	svc.Config.AccessMode = config.ModeDelegated
	svc.Config.Browser.OpenURLBase = "https://openurl.example.edu/resolve"
	svc.Resolvers = []ResolverEntry{{
		Adapter: &fakeResolver{name: "licensed", cands: []resolver.Candidate{{
			Source: "licensed", URL: "https://licensed.example.org/paper.pdf",
			ResolvedWork: work.Work{DOI: "10.1002/example"},
			Version:      resolver.VersionPublished, AccessBasis: resolver.AccessLicensedAPI, ReuseLicense: "unknown",
			ExpectedMIME: "application/pdf", Direct: true, IdentityConfidence: 1,
		}}},
		Policy: config.Source{Enabled: true},
	}}
	svc.Fetch = func(context.Context, resolver.Candidate, string) (fetch.Result, error) {
		return fetch.Result{}, &fetch.Error{Class: fetch.ClassInvalid, HTTPStatus: 403, Msg: "permanent HTTP response"}
	}
	svc.Validate = passValidation()

	row := processToEnd(t, svc, jobs, "wr_non_oa_forbidden")
	actions, err := jobs.ListHumanActions(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range actions {
		if action.JobID == row.ID && action.Kind == "openurl_handoff" {
			if action.Detail != InstitutionalOpenURLHandoffDetail {
				t.Fatalf("handoff detail = %q, want institutional marker", action.Detail)
			}
			if !action.RequiresAuth || action.BlockedBy != "paywall" {
				t.Fatalf("handoff access = requires_auth %t, blocked_by %q, want true/paywall", action.RequiresAuth, action.BlockedBy)
			}
			return
		}
	}
	t.Fatal("missing institutional handoff")
}

func TestExhaustedCandidatesConservativeRecordsActionButStaysUnavailable(t *testing.T) {
	svc, jobs := exhaustingService(t, config.ModeConservative, "https://openurl.example.edu/resolve")
	row := processToEnd(t, svc, jobs, "wr_conservative")
	if row.State != job.StateUnavailable {
		t.Fatalf("state = %s, want unavailable", row.State)
	}
	kinds := openActionKinds(t, jobs, row.ID)
	if !kinds["openurl_available"] {
		t.Fatal("conservative did not record an openurl_available action")
	}
	if kinds["openurl_handoff"] {
		t.Fatal("conservative must not open a handoff")
	}
}

// TestPerRequestAccessModeOverrideGovernsTheHandoffDecision pins the fix for a
// defect where access_mode_override was validated, snapshotted into
// job.Policy.AccessMode, and printed by status/diagnose while
// exhaustedCandidates read the daemon-wide s.Config.AccessMode instead. The
// override therefore looked like it worked and reported that it worked while
// changing nothing.
// Both directions are asserted deliberately, and they assert different things.
// Narrowing must take effect; widening must not. Checking only one direction
// would pass against a build that simply hardcoded that answer, which is how
// the original defect hid.
func TestPerRequestAccessModeOverrideGovernsTheHandoffDecision(t *testing.T) {
	const base = "https://openurl.example.edu/resolve"
	for _, tc := range []struct {
		name       string
		configMode string
		override   string
		wantMode   string
		wantState  string
		wantKind   string
		denyKind   string
	}{
		{
			name:       "conservative override narrows a delegated daemon and opens no handoff",
			configMode: config.ModeDelegated,
			override:   config.ModeConservative,
			wantMode:   config.ModeConservative,
			wantState:  job.StateUnavailable,
			wantKind:   "openurl_available",
			denyKind:   "openurl_handoff",
		},
		{
			// The daemon-wide mode is a ceiling, not a default: a submitter
			// cannot raise automation above what the operator configured.
			name:       "delegated override cannot widen a conservative daemon",
			configMode: config.ModeConservative,
			override:   config.ModeDelegated,
			wantMode:   config.ModeConservative,
			wantState:  job.StateUnavailable,
			wantKind:   "openurl_available",
			denyKind:   "openurl_handoff",
		},
		{
			name:       "assisted override narrows a delegated daemon and still hands off",
			configMode: config.ModeDelegated,
			override:   config.ModeAssisted,
			wantMode:   config.ModeAssisted,
			wantState:  job.StateAwaitingHuman,
			wantKind:   "openurl_handoff",
			denyKind:   "openurl_available",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, jobs := exhaustingService(t, tc.configMode, base)
			request := doiRequest("wr_override_gate")
			request.AccessModeOverride = tc.override

			ctx := context.Background()
			id, err := svc.Submit(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			row, err := jobs.ClaimNext(ctx, "worker", time.Minute)
			if err != nil || row == nil {
				t.Fatalf("claim = %+v, %v", row, err)
			}
			// The snapshot is the input the decision path must consult, and it
			// records the clamped mode rather than the requested one, so
			// diagnose never reports an override the daemon declined to honour.
			if row.Policy.AccessMode != tc.wantMode {
				t.Fatalf("policy snapshot = %q, want %q", row.Policy.AccessMode, tc.wantMode)
			}
			if err := svc.Process(ctx, row); err != nil {
				t.Fatalf("process: %v", err)
			}
			out, err := jobs.Get(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if out.State != tc.wantState {
				t.Fatalf("state = %s, want %s; the daemon-wide %s mode governed instead of the override",
					out.State, tc.wantState, tc.configMode)
			}
			kinds := openActionKinds(t, jobs, id)
			if !kinds[tc.wantKind] {
				t.Fatalf("open actions = %v, want %s", kinds, tc.wantKind)
			}
			if kinds[tc.denyKind] {
				t.Fatalf("open actions = %v, must not contain %s", kinds, tc.denyKind)
			}
		})
	}
}

func TestExhaustedCandidatesWithoutOpenURLBaseStaysUnavailable(t *testing.T) {
	svc, jobs := exhaustingService(t, config.ModeDelegated, "")
	row := processToEnd(t, svc, jobs, "wr_nobase")
	if row.State != job.StateUnavailable {
		t.Fatalf("state = %s, want unavailable", row.State)
	}
	if len(openActionKinds(t, jobs, row.ID)) != 0 {
		t.Fatal("no OpenURL base configured; no institutional action expected")
	}
}

func parkAwaitingHuman(t *testing.T, jobs *job.Store, reqID string) string {
	t.Helper()
	ctx := context.Background()
	id, err := jobs.CreateRequest(ctx, reqID, work.Work{DOI: "10.1002/example"}, "", "", job.Policy{AccessMode: config.ModeDelegated, DesiredVersion: "any", FetchMaxBytes: 1 << 20}, nil, job.PrincipalUnknown)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range [][2]string{
		{job.StateQueued, job.StateResolving},
		{job.StateResolving, job.StateFetching},
		{job.StateFetching, job.StateAwaitingHuman},
	} {
		if err := jobs.Transition(ctx, id, step[0], step[1], nil); err != nil {
			t.Fatal(err)
		}
	}
	// New adoption fence requires StateAwaitingHuman + at least one open human
	// action. Every legitimate test job parked here is awaiting a manual download.
	if _, err := jobs.OpenHumanAction(ctx, id, job.CandidateEligibleKind, "please download the paper", job.Access(false, "")); err != nil {
		t.Fatal(err)
	}
	return id
}

// An agent that clicks the single PDF link on a page with no DOI claim hands
// papio bytes whose identity must be judged in full: a download of a
// different paper must never become ready. The adopted file's printed DOI
// contradicts the job's, so the job parks for a human identity check.
func TestAdoptDownloadOfWrongPaperStaysNotReady(t *testing.T) {
	svc, jobs := newTestService(t)
	excerpt := "DOI: 10.9999/other-paper\nSome unrelated title and content\n"
	svc.Validate = func(_ context.Context, _, _ string, target work.Work) (pdf.ValidationReport, error) {
		return pdf.ValidationReport{
			Payload:    pdf.PayloadReport{OK: true},
			Structural: pdf.StructuralReport{Valid: true, Pages: 8},
			Text:       pdf.TextReport{Chars: int64(len(excerpt)), Excerpt: excerpt},
			Identity:   pdf.MatchIdentity(excerpt, target),
		}, nil
	}
	ctx := context.Background()
	id := parkAwaitingHuman(t, jobs, "wr_adopt_wrong_paper")
	row, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got := pdf.MatchIdentity(excerpt, row.Work); got.Result == pdf.IdentityPass {
		t.Fatalf("fixture accepted as the requested work: %v", got.Evidence)
	}
	dir := filepath.Join(svc.Config.EffectiveAdoptionRoot(), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "agent-single-link.pdf")
	if err := os.WriteFile(path, pdfBytes("agent acquired wrong paper"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := svc.AdoptDownload(ctx, id, path); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	after, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if after.State == job.StateReady || after.ArtifactSHA256 != "" {
		t.Fatalf("wrong paper adopted as ready: state=%s artifact=%s", after.State, after.ArtifactSHA256)
	}
	if after.State != job.StateNeedsReview {
		t.Fatalf("rejected adoption state = %s, want needs_review", after.State)
	}
	actions, err := jobs.ListHumanActions(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range actions {
		if action.JobID == id && action.Kind == "verify_identity" && action.Status == "open" {
			return
		}
	}
	t.Fatal("missing verify_identity action for the contradicted download")
}

// Same protection one layer down: the bytes print no DOI at all but a
// wholly different title, so the identity rules reject them outright and the
// job re-parks for a different file instead of fetching forever.
func TestAdoptDownloadOfUntitledWrongPaperReparksForAnotherFile(t *testing.T) {
	svc, jobs := newTestService(t)
	excerpt := "Methods for Cultivating Greenhouse Tomatoes\nby Robert Smith\n2021\n"
	svc.Validate = func(_ context.Context, _, _ string, target work.Work) (pdf.ValidationReport, error) {
		return pdf.ValidationReport{
			Payload:    pdf.PayloadReport{OK: true},
			Structural: pdf.StructuralReport{Valid: true, Pages: 8},
			Text:       pdf.TextReport{Chars: int64(len(excerpt)), Excerpt: excerpt},
			Identity:   pdf.MatchIdentity(excerpt, target),
		}, nil
	}
	ctx := context.Background()
	id := parkAwaitingHuman(t, jobs, "wr_adopt_untitled_wrong_paper")
	row, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.EnrichWorkRequestMetadata(ctx, row.WorkRequestID,
		"SUVA: A Probabilistic Framework for Auditing LLMs with an Application to Social Preferences",
		[]string{"Yan Leng", "Yuan Yuan"}, 2026); err != nil {
		t.Fatal(err)
	}
	row, err = jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got := pdf.MatchIdentity(excerpt, row.Work); got.Result != pdf.IdentityReject {
		t.Fatalf("fixture is not a hard reject: %+v", got)
	}
	dir := filepath.Join(svc.Config.EffectiveAdoptionRoot(), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "agent-single-link.pdf")
	if err := os.WriteFile(path, pdfBytes("agent acquired wrong paper"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := svc.AdoptDownload(ctx, id, path); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	after, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if after.State == job.StateReady || after.ArtifactSHA256 != "" {
		t.Fatalf("wrong paper adopted as ready: state=%s artifact=%s", after.State, after.ArtifactSHA256)
	}
	if after.State != job.StateAwaitingHuman {
		t.Fatalf("rejected adoption state = %s, want awaiting_human", after.State)
	}
	actions, err := jobs.ListHumanActions(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range actions {
		if action.JobID == id && action.Kind == "manual_download" && action.Status == "open" {
			if got := actionDiagnosis(t, jobs, action.ID); got != job.DiagnosisReasonAdoptedPDFInvalid {
				t.Fatalf("diagnosis = %q, want %q", got, job.DiagnosisReasonAdoptedPDFInvalid)
			}
			return
		}
	}
	t.Fatal("missing replacement manual_download action")
}

func TestAdoptDownloadRecoversIdentityOrKeepsNativeReview(t *testing.T) {
	target, native, image := browserIdentityFixture(t)
	for _, tc := range []struct {
		name   string
		prefix string
		image  string
		ready  bool
	}{
		{name: "matching page", image: image, ready: true},
		{name: "image contradicts text", image: "Correction to:\n" + image},
		{name: "unreadable image"},
		{name: "foreign preprint", prefix: "DOI: 10.9999/preprint\n", image: image},
		{name: "correction and target", prefix: "Correction to:\nDOI: 10.9999/correction\nDOI: " + target.DOI + "\n", image: image},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			svc, jobs := newTestService(t)
			browserIdentityTools(t, tc.image)
			req := submitDedupRequest("wr_adopt_layout")
			req.Identifiers.DOI = target.DOI
			req.Title, req.Authors, req.Year = target.Title, target.Authors, target.Year
			id, err := svc.Submit(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(svc.Config.EffectiveAdoptionRoot(), id)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			body := pdfBytes("two columns")
			path := filepath.Join(dir, "paper.pdf")
			if err := os.WriteFile(path, body, 0o600); err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(body)
			digest := hex.EncodeToString(sum[:])
			report := native
			report.Text.Excerpt = tc.prefix + native.Text.Excerpt
			report.Text.Chars += int64(len(tc.prefix))
			report.Identity = pdf.MatchIdentity(report.Text.Excerpt, target)
			svc.Validate = func(context.Context, string, string, work.Work) (pdf.ValidationReport, error) {
				return report, nil
			}
			candidate, err := svc.AdoptDownloadCandidate(ctx, id, path)
			if err != nil {
				t.Fatal(err)
			}
			row, err := jobs.Get(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			records, err := jobs.ValidationReports(ctx, id)
			if err != nil || len(records) != 1 || records[0].SHA256 != digest || records[0].CandidateID != candidate {
				t.Fatalf("validation lost browser provenance: %+v, %v", records, err)
			}
			actions, _, err := jobs.ReviewActions(ctx, true, "", 10, 0)
			if err != nil {
				t.Fatal(err)
			}
			if tc.ready {
				if row.State != job.StateReady || row.ArtifactSHA256 != digest || row.SelectedCandidateID != candidate ||
					len(actions) != 0 || records[0].Outcome != validationPass {
					t.Fatalf("recovery = %+v, actions = %+v, reports = %+v", row, actions, records)
				}
				art, err := jobs.GetArtifact(ctx, digest)
				if err != nil || art == nil || !art.OCRUsed || art.IdentityResult != pdf.IdentityPass {
					t.Fatalf("artifact = %+v, %v; want an automatic OCR pass", art, err)
				}
				if err := svc.Artifacts.Verify(digest); err != nil {
					t.Fatal(err)
				}
				return
			}
			veto := pdf.CheckConclusiveIdentity(report.Text.Excerpt, []string{target.DOI})
			wantOutcome := validationIdentityReview
			if veto.Blocks() {
				wantOutcome = validationConclusiveDOI
			}
			if row.State != job.StateNeedsReview || row.ArtifactSHA256 != "" || len(actions) != 1 || records[0].Outcome != wantOutcome {
				t.Fatalf("failed recovery = %+v, actions = %+v, reports = %+v", row, actions, records)
			}
			action := actions[0].Action
			got, err := fileSHA256(action.QuarantinePath)
			if err != nil || got != digest || action.QuarantineSHA256 != digest || action.CandidateID != candidate || action.Kind != "verify_identity" {
				t.Fatalf("review lost original bytes: %+v, digest = %q, %v", action, got, err)
			}
			evidence := actions[0].ReviewEvidence
			if evidence == nil || *evidence != *pdf.ReviewEvidence(target, report, veto) {
				t.Fatalf("review describes the failed alternate instead of the native page: %+v", evidence)
			}
		})
	}
}

func TestAdoptDownloadRejectsPathOutsideAdoptionRoot(t *testing.T) {
	svc, jobs := newTestService(t)
	svc.Validate = passValidation()
	id := parkAwaitingHuman(t, jobs, "wr_escape")
	// The adoption root must exist for the confinement check to resolve it.
	if err := os.MkdirAll(filepath.Join(svc.Config.EffectiveAdoptionRoot(), id), 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "evil.pdf")
	if err := os.WriteFile(outside, []byte("%PDF-1.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := svc.AdoptDownload(context.Background(), id, outside); err == nil {
		t.Fatal("expected rejection of a path outside the adoption root")
	}
	row, _ := jobs.Get(context.Background(), id)
	if row.State != job.StateAwaitingHuman {
		t.Fatalf("job disturbed by rejected adoption: %s", row.State)
	}
}

func TestAdoptDownloadValidatesAndPromotes(t *testing.T) {
	svc, jobs := newTestService(t)
	svc.Validate = passValidation()
	id := parkAwaitingHuman(t, jobs, "wr_adopt_ok")
	dir := filepath.Join(svc.Config.EffectiveAdoptionRoot(), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	pdf := filepath.Join(dir, "paper.pdf")
	if err := os.WriteFile(pdf, pdfBytes("adopted"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := svc.AdoptDownload(context.Background(), id, pdf); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	row, _ := jobs.Get(context.Background(), id)
	if row.State != job.StateReady || row.ArtifactSHA256 == "" {
		t.Fatalf("adopted job = %+v", row)
	}
	if err := svc.Artifacts.Verify(row.ArtifactSHA256); err != nil {
		t.Fatalf("artifact verify: %v", err)
	}
	edge, err := jobs.HasPublicationEdge(context.Background(), id, row.ArtifactSHA256, job.PublicationRoleMain)
	if err != nil || !edge {
		t.Fatalf("main publication edge = %v, %v; want true, nil", edge, err)
	}
	prepared, err := jobs.PreparedPublications(context.Background(), id)
	if err != nil || len(prepared) != 0 {
		t.Fatalf("prepared publications after adoption = %+v, %v; want none", prepared, err)
	}
}

func TestAdoptDownloadResolvesSatisfiedHandoffActions(t *testing.T) {
	svc, jobs := newTestService(t)
	svc.Validate = func(context.Context, string, string, work.Work) (pdf.ValidationReport, error) {
		return pdf.ValidationReport{
			Payload:    pdf.PayloadReport{OK: true},
			Structural: pdf.StructuralReport{Valid: true, Pages: 2},
			Text:       pdf.TextReport{Chars: 2000},
			Identity:   pdf.IdentityDecision{Result: pdf.IdentityReview},
		}, nil
	}
	ctx := context.Background()
	id := parkAwaitingHuman(t, jobs, "wr_adopt_resolves_handoff")
	handoffID, err := jobs.OpenHumanAction(ctx, id, "openurl_handoff", "institutional handoff", job.Access(false, ""))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(svc.Config.EffectiveAdoptionRoot(), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "paper.pdf")
	if err := os.WriteFile(path, pdfBytes("handoff satisfied"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := svc.AdoptDownload(ctx, id, path); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	row, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if row.State != job.StateNeedsReview {
		t.Fatalf("adopted job state = %s, want needs_review", row.State)
	}
	actions, err := jobs.ListHumanActions(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	var handoff, review *job.HumanAction
	for i := range actions {
		action := &actions[i]
		if action.JobID != id {
			continue
		}
		switch action.ID {
		case handoffID:
			handoff = action
		default:
			if action.Kind == "verify_identity" {
				review = action
			}
		}
	}
	if handoff == nil || handoff.Status != "resolved" {
		t.Fatalf("handoff action = %+v, want resolved", handoff)
	}
	if review == nil || review.Status != "open" {
		t.Fatalf("verify_identity action = %+v, want open", review)
	}
}

func TestAdoptDownloadValidationFailurePreservesHandoffAccess(t *testing.T) {
	svc, jobs := newTestService(t)
	svc.Validate = func(context.Context, string, string, work.Work) (pdf.ValidationReport, error) {
		return pdf.ValidationReport{
			Payload:    pdf.PayloadReport{OK: true},
			Structural: pdf.StructuralReport{Valid: true, Pages: 2},
			Text:       pdf.TextReport{Chars: 2000},
			Identity:   pdf.IdentityDecision{Result: pdf.IdentityReject},
		}, nil
	}
	ctx := context.Background()
	id := parkAwaitingHuman(t, jobs, "wr_adopt_reject_access")
	if _, err := jobs.OpenHumanAction(ctx, id, "openurl_handoff", InstitutionalOpenURLHandoffDetail,
		job.Access(true, "paywall")); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(svc.Config.EffectiveAdoptionRoot(), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "paper.pdf")
	if err := os.WriteFile(path, pdfBytes("rejected"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := svc.AdoptDownload(ctx, id, path); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	actions, err := jobs.ListHumanActions(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range actions {
		if action.JobID == id && action.Kind == "manual_download" {
			if !action.RequiresAuth || action.BlockedBy != "paywall" {
				t.Fatalf("replacement access = requires_auth %t, blocked_by %q, want true/paywall", action.RequiresAuth, action.BlockedBy)
			}
			// The row must say WHY it exists, durably. Without it the inbox
			// tells the researcher to "download the PDF" when the real ask is
			// to replace the one papio already rejected.
			if got := actionDiagnosis(t, jobs, action.ID); got != job.DiagnosisReasonAdoptedPDFInvalid {
				t.Fatalf("diagnosis = %q, want %q", got, job.DiagnosisReasonAdoptedPDFInvalid)
			}
			return
		}
	}
	t.Fatal("missing replacement manual_download action")
}

// actionDiagnosis reads the durable human_actions.diagnosis column. It is read
// directly rather than through job.HumanAction because the column has exactly
// one consumer — the triage family projection — and a struct field with no
// production reader would be dead weight on every action query.
func actionDiagnosis(t *testing.T, jobs *job.Store, actionID int64) string {
	t.Helper()
	var diagnosis string
	if err := jobs.S.DB().QueryRowContext(context.Background(),
		`SELECT COALESCE(diagnosis, '') FROM human_actions WHERE id = ?`, actionID).Scan(&diagnosis); err != nil {
		t.Fatal(err)
	}
	return diagnosis
}

func TestAcceptedAdoptionReviewReusesExactContentOverride(t *testing.T) {
	svc, jobs := newTestService(t)
	svc.Config.Browser.OpenURLBase = "https://resolver.example.edu/openurl"
	svc.Config.AccessMode = config.ModeDelegated
	svc.Fetch = func(context.Context, resolver.Candidate, string) (fetch.Result, error) {
		return fetch.Result{}, context.Canceled
	}
	svc.Validate = func(context.Context, string, string, work.Work) (pdf.ValidationReport, error) {
		return pdf.ValidationReport{
			Payload:    pdf.PayloadReport{OK: true},
			Structural: pdf.StructuralReport{Valid: true, Pages: 2},
			Text:       pdf.TextReport{Chars: 2000},
			Identity:   pdf.IdentityDecision{Result: pdf.IdentityReview},
		}, nil
	}
	ctx := context.Background()
	id := parkAwaitingHuman(t, jobs, "wr_adopt_review")
	dir := filepath.Join(svc.Config.EffectiveAdoptionRoot(), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "paper.pdf")
	if err := os.WriteFile(path, pdfBytes("reviewed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := svc.AdoptDownload(ctx, id, path); err != nil {
		t.Fatalf("first adopt: %v", err)
	}
	actions, err := jobs.ListHumanActions(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	var reviewID int64
	for _, action := range actions {
		if action.JobID == id && action.Kind == "verify_identity" {
			reviewID = action.ID
			break
		}
	}
	if reviewID == 0 {
		t.Fatal("missing verify_identity action")
	}
	if _, state, err := jobs.ResolveReview(ctx, reviewID, "accept"); err != nil || state != job.StateFetching {
		t.Fatalf("accept review = %q, %v", state, err)
	}

	// The accepted binding points at the quarantined adopted bytes, so Process
	// validates and promotes them without requiring a second directory sweep.
	row, err := jobs.ClaimNext(ctx, "review-worker", time.Minute)
	if err != nil || row == nil || row.ID != id {
		t.Fatalf("claim accepted review = %+v, %v", row, err)
	}
	if err := svc.Process(ctx, row); err != nil {
		t.Fatalf("reuse accepted review: %v", err)
	}
	ready, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if ready.State != job.StateReady || ready.ArtifactSHA256 == "" {
		t.Fatalf("reviewed adoption = %+v", ready)
	}
	art, err := jobs.GetArtifact(ctx, ready.ArtifactSHA256)
	if err != nil || art == nil || art.IdentityResult != "user_confirmed" {
		t.Fatalf("reviewed artifact = %+v, %v", art, err)
	}
}

// Recovery for job_c988…: before the reuse fix, the pass that re-validated the
// accepted JSTOR copy rejected it, deleted its quarantine copy, and returned
// the job to awaiting_human while the same file still sat in its adoption
// directory. Adopting those bytes again finds the content-keyed candidate the
// operator's accept marked, so the accept holds for them too.
func TestReadoptingAcceptedForeignDOIBytesPromotesThem(t *testing.T) {
	svc, jobs := newTestService(t)
	excerpt := "DOI: 10.2307/48596942\nIt's Time to Broaden the Replicability Conversation\n"
	svc.Validate = func(_ context.Context, _, _ string, target work.Work) (pdf.ValidationReport, error) {
		return pdf.ValidationReport{
			Payload:    pdf.PayloadReport{OK: true},
			Structural: pdf.StructuralReport{Valid: true, Pages: 8},
			Text:       pdf.TextReport{Chars: int64(len(excerpt)), Excerpt: excerpt},
			Identity:   pdf.MatchIdentity(excerpt, target),
		}, nil
	}
	ctx := context.Background()
	id := parkAwaitingHuman(t, jobs, "wr_readopt_foreign_doi")
	dir := filepath.Join(svc.Config.EffectiveAdoptionRoot(), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "Tackett-ItsTimeBroaden-2017.pdf")
	if err := os.WriteFile(path, pdfBytes("jstor copy"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := svc.AdoptDownload(ctx, id, path); err != nil {
		t.Fatalf("first adopt: %v", err)
	}
	parked, _ := jobs.Get(ctx, id)
	actions, err := jobs.ListHumanActions(ctx, true)
	if err != nil || parked.State != job.StateNeedsReview || len(actions) != 1 || actions[0].Kind != "verify_identity" {
		t.Fatalf("unaccepted foreign-DOI adoption: job=%+v actions=%+v err=%v; want needs_review", parked, actions, err)
	}
	review := actions[0]
	if resolution, err := jobs.ResolveReviewCAS(ctx, job.ResolveReviewInput{
		ActionID: review.ID, Verdict: "accept", ExpectedRevision: review.Revision, ExpectedSHA256: review.QuarantineSHA256,
	}); err != nil || resolution.Outcome != job.ReviewApplied {
		t.Fatalf("accept review = %+v, %v", resolution, err)
	}
	// Replay the end state the old reuse pass left: candidate invalid, its
	// quarantine copy deleted, the job parked on a fresh institutional handoff.
	if err := os.Remove(review.QuarantinePath); err != nil {
		t.Fatal(err)
	}
	if err := jobs.MarkCandidate(ctx, review.CandidateID, "invalid"); err != nil {
		t.Fatal(err)
	}
	if err := jobs.ParkWithHumanAction(ctx, id, job.StateFetching, job.StateAwaitingHuman, "openurl_handoff",
		"institutional handoff", nil, job.Access(true, "paywall")); err != nil {
		t.Fatal(err)
	}
	if err := svc.AdoptDownload(ctx, id, path); err != nil {
		t.Fatalf("re-adopt accepted bytes: %v", err)
	}
	ready, _ := jobs.Get(ctx, id)
	if ready.State != job.StateReady || ready.ArtifactSHA256 != review.QuarantineSHA256 {
		t.Fatalf("re-adopted accepted bytes: job=%+v; want ready with sha %s", ready, review.QuarantineSHA256)
	}
}

func TestAdoptDownloadRetainsPreparedPublicationOnPromotionError(t *testing.T) {
	svc, jobs := newTestService(t)
	svc.Validate = passValidation()
	id := parkAwaitingHuman(t, jobs, "wr_adopt_infra")
	dir := filepath.Join(svc.Config.EffectiveAdoptionRoot(), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	pdfPath := filepath.Join(dir, "paper.pdf")
	if err := os.WriteFile(pdfPath, pdfBytes("adopted"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Replace the empty temporary artifact directory with a regular file so
	// Promote's publication fails on every OS, including Windows where chmod
	// does not remove directory write access. Preparation must already have
	// committed: its owner row stays validating for recovery to retry.
	artRoot := filepath.Join(svc.Config.DataDir, "artifacts")
	if err := os.Remove(artRoot); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(artRoot, []byte("temporary publication obstruction"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := svc.AdoptDownload(context.Background(), id, pdfPath); err == nil {
		t.Fatal("expected the promote failure to surface")
	}
	row, err := jobs.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if row.State != job.StateValidating {
		t.Fatalf("prepared publication changed job state to %s, want validating", row.State)
	}
	prepared, err := jobs.PreparedPublications(context.Background(), id)
	if err != nil || len(prepared) != 1 {
		t.Fatalf("prepared publications after promotion error = %+v, %v; want one", prepared, err)
	}
	// The adopted source remains in the landing directory. A later browser
	// sweep or restart can recover the durable journal once storage recovers.
	if _, statErr := os.Stat(pdfPath); statErr != nil {
		t.Fatalf("adopted file was not preserved for recovery: %v", statErr)
	}
}

// An infrastructure error before validation concludes (here the attempt row
// cannot be written) re-parks the job for another supply. Adoption already
// closed the handoff that asked for the file, so the park must leave an open
// action behind: an awaiting_human job with none is an orphan that handoff
// repair sends back to resolving, discarding the landed download. Once the
// store recovers, the same file adopts.
func TestAdoptDownloadValidationInfrastructureErrorKeepsAnOpenAction(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.Validate = passValidation()
	id := parkAwaitingHuman(t, jobs, "wr_adopt_attempt_failure")
	dir := filepath.Join(svc.Config.EffectiveAdoptionRoot(), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	pdfPath := filepath.Join(dir, "paper.pdf")
	if err := os.WriteFile(pdfPath, pdfBytes("attempt failure"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.S.DB().Exec(`CREATE TRIGGER adopt_fail_attempt BEFORE INSERT ON attempts
		BEGIN SELECT RAISE(ABORT, 'injected attempt failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := svc.AdoptDownload(ctx, id, pdfPath); err == nil || !strings.Contains(err.Error(), "injected attempt failure") {
		t.Fatalf("adoption = %v; want the attempt failure", err)
	}
	row, err := jobs.Get(ctx, id)
	if err != nil || row.State != job.StateAwaitingHuman {
		t.Fatalf("job after infrastructure error = %+v, %v; want awaiting_human", row, err)
	}
	if open := openActionIDs(t, jobs, id, "manual_download"); len(open) != 1 {
		t.Fatalf("open manual_download actions = %v; want exactly one for the re-parked job", open)
	}
	if _, err := os.Stat(pdfPath); err != nil {
		t.Fatalf("landed download was not kept for the next sweep: %v", err)
	}

	if _, err := jobs.S.DB().Exec(`DROP TRIGGER adopt_fail_attempt`); err != nil {
		t.Fatal(err)
	}
	if err := svc.AdoptDownload(ctx, id, pdfPath); err != nil {
		t.Fatalf("adoption after recovery = %v", err)
	}
	if row, err := jobs.Get(ctx, id); err != nil || row.State != job.StateReady {
		t.Fatalf("job after recovered adoption = %+v, %v; want ready", row, err)
	}
}

func TestAdoptDownloadRecoversPreparedPublicationAfterFinalizationFailure(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.Validate = passValidation()
	id := parkAwaitingHuman(t, jobs, "wr_adopt_finalize_recovery")
	dir := filepath.Join(svc.Config.EffectiveAdoptionRoot(), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "paper.pdf")
	if err := os.WriteFile(path, pdfBytes("finalization recovery"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.S.DB().ExecContext(ctx, `
		CREATE TRIGGER fail_browser_publication_ready
		BEFORE UPDATE OF state ON jobs WHEN NEW.state = 'ready'
		BEGIN SELECT RAISE(FAIL, 'forced publication finalization failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := svc.AdoptDownload(ctx, id, path); err == nil {
		t.Fatal("browser adoption succeeded despite forced post-promotion finalization failure")
	}
	row, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if row.State != job.StateValidating {
		t.Fatalf("prepared browser publication re-parked job in %s, want validating", row.State)
	}
	prepared, err := jobs.PreparedPublications(ctx, id)
	if err != nil || len(prepared) != 1 {
		t.Fatalf("prepared publications = %+v, %v; want one", prepared, err)
	}
	if err := svc.Artifacts.Verify(prepared[0].SHA256); err != nil {
		t.Fatalf("promoted artifact before failed commit was not retained: %v", err)
	}
	if _, err := jobs.S.DB().ExecContext(ctx, `DROP TRIGGER fail_browser_publication_ready`); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Dir(jobs.S.Path())
	if err := jobs.S.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	svc.Jobs = &job.Store{S: reopened}
	if err := svc.RecoverPreparedPublications(ctx); err != nil {
		t.Fatalf("recover prepared browser publication after restart: %v", err)
	}
	row, err = svc.Jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if row.State != job.StateReady {
		t.Fatalf("recovered browser job state = %s, want ready", row.State)
	}
	edge, err := svc.Jobs.HasPublicationEdge(ctx, id, row.ArtifactSHA256, job.PublicationRoleMain)
	if err != nil || !edge {
		t.Fatalf("recovered main publication edge = %v, %v; want true, nil", edge, err)
	}
	prepared, err = svc.Jobs.PreparedPublications(ctx, id)
	if err != nil || len(prepared) != 0 {
		t.Fatalf("prepared publications after restart recovery = %+v, %v; want none", prepared, err)
	}
}

func TestAdoptDownloadKeepsSanitizedPreparedPublicationValidatingAfterFinalizationFailure(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	id := parkAwaitingHuman(t, jobs, "wr_adopt_sanitized_finalize_recovery")
	dir := filepath.Join(svc.Config.EffectiveAdoptionRoot(), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "paper.pdf")
	if err := os.WriteFile(path, pdfBytes("embedded source"), 0o600); err != nil {
		t.Fatal(err)
	}
	validations := 0
	svc.Validate = func(context.Context, string, string, work.Work) (pdf.ValidationReport, error) {
		validations++
		report, err := passValidation()(context.Background(), "", "", work.Work{})
		if err != nil {
			return pdf.ValidationReport{}, err
		}
		if validations == 1 {
			report.Structural.HasEmbeddedFiles = true
		}
		return report, nil
	}
	svc.Sanitize = func(_ context.Context, src, dst string) (pdf.StructuralReport, error) {
		bytes, err := os.ReadFile(src)
		if err != nil {
			return pdf.StructuralReport{}, err
		}
		if err := os.WriteFile(dst, append(bytes, []byte(" sanitized")...), 0o600); err != nil {
			return pdf.StructuralReport{}, err
		}
		return pdf.StructuralReport{Valid: true, Pages: 2}, nil
	}
	if _, err := jobs.S.DB().ExecContext(ctx, `
		CREATE TRIGGER fail_sanitized_browser_publication_ready
		BEFORE UPDATE OF state ON jobs WHEN NEW.state = 'ready'
		BEGIN SELECT RAISE(FAIL, 'forced sanitized finalization failure'); END`); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = jobs.S.DB().ExecContext(ctx, `DROP TRIGGER fail_sanitized_browser_publication_ready`) }()
	if err := svc.AdoptDownload(ctx, id, path); err == nil {
		t.Fatal("sanitized browser adoption succeeded despite forced finalization failure")
	}
	row, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if row.State != job.StateValidating {
		t.Fatalf("sanitized prepared publication re-parked job in %s, want validating", row.State)
	}
	prepared, err := jobs.PreparedPublications(ctx, id)
	if err != nil || len(prepared) != 1 {
		t.Fatalf("sanitized prepared publications = %+v, %v; want one", prepared, err)
	}
	if prepared[0].CandidateID == nil {
		t.Fatal("sanitized publication lost its candidate binding")
	}
}

func TestProcessClaimDoesNotRewindPreparedBrowserPublication(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.Validate = passValidation()
	id := parkAwaitingHuman(t, jobs, "wr_claimed_publication_recovery")
	dir := filepath.Join(svc.Config.EffectiveAdoptionRoot(), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "paper.pdf")
	if err := os.WriteFile(path, pdfBytes("claimed publication"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.S.DB().ExecContext(ctx, `
		CREATE TRIGGER fail_claimed_browser_publication_ready
		BEFORE UPDATE OF state ON jobs WHEN NEW.state = 'ready'
		BEGIN SELECT RAISE(FAIL, 'forced claimed finalization failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := svc.AdoptDownload(ctx, id, path); err == nil {
		t.Fatal("browser adoption succeeded despite forced finalization failure")
	}
	claimed, err := jobs.ClaimNext(ctx, "scheduler-owner", time.Minute)
	if err != nil || claimed == nil {
		t.Fatalf("claim prepared browser job = %+v, %v", claimed, err)
	}
	if err := svc.Process(ctx, claimed); err == nil {
		t.Fatal("process succeeded despite forced finalization failure")
	}
	row, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if row.State != job.StateValidating {
		t.Fatalf("claimed prepared job rewound to %s, want validating", row.State)
	}
	prepared, err := jobs.PreparedPublications(ctx, id)
	if err != nil || len(prepared) != 1 {
		t.Fatalf("prepared publication after scheduler claim = %+v, %v; want one", prepared, err)
	}
	if err := svc.Artifacts.Verify(prepared[0].SHA256); err != nil {
		t.Fatalf("published bytes were lost before journal recovery: %v", err)
	}
	if _, err := jobs.S.DB().ExecContext(ctx, `DROP TRIGGER fail_claimed_browser_publication_ready`); err != nil {
		t.Fatal(err)
	}
	if err := jobs.Release(ctx, id, "scheduler-owner"); err != nil {
		t.Fatal(err)
	}
	if err := svc.RecoverPreparedPublications(ctx); err != nil {
		t.Fatalf("recover publication after scheduler claim: %v", err)
	}
	row, err = jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if row.State != job.StateReady {
		t.Fatalf("recovered claimed job state = %s, want ready", row.State)
	}
}

func TestRecoverPreparedPublicationAfterCancellationConsumesJournal(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.Validate = passValidation()
	id := parkAwaitingHuman(t, jobs, "wr_cancelled_publication_recovery")
	dir := filepath.Join(svc.Config.EffectiveAdoptionRoot(), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "paper.pdf")
	if err := os.WriteFile(path, pdfBytes("cancelled publication"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.S.DB().ExecContext(ctx, `
		CREATE TRIGGER fail_cancelled_browser_publication_ready
		BEFORE UPDATE OF state ON jobs WHEN NEW.state = 'ready'
		BEGIN SELECT RAISE(FAIL, 'forced cancelled finalization failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := svc.AdoptDownload(ctx, id, path); err == nil {
		t.Fatal("browser adoption succeeded despite forced finalization failure")
	}
	prepared, err := jobs.PreparedPublications(ctx, id)
	if err != nil || len(prepared) != 1 {
		t.Fatalf("prepared cancelled publication = %+v, %v; want one", prepared, err)
	}
	publicationSHA := prepared[0].SHA256
	if err := jobs.Cancel(ctx, id, job.TerminalReasonBrowserCancelled); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.S.DB().ExecContext(ctx, `DROP TRIGGER fail_cancelled_browser_publication_ready`); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Dir(jobs.S.Path())
	if err := jobs.S.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	svc.Jobs = &job.Store{S: reopened}
	if err := svc.RecoverPreparedPublications(ctx); err != nil {
		t.Fatalf("recover cancelled prepared publication after restart: %v", err)
	}
	row, err := svc.Jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if row.State != job.StateCancelled {
		t.Fatalf("cancelled recovery changed job state to %s", row.State)
	}
	prepared, err = svc.Jobs.PreparedPublications(ctx, id)
	if err != nil || len(prepared) != 0 {
		t.Fatalf("cancelled recovery journal = %+v, %v; want none", prepared, err)
	}
	edge, err := svc.Jobs.HasPublicationEdge(ctx, id, publicationSHA, job.PublicationRoleMain)
	if err != nil || !edge {
		t.Fatalf("cancelled recovery edge = %v, %v; want retained ownership", edge, err)
	}
	if err := svc.Artifacts.Verify(publicationSHA); err != nil {
		t.Fatalf("cancelled recovery artifact: %v", err)
	}
}

func TestAdoptDownloadRejectedUnquarantinableGoesNeedsReview(t *testing.T) {
	svc, jobs := newTestService(t)
	svc.Validate = func(context.Context, string, string, work.Work) (pdf.ValidationReport, error) {
		return pdf.ValidationReport{
			Payload:    pdf.PayloadReport{OK: true},
			Structural: pdf.StructuralReport{Valid: true, Pages: 2},
			Text:       pdf.TextReport{Chars: 2000},
			Identity:   pdf.IdentityDecision{Result: pdf.IdentityReject},
		}, nil
	}
	id := parkAwaitingHuman(t, jobs, "wr_reject_stuck")
	dir := filepath.Join(svc.Config.EffectiveAdoptionRoot(), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	pdfPath := filepath.Join(dir, "paper.pdf")
	if err := os.WriteFile(pdfPath, pdfBytes("adopted"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Occupy the rejected/ sibling with a regular file so MkdirAll(rejected/<job>)
	// fails: the rejected download then cannot be moved out of the adoption dir.
	if err := os.WriteFile(filepath.Join(svc.Config.EffectiveAdoptionRoot(), "rejected"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := svc.AdoptDownload(context.Background(), id, pdfPath); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	row, err := jobs.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if row.State != job.StateNeedsReview {
		t.Fatalf("unquarantinable rejection left job in %s, want needs_review so the sweep stops re-adopting", row.State)
	}
	// The file remains where the user can act on it.
	if _, statErr := os.Stat(pdfPath); statErr != nil {
		t.Fatalf("rejected file not preserved: %v", statErr)
	}
	// The other rejected-file producer carries the same durable reason: which
	// branch quarantining took does not change what the researcher must do.
	open, err := jobs.ListOpenHumanActionsForJobs(context.Background(), []string{id})
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 1 || open[0].Kind != "manual_download" {
		t.Fatalf("open actions = %+v, want one manual_download", open)
	}
	if got := actionDiagnosis(t, jobs, open[0].ID); got != job.DiagnosisReasonAdoptedPDFInvalid {
		t.Fatalf("diagnosis = %q, want %q", got, job.DiagnosisReasonAdoptedPDFInvalid)
	}
}
func TestAdoptDownloadHoldsEmbeddedPDFForReview(t *testing.T) {
	// SAGE/T&F publisher PDFs with embedded supplementary files returned
	// Valid=false + HasEmbeddedFiles=true from the structural worker. The
	// generic invalid_pdf branch was checked first, so AdoptDownload re-parked
	// awaiting_human with a manual_download "please supply a different file"
	// and moved the file to rejected/. The unsafe_pdf/needs_review branch
	// was dead for those flags. The fix evaluates encrypted/active before
	// payload/structure validity, so the file stays for review.
	svc, jobs := newTestService(t)
	svc.Validate = func(context.Context, string, string, work.Work) (pdf.ValidationReport, error) {
		return pdf.ValidationReport{
			Payload:    pdf.PayloadReport{OK: true},
			Structural: pdf.StructuralReport{Valid: false, HasEmbeddedFiles: true, Reason: "PDF contains embedded files", Pages: 2},
			Text:       pdf.TextReport{Chars: 2000},
			Identity:   pdf.IdentityDecision{Result: pdf.IdentityPass},
		}, nil
	}
	ctx := context.Background()
	id := parkAwaitingHuman(t, jobs, "wr_adopt_embedded_held")
	dir := filepath.Join(svc.Config.EffectiveAdoptionRoot(), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	origPath := filepath.Join(dir, "paper.pdf")
	if err := os.WriteFile(origPath, pdfBytes("publisher embedded publisher.pdf"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := svc.AdoptDownload(ctx, id, origPath); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	row, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if row.State != job.StateNeedsReview {
		t.Fatalf("adopted embedded PDF left job in %s, want needs_review", row.State)
	}
	// File must NOT have been moved to rejected/ — it stays for the operator.
	if _, err := os.Stat(origPath); err != nil {
		t.Fatalf("original file should remain at %s, stat err: %v", origPath, err)
	}
	rejectedPath := filepath.Join(svc.Config.EffectiveAdoptionRoot(), "rejected", id, filepath.Base(origPath))
	if _, err := os.Stat(rejectedPath); !os.IsNotExist(err) {
		t.Fatalf("rejected file should not exist at %s, err=%v", rejectedPath, err)
	}
	// One open unsafe_pdf with a quarantine binding, no manual_download replacement.
	actions, err := jobs.ListHumanActions(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	var unsafe, manual *job.HumanAction
	for i := range actions {
		if actions[i].JobID != id {
			continue
		}
		switch actions[i].Kind {
		case "unsafe_pdf":
			if actions[i].Status == "open" {
				unsafe = &actions[i]
			}
		case "manual_download":
			if actions[i].Status == "open" {
				manual = &actions[i]
			}
		}
	}
	if unsafe == nil {
		t.Fatalf("want open unsafe_pdf action, got actions %+v", actions)
	}
	if unsafe.CandidateID == 0 || unsafe.QuarantinePath == "" || unsafe.QuarantineSHA256 == "" {
		t.Fatalf("unsafe_pdf binding incomplete: %+v", unsafe)
	}
	if _, err := os.Stat(unsafe.QuarantinePath); err != nil {
		t.Fatalf("quarantined file missing at %s: %v", unsafe.QuarantinePath, err)
	}
	if manual != nil {
		t.Fatalf("must not open manual_download alongside unsafe_pdf, got %+v", manual)
	}
}

// A browser-adopted download's version must always be `unknown`: adoption sees
// bytes arrive from a human's browser and never learns which version that human
// chose. Reporting the request's DesiredVersion *preference* as the obtained
// fact would let a consumer act on papio's own guess (ADR-0007).
func TestAdoptedCandidateVersionIsAlwaysUnknown(t *testing.T) {
	for _, desired := range []string{"any", resolver.VersionAccepted, resolver.VersionPublished, resolver.VersionPreprint} {
		t.Run("desired_"+desired, func(t *testing.T) {
			svc, jobs := newTestService(t)
			svc.Validate = passValidation()
			ctx := context.Background()
			id, err := jobs.CreateRequest(ctx, "wr_adopt_version_"+desired, work.Work{DOI: "10.1002/example"}, "", "", job.Policy{AccessMode: config.ModeDelegated, DesiredVersion: desired, FetchMaxBytes: 1 << 20}, nil, job.PrincipalUnknown)
			if err != nil {
				t.Fatal(err)
			}
			for _, step := range [][2]string{
				{job.StateQueued, job.StateResolving},
				{job.StateResolving, job.StateFetching},
				{job.StateFetching, job.StateAwaitingHuman},
			} {
				if err := jobs.Transition(ctx, id, step[0], step[1], nil); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := jobs.OpenHumanAction(ctx, id, job.CandidateEligibleKind, "please download the paper", job.Access(false, "")); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(svc.Config.EffectiveAdoptionRoot(), id)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "paper.pdf")
			if err := os.WriteFile(path, pdfBytes("adopted "+desired), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := svc.AdoptDownload(ctx, id, path); err != nil {
				t.Fatalf("adopt: %v", err)
			}
			row, err := jobs.Get(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if row.SelectedCandidateID == 0 {
				t.Fatalf("adopted job has no selected candidate (state %s)", row.State)
			}
			candidate, err := jobs.GetCandidate(ctx, row.SelectedCandidateID)
			if err != nil {
				t.Fatal(err)
			}
			if candidate.Version != resolver.VersionUnknown {
				t.Fatalf("adopted version = %q, want %q", candidate.Version, resolver.VersionUnknown)
			}
			// The honest fields around it must not drift either.
			if candidate.AccessBasis != resolver.AccessManual || candidate.ReuseLicense != "unknown" {
				t.Fatalf("adopted access/licence = %q/%q, want manual/unknown",
					candidate.AccessBasis, candidate.ReuseLicense)
			}
		})
	}
}

// InsertCandidates is INSERT OR IGNORE on (job_id, url_key) and adoption keys by
// content hash, so a candidate written before papio stopped synthesizing versions
// survives re-adoption of the same bytes. Adoption must normalize it rather than
// re-read the stale `published` claim.
func TestAdoptDownloadNormalizesAPreUpgradeSynthesizedVersion(t *testing.T) {
	svc, jobs := newTestService(t)
	svc.Validate = passValidation()
	ctx := context.Background()
	id := parkAwaitingHuman(t, jobs, "wr_adopt_preupgrade")
	dir := filepath.Join(svc.Config.EffectiveAdoptionRoot(), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "paper.pdf")
	body := pdfBytes("pre-upgrade adoption")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	sha, _, err := artifact.HashFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Exactly the row an older papio wrote for these bytes.
	if _, err := jobs.InsertCandidates(ctx, id, []job.Candidate{{
		JobID: id, Source: "browser", URLRedacted: "browser://adopted-download",
		URLKey: "browser-adopt:sha256:" + sha, Version: resolver.VersionPublished,
		AccessBasis: resolver.AccessInstitutional, ReuseLicense: "unknown",
		ExpectedMIME: "application/pdf", Direct: true, IdentityConfidence: 0.5, Rank: 0,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := svc.AdoptDownload(ctx, id, path); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	row, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := jobs.GetCandidate(ctx, row.SelectedCandidateID)
	if err != nil {
		t.Fatal(err)
	}
	if candidate.Version != resolver.VersionUnknown {
		t.Fatalf("re-adopted candidate version = %q, want %q — the pre-upgrade claim outlived the fix",
			candidate.Version, resolver.VersionUnknown)
	}
}

// TestRetryAfterWideningAccessModeEscalatesAConservativeJob pins the recovery
// path the conservative advisory itself prescribes: "a route exists, this mode
// will not take it" -> operator widens access_mode -> `papio jobs retry`.
//
// Making the job's policy snapshot authoritative broke this, because the
// snapshot is immutable across a retry: the job would re-exhaust under its
// original conservative mode and reopen the same advisory forever, telling the
// operator to do the thing they had just done. Retry therefore releases the
// pinned mode when it cancels the advisory.
func TestRetryAfterWideningAccessModeEscalatesAConservativeJob(t *testing.T) {
	const base = "https://openurl.example.edu/resolve"
	ctx := context.Background()
	svc, jobs := exhaustingService(t, config.ModeConservative, base)

	id, err := svc.Submit(ctx, doiRequest("wr_escalate_after_retry"))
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
	out, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if out.State != job.StateUnavailable || !openActionKinds(t, jobs, id)["openurl_available"] {
		t.Fatalf("state = %s with actions %v, want unavailable plus the conservative advisory", out.State, openActionKinds(t, jobs, id))
	}

	// The operator takes the advisory's advice.
	svc.Config.AccessMode = config.ModeDelegated
	if err := jobs.Retry(ctx, id); err != nil {
		t.Fatal(err)
	}
	row, err = jobs.ClaimNext(ctx, "worker", time.Minute)
	if err != nil || row == nil {
		t.Fatalf("claim after retry = %+v, %v", row, err)
	}
	if err := svc.Process(ctx, row); err != nil {
		t.Fatal(err)
	}
	out, err = jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if out.State != job.StateAwaitingHuman {
		t.Fatalf("state after widening access_mode and retrying = %s, want awaiting_human; the job stayed pinned to its original conservative snapshot", out.State)
	}
	if kinds := openActionKinds(t, jobs, id); !kinds["openurl_handoff"] {
		t.Fatalf("open actions after retry = %v, want an institutional handoff", kinds)
	}
}

// TestTighteningTheDaemonModeRestrainsAlreadySubmittedJobs is the other half of
// the ceiling. Honouring the job's snapshot made the clamp apply only at
// submit, so an operator revoking automation — delegated to conservative —
// would not have stopped jobs already in the queue from opening the very
// handoff tabs they had just revoked. The effective mode is therefore
// re-clamped against the current configuration on every read, which can only
// ever lower it.
func TestTighteningTheDaemonModeRestrainsAlreadySubmittedJobs(t *testing.T) {
	ctx := context.Background()
	svc, jobs := exhaustingService(t, config.ModeDelegated, "https://openurl.example.edu/resolve")

	id, err := svc.Submit(ctx, doiRequest("wr_tighten_after_submit"))
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.ClaimNext(ctx, "worker", time.Minute)
	if err != nil || row == nil {
		t.Fatalf("claim = %+v, %v", row, err)
	}
	if row.Policy.AccessMode != config.ModeDelegated {
		t.Fatalf("policy snapshot = %q, want delegated so tightening has something to restrain", row.Policy.AccessMode)
	}

	// The operator revokes automation after the job was already recorded.
	svc.Config.AccessMode = config.ModeConservative

	if err := svc.Process(ctx, row); err != nil {
		t.Fatal(err)
	}
	out, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if out.State != job.StateUnavailable {
		t.Fatalf("state = %s, want unavailable; the revoked delegated snapshot still governed", out.State)
	}
	kinds := openActionKinds(t, jobs, id)
	if kinds["openurl_handoff"] {
		t.Fatalf("open actions = %v; a handoff was opened at a mode the operator had revoked", kinds)
	}
	if !kinds["openurl_available"] {
		t.Fatalf("open actions = %v, want the conservative advisory", kinds)
	}
}

// TestAdoptDownloadWithContext_GateRejectsBeforeAdopt verifies the
// security-relevant ordering: the BrowserAccessBasis gate must reject BEFORE
// adopting the file. Moving the check after AdoptDownloadCandidate would let
// the file be ingested (candidate row, state change, file consumed) even
// though the provenance is invalid.
func TestAdoptDownloadWithContext_GateRejectsBeforeAdopt(t *testing.T) {
	svc, jobs := newTestService(t)
	svc.Validate = passValidation()
	id := parkAwaitingHuman(t, jobs, "wr_ctx_gate_reject")
	dir := filepath.Join(svc.Config.EffectiveAdoptionRoot(), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "paper.pdf")
	body := pdfBytes("gate-reject")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	// "oa" with any evidence other than "none" is invalid per
	// job.BrowserAccessBasis — pick a genuinely invalid pair.
	route, evidence := "oa", "fresh_auth"
	_, wantErr := job.BrowserAccessBasis(route, evidence)
	if wantErr == nil {
		t.Fatalf("chosen pair %q/%q should be rejected by BrowserAccessBasis", route, evidence)
	}
	ctx := context.Background()
	candidateID, err := svc.AdoptDownloadWithContextCandidate(ctx, id, path, &BrowserDeliveryContext{
		Route: route, SessionEvidence: evidence, PageHost: "example.test",
	})
	if err == nil {
		t.Fatalf("AdoptDownloadWithContextCandidate should reject invalid context, got id %d", candidateID)
	}
	if err.Error() != wantErr.Error() {
		t.Fatalf("gate error = %q, want %q (the exact BrowserAccessBasis error)", err.Error(), wantErr.Error())
	}
	if candidateID != 0 {
		t.Fatalf("rejected gate must return zero candidate id, got %d", candidateID)
	}
	// No adoption side effect must have occurred.
	var count int
	if err := jobs.S.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM candidates WHERE job_id = ?`, id).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("rejected adoption created %d candidate rows, want 0 — gate must be before AdoptDownloadCandidate", count)
	}
	row, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if row.State != job.StateAwaitingHuman {
		t.Fatalf("job state after rejected gate = %s, want %s (unchanged)", row.State, job.StateAwaitingHuman)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Fatalf("file at original path should remain after gate rejection, stat: %v", statErr)
	}
	// The error-only wrapper must behave identically and also not adopt.
	if err := svc.AdoptDownloadWithContext(ctx, id, path, &BrowserDeliveryContext{
		Route: route, SessionEvidence: evidence, PageHost: "example.test",
	}); err == nil || err.Error() != wantErr.Error() {
		t.Fatalf("AdoptDownloadWithContext wrapper gate error = %v, want %q", err, wantErr.Error())
	}
	var count2 int
	if err := jobs.S.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM candidates WHERE job_id = ?`, id).Scan(&count2); err != nil {
		t.Fatal(err)
	}
	if count2 != 0 {
		t.Fatalf("wrapper rejected adoption created %d candidates, want 0", count2)
	}
}

func TestAdoptDownloadWithContext_NilContextShortCircuits(t *testing.T) {
	svc, jobs := newTestService(t)
	svc.Validate = passValidation()
	ctx := context.Background()
	// First job: exercised via the nil-context path.
	id1 := parkAwaitingHuman(t, jobs, "wr_ctx_nil_1")
	dir1 := filepath.Join(svc.Config.EffectiveAdoptionRoot(), id1)
	if err := os.MkdirAll(dir1, 0o700); err != nil {
		t.Fatal(err)
	}
	path1 := filepath.Join(dir1, "paper.pdf")
	if err := os.WriteFile(path1, pdfBytes("nil-context"), 0o600); err != nil {
		t.Fatal(err)
	}
	candidateID, err := svc.AdoptDownloadWithContextCandidate(ctx, id1, path1, nil)
	if err != nil {
		t.Fatalf("nil context should short-circuit to plain adoption: %v", err)
	}
	if candidateID == 0 {
		t.Fatal("nil context adoption must return a non-zero candidate id on success")
	}
	row, err := jobs.Get(ctx, id1)
	if err != nil {
		t.Fatal(err)
	}
	if row.State != job.StateReady {
		t.Fatalf("nil-context adoption left job in %s, want ready (same as plain path)", row.State)
	}
	if err := svc.Artifacts.Verify(row.ArtifactSHA256); err != nil {
		t.Fatalf("nil-context artifact verify: %v", err)
	}
	// Second job: plain AdoptDownloadCandidate baseline — same bytes, same
	// outcome, proving the nil path behaves exactly like the plain path.
	id2 := parkAwaitingHuman(t, jobs, "wr_ctx_nil_2")
	dir2 := filepath.Join(svc.Config.EffectiveAdoptionRoot(), id2)
	if err := os.MkdirAll(dir2, 0o700); err != nil {
		t.Fatal(err)
	}
	path2 := filepath.Join(dir2, "paper.pdf")
	if err := os.WriteFile(path2, pdfBytes("nil-context-plain"), 0o600); err != nil {
		t.Fatal(err)
	}
	plainID, err := svc.AdoptDownloadCandidate(ctx, id2, path2)
	if err != nil {
		t.Fatalf("plain AdoptDownloadCandidate: %v", err)
	}
	if plainID == 0 {
		t.Fatal("plain adoption must return non-zero candidate id")
	}
	// Also verify the error-only wrapper with nil context succeeds.
	id3 := parkAwaitingHuman(t, jobs, "wr_ctx_nil_3")
	dir3 := filepath.Join(svc.Config.EffectiveAdoptionRoot(), id3)
	if err := os.MkdirAll(dir3, 0o700); err != nil {
		t.Fatal(err)
	}
	path3 := filepath.Join(dir3, "paper.pdf")
	if err := os.WriteFile(path3, pdfBytes("nil-context-wrapper"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := svc.AdoptDownloadWithContext(ctx, id3, path3, nil); err != nil {
		t.Fatalf("AdoptDownloadWithContext with nil should succeed: %v", err)
	}
}

func TestAdoptDownloadWithContext_AppliesProvenanceAndLanding(t *testing.T) {
	validRoute, validEvidence := "direct", "fresh_auth"
	if _, err := job.BrowserAccessBasis(validRoute, validEvidence); err != nil {
		t.Fatalf("chosen valid pair %q/%q should be accepted: %v", validRoute, validEvidence, err)
	}
	t.Run("https landing from PageHost", func(t *testing.T) {
		svc, jobs := newTestService(t)
		svc.Validate = passValidation()
		ctx := context.Background()
		id := parkAwaitingHuman(t, jobs, "wr_ctx_landing_https")
		dir := filepath.Join(svc.Config.EffectiveAdoptionRoot(), id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "paper.pdf")
		if err := os.WriteFile(path, pdfBytes("landing-https"), 0o600); err != nil {
			t.Fatal(err)
		}
		pageHost := "example.test"
		candidateID, err := svc.AdoptDownloadWithContextCandidate(ctx, id, path, &BrowserDeliveryContext{
			Route: validRoute, SessionEvidence: validEvidence, PageHost: pageHost,
		})
		if err != nil {
			t.Fatalf("adoption with valid context: %v", err)
		}
		if candidateID == 0 {
			t.Fatal("expected non-zero candidate id")
		}
		cand, err := jobs.GetCandidate(ctx, candidateID)
		if err != nil {
			t.Fatal(err)
		}
		if cand.BrowserRoute != validRoute || cand.SessionEvidence != validEvidence {
			t.Fatalf("candidate provenance = %q/%q, want %q/%q", cand.BrowserRoute, cand.SessionEvidence, validRoute, validEvidence)
		}
		wantLanding := "https://" + pageHost
		if cand.LandingRedacted != wantLanding {
			t.Fatalf("landing = %q, want %q", cand.LandingRedacted, wantLanding)
		}
		// AccessBasis should be derived via BrowserAccessBasis.
		wantBasis, _ := job.BrowserAccessBasis(validRoute, validEvidence)
		if cand.AccessBasis != wantBasis {
			t.Fatalf("access_basis = %q, want %q", cand.AccessBasis, wantBasis)
		}
	})
	t.Run("empty PageHost yields empty landing", func(t *testing.T) {
		svc, jobs := newTestService(t)
		svc.Validate = passValidation()
		ctx := context.Background()
		id := parkAwaitingHuman(t, jobs, "wr_ctx_landing_empty")
		dir := filepath.Join(svc.Config.EffectiveAdoptionRoot(), id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "paper.pdf")
		if err := os.WriteFile(path, pdfBytes("landing-empty"), 0o600); err != nil {
			t.Fatal(err)
		}
		candidateID, err := svc.AdoptDownloadWithContextCandidate(ctx, id, path, &BrowserDeliveryContext{
			Route: validRoute, SessionEvidence: validEvidence, PageHost: "",
		})
		if err != nil {
			t.Fatalf("adoption with empty PageHost: %v", err)
		}
		cand, err := jobs.GetCandidate(ctx, candidateID)
		if err != nil {
			t.Fatal(err)
		}
		if cand.LandingRedacted != "" {
			t.Fatalf("empty PageHost should yield empty landing, got %q (must not be bare https://)", cand.LandingRedacted)
		}
		if cand.LandingRedacted == "https://" {
			t.Fatal("landing must not be bare https:// when PageHost is empty")
		}
	})
}

func TestAdoptDownloadWithContext_UnappliedReturnsCandidateIDAndError(t *testing.T) {
	svc, jobs := newTestService(t)
	svc.Validate = passValidation()
	ctx := context.Background()
	id := parkAwaitingHuman(t, jobs, "wr_ctx_unapplied")
	dir := filepath.Join(svc.Config.EffectiveAdoptionRoot(), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := pdfBytes("unapplied-context")
	path := filepath.Join(dir, "paper.pdf")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	// Pre-insert a non-browser candidate with the same content-hash key so
	// AdoptDownloadCandidate reuses it (INSERT OR IGNORE) but the subsequent
	// ApplyBrowserDeliveryContextToCandidate WHERE source='browser' matches
	// zero rows and reports applied==false. This drives case 4 through the
	// same store API the production code uses, without adding a seam.
	sum := sha256.Sum256(body)
	sha := hex.EncodeToString(sum[:])
	key := "browser-adopt:sha256:" + sha
	if _, err := jobs.InsertCandidates(ctx, id, []job.Candidate{{
		JobID: id, Source: "fixture", URLRedacted: "https://example.test/paper.pdf",
		URLKey: key, Version: resolver.VersionPublished, AccessBasis: resolver.AccessOpen,
		ReuseLicense: "unknown", ExpectedMIME: "application/pdf", Direct: true,
		IdentityConfidence: 1,
	}}); err != nil {
		t.Fatal(err)
	}
	// Sanity: the pre-inserted row exists and is non-browser.
	var preID int64
	if err := jobs.S.DB().QueryRowContext(ctx, `SELECT id FROM candidates WHERE job_id = ? AND url_key = ?`, id, key).Scan(&preID); err != nil {
		t.Fatal(err)
	}
	if preID == 0 {
		t.Fatal("pre-inserted candidate id should be non-zero")
	}
	candidateID, err := svc.AdoptDownloadWithContextCandidate(ctx, id, path, &BrowserDeliveryContext{
		Route: "direct", SessionEvidence: "fresh_auth", PageHost: "example.test",
	})
	if err == nil {
		t.Fatal("expected error when Apply reports applied==false")
	}
	if candidateID == 0 {
		t.Fatal("unapplied context must still return a non-zero candidate id")
	}
	if candidateID != preID {
		t.Fatalf("returned candidate id %d should be the reused pre-inserted row %d", candidateID, preID)
	}
	msg := err.Error()
	if !strings.Contains(msg, id) {
		t.Fatalf("error %q must name the job %q", msg, id)
	}
	if !strings.Contains(msg, fmt.Sprintf("%d", candidateID)) {
		t.Fatalf("error %q must name candidate %d", msg, candidateID)
	}
	if !strings.Contains(msg, "browser delivery candidate") || !strings.Contains(msg, "is unavailable for job") {
		t.Fatalf("error %q should contain 'browser delivery candidate <id> is unavailable for job <id>'", msg)
	}
}

func TestAdoptDownloadRejectsWhenManualDownloadClosed(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.Validate = passValidation()
	id := parkAwaitingHuman(t, jobs, "wr_adopt_reject_closed")
	dir := filepath.Join(svc.Config.EffectiveAdoptionRoot(), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Park helper opened one manual_download; resolve it so job has ZERO open actions.
	// This is the real dismiss-window shape: sole action was manual_download and it was cancelled.
	actions, err := jobs.ListHumanActions(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	var manualID int64
	for _, a := range actions {
		if a.JobID == id && a.Kind == job.CandidateEligibleKind && a.Status == job.CandidateEligibleStatus {
			manualID = a.ID
			break
		}
	}
	if manualID == 0 {
		t.Fatal("no open manual_download to close")
	}
	if err := jobs.ResolveHumanAction(ctx, manualID, "cancelled"); err != nil {
		t.Fatal(err)
	}
	row, _ := jobs.Get(ctx, id)
	if row.State != job.StateAwaitingHuman {
		t.Fatalf("want still awaiting_human, got %s", row.State)
	}
	// Verify zero open actions now (otherwise the broader predicate would still pass)
	open, _ := jobs.ListHumanActions(ctx, true)
	hasOpen := false
	for _, a := range open {
		if a.JobID == id && a.Status == "open" {
			hasOpen = true
		}
	}
	if hasOpen {
		t.Fatal("expected zero open actions after closing sole manual_download")
	}
	pdfPath := filepath.Join(dir, "paper.pdf")
	if err := os.WriteFile(pdfPath, pdfBytes("stale pick"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = svc.AdoptDownload(ctx, id, pdfPath)
	if err == nil {
		t.Fatal("want eligibility refusal, got nil")
	}
	if !errors.Is(err, job.ErrAdoptNotAwaiting) && !errors.Is(err, job.ErrCandidateNotEligible) {
		t.Fatalf("want ErrAdoptNotAwaiting (or ErrCandidateNotEligible), got %v", err)
	}
	if !strings.Contains(err.Error(), job.AdoptAwaitingDetail) {
		t.Fatalf("want house-voice detail, got %q", err.Error())
	}
	row, _ = jobs.Get(ctx, id)
	if row.State == job.StateReady || row.ArtifactSHA256 != "" {
		t.Fatalf("stale pick promoted: state=%s artifact=%q", row.State, row.ArtifactSHA256)
	}
}

func TestAdoptDownloadRaceDismissWindowRefuses(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.Validate = passValidation()
	id := parkAwaitingHuman(t, jobs, "wr_adopt_race")
	dir := filepath.Join(svc.Config.EffectiveAdoptionRoot(), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	actions, _ := jobs.ListHumanActions(ctx, true)
	var aid int64
	for _, a := range actions {
		if a.JobID == id && a.Kind == job.CandidateEligibleKind {
			aid = a.ID
			break
		}
	}
	if aid == 0 {
		t.Fatal("no manual_download")
	}
	if err := jobs.ResolveHumanAction(ctx, aid, "cancelled"); err != nil {
		t.Fatal(err)
	}
	pdfPath := filepath.Join(dir, "race.pdf")
	if err := os.WriteFile(pdfPath, pdfBytes("race"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := svc.AdoptDownload(ctx, id, pdfPath)
	if !errors.Is(err, job.ErrAdoptNotAwaiting) && !errors.Is(err, job.ErrCandidateNotEligible) {
		t.Fatalf("race window: want ErrAdoptNotAwaiting, got %v", err)
	}
	row, _ := jobs.Get(ctx, id)
	if row.State == job.StateReady {
		t.Fatal("race: promoted despite dismissed action")
	}
}

func TestAdoptDownloadNormalPickedDeliveryStillSucceeds(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.Validate = passValidation()
	id := parkAwaitingHuman(t, jobs, "wr_adopt_normal_ok")
	dir := filepath.Join(svc.Config.EffectiveAdoptionRoot(), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	pdfPath := filepath.Join(dir, "normal.pdf")
	if err := os.WriteFile(pdfPath, pdfBytes("normal adoption"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := svc.AdoptDownload(ctx, id, pdfPath); err != nil {
		t.Fatalf("normal pick should succeed, got %v", err)
	}
	row, _ := jobs.Get(ctx, id)
	if row.State != job.StateReady || row.ArtifactSHA256 == "" {
		t.Fatalf("normal pick not promoted: %+v", row)
	}
}

// createLiveJob makes one job and leaves it in the requested live state, so
// parkForAdoption's own entry paths can be exercised. Existing adoption
// tests all start from awaiting_human, where AdoptDownload returns before ever
// calling it.
func createLiveJob(t *testing.T, jobs *job.Store, reqID string, states ...[2]string) string {
	t.Helper()
	ctx := context.Background()
	id, err := jobs.CreateRequest(ctx, reqID, work.Work{DOI: "10.1002/example"}, "", "",
		job.Policy{AccessMode: config.ModeDelegated, DesiredVersion: "any", FetchMaxBytes: 1 << 20}, nil, job.PrincipalUnknown)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range states {
		if err := jobs.Transition(ctx, id, step[0], step[1], nil); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

// TestParkForBrowserAdoptionEntryPaths covers the browser's advertised ability
// to adopt a download for a job that is still live. Each entry state must end
// awaiting_human with an open action, so the adoption fence sees a genuine
// human-awaiting action; a state with no adoption edge must be refused.
func TestParkForBrowserAdoptionEntryPaths(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		steps [][2]string
	}{
		{"queued", nil},
		{"resolving", [][2]string{{job.StateQueued, job.StateResolving}}},
		{"fetching", [][2]string{{job.StateQueued, job.StateResolving}, {job.StateResolving, job.StateFetching}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, jobs := newTestService(t)
			id := createLiveJob(t, jobs, "wr_park_"+tc.name, tc.steps...)
			if err := svc.parkForAdoption(ctx, id, "browser_download_adoption"); err != nil {
				t.Fatalf("park from %s: %v", tc.name, err)
			}
			row, err := jobs.Get(ctx, id)
			if err != nil || row.State != job.StateAwaitingHuman {
				t.Fatalf("job = %+v, %v; want awaiting_human", row, err)
			}
			seeded, err := jobs.ListHumanActionsForJob(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			var firstAction int64
			for _, action := range seeded {
				if action.Action.Status == "open" && action.Action.Kind == job.CandidateEligibleKind {
					firstAction = action.Action.ID
				}
			}
			if firstAction == 0 {
				t.Fatalf("open actions = %+v; want a %s action for the adoption fence", seeded, job.CandidateEligibleKind)
			}
			// Idempotent: a second report of the same download must not open a
			// second action or move the job again.
			if err := svc.parkForAdoption(ctx, id, "browser_download_adoption"); err != nil {
				t.Fatalf("second park: %v", err)
			}
			actions, err := jobs.ListHumanActionsForJob(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			open := make([]int64, 0, 1)
			for _, action := range actions {
				if action.Action.Status != "open" {
					continue
				}
				if action.Action.Kind != job.CandidateEligibleKind {
					t.Fatalf("open action %d has kind %q; want %s", action.Action.ID, action.Action.Kind, job.CandidateEligibleKind)
				}
				open = append(open, action.Action.ID)
			}
			// The SAME action, not a replacement: re-opening one would reset the
			// revision the browser holds and make its next resolve conflict.
			if len(open) != 1 || open[0] != firstAction {
				t.Fatalf("open actions after second park = %v, want exactly the original %d", open, firstAction)
			}
		})
	}

	t.Run("terminal", func(t *testing.T) {
		svc, jobs := newTestService(t)
		id := createLiveJob(t, jobs, "wr_park_terminal", [2]string{job.StateQueued, job.StateResolving})
		if err := jobs.Cancel(ctx, id, job.TerminalReasonBrowserCancelled); err != nil {
			t.Fatal(err)
		}
		if err := svc.parkForAdoption(ctx, id, "browser_download_adoption"); err == nil {
			t.Fatal("a terminal job was accepted for browser adoption")
		}
		row, err := jobs.Get(ctx, id)
		if err != nil || row.State != job.StateCancelled {
			t.Fatalf("job = %+v, %v; want cancelled and untouched", row, err)
		}
		if len(openActionKinds(t, jobs, id)) != 0 {
			t.Fatal("a refused adoption must open no action")
		}
	})
}

// A landing file that passed confinement can be swapped for a symlink before
// the copy opens it. The copy must refuse the swapped name rather than follow
// it and quarantine bytes from outside the adoption root.
func TestCopyHashedRefusesConfinedFileSwappedForSymlink(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("outside the adoption root"), 0o600); err != nil {
		t.Fatal(err)
	}
	landing := filepath.Join(root, "paper.pdf")
	if err := os.WriteFile(landing, []byte("%PDF-1.4 landing"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := confineToAdoptionRoots([]string{root}, landing); err != nil {
		t.Fatalf("regular landing file was not confined: %v", err)
	}
	// The swap between confinement and copy.
	if err := os.Remove(landing); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, landing); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "quarantine.tmp")
	if sha, _, err := copyHashed(landing, dst); err == nil {
		t.Fatalf("copyHashed followed a swapped symlink (sha %s)", sha)
	}
	if _, err := os.Lstat(dst); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused copy left a quarantine file: %v", err)
	}
}

// An attempt fence is applied before prepareMainAdoption can park the job or
// open a human action: a stale caller changes nothing.
func TestAdoptDownloadStaleAttemptChangesNothing(t *testing.T) {
	svc, jobs := newTestService(t)
	ctx := context.Background()
	id := parkAwaitingHuman(t, jobs, "wr_adopt_stale_attempt")
	before, err := jobs.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	err = svc.AdoptDownload(WithExpectedAttempt(ctx, 99), id, filepath.Join(svc.Config.EffectiveAdoptionRoot(), id, "x.pdf"))
	if !errors.Is(err, job.ErrMaterializationStale) {
		t.Fatalf("err=%v, want stale", err)
	}
	after, err := jobs.Events(ctx, id)
	if err != nil || len(after) != len(before) {
		t.Fatalf("stale adoption wrote events: %d -> %d (%v)", len(before), len(after), err)
	}
}

// The rejected/<job>/ directory exists to preserve the user's files. A browser
// reuses a name as soon as the first file has left the landing directory, so a
// second rejected download commonly carries the same one.
func TestAdoptDownloadRejectionKeepsEarlierRejectedFileOfTheSameName(t *testing.T) {
	svc, jobs := newTestService(t)
	svc.Validate = func(context.Context, string, string, work.Work) (pdf.ValidationReport, error) {
		return pdf.ValidationReport{
			Payload:    pdf.PayloadReport{OK: true},
			Structural: pdf.StructuralReport{Valid: true, Pages: 2},
			Text:       pdf.TextReport{Chars: 2000},
			Identity:   pdf.IdentityDecision{Result: pdf.IdentityReject},
		}, nil
	}
	id := parkAwaitingHuman(t, jobs, "wr_reject_same_name")
	root := svc.Config.EffectiveAdoptionRoot()
	dir := filepath.Join(root, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	bodies := [][]byte{pdfBytes("first rejected download"), pdfBytes("second rejected download")}
	for _, body := range bodies {
		path := filepath.Join(dir, "paper.pdf")
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := svc.AdoptDownload(context.Background(), id, path); err != nil {
			t.Fatalf("adopt: %v", err)
		}
		row, err := jobs.Get(context.Background(), id)
		if err != nil || row.State != job.StateAwaitingHuman {
			t.Fatalf("job after rejection = %+v, %v; want awaiting_human", row, err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("rejected file is still in the landing directory: %v", err)
		}
	}
	entries, err := os.ReadDir(filepath.Join(root, "rejected", id))
	if err != nil {
		t.Fatal(err)
	}
	for i, body := range bodies {
		kept := false
		for _, entry := range entries {
			got, err := os.ReadFile(filepath.Join(root, "rejected", id, entry.Name()))
			if err != nil {
				t.Fatal(err)
			}
			kept = kept || bytes.Equal(got, body)
		}
		if !kept {
			t.Errorf("rejected download %d was not preserved; rejected/ holds %d file(s)", i+1, len(entries))
		}
	}
}
