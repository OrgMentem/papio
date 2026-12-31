// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"papio/internal/bootstrap"
	"papio/internal/config"
	"papio/internal/doctor"
	"papio/internal/institution"
	"papio/internal/store"
	"papio/internal/store/storetest"
)

type initTestCloser struct{}

func (initTestCloser) Close() error { return nil }

func isolatedInitConfigLoader(t *testing.T, home string) func(string) (config.Config, bool, error) {
	t.Helper()
	inside := func(label, path string) {
		t.Helper()
		rel, err := filepath.Rel(home, path)
		if err != nil || !filepath.IsLocal(rel) {
			t.Fatalf("%s fixture escaped temporary profile: %q (%v)", label, path, err)
		}
	}
	return func(path string) (config.Config, bool, error) {
		inside("config", path)
		cfg, exists, err := initConfig(path)
		if err != nil {
			return cfg, exists, err
		}
		// A moved Windows Downloads folder may be absolute in the registry.
		// Never consult that default for a fixture's directory operations.
		if runtime.GOOS == "windows" && cfg.Browser.AdoptionRoot == "" {
			cfg.Browser.AdoptionRoot = filepath.Join(home, "Downloads", config.AdoptionDirName)
		}
		inside("data", cfg.DataDir)
		inside("adoption", cfg.EffectiveAdoptionRoot())
		return cfg, exists, nil
	}
}

// initTestDependencies seeds an already-migrated database before bootstrap, so
// the tests about verdict text, prompts and routing do not each re-run the full
// migration chain (~1.7s under -race; AGENTS.md "store-per-test"). Only the test
// that is about migration uses initMigratingTestDependencies.
func initTestDependencies(t *testing.T, home string) initDependencies {
	t.Helper()
	deps := initMigratingTestDependencies(t, home)
	deps.Bootstrap = func(ctx context.Context, cfg config.Config) (io.Closer, error) {
		if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
			return nil, err
		}
		// A rerun finds the database its first init made; keep it.
		if _, err := os.Stat(filepath.Join(cfg.DataDir, "papio.db")); errors.Is(err, os.ErrNotExist) {
			if err := storetest.Seed(cfg.DataDir); err != nil {
				return nil, err
			}
		}
		return bootstrap.New(ctx, cfg)
	}
	return deps
}

// initMigratingTestDependencies bootstraps a fresh data dir, so real migrations run.
func initMigratingTestDependencies(t *testing.T, home string) initDependencies {
	t.Helper()
	t.Setenv(libKeyEnvironmentKey, "")
	return initDependencies{
		LoadConfig: isolatedInitConfigLoader(t, home),
		Bootstrap: func(ctx context.Context, cfg config.Config) (io.Closer, error) {
			return bootstrap.New(ctx, cfg)
		},
		CheckZotio: func(context.Context, string) error { return nil },
		InstallNative: func(config.Config) error {
			t.Fatal("native installer must not run in a --skip-browser test")
			return nil
		},
		RunDoctor: func(context.Context, *options) (doctor.Report, error) {
			return doctor.Report{OK: true, Checks: []doctor.Check{{Name: "database", Status: doctor.Pass, Detail: "ok"}}}, nil
		},
	}
}

func runInitForTest(t *testing.T, path string, deps initDependencies, args ...string) (string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	opt := &options{configPath: path, out: &out, errOut: &errOut}
	command := newInitCommandWithDependencies(opt, deps)
	command.SetOut(&out)
	command.SetErr(&errOut)
	command.SetArgs(args)
	if err := command.Execute(); err != nil {
		return out.String(), err
	}
	return out.String(), nil
}

func TestInitFreshWritesConfigAndAppliesMigrations(t *testing.T) {
	home := initHome(t)
	path := filepath.Join(home, ".config", "papio", "config.toml")
	deps := initMigratingTestDependencies(t, home)

	out, err := runInitForTest(t, path, deps, "--non-interactive", "--email", "reader@example.test", "--skip-browser")
	if err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if cfg.Email != "reader@example.test" || cfg.AccessMode != config.ModeConservative || !cfg.Updates.Check {
		t.Fatalf("config = %+v, want email, conservative access mode, and enabled update checks", cfg)
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, "papio.db")); err != nil {
		t.Fatalf("migration bootstrap did not create database: %v", err)
	}
	db, err := store.Open(context.Background(), cfg.DataDir)
	if err != nil {
		t.Fatalf("open migrated database: %v", err)
	}
	defer db.Close()
	version, err := db.UserVersion(context.Background())
	if err != nil || version == 0 {
		t.Fatalf("schema version = %d, %v; want a nonzero applied migration", version, err)
	}
	if !strings.Contains(out, "✓ Configuration:") || !strings.Contains(out, "✓ Data:") || !strings.Contains(out, "doctor: ") {
		t.Fatalf("init output does not render setup and doctor findings:\n%s", out)
	}
}

func TestInitRerunPreservesValuesAndFlagOverridesOneField(t *testing.T) {
	home := initHome(t)
	path := filepath.Join(home, ".config", "papio", "config.toml")
	deps := initTestDependencies(t, home)
	if out, err := runInitForTest(t, path, deps, "--non-interactive", "--email", "first@example.test", "--skip-browser"); err != nil {
		t.Fatalf("first init: %v\n%s", err, out)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Email = "custom@example.test"
	cfg.Zotio.Executable = filepath.Join(home, "tools", "custom-zotio")
	cfg.Zotio.AttachmentMode = "stored"
	cfg.Updates.Check = false
	if err := config.Save(cfg, path); err != nil {
		t.Fatalf("customize config: %v", err)
	}

	if out, err := runInitForTest(t, path, deps, "--non-interactive", "--attachment-mode", "linked-file", "--skip-browser"); err != nil {
		t.Fatalf("rerun init: %v\n%s", err, out)
	}
	got, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Email != "custom@example.test" {
		t.Fatalf("email changed on rerun: %q", got.Email)
	}
	if got.Updates.Check {
		t.Fatal("update checks changed on rerun without --check-updates")
	}
	if got.Zotio.Executable != cfg.Zotio.Executable {
		t.Fatalf("zotio path changed on rerun: %q, want %q", got.Zotio.Executable, cfg.Zotio.Executable)
	}
	if got.Zotio.AttachmentMode != "linked-file" {
		t.Fatalf("attachment mode = %q, want linked-file", got.Zotio.AttachmentMode)
	}
	if out, err := runInitForTest(t, path, deps, "--non-interactive", "--check-updates=true", "--skip-browser"); err != nil {
		t.Fatalf("explicit update opt-in: %v\n%s", err, out)
	}
	got, err = config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Updates.Check {
		t.Fatal("explicit --check-updates=true did not enable update checks")
	}
}

func TestInitZotioWarningAndRequiredFailureExitContract(t *testing.T) {
	home := initHome(t)
	deps := initTestDependencies(t, home)
	deps.CheckZotio = func(context.Context, string) error { return errors.New("zotio not found") }
	path := filepath.Join(home, ".config", "papio", "config.toml")

	out, err := runInitForTest(t, path, deps, "--non-interactive", "--email", "reader@example.test", "--skip-browser")
	if err != nil {
		t.Fatalf("zotio warning must not fail init: %v\n%s", err, out)
	}
	if !strings.Contains(out, "✗ zotio:") || !strings.Contains(out, "Zotero features are disabled") {
		t.Fatalf("zotio warning missing from output:\n%s", out)
	}

	invalidPath := filepath.Join(home, "invalid", "config.toml")
	if _, err := runInitForTest(t, invalidPath, deps, "--non-interactive", "--email", "not-an-email", "--skip-browser"); err == nil {
		t.Fatal("invalid required email succeeded")
	}

	migrationDeps := initTestDependencies(t, home)
	migrationDeps.Bootstrap = func(context.Context, config.Config) (io.Closer, error) {
		return initTestCloser{}, errors.New("database unavailable")
	}
	migrationPath := filepath.Join(home, "migration-fails", "config.toml")
	if _, err := runInitForTest(t, migrationPath, migrationDeps, "--non-interactive", "--email", "reader@example.test", "--skip-browser"); err == nil {
		t.Fatal("migration failure succeeded")
	}
}

// A daemon that cannot start, or a doctor with a failing check, leaves the
// installation unable to acquire. Init used to print that and exit 0, so a
// setup script went on to acquisition; it also named `papio doctor --start`,
// a flag that no longer exists. A warning-only report still succeeds, because
// a first run has no extension connected yet.
func TestInitFailsWhenDaemonOrDoctorIsNotReady(t *testing.T) {
	for _, tc := range []struct {
		name     string
		report   doctor.Report
		err      error
		wantErr  bool
		wantNext string
	}{
		{name: "daemon did not start", err: errors.New("daemon did not start"), wantErr: true, wantNext: "daemon.log"},
		{name: "doctor failed", report: doctor.Report{OK: false, Checks: []doctor.Check{{Name: "pdf_worker", Status: doctor.Fail, Detail: "not runnable"}}}, wantErr: true, wantNext: "Next: papio doctor"},
		{name: "warnings only", report: doctor.Report{OK: true, Checks: []doctor.Check{{Name: "extension", Status: doctor.Warn, Detail: "extension has not connected since daemon start"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := initHome(t)
			deps := initTestDependencies(t, home)
			deps.RunDoctor = func(context.Context, *options) (doctor.Report, error) { return tc.report, tc.err }
			path := filepath.Join(home, ".config", "papio", "config.toml")
			out, err := runInitForTest(t, path, deps, "--non-interactive", "--email", "reader@example.test", "--skip-browser")
			if (err != nil) != tc.wantErr {
				t.Fatalf("init err = %v, want error %t\n%s", err, tc.wantErr, out)
			}
			if !strings.Contains(out, tc.wantNext) {
				t.Fatalf("output lacks %q:\n%s", tc.wantNext, out)
			}
			if strings.Contains(out, "--start") {
				t.Fatalf("output names a doctor flag that does not exist:\n%s", out)
			}
		})
	}
}

func TestRootRegistersInit(t *testing.T) {
	root := NewRoot(io.Discard, io.Discard)
	command, _, err := root.Find([]string{"init"})
	if err != nil || command == nil || command.Name() != "init" {
		t.Fatalf("root init command = %v, %v", command, err)
	}
}

func TestProquestAccountIDFromInput(t *testing.T) {
	for _, test := range []struct {
		name, input, want string
		wantErr           bool
	}{
		{name: "bare id", input: "12345", want: "12345"},
		{name: "blank disables", input: "  ", want: ""},
		{name: "extract from proquest url", input: "https://www.proquest.com/openurl/handler?url_ver=Z39.88-2004&accountid=12345", want: "12345"},
		{name: "extract when first param", input: "https://x.example/?accountid=42&foo=bar", want: "42"},
		{name: "non-numeric id rejected", input: "abc", wantErr: true},
		{name: "url without accountid rejected", input: "https://x.example/openurl?url_ver=Z39.88-2004", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := proquestAccountIDFromInput(test.input)
			if test.wantErr {
				if err == nil {
					t.Fatalf("input %q: want error, got %q", test.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("input %q: %v", test.input, err)
			}
			if got != test.want {
				t.Fatalf("input %q = %q, want %q", test.input, got, test.want)
			}
		})
	}
}

func TestInitInstitutionFlagsExtractAccountIDFromPastedURL(t *testing.T) {
	home := initHome(t)
	path := filepath.Join(home, ".config", "papio", "config.toml")
	deps := initTestDependencies(t, home)

	out, err := runInitForTest(t, path, deps,
		"--non-interactive", "--email", "reader@example.test", "--skip-browser",
		"--openurl-base", "https://example.primo.exlibrisgroup.com/nde/openurl?vid=61EXL_INST:61EXL_NDE",
		"--shibboleth-entity-id", "https://idp.example.edu/entity",
		"--proquest-account-id", "https://www.proquest.com/openurl/handler?url_ver=Z39.88-2004&accountid=12345")
	if err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if cfg.Browser.OpenURLBase != "https://example.primo.exlibrisgroup.com/nde/openurl?vid=61EXL_INST:61EXL_NDE" {
		t.Fatalf("openurl base = %q", cfg.Browser.OpenURLBase)
	}
	if cfg.Browser.ShibbolethEntityID != "https://idp.example.edu/entity" {
		t.Fatalf("entity id = %q", cfg.Browser.ShibbolethEntityID)
	}
	if cfg.Browser.ProquestAccountID != "12345" {
		t.Fatalf("proquest account id = %q, want extracted 12345", cfg.Browser.ProquestAccountID)
	}
}

func TestInitInstitutionURLDerivesPrimoVEBase(t *testing.T) {
	home := initHome(t)
	path := filepath.Join(home, ".config", "papio", "config.toml")
	const discoveryURL = "https://university.primo.exlibrisgroup.com/discovery/search?vid=UNIV:Main&rft.title=An+Article&rft.au=Author&accountid=24680"
	const wantBase = "https://university.primo.exlibrisgroup.com/discovery/openurl?institution=UNIV&vid=UNIV%3AMain"

	out, err := runInitForTest(t, path, initTestDependencies(t, home),
		"--non-interactive", "--email", "reader@example.test", "--skip-browser",
		"--institution-url", discoveryURL)
	if err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if cfg.Browser.OpenURLBase != wantBase {
		t.Fatalf("openurl base = %q, want %q", cfg.Browser.OpenURLBase, wantBase)
	}
	if cfg.Browser.ProquestAccountID != "24680" {
		t.Fatalf("proquest account id = %q, want captured account id", cfg.Browser.ProquestAccountID)
	}
}

func TestInitInstitutionURLConflictsWithOpenURLBase(t *testing.T) {
	home := initHome(t)
	path := filepath.Join(home, ".config", "papio", "config.toml")

	_, err := runInitForTest(t, path, initTestDependencies(t, home),
		"--non-interactive", "--institution-url", "https://university.primo.exlibrisgroup.com/discovery/search?vid=UNIV:Main",
		"--openurl-base", "https://resolver.example.edu/openurl")
	if err == nil || !strings.Contains(err.Error(), "--institution-url and --openurl-base cannot be used together") {
		t.Fatalf("init error = %v, want mutually exclusive flag error", err)
	}
}

func TestInitInstitutionURLRejectsUnderivableDiscoveryURL(t *testing.T) {
	home := initHome(t)
	path := filepath.Join(home, ".config", "papio", "config.toml")
	const discoveryURL = "https://catalog.example.edu/search?query=climate"
	discovery, err := institution.Discover(discoveryURL)
	if err != nil {
		t.Fatalf("discover test URL: %v", err)
	}
	if discovery.OpenURLBase != "" {
		t.Fatalf("test URL derived unexpected base %q", discovery.OpenURLBase)
	}

	_, err = runInitForTest(t, path, initTestDependencies(t, home),
		"--non-interactive", "--email", "reader@example.test", "--skip-browser",
		"--institution-url", discoveryURL)
	if err == nil || !strings.Contains(err.Error(), discovery.Note) {
		t.Fatalf("init error = %v, want discovery note %q", err, discovery.Note)
	}
}

func runInitStdin(t *testing.T, path string, deps initDependencies, stdin string) (string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	opt := &options{configPath: path, out: &out, errOut: &errOut}
	command := newInitCommandWithDependencies(opt, deps)
	command.SetOut(&out)
	command.SetErr(&errOut)
	command.SetIn(strings.NewReader(stdin))
	command.SetArgs(nil)
	if err := command.Execute(); err != nil {
		return out.String(), err
	}
	return out.String(), nil
}

func TestInitExtensionIDFlags(t *testing.T) {
	home := initHome(t)
	path := filepath.Join(home, ".config", "papio", "config.toml")
	deps := initTestDependencies(t, home)
	if _, err := runInitForTest(t, path, deps,
		"--non-interactive", "--email", "reader@example.test", "--skip-browser",
		"--extension-id", "abcdefghijklmnopabcdefghijklmnop",
		"--firefox-extension-id", "papio@orgmentem.com"); err != nil {
		t.Fatalf("init: %v", err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Browser.ExtensionID != "abcdefghijklmnopabcdefghijklmnop" {
		t.Fatalf("extension_id = %q", cfg.Browser.ExtensionID)
	}
	if cfg.Browser.FirefoxExtensionID != "papio@orgmentem.com" {
		t.Fatalf("firefox_extension_id = %q", cfg.Browser.FirefoxExtensionID)
	}
}

func TestBrowserInstructionsPointAtEachStoreListing(t *testing.T) {
	var out bytes.Buffer
	cfg := config.Config{}
	cfg.Browser.ExtensionID = defaultChromeExtensionID
	cfg.Browser.FirefoxExtensionID = defaultFirefoxExtensionID
	writeBrowserInstructions(&out, cfg)
	got := out.String()
	for _, want := range []string{
		"https://chromewebstore.google.com/detail/papio/" + defaultChromeExtensionID,
		"https://addons.mozilla.org/firefox/addon/papio/",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("store install line missing %q:\n%s", want, got)
		}
	}

	out.Reset()
	cfg.Browser.ExtensionID = "abcdefghijklmnopabcdefghijklmnop"
	cfg.Browser.FirefoxExtensionID = "papio-dev@example.test"
	writeBrowserInstructions(&out, cfg)
	got = out.String()
	if strings.Contains(got, "chromewebstore.google.com") || strings.Contains(got, "addons.mozilla.org") {
		t.Fatalf("non-default extension IDs must get the development-build hint, not a store link:\n%s", got)
	}
	if !strings.Contains(got, "chrome://extensions") || !strings.Contains(got, "about:debugging") {
		t.Fatalf("development hints missing:\n%s", got)
	}
}

func TestInitInteractiveCapturesExtensionIDsAndInstalls(t *testing.T) {
	home := initHome(t)
	path := filepath.Join(home, ".config", "papio", "config.toml")
	var installedID string
	deps := initTestDependencies(t, home)
	deps.InstallNative = func(cfg config.Config) error {
		installedID = cfg.Browser.ExtensionID
		return nil
	}
	// email, zotio exec, attachment, browser=yes, chrome id, firefox id (blank
	// -> gecko default), openurl base (blank -> no institution).
	answers := strings.Join([]string{
		"reader@example.test",
		"zotio",
		"stored",
		"yes",
		"abcdefghijklmnopabcdefghijklmnop",
		"",
		"",
		"",
	}, "\n") + "\n"
	if _, err := runInitStdin(t, path, deps, answers); err != nil {
		t.Fatalf("init: %v", err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Browser.ExtensionID != "abcdefghijklmnopabcdefghijklmnop" {
		t.Fatalf("extension_id = %q", cfg.Browser.ExtensionID)
	}
	if cfg.Browser.FirefoxExtensionID != defaultFirefoxExtensionID {
		t.Fatalf("firefox_extension_id = %q, want default %q", cfg.Browser.FirefoxExtensionID, defaultFirefoxExtensionID)
	}
	// The captured Chrome ID reaches the native-host install in the same run.
	if installedID != "abcdefghijklmnopabcdefghijklmnop" {
		t.Fatalf("native host installed with extension_id %q", installedID)
	}
}

func TestInitInteractiveZotioNoneClearsExecutableAndSkipsAttachment(t *testing.T) {
	home := initHome(t)
	path := filepath.Join(home, ".config", "papio", "config.toml")
	deps := initTestDependencies(t, home)
	deps.InstallNative = func(config.Config) error { return nil }
	cfg := config.Default()
	cfg.AccessMode = config.ModeConservative
	cfg.Email = "reader@example.test"
	cfg.Zotio.Executable = filepath.Join(home, "tools", "zotio")
	cfg.Zotio.AutoImport = true
	cfg.Zotio.ExceptionTags = true
	if err := config.Save(cfg, path); err != nil {
		t.Fatalf("seed existing zotio config: %v", err)
	}
	deps.CheckZotio = func(context.Context, string) error {
		t.Fatal("init must not probe a disabled integration")
		return nil
	}
	// email, zotio exec = none. Answering "none" also drops the attachment-mode
	// question, so "yes" must land on the browser prompt and the Chrome ID on
	// the one after it — misalignment here is the regression this guards.
	answers := strings.Join([]string{
		"reader@example.test",
		"none",
		"yes",
		"abcdefghijklmnopabcdefghijklmnop",
		"",
		"",
		"",
	}, "\n") + "\n"
	if _, err := runInitStdin(t, path, deps, answers); err != nil {
		t.Fatalf("init: %v", err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Zotio.Executable != "" {
		t.Fatalf("zotio.executable = %q, want empty after answering none", cfg.Zotio.Executable)
	}
	if cfg.Zotio.AutoImport {
		t.Fatal("zotio.auto_import remains enabled after answering none")
	}
	if cfg.Zotio.ExceptionTags {
		t.Fatal("zotio.exception_tags remains enabled after answering none")
	}
	if cfg.Zotio.AttachmentMode != "stored" {
		t.Fatalf("attachment_mode = %q, want the untouched default", cfg.Zotio.AttachmentMode)
	}
	if cfg.Browser.ExtensionID != "abcdefghijklmnopabcdefghijklmnop" {
		t.Fatalf("extension_id = %q; prompts shifted after skipping attachment mode", cfg.Browser.ExtensionID)
	}
	bin := t.TempDir()
	name := "zotio"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if err := os.WriteFile(filepath.Join(bin, name), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	out, err := runInitStdin(t, path, deps, strings.Replace(answers, "none", "", 1))
	if err != nil || !strings.Contains(out, "skipped (Zotero import disabled)") {
		t.Fatalf("rerun with zotio on PATH: %v\n%s", err, out)
	}
}

func TestInitAndDoctorShowProfileSwitchForCompetingSessions(t *testing.T) {
	report := doctor.Report{OK: true, Checks: []doctor.Check{{
		Name: "extension", Status: doctor.Pass, Detail: "connected; 1 other browser waiting",
		Remediation: "inspect competing browsers",
	}}}
	var summary, table bytes.Buffer
	writeInitDoctorSummary(&summary, report)
	if err := renderDoctorReport(&table, report); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{summary.String(), table.String()} {
		if !strings.Contains(text, "papio browser sessions") || !strings.Contains(text, "papio browser use <id>") || strings.Contains(text, "fix:") {
			t.Fatalf("expected optional profile switch instructions: %s", text)
		}
	}
}

func TestInitInteractiveInstitutionURLDerivesPrimoVEBase(t *testing.T) {
	home := initHome(t)
	path := filepath.Join(home, ".config", "papio", "config.toml")
	deps := initTestDependencies(t, home)
	deps.InstallNative = func(config.Config) error { return nil }
	const discoveryURL = "https://university.primo.exlibrisgroup.com/discovery/search?vid=UNIV:Main"
	const wantBase = "https://university.primo.exlibrisgroup.com/discovery/openurl?institution=UNIV&vid=UNIV%3AMain"

	answers := strings.Join([]string{
		"reader@example.test",
		"zotio",
		"stored",
		"yes",
		"",
		"",
		discoveryURL,
		"", "", // Shibboleth, ProQuest
		"", "", "", // Institution name, OpenAthens, EZproxy
		"", // LibKey library id: skip
		"",
		"",
	}, "\n") + "\n"
	out, err := runInitStdin(t, path, deps, answers)
	if err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if cfg.Browser.OpenURLBase != wantBase {
		t.Fatalf("openurl base = %q, want derived %q", cfg.Browser.OpenURLBase, wantBase)
	}
}

func TestInitInteractiveInstitutionPromptUsesExistingBaseDefault(t *testing.T) {
	home := initHome(t)
	path := filepath.Join(home, ".config", "papio", "config.toml")
	const existingBase = "https://resolver.example.edu/openurl"
	cfg := config.Default()
	cfg.Email = "reader@example.test"
	cfg.AccessMode = config.ModeConservative
	cfg.Browser.OpenURLBase = existingBase
	if err := config.Save(cfg, path); err != nil {
		t.Fatalf("save config: %v", err)
	}
	deps := initTestDependencies(t, home)
	deps.InstallNative = func(config.Config) error { return nil }

	answers := strings.Join([]string{
		"",
		"",
		"",
		"yes",
		"",
		"",
		"",
		"", "", // Shibboleth, ProQuest
		"", "", "", // Institution name, OpenAthens, EZproxy
		"", // LibKey library id: skip
		"",
	}, "\n") + "\n"
	out, err := runInitStdin(t, path, deps, answers)
	if err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	got, err := config.Load(path)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if got.Browser.OpenURLBase != existingBase {
		t.Fatalf("openurl base = %q, want existing %q", got.Browser.OpenURLBase, existingBase)
	}
	wantPrompt := "› resolver [keep current: " + existingBase + "]:"
	if !strings.Contains(out, wantPrompt) {
		t.Fatalf("institution prompt = %q, want default prompt %q", out, wantPrompt)
	}
	if strings.Contains(out, "found an OpenURL resolver in your Zotero settings") {
		t.Fatalf("unexpected Zotero resolver lookup note: %q", out)
	}
}

func TestInitUpdateCheckPromptWritesBothAnswers(t *testing.T) {
	for _, test := range []struct {
		name, answer string
		want         bool
	}{
		{name: "default yes", answer: "", want: true},
		{name: "no", answer: "n", want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := initHome(t)
			path := filepath.Join(home, ".config", "papio", "config.toml")
			answers := strings.Join([]string{
				"reader@example.test",
				"zotio",
				"stored",
				"no",
				test.answer,
			}, "\n") + "\n"
			out, err := runInitStdin(t, path, initTestDependencies(t, home), answers)
			if err != nil {
				t.Fatalf("init: %v\n%s", err, out)
			}
			cfg, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Updates.Check != test.want {
				t.Fatalf("updates.check = %t, want %t", cfg.Updates.Check, test.want)
			}
			if !strings.Contains(out, "Queries GitHub releases only; nothing else is sent.") || !strings.Contains(out, "› Check for papio and zotio updates once a day? [Y/n]") {
				t.Fatalf("update prompt missing from output: %q", out)
			}
		})
	}
}

// Vector verified against a live chrome://extensions card: the unpacked ID
// is SHA-256 of the absolute load path, first 16 bytes, nibbles mapped a-p.
func TestChromeUnpackedIDMatchesChromeAlgorithm(t *testing.T) {
	if got := chromeUnpackedID("/Users/ellis/@dev/papio/extension"); got != "ehhfplhmddankkocjpldplaokajlbmah" {
		t.Fatalf("unpacked id = %q", got)
	}
}

func TestResolveChromeExtensionID(t *testing.T) {
	if runtime.GOOS == "windows" {
		if _, _, err := resolveChromeExtensionID("./extension"); err == nil {
			t.Fatal("windows must reject folder input")
		}
		return
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	id, from, err := resolveChromeExtensionID(dir)
	if err != nil || from != dir || id != chromeUnpackedID(dir) {
		t.Fatalf("path input = %q %q %v", id, from, err)
	}
	link := filepath.Join(t.TempDir(), "linked-extension")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if linked, from, err := resolveChromeExtensionID(link); err != nil || linked != id || from != dir {
		t.Fatalf("symlink input = %q %q %v, want same ID as %q", linked, from, err, dir)
	}
	// A relative separator-free name that IS a real extension folder must be
	// classified as a folder, not a literal ID.
	parent, base := filepath.Dir(dir), filepath.Base(dir)
	restore := mustChdir(t, parent)
	relID, relFrom, err := resolveChromeExtensionID(base)
	restore()
	if err != nil || relFrom != dir || relID != chromeUnpackedID(dir) {
		t.Fatalf("relative input = %q %q %v", relID, relFrom, err)
	}
	literal, from, err := resolveChromeExtensionID("abcdefghijklmnopabcdefghijklmnop")
	if err != nil || from != "" || literal != "abcdefghijklmnopabcdefghijklmnop" {
		t.Fatalf("literal input = %q %q %v", literal, from, err)
	}
	if _, _, err := resolveChromeExtensionID(dir + "/missing"); err == nil {
		t.Fatal("missing folder must error")
	}
	if _, _, err := resolveChromeExtensionID(t.TempDir()); err == nil {
		t.Fatal("folder without manifest.json must error")
	}
}

func mustChdir(t *testing.T, dir string) func() {
	t.Helper()
	previous, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.Chdir(previous); err != nil {
			t.Fatal(err)
		}
	}
}

func TestInitDisplayDefaultSources(t *testing.T) {
	if got := initDisplayDefault("https://r.example.edu/openurl", "from Zotero"); got != "from Zotero: https://r.example.edu/openurl" {
		t.Fatalf("sourced short = %q", got)
	}
	long := "https://example.alma.exlibrisgroup.com/view/uresolver/61EXA_INST/openurl?svc_dat=viewit&u.ignore_date_coverage=true"
	got := initDisplayDefault(long, "")
	if !strings.HasPrefix(got, "keep current: ") || strings.Contains(got, "svc_dat=viewit&u.ignore") || !strings.Contains(got, "…") {
		t.Fatalf("ellipsized = %q", got)
	}
	if got := initDisplayDefault("zotio", ""); got != "zotio" {
		t.Fatalf("plain = %q", got)
	}
}

func TestLibKeyLibraryIDFromInput(t *testing.T) {
	for _, test := range []struct {
		name, input string
		want        int64
		wantErr     bool
	}{
		{name: "blank disables", input: "  ", want: 0},
		{name: "bare numeric id", input: "1234", want: 1234},
		{name: "browzine url", input: "https://browzine.com/libraries/1234", want: 1234},
		{name: "libkey url with trailing path", input: "https://libkey.io/libraries/1234/10.1002/example", want: 1234},
		{name: "url with query after id", input: "https://browzine.com/libraries/1234?utm_source=x", want: 1234},
		{name: "zero id is out of range", input: "0", wantErr: true},
		{name: "no id anywhere", input: "https://libkey.io/about", wantErr: true},
		{name: "prose", input: "my library", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := libKeyLibraryIDFromInput(test.input)
			if test.wantErr {
				if err == nil {
					t.Fatalf("libKeyLibraryIDFromInput(%q) = %d, want an error", test.input, got)
				}
				return
			}
			if err != nil || got != test.want {
				t.Fatalf("libKeyLibraryIDFromInput(%q) = (%d, %v), want %d", test.input, got, err, test.want)
			}
		})
	}
}

func TestInitConfiguresAndClearsLibKeyLinkRouting(t *testing.T) {
	home := initHome(t)
	path := filepath.Join(home, ".config", "papio", "config.toml")
	deps := initTestDependencies(t, home)

	out, err := runInitForTest(t, path, deps,
		"--non-interactive", "--email", "reader@example.test", "--skip-browser",
		"--openurl-base", "https://resolver.example.edu/openurl",
		"--libkey-library-id", "https://browzine.com/libraries/1234")
	if err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Browser.LibKeyMode != "link" || cfg.Browser.LibKeyLibraryID != 1234 {
		t.Fatalf("libkey config = %q/%d, want link/1234", cfg.Browser.LibKeyMode, cfg.Browser.LibKeyLibraryID)
	}

	// An explicit empty value clears BOTH fields — never a half-set pair,
	// which strict config validation rejects on the next load.
	if out, err := runInitForTest(t, path, deps,
		"--non-interactive", "--skip-browser", "--libkey-library-id", ""); err != nil {
		t.Fatalf("clearing rerun: %v\n%s", err, out)
	}
	cfg, err = config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Browser.LibKeyMode != config.LibKeyModeOff || cfg.Browser.LibKeyLibraryID != 0 {
		t.Fatalf("cleared libkey config = %q/%d, want off/0", cfg.Browser.LibKeyMode, cfg.Browser.LibKeyLibraryID)
	}
}

func TestInitConfiguresAndClearsEZproxyPrefix(t *testing.T) {
	home := initHome(t)
	path := filepath.Join(home, ".config", "papio", "config.toml")
	deps := initTestDependencies(t, home)
	for _, step := range []struct {
		args []string
		want string
	}{
		{[]string{"--email", "reader@example.test", "--openurl-base", "https://resolver.example.edu/openurl",
			"--ezproxy-prefix", "https://ezproxy.example.edu/login?url=https://www.example.com/"}, "https://ezproxy.example.edu/login?url="},
		{nil, "https://ezproxy.example.edu/login?url="},
		{[]string{"--ezproxy-prefix", ""}, ""},
	} {
		if out, err := runInitForTest(t, path, deps, append([]string{"--non-interactive", "--skip-browser"}, step.args...)...); err != nil {
			t.Fatalf("init %v: %v\n%s", step.args, err, out)
		}
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Browser.EZproxyPrefix != step.want {
			t.Fatalf("init %v: ezproxy_prefix = %q, want %q", step.args, cfg.Browser.EZproxyPrefix, step.want)
		}
	}
	if _, err := runInitForTest(t, path, deps, "--non-interactive", "--skip-browser", "--ezproxy-prefix", "https://library.example.edu/"); err == nil {
		t.Fatal("init accepted a URL that is no EZproxy prefix")
	}
}

func TestInitPrintsDocumentDeliveryVerdict(t *testing.T) {
	rows := []struct {
		name       string
		legalBasis string
		want       []string
		absent     []string
	}{
		{
			name:       "clean illiad profile is auto-capable",
			legalBasis: "institution_policy",
			want:       []string{"AUTO-CAPABLE for digital_journal_article", "no recorded live acceptance"},
			absent:     []string{"PREFILL ONLY"},
		},
		{
			name:       "copyright_act_s49 profile is prefill-only",
			legalBasis: "copyright_act_s49",
			want:       []string{"PREFILL ONLY", "your institution requires a copyright declaration on every digital-copy request"},
		},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			home := initHome(t)
			path := filepath.Join(home, ".config", "papio", "config.toml")
			deps := initTestDependencies(t, home)
			if out, err := runInitForTest(t, path, deps, "--non-interactive", "--email", "reader@example.test", "--skip-browser"); err != nil {
				t.Fatalf("first init: %v\n%s", err, out)
			}
			cfg, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Browser.OpenURLBase = "https://resolver.example.edu/openurl"
			cfg.Browser.DocumentDelivery = &config.DocumentDelivery{
				Kind:              "illiad",
				SubmitPolicy:      "auto_if_unconditional",
				RequestClasses:    []string{"digital_journal_article"},
				LegalBasis:        row.legalBasis,
				PatronAttestation: "not_required",
				PatronFeePolicy:   "zero_standard",
				APIKey:            "issued-by-institution",
				PatronRef:         "patron-ref-123",
			}
			if err := config.Save(cfg, path); err != nil {
				t.Fatalf("save document delivery config: %v", err)
			}

			out, err := runInitForTest(t, path, deps, "--non-interactive", "--skip-browser")
			if err != nil {
				t.Fatalf("rerun init: %v\n%s", err, out)
			}
			for _, want := range row.want {
				if !strings.Contains(out, want) {
					t.Fatalf("init output missing %q:\n%s", want, out)
				}
			}
			for _, absent := range row.absent {
				if strings.Contains(out, absent) {
					t.Fatalf("init output must not contain %q:\n%s", absent, out)
				}
			}
		})
	}
}

func TestInitPrintsNoDeliveryVerdictWithoutConfig(t *testing.T) {
	home := initHome(t)
	path := filepath.Join(home, ".config", "papio", "config.toml")
	deps := initTestDependencies(t, home)

	out, err := runInitForTest(t, path, deps, "--non-interactive", "--email", "reader@example.test", "--skip-browser")
	if err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	if strings.Contains(out, "AUTO-CAPABLE") || strings.Contains(out, "PREFILL ONLY") || strings.Contains(out, "Document delivery") {
		t.Fatalf("init must print nothing when no profile has document_delivery configured:\n%s", out)
	}
}

func TestInitPreservesConcurrentCredentialBinding(t *testing.T) {
	home := initHome(t)
	path := filepath.Join(home, ".config", "papio", "config.toml")
	load := isolatedInitConfigLoader(t, home)
	cfg, _, err := load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := config.Save(cfg, path); err != nil {
		t.Fatal(err)
	}
	const reference = "keyring:0123456789abcdef0123456789abcdef"
	deps := initTestDependencies(t, home)
	deps.LoadConfig = func(path string) (config.Config, bool, error) {
		stale, exists, err := load(path)
		if err != nil {
			return stale, exists, err
		}
		current, err := config.Load(path)
		if err != nil {
			return stale, exists, err
		}
		source := current.Sources[config.SourceOpenAlex]
		source.CredentialRef = reference
		current.Sources[config.SourceOpenAlex] = source
		return stale, exists, config.Save(current, path)
	}
	bootstrapped := false
	deps.Bootstrap = func(context.Context, config.Config) (io.Closer, error) {
		bootstrapped = true
		return initTestCloser{}, nil
	}
	_, err = runInitForTest(t, path, deps, "--non-interactive", "--email", "reader@example.test", "--skip-browser")
	if !errors.Is(err, config.ErrConfigChanged) {
		t.Errorf("concurrent config edit: got %v, want ErrConfigChanged", err)
	}
	current, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if current.Sources[config.SourceOpenAlex].CredentialRef != reference {
		t.Fatal("init overwrote the concurrent credential binding")
	}
	if bootstrapped {
		t.Fatal("init continued after a concurrent configuration change")
	}
}
