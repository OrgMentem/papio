// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package zotio

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

type receiptCLI struct {
	fakeCLI
	calls [][]string
	raw   json.RawMessage
	err   error
}

func (c *receiptCLI) RunJSON(_ context.Context, args ...string) (json.RawMessage, error) {
	c.calls = append(c.calls, args)
	return c.raw, c.err
}

const confirmedEntry = `{"entry":1,"status":"confirmed","key":"PARENT23","attachment_key":"ATTACH23"}`

func TestConnectorReceipt(t *testing.T) {
	const report = `{"results":[` + confirmedEntry + `],"summary":{"confirmed":1}}`
	cli := &receiptCLI{raw: json.RawMessage(report)}
	s := Service{CLI: cli, Now: func() time.Time {
		return time.Date(2026, 12, 28, 10, 30, 0, 0, time.FixedZone("local", 3600))
	}}
	plan := &Plan{ID: "plan1", JobID: "job1", ManifestPath: "resolved import/manifest.json"}
	got, err := s.connectorReceipt(context.Background(), plan)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"import", "reconcile", plan.ManifestPath, "--agent"}
	if len(cli.calls) != 1 || !slices.Equal(cli.calls[0], want) {
		t.Fatalf("commands = %q, want only %q", cli.calls, want)
	}
	if got.PlanID != plan.ID || got.JobID != plan.JobID || got.Status != "applied" ||
		got.ParentKey != "PARENT23" || got.AttachmentKey != "ATTACH23" ||
		got.AppliedAt != "2026-12-28T09:30:00Z" || string(got.Zotio) != report {
		t.Fatalf("unexpected receipt: %+v", got)
	}
}

func TestConnectorReceiptRejectsUnconfirmedReports(t *testing.T) {
	const confirmed = `{"results":[` + confirmedEntry + `]}`
	for _, tc := range []struct {
		name   string
		report string
		runErr error
		want   string
	}{
		{"nonzero exit", confirmed, errors.New("exit status 9"), "exit status 9"},
		{"invalid JSON", confirmed + `{}`, nil, "decoding"},
		{"missing results", `{}`, nil, "one result"},
		{"empty results", `{"results":[]}`, nil, "one result"},
		{"multiple results", `{"results":[` + confirmedEntry + `,` + confirmedEntry + `]}`, nil, "one result"},
		{"wrong entry", strings.Replace(confirmed, `"entry":1`, `"entry":2`, 1), nil, "entry 1"},
		{"wrong status", strings.Replace(confirmed, "confirmed", "applied", 1), nil, "status"},
		{"missing parent", strings.Replace(confirmed, `"key":"PARENT23",`, "", 1), nil, "key"},
		{"blank attachment", strings.Replace(confirmed, "ATTACH23", "  ", 1), nil, "attachment_key"},
		{"same keys", strings.Replace(confirmed, "ATTACH23", "PARENT23", 1), nil, "attachment_key"},
		{"bad key", strings.Replace(confirmed, "PARENT23", "wrong", 1), nil, "key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cli := &receiptCLI{raw: json.RawMessage(tc.report), err: tc.runErr}
			s := Service{CLI: cli}
			got, err := s.connectorReceipt(context.Background(), &Plan{ManifestPath: "manifest.json"})
			if got != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("receipt = %+v, error = %v, want no receipt and error containing %q", got, err, tc.want)
			}
			if len(cli.calls) != 1 {
				t.Fatalf("unexpected retry: %q", cli.calls)
			}
		})
	}
}
