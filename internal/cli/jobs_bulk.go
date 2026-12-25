// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"papio/internal/api"
	"papio/internal/job"
	"papio/internal/store"
)

// errBulkIncomplete makes a bulk job command exit nonzero after printing rows
// that failed. A skipped row is a refusal the output explains, not a failure.
var errBulkIncomplete = errors.New("some jobs failed")

var bulkFilterFlags = []string{"state", "reason", "provider", "since", "consumer"}

// addBulkFilter gives a one-job command a second form: filter flags instead of
// a job id apply the same verb to every matching job. The one-job form keeps
// its own RunE and output.
func addBulkFilter(opt *options, command *cobra.Command, op string) {
	var filter api.BulkFilter
	var limit int
	var dryRun, confirm bool
	single := command.RunE
	flags := command.Flags()
	command.Use = op + " [<job-id>]"
	command.Args = cobra.MaximumNArgs(1)
	command.RunE = func(cmd *cobra.Command, args []string) error {
		filtered := slices.ContainsFunc(bulkFilterFlags, flags.Changed)
		if len(args) == 1 {
			if filtered || flags.Changed("limit") || flags.Changed("dry-run") || flags.Changed("confirm") {
				return usagef("give either a job id or filter flags, not both; --limit, --dry-run and --confirm belong to the filter form")
			}
			return single(cmd, args)
		}
		if !filtered {
			return usagef("a job id or at least one of --state, --reason, --provider, --since, --consumer is required")
		}
		if flags.Changed("revision") {
			return usagef("--revision belongs to one job; the filter form reads each job's current revision")
		}
		if limit < 0 {
			return usagef("--limit must not be negative")
		}
		state, err := parseJobStateFilter(filter.State)
		if err != nil {
			return err
		}
		filter.State = state
		if op == api.BulkCancel && !dryRun && !confirm {
			return usagef("a cancelled job cannot be retried; check the list with --dry-run, then rerun with --confirm")
		}
		var page api.BulkPage
		if err := opt.call(cmd.Context(), "jobs.bulk_v1", api.BulkParams{
			Op: op, Filter: filter, Limit: job.EffectiveListLimit(limit), DryRun: dryRun,
		}, &page); err != nil {
			if isUnknownMethod(err) {
				return daemonUpgradeRequired("jobs.bulk_v1")
			}
			return err
		}
		if err := printBulkPage(opt, page); err != nil {
			return err
		}
		failed := 0
		for _, row := range page.Jobs {
			if row.Outcome == api.BulkFailed {
				failed++
			}
		}
		if failed > 0 {
			return fmt.Errorf("%w: %d of %d", errBulkIncomplete, failed, len(page.Jobs))
		}
		return nil
	}
	flags.StringVar(&filter.State, "state", "", "act on jobs in this state")
	flags.StringVar(&filter.Reason, "reason", "", "act on jobs with this reason, as printed by `papio jobs failures`")
	flags.StringVar(&filter.Provider, "provider", "", "act on jobs from this provider host (and its subdomains) or source")
	flags.StringVar(&filter.Since, "since", "", "act on jobs last updated within a duration (24h, 7d) or since an RFC3339 time")
	flags.StringVar(&filter.Consumer, "consumer", "", "act on jobs submitted under this consumer name")
	flags.IntVar(&limit, "limit", job.ListLimitDefault, "maximum jobs to act on (1-500)")
	flags.BoolVar(&dryRun, "dry-run", false, "list the jobs a filter would act on without changing them")
	if op == api.BulkCancel {
		flags.BoolVar(&confirm, "confirm", false, "confirm cancelling every job a filter matches")
	}
}

func printBulkPage(opt *options, page api.BulkPage) error {
	if opt.jsonOutput {
		return printPage(opt, "jobs", page.Jobs, page.Truncated)
	}
	if len(page.Jobs) == 0 {
		_, err := fmt.Fprintln(opt.out, "no matching jobs")
		return err
	}
	for _, row := range page.Jobs {
		// Provider and reason can carry text a page or a source supplied.
		columns := []string{row.JobID, row.State, row.Provider, row.Reason, row.Outcome}
		if row.Detail != "" {
			columns = append(columns, row.Detail)
		}
		if _, err := fmt.Fprintln(opt.out, store.StripTerminalControls(strings.Join(columns, " | "))); err != nil {
			return err
		}
	}
	if !page.Truncated {
		return nil
	}
	_, err := fmt.Fprintf(opt.out, "truncated: more jobs match; use --limit (max %d) or run the command again\n", job.ListLimitMax)
	return err
}
