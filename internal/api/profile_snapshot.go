// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"encoding/json"
	"log"

	"papio/internal/bootstrap"
	"papio/internal/ipc"
	"papio/internal/profilesnapshot"
)

// ProfileSnapshotParams are the profile.snapshot_v1 parameters. Output is an
// absolute path, because the daemon has a working directory of its own.
type ProfileSnapshotParams struct {
	Output             string `json:"output"`
	IncludeDiagnostics bool   `json:"include_diagnostics,omitempty"`
	IncludeQuarantine  bool   `json:"include_quarantine,omitempty"`
	IncludeCommands    bool   `json:"include_commands,omitempty"`
	SkipDamaged        bool   `json:"skip_damaged,omitempty"`
}

func profileSnapshot(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params ProfileSnapshotParams
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if system == nil || system.Store == nil || system.Artifacts == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "the store is not configured"}
	}
	summary, err := profilesnapshot.Create(ctx, profilesnapshot.CreateOptions{
		Store: system.Store, Artifacts: system.Artifacts,
		DataDir: system.Config.DataDir, ConfigPath: system.Config.Path,
		Output: params.Output, PapioVersion: Version,
		IncludeDiagnostics: params.IncludeDiagnostics, IncludeQuarantine: params.IncludeQuarantine,
		IncludeCommands: params.IncludeCommands, SkipDamaged: params.SkipDamaged,
	})
	if profilesnapshot.IsRefusal(err) {
		log.Printf("rpc profile snapshot refused: %v", err)
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: safeMessage(err, "the profile cannot be snapshotted; the cause is in the daemon log")}
	}
	if err != nil {
		return failure(err)
	}
	return marshal(summary)
}
