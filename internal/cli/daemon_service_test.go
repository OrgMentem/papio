// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"papio/internal/config"
	"papio/internal/daemon"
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
				if strings.Contains(line, "restart") {
					f.onStart()
				}
				if strings.Contains(line, "disable") {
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

func TestDaemonInstallReportsWhatTheServiceDidNotDo(t *testing.T) {
	t.Run("another command started the daemon first", func(t *testing.T) {
		f := newServiceFixture(t)
		f.onStart = func() { f.claim(t, false, daemon.PhaseRunning) }
		if err := f.run("daemon", "install"); err != nil || !strings.Contains(f.out.String(), "takes over at your next sign-in") {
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
	if !strings.Contains(f.errOut.String(), "daemon already upgrading the database") {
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
		offer        bool
		args         []string
		want         bool
	}{
		{name: "default is no", offer: true, answer: "\n"},
		{name: "yes", offer: true, answer: "y\n", want: true},
		{name: "not offered", offer: false},
		{name: "flag answers the question", offer: true, args: []string{"--install-service"}, want: true},
		{name: "unattended setup does not ask", offer: true, args: []string{"--non-interactive", "--email", "reader@example.test"}},
		{name: "unattended setup with the flag", offer: true, args: []string{"--non-interactive", "--email", "reader@example.test", "--install-service"}, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := initHome(t)
			deps := initTestDependencies(t, home)
			installed := false
			deps.OfferService = func(context.Context, *options) bool { return test.offer }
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
			if asked := strings.Contains(out.String(), "Start papio when you sign in? [y/N]"); asked != (test.offer && test.args == nil) {
				t.Fatalf("asked = %t\n%s", asked, out.String())
			}
		})
	}
}
