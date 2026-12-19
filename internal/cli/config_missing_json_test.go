package cli

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// TestRunMissingExplicitConfigIsInvalidArgumentUnderJSON: an explicit --config
// that names no file is a mistyped argument, so --json reports invalid_argument
// (not the generic `error` code a script would retry or escalate), and the
// message that tells the operator how to create the file is unchanged.
func TestRunMissingExplicitConfigIsInvalidArgumentUnderJSON(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent.toml")
	var out, errOut bytes.Buffer
	if code := Run(context.Background(), []string{"--json", "--config", missing, "jobs", "list"}, &out, &errOut); code != 2 {
		t.Fatalf("exit = %d, want 2", code)
	}
	got := decodeJSONError(t, errOut.String())
	if got["code"] != "invalid_argument" {
		t.Fatalf("error = %v, want code invalid_argument", got)
	}
	message, _ := got["message"].(string)
	if !strings.Contains(message, "config file "+missing+" does not exist") || !strings.Contains(message, "papio init --config "+missing) {
		t.Fatalf("message = %q, want it to name the path and how to create it", message)
	}
}

// A bad init flag is a usage error reported as the --json error object,
// with no progress line written to stdout first.
func TestInitBadAttachmentModeIsInvalidArgumentUnderJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	var out, errOut bytes.Buffer
	if code := Run(context.Background(), []string{"--json", "--config", path, "init", "--non-interactive", "--attachment-mode", "bogus"}, &out, &errOut); code != 2 {
		t.Fatalf("exit = %d, want 2 (stdout %q, stderr %q)", code, out.String(), errOut.String())
	}
	if out.Len() != 0 {
		t.Fatalf("stdout = %q, want empty", out.String())
	}
	if got := decodeJSONError(t, errOut.String()); got["code"] != "invalid_argument" {
		t.Fatalf("error = %v, want code invalid_argument", got)
	}
}
