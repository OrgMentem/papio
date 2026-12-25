// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"papio/internal/api"
	"papio/internal/config"
	"papio/internal/job"
)

func TestJobsDiagnoseShowsTheQueuePlace(t *testing.T) {
	run := func(args ...string) string {
		t.Helper()
		var out, errOut bytes.Buffer
		root := NewInProcessRoot(&out, &errOut, config.Config{}, func(_ context.Context, method string, _ any, result any) error {
			if method != "jobs.diagnose_v3" {
				return errors.New("unexpected method: " + method)
			}
			var diagnosis api.JobDiagnosisV3
			diagnosis.JobID, diagnosis.State = "job_test", job.StateQueued
			diagnosis.Queue = &job.QueueStatus{Class: job.QueueBackground, Phase: job.QueuePhaseWaiting, AgeSeconds: 90}
			*result.(*api.JobDiagnosisV3) = diagnosis
			return nil
		})
		root.SetArgs(args)
		if err := root.ExecuteContext(context.Background()); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if got := run("jobs", "diagnose", "job_test"); !strings.Contains(got, "queue\tbackground, waiting 1m30s\n") {
		t.Fatalf("text output = %q", got)
	}
	var decoded struct {
		JobID string           `json:"job_id"`
		Queue *job.QueueStatus `json:"queue"`
	}
	raw := run("--json", "jobs", "diagnose", "job_test")
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.JobID != "job_test" || decoded.Queue == nil || decoded.Queue.Class != job.QueueBackground || decoded.Queue.AgeSeconds != 90 {
		t.Fatalf("json output = %s", raw)
	}
}

func TestStatusShowsOnlyClassesThatWait(t *testing.T) {
	var out bytes.Buffer
	classes := []job.QueueClassSummary{
		{Class: job.QueueInteractive, Running: 1},
		{Class: job.QueueNormal, Waiting: 2, OldestWaitSeconds: 5},
		{Class: job.QueueBackground, Waiting: 50, OldestWaitSeconds: 3600},
	}
	if err := renderStatusRefresh(&out, statusSnapshot{Queue: classes}, false); err != nil {
		t.Fatal(err)
	}
	if want := "Queue: waiting for a worker — 2 normal (oldest 5s), 50 background (oldest 1h0m0s)\n"; !strings.Contains(out.String(), want) {
		t.Fatalf("status = %q, want %q", out.String(), want)
	}
	out.Reset()
	if err := renderStatusRefresh(&out, statusSnapshot{Queue: classes[:1]}, false); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "Queue:") {
		t.Fatalf("an empty queue printed a line: %q", out.String())
	}
}
