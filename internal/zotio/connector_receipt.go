// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package zotio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

const storedImportFound = "zotio found a previous stored import"

// errReceiptUnconfirmed is zotio's own answer that it cannot confirm the
// import. A malformed, mismatched or failed report is never this error.
var errReceiptUnconfirmed = errors.New("zotio import reconcile: entry 1 is unconfirmed in Zotero desktop")

func supportsReceipts(preflight *PreflightResult) bool {
	if preflight != nil {
		for _, c := range preflight.Capabilities {
			if c.Path == "import reconcile" && c.Operation == "read" {
				return true
			}
		}
	}
	return false
}

func storedImportReplay(raw json.RawMessage) bool {
	var refusal struct {
		Kind         string `json:"kind"`
		Precondition string `json:"precondition"`
	}
	return json.Unmarshal(raw, &refusal) == nil && refusal.Kind == "precondition_unmet" && refusal.Precondition == "stored_import_replay"
}

// attachmentUnconfirmed reports a connector create that saved the item and
// sent its PDF, but lost the reply or could not read the permanent keys back.
// Other committed conflicts stop before the PDF is sent.
func attachmentUnconfirmed(raw json.RawMessage) bool {
	evidence := committedCreateEvidence(raw)
	return stringField(evidence, "via") == "connector" && stringField(evidence, "recovery_target") == "parent_attachment_keys"
}

func connectorCreate(plan *Plan) bool {
	return plan.Route == "manifest_create" && plan.AttachmentMode == "stored" &&
		(planUsesConnector(plan) || storedImportReplay(plan.Preview))
}

func receiptArgs(plan *Plan) []string {
	return []string{"import", "reconcile", plan.ManifestPath, "--agent"}
}

// recoverStoredSave keeps the plan of a save that may have landed and asks
// zotio for its receipt at once.
func (s *Service) recoverStoredSave(ctx context.Context, plan *Plan, key string, raw json.RawMessage, cause string, supported bool) (*ApplyResult, error) {
	recorded := &ApplyResult{
		PlanID: plan.ID, JobID: plan.JobID, Status: "ambiguous", Zotio: raw,
		AppliedAt: s.now().UTC().Format(time.RFC3339), Error: cause,
	}
	if err := s.recordApply(context.WithoutCancel(ctx), key, recorded); err != nil {
		return nil, err
	}
	result, err := s.settleConnectorReceipt(ctx, plan, key, recorded, supported)
	if err != nil {
		return nil, err
	}
	return s.finishRecordedApply(ctx, plan, result)
}

func (s *Service) settleConnectorReceipt(ctx context.Context, plan *Plan, key string, recorded *ApplyResult, supported bool) (*ApplyResult, error) {
	if !supported {
		return nil, unconfirmedApplyError(plan.ID, recorded, "upgrade zotio to read the stored import receipt")
	}
	ledger := context.WithoutCancel(ctx)
	// A later downgrade must not turn a missing receipt into permission
	// to repeat a save claimed by an older build.
	if !recorded.receiptRequired {
		if _, err := s.Store.DB().ExecContext(ledger, `UPDATE exports SET result_json = json_set(result_json, '$.receipt_required', 1)
			WHERE kind = 'zotio_apply' AND idempotency_key = ? AND json_extract(result_json, '$.status') = 'ambiguous'
			  AND COALESCE(json_extract(result_json, '$.applied_at'), '') = ?`, key, recorded.AppliedAt); err != nil {
			return nil, err
		}
		recorded.receiptRequired = true
	}
	if err := s.verifyConnectorContent(plan); err != nil {
		return nil, unconfirmedApplyError(plan.ID, recorded, err.Error())
	}
	result, err := s.connectorReceipt(ctx, plan)
	if errors.Is(err, errReceiptUnconfirmed) && attachmentUnconfirmed(recorded.Zotio) && settleWindowElapsed(s.now(), recorded) {
		// The item exists, but a desktop that answers does not show its PDF.
		// Waiting longer cannot produce a receipt, so finish on that item.
		if gap, _ := s.desktopEvidenceGap(ctx); gap == "" {
			return nil, s.supersedeCommittedCreate(ledger, key, plan, recorded, "")
		}
	}
	if err != nil {
		return nil, unconfirmedApplyError(plan.ID, recorded, err.Error())
	}
	if err := s.replaceAmbiguousApply(ledger, key, recorded, result); err != nil {
		return nil, err
	}
	return result, nil
}

func (s *Service) connectorReceipt(ctx context.Context, plan *Plan) (*ApplyResult, error) {
	raw, err := s.CLI.RunJSON(ctx, receiptArgs(plan)...)
	if err != nil {
		// RunJSON can return a complete report even when the command failed.
		return nil, fmt.Errorf("zotio import reconcile: %w", err)
	}
	var report struct {
		Results []struct {
			Entry         int    `json:"entry"`
			Status        string `json:"status"`
			Key           string `json:"key"`
			AttachmentKey string `json:"attachment_key"`
		} `json:"results"`
	}
	if err := json.Unmarshal(raw, &report); err != nil {
		return nil, fmt.Errorf("decoding zotio import reconcile report: %w", err)
	}
	if len(report.Results) != 1 {
		return nil, fmt.Errorf("zotio import reconcile: expected one result, got %d", len(report.Results))
	}
	r := report.Results[0]
	if r.Entry != 1 {
		return nil, fmt.Errorf("zotio import reconcile: expected entry 1, got %d", r.Entry)
	}
	if r.Status == "unconfirmed" {
		return nil, errReceiptUnconfirmed
	}
	if r.Status != "confirmed" {
		return nil, fmt.Errorf("zotio import reconcile: entry 1 has status %q, expected confirmed", r.Status)
	}
	if !keyRE.MatchString(r.Key) || !keyRE.MatchString(r.AttachmentKey) || r.Key == r.AttachmentKey {
		return nil, fmt.Errorf("zotio import reconcile: confirmed entry 1 needs both key and attachment_key")
	}
	return &ApplyResult{
		PlanID:        plan.ID,
		JobID:         plan.JobID,
		Status:        "applied",
		ParentKey:     r.Key,
		AttachmentKey: r.AttachmentKey,
		AppliedAt:     s.now().UTC().Format(time.RFC3339),
		Zotio:         raw,
	}, nil
}
