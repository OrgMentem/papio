// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package acquisitionagent

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func observation() Observation {
	return Observation{
		Revision: strings.Repeat("0123456789abcdef", 4),
		DOI:      "10.1234/main-article",
		Title:    "An example article",
		Controls: []Control{
			{ID: "c_1", Role: "link", Label: "Download PDF"},
			{ID: "c_2", Role: "button", Label: "Unavailable", Disabled: true},
		},
	}
}

func TestObservationValidate(t *testing.T) {
	tests := []struct {
		name   string
		change func(*Observation)
	}{
		{"missing revision", func(o *Observation) { o.Revision = "" }},
		{"short revision", func(o *Observation) { o.Revision = strings.Repeat("a", 63) }},
		{"long revision", func(o *Observation) { o.Revision += "a" }},
		{"nonhex revision", func(o *Observation) { o.Revision = strings.Repeat("g", 64) }},
		{"uppercase revision", func(o *Observation) { o.Revision = strings.ToUpper(o.Revision) }},
		{"missing DOI", func(o *Observation) { o.DOI = "" }},
		{"invalid DOI", func(o *Observation) { o.DOI = "private-invalid-doi" }},
		{"DOI URL", func(o *Observation) { o.DOI = "https://doi.org/" + o.DOI }},
		{"DOI prefix", func(o *Observation) { o.DOI = "doi:" + o.DOI }},
		{"uppercase DOI", func(o *Observation) { o.DOI = strings.ToUpper(o.DOI) }},
		{"DOI whitespace", func(o *Observation) { o.DOI += " " }},
		{"DOI punctuation", func(o *Observation) { o.DOI += "." }},
		{"encoded DOI slash", func(o *Observation) { o.DOI = "10.1234/foo%2fbar" }},
		{"long DOI", func(o *Observation) { o.DOI = "10.1234/" + strings.Repeat("界", 169) }},
		{"long title", func(o *Observation) { o.Title = strings.Repeat("界", 401) }},
		{"invalid UTF8 title", func(o *Observation) { o.Title = "\xff" }},
		{"empty ID", func(o *Observation) { o.Controls[0].ID = "" }},
		{"long ID", func(o *Observation) { o.Controls[0].ID = strings.Repeat("a", 65) }},
		{"ID URL", func(o *Observation) { o.Controls[0].ID = "https://example.test/pdf" }},
		{"ID space", func(o *Observation) { o.Controls[0].ID = "control id" }},
		{"ID unicode", func(o *Observation) { o.Controls[0].ID = "界" }},
		{"duplicate ID", func(o *Observation) { o.Controls[1].ID = o.Controls[0].ID }},
		{"long label", func(o *Observation) { o.Controls[0].Label = strings.Repeat("界", 241) }},
		{"invalid UTF8 label", func(o *Observation) { o.Controls[0].Label = "\xff" }},
		{"too many controls", func(o *Observation) { o.Controls = manyControls(81) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := observation()
			tt.change(&o)
			if err := o.Validate(); err == nil {
				t.Fatal("invalid observation accepted")
			} else if o.DOI != "" && strings.Contains(err.Error(), o.DOI) {
				t.Fatal("validation error disclosed DOI")
			}
		})
	}
	for _, id := range []string{"WAIT", "BLOCKED", "__proto__", "constructor", "prototype"} {
		t.Run("reserved "+id, func(t *testing.T) {
			o := observation()
			o.Controls[0].ID = id
			if err := o.Validate(); err == nil {
				t.Fatal("reserved ID accepted")
			}
		})
	}
	for _, role := range []string{"", "script", "BUTTON", "option", "checkbox", "radio", "switch", "textbox"} {
		t.Run("role "+role, func(t *testing.T) {
			o := observation()
			o.Controls[0].Role = role
			if err := o.Validate(); err == nil {
				t.Fatal("unknown role accepted")
			}
		})
	}
}

func manyControls(n int) []Control {
	controls := make([]Control, n)
	for i := range controls {
		controls[i] = Control{ID: fmt.Sprintf("c%d", i), Role: "button"}
	}
	return controls
}

func TestObservationValidateBoundaries(t *testing.T) {
	o := observation()
	o.Title = strings.Repeat("界", 400)
	o.Controls = manyControls(80)
	o.Controls[0].ID = strings.Repeat("a", 64)
	o.Controls[0].Label = strings.Repeat("界", 240)
	o.DOI = "10.48612//monograph-2025-2"
	if err := o.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"button", "link", "menuitem", "tab"} {
		o.Controls[0].Role = role
		if err := o.Validate(); err != nil {
			t.Fatalf("role %s: %v", role, err)
		}
	}
	// 8-byte prefix + 168 three-byte runes: valid under work.NormalizeDOI
	// and exactly the explicit cloud observation byte limit.
	o.DOI = "10.1234/" + strings.Repeat("界", 168)
	if len(o.DOI) != 512 {
		t.Fatal("bad DOI boundary fixture")
	}
	if err := o.Validate(); err != nil {
		t.Fatal(err)
	}
	o.Title, o.Controls = "", nil
	if err := o.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestObservationDoesNotGuessPIIFromProse(t *testing.T) {
	o := observation()
	o.Title = "Email alice@example.test: a study of identifiers"
	o.Controls[0].Label = "Report on password and credit card terminology"
	if err := o.Validate(); err != nil {
		t.Fatalf("schema validation guessed at prose contents: %v", err)
	}
}

// The v1 path validates a v1 observation through its v2 form, so the v1
// choices map to the same verdicts they had before the v2 types.
func TestV1ObservationThroughV2Decision(t *testing.T) {
	o := observation().V2()
	for _, a := range []BackendAction{{Kind: ActionWait}, {Kind: ActionBlocked, Blocker: "other"}, {Kind: ActionClick, Control: "c_1"}} {
		if err := ValidateDecisionV2(o, DecisionV2{Action: a}); err != nil {
			t.Fatalf("%+v: %v", a, err)
		}
	}
	for _, control := range []string{"", "c_2", "c_3", "WAIT", "c_1 ", "https://example.test/pdf"} {
		if err := ValidateDecisionV2(o, DecisionV2{Action: BackendAction{Kind: ActionClick, Control: control}}); err == nil {
			t.Fatalf("accepted click on %q", control)
		}
	}
	o.Revision = ""
	if err := ValidateDecisionV2(o, DecisionV2{Action: BackendAction{Kind: ActionWait}}); err == nil {
		t.Fatal("accepted invalid observation for wait")
	}
}

func TestObservationV1ConvertsWithoutText(t *testing.T) {
	v1 := observation()
	got := v1.V2()
	want := ObservationV2{Revision: v1.Revision, DOI: v1.DOI, Title: v1.Title, Text: []string{}, History: []string{}, TextSources: []string{},
		Controls: []ControlV2{{ID: "c_1", Role: "link", Label: "Download PDF"}, {ID: "c_2", Role: "button", Label: "Unavailable", Disabled: true}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("V2() = %+v", got)
	}
	if err := got.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestDecisionV1AcceptsOnlyClickWaitBlocked(t *testing.T) {
	usage := DecisionV2{Model: "m", InputTokens: 3, OutputTokens: 4}
	for kind, want := range map[string]string{ActionClick: "c_1", ActionWait: "WAIT", ActionBlocked: "BLOCKED"} {
		d := usage
		d.Action = BackendAction{Kind: kind}
		if kind == ActionClick {
			d.Action.Control = "c_1"
		}
		got, err := d.V1()
		if err != nil || got != (Decision{Choice: want, Model: "m", InputTokens: 3, OutputTokens: 4}) {
			t.Fatalf("%s: %+v %v", kind, got, err)
		}
	}
	for _, kind := range []string{ActionType, ActionSelect, ActionOpen, ActionGoto, ActionSavePDF, ActionScroll, ActionBack, ActionDone, "invented"} {
		if got, err := (DecisionV2{Action: BackendAction{Kind: kind, Control: "c_1"}}).V1(); !errors.Is(err, ErrNotV1) || got != (Decision{}) {
			t.Fatalf("%s converted to v1: %+v %v", kind, got, err)
		}
	}
}

func observationV2() ObservationV2 {
	return ObservationV2{
		Revision: strings.Repeat("0123456789abcdef", 4),
		DOI:      "10.1234/main-article",
		Title:    "An example article",
		Page:     PageV2{Host: "publisher.example", Path: "/article/1", Title: "Article", ContentType: "text/html", HTTPStatus: 200},
		Text:     []string{"# An example article", "Access through your institution"},
		Controls: []ControlV2{
			{ID: "pdf", Role: "link", Label: "PDF", Href: "publisher.example/pdf/1", PDF: new(true), NewTab: new(true)},
			{ID: "org", Role: "textbox", Label: "Organisation"},
			{ID: "combo", Role: "combobox", Label: "Find", Expanded: new(true), Filled: new(true)},
			{ID: "country", Role: "select", Label: "Country", Options: []string{"First", "Second"}},
			{ID: "go", Role: "button", Label: "Go"},
			{ID: "agree", Role: "checkbox", Label: "Remember", Checked: new(false)},
			{ID: "off", Role: "link", Label: "Unavailable", Disabled: true},
		},
		History:     []string{"clicked go"},
		TextSources: []string{TextSourceInstitution, TextSourceDOI, TextSourceTitle},
	}
}

func lines(n, runes int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = strings.Repeat("界", runes)
	}
	return out
}

func manyControlsV2(n int) []ControlV2 {
	controls := make([]ControlV2, n)
	for i := range controls {
		controls[i] = ControlV2{ID: fmt.Sprintf("c%d", i), Role: "button"}
	}
	return controls
}

func TestObservationV2Limits(t *testing.T) {
	tests := []struct {
		name  string
		valid bool
		edit  func(*ObservationV2)
	}{
		{"base", true, func(*ObservationV2) {}},
		{"empty lists", true, func(o *ObservationV2) { o.Text, o.Controls, o.History, o.TextSources = nil, nil, nil, nil }},
		{"title boundary", true, func(o *ObservationV2) { o.Title = strings.Repeat("界", 400) }},
		{"title past", false, func(o *ObservationV2) { o.Title = strings.Repeat("界", 401) }},
		{"DOI boundary", true, func(o *ObservationV2) { o.DOI = "10.1234/" + strings.Repeat("界", 168) }},
		{"DOI past", false, func(o *ObservationV2) { o.DOI = "10.1234/" + strings.Repeat("界", 168) + "a" }},
		{"DOI not normalized", false, func(o *ObservationV2) { o.DOI = "10.1234/MAIN" }},
		{"revision", false, func(o *ObservationV2) { o.Revision = strings.Repeat("A", 64) }},
		{"host boundary", true, func(o *ObservationV2) { o.Page.Host = strings.Repeat("a", 253) }},
		{"host past", false, func(o *ObservationV2) { o.Page.Host = strings.Repeat("a", 254) }},
		{"host uppercase", false, func(o *ObservationV2) { o.Page.Host = "Publisher.example" }},
		{"host with path", false, func(o *ObservationV2) { o.Page.Host = "publisher.example/x" }},
		{"host port and ipv6", true, func(o *ObservationV2) { o.Page.Host = "[::1]:8443" }},
		{"path boundary", true, func(o *ObservationV2) { o.Page.Path = "/" + strings.Repeat("界", 299) }},
		{"path past", false, func(o *ObservationV2) { o.Page.Path = "/" + strings.Repeat("界", 300) }},
		{"path query", false, func(o *ObservationV2) { o.Page.Path = "/a?token=1" }},
		{"path fragment", false, func(o *ObservationV2) { o.Page.Path = "/a#x" }},
		{"path control", false, func(o *ObservationV2) { o.Page.Path = "/a\nb" }},
		{"page title boundary", true, func(o *ObservationV2) { o.Page.Title = strings.Repeat("界", 300) }},
		{"page title past", false, func(o *ObservationV2) { o.Page.Title = strings.Repeat("界", 301) }},
		{"content type boundary", true, func(o *ObservationV2) { o.Page.ContentType = strings.Repeat("a", 100) }},
		{"content type past", false, func(o *ObservationV2) { o.Page.ContentType = strings.Repeat("a", 101) }},
		{"content type non-ASCII", false, func(o *ObservationV2) { o.Page.ContentType = "text/界" }},
		{"content type empty", true, func(o *ObservationV2) { o.Page.ContentType = "" }},
		{"status zero", true, func(o *ObservationV2) { o.Page.HTTPStatus = 0 }},
		{"status 599", true, func(o *ObservationV2) { o.Page.HTTPStatus = 599 }},
		{"status 600", false, func(o *ObservationV2) { o.Page.HTTPStatus = 600 }},
		{"status negative", false, func(o *ObservationV2) { o.Page.HTTPStatus = -1 }},
		{"text lines boundary", true, func(o *ObservationV2) { o.Text = lines(120, 240) }},
		{"text lines past", false, func(o *ObservationV2) { o.Text = lines(121, 1) }},
		{"text line past", false, func(o *ObservationV2) { o.Text = lines(1, 241) }},
		{"text line break", false, func(o *ObservationV2) { o.Text = []string{"a\nb"} }},
		{"text carriage return", false, func(o *ObservationV2) { o.Text = []string{"a\rb"} }},
		{"text NUL", false, func(o *ObservationV2) { o.Text = []string{"a\x00b"} }},
		{"text invalid UTF-8", false, func(o *ObservationV2) { o.Text = []string{"\xff"} }},
		{"history boundary", true, func(o *ObservationV2) { o.History = lines(12, 200) }},
		{"history lines past", false, func(o *ObservationV2) { o.History = lines(13, 1) }},
		{"history line past", false, func(o *ObservationV2) { o.History = lines(1, 201) }},
		{"history line break", false, func(o *ObservationV2) { o.History = []string{"a\nb"} }},
		{"text source unknown", false, func(o *ObservationV2) { o.TextSources = []string{"email"} }},
		{"text source duplicate", false, func(o *ObservationV2) { o.TextSources = []string{"doi", "doi"} }},
		{"controls boundary", true, func(o *ObservationV2) { o.Controls = manyControlsV2(120) }},
		{"controls past", false, func(o *ObservationV2) { o.Controls = manyControlsV2(121) }},
		{"control id boundary", true, func(o *ObservationV2) { o.Controls[0].ID = strings.Repeat("a", 64) }},
		{"control id past", false, func(o *ObservationV2) { o.Controls[0].ID = strings.Repeat("a", 65) }},
		{"control id duplicate", false, func(o *ObservationV2) { o.Controls[1].ID = o.Controls[0].ID }},
		{"control id reserved WAIT", false, func(o *ObservationV2) { o.Controls[0].ID = "WAIT" }},
		{"control id reserved prototype", false, func(o *ObservationV2) { o.Controls[0].ID = "prototype" }},
		{"role unknown", false, func(o *ObservationV2) { o.Controls[0].Role = "switch" }},
		{"label boundary", true, func(o *ObservationV2) { o.Controls[0].Label = strings.Repeat("界", 240) }},
		{"label past", false, func(o *ObservationV2) { o.Controls[0].Label = strings.Repeat("界", 241) }},
		{"href boundary", true, func(o *ObservationV2) { o.Controls[0].Href = strings.Repeat("界", 300) }},
		{"href past", false, func(o *ObservationV2) { o.Controls[0].Href = strings.Repeat("界", 301) }},
		{"href query", false, func(o *ObservationV2) { o.Controls[0].Href = "publisher.example/pdf?sig=1" }},
		{"href fragment", false, func(o *ObservationV2) { o.Controls[0].Href = "publisher.example/pdf#page=2" }},
		{"href on a button", false, func(o *ObservationV2) { o.Controls[4].Href = "publisher.example/pdf" }},
		{"options boundary", true, func(o *ObservationV2) { o.Controls[3].Options = lines(20, 80) }},
		{"options past", false, func(o *ObservationV2) { o.Controls[3].Options = lines(21, 1) }},
		{"option past", false, func(o *ObservationV2) { o.Controls[3].Options = lines(1, 81) }},
		{"select without options", false, func(o *ObservationV2) { o.Controls[3].Options = nil }},
		{"non-select with options", false, func(o *ObservationV2) { o.Controls[4].Options = []string{"x"} }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := observationV2()
			tt.edit(&o)
			err := o.Validate()
			if (err == nil) != tt.valid {
				t.Fatalf("valid=%v, err=%v", tt.valid, err)
			}
			if err != nil && strings.Contains(err.Error(), o.DOI) {
				t.Fatal("validation error disclosed DOI")
			}
		})
	}
	o := observationV2()
	for _, role := range []string{"button", "link", "menuitem", "tab", "textbox", "combobox", "checkbox", "radio", "option"} {
		o.Controls[4].Role = role
		if err := o.Validate(); err != nil {
			t.Fatalf("role %s: %v", role, err)
		}
	}
}

func TestValidateDecisionV2(t *testing.T) {
	longURL := "https://publisher.example/"
	longURL += strings.Repeat("a", MaxGotoURLBytes-len(longURL))
	tests := []struct {
		name   string
		valid  bool
		action BackendAction
	}{
		{"click link", true, BackendAction{Kind: ActionClick, Control: "pdf"}},
		{"click checkbox", true, BackendAction{Kind: ActionClick, Control: "agree"}},
		{"click disabled", false, BackendAction{Kind: ActionClick, Control: "off"}},
		{"click invented", false, BackendAction{Kind: ActionClick, Control: "invented"}},
		{"click without control", false, BackendAction{Kind: ActionClick}},
		{"type textbox", true, BackendAction{Kind: ActionType, Control: "org", TextSource: TextSourceInstitution, Submit: true}},
		{"type combobox", true, BackendAction{Kind: ActionType, Control: "combo", TextSource: TextSourceDOI}},
		{"type button", false, BackendAction{Kind: ActionType, Control: "go", TextSource: TextSourceTitle}},
		{"type without source", false, BackendAction{Kind: ActionType, Control: "org"}},
		{"type unknown source", false, BackendAction{Kind: ActionType, Control: "org", TextSource: "email"}},
		{"type literal text as source", false, BackendAction{Kind: ActionType, Control: "org", TextSource: "alice@example.test"}},
		{"select first", true, BackendAction{Kind: ActionSelect, Control: "country", Option: new(0)}},
		{"select last", true, BackendAction{Kind: ActionSelect, Control: "country", Option: new(1)}},
		{"select past", false, BackendAction{Kind: ActionSelect, Control: "country", Option: new(2)}},
		{"select negative", false, BackendAction{Kind: ActionSelect, Control: "country", Option: new(-1)}},
		{"select without option", false, BackendAction{Kind: ActionSelect, Control: "country"}},
		{"select on textbox", false, BackendAction{Kind: ActionSelect, Control: "org", Option: new(0)}},
		{"open link", true, BackendAction{Kind: ActionOpen, Control: "pdf"}},
		{"open button", false, BackendAction{Kind: ActionOpen, Control: "go"}},
		{"goto url source doi", true, BackendAction{Kind: ActionGoto, URLSource: URLSourceDOI}},
		{"goto url source route", true, BackendAction{Kind: ActionGoto, URLSource: URLSourceRoute}},
		{"goto url source unknown", false, BackendAction{Kind: ActionGoto, URLSource: "home"}},
		{"goto url", true, BackendAction{Kind: ActionGoto, URL: "https://publisher.example/a?b=c#d"}},
		{"goto url boundary", true, BackendAction{Kind: ActionGoto, URL: longURL}},
		{"goto url past", false, BackendAction{Kind: ActionGoto, URL: longURL + "a"}},
		{"goto http", false, BackendAction{Kind: ActionGoto, URL: "http://publisher.example/"}},
		{"goto uppercase scheme", false, BackendAction{Kind: ActionGoto, URL: "HTTPS://publisher.example/"}},
		{"goto userinfo", false, BackendAction{Kind: ActionGoto, URL: "https://user:pass@publisher.example/"}},
		{"goto empty userinfo", false, BackendAction{Kind: ActionGoto, URL: "https://@publisher.example/"}},
		{"goto backslash authority", false, BackendAction{Kind: ActionGoto, URL: `https://publisher.example\@evil.example/`}},
		{"goto no host", false, BackendAction{Kind: ActionGoto, URL: "https://:443/"}},
		{"goto space", false, BackendAction{Kind: ActionGoto, URL: "https://publisher.example/a b"}},
		{"goto javascript", false, BackendAction{Kind: ActionGoto, URL: "javascript:alert(1)"}},
		{"goto both", false, BackendAction{Kind: ActionGoto, URLSource: URLSourceDOI, URL: "https://publisher.example/"}},
		{"goto neither", false, BackendAction{Kind: ActionGoto}},
		{"save_pdf tab", true, BackendAction{Kind: ActionSavePDF}},
		{"save_pdf link", true, BackendAction{Kind: ActionSavePDF, Control: "pdf"}},
		{"save_pdf button", false, BackendAction{Kind: ActionSavePDF, Control: "go"}},
		{"scroll down", true, BackendAction{Kind: ActionScroll, Direction: "down"}},
		{"scroll up", true, BackendAction{Kind: ActionScroll, Direction: "up"}},
		{"scroll sideways", false, BackendAction{Kind: ActionScroll, Direction: "left"}},
		{"scroll without direction", false, BackendAction{Kind: ActionScroll}},
		{"wait", true, BackendAction{Kind: ActionWait}},
		{"back", true, BackendAction{Kind: ActionBack}},
		{"done", true, BackendAction{Kind: ActionDone}},
		{"blocked", true, BackendAction{Kind: ActionBlocked, Blocker: "no_access"}},
		{"blocked unknown blocker", false, BackendAction{Kind: ActionBlocked, Blocker: "captcha"}},
		{"blocked without blocker", false, BackendAction{Kind: ActionBlocked}},
		{"unknown kind", false, BackendAction{Kind: "submit"}},
		{"empty kind", false, BackendAction{}},
		{"click with text source", false, BackendAction{Kind: ActionClick, Control: "pdf", TextSource: TextSourceDOI}},
		{"click with submit", false, BackendAction{Kind: ActionClick, Control: "pdf", Submit: true}},
		{"type with option", false, BackendAction{Kind: ActionType, Control: "org", TextSource: TextSourceDOI, Option: new(0)}},
		{"select with submit", false, BackendAction{Kind: ActionSelect, Control: "country", Option: new(0), Submit: true}},
		{"open with url", false, BackendAction{Kind: ActionOpen, Control: "pdf", URL: "https://publisher.example/"}},
		{"goto with control", false, BackendAction{Kind: ActionGoto, Control: "pdf", URLSource: URLSourceDOI}},
		{"save_pdf with direction", false, BackendAction{Kind: ActionSavePDF, Direction: "down"}},
		{"scroll with control", false, BackendAction{Kind: ActionScroll, Control: "pdf", Direction: "down"}},
		{"wait with blocker", false, BackendAction{Kind: ActionWait, Blocker: "other"}},
		{"back with url source", false, BackendAction{Kind: ActionBack, URLSource: URLSourceDOI}},
		{"done with control", false, BackendAction{Kind: ActionDone, Control: "pdf"}},
		{"blocked with control", false, BackendAction{Kind: ActionBlocked, Blocker: "other", Control: "pdf"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateDecisionV2(observationV2(), DecisionV2{Action: tt.action})
			if (err == nil) != tt.valid {
				t.Fatalf("valid=%v, err=%v", tt.valid, err)
			}
			if err != nil && tt.action.URL != "" && strings.Contains(err.Error(), tt.action.URL) {
				t.Fatal("validation error quoted the URL")
			}
		})
	}
	o := observationV2()
	o.TextSources = []string{TextSourceDOI}
	if err := ValidateDecisionV2(o, DecisionV2{Action: BackendAction{Kind: ActionType, Control: "org", TextSource: TextSourceInstitution}}); err == nil {
		t.Fatal("accepted a text source the request did not offer")
	}
	o.Revision = ""
	if err := ValidateDecisionV2(o, DecisionV2{Action: BackendAction{Kind: ActionWait}}); err == nil {
		t.Fatal("accepted a decision against an invalid observation")
	}
}

func TestGotoURLHost(t *testing.T) {
	for raw, want := range map[string]string{
		"https://Publisher.Example/a?b": "publisher.example",
		"https://[2001:db8::1]:8443/x":  "[2001:db8::1]",
		"https://doi.org":               "doi.org",
	} {
		if got, ok := GotoURLHost(raw); !ok || got != want {
			t.Fatalf("%s: %q %v", raw, got, ok)
		}
	}
}

func TestTypeSafeStateKeepsOnlyV1Roles(t *testing.T) {
	state := typeSafeState(observationV2())
	var ids []string
	for _, c := range state.Controls {
		ids = append(ids, c.ID)
	}
	if !reflect.DeepEqual(ids, []string{"pdf", "go", "off"}) {
		t.Fatalf("controls offered to the one-choice request: %v", ids)
	}
	if err := state.Validate(); err != nil {
		t.Fatal(err)
	}
}
