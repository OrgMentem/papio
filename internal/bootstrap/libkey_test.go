// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package bootstrap

import (
	"testing"

	"papio/internal/config"
)

// The institution-router role has one constructor, and it runs only when a
// profile asks for the lookup: an enabled source alone sends nothing.
func TestLibKeyRouterMatchesCatalogRole(t *testing.T) {
	names := config.SourcesInRole(config.RoleInstitutionRouter)
	if len(names) != 1 || names[0] != config.SourceLibKey {
		t.Fatalf("institution-router role = %v, want libkey", names)
	}
	keyed := func() config.Config {
		cfg := allSourcesEnabled(t)
		cfg.Browser.OpenURLBase = "https://resolver.example.edu/openurl"
		cfg.Browser.LibKeyMode, cfg.Browser.LibKeyLibraryID = config.LibKeyModeAPI, 1234
		source := cfg.Sources[config.SourceLibKey]
		source.APIKey = "synthetic-key"
		cfg.Sources[config.SourceLibKey] = source
		return cfg
	}
	if system := newSystemForRoles(t, keyed()); system.App.LibKey == nil || system.App.IntegrityNotices == nil {
		t.Fatal("api mode built no lookup or no notice sink")
	}
	link := keyed()
	link.Browser.LibKeyMode = config.LibKeyModeLink
	if system := newSystemForRoles(t, link); system.App.LibKey != nil {
		t.Fatal("link mode built the lookup")
	}
	disabled := keyed()
	source := disabled.Sources[config.SourceLibKey]
	source.Enabled = false
	disabled.Sources[config.SourceLibKey] = source
	if system := newSystemForRoles(t, disabled); system.App.LibKey != nil {
		t.Fatal("a disabled source built the lookup")
	}
}
