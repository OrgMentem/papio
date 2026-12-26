// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"papio/internal/batch"
	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/work"
)

func TestReportV2AddsProvenanceAndLeavesV1Frozen(t *testing.T) {
	system := testSystem(t)
	ctx := context.Background()
	const batchID = "batch-dededededededededededededededede"
	const requestID = batchID + "-33333333333333333333333333333333"
	sha := strings.Repeat("ab", 32)
	id, err := system.Jobs.CreateRequest(ctx, requestID, work.Work{DOI: "10.1000/provenance"}, "", "", job.Policy{
		AccessMode: config.ModeConservative, DesiredVersion: "any",
	}, nil, job.PrincipalUnknown)
	if err != nil {
		t.Fatal(err)
	}
	if err := system.Jobs.UpsertArtifact(ctx, job.Artifact{SHA256: sha, SizeBytes: 1, MIME: "application/pdf", IdentityResult: "pass", Path: "/fixture/p.pdf"}); err != nil {
		t.Fatal(err)
	}
	if _, err := system.Jobs.InsertCandidates(ctx, id, []job.Candidate{{
		JobID: id, Source: "unpaywall", URLRedacted: "https://repo.example.org/p.pdf", URLKey: "p",
		Version: "published", AccessBasis: "open_access", ReuseLicense: "unknown", Direct: true,
	}}); err != nil {
		t.Fatal(err)
	}
	candidate, err := system.Jobs.NextPendingCandidate(ctx, id)
	if err != nil || candidate == nil {
		t.Fatalf("candidate = %+v, %v", candidate, err)
	}
	if err := system.Jobs.MarkCandidate(ctx, candidate.ID, job.CandidateAccepted); err != nil {
		t.Fatal(err)
	}
	if err := system.Jobs.Transition(ctx, id, job.StateQueued, job.StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	router := Router(system)
	var early batch.Provenance
	if rpcErr := callMethod(t, router, "jobs.provenance_v1", JobProvenanceParams{JobID: id}, &early); rpcErr != nil || early != (batch.Provenance{}) {
		t.Fatalf("provenance before ready = %+v, %v; want none", early, rpcErr)
	}
	if err := system.Jobs.Transition(ctx, id, job.StateResolving, job.StateReady, nil, job.WithCandidate(candidate.ID), job.WithArtifact(sha)); err != nil {
		t.Fatal(err)
	}
	if err := batch.Write(system.Config.DataDir, &batch.Manifest{
		SchemaVersion: batch.SchemaVersion, ID: batchID, CreatedAt: "2026-07-15T12:00:00Z",
		Works: []batch.ManifestWork{{RequestID: requestID, JobID: id, Status: "submitted", Work: protocol.WorkRequest{
			SchemaVersion: protocol.WorkRequestSchemaVersion, RequestID: requestID, Identifiers: &protocol.Identifiers{DOI: "10.1000/provenance"},
		}}},
	}); err != nil {
		t.Fatal(err)
	}

	want := batch.Provenance{Source: "unpaywall", AccessBasis: "open_access", Provider: "repo.example.org"}
	var report batch.Report
	if rpcErr := callMethod(t, router, "acquire.report_v2", AcquireReportParams{BatchID: batchID}, &report); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if report.Works[0].Provenance != want || report.Summary.BySource["unpaywall"] != 1 {
		t.Fatalf("v2 report = %+v", report)
	}
	var single batch.Provenance
	if rpcErr := callMethod(t, router, "jobs.provenance_v1", JobProvenanceParams{JobID: id}, &single); rpcErr != nil || single != want {
		t.Fatalf("jobs.provenance_v1 = %+v, %v; want %+v", single, rpcErr, want)
	}
	if rpcErr := callMethod(t, router, "jobs.provenance_v1", JobProvenanceParams{JobID: "job_missing"}, nil); rpcErr == nil || rpcErr.Code != "not_found" {
		t.Fatalf("missing job = %+v, want not_found", rpcErr)
	}

	// An installed CLI decodes acquire.report strictly: no key may be added.
	var legacy struct {
		Summary map[string]json.RawMessage   `json:"summary"`
		Works   []map[string]json.RawMessage `json:"works"`
		BatchID string                       `json:"batch_id"`
		Created string                       `json:"created_at"`
	}
	if rpcErr := callMethod(t, router, "acquire.report", AcquireReportParams{BatchID: batchID}, &legacy); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if len(legacy.Summary) != 2 {
		t.Errorf("acquire.report summary keys = %v, want total and outcomes only", legacy.Summary)
	}
	for _, key := range []string{"source", "access_basis", "provider"} {
		if _, ok := legacy.Works[0][key]; ok {
			t.Errorf("acquire.report gained %q; an older CLI would reject it", key)
		}
	}
}
