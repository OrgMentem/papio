// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package protocol

import (
	"encoding/json"
	"fmt"
	"regexp"
)

// UnavailableRecoveryFeature gates the history page's list of papers papio
// could not get (unavailable_list_request/response) and its file picker
// (pdf_supply_request/result). An extension that does not see it sends
// neither frame.
const UnavailableRecoveryFeature = "unavailable_recovery_v1"

// TriageRetryFeature gates the inbox's retry: a triage_decide with op "retry"
// and expected_revision. An extension that does not see it offers no retry.
const TriageRetryFeature = "triage_retry_v1"

// MaxUnavailableItems and MaxUnavailableNextSteps bound one list response.
const (
	MaxUnavailableItems     = 25
	MaxUnavailableNextSteps = 6
)

// PDF supply outcomes. Refused means papio did not take the file and the job
// is unchanged; error means papio could not finish and Detail says why.
const (
	PdfSupplyAccepted    = "accepted"
	PdfSupplyNeedsReview = "needs_review"
	PdfSupplyRejected    = "rejected"
	PdfSupplyRefused     = "refused"
	PdfSupplyError       = "error"
)

// pdfSupplyFilenameRE admits only the name papio's own picker generates, so a
// frame can never carry a path.
var pdfSupplyFilenameRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}( \([0-9]{1,4}\))?\.pdf$`)

// UnavailableListRequestPayload asks for the papers papio could not get,
// newest first, after the first Offset of them.
type UnavailableListRequestPayload struct {
	RequestID string `json:"request_id"`
	Offset    int64  `json:"offset,omitempty"`
}

// UnavailableNextStep mirrors errcat.NextStep on the wire. Kind is open: a
// reader shows the text of a kind it does not know.
type UnavailableNextStep struct {
	Kind    string `json:"kind"`
	Text    string `json:"text"`
	Command string `json:"command,omitempty"`
	At      string `json:"at,omitempty"`
}

// UnavailableItem is one paper papio could not get, with why and what next.
type UnavailableItem struct {
	JobID      string                `json:"job_id"`
	Title      string                `json:"title"`
	Identifier string                `json:"identifier,omitempty"`
	SettledAt  string                `json:"settled_at"`
	Category   string                `json:"category,omitempty"`
	Guidance   string                `json:"guidance,omitempty"`
	NextSteps  []UnavailableNextStep `json:"next_steps"`
}

// UnavailableListResponsePayload is one page of MaxUnavailableItems papers.
// Total counts all of them, so a page can say the list is not complete.
type UnavailableListResponsePayload struct {
	RequestID   string            `json:"request_id"`
	GeneratedAt string            `json:"generated_at"`
	Total       int64             `json:"total"`
	Items       []UnavailableItem `json:"items"`
}

// PdfSupplyRequestPayload names a file the picker saved under the adoption
// root's reserved supplied/<job_id>/ directory. No PDF bytes cross native
// messaging (ADR-0020).
type PdfSupplyRequestPayload struct {
	RequestID string `json:"request_id"`
	JobID     string `json:"job_id"`
	Filename  string `json:"filename"`
}

// PdfSupplyResultPayload reports what papio did with the file. State is the
// job's state afterwards, when papio could read it.
type PdfSupplyResultPayload struct {
	RequestID string `json:"request_id"`
	JobID     string `json:"job_id"`
	Outcome   string `json:"outcome"`
	State     string `json:"state,omitempty"`
	Detail    string `json:"detail,omitempty"`
}

// decodeUnavailableRecovery decodes the payload of one of the four messages.
func decodeUnavailableRecovery(msgType string, data []byte, fields map[string]json.RawMessage) (any, error) {
	var payload interface{ validate() error }
	var required []string
	switch msgType {
	case MsgUnavailableListRequest:
		payload, required = &UnavailableListRequestPayload{}, []string{"request_id"}
	case MsgUnavailableListResponse:
		payload, required = &UnavailableListResponsePayload{}, []string{"request_id", "generated_at", "total", "items"}
	case MsgPdfSupplyRequest:
		payload, required = &PdfSupplyRequestPayload{}, []string{"request_id", "job_id", "filename"}
	case MsgPdfSupplyResult:
		payload, required = &PdfSupplyResultPayload{}, []string{"request_id", "job_id", "outcome"}
	default:
		return nil, fmt.Errorf("%s is not an unavailable-recovery message", msgType)
	}
	if err := decodeTriagePayload(data, fields, msgType, required, payload); err != nil {
		return nil, err
	}
	return payload, payload.validate()
}

func (p *UnavailableListRequestPayload) validate() error {
	if p.Offset < 0 || p.Offset > MaxBrowserInteger {
		return fmt.Errorf("unavailable_list_request.offset must be in range 0..%d", MaxBrowserInteger)
	}
	return validateCorrelationID("unavailable_list_request.request_id", p.RequestID)
}

func (p *UnavailableListResponsePayload) validate() error {
	const what = "unavailable_list_response"
	if err := validateCorrelationID(what+".request_id", p.RequestID); err != nil {
		return err
	}
	if err := validateTriageTime(what+".generated_at", p.GeneratedAt); err != nil {
		return err
	}
	if len(p.Items) > MaxUnavailableItems {
		return fmt.Errorf("%s.items capped at %d", what, MaxUnavailableItems)
	}
	if p.Total < int64(len(p.Items)) || p.Total > MaxBrowserInteger {
		return fmt.Errorf("%s.total must be in range %d..%d", what, len(p.Items), MaxBrowserInteger)
	}
	for _, item := range p.Items {
		if !requestIDRE.MatchString(item.JobID) {
			return fmt.Errorf("%s.item.job_id is invalid", what)
		}
		if err := validateTriageTime(what+".item.settled_at", item.SettledAt); err != nil {
			return err
		}
		if err := requiredText(what+".item.title", item.Title, 500); err != nil {
			return err
		}
		if err := validateTriageText(what+".item.identifier", item.Identifier, 300); err != nil {
			return err
		}
		if err := validateTriageText(what+".item.category", item.Category, 100); err != nil {
			return err
		}
		if err := validateTriageText(what+".item.guidance", item.Guidance, 1000); err != nil {
			return err
		}
		if item.NextSteps == nil || len(item.NextSteps) > MaxUnavailableNextSteps {
			return fmt.Errorf("%s.item.next_steps must be a list of at most %d", what, MaxUnavailableNextSteps)
		}
		for _, step := range item.NextSteps {
			if err := requiredText(what+".next_step.kind", step.Kind, 40); err != nil {
				return err
			}
			if err := requiredText(what+".next_step.text", step.Text, 1000); err != nil {
				return err
			}
			if err := validateTriageText(what+".next_step.command", step.Command, 300); err != nil {
				return err
			}
			if step.At != "" {
				if err := validateTriageTime(what+".next_step.at", step.At); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (p *PdfSupplyRequestPayload) validate() error {
	if err := validateCorrelationID("pdf_supply_request.request_id", p.RequestID); err != nil {
		return err
	}
	if !requestIDRE.MatchString(p.JobID) {
		return fmt.Errorf("pdf_supply_request.job_id is invalid")
	}
	if !pdfSupplyFilenameRE.MatchString(p.Filename) {
		return fmt.Errorf("pdf_supply_request.filename must be a plain .pdf name")
	}
	return nil
}

func (p *PdfSupplyResultPayload) validate() error {
	if err := validateCorrelationID("pdf_supply_result.request_id", p.RequestID); err != nil {
		return err
	}
	if !requestIDRE.MatchString(p.JobID) {
		return fmt.Errorf("pdf_supply_result.job_id is invalid")
	}
	if err := enumRequired("pdf_supply_result.outcome", p.Outcome, PdfSupplyAccepted, PdfSupplyNeedsReview,
		PdfSupplyRejected, PdfSupplyRefused, PdfSupplyError); err != nil {
		return err
	}
	if err := validateTriageText("pdf_supply_result.state", p.State, 40); err != nil {
		return err
	}
	return validateTriageText("pdf_supply_result.detail", p.Detail, 1000)
}

func requiredText(what, value string, max int) error {
	if value == "" {
		return fmt.Errorf("%s is required", what)
	}
	return validateTriageText(what, value, max)
}
