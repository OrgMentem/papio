// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package acquisitionagent

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// actionKey is the test's own encoding of an action as its key.
func actionKey(a BackendAction) string {
	switch a.Kind {
	case ActionScroll:
		return a.Kind + ":" + a.Direction
	case ActionGoto:
		return a.Kind + ":" + a.URLSource
	case ActionBlocked:
		return a.Kind + ":" + a.Blocker
	case ActionType:
		key := a.Kind + ":" + a.Control + ":" + a.TextSource
		if a.Submit {
			key += ":submit"
		}
		return key
	case ActionSelect:
		return a.Kind + ":" + a.Control + ":" + strconv.Itoa(*a.Option)
	}
	if a.Control != "" {
		return a.Kind + ":" + a.Control
	}
	return a.Kind
}

// candidateActions enumerates every action shape over o's controls (and one
// invented control), valid or not, except goto by url.
func candidateActions(o ObservationV2) []BackendAction {
	out := []BackendAction{{Kind: ActionWait}, {Kind: ActionBack}, {Kind: ActionDone}, {Kind: ActionSavePDF}}
	for _, d := range directions {
		out = append(out, BackendAction{Kind: ActionScroll, Direction: d})
	}
	for _, s := range urlSources {
		out = append(out, BackendAction{Kind: ActionGoto, URLSource: s})
	}
	for _, b := range blockers {
		out = append(out, BackendAction{Kind: ActionBlocked, Blocker: b})
	}
	ids := []string{"invented"}
	for _, c := range o.Controls {
		ids = append(ids, c.ID)
	}
	for _, id := range ids {
		for _, kind := range []string{ActionClick, ActionOpen, ActionSavePDF} {
			out = append(out, BackendAction{Kind: kind, Control: id})
		}
		for _, source := range textSources {
			for _, submit := range []bool{false, true} {
				out = append(out, BackendAction{Kind: ActionType, Control: id, TextSource: source, Submit: submit})
			}
		}
		for n := -1; n <= MaxOptions; n++ {
			out = append(out, BackendAction{Kind: ActionSelect, Control: id, Option: &n})
		}
	}
	return out
}

// NewPrompt offers exactly the actions ValidateDecisionV2 accepts, and each
// offered key parses back to the action it was built from.
func TestPromptOffersExactlyTheValidActions(t *testing.T) {
	for name, o := range map[string]ObservationV2{
		"full":       observationV2(),
		"no sources": func() ObservationV2 { o := observationV2(); o.TextSources = []string{}; return o }(),
		"one source": func() ObservationV2 { o := observationV2(); o.TextSources = []string{TextSourceTitle}; return o }(),
		"url sources": func() ObservationV2 {
			o := observationV2()
			o.URLSources = []string{URLSourceDOI, URLSourceRoute}
			return o
		}(),
		"doi only": func() ObservationV2 { o := observationV2(); o.URLSources = []string{URLSourceDOI}; return o }(),
	} {
		t.Run(name, func(t *testing.T) {
			p := NewPrompt(o)
			if !p.GotoURL {
				t.Fatal("a v2 observation must allow a goto address")
			}
			var valid []string
			for _, a := range candidateActions(o) {
				if ValidateDecisionV2(o, DecisionV2{Action: a}) == nil {
					valid = append(valid, actionKey(a))
				}
			}
			offered := slices.Clone(p.Actions)
			slices.Sort(valid)
			slices.Sort(offered)
			if !slices.Equal(slices.Compact(offered), offered) {
				t.Fatal("a key is offered twice")
			}
			if !slices.Equal(valid, offered) {
				t.Fatalf("offered %v\nvalid   %v", offered, valid)
			}
			for _, key := range p.Actions {
				a, err := ParseActionKey(key)
				if err != nil || actionKey(a) != key {
					t.Fatalf("%s parsed to %+v, %v", key, a, err)
				}
			}
		})
	}
}

func TestPromptOrderPutsFixedKeysThenPDFLinks(t *testing.T) {
	o := observationV2()
	o.URLSources = []string{URLSourceDOI, URLSourceRoute}
	o.Controls = []ControlV2{
		{ID: "first", Role: "button"},
		{ID: "later_pdf", Role: "link", PDF: new(true)},
		{ID: "not_pdf", Role: "link", PDF: new(false)},
	}
	want := []string{"wait", "back", "done", "scroll:down", "scroll:up", "goto:doi", "goto:route", "save_pdf",
		"blocked:no_access", "blocked:sign_in", "blocked:challenge", "blocked:payment", "blocked:terms", "blocked:not_found", "blocked:other",
		"click:later_pdf", "open:later_pdf", "save_pdf:later_pdf", "click:first", "click:not_pdf", "open:not_pdf", "save_pdf:not_pdf"}
	if got := NewPrompt(o).Actions; !slices.Equal(got, want) {
		t.Fatalf("order %v", got)
	}
}

// A v1 request can carry only click, wait and blocked, so a v1-shaped
// observation is offered nothing else; any v2 evidence lifts that.
func TestPromptForV1ShapedObservation(t *testing.T) {
	o := observation().V2()
	p := NewPrompt(o)
	want := []string{"wait", "blocked:no_access", "blocked:sign_in", "blocked:challenge", "blocked:payment", "blocked:terms", "blocked:not_found", "blocked:other", "click:c_1"}
	if p.GotoURL || !slices.Equal(p.Actions, want) {
		t.Fatalf("v1 prompt %v goto=%v", p.Actions, p.GotoURL)
	}
	if strings.Contains(p.InstructionsWithAnswer(), `"url"`) {
		t.Fatal("v1 answer format offers a goto address")
	}
	for name, edit := range map[string]func(*ObservationV2){
		"host":   func(o *ObservationV2) { o.Page.Host = "publisher.example" },
		"text":   func(o *ObservationV2) { o.Text = []string{"Article"} },
		"source": func(o *ObservationV2) { o.TextSources = []string{TextSourceDOI} },
		"role":   func(o *ObservationV2) { o.Controls = append(o.Controls, ControlV2{ID: "box", Role: "textbox"}) },
		"pdf":    func(o *ObservationV2) { o.Controls[0].PDF = new(true) },
	} {
		v2 := observation().V2()
		edit(&v2)
		if p := NewPrompt(v2); !p.GotoURL || !p.Offers("back") {
			t.Fatalf("%s: v2 evidence still offered as v1", name)
		}
	}
}

func TestParseActionKeyRejectsMalformedKeys(t *testing.T) {
	for _, key := range []string{"", "WAIT", "wait:", "wait:x", "click", "click:", "click:WAIT", "click:a:b", "click:a b",
		"select:s", "select:s:01", "select:s:-1", "select:s:+1", "select:s:1:x", "select:s:x",
		"type:t", "type:t:phone", "type:t:doi:Submit", "type:t:doi:submit:x", "type:WAIT:doi",
		"scroll", "scroll:left", "goto", "goto:url", "goto:https://doi.org/x", "blocked", "blocked:unknown", "save_pdf:", "open:x:y", "back:x"} {
		if a, err := ParseActionKey(key); err == nil {
			t.Errorf("%q parsed to %+v", key, a)
		}
	}
}

func TestParseAnswer(t *testing.T) {
	p := NewPrompt(observationV2())
	long := "https://publisher.example/" + strings.Repeat("a", MaxGotoURLBytes)
	for raw, want := range map[string]*BackendAction{
		`{"action":"click:go"}`:                                   {Kind: ActionClick, Control: "go"},
		" {\"action\" : \"select:country:1\"}\n":                  {Kind: ActionSelect, Control: "country", Option: new(1)},
		`{"action":"goto","url":"https://other.example/a?b#c"}`:   {Kind: ActionGoto, URL: "https://other.example/a?b#c"},
		`{"url":"https://other.example/","action":"goto"}`:        {Kind: ActionGoto, URL: "https://other.example/"},
		`{"action":"click:off"}`:                                  nil, // disabled, not offered
		`{"action":"click:invented"}`:                             nil,
		`{"action":"goto"}`:                                       nil,
		`{"action":"goto:url"}`:                                   nil,
		`{"action":"goto","url":"http://other.example/"}`:         nil,
		`{"action":"goto","url":"https://user@other.example/"}`:   nil,
		`{"action":"goto","url":"https://user:pw@other.example"}`: nil,
		`{"action":"goto","url":"` + long + `"}`:                  nil,
		`{"action":"goto","url":null}`:                            nil,
		`{"action":"wait","url":"https://other.example/"}`:        nil,
		`{"action":"wait","reason":"x"}`:                          nil,
		`{"action":"wait","action":"back"}`:                       nil,
		`{"action":null}`:                                         nil,
		`{"action":1}`:                                            nil,
		`{}`:                                                      nil,
		`[{"action":"wait"}]`:                                     nil,
		`{"action":"wait"}{}`:                                     nil,
		"```json\n{\"action\":\"wait\"}\n```":                     nil,
		`wait`:                                                    nil,
	} {
		got, err := p.ParseAnswer([]byte(raw))
		if want == nil {
			if err == nil {
				t.Errorf("%s accepted as %+v", raw, got)
			}
			continue
		}
		if err != nil || actionKey(got) != actionKey(*want) || got.URL != want.URL {
			t.Errorf("%s: %+v, %v", raw, got, err)
		}
	}
	v1 := NewPrompt(observation().V2())
	if _, err := v1.ParseAnswer([]byte(`{"action":"goto","url":"https://other.example/"}`)); err == nil {
		t.Error("a v1 prompt accepted a goto address")
	}
}

// A goto url_source is offered, and accepted, only when the daemon resolved
// it for this job.
func TestPromptOffersOnlyResolvedURLSources(t *testing.T) {
	o := observationV2()
	for sources, want := range map[string][]string{"": nil, "doi": {"goto:doi"}, "doi route": {"goto:doi", "goto:route"}, "route": {"goto:route"}} {
		o.URLSources = strings.Fields(sources)
		var got []string
		for _, key := range NewPrompt(o).Actions {
			if strings.HasPrefix(key, "goto:") {
				got = append(got, key)
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("url sources %q offered %v", sources, got)
		}
		for _, source := range []string{URLSourceDOI, URLSourceRoute} {
			err := ValidateDecisionV2(o, DecisionV2{Action: BackendAction{Kind: ActionGoto, URLSource: source}})
			if (err == nil) != slices.Contains(o.URLSources, source) {
				t.Fatalf("url sources %q: goto:%s validation %v", sources, source, err)
			}
		}
	}
	o.URLSources = []string{URLSourceDOI, URLSourceDOI}
	if o.Validate() == nil {
		t.Fatal("accepted a duplicate url source")
	}
	o.URLSources = []string{"url"}
	if o.Validate() == nil {
		t.Fatal("accepted an unknown url source")
	}
	// The field is the daemon's: it never appears in an encoded observation.
	o.URLSources = []string{URLSourceDOI}
	raw, _ := json.Marshal(o)
	if strings.Contains(string(raw), "url_sources") || strings.Contains(string(raw), "URLSources") {
		t.Fatalf("url sources encoded: %s", raw)
	}
}

// Live run 2026-12-11: the model reported blocked:sign_in on a PDF viewer
// still showing its loading shell under a header account button, and repeated
// open on one link fourteen times while history said only "page changed".
func TestInstructionsNameSignInLoadingAndRepeats(t *testing.T) {
	for _, rule := range []string{
		"even when its header offers an account or sign-in link; such a link is not a blocker",
		"blocked:sign_in only when the page demands credentials before it shows any content",
		"a page that is still loading (a loading message or spinner, little or no content yet) calls for wait, not blocked",
		"prefer an untried route over a failed save",
	} {
		if !strings.Contains(Instructions, rule) {
			t.Errorf("Instructions lack %q", rule)
		}
	}
}

func TestStalledStepRequiresSpecificEvidence(t *testing.T) {
	for _, tc := range []struct {
		line, key string
		stalled   bool
	}{
		{"save_pdf -> the PDF could not be fetched", "save_pdf", true},
		{"save_pdf pdf -> a viewer, not a PDF file. Try open pdf", "save_pdf:pdf", true},
		{"click pdf -> already tried without a change; choose another control", "click:pdf", true},
		{"goto -> no page change", "", true},
		{"open pdf -> navigated to viewer.example", "", false},
		{"click pdf -> page changed: +2 controls", "", false},
		{"save_pdf -> the page changed before the action", "", false},
		{"other text about no page change", "", false},
	} {
		if key, stalled := stalledStep(tc.line); key != tc.key || stalled != tc.stalled {
			t.Errorf("%q: got (%q, %t), want (%q, %t)", tc.line, key, stalled, tc.key, tc.stalled)
		}
	}
}
