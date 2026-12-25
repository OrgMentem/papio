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
	"papio/internal/watch"
)

func TestWatchListShowsWhatStartedAnOnChangeWatch(t *testing.T) {
	list := func(t *testing.T, triggers any, args ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		root := NewInProcessRoot(&stdout, &stderr, config.Config{}, func(_ context.Context, method string, _ any, result any) error {
			switch method {
			case "watch.list_v2":
				*result.(*[]watch.Watch) = []watch.Watch{
					{ID: 1, Label: "backfill", Kind: watch.KindBackfill, CadenceHours: 24, Enabled: true},
					{ID: 2, Label: "plain", Kind: watch.KindBackfill, CadenceHours: 24, Enabled: true},
				}
			case "watch.change_triggers_v1":
				if err, ok := triggers.(error); ok {
					return err
				}
				*result.(*api.WatchChangeTriggersResult) = triggers.(api.WatchChangeTriggersResult)
			default:
				t.Fatalf("method = %q", method)
			}
			return nil
		})
		root.SetArgs(append(args, "watch", "list"))
		if err := root.Execute(); err != nil {
			t.Fatalf("watch list: %v (%s)", err, stderr.String())
		}
		return stdout.String()
	}
	result := api.WatchChangeTriggersResult{
		Listener: watch.ListenerListening,
		Triggers: []watch.ChangeTrigger{{WatchID: 1, LastTrigger: watch.TriggerChange, LastChangeRunAt: "2026-07-15T12:00:00Z"}},
	}
	if got, want := list(t, result), "1 | backfill | every 24h | enabled | on change | trigger: change\n2 | plain | every 24h | enabled\n"; got != want {
		t.Fatalf("watch list = %q, want %q", got, want)
	}
	result.Listener = watch.ListenerWaiting
	if got := list(t, result); !strings.Contains(got, "on change (waiting for Zotero desktop)") {
		t.Fatalf("watch list = %q, want the waiting state", got)
	}
	var page struct {
		Watches []map[string]any `json:"watches"`
	}
	if err := json.Unmarshal([]byte(list(t, result, "--json")), &page); err != nil {
		t.Fatal(err)
	}
	change, _ := page.Watches[0]["on_change"].(map[string]any)
	if change["trigger"] != "change" || change["listener"] != watch.ListenerWaiting {
		t.Fatalf("on_change = %v", change)
	}
	if _, ok := page.Watches[1]["on_change"]; ok || page.Watches[1]["label"] != "plain" {
		t.Fatalf("a watch without --on-change changed shape: %v", page.Watches[1])
	}
	// An older daemon has no such method and no such watch.
	if got := list(t, &ipc.RemoteError{Code: "unknown_method"}); strings.Contains(got, "on change") {
		t.Fatalf("watch list against an older daemon = %q", got)
	}
}

func TestWatchOnChangeFlagReachesTheDaemon(t *testing.T) {
	run := func(args ...string) (any, error) {
		var stdout, stderr bytes.Buffer
		var sent any
		root := NewInProcessRoot(&stdout, &stderr, config.Config{}, func(_ context.Context, _ string, params any, _ any) error {
			sent = params
			return nil
		})
		root.SetArgs(args)
		err := root.Execute()
		return sent, err
	}
	sent, err := run("watch", "add", "--kind", "backfill", "--on-change")
	if input, ok := sent.(watch.CreateInput); err != nil || !ok || !input.OnChange {
		t.Fatalf("add sent %#v, %v", sent, err)
	}
	sent, err = run("watch", "edit", "4", "--on-change=false")
	if input, ok := sent.(watch.EditInput); err != nil || !ok || input.OnChange == nil || *input.OnChange {
		t.Fatalf("edit sent %#v, %v", sent, err)
	}
	if _, err := run("watch", "add", "retrieval", "--on-change"); err == nil || !strings.Contains(err.Error(), "--kind backfill") {
		t.Fatalf("discovery --on-change error = %v", err)
	}
	// An older daemon refuses unknown fields, so an unused option stays off the wire.
	if raw, err := json.Marshal(watch.CreateInput{}); err != nil || strings.Contains(string(raw), "on_change") {
		t.Fatalf("default create input = %s, %v", raw, err)
	}
}
