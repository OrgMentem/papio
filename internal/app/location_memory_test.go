// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package app

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"papio/internal/config"
	"papio/internal/fetch"
	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/resolver"
)

func locationRoute(url string) resolver.Candidate {
	return resolver.Candidate{
		Source: "fixture", URL: url, Version: resolver.VersionPublished, AccessBasis: resolver.AccessOpen,
		ReuseLicense: "unknown", ExpectedMIME: "application/pdf", Direct: true, IdentityConfidence: 1,
	}
}

// locationService serves cands from one source and records each fetched URL.
// A URL for which dead reports true is permanently missing.
func locationService(t *testing.T, dead func(string) bool, cands ...resolver.Candidate) (*Service, *fakeResolver, *[]string) {
	t.Helper()
	svc, _ := newTestService(t)
	adapter := &fakeResolver{name: "fixture", cands: cands}
	svc.Resolvers = []ResolverEntry{{Adapter: adapter, Policy: config.Source{Enabled: true}}}
	svc.Validate = passValidation()
	var tried []string
	downloads := 0
	download := fakeDownload(&downloads)
	svc.Fetch = func(ctx context.Context, c resolver.Candidate, path string) (fetch.Result, error) {
		tried = append(tried, c.URL)
		if dead(c.URL) {
			return fetch.Result{}, &fetch.Error{Class: fetch.ClassInvalid, HTTPStatus: 404, Msg: "not found"}
		}
		return download(ctx, c, path)
	}
	return svc, adapter, &tried
}

// acquireLocation runs one job for pmid to ready and returns the URLs it tried.
// A PMID work has no DOI, so the verified-file cache cannot answer it.
func acquireLocation(t *testing.T, svc *Service, requestID, pmid string, tried *[]string) (*job.Row, []string) {
	t.Helper()
	ctx := context.Background()
	*tried = nil
	id, err := svc.Submit(ctx, protocol.WorkRequest{
		SchemaVersion: protocol.WorkRequestSchemaVersion, RequestID: requestID,
		Identifiers: &protocol.Identifiers{PMID: pmid}, DesiredVersion: "any",
	})
	if err != nil {
		t.Fatal(err)
	}
	row, err := svc.Jobs.ClaimNext(ctx, "worker", time.Minute)
	if err != nil || row == nil || row.ID != id {
		t.Fatalf("claim = %+v, %v", row, err)
	}
	if err := svc.Process(ctx, row); err != nil {
		t.Fatal(err)
	}
	row, err = svc.Jobs.Get(ctx, id)
	if err != nil || row.State != job.StateReady {
		t.Fatalf("job = %+v, %v", row, err)
	}
	return row, *tried
}

func TestVerifiedLocationIsTriedFirstByALaterJobForTheSameWork(t *testing.T) {
	// The first location tried is dead, so the default order costs a request.
	first := ""
	svc, adapter, tried := locationService(t, func(url string) bool {
		if first == "" {
			first = url
		}
		return url == first
	}, locationRoute("http://one.example/paper.pdf"), locationRoute("http://two.example/paper.pdf"))

	_, learned := acquireLocation(t, svc, "wr_location_01", "11111111", tried)
	if len(learned) != 2 {
		t.Fatalf("first job tried %v, want both locations", learned)
	}
	row, repeated := acquireLocation(t, svc, "wr_location_02", "11111111", tried)
	if !slices.Equal(repeated, learned[1:]) {
		t.Fatalf("second job tried %v, want only %v", repeated, learned[1:])
	}
	candidate, err := svc.Jobs.GetCandidate(context.Background(), row.SelectedCandidateID)
	if err != nil || !strings.Contains(candidate.RankEvidence, strings.TrimSpace(verifiedLocationEvidence)) {
		t.Fatalf("candidate = %+v, %v; want the preference recorded", candidate, err)
	}

	// Another work keeps the default order.
	if _, other := acquireLocation(t, svc, "wr_location_03", "22222222", tried); !slices.Equal(other, learned) {
		t.Fatalf("other work tried %v, want default order %v", other, learned)
	}

	// Expired memory gives the default order back.
	now := svc.Now
	svc.Now = func() time.Time { return now().Add(locationMemoryTTL + time.Hour) }
	if _, expired := acquireLocation(t, svc, "wr_location_04", "11111111", tried); !slices.Equal(expired, learned) {
		t.Fatalf("expired memory tried %v, want default order %v", expired, learned)
	}
	svc.Now = now

	// A location that no source supplies in this pass is never contacted.
	adapter.cands = []resolver.Candidate{
		locationRoute("https://three.example/paper.pdf"), locationRoute("https://four.example/paper.pdf"),
	}
	if _, fresh := acquireLocation(t, svc, "wr_location_05", "11111111", tried); len(fresh) != 1 || slices.Contains(learned, fresh[0]) {
		t.Fatalf("job tried %v, want one freshly supplied location", fresh)
	}
}

func TestVerifiedLocationDoesNotOutrankABetterRoute(t *testing.T) {
	better := locationRoute("https://better.example/paper.pdf")
	for name, weaken := range map[string]func(*resolver.Candidate){
		"version":    func(c *resolver.Candidate) { c.Version = resolver.VersionPreprint },
		"access":     func(c *resolver.Candidate) { c.AccessBasis = resolver.AccessInstitutional },
		"confidence": func(c *resolver.Candidate) { c.IdentityConfidence = 0.7 },
		"license":    func(c *resolver.Candidate) { better.ReuseLicense = "cc-by-4.0" },
		// Below the two decimals that rank evidence prints.
		"cost": func(c *resolver.Candidate) { c.CostUSD = 0.001 },
	} {
		t.Run(name, func(t *testing.T) {
			better.ReuseLicense = "unknown"
			remembered := locationRoute("https://remembered.example/paper.pdf")
			weaken(&remembered)
			betterIsDead := true
			svc, _, tried := locationService(t, func(url string) bool {
				return betterIsDead && url == better.URL
			}, remembered, better)

			if _, learned := acquireLocation(t, svc, "wr_better_001", "11111111", tried); !slices.Equal(learned, []string{better.URL, remembered.URL}) {
				t.Fatalf("first job tried %v", learned)
			}
			betterIsDead = false
			if _, got := acquireLocation(t, svc, "wr_better_002", "11111111", tried); !slices.Equal(got, []string{better.URL}) {
				t.Fatalf("second job tried %v, want the better route first", got)
			}
		})
	}
}
