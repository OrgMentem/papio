// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"testing"

	"papio/internal/job"
)

func TestModelAdmissionEvidence(t *testing.T) {
	type event = map[string]any
	e := func(kind, key, value string) event {
		return event{"kind": "browser." + kind, "detail": event{key: value}}
	}
	offer := e("handoff_offered", "", "")
	queued := e("job_accept", "disposition", "queued")
	drive := event{"kind": "browser.job_accept"}
	gate := e("agent_gate_refused", "gate", "permission_missing")
	request := e("agent_decision_requested", "request_id", "not-a-label")
	decision := e("agent_decision_completed", "outcome", "decision")
	ready := event{"kind": "job.transition", "detail": event{"to": job.StateReady, "sha256": "accepted"}}
	for _, tc := range []struct {
		name   string
		events []event
		want   string
	}{
		{"non-browser job", nil, ""},
		{"no acknowledgement", []event{offer}, "offer_without_ack"},
		{"reoffer is not a drive", []event{queued, offer, queued}, "queued_only"},
		{"prior decision is not current", []event{decision, {"kind": "job.retry_requested"}, queued, drive}, "drive_without_decision"},
		{"adapter path", []event{drive, e("agent_admission", "reason", "adapter_selected")}, "worker:adapter_selected"},
		{"missing backend", []event{drive, e("agent_admission", "reason", "backend_feature_missing")}, "worker:backend_feature_missing"},
		{"lost grant", []event{drive, e("error", "code", "provider_permission_lost")}, "provider_permission_lost"},
		{"reclaim clears old blocker", []event{drive, gate, drive}, "drive_without_decision"},
		{"gate before decision", []event{drive, e("agent_admission", "reason", "loop_started"), gate}, "gate:permission_missing"},
		{"reservation is not a result", []event{drive, request}, "request_without_result"},
		{"request failed", []event{request, e("agent_decision_completed", "outcome", "unavailable")}, "request_unavailable"},
		{"later refusal does not undo admission", []event{decision, request, gate}, "decision"},
		{"post-accept decision excluded", []event{drive, ready, decision}, "drive_without_decision"},
		{"unknown diagnostic is private", []event{e("agent_admission", "reason", "not-a-label")}, "worker:unknown"},
		{"unknown response is private", []event{e("agent_decision_completed", "outcome", "not-a-label")}, "request_unknown"},
	} {
		d := JobDetailV3{Job: &JobRow{Row: job.Row{ArtifactSHA256: "accepted"}}, Events: tc.events}
		if got := d.ModelAdmission(); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}
