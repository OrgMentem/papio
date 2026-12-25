// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"papio/internal/bootstrap"
	"papio/internal/ipc"
	"papio/internal/publicationwatch"
	"papio/internal/watch"
)

// watchInputFailure reports a refusal of the caller's own input as
// invalid_argument with its message and leaves every other error to failure.
func watchInputFailure(err error) ([]byte, *ipc.RPCError) {
	if errors.Is(err, watch.ErrInvalidInput) || errors.Is(err, publicationwatch.ErrInvalidInput) {
		return badParams(err)
	}
	if errors.Is(err, watch.ErrNotConfigured) {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: safeMessage(err, "not configured")}
	}
	return failure(err)
}

func editWatch(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var input watch.EditInput
	if err := ipc.DecodeParams(raw, &input); err != nil {
		return badParams(err)
	}
	updated, rpcErr := updateWatch(ctx, input, system)
	if rpcErr != nil {
		return nil, rpcErr
	}
	return marshal(updated.V1())
}

func updateWatch(ctx context.Context, input watch.EditInput, system *bootstrap.System) (*watch.Watch, *ipc.RPCError) {
	if system == nil || system.Watches == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "watchlists are not configured"}
	}
	updated, err := system.Watches.Edit(ctx, input)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &ipc.RPCError{Code: "not_found", Message: fmt.Sprintf("watch %d not found; run `papio watch list` to see watch ids", input.ID)}
	}
	if err != nil {
		_, rpcErr := watchInputFailure(err)
		return nil, rpcErr
	}
	return updated, nil
}

// WatchChangeTriggersResult is watch.change_triggers_v1: the on-change
// backfill watches, and what the daemon's Zotero change listener does now.
type WatchChangeTriggersResult struct {
	Listener string                `json:"listener"`
	Triggers []watch.ChangeTrigger `json:"triggers"`
}

// listChangeTriggers is its own method because an older CLI refuses a
// watch.list row that has a field it does not know.
func listChangeTriggers(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var input struct{}
	if err := ipc.DecodeParams(raw, &input); err != nil {
		return badParams(err)
	}
	if system == nil || system.Watches == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "watchlists are not configured"}
	}
	triggers, err := system.Watches.ChangeTriggers(ctx)
	if err != nil {
		return failure(err)
	}
	listener := watch.ListenerUnsupported
	if system.ZoteroChanges != nil {
		listener = system.ZoteroChanges.State()
	}
	return marshal(WatchChangeTriggersResult{Listener: listener, Triggers: triggers})
}

func addGenericBackfill(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var input watch.GenericBackfillInput
	if err := ipc.DecodeParams(raw, &input); err != nil {
		return badParams(err)
	}
	if system == nil || system.WatchRunner == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "watchlists are not configured"}
	}
	created, err := system.WatchRunner.AddGenericBackfill(ctx, input)
	if err != nil {
		return watchInputFailure(err)
	}
	return marshal(created)
}

func addPublicationWatch(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var input publicationwatch.AddInput
	if err := ipc.DecodeParams(raw, &input); err != nil {
		return badParams(err)
	}
	if err := publicationConfigured(system); err != nil {
		return nil, err
	}
	result, err := system.PublicationWatches.Add(ctx, input)
	if err != nil {
		return watchInputFailure(err)
	}
	return marshal(result)
}

func listPublicationWatches(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var input struct{}
	if err := ipc.DecodeParams(raw, &input); err != nil {
		return badParams(err)
	}
	if err := publicationConfigured(system); err != nil {
		return nil, err
	}
	result, err := system.PublicationWatches.List(ctx)
	if err != nil {
		return failure(err)
	}
	return marshal(result)
}

func publicationNotices(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var input watch.IDInput
	if err := ipc.DecodeParams(raw, &input); err != nil {
		return badParams(err)
	}
	if err := publicationConfigured(system); err != nil {
		return nil, err
	}
	result, err := system.PublicationWatches.Notices(ctx, input.ID)
	if err != nil {
		return failure(err)
	}
	return marshal(result)
}

func runPublicationWatch(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var input watch.IDInput
	if err := ipc.DecodeParams(raw, &input); err != nil {
		return badParams(err)
	}
	if err := publicationConfigured(system); err != nil {
		return nil, err
	}
	result, err := system.PublicationWatches.Run(ctx, input.ID)
	if err != nil {
		return failure(err)
	}
	return marshal(result)
}

func pausePublicationWatch(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var input watch.IDInput
	if err := ipc.DecodeParams(raw, &input); err != nil {
		return badParams(err)
	}
	if err := publicationConfigured(system); err != nil {
		return nil, err
	}
	if err := system.PublicationWatches.Pause(ctx, input.ID); err != nil {
		return failure(err)
	}
	return marshal(map[string]any{"id": input.ID, "paused": true})
}

func acquirePublicationNotice(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var input struct {
		NoticeID int64 `json:"notice_id"`
	}
	if err := ipc.DecodeParams(raw, &input); err != nil {
		return badParams(err)
	}
	if err := publicationConfigured(system); err != nil {
		return nil, err
	}
	result, err := system.PublicationWatches.Acquire(ctx, input.NoticeID)
	if err != nil {
		return failure(err)
	}
	return marshal(result)
}

func publicationConfigured(system *bootstrap.System) *ipc.RPCError {
	if system == nil || system.PublicationWatches == nil {
		return &ipc.RPCError{Code: "precondition_failed", Message: "publication watches are not configured"}
	}
	return nil
}
