// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"strings"
	"testing"

	"papio/internal/job"
	"papio/internal/review"
	"papio/internal/triage"
)

func TestActionEvidenceFollowsTheBindingAndStaysOffLegacyIPC(t *testing.T) {
	system := testSystem(t)
	router := Router(system)
	id, action := reviewActionForBatch(t, system, "review_binding")
	get := func() ActionRow {
		var row ActionRow
		if err := callMethod(t, router, "actions.show_v1", map[string]int64{"action_id": action.ID}, &row); err != nil {
			t.Fatal(err)
		}
		return row
	}
	if row := get(); row.ID != action.ID || row.ReviewEvidence != nil {
		t.Fatalf("pre-evidence action = %+v", row)
	}
	bind := func(sha string, evidence *review.Evidence) {
		_, err := system.Jobs.OpenHumanAction(context.Background(), id, "verify_identity", "check", job.Access(false, ""), job.WithHumanActionBinding(job.HumanActionBinding{
			CandidateID: 1, QuarantinePath: "review.pdf", QuarantineSHA256: strings.Repeat(sha, 64), ReviewEvidence: evidence,
		}))
		if err != nil {
			t.Fatal(err)
		}
	}
	bind("a", &review.Evidence{Reason: "foreign_doi", RequestedDOI: "10.1000/request", FoundDOI: "10.1000/other", Text: "100 characters"})
	first := get()
	if first.ReviewEvidence == nil || first.ReviewEvidence.FoundDOI != "10.1000/other" || first.Revision <= action.Revision {
		t.Fatalf("first action = %+v", first)
	}
	for _, method := range []string{"actions.list_v3", "actions.list_v4", "triage.snapshot", "triage.snapshot_v2"} {
		var page struct {
			Actions []ActionRow   `json:"actions"`
			Items   []triage.Item `json:"items"`
		}
		if err := callMethod(t, router, method, map[string]int{"limit": 1}, &page); err != nil {
			t.Fatal(err)
		}
		var e *review.Evidence
		if len(page.Actions) == 1 {
			e = page.Actions[0].ReviewEvidence
		} else if len(page.Items) == 1 {
			e = page.Items[0].HumanAction.ReviewEvidence
		} else {
			t.Fatalf("%s lost the action", method)
		}
		if method == "actions.list_v3" || method == "triage.snapshot" {
			if e != nil {
				t.Fatalf("legacy %s got %+v", method, e)
			}
		} else if e == nil || *e != *first.ReviewEvidence {
			t.Fatalf("%s evidence = %+v", method, e)
		}
	}
	bind("b", nil)
	if next := get(); next.Revision <= first.Revision || next.ReviewEvidence != nil || next.QuarantineSHA256 == first.QuarantineSHA256 {
		t.Fatalf("new file inherited old evidence: %+v", next)
	}
}
