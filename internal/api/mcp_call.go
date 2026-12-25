// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"encoding/json"

	"papio/internal/ipc"
	"papio/internal/job"
)

// MethodMCPCall is the method `papio mcp` sends every daemon call through.
const MethodMCPCall = "mcp.call_v1"

// MCPCallParams names one router method and its params object. The result of
// mcp.call_v1 is the named method's own result, unwrapped.
type MCPCallParams struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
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
// router leaves out daemon.shutdown, which no MCP surface ever served, and
// mcp.call_v1 itself.
func mcpCall(router ipc.Router) ipc.MethodHandler {
	return func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
		var params MCPCallParams
		if err := ipc.DecodeParams(raw, &params); err != nil {
			return badParams(err)
		}
		return router.Handle(WithPrincipal(ctx, job.PrincipalMCP), ipc.Request{Method: params.Method, Params: params.Params})
	}
}
