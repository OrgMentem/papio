// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"encoding/json"
	"errors"
	"log"

	"papio/internal/bootstrap"
	"papio/internal/config"
	"papio/internal/ipc"
)

// ConfigSchemaVersion versions the config.*_v1 results. These results are
// strict-decoded, so a changed shape needs a new method name as well.
const ConfigSchemaVersion = 1

// ConfigSnapshotResult is the redacted configuration file at one revision,
// from config.snapshot_v1. Values are the file's, over the shipped defaults.
type ConfigSnapshotResult struct {
	SchemaVersion int            `json:"schema_version"`
	Revision      string         `json:"revision"`
	ConfigPath    string         `json:"config_path"`
	Exists        bool           `json:"exists"`
	Fields        []config.Field `json:"fields"`
	// Templates lists the keys of a named table that does not exist yet.
	Templates []config.Field `json:"templates"`
	// ReloadPending and RestartPending name the keys whose value in the file
	// is not the one the daemon runs with.
	ReloadPending  []string `json:"reload_pending"`
	RestartPending []string `json:"restart_pending"`
}

// ConfigPatchParams binds a JSON merge patch to the revision it was made for.
type ConfigPatchParams struct {
	Revision string          `json:"revision"`
	Patch    json.RawMessage `json:"patch"`
}

// ConfigFieldChange is one key a patch changes. Applies is "live" or
// "restart".
type ConfigFieldChange struct {
	Path    string `json:"path"`
	Applies string `json:"applies"`
}

// ConfigChangeResult answers config.validate_v1, config.apply_v1 and
// config.reload_v1. It names keys and never carries values.
type ConfigChangeResult struct {
	SchemaVersion int    `json:"schema_version"`
	Revision      string `json:"revision"`
	ConfigPath    string `json:"config_path"`
	// Saved is true when this call wrote the file.
	Saved bool `json:"saved"`
	// DurabilityUnconfirmed reports a saved file that a power loss could still
	// revert.
	DurabilityUnconfirmed bool                `json:"durability_unconfirmed,omitempty"`
	BackupPath            string              `json:"backup_path,omitempty"`
	Changes               []ConfigFieldChange `json:"changes"`
	// Reloaded lists the keys the daemon adopted; for config.validate_v1, the
	// keys it would adopt.
	Reloaded []string `json:"reloaded"`
	// RestartPending lists every key that waits for a daemon restart.
	RestartPending []string `json:"restart_pending"`
}

func configSnapshot(_ context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct{}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	edit, state, err := system.OpenConfig()
	if err != nil {
		return configFailure(err)
	}
	return marshal(ConfigSnapshotResult{
		SchemaVersion: ConfigSchemaVersion, Revision: edit.Revision(), ConfigPath: system.Config.Path, Exists: edit.Exists(),
		Fields: edit.Config().Fields(), Templates: config.FieldTemplates(),
		ReloadPending: state.Reloaded, RestartPending: state.RestartPending,
	})
}

func configPatch(_ context.Context, raw json.RawMessage, system *bootstrap.System, publish bool) ([]byte, *ipc.RPCError) {
	var params ConfigPatchParams
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if params.Revision == "" {
		return nil, &ipc.RPCError{Code: "invalid_argument", Message: "revision is required; read it from config.snapshot_v1 ('papio config show')"}
	}
	change, err := system.PatchConfig(params.Revision, params.Patch, publish)
	if err != nil {
		return configFailure(err)
	}
	return configChange(system, change)
}

func configReload(_ context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct{}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	change, err := system.ReloadConfig()
	if err != nil {
		return configFailure(err)
	}
	return configChange(system, change)
}

func configChange(system *bootstrap.System, change bootstrap.ConfigChange) ([]byte, *ipc.RPCError) {
	result := ConfigChangeResult{
		SchemaVersion: ConfigSchemaVersion, Revision: change.Revision, ConfigPath: system.Config.Path,
		Saved: change.Published, DurabilityUnconfirmed: change.Unconfirmed, BackupPath: change.Backup,
		Changes:  make([]ConfigFieldChange, 0, len(change.Changed)),
		Reloaded: change.Reloaded, RestartPending: change.RestartPending,
	}
	for _, path := range change.Changed {
		result.Changes = append(result.Changes, ConfigFieldChange{Path: path, Applies: config.FieldApplies(path)})
	}
	return marshal(result)
}

// configFailure classifies a refused configuration call. A patch error is the
// caller's to read; any other load or save error can quote the file, so only
// its kind is reported.
func configFailure(err error) ([]byte, *ipc.RPCError) {
	var patchErr *config.PatchError
	var lost *config.ErrRewriteLosesValues
	var unset *config.ErrAccessModeUnset
	switch {
	case errors.As(err, &patchErr):
		return nil, &ipc.RPCError{Code: "invalid_argument", Message: safeMessage(err, "the patched configuration is not valid")}
	case errors.Is(err, config.ErrConfigChanged):
		return nil, &ipc.RPCError{Code: "conflict", Message: "the configuration changed since that revision; run 'papio config show' and make the change again"}
	case errors.Is(err, config.ErrConfigBusy):
		return nil, &ipc.RPCError{Code: "conflict", Message: err.Error()}
	case errors.As(err, &lost), errors.As(err, &unset):
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: safeMessage(err, "the configuration file cannot be used as it is; edit config.toml directly")}
	case errors.Is(err, bootstrap.ErrConfigNotFile):
		return nil, &ipc.RPCError{Code: "unavailable", Message: err.Error()}
	default:
		log.Printf("rpc config: the configuration file could not be read or saved (%T)", err)
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "the configuration file could not be read or saved; nothing was changed. Run 'papio doctor' for the cause"}
	}
}
