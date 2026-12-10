// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package acquisitionagent_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"papio/internal/acquisitionagent"
)

// This independent implementation uses only the public interface: no cloud
// client, key, HTTP, or package-internal request and response types.
type localBackend struct {
	action acquisitionagent.BackendAction
}

func (b localBackend) Decide(ctx context.Context, o acquisitionagent.ObservationV2) (acquisitionagent.DecisionV2, error) {
	if err := ctx.Err(); err != nil {
		return acquisitionagent.DecisionV2{}, err
	}
	if err := o.Validate(); err != nil {
		return acquisitionagent.DecisionV2{}, err
	}
	return acquisitionagent.DecisionV2{Action: b.action, Model: "local"}, nil
}

var _ acquisitionagent.Backend = localBackend{}

func TestInjectedLocalBackendConformance(t *testing.T) {
	o := acquisitionagent.ObservationV2{
		Revision: strings.Repeat("a", 64), DOI: "10.1234/article",
		Controls: []acquisitionagent.ControlV2{
			{ID: "download", Role: "link", Label: "PDF"},
			{ID: "org", Role: "textbox", Label: "Organisation"},
			{ID: "disabled", Role: "button", Disabled: true},
		},
		TextSources: []string{acquisitionagent.TextSourceInstitution},
	}
	for _, tt := range []struct {
		name   string
		action acquisitionagent.BackendAction
		valid  bool
	}{
		{"click", acquisitionagent.BackendAction{Kind: acquisitionagent.ActionClick, Control: "download"}, true},
		{"wait", acquisitionagent.BackendAction{Kind: acquisitionagent.ActionWait}, true},
		{"blocked", acquisitionagent.BackendAction{Kind: acquisitionagent.ActionBlocked, Blocker: "sign_in"}, true},
		{"type offered", acquisitionagent.BackendAction{Kind: acquisitionagent.ActionType, Control: "org", TextSource: acquisitionagent.TextSourceInstitution}, true},
		{"type not offered", acquisitionagent.BackendAction{Kind: acquisitionagent.ActionType, Control: "org", TextSource: acquisitionagent.TextSourceTitle}, false},
		{"disabled", acquisitionagent.BackendAction{Kind: acquisitionagent.ActionClick, Control: "disabled"}, false},
		{"invented", acquisitionagent.BackendAction{Kind: acquisitionagent.ActionClick, Control: "invented"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var backend acquisitionagent.Backend = localBackend{action: tt.action}
			d, err := backend.Decide(context.Background(), o)
			if err != nil {
				t.Fatal(err)
			}
			if err := acquisitionagent.ValidateDecisionV2(o, d); (err == nil) != tt.valid {
				t.Fatalf("validation error=%v, want valid=%v", err, tt.valid)
			}
		})
	}
}

// conformanceAnswer is what a fake makes its backend answer: an action key,
// or a goto address.
type conformanceAnswer struct{ key, url string }

func (a conformanceAnswer) json() string {
	if a.url != "" {
		raw, _ := json.Marshal(map[string]string{"action": "goto", "url": a.url})
		return string(raw)
	}
	raw, _ := json.Marshal(map[string]string{"action": a.key})
	return string(raw)
}

type fakeTransport func(*http.Request) (*http.Response, error)

func (f fakeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func okResponse(body string) *http.Response {
	return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

// conformanceBackends builds each shipped backend around a fake transport or
// process that answers the case's answer to the request it receives.
var conformanceBackends = []struct {
	name    string
	gotoURL bool
	make    func(*testing.T, conformanceAnswer) acquisitionagent.Backend
}{
	{"typesafe", false, func(t *testing.T, answer conformanceAnswer) acquisitionagent.Backend {
		backend, err := acquisitionagent.NewTypeSafe(acquisitionagent.TypeSafeConfig{APIKey: "test-key", Client: &http.Client{Transport: fakeTransport(func(req *http.Request) (*http.Response, error) {
			var body struct {
				Questions map[string]struct {
					Criteria map[string]string `json:"criteria"`
				} `json:"questions"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			probabilities := map[string]float64{}
			for key := range body.Questions["action"].Criteria {
				probabilities[key] = 0
			}
			probabilities[answer.key] = 1
			raw, _ := json.Marshal(map[string]any{
				"model":   "jev-1.13.0",
				"answers": map[string]any{"action": map[string]any{"type": "choice", "choice": answer.key, "probabilities": probabilities, "confidence": 1}},
				"usage":   map[string]int{"input_tokens": 1, "output_tokens": 1},
			})
			return okResponse(string(raw)), nil
		})}})
		if err != nil {
			t.Fatal(err)
		}
		return backend
	}},
	{"openai", true, func(t *testing.T, answer conformanceAnswer) acquisitionagent.Backend {
		backend, err := acquisitionagent.NewOpenAI(acquisitionagent.OpenAIConfig{BaseURL: "https://llm.example/v1", Model: "m", APIKey: "test-key",
			Client: &http.Client{Transport: fakeTransport(func(req *http.Request) (*http.Response, error) {
				_, _ = io.Copy(io.Discard, req.Body)
				raw, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": answer.json()}}}})
				return okResponse(string(raw)), nil
			})}})
		if err != nil {
			t.Fatal(err)
		}
		return backend
	}},
	{"command", true, func(t *testing.T, answer conformanceAnswer) acquisitionagent.Backend {
		if runtime.GOOS == "windows" {
			t.Skip("the fake process is a POSIX shell script")
		}
		backend, err := acquisitionagent.NewCommand(acquisitionagent.CommandConfig{Argv: []string{"/bin/sh", "-c", `cat >/dev/null; printf '%s' "$1"`, "sh", answer.json()}})
		if err != nil {
			t.Fatal(err)
		}
		return backend
	}},
}

func TestBackendConformance(t *testing.T) {
	o := acquisitionagent.ObservationV2{
		Revision: strings.Repeat("b", 64), DOI: "10.1234/article", Title: "Article",
		Page: acquisitionagent.PageV2{Host: "publisher.example", Path: "/article", ContentType: "text/html", HTTPStatus: 200},
		Text: []string{"# Article"},
		Controls: []acquisitionagent.ControlV2{
			{ID: "pdf", Role: "link", Label: "PDF"},
			{ID: "org", Role: "textbox", Label: "Organisation"},
			{ID: "country", Role: "select", Label: "Country", Options: []string{"A", "B"}},
			{ID: "go", Role: "button", Label: "Go"},
			{ID: "off", Role: "button", Label: "Off", Disabled: true},
		},
		History:     []string{},
		TextSources: []string{acquisitionagent.TextSourceInstitution, acquisitionagent.TextSourceDOI},
		URLSources:  []string{acquisitionagent.URLSourceDOI, acquisitionagent.URLSourceRoute},
	}
	one := 1
	type action = acquisitionagent.BackendAction
	cases := []struct {
		name   string
		answer conformanceAnswer
		want   *action // nil: unusable
		url    bool    // needs a backend that answers goto addresses
	}{
		{"click", conformanceAnswer{key: "click:go"}, &action{Kind: "click", Control: "go"}, false},
		{"type", conformanceAnswer{key: "type:org:institution"}, &action{Kind: "type", Control: "org", TextSource: "institution"}, false},
		{"type submit", conformanceAnswer{key: "type:org:doi:submit"}, &action{Kind: "type", Control: "org", TextSource: "doi", Submit: true}, false},
		{"select", conformanceAnswer{key: "select:country:1"}, &action{Kind: "select", Control: "country", Option: &one}, false},
		{"open", conformanceAnswer{key: "open:pdf"}, &action{Kind: "open", Control: "pdf"}, false},
		{"goto doi", conformanceAnswer{key: "goto:doi"}, &action{Kind: "goto", URLSource: "doi"}, false},
		{"goto route", conformanceAnswer{key: "goto:route"}, &action{Kind: "goto", URLSource: "route"}, false},
		{"goto url", conformanceAnswer{url: "https://platform.example/item/1"}, &action{Kind: "goto", URL: "https://platform.example/item/1"}, true},
		{"save_pdf", conformanceAnswer{key: "save_pdf"}, &action{Kind: "save_pdf"}, false},
		{"save_pdf link", conformanceAnswer{key: "save_pdf:pdf"}, &action{Kind: "save_pdf", Control: "pdf"}, false},
		{"scroll down", conformanceAnswer{key: "scroll:down"}, &action{Kind: "scroll", Direction: "down"}, false},
		{"scroll up", conformanceAnswer{key: "scroll:up"}, &action{Kind: "scroll", Direction: "up"}, false},
		{"wait", conformanceAnswer{key: "wait"}, &action{Kind: "wait"}, false},
		{"back", conformanceAnswer{key: "back"}, &action{Kind: "back"}, false},
		{"done", conformanceAnswer{key: "done"}, &action{Kind: "done"}, false},
		{"disabled control", conformanceAnswer{key: "click:off"}, nil, false},
		{"invented control", conformanceAnswer{key: "click:invented"}, nil, false},
		{"type into a button", conformanceAnswer{key: "type:go:doi"}, nil, false},
		{"source not offered", conformanceAnswer{key: "type:org:title"}, nil, false},
		{"option out of range", conformanceAnswer{key: "select:country:2"}, nil, false},
		{"open a button", conformanceAnswer{key: "open:go"}, nil, false},
		{"bare goto key", conformanceAnswer{key: "goto"}, nil, false},
		{"v1 choice", conformanceAnswer{key: "WAIT"}, nil, false},
		{"goto http", conformanceAnswer{url: "http://platform.example/item/1"}, nil, false},
		{"goto userinfo", conformanceAnswer{url: "https://user:pass@platform.example/item/1"}, nil, false},
		{"goto over 2000 bytes", conformanceAnswer{url: "https://platform.example/" + strings.Repeat("a", acquisitionagent.MaxGotoURLBytes)}, nil, false},
	}
	for _, blocker := range []string{"no_access", "sign_in", "challenge", "payment", "terms", "not_found", "other"} {
		cases = append(cases, struct {
			name   string
			answer conformanceAnswer
			want   *action
			url    bool
		}{"blocked " + blocker, conformanceAnswer{key: "blocked:" + blocker}, &action{Kind: "blocked", Blocker: blocker}, false})
	}
	for _, b := range conformanceBackends {
		t.Run(b.name, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					want := tc.want
					if tc.url && !b.gotoURL {
						want = nil // this backend cannot express a goto address
					}
					d, err := b.make(t, tc.answer).Decide(context.Background(), o)
					if want == nil {
						if err == nil {
							t.Fatalf("unusable answer accepted as %+v", d.Action)
						}
						return
					}
					if err != nil || !reflect.DeepEqual(d.Action, *want) {
						t.Fatalf("action=%+v err=%v", d.Action, err)
					}
					if err := acquisitionagent.ValidateDecisionV2(o, d); err != nil {
						t.Fatalf("decision fails validation: %v", err)
					}
				})
			}
		})
	}
}
