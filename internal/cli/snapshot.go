// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"papio/internal/api"
	"papio/internal/config"
	"papio/internal/credential"
	"papio/internal/profilesnapshot"
	"papio/internal/runtimecredential"
)

// snapshotRestoreResult adds this computer's credential state to the restore
// report. Statuses hold references and states, never a credential.
type snapshotRestoreResult struct {
	*profilesnapshot.RestoreResult
	Credentials []credential.Status `json:"credentials"`
}

func newSnapshotCommand(opt *options) *cobra.Command {
	return newSnapshotCommandWithDependencies(opt, defaultCredentialConfigDependencies())
}

// newSnapshotCommandWithDependencies is hidden from MCP as a whole. A snapshot
// writes the complete reading history to a path the caller names, and restore
// creates a profile; both belong to the person at the terminal, like init.
func newSnapshotCommandWithDependencies(opt *options, deps credentialConfigDependencies) *cobra.Command {
	command := &cobra.Command{
		Use:         "snapshot",
		Short:       "Save and restore papio state, not your library",
		Annotations: map[string]string{"mcp:hidden": "true"},
	}
	var params api.ProfileSnapshotParams
	create := &cobra.Command{
		Use:   "create <file>",
		Short: "Write a verified snapshot of this profile while the daemon runs",
		Long: "Write a verified snapshot of this profile while the daemon runs.\n\n" +
			"The file holds the database, papio’s stored PDFs, campaign and batch manifests, and the config. It does not back up your library. " +
			"It never holds credentials: the config keeps only references to them. " +
			"The file is not encrypted, and it shows what you have been reading.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			output, err := filepath.Abs(args[0])
			if err != nil {
				return err
			}
			params.Output = output
			var result profilesnapshot.Summary
			if err := opt.call(cmd.Context(), "profile.snapshot_v1", params, &result); err != nil {
				if isUnknownMethod(err) {
					return daemonUpgradeRequired("profile.snapshot_v1")
				}
				return err
			}
			if opt.jsonOutput {
				return opt.printJSON(result)
			}
			return printSnapshotSummary(opt, "Wrote", result)
		},
	}
	create.Flags().BoolVar(&params.IncludeDiagnostics, "include-diagnostics", false, "also copy page captures and logs, which can hold page text and URLs")
	create.Flags().BoolVar(&params.IncludeQuarantine, "include-quarantine", false, "also copy files that still wait for validation or your review")
	create.Flags().BoolVar(&params.IncludeCommands, "include-commands", false, "keep command lines in the config (hooks.on_ready, agent.command, library commands), which can contain secrets")
	create.Flags().BoolVar(&params.SkipDamaged, "skip-damaged", false, "leave out stored PDFs that are missing or damaged instead of failing")

	verify := &cobra.Command{
		Use:   "verify <file>",
		Short: "Check that a snapshot is complete and that this papio can restore it",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := profilesnapshot.Verify(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if opt.jsonOutput {
				return opt.printJSON(result)
			}
			return printSnapshotSummary(opt, "Verified", *result)
		},
	}

	var dataDir string
	restore := &cobra.Command{
		Use:   "restore <file>",
		Short: "Create a new profile from a snapshot",
		Long: "Create a new profile from a snapshot.\n\n" +
			"The data directory must be new or empty and the config file must not exist; restore never replaces a profile. " +
			"Everything is verified before either is created. Use --config and --data-dir to restore beside an existing profile.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := profilesnapshot.RestoreOptions{Snapshot: args[0], DataDir: dataDir, ConfigPath: opt.configPath}
			if target.DataDir == "" {
				target.DataDir = config.Default().DataDir
			}
			if target.ConfigPath == "" {
				target.ConfigPath = defaultConfigPath()
			}
			restored, err := profilesnapshot.Restore(cmd.Context(), target)
			if err != nil {
				return err
			}
			result := snapshotRestoreResult{RestoreResult: restored, Credentials: restoredCredentials(cmd.Context(), deps, restored.Loaded)}
			if opt.jsonOutput {
				return opt.printJSON(result)
			}
			return printSnapshotRestore(opt, result)
		},
	}
	restore.Flags().StringVar(&dataDir, "data-dir", "", "new or empty data directory for the profile (default: papio's standard data directory)")
	command.AddCommand(create, verify, restore)
	return command
}

// restoredCredentials reports every credential the restored profile names. A
// check that cannot run leaves the state unavailable: the profile is restored
// either way.
func restoredCredentials(ctx context.Context, deps credentialConfigDependencies, cfg config.Config) []credential.Status {
	statuses := []credential.Status{}
	deps, err := prepareCredentialEnvironment(deps, cfg, "")
	if err != nil {
		for _, b := range cfg.CredentialBindings() {
			if b.Reference != "" {
				statuses = append(statuses, credential.Status{Target: b.Target, Reference: b.Reference, Source: "none", State: "unavailable"})
			}
		}
		return statuses
	}
	for _, status := range runtimecredential.Resolve(ctx, cfg, deps.store, deps.legacyStore.Load, deps.lookupEnv).Statuses() {
		if status.State != "not_configured" {
			statuses = append(statuses, status)
		}
	}
	return statuses
}

func printSnapshotSummary(opt *options, verb string, s profilesnapshot.Summary) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s\n", verb, s.Path)
	fmt.Fprintf(&b, "  %d PDF(s), %d file(s), %d bytes; schema %d, papio %s, made %s\n", s.Artifacts, s.Files, s.Bytes, s.SchemaVersion, s.PapioVersion, s.CreatedAt)
	fmt.Fprintf(&b, "  sha256 %s\n", s.SHA256)
	if s.SkippedArtifacts > 0 {
		fmt.Fprintf(&b, "  %d stored PDF(s) were missing or damaged and are not included\n", s.SkippedArtifacts)
	}
	if s.PendingFilesOmitted > 0 {
		fmt.Fprintf(&b, "  %d file(s) waiting for validation or review are not included (--include-quarantine adds them)\n", s.PendingFilesOmitted)
	}
	writeRemovedSettings(&b, s.RemovedSettings)
	_, err := fmt.Fprint(opt.out, b.String())
	return err
}

func writeRemovedSettings(b *strings.Builder, removed []config.RemovedSetting) {
	for _, r := range removed {
		switch r.Reason {
		case config.PortableRemovedSecret:
			fmt.Fprintf(b, "  not included: the secret in %s\n", r.Setting)
		case config.PortableLibKeyLink:
			fmt.Fprintf(b, "  the snapshot uses link instead of api for %s because it omits the key\n", r.Setting)
		default:
			fmt.Fprintf(b, "  not included: the command in %s (--include-commands keeps it)\n", r.Setting)
		}
	}
}

func printSnapshotRestore(opt *options, r snapshotRestoreResult) error {
	var b strings.Builder
	fmt.Fprintf(&b, "Restored a profile from %s (made %s by papio %s)\n", r.Snapshot, r.CreatedAt, r.PapioVersion)
	fmt.Fprintf(&b, "  data directory: %s (%d PDF(s), schema %d)\n  config: %s\n", r.DataDir, r.Artifacts, r.RestoredSchemaVersion, r.Config)
	flag := ""
	if r.Config != defaultConfigPath() {
		flag = " --config " + r.Config
	}
	for _, c := range r.Credentials {
		if c.State != "ready" {
			fmt.Fprintf(&b, "  credential for %s is %s here: run 'papio%s config credentials set %s'\n", c.Target, c.State, flag, c.Target)
		}
	}
	for _, removed := range r.RemovedSettings {
		switch removed.Reason {
		case config.PortableRemovedSecret:
			fmt.Fprintf(&b, "  the secret in %s was not in the snapshot: run 'papio%s config credentials set %s'\n", removed.Setting, flag, removed.Setting)
		case config.PortableLibKeyLink:
			fmt.Fprintf(&b, "  %s now uses link. To resume API lookups, restore the key first. Then set this mode to api.\n", removed.Setting)
		default:
			fmt.Fprintf(&b, "  the command in %s was not in the snapshot: add it to the config again\n", removed.Setting)
		}
	}
	for _, p := range r.MissingPaths {
		fmt.Fprintf(&b, "  %s names %s, which does not exist here\n", p.Setting, p.Path)
	}
	if n := len(r.SkippedArtifacts); n > 0 {
		fmt.Fprintf(&b, "  %d PDF(s) were already missing or damaged when the snapshot was made\n", n)
	}
	if r.PendingFilesMissing > 0 {
		fmt.Fprintf(&b, "  %d file(s) that waited for validation or review did not travel; retry those papers or dismiss them\n", r.PendingFilesMissing)
	}
	if r.UnconfirmedImports > 0 {
		fmt.Fprintf(&b, "  %d paper(s) had an unconfirmed Zotero import; check Zotero for them before importing again\n", r.UnconfirmedImports)
	}
	fmt.Fprintf(&b, "Stop using the original profile before you start this one: both would continue the same pending work.\n")
	fmt.Fprintf(&b, "Next: papio%s doctor\n", flag)
	_, err := fmt.Fprint(opt.out, b.String())
	return err
}
