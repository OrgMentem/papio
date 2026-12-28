// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package livecohort

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"papio/internal/api"
	"papio/internal/bench"
	"papio/internal/job"
	"papio/internal/pdf"
	"papio/internal/store"
)

func TestPanelDigestMatchesFullRequests(t *testing.T) {
	a := work("a", bench.AutonomousReady)
	b := work("b", bench.HonestUnavailable)
	want := panelDigest([]bench.Work{a, b})
	if panelDigest([]bench.Work{b, a}) != want {
		t.Fatal("row order changed the panel")
	}
	a.Request.Authors = []string{"different author"}
	if panelDigest([]bench.Work{a, b}) == want {
		t.Fatal("same display request masked different metadata")
	}
}

func cohortEvent(kind string, detail map[string]any) map[string]any {
	return map[string]any{"kind": kind, "detail": detail}
}

func TestCohortBrowserEvidence(t *testing.T) {
	d := detail(job.StateReady, "", job.HumanAction{Kind: "openurl_handoff", Status: "resolved"})
	d.Job.ArtifactSHA256 = "accepted"
	returned := cohortEvent("browser.auth_returned", nil)
	returned["at"] = "2026-12-01T01:00:00Z"
	adopt := cohortEvent("job.transition", map[string]any{"to": job.StateValidating, "reason": "adopt_browser_download"})
	ready := cohortEvent("job.transition", map[string]any{"from": job.StateValidating, "to": job.StateReady, "sha256": "accepted"})
	ready["at"] = "2026-12-01T01:01:28.700Z"
	d.Events = []map[string]any{
		returned, cohortEvent("job.retry_requested", nil), returned, adopt, ready,
		cohortEvent(job.ArtifactProducerEvent, map[string]any{"producer": "unknown", "basis": "no_drive", "sha256": "accepted"}),
		cohortEvent(job.ArtifactProducerEvent, map[string]any{"producer": "manual", "sha256": "other"}),
		returned,
	}
	var row Result
	row.finish(time.Time{}, AssistedReady, &d)
	row.finish(time.Time{}, AssistedReady, &d)
	if !row.BrowserAdoption || row.Producer != "unknown" || row.ProducerBasis != "no_drive" ||
		row.AuthReturns != 1 || row.AuthToReadySecs == nil || *row.AuthToReadySecs != 88 {
		t.Fatalf("wrong evidence after repeated observation: %+v", row)
	}
	var text strings.Builder
	report := Report{Results: []Result{row}}
	if err := report.Render(&text); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"adopt_browser_download", "producer=unknown", "last return to ready=88s", "action record"} {
		if !strings.Contains(text.String(), want) {
			t.Fatalf("missing %q in %s", want, text.String())
		}
	}

	d.Events = []map[string]any{adopt, cohortEvent("job.transition", map[string]any{"to": job.StateAwaitingHuman}),
		cohortEvent("job.transition", map[string]any{"to": job.StateValidating}), ready}
	row.observeArtifact(&d)
	if row.BrowserAdoption || row.AuthReturns != 0 || row.AuthToReadySecs != nil || row.Producer != "" {
		t.Fatalf("rejected download attributed to another PDF: %+v", row)
	}
}

func TestCohortStalledBrowserEvidence(t *testing.T) {
	for _, code := range []string{"provider_permission_missing", "provider_permission_lost"} {
		d := detail(job.StateAwaitingHuman, "", job.HumanAction{Kind: "openurl_handoff", Status: "open"})
		d.Events = []map[string]any{
			cohortEvent("browser.auth_returned", nil),
			cohortEvent("browser.error", map[string]any{"code": code}),
		}
		var row Result
		row.finish(time.Time{}, HumanBoundary, &d)
		if row.PermissionError != code || row.StopDetail != "openurl_handoff" || row.AuthReturns != 1 || row.AuthToReadySecs != nil {
			t.Fatalf("permission or return masked the observed stop: %+v", row)
		}
	}
}

func TestCohortScopedImport(t *testing.T) {
	for _, force := range []bool{false, true} {
		d := newFakeDaemon()
		d.wantImport = map[string]bool{"livecohort-testrun-wanted": true}
		ready := detailFor("job_wanted", job.StateReady, "")
		ready.Job.Policy = job.Policy{Resolver: "library", AutoImport: true}
		imported := detailFor("job_wanted", job.StateImported, "")
		imported.Job.Policy = ready.Job.Policy
		imported.Events = []map[string]any{cohortEvent("job.transition", map[string]any{
			"to": job.StateImported, "status": "applied", "parent_key": "ABCDEFGH", "attachment_key": "QRSTUVWX",
		})}
		d.states["job_wanted"] = []api.JobDetailV3{ready, ready, imported}
		d.states["job_other"] = []api.JobDetailV3{detailFor("job_other", job.StateReady, "")}
		r := runWith(t, d, cohortOf(work("wanted", bench.AutonomousReady), work("other", bench.AutonomousReady)), func(o *Options) {
			o.Force, o.Resolver = force, "library"
			o.AutoImportKeys = map[string]bool{"wanted": true}
		})
		if r.ImportOptOut != 1 || r.Results[1].ImportStatus != "opt_out" || !r.Results[0].ZoteroReceipt || r.Results[0].FinalState != job.StateImported {
			t.Fatalf("force=%v: import intent or receipt lost: %+v", force, r.Results)
		}
		if r.VerifiedFullText != 0 || r.Delivered != 0 {
			t.Fatal("a state and receipt without a PDF counted as verified delivery")
		}
		for _, key := range []string{"wanted", "other"} {
			if d.resolvers[requestID("testrun", key)] != "library" {
				t.Fatalf("force=%v: %s lost its named resolver", force, key)
			}
		}
	}
}

func TestCohortRejectsAmbiguousIntent(t *testing.T) {
	for _, key := range []string{"missing", "review", "unavailable"} {
		d := newFakeDaemon()
		_, err := Run(t.Context(), Options{
			Caller: d, RunID: "testrun", AutoImportKeys: map[string]bool{key: true},
			Cohort: cohortOf(work("ok", bench.AutonomousReady), work("review", bench.IdentityReview), work("unavailable", bench.HonestUnavailable)),
		})
		if err == nil || len(d.submitted) != 0 {
			t.Fatalf("key %s: expected refusal before any submission, got %v, %v", key, d.submitted, err)
		}
	}
}

func TestCohortImportBudget(t *testing.T) {
	d := newFakeDaemon()
	d.wantImport = map[string]bool{"livecohort-testrun-wanted": true}
	ready := detailFor("job_wanted", job.StateReady, "")
	ready.Job.Policy.AutoImport = true
	ready.Events = []map[string]any{cohortEvent("zotio.auto_import", map[string]any{"status": "queued", "reason": "citation_metadata_unavailable"})}
	d.states["job_wanted"] = []api.JobDetailV3{ready}
	clock := time.Unix(0, 0)
	r := runWith(t, d, cohortOf(work("wanted", bench.AutonomousReady)), func(o *Options) {
		o.AutoImportKeys = map[string]bool{"wanted": true}
		o.Now = func() time.Time { clock = clock.Add(time.Second); return clock }
		o.PerWorkBudget = 5 * time.Second
		o.Cleanup = true
	})
	if row := r.Results[0]; row.ImportStatus != "queued" || row.Outcome != AutonomousReady || row.Delivered || row.ElapsedSeconds != 1 || len(d.cancelled) != 0 {
		t.Fatalf("delivery wait cannot erase readiness or claim delivery: %+v", row)
	}
}

func TestCohortRejectsIncompleteReceipts(t *testing.T) {
	for _, status := range []string{"no_op", "duplicate", "error", "applied"} {
		d := detail(job.StateImported, "")
		d.Job.Policy.AutoImport = true
		latest := map[string]any{"status": status, "attachment_key": "QRSTUVWX"}
		if status != "applied" {
			latest["parent_key"] = "ABCDEFGH"
		}
		d.Events = []map[string]any{
			cohortEvent("zotio.auto_import", map[string]any{"status": "error", "parent_key": "ABCDEFGH"}),
			cohortEvent("zotio.auto_import", latest),
		}
		row := Result{AutoImport: true}
		row.observeImport(&d)
		if row.ZoteroReceipt || (status == "applied" && row.ImportStatus != "unconfirmed") {
			t.Fatalf("%s counted as a new attachment: %+v", status, row)
		}
	}
}

func TestCohortVerifiedDelivery(t *testing.T) {
	body := []byte("%PDF-1.4\n" + strings.Repeat(" ", pdf.MinimumPayloadBytes) + "%%EOF")
	sha := fmt.Sprintf("%x", sha256.Sum256(body))
	var fresh, cached, rejected string
	dir := seedStore(t, func(ctx context.Context, js *job.Store) {
		fresh = createInspectorJob(t, ctx, js, "wr-proof", job.Attribution{}, false)
		cached = createInspectorJob(t, ctx, js, "wr-proof", job.Attribution{}, true)
		rejected = createInspectorJob(t, ctx, js, "wr-proof", job.Attribution{}, true)
		if err := js.UpsertArtifact(ctx, job.Artifact{
			SHA256: sha, SizeBytes: int64(len(body)), MIME: "application/pdf", Path: sha + ".pdf",
			PageCount: 2, TextChars: 3000, IdentityResult: pdf.IdentityPass,
		}); err != nil {
			t.Fatal(err)
		}
		exec := func(query string, args ...any) {
			t.Helper()
			if _, err := js.S.DB().ExecContext(ctx, query, args...); err != nil {
				t.Fatal(err)
			}
		}
		now := store.Now()
		exec(`INSERT INTO candidates (id,job_id,source,url_redacted,url_key,version,access_basis,reuse_license,status,created_at)
		      VALUES (1,?,'fixture','https://example.test/file','file','published','open_access','','accepted',?)`, fresh, now)
		exec(`UPDATE candidates SET browser_route='resolver', session_evidence='warm', access_basis='institutional' WHERE id=1`)
		exec(`INSERT INTO validation_reports (job_id,candidate_id,sha256,outcome,recorded_at,document) VALUES (?,1,?,'pass',?,'{}')`, fresh, sha, now)
		for _, id := range []string{fresh, cached, rejected} {
			exec(`UPDATE jobs SET state='ready',artifact_sha256=?,selected_candidate_id=1 WHERE id=?`, sha, id)
			identity := pdf.IdentityPass
			if id == rejected {
				identity = "user_confirmed"
			}
			exec(`INSERT INTO job_artifacts (job_id,artifact_sha256,role,candidate_id,identity_result,created_at) VALUES (?,?,'main',1,?,?)`, id, sha, identity, now)
		}
		exec(`INSERT INTO managed_filings (job_id,destination,idempotency_key,artifact_sha256,state,receipt_path,created_at,updated_at)
		      VALUES (?,'folder','key',?,'filed','receipt.pdf',?,?)`, cached, sha, now, now)
	})
	path := filepath.Join(dir, "artifacts", sha+".pdf")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	opts := Options{Evidence: openInspector(t, dir)}
	r := Report{Results: []Result{{JobID: fresh, AutoImport: true}, {JobID: cached}, {JobID: rejected}}}
	var rows []*Result
	for i := range r.Results {
		row := &r.Results[i]
		d := detailFor(row.JobID, job.StateReady, "")
		d.Job.ArtifactSHA256 = sha
		d.Job.Policy.AutoImport = row.AutoImport
		if i == 0 {
			d.Events = []map[string]any{cohortEvent("zotio.auto_import", map[string]any{"status": "applied", "parent_key": "ABCDEFGH", "attachment_key": "QRSTUVWX"})}
		} else {
			d.Events = []map[string]any{cohortEvent("job.transition", map[string]any{"to": job.StateReady, "source": "cache", "sha256": sha})}
		}
		row.finish(time.Time{}, AutonomousReady, &d)
		rows = append(rows, row)
	}
	inspectEvidence(t.Context(), opts, rows)
	r.summarize()
	if r.VerifiedFullText != 2 || r.CachedVerified != 1 || r.FreshVerified != 1 || r.Delivered != 2 || r.ZoteroDelivered != 1 || r.FolderDelivered != 1 || rows[2].VerifiedFullText {
		t.Fatalf("wrong evidence or provenance: %+v", r)
	}
	if !rows[0].Institutional() || rows[1].Institutional() || rows[2].Institutional() {
		t.Fatalf("only the fresh validated candidate proves access: %+v", r.Results)
	}
	body[20] = 'x'
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := opts.Evidence.verify(t.Context(), rows[0]); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("same-size corruption should invalidate the PDF: %v", err)
	}
}
