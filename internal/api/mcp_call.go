// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"papio/internal/bootstrap"
	"papio/internal/ipc"
	"papio/internal/job"
)

// MethodMCPCall is the method `papio mcp` sends every daemon call through.
const MethodMCPCall = "mcp.call_v1"

// MCPCallParams names one router method and its params object. Config is the
// absolute path of the config file the caller selected. The result of
// mcp.call_v1 is the named method's own result, unwrapped.
type MCPCallParams struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Config string          `json:"config,omitempty"`
}

// mcpCall runs one router method as the MCP principal. `papio mcp` is a client
// of the daemon's socket like the CLI, so the daemon cannot tell the two apart
// by transport, and the request envelope is fail-closed: an older daemon drops a
// request that carries an extra field. A method name is the one addition an
// older daemon answers cleanly (unknown_method).
//
// The tag is what acknowledgeClosure refuses and what work_requests.requester
// records. It is a label the caller chooses, not an authenticated identity
// (ADR-0007, ADR-0014): the socket already serves every method to the same user,
// so this method grants nothing.
//
// Two profiles can share a data directory, and so a socket. A daemon applies its
// own access policy, so it refuses a caller that selected another config file
// rather than run that caller's work under this one.
//
// router leaves out daemon.shutdown, which no MCP surface ever served, and
// mcp.call_v1 itself.
func mcpCall(router ipc.Router, system *bootstrap.System) ipc.MethodHandler {
	return func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
		var params MCPCallParams
		if err := ipc.DecodeParams(raw, &params); err != nil {
			return badParams(err)
		}
		if system != nil && !sameConfigFile(system.Config.Path, params.Config) {
			return nil, &ipc.RPCError{Code: "precondition_failed", Message: fmt.Sprintf(
				"the running papio daemon uses the config %s, but this `papio mcp` uses %s, and both name one data directory; run 'papio --config %s daemon stop', then repeat the call to start the daemon with your config, or give each config its own data_dir",
				system.Config.Path, params.Config, system.Config.Path)}
		}
		return router.Handle(WithPrincipal(ctx, job.PrincipalMCP), ipc.Request{Method: params.Method, Params: params.Params})
	}
}

// sameConfigFile reports whether two config paths name one profile. A symlink
// and a differently cased spelling name the same file.
func sameConfigFile(own, caller string) bool {
	if own == "" || caller == "" {
		return own == caller
	}
	if absolute, err := filepath.Abs(own); err == nil {
		own = absolute
	}
	if own == caller {
		return true
	}
	ownInfo, ownErr := os.Stat(own)
	callerInfo, callerErr := os.Stat(caller)
	return ownErr == nil && callerErr == nil && os.SameFile(ownInfo, callerInfo)
}
