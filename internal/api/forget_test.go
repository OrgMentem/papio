// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"papio/internal/doctor"
	"papio/internal/job"
	"papio/internal/work"
)

func TestForgetAPIReturnsATombstoneAndKeepsDoctorPassing(t *testing.T) {
	system := testSystem(t)
	ctx := context.Background()
	body := []byte("%PDF-1.4\nforget api\n%%EOF")
	digest := sha256.Sum256(body)
	sha := hex.EncodeToString(digest[:])
	id, err := system.Jobs.CreateRequest(ctx, "wr_forget_api", work.Work{DOI: "10.1000/forget-api", Title: "Forget API"}, "", "", job.Policy{AccessMode: "conservative", FetchMaxBytes: 1 << 20}, nil, job.PrincipalCLI)
	if err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(t.TempDir(), "a.pdf")
	if err := os.WriteFile(staged, body, 0o600); err != nil {
		t.Fatal(err)
	}
	path, _, err := system.Artifacts.Promote(staged, sha)
	if err != nil {
		t.Fatal(err)
	}
	if err := system.Jobs.UpsertArtifact(ctx, job.Artifact{SHA256: sha, SizeBytes: int64(len(body)), MIME: "application/pdf", IdentityResult: "pass", Path: path}); err != nil {
		t.Fatal(err)
	}
	if err := system.Jobs.Transition(ctx, id, job.StateQueued, job.StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	if err := system.Jobs.Transition(ctx, id, job.StateResolving, job.StateReady, nil, job.WithArtifact(sha)); err != nil {
		t.Fatal(err)
	}
	router := Router(system)
	verdicts := func() map[string]string {
		out := map[string]string{}
		for _, check := range doctor.Run(ctx, system.Config, system.Store, system.PDFCapability, "", nil).Checks {
			out[check.Name] = check.Status
		}
		return out
	}
	before := verdicts()

	if rpcErr := callMethod(t, router, "jobs.forget_v1", map[string]any{"job_id": id, "confirmed": false}, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
		t.Fatalf("unconfirmed forget = %+v", rpcErr)
	}
	if rpcErr := callMethod(t, router, "jobs.forget_v1", map[string]any{"job_id": "job_missing", "confirmed": true}, nil); rpcErr == nil || rpcErr.Code != "not_found" {
		t.Fatalf("forgetting an unknown job = %+v", rpcErr)
	}
	var result job.ForgetResult
	if rpcErr := callMethod(t, router, "jobs.forget_v1", map[string]any{"job_id": id, "confirmed": true}, &result); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if !result.Changed {
		t.Fatalf("forget = %+v", result)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("artifact file: %v", err)
	}
	var detail JobDetail
	if rpcErr := callMethod(t, router, "jobs.get", map[string]string{"job_id": id}, &detail); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if detail.Job.State != job.StateCancelled || detail.Job.TerminalReason != "forgotten" || detail.Job.Work.DOI != "" {
		t.Fatalf("tombstone = %+v", detail.Job)
	}
	var listed []job.Row
	if rpcErr := callMethod(t, router, "jobs.list", map[string]any{}, &listed); rpcErr != nil || len(listed) != 0 {
		t.Fatalf("status still counts the forgotten job: %+v, %+v", listed, rpcErr)
	}
	after := verdicts()
	if after["database"] != doctor.Pass {
		t.Fatalf("doctor = %+v", after)
	}
	for name, status := range before {
		if status == doctor.Pass && after[name] != doctor.Pass {
			t.Errorf("doctor check %s went from pass to %s", name, after[name])
		}
	}
}
