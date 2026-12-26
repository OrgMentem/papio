// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"encoding/json"
	"errors"

	"papio/internal/bootstrap"
	"papio/internal/ipc"
	"papio/internal/syspause"
)

// systemStatus, systemPause and systemResume serve the daemon-wide acquisition
// pause. They are new method names with a result of their own
// (syspause.State), so no existing result widens.
func systemStatus(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct{}
	return systemCall(raw, &params, system, func(gate *syspause.Gate) (syspause.State, error) { return gate.Status(ctx) })
}

func systemPause(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		Reason string `json:"reason,omitempty"`
	}
	return systemCall(raw, &params, system, func(gate *syspause.Gate) (syspause.State, error) { return gate.Pause(ctx, params.Reason) })
}

func systemResume(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct{}
	return systemCall(raw, &params, system, func(gate *syspause.Gate) (syspause.State, error) { return gate.Resume(ctx) })
}

func systemCall(raw json.RawMessage, params any, system *bootstrap.System, call func(*syspause.Gate) (syspause.State, error)) ([]byte, *ipc.RPCError) {
	if err := ipc.DecodeParams(raw, params); err != nil {
		return badParams(err)
	}
	if system == nil || system.Pause == nil {
		return nil, &ipc.RPCError{Code: "unavailable", Message: "pausing acquisition is unavailable with this daemon"}
	}
	state, err := call(system.Pause)
	if errors.Is(err, syspause.ErrReasonTooLong) {
		return badParams(err)
	}
	if err != nil {
		return failure(err)
	}
	return marshal(state)
}
