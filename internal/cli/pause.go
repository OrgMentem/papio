// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	"papio/internal/store"
	"papio/internal/syspause"
)

// newPauseCommand and newResumeCommand are the daemon-wide acquisition brake.
//
// `resume` is hidden from the MCP facade for the same reason `drive resume`
// is: it lets papio start work again, which is the operator's decision.
// Pausing only stops work, so it stays reachable.
func newPauseCommand(opt *options) *cobra.Command {
	var reason string
	command := &cobra.Command{
		Use:   "pause",
		Short: "Stop all acquisition until 'papio resume'",
		Long: "Pause stops everything papio starts by itself: resolving, open-access\n" +
			"downloads, document-delivery requests and checks, browser offers, the paced\n" +
			"drive, watches and Zotero import retries. A step that is already running finishes.\n\n" +
			"New requests are accepted and stay queued. The browser stays connected, a\n" +
			"paper you open yourself still opens, and a PDF it downloads is still filed.\n" +
			"The pause survives a daemon restart.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			params := map[string]any{}
			if reason != "" {
				params["reason"] = reason
			}
			var state syspause.State
			if err := opt.call(cmd.Context(), "system.pause", params, &state); err != nil {
				return err
			}
			return opt.printResult(state, "%s", pauseLine(state))
		},
	}
	command.Flags().StringVar(&reason, "reason", "", "note shown wherever the pause is reported (at most 200 characters)")
	return command
}

func newResumeCommand(opt *options) *cobra.Command {
	return &cobra.Command{
		Use:         "resume",
		Short:       "Continue acquisition after 'papio pause'",
		Annotations: map[string]string{"mcp:hidden": "true"},
		Args:        cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var state syspause.State
			if err := opt.call(cmd.Context(), "system.resume", map[string]any{}, &state); err != nil {
				return err
			}
			return opt.printResult(state, "acquisition is running")
		},
	}
}

// pauseLine is the one-line pause notice for text output.
func pauseLine(state syspause.State) string {
	line := "acquisition paused since " + state.PausedAt
	if state.Reason != "" {
		line += " (" + state.Reason + ")"
	}
	return store.StripTerminalControls(line + "; run papio resume to continue")
}

// loadPause reads the pause for a view that must work without it. An older
// daemon has no such method, and then nothing is paused.
func loadPause(ctx context.Context, opt *options) *syspause.State {
	var state syspause.State
	if err := opt.call(ctx, "system.status", map[string]any{}, &state); err != nil || !state.Paused {
		return nil
	}
	return &state
}

// notePausedWait tells a waiting caller why its job does not move.
func notePausedWait(ctx context.Context, opt *options, jobID string) {
	if state := loadPause(ctx, opt); state != nil && opt.errOut != nil {
		_, _ = fmt.Fprintf(opt.errOut, "papio: %s stays queued: %s\n", jobID, pauseLine(*state))
	}
}
