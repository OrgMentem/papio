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

	"papio/internal/batch"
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
		Reason: string(job.TerminalReasonCandidatesExhausted), Provider: "*.Provider.example",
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

func TestBulkLabelIntersectsReceiptsBeforeLimit(t *testing.T) {
	system := testSystem(t)
	router := Router(system)
	other := bulkUnavailableJob(t, system, "wr_outside", "selected.example", job.TerminalReasonBrowserRejected)
	first := bulkUnavailableJob(t, system, "wr_inside", "selected.example", job.TerminalReasonBrowserRejected)
	second := bulkUnavailableJob(t, system, "wr_cohort", "other.example", job.TerminalReasonBrowserRejected)
	label := "campaign_march"
	for n, pair := range []struct{ label, id string }{{label, first}, {"campaign_march_2", other}} {
		m := &batch.Manifest{SchemaVersion: batch.SchemaVersion, ID: fmt.Sprintf("batch-%032x", n), Label: pair.label,
			Works: []batch.ManifestWork{{Status: "submitted", JobID: pair.id}}}
		if err := batch.Write(system.Config.DataDir, m); err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	if _, err := batch.New(system.Store).RecordCLIBatch(ctx, label, []batch.MemberOutcome{
		{CanonicalKey: "first", JobID: first, Outcome: "joined"},
		{CanonicalKey: "second", JobID: second, Outcome: "submitted"},
	}); err != nil {
		t.Fatal(err)
	}
	params := LabeledBulkParams{Label: label, BulkParams: BulkParams{Op: BulkRetry, DryRun: true}}
	var page BulkPage
	run := func() {
		t.Helper()
		if err := callMethod(t, router, "jobs.bulk_by_label_v1", params, &page); err != nil {
			t.Fatal(err)
		}
	}
	run()
	if len(page.Jobs) != 2 || slices.Contains(bulkIDs(page, "would_retry"), other) {
		t.Fatalf("preview must match each member once: %+v", page)
	}
	params.Filter.Provider, params.Limit, params.DryRun = "selected.example", 1, false
	params.Label = "missing"
	run()
	if len(page.Jobs) != 0 {
		t.Fatalf("unknown label matched %+v", page)
	}
	params.Label = label
	run()
	if !slices.Equal(bulkIDs(page, "retried"), []string{first}) || page.Truncated {
		t.Fatalf("retry = %+v", page)
	}
	requireState(t, system, job.StateResolving, first)
	requireState(t, system, job.StateUnavailable, second, other)
}

func TestBulkLabelApprovalCannotExpandWhenManifestChanges(t *testing.T) {
	system := testSystem(t)
	router := Router(system)
	first := bulkParkedJob(t, system, "wr_approved")
	other := bulkParkedJob(t, system, "wr_unapproved")
	manifest := &batch.Manifest{
		SchemaVersion: batch.SchemaVersion, ID: "batch-0123456789abcdef0123456789abcdef",
		Label: "Friday", Works: []batch.ManifestWork{{Status: "submitted", JobID: first}},
	}
	if err := batch.Write(system.Config.DataDir, manifest); err != nil {
		t.Fatal(err)
	}
	var page BulkPage
	params := LabeledBulkParams{BulkParams: BulkParams{Op: BulkCancel, Filter: BulkFilter{Since: "24h"}}}
	if err := callMethod(t, router, "jobs.bulk_by_label_v1", params, &page); err == nil || err.Code != "invalid_argument" {
		t.Fatalf("empty label with a valid filter must fail, got %v", err)
	}
	params.Label = manifest.Label
	if err := callMethod(t, router, "jobs.bulk_by_label_v1", params, &page); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(bulkIDs(page, "would_cancel"), []string{first}) || page.Approval == "" {
		t.Fatalf("labeled preview: %+v", page)
	}
	manifest.Works = append(manifest.Works, batch.ManifestWork{Status: "submitted", JobID: other})
	if err := batch.Write(system.Config.DataDir, manifest); err != nil {
		t.Fatal(err)
	}
	approve := BulkParams{Op: BulkCancel, Approval: page.Approval}
	if err := callMethod(t, router, "jobs.bulk_v1", approve, &page); err != nil {
		t.Fatal(err)
	}
	requireState(t, system, job.StateCancelled, first)
	requireState(t, system, job.StateAwaitingHuman, other)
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
	router := Router(system)
	run := func(params BulkParams) (BulkPage, *ipc.RPCError) {
		var page BulkPage
		rpcErr := callMethod(t, router, "jobs.bulk_v1", params, &page)
		return page, rpcErr
	}
	// A filtered cancel only previews, with or without dry_run.
	preview, rpcErr := run(BulkParams{Op: BulkCancel, Filter: BulkFilter{Since: "24h"}})
	if rpcErr != nil || !slices.Equal(bulkIDs(preview, "would_cancel"), []string{parked}) || preview.Approval == "" {
		t.Fatalf("preview = %+v, %v; want the parked job and an approval", preview, rpcErr)
	}
	requireState(t, system, job.StateAwaitingHuman, parked)
	// A job that matches only after the preview is not covered by it.
	later := bulkParkedJob(t, system, "wr_cancel_later")

	page, rpcErr := run(BulkParams{Op: BulkCancel, Approval: preview.Approval})
	if rpcErr != nil || !slices.Equal(bulkIDs(page, "cancelled"), []string{parked}) || len(page.Jobs) != 1 {
		t.Fatalf("cancel = %+v, %v; want the previewed job alone", page, rpcErr)
	}
	requireState(t, system, job.StateCancelled, parked)
	requireState(t, system, job.StateAwaitingHuman, later)
	requireState(t, system, job.StateUnavailable, finished)
	if _, rpcErr := run(BulkParams{Op: BulkCancel, Approval: preview.Approval}); rpcErr == nil || rpcErr.Code != "invalid_argument" {
		t.Fatalf("second use = %v, want the approval spent", rpcErr)
	}
}

func TestBulkCancelSkipsAJobThatChangedSinceThePreview(t *testing.T) {
	system := testSystem(t)
	moved := bulkParkedJob(t, system, "wr_cancel_moved")
	stays := bulkParkedJob(t, system, "wr_cancel_stays")
	router := Router(system)
	var preview, page BulkPage
	if rpcErr := callMethod(t, router, "jobs.bulk_v1", BulkParams{Op: BulkCancel, Filter: BulkFilter{Since: "24h"}}, &preview); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if err := system.Jobs.Transition(context.Background(), moved, job.StateAwaitingHuman, job.StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	if rpcErr := callMethod(t, router, "jobs.bulk_v1", BulkParams{Op: BulkCancel, Approval: preview.Approval}, &page); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if !slices.Equal(bulkIDs(page, BulkSkipped), []string{moved}) || !slices.Equal(bulkIDs(page, "cancelled"), []string{stays}) {
		t.Fatalf("cancel = %+v, want the moved job skipped", page)
	}
	requireState(t, system, job.StateResolving, moved)
}

func TestBulkProviderThatNamesNothingIsRefused(t *testing.T) {
	system := testSystem(t)
	parked := bulkParkedJob(t, system, "wr_dot_provider")
	router := Router(system)
	for _, provider := range []string{".", " . ", "*.", "*", "a.*.example"} {
		for _, filter := range []BulkFilter{{Provider: provider}, {Provider: provider, Since: "24h"}} {
			if rpcErr := callMethod(t, router, "jobs.bulk_v1", BulkParams{Op: BulkCancel, Filter: filter}, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
				t.Fatalf("filter %+v: error = %+v, want invalid_argument", filter, rpcErr)
			}
		}
	}
	requireState(t, system, job.StateAwaitingHuman, parked)
}

// The library refusing access ends a job whose failure group is named by
// another reason, so selecting that terminal reason must be its own choice.
func TestBulkMatchesTheReportedGroupExactly(t *testing.T) {
	system := testSystem(t)
	refused := bulkUnavailableJob(t, system, "wr_exact_refused", "files.provider.example", job.TerminalReasonNoEntitlement)
	if _, err := system.Jobs.S.DB().Exec(`UPDATE events SET detail_json = json_set(detail_json, '$.reason', 'candidates_exhausted')
		WHERE job_id = ? AND kind = 'job.transition' AND json_extract(detail_json, '$.to') = 'unavailable'`, refused); err != nil {
		t.Fatal(err)
	}
	preview := func(filter BulkFilter) []string {
		return bulkIDs(runBulk(t, system, BulkParams{Op: BulkRetry, DryRun: true, Filter: filter}), "would_retry")
	}
	if got := preview(BulkFilter{Reason: "no_entitlement"}); len(got) != 0 {
		t.Fatalf("reason = %v, want the report's group key alone to match", got)
	}
	if got := preview(BulkFilter{Provider: "provider.example"}); len(got) != 0 {
		t.Fatalf("provider = %v, want no subdomain without *.", got)
	}
	for _, filter := range []BulkFilter{
		{Reason: "candidates_exhausted", Provider: "files.provider.example"},
		{TerminalReason: "no_entitlement", Provider: "*.provider.example"},
	} {
		if got := preview(filter); !slices.Equal(got, []string{refused}) {
			t.Fatalf("filter %+v = %v, want %s", filter, got, refused)
		}
	}
}

// Two failed attempts at one paper, a paper another job is already getting,
// and a replacement under the same request id: one acquisition each.
func TestBulkRetryPutsOnePaperBackToWorkOnce(t *testing.T) {
	system := testSystem(t)
	ctx := context.Background()
	stopped := func(requestID, doi string) string {
		id, err := system.Jobs.CreateRequest(ctx, requestID, work.Work{DOI: doi}, "", "",
			job.Policy{AccessMode: "delegated", DesiredVersion: "any"}, nil, job.PrincipalCLI)
		if err != nil {
			t.Fatal(err)
		}
		if err := system.Jobs.Transition(ctx, id, job.StateQueued, job.StateResolving, nil); err != nil {
			t.Fatal(err)
		}
		if err := system.Jobs.Transition(ctx, id, job.StateResolving, job.StateUnavailable, nil,
			job.WithTerminalReason(job.TerminalReasonNoEntitlement)); err != nil {
			t.Fatal(err)
		}
		return id
	}
	first := stopped("wr_twice_a", "10.1000/twice")
	second := stopped("wr_twice_b", "10.1000/twice")
	replaced := stopped("wr_replaced", "10.1000/replaced")
	if _, err := system.Jobs.CreateRequest(ctx, "wr_replaced", work.Work{DOI: "10.1000/replaced"}, "", "",
		job.Policy{AccessMode: "delegated", DesiredVersion: "any"}, nil, job.PrincipalCLI); err != nil {
		t.Fatal(err)
	}
	free := stopped("wr_free_one", "10.1000/free")

	filter := BulkFilter{State: job.StateUnavailable}
	for _, dryRun := range []bool{true, false} {
		done := "retried"
		if dryRun {
			done = "would_retry"
		}
		// The blocked rows are oldest but one; they must not use up the limit.
		page := runBulk(t, system, BulkParams{Op: BulkRetry, DryRun: dryRun, Limit: 2, Filter: filter})
		want := []string{first, free}
		slices.Sort(want)
		skipped := []string{second, replaced}
		slices.Sort(skipped)
		if got := bulkIDs(page, done); !slices.Equal(got, want) || !slices.Equal(bulkIDs(page, BulkSkipped), skipped) {
			t.Fatalf("dry_run=%v page = %+v", dryRun, page)
		}
	}
	requireState(t, system, job.StateUnavailable, second, replaced)
}

// A second job can join a pending library request; retrying it would restart
// acquisition while the library is still filling it.
func TestBulkRetrySkipsAJoinedDeliveryRequest(t *testing.T) {
	system := testSystem(t)
	owner := bulkParkedJob(t, system, "wr_join_owner")
	joined := bulkUnavailableJob(t, system, "wr_join_joined", "a.example", job.TerminalReasonNoEntitlement)
	now := store.Now()
	if _, err := system.Jobs.S.DB().Exec(`
		INSERT INTO delivery_requests
		  (id, job_id, institution_profile, provider, request_class, work_identity, idempotency_key, state, created_at, updated_at)
		VALUES (77, ?, 'profile', 'ill.example', 'article', 'doi:10.1000/join', 'idem-join', 'pending', ?, ?)`, owner, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := system.Jobs.S.DB().Exec(`UPDATE jobs SET delivery_request_id = 77 WHERE id = ?`, joined); err != nil {
		t.Fatal(err)
	}
	page := runBulk(t, system, BulkParams{Op: BulkRetry, Filter: BulkFilter{State: job.StateUnavailable}})
	if got := bulkIDs(page, BulkSkipped); !slices.Equal(got, []string{joined}) {
		t.Fatalf("page = %+v, want the joined job skipped", page)
	}
	requireState(t, system, job.StateUnavailable, joined)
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
