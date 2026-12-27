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

var bulkFilterFlags = []string{"state", "reason", "terminal-reason", "provider", "since", "consumer", "label"}

// addBulkFilter gives a one-job command a second form: filter flags instead of
// a job id apply the same verb to every matching job. The one-job form keeps
// its own RunE and output.
//
// retry and redrive act in one request; --dry-run previews them. A filtered
// cancel previews first and takes one approval, --confirm, which cancels
// exactly the jobs that preview listed.
func addBulkFilter(opt *options, command *cobra.Command, op string) {
	var filter api.BulkFilter
	var label string
	var limit int
	var dryRun bool
	var approval string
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
		params := api.BulkParams{Op: op}
		if flags.Changed("confirm") {
			if filtered || flags.Changed("limit") || dryRun || approval == "" {
				return usagef("--confirm takes the approval a preview printed, and no filter, --limit or --dry-run: it names the jobs already")
			}
			params.Approval = approval
		} else {
			if !filtered {
				return usagef("a job id or at least one of --state, --reason, --terminal-reason, --provider, --since, --consumer, --label is required")
			}
			if limit < 0 {
				return usagef("--limit must not be negative")
			}
			state, err := parseJobStateFilter(filter.State)
			if err != nil {
				return err
			}
			filter.State = state
			params.Filter, params.Limit, params.DryRun = filter, job.EffectiveListLimit(limit), dryRun
		}
		if flags.Changed("revision") {
			return usagef("--revision belongs to one job; the filter form reads each job's current revision")
		}
		method := "jobs.bulk_v1"
		var request any = params
		if flags.Changed("label") {
			if strings.TrimSpace(label) == "" {
				return usagef("--label requires a nonempty batch label")
			}
			method = "jobs.bulk_by_label_v1"
			request = api.LabeledBulkParams{BulkParams: params, Label: strings.TrimSpace(label)}
		}
		var page api.BulkPage
		if err := opt.call(cmd.Context(), method, request, &page); err != nil {
			if isUnknownMethod(err) {
				return daemonUpgradeRequired(method)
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
	flags.StringVar(&filter.Reason, "reason", "", "act on jobs with this reason, exactly as 'papio jobs failures' prints it")
	flags.StringVar(&filter.TerminalReason, "terminal-reason", "", "act on jobs with this terminal reason")
	flags.StringVar(&filter.Provider, "provider", "", "act on jobs from this provider host or source; '*.example.com' adds the subdomains")
	flags.StringVar(&filter.Since, "since", "", "act on jobs last updated within a duration (24h, 7d) or since an RFC3339 time")
	flags.StringVar(&filter.Consumer, "consumer", "", "act on jobs submitted under this consumer name")
	flags.StringVar(&label, "label", "", "act only on members of batches with this exact label or campaign ID")
	flags.IntVar(&limit, "limit", job.ListLimitDefault, "maximum jobs to act on (1-500)")
	flags.BoolVar(&dryRun, "dry-run", false, "list the jobs a filter would act on without changing them")
	if op == api.BulkCancel {
		flags.StringVar(&approval, "confirm", "", "cancel exactly the jobs a preview listed, with the approval it printed")
	}
}

func printBulkPage(opt *options, page api.BulkPage) error {
	if opt.jsonOutput {
		if page.Approval != "" {
			return opt.printJSON(page)
		}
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
	if page.Truncated {
		if _, err := fmt.Fprintf(opt.out, "truncated: more jobs match; use --limit (max %d) or run the command again\n", job.ListLimitMax); err != nil {
			return err
		}
	}
	if page.Approval == "" {
		return nil
	}
	_, err := fmt.Fprintf(opt.out, "nothing was cancelled. To cancel exactly these jobs: papio jobs cancel --confirm %s\n", page.Approval)
	return err
}
