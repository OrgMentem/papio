// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package zotio

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"papio/internal/job"
)

const (
	tagAddApplied = `{"schema_version":1,"ok":true,"operation":"items.tags.add","mode":"apply","result":{"summary":{"attempted":1,"applied":1},"items":[{"key":"PA12RE34","status":"applied"}]}}`
	tagAddNoOp    = `{"schema_version":1,"ok":true,"operation":"items.tags.add","mode":"apply","result":{"summary":{"attempted":1,"no_op":1},"items":[{"key":"PA12RE34","status":"no_op","reason":{"tag_types":{"papio":0,"Smith, J.":1}}}]}}`
)

// taggingCLI answers "items tags add" and leaves every other command to planCLI.
type taggingCLI struct {
	*planCLI
	out  string
	err  error
	args [][]string
}

func (c *taggingCLI) RunJSON(ctx context.Context, args ...string) (json.RawMessage, error) {
	if i := slices.Index(args, "tags"); i > 0 && args[i-1] == "items" {
		c.args = append(c.args, append([]string(nil), args...))
		c.callOrder = append(c.callOrder, "tags")
		return json.RawMessage(c.out), c.err
	}
	return c.planCLI.RunJSON(ctx, args...)
}

// taggedImport imports one new parent for a job queued with the given tags.
func taggedImport(t *testing.T, cli *taggingCLI, tags ...string) (*Service, string) {
	t.Helper()
	cli.planCLI = &planCLI{
		manifest: `{"schema_version":2,"entries":[{"path":"paper.pdf","classification":"new","action":"create","identifier_type":"doi","identifier":"10.1002/example","status":"resolved","item":{"itemType":"journalArticle","title":"Example Paper","DOI":"10.1002/example"}}]}`,
		preview:  `{"ok":true,"mode":"preview","plan":{"summary":{"planned":1,"no_op":0,"invalid":0}},"result":null}`,
		apply:    `{"schema_version":1,"ok":true,"operation":"import.apply","mode":"apply","plan":{"summary":{"planned":1}},"result":{"summary":{"attempted":1,"applied":1,"no_op":0,"conflicts":0,"failed":0},"items":[{"op_id":"import.apply:001:create","key":"PA12RE34","status":"applied","reason":{"attachment_key":"AT56CH90","committed":true,"key":"PA12RE34","parent_key":"PA12RE34","via":"connector"}}]}}`,
	}
	service, jobID := readyPlanService(t, "", cli)
	if len(tags) != 0 {
		raw, err := json.Marshal(tags)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := service.Store.DB().Exec(`UPDATE jobs SET policy_json = json_set(policy_json, '$.import_tags', json(?)) WHERE id = ?`, string(raw), jobID); err != nil {
			t.Fatal(err)
		}
	}
	status, parentKey, _, err := service.PlanAndApply(context.Background(), jobID)
	if err != nil || status != "applied" || parentKey != "PA12RE34" {
		t.Fatalf("import = (%q, %q, %v), want applied PA12RE34", status, parentKey, err)
	}
	return service, jobID
}

func countEvents(t *testing.T, service *Service, jobID, kind string) int {
	t.Helper()
	var n int
	if err := service.Store.DB().QueryRow(`SELECT COUNT(*) FROM events WHERE job_id = ? AND kind = ?`, jobID, kind).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Every tag goes in one automatic-tag write to the library the import used:
// no --group override, unlike the exception tags.
func TestImportAddsTheJobsTagsAsAutomaticTags(t *testing.T) {
	cli := &taggingCLI{out: tagAddApplied}
	service, jobID := taggedImport(t, cli, "papio", "Smith, J.")
	want := []string{"--agent", "--yes", "items", "tags", "add", "--automatic", "--tag=papio", "--tag=Smith, J.", "PA12RE34"}
	if len(cli.args) != 1 || !reflect.DeepEqual(cli.args[0], want) {
		t.Fatalf("tag commands = %q, want one %q", cli.args, want)
	}
	detail := zotioEventDetail(t, service, jobID, followUpTagFiling)
	if detail["status"] != "applied" || detail["parent_key"] != "PA12RE34" || !reflect.DeepEqual(detail["tags"], []any{"papio", "Smith, J."}) {
		t.Fatalf("tag filing event = %#v", detail)
	}

	// The exception-tag reconciler owns only its ledger, so it has nothing to
	// say about a user's tag.
	var ledger int
	if err := service.Store.DB().QueryRow(`SELECT COUNT(*) FROM zotio_tag_state`).Scan(&ledger); err != nil || ledger != 0 {
		t.Fatalf("tag ledger rows = %d, %v; want none for user tags", ledger, err)
	}
	result, err := service.ReconcileTags(context.Background())
	if err != nil || result.Removed != 0 || len(cli.args) != 1 {
		t.Fatalf("reconcile = %+v, %v with %d tag commands; want user tags untouched", result, err, len(cli.args))
	}
}

func TestImportWithoutTagsRunsNoTagCommand(t *testing.T) {
	cli := &taggingCLI{out: tagAddApplied}
	service, jobID := taggedImport(t, cli)
	if len(cli.args) != 0 || countEvents(t, service, jobID, followUpTagFiling) != 0 {
		t.Fatalf("an untagged import ran %q", cli.args)
	}
}

// The item already has every tag, one of them set by hand: that is success.
func TestImportTagsAlreadyPresentCountAsApplied(t *testing.T) {
	cli := &taggingCLI{out: tagAddNoOp}
	service, jobID := taggedImport(t, cli, "papio", "Smith, J.")
	if detail := zotioEventDetail(t, service, jobID, followUpTagFiling); detail["status"] != "applied" {
		t.Fatalf("no-op tag filing event = %#v, want applied", detail)
	}
}

// A connector import reaches the Web API only after the desktop syncs, so the
// first tag write commonly answers 404. It must not undo the import, and
// maintenance must repeat it.
func TestFollowUpRetrierTagsOnceZoteroSyncs(t *testing.T) {
	cli := &taggingCLI{err: errors.New("zotio items: GET /items/PA12RE34 returned HTTP 404: Not found")}
	service, jobID := taggedImport(t, cli, "papio")
	row, err := service.Bundle.Jobs.Get(context.Background(), jobID)
	if err != nil || row.State != job.StateImported {
		t.Fatalf("job state = %q, %v; want imported despite the failed tags", row.State, err)
	}
	detail, failedAt := latestZotioEvent(t, service, jobID, followUpTagFiling)
	if detail["status"] != "error" || detail["error_http_status"] != float64(404) || detail["error_hint"] != webAPINotSyncedHint {
		t.Fatalf("failed tag filing event = %#v", detail)
	}

	runFollowUps(t, service, failedAt.Add(followUpRetryDelays[0]-time.Second))
	if len(cli.args) != 1 {
		t.Fatalf("retried inside the first delay: %d commands", len(cli.args))
	}
	cli.out, cli.err = tagAddApplied, nil
	runFollowUps(t, service, failedAt.Add(followUpRetryDelays[0]))
	if detail, _ := latestZotioEvent(t, service, jobID, followUpTagFiling); len(cli.args) != 2 || detail["status"] != "applied" {
		t.Fatalf("after sync: %d commands, event %#v; want one retry that applied", len(cli.args), detail)
	}
	runFollowUps(t, service, failedAt.Add(30*24*time.Hour))
	if len(cli.args) != 2 {
		t.Fatalf("settled tags were written again: %d commands", len(cli.args))
	}
}

func TestInterruptedTagWriteRetriesAfterImport(t *testing.T) {
	cli := &taggingCLI{err: context.Canceled}
	service, jobID := taggedImport(t, cli, "research")
	if countEvents(t, service, jobID, followUpTagFiling) != 0 || countEvents(t, service, jobID, followUpsComplete) != 0 {
		t.Fatal("interrupted command marked complete")
	}
	markFollowUpsCompleteAt(t, service, "job_earlier_import", time.Now().Add(-time.Hour))
	cli.err, cli.out = nil, tagAddApplied
	runFollowUps(t, service, time.Now())
	if len(cli.args) != 2 || countEvents(t, service, jobID, followUpsComplete) != 1 {
		t.Fatalf("maintenance did not finish tagging: %v", cli.args)
	}
}

// A process death between the import and its follow-ups leaves no event. The
// repair must add the tags even when tags are all the policy asks for.
func TestFollowUpRetrierRepairsMissedTags(t *testing.T) {
	cli := &taggingCLI{out: tagAddApplied}
	service, jobID := taggedImport(t, cli, "papio")
	if _, err := service.Store.DB().Exec(`DELETE FROM events WHERE job_id = ? AND kind IN (?, ?)`, jobID, followUpTagFiling, followUpsComplete); err != nil {
		t.Fatal(err)
	}
	markFollowUpsCompleteAt(t, service, "job_earlier_import", time.Now().Add(-30*24*time.Hour))
	cli.args = nil
	runFollowUps(t, service, time.Now())
	runFollowUps(t, service, time.Now())
	if len(cli.args) != 1 || countEvents(t, service, jobID, followUpTagFiling) != 1 || countEvents(t, service, jobID, followUpsComplete) != 1 {
		t.Fatalf("repair ran %d tag commands, want exactly one and a completion marker", len(cli.args))
	}
}
