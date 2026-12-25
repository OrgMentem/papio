// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package app

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"papio/internal/job"
)

func TestSubmitJoinsConfiguredAndRequestedImportTags(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.Config.Zotio.ImportTags = []string{"papio", "shared"}
	request := submitDedupRequest("request_tags_0001")
	request.Tags = []string{"shared", "lit-review"}
	result, err := svc.SubmitWithOptions(ctx, request, SubmitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.Get(ctx, result.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"papio", "shared", "lit-review"}; !reflect.DeepEqual(row.Policy.ImportTags, want) {
		t.Fatalf("import tags = %q, want %q", row.Policy.ImportTags, want)
	}

	request = submitDedupRequest("request_tags_0002")
	request.Identifiers.DOI = "10.1000/full-tags"
	for i := range 50 {
		request.Tags = append(request.Tags, fmt.Sprintf("tag-%d", i))
	}
	result, err = svc.SubmitWithOptions(ctx, request, SubmitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	row, err = jobs.Get(ctx, result.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if want := append([]string{"papio", "shared"}, request.Tags...); !reflect.DeepEqual(row.Policy.ImportTags, want) {
		t.Fatalf("import tags = %q, want %q", row.Policy.ImportTags, want)
	}
}

// A recheck repeats the earlier job, so it keeps that job's snapshot instead
// of taking tags configured since.
func TestRecheckKeepsTheOriginalImportTags(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.Config.Zotio.ImportTags = []string{"before"}
	first, err := svc.SubmitWithOptions(ctx, submitDedupRequest("request_tags_0003"), SubmitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.Transition(ctx, first.JobID, job.StateQueued, job.StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	if err := jobs.Transition(ctx, first.JobID, job.StateResolving, job.StateUnavailable, nil); err != nil {
		t.Fatal(err)
	}
	row, err := jobs.Get(ctx, first.JobID)
	if err != nil {
		t.Fatal(err)
	}
	svc.Config.Zotio.ImportTags = []string{"after"}
	again, err := svc.SubmitWithOptions(ctx, unavailableWorkRequest(row), SubmitOptions{recheckTags: row.Policy.ImportTags, RecheckOf: first.JobID, RecheckWindowDays: 14})
	if err != nil {
		t.Fatal(err)
	}
	row, err = jobs.Get(ctx, again.JobID)
	if err != nil || again.JobID == first.JobID || !reflect.DeepEqual(row.Policy.ImportTags, []string{"before"}) {
		t.Fatalf("recheck job %s tags = %q, %v; want a new job with the original tags", again.JobID, row.Policy.ImportTags, err)
	}
}
