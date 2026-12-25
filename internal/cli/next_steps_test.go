// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"papio/internal/api"
	"papio/internal/config"
	"papio/internal/errcat"
	"papio/internal/job"
	"papio/internal/work"
)

func unavailableDetail() api.JobDetailV3 {
	return api.JobDetailV3{
		Job: &api.JobRow{Row: job.Row{
			ID: "job_gone", State: job.StateUnavailable, TerminalReason: string(job.TerminalReasonNoEntitlement),
			UpdatedAt: "2026-12-01T00:00:00Z", Work: work.Work{Title: "Not found"},
		}},
	}
}

func nextStepsConfig() config.Config {
	cfg := config.Default()
	cfg.AccessMode = config.ModeDelegated
	cfg.Browser.DocumentDelivery = &config.DocumentDelivery{Kind: "illiad"}
	return cfg
}

func TestJobsGetNamesTheNextStepsForAnUnavailableJob(t *testing.T) {
	run := func(t *testing.T, args ...string) string {
		t.Helper()
		var out, errOut bytes.Buffer
		root := NewInProcessRoot(&out, &errOut, nextStepsConfig(), func(_ context.Context, _ string, _ any, result any) error {
			*result.(*api.JobDetailV3) = unavailableDetail()
			return nil
		})
		root.SetArgs(args)
		if err := root.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("%v: %v (%s)", args, err, errOut.String())
		}
		return out.String()
	}
	text := run(t, "jobs", "get", "job_gone")
	for _, want := range []string{"next steps:", "papio jobs supply-pdf job_gone <path-to-pdf>", "document delivery", "papio jobs retry job_gone", "2026-12-15"} {
		if !strings.Contains(text, want) {
			t.Errorf("jobs get output lacks %q:\n%s", want, text)
		}
	}

	var got struct {
		Job       job.Row           `json:"job"`
		NextSteps []errcat.NextStep `json:"next_steps"`
	}
	raw := run(t, "jobs", "get", "job_gone", "--json")
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("decoding %s: %v", raw, err)
	}
	var kinds []string
	for _, step := range got.NextSteps {
		kinds = append(kinds, step.Kind)
	}
	if want := []string{errcat.StepSupplyPDF, errcat.StepDocumentDelivery, errcat.StepWaitForRecheck}; got.Job.ID != "job_gone" || !slices.Equal(kinds, want) {
		t.Fatalf("job %q next_steps = %v, want job_gone %v", got.Job.ID, kinds, want)
	}
}

func TestStatusNamesTheNextStepsForAnUnavailableJob(t *testing.T) {
	row := unavailableDetail().Job.Row
	now := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	snapshot := buildStatusSnapshot([]job.Row{row}, map[string]api.JobDetail{row.ID: {}}, now, nextStepsConfig())
	if len(snapshot.Groups) != 1 || len(snapshot.Groups[0].Jobs) != 1 || len(snapshot.Groups[0].Jobs[0].NextSteps) != 3 {
		t.Fatalf("snapshot = %+v; want one job with three next steps", snapshot)
	}
	var out bytes.Buffer
	if err := renderStatusRefresh(&out, snapshot, false); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"papio jobs supply-pdf job_gone <path-to-pdf>", "document delivery"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("status output lacks %q:\n%s", want, out.String())
		}
	}
}
