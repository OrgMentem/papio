// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package job

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"papio/internal/work"
)

// The tags live in policy_json and in the job.created event, never in the job
// row: jobs.get and the ratified jobs.list_v2 return that row to clients that
// decode it strictly.
func TestImportTagsAreStoredButStayOffTheJobRow(t *testing.T) {
	ctx := context.Background()
	js := testStore(t)
	want := []string{"papio", "Smith, J."}
	id, err := js.CreateRequest(ctx, "request_tags_0001", work.Work{DOI: "10.1000/tags"}, "", "",
		Policy{AccessMode: "conservative", DesiredVersion: "any", Collection: "Reading", ImportTags: want}, nil, PrincipalCLI)
	if err != nil {
		t.Fatal(err)
	}
	row, err := js.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(row.Policy.ImportTags, want) || row.Policy.Collection != "Reading" {
		t.Fatalf("stored policy = %+v, want the tags and the rest of the policy", row.Policy)
	}
	wire, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(wire), `tags":`) {
		t.Fatalf("job row carries a tags key an older client rejects: %s", wire)
	}
	events, err := js.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	detail, _ := events[0]["detail"].(map[string]any)
	if got, _ := json.Marshal(detail["import_tags"]); string(got) != `["papio","Smith, J."]` {
		t.Fatalf("job.created detail = %#v, want the import tags", detail)
	}
}

// zotio.import_tags can change between two deliveries of one once-only
// request. A label must not refuse the replay.
func TestOnceReplayIgnoresChangedImportTags(t *testing.T) {
	ctx := context.Background()
	js := testStore(t)
	w := work.Work{DOI: "10.1000/once-tags"}
	submit := func(requestID string, tags ...string) CreateResult {
		t.Helper()
		result, err := js.CreateOnceRequestForWork(ctx, requestID, w, "", "",
			Policy{AccessMode: "conservative", DesiredVersion: "any", ImportTags: tags}, nil, Attribution{})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	first := submit("request_once_tags_1", "before")
	if replay := submit("request_once_tags_1", "after"); !replay.Existing || replay.JobID != first.JobID {
		t.Fatalf("replay = %+v, want job %s", replay, first.JobID)
	}
	if join := submit("request_once_tags_2"); !join.Existing || join.JobID != first.JobID {
		t.Fatalf("join = %+v, want live job %s", join, first.JobID)
	}
	row, err := js.Get(ctx, first.JobID)
	if err != nil || !reflect.DeepEqual(row.Policy.ImportTags, []string{"before"}) {
		t.Fatalf("tags = %q, %v; want the ones the job was queued with", row.Policy.ImportTags, err)
	}
}
