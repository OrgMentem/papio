// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"papio/internal/api"
	"papio/internal/browser"
	"papio/internal/config"
	"papio/internal/daemon"
	"papio/internal/doctor"
	"papio/internal/ipc"
	"papio/internal/zotio"
)

func TestDoctorAllGreenRendersReadinessBeforeIntegration(t *testing.T) {
	chromeDir := t.TempDir()
	firefoxDir := t.TempDir()
	cfg := config.Default()
	cfg.Path = filepath.Join(t.TempDir(), "config.toml")
	cfg.Browser.ExtensionID = "abcdefghijklmnopabcdefghijklmnop"
	cfg.Browser.FirefoxExtensionID = "papio@example.test"
	writeDoctorManifest(t, filepath.Join(chromeDir, nativeHostManifestName+".json"), nativeHostManifest{
		AllowedOrigins: []string{"chrome-extension://" + cfg.Browser.ExtensionID + "/"},
	})
	writeDoctorManifest(t, filepath.Join(firefoxDir, nativeHostManifestName+".json"), nativeHostManifest{
		AllowedExtensions: []string{cfg.Browser.FirefoxExtensionID},
	})

	var out bytes.Buffer
	command := newDoctorCommandWithDependencies(&options{out: &out}, doctor.IntegrationDependencies{
		CLIVersion: api.Version,
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		DaemonStatus: func(context.Context, config.Config) (doctor.DaemonStatus, error) {
			return doctor.DaemonStatus{Status: "ok", Version: api.Version, ExtensionConnected: true, ExtensionVersion: "1.2.3"}, nil
		},
		ManifestDir: func(config.Config) (string, error) { return chromeDir, nil },
		FirefoxDir:  func(config.Config) (string, error) { return firefoxDir, nil },
		ReadFile:    os.ReadFile,
		ZotioPreflight: func(context.Context, config.Config) (*zotio.PreflightResult, error) {
			return &zotio.PreflightResult{Version: "1.2.3", Capabilities: []zotio.Capability{{Path: "items get"}}}, nil
		},
	}, func(context.Context, config.Config) doctor.Report {
		return doctor.Report{OK: true, Checks: []doctor.Check{{Name: "access_mode", Status: doctor.Pass, Detail: "explicit access mode configured"}}}
	})
	if err := command.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("doctor: %v", err)
	}
	got := out.String()
	if readiness, integration := strings.Index(got, "access_mode"), strings.Index(got, "config"); readiness < 0 || integration < 0 || readiness > integration {
		t.Fatalf("doctor report order = %q", got)
	}
	for _, name := range []string{"config", "daemon", "extension", "native host (Chrome)", "native host (Firefox)", "zotio"} {
		if !strings.Contains(got, "PASS") || !strings.Contains(got, name) {
			t.Fatalf("doctor output missing passing %q: %q", name, got)
		}
	}
	if !strings.Contains(got, "connected (v1.2.3)") {
		t.Fatalf("doctor output missing extension version: %q", got)
	}
}

func TestDoctorExtensionNotConnectedWarnsWithSetupFix(t *testing.T) {
	cfg := config.Default()
	cfg.Path = filepath.Join(t.TempDir(), "config.toml")
	report := doctor.RunIntegration(context.Background(), testDoctorDependencies(t, cfg, doctor.DaemonStatus{Status: "ok", Version: api.Version}))
	got := report.Checks[2]
	if got.Name != "extension" || got.Status != doctor.Warn || got.Detail != "extension has not connected since daemon start" || !strings.Contains(got.Remediation, "browser extension") || !strings.Contains(got.Remediation, "papio init") {
		t.Fatalf("extension check = %#v", got)
	}
}
func TestDoctorExtensionBelowFloorWarnsWithSkew(t *testing.T) {
	cfg := config.Default()
	cfg.Path = filepath.Join(t.TempDir(), "config.toml")
	status := doctor.DaemonStatus{Status: "ok", Version: api.Version, ExtensionConnected: true, ExtensionVersion: "0.4.3"}
	report := doctor.RunIntegration(context.Background(), testDoctorDependencies(t, cfg, status))
	got := report.Checks[2]
	if got.Name != "extension" || got.Status != doctor.Warn {
		t.Fatalf("extension check = %#v", got)
	}
	if !strings.Contains(got.Detail, "v0.4.3") || !strings.Contains(got.Detail, "below the daemon's minimum "+browser.MinExtensionVersion) {
		t.Fatalf("detail = %q, want named skew", got.Detail)
	}
	if !strings.Contains(got.Remediation, "update the papio extension") {
		t.Fatalf("remediation = %q", got.Remediation)
	}
}

func TestDoctorDaemonDownCollapsesIntegrationSkips(t *testing.T) {
	cfg := config.Default()
	cfg.Path = filepath.Join(t.TempDir(), "config.toml")
	deps := testDoctorDependencies(t, cfg, doctor.DaemonStatus{})
	deps.DaemonStatus = func(context.Context, config.Config) (doctor.DaemonStatus, error) {
		return doctor.DaemonStatus{}, errors.New("dial ipc daemon: no such file or directory")
	}
	report := doctor.RunIntegration(context.Background(), deps)
	daemonCheck := report.Checks[1]
	if daemonCheck.Name != "daemon" || daemonCheck.Status != doctor.Fail || !strings.Contains(daemonCheck.Detail, "not running or unreachable") || !strings.Contains(daemonCheck.Remediation, "retry 'papio doctor'") {
		t.Fatalf("daemon check = %#v", daemonCheck)
	}
	got := report.Checks[2]
	if got.Name != "integrations" || got.Status != doctor.Skip || got.Detail != "skipped: daemon is unreachable (extension, native hosts, zotio, database)" {
		t.Fatalf("integrations check = %#v", got)
	}
	// The single collapsed skip replaces the old daemon-dependent cascade.
	if len(report.Checks) != 3 {
		t.Fatalf("daemon-down checks = %#v, want config, daemon, integrations", report.Checks)
	}
}

func TestDoctorDoesNotAutostartAndNamesAutostartingRemedy(t *testing.T) {
	cfg := config.Default()
	cfg.Path = filepath.Join(t.TempDir(), "config.toml")
	cfg.DataDir = t.TempDir()
	cfg.Updates.Check = false

	var out bytes.Buffer
	autostarterRequested := false
	command := newDoctorCommand(&options{
		out:          &out,
		configLoader: func(string) (config.Config, error) { return cfg, nil },
		newAutostarter: func(socket string) *daemon.Autostarter {
			autostarterRequested = true
			return &daemon.Autostarter{SocketPath: socket}
		},
		rpcCall: func(context.Context, string, string, any, any) error {
			return errors.New("dial ipc daemon: no such file or directory")
		},
	})
	err := command.ExecuteContext(context.Background())
	if !errors.Is(err, errDoctorFailed) {
		t.Fatalf("doctor error = %v, want errDoctorFailed", err)
	}
	if autostarterRequested {
		t.Fatal("doctor requested the daemon autostarter")
	}
	got := out.String()
	for _, want := range []string{
		"FAIL  daemon",
		"fix: run 'papio jobs list' to start the daemon automatically, then retry 'papio doctor'",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("doctor output = %q, missing %q", got, want)
		}
	}
}

func TestDoctorRecoversAfterTransientReadinessFailure(t *testing.T) {
	// Regression: the readiness closure cached a failed doctor.run across
	// executions of the same command tree, so a recovered daemon still
	// rendered a stale FAIL on the next run.
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.Updates.Check = false
	// Optional zotio integration off: keep this readiness test deterministic
	// without the zotio binary (absent on CI runners).
	cfg.Zotio.Executable = ""
	var out bytes.Buffer
	fail := true
	command := newDoctorCommand(&options{
		out:          &out,
		configLoader: func(string) (config.Config, error) { return cfg, nil },
		newAutostarter: func(socket string) *daemon.Autostarter {
			return &daemon.Autostarter{
				SocketPath: socket,
				Ready:      func(context.Context, string) error { return nil },
				Executable: func() (string, error) { return "papio", nil },
				Start:      func(context.Context, *exec.Cmd) error { return nil },
			}
		},
		rpcCall: func(_ context.Context, _ string, method string, _ any, result any) error {
			switch method {
			case "doctor.run":
				if fail {
					return errors.New("dial ipc daemon: connection refused")
				}
				*result.(*doctor.Report) = doctor.Report{OK: true, Checks: []doctor.Check{{Name: "database", Status: doctor.Pass, Detail: "SQLite integrity ok"}}}
			case "ping":
				// Both the version handshake (daemonPingResult) and the doctor
				// daemon check (doctor.DaemonStatus) ride the ping method.
				switch r := result.(type) {
				case *daemonPingResult:
					r.Status, r.Version = "ok", api.Version
				case *doctor.DaemonStatus:
					*r = doctor.DaemonStatus{Status: "ok", Version: api.Version}
				default:
					t.Fatalf("unexpected ping result type %T", result)
				}
			default:
				t.Fatalf("RPC method = %q", method)
			}
			return nil
		},
	})

	if err := command.ExecuteContext(context.Background()); err == nil {
		t.Fatal("first doctor run succeeded, want daemon failure")
	}
	if !strings.Contains(out.String(), "FAIL  daemon") {
		t.Fatalf("first run output = %q, want daemon failure", out.String())
	}

	fail = false
	out.Reset()
	if err := command.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("second doctor run after recovery: %v", err)
	}
	if strings.Contains(out.String(), "FAIL  daemon") {
		t.Fatalf("second run output = %q, stale daemon failure survived recovery", out.String())
	}
	if !strings.Contains(out.String(), "PASS  database") {
		t.Fatalf("second run output = %q, want daemon database result", out.String())
	}
}

func TestDoctorUnattendedCannotPassAgainstAnOlderDaemon(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.Zotio.Executable = ""
	cfg.Updates.Check = false
	var out bytes.Buffer
	opt := &options{
		out:          &out,
		jsonOutput:   true,
		configLoader: func(string) (config.Config, error) { return cfg, nil },
		rpcCall: func(_ context.Context, _ string, method string, _ any, result any) error {
			switch method {
			case "ping":
				switch r := result.(type) {
				case *daemonPingResult:
					r.Status, r.Version = "ok", api.Version
				case *doctor.DaemonStatus:
					r.Status, r.Version = "ok", api.Version
				}
			case "doctor.run":
				*result.(*doctor.Report) = doctor.Report{OK: true}
			case "doctor.unattended_v1":
				return &ipc.RemoteError{Code: "unknown_method"}
			default:
				t.Fatalf("unexpected method %q", method)
			}
			return nil
		},
	}
	cmd := newDoctorCommand(opt)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.SetArgs([]string{"--unattended"})
	if err := cmd.ExecuteContext(context.Background()); !errors.Is(err, errDoctorFailed) {
		t.Fatalf("doctor error: %v", err)
	}
	var report doctor.Report
	if err := json.Unmarshal(out.Bytes(), &report); err != nil || report.OK || !strings.Contains(out.String(), "upgrade or restart") {
		t.Fatalf("missing structured upgrade guidance: %s (%v)", out.String(), err)
	}
}

func TestDoctorConfigFailureSkipsDaemon(t *testing.T) {
	daemonCalled := false
	deps := testDoctorDependencies(t, config.Config{}, doctor.DaemonStatus{})
	deps.LoadConfig = func() (config.Config, error) {
		return config.Config{}, &config.ErrUnknownFields{Path: "config.toml", Fields: []string{"browser.new_field"}}
	}
	deps.DaemonStatus = func(context.Context, config.Config) (doctor.DaemonStatus, error) {
		daemonCalled = true
		return doctor.DaemonStatus{}, nil
	}
	report := doctor.RunIntegration(context.Background(), deps)
	if report.OK || daemonCalled {
		t.Fatalf("report/daemon call = %#v / %t", report, daemonCalled)
	}
	if got := report.Checks[0]; got.Status != doctor.Fail || !strings.Contains(got.Remediation, "update papio") {
		t.Fatalf("config check = %#v", got)
	}
	if got := report.Checks[1]; got.Name != "daemon" || got.Status != doctor.Skip {
		t.Fatalf("daemon check = %#v", got)
	}
}

func TestDoctorReadinessFailureReturnsCommandError(t *testing.T) {
	cfg := config.Default()
	cfg.Path = filepath.Join(t.TempDir(), "config.toml")
	var out bytes.Buffer
	command := newDoctorCommandWithDependencies(&options{out: &out}, testDoctorDependencies(t, cfg, doctor.DaemonStatus{Status: "ok", Version: api.Version}), func(context.Context, config.Config) doctor.Report {
		return doctor.Report{OK: false, Checks: []doctor.Check{{Name: "pdf_worker", Status: doctor.Fail, Detail: "not runnable", Remediation: "rebuild papio"}}}
	})
	if err := command.ExecuteContext(context.Background()); !errors.Is(err, errDoctorFailed) {
		t.Fatalf("doctor error = %v, want failure", err)
	}
	if !strings.Contains(out.String(), "FAIL") || !strings.Contains(out.String(), "fix: rebuild papio") {
		t.Fatalf("doctor output = %q", out.String())
	}
}

func testDoctorDependencies(t *testing.T, cfg config.Config, status doctor.DaemonStatus) doctor.IntegrationDependencies {
	t.Helper()
	return doctor.IntegrationDependencies{
		CLIVersion: api.Version,
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		DaemonStatus: func(context.Context, config.Config) (doctor.DaemonStatus, error) {
			return status, nil
		},
		ManifestDir: func(config.Config) (string, error) { return t.TempDir(), nil },
		FirefoxDir:  func(config.Config) (string, error) { return t.TempDir(), nil },
		ReadFile:    os.ReadFile,
		ZotioPreflight: func(context.Context, config.Config) (*zotio.PreflightResult, error) {
			return &zotio.PreflightResult{Version: "1.2.3"}, nil
		},
	}
}

func writeDoctorManifest(t *testing.T, path string, manifest nativeHostManifest) {
	t.Helper()
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Doctor decodes ping strictly; the daemon adds update fields to ping once
// its daily check has results. Regression: v0.9.1 `papio doctor` FAILed
// against its own daemon with `unknown field "update_available"`.
func TestDoctorDaemonStatusAcceptsUpdateFields(t *testing.T) {
	payload := json.RawMessage(`{"status":"ok","version":"0.9.1","extension_connected":true,"extension_version":"0.5.0","pending_browser_sessions":0,"browser_session_denied":0,"update_available":true,"latest_version":"0.9.2","zotio_update_available":false,"zotio_latest_version":"0.12.0"}`)
	var status doctor.DaemonStatus
	if err := ipc.DecodeResult(payload, &status); err != nil {
		t.Fatalf("decode ping with update fields: %v", err)
	}
	if status.Version != "0.9.1" || status.UpdateAvailable == nil || !*status.UpdateAvailable || status.LatestVersion != "0.9.2" {
		t.Fatalf("status = %+v", status)
	}
}

// A syntax error must not send the operator to update papio.
func TestDoctorConfigSyntaxErrorDoesNotSuggestUpdate(t *testing.T) {
	deps := testDoctorDependencies(t, config.Config{}, doctor.DaemonStatus{})
	deps.LoadConfig = func() (config.Config, error) {
		return config.Config{}, errors.New("parsing config config.toml at line 2, column 1: expected newline")
	}
	report := doctor.RunIntegration(context.Background(), deps)
	if got := report.Checks[0]; got.Status != doctor.Fail || strings.Contains(got.Remediation, "update papio") {
		t.Fatalf("config check = %#v", got)
	}
}
