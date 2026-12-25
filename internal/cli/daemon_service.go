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
	// Daemon is "running", "running_outside_service" when another command
	// started a daemon first, or "starting" when it is not serving yet.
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
	case "running_outside_service":
		return fmt.Sprintf("another papio process started the daemon first (pid %d); the service takes over at your next sign-in", r.PID)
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
			"A running daemon is stopped first. --uninstall stops the service and removes it; papio commands and the browser then start the daemon when they need it.",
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
	// Everything that can refuse the install comes before the running daemon
	// is stopped.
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
	if err := stopDaemonForService(ctx, opt, cfg, spec.Socket); err != nil {
		return serviceInstallResult{}, err
	}
	if err := manager.Install(ctx, spec); err != nil {
		return serviceInstallResult{}, err
	}
	status, held := awaitServiceDaemon(ctx, spec)
	if err := ctx.Err(); err != nil {
		return serviceInstallResult{}, err
	}
	switch {
	case !held:
		return serviceInstallResult{}, fmt.Errorf("the %s is installed, but its daemon did not start within %s; see %s, or remove the service with 'papio daemon install --uninstall'", result.Kind, serviceStartWait, spec.LogPath)
	case status.Phase != daemon.PhaseRunning:
		result.Daemon = "starting"
	case status.Supervised:
		result.Daemon = "running"
	default:
		result.Daemon = "running_outside_service"
	}
	result.PID = status.PID
	return result, nil
}

// serviceSpec describes the daemon the service runs for cfg. The service
// manager starts it from another directory, so every path is absolute.
func serviceSpec(cfg config.Config, socket string) (service.Spec, error) {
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

// stopDaemonForService stops the daemon that serves cfg's data directory, so
// the service's own daemon can claim it. No daemon is success.
func stopDaemonForService(ctx context.Context, opt *options, cfg config.Config, socket string) error {
	shutdown := func(ctx context.Context) error {
		var result map[string]bool
		return opt.socketCall(ctx, socket, "daemon.shutdown", struct{}{}, &result)
	}
	err := daemon.StopDaemon(ctx, socket, shutdown, func(pid int) {
		if opt.errOut != nil {
			_, _ = fmt.Fprintf(opt.errOut, "papio: waiting for the daemon (pid %d) to finish stopping\n", pid)
		}
	})
	if err == nil {
		return nil
	}
	down, unreachable := daemonDownState(opt, socket, err)
	switch {
	case !unreachable:
		return fmt.Errorf("stop the running daemon: %w", err)
	case down.held:
		return fmt.Errorf("%w; run 'papio daemon install' again when it finishes", down)
	case down.elsewhere:
		return fmt.Errorf("a daemon (pid %d) holds %s and serves %s; stop it with 'papio daemon stop --socket %s'", down.status.PID, cfg.DataDir, down.status.Socket, down.status.Socket)
	}
	return nil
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
	if state.Installed {
		// Ask the daemon itself first: Windows can only kill it. The service
		// manager stops a daemon that does not answer, so a failure is not
		// final here.
		if status, held := daemon.ReadInstance(state.Spec.DataDir); held && status.Supervised && status.Socket == state.Spec.Socket {
			_ = stopDaemonForService(ctx, opt, config.Config{DataDir: state.Spec.DataDir}, state.Spec.Socket)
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
func newDaemonSuperviseCommand(opt *options, socket *string) *cobra.Command {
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
			logPath := filepath.Join(cfg.DataDir, "daemon.log")
			if err := createPrivateLog(logPath); err != nil {
				return err
			}
			args := []string{"--config", cfg.Path, "daemon", "--supervised"}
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

// offerInitService reports whether init should ask about the service: not
// where it cannot work, and not again once it is installed.
func offerInitService(ctx context.Context, opt *options) bool {
	manager, err := opt.currentService()
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	state, err := manager.Inspect(ctx)
	return err == nil && !state.Installed && manager.Check(ctx) == nil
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
