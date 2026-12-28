// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"cmp"

	"papio/internal/job"
	"papio/internal/protocol"
)

// CurrentAttemptEvents excludes evidence from a route the daemon already retried.
func (d *JobDetailV3) CurrentAttemptEvents() []map[string]any {
	for i := len(d.Events) - 1; i >= 0; i-- {
		if d.Events[i]["kind"] == "job.retry_requested" {
			return d.Events[i+1:]
		}
	}
	return d.Events
}

// ModelEventLabel renders only closed diagnostic values. In particular, a
// worker decision is not a model decision, and a refusal can follow either.
func ModelEventLabel(event map[string]any) string {
	p, _ := event["detail"].(map[string]any)
	switch event["kind"] {
	case "browser.agent_admission":
		name, _ := p["reason"].(string)
		if !protocol.IsAgentAdmissionReason(name) {
			return "worker:unknown"
		}
		return "worker:" + name
	case "browser.agent_gate_refused":
		gate, _ := p["gate"].(string)
		if !protocol.IsAgentGate(gate) {
			return "gate:unknown"
		}
		return "gate:" + gate
	case "browser.agent_decision_completed":
		switch outcome, _ := p["outcome"].(string); outcome {
		case "decision":
			return "decision"
		case "stale", "unavailable", "exhausted":
			return "request_" + outcome
		default:
			return "request_unknown"
		}
	}
	return ""
}

// ModelAdmission projects evidence already available to jobs.get clients. It
// neither extends the IPC result nor infers a model call from page activity.
// A decision proves admission even when a later step failed. Otherwise show
// the latest request outcome, then the last explicit reason or browser stage.
func (d *JobDetailV3) ModelAdmission() string {
	var request, reason, stage string
attempt:
	for _, event := range d.CurrentAttemptEvents() {
		p, _ := event["detail"].(map[string]any)
		switch event["kind"] {
		case "job.transition":
			if p["to"] == job.StateReady && d.Job != nil && d.Job.ArtifactSHA256 != "" && p["sha256"] == d.Job.ArtifactSHA256 {
				break attempt
			}
		case "browser.agent_decision_completed":
			request = ModelEventLabel(event)
			if request == "decision" {
				return request
			}
		case "browser.agent_decision_requested":
			request = "request_without_result"
		case "browser.agent_gate_refused", "browser.agent_admission":
			reason = ModelEventLabel(event)
		case "browser.error":
			if code, _ := p["code"].(string); code == "provider_permission_missing" || code == "provider_permission_lost" {
				reason = code
			}
		case "browser.job_accept":
			switch p["disposition"] {
			case "queued":
				if id, _ := p["yield_offer_id"].(string); id != "" {
					reason = "permission_yielded"
				} else if stage == "" || stage == "offer_without_ack" {
					stage = "queued_only"
				}
			case "driving", nil, "":
				stage = "drive_without_decision"
				reason = ""
			}
		case "browser.handoff_offered":
			if stage == "" {
				stage = "offer_without_ack"
			}
		case "browser.download_complete":
			if p["download_id"] != nil {
				stage = "download_without_decision"
			}
		}
	}
	if result := cmp.Or(request, reason, stage); result != "" {
		return result
	}
	for _, action := range d.Actions {
		if action.Status == "open" && action.Kind == "openurl_handoff" {
			return "no_offer"
		}
	}
	return ""
}
