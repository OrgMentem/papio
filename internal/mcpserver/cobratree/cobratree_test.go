// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cobratree

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/spf13/cobra"
)

// testFactory mimics papio's tree: commands render to the writer captured at
// construction (not cmd.OutOrStdout), a persistent --json flag, a read-only
// command with a local flag, a failing command, a hidden subtree, and a
// runnable leaf under a non-runnable parent.
func testFactory() RootFactory {
	return func(out, errOut io.Writer) *cobra.Command {
		var jsonOut bool
		root := &cobra.Command{Use: "papio", SilenceUsage: true, SilenceErrors: true}
		root.SetOut(out)
		root.SetErr(errOut)
		root.PersistentFlags().BoolVar(&jsonOut, "json", false, "emit JSON")

		var limit int
		visible := &cobra.Command{
			Use:         "visible",
			Short:       "Visible read-only command",
			Annotations: map[string]string{"mcp:read-only": "true"},
			RunE: func(_ *cobra.Command, args []string) error {
				fmt.Fprintf(out, "json=%v limit=%d args=%v", jsonOut, limit, args)
				return nil
			},
		}
		visible.Flags().IntVar(&limit, "limit", 0, "maximum results")

		fail := &cobra.Command{
			Use:   "fail",
			Short: "Failing command",
			RunE: func(_ *cobra.Command, _ []string) error {
				fmt.Fprint(out, "partial output")
				return errors.New("boom")
			},
		}

		hidden := &cobra.Command{
			Use:         "hidden",
			Short:       "Hidden command",
			Annotations: map[string]string{"mcp:hidden": "true"},
		}
		hidden.AddCommand(&cobra.Command{
			Use:   "secret",
			Short: "Secret subcommand",
			RunE:  func(_ *cobra.Command, _ []string) error { return nil },
		})

		parent := &cobra.Command{Use: "parent", Short: "Parent group"}
		var tag string
		child := &cobra.Command{
			Use:   "child <name>",
			Short: "Child leaf",
			RunE: func(_ *cobra.Command, args []string) error {
				fmt.Fprintf(out, "child args=%v tag=%s", args, tag)
				return nil
			},
		}
		child.Flags().StringVar(&tag, "tag", "", "label for the run")
		parent.AddCommand(child)

		helpOnly := &cobra.Command{
			Use:         "helponly",
			Short:       "Help-only group",
			Annotations: map[string]string{"mcp:help-only": "true"},
			RunE:        func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
		}
		helpOnly.AddCommand(&cobra.Command{
			Use:   "leaf",
			Short: "Runnable leaf under a help-only group",
			RunE:  func(_ *cobra.Command, _ []string) error { return nil },
		})

		// readstdin mirrors `acquire --batch -`: a flag-valued path where "-"
		// means standard input, consumed through cmd.InOrStdin().
		var batch bool
		readStdin := &cobra.Command{
			Use:   "readstdin",
			Short: "Reads standard input",
			RunE: func(cmd *cobra.Command, _ []string) error {
				if !batch {
					return nil
				}
				data, err := io.ReadAll(cmd.InOrStdin())
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "read=%q", string(data))
				return nil
			},
		}
		readStdin.Flags().BoolVar(&batch, "batch", false, "read standard input")

		root.AddCommand(visible, fail, hidden, parent, helpOnly, readStdin)
		return root
	}
}

func resultText(r *mcplib.CallToolResult) string {
	var b strings.Builder
	for _, c := range r.Content {
		if tc, ok := c.(mcplib.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

func TestListCommandsExcludesHiddenSubtree(t *testing.T) {
	got := listCommands(testFactory())
	names := map[string]bool{}
	readOnly := map[string]bool{}
	for _, c := range got {
		names[c.Name] = true
		readOnly[c.Name] = c.ReadOnly
	}
	for _, want := range []string{"visible", "fail", "parent child", "helponly leaf"} {
		if !names[want] {
			t.Errorf("listCommands missing %q; got %v", want, names)
		}
	}
	for _, unwant := range []string{"hidden", "hidden secret", "parent", "helponly"} {
		if names[unwant] {
			t.Errorf("listCommands should not include %q", unwant)
		}
	}
	if !readOnly["visible"] {
		t.Errorf("visible should be read-only")
	}
	if readOnly["fail"] {
		t.Errorf("fail should not be read-only")
	}
}

func TestFindCommand(t *testing.T) {
	factory := testFactory()
	if _, path, ok := findCommand(factory, "parent child"); !ok || !reflect.DeepEqual(path, []string{"parent", "child"}) {
		t.Fatalf("findCommand(parent child) = %v ok=%v", path, ok)
	}
	if _, _, ok := findCommand(factory, "hidden secret"); ok {
		t.Errorf("findCommand should not resolve hidden subtree")
	}
	if _, _, ok := findCommand(factory, "parent"); ok {
		t.Errorf("findCommand should not resolve a non-runnable parent")
	}
	if _, _, ok := findCommand(factory, "nope"); ok {
		t.Errorf("findCommand should not resolve unknown command")
	}
}

func TestRunInProcessInjectsJSONAndFlags(t *testing.T) {
	res := runInProcess(context.Background(), testFactory(), []string{"visible"}, map[string]any{"limit": float64(5)}, "")
	if res.IsError {
		t.Fatalf("unexpected error: %s", resultText(res))
	}
	if got := resultText(res); !strings.Contains(got, "json=true limit=5 args=[]") {
		t.Fatalf("output = %q", got)
	}
}

func TestRunInProcessPositionalArgs(t *testing.T) {
	res := runInProcess(context.Background(), testFactory(), []string{"parent", "child"}, map[string]any{}, "alpha")
	if res.IsError {
		t.Fatalf("unexpected error: %s", resultText(res))
	}
	if got := resultText(res); !strings.Contains(got, "child args=[alpha]") {
		t.Fatalf("output = %q", got)
	}
}

func TestRunInProcessErrorIncludesOutput(t *testing.T) {
	res := runInProcess(context.Background(), testFactory(), []string{"fail"}, map[string]any{}, "")
	if !res.IsError {
		t.Fatalf("expected error result")
	}
	if len(res.Content) != 2 || res.Content[0].(mcplib.TextContent).Text != "partial output" ||
		res.Content[1].(mcplib.TextContent).Text != "boom" {
		t.Fatalf("expected separate stdout and error blocks: %+v", res.Content)
	}
}

func TestValidateFlags(t *testing.T) {
	allowed := map[string]struct{}{"limit": {}}
	if err := validateFlags(map[string]any{"limit": 1}, allowed); err != nil {
		t.Errorf("allowed flag rejected: %v", err)
	}
	if err := validateFlags(map[string]any{"bogus": 1}, allowed); err == nil {
		t.Errorf("unknown flag accepted")
	}
	if err := validateFlags(map[string]any{"json": true}, allowed); err == nil {
		t.Errorf("inherited --json should not be exposed")
	}
}

func TestValidateArgs(t *testing.T) {
	if err := validateArgs("alpha beta"); err != nil {
		t.Errorf("positional args rejected: %v", err)
	}
	if err := validateArgs("alpha --secret"); err == nil {
		t.Errorf("raw flag token accepted in args")
	}
	// An unterminated quote is not a token: the caller must see a parse
	// error, never an executed command with the quote silently removed.
	for _, bad := range []string{`acquire '10.1000/foo`, `acquire "10.1000/foo`, `alpha\`} {
		if err := validateArgs(bad); err == nil {
			t.Errorf("validateArgs(%q) accepted malformed quoting", bad)
		}
	}
}

// TestValidateArgsRejectsUnterminatedQuotesWithoutExecution pins the agent
// safety half of the fix: malformed args fail before any command runs, so a
// truncated identifier can never execute as a different positional value.
func TestValidateArgsRejectsUnterminatedQuotesWithoutExecution(t *testing.T) {
	for _, args := range []string{`'10.1000/foo`, `"10.1000/foo`} {
		if err := validateArgs(args); err == nil || (!strings.Contains(err.Error(), "unterminated") && !strings.Contains(err.Error(), "escape")) {
			t.Fatalf("validateArgs(%q) = %v, want an unterminated-quote error", args, err)
		}
		var req mcplib.CallToolRequest
		req.Params.Name = "parent child"
		req.Params.Arguments = map[string]any{"name": "parent child", "args": args}
		res, handlerErr := commandRunHandler(testFactory())(context.Background(), req)
		if handlerErr != nil {
			t.Fatalf("command_run(%q) handler error: %v", args, handlerErr)
		}
		if !res.IsError {
			t.Fatalf("command_run(%q) succeeded: malformed args reached the command", args)
		}
		if got := resultText(res); !strings.Contains(got, "unterminated") {
			t.Fatalf("command_run(%q) error = %q, want the quote error", args, got)
		}
		if got := resultText(res); strings.Contains(got, "child args=") {
			t.Fatalf("command_run(%q) executed the command: %q", args, got)
		}
	}
}

func TestCliArgsFromMCP(t *testing.T) {
	got := cliArgsFromMCP(map[string]any{
		"a": true,
		"b": false,
		"c": "x",
		"d": float64(2),
		"e": []any{"p", "q"},
		"f": "",
	})
	want := []string{"--a", "--b=false", "--c=x", "--d", "2", "--e=p", "--e=q", "--f="}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("cliArgsFromMCP = %v, want %v", got, want)
	}
}

func TestSplitShellArgs(t *testing.T) {
	got, err := splitShellArgs(`a "b c" 'd e' f\ g`)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"a", "b c", "d e", "f g"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("splitShellArgs = %v, want %v", got, want)
	}
	for _, bad := range []string{`a 'b c`, `a "b c`, `a b\`} {
		if _, err := splitShellArgs(bad); err == nil {
			t.Fatalf("splitShellArgs(%q) accepted malformed quoting", bad)
		}
	}
}

func TestSafeFlagNamesExcludesInherited(t *testing.T) {
	cmd, _, ok := findCommand(testFactory(), "visible")
	if !ok {
		t.Fatal("visible not found")
	}
	names := safeFlagNames(cmd)
	if _, ok := names["limit"]; !ok {
		t.Errorf("safeFlagNames missing local flag limit: %v", names)
	}
	if _, ok := names["json"]; ok {
		t.Errorf("safeFlagNames leaked inherited flag json")
	}
}

// TestRunInProcessNeverReadsProcessStdin pins the transport-safety invariant:
// under the stdio MCP server os.Stdin IS the JSON-RPC transport, so a mirrored
// command that reads standard input must see EOF and must leave the pending
// protocol bytes in the descriptor for the transport to read.
func TestRunInProcessNeverReadsProcessStdin(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	defer r.Close()
	const frame = `{"jsonrpc":"2.0","id":7,"method":"tools/list"}`
	if _, err := w.WriteString(frame); err != nil {
		t.Fatalf("write frame: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}

	saved := os.Stdin
	os.Stdin = r
	defer func() { os.Stdin = saved }()

	res := runInProcess(context.Background(), testFactory(), []string{"readstdin"},
		map[string]any{"batch": true}, "")
	if got := resultText(res); got != `read=""` {
		t.Fatalf("mirrored command read standard input: %q", got)
	}

	leftover, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read leftover: %v", err)
	}
	if string(leftover) != frame {
		t.Fatalf("protocol frame consumed: leftover = %q, want %q", leftover, frame)
	}
}
