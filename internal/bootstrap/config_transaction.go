// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package bootstrap

import (
	"encoding/json"
	"errors"

	"papio/internal/config"
	"papio/internal/notify"
	"papio/internal/runtimecredential"
)

// ErrConfigNotFile means this process was built without a configuration file
// or without the services a configuration change must reach.
var ErrConfigNotFile = errors.New("this process has no configuration file to manage")

// notifyRouting builds the notification policy and channels for cfg. The
// webhook endpoint always comes from the credentials resolved at startup.
func notifyRouting(cfg config.Notify, credentials *runtimecredential.Runtime) (notify.Routing, error) {
	policy, err := notify.ResolvePolicy(cfg)
	if err != nil {
		return notify.Routing{}, err
	}
	routing := notify.Routing{Policy: policy}
	if cfg.Enabled {
		routing.Desktop, _ = notify.NewPlatformSender()
	}
	if endpoint, bearer := credentials.Webhook(); endpoint != "" {
		sender := notify.NewWebhook(endpoint, bearer)
		sender.Format = cfg.EffectiveWebhookFormat()
		routing.Webhook = sender
	}
	return routing, nil
}

// RunningConfig returns the configuration this process acts on now.
func (s *System) RunningConfig() config.Config {
	if s.Live != nil {
		return s.Live.Config()
	}
	return s.Config
}

// ConfigChange reports one patch or reload.
type ConfigChange struct {
	// Revision is the file's revision after the call.
	Revision string
	// Published is true when the call wrote the file.
	Published bool
	// Unconfirmed is true when the new file is in place but its directory
	// entry could not be flushed to stable storage.
	Unconfirmed bool
	Backup      string
	// Changed lists the paths the patch changes in the file.
	Changed []string
	// Reloaded lists the paths whose new value the daemon adopted, or would
	// adopt for a validation. An earlier direct edit of the file is included.
	Reloaded []string
	// RestartPending lists the paths whose value in the file differs from the
	// one the daemon runs with until it restarts.
	RestartPending []string
}

func (s *System) openConfig() (*config.Edit, error) {
	if s == nil || s.Live == nil || s.Notify == nil || s.Credentials == nil || s.Config.Path == "" {
		return nil, ErrConfigNotFile
	}
	return config.OpenEdit(s.Config.Path)
}

// OpenConfig reads the current configuration file and compares it with the
// running configuration.
func (s *System) OpenConfig() (*config.Edit, ConfigChange, error) {
	edit, err := s.openConfig()
	if err != nil {
		return nil, ConfigChange{}, err
	}
	change := s.compareConfig(edit.Config())
	change.Revision = edit.Revision()
	return edit, change, nil
}

// compareConfig splits the difference between target and the running
// configuration into what can be adopted now and what needs a restart.
func (s *System) compareConfig(target config.Config) ConfigChange {
	running := s.RunningConfig()
	next := running.WithReloadable(target)
	return ConfigChange{
		Changed:        []string{},
		Reloaded:       config.ChangedFields(running, next),
		RestartPending: config.ChangedFields(next, target),
	}
}

// PatchConfig validates patch against the file at revision and, when publish
// is set, writes the file and then adopts its live fields. Every replacement
// service is built before the write, so a failure changes nothing.
func (s *System) PatchConfig(revision string, patch json.RawMessage, publish bool) (ConfigChange, error) {
	if s != nil {
		s.configMu.Lock()
		defer s.configMu.Unlock()
	}
	edit, err := s.openConfig()
	if err != nil {
		return ConfigChange{}, err
	}
	if edit.Revision() != revision {
		return ConfigChange{}, config.ErrConfigChanged
	}
	proposal, err := edit.Propose(patch)
	if err != nil {
		return ConfigChange{}, err
	}
	target := proposal.Config()
	change := s.compareConfig(target)
	change.Revision, change.Changed = revision, proposal.Changed()
	adopt, err := s.prepareConfig(target)
	if err != nil {
		return ConfigChange{}, err
	}
	// A patch that changes nothing leaves the file, its comments and the
	// daemon alone.
	if !publish || len(change.Changed) == 0 {
		return change, nil
	}
	change.Revision, change.Backup, err = proposal.Publish()
	if err != nil && !errors.Is(err, config.ErrPublicationUncertain) {
		return ConfigChange{}, err
	}
	change.Published, change.Unconfirmed = true, err != nil
	adopt()
	return change, nil
}

// ReloadConfig adopts the live fields of the configuration file as it is now.
func (s *System) ReloadConfig() (ConfigChange, error) {
	if s != nil {
		s.configMu.Lock()
		defer s.configMu.Unlock()
	}
	edit, change, err := s.OpenConfig()
	if err != nil {
		return ConfigChange{}, err
	}
	target := edit.Config()
	// A missing file, or one without an access mode, could not start a working
	// daemon. Keep the running settings instead of falling back to defaults.
	if _, err := target.RequireAccessMode(); err != nil {
		return ConfigChange{}, err
	}
	adopt, err := s.prepareConfig(target)
	if err != nil {
		return ConfigChange{}, err
	}
	adopt()
	return change, nil
}

// prepareConfig builds everything target's live fields need and returns the
// step that puts them in force, which cannot fail.
func (s *System) prepareConfig(target config.Config) (adopt func(), err error) {
	next := s.RunningConfig().WithReloadable(target)
	routing, err := notifyRouting(next.Notify, s.Credentials)
	if err != nil {
		return nil, err
	}
	return func() {
		s.Notify.SetRouting(routing)
		s.Live.Set(next)
	}, nil
}
