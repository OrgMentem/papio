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
	// One run can report a job before its correction and another after it.
	successor := map[string]string{}
	for i := range rows {
		if rows[i].JobID != "" && rows[i].CorrectedJobID != "" {
			successor[rows[i].JobID] = rows[i].CorrectedJobID
		}
	}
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
		if next := successor[jobID]; next != "" {
			jobID = next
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
