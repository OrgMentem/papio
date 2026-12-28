// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package main

import (
	"fmt"
	"io"

	"papio/internal/livecohort"
)

type profileCounts struct {
	autonomous, assisted, institutional, cached int
}

func (c *profileCounts) observe(row livecohort.Result) (string, bool) {
	grade := livecohort.Grade(row)
	switch grade {
	case "fresh_autonomous_verified":
		c.autonomous++
	case "assisted_verified":
		c.assisted++
	case "cached_verified":
		c.cached++
		return grade, false
	default:
		return grade, false
	}
	if row.Institutional() {
		c.institutional++
	}
	return grade, true
}

func (c profileCounts) print(w io.Writer, label string) {
	fmt.Fprintf(w, "%s fresh_autonomous=%d fresh_assisted=%d institutional_evidence=%d supplier_unknown=%d cached_verified=%d\n",
		label, c.autonomous, c.assisted, c.institutional, c.autonomous+c.assisted, c.cached)
}

func profileCoverage(w io.Writer, old map[string]livecohort.Result, current []livecohort.Result) error {
	// Validate the whole panel before printing any apparent gains.
	for _, row := range current {
		prev, ok := old[row.Key]
		if !ok || prev.Request != row.Request || prev.Expected != row.Expected || prev.AutoImport != row.AutoImport {
			return fmt.Errorf("work %q changed key, request, expectation or import policy", row.Key)
		}
		for _, r := range []livecohort.Result{prev, row} {
			switch {
			case r.JobID == "":
				return fmt.Errorf("work %q has no job", r.Key)
			case r.Verdict == livecohort.VerdictWrongAccept:
				return fmt.Errorf("work %q: wrong accept", r.Key)
			case (isReady(r.Outcome) || r.LateCompletion) && !r.VerifiedFullText:
				return fmt.Errorf("work %q: unverified PDF", r.Key)
			}
			if problem := auditProblem(r); problem != "" {
				return fmt.Errorf("work %q: %s", r.Key, problem)
			}
		}
	}
	var first, second profileCounts
	var overlap, firstOnly, secondOnly, unresolved int
	for _, row := range current {
		prev := old[row.Key]
		a, left := first.observe(prev)
		b, right := second.observe(row)
		var group string
		switch {
		case left && right:
			group = "overlap"
			overlap++
		case left:
			group = "baseline_only"
			firstOnly++
		case right:
			group = "current_only"
			secondOnly++
		default:
			group = "unresolved"
			unresolved++
		}
		fmt.Fprintf(w, "%q %s baseline=%s current=%s institutional_evidence=%t/%t\n", row.Key, group, a, b, prev.Institutional(), row.Institutional())
	}
	first.print(w, "baseline")
	second.print(w, "current")
	fmt.Fprintf(w, "measured=%d union=%d overlap=%d baseline_only=%d current_only=%d unresolved=%d\n",
		len(current), len(current)-unresolved, overlap, firstOnly, secondOnly, unresolved)
	return nil
}
