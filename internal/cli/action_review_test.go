// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"papio/internal/api"
	"papio/internal/config"
	"papio/internal/ipc"
	"papio/internal/job"
	"papio/internal/review"
	"papio/internal/triage"
)

func TestReviewEvidenceCLIShowsTheSameComparison(t *testing.T) {
	e := &review.Evidence{
		Reason: "foreign_doi", ForeignDOI: true, Text: "1234 characters",
		RequestedDOI: "10.1000/request", RequestedYear: "2024", RequestedTitle: "River sediment",
		FoundDOI: "10.1000/other", FoundYears: "2023", TitleMatch: "1 of 2 significant words found",
	}
	row := api.ActionRow{HumanAction: job.HumanAction{ID: 17, Revision: 3, Kind: "verify_identity", JobID: "review_job", Status: "open"}, ReviewEvidence: e}
	for _, command := range []string{"actions show 17", "actions list", "inbox"} {
		for _, machine := range []bool{false, true} {
			var out bytes.Buffer
			root := NewInProcessRoot(&out, &out, config.Config{}, func(_ context.Context, method string, _ any, result any) error {
				switch method {
				case "actions.show_v1":
					*result.(*api.ActionRow) = row
				case "actions.list_v4":
					*result.(*api.ActionsPageV3) = api.ActionsPageV3{Actions: []api.ActionRow{row}}
				case "triage.snapshot_v2":
					*result.(*triage.Snapshot) = triage.Snapshot{Schema: triage.SchemaVersion, Items: []triage.Item{{
						Kind: triage.KindHumanAction, ID: "action:17", Title: "Check PDF", Ops: []string{"accept", "reject"},
						HumanAction: &triage.HumanAction{ActionID: 17, Revision: 3, ActionKind: row.Kind, ReviewEvidence: e},
					}}}
				default:
					t.Fatalf("unexpected RPC: %s", method)
				}
				return nil
			})
			args := strings.Fields(command)
			if machine {
				args = append(args, "--json")
			}
			root.SetArgs(args)
			if err := root.Execute(); err != nil {
				t.Fatalf("%v: %v", args, err)
			}
			if machine && (!json.Valid(out.Bytes()) || !strings.Contains(out.String(), `"review_evidence"`)) {
				t.Fatalf("%v: missing structured evidence: %s", args, out.String())
			}
			for _, want := range []string{e.RequestedTitle, e.RequestedDOI, e.RequestedYear, e.FoundDOI, e.FoundYears, e.Text, e.TitleMatch} {
				if !strings.Contains(out.String(), want) {
					t.Fatalf("%v missing %q: %s", args, want, out.String())
				}
			}
		}
	}
}

func TestInboxFallsBackToLegacySnapshotWithoutEvidence(t *testing.T) {
	var out bytes.Buffer
	root := NewInProcessRoot(&out, &out, config.Config{}, func(_ context.Context, method string, _ any, result any) error {
		switch method {
		case "triage.snapshot_v2":
			return &ipc.RemoteError{Code: "unknown_method", Message: "unknown method"}
		case "triage.snapshot":
			*result.(*triage.Snapshot) = triage.Snapshot{Items: []triage.Item{{
				Kind: triage.KindHumanAction, ID: "action:2", Title: "Check legacy PDF",
				HumanAction: &triage.HumanAction{ActionID: 2, ActionKind: "verify_identity", JobID: "legacy_job", Revision: 1},
			}}}
		default:
			t.Fatalf("unexpected method %s", method)
		}
		return nil
	})
	root.SetArgs([]string{"inbox"})
	if err := root.Execute(); err != nil || !strings.Contains(out.String(), "legacy_job") {
		t.Fatalf("old daemon: %v, %s", err, out.String())
	}
}
