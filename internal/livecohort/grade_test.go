// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package livecohort

import (
	"encoding/json"
	"strings"
	"testing"

	"papio/internal/job"
)

func TestGradeProducerEvidence(t *testing.T) {
	d := detail(job.StateReady, "")
	d.Job.ArtifactSHA256 = "winner"
	for _, tc := range []struct {
		producer string
		actions  []any
		want     string
	}{
		{"daemon_fetch", []any{}, "fresh_autonomous_verified"},
		{"agent", []any{}, "fresh_autonomous_verified"},
		{"adapter", []any{}, "fresh_autonomous_verified"},
		{"agent", []any{"challenge"}, "assisted_verified"},
		{"adapter", []any{"sign_in"}, "assisted_verified"},
		{"unknown", []any{}, "assisted_verified"},
		{"viewer_capture", []any{}, "assisted_verified"},
		{"manual", []any{}, "assisted_verified"},
		{"", []any{}, "assisted_verified"},
	} {
		d.Events = []map[string]any{
			cohortEvent(job.ArtifactProducerEvent, map[string]any{"sha256": "winner", "producer": tc.producer, "interventions": tc.actions}),
			cohortEvent(job.ArtifactProducerEvent, map[string]any{"sha256": "other", "producer": "agent", "interventions": []any{}}),
		}
		r := Result{Outcome: AutonomousReady, VerifiedFullText: true}
		r.observeArtifact(&d)
		data, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		var saved Result
		if err := json.Unmarshal(data, &saved); err != nil {
			t.Fatal(err)
		}
		if got := Grade(saved); got != tc.want {
			t.Errorf("%s %v: got %s, want %s", tc.producer, tc.actions, got, tc.want)
		}
	}
}

func TestGradePrecedence(t *testing.T) {
	for _, tc := range []struct {
		r    Result
		want string
	}{
		{Result{Outcome: TimedOut, LateCompletion: true, Verdict: VerdictWrongAccept}, "wrong_accept"},
		{Result{Outcome: TimedOut, LateCompletion: true, VerifiedFullText: true}, "timed_out"},
		{Result{Outcome: AssistedReady, VerifiedFullText: true, Cached: true}, "cached_verified"},
		{Result{Outcome: AutonomousReady, Cached: true}, "unverified_ready"},
		{Result{Outcome: AutonomousReady, Producer: "agent", VerifiedFullText: true}, "assisted_verified"},
		{Result{Outcome: AssistedReady, Producer: "agent", VerifiedFullText: true, Interventions: []job.Intervention{}}, "assisted_verified"},
		{Result{Outcome: Unavailable}, "refusal"},
		{Result{Outcome: SubmitFailed}, "refusal"},
		{Result{Outcome: SubmitAmbiguous}, "failed"},
		{Result{Outcome: Failed}, "failed"},
		{Result{Outcome: HumanBoundary}, "human_boundary"},
		{Result{Outcome: IdentityReview}, "identity_review"},
		{Result{Outcome: Cancelled}, "cancelled"},
	} {
		if got := Grade(tc.r); got != tc.want {
			t.Errorf("%+v: got %s, want %s", tc.r, got, tc.want)
		}
	}
}

func TestGradeSummary(t *testing.T) {
	r := Report{Results: []Result{
		{Outcome: Failed, ElapsedSeconds: 40}, {Outcome: TimedOut, ElapsedSeconds: 100},
		{Outcome: Failed, ElapsedSeconds: 2}, {Outcome: Failed, ElapsedSeconds: 10},
	}}
	r.summarize()
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"grades":[{"label":"failed","count":3,"p50_seconds":10,"p95_seconds":40},{"label":"timed_out","count":1,"p50_seconds":100,"p95_seconds":100}]`) {
		t.Errorf("unexpected grade distribution: %+v", r.Grades)
	}
	var text strings.Builder
	if err := r.Render(&text); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(strings.Fields(text.String()), " "), "failed 3 p50=10 p95=40 timed_out 1 p50=100 p95=100") {
		t.Errorf("unexpected timings: %s", text.String())
	}
}
