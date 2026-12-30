// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package livecohort

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"papio/internal/api"
	"papio/internal/bench"
	"papio/internal/ipc"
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

func (f *auditedFiling) enqueue(row *Result, detail *api.JobDetailV3) {
	row.Verdict = row.ExpectedVerdict()
	switch {
	case row.ImportReason == "ambiguous_submission":
		return
	case row.LateCompletion:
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

// The worker verifies bytes as soon as the job reaches ready. Managed
// filing can finish during the audit or import. Refresh just that receipt
// at the same point as the other rows, without hashing the PDF again.
func (s *StoreInspector) refreshFolderReceipts(ctx context.Context, pending []*Result) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	for _, row := range pending {
		if !row.VerifiedFullText || row.FolderReceipt {
			continue
		}
		var filed bool
		err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM managed_filings WHERE job_id = ? AND artifact_sha256 = ?
			  AND state = 'filed' AND receipt_path <> ''
		)`, row.measuredJobID(), row.ArtifactSHA256).Scan(&filed)
		if err == nil && filed {
			row.FolderReceipt = true
			row.Delivered = row.VerifiedDelivery()
		}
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
	row.ImportReason = "unconfirmed_plan"
	plan := auditedPlan(ctx, opts, row)
	if ctx.Err() != nil {
		row.ImportReason = "cancelled"
		return
	}
	if plan == nil {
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
	// A second apply can claim a missing or failed attempt. Reconcile a
	// lost answer only by reading the first call's exact durable claim.
	row.ImportStatus, row.ImportReason = "unconfirmed", "unconfirmed_apply"
	stored, state := opts.Evidence.recordedDelivery(ctx, plan)
	if state == job.StateImported {
		row.FinalState = state
	}
	if stored == nil || stored.JobID != plan.JobID || stored.PlanID != plan.ID || stored.Error != "" {
		return
	}
	// A competing apply can own this claim and cause our RPC to fail.
	// Its receipt does not turn a refusal into a delivery by this run.
	if err != nil && !lostDeliveryReply(err) && !errors.Is(err, context.Canceled) {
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

// A strict IPC decode failure is a bad answer, not a lost one.
func lostDeliveryReply(err error) bool {
	var op *net.OpError
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ipc.ErrEmptyMessage) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &op) && op.Op == "read"
}

// recordPlan writes json.Marshal(plan). Compare the whole confirmation,
// including the destination and manifest, not just the claimed digest.
func matchesRecordedPlan(plan *zotio.Plan, recorded string) bool {
	encoded, err := json.Marshal(plan)
	return err == nil && string(encoded) == recorded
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
	if ctx.Err() != nil || (err != nil && !lostDeliveryReply(err)) || (err == nil && (len(result.Plans) != 1 || result.Plans[0] == nil)) {
		return nil
	}
	// Planning can span a daemon restart. The confirmation digest binds
	// the argv, but not the executable that will run it.
	if checkErr := CheckAuditedDelivery(ctx, opts.Caller, opts.DeliveryExecutable); checkErr != nil {
		row.ImportReason = checkErr.Error()
		return nil
	}
	var planID, recorded string
	s := opts.Evidence
	if e := s.db.QueryRowContext(ctx, `SELECT json_extract(e.result_json, '$.id'), e.result_json
		FROM exports e JOIN jobs j ON j.id = e.job_id
		WHERE j.id = ? AND j.state = 'ready' AND j.artifact_sha256 = ? AND e.kind = 'zotio_plan'
		  AND j.acquisition_disposition = 'active' AND COALESCE(json_extract(j.policy_json, '$.auto_import'), 0) = 0
		  AND NOT EXISTS (SELECT 1 FROM exports other WHERE other.job_id = j.id AND other.id != e.id AND other.kind IN ('zotio_plan','zotio_apply'))`,
		id, row.ArtifactSHA256).Scan(&planID, &recorded); e != nil {
		return nil
	}
	loader := zotio.Service{DataDir: filepath.Dir(s.path)}
	plan, loadErr := loader.LoadPlan(planID)
	if loadErr != nil || plan.JobID != id || plan.ArtifactSHA256 != row.ArtifactSHA256 || plan.AttachmentMode != "stored" ||
		!matchesRecordedPlan(plan, recorded) || (err == nil && !matchesRecordedPlan(result.Plans[0], recorded)) {
		return nil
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
