// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package doctor

import (
	"context"

	"papio/internal/config"
)

// DaemonServiceStatus is what doctor needs to know about the background
// service that 'papio daemon install' registers.
type DaemonServiceStatus struct {
	// Kind names the service, for example "launchd agent".
	Kind string
	// Installed reports that papio's service definition exists, and
	// Registered that the service manager will start it at sign-in.
	Installed  bool
	Registered bool
	// ConfigPath and DataDir are the profile the service serves.
	ConfigPath string
	DataDir    string
	// Executable is the program the service starts, and ExecutableExists
	// whether it is still there.
	Executable       string
	ExecutableExists bool
	// DaemonRunning reports a live daemon for this profile, and
	// DaemonSupervised that the service started it.
	DaemonRunning    bool
	DaemonSupervised bool
}

// runDaemonServiceCheck reports the optional background service. It never
// fails the report: papio works without the service, because commands and the
// browser start the daemon when they need it.
func runDaemonServiceCheck(ctx context.Context, cfg config.Config, deps IntegrationDependencies, add func(string, string, string, string)) {
	const name, reinstall = "daemon_service", "run 'papio daemon install'"
	if deps.DaemonService == nil {
		return
	}
	status, err := deps.DaemonService(ctx, cfg)
	switch {
	case err != nil:
		add(name, Skip, "not checked: "+err.Error(), "")
	case !status.Installed:
		add(name, Skip, "not installed (optional: 'papio daemon install' keeps watches and retries running after a restart)", "")
	case status.DataDir != cfg.DataDir:
		add(name, Skip, "the installed "+status.Kind+" serves another profile ("+status.ConfigPath+")", "")
	case !status.ExecutableExists:
		add(name, Warn, "the installed "+status.Kind+" starts "+status.Executable+", which does not exist", reinstall)
	case !status.Registered:
		add(name, Warn, "the "+status.Kind+" is defined but not registered, so the daemon does not start at sign-in", reinstall)
	case status.DaemonRunning && !status.DaemonSupervised:
		add(name, Pass, status.Kind+" installed; it starts at the next sign-in, and the running daemon was started outside it", "to put the daemon under the service now, "+reinstall)
	case status.DaemonRunning:
		add(name, Pass, "running as a "+status.Kind, "")
	default:
		add(name, Pass, status.Kind+" installed; no daemon is running now", "")
	}
}
