// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package acquisitionagent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// maxObservation fills every field of a valid observation to its limit with
// "<", which the JSON encoder writes as six bytes, so it is the largest
// encoding a valid ObservationV2 has. Every tenth control is a PDF link.
func maxObservation() ObservationV2 {
	esc := func(n int) string { return strings.Repeat("<", n) }
	lines := func(n, runes int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = esc(runes)
		}
		return out
	}
	o := ObservationV2{
		Revision: strings.Repeat("ab", 32),
		DOI:      "10.1234/" + strings.Repeat("界", 168),
		Title:    esc(400),
		Page: PageV2{Host: strings.Repeat("h", MaxPageHostBytes), Path: "/" + esc(MaxPagePathRunes-1), Title: esc(MaxPageTitleRunes),
			ContentType: esc(MaxContentTypeSize), HTTPStatus: 599},
		Text:        lines(MaxTextLines, MaxTextLineRunes),
		History:     lines(MaxHistoryLines, MaxHistoryRunes),
		TextSources: []string{TextSourceInstitution, TextSourceDOI, TextSourceTitle},
	}
	for i := range MaxControlsV2 {
		id := fmt.Sprintf("%064d", i)
		if i%10 == 9 {
			o.Controls = append(o.Controls, ControlV2{ID: id, Role: "link", Label: esc(240), PDF: new(true), NewTab: new(true), Href: esc(MaxHrefRunes)})
			continue
		}
		o.Controls = append(o.Controls, ControlV2{ID: id, Role: "select", Label: esc(240), Options: lines(MaxOptions, MaxOptionRunes),
			Checked: new(true), Expanded: new(true), Filled: new(true)})
	}
	return o
}

func TestBoundObservationFitsAndStaysValid(t *testing.T) {
	o := maxObservation()
	if err := o.Validate(); err != nil {
		t.Fatal(err)
	}
	original := encodedSize(o)
	if original <= MaxObservationBytes {
		t.Fatalf("fixture encodes to only %d bytes", original)
	}
	before, _ := json.Marshal(o)
	bounded := BoundObservation(o)
	if after, _ := json.Marshal(o); string(after) != string(before) {
		t.Fatal("bounding modified the caller's observation")
	}
	if !reflect.DeepEqual(bounded, BoundObservation(o)) {
		t.Fatal("bounding is not deterministic")
	}
	size := encodedSize(bounded)
	if size > MaxObservationBytes || size < MaxObservationBytes-8<<10 {
		t.Fatalf("bounded to %d bytes, budget %d", size, MaxObservationBytes)
	}
	if err := bounded.Validate(); err != nil {
		t.Fatal(err)
	}
	if bounded.Revision != o.Revision || bounded.DOI != o.DOI || bounded.Title != o.Title || bounded.Page != o.Page ||
		!slices.Equal(bounded.History, o.History) || !slices.Equal(bounded.TextSources, o.TextSources) {
		t.Fatal("bounding trimmed the work, page, history or text sources")
	}
	// Every decision offered for the bounded observation is valid for it and
	// for the original.
	for _, key := range NewPrompt(bounded).Actions {
		a, _ := ParseActionKey(key)
		if ValidateDecisionV2(bounded, DecisionV2{Action: a}) != nil || ValidateDecisionV2(o, DecisionV2{Action: a}) != nil {
			t.Fatalf("offered %s is not valid", key)
		}
	}
	t.Logf("maximum valid observation: %d bytes; bounded: %d bytes, %d controls, %d text lines", original, size, len(bounded.Controls), len(bounded.Text))
}

// The trim order, always from the end: options (each select keeps one),
// disabled controls that are not PDF links, text lines down to the first 40,
// enabled controls that are not PDF links, the remaining text lines, then PDF
// links. A budget equal to the size after a stage yields exactly that stage.
func TestBoundObservationTrimOrder(t *testing.T) {
	o := maxObservation()
	isPDF := func(c ControlV2) bool { return c.PDF != nil && *c.PDF }
	for i := range o.Controls {
		if i%3 == 0 && !isPDF(o.Controls[i]) {
			o.Controls[i].Disabled = true
		}
	}
	keep := func(prev ObservationV2, drop func(ControlV2) bool) ObservationV2 {
		next := prev
		next.Controls = slices.DeleteFunc(slices.Clone(prev.Controls), drop)
		return next
	}
	options := o
	options.Controls = slices.Clone(o.Controls)
	for i := range options.Controls {
		if options.Controls[i].Options != nil {
			options.Controls[i].Options = options.Controls[i].Options[:1]
		}
	}
	disabled := keep(options, func(c ControlV2) bool { return c.Disabled && !isPDF(c) })
	text40 := disabled
	text40.Text = disabled.Text[:40]
	enabled := keep(text40, func(c ControlV2) bool { return !isPDF(c) })
	noText := enabled
	noText.Text = []string{}
	none := noText
	none.Controls = []ControlV2{}
	for _, stage := range []struct {
		name string
		want ObservationV2
	}{{"options", options}, {"disabled controls", disabled}, {"text to 40 lines", text40}, {"enabled controls", enabled}, {"remaining text", noText}, {"pdf links", none}} {
		got := boundObservation(o, encodedSize(stage.want))
		if !reflect.DeepEqual(got, stage.want) {
			t.Fatalf("%s: got %d controls, %d text lines; want %d, %d", stage.name, len(got.Controls), len(got.Text), len(stage.want.Controls), len(stage.want.Text))
		}
		for _, key := range NewPrompt(got).Actions {
			a, _ := ParseActionKey(key)
			if a.Control != "" && !slices.ContainsFunc(got.Controls, func(c ControlV2) bool { return c.ID == a.Control }) {
				t.Fatalf("%s: offered %s for a control not sent", stage.name, key)
			}
		}
	}
	// One byte less than the options stage drops one disabled control, the last.
	got := boundObservation(o, encodedSize(options)-1)
	if len(got.Controls) != len(options.Controls)-1 || len(got.Text) != MaxTextLines {
		t.Fatalf("controls=%d text=%d", len(got.Controls), len(got.Text))
	}
	if small := observationV2(); !reflect.DeepEqual(BoundObservation(small), small) {
		t.Fatal("an observation within the budget was changed")
	}
}

// Each backend sends the bounded observation and offers exactly the actions
// of the controls it sends.
func TestBackendsSendABoundedObservation(t *testing.T) {
	o := maxObservation()
	bounded := BoundObservation(o)
	wantActions := NewPrompt(bounded).Actions
	check := func(name string, sent ObservationV2, actions []string, request int) {
		t.Helper()
		if !reflect.DeepEqual(sent, bounded) || encodedSize(sent) > MaxObservationBytes {
			t.Fatalf("%s sent %d bytes of observation", name, encodedSize(sent))
		}
		for _, key := range actions {
			if !slices.Contains(wantActions, key) {
				t.Fatalf("%s offered %s for a control it did not send", name, key)
			}
		}
		t.Logf("%s request: %d bytes", name, request)
	}
	ts := newBackend(t, func(req *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(req.Body)
		payload := decodeTypeSafeRequest(t, raw)
		var keys []string
		for key := range payload.Questions["action"].Criteria {
			keys = append(keys, key)
		}
		if len(keys) != min(len(wantActions), MaxChoices) {
			t.Fatalf("typesafe offered %d choices", len(keys))
		}
		check("typesafe", payload.State, keys, len(raw))
		return response(200, choiceResponse(keys, "wait")), nil
	})
	if _, err := ts.Decide(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	oa := newOpenAI(t, "https://llm.example/v1", "k", func(req *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(req.Body)
		var body openAIRequestBody
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatal(err)
		}
		var user openAIRequest
		if err := json.Unmarshal([]byte(body.Messages[1].Content), &user); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(user.Actions, wantActions) {
			t.Fatal("openai actions do not match the bounded observation")
		}
		check("openai", user.Observation, user.Actions, len(raw))
		return response(200, chatResponse(`{"action":"wait"}`)), nil
	})
	if _, err := oa.Decide(context.Background(), o); err != nil {
		t.Fatal(err)
	}
}
