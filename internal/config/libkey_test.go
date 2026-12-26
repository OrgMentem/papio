// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package config

import (
	"testing"

	"papio/internal/credential"
)

func TestLibKeyKeyPrecedence(t *testing.T) {
	shared := Source{APIKey: "shared"}
	for _, test := range []struct {
		name string
		inst Institution
		want string
	}{
		{"profile key first", Institution{LibKeyAPIKey: "own"}, "own"},
		{"shared key otherwise", Institution{}, "shared"},
		{"an unresolved profile reference never borrows the shared key", Institution{LibKeyCredentialRef: "env:MISSING"}, ""},
	} {
		if got := LibKeyKeyFor(test.inst, shared); got != test.want {
			t.Errorf("%s: key = %q, want %q", test.name, got, test.want)
		}
	}
}

func TestLibKeyCredentialTargets(t *testing.T) {
	cfg := Default()
	cfg.AccessMode = ModeAssisted
	cfg.Browser.OpenURLBase = "https://resolver.example.edu/openurl"
	targets := func(c Config) map[string]credential.Binding {
		out := map[string]credential.Binding{}
		for _, binding := range c.CredentialBindings() {
			out[binding.Target] = binding
		}
		return out
	}
	if got := targets(cfg); got["sources.libkey"].Target == "" || got["browser.libkey"].Target != "" {
		t.Fatalf("targets without LibKey = %v, want only the shared key", got)
	}
	cfg.Browser.LibKeyMode, cfg.Browser.LibKeyLibraryID = LibKeyModeLink, 1234
	cfg.Browser.LibKeyAPIKey = "literal"
	cfg.Browser.Resolvers = map[string]Institution{"campus": {
		OpenURLBase: "https://campus.example.edu/openurl", LibKeyMode: LibKeyModeLink, LibKeyLibraryID: 7,
	}}
	if legacy := targets(cfg)["browser.libkey"].Legacy; legacy.Kind != credential.KindLibKey || legacy.APIKey != "literal" {
		t.Fatal("a literal profile key must be offered for migration")
	}
	next, err := cfg.WithCredentialReference("browser.libkey", "env:DEFAULT_LIBKEY")
	if err != nil {
		t.Fatal(err)
	}
	next, err = next.WithCredentialReference("browser.resolvers.campus.libkey", "env:CAMPUS_LIBKEY")
	if err != nil {
		t.Fatal(err)
	}
	if next.Browser.LibKeyCredentialRef != "env:DEFAULT_LIBKEY" || next.Browser.LibKeyAPIKey != "" ||
		next.Browser.Resolvers["campus"].LibKeyCredentialRef != "env:CAMPUS_LIBKEY" {
		t.Fatalf("bound references = %q and %q", next.Browser.LibKeyCredentialRef, next.Browser.Resolvers["campus"].LibKeyCredentialRef)
	}
	if cfg.Browser.LibKeyAPIKey != "literal" || cfg.Browser.Resolvers["campus"].LibKeyCredentialRef != "" {
		t.Fatal("binding a reference changed the original config")
	}
}
