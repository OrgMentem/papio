// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package config

import (
	"fmt"
	"maps"
	"slices"

	toml "github.com/pelletier/go-toml/v2"
)

// Reasons a setting is absent from a portable config.
const (
	// PortableRemovedSecret marks a literal credential.
	PortableRemovedSecret = "secret"
	// PortableLibKeyLink marks an API profile that lost its key in the export.
	PortableLibKeyLink = "libkey_link"
	// PortableRemovedCommand marks a command line, which can carry a token in
	// its arguments and which another computer would execute.
	PortableRemovedCommand = "command"
)

// RemovedSetting names one setting Portable removed. It never carries the
// removed value.
type RemovedSetting struct {
	Setting string `json:"setting"`
	Reason  string `json:"reason"`
}

// Portable returns a copy of c without literal credentials, for a file that
// leaves this computer. Credential references stay: they name a record and
// hold no secret. Command lines are free text that can embed a token, so they
// are removed too unless keepCommands is set. The second result names every
// removed setting, sorted.
func (c Config) Portable(keepCommands bool) (Config, []RemovedSetting) {
	out := c.clone()
	removed := []RemovedSetting{}
	drop := func(setting string, fields ...*string) {
		found := false
		for _, field := range fields {
			found = found || *field != ""
			*field = ""
		}
		if found {
			removed = append(removed, RemovedSetting{setting, PortableRemovedSecret})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(out.Sources)) {
		s := out.Sources[name]
		drop("sources."+name, &s.APIKey, &s.ClientID, &s.ClientSecret)
		out.Sources[name] = s
	}
	// The webhook endpoint is itself a credential: its path or query can hold
	// a token (see CredentialBindings).
	drop("notify.webhook", &out.Notify.WebhookURL, &out.Notify.WebhookSecret)
	if dd := out.Browser.DocumentDelivery; dd != nil {
		drop("browser.document_delivery", &dd.APIKey)
	}
	// A removed override must never switch an institution to the shared
	// identity. Keep API mode only when its original reference survives.
	shared := out.Sources[SourceLibKey]
	stripLibKey := func(profile string, mode, key *string, ref string) {
		target := LibKeyCredentialTarget(profile)
		if *mode == LibKeyModeAPI && ref == "" && (*key != "" || shared.CredentialRef == "") {
			*mode = LibKeyModeLink
			removed = append(removed, RemovedSetting{target + "_mode", PortableLibKeyLink})
		}
		drop(target, key)
	}
	stripLibKey("", &out.Browser.LibKeyMode, &out.Browser.LibKeyAPIKey, out.Browser.LibKeyCredentialRef)
	for name, inst := range out.Browser.Resolvers {
		stripLibKey(name, &inst.LibKeyMode, &inst.LibKeyAPIKey, inst.LibKeyCredentialRef)
		out.Browser.Resolvers[name] = inst
		if dd := inst.DocumentDelivery; dd != nil {
			drop("browser.resolvers."+name+".document_delivery", &dd.APIKey)
		}
	}
	if !keepCommands {
		command := func(setting string) {
			removed = append(removed, RemovedSetting{setting, PortableRemovedCommand})
		}
		if out.Hooks.OnReady != "" {
			out.Hooks.OnReady = ""
			command("hooks.on_ready")
		}
		if out.Agent != nil && out.Agent.Backend == AgentBackendCommand {
			// The other keys of the section mean nothing without the command,
			// and validation refuses the backend without one.
			out.Agent = nil
			command("agent.command")
		}
		out.Library.Sources = slices.DeleteFunc(out.Library.Sources, func(s LibrarySource) bool {
			if s.Kind != LibraryKindCommand {
				return false
			}
			command("library.sources." + s.Name)
			return true
		})
	}
	slices.SortFunc(removed, func(a, b RemovedSetting) int {
		switch {
		case a.Setting < b.Setting:
			return -1
		case a.Setting > b.Setting:
			return 1
		}
		return 0
	})
	return out, removed
}

// Encode validates c and renders it as the TOML that Save would write.
func (c Config) Encode() ([]byte, error) {
	c = c.clone()
	if _, err := c.RequireAccessMode(); err != nil {
		return nil, err
	}
	if err := c.validate(); err != nil {
		return nil, err
	}
	data, err := toml.Marshal(c)
	if err != nil {
		return nil, fmt.Errorf("encoding config: %w", err)
	}
	return data, nil
}

// ExpandHome resolves a leading "~/" the way config loading does.
func ExpandHome(p string) string { return expandHome(p) }
