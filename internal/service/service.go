// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Package service registers the papio daemon with the user's own service
// manager: a launchd agent on macOS, a systemd user unit on Linux and a logon
// task on Windows. It never needs administrator rights and never touches a
// system-wide location.
package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"papio/internal/config"
)

const (
	// Label is the launchd job label, and the name of its plist.
	Label = "com.orgmentem.papio"
	// systemdUnit is the systemd user unit's name.
	systemdUnit = "papio.service"
	// retrySeconds is how long a service manager waits before it starts a
	// daemon again that failed.
	retrySeconds = 10
	// stopSeconds is how long a service manager lets a daemon finish its work
	// before it kills it. Graceful shutdown can take 15-30 s, and
	// daemon.StopDaemon also allows two minutes.
	stopSeconds = 120
	// recordMarker starts the comment that carries a definition's Spec.
	recordMarker = "papio-service: "
	// managerTimeout bounds one service-manager command. Stopping a service
	// waits for its daemon, so the bound is longer than stopSeconds.
	managerTimeout = (stopSeconds + 30) * time.Second
)

// ErrUnsupported means this platform has no service manager papio knows.
var ErrUnsupported = errors.New("papio cannot install a background service on this platform")

// ErrForeignDefinition means a service definition exists at papio's path that
// papio did not write, so papio neither replaces nor removes it.
var ErrForeignDefinition = errors.New("was not written by 'papio daemon install'")

// Spec is the daemon a service definition starts. It is stored inside the
// definition as a comment, so papio can read back what it registered without
// parsing three formats.
type Spec struct {
	// Executable is the papio binary, by the path the user invoked.
	Executable string `json:"executable"`
	ConfigPath string `json:"config_path"`
	DataDir    string `json:"data_dir"`
	Socket     string `json:"socket"`
	LogPath    string `json:"log_path"`
	// Env holds the variables the service manager must set because it does
	// not start the daemon from the user's shell. It never holds a secret.
	Env []EnvVar `json:"env,omitempty"`
}

// EnvVar is one environment variable of a service definition.
type EnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// State is what is installed now.
type State struct {
	// Installed reports that a definition papio wrote exists.
	Installed bool
	// Registered reports that the service manager knows the definition, so it
	// will start the daemon at the next sign-in.
	Registered bool
	Spec       Spec
}

// Manager controls one user's papio service. Its fields are the seams a test
// replaces; Current fills them for this process.
type Manager struct {
	GOOS string
	// Home is the user's home directory; ConfigDir is papio's own.
	Home      string
	ConfigDir string
	// UserConfigDir is where systemd looks for user units (XDG_CONFIG_HOME).
	UserConfigDir string
	UID           string
	Username      string
	// Run executes one service-manager command and returns its output.
	Run func(ctx context.Context, name string, args ...string) (string, error)

	// poll is the wait between checks that launchd has let go of a job.
	poll time.Duration
}

// Current returns the manager for the user running this process.
func Current() (*Manager, error) {
	switch runtime.GOOS {
	case "darwin", "linux", "windows":
	default:
		return nil, ErrUnsupported
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("find the home directory: %w", err)
	}
	account, err := user.Current()
	if err != nil {
		return nil, fmt.Errorf("find the current user: %w", err)
	}
	return &Manager{
		GOOS: runtime.GOOS, Home: home, ConfigDir: config.Dir(),
		UserConfigDir: os.Getenv("XDG_CONFIG_HOME"),
		UID:           account.Uid, Username: account.Username, Run: runCommand,
	}, nil
}

func runCommand(ctx context.Context, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, managerTimeout)
	defer cancel()
	// #nosec G204 -- name is one of this package's three constant tools, and
	// its arguments are constants, the user id or papio's own file paths.
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// Kind names the service in words a person can match to their system.
func (m *Manager) Kind() string {
	switch m.GOOS {
	case "darwin":
		return "launchd agent"
	case "windows":
		return "scheduled task"
	default:
		return "systemd user unit"
	}
}

// DefinitionPath is the file that defines the service.
func (m *Manager) DefinitionPath() string {
	switch m.GOOS {
	case "darwin":
		return filepath.Join(m.Home, "Library", "LaunchAgents", Label+".plist")
	case "windows":
		return filepath.Join(m.ConfigDir, "papio-daemon-task.xml")
	default:
		base := m.UserConfigDir
		if !filepath.IsAbs(base) {
			base = filepath.Join(m.Home, ".config")
		}
		return filepath.Join(base, "systemd", "user", systemdUnit)
	}
}

// StartCommand is the service manager's own command to start the service.
func (m *Manager) StartCommand() string {
	switch m.GOOS {
	case "darwin":
		return "launchctl kickstart " + m.launchdTarget()
	case "windows":
		return `schtasks /run /tn "` + m.taskName() + `"`
	default:
		return "systemctl --user start " + systemdUnit
	}
}

// Render returns the definition file for spec.
func (m *Manager) Render(spec Spec) ([]byte, error) {
	if err := spec.validate(); err != nil {
		return nil, err
	}
	switch m.GOOS {
	case "darwin":
		return renderLaunchd(spec)
	case "windows":
		return renderTask(spec, m.Username)
	default:
		return renderSystemd(spec)
	}
}

// validate refuses a value that no definition format can carry, or that would
// mean something else when the service manager starts the daemon from another
// directory.
func (s Spec) validate() error {
	for _, path := range []struct{ name, value string }{
		{"executable", s.Executable}, {"config path", s.ConfigPath}, {"data directory", s.DataDir},
		{"socket path", s.Socket}, {"log path", s.LogPath},
	} {
		if !filepath.IsAbs(path.value) {
			return fmt.Errorf("the service needs an absolute %s, not %q", path.name, path.value)
		}
		if hasControl(path.value) {
			return fmt.Errorf("the %s %q contains a control character", path.name, path.value)
		}
	}
	for _, env := range s.Env {
		if hasControl(env.Value) {
			return fmt.Errorf("the environment variable %s contains a control character", env.Name)
		}
	}
	return nil
}

func hasControl(value string) bool {
	return strings.ContainsFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

// record encodes spec for a comment. XML forbids "--" inside one, so hyphens
// are escaped; every JSON parser reads the escape back.
func (s Spec) record() (string, error) {
	data, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	return recordMarker + strings.ReplaceAll(string(data), "-", `\u002d`), nil
}

func parseRecord(definition string) (Spec, bool) {
	_, rest, found := strings.Cut(definition, recordMarker)
	if !found {
		return Spec{}, false
	}
	var spec Spec
	// Decode one value and ignore what follows it: the comment's end.
	if err := json.NewDecoder(strings.NewReader(rest)).Decode(&spec); err != nil {
		return Spec{}, false
	}
	return spec, true
}

// Check reports why this user's service manager cannot be used, before
// anything is changed.
func (m *Manager) Check(ctx context.Context) error {
	switch m.GOOS {
	case "darwin":
		if out, err := m.Run(ctx, "launchctl", "print", "gui/"+m.UID); err != nil {
			return commandError("launchd has no desktop session for this user; run this command in a terminal on the Mac itself, not over SSH", out, err)
		}
	case "windows":
		return nil
	default:
		if out, err := m.Run(ctx, "systemctl", "--user", "show-environment"); err != nil {
			return commandError("no systemd user session answers; without one, have your own service manager run 'papio daemon'", out, err)
		}
	}
	return nil
}

// Inspect reads what is installed. It asks the service manager only when a
// definition exists, so it costs nothing for a user without the service.
func (m *Manager) Inspect(ctx context.Context) (State, error) {
	spec, exists, err := m.read()
	if err != nil || !exists {
		return State{}, err
	}
	registered, err := m.registration(ctx, spec, true)
	return State{Installed: true, Registered: registered, Spec: spec}, err
}

func (m *Manager) read() (Spec, bool, error) {
	path := m.DefinitionPath()
	info, err := os.Lstat(path)
	if err == nil && !info.Mode().IsRegular() {
		return Spec{}, false, fmt.Errorf("%s %w", path, ErrForeignDefinition)
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Spec{}, false, nil
	}
	if err != nil {
		return Spec{}, false, err
	}
	text := string(data)
	if m.GOOS == "windows" {
		text = decodeUTF16(data)
	}
	// Byte equality keeps a definition the user edited out of papio's hands. A
	// change to a template must therefore also accept what the released template
	// rendered, or every installed service reads as foreign after an update.
	spec, ok := parseRecord(text)
	expected, err := m.Render(spec)
	if !ok || err != nil || !bytes.Equal(expected, data) {
		return Spec{}, false, fmt.Errorf("%s %w", path, ErrForeignDefinition)
	}
	return spec, true, nil
}

// Install stages the complete replacement before handing off a daemon. Keep
// the old definition until the new process has claimed the selected profile.
// Recovery must work even when the installer was interrupted.
func (m *Manager) Install(ctx context.Context, spec Spec, handoff, verify func() error) (err error) {
	old, exists, err := m.read()
	if err != nil {
		return err
	}
	registered, err := m.registration(ctx, old, exists)
	if err != nil {
		return err
	}
	definition, err := m.Render(spec)
	if err != nil {
		return err
	}
	path := m.DefinitionPath()
	if err := writeFile(path, definition); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	replacing := false
	defer func() {
		if err == nil {
			return
		}
		recovery := context.WithoutCancel(ctx)
		if replacing {
			if _, cleanup := m.Uninstall(recovery); cleanup != nil {
				err = errors.Join(err, fmt.Errorf("remove failed service: %w", cleanup))
				return
			}
		}
		if exists {
			previous, _ := m.Render(old)
			if restore := writeFile(path, previous); restore != nil {
				err = errors.Join(err, fmt.Errorf("restore service definition: %w", restore))
			} else if replacing && registered {
				err = errors.Join(err, m.start(recovery))
			}
		} else if !replacing {
			err = errors.Join(err, os.Remove(path))
		}
	}()
	if handoff != nil {
		if err := handoff(); err != nil {
			return err
		}
	}
	if registered {
		if err := m.unregister(ctx); err != nil {
			return err
		}
	}
	replacing = true
	if err := m.start(ctx); err != nil {
		return err
	}
	if verify != nil {
		return verify()
	}
	return nil
}

func (m *Manager) start(ctx context.Context) error {
	path := m.DefinitionPath()
	switch m.GOOS {
	case "darwin":
		// A job the user once disabled refuses to load until it is enabled.
		if out, err := m.Run(ctx, "launchctl", "enable", m.launchdTarget()); err != nil {
			return commandError("launchctl enable", out, err)
		}
		if out, err := m.Run(ctx, "launchctl", "bootstrap", "gui/"+m.UID, path); err != nil {
			return commandError("launchctl bootstrap", out, err)
		}
	case "windows":
		if out, err := m.Run(ctx, "schtasks", "/create", "/tn", m.taskName(), "/xml", path); err != nil {
			return commandError("schtasks /create", out, err)
		}
		if out, err := m.Run(ctx, "schtasks", "/run", "/tn", m.taskName()); err != nil {
			return commandError("schtasks /run", out, err)
		}
	default:
		for _, args := range [][]string{
			{"--user", "daemon-reload"},
			{"--user", "enable", systemdUnit},
			{"--user", "restart", systemdUnit},
		} {
			if out, err := m.Run(ctx, "systemctl", args...); err != nil {
				return commandError("systemctl "+strings.Join(args, " "), out, err)
			}
		}
	}
	return nil
}

// Uninstall stops the service, unregisters it and removes its definition. It
// reports false when there was nothing to remove. The definition goes last,
// so an uninstall that failed part way can be run again.
func (m *Manager) Uninstall(ctx context.Context) (bool, error) {
	spec, exists, err := m.read()
	if err != nil || !exists {
		return false, err
	}
	registered, err := m.registration(ctx, spec, true)
	if err != nil {
		return false, err
	}
	if registered || m.GOOS == "linux" {
		if err := m.unregister(ctx); err != nil {
			return false, err
		}
	}
	if err := os.Remove(m.DefinitionPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if m.GOOS == "linux" {
		// The unit is already stopped and disabled; a failed reload only
		// leaves systemd's memory of it until the next one.
		_, _ = m.Run(ctx, "systemctl", "--user", "daemon-reload")
	}
	return true, nil
}

func (m *Manager) launchdTarget() string { return "gui/" + m.UID + "/" + Label }

// taskName carries the user name because all users share one task folder.
func (m *Manager) taskName() string {
	name := m.Username
	if i := strings.LastIndexByte(name, '\\'); i >= 0 {
		name = name[i+1:]
	}
	return "papio daemon " + strings.Map(func(r rune) rune {
		if strings.ContainsRune(`\/:*?"<>|`, r) || r < 0x20 {
			return '_'
		}
		return r
	}, name)
}

// bootout unloads the launchd job when it is loaded, and returns once launchd
// has let go of it: bootout can return while the daemon still stops, and a
// bootstrap in that window fails.
func (m *Manager) bootout(ctx context.Context) error {
	out, bootoutErr := m.Run(ctx, "launchctl", "bootout", m.launchdTarget())
	poll := m.poll
	if poll <= 0 {
		poll = 200 * time.Millisecond
	}
	deadline := time.Now().Add(managerTimeout)
	for {
		loaded, err := m.registration(ctx, Spec{}, true)
		if err != nil || !loaded {
			return err
		}
		// "Operation now in progress" also exits non-zero, so an error is
		// final only when the job is still there at the deadline.
		if !time.Now().Before(deadline) {
			if bootoutErr == nil {
				bootoutErr = errors.New("the job is still loaded")
			}
			return commandError("launchctl bootout", out, bootoutErr)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

func commandError(what, output string, err error) error {
	if output == "" {
		return fmt.Errorf("%s: %w", what, err)
	}
	return fmt.Errorf("%s: %w: %s", what, err, output)
}

// writeFile replaces path whole. The mode is user-only: launchd ignores a
// plist that others can write, and no one else needs to read it.
func writeFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	staged, err := os.CreateTemp(dir, ".papio-service-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(staged.Name()) }()
	if _, err := staged.Write(data); err != nil {
		_ = staged.Close()
		return err
	}
	if err := staged.Close(); err != nil {
		return err
	}
	return os.Rename(staged.Name(), path)
}
