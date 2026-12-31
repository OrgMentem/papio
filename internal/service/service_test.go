// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package service

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// awkwardSpec carries the characters each format treats specially.
func awkwardSpec(t *testing.T) Spec {
	t.Helper()
	dir := filepath.Join(t.TempDir(), `a -- b & <c> 100% $HOME`)
	return Spec{
		Executable: filepath.Join(dir, "papio"), ConfigPath: filepath.Join(dir, "config.toml"),
		DataDir: dir, Socket: filepath.Join(dir, "papio.sock"), LogPath: filepath.Join(dir, "daemon.log"),
		Env: []EnvVar{{Name: "PATH", Value: "/opt/x y/bin:/usr/bin"}},
	}
}

// fakeManager records the commands it is given. fail names the command lines
// that exit non-zero.
func fakeManager(t *testing.T, goos string, fail func(string) bool) (*Manager, *[]string) {
	t.Helper()
	home := t.TempDir()
	var calls []string
	loaded := false
	var task string
	return &Manager{
		GOOS: goos, Home: home, ConfigDir: filepath.Join(home, "papio"), UID: "501", Username: `HOST\reader`,
		poll: time.Millisecond,
		Run: func(_ context.Context, name string, args ...string) (string, error) {
			line := strings.Join(append([]string{name}, args...), " ")
			calls = append(calls, line)
			if fail != nil && fail(line) {
				return "refused", errors.New("exit status 1")
			}
			switch name {
			case "launchctl":
				switch args[0] {
				case "bootstrap":
					loaded = true
				case "bootout":
					loaded = false
				case "print":
					if !loaded {
						return "Could not find service", errors.New("exit status 113")
					}
					return "path = " + filepath.Join(home, "Library", "LaunchAgents", Label+".plist"), nil
				}
			case "systemctl":
				switch args[1] {
				case "show":
					if !loaded {
						return "LoadState=not-found", nil
					}
					return "FragmentPath=" + filepath.Join(home, ".config", "systemd", "user", systemdUnit) + "\nUnitFileState=enabled", nil
				case "enable":
					loaded = true
				case "disable":
					loaded = false
				}
			case "schtasks":
				switch args[0] {
				case "/query":
					if task == "" {
						return "The system cannot find the file specified", errors.New("missing")
					}
					return task, nil
				case "/create":
					data, err := os.ReadFile(args[len(args)-1])
					task = string(data)
					return "", err
				case "/delete":
					task = ""
				}
			}
			return "", nil
		},
	}, &calls
}

func wellFormed(t *testing.T, text string) []string {
	t.Helper()
	decoder := xml.NewDecoder(strings.NewReader(text))
	decoder.CharsetReader = func(_ string, in io.Reader) (io.Reader, error) { return in, nil }
	var values []string
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return values
		}
		if err != nil {
			t.Fatalf("definition is not well-formed XML: %v\n%s", err, text)
		}
		if data, ok := token.(xml.CharData); ok && strings.TrimSpace(string(data)) != "" {
			values = append(values, string(data))
		}
	}
}

func TestDefinitionsCarryTheSpecBack(t *testing.T) {
	for _, goos := range []string{"darwin", "linux", "windows"} {
		t.Run(goos, func(t *testing.T) {
			manager, _ := fakeManager(t, goos, nil)
			spec := awkwardSpec(t)
			if err := manager.Install(context.Background(), spec, nil, nil); err != nil {
				t.Fatal(err)
			}
			state, err := manager.Inspect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if !state.Installed || !state.Registered || !reflect.DeepEqual(state.Spec, spec) {
				t.Fatalf("state = %+v, want the installed spec %+v", state, spec)
			}
		})
	}
}

func TestLaunchdAgentRestartsOnlyAfterFailure(t *testing.T) {
	spec := awkwardSpec(t)
	data, err := renderLaunchd(spec)
	if err != nil {
		t.Fatal(err)
	}
	values := wellFormed(t, string(data))
	args := append([]string{spec.Executable}, spec.daemonArgs()...)
	start := slices.Index(values, "ProgramArguments") + 1
	if got := values[start : start+len(args)]; !slices.Equal(got, args) {
		t.Fatalf("ProgramArguments = %q, want %q", got, args)
	}
	for _, want := range []string{
		"<key>Label</key>\n\t<string>com.orgmentem.papio</string>",
		"<key>RunAtLoad</key>\n\t<true/>",
		"<key>SuccessfulExit</key>\n\t\t<false/>",
		"<key>ProcessType</key>\n\t<string>Interactive</string>",
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("plist lacks %q", want)
		}
	}
}

func TestSystemdUnitEscapesAndRestartsOnlyAfterFailure(t *testing.T) {
	spec := Spec{Executable: `/opt/a b/pa"pio`, ConfigPath: "/c/100%/$X.toml", DataDir: "/d", Socket: "/d/papio.sock", LogPath: "/d/50%/daemon.log",
		Env: []EnvVar{{Name: "PATH", Value: "/usr/bin:/x%y"}}}
	data, err := renderSystemd(spec)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`ExecStart="/opt/a b/pa\"pio" "--config" "/c/100%%/$$X.toml" "daemon" "--supervised" "--socket" "/d/papio.sock" "--service-data" "/d"` + "\n",
		`Environment="PATH=/usr/bin:/x%%y"` + "\n",
		"StandardError=append:/d/50%%/daemon.log\n",
		"Restart=on-failure\n", "WantedBy=default.target\n",
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("unit lacks %q:\n%s", want, data)
		}
	}
}

// TestSystemdAcceptsTheUnit asks systemd itself where it is available.
func TestSystemdAcceptsTheUnit(t *testing.T) {
	analyze, err := exec.LookPath("systemd-analyze")
	if err != nil || runtime.GOOS != "linux" {
		t.Skip("systemd-analyze is not available")
	}
	dir := filepath.Join(t.TempDir(), "with space 100%")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	spec := Spec{Executable: filepath.Join(dir, "papio"), ConfigPath: filepath.Join(dir, "c.toml"), DataDir: dir,
		Socket: filepath.Join(dir, "papio.sock"), LogPath: filepath.Join(dir, "daemon.log"), Env: []EnvVar{{Name: "PATH", Value: "/usr/bin"}}}
	if err := os.WriteFile(spec.Executable, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := renderSystemd(spec)
	if err != nil {
		t.Fatal(err)
	}
	unit := filepath.Join(t.TempDir(), systemdUnit)
	if err := os.WriteFile(unit, data, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, analyze, "verify", "--man=no", unit).CombinedOutput()
	if ctx.Err() != nil {
		t.Skip("systemd-analyze does not answer on this host")
	}
	if strings.Contains(string(out), systemdUnit+":") {
		t.Fatalf("systemd-analyze verify (%v): %s", err, out)
	}
}

func TestTaskRunsForThisUserWithoutATimeLimit(t *testing.T) {
	spec := awkwardSpec(t)
	data, err := renderTask(spec, `HOST\reader`)
	if err != nil {
		t.Fatal(err)
	}
	if data[0] != 0xff || data[1] != 0xfe {
		t.Fatal("the task definition has no UTF-16 byte-order mark")
	}
	text := decodeUTF16(data)
	values := wellFormed(t, text)
	if !slices.Contains(values, spec.Executable) || !slices.Contains(values, "PT0S") || !slices.Contains(values, "LeastPrivilege") {
		t.Fatalf("task values = %q", values)
	}
	if got := strings.Count(text, `<UserId>HOST\reader</UserId>`); got != 2 {
		t.Fatalf("the task names the user %d times, want in the trigger and the principal", got)
	}
}

func TestWindowsQuote(t *testing.T) {
	for in, want := range map[string]string{
		`C:\a b\c`: `"C:\a b\c"`,
		`C:\dir\`:  `"C:\dir\\"`,
		`a"b`:      `"a\"b"`,
		`a\"b`:     `"a\\\"b"`,
	} {
		if got := windowsQuote(in); got != want {
			t.Errorf("windowsQuote(%s) = %s, want %s", in, got, want)
		}
	}
}

func TestInstallAndUninstallCommands(t *testing.T) {
	t.Run("linux", func(t *testing.T) {
		manager, calls := fakeManager(t, "linux", nil)
		if err := manager.Install(context.Background(), awkwardSpec(t), nil, nil); err != nil {
			t.Fatal(err)
		}
		if removed, err := manager.Uninstall(context.Background()); err != nil || !removed {
			t.Fatalf("uninstall = %t, %v", removed, err)
		}
		want := []string{
			"systemctl --user show -p FragmentPath,DropInPaths,UnitFileState,LoadState papio.service",
			"systemctl --user daemon-reload", "systemctl --user enable papio.service", "systemctl --user restart papio.service",
			"systemctl --user show -p FragmentPath,DropInPaths,UnitFileState,LoadState papio.service",
			"systemctl --user disable --now papio.service", "systemctl --user daemon-reload",
		}
		if !slices.Equal(*calls, want) {
			t.Fatalf("commands = %q, want %q", *calls, want)
		}
		if _, err := os.Stat(manager.DefinitionPath()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the unit remains after uninstall: %v", err)
		}
	})
	t.Run("windows", func(t *testing.T) {
		manager, calls := fakeManager(t, "windows", nil)
		if err := manager.Install(context.Background(), awkwardSpec(t), nil, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := manager.Uninstall(context.Background()); err != nil {
			t.Fatal(err)
		}
		want := []string{
			"schtasks /query /tn papio daemon reader /xml",
			"schtasks /create /tn papio daemon reader /xml " + manager.DefinitionPath(),
			"schtasks /run /tn papio daemon reader",
			"schtasks /query /tn papio daemon reader /xml", "schtasks /end /tn papio daemon reader", "schtasks /delete /f /tn papio daemon reader",
		}
		if !slices.Equal(*calls, want) {
			t.Fatalf("commands = %q, want %q", *calls, want)
		}
	})
}

// TestLaunchdReinstallWaitsForTheOldJob pins that a loaded job is unloaded,
// and gone, before the new definition is loaded: launchctl bootout reports
// "in progress" and returns while the old daemon still stops.
func TestLaunchdReinstallWaitsForTheOldJob(t *testing.T) {
	manager, _ := fakeManager(t, "darwin", nil)
	ctx := context.Background()
	if err := manager.Install(ctx, awkwardSpec(t), nil, nil); err != nil {
		t.Fatal(err)
	}
	run := manager.Run
	pending := 0
	manager.Run = func(ctx context.Context, name string, args ...string) (string, error) {
		switch args[0] {
		case "bootout":
			pending = 2
			return "Operation now in progress", errors.New("in progress")
		case "print":
			if pending > 0 {
				pending--
				if pending == 0 {
					_, _ = run(ctx, name, "bootout", manager.launchdTarget())
				}
			}
		case "bootstrap":
			if pending != 0 {
				t.Fatal("bootstrapped before the old job exited")
			}
		}
		return run(ctx, name, args...)
	}
	if err := manager.Install(ctx, awkwardSpec(t), nil, nil); err != nil {
		t.Fatal(err)
	}
}

func TestForeignDefinitionIsLeftAlone(t *testing.T) {
	manager, calls := fakeManager(t, "linux", nil)
	path := manager.DefinitionPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	const own = "[Service]\nExecStart=/usr/bin/papio daemon\n"
	if err := os.WriteFile(path, []byte(own), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := manager.Install(context.Background(), awkwardSpec(t), nil, nil); !errors.Is(err, ErrForeignDefinition) {
		t.Fatalf("install over a hand-written unit = %v", err)
	}
	if _, err := manager.Uninstall(context.Background()); !errors.Is(err, ErrForeignDefinition) {
		t.Fatalf("uninstall of a hand-written unit = %v", err)
	}
	if data, _ := os.ReadFile(path); string(data) != own || len(*calls) != 0 {
		t.Fatalf("the hand-written unit changed: %q, commands %q", data, *calls)
	}
}

func TestFailedUninstallCanBeRepeated(t *testing.T) {
	refuse := true
	manager, _ := fakeManager(t, "linux", func(line string) bool { return refuse && strings.Contains(line, "disable") })
	if err := manager.Install(context.Background(), awkwardSpec(t), nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Uninstall(context.Background()); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("uninstall error = %v, want systemd's own words", err)
	}
	refuse = false
	if removed, err := manager.Uninstall(context.Background()); err != nil || !removed {
		t.Fatalf("second uninstall = %t, %v", removed, err)
	}
	if removed, err := manager.Uninstall(context.Background()); err != nil || removed {
		t.Fatalf("uninstall with nothing installed = %t, %v", removed, err)
	}
}

func TestForeignRegistrationSurvivesInstallAndUninstall(t *testing.T) {
	for platform, output := range map[string]string{
		"darwin":  "path = /other/job.plist",
		"linux":   "FragmentPath=/etc/systemd/user/papio.service",
		"windows": "<Task><Actions><Exec><Command>other</Command></Exec></Actions></Task>",
	} {
		t.Run(platform, func(t *testing.T) {
			m, _ := fakeManager(t, platform, nil)
			m.Run = func(_ context.Context, name string, args ...string) (string, error) {
				if args[0] != "print" && args[0] != "/query" && args[1] != "show" {
					t.Fatalf("modified foreign job: %s %v", name, args)
				}
				return output, nil
			}
			ctx := context.Background()
			spec := awkwardSpec(t)
			for _, exists := range []bool{false, true} {
				if exists {
					data, err := m.Render(spec)
					if err != nil {
						t.Fatal(err)
					}
					if err := writeFile(m.DefinitionPath(), data); err != nil {
						t.Fatal(err)
					}
				}
				if err := m.Install(ctx, spec, func() error { t.Fatal("stopped daemon"); return nil }, nil); !errors.Is(err, ErrForeignDefinition) {
					t.Fatalf("install: %v", err)
				}
				if _, err := m.Uninstall(ctx); exists && !errors.Is(err, ErrForeignDefinition) {
					t.Fatalf("uninstall: %v", err)
				}
			}
		})
	}
}

func TestInstallRestoresPreviousRegistration(t *testing.T) {
	for platform, command := range map[string]string{"darwin": "bootstrap", "linux": "restart", "windows": "/run"} {
		t.Run(platform, func(t *testing.T) {
			ctx := context.Background()
			fail := false
			m, _ := fakeManager(t, platform, func(line string) bool {
				if fail && strings.Contains(line, command) {
					fail = false
					return true
				}
				return false
			})
			first := awkwardSpec(t)
			if err := m.Install(ctx, first, nil, nil); err != nil {
				t.Fatal(err)
			}
			for _, startup := range []bool{false, true} {
				fail = !startup
				if err := m.Install(ctx, awkwardSpec(t), nil, func() error { return errors.New("no daemon") }); err == nil {
					t.Fatal("installation succeeded")
				}
				got, err := m.Inspect(ctx)
				if err != nil || !got.Registered || !reflect.DeepEqual(got.Spec, first) {
					t.Fatalf("previous registration lost: %+v, %v", got, err)
				}
			}
		})
	}
}

func TestInstallStagesBeforeHandoff(t *testing.T) {
	m, _ := fakeManager(t, "darwin", nil)
	if err := os.WriteFile(filepath.Join(m.Home, "Library"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.Install(context.Background(), awkwardSpec(t), func() error { t.Fatal("daemon stopped"); return nil }, nil); err == nil {
		t.Fatal("installed without a writable directory")
	}
}

func TestSpecRefusesUnusableValues(t *testing.T) {
	manager, _ := fakeManager(t, "linux", nil)
	relative := awkwardSpec(t)
	relative.ConfigPath = "config.toml"
	newline := awkwardSpec(t)
	newline.Env[0].Value = "/bin\nExecStart=/evil"
	for name, spec := range map[string]Spec{"relative path": relative, "newline": newline} {
		if _, err := manager.Render(spec); err == nil {
			t.Errorf("%s: Render accepted it", name)
		}
	}
}
