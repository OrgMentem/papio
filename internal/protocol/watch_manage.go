// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package protocol

import (
	"encoding/json"
	"fmt"
	"regexp"
)

// WatchManageFeature gates the watch-management message family. The daemon
// advertises it; an extension that does not see it shows no watch controls.
const WatchManageFeature = "watch_manage_v1"

// Watch pages are bounded by both item count and encoded frame size.
const (
	MaxWatchListItems    = 20
	MaxWatchQueryRunes   = 500
	MaxWatchLabelRunes   = 200
	MaxWatchSeedRunes    = 512
	MaxWatchErrorRunes   = 500
	maxWatchCadenceHours = 87600
	maxWatchPerRunCap    = 50
	maxWatchYear         = 9999
)

// Watch operations and outcomes. The list is finite on purpose: there is no
// method-and-params pass-through (ADR-0001).
const (
	WatchOpCreate = "create"
	WatchOpEdit   = "edit"
	WatchOpRun    = "run"
	WatchOpResume = "resume"
	WatchOpRemove = "remove"

	WatchOutcomeApplied          = "applied"
	WatchOutcomeStarted          = "started"
	WatchOutcomeAlreadyRunning   = "already_running"
	WatchOutcomeDigestPending    = "digest_pending"
	WatchOutcomeRecoveryRequired = "recovery_required"
	WatchOutcomeNotDisabled      = "not_disabled"
	WatchOutcomeNotFound         = "not_found"
	WatchOutcomeBusy             = "busy"
	WatchOutcomeInvalid          = "invalid"
	WatchOutcomeError            = "error"
)

// WatchListRequestPayload asks for one page of standing watches in id order.
// AfterID continues after the last watch of the previous page.
type WatchListRequestPayload struct {
	RequestID string `json:"request_id"`
	AfterID   int64  `json:"after_id,omitempty"`
}

// WatchListItem is one watch for display. Long text is shortened by the
// daemon, so an editor sends back only fields the user changed. NextRunAt is
// absent when the scheduler will not run the watch.
type WatchListItem struct {
	DigestRevision      string   `json:"digest_revision,omitempty"`
	Tags                []string `json:"tags,omitempty"`
	Source              string   `json:"source,omitempty"`
	AuthorID            string   `json:"author_id,omitempty"`
	SourceISSN          string   `json:"source_issn,omitempty"`
	CitesLibrary        string   `json:"cites_library,omitempty"`
	CitesCollection     string   `json:"cites_collection,omitempty"`
	LabelShortened      bool     `json:"label_shortened,omitempty"`
	CollectionShortened bool     `json:"collection_shortened,omitempty"`
	ID                  int64    `json:"id"`
	Label               string   `json:"label"`
	Kind                string   `json:"kind"`
	Mode                string   `json:"mode"`
	Query               string   `json:"query,omitempty"`
	Cites               string   `json:"cites,omitempty"`
	CitedBy             string   `json:"cited_by,omitempty"`
	Collection          string   `json:"collection,omitempty"`
	YearFrom            int64    `json:"year_from,omitempty"`
	YearTo              int64    `json:"year_to,omitempty"`
	OAOnly              bool     `json:"oa_only"`
	CadenceHours        int64    `json:"cadence_hours"`
	PerRunCap           int64    `json:"per_run_cap"`
	Enabled             bool     `json:"enabled"`
	Recovered           bool     `json:"recovered"`
	Running             bool     `json:"running"`
	ConsecutiveFailures int64    `json:"consecutive_failures"`
	PendingHits         int64    `json:"pending_hits"`
	LastRunAt           string   `json:"last_run_at,omitempty"`
	NextRunAt           string   `json:"next_run_at,omitempty"`
	LastError           string   `json:"last_error,omitempty"`
}

// WatchListResponsePayload is one page of watches. Total counts every watch,
// so an empty page with Total zero means that no watch exists.
type WatchListResponsePayload struct {
	RequestID   string          `json:"request_id"`
	GeneratedAt string          `json:"generated_at"`
	Total       int64           `json:"total"`
	Watches     []WatchListItem `json:"watches"`
	HasMore     bool            `json:"has_more"`
}

// WatchCreateFields describes a new discovery watch. Exactly one of Query,
// Cites and CitedBy is set. Mode has no default on the wire: the user picks
// between reporting and acquiring.
type WatchCreateFields struct {
	Tags         []string `json:"tags,omitempty"`
	Mode         string   `json:"mode"`
	Query        string   `json:"query,omitempty"`
	Cites        string   `json:"cites,omitempty"`
	CitedBy      string   `json:"cited_by,omitempty"`
	Label        string   `json:"label,omitempty"`
	Collection   string   `json:"collection,omitempty"`
	YearFrom     int64    `json:"year_from,omitempty"`
	YearTo       int64    `json:"year_to,omitempty"`
	OAOnly       bool     `json:"oa_only,omitempty"`
	CadenceHours int64    `json:"cadence_hours"`
	PerRunCap    int64    `json:"per_run_cap"`
}

// WatchEditFields names only the settings to change. A year of zero clears
// that limit. Query, seed and mode cannot change through an edit.
type WatchEditFields struct {
	Tags         *[]string `json:"tags,omitempty"`
	Label        *string   `json:"label,omitempty"`
	Collection   *string   `json:"collection,omitempty"`
	YearFrom     *int64    `json:"year_from,omitempty"`
	YearTo       *int64    `json:"year_to,omitempty"`
	OAOnly       *bool     `json:"oa_only,omitempty"`
	CadenceHours *int64    `json:"cadence_hours,omitempty"`
	PerRunCap    *int64    `json:"per_run_cap,omitempty"`
}

// A remove with DigestRevision confirms exactly that set of pending hits.
type WatchManageRequestPayload struct {
	RequestID      string             `json:"request_id"`
	Op             string             `json:"op"`
	WatchID        int64              `json:"watch_id,omitempty"`
	Create         *WatchCreateFields `json:"create,omitempty"`
	Edit           *WatchEditFields   `json:"edit,omitempty"`
	DigestRevision string             `json:"digest_revision,omitempty"`
}

// WatchManageResultPayload reports the outcome. A run answers "started" at
// once; the list then shows it as running until it ends.
type WatchManageResultPayload struct {
	RequestID string `json:"request_id"`
	Outcome   string `json:"outcome"`
	Detail    string `json:"detail,omitempty"`
}

func decodeWatchManagePayload(messageType string, data []byte, fields map[string]json.RawMessage) (any, error) {
	switch messageType {
	case MsgWatchListRequest:
		p := &WatchListRequestPayload{}
		err := decodeTriagePayload(data, fields, messageType, []string{"request_id"}, p)
		if err == nil {
			_, hasCursor := fields["after_id"]
			err = p.validate(hasCursor)
		}
		return p, err
	case MsgWatchListResponse:
		p := &WatchListResponsePayload{}
		err := decodeTriagePayload(data, fields, messageType, []string{"request_id", "generated_at", "total", "watches", "has_more"}, p)
		if err == nil {
			err = requireWatchItemFields(fields["watches"])
		}
		if err == nil {
			err = p.validate()
		}
		return p, err
	case MsgWatchManageRequest:
		p := &WatchManageRequestPayload{}
		err := decodeTriagePayload(data, fields, messageType, []string{"request_id", "op"}, p)
		if err == nil {
			err = p.validate(fields)
		}
		return p, err
	default:
		p := &WatchManageResultPayload{}
		err := decodeTriagePayload(data, fields, messageType, []string{"request_id", "outcome"}, p)
		if err == nil {
			err = p.validate()
		}
		return p, err
	}
}

func requireWatchItemFields(raw json.RawMessage) error {
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return fmt.Errorf("watch_list_response.watches: %w", err)
	}
	for _, item := range items {
		if err := browserRequireFields(item, "id", "label", "kind", "mode", "oa_only", "cadence_hours", "per_run_cap",
			"enabled", "recovered", "running", "consecutive_failures", "pending_hits"); err != nil {
			return err
		}
	}
	return nil
}

func watchInt(what string, value, low, high int64) error {
	if value < low || value > high {
		return fmt.Errorf("%s must be in range %d..%d", what, low, high)
	}
	return nil
}

func (p *WatchListRequestPayload) validate(hasCursor bool) error {
	if err := validateCorrelationID("watch_list_request.request_id", p.RequestID); err != nil {
		return err
	}
	if hasCursor {
		return watchInt("watch_list_request.after_id", p.AfterID, 1, MaxBrowserInteger)
	}
	return nil
}

func (p *WatchListResponsePayload) validate() error {
	const what = "watch_list_response"
	if err := validateCorrelationID(what+".request_id", p.RequestID); err != nil {
		return err
	}
	if err := validateTriageTime(what+".generated_at", p.GeneratedAt); err != nil {
		return err
	}
	if err := watchInt(what+".total", p.Total, 0, MaxBrowserInteger); err != nil {
		return err
	}
	if len(p.Watches) > MaxWatchListItems {
		return fmt.Errorf("%s.watches capped at %d", what, MaxWatchListItems)
	}
	for i := range p.Watches {
		if err := p.Watches[i].validate(what + ".watches"); err != nil {
			return err
		}
	}
	return nil
}

var digestRevisionPattern = regexp.MustCompile("^[0-9a-f]{32}$")

func validateWatchTags(what string, tags []string) error {
	if len(tags) > MaxTags {
		return fmt.Errorf("%s.tags capped at %d", what, MaxTags)
	}
	for _, tag := range tags {
		if tag == "" {
			return fmt.Errorf("%s.tags must not contain empty names", what)
		}
		if err := validateTriageText(what+".tags", tag, MaxTagRunes); err != nil {
			return err
		}
	}
	return nil
}

func (w *WatchListItem) validate(what string) error {
	if w.DigestRevision != "" && !digestRevisionPattern.MatchString(w.DigestRevision) {
		return fmt.Errorf("%s.digest_revision is invalid", what)
	}
	if err := validateWatchTags(what, w.Tags); err != nil {
		return err
	}
	if err := enumRequired(what+".kind", w.Kind, "discovery", "backfill"); err != nil {
		return err
	}
	if err := enumRequired(what+".mode", w.Mode, "acquire", "alert"); err != nil {
		return err
	}
	for _, field := range []struct {
		name  string
		value string
		max   int
	}{
		{"label", w.Label, MaxWatchLabelRunes}, {"query", w.Query, MaxWatchQueryRunes},
		{"cites", w.Cites, MaxWatchSeedRunes}, {"cited_by", w.CitedBy, MaxWatchSeedRunes},
		{"collection", w.Collection, MaxWatchLabelRunes}, {"last_error", w.LastError, MaxWatchErrorRunes},
		{"source", w.Source, 200}, {"author_id", w.AuthorID, 200}, {"source_issn", w.SourceISSN, 200},
		{"cites_library", w.CitesLibrary, 200}, {"cites_collection", w.CitesCollection, 200},
	} {
		if err := validateTriageText(what+"."+field.name, field.value, field.max); err != nil {
			return err
		}
	}
	for _, field := range []struct {
		name           string
		value, low, hi int64
	}{
		{"id", w.ID, 1, MaxBrowserInteger}, {"year_from", w.YearFrom, 0, MaxBrowserInteger},
		{"year_to", w.YearTo, 0, MaxBrowserInteger}, {"cadence_hours", w.CadenceHours, 1, MaxBrowserInteger},
		{"per_run_cap", w.PerRunCap, 1, MaxBrowserInteger},
		{"consecutive_failures", w.ConsecutiveFailures, 0, MaxBrowserInteger},
		{"pending_hits", w.PendingHits, 0, MaxBrowserInteger},
	} {
		if err := watchInt(what+"."+field.name, field.value, field.low, field.hi); err != nil {
			return err
		}
	}
	for name, value := range map[string]string{"last_run_at": w.LastRunAt, "next_run_at": w.NextRunAt} {
		if value != "" {
			if err := validateTriageTime(what+"."+name, value); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *WatchManageRequestPayload) validate(fields map[string]json.RawMessage) error {
	const what = "watch_manage_request"
	if err := validateCorrelationID(what+".request_id", p.RequestID); err != nil {
		return err
	}
	if err := enumRequired(what+".op", p.Op, WatchOpCreate, WatchOpEdit, WatchOpRun, WatchOpResume, WatchOpRemove); err != nil {
		return err
	}
	allowed := map[string]bool{
		"watch_id": p.Op != WatchOpCreate, "create": p.Op == WatchOpCreate,
		"edit": p.Op == WatchOpEdit, "digest_revision": p.Op == WatchOpRemove,
	}
	for _, name := range []string{"watch_id", "create", "edit", "digest_revision"} {
		_, present := fields[name]
		if present && !allowed[name] {
			return fmt.Errorf("%s.%s is not valid for %s", what, name, p.Op)
		}
		if !present && allowed[name] && name != "digest_revision" {
			return fmt.Errorf("%s.%s is required for %s", what, name, p.Op)
		}
	}
	if _, present := fields["digest_revision"]; present && !digestRevisionPattern.MatchString(p.DigestRevision) {
		return fmt.Errorf("%s.digest_revision is invalid", what)
	}
	switch p.Op {
	case WatchOpCreate:
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(fields["create"], &raw); err != nil {
			return fmt.Errorf("%s.create: %w", what, err)
		}
		if err := browserRequireFields(raw, "mode", "cadence_hours", "per_run_cap"); err != nil {
			return err
		}
		return p.Create.validate(what+".create", raw)
	case WatchOpEdit:
		if *p.Edit == (WatchEditFields{}) {
			return fmt.Errorf("%s.edit must change at least one setting", what)
		}
		if err := p.Edit.validate(what + ".edit"); err != nil {
			return err
		}
	}
	return watchInt(what+".watch_id", p.WatchID, 1, MaxBrowserInteger)
}

func (c *WatchCreateFields) validate(what string, raw map[string]json.RawMessage) error {
	if err := enumRequired(what+".mode", c.Mode, "acquire", "alert"); err != nil {
		return err
	}
	seeds := 0
	for name, value := range map[string]string{"query": c.Query, "cites": c.Cites, "cited_by": c.CitedBy} {
		if _, present := raw[name]; !present {
			continue
		}
		seeds++
		if value == "" {
			return fmt.Errorf("%s.%s must not be empty", what, name)
		}
	}
	if seeds != 1 {
		return fmt.Errorf("%s needs exactly one of query, cites and cited_by", what)
	}
	for _, field := range []struct {
		name  string
		value string
		max   int
	}{
		{"query", c.Query, MaxWatchQueryRunes}, {"cites", c.Cites, MaxWatchSeedRunes},
		{"cited_by", c.CitedBy, MaxWatchSeedRunes},
	} {
		if err := validateTriageText(what+"."+field.name, field.value, field.max); err != nil {
			return err
		}
	}
	return (&WatchEditFields{
		Label: &c.Label, Collection: &c.Collection, YearFrom: &c.YearFrom, YearTo: &c.YearTo,
		Tags:         &c.Tags,
		CadenceHours: &c.CadenceHours, PerRunCap: &c.PerRunCap,
	}).validate(what)
}

func (e *WatchEditFields) validate(what string) error {
	if e.Tags != nil {
		if err := validateWatchTags(what, *e.Tags); err != nil {
			return err
		}
	}
	for name, value := range map[string]*string{"label": e.Label, "collection": e.Collection} {
		if value != nil {
			if err := validateTriageText(what+"."+name, *value, MaxWatchLabelRunes); err != nil {
				return err
			}
		}
	}
	for _, field := range []struct {
		name     string
		value    *int64
		low, top int64
	}{
		{"year_from", e.YearFrom, 0, maxWatchYear}, {"year_to", e.YearTo, 0, maxWatchYear},
		{"cadence_hours", e.CadenceHours, 1, maxWatchCadenceHours}, {"per_run_cap", e.PerRunCap, 1, maxWatchPerRunCap},
	} {
		if field.value != nil {
			if err := watchInt(what+"."+field.name, *field.value, field.low, field.top); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *WatchManageResultPayload) validate() error {
	const what = "watch_manage_result"
	if err := validateCorrelationID(what+".request_id", p.RequestID); err != nil {
		return err
	}
	if err := enumRequired(what+".outcome", p.Outcome, WatchOutcomeApplied, WatchOutcomeStarted, WatchOutcomeAlreadyRunning,
		WatchOutcomeDigestPending, WatchOutcomeRecoveryRequired, WatchOutcomeNotDisabled, WatchOutcomeNotFound,
		WatchOutcomeBusy, WatchOutcomeInvalid, WatchOutcomeError); err != nil {
		return err
	}
	return validateTriageText(what+".detail", p.Detail, 1000)
}
