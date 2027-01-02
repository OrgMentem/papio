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
	"slices"
	"strings"
	"time"

	"papio/internal/bench"
	"papio/internal/livecohort"
)

func main() {
	baseline := flag.String("baseline", "", "earlier live-cohort JSON report")
	current := flag.String("current", "", "new live-cohort JSON report")
	cohortPath := flag.String("cohort", "", "also verify both complete reports against this papio-bench-cohort/1 file")
	pairedProfiles := flag.Bool("paired-profiles", false, "compare fresh coverage across two distinct authenticated resolver profiles")
	flag.Parse()
	if flag.NArg() != 0 || *baseline == "" || *current == "" {
		flag.Usage()
		os.Exit(2)
	}
	var cohort *bench.Cohort
	if *cohortPath != "" {
		c, err := bench.LoadCohort(*cohortPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		cohort = &c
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
	if err := compareReports(os.Stdout, before, after, *pairedProfiles, cohort); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// Both ID sets span the two runs. A second job for the same submission
// does not establish a second independent observation.
func index(r livecohort.Report, jobs, requests map[string]bool) (map[string]livecohort.Result, error) {
	if len(r.Skipped) > 0 {
		return nil, fmt.Errorf("run %q skipped %q: %s; resolve skipped work before comparing", r.RunID, r.Skipped[0].Key, r.Skipped[0].Reason)
	}
	if strings.TrimSpace(r.RunID) == "" || strings.TrimSpace(r.CohortID) == "" || r.Measured == 0 || r.Measured != len(r.Results) || len(r.JournalFailures) != 0 {
		return nil, fmt.Errorf("run %q: incomplete report or journal failure; inspect the run and submission journal", r.RunID)
	}
	started, startErr := time.Parse(time.RFC3339, r.StartedAt)
	finished, finishErr := time.Parse(time.RFC3339, r.FinishedAt)
	if startErr != nil || finishErr != nil || finished.Before(started) {
		return nil, fmt.Errorf("run %q: invalid start or finish time", r.RunID)
	}
	if !isSHA256(r.PanelSHA256) {
		return nil, fmt.Errorf("run %q: missing or invalid panel_sha256; take a new report", r.RunID)
	}
	for _, setting := range []struct{ name, value string }{
		{"per_work_budget", r.PerWorkBudget}, {"park_settle", r.ParkSettle}, {"poll", r.Poll}, {"rpc_timeout", r.RPCTimeout},
	} {
		if d, err := time.ParseDuration(setting.value); err != nil || d <= 0 {
			return nil, fmt.Errorf("run %q: missing or invalid %s %q; take a new report", r.RunID, setting.name, setting.value)
		}
	}
	if r.Authenticated && (strings.TrimSpace(r.Resolver) == "" || strings.TrimSpace(r.AuthEvidence) == "") {
		return nil, fmt.Errorf("run %q: an authenticated report needs a named resolver and auth evidence", r.RunID)
	}
	if r.Authenticated && r.Force {
		return nil, fmt.Errorf("run %q: authenticated runs cannot force submissions", r.RunID)
	}
	budget, _ := time.ParseDuration(r.PerWorkBudget)
	rows := make(map[string]livecohort.Result, r.Measured)
	var autoImport, auditedImport bool
	for _, row := range r.Results {
		if _, exists := rows[row.Key]; exists {
			return nil, fmt.Errorf("run %q: duplicate work %q", r.RunID, row.Key)
		}
		if problem := rowProblem(row, r.Resolver, budget); problem != "" {
			return nil, fmt.Errorf("run %q: invalid work %q: %s", r.RunID, row.Key, problem)
		}
		if r.Authenticated && row.AutoImport {
			return nil, fmt.Errorf("run %q: authenticated work %q cannot request auto-import", r.RunID, row.Key)
		}
		autoImport = autoImport || row.AutoImport
		auditedImport = auditedImport || row.AuditedImport
		if auditedImport && (autoImport || r.Force) {
			return nil, fmt.Errorf("run %q: audited imports exclude auto-import and forced submissions", r.RunID)
		}
		if row.RequestID == "" || strings.TrimSpace(row.RequestID) != row.RequestID {
			return nil, fmt.Errorf("run %q: work %q has a missing or invalid request_id", r.RunID, row.Key)
		}
		if requests[row.RequestID] {
			return nil, fmt.Errorf("run %q: work %q reuses request_id %q", r.RunID, row.Key, row.RequestID)
		}
		requests[row.RequestID] = true
		for _, id := range []string{row.JobID, row.CorrectedJobID} {
			if id == "" {
				continue
			}
			if strings.TrimSpace(id) != id {
				return nil, fmt.Errorf("run %q: work %q has an invalid job ID", r.RunID, row.Key)
			}
			if jobs[id] {
				return nil, fmt.Errorf("run %q: work %q reuses measured job %q", r.RunID, row.Key, id)
			}
			jobs[id] = true
		}
		rows[row.Key] = row
	}
	return rows, nil
}

// rowProblem names the first contradiction that makes a row unusable. A bad
// result is not a contradiction; compare alerts on those.
func rowProblem(row livecohort.Result, resolver string, budget time.Duration) string {
	if strings.TrimSpace(row.Key) == "" || strings.TrimSpace(row.Request) == "" {
		return "missing key or request"
	}
	switch row.Expected {
	case bench.AutonomousReady, bench.ReadyAfterHumanBoundary, bench.HonestUnavailable, bench.IdentityReview:
	default:
		return fmt.Sprintf("unknown expectation %q", row.Expected)
	}
	submitted := true
	switch row.Outcome {
	case livecohort.AutonomousReady, livecohort.AssistedReady, livecohort.HumanBoundary, livecohort.IdentityReview,
		livecohort.Unavailable, livecohort.Failed, livecohort.Cancelled:
	case livecohort.TimedOut:
		// Interruption also records timed_out, but never a spent budget.
		if row.ElapsedSeconds < int64(budget.Seconds()) {
			return "the run stopped before the work used its budget"
		}
	case livecohort.Withheld:
		return "the stop rule cancelled the work before it settled"
	case livecohort.SubmitFailed, livecohort.SubmitAmbiguous:
		submitted = false
	default:
		return fmt.Sprintf("unknown outcome %q", row.Outcome)
	}
	accepted := isReady(row.Outcome) || row.LateCompletion
	switch {
	case submitted != (row.JobID != "") || submitted != row.CreatedByRun:
		return "job ownership conflicts with the outcome"
	case row.ElapsedSeconds < 0:
		return "negative elapsed time"
	case isReady(row.Outcome) && row.LateCompletion:
		return "ready work marked as a late completion"
	case row.ExpectedVerdict() != row.Verdict:
		return "verdict conflicts with the expectation and outcome"
	case row.VerifiedFullText && (!accepted || !isSHA256(row.ArtifactSHA256)):
		return "verified PDF without an accepted artifact digest"
	case row.Cached && (!accepted || row.ArtifactSHA256 == ""):
		return "cache hit without an accepted artifact"
	case row.Delivered != row.VerifiedDelivery():
		return "delivery conflicts with the PDF evidence and receipts"
	case resolver != "" && row.Resolver != resolver && (row.Resolver != "" || accepted):
		return fmt.Sprintf("job used resolver %q, not %q", row.Resolver, resolver)
	}
	return ""
}

func isReady(o livecohort.Outcome) bool {
	return o == livecohort.AutonomousReady || o == livecohort.AssistedReady
}

func isSHA256(s string) bool {
	return len(s) == 64 && strings.Trim(s, "0123456789abcdef") == ""
}

func auditProblem(r livecohort.Result) string {
	if !isReady(r.Outcome) && !r.LateCompletion {
		return ""
	}
	if r.Audit == nil {
		return "missing independent PDF audit"
	}
	if r.Audit.Bytes != livecohort.AuditIntact || r.Audit.Identity != livecohort.AuditMatch {
		return fmt.Sprintf("independent PDF audit bytes=%q identity=%q", r.Audit.Bytes, r.Audit.Identity)
	}
	return ""
}

func producerEvidence(row *livecohort.Result) string {
	var b strings.Builder
	fmt.Fprintf(&b, "producer=%q basis=%q", row.Producer, row.ProducerBasis)
	if row.ModelAdmission != "" {
		fmt.Fprintf(&b, " model_admission=%q", row.ModelAdmission)
	}
	if row.AdapterID != "" {
		fmt.Fprintf(&b, " adapter_id=%q", row.AdapterID)
	}
	if row.AdapterVersion != "" {
		fmt.Fprintf(&b, " adapter_version=%q", row.AdapterVersion)
	}
	// Older reports without intervention evidence cannot establish an empty list.
	if row.Interventions != nil {
		fmt.Fprintf(&b, " interventions=%q", row.Interventions)
	}
	return b.String()
}

// renderMetrics describes each run and their union. The caller must validate
// both reports first; these counts add no pass or fail condition.
func renderMetrics(w io.Writer, before, after []livecohort.Result) error {
	for _, arm := range []struct {
		name string
		rows []livecohort.Result
	}{{"baseline", before}, {"current", after}, {"combined", slices.Concat(before, after)}} {
		if _, err := fmt.Fprintf(w, "%s metrics:\n", arm.name); err != nil {
			return err
		}
		if err := livecohort.Measure(arm.rows).Render(w); err != nil {
			return err
		}
	}
	return nil
}

func sameWorkAndPolicy(a, b *livecohort.Result) bool {
	return a.Request == b.Request && a.Expected == b.Expected &&
		a.AutoImport == b.AutoImport && a.AuditedImport == b.AuditedImport
}

func compareReports(w io.Writer, before, after livecohort.Report, pairedProfiles bool, cohort *bench.Cohort) error {
	n := len(before.Results) + len(after.Results)
	jobs, requests := make(map[string]bool, n), make(map[string]bool, n)
	if before.RunID == after.RunID {
		return fmt.Errorf("both reports are run %q; use distinct runs", before.RunID)
	}
	old, err := index(before, jobs, requests)
	if err != nil {
		return err
	}
	if _, err := index(after, jobs, requests); err != nil {
		return err
	}
	if cohort != nil {
		for _, r := range []*livecohort.Report{&before, &after} {
			if len(cohort.Works) != len(r.Results) {
				return fmt.Errorf("run %q: measured %d of %d cohort works; compare complete panels", r.RunID, len(r.Results), len(cohort.Works))
			}
			if err := livecohort.ValidatePanel(*cohort, *r); err != nil {
				return fmt.Errorf("run %q: %w", r.RunID, err)
			}
		}
	}
	// index validated both timestamps.
	baselineEnd, _ := time.Parse(time.RFC3339, before.FinishedAt)
	currentStart, _ := time.Parse(time.RFC3339, after.StartedAt)
	if currentStart.Before(baselineEnd) {
		return errors.New("the baseline must finish before the current run starts; check the report order")
	}
	for _, setting := range []struct {
		name          string
		before, after any
	}{
		{"cohort", before.CohortID, after.CohortID},
		{"panel_sha256", before.PanelSHA256, after.PanelSHA256},
		{"work count", before.Measured, after.Measured},
		{"authenticated", before.Authenticated, after.Authenticated},
		{"force", before.Force, after.Force},
		{"per_work_budget", before.PerWorkBudget, after.PerWorkBudget},
		{"park_settle", before.ParkSettle, after.ParkSettle},
		{"poll", before.Poll, after.Poll},
		{"rpc_timeout", before.RPCTimeout, after.RPCTimeout},
	} {
		if setting.before != setting.after {
			return fmt.Errorf("%s changed from %v to %v; use runs with the same settings", setting.name, setting.before, setting.after)
		}
	}
	if pairedProfiles {
		if !after.Authenticated || strings.TrimSpace(before.Resolver) == strings.TrimSpace(after.Resolver) {
			return errors.New("paired profiles require distinct authenticated resolvers")
		}
		if err := profileCoverage(w, old, after.Results); err != nil {
			return err
		}
		return renderMetrics(w, before.Results, after.Results)
	}
	if before.Resolver != after.Resolver {
		return errors.New("resolver changed; use runs with the same settings")
	}
	if after.Authenticated && before.AuthEvidence != after.AuthEvidence {
		return errors.New("auth_evidence changed; use runs with the same library access")
	}
	paired := 0
	for _, row := range after.Results {
		prev, ok := old[row.Key]
		if !ok || !sameWorkAndPolicy(&prev, &row) || prev.Resolver != "" && row.Resolver != "" && prev.Resolver != row.Resolver {
			return fmt.Errorf("work %q changed key, request, expectation, resolver or import policy", row.Key)
		}
		if prev.JobID == "" {
			return fmt.Errorf("baseline work %q has no job (%s); take a complete baseline", row.Key, prev.Outcome)
		}
		if prev.Institutional() && row.Institutional() && auditProblem(prev) == "" && auditProblem(row) == "" {
			paired++
		}
	}
	fmt.Fprintf(w, "cohort=%q resolver=%q runs=%s -> %s measured=%d authenticated=%t paired_institutional=%d\n", after.CohortID, after.Resolver, before.RunID, after.RunID, after.Measured, after.Authenticated, paired)
	alerts := 0
	for _, row := range after.Results {
		prev := old[row.Key]
		from, to := livecohort.Grade(prev), livecohort.Grade(row)
		var reasons []string
		if problem := auditProblem(prev); problem != "" {
			reasons = append(reasons, "baseline: "+problem)
		}
		if problem := auditProblem(row); problem != "" {
			reasons = append(reasons, "current: "+problem)
		}
		if row.Verdict == livecohort.VerdictWrongAccept {
			reasons = append(reasons, "check accepted PDF against citation")
		}
		if !row.VerifiedFullText && (isReady(row.Outcome) || row.LateCompletion) {
			reasons = append(reasons, "check PDF validation and digest")
		}
		if prev.VerifiedFullText && !row.VerifiedFullText {
			reasons = append(reasons, "lost verified PDF")
		} else if from == "fresh_autonomous_verified" && to != from && (to != "cached_verified" || row.Outcome != livecohort.AutonomousReady) {
			// Only a cache hit without an action leaves fresh access unmeasured.
			reasons = append(reasons, "lost autonomous acquisition evidence")
		} else if prev.VerifiedFullText && isReady(prev.Outcome) && row.LateCompletion {
			reasons = append(reasons, "PDF arrived after the measured stop")
		}
		if after.Authenticated && prev.Institutional() && !row.Institutional() {
			reasons = append(reasons, "lost institutional browser evidence")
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
		if prev.VerifiedFullText && row.VerifiedFullText && (prev.Cached || row.Cached) {
			reasons = append(reasons, "note: cached PDF, fresh access not compared")
		}
		fmt.Fprintf(w, "%q %s -> %s %ds -> %ds job=%q outcome=%s stop=%q [%s] -> [%s] permission=%q verification=%q delivered=%t -> %t import=%q %q %s\n",
			row.Key, from, to, prev.ElapsedSeconds, row.ElapsedSeconds, row.JobID, row.Outcome, row.StopDetail,
			producerEvidence(&prev), producerEvidence(&row), row.PermissionError, row.VerificationNote,
			prev.Delivered, row.Delivered, row.ImportStatus, row.ImportReason, strings.Join(reasons, "; "))
	}
	var problems []error
	if err := renderMetrics(w, before.Results, after.Results); err != nil {
		problems = append(problems, err)
	}
	if alerts > 0 {
		problems = append(problems, fmt.Errorf("%d work(s) need investigation", alerts))
	}
	if after.Authenticated && paired == 0 {
		problems = append(problems, errors.New("inconclusive: no work has institutional browser evidence in both runs"))
	}
	return errors.Join(problems...)
}
