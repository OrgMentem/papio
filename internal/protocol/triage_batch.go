// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package protocol

import (
	"fmt"
	"regexp"
	"strings"
)

const (
	// TriageDecideBatchFeature gates the triage_decide_batch message pair.
	TriageDecideBatchFeature = "triage_decide_batch_v1"
	// A host can understand batches and single retries without understanding
	// the new batch op or snapshot request version.
	TriageBatchRetryFeature      = "triage_batch_retry_v1"
	TriageSnapshotSchema6Feature = "triage_snapshot_schema_v6"

	// MaxTriageDecideBatch, MaxTriageBatchItemIDChars and
	// MaxTriageBatchDetailChars bound one batch so that the largest legal
	// request and the largest legal result both fit MaxBrowserMessageBytes,
	// even when every character takes the six bytes of a JSON \u escape:
	// 50 * (512 + 200) * 6 is about 209 KiB of the 256 KiB cap.
	MaxTriageDecideBatch      = 50
	MaxTriageBatchItemIDChars = 512
	MaxTriageBatchDetailChars = 200

	triageBatchHitPrefix = "hit:"
)

var triageBatchActionIDRE = regexp.MustCompile(`^action:[1-9][0-9]{0,15}$`)

// TriageDecideBatchPayload carries decisions on several inbox items. Each entry
// is applied on its own and gets its own outcome. It is a new message type, not
// a field on triage_decide, because both parsers reject unknown fields.
type TriageDecideBatchPayload struct {
	RequestID string                   `json:"request_id"`
	Entries   []TriageDecideBatchEntry `json:"entries"`
}

// TriageDecideBatchEntry is one decision. A watch hit ("hit:") takes acquire or
// dismiss and has no revision: its pending digest rows are the guard, and a
// dismiss answers every watch that found the work. A human action ("action:")
// takes dismiss, retry or reject with the revision the user saw. Accept is
// absent on purpose: each accept is bound to the SHA-256 of a viewed file.
type TriageDecideBatchEntry struct {
	ItemID           string `json:"item_id"`
	Op               string `json:"op"`
	ExpectedRevision *int64 `json:"expected_revision,omitempty"`
}

// TriageDecideBatchResultPayload reports one outcome per entry, in request
// order.
type TriageDecideBatchResultPayload struct {
	RequestID string                         `json:"request_id"`
	Results   []TriageDecideBatchEntryResult `json:"results"`
}

// TriageDecideBatchEntryResult is the outcome of one batch entry, with the
// outcome vocabulary of triage_decide_result.
type TriageDecideBatchEntryResult struct {
	ItemID  string `json:"item_id"`
	Outcome string `json:"outcome"`
	Detail  string `json:"detail,omitempty"`
}

func validateTriageBatchItemID(what, value string) (isAction bool, err error) {
	if err := validateTriageText(what, value, MaxTriageBatchItemIDChars); err != nil {
		return false, err
	}
	if triageBatchActionIDRE.MatchString(value) {
		return true, nil
	}
	if strings.HasPrefix(value, triageBatchHitPrefix) && len(value) > len(triageBatchHitPrefix) {
		return false, nil
	}
	return false, fmt.Errorf("%s must name a watch hit or a human action", what)
}

func (p *TriageDecideBatchPayload) validate() error {
	const what = "triage_decide_batch"
	if err := validateCorrelationID(what+".request_id", p.RequestID); err != nil {
		return err
	}
	if len(p.Entries) == 0 || len(p.Entries) > MaxTriageDecideBatch {
		return fmt.Errorf("%s.entries must hold 1 to %d entries", what, MaxTriageDecideBatch)
	}
	seen := make(map[string]bool, len(p.Entries))
	for _, entry := range p.Entries {
		isAction, err := validateTriageBatchItemID(what+".item_id", entry.ItemID)
		if err != nil {
			return err
		}
		if seen[entry.ItemID] {
			return fmt.Errorf("%s.entries names an item twice", what)
		}
		seen[entry.ItemID] = true
		if !isAction {
			if err := enumRequired(what+".op", entry.Op, "acquire", "dismiss"); err != nil {
				return err
			}
			if entry.ExpectedRevision != nil {
				return fmt.Errorf("%s.expected_revision is only valid for a human action", what)
			}
			continue
		}
		if err := enumRequired(what+".op", entry.Op, "dismiss", "reject", "retry"); err != nil {
			return err
		}
		if entry.ExpectedRevision == nil || *entry.ExpectedRevision <= 0 || *entry.ExpectedRevision > MaxBrowserInteger {
			return fmt.Errorf("%s.expected_revision is required for a human action", what)
		}
	}
	return nil
}

func (p *TriageDecideBatchResultPayload) validate() error {
	const what = "triage_decide_batch_result"
	if err := validateCorrelationID(what+".request_id", p.RequestID); err != nil {
		return err
	}
	if len(p.Results) == 0 || len(p.Results) > MaxTriageDecideBatch {
		return fmt.Errorf("%s.results must hold 1 to %d results", what, MaxTriageDecideBatch)
	}
	seen := make(map[string]bool, len(p.Results))
	for _, result := range p.Results {
		if _, err := validateTriageBatchItemID(what+".item_id", result.ItemID); err != nil {
			return err
		}
		if seen[result.ItemID] {
			return fmt.Errorf("%s.results names an item twice", what)
		}
		seen[result.ItemID] = true
		if err := enumRequired(what+".outcome", result.Outcome, "applied", "already_applied", "conflict", "error"); err != nil {
			return err
		}
		if err := validateTriageText(what+".detail", result.Detail, MaxTriageBatchDetailChars); err != nil {
			return err
		}
	}
	return nil
}
