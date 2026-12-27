// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package batch

import (
	"fmt"
	"strings"

	"papio/internal/job"
)

// RetrievalFlow counts distinct works, not submissions or download attempts.
// It stops at validation: a failed library import still means we got the PDF.
type RetrievalFlow struct {
	works, owned, invalid, unsubmitted, cancelled int
	retrieved, unavailable, pending               int
	routes, reasons                               map[string]int
}

// Add records a batch outcome or the corresponding campaign job state once.
func (f *RetrievalFlow) Add(outcome, reason, accessBasis string) {
	f.works++
	switch {
	case outcome == "invalid" || reason == "invalid_identifier":
		f.invalid++
	case outcome == OutcomeSkippedOwned:
		f.owned++
	case outcome == "not_submitted" || outcome == "submission_failed" || outcome == job.StateQueued ||
		outcome == OutcomeInProgress && reason == job.StateQueued ||
		outcome == OutcomeFailed && (reason == "submission" || reason == "missing_job"):
		f.unsubmitted++
	case outcome == job.StateCancelled || outcome == OutcomeFailed &&
		(reason == job.StateCancelled || reason == string(job.TerminalReasonCancelledByUser)):
		f.cancelled++
	case outcome == job.StateReady || outcome == OutcomeAcquired || outcome == OutcomeImported ||
		outcome == OutcomeExistingItemAttached || outcome == OutcomeBrowserFetchedThenImported || outcome == OutcomeImportFailed:
		f.retrieved++
		if f.routes == nil {
			f.routes = make(map[string]int)
		}
		f.routes[orDefault(accessBasis, ProvenanceUnknown)]++
	case outcome == OutcomeFailed || outcome == job.StateUnavailable:
		f.unavailable++
		if f.reasons == nil {
			f.reasons = make(map[string]int)
		}
		f.reasons[orDefault(reason, outcome)]++
	default:
		f.pending++
	}
}

// Markdown reports only the retrieval stages that papio can observe. It makes
// no claim about screening for eligibility or inclusion in a review.
func (f RetrievalFlow) Markdown(duplicates int) string {
	var out strings.Builder
	out.WriteString("\n## PRISMA retrieval flow\n\n")
	fmt.Fprintf(&out, "- Records identified: %d\n", f.works+duplicates)
	fmt.Fprintf(&out, "- Duplicate records: %d\n- Invalid records: %d\n- Already owned: %d\n", duplicates, f.invalid, f.owned)
	fmt.Fprintf(&out, "- Not started or missing a job: %d\n- Cancelled: %d\n", f.unsubmitted, f.cancelled)
	fmt.Fprintf(&out, "- Retrieval attempted: %d\n", f.retrieved+f.unavailable+f.pending)
	fmt.Fprintf(&out, "  - Retrieved: %d%s\n", f.retrieved, breakdown(f.routes))
	fmt.Fprintf(&out, "  - Not retrieved: %d%s\n", f.unavailable, breakdown(f.reasons))
	fmt.Fprintf(&out, "  - In progress or awaiting a decision: %d\n", f.pending)
	return out.String()
}

func breakdown(counts map[string]int) string {
	if len(counts) == 0 {
		return ""
	}
	return " (" + countLine(counts) + ")"
}
