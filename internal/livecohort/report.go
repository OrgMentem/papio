// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package livecohort

import (
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"papio/internal/api"
	"papio/internal/bench"
	"papio/internal/job"
)

// Result is one cohort work's measured outcome.
type Result struct {
	BrowserQueue      queueProgress  `json:"browser_queue"`
	ModelAdmission    string         `json:"model_admission,omitempty"`
	AgentGateRefusals map[string]int `json:"agent_gate_refusals,omitempty"`

	Key      string              `json:"key"`
	Request  string              `json:"request"`
	Expected bench.ExpectedClass `json:"expected_class"`
	Outcome  Outcome             `json:"outcome"`
	Verdict  Verdict             `json:"verdict"`
	// StopDetail names WHY the job stopped where it did — the open action
	// kinds, the terminal reason, or the last transition reason. A report
	// without it counts the same wall today's `papio status` prints.
	StopDetail     string  `json:"stop_detail,omitempty"`
	JobID          string  `json:"job_id,omitempty"`
	FinalState     string  `json:"final_state,omitempty"`
	TerminalReason string  `json:"terminal_reason,omitempty"`
	ElapsedSeconds int64   `json:"elapsed_seconds"`
	SpentUSD       float64 `json:"spent_usd"`
	Resolver       string  `json:"resolver,omitempty"`
	CorrectedJobID string  `json:"corrected_job_id,omitempty"`
	CorrectedDOI   string  `json:"corrected_doi,omitempty"`
	CorrectionNote string  `json:"correction_note,omitempty"`

	// BrowserQueue describes only the observed job. A corrected work also
	// carries the original job's usage once we observe the replacement.
	PredecessorUsage *modelUsage `json:"predecessor_usage,omitempty"`
	// Nil on old reports and jobs without a snapshot. Never fold earlier
	// decisions into the current attempt's queue or its admission reason.
	EarlierUsage *modelUsage `json:"earlier_attempt_usage,omitempty"`

	// Readiness, verified bytes, and destination receipts are distinct facts.
	LateCompletion   bool   `json:"late_completion,omitempty"`
	ArtifactSHA256   string `json:"artifact_sha256,omitempty"`
	Producer         string `json:"producer,omitempty"`
	ProducerBasis    string `json:"producer_basis,omitempty"`
	AdapterID        string `json:"adapter_id,omitempty"`
	AdapterVersion   string `json:"adapter_version,omitempty"`
	BrowserAdoption  bool   `json:"browser_adoption,omitempty"`
	BrowserRoute     string `json:"browser_route,omitempty"`
	SessionEvidence  string `json:"session_evidence,omitempty"`
	AuthReturns      int    `json:"auth_returns,omitempty"`
	AuthToReadySecs  *int64 `json:"last_auth_return_to_ready_seconds,omitempty"`
	PermissionError  string `json:"provider_permission_error,omitempty"`
	Cached           bool   `json:"cached"`
	VerifiedFullText bool   `json:"verified_full_text"`
	VerificationNote string `json:"verification_note,omitempty"`
	AutoImport       bool   `json:"auto_import"`
	AuditedImport    bool   `json:"audited_import,omitempty"`
	ImportPlanID     string `json:"import_plan_id,omitempty"`
	ImportStatus     string `json:"import_status,omitempty"`
	ImportReason     string `json:"import_reason,omitempty"`
	ZoteroReceipt    bool   `json:"zotero_receipt"`
	FolderReceipt    bool   `json:"folder_receipt"`
	Delivered        bool   `json:"delivered"`

	// Audit is an independent check of the retained PDF against the cohort's
	// own citation. Nil means that no audit ran, not that it passed.
	Audit *PDFAudit `json:"independent_audit,omitempty"`

	// Measurement is nil when no event history was read, as on old reports.
	Measurement *Measurement `json:"measurement,omitempty"`

	Interventions []job.Intervention `json:"producer_interventions"`
	// UntriedCandidates is nil when no inspector ran. A pointer, not a zero
	// int, because "papio had none left" and "nobody looked" are opposite
	// findings and an int cannot tell them apart.
	UntriedCandidates *int   `json:"untried_candidates,omitempty"`
	TotalCandidates   *int   `json:"total_candidates,omitempty"`
	CandidateNote     string `json:"candidate_note,omitempty"`
	CreatedByRun      bool   `json:"created_by_run"`
	CleanedUp         bool   `json:"cleaned_up,omitempty"`
	CleanupNote       string `json:"cleanup_note,omitempty"`

	// RequestID is the daemon-side work request id this run submitted for
	// the work. It names the acquisition even when the submission response
	// was lost, so an ambiguous submit stays recoverable by hand.
	RequestID string `json:"request_id,omitempty"`

	originalSpend   float64
	originalModel   modelUsage
	originalActions []string
	// originalMeasurement is the corrected job's history, kept until the
	// replacement's own is read.
	originalMeasurement *Measurement
	submittedAt         time.Time
	// parkedSince is when this job was FIRST seen in a parking state, so a
	// parked sighting can be confirmed before it is recorded. Zeroed again
	// if the job leaves that state, which is the case this field exists for.
	parkedSince time.Time
	// withdrawn means the stop rule has nothing left to cancel.
	withdrawn bool
	// withholdSince is when the stop rule first failed to confirm a
	// cancellation.
	withholdSince time.Time
}

func (r *Result) importRequested() bool { return r.AutoImport || r.AuditedImport }

// VerifiedDelivery requires verified bytes and a receipt for a requested destination.
func (r *Result) VerifiedDelivery() bool {
	return r.VerifiedFullText && (r.FolderReceipt || r.importRequested() && r.ZoteroReceipt)
}

// Institutional excludes original-candidate provenance carried by cache hits.
func (r Result) Institutional() bool {
	basis, err := job.BrowserAccessBasis(r.BrowserRoute, r.SessionEvidence)
	return err == nil && basis == "institutional" && r.VerifiedFullText && !r.Cached && !r.LateCompletion
}

// finish records a settled job on the result.
func (r *Result) finish(at time.Time, outcome Outcome, detail *api.JobDetailV3) {
	if !r.Outcome.ready() {
		r.ElapsedSeconds = int64(at.Sub(r.submittedAt).Seconds())
	}
	r.Outcome = outcome
	r.StopDetail = stopDetail(detail, outcome)
	r.FinalState = detail.Job.State
	r.TerminalReason = detail.Job.TerminalReason
	r.SpentUSD = r.originalSpend + detail.Job.SpentUSD
	r.Resolver = detail.Job.Policy.Resolver
	if outcome.ready() {
		r.observeArtifact(detail)
		if len(r.originalActions) != 0 {
			r.Outcome = AssistedReady
			r.StopDetail = strings.TrimSuffix(strings.Join(r.originalActions, "+")+"+"+r.StopDetail, "+")
		}
	} else {
		r.observeBrowser(detail)
	}
}

// completeLate records a paper that arrived after the run recorded a stop.
func (r *Result) completeLate(detail *api.JobDetailV3) {
	r.LateCompletion = true
	if r.AuditedImport {
		r.ImportReason = "late_completion"
	}
	r.observeArtifact(detail)
	r.SpentUSD = r.originalSpend + detail.Job.SpentUSD
}

// Skip is a cohort work the run did not measure, and why. Every skip is
// reported: it changes what each rate below is a rate of.
type Skip struct {
	Key    string `json:"key"`
	Reason string `json:"reason"`
	JobID  string `json:"job_id,omitempty"`
}

// Bucket is one label and its count, for the ordered tallies the report
// renders. Go map iteration is randomised and two runs of one cohort must
// render comparably.
type Bucket struct {
	Label string `json:"label"`
	Count int    `json:"count"`
}

// GradeSummary measures time to the observed outcome, not to late delivery.
type GradeSummary struct {
	Bucket
	P50Seconds int64 `json:"p50_seconds"`
	P95Seconds int64 `json:"p95_seconds"`
}

// Report is one complete live-cohort measurement.
type Report struct {
	BrowserQueue        queueSummary   `json:"browser_queue"`
	Metrics             Metrics        `json:"metrics"`
	ModelAcrossAttempts modelSummary   `json:"model_across_attempts"`
	ModelAdmission      map[string]int `json:"model_admission,omitempty"`
	AgentGateRefusals   map[string]int `json:"agent_gate_refusals,omitempty"`

	// Nil on reports from before the summary, which is not a measured zero.
	Summary *OutcomeSummary `json:"outcome_summary,omitempty"`

	Authenticated  bool   `json:"authenticated"`
	AuthEvidence   string `json:"auth_evidence,omitempty"`
	WorkerRevision string `json:"worker_revision,omitempty"`
	PanelSHA256    string `json:"panel_sha256"`
	Force          bool   `json:"force"`
	Poll           string `json:"poll"`
	RPCTimeout     string `json:"rpc_timeout"`
	CohortID       string `json:"cohort_id"`
	Resolver       string `json:"resolver,omitempty"`
	RunID          string `json:"run_id"`
	StartedAt      string `json:"started_at"`
	FinishedAt     string `json:"finished_at"`
	PerWorkBudget  string `json:"per_work_budget"`
	// ParkSettle records the window a parked observation was confirmed over,
	// because it bounds how wrong the human-boundary counts below can be.
	ParkSettle string `json:"park_settle"`

	// StopRule is nil on reports from a run that had no stop rule.
	StopRule *StopReport `json:"stop_rule,omitempty"`
	// DirectRefusals counts refused downloads outside the browser. They do not
	// stop a run, so the report has to show them.
	DirectRefusals     []DirectRefusal `json:"direct_refusals,omitempty"`
	DirectRefusalsNote string          `json:"direct_refusals_note,omitempty"`

	Results   []Result `json:"results"`
	Skipped   []Skip   `json:"skipped,omitempty"`
	Cancelled []string `json:"cancelled_job_ids,omitempty"`
	// Kept names the jobs this run created that produced an artifact and so
	// were spared. They are the operator's to keep or discard; the report
	// states them so the decision is theirs and not this tool's silence.
	Kept []string `json:"kept_job_ids,omitempty"`
	// JournalFailures names the durable safety records this run could not
	// write. Each one is a submission a later run may repeat, or an
	// accounted work a later run will keep refusing, so they are reported
	// rather than swallowed.
	JournalFailures []string `json:"journal_failures,omitempty"`

	// Measured is the number of works that actually ran — the denominator
	// of every rate below.
	Measured int `json:"measured"`
	// WrongAccepts is the primary, unconditional gate.
	WrongAccepts int `json:"wrong_accepts"`
	// AutonomousReady is the throughput number, compared only after wrong
	// accepts are flat or down.
	AutonomousReady int `json:"autonomous_ready"`
	AssistedReady   int `json:"assisted_ready"`
	Parked          int `json:"parked"`
	Met             int `json:"met"`
	Missed          int `json:"missed"`
	// A confirmed park can meet the expectation yet still leave the
	// researcher without the paper. Count only positive works here.
	AcquisitionMisses int `json:"acquisition_misses"`
	VerifiedFullText  int `json:"verified_full_text"`
	FreshVerified     int `json:"fresh_verified"`
	InstitutionalPDFs int `json:"fresh_institutional_verified"`
	CachedVerified    int `json:"cached_verified"`
	LateCompletions   int `json:"late_completions"`
	Delivered         int `json:"delivered"`
	ZoteroDelivered   int `json:"zotero_delivered"`
	FolderDelivered   int `json:"folder_delivered"`
	ImportOptOut      int `json:"import_opt_out"`

	Grades      []GradeSummary `json:"grades"`
	Outcomes    []Bucket       `json:"outcomes"`
	StopReasons []Bucket       `json:"stop_reasons,omitempty"`
	// GaveUpHolding counts works that stopped for a human while at least one
	// fetch candidate was still untried. It is the direct measure of papio
	// asking a person for something it had not finished trying itself.
	GaveUpHolding int `json:"gave_up_holding_candidates"`
	// CandidatesInspected is how many results carry an untried count, so a
	// reader can see what GaveUpHolding is a count out of.
	CandidatesInspected int     `json:"candidates_inspected"`
	TotalSpentUSD       float64 `json:"total_spent_usd"`
}

// noteJournalFailure records one durable-write failure for the report. A
// nil error is the ordinary case and records nothing.
func (r *Report) noteJournalFailure(err error) {
	if err == nil {
		return
	}
	r.JournalFailures = append(r.JournalFailures, err.Error())
}

// summarize computes every aggregate from Results. It runs once, at the end
// of Run, so the rendered report and the JSON report can never disagree.
func (r *Report) summarize() {
	outcomes := map[string]int{}
	grades := map[string][]int64{}
	stops := map[string]int{}
	r.Measured = len(r.Results)
	r.Metrics = Measure(r.Results)
	r.Summary = new(Summarize(r.Results))
	for i := range r.Results {
		row := &r.Results[i]
		r.BrowserQueue.add(row)
		r.ModelAcrossAttempts.add(row)
		if row.ModelAdmission != "" {
			if r.ModelAdmission == nil {
				r.ModelAdmission = make(map[string]int)
			}
			r.ModelAdmission[row.ModelAdmission]++
		}
		for gate, count := range row.AgentGateRefusals {
			if r.AgentGateRefusals == nil {
				r.AgentGateRefusals = make(map[string]int)
			}
			r.AgentGateRefusals[gate] += count
		}
		if row.Institutional() {
			r.InstitutionalPDFs++
		}
		label := Grade(*row)
		grades[label] = append(grades[label], row.ElapsedSeconds)
		outcomes[string(row.Outcome)]++
		if row.StopDetail != "" && !row.Outcome.ready() {
			stops[string(row.Outcome)+": "+row.StopDetail]++
		}
		switch row.Verdict {
		case VerdictWrongAccept:
			r.WrongAccepts++
		case VerdictMet:
			r.Met++
		case VerdictMissed:
			r.Missed++
		}
		switch row.Outcome {
		case AutonomousReady:
			r.AutonomousReady++
		case AssistedReady:
			r.AssistedReady++
		case HumanBoundary, IdentityReview:
			r.Parked++
		}
		if !row.importRequested() || row.ImportStatus == "opt_out" {
			r.ImportOptOut++
		}
		if row.LateCompletion {
			r.LateCompletions++
		}
		if row.VerifiedFullText {
			r.VerifiedFullText++
			if row.Cached {
				r.CachedVerified++
			} else {
				r.FreshVerified++
			}
		} else if row.Outcome != Withheld && (row.Expected == bench.AutonomousReady || row.Expected == bench.ReadyAfterHumanBoundary) {
			r.AcquisitionMisses++
		}
		if row.Delivered {
			r.Delivered++
			if row.importRequested() && row.ZoteroReceipt {
				r.ZoteroDelivered++
			}
			if row.FolderReceipt {
				r.FolderDelivered++
			}
		}
		r.TotalSpentUSD += row.SpentUSD
		if row.UntriedCandidates != nil {
			r.CandidatesInspected++
			if *row.UntriedCandidates > 0 && askedAHuman(row.Outcome) {
				r.GaveUpHolding++
			}
		}
	}
	r.Grades = make([]GradeSummary, 0, len(grades))
	for label, times := range grades {
		p50, p95 := percentiles(times)
		r.Grades = append(r.Grades, GradeSummary{
			Bucket:     Bucket{Label: label, Count: len(times)},
			P50Seconds: p50,
			P95Seconds: p95,
		})
	}
	sort.Slice(r.Grades, func(i, j int) bool { return r.Grades[i].Label < r.Grades[j].Label })
	r.Outcomes = sortedBuckets(outcomes)
	r.StopReasons = sortedBuckets(stops)
}

// askedAHuman reports whether an outcome stopped on a person.
func askedAHuman(o Outcome) bool {
	return o == HumanBoundary || o == IdentityReview || o == AssistedReady
}

func sortedBuckets(counts map[string]int) []Bucket {
	buckets := make([]Bucket, 0, len(counts))
	for label, count := range counts {
		buckets = append(buckets, Bucket{Label: label, Count: count})
	}
	sort.Slice(buckets, func(i, j int) bool {
		if buckets[i].Count != buckets[j].Count {
			return buckets[i].Count > buckets[j].Count
		}
		return buckets[i].Label < buckets[j].Label
	})
	return buckets
}

// Render writes the human-readable report.
//
// Wrong accepts print first and alone, above the throughput number, because
// the order the two numbers are read in is the whole discipline: a run that
// raises wrong accepts does not ship whatever it did to throughput.
func (r Report) Render(w io.Writer) error {
	var b strings.Builder
	fmt.Fprintf(&b, "live-cohort %s  run %s\n", r.CohortID, r.RunID)
	if r.Authenticated {
		fmt.Fprintf(&b, "sign-in at start: %s\n", r.AuthEvidence)
		if r.WorkerRevision != "" {
			fmt.Fprintf(&b, "extension revision at start: %s\n", r.WorkerRevision)
		}
		fmt.Fprintf(&b, "fresh verified institutional PDFs: %d\n", r.InstitutionalPDFs)
	}
	fmt.Fprintf(&b, "started %s  finished %s\n", r.StartedAt, r.FinishedAt)
	fmt.Fprintf(&b, "per-work budget %s   park window %s (up to 1m for a confirmed manual review)\n\n", r.PerWorkBudget, r.ParkSettle)

	if r.StopRule != nil {
		withheld := 0
		for i := range r.Results {
			if r.Results[i].Outcome == Withheld {
				withheld++
			}
		}
		if stop := r.StopRule.Stopped; stop != nil {
			fmt.Fprintf(&b, "STOPPED EARLY      %s\n", stop)
		}
		for _, held := range r.StopRule.Held {
			fmt.Fprintf(&b, "PUBLISHER HELD     %s %s\n", held.Publisher, held)
		}
		if withheld > 0 {
			fmt.Fprintf(&b, "withheld           %d of %d   cancelled by the stop rule, so the counts below are incomplete\n", withheld, len(r.Results))
		}
	}
	if r.Resolver != "" {
		fmt.Fprintf(&b, "requested resolver %s\n", r.Resolver)
	}
	fmt.Fprintf(&b, "WRONG ACCEPTS      %d   (expectation gate, not an independent identity audit)\n", r.WrongAccepts)
	fmt.Fprintf(&b, "verified full text %d of %d   fresh %d, cache %d\n", r.VerifiedFullText, r.Measured, r.FreshVerified, r.CachedVerified)
	fmt.Fprintf(&b, "acquisition misses %d   expected papers without verified full text\n", r.AcquisitionMisses)
	fmt.Fprintf(&b, "delivered          %d   Zotero %d, managed folder %d; import opt-out %d of %d\n", r.Delivered, r.ZoteroDelivered, r.FolderDelivered, r.ImportOptOut, r.Measured)
	fmt.Fprintf(&b, "ready with action  %d   parked %d, missed expectations %d, late completions %d\n", r.AssistedReady, r.Parked, r.Missed, r.LateCompletions)
	fmt.Fprintf(&b, "ready no action    %d of %d   %s\n", r.AutonomousReady, r.Measured, percent(r.AutonomousReady, r.Measured))
	b.WriteString("assisted_ready means an action record exists; neither outcome identifies who acted.\n")
	fmt.Fprintf(&b, "expectation met    %d of %d   %s\n", r.Met, r.Measured, percent(r.Met, r.Measured))
	if r.CandidatesInspected > 0 {
		fmt.Fprintf(&b, "asked a human while holding an untried candidate   %d of %d inspected\n",
			r.GaveUpHolding, r.CandidatesInspected)
	} else {
		fmt.Fprintf(&b, "asked a human while holding an untried candidate   unfilled (no store inspector)\n")
	}
	fmt.Fprintf(&b, "spend              $%.4f\n\n", r.TotalSpentUSD)

	if r.Summary != nil {
		b.WriteString("OUTCOME SUMMARY\n")
		if err := r.Summary.Render(&b); err != nil {
			return err
		}
		b.WriteByte('\n')
	}
	// A report from before these metrics has none; it did not measure zero.
	if r.Metrics.Rows > 0 {
		b.WriteString("WORKS AND EVIDENCE\n")
		if err := r.Metrics.Render(&b); err != nil {
			return err
		}
		b.WriteByte('\n')
	}
	b.WriteString("GRADES (elapsed seconds)\n")
	for _, g := range r.Grades {
		fmt.Fprintf(&b, "  %-26s %d   p50=%d  p95=%d\n", g.Label, g.Count, g.P50Seconds, g.P95Seconds)
	}
	b.WriteString("assisted_verified includes fresh PDFs without proof of autonomous acquisition.\n\n")
	b.WriteString("OUTCOMES\n")
	for _, bucket := range r.Outcomes {
		fmt.Fprintf(&b, "  %-20s %d\n", bucket.Label, bucket.Count)
	}

	if len(r.StopReasons) > 0 {
		b.WriteString("\nWHY THEY STOPPED\n")
		for _, bucket := range r.StopReasons {
			fmt.Fprintf(&b, "  %3d  %s\n", bucket.Count, bucket.Label)
		}
	}

	if len(r.DirectRefusals) > 0 {
		b.WriteString("\nREFUSED DIRECT DOWNLOADS (outside the browser; only HTTP 429 stops a run)\n")
		for _, refusal := range r.DirectRefusals {
			fmt.Fprintf(&b, "  HTTP %d  requests=%d papers=%d  %s\n", refusal.Status, refusal.Requests, refusal.Papers, refusal.Host)
		}
	} else if r.DirectRefusalsNote != "" {
		fmt.Fprintf(&b, "\nREFUSED DIRECT DOWNLOADS not counted: %s\n", r.DirectRefusalsNote)
	}

	if q := r.BrowserQueue; q != (queueSummary{}) {
		fmt.Fprintf(&b, "\nBROWSER QUEUE (works)\n  queued only=%d (reoffered=%d) promoted=%d reoffered=%d repeated returns=%d permission stops=%d page captures=%d completed downloads=%d\n",
			q.QueuedOnly, q.QueuedOnlyReoffered, q.Promoted, q.Reoffered, q.RepeatedReturns, q.PermissionStops, q.WithPageCapture, q.WithDownload)
		fmt.Fprintf(&b, "  works with a driving acknowledgement=%d\n", q.WithDrivingAccept)
		fmt.Fprintf(&b, "  events: offers=%d reoffers=%d queued=%d driving=%d permission yields=%d auth pending=%d returns=%d\n",
			q.Offers, q.Reoffers, q.QueuedAccepts, q.DrivingAccepts, q.PermissionYields, q.AuthPending, q.AuthReturns)
		if q.QueueHolds > 0 {
			fmt.Fprintf(&b, "  queue holds: %d events across %d works\n", q.QueueHolds, q.WithQueueHold)
		}
	}
	if q := r.BrowserQueue; q.ModelRequests > 0 || q.ModelDecisions > 0 {
		fmt.Fprintf(&b, "  model: requests=%d decisions=%d works with a decision=%d\n", q.ModelRequests, q.ModelDecisions, q.WithModelDecision)
	}
	if m := r.ModelAcrossAttempts; m.Requests > 0 || m.Decisions > 0 {
		fmt.Fprintf(&b, "  model across attempts: requests=%d decisions=%d works with a decision=%d\n", m.Requests, m.Decisions, m.DecisionWorks)
	}
	for _, admission := range sortedBuckets(r.ModelAdmission) {
		fmt.Fprintf(&b, "  model admission (works): %s=%d\n", admission.Label, admission.Count)
	}
	for _, gate := range sortedBuckets(r.AgentGateRefusals) {
		fmt.Fprintf(&b, "  agent gate refusals: %s=%d\n", gate.Label, gate.Count)
	}

	b.WriteString("\nPER WORK\n")
	fmt.Fprintf(&b, "  %-22s %-26s %-18s %-12s %6s  %s\n", "KEY", "EXPECTED", "OBSERVED", "VERDICT", "SECS", "DETAIL")
	for _, row := range r.Results {
		detail := row.StopDetail
		if row.Audit != nil {
			detail += fmt.Sprintf(" [independent bytes=%s identity=%s]", row.Audit.Bytes, row.Audit.Identity)
		}
		if row.BrowserRoute != "" {
			detail += fmt.Sprintf(" [candidate route=%s session=%s]", row.BrowserRoute, row.SessionEvidence)
		}
		if row.CorrectedJobID != "" {
			detail += " [correction " + row.JobID + " -> " + row.CorrectedJobID + "]"
		}
		if row.CorrectionNote != "" {
			detail += " [" + row.CorrectionNote + "]"
		}
		if q := row.BrowserQueue; q != (queueProgress{}) {
			detail += fmt.Sprintf(" [offers=%d reoffers=%d queued=%d driving=%d promoted=%t auth pending=%d captures=%d downloads started=%d complete=%d permission errors=%d]",
				q.Offers, q.Reoffers, q.QueuedAccepts, q.DrivingAccepts, q.Promoted, q.AuthPending, q.PageCaptures, q.DownloadStarts, q.DownloadCompletions, q.PermissionErrors)
		}
		if q := row.BrowserQueue; q.QueueHolds > 0 {
			detail += fmt.Sprintf(" [queue holds=%d last=%s]", q.QueueHolds, q.LatestHoldReason)
		}
		if row.BrowserQueue.PermissionYields > 0 {
			detail += fmt.Sprintf(" [permission yields=%d]", row.BrowserQueue.PermissionYields)
		}
		if row.ModelAdmission != "" {
			detail += fmt.Sprintf(" [model admission=%s]", row.ModelAdmission)
		}
		if q := row.BrowserQueue; q.ModelRequests > 0 || q.ModelDecisions > 0 {
			detail += fmt.Sprintf(" [model requests=%d decisions=%d]", q.ModelRequests, q.ModelDecisions)
		}
		for _, gate := range sortedBuckets(row.AgentGateRefusals) {
			detail += fmt.Sprintf(" [gate %s=%d]", gate.Label, gate.Count)
		}
		if row.AuthReturns > 0 {
			detail += fmt.Sprintf(" [auth returns=%d]", row.AuthReturns)
		}
		if row.AuthToReadySecs != nil {
			detail += fmt.Sprintf(" [last return to ready=%ds]", *row.AuthToReadySecs)
		}
		if row.PermissionError != "" {
			detail += " [" + row.PermissionError + ": check extension site access for the provider]"
		}
		if row.AuditedImport {
			detail += " [audited import=" + row.ImportStatus + "]"
			if row.ImportPlanID != "" {
				detail += " [plan=" + row.ImportPlanID + "]"
			}
		}
		if row.Outcome.ready() || row.LateCompletion {
			if row.BrowserAdoption {
				detail += " [adopt_browser_download]"
			}
			if row.Producer != "" {
				detail += " [producer=" + row.Producer + "]"
			}
			if row.ProducerBasis != "" {
				detail += " [basis=" + row.ProducerBasis + "]"
			}
			if row.AdapterID != "" {
				detail += " [adapter_id=" + row.AdapterID + "]"
			}
			if row.AdapterVersion != "" {
				detail += " [adapter_version=" + row.AdapterVersion + "]"
			}
			if row.Interventions != nil {
				detail += fmt.Sprintf(" [interventions=%v]", row.Interventions)
			}
			detail += fmt.Sprintf(" [verified=%t cache=%t import=%s folder=%t delivered=%t]", row.VerifiedFullText, row.Cached, row.ImportStatus, row.FolderReceipt, row.Delivered)
			if row.LateCompletion {
				detail += " [completed after observation]"
			}
			if row.VerificationNote != "" {
				detail += " [" + row.VerificationNote + "]"
			}
			if row.ImportReason != "" {
				detail += " [" + row.ImportReason + "]"
			}
		}
		if row.UntriedCandidates != nil && *row.UntriedCandidates > 0 {
			detail += fmt.Sprintf(" [%d/%d candidates untried]", *row.UntriedCandidates, deref(row.TotalCandidates))
		}
		fmt.Fprintf(&b, "  %-22s %-26s %-18s %-12s %6d  %s\n",
			truncate(row.Key, 22), row.Expected, row.Outcome, row.Verdict, row.ElapsedSeconds, detail)
	}

	if len(r.Skipped) > 0 {
		b.WriteString("\nSKIPPED (not measured; every rate above excludes these)\n")
		for _, skip := range r.Skipped {
			fmt.Fprintf(&b, "  %-22s %s\n", truncate(skip.Key, 22), skip.Reason)
		}
	}
	if len(r.Cancelled) > 0 {
		fmt.Fprintf(&b, "\ncleanup: cancelled %d job(s) this run created and that produced no artifact\n", len(r.Cancelled))
	}
	if len(r.Kept) > 0 {
		fmt.Fprintf(&b, "cleanup: KEPT %d job(s) that acquired a paper — they are terminal, so cleanup\n", len(r.Kept))
		fmt.Fprintf(&b, "         cannot remove them. Review ready or imported jobs with `papio jobs list`.\n")
		fmt.Fprintf(&b, "         %s\n", strings.Join(r.Kept, " "))
	}
	if troubled := cleanupFailures(r.Results); len(troubled) > 0 {
		fmt.Fprintf(&b, "\ncleanup: %d job(s) could NOT be confirmed cancelled, so they may still be running\n", len(troubled))
		b.WriteString("         cancel each by hand with `papio jobs cancel <job-id>` and check `papio jobs list` for strays\n")
		for _, row := range troubled {
			name := row.measuredJobID()
			if name == "" {
				name = row.Key
			}
			fmt.Fprintf(&b, "  %-22s %s\n", truncate(name, 22), row.CleanupNote)
		}
	}
	if unresolved := ambiguousSubmissions(r.Results); len(unresolved) > 0 {
		fmt.Fprintf(&b, "\nAMBIGUOUS SUBMISSIONS: %d work(s) may have a real job this run could not name\n", len(unresolved))
		b.WriteString("         the daemon commits an acquisition before it answers, so a lost response can\n")
		b.WriteString("         leave a live job. Find each by its request id with `papio jobs list`, and\n")
		b.WriteString("         cancel what you do not want. The next run reads the same request ids and\n")
		b.WriteString("         will not submit these works again until they are accounted for.\n")
		for _, row := range unresolved {
			fmt.Fprintf(&b, "  %-22s %s\n", truncate(row.Key, 22), row.RequestID)
		}
	}
	if len(r.JournalFailures) > 0 {
		fmt.Fprintf(&b, "\nJOURNAL FAILURES: %d durable safety record(s) could not be written\n", len(r.JournalFailures))
		b.WriteString("         the journal is what stops a later run from submitting a paper this run\n")
		b.WriteString("         already asked for, so repair it before the next run.\n")
		for _, failure := range r.JournalFailures {
			fmt.Fprintf(&b, "  %s\n", failure)
		}
	}

	_, err := io.WriteString(w, b.String())
	return err
}

// cleanupFailures lists the results whose cancellation could not be
// confirmed, so the report can name them instead of silently dropping them.
func cleanupFailures(results []Result) []Result {
	var out []Result
	for _, row := range results {
		if row.CleanupNote != "" {
			out = append(out, row)
		}
	}
	return out
}

// ambiguousSubmissions lists the works whose submission may have committed
// a job this run could not name, so the report states each request id.
func ambiguousSubmissions(results []Result) []Result {
	var out []Result
	for _, row := range results {
		if row.Outcome == SubmitAmbiguous {
			out = append(out, row)
		}
	}
	return out
}

func deref(v *int) int {
	if v == nil {
		return 0
	}
	return *v
}

func percent(n, total int) string {
	if total == 0 {
		return "n/a"
	}
	return strconv.FormatFloat(100*float64(n)/float64(total), 'f', 1, 64) + "%"
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	if max <= 1 {
		return s[:max]
	}
	return s[:max-1] + "…"
}
