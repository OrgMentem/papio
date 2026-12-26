// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package app

import (
	"context"
	"testing"

	"papio/internal/config"
	"papio/internal/fetch"
	"papio/internal/job"
	"papio/internal/resolver"
	"papio/internal/resolvers/libkey"
)

func TestLibKeyLateHopRecovery(t *testing.T) {
	const derived = "https://publisher.example/recovered.pdf"
	for _, tc := range []struct {
		name   string
		pdf    string
		retry  bool
		reads  int
		status string
	}{
		{"retry direct PDF", libKeyFullText, true, 1, job.CandidateAccepted},
		{"expand distinct landing page", derived, false, 2, job.CandidateInvalid},
		{"retry derived PDF", derived, true, 3, job.CandidateInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			open := libKeyOpenCandidate()
			router := resolvedLookup(libkey.InstitutionResolution{OpenCandidate: open})
			svc, jobs := newLibKeyService(t, config.ModeDelegated, router)
			primary := primaryCandidate()
			primary.Landing = "https://publisher.example/empty"
			svc.Resolvers = []ResolverEntry{{Adapter: &fakeResolver{name: primary.Source, cands: []resolver.Candidate{primary}}, Policy: config.Source{Enabled: true}}}
			reader := &fakeLandingReader{pdfURLFor: map[string]string{open.Landing: derived}}
			svc.LandingReader = reader
			download := landingExpansionFetch(tc.pdf)
			attempts := 0
			svc.Fetch = func(ctx context.Context, c resolver.Candidate, path string) (fetch.Result, error) {
				if c.URL == tc.pdf {
					attempts++
					if tc.retry && attempts == 1 {
						return fetch.Result{}, &fetch.Error{Class: fetch.ClassRetryable, HTTPStatus: 503}
					}
				}
				return download(ctx, c, path)
			}
			row := processOne(t, svc, jobs)
			if tc.retry {
				if row.State != job.StateRetryWait || attempts != 1 {
					t.Fatalf("first pass: state = %s, PDF attempts = %d, want retry_wait after one attempt", row.State, attempts)
				}
				router.cached = false // restart with only the redacted candidate rows
				if err := svc.Process(ctx, row); err != nil {
					t.Fatal(err)
				}
				got, err := jobs.Get(ctx, row.ID)
				if err != nil {
					t.Fatal(err)
				}
				row = got
			}
			if row.State != job.StateReady || reader.calls != tc.reads {
				t.Fatalf("state = %s after %d landing reads, want ready after %d", row.State, reader.calls, tc.reads)
			}
			id, err := jobs.CandidateIDByKey(ctx, row.ID, open.Key())
			if err != nil {
				t.Fatal(err)
			}
			parent, err := jobs.GetCandidate(ctx, id)
			if err != nil || parent.Status != tc.status {
				t.Fatalf("LibKey candidate = %+v, %v; want %s", parent, err, tc.status)
			}
			assertNoArticleID(t, jobs, row.ID)
		})
	}
}
