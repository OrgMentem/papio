// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package mcpserver

import (
	"context"
	"encoding/json"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"

	"papio/internal/api"
	"papio/internal/bootstrap"
	"papio/internal/ipc"
)

// RouterCaller stands in for `papio mcp`'s socket client: it sends each method
// through mcp.call_v1 on system's router and decodes as strictly as the socket
// client does. Exported for this package's external tests.
func RouterCaller(system *bootstrap.System) Caller {
	router := api.Router(system)
	return func(ctx context.Context, method string, params, result any) error {
		raw, err := json.Marshal(params)
		if err != nil {
			return err
		}
		if raw, err = json.Marshal(api.MCPCallParams{Method: method, Params: raw}); err != nil {
			return err
		}
		response, rpcErr := router.Handle(ctx, ipc.Request{Method: api.MethodMCPCall, Params: raw})
		if rpcErr != nil {
			return &ipc.RemoteError{Code: rpcErr.Code, Message: rpcErr.Message, Detail: rpcErr.Detail}
		}
		return ipc.DecodeResult(response, result)
	}
}

// TestServerOwnsNoDaemonState pins `papio mcp` as a client: a second System in
// the MCP process has its own browser bridge, budget latches and store
// connection, none of which the daemon sees.
func TestServerOwnsNoDaemonState(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, spec := range file.Imports {
			switch strings.Trim(spec.Path.Value, `"`) {
			case "papio/internal/bootstrap", "papio/internal/store", "database/sql":
				t.Errorf("%s imports %s; the MCP server reaches state only through its Caller", name, spec.Path.Value)
			}
		}
	}
}
