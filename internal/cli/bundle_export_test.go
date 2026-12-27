// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"papio/internal/api"
	"papio/internal/config"
	"papio/internal/ipc"
	"papio/internal/job"
)

// The daemon resolves a relative path against its own working directory, so
// the CLI must send the operator's directory resolved, and print what the
// daemon reports.
func TestBundleExportSendsAnAbsoluteDestination(t *testing.T) {
	t.Chdir(t.TempDir())
	want, err := filepath.Abs("bundle-out")
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	root := NewInProcessRoot(&out, &errOut, config.Config{}, func(_ context.Context, method string, params any, result any) error {
		if method != "bundle.export_v3" {
			t.Fatalf("method = %q, want bundle.export_v3", method)
		}
		got := params.(map[string]string)["output_dir"]
		if got != want {
			t.Fatalf("output_dir sent = %q, want the absolute %q", got, want)
		}
		*result.(*api.BundleResult) = api.BundleResult{Path: filepath.Join(got, "bundle.json")}
		return nil
	})
	root.SetArgs([]string{"bundle", "export", "job_01", "-o", "bundle-out"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("bundle export: %v (stderr: %s)", err, errOut.String())
	}
	if wantOut := "Exported " + filepath.Join(want, "bundle.json") + "\n"; out.String() != wantOut {
		t.Fatalf("output = %q, want %q", out.String(), wantOut)
	}
}

func TestBundleExportLegacyDaemonCannotLoseComponents(t *testing.T) {
	for _, role := range []string{"", job.ComponentSupplement, job.ComponentAppendix} {
		t.Run("extra_"+role, func(t *testing.T) {
			var out, errOut bytes.Buffer
			wrote := false
			root := NewInProcessRoot(&out, &errOut, config.Config{}, func(_ context.Context, method string, params any, result any) error {
				switch method {
				case "bundle.export_v3":
					return &ipc.RemoteError{Code: "unknown_method"}
				case "jobs.receipt":
					r := result.(*api.Receipt)
					r.Components = []job.Component{{Role: job.ComponentMain}}
					if role != "" {
						r.Components = append(r.Components, job.Component{Role: role})
					}
				case "bundle.export_v2":
					wrote = true
					result.(*api.BundleResult).Path = filepath.Join(params.(map[string]string)["output_dir"], "bundle.json")
				default:
					t.Fatalf("unexpected method %q", method)
				}
				return nil
			})
			root.SetArgs([]string{"bundle", "export", "job_01", "-o", t.TempDir()})
			err := root.ExecuteContext(context.Background())
			if role == "" {
				if err != nil || !wrote || !strings.Contains(out.String(), "bundle.json") {
					t.Fatalf("legacy main export: wrote %v, stdout %q, error %v", wrote, out.String(), err)
				}
			} else if wrote || err == nil || !strings.Contains(err.Error(), role) || !strings.Contains(err.Error(), "upgrade") {
				t.Fatalf("legacy %s: wrote %v, error %v; want an upgrade instruction without writing", role, wrote, err)
			}
		})
	}
}
