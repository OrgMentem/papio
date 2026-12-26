// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"

	"papio/internal/api"
	"papio/internal/config"
	"papio/internal/errcat"
	"papio/internal/job"
	"papio/internal/store"
	"papio/internal/syspause"
)

const statusRecentWindow = 24 * time.Hour

type statusSnapshot struct {
	GeneratedAt        string        `json:"generated_at"`
	LibraryMissingPDFs *int          `json:"library_missing_pdfs,omitempty"`
	Groups             []statusGroup `json:"groups"`
	// Queue counts the jobs the scheduler runs, by queue class.
	Queue []job.QueueClassSummary `json:"queue,omitempty"`
	// Pause is present only while acquisition is paused.
	Pause *syspause.State `json:"pause,omitempty"`
	// IncompleteStates names the active states holding more jobs than one
	// status read returns; the board shows the newest statusListLimit of each.
	IncompleteStates []string `json:"incomplete_states,omitempty"`
}

type statusGroup struct {
	Phase string      `json:"phase"`
	Jobs  []statusJob `json:"jobs"`
}

type statusJob struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	Provider     string `json:"provider"`
	State        string `json:"state"`
	Age          string `json:"age"`
	Reason       string `json:"reason,omitempty"`
	Category     string `json:"category,omitempty"`
	Guidance     string `json:"guidance,omitempty"`
	ImportStatus string `json:"import_status,omitempty"`
	Institution  string `json:"institution,omitempty"`
	Command      string `json:"command,omitempty"`
	QuietReason  string `json:"quiet_reason,omitempty"`
	// NextSteps is set for an unavailable job only.
	NextSteps []errcat.NextStep `json:"next_steps,omitempty"`
}

// statusFollowInterval is the --follow refresh period; tests shorten it.
var statusFollowInterval = 2 * time.Second

func newStatusCommand(opt *options) *cobra.Command {
	var follow bool
	command := &cobra.Command{
		Use:         "status",
		Short:       "Show active and recent acquisition jobs",
		Annotations: map[string]string{"mcp:read-only": "true"},
		Args:        cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// Fetched once per invocation, not per --follow tick: the count
			// shells out to zotio's mirror and is stable on a 2s horizon.
			libraryMissing := loadLibraryMissing(cmd.Context(), opt)
			refresh := func() error {
				snapshot, err := loadStatusSnapshot(cmd.Context(), opt, time.Now())
				if err != nil {
					return err
				}
				snapshot.LibraryMissingPDFs = libraryMissing
				snapshot.Pause = loadPause(cmd.Context(), opt)
				if opt.jsonOutput {
					return opt.printJSON(snapshot)
				}
				return renderStatusRefresh(opt.out, snapshot, follow && statusTTY(opt.out))
			}
			if !follow {
				return refresh()
			}
			if err := refresh(); err != nil {
				return err
			}
			ticker := time.NewTicker(statusFollowInterval)
			defer ticker.Stop()
			for {
				select {
				case <-cmd.Context().Done():
					return nil
				case <-ticker.C:
					err := refresh()
					// An interrupt during a refresh ends the follower as one
					// between two refreshes does.
					if cmd.Context().Err() != nil {
						return nil
					}
					if err != nil {
						return err
					}
				}
			}
		},
	}
	command.Flags().BoolVar(&follow, "follow", false, "refresh every 2 seconds until interrupted; with --json, emit one compact JSON snapshot per line (NDJSON) and stop without a final aggregate")
	return command
}

// loadLibraryMissing best-effort reads zotio's missing-PDF count for the
// library-completeness line. nil (no line) when zotio is not configured or
// the read fails — status must never break on the optional integration.
func loadLibraryMissing(ctx context.Context, opt *options) *int {
	var result struct {
		Missing int `json:"missing"`
	}
	if err := opt.call(ctx, "zotio.missing_count", map[string]string{}, &result); err != nil {
		return nil
	}
	return &result.Missing
}

// statusListLimit is the most rows one jobs.list read returns
// (job.ListLimitMax).
const statusListLimit = job.ListLimitMax

// statusActiveStates are the non-terminal states the board shows regardless
// of age.
var statusActiveStates = []string{
	job.StateQueued, job.StateResolving, job.StateFetching, job.StateValidating,
	job.StateRetryWait, job.StateAwaitingHuman, job.StateNeedsReview,
}

// loadStatusRows reads the recent window and, separately, every active
// state. One newest-first read is not enough: jobs.list orders by creation,
// so 500 newer settled jobs push an older job that is still parked on a
// human out of the page, and the board looked empty while it waited. The
// per-state reads find it; a state holding more than one read returns is
// reported rather than silently cut.
func loadStatusRows(ctx context.Context, opt *options) ([]job.Row, []string, error) {
	rows, _, err := listJobsPage(ctx, opt, map[string]any{"limit": statusListLimit}, statusListLimit)
	if err != nil {
		return nil, nil, err
	}
	seen := make(map[string]bool, len(rows))
	for _, row := range rows {
		seen[row.ID] = true
	}
	var truncated []string
	for _, state := range statusActiveStates {
		active, more, err := listJobsPage(ctx, opt, map[string]any{"state": state, "limit": statusListLimit}, statusListLimit)
		if err != nil {
			return nil, nil, err
		}
		if more {
			truncated = append(truncated, state)
		}
		for _, row := range active {
			if !seen[row.ID] {
				seen[row.ID] = true
				rows = append(rows, row)
			}
		}
	}
	return rows, truncated, nil
}

func loadStatusSnapshot(ctx context.Context, opt *options, now time.Time) (statusSnapshot, error) {
	rows, truncated, err := loadStatusRows(ctx, opt)
	if err != nil {
		return statusSnapshot{}, err
	}

	details := make(map[string]api.JobDetail, len(rows))
	for _, row := range rows {
		if !showStatusRow(row, now) {
			continue
		}
		var detail api.JobDetail
		if err := opt.call(ctx, "jobs.get", map[string]string{"job_id": row.ID}, &detail); err != nil {
			return statusSnapshot{}, err
		}
		details[row.ID] = detail
	}
	cfg, _ := opt.loadConfig() // best-effort; guidance degrades to generic without it
	snapshot := buildStatusSnapshot(rows, details, now, cfg)
	snapshot.IncompleteStates = truncated
	snapshot.Queue = loadQueueSummary(ctx, opt)
	return snapshot, nil
}

func buildStatusSnapshot(rows []job.Row, details map[string]api.JobDetail, now time.Time, cfg config.Config) statusSnapshot {
	groups := map[string][]statusJob{
		"working":            nil,
		"awaiting_human":     nil,
		"needs_review":       nil,
		"ready":              nil,
		"imported":           nil,
		"failed_unavailable": nil,
	}
	for _, row := range rows {
		detail := details[row.ID]
		if detail.Job != nil {
			row = *detail.Job
		}
		if !showStatusRow(row, now) {
			continue
		}
		group := statusPhase(row.State)
		if group == "" {
			continue
		}
		title := row.Work.Title
		if strings.TrimSpace(title) == "" {
			title = row.Work.Describe()
		}
		item := statusJob{
			ID:       row.ID,
			Title:    shortTitle(title),
			Provider: eventProvider(detail.Events),
			State:    row.State,
			Age:      formatStatusAge(row.UpdatedAt, now),
		}
		if item.Title == "" {
			item.Title = "(untitled)"
		}
		if group == "awaiting_human" || group == "needs_review" || group == "failed_unavailable" {
			item.Reason = transitionReason(detail.Events, row.State)
			if row.TerminalReason != "" {
				item.Reason = row.TerminalReason
			}
			exp := errcat.ExplainWithOpenAction(row.State, item.Reason, row.Policy.Resolver, row.Policy.AccessMode, detail.Actions, cfg)
			item.Category = exp.Category
			item.Guidance = exp.Guidance
			item.Command = exp.Command
			item.NextSteps = errcat.NextSteps(&row, detail.Events, cfg)
			var current *job.HumanAction
			for i := range detail.Actions {
				action := &detail.Actions[i]
				if action.Status == "open" && (current == nil || action.ID > current.ID) {
					current = action
				}
			}
			if current != nil {
				if current.RequiresAuth || current.Kind == job.ActionKindDocumentDelivery {
					item.Institution = row.Policy.Resolver
					if item.Institution == "" {
						item.Institution = "default"
					}
				}
				if current.Quiesced(now) {
					item.QuietReason = "Reminders stopped after 7 days. The action remains open."
				}
				if current.Kind == "openurl_handoff" || current.Kind == "manual_download" {
					if current.Quiesced(now) {
						item.QuietReason = "Automatic browser offers and reminders stopped after 7 days. You can still open this paper."
					} else if job.ProjectHandoffOfferState(detail.Events, current.CreatedAt, now).Quiesced {
						item.QuietReason = "Automatic browser offers stopped after repeated attempts without progress. You can still open this paper."
					}
				}
			}
		}
		if group == "ready" {
			item.ImportStatus = autoImportStatus(detail.Events)
			switch item.ImportStatus {
			case "waiting":
				// A wait for Zotero is not a failed import: say what ends it.
				item.Guidance = zoteroWaitingGuidance(autoImportReason(detail.Events))
			case "queued":
				item.Guidance = queuedImportGuidance(detail.Events)
			}
		}
		groups[group] = append(groups[group], item)
	}

	ordered := []struct {
		phase string
		label string
	}{
		{"working", "working"},
		{"awaiting_human", "awaiting_human"},
		{"needs_review", "needs_review"},
		{"ready", "ready (last 24h)"},
		{"imported", "imported (last 24h)"},
		{"failed_unavailable", "failed / unavailable"},
	}
	snapshot := statusSnapshot{GeneratedAt: now.UTC().Format(time.RFC3339Nano)}
	for _, group := range ordered {
		if len(groups[group.phase]) == 0 {
			continue
		}
		snapshot.Groups = append(snapshot.Groups, statusGroup{Phase: group.label, Jobs: groups[group.phase]})
	}
	return snapshot
}

func showStatusRow(row job.Row, now time.Time) bool {
	if !job.Terminal(row.State) {
		return true
	}
	updated, err := time.Parse(time.RFC3339Nano, row.UpdatedAt)
	return err == nil && !updated.Before(now.Add(-statusRecentWindow))
}

func statusPhase(state string) string {
	switch state {
	case job.StateQueued, job.StateResolving, job.StateFetching, job.StateValidating, job.StateRetryWait:
		return "working"
	case job.StateAwaitingHuman:
		return "awaiting_human"
	case job.StateNeedsReview:
		return "needs_review"
	case job.StateReady:
		return "ready"
	case job.StateImported:
		return "imported"
	case job.StateFailed, job.StateUnavailable, job.StateCancelled:
		return "failed_unavailable"
	default:
		return ""
	}
}

func eventProvider(events []map[string]any) string {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i]["kind"] == "browser.provider_outcome" {
			if host := eventDetailString(events[i], "host"); host != "" {
				return host
			}
			if adapter := eventDetailString(events[i], "adapter_id"); adapter != "" {
				return adapter
			}
		}
		if value := eventDetailString(events[i], "source"); value != "" {
			return value
		}
	}
	return "—"
}

func transitionReason(events []map[string]any, state string) string {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i]["kind"] != "job.transition" || eventDetailString(events[i], "to") != state {
			continue
		}
		if reason := eventDetailString(events[i], "reason"); reason != "" {
			return shortText(reason, 72)
		}
	}
	return "—"
}

func autoImportStatus(events []map[string]any) string {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i]["kind"] == "zotio.auto_import" {
			if status := eventDetailString(events[i], "status"); status != "" {
				return status
			}
		}
	}
	return "—"
}

// autoImportReason is the reason on the latest zotio.auto_import event.
func autoImportReason(events []map[string]any) string {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i]["kind"] == "zotio.auto_import" {
			return eventDetailString(events[i], "reason")
		}
	}
	return ""
}

func zoteroWaitingGuidance(reason string) string {
	switch reason {
	case "zotero_unresponsive":
		return "Zotero desktop is open but not responding. Restart Zotero and papio adds these papers."
	case "zotero_connector_off":
		return "Zotero desktop does not accept papers from papio. In Zotero, turn on Settings > Advanced > \"Allow other applications to communicate with Zotero\"."
	case "zotero_busy":
		return "Zotero desktop is busy. papio adds these papers when it answers."
	case "zotero_connector_unreachable":
		return "Zotero desktop is starting. papio adds these papers when it is ready."
	}
	return "Zotero desktop is closed. Open Zotero and papio adds these papers."
}

func eventDetailString(event map[string]any, key string) string {
	detail, _ := event["detail"].(map[string]any)
	value, _ := detail[key].(string)
	return value
}

func shortTitle(value string) string { return shortText(value, 50) }

func shortText(value string, limit int) string {
	value = strings.Join(strings.Fields(value), " ")
	if limit <= 0 {
		return ""
	}
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	if limit == 1 {
		return "…"
	}
	return string(runes[:limit-1]) + "…"
}

func formatStatusAge(timestamp string, now time.Time) string {
	at, err := time.Parse(time.RFC3339Nano, timestamp)
	if err != nil {
		return "—"
	}
	age := now.Sub(at)
	if age <= 0 || age < time.Minute {
		return "now"
	}
	if age < time.Hour {
		return fmt.Sprintf("%dm", int(age/time.Minute))
	}
	if age < 24*time.Hour {
		return fmt.Sprintf("%dh", int(age/time.Hour))
	}
	return fmt.Sprintf("%dd", int(age/(24*time.Hour)))
}

func renderStatusRefresh(out io.Writer, snapshot statusSnapshot, terminal bool) error {
	if terminal {
		if _, err := fmt.Fprint(out, "\x1b[H\x1b[2J"); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(out, "papio status  %s\n", snapshot.GeneratedAt); err != nil {
		return err
	}
	if snapshot.Pause != nil {
		if _, err := fmt.Fprintln(out, pauseLine(*snapshot.Pause)); err != nil {
			return err
		}
	}
	if snapshot.LibraryMissingPDFs != nil {
		missing := *snapshot.LibraryMissingPDFs
		line := "Library: complete — no items missing PDFs\n"
		if missing > 0 {
			line = fmt.Sprintf("Library: %d item(s) missing PDFs — papio acquire --from-zotio queues them (25 per run by default)\n", missing)
		}
		if _, err := fmt.Fprint(out, line); err != nil {
			return err
		}
	}
	if err := renderQueueSummary(out, snapshot.Queue); err != nil {
		return err
	}
	for _, state := range snapshot.IncompleteStates {
		if _, err := fmt.Fprintf(out, "truncated: more than %d %s jobs; showing the newest %d\n", statusListLimit, state, statusListLimit); err != nil {
			return err
		}
	}
	if len(snapshot.Groups) == 0 {
		_, err := fmt.Fprintln(out, "No active or recent jobs.")
		return err
	}
	for _, group := range snapshot.Groups {
		if _, err := fmt.Fprintf(out, "\n%s (%d)\n", strings.ToUpper(group.Phase), len(group.Jobs)); err != nil {
			return err
		}
		for _, items := range groupStatusJobs(group.Jobs) {
			first := items[0]
			heading := first.Category
			if heading == "" {
				heading = first.State
			}
			if first.Institution != "" {
				heading += " / institution: " + first.Institution
			}
			heading += " / provider: " + first.Provider
			if _, err := fmt.Fprintf(out, "\n%s (%d)\n", store.StripTerminalControls(heading), len(items)); err != nil {
				return err
			}
			for _, guidance := range []string{first.Guidance, first.QuietReason} {
				if guidance != "" {
					if _, err := fmt.Fprintf(out, "    → %s\n", store.StripTerminalControls(guidance)); err != nil {
						return err
					}
				}
			}
			for _, item := range items {
				detail := item.State + "; " + item.Age
				if item.ImportStatus != "" && item.ImportStatus != "—" {
					detail += "; import=" + item.ImportStatus
				}
				// Keep raw metadata in JSON; strip controls only at the text sink.
				if _, err := fmt.Fprintf(out, "  %s  [%s]\n    %s\n",
					store.StripTerminalControls(item.Title),
					store.StripTerminalControls(detail),
					store.StripTerminalControls(item.ID)); err != nil {
					return err
				}
				if item.Command != "" {
					if _, err := fmt.Fprintf(out, "    → %s\n", store.StripTerminalControls(item.Command)); err != nil {
						return err
					}
				}
				if _, err := fmt.Fprint(out, renderNextSteps(item.NextSteps)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// Group only identical explanations. Different institutions, provider hosts,
// access requirements, and quiet reasons must never borrow each other's advice.
// Keep first-seen order, including within each group, across refreshes.
func groupStatusJobs(items []statusJob) [][]statusJob {
	type key struct {
		institution, provider, category, guidance, quiet string
	}
	indices := make(map[key]int)
	var groups [][]statusJob
	for _, item := range items {
		k := key{item.Institution, item.Provider, item.Category, item.Guidance, item.QuietReason}
		index, ok := indices[k]
		if !ok {
			index = len(groups)
			indices[k] = index
			groups = append(groups, nil)
		}
		groups[index] = append(groups[index], item)
	}
	return groups
}

func statusTTY(out io.Writer) bool {
	file, ok := out.(interface{ Fd() uintptr })
	return ok && (isatty.IsTerminal(file.Fd()) || isatty.IsCygwinTerminal(file.Fd()))
}

func queuedImportGuidance(events []map[string]any) string {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i]["kind"] != "zotio.auto_import" {
			continue
		}
		detail, _ := events[i]["detail"].(map[string]any)
		if detail["reason"] == "citation_metadata_unavailable" {
			return store.ActivityText("zotio.auto_import", detail)
		}
		break
	}
	return "Zotero desktop is ready. papio adds these papers within minutes."
}
