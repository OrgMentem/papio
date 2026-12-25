// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"encoding/json"

	"papio/internal/protocol"
)

// zoteroAutoFetch serves the popup switch. It turns the change trigger of the
// user's existing Zotero backfill watches on or off and never creates a watch:
// a new watch would also start on the whole backlog of missing PDFs.
func (b *Bridge) zoteroAutoFetch(ctx context.Context, request *protocol.ZoteroAutoFetchRequestPayload) ([]json.RawMessage, error) {
	result := protocol.ZoteroAutoFetchResultPayload{RequestID: request.RequestID}
	// Without zotio nothing can listen, so there is nothing to switch.
	if b.zotio != nil && b.watchRunner != nil && b.watchRunner.Store != nil {
		watches := b.watchRunner.Store
		if request.Enabled != nil {
			if err := watches.SetZoteroChangeTriggers(ctx, *request.Enabled); err != nil {
				return b.zoteroAutoFetchUnavailable(request.RequestID, err)
			}
		}
		available, enabled, err := watches.ZoteroChangeTriggerState(ctx)
		if err != nil {
			return b.zoteroAutoFetchUnavailable(request.RequestID, err)
		}
		result.Available, result.Enabled = available, enabled
	}
	frame, err := b.frame(protocol.MsgZoteroAutoFetchResult, "", result)
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

func (b *Bridge) zoteroAutoFetchUnavailable(requestID string, cause error) ([]json.RawMessage, error) {
	return b.unavailable(requestID, "zotero_auto_fetch_unavailable", "the Zotero auto-fetch setting is temporarily unavailable", "Zotero auto-fetch", cause)
}
