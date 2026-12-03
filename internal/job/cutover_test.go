// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package job

import (
	"reflect"
	"testing"
)

func TestCutoverDecisionHelpers(t *testing.T) {
	unknown := InstitutionCutoverDecision{Blocker: "unknown", CanaryReadyRouteExists: true}
	if got := NormalizeInstitutionCutoverDecision(unknown); got != (InstitutionCutoverDecision{}) {
		t.Errorf("normalize unknown blocker = %+v, want zero decision", got)
	}
	if got := CutoverDecisionDetail(unknown); got != nil {
		t.Errorf("detail for unknown blocker = %v, want nil", got)
	}

	input := map[string]any{"reason": "route selection", "institution_cutover_blocker": "old"}
	if got := WithCutoverDecision(input, unknown); got != nil {
		t.Errorf("merge with unknown blocker = %v, want nil", got)
	}

	for _, decision := range []InstitutionCutoverDecision{
		{Blocker: InstitutionCutoverBlockerNone, CanaryReadyRouteExists: true},
		{Blocker: InstitutionCutoverBlockerNoLegalRoute},
	} {
		t.Run(string(decision.Blocker), func(t *testing.T) {
			if got := NormalizeInstitutionCutoverDecision(decision); got != decision {
				t.Errorf("normalize known blocker = %+v, want %+v", got, decision)
			}
			want := map[string]any{
				"institution_cutover_blocker": string(decision.Blocker),
				"canary_ready_route_exists":   decision.CanaryReadyRouteExists,
			}
			if got := CutoverDecisionDetail(decision); !reflect.DeepEqual(got, want) {
				t.Errorf("decision detail = %v, want %v", got, want)
			}
			want["reason"] = "route selection"
			if got := WithCutoverDecision(input, decision); !reflect.DeepEqual(got, want) {
				t.Errorf("merged detail = %v, want %v", got, want)
			}
		})
	}

	wantInput := map[string]any{"reason": "route selection", "institution_cutover_blocker": "old"}
	if !reflect.DeepEqual(input, wantInput) {
		t.Errorf("input detail = %v, want unchanged %v", input, wantInput)
	}
}
