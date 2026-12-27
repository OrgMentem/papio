// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package zotio

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"papio/internal/job"
	"papio/internal/store"
	"papio/internal/store/storetest"
)

func TestDeliveryRequiresCurrentVerifiedMainPDF(t *testing.T) {
	ctx := context.Background()
	dir := storetest.DataDir(t)
	db, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, id := range []string{"active", "confirmed", "encrypted", "other", "supplement", "optedout"} {
		seedImportBackfillJob(t, ctx, db, id, store.Now(), id != "optedout", "pass", "")
	}
	for _, query := range []string{
		`UPDATE job_artifacts SET identity_result = 'user_confirmed' WHERE job_id = 'confirmed'`,
		`UPDATE artifacts SET encrypted = 1 WHERE sha256 = 'encryptedsha'`,
		`UPDATE artifacts SET has_active_content = 1 WHERE sha256 = 'activesha'`,
		`UPDATE jobs SET artifact_sha256 = 'confirmedsha' WHERE id = 'other'`,
		`UPDATE job_artifacts SET role = 'supplement' WHERE job_id = 'supplement'`,
	} {
		if _, err := db.DB().ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	ids, err := ReadyAutoImportIDs(ctx, db, "", 10)
	if err != nil || !slices.Equal(ids, []string{"confirmed"}) {
		t.Fatalf("automatic queue = %v, %v; want only the confirmed main PDF", ids, err)
	}
	svc := importBackfillService(t, dir, db, nil)
	items, _, err := svc.listImportBackfillCandidates(ctx, false, "", 10)
	if err != nil || len(items) != 1 || items[0].JobID != "confirmed" {
		t.Fatalf("backfill = %+v, %v; want the same verified PDF", items, err)
	}
}

func TestDeliveryResumesAmbiguousApplyAcrossModeChange(t *testing.T) {
	ctx := context.Background()
	cli := &planCLI{manifest: reconcileManifest, preview: reconcilePreview, applyErr: context.DeadlineExceeded}
	svc, id := readyPlanService(t, "", cli)
	plans, err := svc.PlanJobs(ctx, []string{id})
	if err != nil {
		t.Fatal(err)
	}
	plan := plans[0]
	if _, err := svc.Apply(ctx, plan.ID, plan.ConfirmationSHA256); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("interrupted apply: %v", err)
	}
	// The restarted process has a different cache key. The original apply
	// landed: settle its reservation, not just the job's lifecycle.
	svc.AttachmentMode = "linked-file"
	cli.applyErr = nil
	cli.found = reconcileFound
	cli.missing = func() ([]MissingPDFItem, error) { return nil, nil }
	status, parent, _, err := svc.PlanAndApply(ctx, id)
	if err != nil || status != "duplicate" || parent != "AB12CD34" || cli.applyCalls != 1 || recordedStatus(t, svc, plan) != "duplicate" {
		t.Fatalf("recovery = %s, %s, %v; applies = %d", status, parent, err, cli.applyCalls)
	}
}

func TestDeliveryRepairsLegacyNoOpWithoutPDF(t *testing.T) {
	ctx := context.Background()
	cli := &planCLI{
		preview: reconcilePreview, apply: reconcileAttached,
		missing: func() ([]MissingPDFItem, error) { return []MissingPDFItem{{Key: "AB12CD34"}}, nil },
	}
	svc, id := readyPlanService(t, "AB12CD34", cli)
	plans, err := svc.PlanJobs(ctx, []string{id})
	if err != nil {
		t.Fatal(err)
	}
	plan := plans[0]
	if _, err := svc.Store.DB().ExecContext(ctx, `
		INSERT INTO exports (job_id, kind, idempotency_key, created_at, result_json)
		VALUES (?, 'zotio_apply', ?, ?, json_object('plan_id', ?, 'job_id', ?, 'status', 'no_op',
			'parent_key', 'AB12CD34', 'applied_at', '2020-01-01T00:00:00Z'))`,
		id, applyKey(plan), store.Now(), plan.ID, id); err != nil {
		t.Fatal(err)
	}
	status, _, attachment, err := svc.PlanAndApply(ctx, id)
	if err != nil || status != "applied" || attachment != "AT56CH90" || cli.applyCalls != 1 {
		t.Fatalf("legacy repair = %s %s, %v; applies = %d", status, attachment, err, cli.applyCalls)
	}
}

func TestDeliveryUsesExistingParentInsteadOfCreatingAnother(t *testing.T) {
	cli := &planCLI{
		found: reconcileFound, manifest: reconcileManifest, preview: reconcilePreview, apply: reconcileAttached,
		missing: func() ([]MissingPDFItem, error) { return []MissingPDFItem{{Key: "AB12CD34"}}, nil },
	}
	svc, id := readyPlanService(t, "", cli)
	status, parent, attachment, err := svc.PlanAndApply(context.Background(), id)
	if err != nil || status != "applied" || parent != "AB12CD34" || attachment != "AT56CH90" ||
		cli.applyCalls != 1 || !strings.Contains(strings.Join(cli.applyArgs, " "), "attachments add AB12CD34") {
		t.Fatalf("delivery = %s %s %s, %v; args = %v", status, parent, attachment, err, cli.applyArgs)
	}
}

func TestDeliveryRefusesUnconfirmedAttachment(t *testing.T) {
	for name, receipt := range map[string]string{
		"zero operations": `{"summary":{"applied":0,"no_op":0},"items":[]}`,
		"still missing":   `{"summary":{"no_op":1},"items":[{"key":"AB12CD34","status":"no_op"}]}`,
		"wrong parent":    `{"summary":{"applied":1},"items":[{"key":"WRONG001","status":"applied","reason":{"item_key":"AT56CH90"}}]}`,
		"same key":        `{"summary":{"applied":1},"items":[{"key":"AB12CD34","status":"applied","reason":{"item_key":"AB12CD34"}}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			cli := &planCLI{
				preview: reconcilePreview, apply: `{"ok":true,"mode":"apply","result":` + receipt + `}`,
				missing: func() ([]MissingPDFItem, error) { return []MissingPDFItem{{Key: "AB12CD34"}}, nil },
			}
			svc, id := readyPlanService(t, "AB12CD34", cli)
			for range 2 {
				_, _, _, err := svc.PlanAndApply(context.Background(), id)
				if !isUnconfirmed(err) || jobState(t, svc, id) != job.StateReady || cli.applyCalls != 1 {
					t.Fatalf("unconfirmed PDF: %v, applies = %d; want ready and no second save", err, cli.applyCalls)
				}
			}
		})
	}
}

func TestDeliveryDoesNotTrustStaleOrMissingOwnership(t *testing.T) {
	ctx := context.Background()
	for _, key := range []string{"", "AB12CD34"} {
		cli := &fakeCLI{
			syncErr: errors.New("offline"),
			find:    map[string]json.RawMessage{"doi:10.1002/example": json.RawMessage(reconcileFound)},
			details: map[string]*Item{"AB12CD34": {Key: "AB12CD34"}},
		}
		svc, id := readyPlanService(t, key, cli)
		if status, _, _, err := svc.PlanAndApply(ctx, id); err == nil || status == "duplicate" || jobState(t, svc, id) != job.StateReady {
			t.Fatalf("stale item %q: status = %q, err = %v; want no delivery", key, status, err)
		}
	}
	client := &Client{Executable: "zotio", Exec: func(context.Context, ...string) ([]byte, error) {
		return []byte(`{"results":null}`), nil
	}}
	if _, err := client.MissingPDFKeys(ctx, []string{"AB12CD34"}); err == nil {
		t.Fatal("null missing-PDF results read as an empty queue")
	}
	if _, err := client.GetItem(ctx, "AB12CD34"); err == nil {
		t.Fatal("null item read as a live parent")
	}
}
