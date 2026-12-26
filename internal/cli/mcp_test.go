// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	mcplib "github.com/mark3labs/mcp-go/mcp"

	"papio/internal/api"
	"papio/internal/app"
	"papio/internal/batch"
	"papio/internal/bootstrap"
	"papio/internal/config"
	"papio/internal/daemon"
	"papio/internal/ipc"
	"papio/internal/job"
	"papio/internal/mcpserver"
	"papio/internal/protocol"
	"papio/internal/store/storetest"
	"papio/internal/work"
)

// routerCall sends methods straight to router, decoding as strictly as the
// socket client does.
func routerCall(router ipc.Router) func(context.Context, string, any, any) error {
	return func(ctx context.Context, method string, params, result any) error {
		raw, err := json.Marshal(params)
		if err != nil {
			return err
		}
		response, rpcErr := router.Handle(ctx, ipc.Request{Method: method, Params: raw})
		if rpcErr != nil {
			return &ipc.RemoteError{Code: rpcErr.Code, Message: rpcErr.Message, Detail: rpcErr.Detail}
		}
		return ipc.DecodeResult(response, result)
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// serveDaemon serves handler on cfg's daemon socket until stop, or the test
// ends.
func serveDaemon(t *testing.T, cfg config.Config, handler ipc.Handler) (stop func()) {
	t.Helper()
	socket := filepath.Join(cfg.DataDir, "papio.sock")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	server := &ipc.Server{SocketPath: socket, Handler: handler}
	go func() { done <- server.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("serve test socket: %v", err)
		}
	})
	waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
	defer waitCancel()
	if err := ipc.WaitForSocket(waitCtx, socket, time.Millisecond); err != nil {
		t.Fatalf("test socket did not become ready: %v", err)
	}
	return cancel
}

// newMCPTestClient returns an MCP client whose server reaches the daemon
// exactly as `papio --config <cfg.Path> mcp` does, and the server process's
// stderr. It fails the test if that server launches a daemon.
func newMCPTestClient(t *testing.T, cfg config.Config) (*client.Client, *lockedBuffer) {
	t.Helper()
	if err := config.Save(cfg, cfg.Path); err != nil {
		t.Fatal(err)
	}
	stderr := &lockedBuffer{}
	connection := newMCPClient(&options{configPath: cfg.Path, errOut: stderr, newAutostarter: func(socket string) *daemon.Autostarter {
		starter := daemon.NewAutostarter(socket)
		starter.Executable = func() (string, error) {
			t.Error("papio mcp launched a daemon")
			return "", os.ErrNotExist
		}
		return starter
	}})
	c, err := client.NewInProcessClient(mcpserver.New(connection.connect, connection.root))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	ctx := context.Background()
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Initialize(ctx, mcplib.InitializeRequest{}); err != nil {
		t.Fatal(err)
	}
	return c, stderr
}

func serveMCPDaemon(t *testing.T, cfg config.Config, handler ipc.Handler) (*client.Client, *lockedBuffer) {
	t.Helper()
	serveDaemon(t, cfg, handler)
	return newMCPTestClient(t, cfg)
}

// mcpTestConfig is a delegated profile over a fresh data directory.
func mcpTestConfig(t *testing.T) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.AccessMode = config.ModeDelegated
	cfg.DataDir = shortDataDir(t)
	cfg.Path = filepath.Join(t.TempDir(), "config.toml")
	if err := os.CopyFS(cfg.DataDir, os.DirFS(storetest.DataDir(t))); err != nil {
		t.Fatal(err)
	}
	cfg.Browser.AdoptionRoot = filepath.Join(cfg.DataDir, "adoptions")
	cfg.Zotio.Executable = ""
	return cfg
}

func callMCP(t *testing.T, c *client.Client, name string, args map[string]any) (string, bool) {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name, req.Params.Arguments = name, args
	res, err := c.CallTool(context.Background(), req)
	if err != nil {
		t.Error(err)
		return "", true
	}
	var text strings.Builder
	for _, content := range res.Content {
		if part, ok := content.(mcplib.TextContent); ok {
			text.WriteString(part.Text)
		}
	}
	return text.String(), res.IsError
}

// shortDataDir keeps the socket path inside the platform's sun_path limit.
func shortDataDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "pm-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestMCPActionsOpenReachesTheDaemonsBrowserSession(t *testing.T) {
	ctx := context.Background()
	cfg := mcpTestConfig(t)
	system, err := bootstrap.New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = system.Close() })
	id, err := system.Jobs.CreateRequest(ctx, "request_mcp_focus", work.Work{DOI: "10.1000/mcp-focus"}, "", "", job.Policy{
		AccessMode: config.ModeDelegated, DesiredVersion: "any",
	}, nil, job.PrincipalUnknown)
	if err != nil {
		t.Fatal(err)
	}
	for _, edge := range [][2]string{
		{job.StateQueued, job.StateResolving}, {job.StateResolving, job.StateFetching}, {job.StateFetching, job.StateAwaitingHuman},
	} {
		if err := system.Jobs.Transition(ctx, id, edge[0], edge[1], nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := system.Jobs.OpenHumanAction(ctx, id, "openurl_handoff", app.OABrowserHandoffActionDetail("https://oa.example.test/focus.pdf"), job.Access(false, "")); err != nil {
		t.Fatal(err)
	}
	router := api.Router(system)
	browserSync := func(messages ...json.RawMessage) []json.RawMessage {
		t.Helper()
		var synced struct {
			Outbound []json.RawMessage `json:"outbound"`
		}
		raw, err := json.Marshal(map[string]any{"session_id": "aaaabbbbccccddddeeeeffff00001111", "messages": messages})
		if err != nil {
			t.Fatal(err)
		}
		data, rpcErr := router.Handle(ctx, ipc.Request{Method: "browser.sync", Params: raw})
		if rpcErr != nil {
			t.Fatal(rpcErr)
		}
		if err := json.Unmarshal(data, &synced); err != nil {
			t.Fatal(err)
		}
		return synced.Outbound
	}
	browserSync(json.RawMessage(`{"protocol":"papio-browser/1","type":"hello","msg_id":"client-focus-001","seq":0,"payload":{"extension_version":"0.8.0"}}`))
	c, _ := serveMCPDaemon(t, cfg, router)

	req := mcplib.CallToolRequest{}
	req.Params.Name, req.Params.Arguments = "papio_command_run", map[string]any{"name": "actions open", "flags": map[string]any{"job": id}}
	opened, err := c.CallTool(ctx, req)
	if err != nil || opened.IsError {
		t.Fatalf("actions open: %+v %v", opened, err)
	}
	// The --json document stands alone; "opened 1 handoffs" is a second block.
	text := opened.Content[0].(mcplib.TextContent).Text
	var page struct {
		URLs []string `json:"urls"`
	}
	if err := json.Unmarshal([]byte(text), &page); err != nil || len(page.URLs) != 1 {
		t.Fatalf("actions open result = %q (%v), want a JSON page with one URL", text, err)
	}
	focused := false
	for _, raw := range browserSync() {
		if msg, err := protocol.DecodeBrowserMessage(raw); err == nil && msg.Type == protocol.MsgHandoffFocus {
			focused = true
		}
	}
	if !focused {
		t.Fatalf("the daemon's browser session got no handoff_focus; tool result %s", text)
	}

	text, isError := callMCP(t, c, "papio_changes", map[string]any{"job_id": id})
	if isError || !strings.Contains(text, `"handoff.opened"`) || !strings.Contains(text, `"principal":"mcp"`) {
		t.Fatalf("change feed = %s, want handoff.opened with principal mcp", text)
	}
	if text, isError = callMCP(t, c, "papio_command_run", map[string]any{"name": "browser sessions"}); isError || !strings.Contains(text, "aaaabbbb") {
		t.Fatalf("browser sessions = %s, want the connected session", text)
	}
}

func TestMCPRefusesADaemonThatCannotRecordThePrincipal(t *testing.T) {
	cfg := config.Default()
	cfg.AccessMode = config.ModeConservative
	cfg.DataDir = shortDataDir(t)
	cfg.Path = filepath.Join(t.TempDir(), "config.toml")
	c, _ := serveMCPDaemon(t, cfg, ipc.HandlerFunc(func(_ context.Context, req ipc.Request) ([]byte, *ipc.RPCError) {
		if req.Method != api.MethodMCPCall {
			t.Errorf("method %s reached the older daemon untagged", req.Method)
		}
		return nil, &ipc.RPCError{Code: "unknown_method", Message: "unknown method"}
	}))
	for name, args := range map[string]map[string]any{
		"papio_command_run": {"name": "jobs list"},
		"papio_changes":     {},
	} {
		text, isError := callMCP(t, c, name, args)
		if !isError || !strings.Contains(text, "papio --config "+cfg.Path+" daemon stop") {
			t.Errorf("%s = %v %q, want the daemon-restart remedy for this profile", name, isError, text)
		}
	}
}

// TestMCPKeepsConnectionNoticesOutOfToolResults runs tools concurrently against
// a daemon of another version. The skew warning belongs on the server's stderr:
// a tool result carries the command's output and stderr as one JSON text.
func TestMCPKeepsConnectionNoticesOutOfToolResults(t *testing.T) {
	cfg := config.Default()
	cfg.AccessMode = config.ModeConservative
	cfg.DataDir = shortDataDir(t)
	cfg.Path = filepath.Join(t.TempDir(), "config.toml")
	methods := map[string]ipc.MethodHandler{
		"ping": func(context.Context, json.RawMessage) ([]byte, *ipc.RPCError) {
			return []byte(`{"status":"ok","version":"9.9.9","extension_connected":false,"update_available":true,"latest_version":"99.0.0"}`), nil
		},
		"actions.list": func(context.Context, json.RawMessage) ([]byte, *ipc.RPCError) { return []byte(`[]`), nil },
	}
	router := ipc.Router{Methods: methods}
	c, stderr := serveMCPDaemon(t, cfg, ipc.HandlerFunc(func(ctx context.Context, req ipc.Request) ([]byte, *ipc.RPCError) {
		var params api.MCPCallParams
		if err := ipc.DecodeParams(req.Params, &params); err != nil || req.Method != api.MethodMCPCall {
			t.Errorf("request %s %s: %v", req.Method, req.Params, err)
		}
		return router.Handle(ctx, ipc.Request{Method: params.Method, Params: params.Params})
	}))
	run := func() {
		// actions list falls back from v3 through v2 to v1 here, so an unknown
		// inner method must still reach the command as unknown_method.
		text, isError := callMCP(t, c, "papio_command_run", map[string]any{"name": "actions list"})
		var page struct {
			Actions []json.RawMessage `json:"actions"`
		}
		if err := json.Unmarshal([]byte(text), &page); isError || err != nil || page.Actions == nil {
			t.Errorf("actions list = %v %q (%v), want a JSON page", isError, text, err)
		}
	}
	run()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(run)
	}
	wg.Wait()
	if got := strings.Count(stderr.String(), "daemon is running 9.9.9"); got != 1 {
		t.Errorf("server stderr = %q, want one version warning", stderr.String())
	}
	if strings.Contains(stderr.String(), "updates available") {
		t.Errorf("the MCP server spent the terminal's daily update hint: %q", stderr.String())
	}
}

func TestMCPCommandRefusesABrokenConfigAtStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.toml")
	root := NewRoot(io.Discard, io.Discard)
	root.SetArgs([]string{"--config", path, "mcp"})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("papio mcp with a missing config = %v, want a config error", err)
	}
}

// A second profile over the same data directory reaches the first profile's
// daemon, which applies its own access policy. The call must not run there.
func TestMCPRefusesTheDaemonOfAnotherProfile(t *testing.T) {
	ctx := context.Background()
	delegated := mcpTestConfig(t)
	system, err := bootstrap.New(ctx, delegated)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = system.Close() })
	serveDaemon(t, delegated, api.Router(system))
	conservative := delegated
	conservative.AccessMode = config.ModeConservative
	conservative.Path = filepath.Join(t.TempDir(), "conservative.toml")
	c, _ := newMCPTestClient(t, conservative)

	for name, args := range map[string]map[string]any{
		"papio_command_run":   {"name": "acquire", "flags": map[string]any{"doi": "10.1000/other-profile"}},
		"papio_acquire_batch": {"works": []any{map[string]any{"doi": "10.1000/other-profile-batch"}}},
	} {
		text, isError := callMCP(t, c, name, args)
		if !isError || !strings.Contains(text, "papio --config "+delegated.Path+" daemon stop") {
			t.Errorf("%s = %v %q, want the stop command for the running daemon", name, isError, text)
		}
	}
	rows, err := system.Jobs.List(ctx, "", 10)
	if err != nil || len(rows) != 0 {
		t.Fatalf("jobs under the other profile = %+v, %v; want none", rows, err)
	}
}

// The manifest and the jobs of one batch belong to one store, even when the
// config's data_dir changes while the batch is being submitted.
func TestMCPBatchStaysOnOneConfigSnapshot(t *testing.T) {
	ctx := context.Background()
	cfg := mcpTestConfig(t)
	system, err := bootstrap.New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = system.Close() })
	router := api.Router(system)
	moved := cfg
	moved.DataDir = shortDataDir(t)
	c, _ := serveMCPDaemon(t, cfg, ipc.HandlerFunc(func(ctx context.Context, req ipc.Request) ([]byte, *ipc.RPCError) {
		var params api.MCPCallParams
		if err := ipc.DecodeParams(req.Params, &params); err == nil && params.Method == "zotio.lookup_works" {
			if err := config.Save(moved, cfg.Path); err != nil {
				t.Error(err)
			}
		}
		return router.Handle(ctx, req)
	}))

	text, isError := callMCP(t, c, "papio_acquire_batch", map[string]any{"works": []any{map[string]any{"doi": "10.1000/snapshot"}}})
	var output batch.SubmitOutput
	if err := json.Unmarshal([]byte(text), &output); isError || err != nil || len(output.Submitted) != 1 {
		t.Fatalf("batch = %v %q (%v), want one submission", isError, text, err)
	}
	report, err := api.BatchReport(ctx, system, output.BatchID)
	if err != nil || len(report.Works) != 1 || report.Works[0].JobID != output.Submitted[0].JobID {
		t.Fatalf("report = %+v, %v; want the submitted job in the daemon's own manifest", report, err)
	}
}

// A wait's first poll may start the daemon. A later poll that finds it stopped
// says so, and leaves it stopped.
func TestMCPBatchWaitDoesNotRestartAStoppedDaemon(t *testing.T) {
	cfg := mcpTestConfig(t)
	polled := make(chan struct{}, 1)
	router := ipc.Router{Methods: map[string]ipc.MethodHandler{
		"ping": func(context.Context, json.RawMessage) ([]byte, *ipc.RPCError) {
			return []byte(`{"status":"ok","version":"` + api.Version + `","extension_connected":false}`), nil
		},
		"acquire.report": func(context.Context, json.RawMessage) ([]byte, *ipc.RPCError) {
			select {
			case polled <- struct{}{}:
			default:
			}
			return []byte(`{"batch_id":"batch-deadbeef","created_at":"","summary":{"total":1,"outcomes":{"in_progress":1}},"works":[{"request_id":"r","work":{"schema_version":"","request_id":""},"outcome":"in_progress"}]}`), nil
		},
	}}
	stop := serveDaemon(t, cfg, ipc.HandlerFunc(func(ctx context.Context, req ipc.Request) ([]byte, *ipc.RPCError) {
		var params api.MCPCallParams
		if err := ipc.DecodeParams(req.Params, &params); err != nil {
			return nil, &ipc.RPCError{Code: "invalid_argument", Message: err.Error()}
		}
		return router.Handle(ctx, ipc.Request{Method: params.Method, Params: params.Params})
	}))
	c, _ := newMCPTestClient(t, cfg)
	go func() {
		<-polled
		// Let the first reply reach the client before the socket goes.
		time.Sleep(200 * time.Millisecond)
		stop()
	}()

	text, isError := callMCP(t, c, "papio_batch_wait", map[string]any{"batch_id": "batch-deadbeef", "timeout_seconds": 10, "poll_seconds": 1})
	if !isError || !strings.Contains(text, "stopped during this call") {
		t.Fatalf("batch wait across a daemon stop = %v %q, want the stop reported", isError, text)
	}
}
