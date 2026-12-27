// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"papio/internal/api"
	"papio/internal/config"
	"papio/internal/ipc"
)

// runBulkCommand runs one command against a daemon that answers jobs.bulk_v1
// with page, and returns the parameters it received.
func runBulkCommand(t *testing.T, page api.BulkPage, args ...string) (string, *api.BulkParams, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	var sent *api.BulkParams
	root := NewInProcessRoot(&out, &errOut, config.Config{}, func(_ context.Context, method string, params, result any) error {
		if method != "jobs.bulk_v1" {
			t.Fatalf("method = %q, want jobs.bulk_v1", method)
		}
		got := params.(api.BulkParams)
		sent = &got
		*result.(*api.BulkPage) = page
		return nil
	})
	root.SetArgs(args)
	err := root.Execute()
	return out.String(), sent, err
}

func TestBulkJobCommandsSendTheirFilter(t *testing.T) {
	_, sent, err := runBulkCommand(t, api.BulkPage{}, "jobs", "retry", "--reason", "no_route",
		"--provider", "a.example", "--since", "7d", "--consumer", "reader", "--state", "failed", "--limit", "5", "--dry-run")
	if err != nil {
		t.Fatal(err)
	}
	want := api.BulkParams{Op: "retry", Limit: 5, DryRun: true, Filter: api.BulkFilter{
		State: "failed", Reason: "no_route", Provider: "a.example", Since: "7d", Consumer: "reader",
	}}
	if !reflect.DeepEqual(*sent, want) {
		t.Fatalf("params = %+v, want %+v", *sent, want)
	}
	for _, args := range [][]string{
		{"jobs", "cancel", "--provider", "a.example"},
		{"jobs", "redrive", "--provider", "a.example"},
	} {
		if _, sent, err := runBulkCommand(t, api.BulkPage{}, args...); err != nil || sent == nil || sent.Op != args[1] {
			t.Fatalf("%v: sent %+v, err %v", args, sent, err)
		}
	}
}

func TestBulkCommandsScopeToLabelWithoutAnUnfilteredFallback(t *testing.T) {
	for _, op := range []string{"retry", "cancel", "redrive"} {
		var out, errOut bytes.Buffer
		var called bool
		root := NewInProcessRoot(&out, &errOut, config.Config{}, func(_ context.Context, method string, params, result any) error {
			p, ok := params.(api.LabeledBulkParams)
			if !ok || method != "jobs.bulk_by_label_v1" || p.Op != op || p.Label != "March" || !p.DryRun {
				t.Fatalf("unsafe selection on %s: %+v", method, params)
			}
			called = true
			return nil
		})
		root.SetArgs([]string{"jobs", op, "--label", "March", "--dry-run"})
		if err := root.Execute(); err != nil || !called {
			t.Fatalf("%s by label: %v: %s", op, err, errOut.String())
		}
	}
}

func TestBulkJobCommandsRefuseAmbiguousUse(t *testing.T) {
	for _, args := range [][]string{
		{"jobs", "retry"},
		{"jobs", "retry", "--dry-run"},
		{"jobs", "retry", "--label", " ", "--provider", "example.org"},
		{"jobs", "cancel", "--label", "weekly", "--confirm", "approval_1"},
		{"jobs", "retry", "job_1", "--reason", "no_route"},
		{"jobs", "retry", "job_1", "--dry-run"},
		{"jobs", "cancel", "--provider", "a.example", "--confirm", "approval_1"},
		{"jobs", "cancel", "job_1", "--confirm", "approval_1"},
		{"jobs", "redrive", "--provider", "a.example", "--revision", "1"},
		{"jobs", "retry", "--state", "bogus"},
		{"jobs", "retry", "--reason", "no_route", "--limit", "-1"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			if _, sent, err := runBulkCommand(t, api.BulkPage{}, args...); err == nil || sent != nil {
				t.Fatalf("err = %v, sent = %+v; want a refusal before any call", err, sent)
			}
		})
	}
}

// The approval alone names the jobs: nothing else travels with it, and a
// preview says that nothing changed and how to approve.
func TestBulkCancelTakesOneApproval(t *testing.T) {
	page := api.BulkPage{Approval: "approval_1", Jobs: []api.BulkRow{{JobID: "job_1", State: "queued", Outcome: "would_cancel"}}}
	out, sent, err := runBulkCommand(t, page, "jobs", "cancel", "--state", "queued")
	if err != nil || sent.Approval != "" || !strings.Contains(out, "nothing was cancelled") || !strings.Contains(out, "--confirm approval_1") {
		t.Fatalf("preview: out = %q, sent = %+v, err = %v", out, sent, err)
	}
	_, sent, err = runBulkCommand(t, api.BulkPage{}, "jobs", "cancel", "--confirm", "approval_1")
	if err != nil || !reflect.DeepEqual(*sent, api.BulkParams{Op: "cancel", Approval: "approval_1"}) {
		t.Fatalf("approval: sent = %+v, err = %v", sent, err)
	}
}

func TestBulkJobCommandOutput(t *testing.T) {
	page := api.BulkPage{Truncated: true, Jobs: []api.BulkRow{
		{JobID: "job_1", State: "failed", Provider: "a.example", Reason: "no\x1b[31m_route", Outcome: "retried"},
		{JobID: "job_2", State: "failed", Provider: "a.example", Reason: "no_route", Outcome: "skipped", Detail: "the job changed"},
	}}
	out, _, err := runBulkCommand(t, page, "jobs", "retry", "--provider", "a.example")
	if err != nil {
		t.Fatalf("a skipped row must not fail the command: %v", err)
	}
	if strings.Contains(out, "\x1b") || !strings.Contains(out, "job_2 | failed | a.example | no_route | skipped | the job changed\n") ||
		!strings.Contains(out, "truncated: ") {
		t.Fatalf("text output = %q", out)
	}

	out, _, err = runBulkCommand(t, page, "jobs", "retry", "--provider", "a.example", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var envelope api.BulkPage
	if err := json.Unmarshal([]byte(out), &envelope); err != nil || !reflect.DeepEqual(envelope, page) {
		t.Fatalf("json = %s, %v", out, err)
	}

	page.Jobs[1].Outcome = "failed"
	if out, _, err = runBulkCommand(t, page, "jobs", "retry", "--provider", "a.example"); !errors.Is(err, errBulkIncomplete) || !strings.Contains(out, "job_1") {
		t.Fatalf("failed row: err = %v, out = %q; want every row and a nonzero exit", err, out)
	}
}

func TestBulkJobCommandNamesAnOlderDaemon(t *testing.T) {
	var out, errOut bytes.Buffer
	root := NewInProcessRoot(&out, &errOut, config.Config{}, func(context.Context, string, any, any) error {
		return &ipc.RemoteError{Code: "unknown_method", Message: "unknown method"}
	})
	root.SetArgs([]string{"jobs", "retry", "--provider", "a.example"})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "jobs.bulk_v1") {
		t.Fatalf("err = %v, want the missing method named", err)
	}
}

func TestInboxDecideRetrySendsTheRevision(t *testing.T) {
	run := func(args ...string) (map[string]any, error) {
		var out, errOut bytes.Buffer
		var sent map[string]any
		root := NewInProcessRoot(&out, &errOut, config.Config{}, func(_ context.Context, _ string, params, result any) error {
			sent = params.(map[string]any)
			return json.Unmarshal([]byte(`{"outcome":"applied"}`), result)
		})
		root.SetArgs(append([]string{"inbox", "decide", "action:7"}, args...))
		err := root.Execute()
		return sent, err
	}
	sent, err := run("--op", "retry", "--revision", "3")
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]any{"item_id": "action:7", "op": "retry", "expected_revision": int64(3)}; !reflect.DeepEqual(sent, want) {
		t.Fatalf("params = %#v, want %#v", sent, want)
	}
	for _, args := range [][]string{{"--op", "retry"}, {"--op", "acquire", "--revision", "3"}} {
		if sent, err := run(args...); err == nil || sent != nil {
			t.Fatalf("%v: err = %v, sent = %v; want a refusal", args, err, sent)
		}
	}
}
