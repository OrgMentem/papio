// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package livecohort

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"papio/internal/api"
	"papio/internal/bench"
	"papio/internal/job"
	"papio/internal/zotio"
)

func validDeliveryExecutable(path string) bool {
	return filepath.IsAbs(path) && strings.TrimSpace(path) == path
}

// CheckAuditedDelivery checks the running daemon, not the client's PATH. A
// successful check says nothing about which library the operator selected.
func CheckAuditedDelivery(ctx context.Context, caller Caller, executable string) error {
	if !validDeliveryExecutable(executable) {
		return errors.New("audited import requires an absolute zotio executable path")
	}
	var check zotio.DeliveryCheck
	if err := caller.Call(ctx, "zotio.preflight_delivery_v1", struct{}{}, &check); err != nil {
		return errors.New("zotio delivery preflight failed")
	}
	switch {
	case check.Executable != executable:
		return errors.New("zotio executable differs from the selected path")
	case check.AttachmentMode != "stored" || check.NewItemVia != "connector" || check.ExistingItemVia != "connector":
		return errors.New("zotio must store new and existing attachments through the connector")
	case check.Connector != "ready":
		return errors.New("Zotero connector is not ready")
	}
	return nil
}

// One worker owns the evidence and filing fields of each selected ready row
// until join. Each key settles once, so the queue can never block a poll.
type auditedFiling struct {
	queue chan *Result
	done  chan struct{}
}

func startAuditedFiling(ctx context.Context, opts Options, citations map[string]bench.Request) *auditedFiling {
	if len(opts.AuditedImportKeys) == 0 {
		return nil
	}
	f := &auditedFiling{queue: make(chan *Result, len(opts.AuditedImportKeys)), done: make(chan struct{})}
	go func() {
		defer close(f.done)
		for row := range f.queue {
			if ctx.Err() != nil {
				row.ImportReason = "cancelled"
				continue
			}
			inspectEvidence(ctx, opts, []*Result{row})
			if !row.VerifiedFullText {
				row.ImportReason = "unverified_artifact"
				continue
			}
			row.Audit = opts.Evidence.AuditRetained(ctx, row.ArtifactSHA256, citations[row.Key])
			if !freshMatch(*row) {
				row.ImportReason = "independent_audit_failed"
				continue
			}
			fileAudited(ctx, opts, row)
		}
	}()
	return f
}

func (f *auditedFiling) enqueue(row *Result, detail *api.JobDetailV3, late bool) {
	row.Verdict = row.ExpectedVerdict()
	switch {
	case row.ImportReason == "ambiguous_submission":
		return
	case late || row.LateCompletion:
		row.ImportReason = "late_completion"
	case row.Cached:
		row.ImportReason = "cached"
	case row.FinalState != job.StateReady || detail.Job.Policy.AutoImport:
		row.ImportReason = "not_exclusively_ready"
	case !row.CreatedByRun || row.JobID == "" || detail.Job.ID != row.measuredJobID() ||
		(row.CorrectedJobID == "" && detail.Job.WorkRequestID != row.RequestID):
		row.ImportReason = "job_mismatch"
	case row.Verdict == VerdictWrongAccept:
		row.ImportReason = "wrong_accept"
	default:
		f.queue <- row
	}
}

func (f *auditedFiling) join() {
	if f != nil {
		close(f.queue)
		<-f.done
	}
}

func fileAudited(ctx context.Context, opts Options, row *Result) {
	if ctx.Err() != nil {
		row.ImportReason = "cancelled"
		return
	}
	// Refuse a reused request id or any earlier filing attempt. observeJob
	// has already proven the link if a correction changed the measured id.
	var ready bool
	err := opts.Evidence.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM jobs j JOIN jobs original ON original.id = ?
		WHERE original.work_request_id = ? AND j.id = ? AND j.state = 'ready'
		  AND j.artifact_sha256 = ? AND j.acquisition_disposition = 'active'
		  AND COALESCE(json_extract(j.policy_json, '$.auto_import'), 0) = 0
		  AND NOT EXISTS (SELECT 1 FROM jobs other WHERE other.work_request_id = original.work_request_id AND other.id != original.id)
		  AND NOT EXISTS (SELECT 1 FROM exports e WHERE e.job_id = j.id AND e.kind IN ('zotio_plan','zotio_apply'))
	)`, row.JobID, row.RequestID, row.measuredJobID(), row.ArtifactSHA256).Scan(&ready)
	if err != nil || !ready {
		row.ImportReason = "ambiguous_job_or_prior_delivery"
		return
	}
	if err := CheckAuditedDelivery(ctx, opts.Caller, opts.DeliveryExecutable); err != nil {
		row.ImportReason = err.Error()
		return
	}
	if ctx.Err() != nil {
		row.ImportReason = "cancelled"
		return
	}
	plan := auditedPlan(ctx, opts, row)
	if ctx.Err() != nil {
		row.ImportReason = "cancelled"
		return
	}
	if plan == nil {
		row.ImportReason = "unconfirmed_plan"
		return
	}
	row.ImportPlanID = plan.ID
	// A duplicate or a receipt-only plan describes an earlier library
	// entry, not a new delivery by this run.
	via := slices.Index(plan.ApplyArgs, "--via")
	if plan.Route == "manifest_duplicate" || via < 0 || via+1 >= len(plan.ApplyArgs) || plan.ApplyArgs[via+1] != "connector" {
		row.ImportReason = "not_a_new_connector_delivery"
		return
	}
	params := map[string]string{"plan_id": plan.ID, "confirmation_sha256": plan.ConfirmationSHA256}
	var reply zotio.ApplyResult
	err = opts.Caller.Call(ctx, "zotio.apply", params, &reply)
	// Only a lost answer permits replay, never a refusal or a contradictory
	// receipt. The daemon keys its durable claim by this exact pair. Never
	// plan again, and never start a write on a detached context.
	if err != nil && !isRefusal(err) && ctx.Err() == nil {
		reply = zotio.ApplyResult{}
		err = opts.Caller.Call(ctx, "zotio.apply", params, &reply)
	}
	row.ImportStatus, row.ImportReason = "unconfirmed", "unconfirmed_apply"
	stored, state := opts.Evidence.recordedDelivery(ctx, plan)
	if state == job.StateImported {
		row.FinalState = state
	}
	if stored == nil || stored.JobID != plan.JobID || stored.PlanID != plan.ID || stored.Error != "" {
		return
	}
	if err == nil && (reply.PlanID != stored.PlanID || reply.JobID != stored.JobID || reply.Status != stored.Status ||
		reply.ParentKey != stored.ParentKey || reply.AttachmentKey != stored.AttachmentKey || reply.Error != "") {
		row.ImportReason = "receipt_mismatch"
		return
	}
	switch stored.Status {
	case "duplicate", "no_op":
		row.ImportStatus, row.ImportReason = stored.Status, ""
	case "applied":
		if !zotio.ValidCollectionKey(stored.ParentKey) || !zotio.ValidCollectionKey(stored.AttachmentKey) ||
			stored.ParentKey == stored.AttachmentKey || (plan.ExpectedParentKey != "" && stored.ParentKey != plan.ExpectedParentKey) {
			row.ImportReason = "receipt_mismatch"
			return
		}
		row.ImportStatus, row.ImportReason = "applied", ""
		row.ZoteroReceipt = true
		row.Delivered = row.VerifiedDelivery()
	}
}

// Even if the preview reply was lost, only a single newly recorded plan
// can authorize an apply. LoadPlan recomputes the confirmation digest from
// the immutable file. Do not trust a digest merely because it looks valid.
func auditedPlan(ctx context.Context, opts Options, row *Result) *zotio.Plan {
	var result struct {
		Plans []*zotio.Plan `json:"plans"`
	}
	id := row.measuredJobID()
	err := opts.Caller.Call(ctx, "zotio.plan", map[string][]string{"job_ids": {id}}, &result)
	if ctx.Err() != nil || isRefusal(err) || (err == nil && (len(result.Plans) != 1 || result.Plans[0] == nil)) {
		return nil
	}
	var planID, digest string
	s := opts.Evidence
	if e := s.db.QueryRowContext(ctx, `SELECT json_extract(e.result_json, '$.id'), json_extract(e.result_json, '$.confirmation_sha256')
		FROM exports e JOIN jobs j ON j.id = e.job_id
		WHERE j.id = ? AND j.state = 'ready' AND j.artifact_sha256 = ? AND e.kind = 'zotio_plan'
		  AND json_extract(e.result_json, '$.job_id') = j.id AND json_extract(e.result_json, '$.artifact_sha256') = j.artifact_sha256
		  AND NOT EXISTS (SELECT 1 FROM exports other WHERE other.job_id = j.id AND other.id != e.id AND other.kind IN ('zotio_plan','zotio_apply'))`,
		id, row.ArtifactSHA256).Scan(&planID, &digest); e != nil {
		return nil
	}
	loader := zotio.Service{DataDir: filepath.Dir(s.path)}
	plan, loadErr := loader.LoadPlan(planID)
	if loadErr != nil || plan.ConfirmationSHA256 != digest || plan.JobID != id || plan.ArtifactSHA256 != row.ArtifactSHA256 || plan.AttachmentMode != "stored" {
		return nil
	}
	if err == nil {
		p := result.Plans[0]
		if p.ID != plan.ID || p.ConfirmationSHA256 != digest || p.JobID != id || p.ArtifactSHA256 != plan.ArtifactSHA256 ||
			p.AttachmentMode != plan.AttachmentMode || p.Route != plan.Route || p.ExpectedParentKey != plan.ExpectedParentKey ||
			p.SchemaVersion != plan.SchemaVersion || !slices.Equal(p.ApplyArgs, plan.ApplyArgs) {
			return nil
		}
	}
	return plan
}

// A job transition alone lacks a plan id. Read the exact claim instead,
// including on Ctrl-C. An in-flight save may still commit after the socket
// closed. Wait only for that claim, never infer a receipt from job state.
func (s *StoreInspector) recordedDelivery(ctx context.Context, plan *zotio.Plan) (*zotio.ApplyResult, string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reconcileTimeout)
	defer cancel()
	key := "zotio_apply:" + plan.ID + ":" + plan.ConfirmationSHA256
	for {
		var state string
		var raw sql.NullString
		err := s.db.QueryRowContext(ctx, `SELECT j.state, e.result_json FROM jobs j
			LEFT JOIN exports e ON e.job_id = j.id AND e.kind = 'zotio_apply' AND e.idempotency_key = ?
			WHERE j.id = ? AND j.artifact_sha256 = ? AND j.state IN ('ready','imported')
			  AND NOT EXISTS (SELECT 1 FROM exports other WHERE other.job_id = j.id AND other.kind = 'zotio_apply' AND other.id != e.id)`,
			key, plan.JobID, plan.ArtifactSHA256).Scan(&state, &raw)
		var receipt zotio.ApplyResult
		if err != nil || !raw.Valid || json.Unmarshal([]byte(raw.String), &receipt) != nil {
			return nil, state
		}
		if receipt.Status != "in_progress" {
			return &receipt, state
		}
		select {
		case <-ctx.Done():
			return nil, state
		case <-time.After(reconcilePoll):
		}
	}
}
