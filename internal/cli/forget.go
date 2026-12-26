// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"errors"
	"fmt"

	"papio/internal/job"

	"github.com/spf13/cobra"
)

func newJobsForgetCommand(opt *options) *cobra.Command {
	var confirmed bool
	command := &cobra.Command{
		Use:         "forget <job-id>",
		Short:       "Forget acquisition history and temporary files without deleting delivered files",
		Annotations: map[string]string{"mcp:hidden": "true"},
		Long:        "Cancel an active job and forget its acquisition history and temporary files. Published PDFs, exported files and library attachments stay in place. This cannot be undone.",
		Args:        cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !confirmed {
				return errors.New("--confirm is required; forgetting a job cannot be undone")
			}
			var result job.ForgetResult
			params := map[string]any{"job_id": args[0], "confirmed": true}
			if err := opt.call(cmd.Context(), "jobs.forget_v1", params, &result); err != nil {
				if isUnknownMethod(err) {
					return daemonUpgradeRequired("jobs.forget_v1")
				}
				return err
			}
			if opt.jsonOutput {
				return opt.printJSON(result)
			}
			if _, err := fmt.Fprintf(opt.out, "%s: forgotten\n", result.JobID); err != nil {
				return err
			}
			return printRemainingCopies(opt, result.RemainingCopies)
		},
	}
	command.Flags().BoolVar(&confirmed, "confirm", false, "confirm the removal; it cannot be undone")
	return command
}

func printRemainingCopies(opt *options, paths []string) error {
	for _, path := range paths {
		if _, err := fmt.Fprintf(opt.out, "copy left in place: %s\n", path); err != nil {
			return err
		}
	}
	return nil
}
