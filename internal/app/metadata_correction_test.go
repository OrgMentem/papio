// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"papio/internal/config"
	"papio/internal/enrich"
	"papio/internal/job"
	"papio/internal/pdf"
	"papio/internal/protocol"
	"papio/internal/resolver"
	"papio/internal/work"
)

const correctionTitle = "Field Surveys of Coastal Forests"

// Use the actual Crossref parser without sending the fixture to a provider.
type correctionClient struct {
	calls     int
	searches  int
	ambiguous bool
	onSearch  func()
}

func (c *correctionClient) Do(r *http.Request) (*http.Response, error) {
	c.calls++
	const match = `{"DOI":"10.1002/right","title":["Field Surveys of Coastal Forests"],"author":[{"family":"Smith","given":"Ada"}]}`
	var body string
	switch r.URL.Path {
	case "/works/10.1002/example":
		body = `{"DOI":"10.1002/example","title":["Particle detectors"],"author":[{"family":"Jones"}]}`
	case "/works":
		c.searches++
		if c.onSearch != nil {
			c.onSearch()
		}
		items := match
		if c.ambiguous {
			items += "," + strings.Replace(match, "right", "second", 1)
		}
		body = `{"items":[` + items + `]}`
	case "/works/10.1002/right":
		body = match
	default:
		return nil, errors.New("unexpected fixture request")
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"message":` + body + `}`))}, nil
}

func correctionFixture(t *testing.T) (*Service, *correctionClient, protocol.WorkRequest) {
	t.Helper()
	s, _ := newTestService(t)
	client := &correctionClient{}
	s.Enricher = enrich.NewWithOptions(enrich.Options{Client: client})
	s.Fetch = fakeDownload(new(int))
	s.Validate = passValidation()
	wr := doiRequest("wr_correction_001")
	wr.Title, wr.Authors = correctionTitle, []string{"Ada Smith"}
	return s, client, wr
}

func processCorrection(t *testing.T, s *Service, id string) *job.Row {
	t.Helper()
	ctx := context.Background()
	row, err := s.Jobs.Claim(ctx, id, "worker", time.Minute)
	if err != nil || row == nil {
		t.Fatalf("claim: %+v, %v", row, err)
	}
	if err := s.Process(ctx, row); err != nil {
		t.Fatal(err)
	}
	row, err = s.Jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func correctionChild(t *testing.T, s *Service, id string) *job.Row {
	t.Helper()
	ctx := context.Background()
	events, err := s.Jobs.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var child string
	for _, event := range events {
		if event["kind"] != "job.metadata_corrected" {
			continue
		}
		detail := event["detail"].(map[string]any)
		if child != "" || detail["existing"] != false || detail["original_doi"] != "10.1002/example" || detail["corrected_doi"] != "10.1002/right" {
			t.Fatalf("bad correction: %+v", events)
		}
		child, _ = detail["new_job_id"].(string)
	}
	row, err := s.Jobs.Get(ctx, child)
	if err != nil || row.State != job.StateQueued || row.Work.DOI != "10.1002/right" {
		t.Fatalf("replacement: %+v, %v; events=%v", row, err, events)
	}
	anchor, err := s.Jobs.SubmittedIdentity(ctx, child)
	if err != nil || !correctedDOI(anchor) || !anchor.Fields["authors"] || !anchor.Fields["title"] || anchor.Fields["year"] {
		t.Fatalf("replacement anchor: %+v, %v", anchor, err)
	}
	created, err := s.Jobs.Events(ctx, child)
	if err != nil || len(created) == 0 || created[0]["detail"].(map[string]any)["correction_of"] != id {
		t.Fatalf("replacement link: %+v, %v", created, err)
	}
	original, err := s.Jobs.Get(ctx, id)
	if err != nil || original.State != job.StateUnavailable || original.Work.DOI != "10.1002/example" || original.ArtifactSHA256 != "" {
		t.Fatalf("original: %+v, %v", original, err)
	}
	if d := job.Diagnose(original, nil, events); d.CanRetry || !strings.Contains(d.Next, child) {
		t.Fatalf("missing replacement in diagnosis: %+v", d)
	}
	return row
}

func TestCitationCorrectionReacquiresAgainstOriginalByline(t *testing.T) {
	ctx := context.Background()
	for _, valid := range []bool{true, false} {
		t.Run(map[bool]string{true: "corroborated", false: "DOI alone"}[valid], func(t *testing.T) {
			s, client, wr := correctionFixture(t)
			s.Config.Zotio.AutoImport = true
			auto := false
			wr.Tags = []string{"survey"}
			wr.Collection = "Research"
			wr.Identifiers.DOI = "10.1002/EXAMPLE"
			result, err := s.SubmitWithOptionsAs(ctx, job.PrincipalMCP, wr, SubmitOptions{AutoImport: &auto, Consumer: "survey"})
			if err != nil {
				t.Fatal(err)
			}
			original := processCorrection(t, s, result.JobID)
			child := correctionChild(t, s, result.JobID)
			if child.Policy.AutoImport || !reflect.DeepEqual(original.Policy, child.Policy) {
				t.Fatalf("filing policy changed: %+v -> %+v", original.Policy, child.Policy)
			}
			if p, err := s.Jobs.Principal(ctx, child.ID); err != nil || p != job.PrincipalMCP {
				t.Fatalf("principal=%s, %v", p, err)
			}
			a, err := s.Jobs.SubmittedIdentity(ctx, original.ID)
			if err != nil || len(a.Identifiers) != 1 || a.Identifiers[0].Raw != wr.Identifiers.DOI || a.Identifiers[0].Provenance != job.ProvenanceSubmitted {
				t.Fatalf("lost original evidence: %+v, %v", a, err)
			}
			adapter := &fakeResolver{name: "fixture", cands: []resolver.Candidate{{
				Source: "fixture", URL: "https://example.test/paper.pdf", ResolvedWork: child.Work,
				Version: resolver.VersionPublished, AccessBasis: resolver.AccessOpen, ExpectedMIME: "application/pdf",
				Direct: true, IdentityConfidence: 1, Authority: resolver.AuthorityExactEcho, ReuseLicense: "unknown",
			}}}
			s.Resolvers = []ResolverEntry{{Adapter: adapter, Policy: config.Source{Enabled: true}}}
			s.Validate = func(ctx context.Context, path, mime string, target work.Work) (pdf.ValidationReport, error) {
				report, err := passValidation()(ctx, path, mime, target)
				report.Text.Excerpt = "Particle detectors\nC Jones\nDOI: 10.1002/right\n"
				if valid {
					report.Text.Excerpt = correctionTitle + "\nAda Smith\nDOI: 10.1002/right\n"
				}
				return report, err
			}
			got := processCorrection(t, s, child.ID)
			if (got.State == job.StateReady) != valid || (got.ArtifactSHA256 != "") != valid ||
				len(adapter.requested) == 0 || adapter.requested[0].DOI != child.Work.DOI {
				t.Fatalf("incorrect artifact decision: %+v", got)
			}
			// Rejected bytes may still trigger an ordinary version lookup.
			if client.searches != 1 {
				t.Fatalf("correction searches: %d", client.searches)
			}
		})
	}
}

func TestCitationCorrectionRecheckRetainsVerifiedProvenance(t *testing.T) {
	ctx := context.Background()
	s, _, wr := correctionFixture(t)
	id, err := s.Submit(ctx, wr)
	if err != nil {
		t.Fatal(err)
	}
	processCorrection(t, s, id)
	child := correctionChild(t, s, id)
	if err := s.Jobs.Transition(ctx, child.ID, job.StateQueued, job.StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Jobs.Transition(ctx, child.ID, job.StateResolving, job.StateUnavailable, nil,
		job.WithTerminalReason(job.TerminalReasonNoLegalCandidates)); err != nil {
		t.Fatal(err)
	}
	recheck, err := s.Jobs.CreateRecheckRequestForWork(ctx, child.WorkRequestID, child.Work, "", "",
		child.Policy, nil, job.Attribution{}, child.ID, 30)
	if err != nil || recheck.Existing {
		t.Fatalf("recheck=%+v err=%v", recheck, err)
	}
	for _, id := range []string{child.ID, recheck.JobID} {
		anchor, err := s.Jobs.SubmittedIdentity(ctx, id)
		if err != nil || !correctedDOI(anchor) {
			t.Fatalf("%s lost its independent byline requirement: %+v, %v", id, anchor, err)
		}
	}
}

func TestCitationCorrectionParkRecovery(t *testing.T) {
	ctx := context.Background()
	for _, scenario := range []string{"recover", "ambiguous", "stale", "other diagnosis", "duplicate"} {
		t.Run(scenario, func(t *testing.T) {
			s, client, wr := correctionFixture(t)
			limit := 2.0
			wr.MaxCostUSD = &limit
			id, err := s.Submit(ctx, wr)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Jobs.Transition(ctx, id, job.StateQueued, job.StateResolving, nil); err != nil {
				t.Fatal(err)
			}
			if err := s.Jobs.ReserveCost(ctx, id, "fixture", 0.75, &limit); err != nil {
				t.Fatal(err)
			}
			diagnosis := job.DiagnosisReasonWrongWork
			if scenario == "other diagnosis" {
				diagnosis = job.DiagnosisReasonProviderAdapterDrift
			}
			if err := s.Jobs.ParkWithHumanAction(ctx, id, job.StateResolving, job.StateAwaitingHuman, "manual_download", "fixture", nil,
				job.Access(true, "landing_page"), job.WithHumanActionDiagnosis(diagnosis)); err != nil {
				t.Fatal(err)
			}
			client.ambiguous = scenario == "ambiguous"
			if scenario == "stale" {
				client.onSearch = func() {
					if _, err := s.Jobs.S.DB().Exec(`UPDATE human_actions SET revision=revision+1 WHERE job_id=?`, id); err != nil {
						t.Fatal(err)
					}
				}
			}
			if scenario == "duplicate" {
				other := doiRequest("wr_other_001")
				other.Identifiers.DOI = "10.1002/right"
				if _, err := s.Submit(ctx, other); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				s.Jobs = &job.Store{S: s.Jobs.S}
				if err := s.HandoffRepairer().RunDue(ctx); err != nil {
					t.Fatal(err)
				}
			}
			open, err := s.Jobs.ListOpenHumanActionsForJobs(ctx, []string{id})
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "recover" {
				child := correctionChild(t, s, id)
				if len(open) != 0 || client.calls != 3 || child.Policy.MaxCostUSD == nil || *child.Policy.MaxCostUSD != 1.25 {
					t.Fatalf("open=%v requests=%d policy=%+v", open, client.calls, child.Policy)
				}
				return
			}
			if len(open) != 1 || (scenario == "other diagnosis" && client.calls != 0) || (scenario == "ambiguous" && client.calls != 2) {
				t.Fatalf("unsafe recovery: open=%v requests=%d", open, client.calls)
			}
			rows, err := s.Jobs.List(ctx, job.StateQueued, 10)
			wantQueued := 0
			if scenario == "duplicate" {
				wantQueued = 1
			}
			if err != nil || len(rows) != wantQueued {
				t.Fatalf("unexpected replacements: %+v, %v", rows, err)
			}
		})
	}
}

func TestCitationCorrectionHonorsBindingAndSourcePolicy(t *testing.T) {
	for _, scenario := range []string{"doi only", "denied", "PMID", "explicit target"} {
		t.Run(scenario, func(t *testing.T) {
			s, client, wr := correctionFixture(t)
			wantChecks := 0
			switch scenario {
			case "doi only":
				wr.Title, wr.Authors = "", nil
			case "denied":
				wr.SourcesDeny = []string{config.SourceCrossrefMetadata}
			case "PMID":
				wr.Identifiers.PMID = "123456"
				wantChecks = 1
			case "explicit target":
				wr.ZotioItemKey = "ABCDEF23"
				wantChecks = 1
			}
			ctx := context.Background()
			id, err := s.Submit(ctx, wr)
			if err != nil {
				t.Fatal(err)
			}
			// Keep the test independent of ordinary typed version lookups.
			row, err := s.Jobs.Get(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Jobs.Transition(ctx, id, row.State, job.StateResolving, nil); err != nil {
				t.Fatal(err)
			}
			row, err = s.Jobs.Get(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			anchor, err := s.Jobs.SubmittedIdentity(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			settled, err := s.checkCitation(ctx, row, anchor, nil)
			if err != nil || settled != (wantChecks == 1) || client.calls != wantChecks {
				t.Fatalf("settled=%v calls=%d err=%v", settled, client.calls, err)
			}
			if queued, err := s.Jobs.List(ctx, job.StateQueued, 10); err != nil || len(queued) != 0 {
				t.Fatalf("unexpected replacement: %+v, %v", queued, err)
			}
		})
	}
}
