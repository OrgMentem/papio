// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"papio/internal/config"
	"papio/internal/resolvers/libkey"
)

func TestInitLibKeyNeverReadsSecretsFromOrdinaryPrompts(t *testing.T) {
	const secret = "synthetic-secret"
	in := strings.NewReader(secret + "\n")
	if key, err := readInitLibKey(in, io.Discard, "profile"); err != nil || key != "" || in.Len() != len(secret)+1 {
		t.Fatal("a nonterminal supplied a key or lost the next answer")
	}
	home := initHome(t)
	path := filepath.Join(home, "config.toml")
	deps := initTestDependencies(t, home)
	t.Setenv(libKeyEnvironmentKey, "bad key "+secret)
	out, err := runInitForTest(t, path, deps, "--non-interactive", "--skip-browser", "--email", "reader@example.test",
		"--openurl-base", "https://resolver.example.test/openurl", "--libkey-library-id", "83")
	if err == nil || strings.Contains(err.Error()+out, secret) {
		t.Fatal("init accepted or exposed an invalid key")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("invalid key changed the configuration")
	}
}

func TestInitNamedInstitutionAccess(t *testing.T) {
	home := initHome(t)
	path := filepath.Join(home, "config.toml")
	deps := initTestDependencies(t, home)
	run := func(args ...string) string {
		t.Helper()
		out, err := runInitForTest(t, path, deps, append([]string{"--non-interactive", "--skip-browser"}, args...)...)
		if err != nil {
			t.Fatalf("init: %v\n%s", err, out)
		}
		return out
	}
	load := func() config.Config {
		t.Helper()
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}

	const shared, local = "partner-test-key", "profile-test-key"
	t.Setenv(libKeyEnvironmentKey, shared)
	run("--email", "reader@example.test", "--openurl-base", "https://first.example.test/openurl", "--libkey-library-id", "91")
	t.Setenv(libKeyEnvironmentKey, local)
	out := run("--resolver", "second", "--openurl-base", "https://second.example.test/openurl",
		"--institution-name", "Second", "--libkey-library-id", "92", "--libkey-key-scope", "profile",
		"--ezproxy-prefix", "https://proxy.example.test/login?qurl=https%3A%2F%2Fexample.test",
		"--openathens-domain", "example.test")
	if !strings.Contains(out, "OpenAthens takes precedence") || strings.Contains(out, local) || strings.Contains(out, shared) {
		t.Fatal("missing precedence notice or exposed key")
	}
	cfg := load()
	inst, ok := cfg.InstitutionFor("second")
	if !ok || inst.InstitutionName != "Second" || inst.LibKeyMode != config.LibKeyModeAPI || inst.LibKeyLibraryID != 92 ||
		inst.EZproxyPrefix != "https://proxy.example.test/login?qurl=" || config.LibKeyKeyFor(inst, cfg.Sources[config.SourceLibKey]) != local {
		t.Fatal("named profile did not retain its routes and own credential")
	}
	run("--resolver", "second", "--libkey-mode", "link")
	run("--resolver", "second", "--openathens-domain=")
	cfg = load()
	inst, _ = cfg.InstitutionFor("second")
	if inst.LibKeyMode != "link" || inst.OpenAthensDomain != "" || inst.EZproxyPrefix == "" {
		t.Fatal("an unrelated edit changed the keyless route")
	}
	run("--resolver", "second", "--libkey-mode", "off")
	cfg = load()
	inst, _ = cfg.InstitutionFor("second")
	if inst.LibKeyLibraryID != 0 || inst.LibKeyAPIKey != "" || cfg.Browser.LibKeyLibraryID != 91 ||
		cfg.Browser.LibKeyMode != "api" || cfg.Browser.EZproxyPrefix != "" || cfg.Sources[config.SourceLibKey].APIKey != shared {
		t.Fatal("disabling a profile did not isolate the shared key and default route")
	}
}

func TestInitGuidedLibKeyDiscovery(t *testing.T) {
	const key = "synthetic-terminal-key"
	for _, tc := range []struct {
		name, answer string
		rows         []libkey.Library
		want         int64
	}{
		{"unique", "", []libkey.Library{{ID: 11, Name: "Example"}}, 11},
		{"choose", "2\n", []libkey.Library{{ID: 11, Name: "Example One"}, {ID: 22, Name: "Example Two"}}, 22},
		{"manual", "https://libkey.io/libraries/33\n", nil, 33},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := initHome(t)
			path := filepath.Join(home, "config.toml")
			deps := initTestDependencies(t, home)
			deps.InstallNative = func(config.Config) error { return nil }
			deps.ReadLibKey = func(io.Reader, io.Writer, string) (string, error) { return key, nil }
			deps.Libraries = func(_ context.Context, _ config.Config, source config.Source) ([]libkey.Library, error) {
				if source.APIKey != key {
					t.Fatal("discovery did not use the supplied partner key")
				}
				if tc.rows == nil {
					return nil, errors.New("provider error containing " + key)
				}
				return tc.rows, nil
			}
			answers := "reader@example.test\nzotio\nstored\nyes\n\n\nhttps://resolver.example.edu/openurl\n\n\nExample\n\n\n" + tc.answer + "no\n"
			out, err := runInitStdin(t, path, deps, answers)
			if err != nil || strings.Contains(out, key) {
				t.Fatal("guided setup failed or disclosed the key")
			}
			cfg, err := config.Load(path)
			if err != nil || cfg.Browser.LibKeyLibraryID != tc.want || cfg.Browser.LibKeyMode != "api" || cfg.Updates.Check {
				t.Fatalf("guided id = %d, want %d; mode = %q, updates = %v, err = %v", cfg.Browser.LibKeyLibraryID, tc.want, cfg.Browser.LibKeyMode, cfg.Updates.Check, err)
			}
		})
	}
}

func TestInitLibKeyDiscoveryDoesNotOverwriteConcurrentEdit(t *testing.T) {
	home := initHome(t)
	path := filepath.Join(home, "config.toml")
	deps := initTestDependencies(t, home)
	const key = "synthetic-conflict-key"
	t.Setenv(libKeyEnvironmentKey, key)
	deps.Libraries = func(_ context.Context, _ config.Config, _ config.Source) ([]libkey.Library, error) {
		if err := os.WriteFile(path, []byte("# concurrent edit\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return []libkey.Library{{ID: 23, Name: "Example"}}, nil
	}
	out, err := runInitForTest(t, path, deps, "--non-interactive", "--skip-browser", "--email", "reader@example.test",
		"--openurl-base", "https://resolver.example.edu/openurl", "--institution-name", "Example", "--libkey-mode", "api")
	data, readErr := os.ReadFile(path)
	if err == nil || readErr != nil || string(data) != "# concurrent edit\n" || strings.Contains(out, "saved the shared key") || strings.Contains(out, key) {
		t.Fatal("concurrent edit lost or failed publication reported success")
	}
}

func TestInitLibKeyPreservesProfileEnvironmentReference(t *testing.T) {
	const lower = "env:papio_libkey_api_key"
	if !usesLibKeyEnvironment(lower, true) || usesLibKeyEnvironment(lower, false) {
		t.Fatal("environment key matching must follow platform case rules")
	}
	t.Setenv(libKeyEnvironmentKey, "profile-only")
	cfg := config.Config{Browser: config.Browser{Resolvers: map[string]config.Institution{
		"other": {LibKeyMode: "api", LibKeyLibraryID: 12, LibKeyCredentialRef: "env:" + libKeyEnvironmentKey},
	}}}
	if takeLibKeyEnvironmentKey(cfg) != "" || os.Getenv(libKeyEnvironmentKey) != "profile-only" {
		t.Fatal("init took a profile credential as a shared key")
	}
}

func TestInitLibKeyPreservesExplicitOff(t *testing.T) {
	inst := config.Institution{LibKeyMode: "off", OpenURLBase: "https://resolver.example.test"}
	cfg := config.Config{Sources: map[string]config.Source{config.SourceLibKey: {Enabled: true, APIKey: "shared"}}}
	input := initOptions{}
	if err := input.configureLibKey(nil, nil, io.Discard, initDependencies{}, &cfg, &inst, "", true); err != nil || inst.LibKeyMode != "off" {
		t.Fatalf("guided init changed off mode: %q, %v", inst.LibKeyMode, err)
	}
}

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
	if cfg := load(); cfg.Browser.LibKeyMode != config.LibKeyModeOff || cfg.Browser.LibKeyLibraryID != 0 {
		t.Fatal("a blank id did not turn LibKey off")
	}
}
