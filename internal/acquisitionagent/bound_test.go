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

// Options go first, then controls from the end that are not PDF links, then
// text lines from the end, then PDF links from the end; each step stops as
// soon as the observation fits.
func TestBoundObservationTrimOrder(t *testing.T) {
	o := maxObservation()
	full := encodedSize(o)
	optionsOnly := o
	optionsOnly.Controls = slices.Clone(o.Controls)
	for i := range optionsOnly.Controls {
		if optionsOnly.Controls[i].Options != nil {
			optionsOnly.Controls[i].Options = optionsOnly.Controls[i].Options[:1]
		}
	}
	allOptions := encodedSize(optionsOnly)

	// A budget just below the full size drops options from the last select only.
	b := boundObservation(o, full-1)
	if len(b.Controls) != MaxControlsV2 || len(b.Text) != MaxTextLines || len(b.Controls[MaxControlsV2-2].Options) != MaxOptions-1 || len(b.Controls[0].Options) != MaxOptions {
		t.Fatal("a small overrun trimmed more than the last option")
	}
	// Once every select is down to one option, non-PDF controls go from the end.
	b = boundObservation(o, allOptions-1)
	if len(b.Text) != MaxTextLines || len(b.Controls) != MaxControlsV2-1 || b.Controls[len(b.Controls)-1].ID != o.Controls[MaxControlsV2-1].ID {
		t.Fatalf("controls=%d text=%d", len(b.Controls), len(b.Text))
	}
	// With every non-PDF control gone, text lines go from the end; PDF links stay.
	noControls := optionsOnly
	noControls.Controls = slices.DeleteFunc(slices.Clone(optionsOnly.Controls), func(c ControlV2) bool { return c.PDF == nil })
	b = boundObservation(o, encodedSize(noControls)-1)
	if len(b.Controls) != MaxControlsV2/10 || len(b.Text) != MaxTextLines-1 {
		t.Fatalf("controls=%d text=%d", len(b.Controls), len(b.Text))
	}
	for _, c := range b.Controls {
		if c.PDF == nil || !*c.PDF {
			t.Fatal("a non-PDF control outlived the text")
		}
	}
	// Last, PDF links go from the end.
	noText := noControls
	noText.Text = []string{}
	b = boundObservation(o, encodedSize(noText)-1)
	if len(b.Text) != 0 || len(b.Controls) != MaxControlsV2/10-1 || b.Controls[0].ID != noControls.Controls[0].ID {
		t.Fatalf("controls=%d text=%d", len(b.Controls), len(b.Text))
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
