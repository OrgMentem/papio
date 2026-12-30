// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Command live-cohort measures papio's unattended acquisition behaviour
// against a cohort of real works, through the operator's running daemon.
// See dev/live-cohort.md for how to run it and how to read the report.
//
// It is the live counterpart to `papio bench`, which is hermetic. This one
// submits real jobs, spends real source budget, and reaches real providers.
// It never answers a human action and never drives the browser: a job parked
// on a person is a settled measurement here, recorded with the action kind
// that parked it.
//
// This is a measurement instrument, not a gate. It exits 0 once the run
// completes, even with wrong accepts, because a caller comparing two runs
// needs both to exit 0 for the comparison to happen at all. It exits 1 only
// when the run could not be taken: no cohort, no daemon, a malformed file.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"papio/internal/api"
	"papio/internal/bench"
	"papio/internal/browser"
	"papio/internal/budget"
	"papio/internal/config"
	"papio/internal/doctor"
	"papio/internal/ipc"
	"papio/internal/livecohort"
)

// socketCaller adapts ipc.Client to livecohort.Caller, minting a fresh
// request id per call the way the CLI's own wiring does.
type socketCaller struct {
	client  *ipc.Client
	timeout time.Duration
	seq     int
}

func (c *socketCaller) Call(ctx context.Context, method string, params, result any) error {
	c.seq++
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.client.Call(ctx, fmt.Sprintf("live-cohort-%d", c.seq), method, params, result)
}

func main() {
	cfg, cfgErr := config.Load("")
	if cfgErr != nil {
		// A measurement against an unparseable config would silently use
		// defaults for the data dir and socket, and so could measure a
		// different daemon than the operator runs.
		fmt.Fprintln(os.Stderr, "live-cohort: loading config:", cfgErr)
		os.Exit(1)
	}

	cohortPath := flag.String("cohort", "", "path to a papio-bench-cohort/1 document (required)")
	dataDir := flag.String("data-dir", cfg.DataDir, "papio data directory holding papio.sock and papio.db")
	budget := flag.Duration("budget", 5*time.Minute, "per-work settlement budget; a work still working at the budget is recorded as timed_out")
	poll := flag.Duration("poll", 2*time.Second, "interval between settlement checks")
	parkSettle := flag.Duration("park-settle", time.Minute, "how long a job seen in awaiting_human or needs_review must stay there before the run believes it; those states are not terminal and the daemon advances out of them")
	rpcTimeout := flag.Duration("rpc-timeout", 30*time.Second, "per-RPC timeout")
	force := flag.Bool("force", false, "submit even when the daemon already holds a live job for a work; without it such works are skipped and disclosed")
	var resolver string
	flag.Func("resolver", "named institutional OpenURL resolver profile (otherwise the daemon default)", func(name string) error {
		if name == "" || resolver != "" {
			return errors.New("specify one nonempty resolver name")
		}
		if _, ok := cfg.OpenURLBaseFor(name); !ok {
			return fmt.Errorf("unknown resolver %q", name)
		}
		resolver = name
		return nil
	})
	authenticated := flag.Bool("authenticated", false, "require recent sign-in evidence for -resolver before submitting; no imports or forced submissions")
	importKeys := make(map[string]bool)
	flag.Func("auto-import-key", "request a REAL Zotero import for this exact cohort work key only (repeat for each wanted paper; default none)", func(key string) error {
		if key == "" || importKeys[key] {
			return errors.New("specify each nonempty work key once")
		}
		importKeys[key] = true
		return nil
	})
	keep := flag.Bool("keep", false, "keep the jobs this run created; by default every created job that produced no artifact is cancelled")
	noStore := flag.Bool("no-store", false, "skip the read-only store read that fills the untried-candidate column; the safety lookup that names a submitted job stays on")
	journalPath := flag.String("journal", "", "durable record of the request ids this run submits, so a later run reconciles a lost submission instead of submitting the paper again; defaults to <data-dir>/live-cohort-journal.json")
	jsonOut := flag.Bool("json", false, "emit the report as indented JSON instead of the rendered text report")
	out := flag.String("out", "", "write the report to this path as well as stdout")
	flag.Parse()

	if flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "live-cohort: unexpected positional arguments")
		os.Exit(1)
	}
	if *cohortPath == "" {
		fmt.Fprintln(os.Stderr, "live-cohort: -cohort is required; see dev/live-cohort.md")
		os.Exit(1)
	}
	cohort, err := bench.LoadCohort(*cohortPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "live-cohort:", err)
		os.Exit(1)
	}

	if *rpcTimeout <= 0 || (*authenticated && (resolver == "" || *force || len(importKeys) > 0)) {
		fmt.Fprintln(os.Stderr, "live-cohort: require a positive RPC timeout; -authenticated requires -resolver and excludes -force and -auto-import-key")
		os.Exit(1)
	}

	if *journalPath == "" {
		*journalPath = filepath.Join(*dataDir, "live-cohort-journal.json")
	}
	socket := filepath.Join(*dataDir, "papio.sock")
	caller := &socketCaller{client: ipc.NewSocketClient(socket), timeout: *rpcTimeout}

	// Ctrl-C stops polling and still renders what was measured: a run
	// interrupted after twenty of thirty works still holds twenty real
	// results, and discarding them would make a long run all-or-nothing.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	opts := livecohort.Options{
		Cohort:         cohort,
		Caller:         caller,
		RunID:          livecohort.NewRunID(time.Now()),
		PerWorkBudget:  *budget,
		Poll:           *poll,
		ParkSettle:     *parkSettle,
		Force:          *force,
		Resolver:       resolver,
		AutoImportKeys: importKeys,
		Cleanup:        !*keep,
	}
	// The store and the journal are safety dependencies, not evidence. The
	// lookup names the job a lost submit response committed, and the
	// journal lets a later run find it instead of submitting the paper
	// again. Without either one this run could duplicate a real
	// acquisition, so they are wired before the run contacts the daemon at
	// all. -no-store only drops the untried-candidate column.
	closeSafety, err := wireSafety(&opts, *dataDir, *journalPath, *noStore)
	if err != nil {
		fmt.Fprintln(os.Stderr, "live-cohort:", err)
		fmt.Fprintln(os.Stderr, "live-cohort: refusing to run without the safety records that prevent duplicate submissions")
		os.Exit(1)
	}
	defer closeSafety()

	if err := probe(ctx, caller); err != nil {
		fmt.Fprintf(os.Stderr, "live-cohort: no daemon at %s: %v\n", socket, err)
		fmt.Fprintln(os.Stderr, "live-cohort: start it with `papio daemon status` (any ordinary command autostarts it), then re-run")
		os.Exit(1)
	}

	if err := checkProviderBudget(ctx, caller, os.Getenv("PAPIO_PROVIDER_BUDGET_DIR")); err != nil {
		fmt.Fprintln(os.Stderr, "live-cohort: no jobs submitted:", err)
		os.Exit(1)
	}

	var evidence, workerRevision string
	if *authenticated {
		evidence, err = signInEvidence(ctx, caller, resolver)
		if err != nil {
			fmt.Fprintln(os.Stderr, "live-cohort: authenticated run not started:", err)
			os.Exit(1)
		}
		workerRevision, err = checkExtensionRevision(ctx, caller, os.Getenv("PAPIO_EXTENSION_REVISION"))
		if err != nil {
			fmt.Fprintln(os.Stderr, "live-cohort: authenticated run not started:", err)
			os.Exit(1)
		}
		shown := workerRevision
		if shown == "" {
			shown = "not checked (release daemon and no PAPIO_EXTENSION_REVISION)"
		}
		fmt.Fprintln(os.Stderr, "live-cohort: extension revision:", shown)
	}

	fmt.Fprintf(os.Stderr, "live-cohort: %d work(s), budget %s each, cleanup %v — this submits REAL jobs to %s\n",
		len(cohort.Works), *budget, !*keep, socket)

	if len(importKeys) > 0 {
		fmt.Fprintf(os.Stderr, "live-cohort: requesting REAL Zotero imports for %d selected work(s); the daemon may retry after this run\n", len(importKeys))
	}
	report, runErr := livecohort.Run(ctx, opts)
	report.RPCTimeout = rpcTimeout.String()
	report.Authenticated = *authenticated
	report.AuthEvidence = evidence
	report.WorkerRevision = workerRevision
	os.Exit(finish(os.Stdout, os.Stderr, report, runErr, *jsonOut, *out))
}

func signInEvidence(ctx context.Context, caller livecohort.Caller, resolver string) (string, error) {
	var report doctor.Report
	if err := caller.Call(ctx, "doctor.unattended_v1", struct{}{}, &report); err != nil {
		return "", err
	}
	// Do not substitute a passing sibling library or depend on Zotero readiness.
	var evidence string
	for _, check := range report.Checks {
		switch check.Name {
		case "library (" + resolver + ")":
			if check.Status != doctor.Pass || check.Detail == "" || evidence != "" {
				return "", fmt.Errorf("cannot confirm active library sign-in: %s", check.Detail)
			}
			evidence = check.Detail
		case "delegation", "drive", "acquisition":
			if check.Status == doctor.Fail {
				return "", fmt.Errorf("%s: %s", check.Name, check.Detail)
			}
		}
	}
	if evidence == "" {
		return "", errors.New("no sign-in evidence for the requested resolver")
	}
	return evidence, nil
}

var (
	fullRevisionRE = regexp.MustCompile(`^[0-9a-f]{40}$`)
	devVersionRE   = regexp.MustCompile(`-dev\.([0-9a-f]{7,40})$`) // git abbreviates to 7 or more
)

// checkExtensionRevision confirms that the browser session holding the papio
// flow runs the extension source this run means to measure, and returns that
// revision. An unpacked extension keeps its manifest version across rebuilds,
// so only the worker's own build stamp shows that it reloaded.
//
// A development daemon must share the worker's commit. expected, when set, pins
// the full commit for any daemon. A release daemon without expected returns ""
// unchecked, because released extensions need not carry a stamp.
func checkExtensionRevision(ctx context.Context, caller livecohort.Caller, expected string) (string, error) {
	if expected != "" && !fullRevisionRE.MatchString(expected) {
		return "", errors.New("PAPIO_EXTENSION_REVISION must be a full 40-digit lowercase commit")
	}
	var status api.DaemonStatusResult
	err := caller.Call(ctx, "daemon.status_v1", struct{}{}, &status)
	var remote *ipc.RemoteError
	if errors.As(err, &remote) && remote.Code == "unknown_method" {
		// Daemons older than daemon.status_v1 report the version through ping.
		err = caller.Call(ctx, "ping", struct{}{}, &status)
	}
	if err != nil {
		return "", fmt.Errorf("cannot read the daemon version: %w", err)
	}
	if status.Version == "" {
		return "", errors.New("the daemon did not report its version")
	}
	daemonCommit := ""
	if strings.Contains(status.Version, "-dev") {
		match := devVersionRE.FindStringSubmatch(status.Version)
		if match == nil {
			return "", fmt.Errorf("development daemon %s does not name its commit; build it with `make dev-deploy`", status.Version)
		}
		daemonCommit = match[1]
	}
	if daemonCommit == "" && expected == "" {
		return "", nil
	}

	var list struct {
		Sessions     []browser.SessionSummary `json:"sessions"`
		DeniedHellos int                      `json:"denied_hellos"`
		Takeovers    int                      `json:"takeovers"`
	}
	if err := caller.Call(ctx, "browser.sessions_v3", struct{}{}, &list); err != nil {
		return "", fmt.Errorf("cannot read the extension revision: %w", err)
	}
	var holder *browser.SessionSummary
	for i := range list.Sessions {
		if !list.Sessions[i].Holder {
			continue
		}
		if holder != nil {
			return "", errors.New("the daemon reports more than one holder browser session")
		}
		holder = &list.Sessions[i]
	}
	if holder == nil {
		return "", errors.New("no browser session holds the papio flow")
	}
	revision := browser.WorkerRevision(holder.Features)
	switch {
	case revision == "":
		return "", fmt.Errorf("holder session %s reports no single build revision; rebuild and reload its extension", holder.ID)
	case strings.HasSuffix(revision, "_dirty"):
		return "", fmt.Errorf("holder session %s runs an extension built with uncommitted changes (%s)", holder.ID, revision)
	case daemonCommit != "" && !strings.HasPrefix(revision, daemonCommit):
		return "", fmt.Errorf("holder session %s runs extension %s, but the daemon is %s", holder.ID, revision, status.Version)
	case expected != "" && revision != expected:
		return "", fmt.Errorf("holder session %s runs extension %s, not the expected %s", holder.ID, revision, expected)
	}
	return revision, nil
}

// finish emits whatever the run measured even when the run reports an
// error, then names the error. A run that settled and cleaned up earlier
// works before a later journal intent failed still holds real measurements,
// and dropping them would repeat the invisible situation this instrument
// exists to prevent. It returns the process exit code: 0 for a complete
// run, 1 when the run — or the report of it — failed.
func finish(stdout, stderr io.Writer, report livecohort.Report, runErr error, asJSON bool, outPath string) int {
	rendered, err := render(report, asJSON)
	if err != nil {
		fmt.Fprintln(stderr, "live-cohort: rendering report:", err)
		if runErr != nil {
			fmt.Fprintln(stderr, "live-cohort:", runErr)
		}
		return 1
	}
	fmt.Fprint(stdout, rendered)
	if outPath != "" {
		if err := os.WriteFile(outPath, []byte(rendered), 0o600); err != nil {
			fmt.Fprintln(stderr, "live-cohort: writing report:", err)
			return 1
		}
		fmt.Fprintln(stderr, "live-cohort: report written to", outPath)
	}
	if runErr != nil {
		fmt.Fprintln(stderr, "live-cohort:", runErr)
		return 1
	}
	return 0
}

// wireSafety opens the two dependencies that keep a run from duplicating
// a real acquisition: the read-only store lookup, which names the job a
// lost submit response committed, and the journal, which lets a later
// run find it instead of submitting the paper again. Any failure is an
// error, because the run must stop before its first submission rather
// than measure without its safety records. noStore only drops the
// untried-candidate column, which is evidence, not safety.
// The caller owns closing the returned inspector.
func wireSafety(opts *livecohort.Options, dataDir, journalPath string, noStore bool) (func(), error) {
	inspector, err := livecohort.OpenStoreInspector(dataDir)
	if err != nil {
		return nil, fmt.Errorf("no read-only store: %w", err)
	}
	journal, err := livecohort.OpenFileJournal(journalPath)
	if err != nil {
		_ = inspector.Close()
		return nil, fmt.Errorf("no submission journal: %w", err)
	}
	opts.Lookup = inspector
	opts.Evidence = inspector
	if !noStore {
		opts.Inspector = inspector
	}
	opts.Journal = journal
	return func() { _ = inspector.Close() }, nil
}

// The launcher and the running daemon can have different environments.
// Check the daemon on the submission socket, not a separately resolved CLI.
func checkProviderBudget(ctx context.Context, caller livecohort.Caller, dir string) error {
	if dir == "" {
		return nil
	}
	want, err := budget.ProviderBudgetDigest(dir)
	if err != nil {
		return fmt.Errorf("checking shared provider budget: %w", err)
	}
	var status api.DaemonStatusResult
	if err := caller.Call(ctx, "daemon.status_v1", map[string]any{}, &status); err != nil {
		return fmt.Errorf("cannot confirm the daemon's shared provider budget: %w", err)
	}
	if !status.ProviderBudgetShared || status.ProviderBudgetDigest != want {
		return errors.New("start the daemon with the same PAPIO_PROVIDER_BUDGET_DIR as this run")
	}
	return nil
}

// probe fails fast when no daemon is listening, so a thirty-work run does
// not discover that on its first submission and report thirty submit
// failures as a measurement.
func probe(ctx context.Context, caller livecohort.Caller) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var result map[string]any
	err := caller.Call(ctx, "stats.get", map[string]any{}, &result)
	var remote *ipc.RemoteError
	if errors.As(err, &remote) {
		// The daemon answered. Whatever it disliked about the probe, it is up.
		return nil
	}
	return err
}

func render(report livecohort.Report, asJSON bool) (string, error) {
	if asJSON {
		data, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			return "", err
		}
		return string(data) + "\n", nil
	}
	var b strings.Builder
	if err := report.Render(&b); err != nil {
		return "", err
	}
	return b.String(), nil
}
