// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package livecohort

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"papio/internal/api"
	"papio/internal/artifact"
	"papio/internal/job"
	"papio/internal/pdf"
)

// The imported transition can precede the auto-import event. Read the
// status and both item keys from ONE receipt, never from separate attempts.
// Neither a duplicate nor a no-op proves a new attachment was delivered.
func (r *Result) observeImport(detail *api.JobDetailV3) {
	r.ImportStatus = "opt_out"
	r.ImportReason = ""
	r.ZoteroReceipt = false
	if r.AutoImport {
		r.ImportStatus = "pending"
		if !detail.Job.Policy.AutoImport {
			r.ImportStatus = "opt_out"
			r.ImportReason = "job_policy"
		}
	}
	for i := len(detail.Events) - 1; i >= 0; i-- {
		event := detail.Events[i]
		d, _ := event["detail"].(map[string]any)
		if event["kind"] != "zotio.auto_import" && !(event["kind"] == "job.transition" && d["to"] == job.StateImported) {
			continue
		}
		r.ImportStatus, _ = d["status"].(string)
		r.ImportReason, _ = d["reason"].(string)
		if r.ImportReason == "" {
			r.ImportReason, _ = d["error_class"].(string)
		}
		if r.ImportStatus == "applied" {
			parent, _ := d["parent_key"].(string)
			attachment, _ := d["attachment_key"].(string)
			r.ZoteroReceipt = strings.TrimSpace(parent) != "" && strings.TrimSpace(attachment) != "" && parent != attachment
			if !r.ZoteroReceipt {
				r.ImportStatus = "unconfirmed"
			}
		}
		return
	}
	if detail.Job.State == job.StateImported {
		r.ImportStatus = "unconfirmed"
	}
}

func (r *Result) importPending() bool {
	if !r.AutoImport || r.FinalState != job.StateReady {
		return false
	}
	switch r.ImportStatus {
	case "applied", "no_op", "duplicate", "skipped", "unconfirmed", "opt_out":
		return false
	}
	return true
}

func (r *Result) observeArtifact(detail *api.JobDetailV3) {
	r.ArtifactSHA256 = detail.Job.ArtifactSHA256
	r.observeImport(detail)
	for _, event := range detail.Events {
		d, _ := event["detail"].(map[string]any)
		if d["sha256"] != r.ArtifactSHA256 {
			continue
		}
		switch event["kind"] {
		case "job.transition":
			if d["to"] == job.StateReady && d["source"] == "cache" {
				r.Cached = true
			}
		case job.ArtifactProducerEvent:
			r.Producer, _ = d["producer"].(string)
		}
	}
}

// Read only after settlement, so large PDFs are hashed once, not per poll.
func inspectEvidence(ctx context.Context, opts Options, pending []*Result) {
	// Ctrl-C ends polling, not the evidence for work already completed.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	for _, row := range pending {
		if !row.Outcome.ready() && !row.LateCompletion {
			continue
		}
		switch {
		case row.ArtifactSHA256 == "":
			row.VerificationNote = "no main artifact digest"
		case opts.Evidence == nil:
			row.VerificationNote = "no artifact inspector"
		default:
			if err := opts.Evidence.verify(ctx, row); err != nil {
				row.VerificationNote = err.Error()
				continue
			}
			row.VerifiedFullText = true
			row.Delivered = row.FolderReceipt || (row.AutoImport && row.ZoteroReceipt)
		}
	}
}

// Identity belongs to the main acquisition edge, never to the shared
// artifacts row. A cache hit carries the original accepted candidate. Require
// its validation of these bytes, not another candidate's report for the job.
func (s *StoreInspector) verify(ctx context.Context, r *Result) error {
	var size int64
	var identity, source, verdict string
	err := s.db.QueryRowContext(ctx, `
		SELECT a.size_bytes, COALESCE(ja.identity_result, ''), COALESCE(c.job_id, ''), COALESCE(v.outcome, ''),
		       EXISTS (SELECT 1 FROM managed_filings f WHERE f.job_id = j.id AND f.artifact_sha256 = a.sha256
		               AND f.state = 'filed' AND f.receipt_path <> '')
		  FROM jobs j
		  JOIN job_artifacts ja ON ja.job_id = j.id AND ja.role = 'main' AND ja.artifact_sha256 = j.artifact_sha256
		  JOIN artifacts a ON a.sha256 = ja.artifact_sha256
		  LEFT JOIN candidates c ON c.id = ja.candidate_id AND c.status = ?
		  LEFT JOIN job_artifacts origin ON origin.job_id = c.job_id AND origin.candidate_id = c.id
		       AND origin.artifact_sha256 = a.sha256 AND origin.role = 'main' AND origin.identity_result = 'pass'
		  LEFT JOIN validation_reports v ON v.job_id = origin.job_id AND v.candidate_id = c.id AND v.sha256 = a.sha256
		 WHERE j.id = ? AND j.state IN ('ready','imported') AND j.artifact_sha256 = ?
		   AND a.page_count > 0 AND a.text_chars > 0 AND a.encrypted = 0 AND a.has_active_content = 0`,
		job.CandidateAccepted, r.measuredJobID(), r.ArtifactSHA256).Scan(&size, &identity, &source, &verdict, &r.FolderReceipt)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("no matching readable main PDF record")
	}
	if err != nil {
		return fmt.Errorf("reading main PDF evidence: %w", err)
	}
	if identity != pdf.IdentityPass || verdict != "pass" {
		return fmt.Errorf("no matching validation pass (identity %q, validation %q)", identity, verdict)
	}
	if r.Cached != (source != r.measuredJobID()) {
		return errors.New("candidate ownership conflicts with cache evidence")
	}
	root := filepath.Join(filepath.Dir(s.path), "artifacts")
	path := filepath.Join(root, r.ArtifactSHA256+".pdf")
	if err := artifact.ConfineRegularFile(root, path); err != nil {
		return err
	}
	payload, err := pdf.ValidatePayloadFile(path, "application/pdf")
	if err != nil {
		return err
	}
	if !payload.OK {
		return errors.New(payload.Reason)
	}
	digest, n, err := artifact.HashFile(path)
	if err != nil {
		return err
	}
	if digest != r.ArtifactSHA256 || n != size {
		return errors.New("main PDF digest or size mismatch")
	}
	return nil
}
