// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"papio/internal/agentjson"
	"papio/internal/api"
	"papio/internal/app"
	"papio/internal/config"
	"papio/internal/errcat"
	"papio/internal/incident"
	"papio/internal/ipc"
	"papio/internal/job"
	"papio/internal/pdf"
	"papio/internal/store"
	"papio/internal/work"
)

// jobsFailuresResult decodes the daemon reply. internal/api/failures.go sends
// `since` whenever the caller supplied a resolvable window, so the field must
// be here for ipc.DecodeResult's DisallowUnknownFields to accept the payload
// at all — deleting it does not remove the key from the wire, it just makes
// every `--since`-bearing call fail with "unknown field \"since\"" before
// either renderer runs. It is deliberately NOT re-emitted on the OUTPUT side:
// the stable output shape is supplied by jobsFailuresPage, and metadata that
// appears only on some invocations is deliberately excluded from that shape.
type jobsFailuresResult struct {
	Failures []job.FailureGroup `json:"failures"`
	Since    string             `json:"since,omitempty"`
}

type jobsIncidentsResult struct {
	Incidents []incident.Group `json:"incidents"`
}

// jobsFailuresPage keeps the established ordinary failure rows under
// "failures" and adds incidents under their own stable collection. Both
// collections are present for every invocation, including incident-only and
// old-daemon fallback responses, so consumers never have to infer the row
// schema from current data.
type jobsFailuresPage struct {
	Failures  []job.FailureGroup `json:"failures"`
	Incidents []incident.Group   `json:"incidents"`
	Truncated bool               `json:"truncated"`
}

// listJobsPage and listActionsPage prefer the _v2 methods, whose `truncated` is
// a proof: the daemon reached one row past the limit to answer it. An older
// daemon that predates them answers unknown_method, and the v1 fallback's flag
// degrades to agentjson.Capped's "there may be more" — same remedy either way
// (raise --limit), so the fallback is honest rather than absent. Same shape as
// the acquire.submit_v2 fallback in acquire.go.
func listJobsPage(ctx context.Context, opt *options, params map[string]any, effective int) ([]job.Row, bool, error) {
	var page api.JobsPage
	err := opt.call(ctx, "jobs.list_v2", params, &page)
	if err == nil {
		return page.Jobs, page.Truncated, nil
	}
	if !isUnknownMethod(err) {
		return nil, false, err
	}
	var rows []job.Row
	if err := opt.call(ctx, "jobs.list", params, &rows); err != nil {
		return nil, false, err
	}
	capped, truncated := agentjson.Capped(rows, effective)
	return capped, truncated, nil
}

func listActionsPage(ctx context.Context, opt *options, openOnly bool, limit int) ([]job.HumanAction, bool, error) {
	var page api.ActionsPage
	err := opt.call(ctx, "actions.list_v2", map[string]any{"open_only": openOnly, "limit": limit}, &page)
	if err == nil {
		return page.Actions, page.Truncated, nil
	}
	if !isUnknownMethod(err) {
		return nil, false, err
	}
	// actions.list is unbounded, so an older daemon returns the complete set.
	// Cut it to --limit client-side: listJobsPage's fallback can lean on
	// Capped because jobs.list honours the limit itself, but here the rows past
	// the limit arrive and must be dropped, with `truncated` saying so.
	var actions []job.HumanAction
	if err := opt.call(ctx, "actions.list", map[string]bool{"open_only": openOnly}, &actions); err != nil {
		return nil, false, err
	}
	rows, truncated := agentjson.Truncate(actions, limit)
	return rows, truncated, nil
}

func isUnknownMethod(err error) bool {
	var remote *ipc.RemoteError
	if !errors.As(err, &remote) {
		return false
	}
	switch remote.Code {
	case "unknown_method", "method_not_found", "unsupported_method":
		return true
	default:
		return false
	}
}

// listAttributedJobsPage and listAttributedActionsPage prefer the latest methods,
// which carry the consumer that submitted each row (and, for actions, the
// daemon's staleness verdict). They fall back to the older methods so a newer
// CLI still lists against an older daemon — with one exception: a --consumer
// filter is refused rather than silently ignored, because returning every
// consumer's rows to someone who asked for one consumer's is the kind of wrong
// answer that gets believed.
func listAttributedJobsPage(ctx context.Context, opt *options, params map[string]any, consumer string, effective int) ([]api.JobRow, bool, error) {
	var page api.JobsPageV3
	err := opt.call(ctx, "jobs.list_v3", params, &page)
	if err == nil {
		return page.Jobs, page.Truncated, nil
	}
	if !isUnknownMethod(err) {
		return nil, false, err
	}
	if consumer != "" {
		return nil, false, daemonUpgradeRequired("jobs.list_v3")
	}
	delete(params, "consumer")
	rows, truncated, err := listJobsPage(ctx, opt, params, effective)
	if err != nil {
		return nil, false, err
	}
	out := make([]api.JobRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, api.JobRow{Row: row})
	}
	return out, truncated, nil
}

func listAttributedActionsPage(ctx context.Context, opt *options, openOnly bool, consumer string, limit int) ([]api.ActionRow, bool, error) {
	var page api.ActionsPageV3
	params := map[string]any{"open_only": openOnly, "limit": limit}
	if consumer != "" {
		params["consumer"] = consumer
	}
	err := opt.call(ctx, "actions.list_v4", params, &page)
	if isUnknownMethod(err) {
		err = opt.call(ctx, "actions.list_v3", params, &page)
	}
	if err == nil {
		return page.Actions, page.Truncated, nil
	}
	if !isUnknownMethod(err) {
		return nil, false, err
	}
	if consumer != "" {
		return nil, false, daemonUpgradeRequired("actions.list_v3")
	}
	actions, truncated, err := listActionsPage(ctx, opt, openOnly, limit)
	if err != nil {
		return nil, false, err
	}
	out := make([]api.ActionRow, 0, len(actions))
	for _, action := range actions {
		out = append(out, api.ActionRow{HumanAction: action})
	}
	return out, truncated, nil
}

// parseJobStateFilter turns the --state value into a job state. Case and
// hyphens are forgiven (`awaiting-human` is the spelling every other flag
// trains), but a value that names no state is an error: an unknown state
// matches no rows, and an empty list reads as a clear queue.
func parseJobStateFilter(value string) (string, error) {
	state := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(value)), "-", "_")
	if state == "" || job.ValidState(state) {
		return state, nil
	}
	return "", usagef("unknown job state %q; valid states: %s", value, strings.Join(job.States, ", "))
}

// jobDetailV3 prefers jobs.get_v3, which adds the delivery-request section
// (ADR-0017 Decision 5) on top of jobs.get_v2's attribution and staleness. It
// falls back through jobDetail (jobs.get_v2, then jobs.get) for an older
// daemon, same chain shape as listAttributedJobsPage over listJobsPage. It
// stays separate from jobDetail/waitForJob rather than widening their return
// type: those are shared with `papio acquire --wait` and `papio export job`,
// which Decision 5 names no delivery obligation for, and jobs.get_v3 is a new
// method precisely so an older reader of jobs.get_v2 never has to change.
func jobDetailV3(ctx context.Context, opt *options, id string) (*api.JobDetailV3, error) {
	params := map[string]string{"job_id": id}
	var detail api.JobDetailV3
	err := opt.call(ctx, "jobs.get_v3", params, &detail)
	if err == nil {
		return &detail, nil
	}
	if !isUnknownMethod(err) {
		return nil, err
	}
	v2, err := jobDetail(ctx, opt, id)
	if err != nil {
		return nil, err
	}
	return &api.JobDetailV3{Job: v2.Job, Events: v2.Events, Actions: v2.Actions}, nil
}

// waitForJobV3 is `jobs get --wait`'s poll loop: identical to waitForJob, but
// reading through jobDetailV3 so --wait renders the same delivery-aware shape
// as a bare `papio jobs get`.
func waitForJobV3(ctx context.Context, opt *options, id string) (*api.JobDetailV3, error) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		detail, err := jobDetailV3(ctx, opt, id)
		if err != nil {
			return nil, err
		}
		if detail.Job == nil {
			return nil, fmt.Errorf("daemon returned no job for %s", id)
		}
		if job.Terminal(detail.Job.State) || detail.Job.State == job.StateAwaitingHuman || detail.Job.State == job.StateNeedsReview {
			return detail, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

// printDeliverySection renders `jobs get`'s human-output delivery lines: one
// labeled line per fact (provider, reference, state, next check, gate class
// with blockers), the same WORKING-style shape ADR-0017 Decision 5 describes
// for `papio status`. Absent (nil) prints nothing, matching the JSON side's
// omitempty.
func printDeliverySection(opt *options, delivery *api.DeliverySummary) error {
	if delivery == nil {
		return nil
	}
	if _, err := fmt.Fprintf(opt.out, "  delivery provider: %s\n", delivery.Provider); err != nil {
		return err
	}
	if delivery.Reference != "" {
		if _, err := fmt.Fprintf(opt.out, "  delivery reference: %s\n", delivery.Reference); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(opt.out, "  delivery state: %s\n", delivery.State); err != nil {
		return err
	}
	if delivery.NextCheckAt != "" {
		if _, err := fmt.Fprintf(opt.out, "  delivery next check: %s\n", delivery.NextCheckAt); err != nil {
			return err
		}
	}
	if delivery.GateClass != "" {
		gate := delivery.GateClass
		if len(delivery.GateBlockers) > 0 {
			gate = fmt.Sprintf("%s (blocked by: %s)", gate, strings.Join(delivery.GateBlockers, ", "))
		}
		if _, err := fmt.Fprintf(opt.out, "  delivery gate: %s\n", gate); err != nil {
			return err
		}
	}
	return nil
}

// truncationNotice states on the human surface what the --json envelope has
// always stated in its `truncated` key. A listing that quietly stopped at the
// limit and looked complete is how a consumer concludes the daemon holds a
// fraction of the rows it holds; the JSON side learned that lesson already.
// The line leads with the envelope's own word so it reads as a verdict on the
// table above it, not as one more row. Measured live 2026-09-23: 168 open
// actions listed as 100 rows under a trailing "showing 100 action(s)" note,
// and the operator read the table as the whole queue. The page carries no
// total, so the line gives none rather than paying a second query for one.
func truncationNotice(opt *options, truncated bool, rows int, noun string) error {
	return truncationNoticeUpTo(opt, truncated, rows, noun, job.ListLimitMax)
}

// truncationNoticeUpTo is truncationNotice for a command whose --limit caps at
// max rather than job.ListLimitMax, so the remedy it names is one the flag
// accepts.
func truncationNoticeUpTo(opt *options, truncated bool, rows int, noun string, max int) error {
	if !truncated || opt.jsonOutput {
		return nil
	}
	_, err := fmt.Fprintf(opt.out, "truncated: showing %d %s; use --limit (max %d)\n",
		rows, noun, max)
	return err
}

// errReviewChanged makes `actions resolve` exit nonzero when the daemon's
// compare-and-swap found the review changed after it was listed.
var errReviewChanged = errors.New("review changed since it was listed")

// errRefileFailed makes `jobs refile` exit nonzero after printing a failed
// hook run's result, the errDoctorFailed shape.
var errRefileFailed = errors.New("filing hook failed")

// errNotRepaired makes `jobs repair-awaiting-human` exit nonzero after printing
// a refused repair, which changed nothing.
var errNotRepaired = errors.New("job not repaired")

// errJobNotCancelled makes `jobs cancel` exit nonzero after printing that the
// job was already finished, so a script that checks only the exit status does
// not read a no-op as a stop.
var errJobNotCancelled = errors.New("job not cancelled")

func daemonUpgradeRequired(method string) error {
	return fmt.Errorf("%s is unavailable because the running daemon predates it; upgrade or restart the daemon from the same installation as this CLI", method)
}

func newJobsCommand(opt *options) *cobra.Command {
	command := &cobra.Command{Use: "jobs", Short: "Inspect and control acquisition jobs"}
	receiptCommand := &cobra.Command{
		Use:         "receipt <job-id>",
		Short:       "Show the outcome and component index for one job",
		Annotations: map[string]string{"mcp:read-only": "true"},
		Args:        cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var receipt api.Receipt
			if err := opt.call(cmd.Context(), "jobs.receipt", map[string]string{"job_id": args[0]}, &receipt); err != nil {
				if isUnknownMethod(err) {
					return daemonUpgradeRequired("jobs.receipt")
				}
				return err
			}
			if opt.jsonOutput {
				return opt.printJSON(receipt)
			}
			if _, err := fmt.Fprintf(opt.out, "%s\t%s", receipt.JobID, receipt.State); err != nil {
				return err
			}
			if receipt.TerminalReason != "" {
				if _, err := fmt.Fprintf(opt.out, "\t%s", receipt.TerminalReason); err != nil {
					return err
				}
			}
			if _, err := fmt.Fprintln(opt.out); err != nil {
				return err
			}
			if _, err := fmt.Fprintf(opt.out, "principal\t%s\n", receipt.Principal); err != nil {
				return err
			}
			// "none" rather than an empty column: for a job that never reached a
			// source, the absence IS the finding, and a bare trailing tab reads
			// like the value failed to render.
			tiers := "none"
			if len(receipt.AttemptedTiers) != 0 {
				tiers = strings.Join(receipt.AttemptedTiers, ",")
			}
			if _, err := fmt.Fprintf(opt.out, "attempted tiers\t%s\n", tiers); err != nil {
				return err
			}
			supplements := 0
			for _, component := range receipt.Components {
				if component.Role == job.ComponentSupplement {
					supplements++
				}
				if _, err := fmt.Fprintf(opt.out, "%s\t%s\n", component.Role, component.SHA256); err != nil {
					return err
				}
			}
			if supplements != 0 {
				if _, err := fmt.Fprintf(opt.out, "supplements\t%d\n", supplements); err != nil {
					return err
				}
			}
			if receipt.BundleAvailable {
				_, err := fmt.Fprintf(opt.out, "main-artifact provenance bundle: papio bundle export %s --output <dir>\n", receipt.JobID)
				return err
			}
			return nil
		},
	}

	repairAwaitingHuman := &cobra.Command{
		Use:   "repair-awaiting-human <job-id>",
		Short: "Return an orphaned awaiting-human job with no open actions to resolving",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var result api.RepairResult
			if err := opt.call(cmd.Context(), "jobs.repair_awaiting_human", map[string]string{"job_id": args[0]}, &result); err != nil {
				if isUnknownMethod(err) {
					return daemonUpgradeRequired("jobs.repair_awaiting_human")
				}
				return err
			}
			if opt.jsonOutput {
				if err := opt.printJSON(result); err != nil {
					return err
				}
			} else if result.State == "" {
				if _, err := fmt.Fprintf(opt.out, "%s\t%s\n", result.JobID, result.Outcome); err != nil {
					return err
				}
			} else if _, err := fmt.Fprintf(opt.out, "%s\t%s\t%s\n", result.JobID, result.Outcome, result.State); err != nil {
				return err
			}
			// A refused repair (not_parked, has_open_actions, conflict) changed
			// nothing; the exit status has to say so, as for `jobs refile`.
			if !result.Repaired {
				return fmt.Errorf("%w: %s: %s", errNotRepaired, result.JobID, result.Outcome)
			}
			return nil
		},
	}

	var componentRole string
	addComponent := &cobra.Command{
		Use:   "add-component <job-id> <path>",
		Short: "Add a supplement or appendix PDF from any path to a job",
		Long: "Add a supplement or appendix to a job that already holds its main PDF (ready or imported).\n" +
			"The file can be anywhere on this computer. papio copies it into its data directory and runs\n" +
			"the same payload and structure checks as a main PDF; a supplement is not checked against\n" +
			"the requested work. Your original file is not changed.\n\n" +
			"Use supply-pdf for a job's main file.",
		// The command reads a file on this computer, so an agent that read a
		// poisoned page must not be able to name one.
		Annotations: map[string]string{"mcp:hidden": "true"},
		Args:        cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := opt.loadConfig()
			if err != nil {
				return err
			}
			stageDir, err := app.ComponentStagingDir(cfg.DataDir, args[0])
			if err != nil {
				return err
			}
			staged, name, err := stageLocalPDF(stageDir, cfg.Fetch.MaxBytes, args[1])
			if err != nil {
				return err
			}
			// The daemon removes the staged copy once it has read or refused it.
			// This covers a call that never reached it.
			defer func() {
				_ = os.Remove(staged)
				_ = os.Remove(stageDir)
			}()
			var result struct {
				Components []job.Component `json:"components"`
				Truncated  bool            `json:"truncated"`
			}
			if err := opt.call(cmd.Context(), "jobs.add_component_staged", map[string]string{"job_id": args[0], "name": name, "role": componentRole}, &result); err != nil {
				if isUnknownMethod(err) {
					return daemonUpgradeRequired("jobs.add_component_staged")
				}
				return err
			}
			if opt.jsonOutput {
				return printPage(opt, "components", result.Components, result.Truncated)
			}
			for _, component := range result.Components {
				if _, err := fmt.Fprintf(opt.out, "%s\t%s\n", component.Role, component.SHA256); err != nil {
					return err
				}
			}
			return nil
		},
	}
	addComponent.Flags().StringVar(&componentRole, "role", "", "component role: supplement or appendix")
	_ = addComponent.MarkFlagRequired("role")

	var state string
	var limit int
	var jobsConsumer string
	list := &cobra.Command{
		Use:         "list",
		Short:       "List jobs",
		Annotations: map[string]string{"mcp:read-only": "true"},
		Args:        cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			effective := effectiveLimit(limit, job.ListLimitMax, job.ListLimitDefault)
			consumer := strings.TrimSpace(jobsConsumer)
			wantState, err := parseJobStateFilter(state)
			if err != nil {
				return err
			}
			params := map[string]any{"state": wantState, "limit": effective}
			if consumer != "" {
				params["consumer"] = consumer
			}
			rows, truncated, err := listAttributedJobsPage(cmd.Context(), opt, params, consumer, effective)
			if err != nil {
				return err
			}
			if opt.jsonOutput {
				return printPage(opt, "jobs", rows, truncated)
			}
			for _, row := range rows {
				consumerColumn := ""
				if row.Consumer != nil {
					consumerColumn = "\t" + *row.Consumer
				}
				// row.Work.Describe() renders the title/DOI/identifier that
				// identifies this job: Describe() falls back to a raw Title when
				// no strong identifier is set, and that Title is third-party
				// bibliographic metadata normalized with only strings.TrimSpace
				// (see the search-row comment in search.go). Route it through
				// StripTerminalControls on this JSON-free branch, or a poisoned
				// title injects ANSI/OSC escapes into `papio jobs list`. The
				// consumer label needs no strip: validConsumer pins it to a
				// control-free charset at submission.
				if _, err := fmt.Fprintf(opt.out, "%s\t%s\t%s%s\n", row.ID, row.State, store.StripTerminalControls(row.Work.Describe()), consumerColumn); err != nil {
					return err
				}
			}
			return truncationNotice(opt, truncated, len(rows), "jobs")
		},
	}
	list.Flags().StringVar(&state, "state", "", "only jobs in this state: "+strings.Join(job.States, ", "))
	list.Flags().IntVar(&limit, "limit", 100, "maximum rows (1-500)")
	list.Flags().StringVar(&jobsConsumer, "consumer", "", "only jobs submitted under this consumer name")

	newGetCommand := func(verb string) *cobra.Command {
		var wait bool
		command := &cobra.Command{
			Use:         verb + " <job-id>",
			Short:       "Show one job with events and actions",
			Annotations: map[string]string{"mcp:read-only": "true"},
			Args:        cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				var detail *api.JobDetailV3
				var err error
				if wait {
					detail, err = waitForJobV3(cmd.Context(), opt, args[0])
				} else {
					detail, err = jobDetailV3(cmd.Context(), opt, args[0])
				}
				if err != nil {
					return err
				}
				var steps []errcat.NextStep
				if detail.Job != nil {
					cfg, _ := opt.loadConfig() // best-effort, as in status
					steps = errcat.NextSteps(&detail.Job.Row, detail.Events, cfg)
				}
				admission := detail.ModelAdmission()
				if opt.jsonOutput {
					return opt.printJSON(jobGetResult{JobDetailV3: detail, NextSteps: steps, ModelAdmission: admission})
				}
				consumerColumn := ""
				if detail.Job.Consumer != nil {
					consumerColumn = "\t" + *detail.Job.Consumer
				}
				// detail.Job.Work.Describe() carries the same third-party title
				// fallback as the jobs-list row above; strip it on this
				// JSON-free branch too.
				if _, err := fmt.Fprintf(opt.out, "%s\t%s\t%s%s\n", detail.Job.ID, detail.Job.State, store.StripTerminalControls(detail.Job.Work.Describe()), consumerColumn); err != nil {
					return err
				}
				if admission != "" {
					if _, err := fmt.Fprintf(opt.out, "  model admission: %s\n", admission); err != nil {
						return err
					}
				}
				for _, event := range detail.Events {
					summary := producerEventSummary(event)
					if label := api.ModelEventLabel(event); label != "" {
						summary = "  " + label
					}
					if _, err := fmt.Fprintf(opt.out, "  %v  %v%s\n", event["at"], event["kind"], summary); err != nil {
						return err
					}
				}
				if err := printDeliverySection(opt, detail.Delivery); err != nil {
					return err
				}
				if len(steps) == 0 {
					return nil
				}
				_, err = fmt.Fprintf(opt.out, "  next steps:\n%s", renderNextSteps(steps))
				return err
			},
		}
		command.Flags().BoolVar(&wait, "wait", false, "wait for completion or human action")
		return command
	}
	get := newGetCommand("get")
	show := newGetCommand("show")

	cancel := &cobra.Command{
		Use:   "cancel <job-id>",
		Short: "Cancel a nonterminal job",
		Long: "Cancel a nonterminal job. It acts at once and takes no --confirm: a job id is a\n" +
			"random token, so a mistyped id names no job and the daemon refuses it. Run\n" +
			"`papio jobs get <job-id>` first to see the work and state it would stop. A\n" +
			"cancelled job cannot be retried; acquire the work again to restart it. After\n" +
			"the cancel, papio reads the job back. It exits nonzero if the job was already in\n" +
			"another terminal state, so nothing was cancelled. An already-cancelled job is a\n" +
			"successful no-op: papio exits zero.\n\n" +
			"With filter flags instead of a job id, list every matching nonterminal job and\n" +
			"print an approval. Nothing changes until you run `papio jobs cancel --confirm\n" +
			"<approval>`, which cancels exactly the listed jobs and skips any that changed\n" +
			"since. An approval works once, until the daemon restarts.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var result map[string]any
			if err := opt.call(cmd.Context(), "jobs.cancel", map[string]string{"job_id": args[0]}, &result); err != nil {
				return err
			}
			// Store.Cancel is a documented idempotent no-op once a job is
			// terminal, which is right for the API and a lie in this sentence:
			// a job that finished a moment earlier reported "Cancelled" and an
			// operator believed they had stopped it. Read the state back and
			// say what actually happened. The result cannot carry the answer
			// because jobs.cancel's shape is fixed for older CLIs.
			// Decoded into the full api.JobDetail deliberately: IPC results
			// reject unknown fields recursively, so a narrow ad-hoc struct
			// declaring only what this line needs is rejected wholesale.
			after := &api.JobDetail{}
			if err := opt.call(cmd.Context(), "jobs.get", map[string]string{"job_id": args[0]}, after); err != nil {
				return opt.printResult(result, "Cancel requested for %s", args[0])
			}
			if after.Job == nil {
				return opt.printResult(result, "Cancel requested for %s", args[0])
			}
			if after.Job.State != string(job.StateCancelled) {
				if err := opt.printResult(result, "%s was already %s; nothing to cancel", args[0], after.Job.State); err != nil {
					return err
				}
				return fmt.Errorf("%w: %s is already %s", errJobNotCancelled, args[0], after.Job.State)
			}
			return opt.printResult(result, "Cancelled %s", args[0])
		},
	}

	retry := &cobra.Command{
		Use:   "retry <job-id>",
		Short: "Explicitly retry a failed, unavailable, or retry-wait job",
		Long: "Return a failed, unavailable, or retry-wait job to resolving at once. The recheck\n" +
			"wait for unavailable Zotero items does not delay it.\n\n" +
			"With filter flags instead of a job id, retry every matching job. --reason and\n" +
			"--provider take the values `papio jobs failures` prints; --terminal-reason\n" +
			"selects by why the job ended. --dry-run shows the list without changing it:\n\n" +
			"  papio jobs retry --terminal-reason no_entitlement --provider example.com --since 7d --dry-run\n\n" +
			"The filter form acts on failed and unavailable jobs. A retry-wait job already\n" +
			"has a scheduled attempt; name --state retry_wait to start those now. It puts\n" +
			"one job per paper back to work and skips a paper another job has or is getting,\n" +
			"and a job whose document-delivery request may still be open at the library.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var result map[string]any
			if err := opt.call(cmd.Context(), "jobs.retry", map[string]string{"job_id": args[0]}, &result); err != nil {
				return err
			}
			return opt.printResult(result, "Retrying %s", args[0])
		},
	}
	var redriveRevision int64
	redrive := &cobra.Command{
		Use:   "redrive <job-id>",
		Short: "Replace a spent manual download, open-access handoff, or terms park with an institutional handoff",
		Long: "Replace a parked manual download, an open-access browser handoff whose\n" +
			"URL answered HTML, or an open terms_acceptance_required action with no\n" +
			"live browser claim, with a fresh institutional handoff.\n\n" +
			"An unavailable job whose terminal reason is browser_rejected is also\n" +
			"accepted with --revision 0: that reason came from an empty browser\n" +
			"job_reject, which says nothing about the paper, and redrive returns the\n" +
			"job to awaiting_human with a fresh institutional handoff.\n\n" +
			"A needs_review job whose one open manual download asks you to remove an\n" +
			"adopted file that failed validation is accepted once that file is gone\n" +
			"from the job's adoption directory. Redrive returns it to awaiting_human\n" +
			"with a fresh institutional handoff; while the file remains, it refuses.\n\n" +
			"Two parks go back to resolving instead, with no new action: a manual\n" +
			"download left by an open-access browser route, where papio looks up that\n" +
			"route again, and any spent route of a job whose institution has already\n" +
			"reported no entitlement. Resolving offers a live open-access handoff when\n" +
			"one remains, an untried institutional handoff next, and otherwise settles\n" +
			"the job.\n\n" +
			"Redrive accepts nothing on the provider: the extension's own terms\n" +
			"consent setting decides again when the handoff is driven, and without\n" +
			"consent the job parks on terms again.\n\n" +
			"Use the revision column of `papio actions list`. For a job\n" +
			"whose action is already resolved and has no open action, use --revision 0.\n" +
			"This runs once per observed browser outcome. It does not open a tab.\n\n" +
			"With filter flags instead of a job id, redrive every matching awaiting_human\n" +
			"job and every unavailable job that ended browser_rejected. papio reads each\n" +
			"job's current revision and prints the reason for each job it skips. A\n" +
			"needs_review job is redriven only by its id.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !cmd.Flags().Changed("revision") || redriveRevision < 0 {
				return usagef("--revision is required; use the open action revision, or 0 when no action remains open")
			}
			var result api.RedriveResult
			if err := opt.call(cmd.Context(), "jobs.redrive",
				map[string]any{"job_id": args[0], "expected_revision": redriveRevision}, &result); err != nil {
				if isUnknownMethod(err) {
					return daemonUpgradeRequired("jobs.redrive")
				}
				return err
			}
			if opt.jsonOutput {
				return opt.printJSON(result)
			}
			if result.ActionID == 0 {
				_, err := fmt.Fprintf(opt.out, "%s\tresolving\n", result.JobID)
				return err
			}
			_, err := fmt.Fprintf(opt.out, "%s\topenurl_handoff\t%d\n", result.JobID, result.ActionID)
			return err
		},
	}
	redrive.Flags().Int64Var(&redriveRevision, "revision", 0, "revision of the open manual download, open-access handoff, or terms action; 0 if no action is open")
	addBulkFilter(opt, cancel, api.BulkCancel)
	addBulkFilter(opt, retry, api.BulkRetry)
	addBulkFilter(opt, redrive, api.BulkRedrive)
	var filingFilter string
	var filingLimit int
	unfiled := &cobra.Command{
		Use:         "unfiled",
		Short:       "List ready jobs whose on-ready filing is missing or failed",
		Annotations: map[string]string{"mcp:read-only": "true"},
		Args:        cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			effective := effectiveLimit(filingLimit, job.ListLimitMax, job.ListLimitDefault)
			var page api.UnfiledPage
			if err := opt.call(cmd.Context(), "jobs.unfiled", map[string]any{
				"filter": filingFilter,
				"limit":  effective,
			}, &page); err != nil {
				var remoteErr *ipc.RemoteError
				if errors.As(err, &remoteErr) && remoteErr.Code == "invalid_argument" &&
					remoteErr.Message == app.ErrReadyHookNotConfigured.Error() {
					return errors.New("papio jobs unfiled: [hooks] on_ready is not configured — this command lists papers a configured hook failed to file")
				}
				if isUnknownMethod(err) {
					return daemonUpgradeRequired("jobs.unfiled")
				}
				return err
			}
			if opt.jsonOutput {
				return printPage(opt, "jobs", page.Jobs, page.Truncated)
			}
			if _, err := fmt.Fprintln(opt.out, "job\tstate\tfiling\tlast status\tattempts\ttitle"); err != nil {
				return err
			}
			for _, row := range page.Jobs {
				lastStatus := row.LastStatus
				if lastStatus == "" {
					lastStatus = "-"
				}
				if _, err := fmt.Fprintf(opt.out, "%s\t%s\t%s\t%s\t%d\t%s\n",
					row.JobID, row.State, row.Filing, lastStatus, row.Attempts,
					store.StripTerminalControls(row.Title)); err != nil {
					return err
				}
			}
			return truncationNotice(opt, page.Truncated, len(page.Jobs), "jobs")
		},
	}
	unfiled.Flags().StringVar(&filingFilter, "filter", "all", "filing filter: failed, missing, or all")
	unfiled.Flags().IntVar(&filingLimit, "limit", job.ListLimitDefault, "maximum rows (1-500)")

	var refileDryRun bool
	refile := &cobra.Command{
		Use:   "refile <job-id>",
		Short: "Run the configured on-ready filing hook again",
		Long: "Run the [hooks] on_ready command from your configuration again for a ready or\n" +
			"imported job. The command runs through your shell with the daemon's\n" +
			"environment, and whatever it files is written to your library, so check the\n" +
			"job id first.\n\n" +
			"--dry-run prints the command that would run, and the refusals that would stop\n" +
			"it, without running anything.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if refileDryRun {
				var preview app.RefilePreview
				if err := opt.call(cmd.Context(), "jobs.refile_preview", map[string]string{"job_id": args[0]}, &preview); err != nil {
					if isUnknownMethod(err) {
						return daemonUpgradeRequired("jobs.refile_preview")
					}
					return refileRefusal("refile dry run", err)
				}
				return opt.printResult(preview, "would run for %s (%s): %s", preview.JobID, preview.State, store.StripTerminalControls(preview.Command))
			}
			var result app.RefileResult
			if err := opt.call(cmd.Context(), "jobs.refile", map[string]string{"job_id": args[0]}, &result); err != nil {
				if isUnknownMethod(err) {
					return daemonUpgradeRequired("jobs.refile")
				}
				return refileRefusal("refile failed", err)
			}
			if result.Status != "ok" {
				// The hook ran and failed: a routine outcome the daemon
				// reports as a result, but the paper is still unfiled, so
				// the exit status must not say otherwise.
				if err := opt.printResult(result, "refile failed: %s: %s (exit %d, %dms)",
					result.JobID, result.Status, result.ExitCode, result.DurationMS); err != nil {
					return err
				}
				return fmt.Errorf("%w: %s: %s", errRefileFailed, result.JobID, result.Status)
			}
			return opt.printResult(result, "filed %s: ok (exit %d, %dms)",
				result.JobID, result.ExitCode, result.DurationMS)
		},
	}
	refile.Flags().BoolVar(&refileDryRun, "dry-run", false, "print the hook command that would run, without running it")
	var failuresSince string
	var failuresLimit int
	failures := &cobra.Command{
		Use:   "failures",
		Short: "Group acquisition jobs that need attention",
		Long: "Group acquisition jobs that need attention.\n\n" +
			"Incident fingerprints omit raw hosts and identifiers and are keyed per " +
			"installation; local output intentionally includes bounded safety_domain " +
			"and registrable host_family labels for diagnosis.",
		Annotations: map[string]string{"mcp:read-only": "true"},
		Args:        cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			effective := effectiveLimitFloored(failuresLimit, job.FailuresLimitMax, job.FailuresLimitDefault)
			var result jobsFailuresResult
			if err := opt.call(cmd.Context(), "jobs.failures", map[string]any{"since": failuresSince, "limit": effective}, &result); err != nil {
				return err
			}
			var incidentsResult jobsIncidentsResult
			if err := opt.call(cmd.Context(), "jobs.incidents", map[string]any{"since": failuresSince, "limit": effective}, &incidentsResult); err != nil {
				if !isUnknownMethod(err) {
					return err
				}
				// Older daemons have no incident read model. Keep the
				// incidents collection empty rather than replacing or
				// suppressing the ordinary failure collection.
				incidentsResult.Incidents = []incident.Group{}
			}
			failureRows, failureTruncated := agentjson.Capped(result.Failures, effective)
			incidentRows, incidentTruncated := agentjson.Capped(incidentsResult.Incidents, effective)
			if opt.jsonOutput {
				return opt.printJSON(jobsFailuresPage{
					Failures:  failureRows,
					Incidents: incidentRows,
					Truncated: failureTruncated || incidentTruncated,
				})
			}
			for _, group := range failureRows {
				if _, err := fmt.Fprintf(opt.out, "%d | %s | %s | %s (sample: %s)\n",
					group.Count, group.State, group.Provider, group.Reason, group.Sample); err != nil {
					return err
				}
			}
			if err := truncationNoticeUpTo(opt, failureTruncated, len(failureRows), "failure groups", job.FailuresLimitMax); err != nil {
				return err
			}
			for _, group := range incidentRows {
				if _, err := fmt.Fprintf(opt.out, "%s | %s | %s | %s | %d | %s | %s\n",
					group.Fingerprint, group.SafetyDomain, group.HostFamily, group.Outcome,
					group.Jobs, group.FirstSeen.Format(time.RFC3339Nano), group.LastSeen.Format(time.RFC3339Nano)); err != nil {
					return err
				}
			}
			return truncationNoticeUpTo(opt, incidentTruncated, len(incidentRows), "incident groups", job.FailuresLimitMax)
		},
	}
	failures.Flags().StringVar(&failuresSince, "since", "", "include jobs updated since an RFC3339 timestamp or within this duration (e.g. 24h, 7d)")
	failures.Flags().IntVar(&failuresLimit, "limit", 50, "maximum groups (1-200)")
	var incidentsSince string
	var incidentsLimit int
	incidents := &cobra.Command{
		Use:   "incidents",
		Short: "Group decisive provider incidents",
		Long: "Group decisive provider incidents by keyed failure shape.\n\n" +
			"The fingerprint omits raw hosts and identifiers and is keyed per " +
			"installation; local output intentionally includes bounded safety_domain " +
			"and registrable host_family labels for diagnosis.",
		Annotations: map[string]string{"mcp:read-only": "true"},
		Args:        cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			effective := effectiveLimitFloored(incidentsLimit, job.FailuresLimitMax, job.FailuresLimitDefault)
			var result jobsIncidentsResult
			if err := opt.call(cmd.Context(), "jobs.incidents", map[string]any{"since": incidentsSince, "limit": effective}, &result); err != nil {
				if isUnknownMethod(err) {
					// Older daemons have no incident read model. An empty
					// page here reads as "no incidents happened", which the
					// daemon never said; refuse like every other surface
					// the running daemon predates.
					return daemonUpgradeRequired("jobs.incidents")
				}
				return err
			}
			rows, truncated := agentjson.Capped(result.Incidents, effective)
			if opt.jsonOutput {
				return printPage(opt, "incidents", rows, truncated)
			}
			for _, group := range rows {
				if _, err := fmt.Fprintf(opt.out, "%s | %s | %s | %s | %d | %s | %s\n",
					group.Fingerprint, group.SafetyDomain, group.HostFamily, group.Outcome,
					group.Jobs, group.FirstSeen.Format(time.RFC3339Nano), group.LastSeen.Format(time.RFC3339Nano)); err != nil {
					return err
				}
			}
			return truncationNoticeUpTo(opt, truncated, len(rows), "incident groups", job.FailuresLimitMax)
		},
	}
	incidents.Flags().StringVar(&incidentsSince, "since", "", "include incidents recorded since an RFC3339 timestamp or within this duration (e.g. 24h, 7d)")
	incidents.Flags().IntVar(&incidentsLimit, "limit", 50, "maximum groups (1-200)")

	diagnose := newJobsDiagnoseCommand(opt)

	command.AddCommand(list, get, show, diagnose, cancel, retry, redrive, unfiled, refile, failures, incidents, receiptCommand, repairAwaitingHuman, addComponent, newJobsSupplyPDFCommand(opt))
	addArchiveCommands(command, opt)
	command.AddCommand(newJobsForgetCommand(opt))
	command.AddCommand(newManagedFilingCommand(opt))
	return command
}

func newActionsCommand(opt *options) *cobra.Command {
	command := &cobra.Command{Use: "actions", Short: "Inspect required human actions"}
	var all bool
	var actionsLimit int
	var actionsConsumer string
	list := &cobra.Command{
		Use:   "list",
		Short: "List open human actions",
		Long: "List open human actions.\n\n" +
			"An action queued long enough to look abandoned is reported stale — " +
			"`age_seconds` and `stale` in --json, a trailing marker in the text " +
			"listing — against the configured actions.stale_after_seconds. " +
			"Staleness is a label and nothing else: no handoff is ever cancelled " +
			"on a timer, because giving up on an acquisition is your call.",
		Annotations: map[string]string{"mcp:read-only": "true"},
		Args:        cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			openOnly := !all
			effective := effectiveLimit(actionsLimit, job.ListLimitMax, job.ListLimitDefault)
			actions, truncated, err := listAttributedActionsPage(cmd.Context(), opt, openOnly, strings.TrimSpace(actionsConsumer), effective)
			if err != nil {
				return err
			}
			if opt.jsonOutput {
				return printPage(opt, "actions", actions, truncated)
			}
			for _, action := range actions {
				if err := printAction(opt, action); err != nil {
					return err
				}
			}
			noun := "actions"
			if openOnly {
				noun = "open actions"
			}
			return truncationNotice(opt, truncated, len(actions), noun)
		},
	}
	list.Flags().BoolVar(&all, "all", false, "include resolved actions")
	list.Flags().IntVar(&actionsLimit, "limit", job.ListLimitDefault, "maximum rows (1-500)")
	list.Flags().StringVar(&actionsConsumer, "consumer", "", "only actions whose job was submitted under this consumer name")

	var accept, reject bool
	var resolveRevision int64
	var resolveSHA256 string
	resolve := &cobra.Command{
		Use:   "resolve <action-id>",
		Short: "Accept or reject a parked identity or unsafe-PDF review",
		Long: "Accept or reject a parked identity or unsafe-PDF review.\n\n" +
			"The verdict applies only to the review you inspected. --revision is\n" +
			"required for both verdicts, and --accept also needs --sha256, the\n" +
			"quarantined file's digest; take the revision from the revision column of\n" +
			"`papio actions list` and the digest from `papio actions list --json`\n" +
			"(quarantine_sha256). If the action or its file changed since\n" +
			"you listed it, nothing is applied and the command exits nonzero: list\n" +
			"the action again and re-inspect the file before deciding.\n\n" +
			"--reject cancels the job for an identity review; for an unsafe PDF it\n" +
			"sends the job back to awaiting_human for a manual download.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if accept == reject {
				return usagef("exactly one of --accept or --reject is required")
			}
			actionID, err := strconv.ParseInt(args[0], 10, 64)
			if err != nil || actionID <= 0 {
				return usagef("action-id must be a positive integer")
			}
			if resolveRevision <= 0 {
				return usagef("--revision is required; take it from the revision column of `papio actions list`")
			}
			params := map[string]any{"action_id": actionID, "verdict": "reject", "expected_revision": resolveRevision}
			if accept {
				digest := strings.ToLower(strings.TrimSpace(resolveSHA256))
				if !validSHA256(digest) {
					return usagef("--accept requires --sha256, the 64-hex quarantine_sha256 of the file you inspected; take it from `papio actions list --json`")
				}
				params["verdict"] = "accept"
				params["expected_sha256"] = digest
			}
			var result map[string]any
			if err := opt.call(cmd.Context(), "actions.resolve", params, &result); err != nil {
				return err
			}
			if result["outcome"] == string(job.ReviewConflict) {
				if err := opt.printResult(result, "action %d: not resolved — the review changed since you listed it; run `papio actions list --json`, re-inspect the quarantined file, and decide again", actionID); err != nil {
					return err
				}
				return fmt.Errorf("%w: action %d", errReviewChanged, actionID)
			}
			return opt.printResult(result, "%s\t%s", result["job_id"], result["state"])
		},
	}
	resolve.Flags().BoolVar(&accept, "accept", false, "accept the identity review")
	resolve.Flags().Int64Var(&resolveRevision, "revision", 0, "revision the action had when you listed it")
	resolve.Flags().StringVar(&resolveSHA256, "sha256", "", "quarantine_sha256 of the file you inspected (required with --accept)")

	var revision int64
	dismiss := &cobra.Command{
		Use:   "dismiss <action-id>...",
		Short: "Close stale human actions; cancels a parked job when it was the last open action",
		Long: "Close stale human actions.\n\n" +
			"An advisory on a terminal job has no other way out: cancel refuses a\n" +
			"terminal job, resolve is identity-review only, and the startup sweep\n" +
			"deliberately leaves informational advisories alone so a real trace\n" +
			"survives. Without this, retiring one meant editing the database or\n" +
			"retrying the job purely to cancel it again.\n\n" +
			"When the dismissed action is the job's last open action and the job is\n" +
			"parked on it (awaiting_human on an openurl_handoff, manual_download,\n" +
			"openurl_available, or document_delivery action; needs_review on a\n" +
			"verify_identity or unsafe_pdf action), dismissing it also cancels the\n" +
			"job. Otherwise the job is left untouched.\n\n" +
			"--revision guards against dismissing an action that changed after you\n" +
			"listed it; take it from the revision column of `papio actions list`.\n\n" +
			"To dismiss several actions, write each one as <action-id>@<revision>,\n" +
			"for example `papio actions dismiss 12@1 15@3`. Each is checked and\n" +
			"applied on its own: a stale revision fails only that action. One row per\n" +
			"action reports applied, already_applied, conflict or error, and the\n" +
			"command exits nonzero if any did not apply. --json prints\n" +
			"{\"results\": [...], \"truncated\": bool}.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 1 || strings.Contains(args[0], "@") {
				if cmd.Flags().Changed("revision") {
					return usagef("--revision names the revision of one action; write several as <action-id>@<revision>")
				}
				return dismissActionsBatch(cmd.Context(), opt, args)
			}
			actionID, err := strconv.ParseInt(args[0], 10, 64)
			if err != nil || actionID <= 0 {
				return usagef("action-id must be a positive integer")
			}
			if revision <= 0 {
				return usagef("--revision is required; take it from the revision column of `papio actions list`")
			}
			var result map[string]any
			if err := opt.call(cmd.Context(), "actions.dismiss",
				map[string]any{"action_id": actionID, "expected_revision": revision}, &result); err != nil {
				return err
			}
			// The result carries only the job id and its shape is fixed for
			// older CLIs, so read the job back to say whether the dismissal
			// also cancelled it, as `jobs cancel` does.
			jobID, _ := result["job_id"].(string)
			after := &api.JobDetail{}
			if jobID == "" || opt.call(cmd.Context(), "jobs.get", map[string]string{"job_id": jobID}, after) != nil || after.Job == nil {
				return opt.printResult(result, "dismissed action %d on %s", actionID, result["job_id"])
			}
			if after.Job.State == string(job.StateCancelled) {
				return opt.printResult(result, "dismissed action %d; %s cancelled (it was its last open action)", actionID, jobID)
			}
			return opt.printResult(result, "dismissed action %d; %s left %s", actionID, jobID, after.Job.State)
		},
	}
	dismiss.Flags().Int64Var(&revision, "revision", 0, "revision a single action had when you listed it")

	var limit int
	var dryRun bool
	var openJobID string
	var openActionID int64
	open := &cobra.Command{
		Use:   "open",
		Short: "Open the current browser handoff queue",
		Long: "Open the current browser handoff queue.\n\n" +
			"With no selector this opens the whole openable queue, newest first.\n" +
			"--job or --action opens exactly one row instead, for a caller that\n" +
			"ranked the queue itself and wants the row it chose. A job holding\n" +
			"several open actions is refused with their ids rather than resolved by\n" +
			"picking one, and a selector naming no open action is an error: falling\n" +
			"back to the head of the queue would open somebody else's handoff and\n" +
			"report success.\n\n" +
			"A manual download opens on your library's route, with one exception.\n" +
			"When an open-access route left the download, or your library has\n" +
			"already reported no entitlement for the paper, that route cannot serve\n" +
			"it: papio sends the job back to resolving instead, where it looks up the\n" +
			"open-access route again and offers it in the browser. No library link\n" +
			"opens. --dry-run prints each such job with \"would return to resolving\".\n\n" +
			"The selector is for choosing a row, not for iterating the queue. A\n" +
			"background caller that loops it over every row has built the autonomous\n" +
			"drain ADR-0009 does not ratify: your browser is one serial surface, and\n" +
			"filling it with tabs nobody asked for is not acquisition progress.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if limit < 0 {
				return usagef("--limit must be non-negative")
			}
			selector, err := newActionSelector(cmd, strings.TrimSpace(openJobID), openActionID)
			if err != nil {
				return err
			}
			cfg, err := opt.loadConfig()
			if err != nil {
				return err
			}
			var actions []job.HumanAction
			if err := opt.call(cmd.Context(), "actions.list", map[string]bool{"open_only": true}, &actions); err != nil {
				return err
			}
			actions, err = selector.apply(actions)
			if err != nil {
				return err
			}
			rows, err := actionJobs(cmd.Context(), opt, actions, selector.active())
			if err != nil {
				return err
			}
			// actions.list already started the daemon. Keep every route and
			// focus on that socket without rereading the file for each row.
			socket := filepath.Join(cfg.DataDir, "papio.sock")
			resolve := actionRouteResolver(cmd.Context(), opt, socket, cfg.InstitutionFor, !dryRun)
			targets, droppedForMissingJob, droppedForNoURL, err := actionHandoffTargets(actions, rows, resolve, limit)
			if err != nil {
				return err
			}
			urls := make([]string, 0, len(targets))
			untrackedURLs := make([]string, 0, len(targets))
			jobIDs := make([]string, 0, len(targets))
			var rediscoverIDs []string
			for _, target := range targets {
				if target.Rediscover {
					// Its library link cannot serve it: the daemon sends
					// the job back to resolving instead, so no URL opens.
					rediscoverIDs = append(rediscoverIDs, target.JobID)
					continue
				}
				urls = append(urls, target.URL)
				if target.Tracked {
					jobIDs = append(jobIDs, target.JobID)
				} else {
					untrackedURLs = append(untrackedURLs, target.URL)
				}
			}
			urls, urlsTruncated := agentjson.Capped(urls, limit)
			truncated := urlsTruncated || droppedForMissingJob > 0 || droppedForNoURL > 0
			if len(urls) == 0 && len(rediscoverIDs) == 0 && len(actions) > 0 && !opt.jsonOutput {
				if _, err := fmt.Fprintf(opt.out, "%s, none openable from here — run 'papio actions list' for details\n", selector.describe(len(actions))); err != nil {
					return err
				}
				if droppedForNoURL > 0 {
					// Handoffs papio could not build a URL for are a shortfall,
					// not an empty queue: exit nonzero like the mixed case.
					return fmt.Errorf("%w: %d had no openable URL", errHandoffsSkipped, droppedForNoURL)
				}
				return nil
			}
			// Rediscovery lines are the plan, not rows of the URL page, so JSON
			// output keeps them off stdout.
			planOut := opt.out
			if opt.jsonOutput {
				planOut = opt.errOut
			}
			if dryRun && opt.jsonOutput {
				if err := printPage(opt, "urls", urls, truncated); err != nil {
					return err
				}
				return printRediscovery(planOut, rediscoverIDs, true)
			}
			if !dryRun && len(rediscoverIDs) > 0 {
				var result api.ActionsOpenResult
				if err := opt.socketCall(cmd.Context(), socket, "actions.open", map[string]any{"job_ids": rediscoverIDs}, &result); err != nil {
					return err
				}
				if err := printRediscovery(planOut, rediscoverIDs, false); err != nil {
					return err
				}
			}
			var skippedErr error
			// planOut, not opt.out: the skipped-handoff shortfall is prose
			// and must not precede the --json page on stdout.
			if err := focusOrOpenActionURLs(cmd.Context(), urls, untrackedURLs, jobIDs, dryRun, planOut, func(ctx context.Context, ids []string) (api.ActionsOpenResult, error) {
				var result api.ActionsOpenResult
				if err := opt.socketCall(ctx, socket, "actions.open", map[string]any{"job_ids": ids}, &result); err != nil {
					return api.ActionsOpenResult{}, err
				}
				return result, nil
			}, commandExec); err != nil && !errors.Is(err, errHandoffsSkipped) {
				return err
			} else if err != nil {
				skippedErr = err
			}
			// Actions papio itself could not build a URL for never reach the
			// daemon, so count them as skipped here like the daemon-side
			// shortfall above. planOut, not opt.out, for the same reason.
			if droppedForNoURL > 0 {
				if _, err := fmt.Fprintf(planOut, "%d handoff(s) had no openable URL and were skipped - run 'papio actions list' for details\n", droppedForNoURL); err != nil {
					return err
				}
				skippedErr = errHandoffsSkipped
			}
			if dryRun {
				if err := printRediscovery(planOut, rediscoverIDs, true); err != nil {
					return err
				}
			}
			if opt.jsonOutput {
				// The page lists the plan; the nonzero exit below is how a
				// script learns that some tracked handoffs were not opened.
				if err := printPage(opt, "urls", urls, truncated); err != nil {
					return err
				}
			}
			return skippedErr
		},
	}
	open.Flags().IntVar(&limit, "limit", 0, "maximum actions to open (default all)")
	open.Flags().BoolVar(&dryRun, "dry-run", false, "print URLs, and the jobs sent back to resolving, without opening anything")
	open.Flags().StringVar(&openJobID, "job", "", "open only this job's open action")
	open.Flags().Int64Var(&openActionID, "action", 0, "open only this action id")

	resolve.Flags().BoolVar(&reject, "reject", false, "reject the identity review")
	command.AddCommand(list, showActionCommand(opt), resolve, dismiss, open, publisherRetryCommand(opt))
	return command
}

// accessHint renders the access classification as the user's actual next step,
// so a row in `papio actions list` is self-contained — that listing has no
// detail column, so this line is the whole instruction.
//
// It uses app.HumanActionNextStepFor so a replacement manual-download action
// cannot inherit its old handoff's command just because both require a login.
// The live database measured all 34 currently-open manual_download rows with a
// non-empty blocker (29 landing_page, 4 paywall, 1 anti_bot) on 2026-08-21, so
// this gap is not currently firing in the field. Keep the guard below
// defensive anyway: producers such as browser adoption can create an
// unblocked action, and a real next step must not disappear.
func accessHint(action job.HumanAction) string {
	next := app.HumanActionNextStepFor(action)
	if action.BlockedBy == "" && next.Instruction == "" && next.Command == "" {
		return ""
	}
	switch {
	case job.IsLibKeyHandoff(action.Detail) && !action.RequiresAuth:
		return "\trun '" + next.Command + "'; sign in if the library asks"
	case next.Instruction != "" && next.Command != "" && next.RequiresInstitutionalLogin:
		return "\t'" + next.Command + "', sign in to your institution, then " + next.Instruction
	case next.Instruction != "" && next.Command != "":
		return "\t'" + next.Command + "', then " + next.Instruction + "; no login needed"
	case next.Instruction != "" && next.RequiresInstitutionalLogin:
		return "\tsign in to your institution, then " + next.Instruction
	case next.Instruction != "":
		return "\t" + next.Instruction + "; no login needed"
	case next.RequiresInstitutionalLogin && next.Command != "":
		return "\tsign in to your institution first, then '" + next.Command + "'"
	case next.RequiresInstitutionalLogin:
		return "\tsign in to your institution first"
	case next.Command != "":
		// An open-access row with a command still needs the command named. It
		// used to read "open access — no login needed" and stop there, which
		// tells the reader nothing about how to fetch the paper.
		return "\topen access — no login needed; run '" + next.Command + "'"
	default:
		return "\topen access — no login needed"
	}
}

const openURLTimeout = 5 * time.Second

type commandRunner func(context.Context, string, ...string) error

// actionJobs uses the bulk parked-job page for the queue, then fills missing
// action IDs exactly (terminal advisories and overflow). A selector skips the
// bulk read. jobs.get includes history, so avoid it for rows already joined.
func actionJobs(ctx context.Context, opt *options, actions []job.HumanAction, selected bool) ([]job.Row, error) {
	var rows []job.Row
	if !selected && len(actions) > 0 {
		var err error
		rows, _, err = listJobsPage(ctx, opt,
			map[string]any{"state": job.StateAwaitingHuman, "limit": job.ListLimitMax}, job.ListLimitMax)
		if err != nil {
			return nil, err
		}
	}
	seen := make(map[string]bool, len(actions))
	for _, row := range rows {
		seen[row.ID] = true
	}
	for _, action := range actions {
		if action.Status != "open" || seen[action.JobID] {
			continue
		}
		seen[action.JobID] = true
		var detail api.JobDetail
		if err := opt.call(ctx, "jobs.get", map[string]string{"job_id": action.JobID}, &detail); err != nil {
			var remote *ipc.RemoteError
			if errors.As(err, &remote) && remote.Code == "not_found" {
				continue
			}
			return nil, err
		}
		if detail.Job != nil && detail.Job.ID == action.JobID {
			rows = append(rows, *detail.Job)
		}
	}
	return rows, nil
}

type actionHandoffTarget struct {
	JobID   string
	Tracked bool
	api.ActionRouteResult
}

// browserFocusableActionKind reports whether the daemon can surface this action
// through the browser bridge instead of the OS launcher. It MUST agree with
// internal/browser's FocusHandoffs, which accepts both kinds.
//
// A manual download carries the institution's route, not the bare DOI, so
// handing it to the OS browser opens the canonical publisher link that
// paywalls it. The two halves of that widening shipped apart: the bridge
// learned manual_download while this predicate still named only
// openurl_handoff, so every manual download went to the launcher, queued no
// frame, recorded no event, and left papio reporting a handoff it never made.
func browserFocusableActionKind(kind string) bool {
	return kind == "openurl_handoff" || kind == "manual_download"
}

// actionHandoffTargets retains newest-first action order. Missing job rows
// still mark an incomplete view; a known but no longer openable row does not,
// and neither does an action with no route from this configuration (an
// unconfigured resolver profile, no identifier to link). An action whose URL
// papio refused because the job's DOI names a dot segment is different: the
// route exists but would open another work, so it is counted as skipped and
// reported rather than silently dropped from the queue.
func actionHandoffTargets(actions []job.HumanAction, rows []job.Row, resolve resolveActionRoute, limit int) (targets []actionHandoffTarget, droppedForMissingJob, droppedForNoURL int, err error) {
	jobs := make(map[string]job.Row, len(rows))
	for _, row := range rows {
		jobs[row.ID] = row
	}
	targets = make([]actionHandoffTarget, 0, len(actions))
	for _, action := range actions {
		if action.Status != "open" {
			continue
		}
		row, ok := jobs[action.JobID]
		if !ok {
			droppedForMissingJob++
			continue
		}
		openable := row.State == job.StateAwaitingHuman || (row.State == job.StateUnavailable && action.Kind == "openurl_available")
		if !openable {
			continue
		}
		target, err := resolve(action, row)
		if err != nil {
			return nil, 0, 0, err
		}
		if target.URL == "" && !target.Rediscover {
			if work.HasDotSegment(row.Work.DOI) {
				droppedForNoURL++
			}
			continue
		}
		targets = append(targets, actionHandoffTarget{JobID: action.JobID, ActionRouteResult: target, Tracked: browserFocusableActionKind(action.Kind)})
		if limit > 0 && len(targets) >= limit {
			break
		}
	}
	return targets, droppedForMissingJob, droppedForNoURL, nil
}

type resolveActionRoute func(job.HumanAction, job.Row) (api.ActionRouteResult, error)

// Resolve only as far as --limit, so a real open never refreshes other jobs.
// The daemon owns both the running profile and the in-memory LibKey answer.
// Only old daemons need the local profile and a separate rediscovery plan.
func actionRouteResolver(ctx context.Context, opt *options, socket string, instFor func(string) (config.Institution, bool), refresh bool) resolveActionRoute {
	legacy := false
	return func(action job.HumanAction, row job.Row) (api.ActionRouteResult, error) {
		if action.Kind == "openurl_available" {
			target, _ := actionURL(action, row, nil)
			return api.ActionRouteResult{URL: target}, nil
		}
		if action.Kind == "openurl_handoff" {
			if direct, ok := app.OABrowserHandoffURL(action.Detail); ok {
				return api.ActionRouteResult{URL: direct}, nil
			}
		}
		if !legacy {
			var route api.ActionRouteResult
			err := opt.socketCall(ctx, socket, "actions.route_v1", map[string]any{
				"job_id": row.ID, "action_id": action.ID, "revision": action.Revision, "refresh": refresh,
			}, &route)
			if !isUnknownMethod(err) {
				return route, err
			}
			legacy = true
		}
		if action.Kind == "manual_download" {
			var plan api.ActionsOpenPlanResult
			err := opt.socketCall(ctx, socket, "actions.open_plan", map[string]any{"job_ids": []string{row.ID}}, &plan)
			if err != nil && !isUnknownMethod(err) {
				return api.ActionRouteResult{}, err
			}
			if len(plan.Rediscover) != 0 {
				return api.ActionRouteResult{Rediscover: true}, nil
			}
		}
		target, _ := actionURL(action, row, instFor)
		return api.ActionRouteResult{URL: target}, nil
	}
}

// printRediscovery names each job an open sends (or, with --dry-run, would
// send) back to resolving, where papio looks up its open-access route again.
func printRediscovery(out io.Writer, jobIDs []string, dryRun bool) error {
	verb := "returned to resolving"
	if dryRun {
		verb = "would return to resolving"
	}
	for _, id := range jobIDs {
		if _, err := fmt.Fprintf(out, "%s\t%s: papio looks up its open-access route again; no library link opens\n", id, verb); err != nil {
			return err
		}
	}
	return nil
}

func actionURL(action job.HumanAction, row job.Row, instFor func(string) (config.Institution, bool)) (string, bool) {
	if action.Kind == "openurl_available" {
		// Match the inbox's untracked manual Open: a canonical work link,
		// without reviving the terminal job or minting an institutional offer.
		// A DOI naming a dot segment has no canonical link — browsers would
		// resolve it to a different DOI — so it falls through to the arXiv
		// and OpenAlex links like a missing DOI does.
		if doi, err := work.NormalizeDOI(row.Work.DOI); err == nil && !work.HasDotSegment(doi) {
			return (&url.URL{Scheme: "https", Host: "doi.org", Path: "/" + doi}).String(), true
		}
		if arxiv, err := work.NormalizeArXiv(row.Work.ArXiv); err == nil {
			return "https://arxiv.org/abs/" + arxiv, true
		}
		if openalex, err := work.NormalizeOpenAlex(row.Work.OpenAlex); err == nil {
			return "https://openalex.org/" + openalex, true
		}
		return "", false
	}
	return app.ResolveHumanActionURL(action, row, instFor)
}

type focusHandoffs func(context.Context, []string) (api.ActionsOpenResult, error)

// errHandoffsSkipped makes `actions open` exit nonzero when the daemon could
// not offer some tracked handoffs, so a script does not read a partial open as
// complete.
var errHandoffsSkipped = errors.New("some handoffs were not opened")

var errNoConnectedBrowserSession = errors.New("no connected browser extension session - open Chrome with the papio extension enabled; check papio doctor")

func focusOrOpenActionURLs(ctx context.Context, urls, untrackedURLs, jobIDs []string, dryRun bool, out io.Writer, focus focusHandoffs, run commandRunner) error {
	if dryRun {
		return openActionURLs(ctx, urls, true, out, run)
	}
	if len(jobIDs) == 0 {
		return openActionURLsReported(ctx, urls, out, run)
	}
	result, err := focus(ctx, jobIDs)
	if err == nil && result.SessionLive {
		// The daemon skips a parked job it cannot express as a handoff offer.
		// Falling back to the OS browser for those would open exactly the
		// institutional access the mode forbids, so they are reported instead.
		// Silently opening nothing was the prior behaviour and it told the user
		// papio had acted when it had not. The shortfall does not name one cause:
		// the daemon also skips a job that is no longer awaiting a human, one
		// whose download already settled, and one held by a safety latch. Naming
		// access mode as the reason sent a reader chasing a consumed
		// authorization that did not exist.
		skipped := len(jobIDs) - result.Queued
		if skipped > 0 {
			// The daemon reports only a count, so the message names the
			// offered jobs the shortfall came from rather than guessing which.
			if _, err := fmt.Fprintf(out,
				"%d of %d handoffs were not opened: papio holds no institutional handoff it can offer for them right now (the daemon does not say which of %s) - see papio jobs show <id> and papio doctor\n",
				skipped, len(jobIDs), strings.Join(jobIDs, ", ")); err != nil {
				return err
			}
		}
		if result.Queued > 0 {
			if _, err := fmt.Fprintf(out, "opened %d handoffs\n", result.Queued); err != nil {
				return err
			}
		}
		if err := openActionURLsReported(ctx, untrackedURLs, out, run); err != nil {
			return err
		}
		if skipped > 0 {
			return fmt.Errorf("%w: %d of %d", errHandoffsSkipped, skipped, len(jobIDs))
		}
		return nil
	}
	if err == nil {
		return errNoConnectedBrowserSession
	}
	if err != nil {
		var remote *ipc.RemoteError
		if !errors.As(err, &remote) || remote.Code != "unknown_method" {
			return err
		}
		// A newer CLI can meet an older daemon that predates this additive RPC;
		// fall back rather than making that ordinary skew strand the handoff.
	}
	return openActionURLsReported(ctx, urls, out, run)
}

// openActionURLsReported opens urls and prints a one-line confirmation, so a
// successful run is not indistinguishable from one that opened nothing.
func openActionURLsReported(ctx context.Context, urls []string, out io.Writer, run commandRunner) error {
	if err := openActionURLs(ctx, urls, false, out, run); err != nil {
		return err
	}
	if len(urls) == 0 {
		return nil
	}
	_, err := fmt.Fprintf(out, "opened %d handoffs\n", len(urls))
	return err
}

func openActionURLs(ctx context.Context, urls []string, dryRun bool, out io.Writer, run commandRunner) error {
	for i, target := range urls {
		if dryRun {
			if _, err := fmt.Fprintln(out, target); err != nil {
				return err
			}
			continue
		}
		bounded, cancel := context.WithTimeout(ctx, openURLTimeout)
		name, args := browserOpenCommand(target)
		err := run(bounded, name, args...)
		cancel()
		if err != nil {
			// Retrying the whole command would reopen the tabs that did open,
			// duplicating institutional sessions; name the rest instead.
			return fmt.Errorf("browser handoff could not open (opened %d of %d; not opened: %s) — open your browser with the papio extension enabled (papio doctor), then open only those: %w",
				i, len(urls), strings.Join(urls[i:], " "), err)
		}
	}
	return nil
}

// browserOpenCommand returns the platform launcher for a handoff URL. macOS
// pins Chrome — the papio extension lives there and handoff tabs must open
// where the extension can adopt their downloads. Other platforms hand the URL
// to the default browser; papio doctor verifies the extension host.
func browserOpenCommand(target string) (string, []string) {
	switch runtime.GOOS {
	case "darwin":
		return "open", []string{"-b", chromeBundleID, target}
	case "windows":
		return "rundll32", []string{"url.dll,FileProtocolHandler", target}
	default:
		return "xdg-open", []string{target}
	}
}

// chromeBundleID pins macOS handoff tabs to the browser hosting the papio
// extension. The macOS handoff launcher targets Chrome only; the
// native-messaging host itself already registers Chrome, Chromium forks, and
// Firefox, so a configured Firefox or fork host keeps working there.
const chromeBundleID = "com.google.Chrome"

func commandExec(ctx context.Context, name string, args ...string) error {
	output, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		if trimmed := strings.TrimSpace(string(output)); trimmed != "" {
			if len(trimmed) > 200 {
				trimmed = trimmed[:200]
			}
			return fmt.Errorf("%s: %w: %s", name, err, trimmed)
		}
		// Name the command even without output: a bare "exit status 1" is
		// undebuggable from the CLI surface.
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func newArtifactsCommand(opt *options) *cobra.Command {
	command := &cobra.Command{Use: "artifacts", Short: "Inspect validated immutable artifacts"}
	var sha bool
	get := &cobra.Command{
		Use:         "get <job-id-or-sha256>",
		Short:       "Show a validated artifact",
		Annotations: map[string]string{"mcp:read-only": "true"},
		Args:        cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			params := map[string]string{"job_id": args[0]}
			if sha {
				params = map[string]string{"sha256": args[0]}
			}
			var result api.ArtifactResult
			if err := opt.call(cmd.Context(), "artifacts.get", params, &result); err != nil {
				return err
			}
			return opt.printResult(result, "%s\t%s\t%d bytes", result.Artifact.SHA256, result.Artifact.Path, result.Artifact.SizeBytes)
		},
	}
	get.Flags().BoolVar(&sha, "sha256", false, "interpret argument as an artifact hash")
	locate := &cobra.Command{
		Use:   "locate <job-id>",
		Short: "Print where one job's validated artifact bytes live",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var result api.ArtifactLocation
			if err := opt.call(cmd.Context(), "artifacts.locate",
				map[string]string{"job_id": args[0]}, &result); err != nil {
				if isUnknownMethod(err) {
					return daemonUpgradeRequired("artifacts.locate")
				}
				return err
			}
			return opt.printResult(result, "%s\t%s\t%d bytes", result.SHA256, result.Path, result.SizeBytes)
		},
	}
	validation := &cobra.Command{
		Use:         "validation <job-id>",
		Short:       "Print the full validation report for every candidate a job validated",
		Annotations: map[string]string{"mcp:read-only": "true"},
		Long: "Print the full validation report for every candidate a job validated.\n\n" +
			"`artifacts get` returns the shared, content-addressed artifact row —\n" +
			"which is all it can return, because an artifact belongs to every job\n" +
			"that obtained the same bytes (ADR-0007). This is the per-job evidence:\n" +
			"the payload gate, the structural parse, text extraction, and the\n" +
			"identity decision, each with the reasons and capability evidence behind\n" +
			"it, for the candidates that were kept AND the ones that were rejected.\n\n" +
			"Each report is a versioned document (validation-report/1). A job\n" +
			"validated before this evidence was recorded lists no reports; that\n" +
			"is an absence, not an empty verdict.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var result api.ValidationResult
			if err := opt.call(cmd.Context(), "artifacts.validation",
				map[string]string{"job_id": args[0]}, &result); err != nil {
				if isUnknownMethod(err) {
					return daemonUpgradeRequired("artifacts.validation")
				}
				return err
			}
			if opt.jsonOutput {
				return opt.printJSON(result)
			}
			if len(result.Reports) == 0 {
				_, err := fmt.Fprintf(opt.out,
					"no validation evidence recorded for %s — the job predates recorded reports, or nothing has been validated yet\n",
					result.JobID)
				return err
			}
			for _, report := range result.Reports {
				accepted := ""
				if report.Accepted {
					accepted = "\taccepted"
				}
				if _, err := fmt.Fprintf(opt.out, "candidate %d\t%s\t%s%s\n%s\n",
					report.CandidateID, report.Outcome, report.RecordedAt, accepted, report.Document); err != nil {
					return err
				}
			}
			return nil
		},
	}
	var textPages string
	var textMaxBytes int
	var textSHA bool
	text := &cobra.Command{
		Use:         "text <job-id-or-sha256>",
		Short:       "Print the extracted text of a validated artifact, one page range at a time",
		Annotations: map[string]string{"mcp:read-only": "true"},
		Long: "Read a validated PDF with pdftotext on the daemon host. For sparse pages,\n" +
			"the daemon also uses pdftoppm and Tesseract when available (up to three pages\n" +
			"per read). ocr_used reports whether OCR supplied text. The daemon caches text\n" +
			"privately in the profile and checks access and the PDF hash on every read.\n\n" +
			"Only the artifact of a job in state ready or imported is served. A job in any\n" +
			"other state, a quarantined file, a hash held only by jobs that are not ready or\n" +
			"imported, and an unknown hash are each refused with a distinct error.\n\n" +
			"One read returns at most 131072 bytes (128 KiB) of text, a limit chosen so the\n" +
			"JSON-escaped result always fits the daemon's 1 MiB result cap. --max-bytes may\n" +
			"lower that limit, never raise it. Page ranges are the paging mechanism: when\n" +
			"truncated is true, read on from last_page with --pages <last_page>-<end>.\n\n" +
			"  --pages 2-3     pages 2 and 3\n" +
			"  --pages 5       page 5 only\n" +
			"  --sha256        treat the argument as an artifact hash, not a job id\n\n" +
			"--json prints {text, first_page, last_page, pages_total, chars, truncated,\n" +
			"ocr_used}. Without --json the text is printed with terminal control characters\n" +
			"removed (the text comes from an untrusted file); --json keeps it byte-exact.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			params := map[string]any{"job_id": args[0]}
			if textSHA {
				params = map[string]any{"sha256": args[0]}
			}
			resumeEnd := 0
			if cmd.Flags().Changed("pages") {
				first, last, err := parsePageRange(textPages)
				if err != nil {
					return err
				}
				params["first_page"], params["last_page"] = first, last
				resumeEnd = last
			}
			if cmd.Flags().Changed("max-bytes") {
				if textMaxBytes < 1 || textMaxBytes > pdf.MaxTextBytes {
					return usagef("--max-bytes must be between 1 and %d", pdf.MaxTextBytes)
				}
				params["max_bytes"] = textMaxBytes
			}
			var result api.ArtifactTextResult
			if err := opt.call(cmd.Context(), "artifacts.text_v1", params, &result); err != nil {
				if isUnknownMethod(err) {
					return daemonUpgradeRequired("artifacts.text_v1")
				}
				return err
			}
			if opt.jsonOutput {
				return opt.printJSON(result)
			}
			if _, err := io.WriteString(opt.out, printableText(result.Text)); err != nil {
				return err
			}
			if result.Truncated {
				if resumeEnd == 0 {
					resumeEnd = result.PagesTotal
				}
				resume := strconv.Itoa(result.LastPage)
				if resumeEnd > result.LastPage {
					resume += "-" + strconv.Itoa(resumeEnd)
				}
				_, err := fmt.Fprintf(opt.errOut,
					"text truncated at page %d of %d; continue with --pages %s\n",
					result.LastPage, result.PagesTotal, resume)
				return err
			}
			return nil
		},
	}
	text.Flags().StringVar(&textPages, "pages", "", "page range to read, a-b or a (default: the whole document, up to the byte and OCR limits)")
	text.Flags().IntVar(&textMaxBytes, "max-bytes", pdf.MaxTextBytes, "lower the per-read byte limit (never above 131072)")
	text.Flags().BoolVar(&textSHA, "sha256", false, "interpret argument as an artifact hash")
	command.AddCommand(locate)
	command.AddCommand(get)
	command.AddCommand(validation)
	command.AddCommand(text)
	return command
}

// parsePageRange reads --pages: "a-b" or a single page "a", both 1-based.
func parsePageRange(value string) (first, last int, err error) {
	bad := usagef("--pages %q: want a page number or a range like 2-3 (1-based, first <= last)", value)
	from, to, isRange := strings.Cut(value, "-")
	first, err = strconv.Atoi(from)
	if err != nil || first < 1 {
		return 0, 0, bad
	}
	if !isRange {
		return first, first, nil
	}
	last, err = strconv.Atoi(to)
	if err != nil || last < first {
		return 0, 0, bad
	}
	return first, last, nil
}

// printableText prepares untrusted extracted text for a terminal. Line
// structure survives: store.StripTerminalControls removes newlines and tabs
// along with the real controls, so it runs per line, and a page break becomes
// a blank line rather than vanishing into the next page's first word.
func printableText(text string) string {
	if text == "" {
		return ""
	}
	lines := strings.Split(strings.ReplaceAll(text, "\f", "\n\n"), "\n")
	for i, line := range lines {
		lines[i] = store.StripTerminalControls(line)
	}
	out := strings.Join(lines, "\n")
	if !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return out
}

func newBundleCommand(opt *options) *cobra.Command {
	command := &cobra.Command{Use: "bundle", Short: "Read and export validated acquisition bundles"}
	var outputDir string
	export := &cobra.Command{
		Use:   "export <job-id>",
		Short: "Export an idempotent bundle directory",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(outputDir) == "" {
				return usagef("--output is required")
			}
			// The daemon is a separate process with its own working directory,
			// so a relative destination must be resolved here, where the
			// operator's directory is.
			destination, err := filepath.Abs(outputDir)
			if err != nil {
				return fmt.Errorf("resolving --output: %w", err)
			}
			result, err := exportBundleResult(cmd.Context(), opt, args[0], destination)
			if err != nil {
				return err
			}
			return opt.printResult(result, "Exported %s", result.Path)
		},
	}
	export.Flags().StringVarP(&outputDir, "output", "o", "", "destination directory")
	document := &cobra.Command{
		Use:   "document <job-id>",
		Short: "Print the acquisition bundle without writing it anywhere",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var result api.DocumentResult
			if err := opt.call(cmd.Context(), "bundle.document",
				map[string]string{"job_id": args[0]}, &result); err != nil {
				if isUnknownMethod(err) {
					return daemonUpgradeRequired("bundle.document")
				}
				return err
			}
			// The document already ends with the newline bundle.json is written
			// with, so it is emitted verbatim rather than through printResult,
			// which would append a second one. `papio bundle document <job> >
			// bundle.json` must reproduce the exported file byte for byte.
			if opt.jsonOutput {
				return opt.printJSON(result)
			}
			_, err := io.WriteString(opt.out, result.Document)
			return err
		},
	}
	command.AddCommand(document)
	command.AddCommand(export)
	return command
}

// Older daemons can hold supplements but export only the main PDF. Check the
// receipt before allowing that fallback. Daemons older than jobs.receipt also
// predate components (ADR-0007).
func exportBundleResult(ctx context.Context, opt *options, jobID, outputDir string) (api.BundleResult, error) {
	params := map[string]string{"job_id": jobID, "output_dir": outputDir}
	var result api.BundleResult
	if err := opt.call(ctx, "bundle.export_v3", params, &result); !isUnknownMethod(err) {
		return result, err
	}
	var receipt api.Receipt
	if err := opt.call(ctx, "jobs.receipt", map[string]string{"job_id": jobID}, &receipt); err != nil && !isUnknownMethod(err) {
		return api.BundleResult{}, err
	}
	for _, c := range receipt.Components {
		if c.Role != job.ComponentMain {
			return api.BundleResult{}, fmt.Errorf("the running daemon would omit the %s PDF: %w", c.Role, daemonUpgradeRequired("bundle.export_v3"))
		}
	}
	if err := opt.call(ctx, "bundle.export_v2", params, &result); !isUnknownMethod(err) {
		return result, err
	}
	err := opt.call(ctx, "bundle.export", params, &result)
	return result, err
}

// refileRefusal prefixes a refile error with what failed, except for a
// conflict refusal: the daemon message already names the job, the cause and
// the next step, so a prefix would only repeat it.
func refileRefusal(prefix string, err error) error {
	var remote *ipc.RemoteError
	if errors.As(err, &remote) && remote.Code == "conflict" {
		return err
	}
	return fmt.Errorf("%s: %w", prefix, err)
}
