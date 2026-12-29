// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Package cli defines papio's human and agent command surface.
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"papio/internal/agentjson"
	"papio/internal/api"
	"papio/internal/config"
	"papio/internal/daemon"
	"papio/internal/ipc"
	"papio/internal/job"
	"papio/internal/service"
	"papio/internal/update"
)

type options struct {
	configPath string
	jsonOutput bool
	out        io.Writer
	errOut     io.Writer

	daemonVersionChecked bool
	updateHintShown      bool
	// skewNoticed, when set, limits the version-skew warning to once per daemon
	// version in a process that outlives one command.
	skewNoticed *sync.Map

	configLoader   func(string) (config.Config, error)
	newAutostarter func(string) *daemon.Autostarter
	rpcCall        func(context.Context, string, string, any, any) error
	// rpcCallIsClient says rpcCall is itself a full daemon client (mcpClient),
	// which starts the daemon, bounds a ping and points at the daemon log.
	// Bounding here too would count the daemon's start against a ping.
	rpcCallIsClient bool
	// serviceManager replaces service.Current in tests.
	serviceManager func() (*service.Manager, error)
}

// NewRoot builds a command tree with no process-global output state.
func NewRoot(out, errOut io.Writer) *cobra.Command {
	return newRoot(&options{out: out, errOut: errOut})
}

// NewInProcessRoot builds a papio command tree whose RPC calls route through
// call instead of the tree's own socket client, for embedding the CLI command
// surface in another process (the MCP server). It performs no autostart and no
// daemon version handshake: those belong to call.
func NewInProcessRoot(out, errOut io.Writer, cfg config.Config, call func(context.Context, string, any, any) error) *cobra.Command {
	return newRoot(inProcessOptions(out, errOut, func(string) (config.Config, error) { return cfg, nil }, call))
}

func inProcessOptions(out, errOut io.Writer, load func(string) (config.Config, error), call func(context.Context, string, any, any) error) *options {
	return &options{
		out:                  out,
		errOut:               errOut,
		daemonVersionChecked: true,
		configLoader:         load,
		newAutostarter: func(socket string) *daemon.Autostarter {
			return &daemon.Autostarter{SocketPath: socket, Ready: func(context.Context, string) error { return nil }}
		},
		rpcCall: func(ctx context.Context, _ string, method string, params, result any) error {
			return call(ctx, method, params, result)
		},
	}
}

func newRoot(opt *options) *cobra.Command {
	root := &cobra.Command{
		Use:           "papio",
		Short:         "Legitimate paper-acquisition broker",
		Long:          "Legitimate paper-acquisition broker.\n\nExit status: 0 on success, 2 for a usage error (an unknown flag, a bad flag value or flag combination, a wrong argument count or an unreadable argument, or a missing --config file), 3 when no daemon answered, and 1 for any other failure.",
		Version:       api.Version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return &usageError{err: err} })
	root.SetVersionTemplate("papio {{.Version}}\n")
	root.SetOut(opt.out)
	root.SetErr(opt.errOut)
	root.PersistentFlags().StringVar(&opt.configPath, "config", "", "config TOML path")
	root.PersistentFlags().BoolVar(&opt.jsonOutput, "json", false, "emit structured JSON")
	root.AddCommand(
		newInitCommand(opt),
		newConfigCommand(opt),
		newAcquireCommand(opt),
		newGrabsCommand(opt),
		newBatchCommand(opt),
		newCampaignCommand(opt),
		newSearchCommand(opt),
		newWatchCommand(opt),
		newNotifyCommand(opt),
		newJobsCommand(opt),
		newDeliveryCommand(opt),
		newActivityCommand(opt),
		newFailuresCommand(opt),
		newAccessGapsCommand(opt),
		newExportCommand(opt),
		newAdapterCommand(opt),
		newPulseCommand(opt),
		newStatusCommand(opt),
		newBenchCommand(opt),
		newStatsCommand(opt),
		newActionsCommand(opt),
		newDriveCommand(opt),
		newPauseCommand(opt),
		newResumeCommand(opt),
		newBrowserCommand(opt),
		newInboxCommand(opt),
		newArtifactsCommand(opt),
		newBundleCommand(opt),
		newDoctorCommand(opt),
		newZotioCommand(opt),
		newSnapshotCommand(opt),
		newDaemonCommand(opt),
		newNativeHostCommand(opt),
		newMCPCommand(opt),
		newVersionCommand(opt),
	)
	for _, command := range root.Commands() {
		configureCommandGroups(command)
	}
	return root
}

// configureCommandGroups makes every non-runnable command group reject an
// unrecognized verb consistently. Cobra otherwise resolves an unknown child as
// a positional argument to its parent; groups with no RunE then succeed
// silently. Runnable parents (for example `watch digest <id>`, which also
// owns `watch digest clear`) keep their own Args contract untouched.
func configureCommandGroups(command *cobra.Command) {
	children := command.Commands()
	if len(children) == 0 {
		return
	}

	if !command.Runnable() {
		command.Args = func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return nil
			}
			verbs := make([]string, 0, len(children))
			for _, child := range children {
				if !child.Hidden {
					verbs = append(verbs, child.Name())
				}
			}
			return fmt.Errorf("unknown %s command %q; valid verbs: %s", cmd.Name(), args[0], strings.Join(verbs, ", "))
		}
		// Cobra returns help before validating Args for a non-runnable command.
		// A help-printing RunE keeps the bare invocation informative while the
		// Args validator above reports unknown verbs. The group stays help-only:
		// mcp:help-only excludes this node from the MCP command mirror without
		// hiding its children (mcp:hidden would prune the whole subtree).
		command.RunE = func(cmd *cobra.Command, _ []string) error { return cmd.Help() }
		if command.Annotations == nil {
			command.Annotations = map[string]string{}
		}
		command.Annotations["mcp:help-only"] = "true"
	}
	for _, child := range children {
		configureCommandGroups(child)
	}
}

// errConfigMissing is an explicit --config path that names no file.
type errConfigMissing struct{ path string }

func (e *errConfigMissing) Error() string {
	return fmt.Sprintf("config file %s does not exist; run 'papio init --config %s' to create it, or omit --config to use %s", e.path, e.path, defaultConfigPath())
}

// configFlag returns " --config PATH" for a non-default profile, so a command
// suggested to the operator acts on the profile they named.
func (o *options) configFlag() string {
	if o.configPath != "" && filepath.Clean(o.configPath) != defaultConfigPath() {
		return " --config " + o.configPath
	}
	return ""
}

func defaultConfigPath() string { return filepath.Join(config.Dir(), "config.toml") }

// loadConfig loads the configuration for a command. A missing file means
// defaults only at the default path, where first-run setup relies on it. An
// explicit --config that names no file is a typo or a moved profile, and
// defaults there would run the command against the default profile's daemon.
// init and config init never come here; they create the file.
func (o *options) loadConfig() (config.Config, error) {
	if o.configPath != "" && filepath.Clean(o.configPath) != defaultConfigPath() {
		if _, err := os.Stat(o.configPath); errors.Is(err, os.ErrNotExist) {
			// A mistyped path is an argument mistake, so --json reports
			// invalid_argument rather than the generic code. The message is unchanged.
			return config.Config{}, &usageError{err: &errConfigMissing{path: o.configPath}}
		}
	}
	if o.configLoader != nil {
		return o.configLoader(o.configPath)
	}
	return config.Load(o.configPath)
}

func (o *options) call(ctx context.Context, method string, params, result any) error {
	cfg, err := o.loadConfig()
	if err != nil {
		return err
	}
	socket := filepath.Join(cfg.DataDir, "papio.sock")
	starter := o.autostarter(socket)
	starter.Args = []string{"--config", cfg.Path, "daemon", "--socket", socket}
	ensureResult, err := starter.EnsureWithResult(ctx)
	if err != nil {
		return ipc.Unreachable(err)
	}
	if ensureResult.Started {
		o.daemonVersionChecked = true
	} else if err := o.warnDaemonVersion(ctx, socket, cfg); err != nil {
		return err
	}
	return o.socketCall(ctx, socket, method, params, result)
}

func (o *options) callExisting(ctx context.Context, method string, params, result any) error {
	cfg, err := o.loadConfig()
	if err != nil {
		return err
	}
	socket := filepath.Join(cfg.DataDir, "papio.sock")
	// Recovery commands must not wait for a diagnostic handshake. Status is
	// already a ping, so sending another one adds no information.
	if method != "daemon.shutdown" && method != "ping" && method != "daemon.status_v1" {
		if err := o.warnDaemonVersion(ctx, socket, cfg); err != nil {
			return err
		}
	}
	return o.socketCall(ctx, socket, method, params, result)
}

// autostarter returns the starter every autostarting command uses. It tells
// the person on stderr when the command waits for a daemon that is upgrading
// the database or still stopping, which can take minutes.
func (o *options) autostarter(socket string) *daemon.Autostarter {
	var starter *daemon.Autostarter
	if o.newAutostarter != nil {
		starter = o.newAutostarter(socket)
	} else {
		starter = daemon.NewAutostarter(socket)
	}
	if starter.OnWait == nil && o.errOut != nil {
		starter.OnWait = func(status daemon.Status) {
			_, _ = fmt.Fprintf(o.errOut, "papio: %s\n", status.Waiting())
		}
	}
	return starter
}

func (o *options) socketCall(ctx context.Context, socket, method string, params, result any) error {
	if o.rpcCallIsClient {
		return o.rpcCall(ctx, socket, method, params, result)
	}
	if method == "ping" || method == "daemon.shutdown" || method == "daemon.status_v1" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
	}
	if o.rpcCall != nil {
		return pointAtDaemonLog(o.rpcCall(ctx, socket, method, params, result), socket)
	}
	return pointAtDaemonLog(callSocket(ctx, socket, method, params, result), socket)
}

// daemonBareFailure is the fixed message the daemon sends for an error it did
// not classify (internal/api failure's default arm). The cause stays out of the
// wire message because it can carry paths or SQL; it goes to the daemon log.
const daemonBareFailure = "operation failed"

// pointAtDaemonLog tells the operator where the cause of an unclassified daemon
// failure is. The daemon cannot name its own log: the wire message is a fixed
// template and the IPC Response is fail-closed, so nothing is added to it. The
// CLI knows the socket, and the autostarted daemon logs to daemon.log beside
// it. A failure with detail (a Zotio class, a watch hint) already says more
// and is left alone.
func pointAtDaemonLog(err error, socket string) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("daemon did not respond: %w; inspect %s (send SIGQUIT to the daemon for a goroutine dump)", err, filepath.Join(filepath.Dir(socket), "daemon.log"))
	}
	var remote *ipc.RemoteError
	if !errors.As(err, &remote) || remote == nil || remote.Code != "internal" || remote.Message != daemonBareFailure || remote.Detail != nil {
		return err
	}
	amended := *remote
	amended.Message = daemonBareFailure + "; the cause is in the daemon log (" + filepath.Join(filepath.Dir(socket), "daemon.log") + ")"
	return &amended
}

func callSocket(ctx context.Context, socket, method string, params, result any) error {
	client := ipc.NewSocketClient(socket)
	return client.Call(ctx, job.NewID("rpc"), method, params, result)
}

type daemonPingResult struct {
	Status                 string `json:"status"`
	Version                string `json:"version"`
	ExtensionConnected     bool   `json:"extension_connected"`
	ExtensionVersion       string `json:"extension_version,omitempty"`
	PendingBrowserSessions int    `json:"pending_browser_sessions,omitempty"`
	BrowserSessionDenied   int    `json:"browser_session_denied,omitempty"`
	UpdateAvailable        bool   `json:"update_available"`
	LatestVersion          string `json:"latest_version,omitempty"`
	ZotioUpdateAvailable   bool   `json:"zotio_update_available"`
	ZotioLatestVersion     string `json:"zotio_latest_version,omitempty"`
}

func (o *options) warnDaemonVersion(ctx context.Context, socket string, cfg config.Config) error {
	if o.daemonVersionChecked {
		return nil
	}
	var status daemonPingResult
	if err := o.socketCall(ctx, socket, "ping", struct{}{}, &status); err != nil {
		return err
	}
	o.daemonVersionChecked = true
	if err := o.warnAvailableUpdate(cfg, status); err != nil {
		return err
	}
	if status.Version == "" || api.Version == "" || status.Version == api.Version {
		return nil
	}
	if o.errOut == nil {
		return nil
	}
	if o.skewNoticed != nil {
		if _, warned := o.skewNoticed.LoadOrStore(status.Version, true); warned {
			return nil
		}
	}
	_, err := fmt.Fprintf(o.errOut, "papio: daemon is running %s but this CLI is %s — run 'papio%s daemon stop'; the next command starts the matching daemon\n", status.Version, api.Version, o.configFlag())
	return err
}

func (o *options) warnAvailableUpdate(cfg config.Config, status daemonPingResult) error {
	if o.updateHintShown || !cfg.Updates.Check || o.errOut == nil {
		return nil
	}
	updates := make([]string, 0, 2)
	// The daemon computed update_available against its own version, and a
	// daemon older than this CLI keeps advertising the release this CLI
	// already is. Compare against the CLI's version, the one the prompt names.
	if status.UpdateAvailable && status.LatestVersion != "" && update.IsNewer(status.LatestVersion, api.Version) {
		updates = append(updates, fmt.Sprintf("papio %s (you have %s)", status.LatestVersion, api.Version))
	}
	zotio := update.NewZotio(cfg.DataDir)
	if info, installed := zotio.CachedState(); info != nil {
		if installed != "" && update.IsNewer(info.LatestVersion, installed) {
			updates = append(updates, fmt.Sprintf("zotio %s (you have %s)", info.LatestVersion, installed))
		}
	}
	if len(updates) == 0 {
		return nil
	}
	checker := update.New(cfg.DataDir)
	now := time.Now()
	if !checker.TryMarkNagged(now) {
		return nil
	}
	o.updateHintShown = true
	if _, err := fmt.Fprintf(o.errOut, "papio: updates available: %s — run 'papio doctor' for details\n", strings.Join(updates, ", ")); err != nil {
		// The prompt was never seen, so it must not use up the day's slot.
		checker.ReleaseNagged(now)
		return err
	}
	return nil
}

// printJSON writes one machine-readable payload.
//
// It escapes DEL (0x7f) and the C1 block (U+0080-U+009F) as \uXXXX rather
// than emitting them raw. encoding/json escapes only bytes below 0x20 plus
// quote and backslash, so an attacker-influenced string that reaches --json —
// a browser-reported download filename, a third-party bibliographic title —
// could otherwise carry U+009B or U+009D, which a UTF-8 terminal decodes as
// the CSI and OSC introducers, into the terminal of anyone who eyeballs or
// pipes this output (papio-9007c692bea6c968).
//
// This is deliberately NOT store.StripTerminalControls, which the
// human-readable rows use: --json is the authoritative machine-readable form
// and must not lose a byte of a filename a consumer needs to find on disk.
// A \uXXXX escape is lossless — every conformant JSON parser decodes \u009b
// back to U+009B — so the value survives exactly while the bytes on the wire
// stay terminal-safe.
//
// Encoding buffers rather than streams so the escape can scan the result.
// Every payload here is already bounded by the agentjson caps.
func (o *options) printJSON(value any) error {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return err
	}
	_, err := o.out.Write(escapeJSONTerminalControls(buf.Bytes()))
	return err
}

const hexDigits = "0123456789abcdef"

// escapeJSONTerminalControls rewrites DEL and the C1 block in already-encoded
// JSON to their \uXXXX escapes, returning the input unchanged (and
// unallocated) when neither appears.
//
// Scanning encoded bytes rather than the values before encoding is safe
// because JSON's structural syntax is entirely printable ASCII: DEL and the
// two-byte UTF-8 C1 sequences can only occur inside a string literal, which
// is the one place a \uXXXX escape means the same thing.
func escapeJSONTerminalControls(encoded []byte) []byte {
	if !hasTerminalControlBytes(encoded) {
		return encoded
	}
	out := make([]byte, 0, len(encoded)+16)
	// Classic form on purpose: the C1 branch advances i past the trailing
	// continuation byte, which a range loop would reassign back.
	for i := 0; i < len(encoded); i++ {
		b := encoded[i]
		if b == 0x7f {
			out = append(out, `\u007f`...)
			continue
		}
		if isC1Lead(encoded, i) {
			// UTF-8 two-byte form: 0xc2 contributes the leading 0x80.
			cp := 0x80 | (encoded[i+1] & 0x3f)
			out = append(out, `\u00`...)
			out = append(out, hexDigits[cp>>4], hexDigits[cp&0x0f])
			i++
			continue
		}
		out = append(out, b)
	}
	return out
}

func hasTerminalControlBytes(encoded []byte) bool {
	for i, b := range encoded {
		if b == 0x7f || isC1Lead(encoded, i) {
			return true
		}
	}
	return false
}

// isC1Lead reports whether encoded[i:] begins the UTF-8 encoding of a C1
// control (U+0080-U+009F).
func isC1Lead(encoded []byte, i int) bool {
	return encoded[i] == 0xc2 && i+1 < len(encoded) && encoded[i+1] >= 0x80 && encoded[i+1] <= 0x9f
}

// printPage emits rows through the shared agentjson envelope so every list
// command produces the same two-key shape: {"<key>": [...], "truncated": bool}.
// A standalone generic function rather than a method: Go does not allow type
// parameters on methods, and agentjson.Envelope's row type must stay generic
// so a non-slice value can never reach it by mistake.
func printPage[T any](o *options, key string, rows []T, truncated bool) error {
	return o.printJSON(agentjson.Envelope(key, rows, truncated))
}

// effectiveLimit reproduces a daemon store's own clamp client-side
// (job.EffectiveListLimit, watch.Store.Digest), so a CLI command can pass the
// very value the daemon will actually use to both the RPC call and
// agentjson.Capped. Comparing a returned row count against the raw --limit
// flag instead is how `truncated` lies whenever --limit is out of range.
//
// It must stay in step with the stores: this is a fourth copy of that clamp,
// and when the stores stopped resetting an over-large limit to the default,
// leaving this one behind kept `--limit 600` returning 100 rows even though
// the daemon would have served 500. The unit test passed; only running the
// command showed it.
func effectiveLimit(requested, max, def int) int {
	if requested <= 0 {
		return def
	}
	if requested > max {
		return max
	}
	return requested
}

// effectiveLimitFloored is effectiveLimit for the daemon stores that floor a
// negative limit at 1 instead of resetting it to def (job.Store.Failures,
// discovery.normalizeParams): only an exact zero resets to def.
func effectiveLimitFloored(requested, max, def int) int {
	switch {
	case requested == 0:
		return def
	case requested < 0:
		return 1
	case requested > max:
		return max
	default:
		return requested
	}
}

func (o *options) printResult(value any, prose string, args ...any) error {
	if o.jsonOutput {
		return o.printJSON(value)
	}
	_, err := fmt.Fprintf(o.out, prose+"\n", args...)
	return err
}

func newVersionCommand(opt *options) *cobra.Command {
	return &cobra.Command{
		Use:         "version",
		Short:       "Print version information",
		Annotations: map[string]string{"mcp:read-only": "true"},
		Args:        cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			return opt.printResult(map[string]string{"version": api.Version}, "papio %s", api.Version)
		},
	}
}

// backupNotice describes a config backup for result messages, using the path
// the operator typed rather than the symlink-resolved one; "" when none.
func backupNotice(path, backup, sep string) string {
	if backup == "" {
		return ""
	}
	return sep + "previous version saved to " + config.BackupPath(path) + " (comments are not preserved)"
}

func newConfigCommand(opt *options) *cobra.Command {
	command := &cobra.Command{Use: "config", Short: "Manage papio configuration", Annotations: map[string]string{"mcp:hidden": "true"}}
	var mode, email, dataDir string
	var force bool
	initCommand := &cobra.Command{
		Use:   "init",
		Short: "Write explicit first-run configuration",
		Long:  "Write a new configuration with defaults and the given access mode. With --force it replaces an existing file: every other setting, including data_dir, institutions, sources, hooks and credential bindings, is reset to defaults. The previous file is saved to config.toml.bak (mode 0600, replacing any older backup); it may hold plaintext secrets. To change only the access mode, use 'papio config set-access-mode'.",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			path := opt.configPath
			if path == "" {
				path = defaultConfigPath()
			}
			replacing := false
			if _, err := os.Lstat(path); err == nil {
				if !force {
					return fmt.Errorf("config already exists at %s (use --force to replace it and reset every other setting; to change only the access mode, run 'papio%s config set-access-mode %s')", path, opt.configFlag(), mode)
				}
				replacing = true
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			cfg := config.Default()
			cfg.AccessMode = mode
			cfg.Email = strings.TrimSpace(email)
			if dataDir != "" {
				cfg.DataDir = dataDir
			}
			backup, err := config.SaveWithBackup(cfg, path)
			if err != nil {
				return err
			}
			if replacing {
				return opt.printResult(map[string]any{"config_path": path, "access_mode": mode, "replaced": true, "backup_path": backup, "restart_required": true},
					"Replaced %s (access_mode=%s); data_dir, institutions, sources, hooks and credential bindings were reset to defaults%s. "+daemonStopStep, path, mode, backupNotice(path, backup, "; "))
			}
			return opt.printResult(map[string]any{"config_path": path, "access_mode": mode, "replaced": false, "restart_required": true}, "Wrote %s (access_mode=%s). "+daemonStopStep, path, mode)
		},
	}
	initCommand.Flags().StringVar(&mode, "access-mode", "", "required: conservative, assisted, or delegated")
	initCommand.Flags().StringVar(&email, "email", "", "contact email for polite APIs")
	initCommand.Flags().StringVar(&dataDir, "data-dir", "", "artifact and database directory")
	initCommand.Flags().BoolVar(&force, "force", false, "replace an existing config and reset every other setting")
	_ = initCommand.MarkFlagRequired("access-mode")
	setAccessMode := &cobra.Command{
		Use:   "set-access-mode MODE",
		Short: "Change access_mode in the existing config and keep every other setting",
		Long:  "Set access_mode to conservative, assisted, or delegated in the existing configuration. Every other setting is kept. A running daemon keeps its old mode until it restarts.",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			path := opt.configPath
			if path == "" {
				path = defaultConfigPath()
			}
			if _, err := os.Stat(path); err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return fmt.Errorf("config file %s does not exist; run 'papio init%s' to create it", path, opt.configFlag())
				}
				return err
			}
			// The snapshot comes first, so the save refuses if the file changes
			// between this read and the write.
			snapshot, err := config.ReadSnapshot(path)
			if err != nil {
				return err
			}
			cfg, err := opt.loadConfig()
			if err != nil {
				return err
			}
			cfg.AccessMode = args[0]
			backup, err := config.SaveIfUnchangedWithBackup(cfg, path, snapshot)
			if err != nil {
				return err
			}
			return opt.printResult(map[string]any{"config_path": path, "access_mode": args[0], "restart_required": true, "backup_path": backup},
				"access_mode is now %s in %s%s. Run 'papio daemon stop'; the next papio command starts the daemon with this mode.", args[0], path, backupNotice(path, backup, "; "))
		},
	}
	command.AddCommand(initCommand, setAccessMode, newConfigShowCommand(opt), newConfigApplyCommand(opt), newConfigReloadCommand(opt), newAgentConfigCommand(opt), newCredentialConfigCommand(opt), newAcknowledgeClosureCommand(opt))
	return command
}
