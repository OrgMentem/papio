// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"papio/internal/api"
	"papio/internal/config"
)

// maxConfigPatchBytes keeps a patch, with its envelope, inside one daemon
// request.
const maxConfigPatchBytes = 256 << 10

func newConfigShowCommand(opt *options) *cobra.Command {
	return &cobra.Command{
		Use:   "show",
		Short: "Show the configuration file's settings and revision, without secrets",
		Long: "Show every setting in the configuration file, layered over the defaults, and the revision that 'papio config apply' needs. " +
			"Literal credentials, command lines and patron references are never printed; [redacted] marks one that is set. " +
			"A setting marked 'restart' takes effect only when the daemon next starts. The daemon reads the file, so this command starts it when needed.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var result api.ConfigSnapshotResult
			if err := opt.call(cmd.Context(), "config.snapshot_v1", struct{}{}, &result); err != nil {
				return err
			}
			if opt.jsonOutput {
				return opt.printJSON(result)
			}
			var text strings.Builder
			fmt.Fprintf(&text, "config: %s\nrevision: %s\n", result.ConfigPath, result.Revision)
			for _, field := range result.Fields {
				value, err := configFieldText(field)
				if err != nil {
					return err
				}
				fmt.Fprintf(&text, "%s = %s (%s)\n", field.Path, value, field.Applies)
			}
			writeConfigPaths(&text, "Changed in the file, not loaded yet (run 'papio config reload')", result.ReloadPending)
			writeConfigPaths(&text, "Waiting for a daemon restart", result.RestartPending)
			_, err := io.WriteString(opt.out, text.String())
			return err
		},
	}
}

func configFieldText(field config.Field) (string, error) {
	if field.Redacted {
		if field.Set {
			return "[redacted]", nil
		}
		return "[not set]", nil
	}
	encoded, err := json.Marshal(field.Value)
	return string(encoded), err
}

func newConfigApplyCommand(opt *options) *cobra.Command {
	var revision string
	var dryRun bool
	command := &cobra.Command{
		Use:   "apply PATCH-FILE",
		Short: "Change settings from a JSON patch, live where the daemon can",
		Long: "Read a JSON merge patch from PATCH-FILE ('-' for standard input), check the result with the same rules as config.toml, save it, and load the live settings into the running daemon. " +
			"The members are the TOML tables and keys, for example {\"notify\":{\"preset\":\"quiet\"}}; null resets a key to its default or removes a named table; a list is replaced as a whole.\n\n" +
			"--revision is the revision 'papio config show' printed. If the file changed since then, nothing is saved. " +
			"Saving rewrites config.toml, so its comments and layout are lost; the previous file is kept as config.toml.bak (mode 0600), which can hold plaintext secrets. " +
			"A patch cannot set a literal credential (use 'papio config credentials') or data_dir.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			patch, err := readConfigPatch(cmd.InOrStdin(), args[0])
			if err != nil {
				return err
			}
			method := "config.apply_v1"
			if dryRun {
				method = "config.validate_v1"
			}
			var result api.ConfigChangeResult
			if err := opt.call(cmd.Context(), method, api.ConfigPatchParams{Revision: revision, Patch: patch}, &result); err != nil {
				return err
			}
			var text strings.Builder
			switch {
			case len(result.Changes) == 0:
				text.WriteString("The configuration already has these values; nothing was saved.\n")
			case dryRun:
				text.WriteString("The patch is valid; nothing was saved.\n")
			default:
				fmt.Fprintf(&text, "Saved %s%s\nrevision: %s\n", result.ConfigPath, backupNotice(result.ConfigPath, result.BackupPath, "; "), result.Revision)
			}
			for _, change := range result.Changes {
				fmt.Fprintf(&text, "  %s (%s)\n", change.Path, change.Applies)
			}
			if result.DurabilityUnconfirmed {
				text.WriteString("The file was replaced, but not confirmed on stable storage; check it after a power loss.\n")
			}
			if result.Saved {
				writeConfigPaths(&text, "Loaded into the running daemon", result.Reloaded)
			}
			writeConfigRestart(&text, result.RestartPending, dryRun)
			return opt.printResult(result, "%s", strings.TrimSuffix(text.String(), "\n"))
		},
	}
	command.Flags().StringVar(&revision, "revision", "", "required: the revision from 'papio config show' that the patch was made for")
	command.Flags().BoolVar(&dryRun, "dry-run", false, "check the patch and report its effect without saving")
	_ = command.MarkFlagRequired("revision")
	return command
}

func newConfigReloadCommand(opt *options) *cobra.Command {
	return &cobra.Command{
		Use:   "reload",
		Short: "Load live settings from an edited config.toml into the running daemon",
		Long:  "Read the configuration file again and load its live settings ([notify] except the webhook credential, [drive] and [actions]) into the daemon without a restart. The file is not changed. Every other changed setting is listed as waiting for a restart. If the file is not valid, the daemon keeps its current settings.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var result api.ConfigChangeResult
			if err := opt.call(cmd.Context(), "config.reload_v1", struct{}{}, &result); err != nil {
				return err
			}
			var text strings.Builder
			if len(result.Reloaded) == 0 {
				text.WriteString("No live setting changed.\n")
			}
			writeConfigPaths(&text, "Loaded into the running daemon", result.Reloaded)
			writeConfigRestart(&text, result.RestartPending, false)
			return opt.printResult(result, "%s", strings.TrimSuffix(text.String(), "\n"))
		},
	}
}

func writeConfigPaths(text *strings.Builder, title string, paths []string) {
	if len(paths) > 0 {
		fmt.Fprintf(text, "%s: %s\n", title, strings.Join(paths, ", "))
	}
}

func writeConfigRestart(text *strings.Builder, paths []string, dryRun bool) {
	if len(paths) == 0 {
		return
	}
	if dryRun {
		writeConfigPaths(text, "Would wait for a daemon restart", paths)
		return
	}
	writeConfigPaths(text, "Waiting for a daemon restart", paths)
	text.WriteString("Run 'papio daemon stop'; the next papio command starts the daemon with these settings.\n")
}

func readConfigPatch(stdin io.Reader, name string) (json.RawMessage, error) {
	source := stdin
	if name != "-" {
		file, err := os.Open(name)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		source = file
	}
	data, err := io.ReadAll(io.LimitReader(source, maxConfigPatchBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxConfigPatchBytes {
		return nil, fmt.Errorf("the patch is larger than %d bytes", maxConfigPatchBytes)
	}
	if !json.Valid(data) {
		return nil, &usageError{err: errors.New("the patch is not valid JSON")}
	}
	return data, nil
}
