// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package livecohort

import (
	"cmp"
	"fmt"
	"io"
	"slices"
	"strings"

	workid "papio/internal/work"
)

// Metrics describes a set of rows, from one run or several. Fields named Rows
// count report rows. Works, PDFs and jobs are distinct within the set, so a
// union of runs is not the sum of its parts.
//
// It holds only counts and closed labels: no key, title, host or identifier.
type Metrics struct {
	Rows int `json:"rows"`

	// Distinct identifiers as requested. A row with only a title cannot be
	// matched to another, so it is counted as unidentified and never merged.
	RequestedWorks   int `json:"requested_works"`
	RepeatedRows     int `json:"repeated_rows"`
	UnidentifiedRows int `json:"unidentified_rows"`
	RepeatedJobRows  int `json:"repeated_job_rows"`

	// Every accepted row is verified, contradicted or unverified. A work and
	// its bytes are separate facts: one work can have two PDFs, and two works
	// can share one.
	VerifiedRows        int `json:"verified_rows"`
	ContradictedRows    int `json:"contradicted_rows"`
	UnverifiedReadyRows int `json:"unverified_ready_rows"`
	VerifiedWorks       int `json:"verified_works"`
	ExactPDFs           int `json:"exact_pdfs"`
	// VerifiedUnidentifiedRows are verified rows absent from VerifiedWorks.
	VerifiedUnidentifiedRows int `json:"verified_unidentified_rows"`
	// UnauditedRows are verified rows without an independent audit match.
	UnauditedRows     int `json:"unaudited_rows"`
	FreshAuditedWorks int `json:"fresh_audited_works"`
	// CachedOnlyWorks have no fresh verified row anywhere in the set.
	CachedOnlyWorks int `json:"cached_only_works"`

	// HumanBoundaryRows asked for a person. That does not show that a person
	// acted; only Actions does.
	HumanBoundaryRows int `json:"human_boundary_rows"`

	// UnmeasuredRows have no measurement, which is not a measured zero.
	// Partial rows make the totals below lower bounds.
	MeasuredRows   int           `json:"measured_rows"`
	PartialRows    int           `json:"partial_rows"`
	UnmeasuredRows int           `json:"unmeasured_rows"`
	Stages         []StageTotal  `json:"stages,omitempty"`
	Actions        []ActionTotal `json:"observed_actions,omitempty"`
}

// StageTotal is the observed time in one stage across the jobs that report it.
type StageTotal struct {
	Stage   string `json:"stage"`
	Jobs    int    `json:"jobs"`
	TotalMS int64  `json:"total_ms"`
}

// ActionTotal counts one kind of recorded operator action.
type ActionTotal struct {
	Action string `json:"action"`
	Jobs   int    `json:"jobs"`
	Count  int    `json:"count"`
}

// jobLabel is one stage or action of one measured job.
type jobLabel struct{ job, label string }

// Measure computes the metrics of rows in any order. It never reads Key,
// which names a row within its own cohort only.
func Measure(rows []Result) Metrics {
	m := Metrics{Rows: len(rows)}
	successor := corrections(rows)
	requested, pdfs, jobs := map[string]bool{}, map[string]bool{}, map[string]bool{}
	verified, freshAudited := map[string]bool{}, map[string]bool{}
	fresh := map[string]bool{}
	stages, actions := map[jobLabel]int64{}, map[jobLabel]int64{}
	for i := range rows {
		r := &rows[i]
		id := strongID(r.Request)
		switch {
		case id == "":
			m.UnidentifiedRows++
		case requested[id]:
			m.RepeatedRows++
		default:
			requested[id] = true
		}

		jobID := r.measuredJobID()
		if next := successor[jobID]; next != nil {
			jobID = next.CorrectedJobID
		}
		if jobID == "" {
			jobID = fmt.Sprintf("\x00row %d", i)
		} else if jobs[jobID] {
			m.RepeatedJobRows++
		}
		jobs[jobID] = true

		if askedAHuman(r.Outcome) {
			m.HumanBoundaryRows++
		}
		if r.Outcome.ready() || r.LateCompletion {
			switch {
			case contradicted(r):
				m.ContradictedRows++
			case !r.VerifiedFullText || !auditDigest.MatchString(r.ArtifactSHA256):
				m.UnverifiedReadyRows++
			default:
				m.VerifiedRows++
				pdfs[r.ArtifactSHA256] = true
				if r.Audit == nil || r.Audit.Bytes != AuditIntact || r.Audit.Identity != AuditMatch {
					m.UnauditedRows++
				}
				got := acquiredID(r, id)
				if got == "" {
					m.VerifiedUnidentifiedRows++
					break
				}
				verified[got] = true
				if !r.Cached {
					fresh[got] = true
				}
				if freshMatch(*r) {
					freshAudited[got] = true
				}
			}
		}

		if r.Measurement == nil {
			m.UnmeasuredRows++
			continue
		}
		m.MeasuredRows++
		partial := r.Measurement.Partial
		// A measurement covers its whole job. For a job reported twice, keep
		// the larger observation instead of adding both.
		for label, ms := range r.Measurement.StageMS {
			if !knownStage(label) || ms < 0 {
				partial = true
				continue
			}
			at := jobLabel{jobID, label}
			stages[at] = max(stages[at], ms)
		}
		for label, n := range r.Measurement.Actions {
			if !knownAction(label) || n < 0 {
				partial = true
				continue
			}
			if n > 0 {
				at := jobLabel{jobID, label}
				actions[at] = max(actions[at], int64(n))
			}
		}
		if partial {
			m.PartialRows++
		}
	}
	m.RequestedWorks = len(requested)
	m.VerifiedWorks = len(verified)
	m.ExactPDFs = len(pdfs)
	m.FreshAuditedWorks = len(freshAudited)
	m.CachedOnlyWorks = len(verified) - len(fresh)
	for _, t := range labelTotals(stages) {
		m.Stages = append(m.Stages, StageTotal{Stage: t.label, Jobs: t.jobs, TotalMS: t.sum})
	}
	for _, t := range labelTotals(actions) {
		m.Actions = append(m.Actions, ActionTotal{Action: t.label, Jobs: t.jobs, Count: int(t.sum)})
	}
	return m
}

// corrections maps each corrected job to a row that names its replacement. One
// run can report a job before its correction and another after it.
func corrections(rows []Result) map[string]*Result {
	successor := map[string]*Result{}
	for i := range rows {
		if rows[i].JobID != "" && rows[i].CorrectedJobID != "" {
			successor[rows[i].JobID] = &rows[i]
		}
	}
	return successor
}

// OutcomeSummary counts distinct works or jobs, as each name says. Works need a
// strong identifier: rows without one are absent from every work count and
// from both ratios. A nil ratio or percentile has no samples.
type OutcomeSummary struct {
	FreshAuditedWorks int `json:"fresh_audited_works"`

	// These split the fresh audited works by their best row. Unattended means
	// that a complete history of the job records no command, intervention or
	// sign-in. It cannot exclude help that papio did not record.
	UnattendedWorks        int `json:"unattended_works"`
	HelpedWorks            int `json:"helped_works"`
	AttendanceUnknownWorks int `json:"attendance_unknown_works"`

	// These split UnattendedWorks. Only a recorded import is a delivery. An
	// import that never ran leaves delivery unknown, not failed.
	ZoteroDeliveredWorks   int `json:"unattended_zotero_delivered_works"`
	ZoteroUnconfirmedWorks int `json:"unattended_zotero_unconfirmed_works"`
	ZoteroUnknownWorks     int `json:"unattended_zotero_unknown_works"`

	// Accepted PDFs, per job. A wrong accept has evidence against the PDF: the
	// cohort's expectation or an audit mismatch. An inconclusive audit has none.
	WrongAcceptJobs       int `json:"wrong_accept_jobs"`
	InconclusiveAuditJobs int `json:"inconclusive_audit_jobs"`
	NotAuditedJobs        int `json:"not_audited_jobs"`

	// Works with a stage or an action on record, successful or not. An empty
	// history measured nothing. PartialWorks are the measured works with a job
	// whose history is incomplete or absent; they make the ratio a lower bound.
	MeasuredWorks  int      `json:"measured_works"`
	PartialWorks   int      `json:"partial_works"`
	WorkActions    int      `json:"work_actions"`
	ActionsPerWork *float64 `json:"actions_per_work"`

	// Time to the observed stop, whatever the outcome. A timed-out job stopped
	// at the budget, so its true time is longer.
	ElapsedJobs  int    `json:"elapsed_jobs"`
	TimedOutJobs int    `json:"timed_out_jobs"`
	P50Seconds   *int64 `json:"p50_seconds"`
	P95Seconds   *int64 `json:"p95_seconds"`

	// Decisions of every attempt, failed works included, per fresh audited
	// work. Jobs without retry history make the ratio a lower bound. They
	// include ambiguous submissions, which can leave a job that nobody read.
	ModelDecisions        int      `json:"model_decisions"`
	DecisionsPerSuccess   *float64 `json:"model_decisions_per_success"`
	NoDecisionHistoryJobs int      `json:"jobs_without_decision_history"`

	// Every named job is in one of these. WaitedUndrivenJobs reached the
	// browser queue or awaiting_human, but no drive is recorded.
	DrivenJobs         int `json:"driven_jobs"`
	WaitedUndrivenJobs int `json:"waited_undriven_jobs"`
	NoBrowserJobs      int `json:"no_browser_required_jobs"`
	BrowserUnknownJobs int `json:"browser_unknown_jobs"`
}

// The ranks order evidence: when rows disagree, the highest one is counted.
const (
	deliveryAttendanceUnknown = iota
	deliveryHelped
	deliveryImportUnknown
	deliveryUnconfirmed
	deliveryZotero
)

const (
	acceptNotAudited = iota
	acceptInconclusive
	acceptMatch
	acceptWrong
)

const (
	browserUnknown = iota
	browserNotRequired
	browserUndriven
	browserDriven
)

// Summarize computes the outcome summary of rows in any order.
func Summarize(rows []Result) OutcomeSummary {
	var s OutcomeSummary
	successor := corrections(rows)
	replacement := map[string]bool{}
	for _, next := range successor {
		replacement[next.CorrectedJobID] = true
	}
	delivered, accepted, browser := map[string]int{}, map[string]int{}, map[string]int{}
	measured, actions := map[string]bool{}, map[jobLabel]int{}
	workOf, complete := map[string]string{}, map[string]bool{}
	elapsed, timedOut := map[string]int64{}, map[string]bool{}
	decisions, history := map[string]int{}, map[string]bool{}
	for i := range rows {
		r := &rows[i]
		work, jobID := acquiredID(r, strongID(r.Request)), r.measuredJobID()
		if next := successor[jobID]; next != nil {
			jobID = next.CorrectedJobID
			work = acquiredID(next, work)
		}
		named := jobID != ""
		if !named {
			jobID = fmt.Sprintf("\x00row %d", i)
		}

		// A corrected job has two histories, and only the row that followed the
		// correction joins them.
		joined := r.CorrectedJobID != "" || !replacement[jobID]
		known, whole := r.Measurement.evidence()

		if work != "" && freshMatch(*r) {
			rank := deliveryRank(r)
			if !joined && rank > deliveryHelped {
				rank = deliveryAttendanceUnknown
			}
			raise(delivered, work, rank)
		}
		if r.Outcome.ready() || r.LateCompletion {
			raise(accepted, jobID, acceptRank(r))
		}
		// A lost submit reply can leave a running job without a name.
		if work != "" && (named || r.Outcome == SubmitAmbiguous) {
			workOf[jobID] = work
			if whole && joined {
				complete[jobID] = true
			}
			var usage modelSummary
			usage.add(r)
			decisions[jobID] = max(decisions[jobID], usage.Decisions)
			if joined && r.EarlierUsage != nil && (r.CorrectedJobID == "" || r.PredecessorUsage != nil) {
				history[jobID] = true
			}
		}
		if work != "" && known {
			measured[work] = true
			for label, n := range r.Measurement.Actions {
				if knownAction(label) && n > 0 {
					at := jobLabel{jobID, label}
					actions[at] = max(actions[at], n)
				}
			}
		}
		if !named {
			continue
		}
		raise(browser, jobID, browserRank(r))
		// An interrupted run leaves zero, which is not an elapsed time. The
		// stop rule, not the work, decided when a withheld work ended.
		if r.Outcome != Withheld && r.Outcome != SubmitFailed && r.Outcome != SubmitAmbiguous && (r.Outcome != TimedOut || r.ElapsedSeconds > 0) {
			elapsed[jobID] = max(elapsed[jobID], r.ElapsedSeconds)
			if r.Outcome == TimedOut {
				timedOut[jobID] = true
			}
		}
	}

	s.FreshAuditedWorks = len(delivered)
	for _, rank := range delivered {
		switch rank {
		case deliveryHelped:
			s.HelpedWorks++
		case deliveryAttendanceUnknown:
			s.AttendanceUnknownWorks++
		case deliveryImportUnknown:
			s.ZoteroUnknownWorks++
		case deliveryUnconfirmed:
			s.ZoteroUnconfirmedWorks++
		case deliveryZotero:
			s.ZoteroDeliveredWorks++
		}
	}
	s.UnattendedWorks = s.ZoteroUnknownWorks + s.ZoteroUnconfirmedWorks + s.ZoteroDeliveredWorks
	for _, rank := range accepted {
		switch rank {
		case acceptWrong:
			s.WrongAcceptJobs++
		case acceptInconclusive:
			s.InconclusiveAuditJobs++
		case acceptNotAudited:
			s.NotAuditedJobs++
		}
	}
	s.MeasuredWorks = len(measured)
	partial := map[string]bool{}
	for jobID, work := range workOf {
		if measured[work] && !complete[jobID] {
			partial[work] = true
		}
	}
	s.PartialWorks = len(partial)
	for _, n := range actions {
		s.WorkActions += n
	}
	s.ActionsPerWork = ratio(s.WorkActions, s.MeasuredWorks)
	s.ElapsedJobs, s.TimedOutJobs = len(elapsed), len(timedOut)
	if len(elapsed) > 0 {
		times := make([]int64, 0, len(elapsed))
		for _, seconds := range elapsed {
			times = append(times, seconds)
		}
		p50, p95 := percentiles(times)
		s.P50Seconds, s.P95Seconds = &p50, &p95
	}
	for _, n := range decisions {
		s.ModelDecisions += n
	}
	s.DecisionsPerSuccess = ratio(s.ModelDecisions, s.FreshAuditedWorks)
	s.NoDecisionHistoryJobs = len(decisions) - len(history)
	for _, rank := range browser {
		switch rank {
		case browserDriven:
			s.DrivenJobs++
		case browserUndriven:
			s.WaitedUndrivenJobs++
		case browserNotRequired:
			s.NoBrowserJobs++
		default:
			s.BrowserUnknownJobs++
		}
	}
	return s
}

// evidence reports whether m holds any usable value, and whether it is the
// complete history of a job. Every complete history enters a stage, so one
// without a stage is incomplete whatever its flag says.
func (m *Measurement) evidence() (known, complete bool) {
	if m == nil {
		return false, false
	}
	complete = !m.Partial
	for label, ms := range m.StageMS {
		if knownStage(label) && ms >= 0 {
			known = true
		} else {
			complete = false
		}
	}
	complete = complete && known
	for label, n := range m.Actions {
		if !knownAction(label) || n < 0 {
			complete = false
		} else if n > 0 {
			known = true
		}
	}
	return known, complete
}

func raise(ranks map[string]int, key string, rank int) {
	ranks[key] = max(ranks[key], rank)
}

func ratio(n, d int) *float64 {
	if d == 0 {
		return nil
	}
	return new(float64(n) / float64(d))
}

// percentiles sorts times, which must not be empty. Nearest rank keeps both
// values on observed whole seconds.
func percentiles(times []int64) (p50, p95 int64) {
	slices.Sort(times)
	n := len(times)
	return times[(n-1)/2], times[(95*n-1)/100]
}

// deliveryRank grades one fresh audited row. An action record alone is not
// help, because the daemon can open and settle one itself.
func deliveryRank(r *Result) int {
	if len(r.Interventions) != 0 || r.AuthReturns != 0 {
		return deliveryHelped
	}
	m := r.Measurement
	if m == nil {
		return deliveryAttendanceUnknown
	}
	for _, n := range m.Actions {
		if n > 0 {
			return deliveryHelped
		}
	}
	// A sign-in in an earlier attempt does not say who completed it.
	_, signIn := m.StageMS[stageSignIn]
	if _, complete := m.evidence(); signIn || !complete || !automaticWithoutIntervention(*r) {
		return deliveryAttendanceUnknown
	}
	if !r.importRequested() {
		return deliveryImportUnknown
	}
	if r.ZoteroReceipt {
		return deliveryZotero
	}
	switch r.ImportStatus {
	case "", "pending", "opt_out", "queued", "waiting", "skipped":
		return deliveryImportUnknown
	}
	return deliveryUnconfirmed
}

func acceptRank(r *Result) int {
	switch {
	case r.Verdict == VerdictWrongAccept || r.Audit != nil && r.Audit.Identity == AuditMismatch:
		return acceptWrong
	case r.Audit == nil:
		return acceptNotAudited
	case r.Audit.Bytes == AuditIntact && r.Audit.Identity == AuditMatch:
		return acceptMatch
	}
	return acceptInconclusive
}

func browserRank(r *Result) int {
	q, m := r.BrowserQueue, r.Measurement
	driven := q.DrivingAccepts > 0
	waited := r.Outcome == HumanBoundary ||
		q.Offers+q.Reoffers+q.QueuedAccepts+q.PermissionYields+q.QueueHolds+q.AuthPending > 0
	if m != nil {
		// The queue counters cover only the last attempt; the stages cover all.
		_, drive := m.StageMS[stageDriving]
		_, wait := m.StageMS[stageWaiting]
		driven, waited = driven || drive, waited || wait
	}
	_, complete := m.evidence()
	switch {
	case driven:
		return browserDriven
	case waited:
		return browserUndriven
	case complete:
		return browserNotRequired
	}
	return browserUnknown
}

// Render writes the summary as indented lines without a heading.
func (s OutcomeSummary) Render(w io.Writer) error {
	perUnit := func(v *float64, missing int) string {
		if v == nil {
			return "n/a"
		}
		if missing > 0 {
			return fmt.Sprintf("at least %.2f", *v)
		}
		return fmt.Sprintf("%.2f", *v)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "  fresh audited      %d works   unattended %d, helped %d, unknown %d; unattended means no recorded help\n",
		s.FreshAuditedWorks, s.UnattendedWorks, s.HelpedWorks, s.AttendanceUnknownWorks)
	fmt.Fprintf(&b, "  unattended Zotero  delivered %d, unconfirmed %d, unknown %d works   unknown means no import attempt is recorded\n",
		s.ZoteroDeliveredWorks, s.ZoteroUnconfirmedWorks, s.ZoteroUnknownWorks)
	fmt.Fprintf(&b, "  accepted PDFs      wrong %d, audit inconclusive %d, not audited %d jobs   inconclusive is not wrong\n",
		s.WrongAcceptJobs, s.InconclusiveAuditJobs, s.NotAuditedJobs)
	fmt.Fprintf(&b, "  actions per work   %s   %d in %d measured works, %d of them partial\n",
		perUnit(s.ActionsPerWork, s.PartialWorks), s.WorkActions, s.MeasuredWorks, s.PartialWorks)
	if s.ElapsedJobs > 0 {
		fmt.Fprintf(&b, "  elapsed seconds    p50=%d p95=%d in %d jobs   to the observed stop, any outcome; %d timed out\n",
			*s.P50Seconds, *s.P95Seconds, s.ElapsedJobs, s.TimedOutJobs)
	} else {
		b.WriteString("  elapsed seconds    n/a\n")
	}
	fmt.Fprintf(&b, "  model decisions    %s per fresh audited work   %d in all attempts, failed works included; no retry history for %d jobs\n",
		perUnit(s.DecisionsPerSuccess, s.NoDecisionHistoryJobs), s.ModelDecisions, s.NoDecisionHistoryJobs)
	fmt.Fprintf(&b, "  browser use        driven %d, waited without a drive %d, not required %d, unknown %d jobs   some waits are for a person\n",
		s.DrivenJobs, s.WaitedUndrivenJobs, s.NoBrowserJobs, s.BrowserUnknownJobs)
	_, err := io.WriteString(w, b.String())
	return err
}

// contradicted reports evidence that the accepted PDF is not the paper.
func contradicted(r *Result) bool {
	return r.Verdict == VerdictWrongAccept ||
		r.Audit != nil && (r.Audit.Identity == AuditMismatch || r.Audit.Bytes == AuditCorrupt)
}

// strongID canonicalizes the identifier that describeRequest printed. It keeps
// slash runs and arXiv versions, because each spelling names its own record.
// It returns "" for a title or an invalid identifier.
func strongID(request string) string {
	scheme, value, _ := strings.Cut(request, ":")
	switch scheme {
	case "doi":
		doi, err := workid.NormalizeDOI(value)
		if err != nil {
			return ""
		}
		if arxiv := workid.ArXivFromDOI(doi); arxiv != "" {
			return "arxiv:" + arxiv
		}
		return "doi:" + doi
	case "arxiv":
		if arxiv, err := workid.NormalizeArXiv(value); err == nil {
			return "arxiv:" + arxiv
		}
	case "pmid":
		if pmid, err := workid.NormalizePMID(value); err == nil {
			return "pmid:" + pmid
		}
	}
	return ""
}

// acquiredID names the work a PDF belongs to. A followed correction acquired
// the corrected DOI, not the requested one.
func acquiredID(r *Result, requested string) string {
	if r.CorrectedJobID != "" && r.CorrectedDOI != "" {
		return strongID("doi:" + r.CorrectedDOI)
	}
	return requested
}

type labelTotal struct {
	label string
	jobs  int
	sum   int64
}

func labelTotals(values map[jobLabel]int64) []labelTotal {
	at := map[string]int{}
	var out []labelTotal
	for key, value := range values {
		i, ok := at[key.label]
		if !ok {
			i = len(out)
			at[key.label] = i
			out = append(out, labelTotal{label: key.label})
		}
		out[i].jobs++
		out[i].sum += value
	}
	slices.SortFunc(out, func(a, b labelTotal) int { return cmp.Compare(a.label, b.label) })
	return out
}

// Render writes the metrics as indented lines without a heading.
func (m Metrics) Render(w io.Writer) error {
	var b strings.Builder
	fmt.Fprintf(&b, "  requested works    %d in %d rows   repeated rows %d, repeated jobs %d, no strong identifier %d\n",
		m.RequestedWorks, m.Rows, m.RepeatedRows, m.RepeatedJobRows, m.UnidentifiedRows)
	fmt.Fprintf(&b, "  verified works     %d   fresh and audited %d, cache only %d\n", m.VerifiedWorks, m.FreshAuditedWorks, m.CachedOnlyWorks)
	fmt.Fprintf(&b, "  exact PDFs         %d in %d verified rows   no audit match %d, no strong identifier %d\n",
		m.ExactPDFs, m.VerifiedRows, m.UnauditedRows, m.VerifiedUnidentifiedRows)
	fmt.Fprintf(&b, "  other ready rows   contradicted %d, unverified %d\n", m.ContradictedRows, m.UnverifiedReadyRows)
	fmt.Fprintf(&b, "  human boundaries   %d rows   a request for help, not proof that a person acted\n", m.HumanBoundaryRows)
	fmt.Fprintf(&b, "  measurements       %d of %d rows   partial %d, unknown %d\n", m.MeasuredRows, m.Rows, m.PartialRows, m.UnmeasuredRows)
	if m.MeasuredRows > 0 && len(m.Actions) == 0 {
		b.WriteString("  operator actions   none recorded in the measured rows\n")
	}
	for _, a := range m.Actions {
		fmt.Fprintf(&b, "  operator action    %s=%d in %d jobs\n", a.Action, a.Count, a.Jobs)
	}
	for _, s := range m.Stages {
		fmt.Fprintf(&b, "  stage time         %s=%dms in %d jobs\n", s.Stage, s.TotalMS, s.Jobs)
	}
	_, err := io.WriteString(w, b.String())
	return err
}
