// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"encoding/json"

	"papio/internal/protocol"
	"papio/internal/syspause"
)

// SetPauseGate wires the daemon-wide acquisition pause after construction,
// like SetPulseService. Without it the bridge is never paused.
func (b *Bridge) SetPauseGate(gate *syspause.Gate) { b.pause = gate }

// systemPauseStatus tells the popup whether acquisition is paused. The browser
// can only read it: resuming is the operator's own command.
func (b *Bridge) systemPauseStatus(ctx context.Context, request *protocol.SystemPauseStatusRequestPayload) ([]json.RawMessage, error) {
	state, err := b.pause.Status(ctx)
	if err != nil {
		return b.unavailable(request.RequestID, "pause_unavailable", "the pause state is temporarily unavailable", "acquisition pause", err)
	}
	frame, err := b.frame(protocol.MsgSystemPauseStatusResponse, "", protocol.SystemPauseStatusResponsePayload{
		RequestID: request.RequestID, Paused: state.Paused, Reason: state.Reason, PausedAt: state.PausedAt,
	})
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}
