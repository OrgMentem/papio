// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"

	"papio/internal/api"
	"papio/internal/config"
	"papio/internal/daemon"
	"papio/internal/ipc"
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
			return mcpserver.Run(cmd.Context(), client.connect, client.root)
		},
	}
}

// mcpClient is the daemon connection of one `papio mcp` process. It reaches the
// daemon as every CLI command does (the config's socket, with autostart), and
// tags each call as the MCP principal. The config is read again for every tool
// call, so a long-lived MCP host follows an edit the way the next CLI command
// does.
type mcpClient struct {
	configPath     string
	errOut         io.Writer
	configLoader   func(string) (config.Config, error)
	newAutostarter func(string) *daemon.Autostarter
	// skewNoticed holds the daemon versions this process has warned about.
	skewNoticed sync.Map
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
		// A long-lived server warns about each skewed daemon version once.
		skewNoticed: &c.skewNoticed,
		// The daily update hint is for a person at a terminal. Printing it to a
		// host's log would use up the day's one hint.
		updateHintShown: true,
		configLoader:    c.configLoader,
		newAutostarter:  c.newAutostarter,
	}
}

func (c *mcpClient) loadConfig() (config.Config, error) { return c.options().loadConfig() }

// mcpSession is the daemon as one tool call sees it: one config snapshot, so
// every method of the call reaches the same daemon and data directory. Only the
// first method may start the daemon. A later one that finds it gone reports the
// stop, so a wait does not undo `papio daemon stop`.
type mcpSession struct {
	client                  *mcpClient
	config                  func() (config.Config, error)
	reached, versionChecked atomic.Bool
}

func (s *mcpSession) call(ctx context.Context, method string, params, result any) error {
	cfg, err := s.config()
	if err != nil {
		return err
	}
	opt := s.client.options()
	opt.configLoader = func(string) (config.Config, error) { return cfg, nil }
	opt.daemonVersionChecked = s.versionChecked.Load()
	opt.rpcCall = mcpSocketCall(cfg.Path, opt.configFlag())
	reached := s.reached.Load()
	if reached {
		err = opt.callExisting(ctx, method, params, result)
	} else {
		err = opt.call(ctx, method, params, result)
	}
	if opt.daemonVersionChecked {
		s.versionChecked.Store(true)
	}
	var remote *ipc.RemoteError
	switch {
	case err == nil || errors.As(err, &remote):
		s.reached.Store(true)
	case reached && errors.Is(err, ipc.ErrDaemonUnreachable):
		return fmt.Errorf("the papio daemon stopped during this call; repeat the call to start it again: %w", err)
	}
	return err
}

// connect returns the daemon for one composite tool call or resource read.
func (c *mcpClient) connect() (mcpserver.Connection, error) {
	cfg, err := c.loadConfig()
	if err != nil {
		return mcpserver.Connection{}, err
	}
	session := &mcpSession{client: c, config: func() (config.Config, error) { return cfg, nil }}
	return mcpserver.Connection{Call: session.call, DataDir: cfg.DataDir}, nil
}

// root builds the command tree one tool call runs. Its RPC calls go through one
// session, which owns autostart and the version check and reports on the
// process's stderr, not in the tool result.
func (c *mcpClient) root(out, errOut io.Writer) *cobra.Command {
	session := &mcpSession{client: c, config: sync.OnceValues(c.loadConfig)}
	opt := inProcessOptions(out, errOut, func(string) (config.Config, error) { return session.config() }, session.call)
	opt.rpcCallIsClient = true
	return newRoot(opt)
}

// errDaemonPredatesMCP reports a daemon from before mcp.call_v1. Sending the
// method untagged instead would record an agent's work as the CLI's and pass the
// refusals that hold for agents.
func errDaemonPredatesMCP(configFlag string) error {
	return fmt.Errorf("the running papio daemon is older than this `papio mcp` and cannot serve it; run 'papio%s daemon stop', then repeat the call: it starts the matching daemon", configFlag)
}

// mcpSocketCall sends a method inside mcp.call_v1, naming the config the caller
// selected so that a daemon of another profile refuses it.
func mcpSocketCall(configPath, configFlag string) func(context.Context, string, string, any, any) error {
	if configPath != "" {
		if absolute, err := filepath.Abs(configPath); err == nil {
			configPath = absolute
		}
	}
	return func(ctx context.Context, socket, method string, params, result any) error {
		raw, err := json.Marshal(params)
		if err != nil {
			return fmt.Errorf("encode ipc params: %w", err)
		}
		err = callSocket(ctx, socket, api.MethodMCPCall, api.MCPCallParams{Method: method, Params: raw, Config: configPath}, result)
		if !isUnknownMethod(err) {
			return err
		}
		// Either method or mcp.call_v1 is unknown. Every daemon serves ping, so
		// an unknown ping settles which. A command may handle the first by
		// falling back to an older method, so that error passes through
		// unchanged.
		if method != "ping" {
			pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			var status daemonPingResult
			ping := api.MCPCallParams{Method: "ping", Params: json.RawMessage(`{}`), Config: configPath}
			if !isUnknownMethod(callSocket(pingCtx, socket, api.MethodMCPCall, ping, &status)) {
				return err
			}
		}
		return errDaemonPredatesMCP(configFlag)
	}
}
