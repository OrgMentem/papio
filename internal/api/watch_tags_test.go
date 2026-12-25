// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"papio/internal/watch"
)

// Only the methods that came with the tags carry them: an older CLI decodes
// the older results with unknown fields refused.
func TestWatchTagsTravelOnlyOnV2Methods(t *testing.T) {
	router := Router(testSystem(t))
	var created watch.TaggedWatch
	if rpcErr := callMethod(t, router, "watch.add_v2", map[string]any{
		"query": "tags", "cadence_hours": 24, "per_run_cap": 5, "tags": []string{"papio"},
	}, &created); rpcErr != nil {
		t.Fatalf("watch.add_v2 = %#v", rpcErr)
	}
	if !reflect.DeepEqual(created.Tags, []string{"papio"}) || created.ID == 0 {
		t.Fatalf("watch.add_v2 = %+v", created)
	}

	var raw json.RawMessage
	if rpcErr := callMethod(t, router, "watch.list", struct{}{}, &raw); rpcErr != nil || strings.Contains(string(raw), `"tags":`) {
		t.Fatalf("watch.list = %s, %#v; want no tags key", raw, rpcErr)
	}
	if rpcErr := callMethod(t, router, "watch.edit_v1", map[string]any{"id": created.ID, "label": "renamed"}, &raw); rpcErr != nil || strings.Contains(string(raw), `"tags":`) {
		t.Fatalf("watch.edit_v1 = %s, %#v; want no tags key", raw, rpcErr)
	}
	for _, method := range []string{"watch.add", "watch.edit_v1"} {
		if rpcErr := callMethod(t, router, method, map[string]any{"tags": []string{"x"}}, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
			t.Fatalf("%s with tags = %#v, want invalid_argument", method, rpcErr)
		}
	}

	var updated watch.TaggedWatch
	if rpcErr := callMethod(t, router, "watch.edit_v2", map[string]any{"id": created.ID, "tags": []string{"a", "b"}}, &updated); rpcErr != nil {
		t.Fatalf("watch.edit_v2 = %#v", rpcErr)
	}
	var listed []watch.TaggedWatch
	if rpcErr := callMethod(t, router, "watch.list_v2", struct{}{}, &listed); rpcErr != nil {
		t.Fatalf("watch.list_v2 = %#v", rpcErr)
	}
	if len(listed) != 1 || listed[0].Label != "renamed" || !reflect.DeepEqual(listed[0].Tags, []string{"a", "b"}) || !reflect.DeepEqual(updated.Tags, listed[0].Tags) {
		t.Fatalf("watch.list_v2 = %+v after edit %+v", listed, updated)
	}
	if rpcErr := callMethod(t, router, "watch.edit_v2", map[string]any{"id": created.ID + 9, "tags": []string{"a"}}, nil); rpcErr == nil || rpcErr.Code != "not_found" {
		t.Fatalf("watch.edit_v2 of a missing watch = %#v, want not_found", rpcErr)
	}
	if rpcErr := callMethod(t, router, "watch.add_v2", map[string]any{"query": "q", "cadence_hours": 24, "tags": []string{"papio:x"}}, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
		t.Fatalf("reserved tag = %#v, want invalid_argument", rpcErr)
	}
}
