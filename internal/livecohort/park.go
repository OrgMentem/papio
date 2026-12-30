// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package livecohort

import (
	"time"

	"papio/internal/api"
	"papio/internal/job"
)

// parkEvidence names one durable human-only stop. Two equal values prove that
// nothing was recorded for the job between the two reads.
type parkEvidence struct {
	actionID int64
	revision int64
	sha256   string
	lastSeq  float64 // Event sequence as decoded from JSON.
}

// parkWatch is how long one job has shown the same evidence.
type parkWatch struct {
	evidence parkEvidence
	since    time.Time
}

// observe returns how long the current evidence has held when the read that
// returned detail started, at asked. Any recorded change starts the
// confirmation again, at the time clock gives after that read; an ambiguous
// park has no confirmation.
func (w *parkWatch) observe(asked time.Time, clock func() time.Time, detail *api.JobDetailV3) time.Duration {
	evidence, ok := definitivePark(detail)
	if !ok {
		*w = parkWatch{}
		return 0
	}
	if w.evidence != evidence {
		*w = parkWatch{evidence: evidence, since: clock()}
		return 0
	}
	return asked.Sub(w.since)
}

// definitivePark reports a stop that only a person can end: a needs_review job
// on one open question, with no later retry or browser work. The daemon leaves
// that state by itself only when no action is open.
//
// Every awaiting_human job stays ambiguous, a terms step included: its handoff
// stays open beside it. A daemon that omits the sequence, the review binding
// or the transition proves nothing here and keeps the full window.
func definitivePark(detail *api.JobDetailV3) (parkEvidence, bool) {
	if detail.Job.State != job.StateNeedsReview {
		return parkEvidence{}, false
	}
	var open *api.ActionRow
	for i := range detail.Actions {
		if detail.Actions[i].Status != "open" {
			continue
		}
		if open != nil {
			return parkEvidence{}, false
		}
		open = &detail.Actions[i]
	}
	if open == nil || open.ID == 0 || open.Revision == 0 {
		return parkEvidence{}, false
	}
	reason, lastSeq, ok := quietSincePark(detail.Events)
	if !ok {
		return parkEvidence{}, false
	}
	switch open.Kind {
	case "verify_identity", "unsafe_pdf":
		// The accept is for these exact bytes, so the question needs them.
		if open.CandidateID == 0 || open.QuarantineSHA256 == "" {
			return parkEvidence{}, false
		}
	case "manual_download":
		// The operator must remove the rejected file before anything moves.
		if reason != "adopted_download_rejected_unquarantined" {
			return parkEvidence{}, false
		}
	default:
		return parkEvidence{}, false
	}
	return parkEvidence{
		actionID: open.ID, revision: open.Revision, sha256: open.QuarantineSHA256, lastSeq: lastSeq,
	}, true
}

// quietSincePark reads the reason of the latest transition and the last event
// sequence. It is false unless that transition entered needs_review and no
// retry, queued offer, sign-in, drive or download is pending after it.
func quietSincePark(events []map[string]any) (reason string, lastSeq float64, ok bool) {
	parked, browser := false, stageWaiting
	for _, event := range events {
		seq, sequenced := event["seq"].(float64)
		if !sequenced {
			return "", 0, false
		}
		lastSeq = seq
		kind, _ := event["kind"].(string)
		d, _ := event["detail"].(map[string]any)
		switch kind {
		case "job.transition":
			parked, browser = d["to"] == job.StateNeedsReview, stageWaiting
			reason, _ = d["reason"].(string)
		case "job.retry_requested":
			parked = false
		case "browser.download_started", "browser.agent_decision_requested":
			browser = stageDriving
		default:
			browser = browserStage(browser, kind, d)
		}
	}
	return reason, lastSeq, parked && browser == stageWaiting
}
