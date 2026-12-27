// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package app

import (
	"context"
	"testing"
	"time"

	"papio/internal/job"
	"papio/internal/store"
	"papio/internal/zotio"
)

func TestImportRetrierReachesMissedJobPastDeferredPage(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.Config.Zotio.AutoImport = true
	svc.Config.Zotio.AutoImportPaused = true
	readyPipeline(svc)
	id := seedReadyJobWithImportResult(t, svc, jobs, "wr_delivery_after_restart")
	// Fill a whole page ahead of the missed job. Every row has a verified
	// main PDF but a citation retry time in the future.
	db := jobs.S.DB()
	if _, err := db.ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i < ?)
		INSERT INTO jobs (id, work_request_id, state, policy_json, artifact_sha256, created_at, updated_at)
		SELECT 'deferred_' || i, work_request_id, 'ready', policy_json, artifact_sha256, created_at, updated_at
		FROM jobs, n WHERE id = ?`, readyImportScanLimit, id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO job_artifacts (job_id, artifact_sha256, role, identity_result, created_at)
		SELECT id, artifact_sha256, 'main', 'pass', created_at FROM jobs WHERE id LIKE 'deferred_%'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO events (job_id, at, kind, detail_json)
		SELECT id, created_at, 'zotio.auto_import', json_object('status','queued','retry_at',?)
		FROM jobs WHERE id LIKE 'deferred_%'`, store.FormatTime(time.Now().Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	svc.Config.Zotio.AutoImportPaused = false
	importer := &selectiveImporter{}
	svc.AutoImporter = importer
	for range 2 {
		if err := svc.ImportRetrier().RunDue(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if importer.callCount() != 1 || !importer.calledFor(id) {
		t.Fatalf("deliveries = %v; want only the missed job %s", importer.calls, id)
	}
}

func TestMirrorOutageBacksOffWithoutExhaustingImports(t *testing.T) {
	now := time.Now()
	var events []map[string]any
	for range maxImportAttempts {
		events = append(events, autoImportErrorEvent(now, zotio.ErrorClassMirrorSyncFailed))
	}
	if !importNeedsRetry(events) || importRetryDue(events, now.Add(time.Minute)) || !importRetryDue(events, now.Add(24*time.Hour)) {
		t.Fatal("a mirror outage must leave the import pending with a spaced retry")
	}
}

func TestImportRetrierDoesNotSettleFromBareSuccess(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.Config.Zotio.AutoImport = true
	readyPipeline(svc)
	id := seedReadyJobWithImportResult(t, svc, jobs, "wr_delivery_incomplete_receipt")
	if err := jobs.RecordEvent(ctx, id, "zotio.auto_import", map[string]any{"status": "applied", "parent_key": "PARENT01"}); err != nil {
		t.Fatal(err)
	}
	// Neither the old event nor another incomplete reply proves attachment.
	svc.AutoImporter = &fakeAutoImporter{status: "applied", parentKey: "PARENT01"}
	if err := svc.ImportRetrier().RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	row, err := jobs.Get(ctx, id)
	if err != nil || row.State != job.StateReady {
		t.Fatalf("unconfirmed attachment: job = %+v, err = %v", row, err)
	}
	events, err := jobs.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if status, _, _ := settledImport(events); status != "error" {
		t.Fatalf("unconfirmed attachment status = %q", status)
	}
}
