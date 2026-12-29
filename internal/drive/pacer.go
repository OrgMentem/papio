// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package drive

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"papio/internal/app"
	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/notify"
	"papio/internal/syspause"
)

// Principal names the pacer in the handoff.opened audit event. It is an
// opener, not an acquisition principal: the pacer never submits a request.
const Principal = job.Principal(job.PacerPrincipal)

// Event kinds the pacer writes.
const (
	// PacedOpenEvent is written on the job, BEFORE the open, so a failed
	// write can never let the next pass open the same paper again.
	PacedOpenEvent = "drive.paced_open"
	// OpenDeclinedEvent settles a paced open the browser did not take: no
	// live session, or a job the offer loop will not express.
	OpenDeclinedEvent = "drive.open_declined"
	// PausedEvent and ResumedEvent are system events; the newest of the two
	// is the pause state, so it survives a daemon restart.
	PausedEvent  = "drive.paused"
	ResumedEvent = "drive.resumed"
	// PausedNotifiedEvent marks that one pause episode's sign-in notice reached
	// the notification ledger. It is a third system-event kind on purpose: the
	// pause state stays the newest of Paused/Resumed while restarts can tell a
	// pause that was never announced from one that was.
	PausedNotifiedEvent = "drive.pause_notified"
	// SignInStalledEvent settles a paced open whose provider asked for an
	// institutional sign-in that did not return within sign_in_wait. It
	// carries "until": the paper's route stays cooled until then.
	SignInStalledEvent = "drive.sign_in_stalled"
)

// Pause reasons.
const (
	PauseOperator = "operator"
	PauseSignIn   = "sign_in_needed"
)

// Blockers, in the order Status reports them.
const (
	BlockDisabled      = "disabled"
	BlockPaused        = "paused"
	BlockSystemPaused  = "system_paused"
	BlockQuietHours    = "quiet_hours"
	BlockHolderAbsent  = "holder_absent"
	BlockRateLimit     = "rate_limit"
	BlockInFlight      = "in_flight"
	BlockBrowserBusy   = "browser_busy"
	BlockSignInPending = "sign_in_pending"
	BlockNoEligibleJob = "no_eligible_job"
)

// Reasons a parked action was passed over. They are counted, never listed, so
// the status view cannot become a reading-history dump.
const (
	SkipAdvisory       = "advisory_untracked"
	SkipNotAwaiting    = "not_awaiting_human"
	SkipBackoff        = "job_backoff"
	SkipHostCooldown   = "host_cooldown"
	SkipNotRedrivable  = "not_redrivable"
	SkipOtherKind      = "not_openable"
	SkipDuplicateOnJob = "duplicate_action"
)

// challengeCooldown mirrors the extension's worker-side cooldown after a
// Cloudflare-style check it could not pass. That frame carries no host, so the
// daemon keys it on the job and the job's DOI prefix instead.
const challengeCooldown = 10 * time.Minute

const (
	handoffKind        = "openurl_handoff"
	manualDownloadKind = "manual_download"
	advisoryKind       = "openurl_available"
)

// settleKinds are the browser's answers to a drive. Any of them after a paced
// open means that open no longer occupies the browser.
var settleKinds = map[string]bool{
	"browser.provider_outcome":            true,
	"browser.download_complete":           true,
	"browser.institutional_effect_result": true,
	"browser.job_reject":                  true,
	"browser.handoff_quiesced":            true,
	"browser.error":                       true,
	job.ProviderCooldownEvent:             true,
	OpenDeclinedEvent:                     true,
	SignInStalledEvent:                    true,
}

// A lost surface cannot answer the paced open. A lease transfer, on the
// other hand, need not end the drive. Never infer settlement from age alone.
func interruptedSurface(event job.EventRecord) bool {
	if event.Kind != job.AuthenticationClaimReleasedEvent || event.Detail["effect_in_flight"] != false {
		return false
	}
	switch event.Detail["reason"] {
	case job.ClaimReleaseOwnerClosed, job.ClaimReleaseSurfaceLost, job.ClaimReleaseSurfaceRetired,
		job.ClaimReleaseSurfaceStranded, job.ClaimReleaseBindDeadline, job.ClaimReleaseClaimExpired,
		job.ClaimReleaseHolderCannotBind:
		return true
	}
	return false
}

// Pacer is the paced drive: a maintenance runner that opens at most one parked
// handoff at a time, oldest first, through OpenHandoffs. See ADR-0009's
// 2026-09-23 amendment for the operator decision that authorizes it and the
// bounds it must keep.
//
// It never accepts terms, submits a delivery request, or resolves an identity
// review: it only asks the holder browser to surface a handoff, and the
// extension's own settings decide everything that happens on that page.
type Pacer struct {
	Jobs     *job.Store
	Config   config.Config
	Live     *config.Live // when set, replaces Config for [drive] and [notify]
	Browser  Focuser
	Notifier notify.Sink
	// SystemPause is the daemon-wide acquisition pause (papio pause). It
	// blocks opens without changing the drive's own pause.
	SystemPause *syspause.Gate
	Now         func() time.Time

	// mu serializes a pass against pause/resume so an operator's pause can
	// never interleave between the pass's checks and its open.
	mu sync.Mutex
}

// Status is the pacer's read model, served by drive.status.
type Status struct {
	Enabled         bool           `json:"enabled"`
	Paused          bool           `json:"paused"`
	PausedReason    string         `json:"paused_reason,omitempty"`
	PausedAt        string         `json:"paused_at,omitempty"`
	HolderConnected bool           `json:"holder_connected"`
	OpensLastHour   int            `json:"opens_last_hour"`
	MaxOpensPerHour int            `json:"max_opens_per_hour"`
	InFlight        *InFlight      `json:"in_flight,omitempty"`
	Next            *Candidate     `json:"next,omitempty"`
	Blockers        []string       `json:"blockers"`
	Skipped         map[string]int `json:"skipped"`
}

// InFlight is the paced open still occupying the browser.
type InFlight struct {
	JobID    string `json:"job_id"`
	Action   string `json:"action"`
	OpenedAt string `json:"opened_at"`
}

// Candidate is the next job the pacer would open.
type Candidate struct {
	JobID        string `json:"job_id"`
	ActionID     int64  `json:"action_id"`
	Action       string `json:"action"`
	Reason       string `json:"reason"`
	WaitingSince string `json:"waiting_since"`
	revision     int64
}

// evaluation is Status plus the facts RunDue acts on.
type evaluation struct {
	Status
	// stalled is the newest paced open, when its sign-in stalled and the
	// stall is not yet recorded.
	stalled *job.EventRecord
	// shared is evidence that the institution's shared sign-in, not one
	// provider route, needs a person.
	shared *sharedSignIn
	// sharedIndeterminate is set when a route lookup failed, so the shared
	// evidence is unknown this pass: an existing pause is left as it is.
	sharedIndeterminate bool
}

// sharedSignIn names the paced papers whose stalls are the evidence.
type sharedSignIn struct {
	jobs []string
}

func (p *Pacer) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// Status reports what the pacer would do on its next pass, without doing it.
func (p *Pacer) Status(ctx context.Context) (Status, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	eval, err := p.evaluate(ctx, p.now())
	return eval.Status, err
}

// Pause stops paced opens until Resume. An operator pause is never lifted by
// the pacer itself.
func (p *Pacer) Pause(ctx context.Context) (Status, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	paused, _, err := p.pauseState(ctx)
	if err != nil {
		return Status{}, err
	}
	if !paused {
		if err := p.Jobs.S.RecordSystemEvent(ctx, PausedEvent, map[string]any{
			"reason": PauseOperator, "paused_at": now.UTC().Format(time.RFC3339Nano),
		}); err != nil {
			return Status{}, err
		}
	}
	eval, err := p.evaluate(ctx, now)
	return eval.Status, err
}

// Resume lifts any pause. Sign-in evidence recorded before the resume never
// pauses the drive again: the operator has seen it. Only a new stall after
// the resume can pause it, with a fresh notification.
func (p *Pacer) Resume(ctx context.Context) (Status, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	paused, reason, err := p.pauseState(ctx)
	if err != nil {
		return Status{}, err
	}
	if paused {
		if err := p.Jobs.S.RecordSystemEvent(ctx, ResumedEvent, map[string]any{"reason": PauseOperator, "paused_reason": reason}); err != nil {
			return Status{}, err
		}
	}
	eval, err := p.evaluate(ctx, now)
	return eval.Status, err
}

func (p *Pacer) config() config.Config {
	if p.Live != nil {
		return p.Live.Config()
	}
	return p.Config
}

// RunDue is one pacer pass: at most one paced open.
func (p *Pacer) RunDue(ctx context.Context) error {
	if p == nil || p.Jobs == nil || !p.config().Drive.Enabled {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	eval, err := p.evaluate(ctx, now)
	if err != nil {
		return err
	}
	if eval.stalled != nil {
		if err := p.recordStall(ctx, now, *eval.stalled); err != nil {
			return err
		}
		if eval, err = p.evaluate(ctx, now); err != nil {
			return err
		}
	}
	switch {
	case eval.shared != nil && !eval.Paused:
		return p.pauseForSignIn(ctx, now, *eval.shared)
	case eval.shared == nil && !eval.sharedIndeterminate && eval.Paused && eval.PausedReason == PauseSignIn:
		if err := p.Jobs.S.RecordSystemEvent(ctx, ResumedEvent, map[string]any{"reason": "sign_in_cleared"}); err != nil {
			return err
		}
		if eval, err = p.evaluate(ctx, now); err != nil {
			return err
		}
	}
	// A pause that survives this pass still owes its sign-in notice when the
	// pause commit outlived the Route: a crash between them, or a Route
	// failure, otherwise silences the episode forever because later passes see
	// eval.Paused and never come back to pauseForSignIn. Pauses that just
	// cleared resume above with no notice: the sign-in already returned. A
	// pass whose route evidence is indeterminate changes nothing, notice
	// included.
	if eval.Paused && eval.PausedReason == PauseSignIn && !eval.sharedIndeterminate {
		if err := p.ensurePauseNotified(ctx); err != nil {
			return err
		}
	}
	if len(eval.Blockers) > 0 || eval.Next == nil {
		return nil
	}
	return p.open(ctx, now, *eval.Next)
}

func (p *Pacer) open(ctx context.Context, now time.Time, next Candidate) error {
	if err := p.Jobs.RecordEvent(ctx, next.JobID, PacedOpenEvent, map[string]any{
		"action_id": next.ActionID, "action": next.Action, "reason": next.Reason,
		"opened_at": now.UTC().Format(time.RFC3339Nano),
	}); err != nil {
		return err
	}
	if next.Action == manualDownloadKind {
		fresh, err := p.Jobs.RedriveInstitutionalHandoff(ctx, next.JobID, next.revision,
			p.Config.OpenURLBaseFor, isOAHandoff, false, app.InstitutionalOpenURLHandoffDetail)
		if err != nil {
			// The check and the redrive share one precondition set, so this is
			// a race with the browser or the operator. The paced open event
			// already backs the job off; settle it so the browser is free.
			p.decline(ctx, next.JobID, "redrive_refused")
			if errors.Is(err, job.ErrConflict) {
				return nil
			}
			return err
		}
		if fresh == 0 {
			// The redrive returned the job to resolving: an open-access manual
			// download, or a library route already proved empty. There is no
			// handoff to surface; resolving re-derives the open-access handoff,
			// which the bridge offers like any other, or settles the job.
			return nil
		}
	}
	queued, live, err := OpenHandoffs(ctx, p.Browser, p.Jobs, []string{next.JobID}, Principal)
	switch {
	case err != nil:
		p.decline(ctx, next.JobID, "error")
		return err
	case !live:
		p.decline(ctx, next.JobID, "holder_absent")
	case queued == 0:
		p.decline(ctx, next.JobID, "not_offerable")
	}
	return nil
}

func (p *Pacer) decline(ctx context.Context, jobID, reason string) {
	if err := p.Jobs.RecordEvent(ctx, jobID, OpenDeclinedEvent, map[string]any{"reason": reason}); err != nil {
		log.Printf("papio: drive: recording declined open for %s: %v", jobID, err)
	}
}

// recordStall settles a paced open whose sign-in did not return. The paper
// is already backed off by its paced open; the stall event also cools its
// route (the DOI prefix, and the host its events last named) for one backoff
// period, so the next paper on the same provider is not opened into the
// same sign-in.
func (p *Pacer) recordStall(ctx context.Context, now time.Time, open job.EventRecord) error {
	events, err := p.Jobs.JobEventsAfter(ctx, open.JobID, 0)
	if err != nil {
		return err
	}
	detail := map[string]any{
		"paced_open_seq": open.Seq,
		"until":          now.Add(p.config().Drive.EffectiveJobBackoff()).UTC().Format(time.RFC3339Nano),
	}
	for _, event := range events {
		if host, _ := event.Detail["host"].(string); host != "" {
			detail["host"] = strings.ToLower(host)
		}
	}
	return p.Jobs.RecordEvent(ctx, open.JobID, SignInStalledEvent, detail)
}

// signInStalled reports whether a paced open is stuck at an institutional
// sign-in: since the open, the browser reported auth_pending, never
// auth_returned after it, and nothing else, and the current uninterrupted
// auth_pending interval is older than sign_in_wait. A sign-in that returned
// ends its interval, so a later auth_pending starts a fresh wait.
func (p *Pacer) signInStalled(ctx context.Context, now time.Time, open job.EventRecord) (bool, error) {
	after, err := p.Jobs.JobEventsAfter(ctx, open.JobID, open.Seq)
	if err != nil {
		return false, err
	}
	var firstPending time.Time
	returned := false
	for _, event := range after {
		switch {
		case settleKinds[event.Kind] || interruptedSurface(event):
			return false, nil
		case event.Kind == "browser.auth_pending":
			if firstPending.IsZero() {
				firstPending = event.At
			}
			returned = false
		case event.Kind == "browser.auth_returned":
			returned = true
			firstPending = time.Time{}
		}
	}
	if firstPending.IsZero() || returned || now.Sub(firstPending) < p.config().Drive.EffectiveSignInWait() {
		return false, nil
	}
	row, err := p.Jobs.Get(ctx, open.JobID)
	if err != nil || row.State != job.StateAwaitingHuman {
		return false, nil
	}
	return true, nil
}

// sharedSignInEvidence reports whether the institution's shared sign-in,
// not one provider route, needs a person. Every login gate the bridge opens
// is keyed on the institution's authentication claim, whichever page asked,
// so a gate cannot tell an IdP from a provider. The evidence is the drive's
// own: its two most recent paced opens both stalled at the sign-in, through
// the same resolver profile (one institution) and on two different DOI
// prefixes (one prefix is one provider, and its route is already cooled).
// Stalls through two profiles are two institutions' sign-ins, not one
// shared sign-in. A sign-in that returned anywhere after the later stall,
// or an operator resume after it, clears the evidence.
func (p *Pacer) sharedSignInEvidence(ctx context.Context, opens []job.EventRecord) (evidence *sharedSignIn, indeterminate bool, err error) {
	if len(opens) < 2 {
		return nil, false, nil
	}
	stalls, err := p.Jobs.EventsOfKind(ctx, SignInStalledEvent, 200)
	if err != nil {
		return nil, false, err
	}
	stalledOpen := map[int64]int64{}
	for _, stall := range stalls {
		if seq, ok := stall.Detail["paced_open_seq"].(float64); ok {
			stalledOpen[int64(seq)] = stall.Seq
		}
	}
	latest, earlier := opens[0], opens[1]
	latestStall, latestOK := stalledOpen[latest.Seq]
	earlierStall, earlierOK := stalledOpen[earlier.Seq]
	if !latestOK || !earlierOK || latest.JobID == earlier.JobID {
		return nil, false, nil
	}
	// Two different providers are positive evidence. A paper with no DOI
	// prefix names no provider, so it never satisfies the two-prefix
	// predicate. A failed route lookup is neither evidence nor its absence:
	// it is reported as indeterminate so RunDue leaves an existing pause alone.
	latestRoute, latestErr := p.jobRoute(ctx, latest.JobID)
	earlierRoute, earlierErr := p.jobRoute(ctx, earlier.JobID)
	if latestErr != nil || earlierErr != nil {
		return nil, true, nil
	}
	if latestRoute.prefix == "" || earlierRoute.prefix == "" || latestRoute.prefix == earlierRoute.prefix {
		return nil, false, nil
	}
	if latestRoute.institution != earlierRoute.institution {
		return nil, false, nil
	}
	evidenceSeq := max(latestStall, earlierStall)
	returned, err := p.Jobs.EventsOfKind(ctx, "browser.auth_returned", 1)
	if err != nil {
		return nil, false, err
	}
	if len(returned) > 0 && returned[0].Seq > evidenceSeq {
		return nil, false, nil
	}
	resumes, err := p.Jobs.EventsOfKind(ctx, ResumedEvent, 50)
	if err != nil {
		return nil, false, err
	}
	for _, resume := range resumes {
		if reason, _ := resume.Detail["reason"].(string); reason == PauseOperator {
			if resume.Seq > evidenceSeq {
				return nil, false, nil
			}
			break
		}
	}
	return &sharedSignIn{jobs: []string{latest.JobID, earlier.JobID}}, false, nil
}

// pacedRoute names what a paced open went through: the institution (its
// resolver profile, with "" and "default" the same default institution)
// and the provider (its DOI prefix).
type pacedRoute struct {
	institution string
	prefix      string
}

// jobRoute returns the job's route. The prefix is empty when the paper has
// no DOI prefix, which names no provider. A lookup failure is the error.
func (p *Pacer) jobRoute(ctx context.Context, jobID string) (pacedRoute, error) {
	row, err := p.Jobs.Get(ctx, jobID)
	if err != nil {
		return pacedRoute{}, err
	}
	institution := row.Policy.Resolver
	if institution == "default" {
		institution = ""
	}
	return pacedRoute{institution: institution, prefix: doiPrefix(row.Work.DOI)}, nil
}

func (p *Pacer) pauseForSignIn(ctx context.Context, now time.Time, shared sharedSignIn) error {
	pausedAt := now.UTC()
	window := p.pauseNoticeWindow()
	windowStart := pausedAt.Truncate(window)
	key := "drive:paused:" + pausedAt.Format(time.RFC3339Nano)
	var jobID string
	if len(shared.jobs) > 0 {
		jobID = shared.jobs[0]
	}
	if err := p.Jobs.S.RecordSystemEvent(ctx, PausedEvent, map[string]any{
		"reason": PauseSignIn, "trigger": "consecutive_sign_in_stalls", "jobs": shared.jobs,
		"paused_at": pausedAt.Format(time.RFC3339Nano), "notify_key": key,
		"window_start": windowStart.Format(time.RFC3339Nano),
	}); err != nil {
		return err
	}
	if p.Notifier == nil {
		return nil
	}
	// The pause event is durable before routing, so a restart can tell a pause
	// that was never announced from one that was and retry the notice under
	// the same episode key instead of losing it or duplicating it.
	if err := p.Notifier.Route(context.WithoutCancel(ctx), pauseSignInNotice(pausedAt, windowStart, jobID, key)); err != nil {
		log.Printf("papio: drive: routing the sign-in pause notice: %v", err)
		return nil
	}
	return p.Jobs.S.RecordSystemEvent(ctx, PausedNotifiedEvent, map[string]any{
		"reason": PauseSignIn, "notify_key": key,
		"notified_at": p.now().UTC().Format(time.RFC3339Nano),
	})
}

// ensurePauseNotified routes the sign-in notice for the current pause episode
// when it carries this binary's episode key but no notified marker: the pause
// commit outlived the Route (crash) or the Route failed. Pauses without an
// episode key predate it and are left alone; their notice may already have
// been sent. Marking never lifts the pause.
func (p *Pacer) ensurePauseNotified(ctx context.Context) error {
	latest, found, err := p.Jobs.LatestSystemEvent(ctx, PausedEvent, ResumedEvent)
	if err != nil || !found || latest.Kind != PausedEvent {
		return err
	}
	if reason, _ := latest.Detail["reason"].(string); reason != PauseSignIn {
		return nil
	}
	key, _ := latest.Detail["notify_key"].(string)
	if key == "" {
		return nil
	}
	markers, err := p.Jobs.EventsOfKind(ctx, PausedNotifiedEvent, 1000)
	if err != nil {
		return err
	}
	for _, marker := range markers {
		if marked, _ := marker.Detail["notify_key"].(string); marked == key {
			return nil
		}
	}
	if p.Notifier == nil {
		return nil
	}
	pausedAt := eventTime(latest, "paused_at")
	windowStart := pausedAt.UTC().Truncate(p.pauseNoticeWindow())
	if stored, ok := latest.Detail["window_start"].(string); ok {
		if parsed, parseErr := time.Parse(time.RFC3339Nano, stored); parseErr == nil {
			windowStart = parsed
		}
	}
	if err := p.Notifier.Route(context.WithoutCancel(ctx), pauseSignInNotice(pausedAt, windowStart, pauseEpisodeJobID(latest.Detail), key)); err != nil {
		log.Printf("papio: drive: routing the sign-in pause notice: %v", err)
		return nil
	}
	return p.Jobs.S.RecordSystemEvent(ctx, PausedNotifiedEvent, map[string]any{
		"reason": PauseSignIn, "notify_key": key,
		"notified_at": p.now().UTC().Format(time.RFC3339Nano),
	})
}

// pauseNoticeWindow is the notification coalescing window for the sign-in
// pause notice: retries of one episode must share it to coalesce.
func (p *Pacer) pauseNoticeWindow() time.Duration {
	window := 5 * time.Minute
	if policy, err := notify.ResolvePolicy(p.config().Notify); err == nil {
		if configured := policy.For(notify.CategoryDecisionOpened).Window; configured > 0 {
			window = configured
		}
	}
	return window
}

// pauseSignInNotice builds the sign-in pause notification for one pause
// episode. The aggregate key names the episode (its pause timestamp), never
// the send time, so a retried route coalesces instead of duplicating.
func pauseSignInNotice(pausedAt, windowStart time.Time, jobID, key string) notify.Intent {
	message := "papio paused its paced drive: sign-ins for two papers from different providers did not come back. Sign in to your library in the browser; the drive resumes when a sign-in returns, or run papio drive resume."
	return notify.Intent{
		EventKind: PausedEvent, Category: notify.CategoryDecisionOpened, Phase: notify.PhaseOpened,
		AggregateKey: key,
		WindowStart:  windowStart, JobID: jobID, HappenedAt: pausedAt,
		Message: message, Detail: notify.Event{Kind: PausedEvent, Message: message, Count: 1},
	}
}

// pauseEpisodeJobID recovers the episode's representative job from a pause
// event that already crossed the JSON store boundary.
func pauseEpisodeJobID(detail map[string]any) string {
	switch jobs := detail["jobs"].(type) {
	case []string:
		if len(jobs) > 0 {
			return jobs[0]
		}
	case []any:
		if len(jobs) > 0 {
			id, _ := jobs[0].(string)
			return id
		}
	}
	return ""
}

func (p *Pacer) pauseState(ctx context.Context) (paused bool, reason string, err error) {
	latest, found, err := p.Jobs.LatestSystemEvent(ctx, PausedEvent, ResumedEvent)
	if err != nil || !found || latest.Kind != PausedEvent {
		return false, "", err
	}
	reason, _ = latest.Detail["reason"].(string)
	return true, reason, nil
}

// Paused reports whether the newest drive pause/resume event is a pause. The
// notification router's revalidation reads it so a held sign-in notice is not
// delivered after the pause already cleared.
func Paused(ctx context.Context, jobs *job.Store) (bool, error) {
	latest, found, err := jobs.LatestSystemEvent(ctx, PausedEvent, ResumedEvent)
	return found && latest.Kind == PausedEvent, err
}

func (p *Pacer) evaluate(ctx context.Context, now time.Time) (evaluation, error) {
	cfg := p.config().Drive
	eval := evaluation{Status: Status{
		Enabled: cfg.Enabled, MaxOpensPerHour: cfg.EffectiveMaxOpensPerHour(),
		Blockers: []string{}, Skipped: map[string]int{},
	}}
	block := func(blocker string) { eval.Blockers = append(eval.Blockers, blocker) }
	if !cfg.Enabled {
		block(BlockDisabled)
	}

	latest, found, err := p.Jobs.LatestSystemEvent(ctx, PausedEvent, ResumedEvent)
	if err != nil {
		return eval, err
	}
	if found && latest.Kind == PausedEvent {
		eval.Paused = true
		eval.PausedReason, _ = latest.Detail["reason"].(string)
		eval.PausedAt = eventTime(latest, "paused_at").UTC().Format(time.RFC3339)
	}

	opens, err := p.Jobs.EventsOfKind(ctx, PacedOpenEvent, 1000)
	if err != nil {
		return eval, err
	}
	// A stalled sign-in on the newest paced open is that paper's problem:
	// RunDue settles it and cools its route. Only the shared evidence below
	// pauses the whole drive.
	if len(opens) > 0 {
		stalled, err := p.signInStalled(ctx, now, opens[0])
		if err != nil {
			return eval, err
		}
		if stalled {
			eval.stalled = &opens[0]
		}
	}
	if eval.shared, eval.sharedIndeterminate, err = p.sharedSignInEvidence(ctx, opens); err != nil {
		return eval, err
	}
	if eval.Paused || (eval.shared != nil && cfg.Enabled) {
		block(BlockPaused)
	}
	if p.SystemPause.Paused(ctx) {
		block(BlockSystemPaused)
	}

	// Sign-in gates. One sign-in slot serves every paper at an institution,
	// so a sign-in someone is still inside (a gate younger than the wait)
	// blocks the next open. An older gate blocks nothing by itself: nobody is
	// completing it, and a paced paper stuck behind it is settled above.
	attention, err := p.Jobs.CurrentHumanAttention(ctx)
	if err != nil {
		return eval, err
	}
	signInPending := false
	for _, gate := range attention.Gates {
		if gate.GateType != job.HumanGateLogin && gate.GateType != job.HumanGateMFA && gate.GateType != job.HumanGateCaptchaOrSecurity {
			continue
		}
		since, parseErr := time.Parse(time.RFC3339Nano, gate.UpdatedAt)
		if parseErr != nil || now.Sub(since) >= cfg.EffectiveSignInWait() {
			continue
		}
		// A shared grant needs an observation ID even without a login.
		// A real login can outlive its tab in the gate ledger. MFA and
		// security challenges retain their independent wait.
		if gate.GateType == job.HumanGateLogin && gate.ScopeClass == string(job.HumanGateScopeAuthenticationClaim) {
			lost, err := p.loginSurfaceLost(ctx, gate, since)
			if err != nil {
				return eval, err
			}
			if lost {
				continue
			}
		}
		signInPending = true
		break
	}

	if quiet, err := notify.ParseQuietHours(p.config().Notify.QuietHours, time.Local); err == nil && quiet.Contains(now) {
		block(BlockQuietHours)
	}

	if p.Browser != nil {
		// An empty focus request is a pure query: it answers whether a
		// compatible holder is live and queues nothing.
		_, live, err := p.Browser.FocusHandoffs(ctx, nil)
		if err != nil {
			return eval, err
		}
		eval.HolderConnected = live
	}
	if !eval.HolderConnected {
		block(BlockHolderAbsent)
	}

	backedOff := map[string]bool{}
	for _, open := range opens {
		age := now.Sub(eventTime(open, "opened_at"))
		if age < time.Hour {
			eval.OpensLastHour++
		}
		if age < cfg.EffectiveJobBackoff() {
			backedOff[open.JobID] = true
		}
	}
	if eval.OpensLastHour >= eval.MaxOpensPerHour {
		block(BlockRateLimit)
	}
	if len(opens) > 0 {
		inFlight, err := p.inFlight(ctx, now, opens[0])
		if err != nil {
			return eval, err
		}
		if inFlight != nil {
			eval.InFlight = inFlight
			block(BlockInFlight)
		}
	}

	claims, permits, err := p.Jobs.LiveBrowserWork(ctx, now)
	if err != nil {
		return eval, err
	}
	if claims > 0 || permits > 0 {
		block(BlockBrowserBusy)
	}
	if signInPending {
		block(BlockSignInPending)
	}

	next, err := p.nextCandidate(ctx, now, backedOff, eval.Skipped)
	if err != nil {
		return eval, err
	}
	eval.Next = next
	if next == nil {
		block(BlockNoEligibleJob)
	}
	return eval, nil
}

func (p *Pacer) loginSurfaceLost(ctx context.Context, gate job.HumanGateObservation, since time.Time) (bool, error) {
	if len(gate.ClaimMemberJobIDs) == 0 {
		return false, nil
	}
	if gate.DetailJSON == job.SharedLoginGateDetail {
		return p.Jobs.LoginGateIdle(ctx, gate, "")
	}
	owner := gate.ClaimMemberJobIDs[0]
	if len(gate.ClaimMemberJobIDs) > 1 {
		// Gate membership includes every eligible dependent, not just the
		// surface that opened the gate. Only an unbound, expired lease
		// identifies its former owner without guessing from member order.
		var err error
		owner, err = p.Jobs.ReleasedLoginOwner(ctx, gate.ScopeKey)
		if err != nil || owner == "" || !slices.Contains(gate.ClaimMemberJobIDs, owner) {
			return false, err
		}
	}
	events, err := p.Jobs.JobEventsAfter(ctx, owner, 0)
	if err != nil {
		return false, err
	}
	for _, event := range slices.Backward(events) {
		switch event.Kind {
		case job.AuthenticationClaimReservedEvent, "browser.auth_pending":
			return false, nil
		case "browser.provider_outcome":
			if event.Detail["outcome"] == "human_auth_required" {
				return false, nil
			}
		case job.AuthenticationClaimReleasedEvent:
			if !event.At.After(since) || event.Detail["claim_id"] != gate.ScopeKey || !interruptedSurface(event) {
				return false, nil
			}
			return p.Jobs.LoginGateIdle(ctx, gate, owner)
		}
	}
	return false, nil
}

// inFlight reports whether the newest paced open still occupies the browser:
// it queued a surface, the browser has not answered it, the job is still
// parked on the action that was opened, and the settle bound has not passed.
func (p *Pacer) inFlight(ctx context.Context, now time.Time, open job.EventRecord) (*InFlight, error) {
	openedAt := eventTime(open, "opened_at")
	if now.Sub(openedAt) >= p.config().Drive.EffectiveSettle() {
		return nil, nil
	}
	after, err := p.Jobs.JobEventsAfter(ctx, open.JobID, open.Seq)
	if err != nil {
		return nil, err
	}
	// A queued acknowledgement holds no drive slot. A later offer, drive
	// or sign-in supersedes it. Live claims, effects and human gates still
	// block independently in evaluate.
	queued := false
	for _, event := range after {
		if settleKinds[event.Kind] || interruptedSurface(event) {
			return nil, nil
		}
		switch event.Kind {
		case "browser.job_accept":
			queued = event.Detail["disposition"] == job.JobAcceptDispositionQueued
		case "browser.handoff_offered", "browser.auth_pending", "browser.auth_returned", "browser.download_started":
			queued = false
		}
	}
	if queued {
		return nil, nil
	}
	if slices.ContainsFunc(after, reservationDeadline) {
		events, err := p.Jobs.JobEventsAfter(ctx, open.JobID, 0)
		if err != nil {
			return nil, err
		}
		if queuedReservationLapsed(events, open.Seq, now.Add(-p.config().Drive.EffectiveSignInWait())) {
			return nil, nil
		}
	}
	row, err := p.Jobs.Get(ctx, open.JobID)
	if err != nil || row.State != job.StateAwaitingHuman {
		// A job that disappeared or moved on no longer holds the browser.
		return nil, nil
	}
	actions, err := p.Jobs.ListOpenHumanActionsForJobs(ctx, []string{open.JobID})
	if err != nil {
		return nil, err
	}
	stillOpen := false
	for _, action := range actions {
		if action.Kind == handoffKind {
			stillOpen = true
		}
	}
	if !stillOpen {
		return nil, nil
	}
	action, _ := open.Detail["action"].(string)
	return &InFlight{JobID: open.JobID, Action: action, OpenedAt: openedAt.UTC().Format(time.RFC3339)}, nil
}

func reservationDeadline(event job.EventRecord) bool {
	return event.Kind == job.AuthenticationClaimReleasedEvent &&
		event.Detail["reason"] == job.ClaimReleaseReservationDeadline &&
		event.Detail["state"] == string(job.AuthenticationEntryLeaseReserved) &&
		event.Detail["effect_in_flight"] == false
}

// Focus can reuse a queued offer without a second accept. If the only
// browser activity since that accept was a reservation that timed out,
// stop charging the focus after the full sign-in wait. Even a bound
// reservation can lapse; this is not evidence that the tab was lost.
// Leave the binding, gates and independent live-work checks intact.
func queuedReservationLapsed(events []job.EventRecord, openSeq int64, cutoff time.Time) bool {
	released, reserved := false, false
	for _, event := range slices.Backward(events) {
		switch {
		case event.Seq > openSeq && !released && reservationDeadline(event):
			released = true
		case event.Seq > openSeq && released && !reserved && event.Kind == job.AuthenticationClaimReservedEvent:
			if event.At.After(cutoff) {
				return false
			}
			reserved = true
		case event.Kind == "browser.job_accept":
			return reserved && event.Seq < openSeq && event.Detail["disposition"] == job.JobAcceptDispositionQueued
		case strings.HasPrefix(event.Kind, "browser."), event.Kind == "job.retry_requested":
			return false
		}
	}
	return false
}

// nextCandidate walks open actions oldest first and returns the first one the
// pacer may open. skipped counts what it passed over on the way.
func (p *Pacer) nextCandidate(ctx context.Context, now time.Time, backedOff map[string]bool, skipped map[string]int) (*Candidate, error) {
	actions, err := p.Jobs.ListHumanActions(ctx, true)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(actions, func(a, b job.HumanAction) int {
		if c := strings.Compare(a.CreatedAt, b.CreatedAt); c != 0 {
			return c
		}
		switch {
		case a.ID < b.ID:
			return -1
		case a.ID > b.ID:
			return 1
		}
		return 0
	})
	openPerJob := map[string]int{}
	for _, action := range actions {
		openPerJob[action.JobID]++
	}
	cooled, err := p.cooldowns(ctx, now)
	if err != nil {
		return nil, err
	}
	for _, action := range actions {
		switch action.Kind {
		case handoffKind, manualDownloadKind:
		case advisoryKind:
			// A conservative-mode advisory on a terminal job. It has no
			// tracked surface: `actions open` hands it to the OS launcher,
			// which opens outside papio's work window. The pacer never does.
			skipped[SkipAdvisory]++
			continue
		default:
			skipped[SkipOtherKind]++
			continue
		}
		if openPerJob[action.JobID] > 1 {
			// Two open actions on one job is exactly the ambiguity
			// `actions open --job` refuses to resolve by picking one.
			skipped[SkipDuplicateOnJob]++
			continue
		}
		if backedOff[action.JobID] {
			skipped[SkipBackoff]++
			continue
		}
		if holder, ok := p.Browser.(interface{ PacingHeld(string) bool }); ok && holder.PacingHeld(action.JobID) {
			skipped["browser_held"]++
			continue
		}
		row, err := p.Jobs.Get(ctx, action.JobID)
		if err != nil || row.State != job.StateAwaitingHuman {
			skipped[SkipNotAwaiting]++
			continue
		}
		if cooled.covers(action.JobID, row.Work.DOI) {
			skipped[SkipHostCooldown]++
			continue
		}
		candidate := &Candidate{
			JobID: action.JobID, ActionID: action.ID, Action: action.Kind,
			Reason: "oldest_handoff", WaitingSince: action.CreatedAt, revision: action.Revision,
		}
		if action.Kind == manualDownloadKind {
			if err := p.Jobs.CheckRedriveInstitutionalHandoff(ctx, action.JobID, action.Revision, p.Config.OpenURLBaseFor, isOAHandoff); err != nil {
				if !errors.Is(err, job.ErrConflict) {
					return nil, err
				}
				skipped[SkipNotRedrivable]++
				continue
			}
			candidate.Reason = "redrive_manual_download"
		}
		return candidate, nil
	}
	return nil, nil
}

// cooldown is the set of jobs and DOI prefixes behind a provider host that
// is refusing this browser right now.
type cooldown struct {
	jobs     map[string]bool
	prefixes map[string]bool
}

func (c cooldown) covers(jobID, doi string) bool {
	if c.jobs[jobID] {
		return true
	}
	prefix := doiPrefix(doi)
	return prefix != "" && c.prefixes[prefix]
}

// cooldowns builds the skip set. A handoff's final provider is unknown until
// the resolver redirects, so a cooled host is mapped back to the papers that
// have been there (their events name the host) and to those papers' DOI
// prefixes: a publisher serves every DOI under its prefix, so while
// www.sciencedirect.com refuses this browser no 10.1016 paper is opened. A
// paced paper whose sign-in stalled cools its own route the same way, with
// the host its events last named when there is one.
func (p *Pacer) cooldowns(ctx context.Context, now time.Time) (cooldown, error) {
	out := cooldown{jobs: map[string]bool{}, prefixes: map[string]bool{}}
	addJob := func(jobID string) error {
		if jobID == "" || out.jobs[jobID] {
			return nil
		}
		out.jobs[jobID] = true
		row, err := p.Jobs.Get(ctx, jobID)
		if err != nil {
			// A vanished job contributes no prefix; it cannot be opened.
			return nil
		}
		if prefix := doiPrefix(row.Work.DOI); prefix != "" {
			out.prefixes[prefix] = true
		}
		return nil
	}
	hosts := map[string]bool{}
	for _, kind := range []string{job.ProviderCooldownEvent, SignInStalledEvent} {
		cooldowns, err := p.Jobs.EventsOfKind(ctx, kind, 500)
		if err != nil {
			return out, err
		}
		for _, event := range cooldowns {
			until, _ := event.Detail["until"].(string)
			deadline, err := time.Parse(time.RFC3339Nano, until)
			if err != nil || !deadline.After(now) {
				continue
			}
			if host, _ := event.Detail["host"].(string); host != "" {
				hosts[strings.ToLower(host)] = true
			}
			if err := addJob(event.JobID); err != nil {
				return out, err
			}
		}
	}
	for host := range hosts {
		ids, err := p.Jobs.JobsWithEventHost(ctx, host)
		if err != nil {
			return out, err
		}
		for _, id := range ids {
			if err := addJob(id); err != nil {
				return out, err
			}
		}
	}
	errorsSeen, err := p.Jobs.EventsOfKind(ctx, "browser.error", 500)
	if err != nil {
		return out, err
	}
	for _, event := range errorsSeen {
		if code, _ := event.Detail["code"].(string); code != "challenge_blocked" || now.Sub(event.At) >= challengeCooldown {
			continue
		}
		if err := addJob(event.JobID); err != nil {
			return out, err
		}
	}
	return out, nil
}

// eventTime reads the pacer's own clock reading from an event it wrote,
// falling back to the store's timestamp. The pacer's windows (hour, backoff,
// settle) are measured on its clock, and the store stamps wall time.
func eventTime(event job.EventRecord, key string) time.Time {
	if value, ok := event.Detail[key].(string); ok {
		if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
			return parsed
		}
	}
	return event.At
}

func doiPrefix(doi string) string {
	doi = strings.ToLower(strings.TrimSpace(doi))
	prefix, _, ok := strings.Cut(doi, "/")
	if !ok || !strings.HasPrefix(prefix, "10.") {
		return ""
	}
	return prefix
}

func isOAHandoff(detail string) bool {
	_, ok := app.OABrowserHandoffURL(detail)
	return ok
}

// String renders a one-line human summary of a status.
func (s Status) String() string {
	state := "enabled"
	switch {
	case !s.Enabled:
		state = "disabled"
	case s.Paused:
		state = "paused (" + s.PausedReason + ")"
	}
	line := fmt.Sprintf("paced drive %s; %d of %d opens in the last hour", state, s.OpensLastHour, s.MaxOpensPerHour)
	if s.InFlight != nil {
		line += "; in flight: " + s.InFlight.JobID
	}
	if s.Next != nil {
		line += "; next: " + s.Next.JobID + " (" + s.Next.Reason + ")"
	}
	if len(s.Blockers) > 0 {
		line += "; blocked by: " + strings.Join(s.Blockers, ", ")
	}
	return line
}
