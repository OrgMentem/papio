// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"papio/internal/config"
	"papio/internal/daemon"
	"papio/internal/doctor"
	"papio/internal/ipc"
	"papio/internal/service"
)

// How long an install waits for the service's daemon to answer, and for the
// macOS consent prompt that opening the adoption root can raise. Variables so
// a test does not wait them out.
var (
	serviceStartWait   = 15 * time.Second
	serviceStartPoll   = 50 * time.Millisecond
	adoptionAccessWait = time.Minute
)

// superviseRetry is the shortest time between two starts of a failing daemon
// under 'papio daemon supervise'; launchd and systemd get the same bound.
const superviseRetry = 10 * time.Second

func (o *options) currentService() (*service.Manager, error) {
	if o.serviceManager != nil {
		return o.serviceManager()
	}
	return service.Current()
}

// serviceInstallResult is the --json payload of a successful install.
type serviceInstallResult struct {
	Installed      bool   `json:"installed"`
	Kind           string `json:"kind"`
	DefinitionPath string `json:"definition_path"`
	Executable     string `json:"executable"`
	ConfigPath     string `json:"config_path"`
	DataDir        string `json:"data_dir"`
	LogPath        string `json:"log_path"`
	// Daemon is "running" or "starting" during store work.
	Daemon string `json:"daemon"`
	PID    int    `json:"pid,omitempty"`
	// ReplacedConfigPath is the profile an earlier service served, when this
	// install moved the service to another one.
	ReplacedConfigPath string   `json:"replaced_config_path,omitempty"`
	Warnings           []string `json:"warnings"`
}

func (r serviceInstallResult) summary() string {
	switch r.Daemon {
	case "running":
		return fmt.Sprintf("the daemon is running (pid %d) and starts again when you sign in", r.PID)
	default:
		return "the daemon is still starting; check it with 'papio daemon status'"
	}
}

func newDaemonInstallCommand(opt *options, socket *string) *cobra.Command {
	var uninstall bool
	command := &cobra.Command{
		Use:   "install",
		Short: "Run the daemon as a background service that starts when you sign in",
		Long: "Register the daemon with your own service manager and start it: a launchd agent on macOS, a systemd user unit on Linux, a logon task on Windows. " +
			"The service starts the daemon when you sign in and restarts it after a crash, so watches, retries and alerts run with no browser or terminal open. It needs no administrator rights. " +
			"The service runs the papio binary you invoked with the current --config. There is one service for each user: installing it again updates it, restarts the daemon under it, and moves it to the current --config. " +
			"Use an absolute data_dir. If installation fails, papio restores the previous service or restarts the previous daemon. --uninstall stops the service and removes it; papio commands and the browser then start the daemon when they need it.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			manager, err := opt.currentService()
			if err != nil {
				return err
			}
			if uninstall {
				return uninstallService(cmd.Context(), opt, manager)
			}
			cfg, err := opt.loadConfig()
			if err != nil {
				return err
			}
			result, err := installService(cmd.Context(), opt, manager, cfg, *socket)
			if err != nil {
				return err
			}
			text := fmt.Sprintf("Installed the %s %s\n%s", result.Kind, result.DefinitionPath, result.summary())
			if result.ReplacedConfigPath != "" {
				text += "\nit replaces the service for " + result.ReplacedConfigPath
			}
			for _, warning := range result.Warnings {
				text += "\nnote: " + warning
			}
			return opt.printResult(result, "%s", text)
		},
	}
	command.Flags().BoolVar(&uninstall, "uninstall", false, "stop the service and remove it")
	return command
}

// installService registers the service for cfg and waits for its daemon.
func installService(ctx context.Context, opt *options, manager *service.Manager, cfg config.Config, socket string) (serviceInstallResult, error) {
	spec, err := serviceSpec(cfg, socket)
	if err != nil {
		return serviceInstallResult{}, err
	}
	if _, err := manager.Render(spec); err != nil {
		return serviceInstallResult{}, err
	}
	previous, err := manager.Inspect(ctx)
	if err != nil {
		return serviceInstallResult{}, err
	}
	if err := manager.Check(ctx); err != nil {
		return serviceInstallResult{}, err
	}
	result := serviceInstallResult{
		Installed: true, Kind: manager.Kind(), DefinitionPath: manager.DefinitionPath(),
		Executable: spec.Executable, ConfigPath: spec.ConfigPath, DataDir: spec.DataDir, LogPath: spec.LogPath,
		Warnings: []string{},
	}
	if previous.Installed && previous.Spec.ConfigPath != spec.ConfigPath {
		result.ReplacedConfigPath = previous.Spec.ConfigPath
	}
	if err := openAdoptionRoot(ctx, cfg.EffectiveAdoptionRoot()); err != nil {
		result.Warnings = append(result.Warnings, fmt.Sprintf("could not open %s: %v. Browser downloads cannot be adopted until it is readable%s", cfg.EffectiveAdoptionRoot(), err, adoptionRootGrantHint()))
	} else if manager.GOOS == "darwin" {
		result.Warnings = append(result.Warnings, "macOS can ask once more to let papio itself open your Downloads folder; allow it, or browser downloads are not adopted")
	}
	if names := environmentCredentials(cfg); len(names) > 0 && manager.GOOS != "windows" {
		result.Warnings = append(result.Warnings, "the service does not see variables from your shell, so these credentials are missing in it: "+strings.Join(names, ", ")+". Store them with 'papio config credentials set', or set them in your service manager's environment")
	}
	if manager.GOOS == "linux" {
		if _, err := os.Stat(filepath.Join("/var/lib/systemd/linger", filepath.Base(manager.Username))); err != nil {
			result.Warnings = append(result.Warnings, "the daemon stops when you sign out; to keep it running, run 'loginctl enable-linger'")
		}
	}
	// The service manager opens the log itself and would make it readable for
	// everyone.
	if err := createPrivateLog(spec.LogPath); err != nil {
		return serviceInstallResult{}, err
	}
	unlock, err := daemon.LockHandoff(ctx, spec.Socket)
	if err != nil {
		return serviceInstallResult{}, err
	}
	current, held := daemon.ReadInstance(spec.DataDir)
	stopped := false
	previousLive := false
	if previous.Registered {
		instance, live := daemon.ReadInstance(previous.Spec.DataDir)
		previousLive = live && instance.Supervised && instance.Socket == previous.Spec.Socket
		if previousLive && instance.Phase != daemon.PhaseRunning {
			unlock()
			return serviceInstallResult{}, fmt.Errorf("daemon %d is %s; run 'papio daemon install' again when it finishes", instance.PID, instance.Activity())
		}
	}
	handoff := func() error {
		if !held {
			if conn, err := ipc.Dial(ctx, spec.Socket); err == nil {
				_ = conn.Close()
				return fmt.Errorf("cannot verify that %s serves %s", spec.Socket, spec.DataDir)
			}
			return ctx.Err()
		}
		if current.Phase != daemon.PhaseRunning {
			return fmt.Errorf("daemon %d is %s; run 'papio daemon install' again when it finishes", current.PID, current.Activity())
		}
		if current.Socket != spec.Socket {
			return fmt.Errorf("daemon %d serves %s, not %s", current.PID, current.Socket, spec.Socket)
		}
		if current.Supervised {
			if !previous.Registered || previous.Spec.DataDir != spec.DataDir || previous.Spec.Socket != spec.Socket {
				return fmt.Errorf("daemon %d belongs to another service", current.PID)
			}
			// launchd and systemd drain their own process on unregister.
			if manager.GOOS != "windows" {
				return nil
			}
		}
		stopped = !current.Supervised
		return daemon.StopInstance(ctx, spec.DataDir, spec.Socket, current)
	}
	verify := func() error {
		status, live := awaitServiceDaemon(ctx, spec)
		if err := ctx.Err(); err != nil {
			return err
		}
		if !live || status.Socket != spec.Socket || !status.Supervised || status.Phase == daemon.PhaseStarting || status.Phase == daemon.PhaseStopping {
			return fmt.Errorf("the %s did not start its daemon on %s; see %s", result.Kind, spec.Socket, spec.LogPath)
		}
		result.Daemon = "starting"
		if status.Phase == daemon.PhaseRunning {
			result.Daemon = "running"
		}
		result.PID = status.PID
		return nil
	}
	err = manager.Install(ctx, spec, handoff, verify)
	recovery := context.WithoutCancel(ctx)
	var fallback bool
	if err != nil && previousLive {
		// The manager can fail twice, including when it reloads the old
		// definition. Restore availability even if supervision is down.
		status, live := awaitServiceDaemon(recovery, previous.Spec)
		fallback = !live || status.Phase == daemon.PhaseStopping
	}
	unlock()
	if fallback {
		err = errors.Join(err, restoreDaemon(recovery, opt, previous.Spec))
	}
	if err != nil && stopped {
		err = errors.Join(err, restoreDaemon(recovery, opt, spec))
	}
	return result, err
}

func restoreDaemon(ctx context.Context, opt *options, spec service.Spec) error {
	starter := opt.autostarter(spec.Socket)
	starter.DataDir, starter.LogPath = spec.DataDir, spec.LogPath
	starter.Args = []string{"--config", spec.ConfigPath, "daemon", "--socket", spec.Socket}
	if err := starter.Ensure(ctx); err != nil {
		return fmt.Errorf("restore previous daemon: %w", err)
	}
	return nil
}

// serviceSpec describes the daemon the service runs for cfg. The service
// manager starts it from another directory, so every path is absolute.
func serviceSpec(cfg config.Config, socket string) (service.Spec, error) {
	if !filepath.IsAbs(cfg.DataDir) {
		return service.Spec{}, fmt.Errorf("set data_dir in %s to an absolute path before installing the service", cfg.Path)
	}
	executable, err := invocationPath()
	if err != nil {
		return service.Spec{}, err
	}
	if socket == "" {
		socket = filepath.Join(cfg.DataDir, "papio.sock")
	}
	configPath := cfg.Path
	if configPath == "" {
		configPath = defaultConfigPath()
	}
	spec := service.Spec{Executable: executable, ConfigPath: configPath, DataDir: cfg.DataDir, Socket: socket}
	for _, path := range []*string{&spec.ConfigPath, &spec.DataDir, &spec.Socket} {
		if *path, err = filepath.Abs(*path); err != nil {
			return service.Spec{}, err
		}
	}
	spec.LogPath = filepath.Join(spec.DataDir, "daemon.log")
	if runtime.GOOS != "windows" {
		spec.Env = serviceEnvironment(os.Getenv)
	}
	return spec, nil
}

// serviceEnvironment copies the variables the daemon needs and a service
// manager does not provide: PATH, so a zotio or hook command found from the
// terminal is found by the service too, and the ones that move papio's config
// and downloads directories. Nothing else is copied, because the definition is
// a plain file and other variables can hold secrets. A Windows task gets the
// user's whole environment already.
func serviceEnvironment(getenv func(string) string) []service.EnvVar {
	var env []service.EnvVar
	var dirs []string
	for _, dir := range filepath.SplitList(getenv("PATH")) {
		if filepath.IsAbs(dir) && !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	if len(dirs) > 0 {
		env = append(env, service.EnvVar{Name: "PATH", Value: strings.Join(dirs, string(filepath.ListSeparator))})
	}
	for _, name := range []string{"PAPIO_CONFIG_DIR", "XDG_CONFIG_HOME", "XDG_DOWNLOAD_DIR"} {
		if value := getenv(name); filepath.IsAbs(value) {
			env = append(env, service.EnvVar{Name: name, Value: value})
		}
	}
	return env
}

// invocationPath is the path this binary was started by. os.Executable
// resolves symlinks on Linux, and a package manager's stable launcher then
// becomes a versioned path that the next upgrade deletes; see
// installNativeHost.
func invocationPath() (string, error) {
	executable, err := os.Executable()
	if err != nil {
		return "", err
	}
	invoked, err := exec.LookPath(os.Args[0])
	if err != nil {
		return executable, nil
	}
	if invoked, err = filepath.Abs(invoked); err != nil {
		return executable, nil
	}
	running, err := os.Stat(executable)
	if err != nil {
		return executable, nil
	}
	// #nosec G703 -- argv[0], only compared with the file this process runs.
	if found, err := os.Stat(invoked); err != nil || !os.SameFile(running, found) {
		return executable, nil
	}
	return invoked, nil
}

// environmentCredentials names the variables that hold this profile's
// credentials.
func environmentCredentials(cfg config.Config) []string {
	refs := []string{cfg.Notify.WebhookCredentialRef}
	for _, source := range cfg.Sources {
		refs = append(refs, source.CredentialRef)
	}
	if cfg.Browser.DocumentDelivery != nil {
		refs = append(refs, cfg.Browser.DocumentDelivery.CredentialRef)
	}
	for _, resolver := range cfg.Browser.Resolvers {
		if resolver.DocumentDelivery != nil {
			refs = append(refs, resolver.DocumentDelivery.CredentialRef)
		}
	}
	var names []string
	if cfg.Agent != nil {
		refs = append(refs, cfg.Agent.CredentialRef)
		if cfg.Agent.CredentialRef == "" && os.Getenv("PAPIO_TYPESAFE_API_KEY") != "" {
			names = append(names, "PAPIO_TYPESAFE_API_KEY")
		}
	}
	for _, ref := range refs {
		if name, ok := strings.CutPrefix(ref, "env:"); ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// openAdoptionRoot creates and reads the browser adoption root while a person
// is present. On macOS that is what raises the Downloads consent prompt; the
// call blocks until it is answered, so it is bounded.
func openAdoptionRoot(ctx context.Context, root string) error {
	done := make(chan error, 1)
	go func() {
		err := os.MkdirAll(root, 0o700)
		if err == nil {
			_, err = os.ReadDir(root)
		}
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(adoptionAccessWait):
		return errors.New("no answer from the file system")
	}
}

func createPrivateLog(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create the data directory: %w", err)
	}
	// #nosec G304 -- the daemon log in papio's own data directory.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("create the daemon log: %w", err)
	}
	return file.Close()
}

// A deploy must not let the next CLI command steal service ownership or
// move an installation belonging to a different profile.
func restartDeployedService(ctx context.Context, opt *options, socket string) (bool, error) {
	manager, err := opt.currentService()
	if err != nil {
		return false, err
	}
	state, err := manager.Inspect(ctx)
	if err != nil || !state.Installed {
		return false, err
	}
	cfg, err := opt.loadConfig()
	if err != nil {
		return false, err
	}
	spec, err := serviceSpec(cfg, socket)
	if err != nil {
		return false, err
	}
	if state.Spec.DataDir != spec.DataDir && state.Spec.Socket != spec.Socket {
		return false, nil
	}
	if state.Spec.ConfigPath != spec.ConfigPath || state.Spec.Socket != spec.Socket || state.Spec.DataDir != spec.DataDir {
		return false, fmt.Errorf("installed service uses %s on %s; deploy with that profile", state.Spec.ConfigPath, state.Spec.Socket)
	}
	_, err = installService(ctx, opt, manager, cfg, socket)
	return true, err
}

// awaitServiceDaemon waits until a daemon serves spec's data directory. It
// returns the last status seen, and false when no daemon holds the directory.
func awaitServiceDaemon(ctx context.Context, spec service.Spec) (daemon.Status, bool) {
	deadline := time.Now().Add(serviceStartWait)
	for {
		status, held := daemon.ReadInstance(spec.DataDir)
		if held && status.Phase == daemon.PhaseRunning || !time.Now().Before(deadline) || ctx.Err() != nil {
			return status, held
		}
		time.Sleep(serviceStartPoll)
	}
}

func uninstallService(ctx context.Context, opt *options, manager *service.Manager) error {
	state, err := manager.Inspect(ctx)
	if err != nil {
		return err
	}
	if state.Registered && manager.GOOS == "windows" {
		if status, held := daemon.ReadInstance(state.Spec.DataDir); held && status.Supervised && status.Socket == state.Spec.Socket {
			if err := daemon.StopInstance(ctx, state.Spec.DataDir, state.Spec.Socket, status); err != nil {
				return err
			}
		}
	}
	removed, err := manager.Uninstall(ctx)
	if err != nil {
		return err
	}
	prose := "No background service is installed"
	if removed {
		prose = fmt.Sprintf("Removed the %s %s. papio commands and the browser start the daemon when they need it", manager.Kind(), manager.DefinitionPath())
	}
	return opt.printResult(map[string]any{"installed": false, "removed": removed, "kind": manager.Kind(), "definition_path": manager.DefinitionPath()}, "%s", prose)
}

// newDaemonSuperviseCommand is what the Windows logon task runs. It is hidden:
// nobody needs to type it.
func newDaemonSuperviseCommand(opt *options, socket, serviceData *string) *cobra.Command {
	return &cobra.Command{
		Use:    "supervise",
		Short:  "Run the daemon and restart it when it fails",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := opt.loadConfig()
			if err != nil {
				return err
			}
			executable, err := os.Executable()
			if err != nil {
				return err
			}
			if filepath.Clean(cfg.DataDir) != *serviceData {
				return fmt.Errorf("data_dir in %s no longer matches %s; run 'papio daemon install' again", cfg.Path, *serviceData)
			}
			logPath := filepath.Join(cfg.DataDir, "daemon.log")
			if err := createPrivateLog(logPath); err != nil {
				return err
			}
			args := []string{"--config", cfg.Path, "daemon", "--supervised", "--service-data", *serviceData}
			if *socket != "" {
				args = append(args, "--socket", *socket)
			}
			hideConsole()
			daemon.Supervise(cmd.Context(), func(context.Context) error {
				return runSupervisedDaemon(executable, args, logPath)
			}, superviseRetry, func(err error) { appendLog(logPath, err) })
			return nil
		},
	}
}

func runSupervisedDaemon(executable string, args []string, logPath string) error {
	// #nosec G304 -- the daemon log in papio's own data directory.
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer logFile.Close()
	// #nosec G204 -- papio's own executable with fixed arguments.
	command := exec.Command(executable, args...)
	command.Stdout, command.Stderr = logFile, logFile
	configureSupervisedDaemon(command)
	return command.Run()
}

func appendLog(logPath string, failure error) {
	// #nosec G304 -- the daemon log in papio's own data directory.
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer logFile.Close()
	_, _ = fmt.Fprintf(logFile, "%s papio: the daemon ended (%v); starting it again\n", time.Now().UTC().Format(time.RFC3339), failure)
}

// yieldToRunningDaemon ends a daemon that found another one in place. A
// service manager restarts a daemon that fails, so under one this is success:
// the other daemon does the work, and a failure would repeat until it exits.
func yieldToRunningDaemon(opt *options, supervised bool, reason error) error {
	if !supervised {
		return reason
	}
	if opt.errOut != nil {
		_, _ = fmt.Fprintf(opt.errOut, "papio: %v; the service leaves the work to it\n", reason)
	}
	return nil
}

// supervisedDaemon reports whether the daemon on socket runs under the
// service.
func supervisedDaemon(opt *options, socket string) bool {
	cfg, err := opt.loadConfig()
	if err != nil {
		return false
	}
	status, held := daemon.ReadInstance(cfg.DataDir)
	return held && status.Supervised && status.Socket == socket
}

// noteServiceStopped tells a person who stopped the service's daemon that the
// service is still installed. The service does not restart a daemon that was
// asked to stop, so the stop holds.
func noteServiceStopped(opt *options) {
	if opt.errOut == nil {
		return
	}
	start := ""
	if manager, err := opt.currentService(); err == nil {
		start = " (or '" + manager.StartCommand() + "')"
	}
	_, _ = fmt.Fprintf(opt.errOut, "papio: the background service is still installed and starts the daemon at your next sign-in. To start it now, run 'papio%[1]s daemon install'%[2]s. To remove it, run 'papio%[1]s daemon install --uninstall'\n", opt.configFlag(), start)
}

// probeDaemonService reads the service's state for doctor.
func probeDaemonService(ctx context.Context, opt *options, cfg config.Config) (doctor.DaemonServiceStatus, error) {
	manager, err := opt.currentService()
	if err != nil {
		return doctor.DaemonServiceStatus{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	state, err := manager.Inspect(ctx)
	if err != nil {
		return doctor.DaemonServiceStatus{}, err
	}
	status := doctor.DaemonServiceStatus{
		Kind: manager.Kind(), Installed: state.Installed, Registered: state.Registered,
		ConfigPath: state.Spec.ConfigPath, DataDir: state.Spec.DataDir, Executable: state.Spec.Executable,
	}
	if state.Installed {
		_, statErr := os.Stat(state.Spec.Executable)
		status.ExecutableExists = statErr == nil
		instance, held := daemon.ReadInstance(state.Spec.DataDir)
		status.DaemonRunning, status.DaemonSupervised = held, held && instance.Supervised
	}
	return status, nil
}

func installInitService(ctx context.Context, opt *options, cfg config.Config) (string, error) {
	manager, err := opt.currentService()
	if err != nil {
		return "", err
	}
	result, err := installService(ctx, opt, manager, cfg, "")
	if err != nil {
		return "", err
	}
	return strings.Join(append([]string{result.Kind + " installed; " + result.summary()}, result.Warnings...), "; "), nil
}
