// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package batch

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"testing"

	"papio/internal/protocol"
)

type tagBatchCaller struct {
	baseBatchCaller
	mu   sync.Mutex
	tags map[string][]string
}

func (c *tagBatchCaller) Call(ctx context.Context, method string, params, result any) error {
	if method != "acquire.submit_batch_v1" {
		return c.baseBatchCaller.Call(ctx, method, params, result)
	}
	request := params.(submitParams).Request
	c.mu.Lock()
	c.tags[request.Identifiers.DOI] = request.Tags
	c.mu.Unlock()
	result.(*submitResult).JobID = "job-" + request.RequestID
	return nil
}

func TestSubmitJoinsBatchAndRecordTags(t *testing.T) {
	var requests []protocol.WorkRequest
	for _, line := range []string{
		`{"doi":"10.1000/tagged","tags":["mine","papio"]}`,
		`{"doi":"10.1000/plain"}`,
	} {
		request, err := ParseWork([]byte(line))
		if err != nil {
			t.Fatal(err)
		}
		requests = append(requests, request)
	}
	caller := &tagBatchCaller{tags: map[string][]string{}}
	dataDir := t.TempDir()
	output, err := Submit(context.Background(), caller, dataDir, requests, SubmitOptions{Tags: []string{"papio"}})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{"10.1000/tagged": {"papio", "mine"}, "10.1000/plain": {"papio"}}
	if !reflect.DeepEqual(caller.tags, want) {
		t.Fatalf("submitted tags = %q, want %q", caller.tags, want)
	}
	manifest, err := Load(dataDir, output.BatchID)
	if err != nil || !reflect.DeepEqual(manifest.Works[1].Work.Tags, []string{"papio"}) {
		t.Fatalf("manifest = %+v, %v; want the tags a resubmission needs", manifest, err)
	}
}

func TestParseWorkRejectsReservedTag(t *testing.T) {
	if _, err := ParseWork([]byte(`{"doi":"10.1000/x","tags":["papio:retracted"]}`)); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("ParseWork error = %v, want the reserved-prefix refusal", err)
	}
}
