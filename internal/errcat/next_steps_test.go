// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package errcat

import (
	"slices"
	"strings"
	"testing"

	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/work"
)

func stepKinds(steps []NextStep) []string {
	var kinds []string
	for _, step := range steps {
		kinds = append(kinds, step.Kind)
	}
	return kinds
}

func TestNextStepsForAnUnavailableJob(t *testing.T) {
	settled := map[string]any{"kind": "job.transition", "detail": map[string]any{"to": job.StateUnavailable}}
	configured := func(mode string) config.Config {
		cfg := config.Default()
		cfg.AccessMode = mode
		cfg.Browser.DocumentDelivery = &config.DocumentDelivery{Kind: "illiad"}
		return cfg
	}
	plain := config.Default()
	plain.AccessMode = config.ModeDelegated
	resolver := plain
	resolver.Browser.OpenURLBase = "https://resolver.example.edu/openurl"
	for _, tc := range []struct {
		name   string
		cfg    config.Config
		reason job.TerminalReason
		events []map[string]any
		want   []string
	}{
		{"delivery not configured", plain, job.TerminalReasonNoEntitlement, nil, []string{StepSupplyPDF, StepWaitForRecheck}},
		{"delivery configured", configured(config.ModeDelegated), job.TerminalReasonNoEntitlement, nil,
			[]string{StepSupplyPDF, StepDocumentDelivery, StepWaitForRecheck}},
		{"conservative mode never delivers", configured(config.ModeConservative), job.TerminalReasonNoEntitlement, nil,
			[]string{StepSupplyPDF, StepWaitForRecheck}},
		{"no identifier", configured(config.ModeDelegated), job.TerminalReasonNoIdentifier, nil, []string{StepSupplyPDF}},
		{"browser rejected", resolver, job.TerminalReasonBrowserRejected, nil, []string{StepReopenHandoff, StepSupplyPDF}},
		{"browser rejected with no resolver route", plain, job.TerminalReasonBrowserRejected, nil, []string{StepSupplyPDF}},
		{"recheck refused", plain, job.TerminalReasonNoEntitlement,
			[]map[string]any{settled, {"kind": "unavailable.recheck_refused"}}, []string{StepSupplyPDF}},
		{"refusal of an earlier outcome", plain, job.TerminalReasonNoEntitlement,
			[]map[string]any{{"kind": "unavailable.recheck_refused"}, settled}, []string{StepSupplyPDF, StepWaitForRecheck}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := &job.Row{ID: "job_1", State: job.StateUnavailable, TerminalReason: string(tc.reason), UpdatedAt: "2026-12-01T00:00:00Z",
				Work: work.Work{DOI: "10.1000/next"}}
			steps := NextSteps(row, tc.events, tc.cfg)
			if got := stepKinds(steps); !slices.Equal(got, tc.want) {
				t.Fatalf("steps = %v, want %v", got, tc.want)
			}
			for _, step := range steps {
				if step.Kind == StepWaitForRecheck && step.At != "2026-12-15T00:00:00Z" {
					t.Fatalf("recheck at = %q", step.At)
				}
				if step.Kind == StepSupplyPDF && step.Command != "papio jobs supply-pdf job_1 <path-to-pdf>" {
					t.Fatalf("supply command = %q", step.Command)
				}
			}
			for _, state := range job.States {
				if state != job.StateUnavailable && NextSteps(&job.Row{ID: "job_1", State: state}, nil, tc.cfg) != nil {
					t.Fatalf("%s has unavailable next steps", state)
				}
			}
		})
	}
}

func TestNextStepsUseTheRecordedGateDecisionAndReplacement(t *testing.T) {
	cfg := config.Default()
	cfg.AccessMode = config.ModeDelegated
	cfg.Browser.DocumentDelivery = &config.DocumentDelivery{Kind: "illiad"}
	row := &job.Row{ID: "job_1", State: job.StateUnavailable, UpdatedAt: "2026-12-01T00:00:00Z"}
	steps := NextSteps(row, []map[string]any{
		{"kind": "delivery.gate_evaluated", "detail": map[string]any{"decision": "prefill", "blockers": []any{"patron_fee_unknown"}}},
		{"kind": "unavailable.recheck", "detail": map[string]any{"new_job_id": "job_2"}},
	}, cfg)
	if len(steps) != 3 || !strings.Contains(steps[1].Text, "patron_fee_unknown") || steps[1].Command != "papio jobs retry job_1" ||
		steps[2].Command != "papio jobs get job_2" || steps[2].At != "" {
		t.Fatalf("steps = %+v", steps)
	}
}
