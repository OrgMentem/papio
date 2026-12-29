// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"papio/internal/bench"
	"papio/internal/livecohort"
)

func TestReplayCommand(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, value any) string {
		t.Helper()
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	c := bench.Cohort{ID: "test", SchemaVersion: bench.CohortSchemaVersion}
	for _, k := range []string{"b", "a", "c"} {
		c.Works = append(c.Works, bench.Work{Key: k, Request: bench.Request{Title: k}, ExpectedClass: bench.AutonomousReady})
	}
	path := write("cohort", c)
	report := func(k, day string) string {
		s, err := livecohort.SelectPanel(c, nil, livecohort.PanelOptions{Keys: []string{k}})
		if err != nil {
			t.Fatal(err)
		}
		stamp := "2026-02-" + day + "T00:00:00Z"
		return write(k, livecohort.Report{CohortID: c.ID, PanelSHA256: s.PanelDigest, RunID: k, StartedAt: stamp, FinishedAt: stamp, Measured: 1, Results: []livecohort.Result{{Key: k, Request: k, JobID: "j" + k, Expected: bench.AutonomousReady, Outcome: livecohort.Failed, Verdict: livecohort.VerdictMissed, SpentUSD: 0.5}}})
	}
	a, b := report("a", "01"), report("b", "02")
	var buf bytes.Buffer
	if err := run([]string{"-cohort", path, "-resume", "-panel-only", b, a}, &buf); err != nil {
		t.Fatal(err)
	}
	panel, err := bench.DecodeCohort(&buf)
	if err != nil || len(panel.Works) != 1 || panel.Works[0].Key != "c" {
		t.Fatal(panel, err)
	}
	buf.Reset()
	if err := run([]string{"-cohort", path, "-outcome", "failed", b, a}, &buf); err != nil {
		t.Fatal(err)
	}
	var result struct {
		Keys    []string         `json:"selected_keys"`
		Preview livecohort.Usage `json:"historical_cost_preview"`
		livecohort.Replay
	}
	if err := json.Unmarshal(buf.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(result.Keys, []string{"b"}) || result.Preview.Spend != 0.5 || !slices.Equal(result.NeverSubmitted, []string{"c"}) || result.Timeline[0].RunID != "a" {
		t.Fatal(result)
	}
	for _, args := range [][]string{{"-resume", a}, {"-panel-only"}, {"-cohort", path, "-key", "unknown"}, {a, a}, {path}} {
		buf.Reset()
		if err := run(args, &buf); err == nil || buf.Len() != 0 {
			t.Fatalf("invalid %v: %v %s", args, err, buf.String())
		}
	}
}
