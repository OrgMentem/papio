// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"papio/internal/bootstrap"
	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/triage"
	"papio/internal/watch"
	"papio/internal/work"
)

func reviewActionForBatch(t *testing.T, system *bootstrap.System, requestID string) (string, job.HumanAction) {
	t.Helper()
	ctx := context.Background()
	id, err := system.Jobs.CreateRequest(ctx, requestID, work.Work{DOI: "10.1000/" + requestID}, "", "", job.Policy{
		AccessMode: config.ModeConservative, DesiredVersion: "any",
	}, nil, job.PrincipalCLI)
	if err != nil {
		t.Fatal(err)
	}
	for _, edge := range [][2]string{
		{job.StateQueued, job.StateResolving}, {job.StateResolving, job.StateFetching},
		{job.StateFetching, job.StateValidating}, {job.StateValidating, job.StateNeedsReview},
	} {
		if err := system.Jobs.Transition(ctx, id, edge[0], edge[1], nil); err != nil {
			t.Fatal(err)
		}
	}
	actionID, err := system.Jobs.OpenHumanAction(ctx, id, "verify_identity", "synthetic review", job.Access(false, ""))
	if err != nil {
		t.Fatal(err)
	}
	return id, openActionByID(t, system, actionID)
}

func TestTriageBatchRPCAppliesEachEntryOnItsOwn(t *testing.T) {
	system, watchID := watchRunnerFixture(t, errors.New("discovery must not run"))
	ctx := context.Background()
	if _, err := system.Watches.RecordDigest(ctx, watchID, time.Now(), []watch.DigestEntry{
		{WorkKey: "10.1000/batch-hit", DOI: "10.1000/batch-hit", Title: "Hit"},
	}); err != nil {
		t.Fatal(err)
	}
	rejectedJob, rejected := reviewActionForBatch(t, system, "batch_reject")
	keptJob, kept := reviewActionForBatch(t, system, "batch_stale")

	var page struct {
		Results   []TriageBatchResult `json:"results"`
		Truncated bool                `json:"truncated"`
	}
	if rpcErr := callMethod(t, Router(system), TriageBatchMethod, TriageBatchParams{Entries: []TriageBatchEntry{
		{ItemID: fmt.Sprintf("hit:%d:10.1000/batch-hit", watchID), Op: "dismiss"},
		{ItemID: fmt.Sprintf("action:%d", kept.ID), Op: "reject", ExpectedRevision: kept.Revision + 1},
		{ItemID: fmt.Sprintf("action:%d", rejected.ID), Op: "reject", ExpectedRevision: rejected.Revision},
		{ItemID: triage.PdfGrabIDPrefix + "grab_1", Op: "dismiss"},
		{ItemID: triage.RetractionIDPrefix + "10.1000/x", Op: "dismiss"},
		{ItemID: "action:999999", Op: "dismiss"},
	}}, &page); rpcErr != nil {
		t.Fatalf("batch = %#v", rpcErr)
	}
	want := []string{"applied", "conflict", "applied", "error", "error", "error"}
	if len(page.Results) != len(want) || page.Truncated {
		t.Fatalf("page = %+v", page)
	}
	for i, outcome := range want {
		// A missing action has no revision to compare, and how the store
		// names that is its own business; it must only not apply.
		if i == 5 {
			if page.Results[i].Outcome == "applied" {
				t.Fatalf("missing action reported applied: %+v", page.Results[i])
			}
			continue
		}
		if page.Results[i].Outcome != outcome {
			t.Fatalf("result %d = %+v, want %s", i, page.Results[i], outcome)
		}
	}
	if got := page.Results[2]; got.JobID != rejectedJob || got.JobState != job.StateCancelled {
		t.Fatalf("rejected result = %+v, want %s cancelled", got, rejectedJob)
	}
	if row, err := system.Jobs.Get(ctx, keptJob); err != nil || row.State != job.StateNeedsReview {
		t.Fatalf("stale review's job = %+v, %v, want it untouched", row, err)
	}
}

func TestTriageBatchRPCRefusesMalformedBatches(t *testing.T) {
	system := testSystem(t)
	router := Router(system)
	tooMany := make([]TriageBatchEntry, protocol.MaxTriageDecideBatch+1)
	for i := range tooMany {
		tooMany[i] = TriageBatchEntry{ItemID: fmt.Sprintf("hit:1:%d", i), Op: "dismiss"}
	}
	for name, entries := range map[string][]TriageBatchEntry{
		"empty":     {},
		"too many":  tooMany,
		"accept":    {{ItemID: "action:1", Op: "accept", ExpectedRevision: 1}},
		"duplicate": {{ItemID: "hit:1:a", Op: "acquire"}, {ItemID: "hit:1:a", Op: "dismiss"}},
	} {
		if rpcErr := callMethod(t, router, TriageBatchMethod, TriageBatchParams{Entries: entries}, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
			t.Fatalf("%s = %#v, want invalid_argument", name, rpcErr)
		}
	}
}
