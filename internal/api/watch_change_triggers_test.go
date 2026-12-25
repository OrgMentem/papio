// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"testing"

	"papio/internal/watch"
)

func TestWatchChangeTriggersMethod(t *testing.T) {
	system := testSystem(t)
	router := Router(system)
	var created, updated watch.Watch
	if rpcErr := callMethod(t, router, "watch.add", watch.CreateInput{Kind: watch.KindBackfill, CadenceHours: 24, PerRunCap: 5, OnChange: true}, &created); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	var result WatchChangeTriggersResult
	if rpcErr := callMethod(t, router, "watch.change_triggers_v1", struct{}{}, &result); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	// The listener exists but its loop is not running in this test.
	if result.Listener != watch.ListenerIdle || len(result.Triggers) != 1 || result.Triggers[0].WatchID != created.ID {
		t.Fatalf("result = %+v, want one trigger for watch %d and an idle listener", result, created.ID)
	}
	off := false
	if rpcErr := callMethod(t, router, "watch.edit_v1", watch.EditInput{ID: created.ID, OnChange: &off}, &updated); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	result = WatchChangeTriggersResult{}
	if rpcErr := callMethod(t, router, "watch.change_triggers_v1", struct{}{}, &result); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if len(result.Triggers) != 0 {
		t.Fatalf("triggers after turning it off = %+v", result.Triggers)
	}
	if rpcErr := callMethod(t, router, "watch.change_triggers_v1", map[string]any{"extra": 1}, &result); rpcErr == nil {
		t.Fatal("unknown parameter was accepted")
	}
}
