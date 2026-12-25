// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"slices"
	"testing"
	"time"

	"papio/internal/app"
	"papio/internal/bootstrap"
	"papio/internal/job"
	"papio/internal/store"
	"papio/internal/triage"
)

func inboxAction(t *testing.T, system *bootstrap.System, jobID string) triage.Item {
	t.Helper()
	var snapshot triage.Snapshot
	if rpcErr := callMethod(t, Router(system), "triage.snapshot", map[string]any{"limit": 100}, &snapshot); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	for _, item := range snapshot.Items {
		if item.HumanAction != nil && item.HumanAction.JobID == jobID {
			return item
		}
	}
	t.Fatalf("no inbox item for %s in %+v", jobID, snapshot.Items)
	return triage.Item{}
}

func decideRetry(t *testing.T, system *bootstrap.System, item triage.Item, revision int64) triageDecideResult {
	t.Helper()
	var result triageDecideResult
	if rpcErr := callMethod(t, Router(system), "triage.decide", map[string]any{
		"item_id": item.ID, "op": "retry", "expected_revision": revision,
	}, &result); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	return result
}

func ageActions(t *testing.T, system *bootstrap.System, age time.Duration) {
	t.Helper()
	if _, err := system.Jobs.S.DB().Exec(`UPDATE human_actions SET created_at = ?`, store.FormatTime(time.Now().Add(-age))); err != nil {
		t.Fatal(err)
	}
}

func TestInboxRetryRedrivesAStaleParkedJob(t *testing.T) {
	system := testSystem(t)
	system.Config.Browser.OpenURLBase = "https://resolver.example.edu/openurl"
	id := bulkParkedJob(t, system, "wr_inbox_stale")

	fresh := inboxAction(t, system, id)
	if slices.Contains(fresh.Ops, "retry") {
		t.Fatalf("fresh action ops = %v, want no retry", fresh.Ops)
	}
	if result := decideRetry(t, system, fresh, fresh.HumanAction.Revision); result.Outcome != "conflict" {
		t.Fatalf("retry of a fresh action = %+v, want conflict", result)
	}

	ageActions(t, system, system.Config.Actions.EffectiveActionStaleAfter()+time.Hour)
	stale := inboxAction(t, system, id)
	if !slices.Contains(stale.Ops, "retry") {
		t.Fatalf("stale action ops = %v, want retry", stale.Ops)
	}
	if result := decideRetry(t, system, stale, stale.HumanAction.Revision+1); result.Outcome != "conflict" {
		t.Fatalf("retry at another revision = %+v, want conflict", result)
	}
	if result := decideRetry(t, system, stale, stale.HumanAction.Revision); result.Outcome != "applied" {
		t.Fatalf("retry = %+v, want applied", result)
	}
	open, err := system.Jobs.ListOpenHumanActionsForJobs(context.Background(), []string{id})
	if err != nil || len(open) != 1 || open[0].ID == stale.HumanAction.ActionID || open[0].Detail != app.InstitutionalOpenURLHandoffDetail {
		t.Fatalf("open actions = %+v, %v; want one fresh institutional handoff", open, err)
	}
	if result := decideRetry(t, system, stale, stale.HumanAction.Revision); result.Outcome != "conflict" {
		t.Fatalf("repeated retry = %+v, want conflict", result)
	}
}

func TestInboxRetryReopensAStoppedJob(t *testing.T) {
	system, id, _ := terminalAdvisorySystem(t, "wr_inbox_stopped")
	item := inboxAction(t, system, id)
	if !slices.Contains(item.Ops, "retry") {
		t.Fatalf("ops = %v, want retry", item.Ops)
	}
	if result := decideRetry(t, system, item, item.HumanAction.Revision); result.Outcome != "applied" {
		t.Fatalf("retry = %+v, want applied", result)
	}
	requireState(t, system, job.StateResolving, id)
}

// ADR-0017: a second submission could lodge a second library request.
func TestInboxNeverOffersRetryOnDocumentDelivery(t *testing.T) {
	system := testSystem(t)
	id := storeHandlerUnavailableJob(t, system, "wr_inbox_delivery", job.TerminalReasonNoEntitlement, nil)
	if _, err := system.Jobs.OpenHumanAction(context.Background(), id, job.ActionKindDocumentDelivery, "request open", job.Access(false, "")); err != nil {
		t.Fatal(err)
	}
	ageActions(t, system, 365*24*time.Hour)
	item := inboxAction(t, system, id)
	if slices.Contains(item.Ops, "retry") {
		t.Fatalf("ops = %v, want no retry", item.Ops)
	}
	if result := decideRetry(t, system, item, item.HumanAction.Revision); result.Outcome != "conflict" {
		t.Fatalf("retry = %+v, want conflict", result)
	}
	requireState(t, system, job.StateUnavailable, id)
}

func TestTriageDecideFencesTheRevisionParameter(t *testing.T) {
	router := Router(testSystem(t))
	for name, params := range map[string]map[string]any{
		"retry without revision": {"item_id": "action:1", "op": "retry"},
		"acquire with revision":  {"item_id": "hit:1:x", "op": "acquire", "expected_revision": 1},
	} {
		if rpcErr := callMethod(t, router, "triage.decide", params, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
			t.Fatalf("%s: error = %+v, want invalid_argument", name, rpcErr)
		}
	}
}
