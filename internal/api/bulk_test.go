// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"papio/internal/bootstrap"
	"papio/internal/ipc"
	"papio/internal/job"
	"papio/internal/store"
	"papio/internal/work"
)

// bulkUnavailableJob seeds one unavailable job with one candidate at host.
func bulkUnavailableJob(t *testing.T, system *bootstrap.System, requestID, host string, reason job.TerminalReason) string {
	t.Helper()
	id := storeHandlerUnavailableJob(t, system, requestID, reason, nil)
	if _, err := system.Jobs.InsertCandidates(context.Background(), id, []job.Candidate{{
		JobID: id, Source: "unpaywall", URLRedacted: "https://" + host + "/paper.pdf", URLKey: requestID,
		Version: "published", AccessBasis: "open_access", ReuseLicense: "unknown",
	}}); err != nil {
		t.Fatal(err)
	}
	return id
}

// bulkParkedJob parks one job on a manual download, which redrive replaces.
func bulkParkedJob(t *testing.T, system *bootstrap.System, requestID string) string {
	t.Helper()
	return bulkJobParkedOn(t, system, requestID, "manual_download")
}

func bulkJobParkedOn(t *testing.T, system *bootstrap.System, requestID, kind string) string {
	t.Helper()
	ctx := context.Background()
	id, err := system.Jobs.CreateRequest(ctx, requestID, work.Work{DOI: "10.1000/" + requestID}, "", "",
		job.Policy{AccessMode: "delegated", DesiredVersion: "any", FetchMaxBytes: 1 << 20}, nil, job.PrincipalCLI)
	if err != nil {
		t.Fatal(err)
	}
	if err := system.Jobs.Transition(ctx, id, job.StateQueued, job.StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	if err := system.Jobs.ParkWithHumanAction(ctx, id, job.StateResolving, job.StateAwaitingHuman,
		kind, "synthetic park", nil, job.Access(true, "landing_page")); err != nil {
		t.Fatal(err)
	}
	return id
}

func runBulk(t *testing.T, system *bootstrap.System, params BulkParams) BulkPage {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	data, rpcErr := Router(system).Handle(context.Background(), ipc.Request{Method: "jobs.bulk_v1", Params: raw})
	if rpcErr != nil {
		t.Fatalf("jobs.bulk_v1 %+v: %+v", params, rpcErr)
	}
	var page BulkPage
	if err := ipc.DecodeResult(data, &page); err != nil {
		t.Fatalf("result does not decode strictly: %v (%s)", err, data)
	}
	return page
}

func bulkIDs(page BulkPage, outcome string) []string {
	var ids []string
	for _, row := range page.Jobs {
		if row.Outcome == outcome {
			ids = append(ids, row.JobID)
		}
	}
	slices.Sort(ids)
	return ids
}

func requireState(t *testing.T, system *bootstrap.System, want string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		row, err := system.Jobs.Get(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if row.State != want {
			t.Fatalf("job %s is %s, want %s", id, row.State, want)
		}
	}
}

func eventCount(t *testing.T, system *bootstrap.System) int {
	t.Helper()
	var count int
	if err := system.Jobs.S.DB().QueryRow(`SELECT COUNT(*) FROM events`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestBulkRetryActsOnOneFailureGroup(t *testing.T) {
	system := testSystem(t)
	var want []string
	for i := range 20 {
		want = append(want, bulkUnavailableJob(t, system, fmt.Sprintf("wr_bulk_%02d", i), "files.provider.example", job.TerminalReasonCandidatesExhausted))
	}
	slices.Sort(want)
	otherProvider := bulkUnavailableJob(t, system, "wr_bulk_other_host", "notprovider.example", job.TerminalReasonCandidatesExhausted)
	otherReason := bulkUnavailableJob(t, system, "wr_bulk_other_reason", "files.provider.example", job.TerminalReasonBrowserRejected)

	params := BulkParams{Op: BulkRetry, DryRun: true, Filter: BulkFilter{
		Reason: string(job.TerminalReasonCandidatesExhausted), Provider: "Provider.example",
	}}
	before := eventCount(t, system)
	page := runBulk(t, system, params)
	if got := bulkIDs(page, "would_retry"); !slices.Equal(got, want) || len(page.Jobs) != 20 || page.Truncated {
		t.Fatalf("dry run = %+v, want the 20 seeded jobs", page)
	}
	requireState(t, system, job.StateUnavailable, want...)
	if after := eventCount(t, system); after != before {
		t.Fatalf("dry run wrote %d event(s)", after-before)
	}

	params.DryRun = false
	page = runBulk(t, system, params)
	if got := bulkIDs(page, "retried"); !slices.Equal(got, want) || len(page.Jobs) != 20 {
		t.Fatalf("retry = %+v, want the 20 seeded jobs", page)
	}
	requireState(t, system, job.StateResolving, want...)
	requireState(t, system, job.StateUnavailable, otherProvider, otherReason)
}

// Every group `papio jobs failures` prints must be selectable by the reason and
// provider it prints.
func TestBulkSelectsTheGroupsJobsFailuresPrints(t *testing.T) {
	system := testSystem(t)
	bulkUnavailableJob(t, system, "wr_group_a", "one.example", job.TerminalReasonCandidatesExhausted)
	bulkUnavailableJob(t, system, "wr_group_b", "two.example", job.TerminalReasonNoEntitlement)
	groups, err := system.Jobs.Failures(context.Background(), time.Time{}, 10)
	if err != nil || len(groups) != 2 {
		t.Fatalf("groups = %+v, %v; want two", groups, err)
	}
	for _, group := range groups {
		page := runBulk(t, system, BulkParams{Op: BulkRetry, DryRun: true, Filter: BulkFilter{Reason: group.Reason, Provider: group.Provider}})
		if len(page.Jobs) != 1 || page.Jobs[0].Reason != group.Reason {
			t.Fatalf("group %+v selected %+v, want one job", group, page)
		}
	}
}

func TestBulkRefusesUnsafeOrMeaninglessRequests(t *testing.T) {
	router := Router(testSystem(t))
	for name, params := range map[string]map[string]any{
		"no filter":         {"op": "retry", "filter": map[string]any{}},
		"blank filter":      {"op": "cancel", "filter": map[string]any{"reason": "  "}},
		"unknown op":        {"op": "delete", "filter": map[string]any{"state": "failed"}},
		"unknown field":     {"op": "retry", "filter": map[string]any{"label": "x"}},
		"placeholder":       {"op": "retry", "filter": map[string]any{"reason": "multiple"}},
		"state of other op": {"op": "retry", "filter": map[string]any{"state": "awaiting_human"}},
		"terminal cancel":   {"op": "cancel", "filter": map[string]any{"state": "failed"}},
		"review redrive":    {"op": "redrive", "filter": map[string]any{"state": "needs_review"}},
		"bad since":         {"op": "retry", "filter": map[string]any{"since": "yesterday-ish"}},
		"negative limit":    {"op": "retry", "filter": map[string]any{"state": "failed"}, "limit": -1},
	} {
		t.Run(name, func(t *testing.T) {
			if rpcErr := callMethod(t, router, "jobs.bulk_v1", params, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
				t.Fatalf("error = %+v, want invalid_argument", rpcErr)
			}
		})
	}
}

func TestBulkSinceConsumerAndLimit(t *testing.T) {
	system := testSystem(t)
	ctx := context.Background()
	old := bulkUnavailableJob(t, system, "wr_old", "a.example", job.TerminalReasonNoEntitlement)
	middle := bulkUnavailableJob(t, system, "wr_middle", "a.example", job.TerminalReasonNoEntitlement)
	recent := bulkUnavailableJob(t, system, "wr_recent", "a.example", job.TerminalReasonNoEntitlement)
	for id, age := range map[string]time.Duration{old: 72 * time.Hour, middle: 2 * time.Hour, recent: time.Hour} {
		if _, err := system.Jobs.S.DB().ExecContext(ctx, `UPDATE jobs SET updated_at = ? WHERE id = ?`,
			store.FormatTime(time.Now().Add(-age)), id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := system.Jobs.S.DB().ExecContext(ctx, `UPDATE jobs SET consumer = 'reader' WHERE id = ?`, middle); err != nil {
		t.Fatal(err)
	}

	page := runBulk(t, system, BulkParams{Op: BulkRetry, DryRun: true, Filter: BulkFilter{Since: "24h"}})
	if len(page.Jobs) != 2 || page.Jobs[0].JobID != middle || page.Jobs[1].JobID != recent {
		t.Fatalf("since = %+v, want the two recent jobs, oldest first", page)
	}
	page = runBulk(t, system, BulkParams{Op: BulkRetry, DryRun: true, Filter: BulkFilter{Consumer: "reader"}})
	if len(page.Jobs) != 1 || page.Jobs[0].JobID != middle {
		t.Fatalf("consumer = %+v, want only its job", page)
	}
	page = runBulk(t, system, BulkParams{Op: BulkRetry, Limit: 2, Filter: BulkFilter{State: job.StateUnavailable}})
	if len(page.Jobs) != 2 || !page.Truncated || page.Jobs[0].JobID != old {
		t.Fatalf("limited = %+v, want the two oldest and truncated", page)
	}
	requireState(t, system, job.StateUnavailable, recent)
	page = runBulk(t, system, BulkParams{Op: BulkRetry, Limit: 2, Filter: BulkFilter{State: job.StateUnavailable}})
	if len(page.Jobs) != 1 || page.Truncated || page.Jobs[0].JobID != recent {
		t.Fatalf("second page = %+v, want the remaining job", page)
	}
}

func TestBulkRetryTakesRetryWaitOnlyByName(t *testing.T) {
	system := testSystem(t)
	ctx := context.Background()
	id, err := system.Jobs.CreateRequest(ctx, "wr_wait", work.Work{DOI: "10.1000/wait"}, "", "",
		job.Policy{AccessMode: "delegated", DesiredVersion: "any"}, nil, job.PrincipalCLI)
	if err != nil {
		t.Fatal(err)
	}
	if err := system.Jobs.Transition(ctx, id, job.StateQueued, job.StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	if err := system.Jobs.Transition(ctx, id, job.StateResolving, job.StateRetryWait, nil); err != nil {
		t.Fatal(err)
	}
	if page := runBulk(t, system, BulkParams{Op: BulkRetry, Filter: BulkFilter{Since: "24h"}}); len(page.Jobs) != 0 {
		t.Fatalf("unnamed retry_wait = %+v, want nothing", page)
	}
	page := runBulk(t, system, BulkParams{Op: BulkRetry, Filter: BulkFilter{State: job.StateRetryWait}})
	if got := bulkIDs(page, "retried"); !slices.Equal(got, []string{id}) {
		t.Fatalf("named retry_wait = %+v", page)
	}
}

func TestBulkRetrySkipsALiveDeliveryRequest(t *testing.T) {
	system := testSystem(t)
	live := bulkUnavailableJob(t, system, "wr_live", "a.example", job.TerminalReasonNoEntitlement)
	free := bulkUnavailableJob(t, system, "wr_free", "a.example", job.TerminalReasonNoEntitlement)
	now := store.Now()
	if _, err := system.Jobs.S.DB().Exec(`
		INSERT INTO delivery_requests
		  (job_id, institution_profile, provider, request_class, work_identity, idempotency_key, state, created_at, updated_at)
		VALUES (?, 'profile', 'ill.example', 'article', 'doi:10.1000/live', 'idem-live', 'pending', ?, ?)`, live, now, now); err != nil {
		t.Fatal(err)
	}
	for _, dryRun := range []bool{true, false} {
		page := runBulk(t, system, BulkParams{Op: BulkRetry, DryRun: dryRun, Filter: BulkFilter{Provider: "a.example"}})
		if got := bulkIDs(page, BulkSkipped); !slices.Equal(got, []string{live}) || len(page.Jobs) != 2 {
			t.Fatalf("dry_run=%v page = %+v, want the live request skipped", dryRun, page)
		}
	}
	requireState(t, system, job.StateUnavailable, live)
	requireState(t, system, job.StateResolving, free)
}

func TestBulkCancelStopsOnlyMatchedWork(t *testing.T) {
	system := testSystem(t)
	parked := bulkParkedJob(t, system, "wr_cancel_parked")
	finished := bulkUnavailableJob(t, system, "wr_cancel_done", "a.example", job.TerminalReasonNoEntitlement)
	params := BulkParams{Op: BulkCancel, DryRun: true, Filter: BulkFilter{Since: "24h"}}
	if got := bulkIDs(runBulk(t, system, params), "would_cancel"); !slices.Equal(got, []string{parked}) {
		t.Fatalf("dry run = %v, want the parked job", got)
	}
	requireState(t, system, job.StateAwaitingHuman, parked)
	params.DryRun = false
	if got := bulkIDs(runBulk(t, system, params), "cancelled"); !slices.Equal(got, []string{parked}) {
		t.Fatalf("cancel = %v, want the parked job", got)
	}
	requireState(t, system, job.StateCancelled, parked)
	requireState(t, system, job.StateUnavailable, finished)
}

func TestBulkRedriveReplacesSpentRoutes(t *testing.T) {
	system := testSystem(t)
	system.Config.Browser.OpenURLBase = "https://resolver.example.edu/openurl"
	parked := bulkParkedJob(t, system, "wr_redrive_parked")
	// The rejection cancels the handoff, which is what redrive then replaces.
	rejected := bulkJobParkedOn(t, system, "wr_redrive_rejected", "openurl_handoff")
	if err := system.Jobs.Transition(context.Background(), rejected, job.StateAwaitingHuman, job.StateUnavailable, nil,
		job.WithTerminalReason(job.TerminalReasonBrowserRejected)); err != nil {
		t.Fatal(err)
	}
	// Redrive never applies to this one, so it must not be listed at all.
	exhausted := bulkUnavailableJob(t, system, "wr_redrive_exhausted", "a.example", job.TerminalReasonCandidatesExhausted)
	want := []string{parked, rejected}
	slices.Sort(want)
	params := BulkParams{Op: BulkRedrive, DryRun: true, Filter: BulkFilter{Since: "24h"}}
	page := runBulk(t, system, params)
	if got := bulkIDs(page, "would_redrive"); !slices.Equal(got, want) || len(page.Jobs) != 2 {
		t.Fatalf("dry run = %+v, want %v", page, want)
	}
	requireState(t, system, job.StateUnavailable, rejected)
	params.DryRun = false
	if got := bulkIDs(runBulk(t, system, params), "redriven"); !slices.Equal(got, want) {
		t.Fatalf("redrive = %v, want %v", got, want)
	}
	requireState(t, system, job.StateAwaitingHuman, want...)
	requireState(t, system, job.StateUnavailable, exhausted)

	// The fresh handoff is not a spent route: a second run skips both and says why.
	page = runBulk(t, system, params)
	if got := bulkIDs(page, BulkSkipped); !slices.Equal(got, want) {
		t.Fatalf("second redrive = %+v, want both skipped", page)
	}
	for _, row := range page.Jobs {
		if row.Detail == "" || strings.Contains(row.Detail, job.ErrConflict.Error()) {
			t.Fatalf("skip detail = %q, want the reason alone", row.Detail)
		}
	}
}
