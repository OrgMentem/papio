// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package livecohort

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"papio/internal/job"
	"papio/internal/routes"
)

// The stop rule keeps a measurement from pressing a publisher that has asked
// papio to stop. A block page in the browser, or HTTP 429 on a direct download
// or on an article page read outside the browser, ends the run. A security check that stays open for challengeLimit
// ends the run for that publisher only.
//
// HTTP 403 on a direct download is reported and ends nothing. Several hosts
// answer every client that is not a browser that way: the four 30-paper runs
// of 2026-12-30 and 2026-12-31 each met it within seconds, on the same hosts.
const (
	// challengeLimit is shorter than the extension's ten-minute cooldown, so
	// the cooldown still protects the publisher when the limit passes. In the
	// same four runs every check that cleared did so within 149 seconds.
	challengeLimit = 5 * time.Minute
	// signalsLimit bounds how long a run continues while it cannot see
	// whether a publisher refused it.
	signalsLimit = time.Minute
)

// ErrStopped says that the stop rule ended the run before every work settled.
var ErrStopped = errors.New("livecohort: the stop rule ended the run")

// SignalKind names one recorded fact that the stop rule reads.
type SignalKind string

const (
	signalRefused   SignalKind = "browser_refused"
	signalHTTP429   SignalKind = "http_429"
	signalChallenge SignalKind = "challenge_open"
	// signalCleared also covers a job that got its paper: the extension does
	// not report a cleared check when the download itself ends the wait.
	signalCleared SignalKind = "challenge_cleared"
	// signalsUnreadable is the rule's own reason, never a stored signal.
	signalsUnreadable SignalKind = "signals_unreadable"
)

// StopSignal is one signal for one job. Host is empty when none was recorded.
type StopSignal struct {
	JobID string
	Kind  SignalKind
	Host  string
	At    time.Time
}

// StopSignalReader returns the signals of the given jobs, those of each job in
// the order they happened.
type StopSignalReader interface {
	StopSignals(ctx context.Context, jobIDs []string) ([]StopSignal, error)
}

// StopEvent is one decision of the stop rule and what caused it.
type StopEvent struct {
	Reason    SignalKind `json:"reason"`
	Publisher string     `json:"publisher,omitempty"`
	Host      string     `json:"host,omitempty"`
	Key       string     `json:"key,omitempty"`
	JobID     string     `json:"job_id,omitempty"`
	At        string     `json:"at"`
}

// StopReport is present on every run that the rule watched. An empty one means
// that the rule found nothing, which an older report cannot say.
type StopReport struct {
	Stopped *StopEvent  `json:"stopped,omitempty"`
	Held    []StopEvent `json:"held_publishers,omitempty"`
}

// DirectRefusal counts the direct downloads one host refused.
type DirectRefusal struct {
	Host     string `json:"host"`
	Status   int    `json:"http_status"`
	Requests int    `json:"requests"`
	Papers   int    `json:"papers"`
}

// publisherPrefixes names the DOI prefixes that share a publisher's site but
// have no packaged route of their own.
var publisherPrefixes = map[string]string{
	"10.1006": "sciencedirect",
	"10.1023": "springer",
	"10.1186": "springer",
	"10.1207": "tandfonline",
	"10.1348": "wiley",
	"10.1518": "sage",
	"10.1598": "wiley",
	"10.3102": "sage",
}

// publisherOf groups the works that one publisher serves. Without a usable DOI
// a work is alone: nothing shows who serves it.
func publisherOf(row *Result) string {
	doi := row.CorrectedDOI
	if doi == "" {
		doi, _ = strings.CutPrefix(row.Request, "doi:")
	}
	prefix, ok := routes.DOIRegistrantPrefix(doi)
	if !ok {
		return ""
	}
	return cmp.Or(routes.PublisherSite(prefix), publisherPrefixes[prefix], prefix)
}

type stopRule struct {
	reader   StopSignalReader
	lastRead time.Time
	report   StopReport
}

func newStopRule(opts Options) *stopRule {
	if opts.StopSignals == nil {
		return nil
	}
	return &stopRule{reader: opts.StopSignals, lastRead: opts.now()}
}

// check reads the signals once and reports whether it recorded a new decision.
// Decisions stand for the rest of the run.
func (r *stopRule) check(ctx context.Context, opts Options, pending []*Result) bool {
	if r == nil || r.report.Stopped != nil || ctx.Err() != nil {
		return false
	}
	rows := make(map[string]*Result, len(pending))
	ids := make([]string, 0, len(pending))
	for _, row := range pending {
		for _, id := range []string{row.JobID, row.CorrectedJobID} {
			if id != "" {
				rows[id] = row
				ids = append(ids, id)
			}
		}
	}
	signals, err := r.reader.StopSignals(ctx, ids)
	now := opts.now()
	if err != nil {
		if ctx.Err() == nil && now.Sub(r.lastRead) >= signalsLimit {
			r.report.Stopped = &StopEvent{Reason: signalsUnreadable, At: now.UTC().Format(time.RFC3339)}
			return true
		}
		return false
	}
	r.lastRead = now

	open := map[string]StopSignal{}
	for _, signal := range signals {
		switch signal.Kind {
		case signalRefused, signalHTTP429:
			r.report.Stopped = new(stopEvent(signal, rows[signal.JobID]))
			return true
		case signalChallenge:
			// A repeated report does not restart the wait.
			if _, waiting := open[signal.JobID]; !waiting {
				open[signal.JobID] = signal
			}
		case signalCleared:
			delete(open, signal.JobID)
		}
	}
	before := len(r.report.Held)
	for _, id := range ids {
		signal, waiting := open[id]
		if waiting && now.Sub(signal.At) >= challengeLimit && r.holdFor(rows[id]) == nil {
			r.report.Held = append(r.report.Held, stopEvent(signal, rows[id]))
		}
	}
	return len(r.report.Held) > before
}

func stopEvent(signal StopSignal, row *Result) StopEvent {
	event := StopEvent{Reason: signal.Kind, Host: signal.Host, JobID: signal.JobID, At: signal.At.UTC().Format(time.RFC3339)}
	if row != nil {
		event.Key, event.Publisher = row.Key, publisherOf(row)
	}
	return event
}

func (r *stopRule) holdFor(row *Result) *StopEvent {
	publisher := publisherOf(row)
	for i := range r.report.Held {
		held := &r.report.Held[i]
		if held.Key == row.Key || publisher != "" && held.Publisher == publisher {
			return held
		}
	}
	return nil
}

// reason says why the rule withholds a work, or "" if it does not.
func (r *stopRule) reason(row *Result) string {
	if r == nil {
		return ""
	}
	if stop := r.report.Stopped; stop != nil {
		if stop.Key == row.Key {
			return "stop rule: refused (" + string(stop.Reason) + ")"
		}
		return "stop rule: run stopped (" + string(stop.Reason) + ")"
	}
	if held := r.holdFor(row); held != nil {
		if held.Key == row.Key {
			return "stop rule: security check still open"
		}
		return "stop rule: security check still open for another paper from " + held.Publisher
	}
	return ""
}

// withhold cancels a withheld job now, whatever Options.Cleanup says: the job
// would otherwise keep asking. done means that the row needs nothing more this
// pass; waiting means that its cancellation is still unconfirmed, and the run
// must not end yet. Otherwise the caller observes the job as usual, which also
// keeps a paper that arrived before the cancellation.
func (r *stopRule) withhold(ctx context.Context, opts Options, row *Result) (done, waiting bool) {
	if r.reason(row) == "" || row.withdrawn || ctx.Err() != nil {
		return false, false
	}
	switch row.Outcome {
	case "", HumanBoundary, IdentityReview, TimedOut:
	default:
		return false, false
	}
	// Follow a corrected DOI first: it can belong to another publisher.
	detail, err := observeJob(ctx, opts, row)
	reason := r.reason(row)
	if reason == "" {
		return false, false
	}
	if err == nil && !job.Terminal(detail.Job.State) {
		if detail, err = cancelAndObserve(ctx, opts, row); err != nil {
			// The reply can be lost after the daemon acted.
			if seen, readErr := observeJob(ctx, opts, row); readErr == nil && job.Terminal(seen.Job.State) {
				detail, err = seen, nil
			}
		}
	}
	if err != nil || !job.Terminal(detail.Job.State) {
		now := opts.now()
		if row.withholdSince.IsZero() {
			row.withholdSince = now
		}
		if now.Sub(row.withholdSince) < cleanupTimeout {
			return true, true
		}
		row.withdrawn = true
		row.CleanupNote = "the stop rule could not confirm the cancellation of " + row.measuredJobID()
		if row.Outcome == "" {
			row.Outcome, row.StopDetail = Withheld, reason
			row.ElapsedSeconds = int64(now.Sub(row.submittedAt).Seconds())
		}
		return true, false
	}

	row.withdrawn = true
	switch detail.Job.State {
	case job.StateCancelled:
	case job.StateReady, job.StateImported:
		if row.Outcome == "" {
			return false, false
		}
		row.completeLate(detail)
		return true, false
	default:
		return row.Outcome != "", false
	}
	row.CleanedUp = true
	if row.Outcome != "" {
		return true, false
	}
	wasParked := !row.parkedSince.IsZero()
	row.finish(opts.now(), Withheld, detail)
	if held := r.holdFor(row); held != nil && held.Key == row.Key && wasParked {
		// The open check is this paper's own result, not a side effect.
		row.Outcome = HumanBoundary
	}
	row.StopDetail = reason
	return true, false
}

// result returns what the rule decided, and ErrStopped if it ended the run.
func (r *stopRule) result() (*StopReport, error) {
	if r == nil {
		return nil, nil
	}
	if stop := r.report.Stopped; stop != nil {
		return &r.report, fmt.Errorf("%w: %s", ErrStopped, stop)
	}
	return &r.report, nil
}

func (e StopEvent) String() string {
	out := string(e.Reason)
	if e.Key != "" {
		out += " for " + e.Key
	}
	if where := cmp.Or(e.Host, e.Publisher); where != "" {
		out += " at " + where
	}
	return out + " (" + e.At + ")"
}

// StopSignals reads the jobs' refusals and security checks from the store.
func (s *StoreInspector) StopSignals(ctx context.Context, jobIDs []string) ([]StopSignal, error) {
	ids, err := json.Marshal(jobIDs)
	if err != nil {
		return nil, err
	}
	// Provider_outcome rate_limited is the extension's report of a refusal:
	// a block page or a rate-limit page that outlasted its confirmation.
	rows, err := s.db.QueryContext(ctx, `
		SELECT job_id, at, kind, COALESCE(json_extract(detail_json, '$.host'), '')
		FROM events
		WHERE job_id IN (SELECT value FROM json_each(?1)) AND (
			(kind = 'browser.provider_outcome' AND json_extract(detail_json, '$.outcome') = 'rate_limited')
			OR (kind = 'browser.error' AND json_extract(detail_json, '$.code') = 'challenge_blocked')
			OR (kind = 'job.landing_read' AND json_extract(detail_json, '$.http_status') = 429)
			OR kind = ?2
			OR (kind = 'job.transition' AND json_extract(detail_json, '$.to') IN ('ready', 'imported')))
		ORDER BY seq`, string(ids), job.ChallengeClearedEvent)
	if err != nil {
		return nil, fmt.Errorf("reading stop signals: %w", err)
	}
	defer rows.Close()
	var out []StopSignal
	for rows.Next() {
		var signal StopSignal
		var at, kind string
		if err := rows.Scan(&signal.JobID, &at, &kind, &signal.Host); err != nil {
			return nil, fmt.Errorf("reading stop signals: %w", err)
		}
		if signal.At, err = time.Parse(time.RFC3339Nano, at); err != nil {
			return nil, fmt.Errorf("reading stop signals: %w", err)
		}
		switch kind {
		case "browser.provider_outcome":
			signal.Kind = signalRefused
		case "browser.error":
			signal.Kind = signalChallenge
		case "job.landing_read":
			signal.Kind = signalHTTP429
		default:
			signal.Kind = signalCleared
		}
		out = append(out, signal)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading stop signals: %w", err)
	}
	limited, err := s.refusedFetches(ctx, string(ids), 429)
	if err != nil {
		return nil, err
	}
	for _, fetch := range limited {
		at, err := time.Parse(time.RFC3339Nano, fetch.at)
		if err != nil {
			return nil, fmt.Errorf("reading stop signals: %w", err)
		}
		out = append(out, StopSignal{JobID: fetch.jobID, Kind: signalHTTP429, Host: fetch.host, At: at})
	}
	return out, nil
}

type refusedFetch struct{ jobID, at, host string }

// fetchHost finds the host that answered in a fetch attempt's detail. A DOI
// link names its publisher only there.
var fetchHost = regexp.MustCompile(`\bfinal=([A-Za-z0-9.-]+)`)

func (s *StoreInspector) refusedFetches(ctx context.Context, ids string, status int) ([]refusedFetch, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT job_id, COALESCE(NULLIF(ended_at, ''), started_at), COALESCE(detail, '')
		FROM attempts
		WHERE job_id IN (SELECT value FROM json_each(?)) AND stage = 'fetch' AND http_status = ?
		ORDER BY id`, ids, status)
	if err != nil {
		return nil, fmt.Errorf("reading refused downloads: %w", err)
	}
	defer rows.Close()
	var out []refusedFetch
	for rows.Next() {
		var fetch refusedFetch
		var detail string
		if err := rows.Scan(&fetch.jobID, &fetch.at, &detail); err != nil {
			return nil, fmt.Errorf("reading refused downloads: %w", err)
		}
		if match := fetchHost.FindStringSubmatch(detail); match != nil {
			fetch.host = strings.ToLower(match[1])
		}
		out = append(out, fetch)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading refused downloads: %w", err)
	}
	return out, nil
}

// directRefusals counts the run's direct downloads that got HTTP 403 or 429,
// most requests first.
func (s *StoreInspector) directRefusals(ctx context.Context, pending []*Result) ([]DirectRefusal, error) {
	// A corrected work has two jobs but is one paper.
	paper := map[string]string{}
	var jobs []string
	for _, row := range pending {
		for _, id := range []string{row.JobID, row.CorrectedJobID} {
			if id != "" {
				paper[id] = row.Key
				jobs = append(jobs, id)
			}
		}
	}
	ids, err := json.Marshal(jobs)
	if err != nil {
		return nil, err
	}
	var out []DirectRefusal
	for _, status := range []int{403, 429} {
		fetches, err := s.refusedFetches(ctx, string(ids), status)
		if err != nil {
			return nil, err
		}
		papers := map[string]map[string]bool{}
		requests := map[string]int{}
		for _, fetch := range fetches {
			if papers[fetch.host] == nil {
				papers[fetch.host] = map[string]bool{}
			}
			papers[fetch.host][paper[fetch.jobID]] = true
			requests[fetch.host]++
		}
		for host, count := range requests {
			out = append(out, DirectRefusal{Host: host, Status: status, Requests: count, Papers: len(papers[host])})
		}
	}
	slices.SortFunc(out, func(a, b DirectRefusal) int {
		return cmp.Or(cmp.Compare(b.Requests, a.Requests), cmp.Compare(a.Host, b.Host), cmp.Compare(a.Status, b.Status))
	})
	return out, nil
}
