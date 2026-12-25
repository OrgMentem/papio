// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"encoding/json"

	"papio/internal/bootstrap"
	"papio/internal/ipc"
	"papio/internal/watch"
)

// The *_v2 watch methods carry a watch's Zotero tags. They exist because the
// older methods' params and results are decoded strictly on both sides, so a
// tags key there would break an older CLI or be refused by an older daemon.

func addWatchV2(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var input watch.TaggedCreateInput
	if err := ipc.DecodeParams(raw, &input); err != nil {
		return badParams(err)
	}
	created, rpcErr := createWatch(ctx, input.Input(), system)
	if rpcErr != nil {
		return nil, rpcErr
	}
	return marshal(created.Tagged())
}

func editWatchV2(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var input watch.TaggedEditInput
	if err := ipc.DecodeParams(raw, &input); err != nil {
		return badParams(err)
	}
	updated, rpcErr := updateWatch(ctx, input.Input(), system)
	if rpcErr != nil {
		return nil, rpcErr
	}
	return marshal(updated.Tagged())
}

func listWatchesV2(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	watches, rpcErr := loadWatches(ctx, raw, system)
	if rpcErr != nil {
		return nil, rpcErr
	}
	tagged := make([]watch.TaggedWatch, len(watches))
	for i, item := range watches {
		tagged[i] = item.Tagged()
	}
	return marshal(tagged)
}
