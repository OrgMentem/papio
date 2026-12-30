// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package livecohort

import (
	"encoding/json"
	"strings"
	"testing"

	"papio/internal/api"
	"papio/internal/job"
)

func TestPermissionYieldIsNotAQueuePromotion(t *testing.T) {
	driving := cohortEvent("browser.job_accept", nil)
	yield := cohortEvent("browser.job_accept", map[string]any{"disposition": "queued", "yield_offer_id": "private-offer"})
	var report Report
	for _, events := range [][]map[string]any{
		nil,
		{driving, yield},
		{driving, yield, driving, cohortEvent("browser.agent_admission", map[string]any{"reason": "no_observation"})},
	} {
		d := detail(job.StateAwaitingHuman, "", job.HumanAction{Kind: "openurl_handoff", Status: "open"})
		d.Events = events
		var r Result
		r.observeBrowser(&d)
		report.Results = append(report.Results, r)
	}
	report.summarize()
	q := report.BrowserQueue
	if q.PermissionYields != 2 || q.WithDrivingAccept != 2 || q.QueuedAccepts != 0 || q.Promoted != 0 || q.QueuedOnly != 0 {
		t.Fatalf("yield counted as a queue transition: %+v", q)
	}
	var text strings.Builder
	if err := report.Render(&text); err != nil {
		t.Fatal(err)
	}
	for _, label := range []string{"no_offer", "permission_yielded", "worker:no_observation"} {
		if report.ModelAdmission[label] != 1 || !strings.Contains(text.String(), "model admission="+label) {
			t.Fatalf("missing %s: %+v\n%s", label, report.ModelAdmission, text.String())
		}
	}
	data, err := json.Marshal(report)
	if err != nil || strings.Contains(string(data), "private-offer") || strings.Contains(text.String(), "private-offer") {
		t.Fatalf("unexpected offer data: %s, %v", data, err)
	}
}

func TestBrowserQueueHolds(t *testing.T) {
	hold := func(reason any) map[string]any {
		return cohortEvent("browser.queue_hold", map[string]any{"reason": reason, "offer_id": "private-offer"})
	}
	retry := cohortEvent("job.retry_requested", nil)
	queued := cohortEvent("browser.job_accept", map[string]any{"disposition": "queued"})
	driving := cohortEvent("browser.job_accept", nil)
	ready := cohortEvent("job.transition", map[string]any{"to": job.StateReady, "sha256": "accepted"})
	var report Report
	for _, tc := range []struct {
		name, hash string
		events     []map[string]any
		want       queueProgress
	}{
		{"latest wins", "", []map[string]any{queued, hold("drive_slot"), hold("provider_lease")},
			queueProgress{QueuedAccepts: 1, QueuedOnly: true, QueueHolds: 2, LatestHoldReason: "provider_lease"}},
		{"retry clears", "", []map[string]any{hold("sign_in"), hold("pause"), retry, queued},
			queueProgress{QueuedAccepts: 1, QueuedOnly: true}},
		{"retry restarts", "", []map[string]any{hold("sign_in"), retry, hold("presence")},
			queueProgress{QueueHolds: 1, LatestHoldReason: "presence"}},
		{"unfamiliar name", "", []map[string]any{hold("control"), hold("private-reason")},
			queueProgress{QueueHolds: 2, LatestHoldReason: "unknown"}},
		{"malformed reason", "", []map[string]any{hold(7)},
			queueProgress{QueueHolds: 1, LatestHoldReason: "unknown"}},
		{"after readiness", "accepted", []map[string]any{hold("effect_lane"), driving, ready, hold("pause")},
			queueProgress{DrivingAccepts: 1, QueueHolds: 1, LatestHoldReason: "effect_lane"}},
	} {
		row := Result{ArtifactSHA256: tc.hash}
		d := &api.JobDetailV3{Events: tc.events}
		row.observeBrowser(d)
		row.observeBrowser(d) // Repeated polls must not add holds.
		if row.BrowserQueue != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.name, row.BrowserQueue, tc.want)
		}
		report.Results = append(report.Results, row)
	}
	report.summarize()
	if q := report.BrowserQueue; q.QueueHolds != 7 || q.WithQueueHold != 5 || q.Promoted != 0 || q.PermissionYields != 0 {
		t.Fatalf("summary: %+v", q)
	}
	data, err := json.Marshal(report)
	if err != nil || strings.Contains(string(data), "private") {
		t.Fatalf("unexpected hold data: %s, %v", data, err)
	}
}

func TestBrowserQueueKeepsDecisionsAcrossRetries(t *testing.T) {
	request := cohortEvent("browser.agent_decision_requested", nil)
	decision := cohortEvent("browser.agent_decision_completed", map[string]any{"outcome": "decision"})
	retry := cohortEvent("job.retry_requested", nil)
	queued := cohortEvent("browser.job_accept", map[string]any{"disposition": "queued"})
	detail := &api.JobDetailV3{Events: []map[string]any{request, decision, retry, request, decision, retry, queued}}
	row := Result{Key: "a", JobID: "paper", Request: "a", Expected: "autonomous_ready", Outcome: HumanBoundary}
	row.observeBrowser(detail)
	row.observeBrowser(detail) // Repeated polls must not double-count earlier attempts.
	report := Report{Results: []Result{row}}
	report.summarize()
	if report.BrowserQueue.QueuedOnly != 1 || report.BrowserQueue.ModelDecisions != 0 || row.ModelAdmission != "queued_only" {
		t.Fatalf("earlier decision leaked into the final attempt: %+v", row)
	}
	if m := report.ModelAcrossAttempts; m.Decisions != 2 || m.Requests != 2 || m.DecisionWorks != 1 {
		t.Fatalf("lost or repeated earlier calls: %+v", m)
	}
	h, err := ReplayHistory([]HistoricalRun{historical(t, "run", "01", row)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if u := h.Timeline[0].Efficiency; u.modelSummary != report.ModelAcrossAttempts || u.WithoutHistory != 0 {
		t.Fatalf("replay disagrees: %+v", u)
	}
}

func TestBrowserQueueProgress(t *testing.T) {
	e := func(name string) map[string]any { return cohortEvent("browser."+name, nil) }
	queued := cohortEvent("browser.job_accept", map[string]any{"disposition": "queued"})
	driving := cohortEvent("browser.job_accept", map[string]any{"disposition": "driving"})
	permission := cohortEvent("browser.error", map[string]any{"code": "provider_permission_missing"})
	gate := cohortEvent("browser.agent_gate_refused", map[string]any{"gate": "permission_missing", "request_id": "private"})
	decision := cohortEvent("browser.agent_decision_completed", map[string]any{"outcome": "decision"})
	var r Report
	add := func(hash string, events ...map[string]any) queueProgress {
		row := Result{ArtifactSHA256: hash}
		row.observeBrowser(&api.JobDetailV3{Events: events})
		r.Results = append(r.Results, row)
		return row.BrowserQueue
	}
	if got := add("", e("handoff_offered")); got != (queueProgress{Offers: 1}) {
		t.Fatalf("offer implied progress: %+v", got)
	}
	if got := add("", driving, decision, gate, cohortEvent("job.retry_requested", nil), queued, e("handoff_reoffered"), queued, e("handoff_reoffered")); got != (queueProgress{QueuedOnly: true, QueuedAccepts: 2, Reoffers: 2}) {
		t.Fatalf("queued attempt: %+v", got)
	}
	if got := add("", e("job_accept"), queued); got.Promoted || got.QueuedOnly || got.DrivingAccepts != 1 {
		t.Fatalf("legacy driving before queue: %+v", got)
	}
	add("", e("auth_pending"), e("auth_pending"), e("auth_returned"), e("auth_returned"), permission, permission, gate, gate,
		cohortEvent("browser.agent_gate_refused", map[string]any{"gate": "private"}), e("agent_decision_requested"),
		cohortEvent("browser.agent_decision_completed", map[string]any{"outcome": "stale"}))
	got := add("accepted", queued, driving, permission, e("page_capture"), e("agent_decision_requested"), decision, e("agent_decision_requested"), decision,
		e("download_started"), cohortEvent("browser.download_complete", map[string]any{"download_id": 5}),
		cohortEvent("browser.download_complete", map[string]any{"sha256": "accepted"}),
		cohortEvent("job.transition", map[string]any{"to": job.StateReady, "sha256": "accepted"}), gate, decision, e("handoff_reoffered"))
	if !got.Promoted || got.QueuedOnly || got.DownloadStarts != 1 || got.DownloadCompletions != 1 || got.PermissionErrors != 1 {
		t.Fatalf("promoted attempt: %+v", got)
	}
	r.summarize()
	want := queueSummary{Offers: 1, Reoffers: 2, Reoffered: 1, QueuedAccepts: 4, DrivingAccepts: 2, WithQueuedAccept: 3,
		QueuedOnly: 1, QueuedOnlyReoffered: 1, Promoted: 1, WithDrivingAccept: 2, AuthPending: 2, AuthReturns: 2, RepeatedReturns: 1,
		PermissionStops: 1, WithPageCapture: 1, WithDownload: 1, ModelRequests: 3, ModelDecisions: 2, WithModelDecision: 1}
	if r.BrowserQueue != want || r.AgentGateRefusals["permission_missing"] != 2 || r.AgentGateRefusals["unknown"] != 1 {
		t.Fatalf("summary: %+v gates: %v", r.BrowserQueue, r.AgentGateRefusals)
	}
	data, err := json.Marshal(r)
	if err != nil || strings.Contains(string(data), "private") || !strings.Contains(string(data), `"with_model_decision":1`) {
		t.Fatalf("unexpected JSON: %s, %v", data, err)
	}
	var text strings.Builder
	if err := r.Render(&text); err != nil || !strings.Contains(text.String(), "queued only=1 (reoffered=1) promoted=1") || !strings.Contains(text.String(), "works with a decision=1") {
		t.Fatalf("render: %s, %v", text.String(), err)
	}
}
