// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Command live-cohort-replay reads local reports and plans panels without IPC.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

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
	only := fs.Bool("panel-only", false, "emit only a selected cohort for later use; requires -cohort")
	fs.BoolVar(&opts.Resume, "resume", false, "exclude prior jobs and skips across supplied reports; requires -cohort")
	fs.IntVar(&opts.Limit, "limit", 0, "maximum panel size (zero selects all eligible works)")
	fs.IntVar(&opts.Offset, "offset", 0, "rotation offset in sorted eligible keys")
	outcome := fs.String("outcome", "", "select this exact outcome from the latest run")
	fs.Func("key", "select a work key (repeatable)", func(k string) error { opts.Keys = append(opts.Keys, k); return nil })
	if err := fs.Parse(args); err != nil {
		return err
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
	runs := make([]livecohort.HistoricalRun, 0, fs.NArg())
	for _, file := range fs.Args() {
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		h, err := livecohort.DecodeHistory(data)
		if err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		runs = append(runs, h)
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
