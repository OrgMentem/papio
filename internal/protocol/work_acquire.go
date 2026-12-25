// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package protocol

import (
	"encoding/json"
	"fmt"
	"strings"
)

// WorkAcquireFeature gates the work_acquire/work_acquire_ack pair. An
// extension must not send work_acquire to a daemon that did not advertise it:
// an older decoder rejects the unknown type and ends the session.
const WorkAcquireFeature = "work_acquire_v1"

// WorkAcquirePayload asks the daemon to queue one work the user named in the
// browser, independent of any page. The work is named either by Input, the
// text the user typed or pasted, which the daemon classifies, or by the
// structured fields: Identifiers, or a full Title/Authors/Year tuple, as in
// WorkRequest. The two forms are exclusive.
//
// Validation here covers shape only. An identifier that does not parse is an
// ordinary user mistake and is answered in work_acquire_ack.error, never as a
// frame error, which would end the browser session.
type WorkAcquirePayload struct {
	RequestID   string       `json:"request_id"`
	Input       string       `json:"input,omitempty"`
	Identifiers *Identifiers `json:"identifiers,omitempty"`
	Title       string       `json:"title,omitempty"`
	Authors     []string     `json:"authors,omitempty"`
	Year        int          `json:"year,omitempty"`
	Collection  string       `json:"collection,omitempty"`
	// Label is the default target collection when Collection is empty, as
	// with `papio acquire --label`.
	Label string `json:"label,omitempty"`
	// AutoImport overrides the daemon's configured default; absent keeps it.
	AutoImport *bool `json:"auto_import,omitempty"`
}

// WorkAcquireAckPayload answers one work_acquire by request_id. Exactly one of
// JobID and Error is present. Work names what the daemon understood, as
// "<kind>:<normalized value>", so the user can see how typed text was read; it
// is absent for a work named only by title.
type WorkAcquireAckPayload struct {
	RequestID string `json:"request_id"`
	JobID     string `json:"job_id,omitempty"`
	Duplicate bool   `json:"duplicate,omitempty"`
	Outcome   string `json:"outcome,omitempty"`
	Work      string `json:"work,omitempty"`
	Error     string `json:"error,omitempty"`
}

func decodeWorkAcquire(data json.RawMessage, fields map[string]json.RawMessage) (*WorkAcquirePayload, error) {
	p := &WorkAcquirePayload{}
	if err := browserRequireFields(fields, "request_id"); err != nil {
		return p, err
	}
	if err := browserRejectNullValues(data, "work_acquire"); err != nil {
		return p, err
	}
	if err := strictDecode(data, p); err != nil {
		return p, err
	}
	// `omitempty` hides an explicit zero value after decode, so the presence
	// rules the TS parser and the schema enforce are checked on raw fields.
	for _, key := range []string{"input", "title", "collection", "label"} {
		if raw, ok := fields[key]; ok && string(raw) == `""` {
			return p, fmt.Errorf("work_acquire.%s must be non-empty", key)
		}
	}
	if _, ok := fields["year"]; ok && p.Year == 0 {
		return p, fmt.Errorf("work_acquire.year is invalid")
	}
	if _, ok := fields["authors"]; ok && len(p.Authors) == 0 {
		return p, fmt.Errorf("work_acquire.authors must be non-empty")
	}
	if raw, ok := fields["identifiers"]; ok {
		var values map[string]string
		if err := json.Unmarshal(raw, &values); err != nil {
			return p, fmt.Errorf("work_acquire.identifiers: %w", err)
		}
		if len(values) == 0 {
			return p, fmt.Errorf("work_acquire.identifiers must be non-empty")
		}
		for key, value := range values {
			if value == "" || browserTextLen(value) > 512 || browserHasNUL(value) {
				return p, fmt.Errorf("work_acquire.identifiers.%s is invalid", key)
			}
		}
	}
	return p, p.validate()
}

func (p *WorkAcquirePayload) validate() error {
	if err := validateCorrelationID("work_acquire.request_id", p.RequestID); err != nil {
		return err
	}
	structured := p.Identifiers != nil || p.Title != "" || len(p.Authors) != 0 || p.Year != 0
	if (p.Input != "") == structured {
		return fmt.Errorf("work_acquire requires either input or structured fields")
	}
	if structured && p.Identifiers == nil && (p.Title == "" || len(p.Authors) == 0 || p.Year == 0) {
		return fmt.Errorf("work_acquire needs identifiers or a title/authors/year tuple")
	}
	if p.Year != 0 && (p.Year < 1000 || p.Year > 2100) {
		return fmt.Errorf("work_acquire.year is invalid")
	}
	if len(p.Authors) > 100 {
		return fmt.Errorf("work_acquire.authors has too many entries")
	}
	for _, author := range p.Authors {
		if author == "" || browserTextLen(author) > 200 || browserHasNUL(author) {
			return fmt.Errorf("work_acquire.authors entry is invalid")
		}
	}
	for _, field := range []struct {
		name, value string
		max         int
	}{
		{"input", p.Input, 2000}, {"title", p.Title, 500},
		{"collection", p.Collection, 200}, {"label", p.Label, 200},
	} {
		if browserTextLen(field.value) > field.max || browserHasNUL(field.value) {
			return fmt.Errorf("work_acquire.%s is invalid", field.name)
		}
	}
	return nil
}

func decodeWorkAcquireAck(data json.RawMessage, fields map[string]json.RawMessage) (*WorkAcquireAckPayload, error) {
	p := &WorkAcquireAckPayload{}
	if err := browserRequireFields(fields, "request_id"); err != nil {
		return p, err
	}
	if err := browserRejectNullFields(fields, "job_id", "duplicate", "outcome", "work", "error"); err != nil {
		return p, err
	}
	if err := strictDecode(data, p); err != nil {
		return p, err
	}
	for _, key := range []string{"job_id", "outcome", "work", "error"} {
		if raw, ok := fields[key]; ok && string(raw) == `""` {
			return p, fmt.Errorf("work_acquire_ack.%s must be non-empty", key)
		}
	}
	if _, ok := fields["duplicate"]; ok && p.JobID == "" {
		return p, fmt.Errorf("work_acquire_ack.duplicate requires job_id")
	}
	return p, p.validate()
}

func (p *WorkAcquireAckPayload) validate() error {
	if err := validateCorrelationID("work_acquire_ack.request_id", p.RequestID); err != nil {
		return err
	}
	if p.Error != "" {
		if p.JobID != "" || p.Duplicate || p.Outcome != "" || p.Work != "" {
			return fmt.Errorf("work_acquire_ack.error excludes every result field")
		}
		if browserTextLen(p.Error) > 1000 || browserHasNUL(p.Error) {
			return fmt.Errorf("work_acquire_ack.error is invalid")
		}
		return nil
	}
	if !requestIDRE.MatchString(p.JobID) {
		return fmt.Errorf("work_acquire_ack.job_id is invalid")
	}
	if err := enumRequired("work_acquire_ack.outcome", p.Outcome, "submitted", "already_queued", "already_validated"); err != nil {
		return err
	}
	if p.Duplicate != (p.Outcome != "submitted") {
		return fmt.Errorf("work_acquire_ack.duplicate contradicts outcome")
	}
	if p.Work == "" {
		return nil
	}
	kind, value, ok := strings.Cut(p.Work, ":")
	if !ok || value == "" || browserTextLen(p.Work) > 600 || browserHasNUL(p.Work) {
		return fmt.Errorf("work_acquire_ack.work is invalid")
	}
	return enumRequired("work_acquire_ack.work kind", kind, "doi", "pmid", "pmcid", "arxiv", "isbn", "openalex")
}
