// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package protocol

import "fmt"

// AcquisitionPauseFeature gates the system_pause_status_request/response pair,
// which lets the popup say that acquisition is paused.
const AcquisitionPauseFeature = "acquisition_pause_v1"

// SystemPauseStatusRequestPayload asks whether acquisition is paused.
type SystemPauseStatusRequestPayload struct {
	RequestID string `json:"request_id"`
}

// SystemPauseStatusResponsePayload is the daemon-wide pause. paused_at is
// present exactly while paused, and reason only then.
type SystemPauseStatusResponsePayload struct {
	RequestID string `json:"request_id"`
	Paused    bool   `json:"paused"`
	Reason    string `json:"reason,omitempty"`
	PausedAt  string `json:"paused_at,omitempty"`
}

func (p *SystemPauseStatusRequestPayload) validate() error {
	return validateCorrelationID("system_pause_status_request.request_id", p.RequestID)
}

func (p *SystemPauseStatusResponsePayload) validate() error {
	if err := validateCorrelationID("system_pause_status_response.request_id", p.RequestID); err != nil {
		return err
	}
	if !p.Paused {
		if p.Reason != "" || p.PausedAt != "" {
			return fmt.Errorf("system_pause_status_response.reason and paused_at require paused")
		}
		return nil
	}
	// 200 characters of operator text are at most 400 UTF-16 units.
	if err := validateTriageText("system_pause_status_response.reason", p.Reason, 400); err != nil {
		return err
	}
	return validatePulseTime("system_pause_status_response.paused_at", p.PausedAt, true)
}
