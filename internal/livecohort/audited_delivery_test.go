// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package livecohort

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"papio/internal/api"
	"papio/internal/artifact"
	"papio/internal/bench"
	"papio/internal/bootstrap"
	"papio/internal/bundle"
	"papio/internal/ipc"
	"papio/internal/job"
	"papio/internal/pdf"
	"papio/internal/redact"
	"papio/internal/store"
	"papio/internal/store/storetest"
	paperwork "papio/internal/work"
	"papio/internal/zotio"
)

// Exercise the real planner, confirmation, exports ledger and job transitions.
// Only the credential-owning process and text converter use local fixtures.
type fixtureConnector struct {
	zotio.CLI
	writes int
}

func (*fixtureConnector) Preflight(context.Context) (*zotio.PreflightResult, error) {
	return &zotio.PreflightResult{Version: "1.0.0"}, nil
}

func (c *fixtureConnector) RunJSON(_ context.Context, args ...string) (json.RawMessage, error) {
	if !slices.Contains(args, "attachments") || !slices.Contains(args, "connector") {
		return nil, errors.New("unexpected connector request")
	}
	if !slices.Contains(args, "--yes") {
		return json.RawMessage(`{"ok":true,"mode":"preview","plan":{"summary":{"planned":1}}}`), nil
	}
	c.writes++
	return json.RawMessage(`{"ok":true,"mode":"apply","result":{"summary":{"applied":1},"items":[{"key":"AB12CD34","status":"applied","reason":{"item_key":"AT56CH90"}}]}}`), nil
}

type filingFixture struct {
	service   *zotio.Service
	router    ipc.Router
	connector *fixtureConnector
	check     zotio.DeliveryCheck
	ready     api.JobDetailV3
	mode      string
	plans     int
	applies   int
	cancel    context.CancelFunc
	applying  chan struct{}
	polled    chan struct{}
}

func (f *filingFixture) deliveryRPC(ctx context.Context, method string, params, result any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	reply, failure := f.router.Handle(ctx, ipc.Request{Method: method, Params: raw})
	if failure != nil {
		return &ipc.RemoteError{Code: failure.Code, Message: failure.Message}
	}
	return ipc.DecodeResult(reply, result)
}

func (f *filingFixture) Call(ctx context.Context, method string, params, result any) error {
	switch method {
	case "acquire.submit_v2":
		var p submitParams
		if err := roundTrip(params, &p); err != nil || p.AutoImport == nil || *p.AutoImport || p.Force {
			return errors.New("expected explicit auto_import=false without force")
		}
		if p.Request.RequestID != f.ready.Job.WorkRequestID {
			return roundTrip(api.SubmitV2Result{JobID: "job_other"}, result)
		}
		if f.mode == "lost_submit" {
			return context.DeadlineExceeded
		}
		return roundTrip(api.SubmitV2Result{JobID: f.ready.Job.ID, Existing: f.mode == "existing"}, result)
	case "jobs.get_v3":
		if params.(map[string]string)["job_id"] == "job_other" {
			select {
			case <-f.applying:
				close(f.polled)
				return roundTrip(detailFor("job_other", job.StateUnavailable, ""), result)
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return roundTrip(f.ready, result)
	case "zotio.preflight_delivery_v1":
		return roundTrip(f.check, result)
	case "zotio.plan":
		f.plans++
		var preview struct {
			Plans []*zotio.Plan `json:"plans"`
		}
		if err := f.deliveryRPC(ctx, method, params, &preview); err != nil {
			return err
		}
		plans := preview.Plans
		switch f.mode {
		case "lost_plan":
			return context.DeadlineExceeded
		case "incompatible_plan":
			return ipc.DecodeResult([]byte(`{"plans":[],"unrecognized":true}`), result)
		case "changed_executable":
			f.check.Executable += "-other"
		case "changed_collection":
			plans[0].Collection = "different destination"
		case "changed_ledger":
			if _, err := f.service.Store.DB().ExecContext(ctx, `UPDATE exports SET result_json = json_set(result_json, '$.collection', 'other') WHERE kind='zotio_plan'`); err != nil {
				return err
			}
			return context.DeadlineExceeded
		case "changed_policy":
			if _, err := f.service.Store.DB().ExecContext(ctx, `UPDATE jobs SET policy_json = json_set(policy_json, '$.auto_import', json('true')) WHERE id = ?`, f.ready.Job.ID); err != nil {
				return err
			}
		case "multiple":
			plans = append(plans, plans[0])
		case "digest":
			plans[0].ConfirmationSHA256 = "sha256:" + strings.Repeat("0", 64)
		case "artifact":
			plans[0].ArtifactSHA256 = strings.Repeat("0", 64)
		case "job":
			plans[0].JobID = "job_other"
		case "cancel_plan":
			f.cancel()
		}
		raw, err := json.Marshal(map[string]any{"plans": plans})
		if err != nil {
			return err
		}
		return ipc.DecodeResult(raw, result)
	case "zotio.apply":
		f.applies++
		if f.mode == "concurrent" {
			close(f.applying)
			select {
			case <-f.polled:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if f.mode == "lost_before_claim" && f.applies == 1 {
			return context.DeadlineExceeded
		}
		if f.mode == "folder" {
			now := store.Now()
			if _, err := f.service.Store.DB().ExecContext(ctx, `INSERT INTO managed_filings
				(job_id,destination,idempotency_key,artifact_sha256,state,receipt_path,created_at,updated_at)
				VALUES (?,'folder','key',?,'filed','receipt.pdf',?,?)`, f.ready.Job.ID, f.ready.Job.ArtifactSHA256, now, now); err != nil {
				return err
			}
		}
		if err := f.deliveryRPC(ctx, method, params, result); err != nil {
			return err
		}
		receipt := result.(*zotio.ApplyResult)
		switch f.mode {
		case "lost_apply":
			*receipt = zotio.ApplyResult{}
			return context.DeadlineExceeded
		case "receipt_competing":
			// Another caller saved the plan. Our socket received a refusal.
			*receipt = zotio.ApplyResult{}
			return &ipc.RemoteError{Code: "internal", Message: "operation failed"}
		case "cancel_apply":
			*receipt = zotio.ApplyResult{}
			f.cancel()
			return context.Canceled
		case "receipt_plan":
			receipt.PlanID = "different"
		case "receipt_job":
			receipt.JobID = "job_other"
		case "receipt_keys":
			receipt.AttachmentKey = receipt.ParentKey
		case "receipt_parent":
			receipt.ParentKey = "DIFFERNT"
		case "receipt_no_op":
			receipt.Status = "no_op"
		case "missing_claim":
			if _, err := f.service.Store.DB().ExecContext(ctx, `DELETE FROM exports WHERE kind='zotio_apply'`); err != nil {
				return err
			}
		}
		return nil
	}
	return errors.New("unexpected RPC")
}

func newFilingFixture(t *testing.T) (*filingFixture, Options) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script converter")
	}
	ctx := t.Context()
	dir := storetest.DataDir(t)
	db, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	jobs := &job.Store{S: db}
	arts, err := artifact.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	paper := bench.Work{Key: "paper", Request: auditRequest(), ExpectedClass: bench.AutonomousReady}
	w := paperwork.Work{DOI: paper.Request.DOI, Title: paper.Request.Title, Authors: paper.Request.Authors, Year: paper.Request.Year}
	id, err := jobs.CreateRequest(ctx, requestID("testrun", paper.Key), w, "AB12CD34", "", inspectorPolicy, nil, job.PrincipalUnknown)
	if err != nil {
		t.Fatal(err)
	}
	_, err = jobs.InsertCandidates(ctx, id, []job.Candidate{{
		JobID: id, Source: "unpaywall", URLRedacted: redact.URL("https://example.test/file.pdf"), URLKey: "fixture",
		LandingRedacted: "https://example.test/article", Version: "published", AccessBasis: "open_access",
		ReuseLicense: "cc-by-4.0", ExpectedMIME: "application/pdf", Direct: true, IdentityConfidence: 1,
	}})
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := jobs.NextPendingCandidate(ctx, id)
	if err != nil || candidate == nil {
		t.Fatalf("candidate: %v, %v", candidate, err)
	}
	if err := jobs.MarkCandidate(ctx, candidate.ID, job.CandidateAccepted); err != nil {
		t.Fatal(err)
	}
	q, err := arts.QuarantineDir(id)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(q, "fixture.tmp")
	body := "%PDF-1.4\n" + auditTitle + "\nElena Vargas and Kenji Tanaka\ndoi:" + w.DOI + "\n" + strings.Repeat(" ", pdf.MinimumPayloadBytes) + "%%EOF"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	sha, n, err := artifact.HashFile(path)
	if err != nil {
		t.Fatal(err)
	}
	stored, _, err := arts.Promote(path, sha)
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.UpsertArtifact(ctx, job.Artifact{SHA256: sha, SizeBytes: n, Path: stored, MIME: "application/pdf", PageCount: 1, TextChars: 1000, IdentityResult: pdf.IdentityPass}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().ExecContext(ctx, `INSERT INTO validation_reports(job_id,candidate_id,sha256,outcome,recorded_at,document) VALUES (?,?,?,'pass',?,'{}')`, id, candidate.ID, sha, store.Now()); err != nil {
		t.Fatal(err)
	}
	for _, edge := range [][2]string{{job.StateQueued, job.StateResolving}, {job.StateResolving, job.StateFetching}, {job.StateFetching, job.StateValidating}} {
		if err := jobs.Transition(ctx, id, edge[0], edge[1], nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := jobs.Transition(ctx, id, job.StateValidating, job.StateReady, map[string]any{"sha256": sha}, job.WithCandidate(candidate.ID), job.WithArtifact(sha)); err != nil {
		t.Fatal(err)
	}
	row, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	tools := t.TempDir()
	// Like TestAuditRetainedBytes, read the actual retained file, not the
	// expected citation. Do not discover host OCR tools through PATH.
	t.Setenv("PATH", tools)
	script := "#!/bin/sh\n[ \"$2\" = 1 ] || exit 99\nfor last; do file=$path; path=$last; done\n/bin/cat \"$file\"\n"
	if err := os.WriteFile(filepath.Join(tools, "pdftotext"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	cli := &fixtureConnector{}
	exporter := &bundle.Exporter{Jobs: jobs, Artifacts: arts, DataDir: dir}
	f := &filingFixture{
		connector: cli, service: &zotio.Service{CLI: cli, Store: db, Bundle: exporter, DataDir: dir},
		check: zotio.DeliveryCheck{Executable: filepath.Join(tools, "zotio"), AttachmentMode: "stored", NewItemVia: "connector", ExistingItemVia: "connector", Connector: "ready"},
		ready: api.JobDetailV3{Job: &api.JobRow{Row: *row}},
	}
	f.router = api.Router(&bootstrap.System{Zotio: f.service})
	inspector := openInspector(t, dir)
	return f, Options{Caller: f, Evidence: inspector, Lookup: inspector, Cohort: cohortOf(paper), RunID: "testrun", Poll: time.Millisecond,
		AuditedImportKeys: map[string]bool{paper.Key: true}, DeliveryExecutable: f.check.Executable}
}

func TestAuditedDelivery(t *testing.T) {
	for _, mode := range []string{"concurrent", "lost_plan", "lost_apply", "cancel_apply", "folder"} {
		t.Run(mode, func(t *testing.T) {
			f, opts := newFilingFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			f.mode, f.cancel = mode, cancel
			if mode == "concurrent" {
				f.applying, f.polled = make(chan struct{}), make(chan struct{})
				opts.Cohort.Works = append(opts.Cohort.Works, work("other", bench.HonestUnavailable))
			}
			r, err := Run(ctx, opts)
			if err != nil || r.Delivered != 1 || r.ZoteroDelivered != 1 || r.ImportOptOut != len(opts.Cohort.Works)-1 {
				t.Fatalf("delivery: %+v, %v", r, err)
			}
			row := r.Results[0]
			if mode == "folder" && (!row.FolderReceipt || r.FolderDelivered != 1) {
				t.Fatalf("missed managed filing during delivery: %+v", r)
			}
			if !row.AuditedImport || row.AutoImport || !row.ZoteroReceipt || row.ImportStatus != "applied" || row.FinalState != job.StateImported || !freshMatch(row) ||
				row.ImportPlanID == "" || f.plans != 1 || f.applies != 1 || f.connector.writes != 1 {
				t.Fatalf("row=%+v, plans=%d applies=%d writes=%d", row, f.plans, f.applies, f.connector.writes)
			}
		})
	}
}

func TestAuditedDeliveryRejectsMismatch(t *testing.T) {
	for _, mode := range []string{
		"existing", "lost_submit", "cached", "late", "citation", "prior", "imported", "validation",
		"executable", "route", "offline", "linked", "multiple", "digest", "artifact", "job", "cancel_plan",
		"incompatible_plan", "changed_executable", "changed_collection", "changed_ledger", "changed_policy", "lost_before_claim",
		"receipt_plan", "receipt_job", "receipt_keys", "receipt_parent", "receipt_no_op", "receipt_competing", "missing_claim",
	} {
		t.Run(mode, func(t *testing.T) {
			f, opts := newFilingFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f.mode, f.cancel = mode, cancel
			switch mode {
			case "cached":
				f.ready.Events = []map[string]any{cohortEvent("job.transition", map[string]any{"to": job.StateReady, "source": "cache", "sha256": f.ready.Job.ArtifactSHA256})}
			case "late":
				clock := time.Unix(0, 0)
				opts.Now = func() time.Time { clock = clock.Add(time.Second); return clock }
				opts.PerWorkBudget = time.Second
			case "imported":
				f.ready.Job.State = job.StateImported
				f.ready.Events = []map[string]any{cohortEvent("job.transition", map[string]any{
					"to": job.StateImported, "status": "applied", "parent_key": "AB12CD34", "attachment_key": "AT56CH90",
				})}
			case "validation":
				if _, err := f.service.Store.DB().ExecContext(ctx, `UPDATE validation_reports SET outcome='fail'`); err != nil {
					t.Fatal(err)
				}
			case "citation":
				opts.Cohort.Works[0].Request.DOI = "10.5555/other"
			case "prior":
				if _, err := f.service.PlanJobs(ctx, []string{f.ready.Job.ID}); err != nil {
					t.Fatal(err)
				}
			case "executable":
				f.check.Executable += "-other"
			case "route":
				f.check.ExistingItemVia = "web"
			case "offline":
				f.check.Connector = "stopped"
			case "linked":
				f.check.AttachmentMode = "linked-file"
			}
			r, err := Run(ctx, opts)
			if err != nil || r.Delivered != 0 || r.ZoteroDelivered != 0 {
				t.Fatalf("delivery: %+v, %v", r, err)
			}
			if mode == "existing" {
				if len(r.Skipped) != 1 || f.plans != 0 {
					t.Fatalf("existing: %+v", r)
				}
				return
			}
			row := r.Results[0]
			if mode == "late" && (!row.LateCompletion || freshMatch(row) || r.LateCompletions != 1) {
				t.Fatalf("late acquisition counted as on time: %+v", r)
			}
			if mode == "lost_before_claim" {
				if f.applies != 1 || f.connector.writes != 0 || row.ImportStatus != "unconfirmed" {
					t.Fatalf("lost apply started a second attempt: row=%+v applies=%d writes=%d", row, f.applies, f.connector.writes)
				}
				return
			}
			want := 0
			if strings.HasPrefix(mode, "receipt_") || mode == "missing_claim" {
				want = 1
			}
			if row.ZoteroReceipt || row.ImportReason == "" || row.ImportStatus == "applied" || f.applies != want || f.connector.writes != want {
				t.Fatalf("row=%+v applies=%d writes=%d", row, f.applies, f.connector.writes)
			}
		})
	}
}

func TestAuditedDeliverySelection(t *testing.T) {
	f, opts := newFilingFixture(t)
	for _, change := range []func(*Options){
		func(o *Options) { o.Force = true },
		func(o *Options) { o.AutoImportKeys = map[string]bool{"paper": true} },
		func(o *Options) { o.AuditedImportKeys = map[string]bool{"unknown": true} },
		func(o *Options) { o.AuditedImportKeys = map[string]bool{"paper": false} },
		func(o *Options) { o.Evidence = nil },
		func(o *Options) { o.DeliveryExecutable = "" },
		func(o *Options) { o.DeliveryExecutable = "zotio" },
		func(o *Options) { o.Cohort = cohortOf(work("paper", bench.IdentityReview)) },
	} {
		bad := opts
		change(&bad)
		if _, err := Run(t.Context(), bad); err == nil || f.plans != 0 {
			t.Fatal("accepted unsafe import selection")
		}
	}
}

func TestAuditedDeliveryReplayAndMetrics(t *testing.T) {
	row := unattendedRow("paper", "doi:10.5555/test", "job", "a")
	row.AuditedImport, row.ImportStatus = true, "unconfirmed"
	if !slices.Contains(observation(row, false).Gaps, "missing_import_receipt") || Summarize([]Result{row}).ZoteroUnconfirmedWorks != 1 {
		t.Fatal("missing receipt treated as an opt-out")
	}
	row.ImportStatus, row.ZoteroReceipt = "applied", true
	row.Delivered = row.VerifiedDelivery()
	var saved Result
	if err := roundTrip(row, &saved); err != nil {
		t.Fatal(err)
	}
	if !saved.Delivered || saved.AutoImport || slices.Contains(observation(saved, false).Gaps, "missing_import_receipt") || Summarize([]Result{saved}).ZoteroDeliveredWorks != 1 {
		t.Fatalf("lost audited delivery on replay: %+v", saved)
	}
}
