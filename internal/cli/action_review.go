// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"papio/internal/api"
	"papio/internal/review"
	"papio/internal/store"
)

func showActionCommand(opt *options) *cobra.Command {
	return &cobra.Command{
		Use:         "show <action-id>",
		Short:       "Show one human action and any PDF identity evidence",
		Annotations: map[string]string{"mcp:read-only": "true"},
		Args:        cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := strconv.ParseInt(args[0], 10, 64)
			if err != nil || id <= 0 {
				return usagef("action-id must be a positive integer")
			}
			var action api.ActionRow
			if err := opt.call(cmd.Context(), "actions.show_v1", map[string]int64{"action_id": id}, &action); err != nil {
				if isUnknownMethod(err) {
					return daemonUpgradeRequired("actions.show_v1")
				}
				return err
			}
			if opt.jsonOutput {
				return opt.printJSON(action)
			}
			if err := printAction(opt, action); err != nil {
				return err
			}
			if action.Detail != "" {
				_, err = fmt.Fprintln(opt.out, store.StripTerminalControls(action.Detail))
			}
			return err
		},
	}
}

func printAction(opt *options, action api.ActionRow) error {
	if _, err := fmt.Fprintf(opt.out, "%d\t%s\t%s\t%s\t%d%s%s%s\n", action.ID, action.JobID, action.Kind, action.Status, action.Revision,
		consumerHint(action.Consumer), accessHint(action.HumanAction), staleHint(action)); err != nil {
		return err
	}
	return printReviewEvidence(opt, action.ReviewEvidence)
}

func printReviewEvidence(opt *options, e *review.Evidence) error {
	if e == nil {
		return nil
	}
	var lines strings.Builder
	fmt.Fprintf(&lines, "  Review: %s\n", store.StripTerminalControls(e.Reason))
	for _, pair := range [][2]string{{"Requested title", e.RequestedTitle}, {"Requested DOI", e.RequestedDOI}, {"Requested year", e.RequestedYear},
		{"Found title evidence", e.TitleMatch}, {"Found DOI", e.FoundDOI}, {"Found years", e.FoundYears}, {"Text", e.Text}, {"Evidence", e.Detail}} {
		if pair[1] != "" {
			fmt.Fprintf(&lines, "  %s: %s\n", pair[0], store.StripTerminalControls(pair[1]))
		}
	}
	_, err := fmt.Fprint(opt.out, lines.String())
	return err
}
