// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package protocol

import (
	"encoding/json"
	"fmt"
)

// SupplementFeature negotiates the three supplement messages. The daemon
// advertises it only to a peer that named it in hello, and only while
// `[acquisition] supplements` is on, so an older or an opted-out peer never
// sees or sends one.
const SupplementFeature = "supplements_v1"

// SupplementComponentsDir is the subdirectory of a job's browser download
// directory that supplement files land in. The main-file scan reads regular
// files only, so nothing in here can be mistaken for the paper.
const SupplementComponentsDir = "components"

// MaxSupplementLinks bounds the count one supplement_request may report.
const MaxSupplementLinks = 50

// supplement_grant.outcome values.
const (
	SupplementGranted     = "granted"
	SupplementMainPending = "main_pending"
	SupplementRefused     = "refused"
)

// supplement_complete.status values.
const (
	SupplementSaved  = "saved"
	SupplementFailed = "failed"
)

// SupplementRequestPayload reports how many supplement PDFs the matched
// adapter's supplement rule named on the article page of a job whose main file
// the daemon has just taken.
type SupplementRequestPayload struct {
	AdapterID      string `json:"adapter_id"`
	AdapterVersion string `json:"adapter_version"`
	Count          int64  `json:"count"`
}

// SupplementGrantPayload answers one supplement_request. MaxCount and MaxBytes
// (all files together) are positive exactly when the outcome is granted.
// main_pending means the job holds no main artifact yet and the extension may
// ask again.
type SupplementGrantPayload struct {
	Outcome  string `json:"outcome"`
	MaxCount int64  `json:"max_count"`
	MaxBytes int64  `json:"max_bytes"`
}

// SupplementCompletePayload reports the end of one supplement download. The
// file fields are present exactly when status is saved. Final closes the
// job's grant. It is never acknowledged: `ack` means the main file.
type SupplementCompletePayload struct {
	Status     string `json:"status"`
	DownloadID int64  `json:"download_id,omitempty"`
	Filename   string `json:"filename,omitempty"`
	SizeBytes  int64  `json:"size_bytes,omitempty"`
	Final      bool   `json:"final"`
}

// decodeSupplementPayload decodes and validates any supplement message.
func decodeSupplementPayload(msgType string, data []byte, fields map[string]json.RawMessage) (any, error) {
	var required []string
	var payload interface{ validate() error }
	switch msgType {
	case MsgSupplementRequest:
		required, payload = []string{"adapter_id", "adapter_version", "count"}, &SupplementRequestPayload{}
	case MsgSupplementGrant:
		required, payload = []string{"outcome", "max_count", "max_bytes"}, &SupplementGrantPayload{}
	case MsgSupplementComplete:
		required, payload = []string{"status", "final"}, &SupplementCompletePayload{}
	default:
		return nil, fmt.Errorf("%s is not a supplement message", msgType)
	}
	if err := browserRequireFields(fields, required...); err != nil {
		return nil, err
	}
	if err := browserRejectNullValues(data, msgType); err != nil {
		return nil, err
	}
	if err := strictDecode(data, payload); err != nil {
		return nil, err
	}
	if complete, ok := payload.(*SupplementCompletePayload); ok {
		for _, name := range []string{"download_id", "filename", "size_bytes"} {
			if _, present := fields[name]; present != (complete.Status == SupplementSaved) {
				return nil, fmt.Errorf("%s.%s is required exactly when status is saved", msgType, name)
			}
		}
	}
	if err := payload.validate(); err != nil {
		return nil, err
	}
	return payload, nil
}

func (p *SupplementRequestPayload) validate() error {
	if !adapterIDRE.MatchString(p.AdapterID) {
		return fmt.Errorf("supplement_request.adapter_id must use the id charset (max 64)")
	}
	if p.AdapterVersion == "" || browserTextLen(p.AdapterVersion) > 50 {
		return fmt.Errorf("supplement_request.adapter_version must be 1..50 chars")
	}
	if p.Count < 1 || p.Count > MaxSupplementLinks {
		return fmt.Errorf("supplement_request.count must be in range 1..%d", MaxSupplementLinks)
	}
	return nil
}

func (p *SupplementGrantPayload) validate() error {
	if err := enumRequired("supplement_grant.outcome", p.Outcome, SupplementGranted, SupplementMainPending, SupplementRefused); err != nil {
		return err
	}
	if p.Outcome != SupplementGranted {
		if p.MaxCount != 0 || p.MaxBytes != 0 {
			return fmt.Errorf("supplement_grant limits must be 0 unless granted")
		}
		return nil
	}
	if p.MaxCount < 1 || p.MaxCount > MaxSupplementLinks {
		return fmt.Errorf("supplement_grant.max_count must be in range 1..%d", MaxSupplementLinks)
	}
	if p.MaxBytes < 1 || p.MaxBytes > MaxBrowserInteger {
		return fmt.Errorf("supplement_grant.max_bytes must be in range 1..%d", MaxBrowserInteger)
	}
	return nil
}

func (p *SupplementCompletePayload) validate() error {
	if err := enumRequired("supplement_complete.status", p.Status, SupplementSaved, SupplementFailed); err != nil {
		return err
	}
	if p.Status != SupplementSaved {
		return nil
	}
	if err := validateDownload(p.DownloadID, p.Filename); err != nil {
		return err
	}
	if p.SizeBytes < 1 || p.SizeBytes > MaxBrowserInteger {
		return fmt.Errorf("supplement_complete.size_bytes must be in range 1..%d", MaxBrowserInteger)
	}
	return nil
}
