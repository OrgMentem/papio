// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"

	"papio/internal/api"
	"papio/internal/config"
	"papio/internal/daemon"
	"papio/internal/mcpserver"
)

func newMCPCommand(opt *options) *cobra.Command {
	return &cobra.Command{
		Use:         "mcp",
		Short:       "Serve papio tools and resources over MCP stdio",
		Annotations: map[string]string{"mcp:hidden": "true"},
		Args:        cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// A broken config fails here, where the host shows it, and not on
			// the first tool call.
			if _, err := opt.loadConfig(); err != nil {
				return err
			}
			client := newMCPClient(opt)
			return mcpserver.Run(cmd.Context(), client.call, client.dataDir, client.root)
		},
	}
}

// mcpClient is the daemon connection of one `papio mcp` process. It reaches the
// daemon as every CLI command does (the config's socket, with autostart), and
// tags each call as the MCP principal. The config is read again on every call,
// so a long-lived MCP host follows an edit the way the next CLI command does.
type mcpClient struct {
	configPath     string
	errOut         io.Writer
	configLoader   func(string) (config.Config, error)
	newAutostarter func(string) *daemon.Autostarter
	versionChecked atomic.Bool
}

func newMCPClient(opt *options) *mcpClient {
	return &mcpClient{configPath: opt.configPath, errOut: opt.errOut, configLoader: opt.configLoader, newAutostarter: opt.newAutostarter}
}

// options returns fresh connection options: options carries unsynchronised
// state, and an MCP host may run tools concurrently.
func (c *mcpClient) options() *options {
	return &options{
		configPath: c.configPath,
		errOut:     c.errOut,
		// A long-lived server warns about version skew once.
		daemonVersionChecked: c.versionChecked.Load(),
		// The daily update hint is for a person at a terminal. Printing it to a
		// host's log would use up the day's one hint.
		updateHintShown: true,
		configLoader:    c.configLoader,
		newAutostarter:  c.newAutostarter,
		rpcCall:         mcpSocketCall,
	}
}

func (c *mcpClient) call(ctx context.Context, method string, params, result any) error {
	opt := c.options()
	err := opt.call(ctx, method, params, result)
	if opt.daemonVersionChecked {
		c.versionChecked.Store(true)
	}
	return err
}

func (c *mcpClient) loadConfig() (config.Config, error) { return c.options().loadConfig() }

func (c *mcpClient) dataDir() (string, error) {
	cfg, err := c.loadConfig()
	return cfg.DataDir, err
}

// root builds the command tree one tool call runs. Its RPC calls go through
// call, which owns autostart and the version check and reports on the process's
// stderr: a tool's own stderr is part of its JSON result.
func (c *mcpClient) root(out, errOut io.Writer) *cobra.Command {
	opt := inProcessOptions(out, errOut, func(string) (config.Config, error) { return c.loadConfig() }, c.call)
	opt.rpcCallIsClient = true
	return newRoot(opt)
}

// errDaemonPredatesMCP reports a daemon from before mcp.call_v1. Sending the
// method untagged instead would record an agent's work as the CLI's and pass the
// refusals that hold for agents.
var errDaemonPredatesMCP = errors.New("the running papio daemon is older than this `papio mcp` and cannot serve it; run 'papio daemon stop', then repeat the call: it starts the matching daemon")

// mcpSocketCall sends method inside mcp.call_v1.
func mcpSocketCall(ctx context.Context, socket, method string, params, result any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("encode ipc params: %w", err)
	}
	err = callSocket(ctx, socket, api.MethodMCPCall, api.MCPCallParams{Method: method, Params: raw}, result)
	if !isUnknownMethod(err) {
		return err
	}
	// Either method or mcp.call_v1 is unknown. Every daemon serves ping, so an
	// unknown ping settles which. A command may handle the first by falling back
	// to an older method, so that error passes through unchanged.
	if method != "ping" {
		pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		var status daemonPingResult
		if !isUnknownMethod(callSocket(pingCtx, socket, api.MethodMCPCall, api.MCPCallParams{Method: "ping", Params: json.RawMessage(`{}`)}, &status)) {
			return err
		}
	}
	return errDaemonPredatesMCP
}
