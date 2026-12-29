// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/mail"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"papio/internal/bootstrap"
	"papio/internal/config"
	"papio/internal/delivery"
	"papio/internal/doctor"
	"papio/internal/institution"
	"papio/internal/resolvers/libkey"
)

const zotioVersionTimeout = 5 * time.Second

type initBootstrapper func(context.Context, config.Config) (io.Closer, error)
type initZotioChecker func(context.Context, string) error
type initNativeInstaller func(config.Config) error
type initDoctorRunner func(context.Context, *options) (doctor.Report, error)

type initDependencies struct {
	LoadConfig     func(string) (config.Config, bool, error)
	Libraries      func(context.Context, config.Config, config.Source) ([]libkey.Library, error)
	ReadLibKey     func(io.Reader, io.Writer, string) (string, error)
	Bootstrap      initBootstrapper
	CheckZotio     initZotioChecker
	InstallNative  initNativeInstaller
	RunDoctor      initDoctorRunner
	InstallService func(context.Context, *options, config.Config) (string, error)
}

func defaultInitDependencies() initDependencies {
	return initDependencies{
		Libraries:  libkey.Libraries,
		ReadLibKey: readInitLibKey,
		Bootstrap: func(ctx context.Context, cfg config.Config) (io.Closer, error) {
			return bootstrap.New(ctx, cfg)
		},
		CheckZotio:     checkZotioVersion,
		InstallService: installInitService,
		InstallNative: func(cfg config.Config) error {
			_, err := installNativeHost(cfg, manifestScope{})
			return err
		},
		RunDoctor: func(ctx context.Context, opt *options) (doctor.Report, error) {
			// The daemon RPC covers readiness checks only; the extension,
			// native-host, and zotio checks the summary and gating rely on
			// come from the CLI-side integration pass. opt.call above has
			// already autostarted the daemon, so the existing-daemon probe
			// used by the integration dependencies succeeds.
			var report doctor.Report
			if err := opt.call(ctx, "doctor.run", struct{}{}, &report); err != nil {
				return report, err
			}
			integration := doctor.RunIntegration(ctx, defaultDoctorDependencies(opt))
			report.Checks = append(report.Checks, integration.Checks...)
			report.OK = report.OK && integration.OK
			return report, nil
		},
	}
}

// newInitCommand builds the guided, idempotent first-run setup command.
func newInitCommand(opt *options) *cobra.Command {
	return newInitCommandWithDependencies(opt, defaultInitDependencies())
}

func newInitCommandWithDependencies(opt *options, deps initDependencies) *cobra.Command {
	var checkUpdates, nonInteractive, skipBrowser, installService bool
	var email, zotioPath, attachmentMode string
	var institutionURL, openurlBase, shibbolethEntityID, proquestAccountID, libkeyLibraryID string
	var extensionID, firefoxExtensionID string
	var resolver, institutionName, openAthensDomain, ezproxyPrefix, libkeyMode, keyScope string

	command := &cobra.Command{
		Use:         "init",
		Short:       "Set up papio for a first run",
		Annotations: map[string]string{"mcp:hidden": "true"},
		Args:        cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if deps.Bootstrap == nil || deps.CheckZotio == nil || deps.InstallNative == nil || deps.RunDoctor == nil {
				return fmt.Errorf("init command dependencies are incomplete")
			}
			return runInit(cmd, opt, deps, initOptions{
				nonInteractive:     nonInteractive,
				skipBrowser:        skipBrowser,
				email:              email,
				zotioPath:          zotioPath,
				attachmentMode:     attachmentMode,
				institutionURL:     institutionURL,
				openurlBase:        openurlBase,
				shibbolethEntityID: shibbolethEntityID,
				proquestAccountID:  proquestAccountID,
				libkeyLibraryID:    libkeyLibraryID,
				resolver:           resolver,
				institutionName:    institutionName,
				openAthensDomain:   openAthensDomain,
				ezproxyPrefix:      ezproxyPrefix,
				libkeyMode:         libkeyMode,
				keyScope:           keyScope,
				extensionID:        extensionID,
				firefoxExtensionID: firefoxExtensionID,
				checkUpdates:       checkUpdates,
				installService:     installService,
				emailSet:           cmd.Flags().Changed("email"),
				zotioPathSet:       cmd.Flags().Changed("zotio-path"),
				attachmentSet:      cmd.Flags().Changed("attachment-mode"),
				institutionURLSet:  cmd.Flags().Changed("institution-url"),
				openurlBaseSet:     cmd.Flags().Changed("openurl-base"),
				entityIDSet:        cmd.Flags().Changed("shibboleth-entity-id"),
				proquestSet:        cmd.Flags().Changed("proquest-account-id"),
				libkeySet:          cmd.Flags().Changed("libkey-library-id"),
				extensionIDSet:     cmd.Flags().Changed("extension-id"),
				firefoxIDSet:       cmd.Flags().Changed("firefox-extension-id"),
				checkUpdatesSet:    cmd.Flags().Changed("check-updates"),
			})
		},
	}
	command.Flags().BoolVar(&nonInteractive, "non-interactive", false, "do not prompt; retain existing values unless a flag overrides them")
	command.Flags().StringVar(&email, "email", "", "contact email for polite API pools")
	command.Flags().StringVar(&zotioPath, "zotio-path", "", "zotio executable path")
	command.Flags().StringVar(&attachmentMode, "attachment-mode", "", "zotio attachment mode: stored or linked-file")
	command.Flags().StringVar(&institutionURL, "institution-url", "", "library discovery or resolver URL; papio derives the OpenURL base")
	command.Flags().StringVar(&openurlBase, "openurl-base", "", "institution OpenURL resolver base URL")
	command.Flags().StringVar(&shibbolethEntityID, "shibboleth-entity-id", "", "Shibboleth IdP entityID for federated login-routing")
	command.Flags().StringVar(&proquestAccountID, "proquest-account-id", "", "ProQuest account id, or a ProQuest URL containing accountid=")
	command.Flags().StringVar(&resolver, "resolver", "default", "create or update this institutional resolver profile")
	command.Flags().StringVar(&institutionName, "institution-name", "", "institution name for sign-in and LibKey library matching")
	command.Flags().StringVar(&openAthensDomain, "openathens-domain", "", "OpenAthens sign-in domain (takes precedence over EZproxy; blank disables)")
	command.Flags().StringVar(&ezproxyPrefix, "ezproxy-prefix", "", "EZproxy login prefix or a library link that starts with it (blank disables)")
	command.Flags().StringVar(&libkeyLibraryID, "libkey-library-id", "", "numeric Third Iron library id or BrowZine/LibKey.io URL containing /libraries/<id> (blank disables)")
	command.Flags().StringVar(&libkeyMode, "libkey-mode", "", "LibKey routing: off, link (keyless), or api (requires a Third Iron key)")
	command.Flags().StringVar(&keyScope, "libkey-key-scope", "shared", "where to save a new Third Iron key from the terminal or PAPIO_LIBKEY_API_KEY: shared or profile")
	command.Flags().StringVar(&extensionID, "extension-id", "", "Chrome extension ID allowed to reach the native host, or an unpacked extension folder path (papio computes its ID)")
	command.Flags().StringVar(&firefoxExtensionID, "firefox-extension-id", "", "Firefox add-on ID allowed to reach the native host")
	command.Flags().BoolVar(&skipBrowser, "skip-browser", false, "skip Chrome extension and native-host setup")
	command.Flags().BoolVar(&checkUpdates, "check-updates", true, "check for papio and zotio updates once a day via GitHub releases (sends nothing else)")
	command.Flags().BoolVar(&installService, "install-service", false, "run the daemon as a background service that starts when you sign in (see papio daemon install)")
	return command
}

type initOptions struct {
	nonInteractive     bool
	skipBrowser        bool
	email              string
	zotioPath          string
	attachmentMode     string
	institutionURL     string
	openurlBase        string
	shibbolethEntityID string
	proquestAccountID  string
	libkeyLibraryID    string
	resolver           string
	institutionName    string
	openAthensDomain   string
	ezproxyPrefix      string
	libkeyMode         string
	keyScope           string
	libkeyNote         string
	extensionID        string
	firefoxExtensionID string
	checkUpdates       bool
	emailSet           bool
	zotioPathSet       bool
	attachmentSet      bool
	institutionURLSet  bool
	openurlBaseSet     bool
	entityIDSet        bool
	proquestSet        bool
	libkeySet          bool
	extensionIDSet     bool
	firefoxIDSet       bool
	checkUpdatesSet    bool
	installService     bool
}

func runInit(cmd *cobra.Command, opt *options, deps initDependencies, input initOptions) error {
	// Flag errors are usage errors: refuse them before any progress line, so
	// --json callers get the invalid_argument object on a clean stdout.
	if input.attachmentSet && input.attachmentMode != "stored" && input.attachmentMode != "linked-file" {
		return usagef("--attachment-mode must be stored or linked-file")
	}
	if input.resolver == "" {
		return usagef("--resolver requires a profile name")
	}
	if input.keyScope != "shared" && input.keyScope != "profile" {
		return usagef("--libkey-key-scope must be shared or profile")
	}
	if cmd.Flags().Changed("libkey-mode") {
		switch input.libkeyMode {
		case config.LibKeyModeOff, config.LibKeyModeLink, config.LibKeyModeAPI:
		default:
			return usagef("--libkey-mode must be off, link or api")
		}
	}
	if input.institutionURLSet && input.openurlBaseSet {
		return usagef("--institution-url and --openurl-base cannot be used together")
	}
	path := opt.configPath
	if path == "" {
		path = filepath.Join(config.Dir(), "config.toml")
	}
	loadConfig := deps.LoadConfig
	if loadConfig == nil {
		loadConfig = initConfig
	}
	snapshot, err := config.ReadSnapshot(path)
	if err != nil {
		return initRequiredFailure(opt.out, "Configuration", err)
	}
	cfg, exists, err := loadConfig(path)
	if err != nil {
		return initRequiredFailure(opt.out, "Configuration", err)
	}
	key := takeLibKeyEnvironmentKey(cfg)
	if err := applyInitConfig(cmd, opt.out, &cfg, exists, &input, deps, key); err != nil {
		return initRequiredFailure(opt.out, "Configuration", err)
	}
	writeDeliveryGateVerdicts(opt.out, cfg)
	backup, err := config.SaveIfUnchangedWithBackup(cfg, path, snapshot)
	if err != nil {
		return initRequiredFailure(opt.out, "Configuration", err)
	}
	cfg, err = config.Load(path)
	if err != nil {
		return initRequiredFailure(opt.out, "Configuration", err)
	}
	if !input.nonInteractive {
		fmt.Fprintln(opt.out)
	}
	initLine(opt.out, true, "Configuration", "wrote "+cfg.Path+backupNotice(path, backup, "; "))
	if input.libkeyNote != "" {
		initLine(opt.out, true, "LibKey", input.libkeyNote)
	}

	system, err := deps.Bootstrap(cmd.Context(), cfg)
	if err != nil {
		return initRequiredFailure(opt.out, "Data", fmt.Errorf("apply migrations: %w", err))
	}
	if err := system.Close(); err != nil {
		return initRequiredFailure(opt.out, "Data", fmt.Errorf("close migration bootstrap: %w", err))
	}
	initLine(opt.out, true, "Data", "created "+cfg.DataDir+" and applied migrations")

	writeAdoptionRootLine(opt.out, cfg)

	if cfg.Zotio.Executable == "" {
		initLine(opt.out, true, "zotio", "skipped (Zotero import disabled)")
	} else if err := deps.CheckZotio(cmd.Context(), cfg.Zotio.Executable); err != nil {
		initLine(opt.out, false, "zotio", fmt.Sprintf("%v; Zotero features are disabled. Run papio init --zotio-path <path> with the zotio executable.", err))
	} else {
		initLine(opt.out, true, "zotio", "version command succeeded at "+cfg.Zotio.Executable)
	}

	browserInstalled := false
	if input.skipBrowser {
		initLine(opt.out, true, "Browser", "skipped")
	} else if err := deps.InstallNative(cfg); err != nil {
		initLine(opt.out, false, "Browser", fmt.Sprintf("native-host install: %v", err))
		writeBrowserInstructions(opt.out, cfg)
	} else {
		initLine(opt.out, true, "Browser", "native messaging host installed")
		browserInstalled = true
	}

	// Before the doctor step, which would otherwise start a daemon that the
	// service then has to replace. papio works without the service, so a
	// failure here is reported and setup goes on.
	if input.installService && deps.InstallService != nil {
		if detail, err := deps.InstallService(cmd.Context(), opt, cfg); err != nil {
			initLine(opt.out, false, "Service", fmt.Sprintf("%v; try again with papio daemon install", err))
		} else {
			initLine(opt.out, true, "Service", detail)
		}
	}

	// A daemon that cannot start, or a doctor that finds a failing check,
	// leaves the installation unable to acquire anything, so init prints its
	// next step and then fails: a setup script that checks the exit status
	// must not go on to acquisition. Warnings (an extension not connected
	// yet, an optional integration) keep report.OK and still succeed.
	report, err := deps.RunDoctor(cmd.Context(), opt)
	if err != nil {
		initLine(opt.out, false, "Daemon and doctor", fmt.Sprintf("%v", err))
		if browserInstalled {
			writeBrowserInstructions(opt.out, cfg)
		}
		fmt.Fprintf(opt.out, "\nNext: check the daemon log (%s), then re-run papio init\n", filepath.Join(cfg.DataDir, "daemon.log"))
		return fmt.Errorf("init: daemon and doctor step failed: %w", err)
	}
	if report.OK {
		initLine(opt.out, true, "Daemon and doctor", "daemon autostarted")
	} else {
		initLine(opt.out, false, "Daemon and doctor", "daemon autostarted; doctor reported failures")
	}
	// Setup instructions only when the extension is not already talking to
	// the daemon — a healthy re-run should not re-print install steps.
	if browserInstalled && !initExtensionHealthy(report) {
		writeBrowserInstructions(opt.out, cfg)
	}
	// Init already succeeded or failed step by step above; the full PASS table
	// is noise here. Summarize, show only what needs attention, and point at
	// `papio doctor` for the rest.
	writeInitDoctorSummary(opt.out, report)
	if report.OK && !input.skipBrowser && len(cfg.ResolverNames()) > 0 {
		fmt.Fprintln(opt.out, "For unattended library access, run: papio doctor --unattended")
	}
	fmt.Fprintln(opt.out, "\nNext: "+initNextAction(input, report))
	if !report.OK {
		return fmt.Errorf("init: %w", errDoctorFailed)
	}
	return nil
}

// writeAdoptionRootLine creates the browser adoption root and says plainly
// what happened.
//
// Creating it during setup rather than lazily in the daemon is deliberate and
// macOS-specific. The default root lives inside the user's Downloads folder,
// which is TCC-protected, and a background daemon that is the first process
// to open it does not receive a clean EPERM: its open(2) blocks in-kernel
// waiting on a consent decision it can never answer, and the process then
// ignores SIGTERM. `papio init` is interactive and user-launched, so it is
// the one context that can pay that prompt, once. On Linux and Windows there
// is no TCC and this is an ordinary MkdirAll.
//
// A failure here never aborts setup — everything else is still worth doing —
// but it is never dressed up as success either. Adoption cannot work until
// the directory exists and is reachable by browser steering, and the line
// says exactly that plus the fix.
func writeAdoptionRootLine(out io.Writer, cfg config.Config) {
	root := cfg.EffectiveAdoptionRoot()
	if err := os.MkdirAll(root, 0o700); err != nil {
		initLine(out, false, "Downloads", fmt.Sprintf(
			"could not create %s: %v. Browser downloads cannot be adopted until it exists%s",
			root, err, adoptionRootGrantHint()))
		return
	}
	if !config.BrowserSteerableAdoptionRoot(root) {
		initLine(out, false, "Downloads", fmt.Sprintf(
			"created %s, but the browser can only steer downloads into a %q directory inside its own download folder, so nothing will be adopted. "+
				"Clear download_adoption_root to use %s, or point it at <your browser download folder>/%s",
			root, config.AdoptionDirName, config.DefaultAdoptionRoot(), config.AdoptionDirName))
		return
	}
	initLine(out, true, "Downloads", root+" is ready for browser downloads")
}

// adoptionRootGrantHint names the macOS consent step that is the usual cause
// of a failed adoption-root creation, and stays silent where TCC does not
// exist.
func adoptionRootGrantHint() string {
	if runtime.GOOS != "darwin" {
		return ""
	}
	return ". On macOS this is usually the Files and Folders privacy prompt: " +
		"grant this terminal (and the papio binary) access in System Settings \u2192 Privacy & Security"
}

// initExtensionHealthy reports whether doctor saw a connected, current
// extension.
func initExtensionHealthy(report doctor.Report) bool {
	for _, check := range report.Checks {
		if check.Name == "extension" {
			return check.Status == doctor.Pass
		}
	}
	return false
}

// writeInitDoctorSummary prints one summary line plus any WARN/FAIL checks.
// SKIPs are deliberate states (optional integrations, disabled update
// checks), so they are counted but never presented as needing attention.
func writeInitDoctorSummary(out io.Writer, report doctor.Report) {
	passed, skipped := 0, 0
	attention := make([]doctor.Check, 0, 4)
	for _, check := range report.Checks {
		switch check.Status {
		case doctor.Pass:
			passed++
			if check.Name == "extension" && check.Remediation != "" {
				fmt.Fprintln(out, "Browser profile:", browserProfileHint)
			}
		case doctor.Skip:
			skipped++
		default:
			attention = append(attention, check)
		}
	}
	fmt.Fprintf(out, "doctor: %d checks passed", passed)
	if skipped > 0 {
		fmt.Fprintf(out, ", %d skipped", skipped)
	}
	switch len(attention) {
	case 0:
		fmt.Fprintln(out, "")
		return
	case 1:
		fmt.Fprint(out, ", 1 check needs attention (full table: papio doctor)\n")
	default:
		fmt.Fprintf(out, ", %d checks need attention (full table: papio doctor)\n", len(attention))
	}
	for _, check := range attention {
		fmt.Fprintf(out, "  %-4s %s — %s\n", strings.ToUpper(check.Status), check.Name, check.Detail)
		if check.Remediation != "" {
			fmt.Fprintf(out, "       fix: %s\n", check.Remediation)
		}
	}
}

// initNextAction picks exactly one suggested next step, in order of what the
// report proves: failures trump everything, a healthy extension means
// acquisition works regardless of how this run was invoked, a missing or
// unhealthy extension routes to setup, and only then does --skip-browser
// imply an OA-only footing.
func initNextAction(input initOptions, report doctor.Report) string {
	extension := ""
	for _, check := range report.Checks {
		if check.Status == doctor.Fail {
			return "papio doctor"
		}
		if check.Name == "extension" {
			extension = check.Status
		}
	}
	switch {
	case extension == doctor.Pass:
		return `papio acquire "<doi>" --wait   (or: papio status)`
	case input.skipBrowser:
		return `papio acquire "<doi>" --wait   (OA-only until browser integration is set up)`
	case extension != "":
		return "install the papio extension (see Browser setup above), then: papio doctor"
	}
	return `papio acquire "<doi>" --wait   (or: papio status)`
}

func initConfig(path string) (config.Config, bool, error) {
	_, err := os.Stat(path)
	switch {
	case err == nil:
		cfg, err := config.Load(path)
		return cfg, true, err
	case os.IsNotExist(err):
		cfg := config.Default()
		// The guided setup's conservative default keeps acquisition policy explicit
		// and valid without enabling automation beyond the safest baseline.
		cfg.AccessMode = config.ModeConservative
		return cfg, false, nil
	default:
		return config.Config{}, false, fmt.Errorf("stat config %s: %w", path, err)
	}
}

// writeDeliveryGateVerdicts prints ADR-0017 Decision 3C's compiled gate
// verdict for every institution profile (default and/or named) with
// document_delivery configured, before the config is saved: "An operator
// must never enable auto_if_unconditional in good faith and wait for a path
// that cannot fire." It is a pure display step — init prompts for nothing
// here — driven entirely by CompileGateProfile, since init has no store
// open yet. Prints nothing when no profile has document_delivery set.
func writeDeliveryGateVerdicts(out io.Writer, cfg config.Config) {
	names := configuredDeliveryProfiles(cfg)
	if len(names) == 0 {
		return
	}
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Document delivery (ADR-0017 Decision 3C — compiled gate verdict):")
	for _, name := range names {
		inst, _ := cfg.InstitutionFor(name)
		writeDeliveryGateVerdict(out, name, delivery.CompileGateProfile(inst, name))
	}
}

// configuredDeliveryProfiles returns the institution profiles (default
// and/or named) with document_delivery configured, sorted for deterministic
// output.
func configuredDeliveryProfiles(cfg config.Config) []string {
	var names []string
	if cfg.Browser.DocumentDelivery != nil {
		names = append(names, "default")
	}
	for name, inst := range cfg.Browser.Resolvers {
		if inst.DocumentDelivery != nil {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// writeDeliveryGateVerdict prints one profile's compiled Decision 3A answer.
// CompileGateProfile is pure and never itself observes recorded live
// acceptance (Decision 3A's third hard rule: "An auto_capable compile
// additionally requires recorded live acceptance"), so a profile that is
// otherwise completely clean compiles to prefill_only with exactly one
// blocker whose evidence is "no recorded live acceptance". init renders
// that specific case as the AUTO-CAPABLE-shaped block Decision 3C
// describes — every other static condition already holds — with its last
// evidence line spelling out the one remaining gap, never as a false,
// unconditional AUTO-CAPABLE.
func writeDeliveryGateVerdict(out io.Writer, name string, profile delivery.GateProfile) {
	fmt.Fprintf(out, "  %s (provider: %s):\n", name, profile.Provider)
	if onlyMissingLiveAcceptance(profile) {
		classes := strings.Join(sortedDeliveryClasses(profile.SupportedRequestClasses), ", ")
		fmt.Fprintf(out, "    AUTO-CAPABLE for %s\n", classes)
		fmt.Fprintln(out, "    evidence:")
		fmt.Fprintf(out, "      - submit_policy is %q\n", profile.SubmitPolicy)
		fmt.Fprintf(out, "      - patron_fee_policy is %q (zero patron charge)\n", profile.PatronFeePolicy)
		fmt.Fprintln(out, "      - api_key and patron_ref are configured")
		fmt.Fprintln(out, "      - not yet: no recorded live acceptance — complete one supervised submit-and-reconcile against this deployment, then record it, before papio will actually auto-submit")
		return
	}
	fmt.Fprintln(out, "    PREFILL ONLY")
	for _, b := range profile.Blockers {
		fmt.Fprintf(out, "      - %s\n", deliveryBlockerText(b))
	}
}

// onlyMissingLiveAcceptance reports whether a compiled profile's single
// outstanding blocker is CompileGateProfile's always-appended stand-in for
// unobserved live acceptance (internal/delivery/gate.go's
// evidenceNoLiveAcceptance) — the one gap only a store-backed caller
// (Service.ResolveGateProfile) can ever close.
func onlyMissingLiveAcceptance(p delivery.GateProfile) bool {
	return len(p.Blockers) == 1 &&
		p.Blockers[0].Code == delivery.BlockerProviderNotAutoCapable &&
		p.Blockers[0].Evidence == "no recorded live acceptance"
}

func sortedDeliveryClasses(classes map[string]bool) []string {
	names := make([]string, 0, len(classes))
	for name := range classes {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// deliveryBlockerText maps ADR-0017 Decision 3A's closed 13-code blocker
// vocabulary to the human-readable sentence init prints for it (Decision
// 3C: "PREFILL ONLY with the specific blocker").
func deliveryBlockerText(b delivery.Blocker) string {
	switch b.Code {
	case delivery.BlockerProviderNotImplemented:
		return "papio has no delivery adapter for this provider"
	case delivery.BlockerProviderNotAutoCapable:
		if b.Evidence == "no recorded live acceptance" {
			return "papio has not yet completed one supervised submit-and-reconcile against this deployment (no recorded live acceptance)"
		}
		return "this delivery route only opens a prefilled request form; it has no automatic submission-and-reconciliation contract"
	case delivery.BlockerAPICredentialMissing:
		return "the institution-issued API key is not configured"
	case delivery.BlockerPatronMappingUnverified:
		return "the patron reference used to map requests to your account is not configured"
	case delivery.BlockerRequestClassUnsupported:
		return "none of the configured request classes are supported for automatic submission (v1: digital journal articles only)"
	case delivery.BlockerPerRequestLogin:
		return "your institution requires a login step on every request before it can be created"
	case delivery.BlockerPerRequestTerms:
		return "your institution requires a per-request terms declaration before a request can be created"
	case delivery.BlockerPerRequestCopyrightDeclaration:
		return "your institution requires a copyright declaration on every digital-copy request"
	case delivery.BlockerPerRequestPurposeStatement:
		return "your institution requires a per-request purpose statement before a request can be created"
	case delivery.BlockerPatronFeeNotZero:
		return "your institution charges a per-request patron fee, so requests cannot be auto-submitted"
	case delivery.BlockerPatronFeeUnknown:
		return "the patron fee policy is not declared, so papio cannot confirm requests are free"
	case delivery.BlockerReconciliationUnavailable:
		return "this provider has no reconciliation support, so a submitted request could never be confirmed"
	case delivery.BlockerInstitutionPolicyUnknown:
		return "a required policy declaration is missing or not recognized"
	default:
		return b.Evidence
	}
}

func applyInitConfig(cmd *cobra.Command, out io.Writer, cfg *config.Config, exists bool, input *initOptions, deps initDependencies, key string) error {
	reader := bufio.NewReader(cmd.InOrStdin())
	sections := newInitSections(out, input.skipBrowser)
	if !input.nonInteractive {
		sections.header("Contact", "Used for polite API pools (Unpaywall, OpenAlex) and, if you add it to discovery.sources, PubMed.")
		if !input.emailSet {
			value, err := initPrompt(reader, out, "email", cfg.Email)
			if err != nil {
				return err
			}
			cfg.Email = value
		}
		if !exists && cfg.AccessMode == "" {
			cfg.AccessMode = config.ModeConservative
		}
	}
	if input.emailSet {
		cfg.Email = strings.TrimSpace(input.email)
	}
	if err := validateInitEmail(cfg.Email); err != nil {
		return err
	}

	if !input.nonInteractive {
		sections.header("zotio", "Use zotio to import papers into Zotero. Choose stored to copy PDFs into Zotero or linked-file to keep them in papio. Enter none to skip Zotero.")
		if !input.zotioPathSet {
			zotioDefault, zotioSource := cfg.Zotio.Executable, ""
			// A bare command name is autodiscovered so the prompt shows the
			// real binary instead of asking the user to know their PATH.
			if exists && zotioDefault == "" {
				zotioDefault = "none"
			} else if !strings.Contains(zotioDefault, string(os.PathSeparator)) {
				lookup := zotioDefault
				if lookup == "" {
					lookup = "zotio"
				}
				if resolved, err := exec.LookPath(lookup); err == nil {
					zotioDefault, zotioSource = resolved, "found on PATH"
				}
			}
			value, err := initPromptSourced(reader, out, "zotio executable (or none)", zotioDefault, zotioSource)
			if err != nil {
				return err
			}
			cfg.Zotio.Executable = value
			if strings.EqualFold(value, "none") {
				cfg.Zotio.Executable = ""
			}
		}
	}
	if input.zotioPathSet {
		cfg.Zotio.Executable = strings.TrimSpace(input.zotioPath)
	}
	if cfg.Zotio.Executable == "" {
		cfg.Zotio.AutoImport = false
		cfg.Zotio.ExceptionTags = false
		cfg.Zotio.RetractionTags = false
	} else if !input.nonInteractive && !input.attachmentSet {
		value, err := initPrompt(reader, out, "attachment mode (stored/linked-file)", cfg.Zotio.AttachmentMode)
		if err != nil {
			return err
		}
		cfg.Zotio.AttachmentMode = value
	}
	if input.attachmentSet {
		cfg.Zotio.AttachmentMode = input.attachmentMode
	}

	if !input.nonInteractive && !input.skipBrowser {
		explain := "Institutional access runs in a supported signed-in browser: Chrome, Edge, Brave, Vivaldi, Opera, Chromium, or Firefox."
		if detected := detectBrowsersBounded(300 * time.Millisecond); len(detected) > 0 {
			explain += " Detected: " + strings.Join(detected, ", ") + "."
		}
		sections.header("Browser", explain)
		yes, err := initYesNo(reader, out, "Install browser integration?", true)
		if err != nil {
			return err
		}
		if !yes {
			input.skipBrowser = true
			// The Institution section is skipped with the browser; advance
			// its slot so the final section still renders the full count.
			sections.index++
		}
	}

	// Browser extension identity: the native host only accepts these exact
	// extension IDs. Both browsers now have fixed IDs for the published
	// packages — the Chrome Web Store item and the built Firefox add-on — so
	// both default to the known value and work on the first run. Only an
	// unpacked development build carries a machine-specific Chrome ID; paste
	// the one shown at chrome://extensions (or pass --extension-id) in that
	// case. An empty value leaves that browser's bridge disabled.
	if !input.nonInteractive && !input.skipBrowser {
		_, dim := initStyle(out)
		fmt.Fprintf(out, "  %s\n", dim("Web Store installs use the default ID; unpacked builds: paste the ID from chrome://extensions, or the extension folder path and papio computes it."))
		if !input.extensionIDSet {
			chromeDefault := cfg.Browser.ExtensionID
			if chromeDefault == "" {
				chromeDefault = defaultChromeExtensionID
			}
			value, err := initPrompt(reader, out, "Chrome extension ID", chromeDefault)
			if err != nil {
				return err
			}
			id, computedFrom, err := resolveChromeExtensionID(value)
			if err != nil {
				return err
			}
			if computedFrom != "" {
				initLine(out, true, "Browser", "computed unpacked extension ID "+id+" from "+computedFrom)
			}
			cfg.Browser.ExtensionID = id
		}
		if !input.firefoxIDSet {
			firefoxDefault := cfg.Browser.FirefoxExtensionID
			if firefoxDefault == "" {
				firefoxDefault = defaultFirefoxExtensionID
			}
			value, err := initPrompt(reader, out, "Firefox add-on ID (blank to skip Firefox)", firefoxDefault)
			if err != nil {
				return err
			}
			cfg.Browser.FirefoxExtensionID = value
		}
	}

	// Institution: derive a library's OpenURL resolver and optional ProQuest
	// account id from either an explicit discovery URL or guided input.
	inst, _ := cfg.InstitutionFor(input.resolver)
	if input.openurlBaseSet {
		inst.OpenURLBase = strings.TrimSpace(input.openurlBase)
	}
	if input.institutionURLSet {
		discovery, err := institution.Discover(input.institutionURL)
		if err != nil {
			return err
		}
		if discovery.OpenURLBase == "" {
			return fmt.Errorf("%s", discovery.Note)
		}
		inst.OpenURLBase = discovery.OpenURLBase
		if !input.proquestSet && inst.ProquestAccountID == "" {
			inst.ProquestAccountID = discovery.ProquestAccountID
		}
		initLine(out, true, "Institution", discovery.Note)
	}

	if !input.nonInteractive && !input.skipBrowser {
		sections.header("Institution", "Paste your library's discovery/search URL — papio derives the resolver. Blank to skip.")
		if !input.openurlBaseSet && !input.institutionURLSet {
			defaultValue, defaultSource := inst.OpenURLBase, ""
			if defaultValue != "" {
				defaultSource = "keep current"
			} else if resolver, ok := institution.ZoteroResolver(); ok {
				defaultValue, defaultSource = resolver, "from Zotero"
			}
			value, err := initPromptSourced(reader, out, "resolver", defaultValue, defaultSource)
			if err != nil {
				return err
			}
			if value != "" {
				discovery, err := institution.Discover(value)
				if err == nil && discovery.OpenURLBase != "" {
					if discovery.OpenURLBase != value {
						initLine(out, true, "Institution", discovery.Note)
					}
					inst.OpenURLBase = discovery.OpenURLBase
					if !input.proquestSet && inst.ProquestAccountID == "" {
						inst.ProquestAccountID = discovery.ProquestAccountID
					}
				} else {
					guidance := discovery.Note
					if err != nil {
						guidance = err.Error()
					}
					retry, err := initPrompt(reader, out, guidance, "")
					if err != nil {
						return err
					}
					if retry == "" {
						inst.OpenURLBase = ""
					} else if !isHTTPSURL(retry) {
						return fmt.Errorf("%s", guidance)
					} else {
						inst.OpenURLBase = retry
					}
				}
			}
		}
		if inst.OpenURLBase != "" {
			if !input.entityIDSet {
				value, err := initPrompt(reader, out, "Shibboleth IdP entityID (blank to skip)", inst.ShibbolethEntityID)
				if err != nil {
					return err
				}
				inst.ShibbolethEntityID = value
			}
			if !input.proquestSet {
				raw, err := initPrompt(reader, out, "ProQuest account id or URL with accountid= (blank to skip)", inst.ProquestAccountID)
				if err != nil {
					return err
				}
				id, err := proquestAccountIDFromInput(raw)
				if err != nil {
					return err
				}
				inst.ProquestAccountID = id
			}
		}
	}
	if input.entityIDSet {
		inst.ShibbolethEntityID = strings.TrimSpace(input.shibbolethEntityID)
	}
	if input.proquestSet {
		id, err := proquestAccountIDFromInput(input.proquestAccountID)
		if err != nil {
			return err
		}
		inst.ProquestAccountID = id
	}
	if err := input.configureAccess(cmd, reader, out, deps, cfg, &inst, key); err != nil {
		return err
	}
	if input.extensionIDSet {
		id, computedFrom, err := resolveChromeExtensionID(input.extensionID)
		if err != nil {
			return err
		}
		if computedFrom != "" {
			initLine(out, true, "Browser", "computed unpacked extension ID "+id+" from "+computedFrom)
		}
		cfg.Browser.ExtensionID = id
	}
	if input.firefoxIDSet {
		cfg.Browser.FirefoxExtensionID = strings.TrimSpace(input.firefoxExtensionID)
	}
	if input.nonInteractive {
		if !exists || input.checkUpdatesSet {
			cfg.Updates.Check = input.checkUpdates
		}
	} else if input.checkUpdatesSet {
		cfg.Updates.Check = input.checkUpdates
	} else {
		sections.header("Updates", "Queries GitHub releases only; nothing else is sent.")
		enabled, err := initYesNo(reader, out, "Check for papio and zotio updates once a day?", true)
		if err != nil {
			return err
		}
		cfg.Updates.Check = enabled
	}
	return nil
}

// initStyle returns ANSI wrappers when out is an interactive terminal and
// NO_COLOR is unset; otherwise both are identity. Tests write to buffers and
// therefore always see plain text.
func initStyle(out io.Writer) (bold, dim func(string) string) {
	plain := func(s string) string { return s }
	bold, dim = plain, plain
	f, ok := out.(*os.File)
	if !ok || os.Getenv("NO_COLOR") != "" {
		return bold, dim
	}
	if st, err := f.Stat(); err != nil || st.Mode()&os.ModeCharDevice == 0 {
		return bold, dim
	}
	bold = func(s string) string { return "\x1b[1m" + s + "\x1b[0m" }
	dim = func(s string) string { return "\x1b[2m" + s + "\x1b[0m" }
	return bold, dim
}

// initSections numbers the guided steps. The total is computed from the flags
// at entry; a mid-flow opt-out (declining browser integration) skips numbers
// rather than renumbering what was already printed.
type initSections struct {
	out   io.Writer
	index int
	total int
}

func newInitSections(out io.Writer, skipBrowser bool) *initSections {
	total := 5 // Contact, zotio, Browser, Institution, Updates
	if skipBrowser {
		total = 3
	}
	return &initSections{out: out, total: total}
}

// header prints a numbered section header with an optional one-line
// explanation beneath it, separated from the previous section by a blank line.
func (s *initSections) header(title, explain string) {
	bold, dim := initStyle(s.out)
	s.index++
	fmt.Fprintf(s.out, "\n%s\n", bold(fmt.Sprintf("[%d/%d] %s", s.index, s.total, title)))
	if explain != "" {
		fmt.Fprintf(s.out, "  %s\n", dim(explain))
	}
}

// initDisplayDefault renders a prompt default. Long values (stored resolver
// URLs) are middle-ellipsized so the question stays readable; the full value
// is still what a blank answer keeps. A non-empty source names where the
// default came from ("keep current" = existing config, "from Zotero", …).
func initDisplayDefault(value, source string) string {
	display := value
	trimmed := strings.TrimPrefix(value, "https://")
	if len(trimmed) > 48 {
		display = trimmed[:28] + "…" + trimmed[len(trimmed)-16:]
		if source == "" {
			source = "keep current"
		}
	}
	if source == "" {
		return display
	}
	return source + ": " + display
}

func initPrompt(reader *bufio.Reader, out io.Writer, label, defaultValue string) (string, error) {
	return initPromptSourced(reader, out, label, defaultValue, "")
}

// initPromptSourced is initPrompt with a named default source shown inside
// the bracket, e.g. `resolver [from Zotero: …]`.
func initPromptSourced(reader *bufio.Reader, out io.Writer, label, defaultValue, source string) (string, error) {
	display := initDisplayDefault(defaultValue, source)
	if _, err := fmt.Fprintf(out, "  › %s [%s]: ", label, display); err != nil {
		return "", err
	}
	value, err := reader.ReadString('\n')
	if err != nil && len(value) == 0 {
		return "", fmt.Errorf("reading %s: %w", strings.ToLower(label), err)
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return defaultValue, nil
	}
	return value, nil
}

// chromeUnpackedID computes the extension ID Chrome assigns an unpacked
// build: the first 16 bytes of SHA-256 over the absolute load directory,
// each nibble mapped 0→a…f→p. Lets init accept a folder path where an ID
// is expected. Verified against a live chrome://extensions card.
func chromeUnpackedID(dir string) string {
	sum := sha256.Sum256([]byte(dir))
	encoded := hex.EncodeToString(sum[:16])
	id := make([]byte, len(encoded))
	for i := 0; i < len(encoded); i++ {
		c := encoded[i]
		if c >= '0' && c <= '9' {
			id[i] = 'a' + (c - '0')
		} else {
			id[i] = 'a' + (c - 'a') + 10
		}
	}
	return string(id)
}

// chromeExtensionIDRE is the only shape a literal Chromium extension ID can
// have: 32 characters, a-p (hex nibbles mapped into the a-p alphabet).
var chromeExtensionIDRE = regexp.MustCompile(`^[a-p]{32}$`)

// resolveChromeExtensionID turns prompt/flag input into an extension ID.
// A well-formed literal ID passes through; anything else is treated as an
// unpacked extension folder (absolute, relative, or ~-prefixed) and must be
// a directory containing manifest.json — classification is by validity, not
// punctuation, so `--extension-id extension` works from a checkout.
func resolveChromeExtensionID(raw string) (id string, computedFrom string, err error) {
	value := strings.TrimSpace(raw)
	if value == "" || chromeExtensionIDRE.MatchString(value) {
		return value, "", nil
	}
	if runtime.GOOS == "windows" {
		// Chromium hashes the normalized UTF-16 path on Windows; hashing the
		// UTF-8 string would yield a plausible-looking but wrong ID and a
		// native-host allowlist no extension can match. Fail loud instead.
		return "", "", fmt.Errorf("%q is not a valid extension ID; on Windows paste the literal ID from chrome://extensions (folder-path computation is not supported)", value)
	}
	if strings.HasPrefix(value, "~") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", "", fmt.Errorf("expanding %q: %w", value, err)
		}
		value = filepath.Join(home, strings.TrimPrefix(value, "~"))
	}
	absolute, err := filepath.Abs(value)
	if err != nil {
		return "", "", fmt.Errorf("resolving %q: %w", value, err)
	}
	info, err := os.Stat(absolute)
	if err != nil {
		return "", "", fmt.Errorf("%q is neither a 32-character extension ID nor an extension folder: %w", raw, err)
	}
	if !info.IsDir() {
		return "", "", fmt.Errorf("extension path %s is not a directory", absolute)
	}
	if _, err := os.Stat(filepath.Join(absolute, "manifest.json")); err != nil {
		return "", "", fmt.Errorf("%s does not contain manifest.json; point at the folder Chrome loads", absolute)
	}
	// Chromium uses the resolved load directory, including through symlinks.
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", "", fmt.Errorf("resolving extension directory %q: %w", absolute, err)
	}
	return chromeUnpackedID(resolved), resolved, nil
}

// detectBrowsersBounded caps detection latency: the result is decorative,
// and a stat against a wedged network mount must not stall the prompt flow.
func detectBrowsersBounded(timeout time.Duration) []string {
	result := make(chan []string, 1)
	go func() { result <- detectBrowsers() }()
	select {
	case found := <-result:
		return found
	case <-time.After(timeout):
		return nil
	}
}

// detectBrowsers names installed browsers, best-effort, for the Browser
// section explanation. Empty when nothing is detectable.
func detectBrowsers() []string {
	found := []string{}
	if runtime.GOOS == "darwin" {
		apps := []struct{ name, path string }{
			{"Chrome", "Google Chrome.app"},
			{"Edge", "Microsoft Edge.app"},
			{"Brave", "Brave Browser.app"},
			{"Vivaldi", "Vivaldi.app"},
			{"Opera", "Opera.app"},
			{"Firefox", "Firefox.app"},
		}
		home, _ := os.UserHomeDir()
		for _, app := range apps {
			for _, root := range []string{"/Applications", filepath.Join(home, "Applications")} {
				if _, err := os.Stat(filepath.Join(root, app.path)); err == nil {
					found = append(found, app.name)
					break
				}
			}
		}
		return found
	}
	binaries := []struct{ name, binary string }{
		{"Chrome", "google-chrome"}, {"Chromium", "chromium"}, {"Edge", "microsoft-edge"},
		{"Brave", "brave-browser"}, {"Vivaldi", "vivaldi"}, {"Firefox", "firefox"},
	}
	for _, b := range binaries {
		if _, err := exec.LookPath(b.binary); err == nil {
			found = append(found, b.name)
		}
	}
	return found
}

// initYesNo is the single yes/no grammar for the guided flow: [Y/n] or [y/N],
// blank keeps the default, anything else is an error.
func initYesNo(reader *bufio.Reader, out io.Writer, label string, defaultYes bool) (bool, error) {
	hint := "[Y/n]"
	if !defaultYes {
		hint = "[y/N]"
	}
	if _, err := fmt.Fprintf(out, "  › %s %s: ", label, hint); err != nil {
		return false, err
	}
	value, err := reader.ReadString('\n')
	if err != nil && len(value) == 0 {
		return false, fmt.Errorf("reading %s: %w", strings.ToLower(label), err)
	}
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "":
		return defaultYes, nil
	case "y", "yes":
		return true, nil
	case "n", "no":
		return false, nil
	default:
		return false, fmt.Errorf("%s must be yes or no", strings.ToLower(label))
	}
}

func isHTTPSURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && strings.EqualFold(parsed.Scheme, "https") && parsed.Host != ""
}

// accountIDParamRE captures an accountid=<digits> query parameter from anywhere
// in a pasted ProQuest URL. proquestAccountDigitsRE matches a bare numeric id.
var accountIDParamRE = regexp.MustCompile(`[?&]accountid=([0-9]+)`)
var proquestAccountDigitsRE = regexp.MustCompile(`^[0-9]+$`)

// proquestAccountIDFromInput turns first-run input into a ProQuest account id.
// It accepts a bare numeric id, or any URL/string containing accountid=<digits>
// (as seen in a ProQuest link-resolver URL after logging in through a library),
// so a user who does not know the numeric id can paste a URL from their browser.
// Blank input yields an empty id (feature disabled).
func proquestAccountIDFromInput(input string) (string, error) {
	s := strings.TrimSpace(input)
	if s == "" {
		return "", nil
	}
	if proquestAccountDigitsRE.MatchString(s) {
		return s, nil
	}
	if m := accountIDParamRE.FindStringSubmatch(s); m != nil {
		return m[1], nil
	}
	return "", fmt.Errorf("no ProQuest account id found in %q: paste a URL containing accountid=NNNN or the numeric id", s)
}

// libKeyLibrariesPathRE extracts the numeric library id from a BrowZine or
// LibKey.io URL — Third Iron documents the id as the number in the
// institution's …/libraries/<id>/… URL.
var libKeyLibrariesPathRE = regexp.MustCompile(`/libraries/([0-9]+)(?:[/?#]|$)`)

// libKeyLibraryIDFromInput turns first-run input into a Third Iron library id.
// It accepts a bare numeric id, or a pasted BrowZine/LibKey.io URL containing
// /libraries/<id>, so a user who does not know the numeric id can paste the
// URL from their library's BrowZine page. Blank input yields 0 (disabled).
func libKeyLibraryIDFromInput(input string) (int64, error) {
	s := strings.TrimSpace(input)
	if s == "" {
		return 0, nil
	}
	if proquestAccountDigitsRE.MatchString(s) {
		id, err := strconv.ParseInt(s, 10, 64)
		if err != nil || id <= 0 {
			return 0, fmt.Errorf("LibKey library id is out of range")
		}
		return id, nil
	}
	if m := libKeyLibrariesPathRE.FindStringSubmatch(s); m != nil {
		id, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil || id <= 0 {
			return 0, fmt.Errorf("LibKey library id in the URL is out of range")
		}
		return id, nil
	}
	return 0, fmt.Errorf("no LibKey library id found: paste a BrowZine/LibKey.io URL containing /libraries/<id> or the numeric id")
}

// libKeyPromptDefault renders the current library id as the prompt default.
func libKeyPromptDefault(id int64) string {
	if id <= 0 {
		return ""
	}
	return strconv.FormatInt(id, 10)
}

func validateInitEmail(value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return fmt.Errorf("an email is required for the OpenAlex polite pool")
	}
	parsed, err := mail.ParseAddress(value)
	if err != nil || parsed.Address != value {
		return fmt.Errorf("email %q is not a valid address", value)
	}
	return nil
}

func checkZotioVersion(ctx context.Context, executable string) error {
	path, err := exec.LookPath(executable)
	if err != nil {
		return fmt.Errorf("locate %q: %w", executable, err)
	}
	bounded, cancel := context.WithTimeout(ctx, zotioVersionTimeout)
	defer cancel()
	if output, err := exec.CommandContext(bounded, path, "--version").CombinedOutput(); err != nil {
		return fmt.Errorf("run %s --version: %w (%s)", path, err, strings.TrimSpace(string(output)))
	}
	return nil
}

func initRequiredFailure(out io.Writer, step string, err error) error {
	initLine(out, false, step, err.Error())
	return fmt.Errorf("init: required %s step failed: %w", strings.ToLower(step), err)
}

func initLine(out io.Writer, pass bool, step, detail string) {
	mark := "✗"
	if pass {
		mark = "✓"
	}
	_, _ = fmt.Fprintf(out, "%s %s: %s\n", mark, step, detail)
}

// defaultChromeExtensionID is the Chrome Web Store package's fixed item id
// (https://chromewebstore.google.com/detail/papio/npccengdhjmpojpjmjoeeclpdhcjelhf).
// It is the init default so a store-installed extension works on the first run;
// unpacked development builds carry a different, machine-specific ID.
const defaultChromeExtensionID = "npccengdhjmpojpjmjoeeclpdhcjelhf"

// defaultFirefoxExtensionID is the built Firefox add-on's fixed gecko id (see
// extension/build.ts). It is the init default so Firefox works on the first run
// without the user discovering an ID.
const defaultFirefoxExtensionID = "papio@orgmentem.com"

// writeBrowserInstructions prints one line per browser the config actually
// enables. Store install is the path; development builds live in the docs.
func writeBrowserInstructions(out io.Writer, cfg config.Config) {
	fmt.Fprintln(out, "Browser setup:")
	fmt.Fprintln(out, "  Use the browser profile where you sign in to your library.", browserProfileHint)
	if cfg.Browser.ExtensionID == defaultChromeExtensionID {
		fmt.Fprintf(out, "  Chrome: install papio — https://chromewebstore.google.com/detail/papio/%s\n", defaultChromeExtensionID)
	} else if cfg.Browser.ExtensionID != "" {
		fmt.Fprintln(out, "  Chrome: development build configured — load it unpacked from chrome://extensions (docs: guide/getting-started).")
	}
	if cfg.Browser.FirefoxExtensionID == defaultFirefoxExtensionID {
		fmt.Fprintln(out, "  Firefox: install papio — https://addons.mozilla.org/firefox/addon/papio/")
	} else if cfg.Browser.FirefoxExtensionID != "" {
		fmt.Fprintln(out, "  Firefox: non-default add-on ID configured — load the build via about:debugging (docs: guide/getting-started).")
	}
	fmt.Fprintln(out, "  For automatic downloads, we recommend Settings → All-sites access in each library profile.")
	fmt.Fprintln(out, "  This allows papio to read and change data on every HTTPS site. For narrower access, choose sites under Provider access.")
}
