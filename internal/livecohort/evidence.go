// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package livecohort

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"papio/internal/api"
	"papio/internal/artifact"
	"papio/internal/job"
	"papio/internal/pdf"
	"papio/internal/protocol"
)

// The imported transition can precede the auto-import event. Read the
// status and both item keys from ONE receipt, never from separate attempts.
// Neither a duplicate nor a no-op proves a new attachment was delivered.
func (r *Result) observeImport(detail *api.JobDetailV3) {
	// Only the explicit plan's own receipt can satisfy an audited import.
	if r.AuditedImport {
		return
	}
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
	r.observeBrowser(detail)
}

// Events arrive in sequence order. A return records a round trip, not who
// signed in. An adoption starts validation; it can still lose to another PDF.
func (r *Result) observeBrowser(detail *api.JobDetailV3) {
	r.AuthReturns, r.AuthToReadySecs, r.PermissionError = 0, nil, ""
	r.BrowserQueue = queueProgress{}
	r.AgentGateRefusals = nil
	r.Measurement = r.measure(detail)
	q := &r.BrowserQueue
	var usage modelUsage
	if r.CorrectedJobID != "" {
		r.PredecessorUsage = &r.originalModel
	}
	r.Cached, r.BrowserAdoption = false, false
	r.Producer, r.ProducerBasis, r.AdapterID, r.AdapterVersion = "", "", "", ""
	r.Interventions = nil
	r.ModelAdmission = detail.ModelAdmission()
	var lastReturn string
	var adopting, ready bool
	current := detail.CurrentAttemptEvents()
	r.EarlierUsage = &modelUsage{}
	for _, event := range detail.Events[:len(detail.Events)-len(current)] {
		r.EarlierUsage.observe(event)
	}
	for _, event := range current {
		d, _ := event["detail"].(map[string]any)
		if event["kind"] == job.ArtifactProducerEvent {
			if r.ArtifactSHA256 != "" && d["sha256"] == r.ArtifactSHA256 {
				r.Producer, _ = d["producer"].(string)
				r.ProducerBasis, _ = d["basis"].(string)
				// An adapter can also be visit context (e.g. adapter_stopped).
				// Only the producer record says who started the download.
				r.AdapterID, _ = d["adapter_id"].(string)
				r.AdapterVersion, _ = d["adapter_version"].(string)
				r.Interventions = nil
				if values, ok := d["interventions"].([]any); ok {
					r.Interventions = make([]job.Intervention, len(values))
					for i, value := range values {
						name, _ := value.(string)
						r.Interventions[i] = job.Intervention(name)
					}
				}
			}
			continue
		}
		if ready {
			continue
		}
		switch event["kind"] {
		case "browser.handoff_offered":
			q.Offers++
		case "browser.handoff_reoffered":
			q.Reoffers++
		case "browser.job_accept":
			switch d["disposition"] {
			case "queued":
				if id, _ := d["yield_offer_id"].(string); id != "" {
					q.PermissionYields++
				} else {
					q.QueuedAccepts++
				}
			case "driving", nil, "": // Legacy peers omit the driving disposition.
				q.DrivingAccepts++
				q.Promoted = q.QueuedAccepts > 0
			}
		case "browser.queue_hold":
			reason, _ := d["reason"].(string)
			if !protocol.IsQueueHoldReason(reason) {
				reason = "unknown"
			}
			q.QueueHolds++
			q.LatestHoldReason = reason
		case "browser.agent_gate_refused":
			gate, _ := d["gate"].(string)
			if !protocol.IsAgentGate(gate) {
				gate = "unknown"
			}
			if r.AgentGateRefusals == nil {
				r.AgentGateRefusals = make(map[string]int)
			}
			r.AgentGateRefusals[gate]++
		case "browser.page_capture":
			q.PageCaptures++
		case "browser.download_started":
			q.DownloadStarts++
		case "browser.download_complete":
			// Adoption can append a second, digest-only producer receipt.
			if d["download_id"] != nil {
				q.DownloadCompletions++
			}
		case "browser.auth_pending":
			q.AuthPending++
		case "browser.auth_returned":
			r.AuthReturns++
			lastReturn, _ = event["at"].(string)
		case "browser.error":
			code, _ := d["code"].(string)
			if code == "provider_permission_missing" || code == "provider_permission_lost" {
				q.PermissionErrors++
				if r.ArtifactSHA256 == "" {
					r.PermissionError = code
				}
			}
		case "job.transition":
			switch d["to"] {
			case job.StateValidating:
				adopting = d["reason"] == "adopt_browser_download"
			case job.StateReady:
				if r.ArtifactSHA256 == "" || d["sha256"] != r.ArtifactSHA256 {
					continue
				}
				ready = true
				r.Cached = d["source"] == "cache"
				r.BrowserAdoption = adopting && !r.Cached && d["from"] == job.StateValidating
				if lastReturn != "" {
					at, _ := event["at"].(string)
					start, startErr := time.Parse(time.RFC3339Nano, lastReturn)
					end, endErr := time.Parse(time.RFC3339Nano, at)
					if startErr == nil && endErr == nil && !end.Before(start) {
						seconds := int64(end.Sub(start) / time.Second)
						r.AuthToReadySecs = &seconds
					}
				}
			default:
				if d["reason"] != job.ReasonPublicationPresenceUnknown && d["reason"] != job.ReasonPublicationUnsettled {
					adopting = false
				}
			}
		default:
			usage.observe(event)
		}
	}
	q.ModelRequests, q.ModelDecisions = usage.Requests, usage.Decisions
	q.QueuedOnly = q.QueuedAccepts > 0 && q.DrivingAccepts == 0
}

// Read only after settlement, so large PDFs are hashed once, not per poll.
func inspectEvidence(ctx context.Context, opts Options, pending []*Result) {
	// Ctrl-C ends polling, not the evidence for work already completed.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	for _, row := range pending {
		if row.VerifiedFullText || row.VerificationNote != "" || (!row.Outcome.ready() && !row.LateCompletion) {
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
			row.Delivered = row.VerifiedDelivery()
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
		       COALESCE(c.browser_route, ''), COALESCE(c.session_evidence, ''),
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
		job.CandidateAccepted, r.measuredJobID(), r.ArtifactSHA256).Scan(
		&size, &identity, &source, &verdict, &r.BrowserRoute, &r.SessionEvidence, &r.FolderReceipt)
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
