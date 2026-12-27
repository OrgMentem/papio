// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Command live-cohort-compare compares private reports without contacting a daemon.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"papio/internal/livecohort"
)

func main() {
	baseline := flag.String("baseline", "", "earlier live-cohort JSON report")
	current := flag.String("current", "", "new live-cohort JSON report")
	flag.Parse()
	if flag.NArg() != 0 || *baseline == "" || *current == "" {
		flag.Usage()
		os.Exit(2)
	}
	var before, after livecohort.Report
	for _, input := range []struct {
		path   string
		report *livecohort.Report
	}{{*baseline, &before}, {*current, &after}} {
		b, err := os.ReadFile(input.path)
		if err == nil {
			err = json.Unmarshal(b, input.report)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", input.path, err)
			os.Exit(2)
		}
	}
	if err := compare(os.Stdout, before, after); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func index(r livecohort.Report) (map[string]livecohort.Result, error) {
	if len(r.Skipped) > 0 {
		return nil, fmt.Errorf("run %q skipped %q: %s; resolve skipped work before comparing", r.RunID, r.Skipped[0].Key, r.Skipped[0].Reason)
	}
	if r.RunID == "" || r.CohortID == "" || r.FinishedAt == "" || r.Measured == 0 || r.Measured != len(r.Results) || len(r.JournalFailures) != 0 {
		return nil, fmt.Errorf("run %q: incomplete report or journal failure; inspect the run and submission journal", r.RunID)
	}
	rows := make(map[string]livecohort.Result, r.Measured)
	for _, row := range r.Results {
		if _, exists := rows[row.Key]; exists || row.Key == "" || row.Request == "" || row.Expected == "" || row.Outcome == "" || row.Verdict == "" {
			return nil, fmt.Errorf("run %q: duplicate or incomplete work %q", r.RunID, row.Key)
		}
		rows[row.Key] = row
	}
	return rows, nil
}

func compare(w io.Writer, before, after livecohort.Report) error {
	old, err := index(before)
	if err != nil {
		return err
	}
	if _, err := index(after); err != nil {
		return err
	}
	if before.RunID == after.RunID || before.CohortID != after.CohortID || before.Resolver != after.Resolver || before.PerWorkBudget != after.PerWorkBudget || before.ParkSettle != after.ParkSettle || before.Measured != after.Measured {
		return errors.New("use distinct runs with the same cohort, resolver, work count, budget and park window")
	}
	for _, row := range after.Results {
		prev, ok := old[row.Key]
		if !ok || prev.Request != row.Request || prev.Expected != row.Expected || prev.AutoImport != row.AutoImport || prev.Resolver != "" && row.Resolver != "" && prev.Resolver != row.Resolver {
			return fmt.Errorf("work %q changed key, request, expectation, resolver or import policy", row.Key)
		}
	}
	fmt.Fprintf(w, "cohort=%q resolver=%q runs=%s -> %s measured=%d\n", after.CohortID, after.Resolver, before.RunID, after.RunID, after.Measured)
	alerts := 0
	for _, row := range after.Results {
		prev := old[row.Key]
		from, to := livecohort.Grade(prev), livecohort.Grade(row)
		var reasons []string
		if row.Verdict == livecohort.VerdictWrongAccept {
			reasons = append(reasons, "check accepted PDF against citation")
		}
		if !row.VerifiedFullText && (row.Outcome == livecohort.AutonomousReady || row.Outcome == livecohort.AssistedReady || row.LateCompletion) {
			reasons = append(reasons, "check PDF validation and digest")
		}
		if prev.VerifiedFullText && !row.VerifiedFullText {
			reasons = append(reasons, "lost verified PDF")
		} else if from == "fresh_autonomous_verified" && to != from && !row.Cached {
			reasons = append(reasons, "lost autonomous acquisition")
		}
		if prev.Delivered && !row.Delivered {
			reasons = append(reasons, "check filing receipts")
		}
		if row.Outcome == livecohort.IdentityReview && prev.Outcome != row.Outcome {
			reasons = append(reasons, "inspect identity evidence")
		}
		if row.Outcome == livecohort.SubmitAmbiguous || row.Outcome == livecohort.SubmitFailed || row.Outcome == livecohort.TimedOut || row.Outcome == livecohort.Failed || row.Outcome == livecohort.Cancelled {
			reasons = append(reasons, "inspect job and submission journal")
		} else if prev.Verdict == livecohort.VerdictMet && row.Verdict == livecohort.VerdictMissed && !row.VerifiedFullText {
			reasons = append(reasons, "expectation now missed")
		}
		if len(reasons) > 0 {
			alerts++
		}
		fmt.Fprintf(w, "%q %s -> %s %ds -> %ds job=%q outcome=%s stop=%q producer=%q basis=%q permission=%q verification=%q delivered=%t -> %t import=%q %q %s\n",
			row.Key, from, to, prev.ElapsedSeconds, row.ElapsedSeconds, row.JobID, row.Outcome, row.StopDetail, row.Producer, row.ProducerBasis, row.PermissionError, row.VerificationNote, prev.Delivered, row.Delivered, row.ImportStatus, row.ImportReason, strings.Join(reasons, "; "))
	}
	if alerts > 0 {
		return fmt.Errorf("%d work(s) need investigation", alerts)
	}
	return nil
}
