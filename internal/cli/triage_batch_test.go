// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"papio/internal/api"
	"papio/internal/config"
)

// runBatchCLI runs one command against a daemon stub that answers each entry
// with outcome(entry), and returns the batches it received.
func runBatchCLI(t *testing.T, outcome func(api.TriageBatchEntry) string, args ...string) (string, [][]api.TriageBatchEntry, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	var batches [][]api.TriageBatchEntry
	root := NewInProcessRoot(&out, &errOut, config.Config{}, func(_ context.Context, method string, params, result any) error {
		if method != api.TriageBatchMethod {
			t.Fatalf("method = %q, want %s", method, api.TriageBatchMethod)
		}
		entries := params.(api.TriageBatchParams).Entries
		batches = append(batches, entries)
		results := make([]api.TriageBatchResult, 0, len(entries))
		for _, entry := range entries {
			got := outcome(entry)
			if got == "" {
				return errors.New("daemon went away")
			}
			results = append(results, api.TriageBatchResult{ItemID: entry.ItemID, Outcome: got})
		}
		data, err := json.Marshal(map[string]any{"results": results, "truncated": false})
		if err != nil {
			return err
		}
		return json.Unmarshal(data, result)
	})
	root.SetArgs(args)
	err := root.ExecuteContext(context.Background())
	return out.String(), batches, err
}

func applied(api.TriageBatchEntry) string { return "applied" }

func TestInboxDecideRetryReportsPartialConflict(t *testing.T) {
	out, batches, err := runBatchCLI(t, func(entry api.TriageBatchEntry) string {
		if entry.ItemID == "action:17" {
			return "conflict"
		}
		return "applied"
	}, "inbox", "decide", "action:17@3", "action:25@7", "--op", "retry", "--json")
	want := [][]api.TriageBatchEntry{{
		{ItemID: "action:17", Op: "retry", ExpectedRevision: 3}, {ItemID: "action:25", Op: "retry", ExpectedRevision: 7},
	}}
	if !errors.Is(err, errBatchNotApplied) || !reflect.DeepEqual(batches, want) {
		t.Fatalf("batches = %+v, %v", batches, err)
	}
	var page struct {
		Results []api.TriageBatchResult `json:"results"`
	}
	if err := json.Unmarshal([]byte(out), &page); err != nil || len(page.Results) != 2 || page.Results[0].Outcome != "conflict" || page.Results[1].Outcome != "applied" {
		t.Fatalf("retry output = %s, %v", out, err)
	}
}

func TestActionsDismissSeveralCarriesEachRevision(t *testing.T) {
	out, batches, err := runBatchCLI(t, func(entry api.TriageBatchEntry) string {
		if entry.ItemID == "action:15" {
			return "conflict"
		}
		return "applied"
	}, "actions", "dismiss", "12@1", "15@3", "--json")
	want := [][]api.TriageBatchEntry{{
		{ItemID: "action:12", Op: "dismiss", ExpectedRevision: 1}, {ItemID: "action:15", Op: "dismiss", ExpectedRevision: 3},
	}}
	if !reflect.DeepEqual(batches, want) {
		t.Fatalf("batches = %+v, want %+v", batches, want)
	}
	if !errors.Is(err, errBatchNotApplied) {
		t.Fatalf("err = %v, want a nonzero exit for the conflict", err)
	}
	var page struct {
		Results   []api.TriageBatchResult `json:"results"`
		Truncated *bool                   `json:"truncated"`
	}
	if err := json.Unmarshal([]byte(out), &page); err != nil || len(page.Results) != 2 || page.Truncated == nil || page.Results[1].Outcome != "conflict" {
		t.Fatalf("envelope = %q (%v)", out, err)
	}
}

func TestInboxDecideMixesHitsAndActions(t *testing.T) {
	// "@" is legal in a DOI, so only an action id is split.
	out, batches, err := runBatchCLI(t, applied, "inbox", "decide", "hit:1:10.1000/a@2", "action:7@4", "--op", "dismiss")
	if err != nil {
		t.Fatal(err)
	}
	want := [][]api.TriageBatchEntry{{
		{ItemID: "hit:1:10.1000/a@2", Op: "dismiss"}, {ItemID: "action:7", Op: "dismiss", ExpectedRevision: 4},
	}}
	if !reflect.DeepEqual(batches, want) {
		t.Fatalf("batches = %+v, want %+v", batches, want)
	}
	if out != "hit:1:10.1000/a@2\tapplied\naction:7\tapplied\n" {
		t.Fatalf("stdout = %q", out)
	}
}

func TestBatchRefusesBeforeCallingTheDaemon(t *testing.T) {
	for _, args := range [][]string{
		{"actions", "dismiss", "12", "15"},
		{"actions", "dismiss", "12@1", "15"},
		{"actions", "dismiss", "12@0"},
		{"actions", "dismiss", "12@1", "12@2"},
		{"actions", "dismiss", "12@1", "15@1", "--revision", "1"},
		{"inbox", "decide", "action:7", "hit:1:a", "--op", "dismiss"},
		{"inbox", "decide", "action:7@1", "--op", "acquire"},
		{"inbox", "decide", "hit:1:a", "--op", "reject"},
		{"inbox", "decide", "hit:1:a", "pdf_grab:g", "--op", "dismiss"},
		{"inbox", "decide", "hit:1:a", "hit:1:b", "--op", "dismiss", "--watch-scope", "1"},
		{"inbox", "decide", "action:7@1", "--op", "accept"},
		{"inbox", "decide", "action:7@1", "action:8", "--op", "retry"},
		{"inbox", "decide", "action:7@1", "hit:1:a", "--op", "retry"},
		{"inbox", "decide", "action:7@1", "action:8@3", "--op", "retry", "--revision", "1"},
	} {
		_, batches, err := runBatchCLI(t, applied, args...)
		var usage *usageError
		if !errors.As(err, &usage) || len(batches) != 0 {
			t.Fatalf("%v: err = %v, batches = %v, want a usage refusal", args, err, batches)
		}
	}
}

// More ids than one request holds go out in chunks. When a later chunk fails,
// the committed outcomes are still printed and the page says it is short.
func TestBatchSplitsAndReportsAnInterruptedRun(t *testing.T) {
	args := []string{"inbox", "decide", "--op", "acquire", "--json"}
	for i := range 60 {
		args = append(args, fmt.Sprintf("hit:1:%d", i))
	}
	_, batches, err := runBatchCLI(t, applied, args...)
	if err != nil || len(batches) != 2 || len(batches[0]) != 50 || len(batches[1]) != 10 {
		t.Fatalf("batches = %d, err = %v, want 50 then 10", len(batches), err)
	}
	out, _, err := runBatchCLI(t, func(entry api.TriageBatchEntry) string {
		if entry.ItemID == "hit:1:55" {
			return ""
		}
		return "applied"
	}, args...)
	if err == nil || !strings.Contains(err.Error(), "50 of 60") {
		t.Fatalf("err = %v, want the shortfall named", err)
	}
	if !strings.Contains(out, `"truncated": true`) && !strings.Contains(out, `"truncated":true`) {
		t.Fatalf("stdout = %q, want a truncated page", out)
	}
}
