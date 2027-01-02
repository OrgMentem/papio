// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package livecohort

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"papio/internal/bench"
	"papio/internal/job"
)

// HistoricalRun keeps absence distinct from a measured zero on older reports.
type HistoricalRun struct {
	Report
	start   time.Time
	missing map[string]bool
}

func DecodeHistory(data []byte) (HistoricalRun, error) {
	var h HistoricalRun
	if err := json.Unmarshal(data, &h.Report); err != nil {
		return h, err
	}
	type counters struct {
		Requests  *int `json:"model_requests"`
		Decisions *int `json:"model_decisions"`
	}
	var evidence struct {
		Results []struct {
			Spent       *float64  `json:"spent_usd"`
			Queue       counters  `json:"browser_queue"`
			Predecessor counters  `json:"predecessor_usage"`
			Earlier     *counters `json:"earlier_attempt_usage"`
		} `json:"results"`
	}
	if err := json.Unmarshal(data, &evidence); err != nil {
		return h, err
	}
	start, err := time.Parse(time.RFC3339, h.StartedAt)
	end, endErr := time.Parse(time.RFC3339, h.FinishedAt)
	if err != nil || endErr != nil || end.Before(start) || h.RunID == "" || h.CohortID == "" || h.Measured != len(h.Results) || len(h.Results)+len(h.Skipped) == 0 {
		return h, fmt.Errorf("run %q: invalid report identity, times or row count", h.RunID)
	}
	h.start = start
	h.missing = map[string]bool{}
	seen := map[string]bool{}
	for _, s := range h.Skipped {
		if s.Key == "" || seen[s.Key] {
			return h, fmt.Errorf("invalid or duplicate skip %q", s.Key)
		}
		seen[s.Key] = true
	}
	for i, r := range h.Results {
		q := r.BrowserQueue
		if r.Key == "" || seen[r.Key] || r.Request == "" || r.ElapsedSeconds < 0 || r.SpentUSD < 0 || q.ModelRequests < 0 || q.ModelDecisions < 0 || r.Verdict != r.ExpectedVerdict() {
			return h, fmt.Errorf("run %q: inconsistent or duplicate work %q", h.RunID, r.Key)
		}
		switch r.Outcome {
		case AutonomousReady, AssistedReady, HumanBoundary, IdentityReview, Unavailable, Failed, Cancelled, TimedOut, Withheld, SubmitFailed, SubmitAmbiguous:
		default:
			return h, fmt.Errorf("unknown outcome %q", r.Outcome)
		}
		switch r.Expected {
		case bench.AutonomousReady, bench.ReadyAfterHumanBoundary, bench.IdentityReview, bench.HonestUnavailable:
		default:
			return h, fmt.Errorf("unknown expectation %q", r.Expected)
		}
		seen[r.Key] = true
		e := evidence.Results[i]
		if p := r.EarlierUsage; p != nil && (p.Requests < 0 || p.Decisions < 0 || e.Earlier.Requests == nil || e.Earlier.Decisions == nil) {
			return h, fmt.Errorf("run %q: invalid earlier attempts for work %q", h.RunID, r.Key)
		}
		if p := r.PredecessorUsage; p != nil && (r.CorrectedJobID == "" || p.Requests < 0 || p.Decisions < 0) {
			return h, fmt.Errorf("run %q: invalid predecessor usage for work %q", h.RunID, r.Key)
		}
		// Older corrected reports combine both jobs' spend but give only
		// the replacement's queue. Do not interpret that as a free first job.
		missingPrior := r.CorrectedJobID != "" && (e.Predecessor.Requests == nil || e.Predecessor.Decisions == nil)
		// On interruption or an unreadable final poll the runner still emits
		// zero-valued fields. Only a job snapshot establishes measured usage.
		unobserved := (r.Outcome == TimedOut || r.Outcome == Withheld) && r.FinalState == "" && !r.LateCompletion
		if unobserved || missingPrior || e.Spent == nil || e.Queue.Requests == nil || e.Queue.Decisions == nil {
			h.missing[r.Key] = true
		}
	}
	return h, nil
}

// Replay orders snapshots, never individual events. Counters within a row have
// no timestamps and can span several routes; only the stop names a cause.
type Replay struct {
	latest map[string]Result
	// Metrics covers the rows of every supplied run, not the reports' own
	// totals: works and jobs repeat across runs, and old reports have none.
	Metrics        Metrics    `json:"metrics"`
	Timeline       []Snapshot `json:"timeline"`
	NeverSubmitted []string   `json:"no_confirmed_job,omitempty"`
	NoFreshMatch   []string   `json:"positive_without_fresh_audited_match,omitempty"`
}

type Snapshot struct {
	RunID           string         `json:"run_id"`
	StartedAt       string         `json:"started_at"`
	Resolver        string         `json:"resolver,omitempty"`
	JournalFailures int            `json:"journal_failures"`
	Skipped         []Skip         `json:"skipped,omitempty"`
	Stops           []Observation  `json:"observations"`
	Grades          []GradeSummary `json:"grades"`
	WrongAccepts    int            `json:"wrong_accepts"`
	Gaps            []Bucket       `json:"coverage_gaps"`
	Efficiency      Usage          `json:"efficiency"`
}

type Observation struct {
	Key         string         `json:"key"`
	Outcome     Outcome        `json:"outcome"`
	Grade       string         `json:"grade"`
	Reason      string         `json:"stop_detail,omitempty"`
	Permission  string         `json:"permission_error,omitempty"`
	Admission   string         `json:"model_admission,omitempty"`
	Gates       map[string]int `json:"gate_refusals,omitempty"`
	Queue       queueProgress  `json:"browser_queue"`
	AuthReturns int            `json:"auth_returns"`
	Elapsed     int64          `json:"elapsed_seconds"`
	Gaps        []string       `json:"gaps,omitempty"`
	Producer    string         `json:"producer,omitempty"`
	FreshMatch  bool           `json:"fresh_audited_match"`
	NoHelpSeen  bool           `json:"automatic_match_no_recorded_intervention"`
}

type Usage struct {
	Samples int      `json:"samples"`
	Unknown []string `json:"unknown_keys,omitempty"`
	modelSummary
	WithoutHistory   int      `json:"samples_without_retry_history"`
	Spend            float64  `json:"recorded_spend_usd"`
	FreshMatches     int      `json:"fresh_audited_matches"`
	AgentMatches     int      `json:"agent_audited_matches"`
	NoHelpSeen       int      `json:"automatic_matches_no_recorded_intervention"`
	RequestsPerMatch *float64 `json:"requests_per_fresh_audited_match"`
}

func (u *Usage) add(r Result) {
	u.Samples++
	u.modelSummary.add(&r)
	if r.EarlierUsage == nil {
		u.WithoutHistory++
	}
	u.Spend += r.SpentUSD
	if freshMatch(r) {
		u.FreshMatches++
		if job.Producer(r.Producer) == job.ProducerAgent {
			u.AgentMatches++
		}
		if automaticWithoutIntervention(r) {
			u.NoHelpSeen++
		}
	}
}

func (u *Usage) finish() {
	if u.FreshMatches > 0 {
		u.RequestsPerMatch = new(float64(u.Requests) / float64(u.FreshMatches))
	}
}

func freshMatch(r Result) bool {
	return r.JobID != "" && r.Outcome.ready() && r.Verdict != VerdictWrongAccept &&
		r.VerifiedFullText && !r.Cached && !r.LateCompletion && auditDigest.MatchString(r.ArtifactSHA256) &&
		r.Audit != nil && r.Audit.Bytes == AuditIntact && r.Audit.Identity == AuditMatch
}

func observation(r Result, missing bool) Observation {
	q := r.BrowserQueue
	o := Observation{Key: r.Key, Outcome: r.Outcome, Grade: Grade(r), Reason: r.StopDetail, Permission: r.PermissionError, Admission: r.ModelAdmission, Gates: r.AgentGateRefusals, Queue: q, AuthReturns: r.AuthReturns, Elapsed: r.ElapsedSeconds}
	o.Producer = r.Producer
	o.FreshMatch = freshMatch(r)
	o.NoHelpSeen = o.FreshMatch && automaticWithoutIntervention(r)
	gap := func(label string) { o.Gaps = append(o.Gaps, label) }
	if missing {
		gap("incomplete_usage")
	}
	if r.JobID == "" {
		gap("no_confirmed_job")
	}
	if r.LateCompletion {
		gap("late_completion")
	}
	if r.Outcome.ready() || r.LateCompletion {
		if r.Cached {
			gap("cached")
		}
		if !r.VerifiedFullText || !auditDigest.MatchString(r.ArtifactSHA256) {
			gap("unverified_artifact")
		}
		switch {
		case r.Audit == nil:
			gap("missing_audit")
		case r.Audit.Bytes != AuditIntact:
			gap("audit_bytes_not_intact")
		case r.Audit.Identity == AuditMismatch:
			gap("audit_mismatch")
		case r.Audit.Identity != AuditMatch:
			gap("audit_inconclusive")
		}
		if r.importRequested() && !r.ZoteroReceipt {
			gap("missing_import_receipt")
		}
	} else {
		if r.UntriedCandidates == nil {
			gap("candidates_unknown")
		} else if *r.UntriedCandidates > 0 {
			gap("untried_candidates")
		}
		if q.QueuedOnly {
			gap("queued_not_driving")
		} else if q.Offers+q.Reoffers > 0 && q.DrivingAccepts == 0 && q.QueuedAccepts == 0 && q.PermissionYields == 0 {
			gap("offer_without_accept")
		}
		if q.AuthPending > r.AuthReturns {
			gap("more_auth_waits_than_returns")
		}
		if q.ModelRequests > q.ModelDecisions {
			gap("requests_without_decision")
		}
		if q.DownloadStarts > q.DownloadCompletions {
			gap("downloads_without_completion")
		}
		if q.DownloadCompletions > 0 {
			gap("download_without_ready")
		}
	}
	return o
}

// ReplayHistory sorts runs in place. A source cohort also exposes works that
// never appeared in any panel. A replay is descriptive, not a matched comparison.
func ReplayHistory(runs []HistoricalRun, source *bench.Cohort) (Replay, error) {
	out := Replay{latest: map[string]Result{}}
	slices.SortFunc(runs, func(a, b HistoricalRun) int {
		if c := a.start.Compare(b.start); c != 0 {
			return c
		}
		return strings.Compare(a.RunID, b.RunID)
	})
	var rows []Result
	seen := map[string]bool{}
	works := map[string]bench.ExpectedClass{}
	requests := map[string]string{}
	jobs, matches := map[string]bool{}, map[string]bool{}
	if source != nil {
		for _, w := range source.Works {
			works[w.Key] = w.ExpectedClass
		}
	}
	for _, h := range runs {
		if seen[h.RunID] || h.CohortID != runs[0].CohortID {
			return out, fmt.Errorf("duplicate run or different cohort: %q", h.RunID)
		}
		seen[h.RunID] = true
		if source != nil {
			if err := ValidatePanel(*source, h.Report); err != nil {
				return out, err
			}
		}
		s := Snapshot{RunID: h.RunID, StartedAt: h.StartedAt, Resolver: h.Resolver, Skipped: h.Skipped, JournalFailures: len(h.JournalFailures)}
		for _, skip := range h.Skipped {
			if skip.JobID != "" {
				jobs[skip.Key] = true
			}
			if _, ok := works[skip.Key]; !ok {
				works[skip.Key] = ""
			}
		}
		rows = append(rows, h.Results...)
		counts := map[string]int{}
		for _, r := range h.Results {
			if requests[r.Key] != "" && (requests[r.Key] != r.Request || works[r.Key] != r.Expected) {
				return out, fmt.Errorf("work %q changed identity or expectation", r.Key)
			}
			requests[r.Key], works[r.Key] = r.Request, r.Expected
			if r.JobID != "" {
				jobs[r.Key] = true
			}
			if r.JobID != "" && !r.Cached && !h.missing[r.Key] {
				out.latest[r.Key] = r
			}
			if freshMatch(r) {
				matches[r.Key] = true
			}
			o := observation(r, h.missing[r.Key])
			s.Stops = append(s.Stops, o)
			for _, g := range o.Gaps {
				counts[g]++
			}
			if h.missing[r.Key] || r.JobID == "" {
				s.Efficiency.Unknown = append(s.Efficiency.Unknown, r.Key)
			} else {
				s.Efficiency.add(r)
			}
		}
		s.Gaps = sortedBuckets(counts)
		s.Efficiency.finish()
		summary := Report{Results: h.Results}
		summary.summarize()
		s.Grades, s.WrongAccepts = summary.Grades, summary.WrongAccepts
		out.Timeline = append(out.Timeline, s)
	}
	for k, e := range works {
		if !jobs[k] {
			out.NeverSubmitted = append(out.NeverSubmitted, k)
		}
		if !matches[k] && (e == bench.AutonomousReady || e == bench.ReadyAfterHumanBoundary) {
			out.NoFreshMatch = append(out.NoFreshMatch, k)
		}
	}
	out.Metrics = Measure(rows)
	slices.Sort(out.NeverSubmitted)
	slices.Sort(out.NoFreshMatch)
	return out, nil
}

// Preview uses the latest observed non-cache job per key. Missing observations
// stay unknown; recorded job spend is not a model price or a future ceiling.
func (r Replay) Preview(panel bench.Cohort) Usage {
	var u Usage
	for _, w := range panel.Works {
		if row, ok := r.latest[w.Key]; ok {
			u.add(row)
		} else {
			u.Unknown = append(u.Unknown, w.Key)
		}
	}
	u.finish()
	return u
}
