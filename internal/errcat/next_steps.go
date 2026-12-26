// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package errcat

import (
	"strings"
	"time"

	"papio/internal/config"
	"papio/internal/job"
)

// NextStep kinds. They are machine-readable, so a surface can offer its own
// control for a step (the extension's file picker for supply_pdf).
const (
	StepReopenHandoff    = "reopen_handoff"
	StepSupplyPDF        = "supply_pdf"
	StepDocumentDelivery = "document_delivery"
	StepWaitForRecheck   = "wait_for_recheck"
)

// NextStep is one thing that can still recover an unavailable paper. Command
// is the exact command for this job, empty when the step needs none. At is the
// RFC3339 time a wait_for_recheck step names.
type NextStep struct {
	Kind    string `json:"kind"`
	Text    string `json:"text"`
	Command string `json:"command,omitempty"`
	At      string `json:"at,omitempty"`
}

// NextSteps lists, best first, what can still recover an unavailable job. It
// is nil for every other state. It reads only what papio recorded and the
// current configuration: it contacts nothing, and a route that is not
// configured is left out rather than advertised.
//
// events are the job's events, oldest first, as job.Store.Events returns them.
func NextSteps(row *job.Row, events []map[string]any, cfg config.Config) []NextStep {
	if row == nil || row.State != job.StateUnavailable {
		return nil
	}
	var steps []NextStep
	if row.TerminalReason == string(job.TerminalReasonBrowserRejected) && resolverRoute(row, cfg) {
		steps = append(steps, NextStep{
			Kind:    StepReopenHandoff,
			Text:    "Open the paper in the browser again; the browser dropped it without a reason.",
			Command: "papio jobs redrive " + row.ID + " --revision 0",
		})
	}
	steps = append(steps, NextStep{
		Kind:    StepSupplyPDF,
		Text:    "If you have the PDF, for example from an author or an interlibrary loan, give it to papio. It checks that the file is this paper.",
		Command: "papio jobs supply-pdf " + row.ID + " <path-to-pdf>",
	})
	if step, ok := deliveryStep(row, events, cfg); ok {
		steps = append(steps, step)
	}
	if step, ok := recheckStep(row, events, cfg); ok {
		steps = append(steps, step)
	}
	return steps
}

// resolverRoute reports whether a redrive can still build a resolver link for
// the job: its resolver is configured and the work has an identifier one takes.
func resolverRoute(row *job.Row, cfg config.Config) bool {
	base, configured := cfg.OpenURLBaseFor(row.Policy.Resolver)
	return configured && base != "" && (row.Work.DOI != "" || row.Work.PMID != "" || row.Work.ISBN != "")
}

// deliveryStep offers document delivery only where a retry can reach it: the
// job's institution configures it, the effective access mode uses it, and the
// work has an identifier a request can carry.
func deliveryStep(row *job.Row, events []map[string]any, cfg config.Config) (NextStep, bool) {
	inst, _ := cfg.InstitutionFor(row.Policy.Resolver)
	if inst.DocumentDelivery == nil || cfg.EffectiveAccessMode(row.Policy.AccessMode) == config.ModeConservative {
		return NextStep{}, false
	}
	switch job.TerminalReason(row.TerminalReason) {
	case job.TerminalReasonNoIdentifier, job.TerminalReasonDOINotRegistered:
		return NextStep{}, false
	}
	text := "Your library's document delivery is configured. Retry the job: papio checks its sources again, and can fall back to document delivery if nothing else has the paper."
	if detail := latestEvent(events, "delivery.gate_evaluated"); detail != nil {
		switch decision, _ := detail["decision"].(string); decision {
		case "submit":
			text += " Last time, papio could send the request itself."
		case "":
		default:
			text += " Last time, the request needed you to send it"
			if blockers := stringList(detail["blockers"]); len(blockers) != 0 {
				text += " (" + strings.Join(blockers, ", ") + ")"
			}
			text += "."
		}
	}
	return NextStep{Kind: StepDocumentDelivery, Text: text, Command: "papio jobs retry " + row.ID}, true
}

// recheckStep names the maintenance re-check (app.UnavailableRecheck) that
// submits an unavailable job's work again by itself, once per job.
func recheckStep(row *job.Row, events []map[string]any, cfg config.Config) (NextStep, bool) {
	if detail := latestEvent(events, "unavailable.recheck"); detail != nil {
		replacement, _ := detail["new_job_id"].(string)
		if replacement == "" {
			return NextStep{}, false
		}
		return NextStep{
			Kind:    StepWaitForRecheck,
			Text:    "papio already checked this paper again under a new job.",
			Command: "papio jobs get " + replacement,
		}, true
	}
	days := cfg.Zotio.UnavailableRecheckDays
	settled, err := time.Parse(time.RFC3339Nano, row.UpdatedAt)
	if days <= 0 || err != nil || job.RecheckExempt(row.TerminalReason) || recheckRefused(events) {
		return NextStep{}, false
	}
	at := settled.UTC().Add(time.Duration(days) * 24 * time.Hour)
	return NextStep{
		Kind: StepWaitForRecheck,
		Text: "Or do nothing: from " + at.Format("2006-01-02") + " this paper is due for papio's automatic re-check.",
		At:   at.Format(time.RFC3339),
	}, true
}

// recheckRefused reports a re-check refusal recorded since the job last became
// unavailable. app.UnavailableRecheck skips such a job.
func recheckRefused(events []map[string]any) bool {
	for i := len(events) - 1; i >= 0; i-- {
		switch events[i]["kind"] {
		case "unavailable.recheck_refused":
			return true
		case "job.transition":
			if detail, _ := events[i]["detail"].(map[string]any); detail["to"] == job.StateUnavailable {
				return false
			}
		}
	}
	return false
}

func latestEvent(events []map[string]any, kind string) map[string]any {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i]["kind"] == kind {
			detail, _ := events[i]["detail"].(map[string]any)
			return detail
		}
	}
	return nil
}

func stringList(value any) []string {
	switch list := value.(type) {
	case []string:
		return list
	case []any:
		var out []string
		for _, item := range list {
			if text, ok := item.(string); ok {
				out = append(out, text)
			}
		}
		return out
	}
	return nil
}
