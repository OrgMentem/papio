// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package app

import (
	"context"
	"testing"
	"time"

	"papio/internal/budget"
	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/store"
	"papio/internal/work"
)

func queueClassRequest(id string) protocol.WorkRequest {
	return protocol.WorkRequest{
		SchemaVersion: protocol.WorkRequestSchemaVersion, RequestID: id,
		Identifiers: &protocol.Identifiers{DOI: "10.1000/" + id},
	}
}

func TestSubmissionPathsMapToQueueClasses(t *testing.T) {
	svc, jobs := newTestService(t)
	ctx := context.Background()
	for name, tc := range map[string]struct {
		submit func(protocol.WorkRequest) (string, error)
		want   job.QueueClass
	}{
		"unstated":         {func(wr protocol.WorkRequest) (string, error) { return svc.Submit(ctx, wr) }, job.QueueNormal},
		"once":             {func(wr protocol.WorkRequest) (string, error) { return svc.SubmitOnceWithAutoImport(ctx, wr, nil) }, job.QueueBackground},
		"once-interactive": {func(wr protocol.WorkRequest) (string, error) { return svc.SubmitOnceInteractive(ctx, wr, nil) }, job.QueueInteractive},
	} {
		t.Run(name, func(t *testing.T) {
			id, err := tc.submit(queueClassRequest("request-" + name))
			if err != nil {
				t.Fatal(err)
			}
			status, err := jobs.QueueStatus(ctx, id)
			if err != nil || status == nil || status.Class != tc.want {
				t.Fatalf("queue status = %+v, %v; want %q", status, err, tc.want)
			}
		})
	}
	if got := (SubmitOptions{RecheckOf: "job_old"}).queueClass(); got != job.QueueBackground {
		t.Fatalf("recheck class = %q, want %q", got, job.QueueBackground)
	}
}

// The class picks the next job; it buys nothing after that. An interactive job
// meets the same closed budget, parks, and leaves the worker to the others.
func TestInteractiveJobStillParksOnAClosedBudget(t *testing.T) {
	svc, jobs := newTestService(t)
	now := time.Date(2026, 8, 15, 10, 0, 0, 0, time.UTC)
	svc.Now = func() time.Time { return now }
	svc.Budgets = budget.New(jobs.S, budget.WithNow(svc.Now))
	stubProcessDeps(svc)
	ctx := context.Background()
	policy := config.Source{Enabled: true, MaxCostUSD: 1}
	svc.Config.Sources["fixture"] = policy
	if err := svc.Budgets.Acquire(ctx, "fixture", policy, 0.6); err != nil {
		t.Fatal(err)
	}
	svc.Resolvers = []ResolverEntry{{Adapter: &fakeResolver{name: "fixture"}, Policy: policy, EstimatedCost: 0.6}}
	svc.MetadataEnrichers, svc.Discovery = nil, nil

	submit := func(name string, class job.QueueClass) string {
		t.Helper()
		created, err := jobs.CreateRequestForWork(ctx, "wr_"+name, work.Work{Title: name}, "", "", testPolicy(), nil,
			job.Attribution{QueueClass: class}, false)
		if err != nil {
			t.Fatal(err)
		}
		return created.JobID
	}
	bulk := submit("Bulk paper", job.QueueBackground)
	asked := submit("Asked paper", job.QueueInteractive)

	row, err := jobs.ClaimNext(ctx, "worker", time.Minute)
	if err != nil || row == nil || row.ID != asked {
		t.Fatalf("ClaimNext = %+v, %v; want the interactive job", row, err)
	}
	if err := svc.Process(ctx, row); err != nil {
		t.Fatal(err)
	}
	if row, err = jobs.Get(ctx, asked); err != nil || row.State != job.StateRetryWait || row.LeaseOwner != "" {
		t.Fatalf("interactive job = %+v, %v; want it parked without a lease", row, err)
	}
	if detail := retryWaitDetail(t, jobs, asked); detail["retry_kind"] != retryKindSourceGate {
		t.Fatalf("retry_kind = %v, want %q", detail["retry_kind"], retryKindSourceGate)
	}
	// The month boundary is fixed by the test clock, so hold the park past the
	// wall clock the store reads.
	if _, err := jobs.S.DB().Exec(`UPDATE jobs SET retry_at = ? WHERE id = ?`, store.FormatTime(time.Now().Add(time.Hour)), asked); err != nil {
		t.Fatal(err)
	}
	if row, err = jobs.ClaimNext(ctx, "worker", time.Minute); err != nil || row == nil || row.ID != bulk {
		t.Fatalf("ClaimNext = %+v, %v; want the bulk job while the interactive one is parked", row, err)
	}
}
