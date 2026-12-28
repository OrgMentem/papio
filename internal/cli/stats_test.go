// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"strings"
	"testing"

	"papio/internal/job"
)

func TestProducerEventSummary(t *testing.T) {
	for _, tc := range []struct {
		producer, basis string
		interventions   []any
		want            string
	}{
		{"adapter", "adapter_receipt", []any{"sign_in"}, "interventions=sign_in"},
		{"unknown", "adapter_stopped", []any{}, "interventions=[]"},
		{"unknown", "adapter_stopped", nil, "interventions=unrecorded"},
	} {
		summary := producerEventSummary(map[string]any{
			"kind": job.ArtifactProducerEvent,
			"detail": map[string]any{
				"producer": tc.producer, "basis": tc.basis, "interventions": tc.interventions,
				"adapter_id": "sage", "adapter_version": "1.2.3",
			},
		})
		for _, want := range []string{"producer=" + tc.producer, "basis=" + tc.basis, "adapter_id=sage", "adapter_version=1.2.3", tc.want} {
			if !strings.Contains(summary, want) {
				t.Errorf("missing %q in %q", want, summary)
			}
		}
		if strings.Contains(summary, "unattended") {
			t.Errorf("summary claims unattended acquisition: %q", summary)
		}
	}
}
