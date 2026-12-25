// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// ZoteroAutoFetchFeature gates the popup's "auto-fetch new Zotero items"
// switch.
const ZoteroAutoFetchFeature = "zotero_auto_fetch_v1"

// ZoteroAutoFetchRequestPayload reads the switch, or sets it when Enabled is
// present. Setting the value it already has changes nothing.
type ZoteroAutoFetchRequestPayload struct {
	RequestID string `json:"request_id"`
	Enabled   *bool  `json:"enabled,omitempty"`
}

func (p *ZoteroAutoFetchRequestPayload) validate(fields map[string]json.RawMessage) error {
	if raw, ok := fields["enabled"]; ok && bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return fmt.Errorf("%s.enabled must be boolean", MsgZoteroAutoFetchRequest)
	}
	return validateCorrelationID(MsgZoteroAutoFetchRequest+".request_id", p.RequestID)
}

// ZoteroAutoFetchResultPayload is the state after the request. Available is
// false when no Zotero backfill watch exists for the switch to act on.
type ZoteroAutoFetchResultPayload struct {
	RequestID string `json:"request_id"`
	Available bool   `json:"available"`
	Enabled   bool   `json:"enabled"`
}

func (p *ZoteroAutoFetchResultPayload) validate() error {
	if p.Enabled && !p.Available {
		return fmt.Errorf("%s.enabled requires available", MsgZoteroAutoFetchResult)
	}
	return validateCorrelationID(MsgZoteroAutoFetchResult+".request_id", p.RequestID)
}
