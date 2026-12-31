// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package livecohort

import (
	"time"

	"papio/internal/api"
	"papio/internal/job"
)

// Measurement is where one work spent its time and which explicit commands
// its history records. It covers every attempt of the job, and the original
// job of a corrected work, through readiness. Nil means nobody read a history.
type Measurement struct {
	// StageMS splits the recorded time without overlap. An absent stage has no
	// evidence; it is not a measured zero.
	StageMS map[string]int64 `json:"stage_ms,omitempty"`
	// Actions counts commands papio recorded, not who gave them: an agent can
	// use the same commands. An absent action is not proof that nobody acted.
	Actions map[string]int `json:"observed_actions,omitempty"`
	// Partial makes every value a lower bound: the last stage was still open,
	// or the history has a gap or an unusable timestamp.
	Partial bool `json:"partial,omitempty"`
}

const (
	// stageQueue is papio's own queue, or an offer the browser queued.
	stageQueue      = "queue"
	stageDiscovery  = "discovery"
	stageFetch      = "fetch"
	stageValidation = "validation"
	stageDriving    = "driving"
	stageSignIn     = "sign_in"
	// stageWaiting is awaiting_human with no evidence of a queued offer, a
	// drive or a sign-in. It does not say that a person was needed.
	stageWaiting = "waiting"
	stageReview  = "review"
	stageBackoff = "backoff"
)

const (
	actionReviewAccept   = "review_accept"
	actionReviewReject   = "review_reject"
	actionDismiss        = "action_dismiss"
	actionManualSupply   = "manual_supply"
	actionExplicitRetry  = "explicit_retry"
	actionPublisherRetry = "publisher_retry"
	actionHandoffOpen    = "handoff_open"
)

func knownStage(name string) bool {
	switch name {
	case stageQueue, stageDiscovery, stageFetch, stageValidation, stageDriving,
		stageSignIn, stageWaiting, stageReview, stageBackoff:
		return true
	}
	return false
}

func knownAction(name string) bool {
	switch name {
	case actionReviewAccept, actionReviewReject, actionDismiss, actionManualSupply,
		actionExplicitRetry, actionPublisherRetry, actionHandoffOpen:
		return true
	}
	return false
}

// measure reads the whole history again on each poll, so polls never add up.
func (r *Result) measure(detail *api.JobDetailV3) *Measurement {
	m := measureJob(detail)
	if r.CorrectedJobID == "" {
		return m
	}
	// The original stops at the instant the replacement is created.
	original := r.originalMeasurement
	if original == nil {
		m.Partial = true
		return m
	}
	for stage, ms := range original.StageMS {
		m.addStage(stage, ms)
	}
	for action, n := range original.Actions {
		m.addAction(action, n)
	}
	m.Partial = m.Partial || original.Partial
	return m
}

func (m *Measurement) addStage(stage string, ms int64) {
	if m.StageMS == nil {
		m.StageMS = make(map[string]int64)
	}
	m.StageMS[stage] += ms
}

func (m *Measurement) addAction(action string, n int) {
	if m.Actions == nil {
		m.Actions = make(map[string]int)
	}
	m.Actions[action] += n
}

func measureJob(detail *api.JobDetailV3) *Measurement {
	m := &Measurement{}
	c := stageClock{spent: make(map[string]time.Duration)}
	for _, event := range detail.Events {
		kind, _ := event["kind"].(string)
		d, _ := event["detail"].(map[string]any)
		// Import work follows readiness. Only the producer record, written
		// just after the ready transition, still describes the acquisition.
		if c.state == job.StateReady && kind != job.ArtifactProducerEvent {
			continue
		}
		if action := recordedAction(kind, d); action != "" {
			m.addAction(action, 1)
		}
		text, _ := event["at"].(string)
		at, err := time.Parse(time.RFC3339Nano, text)
		if err != nil {
			at = time.Time{}
		}
		c.observe(kind, d, at)
	}

	stage := c.stage()
	if stage != "" {
		// Nothing records when an open stage ends. Later events show only
		// that the job was still in it. Entry alone is evidence of the stage.
		c.partial = true
		if !c.since.IsZero() {
			c.spent[stage] += max(0, c.seen.Sub(c.since))
		}
	}
	if c.state == "" || detail.Job != nil && detail.Job.State != c.state &&
		(detail.Job.State != job.StateImported || c.state != job.StateReady) {
		c.partial = true
	}
	for stage, spent := range c.spent {
		m.addStage(stage, spent.Milliseconds())
	}
	m.Partial = c.partial
	return m
}

// stageClock is in one stage at a time, so no interval counts twice.
type stageClock struct {
	state   string
	browser string    // the stage while state is awaiting_human
	since   time.Time // latest boundary; zero when its time is unknown
	seen    time.Time // latest event inside the current stage
	spent   map[string]time.Duration
	partial bool
}

func (c *stageClock) stage() string {
	switch c.state {
	case job.StateQueued:
		return stageQueue
	case job.StateResolving:
		return stageDiscovery
	case job.StateFetching:
		return stageFetch
	case job.StateValidating:
		return stageValidation
	case job.StateAwaitingHuman:
		return c.browser
	case job.StateNeedsReview:
		return stageReview
	case job.StateRetryWait:
		return stageBackoff
	}
	return "" // Terminal, or not known yet.
}

func (c *stageClock) observe(kind string, d map[string]any, at time.Time) {
	state, browser, gap := c.state, c.browser, false
	switch kind {
	case "job.created":
		if state == "" {
			state = job.StateQueued
		}
	case "job.transition", "job.retry_requested":
		// An explicit retry moves the job without a transition event. Other
		// retry requests name no state: they start a new browser attempt.
		if to, _ := d["to"].(string); to != "" {
			// Recovery completes a journaled publication from backoff or
			// discovery, but its event keeps the journal's own origin.
			recovered := to == job.StateReady && d["from"] == job.StateValidating &&
				(c.state == job.StateRetryWait || c.state == job.StateResolving)
			gap = d["from"] != c.state && !recovered
			state = to
		} else if kind == "job.transition" {
			gap = true
		}
		if kind == "job.retry_requested" || state != c.state {
			browser = stageWaiting
		}
	default:
		if state == job.StateAwaitingHuman {
			browser = browserStage(browser, kind, d)
		}
	}
	c.move(state, browser, at, gap)
}

func (c *stageClock) move(state, browser string, at time.Time, gap bool) {
	before := c.stage()
	c.state, c.browser = state, browser
	if gap {
		c.partial = true
	} else if c.stage() == before {
		if at.After(c.seen) {
			c.seen = at
		}
		return
	}
	if before != "" && !gap {
		if at.IsZero() || c.since.IsZero() || at.Before(c.since) {
			c.partial = true
		} else {
			c.spent[before] += at.Sub(c.since)
		}
	}
	// A clock that stepped back must not count the same time twice.
	if at.IsZero() || at.After(c.since) {
		c.since = at
	}
	c.seen = time.Time{}
	if state == job.StateAwaitingHuman {
		// The entry is evidence of a wait or a drive even when no usable time
		// follows it. A gap already makes the zero a lower bound.
		c.spent[browser] += 0
	}
	// A newer daemon can name a state that belongs to no stage here.
	if c.stage() == "" && !job.Terminal(c.state) {
		c.partial = true
	}
}

// browserStage applies one browser event to a job in awaiting_human. An offer
// alone changes nothing: it proves neither a queue nor a drive.
func browserStage(current, kind string, d map[string]any) string {
	switch kind {
	case "browser.job_accept":
		if d["disposition"] == job.JobAcceptDispositionQueued {
			if id, _ := d["yield_offer_id"].(string); id != "" {
				return stageWaiting // Parked on a site permission.
			}
			return stageQueue
		}
		// A reconnect acknowledges the same drive again, which does not end
		// a sign-in.
		if current != stageSignIn {
			return stageDriving
		}
	case "browser.institutional_effect_authorized", "browser.provider_drive_epoch_started", "browser.auth_returned":
		return stageDriving
	case "browser.direct_route":
		switch d["phase"] {
		case "offered":
			return stageDriving
		case "result":
			if d["cleanup_only"] != true && current == stageDriving {
				return stageWaiting
			}
		}
	case "browser.auth_pending":
		return stageSignIn
	case "browser.download_started":
		// The sign-in is over. Without a drive, this can be anyone's download.
		if current == stageSignIn {
			return stageDriving
		}
	case "browser.provider_outcome":
		if d["outcome"] == "human_auth_required" {
			return stageSignIn
		}
		return stageWaiting
	case "browser.error", "browser.download_complete", "browser.job_reject", "browser.handoff_quiesced",
		"browser.surface_closed", job.ProviderCooldownEvent:
		return stageWaiting
	case job.AuthenticationClaimReleasedEvent:
		if d["effect_in_flight"] != false {
			break
		}
		// Other releases hand the sign-in to another paper or end its
		// reservation; the page can still be open.
		switch d["reason"] {
		case job.ClaimReleaseOwnerClosed, job.ClaimReleaseSurfaceLost, job.ClaimReleaseSurfaceRetired,
			job.ClaimReleaseSurfaceStranded, job.ClaimReleaseBindDeadline, job.ClaimReleaseClaimExpired,
			job.ClaimReleaseHolderCannotBind, job.ClaimReleaseSignInFailed:
			return stageWaiting
		}
	}
	return current
}

// recordedAction names an explicit command. Sign-ins, resolved actions, paced
// opens and redrives also happen without one, so they count as nothing.
func recordedAction(kind string, d map[string]any) string {
	switch kind {
	case "human_action.resolve":
		switch d["verdict"] {
		case "accept":
			return actionReviewAccept
		case "reject":
			return actionReviewReject
		case "dismiss":
			return actionDismiss
		}
	case "job.transition":
		if d["to"] == job.StateValidating && d["reason"] == "adopt_supplied_pdf" {
			return actionManualSupply
		}
	case job.ArtifactProducerEvent:
		// A file from `jobs supply-pdf` was counted when validation took it.
		if d["producer"] == string(job.ProducerManual) && d["basis"] == "pdf_grab" {
			return actionManualSupply
		}
	case "job.retry_requested":
		// The reason alone is shared with automatic paths.
		if d["reason"] == "explicit_retry" && d["retry_budget_reset"] == true {
			return actionExplicitRetry
		}
		// A repeated publisher retry after an adapter upgrade has only this record.
		if d["command"] == job.PublisherRetryCommand {
			return actionPublisherRetry
		}
	case "browser.publisher_retry_requested":
		return actionPublisherRetry
	case "handoff.opened":
		// A publisher retry opens its own handoff and was counted when requested.
		if d["principal"] == string(job.PrincipalCLI) && d["command"] != job.PublisherRetryCommand {
			return actionHandoffOpen
		}
	}
	return ""
}
