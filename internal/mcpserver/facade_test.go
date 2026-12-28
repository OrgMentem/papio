// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// External test: exercises the command facade against a real papio CLI command
// tree wired to the daemon's RPC router. Lives in mcpserver_test (not the
// internal package) because it imports cli, which imports mcpserver.
package mcpserver_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/client"
	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/spf13/cobra"

	"papio/internal/bootstrap"
	"papio/internal/cli"
	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/mcpserver"
	"papio/internal/store/storetest"
	"papio/internal/work"
)

func newFacadeClient(t *testing.T) *client.Client {
	t.Helper()
	cfg := config.Default()
	cfg.AccessMode = config.ModeConservative
	cfg.DataDir = storetest.DataDir(t)
	// config.Default() names the zotio executable, so `papio status` — which
	// reads the library-completeness line through zotio.missing_count — shells
	// out to whatever zotio is installed and queries the developer's own
	// Zotero library. That made this routing test cost 4.6s and depend on
	// machine state; the facade contract under test has nothing to do with the
	// optional integration, so leave it unconfigured.
	cfg.Zotio.Executable = ""
	system, err := bootstrap.New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = system.Close() })
	call := mcpserver.RouterCaller(system)
	return startClient(t, call, cfg.DataDir, func(out, errOut io.Writer) *cobra.Command {
		return cli.NewInProcessRoot(out, errOut, cfg, call)
	})
}

func TestFacadeNeverDropsExplicitActionSelector(t *testing.T) {
	c := newFacadeClient(t)
	for _, job := range []any{"", nil, []any{}} {
		res := runTool(t, c, "papio_command_run", map[string]any{
			"name":  "actions open",
			"flags": map[string]any{"job": job, "dry-run": true},
		})
		if !res.IsError || !strings.Contains(toolText(res), "--job") {
			t.Fatalf("job=%#v: expected selector error, got %s", job, toolText(res))
		}
	}
}

// Both --with-files modes must run through MCP, which hands flags to Cobra and
// reads the whole captured output as one JSON receipt.
func TestFacadeExportWithFilesLinksPDFs(t *testing.T) {
	cfg := config.Default()
	cfg.AccessMode = config.ModeConservative
	cfg.DataDir = storetest.DataDir(t)
	cfg.Zotio.Executable = ""
	ctx := context.Background()
	system, err := bootstrap.New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = system.Close() })
	system.App.ManagedFilingFolder = filepath.Join(t.TempDir(), "library")

	const body = "%PDF-1.4 mcp"
	sum := sha256.Sum256([]byte(body))
	sha := hex.EncodeToString(sum[:])
	path, err := system.Artifacts.ArtifactPath(sha)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	jobs := system.Jobs
	id, err := jobs.CreateRequest(ctx, "mcp", work.Work{Title: "Synthetic mcp", DOI: "10.5555/mcp"}, "", "",
		job.Policy{AccessMode: config.ModeConservative, DesiredVersion: "any", FetchMaxBytes: 1 << 20}, nil, job.PrincipalCLI)
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.UpsertArtifact(ctx, job.Artifact{SHA256: sha, SizeBytes: int64(len(body)), MIME: "application/pdf", Path: path, IdentityResult: "pass"}); err != nil {
		t.Fatal(err)
	}
	if err := jobs.Transition(ctx, id, job.StateQueued, job.StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	if err := jobs.Transition(ctx, id, job.StateResolving, job.StateReady, nil, job.WithArtifact(sha)); err != nil {
		t.Fatal(err)
	}
	filed, err := system.App.RetryManagedJob(ctx, id, "")
	if err != nil || filed.State != "filed" {
		t.Fatalf("filing = %+v, %v", filed, err)
	}

	call := mcpserver.RouterCaller(system)
	c := startClient(t, call, cfg.DataDir, func(out, errOut io.Writer) *cobra.Command {
		return cli.NewInProcessRoot(out, errOut, cfg, call)
	})
	dir := t.TempDir()
	for name, tc := range map[string]struct {
		withFiles any
		attached  int
		link      string
	}{
		"copies":  {filepath.Join(dir, "pdfs"), 1, "L1  - pdfs/"},
		"managed": {true, 1, filepath.Base(filed.ReceiptPath)},
		"off":     {false, 0, ""},
	} {
		output := filepath.Join(dir, name+".out")
		res := runTool(t, c, "papio_command_run", map[string]any{
			"name": "export job", "args": id,
			"flags": map[string]any{"format": "ris", "output": output, "with-files": tc.withFiles},
		})
		if res.IsError {
			t.Fatalf("%s: %s", name, toolText(res))
		}
		var receipt struct {
			Files *struct {
				Attached int `json:"attached"`
			} `json:"files"`
		}
		if err := json.Unmarshal([]byte(toolText(res)), &receipt); err != nil {
			t.Fatalf("%s: receipt is not JSON: %v (%s)", name, err, toolText(res))
		}
		attached := 0
		if receipt.Files != nil {
			attached = receipt.Files.Attached
		}
		payload, err := os.ReadFile(output)
		if err != nil {
			t.Fatal(err)
		}
		if attached != tc.attached || strings.Contains(string(payload), "L1  - ") != (tc.link != "") || !strings.Contains(string(payload), tc.link) {
			t.Fatalf("%s: attached %d, RIS %q", name, attached, payload)
		}
	}
}

func startClient(t *testing.T, call mcpserver.Caller, dataDir string, factory func(io.Writer, io.Writer) *cobra.Command) *client.Client {
	t.Helper()
	c, err := client.NewInProcessClient(mcpserver.New(func() (mcpserver.Connection, error) {
		return mcpserver.Connection{Call: call, DataDir: dataDir}, nil
	}, factory))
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
	return c
}

func runTool(t *testing.T, c *client.Client, name string, args map[string]any) *mcplib.CallToolResult {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = name
	req.Params.Arguments = args
	res, err := c.CallTool(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func toolText(res *mcplib.CallToolResult) string {
	for _, content := range res.Content {
		if text, ok := content.(mcplib.TextContent); ok {
			return text.Text
		}
	}
	return ""
}

func TestFacadeSearchHidesLifecycleAndMarksReadOnly(t *testing.T) {
	c := newFacadeClient(t)
	res := runTool(t, c, "papio_command_search", map[string]any{})
	if res.IsError {
		t.Fatalf("command_search error: %s", toolText(res))
	}
	var commands []struct {
		Name     string `json:"name"`
		ReadOnly bool   `json:"read_only"`
	}
	if err := json.Unmarshal([]byte(toolText(res)), &commands); err != nil {
		t.Fatalf("decode search: %v (%s)", err, toolText(res))
	}
	readOnly := map[string]bool{}
	present := map[string]bool{}
	for _, cmd := range commands {
		present[cmd.Name] = true
		readOnly[cmd.Name] = cmd.ReadOnly
	}

	for _, want := range []string{"status", "search", "version", "acquire", "batch report", "watch list", "zotio apply"} {
		if !present[want] {
			t.Errorf("facade should expose %q; got %v", want, present)
		}
	}
	// Lifecycle/setup/system commands are hidden, along with their subtrees,
	// and so are jobs supply-pdf and jobs add-component: they read a local file the caller names.
	for _, hidden := range []string{"snapshot create", "snapshot verify", "snapshot restore", "jobs forget", "resume", "daemon", "daemon stop", "daemon install", "daemon supervise", "mcp", "config", "config init", "config show", "config apply", "config reload", "config agent", "config agent set", "config agent status", "config agent remove", "config acknowledge-closure", "init", "native-host", "native-host install", "browser reload", "drive resume", "jobs supply-pdf", "jobs add-component", "zotio tags reconcile"} {
		if present[hidden] {
			t.Errorf("facade should hide %q", hidden)
		}
	}
	// Help-only command groups carry an injected help RunE for the terminal
	// (cli.configureCommandGroups) but must not surface as tools, while their
	// real verbs stay exposed.
	for _, group := range []string{"jobs", "actions", "watch", "zotio"} {
		if present[group] {
			t.Errorf("facade should hide help-only group %q", group)
		}
	}
	for _, verb := range []string{"jobs get", "jobs list", "actions list", "watch digest"} {
		if !present[verb] {
			t.Errorf("facade should expose %q despite its help-only parent; got %v", verb, present)
		}
	}
	if !readOnly["status"] || !readOnly["search"] || !readOnly["version"] {
		t.Errorf("read-only commands mismarked: %v", readOnly)
	}
	if !readOnly["batch report"] || !readOnly["campaign report"] {
		t.Errorf("report commands must be read-only: %v", readOnly)
	}
	// These write a file the caller names, so an agent host must not treat
	// them as safe to run unasked.
	for _, name := range []string{"search save", "export search", "export campaign", "export batch"} {
		if !present[name] || readOnly[name] {
			t.Errorf("%q must be exposed and not marked read-only", name)
		}
	}
	if readOnly["acquire"] || readOnly["zotio apply"] {
		t.Errorf("mutating commands mismarked read-only: %v", readOnly)
	}
}

func TestFacadeSearchDetailListsLocalFlags(t *testing.T) {
	c := newFacadeClient(t)
	res := runTool(t, c, "papio_command_search", map[string]any{"name": "status"})
	if res.IsError {
		t.Fatalf("command_search detail error: %s", toolText(res))
	}
	var detail struct {
		Name     string `json:"name"`
		ReadOnly bool   `json:"read_only"`
		Flags    []struct {
			Name string `json:"name"`
		} `json:"flags"`
	}
	if err := json.Unmarshal([]byte(toolText(res)), &detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if !detail.ReadOnly {
		t.Errorf("status detail should be read-only")
	}
	hasFollow := false
	for _, flag := range detail.Flags {
		if flag.Name == "follow" {
			hasFollow = true
		}
		if flag.Name == "json" || flag.Name == "config" {
			t.Errorf("detail leaked inherited flag %q", flag.Name)
		}
	}
	if !hasFollow {
		t.Errorf("status detail missing local --follow flag: %+v", detail.Flags)
	}
}

func TestFacadeRunVersionEmitsJSON(t *testing.T) {
	c := newFacadeClient(t)
	res := runTool(t, c, "papio_command_run", map[string]any{"name": "version"})
	if res.IsError {
		t.Fatalf("command_run version error: %s", toolText(res))
	}
	var out struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal([]byte(toolText(res)), &out); err != nil {
		t.Fatalf("decode version: %v (%s)", err, toolText(res))
	}
	if out.Version == "" {
		t.Errorf("version output missing version: %s", toolText(res))
	}
}

func TestFacadeRunStatusRoutesThroughCaller(t *testing.T) {
	c := newFacadeClient(t)
	res := runTool(t, c, "papio_command_run", map[string]any{"name": "status"})
	if res.IsError {
		t.Fatalf("command_run status error: %s", toolText(res))
	}
	var snapshot struct {
		GeneratedAt string `json:"generated_at"`
	}
	if err := json.Unmarshal([]byte(toolText(res)), &snapshot); err != nil {
		t.Fatalf("decode status: %v (%s)", err, toolText(res))
	}
	if snapshot.GeneratedAt == "" {
		t.Errorf("status snapshot missing generated_at: %s", toolText(res))
	}
}

func TestFacadeRunRejectsUnknownFlagAndHiddenCommand(t *testing.T) {
	c := newFacadeClient(t)
	if res := runTool(t, c, "papio_command_run", map[string]any{"name": "status", "flags": map[string]any{"bogus": true}}); !res.IsError {
		t.Errorf("unknown flag should be rejected: %s", toolText(res))
	}
	if res := runTool(t, c, "papio_command_run", map[string]any{"name": "daemon"}); !res.IsError {
		t.Errorf("hidden command should not be runnable: %s", toolText(res))
	}
}

// A follower never returns, so an MCP call must not be able to start one. The
// command itself stays, and papio_changes serves the same feed in pages.
func TestFacadeHidesActivityFollow(t *testing.T) {
	c := newFacadeClient(t)
	res := runTool(t, c, "papio_command_search", map[string]any{"name": "activity"})
	if res.IsError || !strings.Contains(toolText(res), `"before-seq"`) {
		t.Fatalf("activity detail = %s", toolText(res))
	}
	for _, flag := range []string{"follow", "after-seq", "batch"} {
		if strings.Contains(toolText(res), `"name": "`+flag+`"`) || strings.Contains(toolText(res), `"name":"`+flag+`"`) {
			t.Errorf("activity detail exposes --%s", flag)
		}
	}
	res = runTool(t, c, "papio_command_run", map[string]any{"name": "activity", "flags": map[string]any{"follow": true}})
	if !res.IsError || !strings.Contains(toolText(res), "does not expose --follow") {
		t.Fatalf("activity --follow over MCP = %v %s", res.IsError, toolText(res))
	}
}
