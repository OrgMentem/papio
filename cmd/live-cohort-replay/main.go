// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Command live-cohort-replay reads local reports and plans panels without IPC.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"papio/internal/bench"
	"papio/internal/livecohort"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "live-cohort-replay:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("live-cohort-replay", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "Usage: live-cohort-replay [flags] [report.json ...]\nOffline only. Keep reports and panels private.")
		fs.PrintDefaults()
	}
	var opts livecohort.PanelOptions
	path := fs.String("cohort", "", "source cohort for panel validation, gap analysis and cost preview")
	citations := fs.String("citations", "", "add expected_citation from independent Crossref works JSON; print the panel with -cohort alone, or use the original panel with -reaudit-dir and one report")
	metricsOnly := fs.Bool("metrics-only", false, "describe each report and their union, even across cohorts; not a matched comparison, accepts no other flags")
	reauditDir := fs.String("reaudit-dir", "", "audit one report's retained PDFs again in this papio data directory and print only counts; requires -cohort with the report's panel, to which only expected_citation can be added")
	only := fs.Bool("panel-only", false, "emit only a selected cohort for later use; requires -cohort")
	fs.BoolVar(&opts.Resume, "resume", false, "exclude prior jobs and skips across supplied reports; requires -cohort")
	fs.IntVar(&opts.Limit, "limit", 0, "maximum panel size (zero selects all eligible works)")
	fs.IntVar(&opts.Offset, "offset", 0, "rotation offset in sorted eligible keys")
	outcome := fs.String("outcome", "", "select this exact outcome from the latest run")
	fs.Func("key", "select a work key (repeatable)", func(k string) error { opts.Keys = append(opts.Keys, k); return nil })
	if err := fs.Parse(args); err != nil {
		return err
	}
	var set []string
	fs.Visit(func(f *flag.Flag) { set = append(set, "-"+f.Name) })
	// An empty directory must not fall through to a mode that prints work keys.
	if slices.Contains(set, "-reaudit-dir") {
		validFlags := len(set) == 2 || (len(set) == 3 && *citations != "")
		if *reauditDir == "" || *path == "" || !validFlags || fs.NArg() != 1 {
			return errors.New("-reaudit-dir needs a data directory, -cohort and exactly one report; only -citations FILE is optional")
		}
		return reaudit(out, *reauditDir, *path, *citations, fs.Arg(0))
	}
	if slices.Contains(set, "-citations") {
		if *citations == "" || *path == "" || len(set) != 2 || fs.NArg() != 0 {
			return errors.New("-citations needs a Crossref file and -cohort, without reports or other flags")
		}
		return citePanel(out, *path, *citations)
	}
	if *metricsOnly {
		extra := slices.DeleteFunc(set, func(name string) bool { return name == "-metrics-only" })
		if len(extra) > 0 {
			return fmt.Errorf("-metrics-only cannot be combined with %s", strings.Join(extra, ", "))
		}
		if fs.NArg() == 0 {
			return errors.New("-metrics-only needs at least one report")
		}
		runs, err := readRuns(fs.Args())
		if err != nil {
			return err
		}
		return describe(out, runs)
	}
	opts.Outcome = livecohort.Outcome(*outcome)
	var source *bench.Cohort
	if *path != "" {
		c, err := bench.LoadCohort(*path)
		if err != nil {
			return err
		}
		source = &c
	} else if fs.NArg() == 0 || *only || opts.Resume || opts.Limit != 0 || opts.Offset != 0 || len(opts.Keys) > 0 || opts.Outcome != "" {
		return errors.New("supply reports or -cohort; panel flags require -cohort")
	}
	runs, err := readRuns(fs.Args())
	if err != nil {
		return err
	}
	replay, err := livecohort.ReplayHistory(runs, source)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	if source == nil {
		return enc.Encode(replay)
	}
	var prior *livecohort.Report
	if n := len(runs); n > 0 {
		prior = &runs[n-1].Report
		if opts.Resume {
			for _, h := range runs[:n-1] {
				opts.Earlier = append(opts.Earlier, h.Report)
			}
		}
	}
	selection, err := livecohort.SelectPanel(*source, prior, opts)
	if err != nil {
		return err
	}
	if *only {
		return enc.Encode(selection.Cohort)
	}
	keys := make([]string, len(selection.Cohort.Works))
	for i, w := range selection.Cohort.Works {
		keys[i] = w.Key
	}
	return enc.Encode(struct {
		livecohort.Replay
		Keys     []string         `json:"selected_keys"`
		Digest   string           `json:"panel_sha256"`
		Eligible int              `json:"eligible"`
		Excluded int              `json:"excluded"`
		Next     int              `json:"next_offset"`
		Preview  livecohort.Usage `json:"historical_cost_preview"`
	}{replay, keys, selection.PanelDigest, selection.Eligible, selection.Excluded, selection.NextOffset, replay.Preview(selection.Cohort)})
}

func readRuns(files []string) ([]livecohort.HistoricalRun, error) {
	runs := make([]livecohort.HistoricalRun, 0, len(files))
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		h, err := livecohort.DecodeHistory(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		runs = append(runs, h)
	}
	return runs, nil
}

type auditChange struct {
	BeforeBytes    livecohort.AuditBytes    `json:"before_bytes"`
	BeforeIdentity livecohort.AuditIdentity `json:"before_identity"`
	AfterBytes     livecohort.AuditBytes    `json:"after_bytes"`
	AfterIdentity  livecohort.AuditIdentity `json:"after_identity"`
}

type auditCount struct {
	auditChange
	Count int `json:"count"`
}

// reaudit judges a past report's retained PDFs again. It changes neither the
// report nor its grades. Its output and errors name no work, file or run:
// evidence lines and the loaders' own errors would.
func reaudit(out io.Writer, dataDir, cohortPath, citationPath, reportPath string) error {
	source, err := bench.LoadCohort(cohortPath)
	if err != nil {
		return errors.New("reaudit: the cohort is unreadable or invalid")
	}
	runs, err := readRuns([]string{reportPath})
	if err != nil {
		return errors.New("reaudit: the report is unreadable or invalid")
	}
	report := runs[0].Report

	// Only the pre-enriched panel mode can fall back to a citation-free digest.
	// With a separate bibliography, bind every original field before the join.
	original := source
	if livecohort.ValidatePanel(source, report) != nil {
		mismatch := errors.New("reaudit: the cohort does not match the report's panel digest")
		if citationPath != "" {
			return mismatch
		}
		original.Works = slices.Clone(source.Works)
		for i := range original.Works {
			original.Works[i].ExpectedCitation = nil
		}
		if livecohort.ValidatePanel(original, report) != nil {
			return mismatch
		}
	}
	if citationPath != "" {
		source.Works = slices.Clone(original.Works)
		if err := addCitations(&source, citationPath); err != nil {
			return errors.New("reaudit: cannot add citations from the Crossref file")
		}
	}

	inspector, err := livecohort.OpenStoreInspector(dataDir)
	if err != nil {
		return errors.New("reaudit: the data directory has no readable papio store")
	}
	defer inspector.Close()

	works := make(map[string]int, len(source.Works))
	for i := range source.Works {
		works[source.Works[i].Key] = i
	}
	result := struct {
		Measured       int          `json:"measured"`
		WithoutPDF     int          `json:"without_retained_pdf"`
		Audited        int          `json:"audited"`
		AddedCitations int          `json:"audited_with_added_citation"`
		Audits         []auditCount `json:"audits"`
	}{Measured: len(report.Results), Audits: []auditCount{}}
	counts := map[auditChange]int{}
	for _, r := range report.Results {
		if r.ArtifactSHA256 == "" {
			result.WithoutPDF++
			continue
		}
		i := works[r.Key]
		work := &source.Works[i]
		result.Audited++
		if work.ExpectedCitation != original.Works[i].ExpectedCitation {
			result.AddedCitations++
		}
		change := auditChange{BeforeBytes: "not_audited", BeforeIdentity: "not_audited"}
		if r.Audit != nil {
			change.BeforeBytes, change.BeforeIdentity = knownAudit(*r.Audit)
		}
		after := inspector.AuditRetained(context.Background(), r.ArtifactSHA256, work.Citation())
		change.AfterBytes, change.AfterIdentity = after.Bytes, after.Identity
		counts[change]++
	}
	for change, n := range counts {
		result.Audits = append(result.Audits, auditCount{change, n})
	}
	slices.SortFunc(result.Audits, func(a, b auditCount) int {
		return cmp.Or(
			cmp.Compare(a.BeforeBytes, b.BeforeBytes), cmp.Compare(a.BeforeIdentity, b.BeforeIdentity),
			cmp.Compare(a.AfterBytes, b.AfterBytes), cmp.Compare(a.AfterIdentity, b.AfterIdentity),
		)
	})
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(result)
}

// knownAudit keeps free text in a report's audit fields out of the output.
func knownAudit(a livecohort.PDFAudit) (livecohort.AuditBytes, livecohort.AuditIdentity) {
	switch a.Bytes {
	case livecohort.AuditIntact, livecohort.AuditCorrupt, livecohort.AuditUnreadable:
	default:
		a.Bytes = "unknown"
	}
	switch a.Identity {
	case livecohort.AuditMatch, livecohort.AuditMismatch, livecohort.AuditInconclusive:
	default:
		a.Identity = "unknown"
	}
	return a.Bytes, a.Identity
}

type arm struct {
	RunID           string             `json:"run_id"`
	CohortID        string             `json:"cohort_id"`
	Skipped         int                `json:"skipped"`
	JournalFailures int                `json:"journal_failures"`
	Metrics         livecohort.Metrics `json:"metrics"`
}

// describe never pairs rows by key: keys are local to a cohort. A run, request
// or job that appears twice is one observation, so its reuse is an error.
func describe(out io.Writer, runs []livecohort.HistoricalRun) error {
	result := struct {
		Matched  bool               `json:"matched_comparison"`
		Arms     []arm              `json:"arms"`
		Combined livecohort.Metrics `json:"combined"`
	}{}
	seenRuns, requests, jobs := map[string]bool{}, map[string]bool{}, map[string]bool{}
	claim := func(seen map[string]bool, kind, id, runID string) error {
		if strings.TrimSpace(id) != id {
			return fmt.Errorf("run %q: invalid %s %q", runID, kind, id)
		}
		if seen[id] {
			return fmt.Errorf("run %q: reused %s %q; supply independent runs", runID, kind, id)
		}
		if id != "" {
			seen[id] = true
		}
		return nil
	}
	var rows []livecohort.Result
	for _, h := range runs {
		if err := claim(seenRuns, "run", h.RunID, h.RunID); err != nil {
			return err
		}
		for _, r := range h.Results {
			if err := errors.Join(
				claim(requests, "request", r.RequestID, h.RunID),
				claim(jobs, "job", r.JobID, h.RunID),
				claim(jobs, "job", r.CorrectedJobID, h.RunID),
			); err != nil {
				return err
			}
		}
		rows = append(rows, h.Results...)
		result.Arms = append(result.Arms, arm{h.RunID, h.CohortID, len(h.Skipped), len(h.JournalFailures), livecohort.Measure(h.Results)})
	}
	result.Combined = livecohort.Measure(rows)
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(result)
}
