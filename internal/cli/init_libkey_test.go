// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"papio/internal/config"
)

func TestInitTakesTheLibKeyKeyFromTheEnvironment(t *testing.T) {
	home := initHome(t)
	path := filepath.Join(home, ".config", "papio", "config.toml")
	deps := initTestDependencies(t, home)
	const key = "synthetic-libkey-key"
	load := func() config.Config {
		t.Helper()
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}

	t.Setenv(libKeyEnvironmentKey, key)
	if out, err := runInitForTest(t, path, deps, "--non-interactive", "--email", "reader@example.test", "--skip-browser"); err == nil || !strings.Contains(err.Error(), "library id") {
		t.Fatalf("a key without a library = %v\n%s", err, out)
	}
	t.Setenv(libKeyEnvironmentKey, key)
	out, err := runInitForTest(t, path, deps, "--non-interactive", "--email", "reader@example.test", "--skip-browser",
		"--openurl-base", "https://resolver.example.edu/openurl", "--libkey-library-id", "1234")
	if err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	if strings.Contains(out, key) {
		t.Fatal("init printed the key")
	}
	if _, present := os.LookupEnv(libKeyEnvironmentKey); present {
		t.Fatal("the key stayed in the environment for child processes")
	}
	if cfg := load(); cfg.Browser.LibKeyMode != config.LibKeyModeAPI || cfg.Sources[config.SourceLibKey].APIKey != key {
		t.Fatalf("mode = %q, key stored = %t", cfg.Browser.LibKeyMode, cfg.Sources[config.SourceLibKey].APIKey == key)
	}

	// A later init without the variable keeps the keyed lookup for a new id.
	if out, err := runInitForTest(t, path, deps, "--non-interactive", "--skip-browser", "--libkey-library-id", "99"); err != nil {
		t.Fatalf("rerun: %v\n%s", err, out)
	}
	if cfg := load(); cfg.Browser.LibKeyMode != config.LibKeyModeAPI || cfg.Browser.LibKeyLibraryID != 99 {
		t.Fatalf("rerun = %q/%d, want api/99", cfg.Browser.LibKeyMode, cfg.Browser.LibKeyLibraryID)
	}
	if out, err := runInitForTest(t, path, deps, "--non-interactive", "--skip-browser", "--libkey-library-id", ""); err != nil {
		t.Fatalf("clearing: %v\n%s", err, out)
	}
	if cfg := load(); cfg.Browser.LibKeyMode != "" || cfg.Browser.LibKeyLibraryID != 0 {
		t.Fatal("a blank id did not turn LibKey off")
	}
}
