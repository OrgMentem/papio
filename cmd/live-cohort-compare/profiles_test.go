// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package main

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"papio/internal/livecohort"
)

func profileReports() (livecohort.Report, livecohort.Report) {
	a := testReport("first", "2026-01-01T00:00:00Z", "2026-01-01T01:00:00Z")
	b := testReport("second", "2026-01-02T00:00:00Z", "2026-01-02T01:00:00Z")
	authenticate(&a, &b)
	b.Resolver, b.AuthEvidence = "B", "second evidence"
	for i := range b.Results {
		b.Results[i].Resolver = b.Resolver
	}
	return a, b
}

func TestProfileCoverage(t *testing.T) {
	a, b := profileReports()
	for _, r := range []*livecohort.Report{&a, &b} {
		for i := 2; i < 48; i++ {
			row := r.Results[1]
			row.Key = fmt.Sprintf("work-%d", i)
			row.Request, row.JobID = "doi:"+row.Key, r.RunID+row.Key
			row.RequestID = r.RunID + "-req-" + row.Key
			row.Cached = i >= 4 || i == 2 && r == &a || i == 3 && r == &b
			r.Results = append(r.Results, row)
		}
		r.Measured = len(r.Results)
	}
	b.Results[1].Interventions = nil
	b.Results[2].BrowserRoute, b.Results[2].SessionEvidence = "", ""
	b.Results[2], b.Results[3] = b.Results[3], b.Results[2]
	var out bytes.Buffer
	if err := compareReports(&out, a, b, true, nil); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"work-2" current_only`, `"work-3" baseline_only`, `"article" overlap`, `"negative" unresolved`,
		"baseline fresh_autonomous=2 fresh_assisted=0 institutional_evidence=2 supplier_unknown=2 cached_verified=45",
		"current fresh_autonomous=1 fresh_assisted=1 institutional_evidence=1 supplier_unknown=2 cached_verified=45",
		"measured=48 union=3 overlap=1 baseline_only=1 current_only=1 unresolved=45",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in %s", want, out.String())
		}
	}
}

func TestProfileMismatch(t *testing.T) {
	for name, change := range map[string]func(*livecohort.Report, *livecohort.Report){
		"same resolver": func(a, b *livecohort.Report) {
			b.Resolver = a.Resolver
			for i := range b.Results {
				b.Results[i].Resolver = a.Resolver
			}
		},
		"unauthenticated": func(a, b *livecohort.Report) { a.Authenticated, b.Authenticated = false, false },
		"panel":           func(_, b *livecohort.Report) { b.PanelSHA256 = strings.Repeat("c", 64) },
		"request":         func(_, b *livecohort.Report) { b.Results[1].Request = "other" },
		"job reuse":       func(a, b *livecohort.Report) { b.Results[1].JobID = a.Results[1].JobID },
		"request reuse":   func(a, b *livecohort.Report) { b.Results[1].RequestID = a.Results[1].RequestID },
		"forced":          func(a, b *livecohort.Report) { a.Force, b.Force = true, true },
		"auto import":     func(a, b *livecohort.Report) { a.Results[1].AutoImport, b.Results[1].AutoImport = true, true },
		"audited import":  func(_, b *livecohort.Report) { b.Results[1].AuditedImport = true },
		"audit":           func(_, b *livecohort.Report) { b.Results[1].Audit = nil },
	} {
		t.Run(name, func(t *testing.T) {
			a, b := profileReports()
			change(&a, &b)
			var out bytes.Buffer
			if err := compareReports(&out, a, b, true, nil); err == nil || out.Len() != 0 {
				t.Fatalf("invalid comparison: %v %s", err, out.String())
			}
		})
	}
}
