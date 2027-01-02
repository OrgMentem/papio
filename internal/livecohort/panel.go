// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package livecohort

import (
	"fmt"
	"slices"

	"papio/internal/bench"
)

// PanelOptions filters the source before rotating over eligible keys in lexical
// order. Zero Limit takes all eligible works. Resume considers the supplied
// reports only; it does not replace the live runner's submission journal.
type PanelOptions struct {
	Keys    []string
	Outcome Outcome
	Resume  bool
	Earlier []Report
	Limit   int
	Offset  int
}

// PanelSelection describes a single offline selection. NextOffset applies to
// the same eligible set; Excluded does not count works deferred by Limit.
type PanelSelection struct {
	Cohort      bench.Cohort `json:"cohort"`
	Eligible    int          `json:"eligible"`
	Excluded    int          `json:"excluded"`
	NextOffset  int          `json:"next_offset"`
	PanelDigest string       `json:"panel_sha256"`
}

// ValidatePanel binds every reported result and skip to a source work. A
// rotated panel may be a strict subset, but its digest must cover exactly the
// reported keys, including the full requests and judgement provenance.
func ValidatePanel(source bench.Cohort, prior Report) error {
	works, err := panelWorks(source)
	if err != nil {
		return err
	}
	_, err = panelRows(source.ID, works, &prior)
	return err
}

func panelWorks(source bench.Cohort) (map[string]*bench.Work, error) {
	if err := source.Validate(); err != nil {
		return nil, err
	}
	works := make(map[string]*bench.Work, len(source.Works))
	for i := range source.Works {
		works[source.Works[i].Key] = &source.Works[i]
	}
	return works, nil
}

// A nil result in the prior index denotes a skip, not an unobserved work.
func panelRows(id string, works map[string]*bench.Work, prior *Report) (map[string]*Result, error) {
	if prior == nil {
		return nil, nil
	}
	if id != prior.CohortID {
		return nil, fmt.Errorf("panel: cohort ID differs from report")
	}
	if prior.Measured != len(prior.Results) {
		return nil, fmt.Errorf("panel: measured count differs from result count")
	}
	n := len(prior.Results) + len(prior.Skipped)
	if n == 0 || n > len(works) {
		return nil, fmt.Errorf("panel: report size %d is outside the source cohort", n)
	}
	rows := make(map[string]*Result, n)
	members := make([]bench.Work, 0, n)
	add := func(key string, row *Result) error {
		work := works[key]
		if work == nil {
			return fmt.Errorf("panel: unknown report key %q", key)
		}
		if _, ok := rows[key]; ok {
			return fmt.Errorf("panel: duplicate report key %q", key)
		}
		if row != nil && (row.Expected != work.ExpectedClass || row.Request != describeRequest(work.Request)) {
			return fmt.Errorf("panel: report request or expectation differs for %q", key)
		}
		rows[key] = row
		members = append(members, *work)
		return nil
	}
	for i := range prior.Results {
		if err := add(prior.Results[i].Key, &prior.Results[i]); err != nil {
			return nil, err
		}
	}
	for _, skip := range prior.Skipped {
		if err := add(skip.Key, nil); err != nil {
			return nil, err
		}
	}
	if panelDigest(members) != prior.PanelSHA256 {
		return nil, fmt.Errorf("panel: report digest does not match the reported source works")
	}
	return rows, nil
}

// SelectPanel only constructs a cohort. It never contacts the daemon or reads
// a journal. Explicit keys, prior outcome and resume filters intersect.
func SelectPanel(source bench.Cohort, prior *Report, opts PanelOptions) (PanelSelection, error) {
	if opts.Limit < 0 || opts.Offset < 0 {
		return PanelSelection{}, fmt.Errorf("panel: limit and offset must be nonnegative")
	}
	if prior == nil && (opts.Resume || opts.Outcome != "") {
		return PanelSelection{}, fmt.Errorf("panel: resume and outcome selection require a prior report")
	}
	if len(opts.Earlier) > 0 && !opts.Resume {
		return PanelSelection{}, fmt.Errorf("panel: earlier reports require resume")
	}
	works, err := panelWorks(source)
	if err != nil {
		return PanelSelection{}, err
	}
	rows, err := panelRows(source.ID, works, prior)
	if err != nil {
		return PanelSelection{}, err
	}
	// Preserve the latest report for outcome targeting. An earlier submission
	// still excludes a key even if the latest run cancelled before submission.
	var earlier map[string]bool
	if len(opts.Earlier) > 0 {
		earlier = make(map[string]bool)
		for i := range opts.Earlier {
			history, err := panelRows(source.ID, works, &opts.Earlier[i])
			if err != nil {
				return PanelSelection{}, fmt.Errorf("earlier report %d: %w", i+1, err)
			}
			for key, row := range history {
				if !cancelledBeforeSubmit(row) {
					earlier[key] = true
				}
			}
		}
	}
	keys := make([]string, 0, len(works))
	if len(opts.Keys) > 0 {
		for _, key := range opts.Keys {
			if works[key] == nil {
				return PanelSelection{}, fmt.Errorf("panel: unknown target key %q", key)
			}
		}
		keys = append(keys, opts.Keys...)
	} else {
		for key := range works {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	eligible := keys[:0]
	for i, key := range keys {
		if i > 0 && key == keys[i-1] {
			return PanelSelection{}, fmt.Errorf("panel: duplicate target key %q", key)
		}
		row, seen := rows[key]
		if opts.Outcome != "" && (row == nil || row.Outcome != opts.Outcome) {
			continue
		}
		if opts.Resume && (earlier[key] || (seen && !cancelledBeforeSubmit(row))) {
			continue
		}
		eligible = append(eligible, key)
	}
	n := len(eligible)
	if n == 0 {
		return PanelSelection{}, fmt.Errorf("panel: no eligible works")
	}
	count := opts.Limit
	if count == 0 || count > n {
		count = n
	}
	start := opts.Offset % n
	panel := source
	panel.Works = make([]bench.Work, count)
	for i := range panel.Works {
		panel.Works[i] = *works[eligible[(start+i)%n]]
	}
	return PanelSelection{
		Cohort: panel, Eligible: n, Excluded: len(works) - n,
		NextOffset: (start + count) % n, PanelDigest: panelDigest(panel.Works),
	}, nil
}

// A missing job ID alone does not rule out a lost submit response.
func cancelledBeforeSubmit(row *Result) bool {
	return row != nil && !row.CreatedByRun && row.JobID == "" && row.CorrectedJobID == "" &&
		(row.Outcome == Withheld ||
			row.Outcome == TimedOut && row.StopDetail == "run cancelled before this work was submitted")
}
