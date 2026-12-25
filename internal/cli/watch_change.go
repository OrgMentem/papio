// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"slices"

	"papio/internal/api"
	"papio/internal/store"
	"papio/internal/watch"
)

// watchChanges joins the on-change state to the watch list by watch ID.
type watchChanges struct {
	listener string
	byWatch  map[int64]watch.ChangeTrigger
}

// watchListRow is one `watch list --json` row. A watch without --on-change
// prints exactly as it did before the option existed.
type watchListRow struct {
	watch.Watch
	OnChange *watchChangeRow `json:"on_change,omitempty"`
}

type watchChangeRow struct {
	// Listener is what the daemon's Zotero change listener does now.
	Listener  string `json:"listener"`
	Trigger   string `json:"trigger,omitempty"`
	LastRunAt string `json:"last_run_at,omitempty"`
	LastError string `json:"last_error,omitempty"`
}

// watchChangeTriggers reads the on-change state. A daemon without the method
// has no on-change watches, and neither does a list without a backfill watch.
func watchChangeTriggers(ctx context.Context, opt *options, watches []watch.Watch) (watchChanges, error) {
	if !slices.ContainsFunc(watches, func(item watch.Watch) bool { return item.Kind == watch.KindBackfill }) {
		return watchChanges{}, nil
	}
	var result api.WatchChangeTriggersResult
	if err := opt.call(ctx, "watch.change_triggers_v1", struct{}{}, &result); err != nil {
		if isUnknownMethod(err) {
			return watchChanges{}, nil
		}
		return watchChanges{}, err
	}
	changes := watchChanges{listener: result.Listener, byWatch: make(map[int64]watch.ChangeTrigger, len(result.Triggers))}
	for _, trigger := range result.Triggers {
		changes.byWatch[trigger.WatchID] = trigger
	}
	return changes, nil
}

func (c watchChanges) rows(watches []watch.Watch) []watchListRow {
	rows := make([]watchListRow, len(watches))
	for i, item := range watches {
		rows[i].Watch = item
		if trigger, ok := c.byWatch[item.ID]; ok {
			rows[i].OnChange = &watchChangeRow{
				Listener: c.listener, Trigger: trigger.LastTrigger,
				LastRunAt: trigger.LastChangeRunAt, LastError: trigger.LastChangeError,
			}
		}
	}
	return rows
}

// summary is the text-output suffix for one watch, or "".
func (c watchChanges) summary(watchID int64) string {
	trigger, ok := c.byWatch[watchID]
	if !ok {
		return ""
	}
	text := " | on change"
	switch c.listener {
	case watch.ListenerWaiting:
		text += " (waiting for Zotero desktop)"
	case watch.ListenerUnsupported:
		text += " (not available: needs zotio with `desktop status`; only the cadence runs)"
	case watch.ListenerFailed:
		text += " (cannot listen now; papio tries again)"
	}
	if trigger.LastTrigger != "" {
		text += " | trigger: " + trigger.LastTrigger
	}
	if trigger.LastChangeError != "" {
		text += " | last change run: " + store.StripTerminalControls(trigger.LastChangeError)
	}
	return text
}
