// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"papio/internal/api"
	"papio/internal/config"
	"papio/internal/ipc"
	"papio/internal/job"
	"papio/internal/syspause"
)

func runPauseCLI(t *testing.T, call func(method string, params, result any) error, args ...string) (stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	root := NewInProcessRoot(&out, &errOut, config.Config{}, func(_ context.Context, method string, params, result any) error {
		return call(method, params, result)
	})
	root.SetArgs(args)
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("papio %s: %v (%s)", strings.Join(args, " "), err, errOut.String())
	}
	return out.String(), errOut.String()
}

func TestPauseAndResumeCommands(t *testing.T) {
	call := func(method string, params, result any) error {
		switch method {
		case "system.pause":
			if got := params.(map[string]any)["reason"]; got != "travel" {
				t.Fatalf("reason = %v", got)
			}
			*result.(*syspause.State) = syspause.State{Paused: true, Reason: "travel", PausedAt: "2026-01-02T03:04:05Z"}
		case "system.resume":
			*result.(*syspause.State) = syspause.State{}
		default:
			t.Fatalf("unexpected method %q", method)
		}
		return nil
	}
	out, _ := runPauseCLI(t, call, "pause", "--reason", "travel")
	if want := "acquisition paused since 2026-01-02T03:04:05Z (travel); run papio resume to continue\n"; out != want {
		t.Fatalf("pause output = %q, want %q", out, want)
	}
	if out, _ = runPauseCLI(t, call, "resume"); out != "acquisition is running\n" {
		t.Fatalf("resume output = %q", out)
	}
}

// The pause is an optional addition to status: absent while acquisition runs,
// and an older daemon without the method changes nothing.
func TestStatusShowsThePauseOnlyWhilePaused(t *testing.T) {
	var pause func(result any) error
	call := func(method string, _, result any) error {
		switch method {
		case "system.status":
			return pause(result)
		case "jobs.list_v2":
			*result.(*api.JobsPage) = api.JobsPage{Jobs: []job.Row{}}
			return nil
		}
		return fmt.Errorf("not configured")
	}
	state := syspause.State{Paused: true, PausedAt: "2026-01-02T03:04:05Z"}
	pause = func(result any) error { *result.(*syspause.State) = state; return nil }
	if out, _ := runPauseCLI(t, call, "status"); !strings.Contains(out, "\nacquisition paused since 2026-01-02T03:04:05Z; run papio resume to continue\n") {
		t.Fatalf("status = %q", out)
	}
	out, _ := runPauseCLI(t, call, "--json", "status")
	var snapshot statusSnapshot
	if err := json.Unmarshal([]byte(out), &snapshot); err != nil || snapshot.Pause == nil || *snapshot.Pause != state {
		t.Fatalf("status --json = %q (%v)", out, err)
	}
	for name, answer := range map[string]func(any) error{
		"running":      func(any) error { return nil },
		"older daemon": func(any) error { return &ipc.RemoteError{Code: "unknown_method"} },
	} {
		pause = answer
		if out, _ := runPauseCLI(t, call, "--json", "status"); strings.Contains(out, "pause") {
			t.Fatalf("%s: status --json = %q", name, out)
		}
	}
}

func TestAcquireWaitSaysWhyAPausedJobDoesNotMove(t *testing.T) {
	_, stderr := runPauseCLI(t, func(method string, _, result any) error {
		switch method {
		case "acquire.submit_v3", "acquire.submit_v2":
			return json.Unmarshal([]byte(`{"job_id":"job_01"}`), result)
		case "system.status":
			*result.(*syspause.State) = syspause.State{Paused: true, PausedAt: "2026-01-02T03:04:05Z"}
		case "jobs.get_v2":
			*result.(*api.JobDetailV2) = api.JobDetailV2{Job: &api.JobRow{Row: job.Row{ID: "job_01", State: job.StateReady}}}
		default:
			t.Fatalf("unexpected method %q", method)
		}
		return nil
	}, "acquire", "--doi", "10.1000/example", "--wait")
	if !strings.Contains(stderr, "papio: job_01 stays queued: acquisition paused since") {
		t.Fatalf("stderr = %q", stderr)
	}
}
