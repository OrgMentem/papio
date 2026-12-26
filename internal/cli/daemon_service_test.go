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
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"papio/internal/config"
	"papio/internal/daemon"
	"papio/internal/ipc"
	"papio/internal/service"
)

// serviceFixture is a CLI whose service manager is a stand-in: "restart"
// claims the data directory as the service's daemon would.
type serviceFixture struct {
	opt         *options
	cfg         config.Config
	out, errOut bytes.Buffer
	calls       []string
	started     *daemon.Instance
	registered  bool
	// onStart replaces what starting the service does.
	onStart func()
}

func newServiceFixture(t *testing.T) *serviceFixture {
	t.Helper()
	dir := shortSocketDir(t)
	f := &serviceFixture{cfg: config.Config{Path: filepath.Join(dir, "config.toml"), DataDir: filepath.Join(dir, "data")}}
	f.cfg.Browser.AdoptionRoot = filepath.Join(dir, "Downloads", "papio")
	f.onStart = func() { f.claim(t, true, daemon.PhaseRunning) }
	f.opt = &options{
		out: &f.out, errOut: &f.errOut,
		configLoader: func(string) (config.Config, error) { return f.cfg, nil },
		serviceManager: func() (*service.Manager, error) {
			return &service.Manager{GOOS: "linux", Home: dir, UID: "1", Username: "reader", Run: func(_ context.Context, name string, args ...string) (string, error) {
				line := strings.Join(append([]string{name}, args...), " ")
				f.calls = append(f.calls, line)
				if strings.Contains(line, "--user show ") {
					if f.registered {
						return "FragmentPath=" + f.unit() + "\nUnitFileState=enabled", nil
					}
					return "LoadState=not-found", nil
				}
				if strings.Contains(line, "restart") {
					f.registered = true
					f.onStart()
				}
				if strings.Contains(line, "disable") {
					f.registered = false
					f.release()
				}
				return "", nil
			}}, nil
		},
	}
	t.Cleanup(f.release)
	wait := serviceStartWait
	serviceStartWait = 300 * time.Millisecond
	t.Cleanup(func() { serviceStartWait = wait })
	return f
}

func (f *serviceFixture) claim(t *testing.T, supervised bool, phase daemon.Phase) {
	instance, err := daemon.AcquireInstance(f.cfg.DataDir, filepath.Join(f.cfg.DataDir, "papio.sock"))
	if err != nil {
		t.Error(err)
		return
	}
	if supervised {
		instance.MarkSupervised()
	}
	instance.SetPhase(phase)
	f.started = instance
}

func (f *serviceFixture) release() {
	if f.started != nil {
		f.started.Release()
		f.started = nil
	}
}

func (f *serviceFixture) run(args ...string) error {
	f.out.Reset()
	f.errOut.Reset()
	root := newRoot(f.opt)
	root.SetArgs(args)
	return root.ExecuteContext(context.Background())
}

func (f *serviceFixture) unit() string {
	return filepath.Join(filepath.Dir(f.cfg.Path), ".config", "systemd", "user", "papio.service")
}

func TestDaemonInstallRegistersTheServiceAndReportsItsDaemon(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "")
	f := newServiceFixture(t)
	if err := f.run("--json", "daemon", "install"); err != nil {
		t.Fatal(err)
	}
	var result serviceInstallResult
	if err := json.Unmarshal(f.out.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if !result.Installed || result.Daemon != "running" || result.PID != os.Getpid() || result.DefinitionPath != f.unit() || result.ConfigPath != f.cfg.Path {
		t.Fatalf("result = %+v", result)
	}
	if _, err := os.Stat(f.cfg.Browser.AdoptionRoot); err != nil {
		t.Errorf("the adoption root was not opened before the service started: %v", err)
	}
	if info, err := os.Stat(result.LogPath); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("daemon log = %v, %v; want a private file", info, err)
	}

	if err := f.run("--json", "daemon", "install", "--uninstall"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.out.String(), `"removed":true`) {
		t.Fatalf("uninstall output = %s", f.out.String())
	}
	if _, err := os.Stat(f.unit()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the unit remains: %v", err)
	}
	if err := f.run("daemon", "install", "--uninstall"); err != nil || !strings.Contains(f.out.String(), "No background service is installed") {
		t.Fatalf("second uninstall = %v, %s", err, f.out.String())
	}
}

func TestDaemonInstallRejectsRelativeDataAndProfileDrift(t *testing.T) {
	f := newServiceFixture(t)
	old := f.cfg.DataDir
	f.cfg.DataDir = "relative"
	if err := f.run("daemon", "install"); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("relative data_dir: %v", err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("manager calls: %v", f.calls)
	}
	f.cfg.DataDir = old + "-changed"
	if err := f.run("daemon", "--supervised", "--service-data", old); err == nil || !strings.Contains(err.Error(), "no longer matches") {
		t.Fatalf("profile drift: %v", err)
	}
	if _, err := os.Stat(f.cfg.DataDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("opened the wrong folder: %v", err)
	}
}

func TestDaemonInstallNeverStopsAnotherSocket(t *testing.T) {
	f := newServiceFixture(t)
	f.claim(t, false, daemon.PhaseRunning)
	f.opt.rpcCall = func(context.Context, string, string, any, any) error { t.Fatal("called another profile"); return nil }
	if err := f.run("daemon", "install", "--socket", filepath.Join(f.cfg.DataDir, "another.sock")); err == nil || !strings.Contains(err.Error(), "another.sock") {
		t.Fatalf("install: %v", err)
	}
	if _, held := daemon.ReadInstance(f.cfg.DataDir); !held {
		t.Fatal("lost original daemon")
	}
}

func TestDaemonInstallRestoresUnmanagedDaemon(t *testing.T) {
	f := newServiceFixture(t)
	f.claim(t, false, daemon.PhaseRunning)
	instance := f.started
	f.started = nil
	t.Cleanup(instance.Release)
	serveDaemon(t, f.cfg, ipc.HandlerFunc(func(_ context.Context, req ipc.Request) ([]byte, *ipc.RPCError) {
		if req.Method != "daemon.shutdown" {
			t.Errorf("unexpected call: %s", req.Method)
		}
		instance.Release()
		return []byte(`{"stopping":true}`), nil
	}))
	f.onStart = func() {}
	f.opt.newAutostarter = func(socket string) *daemon.Autostarter {
		starter := daemon.NewAutostarter(socket)
		starter.Ready = func(context.Context, string) error {
			if f.started == nil {
				return ipc.ErrDaemonUnreachable
			}
			return nil
		}
		starter.Start = func(_ context.Context, cmd *exec.Cmd) error {
			if !slices.Equal(cmd.Args[1:], []string{"--config", f.cfg.Path, "daemon", "--socket", socket}) {
				t.Errorf("restore args: %v", cmd.Args)
			}
			f.claim(t, false, daemon.PhaseRunning)
			return nil
		}
		return starter
	}
	if err := f.run("daemon", "install"); err == nil || !strings.Contains(err.Error(), "daemon.log") {
		t.Fatalf("install: %v", err)
	}
	if status, held := daemon.ReadInstance(f.cfg.DataDir); !held || status.Supervised || f.registered {
		t.Fatalf("lost previous daemon: %+v", status)
	}
}

func TestDaemonInstallDeployKeepsServiceOwner(t *testing.T) {
	f := newServiceFixture(t)
	if err := f.run("daemon", "install"); err != nil {
		t.Fatal(err)
	}
	before := f.started
	if err := f.run("daemon", "stop", "--deploy"); err != nil {
		t.Fatal(err)
	}
	status, held := daemon.ReadInstance(f.cfg.DataDir)
	if !held || !status.Supervised || !f.registered || before == f.started {
		t.Fatalf("deploy lost service: %+v", status)
	}
	f.onStart = func() { f.onStart = func() { f.claim(t, true, daemon.PhaseRunning) } }
	if err := f.run("daemon", "install"); err == nil {
		t.Fatal("installation without daemon succeeded")
	}
	if status, held := daemon.ReadInstance(f.cfg.DataDir); !held || !status.Supervised || !f.registered {
		t.Fatalf("failed install lost service: %+v", status)
	}
}

func TestDaemonInstallReportsWhatTheServiceDidNotDo(t *testing.T) {
	t.Run("another command started the daemon first", func(t *testing.T) {
		f := newServiceFixture(t)
		f.onStart = func() { f.claim(t, false, daemon.PhaseRunning) }
		if err := f.run("daemon", "install"); err == nil || !strings.Contains(err.Error(), "did not start its daemon") {
			t.Fatalf("install = %v, %s", err, f.out.String())
		}
	})
	t.Run("the daemon upgrades the database", func(t *testing.T) {
		f := newServiceFixture(t)
		f.onStart = func() { f.claim(t, true, daemon.PhaseUpgrading) }
		if err := f.run("daemon", "install"); err != nil || !strings.Contains(f.out.String(), "still starting") {
			t.Fatalf("install = %v, %s", err, f.out.String())
		}
	})
	t.Run("no daemon", func(t *testing.T) {
		f := newServiceFixture(t)
		f.onStart = func() {}
		if err := f.run("daemon", "install"); err == nil || !strings.Contains(err.Error(), "daemon.log") {
			t.Fatalf("install = %v, want an error that names the log", err)
		}
	})
}

// TestDaemonInstallLeavesADaemonAtStoreWorkAlone pins that an install never
// interrupts a migration: it refuses before it changes anything.
func TestDaemonInstallLeavesADaemonAtStoreWorkAlone(t *testing.T) {
	f := newServiceFixture(t)
	f.claim(t, false, daemon.PhaseUpgrading)
	if err := f.run("daemon", "install"); err == nil || !strings.Contains(err.Error(), "run 'papio daemon install' again") {
		t.Fatalf("install = %v", err)
	}
	if _, err := os.Stat(f.unit()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused install wrote the unit: %v", err)
	}
}

// TestSupervisedDaemonYieldsWithSuccess pins the end of a restart loop: a
// service restarts a daemon that fails, so the service's daemon must not fail
// because another daemon already serves the directory.
func TestSupervisedDaemonYieldsWithSuccess(t *testing.T) {
	f := newServiceFixture(t)
	f.claim(t, false, daemon.PhaseUpgrading)
	if err := f.run("daemon", "--supervised"); err != nil {
		t.Fatalf("supervised daemon beside another one = %v, want success", err)
	}
	if !strings.Contains(f.errOut.String(), "daemon already creating the database") {
		t.Fatalf("stderr = %q, want the reason it left", f.errOut.String())
	}
	if _, err := os.Stat(filepath.Join(f.cfg.DataDir, "papio.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("it opened the store: %v", err)
	}
}

func TestDaemonStopPointsAtTheInstalledService(t *testing.T) {
	for _, supervised := range []bool{true, false} {
		f := newServiceFixture(t)
		f.claim(t, supervised, daemon.PhaseRunning)
		f.opt.rpcCall = func(_ context.Context, _, _ string, _, result any) error {
			*(result.(*map[string]bool)) = map[string]bool{"stopping": true}
			return nil
		}
		if err := f.run("--json", "daemon", "stop"); err != nil {
			t.Fatal(err)
		}
		if got := f.out.String(); got != "{\"stopping\":true}\n" {
			t.Fatalf("stop --json = %q; the machine-readable result must not change", got)
		}
		if got := strings.Contains(f.errOut.String(), "daemon install --uninstall") && strings.Contains(f.errOut.String(), "systemctl --user start papio.service"); got != supervised {
			t.Fatalf("supervised %t: stderr = %q", supervised, f.errOut.String())
		}
	}
}

func TestServiceEnvironmentCopiesNoSecret(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a Windows task gets the user's environment")
	}
	values := map[string]string{"PATH": "/usr/bin:relative::/opt/bin:/usr/bin", "XDG_CONFIG_HOME": "relative", "PAPIO_CONFIG_DIR": "/cfg", "PAPIO_TYPESAFE_API_KEY": "secret"}
	want := []service.EnvVar{{Name: "PATH", Value: "/usr/bin:/opt/bin"}, {Name: "PAPIO_CONFIG_DIR", Value: "/cfg"}}
	if got := serviceEnvironment(func(name string) string { return values[name] }); !slices.Equal(got, want) {
		t.Fatalf("environment = %+v, want %+v", got, want)
	}
}

func TestEnvironmentCredentialsAreNamed(t *testing.T) {
	cfg := config.Config{Sources: map[string]config.Source{"core": {CredentialRef: "env:MY_CORE"}, "openalex": {CredentialRef: "keyring:x"}}}
	cfg.Notify.WebhookCredentialRef = "env:MY_HOOK"
	if got := environmentCredentials(cfg); !slices.Equal(got, []string{"MY_CORE", "MY_HOOK"}) {
		t.Fatalf("names = %q", got)
	}
}

func TestInitInstallsTheServiceOnlyWhenAsked(t *testing.T) {
	for _, test := range []struct {
		name, answer string
		args         []string
		want         bool
	}{
		{name: "default is no", answer: "y\n"},
		{name: "explicit", args: []string{"--install-service"}, want: true},
		{name: "unattended setup does not ask", args: []string{"--non-interactive", "--email", "reader@example.test"}},
		{name: "unattended setup with the flag", args: []string{"--non-interactive", "--email", "reader@example.test", "--install-service"}, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := initHome(t)
			deps := initTestDependencies(t, home)
			installed := false
			deps.InstallService = func(context.Context, *options, config.Config) (string, error) {
				installed = true
				return "", errors.New("refused")
			}
			var out bytes.Buffer
			command := newInitCommandWithDependencies(&options{configPath: filepath.Join(home, ".config", "papio", "config.toml"), out: &out, errOut: &out}, deps)
			command.SetIn(strings.NewReader("reader@example.test\nzotio\nstored\n\n" + test.answer))
			command.SetArgs(append([]string{"--skip-browser"}, test.args...))
			// A service that cannot be installed is reported and does not
			// fail the setup.
			if err := command.Execute(); err != nil {
				t.Fatalf("init: %v\n%s", err, out.String())
			}
			if installed != test.want || strings.Contains(out.String(), "refused") != test.want {
				t.Fatalf("installed = %t, want %t\n%s", installed, test.want, out.String())
			}
			if strings.Contains(out.String(), "Start papio when you sign in?") {
				t.Fatalf("unexpected question: %s", out.String())
			}
		})
	}
}
