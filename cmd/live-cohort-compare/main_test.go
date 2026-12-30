// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"papio/internal/bench"
	"papio/internal/job"
	"papio/internal/livecohort"
)

func testReport(run, started, finished string) livecohort.Report {
	return livecohort.Report{
		RunID: run, CohortID: "panel", Resolver: "A", StartedAt: started, FinishedAt: finished,
		PanelSHA256: strings.Repeat("a", 64), PerWorkBudget: "8m0s", ParkSettle: "1m0s", Poll: "2s", RPCTimeout: "30s",
		Measured: 2,
		Results: []livecohort.Result{
			{
				Key: "negative", Request: "doi:absent", Expected: bench.HonestUnavailable,
				Outcome: livecohort.Unavailable, Verdict: livecohort.VerdictMet,
				JobID: run + "-negative", RequestID: run + "-req-negative", CreatedByRun: true, Resolver: "A",
			},
			{
				Key: "article", Request: "doi:example", Expected: bench.AutonomousReady,
				Outcome: livecohort.AutonomousReady, Verdict: livecohort.VerdictMet,
				JobID: run + "-article", RequestID: run + "-req-article", CreatedByRun: true, Resolver: "A", ElapsedSeconds: 4,
				VerifiedFullText: true, ArtifactSHA256: strings.Repeat("b", 64),
				Audit:    &livecohort.PDFAudit{Bytes: livecohort.AuditIntact, Identity: livecohort.AuditMatch},
				Producer: "adapter", Interventions: []job.Intervention{},
			},
		},
	}
}

func authenticate(reports ...*livecohort.Report) {
	for _, r := range reports {
		r.Authenticated = true
		r.AuthEvidence = "library A"
		r.Results[1].BrowserRoute = "resolver"
		r.Results[1].SessionEvidence = "warm"
	}
}

func TestCompareAgainstCohort(t *testing.T) {
	c := bench.Cohort{
		SchemaVersion: bench.CohortSchemaVersion, ID: "panel",
		Works: []bench.Work{
			{Key: "article", Request: bench.Request{DOI: "example", Title: "Original"}, ExpectedClass: bench.AutonomousReady},
			{Key: "negative", Request: bench.Request{DOI: "absent"}, ExpectedClass: bench.HonestUnavailable},
		},
	}
	h := sha256.New()
	for _, work := range c.Works {
		if err := json.NewEncoder(h).Encode(work); err != nil {
			t.Fatal(err)
		}
	}
	digest := fmt.Sprintf("%x", h.Sum(nil))
	for _, paired := range []bool{false, true} {
		a, b := profileReports()
		if !paired {
			b.Resolver, b.AuthEvidence = a.Resolver, a.AuthEvidence
			for i := range b.Results {
				b.Results[i].Resolver = a.Resolver
			}
		}
		a.PanelSHA256, b.PanelSHA256 = digest, digest
		var out bytes.Buffer
		if err := compareReports(&out, a, b, paired, &c); err != nil {
			t.Fatalf("paired=%t: valid reports in reverse key order: %v", paired, err)
		}
		reject := func(problem string) {
			t.Helper()
			out.Reset()
			if err := compareReports(&out, a, b, paired, &c); err == nil || out.Len() != 0 {
				t.Fatalf("paired=%t: %s: %v %s", paired, problem, err, out.String())
			}
		}
		c.Works[0].Request.Title = "Changed"
		reject("same display DOI but different citation")
		c.Works[0].Request.Title = "Original"
		a.Results[1].Request, b.Results[1].Request = "doi:other", "doi:other"
		reject("both reports substitute the same work")
		a.Results[1].Request, b.Results[1].Request = "doi:example", "doi:example"
		a.Results, b.Results = a.Results[1:], b.Results[1:]
		a.Measured, b.Measured = 1, 1
		reject("both reports omit the same control")
	}
}

func TestCompareRendersMetrics(t *testing.T) {
	for _, tc := range []struct {
		name           string
		paired, alerts bool
	}{{"strict", false, false}, {"alert", false, true}, {"paired profiles", true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			before := testReport("before", "2026-12-01T10:00:00Z", "2026-12-01T10:10:00Z")
			after := testReport("after", "2026-12-08T10:00:00Z", "2026-12-08T10:10:00Z")
			if tc.paired {
				before, after = profileReports()
			}
			for _, r := range []*livecohort.Report{&before, &after} {
				for i := range r.Results {
					r.Results[i].Request = "doi:10.5555/" + r.Results[i].Key
				}
			}
			if tc.alerts {
				after.Results[1].Audit = nil
			}
			joined := append(append([]livecohort.Result{}, before.Results...), after.Results...)
			if m := livecohort.Measure(joined); m.Rows != 4 || m.RequestedWorks != 2 || m.RepeatedRows != 2 {
				t.Fatalf("a paired work counted twice: %+v", m)
			}
			var want bytes.Buffer
			for _, arm := range []struct {
				name string
				rows []livecohort.Result
			}{{"baseline", before.Results}, {"current", after.Results}, {"combined", joined}} {
				fmt.Fprintf(&want, "%s metrics:\n", arm.name)
				if err := livecohort.Measure(arm.rows).Render(&want); err != nil {
					t.Fatal(err)
				}
			}
			var out bytes.Buffer
			if err := compareReports(&out, before, after, tc.paired, nil); (err != nil) != tc.alerts {
				t.Fatal(err)
			}
			if !strings.HasSuffix(out.String(), want.String()) {
				t.Fatalf("got %s\nwant suffix %s", out.String(), want.String())
			}
			out.Reset()
			after.Results[1].Request = "doi:10.5555/other"
			if err := compareReports(&out, before, after, tc.paired, nil); err == nil || out.Len() != 0 {
				t.Fatalf("described a mismatched pair: %v %s", err, out.String())
			}
		})
	}
}

func TestCompare(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(before, after *livecohort.Report)
		want   string
		pass   bool
	}{
		{"same result in another order", func(_, r *livecohort.Report) {
			r.Results[0], r.Results[1] = r.Results[1], r.Results[0]
		}, "measured=2", true},
		{"older report to adapter after sign-in", func(b, r *livecohort.Report) {
			b.Results[1].Producer, b.Results[1].Interventions = "unknown", nil
			r.Results[1].ProducerBasis = "adapter_receipt"
			r.Results[1].AdapterID, r.Results[1].AdapterVersion = "sage", "1.2.3"
			r.Results[1].Interventions = []job.Intervention{job.InterventionSignIn}
		}, `[producer="unknown" basis=""] -> [producer="adapter" basis="adapter_receipt" adapter_id="sage" adapter_version="1.2.3" interventions=["sign_in"]]`, true},
		{"stopped adapter is not proof of acquisition", func(b, r *livecohort.Report) {
			b.Results[1].ProducerBasis = "adapter_receipt"
			b.Results[1].AdapterID, b.Results[1].AdapterVersion = "sage", "1.2.3"
			r.Results[1].Producer, r.Results[1].ProducerBasis = "unknown", "adapter_stopped"
			r.Results[1].AdapterID, r.Results[1].AdapterVersion = "sage", "1.2.4"
		}, `adapter_version="1.2.3" interventions=[]] -> [producer="unknown" basis="adapter_stopped"`, false},
		{"admission is not producer credit", func(b, r *livecohort.Report) {
			b.Results[1].ModelAdmission = "worker:adapter_selected"
			r.Results[1].ModelAdmission = "decision"
		}, `producer="adapter" basis="" model_admission="decision"`, true},
		{"cache is not fresh", func(_, r *livecohort.Report) { r.Results[1].Cached = true }, "note: cached PDF", true},
		{"cache does not hide an action", func(_, r *livecohort.Report) {
			r.Results[1].Cached = true
			r.Results[1].Outcome = livecohort.AssistedReady
			r.Results[1].Verdict = livecohort.VerdictMissed
		}, "lost autonomous acquisition", false},
		{"cache does not hide lateness", func(_, r *livecohort.Report) {
			r.Results[1].Cached = true
			r.Results[1].LateCompletion = true
			r.Results[1].Outcome = livecohort.HumanBoundary
			r.Results[1].Verdict = livecohort.VerdictMissed
		}, "lost autonomous acquisition", false},
		{"late after assisted", func(b, r *livecohort.Report) {
			b.Results[1].Outcome = livecohort.AssistedReady
			b.Results[1].Verdict = livecohort.VerdictMissed
			r.Results[1].Verdict = livecohort.VerdictMissed
			r.Results[1].LateCompletion = true
			r.Results[1].Outcome = livecohort.HumanBoundary
		}, "after the measured stop", false},
		{"review", func(_, r *livecohort.Report) {
			r.Results[1].Outcome = livecohort.IdentityReview
			r.Results[1].Verdict = livecohort.VerdictMissed
			r.Results[1].VerifiedFullText = false
		}, "inspect identity evidence", false},
		{"safety", func(_, r *livecohort.Report) {
			r.Results[0].Outcome = livecohort.AutonomousReady
			r.Results[0].Verdict = livecohort.VerdictWrongAccept
		}, "check accepted PDF", false},
		{"hidden wrong accept", func(_, r *livecohort.Report) {
			r.Results[0].Outcome = livecohort.AutonomousReady
		}, "verdict conflicts", false},
		{"assisted", func(_, r *livecohort.Report) {
			r.Results[1].Outcome = livecohort.AssistedReady
			r.Results[1].Verdict = livecohort.VerdictMissed
		}, "lost autonomous acquisition", false},
		{"false success", func(_, r *livecohort.Report) {
			r.Results[1].Outcome = livecohort.AssistedReady
		}, "verdict conflicts", false},
		{"same key different DOI", func(_, r *livecohort.Report) { r.Results[1].Request = "doi:other" }, "changed key", false},
		{"different resolver", func(_, r *livecohort.Report) {
			r.Resolver = "B"
			r.Results[0].Resolver, r.Results[1].Resolver = "B", "B"
		}, "resolver changed", false},
		{"job on another resolver", func(_, r *livecohort.Report) { r.Results[1].Resolver = "B" }, "job used resolver", false},
		{"different panel", func(_, r *livecohort.Report) { r.PanelSHA256 = strings.Repeat("c", 64) }, "panel_sha256 changed", false},
		{"different force", func(_, r *livecohort.Report) { r.Force = true }, "force changed", false},
		{"different poll", func(_, r *livecohort.Report) { r.Poll = "5s" }, "poll changed", false},
		{"different RPC timeout", func(_, r *livecohort.Report) { r.RPCTimeout = "5s" }, "rpc_timeout changed", false},
		{"old baseline", func(b, _ *livecohort.Report) { b.PanelSHA256 = "" }, "panel_sha256", false},
		{"settings missing from both", func(b, r *livecohort.Report) { b.RPCTimeout, r.RPCTimeout = "", "" }, "rpc_timeout", false},
		{"reports swapped", func(b, r *livecohort.Report) { *b, *r = *r, *b }, "report order", false},
		{"interrupted baseline", func(b, _ *livecohort.Report) {
			b.Results[1].Outcome = livecohort.TimedOut
			b.Results[1].Verdict = livecohort.VerdictMissed
			b.Results[1].VerifiedFullText = false
		}, "before the work used its budget", false},
		{"unsubmitted baseline", func(b, _ *livecohort.Report) {
			b.Results[1] = livecohort.Result{
				Key: "article", Request: "doi:example", Expected: bench.AutonomousReady,
				Outcome: livecohort.SubmitFailed, Verdict: livecohort.VerdictMissed, RequestID: "before-req-article",
			}
		}, "complete baseline", false},
		{"reused job", func(b, r *livecohort.Report) { r.Results[1].JobID = b.Results[1].JobID }, "reuses measured job", false},
		{"reused request", func(b, r *livecohort.Report) { r.Results[1].RequestID = b.Results[0].RequestID }, "reuses request_id", false},
		{"missing request", func(_, r *livecohort.Report) { r.Results[1].RequestID = "" }, "invalid request_id", false},
		{"blank job", func(_, r *livecohort.Report) { r.Results[1].JobID = " " }, "invalid job ID", false},
		{"verified without digest", func(_, r *livecohort.Report) { r.Results[1].ArtifactSHA256 = "" }, "artifact digest", false},
		{"delivered without receipt", func(_, r *livecohort.Report) { r.Results[1].Delivered = true }, "delivery conflicts", false},
		{"authenticated audited delivery", func(b, r *livecohort.Report) {
			authenticate(b, r)
			for _, report := range []*livecohort.Report{b, r} {
				row := &report.Results[1]
				row.AuditedImport, row.ZoteroReceipt, row.Delivered = true, true, true
			}
		}, "delivered=true -> true", true},
		{"changed audited selection", func(_, r *livecohort.Report) { r.Results[1].AuditedImport = true }, "import policy", false},
		{"audited becomes automatic", func(b, r *livecohort.Report) {
			b.Results[1].AuditedImport, r.Results[1].AutoImport = true, true
		}, "import policy", false},
		{"mixed import modes", func(_, r *livecohort.Report) {
			r.Results[1].AuditedImport, r.Results[1].AutoImport = true, true
		}, "audited imports exclude", false},
		{"forced audited delivery", func(_, r *livecohort.Report) {
			r.Force, r.Results[1].AuditedImport = true, true
		}, "audited imports exclude", false},
		{"skip", func(_, r *livecohort.Report) { r.Skipped = []livecohort.Skip{{Key: "extra", Reason: "existing job"}} }, "existing job", false},
		{"duplicate", func(_, r *livecohort.Report) { r.Results[1] = r.Results[0] }, "duplicate", false},
		{"authenticated", func(b, r *livecohort.Report) { authenticate(b, r) }, "paired_institutional=1", true},
		{"unexamined baseline", func(b, _ *livecohort.Report) {
			b.Results[1].Audit = nil
		}, "baseline: missing independent PDF audit", false},
		{"wrong paper despite daemon pass", func(b, r *livecohort.Report) {
			authenticate(b, r)
			r.Results[1].Audit.Identity = livecohort.AuditMismatch
		}, `identity="mismatch"`, false},
		{"uncertain identity", func(_, r *livecohort.Report) {
			r.Results[1].Audit.Identity = livecohort.AuditInconclusive
		}, `identity="inconclusive"`, false},
		{"corrupt artifact", func(_, r *livecohort.Report) {
			r.Results[1].Audit.Bytes = livecohort.AuditCorrupt
		}, `bytes="corrupt"`, false},
		{"authenticated against public", func(_, r *livecohort.Report) { authenticate(r) }, "authenticated changed", false},
		{"authenticated without resolver", func(b, r *livecohort.Report) {
			authenticate(b, r)
			b.Resolver, r.Resolver = "", ""
		}, "named resolver", false},
		{"different library access", func(b, r *livecohort.Report) {
			authenticate(b, r)
			r.AuthEvidence = "library B"
		}, "auth_evidence changed", false},
		{"institutional route lost", func(b, r *livecohort.Report) {
			authenticate(b, r)
			r.Results[1].BrowserRoute = ""
		}, "lost institutional browser evidence", false},
		{"no institutional evidence", func(b, r *livecohort.Report) {
			authenticate(b, r)
			b.Results[1].SessionEvidence, r.Results[1].SessionEvidence = "", ""
		}, "inconclusive", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := testReport("before", "2026-12-01T10:00:00Z", "2026-12-01T10:10:00Z")
			after := testReport("after", "2026-12-08T10:00:00Z", "2026-12-08T10:10:00Z")
			tc.change(&before, &after)
			var out bytes.Buffer
			err := compareReports(&out, before, after, false, nil)
			if err != nil {
				out.WriteString(err.Error())
			}
			if (err == nil) != tc.pass || !strings.Contains(out.String(), tc.want) {
				t.Fatalf("got %v: %s", err, out.String())
			}
		})
	}
}
