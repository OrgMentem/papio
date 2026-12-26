// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"papio/internal/api"
	"papio/internal/config"
)

func runConfigEdit(t *testing.T, call func(string, any, any) error, stdin string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	root := NewInProcessRoot(&out, &out, config.Default(), func(_ context.Context, method string, params, result any) error {
		return call(method, params, result)
	})
	root.SetIn(strings.NewReader(stdin))
	root.SetArgs(append([]string{"config"}, args...))
	err := root.Execute()
	return out.String(), err
}

func TestConfigShowMarksRedactedAndPending(t *testing.T) {
	out, err := runConfigEdit(t, func(method string, _, result any) error {
		if method != "config.snapshot_v1" {
			t.Fatalf("method = %s", method)
		}
		*result.(*api.ConfigSnapshotResult) = api.ConfigSnapshotResult{
			Revision: "sha256:aa", ConfigPath: "/x/config.toml",
			Fields: []config.Field{
				{Path: "notify.preset", Applies: "live", Value: "quiet", Set: true},
				{Path: "notify.webhook_secret", Applies: "restart", Set: true, Redacted: true},
			},
			RestartPending: []string{"email"},
		}
		return nil
	}, "", "show")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"revision: sha256:aa", `notify.preset = "quiet" (live)`, "notify.webhook_secret = [redacted] (restart)", "Waiting for a daemon restart: email"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestConfigApplySendsRevisionAndPatch(t *testing.T) {
	file := filepath.Join(t.TempDir(), "patch.json")
	if err := os.WriteFile(file, []byte(`{"notify":{"preset":"quiet"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, method, stdin string
		args                []string
	}{
		{"file", "config.apply_v1", "", []string{"apply", file, "--revision", "sha256:aa"}},
		{"stdin dry run", "config.validate_v1", `{"notify":{"preset":"quiet"}}`, []string{"apply", "-", "--revision", "sha256:aa", "--dry-run"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			called := ""
			out, err := runConfigEdit(t, func(method string, params, result any) error {
				called = method
				got, _ := json.Marshal(params)
				if string(got) != `{"revision":"sha256:aa","patch":{"notify":{"preset":"quiet"}}}` {
					t.Errorf("params = %s", got)
				}
				*result.(*api.ConfigChangeResult) = api.ConfigChangeResult{
					Saved: method == "config.apply_v1", ConfigPath: "/x/config.toml", Revision: "sha256:bb",
					Changes: []api.ConfigFieldChange{{Path: "notify.preset", Applies: "live"}}, Reloaded: []string{"notify.preset"},
				}
				return nil
			}, test.stdin, test.args...)
			if err != nil || called != test.method {
				t.Fatalf("method = %q, err = %v", called, err)
			}
			if saved := strings.Contains(out, "Saved /x/config.toml"); saved != (test.method == "config.apply_v1") {
				t.Fatalf("output = %s", out)
			}
		})
	}
}

func TestConfigApplyRefusesBeforeCallingTheDaemon(t *testing.T) {
	refuse := func(method string, _, _ any) error {
		t.Fatalf("called %s", method)
		return nil
	}
	for name, args := range map[string][]string{
		"no revision": {"apply", "-"},
		"not JSON":    {"apply", "-", "--revision", "sha256:aa"},
	} {
		if out, err := runConfigEdit(t, refuse, "preset = 1", args...); err == nil {
			t.Errorf("%s was accepted: %s", name, out)
		}
	}
}
