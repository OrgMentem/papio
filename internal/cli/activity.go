// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"papio/internal/api"
	"papio/internal/store"
)

// newActivityCommand exposes the daemon's durable event stream as a bounded,
// newest-first operator view. The JSON branch deliberately goes through the
// same page envelope as every other list-shaped command.
func newActivityCommand(opt *options) *cobra.Command {
	var limit int
	var jobID string
	var beforeSeq int64
	var following activityFollowFlags
	command := &cobra.Command{
		Use:         "activity",
		Short:       "Show recent daemon activity",
		Annotations: map[string]string{"mcp:read-only": "true"},
		Args:        cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if beforeSeq < 0 {
				return usagef("--before-seq must be non-negative")
			}
			if err := following.validate(cmd); err != nil {
				return err
			}
			if following.follow {
				return followActivity(cmd.Context(), opt, following, cmd.Flags().Changed("after-seq"), jobID)
			}
			var page api.ActivityPage
			if err := opt.call(cmd.Context(), "activity.list", map[string]any{
				"limit":      limit,
				"before_seq": beforeSeq,
				"job_id":     jobID,
			}, &page); err != nil {
				if isUnknownMethod(err) {
					return daemonUpgradeRequired("activity.list")
				}
				return err
			}
			if opt.jsonOutput {
				return printPage(opt, "entries", page.Entries, page.Truncated)
			}
			for _, entry := range page.Entries {
				// Full id: it is the value --job, jobs show and every other
				// command accept, and a truncated copy matches none of them.
				jobID := "-"
				if entry.JobID != "" {
					jobID = entry.JobID
				}
				if _, err := fmt.Fprintf(opt.out, "%s  %s  %s  %s\n",
					formatActivityAt(entry.At), jobID, store.ActivityText(entry.Kind, entry.Detail), compactActivitySummary(entry)); err != nil {
					return err
				}
			}
			return activityNextPageNotice(opt, page, jobID)
		},
	}
	command.Flags().IntVar(&limit, "limit", 30, "maximum activity rows (1-200)")
	command.Flags().StringVar(&jobID, "job", "", "filter activity to one job ID")
	command.Flags().Int64Var(&beforeSeq, "before-seq", 0, "show only events older than this sequence number (the seq of the last row of the previous page); 0 starts at the newest")
	following.register(command)
	return command
}

// activityNextPageNotice tells the text reader the page stopped short and
// gives the exact invocation for the older events: --limit caps at 200, so
// past that the cursor is the only way further back. JSON readers take the
// cursor from the last entry's seq and the envelope's `truncated`.
func activityNextPageNotice(opt *options, page api.ActivityPage, jobID string) error {
	if !page.Truncated || len(page.Entries) == 0 {
		return nil
	}
	next := fmt.Sprintf("papio activity --before-seq %d", page.Entries[len(page.Entries)-1].Seq)
	if jobID != "" {
		next += " --job " + jobID
	}
	_, err := fmt.Fprintf(opt.out, "truncated: showing %d entries; older: %s\n", len(page.Entries), next)
	return err
}

func formatActivityAt(at time.Time) string {
	age := time.Since(at)
	if age >= 0 && age < 24*time.Hour {
		switch {
		case age < time.Minute:
			return fmt.Sprintf("%ds ago", int(age.Seconds()))
		case age < time.Hour:
			return fmt.Sprintf("%dm ago", int(age.Minutes()))
		default:
			return fmt.Sprintf("%dh ago", int(age.Hours()))
		}
	}
	return at.Local().Format("2006-01-02 15:04")
}

// compactActivitySummary names the job on the human line: title when known,
// else current state. Raw detail stays on the --json branch — the friendly
// text column already folds the interesting detail fields in.
//
// Both JobTitle and JobState are run through StripTerminalControls before
// reaching this terminal-printed row. JobTitle is third-party bibliographic
// metadata (enrichment stores it after only TrimSpace), so an ESC/BEL/C1 byte
// in a DOI-registered title would otherwise re-inject into the operator's
// terminal on this column even though the other column is already clamped.
// JobState is daemon-written today, so it carries no live exploit — but
// stripping it too means a future change that lets third-party text flow
// into JobState (e.g. a provider-supplied status string) can't silently
// reopen this hole here.
func compactActivitySummary(entry store.ActivityEntry) string {
	if title := strings.Join(strings.Fields(store.StripTerminalControls(entry.JobTitle)), " "); title != "" {
		return title
	}
	if state := strings.TrimSpace(store.StripTerminalControls(entry.JobState)); state != "" {
		return state
	}
	return "-"
}
