// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Package acquisitionagent selects a bounded next action from a redacted browser
// observation. It does not execute actions, establish consent, or own a session.
// Callers must check observation freshness before applying any decision.
package acquisitionagent

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"papio/internal/work"
)

// Control is an observed control of the v1 wire, identified by an opaque
// producer-assigned ID. Labels must already be redacted by the producer.
type Control struct {
	ID       string `json:"id"`
	Role     string `json:"role"`
	Label    string `json:"label"`
	Disabled bool   `json:"disabled"`
}

// Observation is the v1 wire observation: it carries only the allowed decision
// evidence, never page URLs, bodies, input values, selectors, or credentials.
// The producer owns redaction of title and label prose; Validate is a schema
// check, not a PII detector. Backends see it through V2.
type Observation struct {
	Revision string    `json:"revision"`
	DOI      string    `json:"doi"`
	Title    string    `json:"title"`
	Controls []Control `json:"controls"`
}

// Decision is the v1 wire answer: WAIT, BLOCKED, or one enabled observed
// control ID. DecisionV2.V1 produces it from a backend decision.
type Decision struct {
	Choice       string
	Model        string
	InputTokens  int64
	OutputTokens int64
}

// PageV2 says where the tab is. Path and title are display evidence only.
type PageV2 struct {
	Host        string `json:"host"`
	Path        string `json:"path"`
	Title       string `json:"title"`
	ContentType string `json:"content_type"`
	HTTPStatus  int    `json:"http_status"`
}

// ControlV2 is one observed control of the v2 wire. Optional booleans are
// pointers so that an observed false stays distinct from "not reported".
type ControlV2 struct {
	ID       string   `json:"id"`
	Role     string   `json:"role"`
	Label    string   `json:"label"`
	Disabled bool     `json:"disabled"`
	Checked  *bool    `json:"checked,omitempty"`
	Expanded *bool    `json:"expanded,omitempty"`
	Filled   *bool    `json:"filled,omitempty"`
	NewTab   *bool    `json:"new_tab,omitempty"`
	PDF      *bool    `json:"pdf,omitempty"`
	Href     string   `json:"href,omitempty"`
	Options  []string `json:"options,omitempty"`
}

// ObservationV2 is what a backend sees: the work, the page, its visible text,
// its controls, the executor's history lines for this attempt, and the text
// sources a `type` action may name. It never carries query strings,
// fragments, form values, cookies, storage, or challenge-frame content.
// URLSources is set by the daemon, never by a wire peer: the goto url
// sources it resolved to a valid address for this job.
type ObservationV2 struct {
	Revision    string      `json:"revision"`
	DOI         string      `json:"doi"`
	Title       string      `json:"title"`
	Page        PageV2      `json:"page"`
	Text        []string    `json:"text"`
	Controls    []ControlV2 `json:"controls"`
	History     []string    `json:"history"`
	TextSources []string    `json:"text_sources"`
	URLSources  []string    `json:"-"`
}

// BackendAction is a backend's chosen action. A `type` names a TextSource and
// a `goto` names a URLSource or a URL; the daemon resolves sources to values
// before anything reaches the browser. Option is an index into the control's
// options and is nil when absent.
type BackendAction struct {
	Kind       string `json:"kind"`
	Control    string `json:"control,omitempty"`
	TextSource string `json:"text_source,omitempty"`
	Submit     bool   `json:"submit,omitempty"`
	Option     *int   `json:"option,omitempty"`
	URLSource  string `json:"url_source,omitempty"`
	URL        string `json:"url,omitempty"`
	Direction  string `json:"direction,omitempty"`
	Blocker    string `json:"blocker,omitempty"`
}

// DecisionV2 is one backend answer. Model and token counts describe the
// backend's actual response, if applicable.
type DecisionV2 struct {
	Action       BackendAction
	Model        string
	InputTokens  int64
	OutputTokens int64
}

// Backend makes one decision. Implementations must honor context cancellation.
// A caller may inject a local implementation without configuring a cloud client.
type Backend interface {
	Decide(context.Context, ObservationV2) (DecisionV2, error)
}

// Action kinds of spec section 3.2.
const (
	ActionClick   = "click"
	ActionType    = "type"
	ActionSelect  = "select"
	ActionOpen    = "open"
	ActionGoto    = "goto"
	ActionSavePDF = "save_pdf"
	ActionScroll  = "scroll"
	ActionWait    = "wait"
	ActionBack    = "back"
	ActionDone    = "done"
	ActionBlocked = "blocked"
)

// Text and URL sources the daemon resolves.
const (
	TextSourceInstitution = "institution"
	TextSourceDOI         = "doi"
	TextSourceTitle       = "title"
	URLSourceDOI          = "doi"
	URLSourceRoute        = "route"
)

// Limits shared by the observation and the wire action.
const (
	MaxControlsV2      = 120
	MaxTextLines       = 120
	MaxTextLineRunes   = 240
	MaxHistoryLines    = 12
	MaxHistoryRunes    = 200
	MaxOptions         = 20
	MaxOptionRunes     = 80
	MaxTypedTextRunes  = 512
	MaxGotoURLBytes    = 2000
	MaxPageHostBytes   = 253
	MaxPagePathRunes   = 300
	MaxPageTitleRunes  = 300
	MaxContentTypeSize = 100
	MaxHrefRunes       = 300
)

var (
	controlIDPattern   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	revisionPattern    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	pageHostPattern    = regexp.MustCompile(`^[a-z0-9._:\[\]-]*$`)
	contentTypePattern = regexp.MustCompile(`^[ -~]*$`)
	// A path or href: no query, no fragment, no control characters.
	locationPattern = regexp.MustCompile(`^[^\x00-\x1f\x7f?#]*$`)
	// A text or history line holds no line break and no NUL.
	linePattern = regexp.MustCompile(`^[^\x00\n\r]*$`)
	// https, an authority with a host and no userinfo, printable ASCII only.
	// The extension and the schema use this exact expression.
	gotoURLPattern = regexp.MustCompile(`^https://((?:[A-Za-z0-9._~!$&'()*+,;=%-]+|\[[0-9A-Fa-f:.]+\]))(?::[0-9]{0,5})?(?:[/?#][!-~]*)?$`)

	actionKinds = []string{ActionClick, ActionType, ActionSelect, ActionOpen, ActionGoto, ActionSavePDF, ActionScroll, ActionWait, ActionBack, ActionDone, ActionBlocked}
	blockers    = []string{"no_access", "sign_in", "challenge", "payment", "terms", "not_found", "other"}
	rolesV2     = []string{"button", "link", "menuitem", "tab", "textbox", "combobox", "select", "checkbox", "radio", "option"}
	textSources = []string{TextSourceInstitution, TextSourceDOI, TextSourceTitle}
	urlSources  = []string{URLSourceDOI, URLSourceRoute}
	directions  = []string{"down", "up"}
)

// IsActionKind reports whether kind is one of the v2 action kinds.
func IsActionKind(kind string) bool { return slices.Contains(actionKinds, kind) }

// IsBlocker reports whether blocker is one of the named blockers.
func IsBlocker(blocker string) bool { return slices.Contains(blockers, blocker) }

// IsDirection reports whether direction is a scroll direction.
func IsDirection(direction string) bool { return slices.Contains(directions, direction) }

// IsTextSource reports whether source is a text source a `type` may name.
func IsTextSource(source string) bool { return slices.Contains(textSources, source) }

// IsURLSource reports whether source is a URL source a `goto` may name.
func IsURLSource(source string) bool { return slices.Contains(urlSources, source) }

// IsControlID reports whether id is an opaque, non-reserved control handle.
func IsControlID(id string) bool { return controlIDPattern.MatchString(id) && !reservedID(id) }

// GotoURLHost returns the lowercase host of a valid goto address: https, no
// userinfo, printable ASCII, at most MaxGotoURLBytes bytes.
func GotoURLHost(raw string) (string, bool) {
	if len(raw) > MaxGotoURLBytes {
		return "", false
	}
	m := gotoURLPattern.FindStringSubmatch(raw)
	if m == nil {
		return "", false
	}
	return strings.ToLower(m[1]), true
}

// Validate requires an explicit 64-lowercase-hex revision, a DOI of at most 512
// bytes already normalized by work.NormalizeDOI, at most 400 Unicode code
// points in the title, and at most
// 80 controls. Each label allows at most 240 Unicode code points. Empty titles,
// labels, and control lists are permitted. IDs are unique ASCII opaque tokens.
// Allowed roles are button, link, menuitem, tab. WAIT, BLOCKED, __proto__,
// constructor, and prototype are reserved IDs.
func (o Observation) Validate() error {
	if err := validateWork(o.Revision, o.DOI, o.Title); err != nil {
		return err
	}
	if len(o.Controls) > 80 {
		return errors.New("acquisitionagent: too many observation controls")
	}
	seen := make(map[string]bool, len(o.Controls))
	for _, c := range o.Controls {
		if !IsControlID(c.ID) || seen[c.ID] {
			return errors.New("acquisitionagent: invalid, reserved, or duplicate control ID")
		}
		seen[c.ID] = true
		if !v1Role(c.Role) {
			return errors.New("acquisitionagent: invalid control role")
		}
		if !boundedText(c.Label, 240) {
			return errors.New("acquisitionagent: invalid control label")
		}
	}
	return nil
}

func v1Role(role string) bool {
	switch role {
	case "button", "link", "menuitem", "tab":
		return true
	default:
		return false
	}
}

func validateWork(revision, doi, title string) error {
	if !revisionPattern.MatchString(revision) {
		return errors.New("acquisitionagent: invalid observation revision")
	}
	if len(doi) > 512 {
		return errors.New("acquisitionagent: observation DOI exceeds 512 bytes")
	}
	normalized, err := work.NormalizeDOI(doi)
	if err != nil || normalized != doi || !utf8.ValidString(doi) {
		// NormalizeDOI errors quote the input; never propagate them here.
		return errors.New("acquisitionagent: observation DOI must be valid and normalized")
	}
	if !boundedText(title, 400) {
		return errors.New("acquisitionagent: invalid observation title")
	}
	return nil
}

// Validate applies every limit of spec section 3.1. Error messages never
// quote observation content.
func (o ObservationV2) Validate() error {
	if err := validateWork(o.Revision, o.DOI, o.Title); err != nil {
		return err
	}
	p := o.Page
	if len(p.Host) > MaxPageHostBytes || !pageHostPattern.MatchString(p.Host) {
		return errors.New("acquisitionagent: invalid page host")
	}
	if !boundedText(p.Path, MaxPagePathRunes) || !locationPattern.MatchString(p.Path) {
		return errors.New("acquisitionagent: invalid page path")
	}
	if !boundedText(p.Title, MaxPageTitleRunes) {
		return errors.New("acquisitionagent: invalid page title")
	}
	if len(p.ContentType) > MaxContentTypeSize || !contentTypePattern.MatchString(p.ContentType) {
		return errors.New("acquisitionagent: invalid page content type")
	}
	if p.HTTPStatus < 0 || p.HTTPStatus > 599 {
		return errors.New("acquisitionagent: invalid page HTTP status")
	}
	if !boundedLines(o.Text, MaxTextLines, MaxTextLineRunes) {
		return errors.New("acquisitionagent: invalid observation text")
	}
	if !boundedLines(o.History, MaxHistoryLines, MaxHistoryRunes) {
		return errors.New("acquisitionagent: invalid observation history")
	}
	for i, source := range o.TextSources {
		if !IsTextSource(source) || slices.Contains(o.TextSources[:i], source) {
			return errors.New("acquisitionagent: invalid or duplicate text source")
		}
	}
	for i, source := range o.URLSources {
		if !IsURLSource(source) || slices.Contains(o.URLSources[:i], source) {
			return errors.New("acquisitionagent: invalid or duplicate url source")
		}
	}
	if len(o.Controls) > MaxControlsV2 {
		return errors.New("acquisitionagent: too many observation controls")
	}
	seen := make(map[string]bool, len(o.Controls))
	for _, c := range o.Controls {
		if !IsControlID(c.ID) || seen[c.ID] {
			return errors.New("acquisitionagent: invalid, reserved, or duplicate control ID")
		}
		seen[c.ID] = true
		if !slices.Contains(rolesV2, c.Role) {
			return errors.New("acquisitionagent: invalid control role")
		}
		if !boundedText(c.Label, 240) {
			return errors.New("acquisitionagent: invalid control label")
		}
		if c.Href != "" && (c.Role != "link" || !boundedText(c.Href, MaxHrefRunes) || !locationPattern.MatchString(c.Href)) {
			return errors.New("acquisitionagent: href is a link's host and path only")
		}
		// A non-nil empty list is a present-but-empty options field.
		if (c.Role == "select" && len(c.Options) == 0) || (c.Role != "select" && c.Options != nil) {
			return errors.New("acquisitionagent: options are required on a select control and forbidden elsewhere")
		}
		if len(c.Options) > MaxOptions {
			return errors.New("acquisitionagent: too many control options")
		}
		for _, option := range c.Options {
			if !boundedText(option, MaxOptionRunes) {
				return errors.New("acquisitionagent: invalid control option")
			}
		}
	}
	return nil
}

func boundedLines(lines []string, maxLines, maxRunes int) bool {
	if len(lines) > maxLines {
		return false
	}
	for _, line := range lines {
		if !boundedText(line, maxRunes) || !linePattern.MatchString(line) {
			return false
		}
	}
	return true
}

func reservedID(id string) bool {
	switch id {
	case "WAIT", "BLOCKED", "__proto__", "constructor", "prototype":
		return true
	default:
		return false
	}
}

func boundedText(s string, limit int) bool {
	return utf8.ValidString(s) && utf8.RuneCountInString(s) <= limit
}

// Field presence bits for the per-kind rules of ValidateDecisionV2.
const (
	fieldControl = 1 << iota
	fieldTextSource
	fieldSubmit
	fieldOption
	fieldURLSource
	fieldURL
	fieldDirection
	fieldBlocker
)

// kindFields lists, for each kind, the fields it requires and allows. goto
// requires exactly one of its two fields, checked separately.
var kindFields = map[string]struct{ required, allowed int }{
	ActionClick:   {fieldControl, fieldControl},
	ActionType:    {fieldControl | fieldTextSource, fieldControl | fieldTextSource | fieldSubmit},
	ActionSelect:  {fieldControl | fieldOption, fieldControl | fieldOption},
	ActionOpen:    {fieldControl, fieldControl},
	ActionGoto:    {0, fieldURLSource | fieldURL},
	ActionSavePDF: {0, fieldControl},
	ActionScroll:  {fieldDirection, fieldDirection},
	ActionWait:    {0, 0},
	ActionBack:    {0, 0},
	ActionDone:    {0, 0},
	ActionBlocked: {fieldBlocker, fieldBlocker},
}

func (a BackendAction) fields() int {
	present := 0
	set := func(bit int, ok bool) {
		if ok {
			present |= bit
		}
	}
	set(fieldControl, a.Control != "")
	set(fieldTextSource, a.TextSource != "")
	set(fieldSubmit, a.Submit)
	set(fieldOption, a.Option != nil)
	set(fieldURLSource, a.URLSource != "")
	set(fieldURL, a.URL != "")
	set(fieldDirection, a.Direction != "")
	set(fieldBlocker, a.Blocker != "")
	return present
}

// ValidateDecisionV2 checks the observation, then the decision's references
// against it (spec 3.2): the kind and every enum are known; fields that do not
// belong to the kind are empty; a named control exists and is enabled; its
// role fits the action; an option is in range; a text or url source was
// offered; goto has exactly one of url_source and url; url is https without userinfo
// and at most 2000 bytes. It cannot establish that the browser still has this
// observation's revision. Errors never quote decision or observation content.
func ValidateDecisionV2(o ObservationV2, d DecisionV2) error {
	if err := o.Validate(); err != nil {
		return err
	}
	a := d.Action
	rule, ok := kindFields[a.Kind]
	if !ok {
		return errors.New("acquisitionagent: unknown action kind")
	}
	present := a.fields()
	if present&^rule.allowed != 0 || present&rule.required != rule.required {
		return errors.New("acquisitionagent: action fields do not fit its kind")
	}
	if a.Kind == ActionGoto && (a.URLSource == "") == (a.URL == "") {
		return errors.New("acquisitionagent: goto needs exactly one of url_source and url")
	}
	if a.Control != "" {
		i := slices.IndexFunc(o.Controls, func(c ControlV2) bool { return c.ID == a.Control })
		if i < 0 || o.Controls[i].Disabled {
			return errors.New("acquisitionagent: decision must name an enabled observed control")
		}
		c := o.Controls[i]
		switch a.Kind {
		case ActionType:
			if c.Role != "textbox" && c.Role != "combobox" {
				return errors.New("acquisitionagent: type needs a textbox or combobox")
			}
		case ActionSelect:
			if c.Role != "select" || *a.Option < 0 || *a.Option >= len(c.Options) {
				return errors.New("acquisitionagent: select needs a select control and an option in range")
			}
		case ActionOpen, ActionSavePDF:
			if c.Role != "link" {
				return errors.New("acquisitionagent: open and save_pdf need a link")
			}
		}
	}
	if a.TextSource != "" && (!IsTextSource(a.TextSource) || !slices.Contains(o.TextSources, a.TextSource)) {
		return errors.New("acquisitionagent: text source was not offered")
	}
	if a.URLSource != "" && (!IsURLSource(a.URLSource) || !slices.Contains(o.URLSources, a.URLSource)) {
		return errors.New("acquisitionagent: url source was not offered")
	}
	if a.URL != "" {
		if _, ok := GotoURLHost(a.URL); !ok {
			return errors.New("acquisitionagent: goto url must be https without userinfo, at most 2000 bytes")
		}
	}
	if a.Direction != "" && !IsDirection(a.Direction) {
		return errors.New("acquisitionagent: scroll direction must be down or up")
	}
	if a.Blocker != "" && !IsBlocker(a.Blocker) {
		return errors.New("acquisitionagent: unknown blocker")
	}
	return nil
}

// V2 converts a v1 observation for a backend: same work and controls, with no
// page, text, history, or text sources.
func (o Observation) V2() ObservationV2 {
	controls := make([]ControlV2, len(o.Controls))
	for i, c := range o.Controls {
		controls[i] = ControlV2{ID: c.ID, Role: c.Role, Label: c.Label, Disabled: c.Disabled}
	}
	return ObservationV2{Revision: o.Revision, DOI: o.DOI, Title: o.Title, Controls: controls,
		Text: []string{}, History: []string{}, TextSources: []string{}}
}

// ErrNotV1 reports a decision a v1 request cannot carry.
var ErrNotV1 = errors.New("acquisitionagent: only click, wait, and blocked answer a v1 request")

// V1 converts a decision for a v1 request: click becomes the control ID, wait
// WAIT, blocked BLOCKED. Every other kind is an unusable answer (ErrNotV1).
// Callers validate the decision against its observation first.
func (d DecisionV2) V1() (Decision, error) {
	out := Decision{Model: d.Model, InputTokens: d.InputTokens, OutputTokens: d.OutputTokens}
	switch d.Action.Kind {
	case ActionClick:
		out.Choice = d.Action.Control
	case ActionWait:
		out.Choice = "WAIT"
	case ActionBlocked:
		out.Choice = "BLOCKED"
	default:
		return Decision{}, ErrNotV1
	}
	return out, nil
}
