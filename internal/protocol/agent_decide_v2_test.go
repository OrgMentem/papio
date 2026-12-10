// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package protocol

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"

	"papio/internal/acquisitionagent"
)

type agentV2Case struct {
	Name        string   `json:"name"`
	Base        string   `json:"base"`
	Path        []string `json:"path"`
	Value       any      `json:"value"`
	Remove      bool     `json:"remove"`
	Valid       bool     `json:"valid"`
	SchemaValid *bool    `json:"schema_valid"`
}

// mutateFixture applies one corpus case to a decoded fixture in place.
func mutateFixture(t *testing.T, doc any, path []string, value any, remove bool) {
	t.Helper()
	at := doc
	for _, key := range path[:len(path)-1] {
		switch v := at.(type) {
		case map[string]any:
			at = v[key]
		case []any:
			index, err := strconv.Atoi(key)
			if err != nil {
				t.Fatal(err)
			}
			at = v[index]
		default:
			t.Fatalf("bad fixture path %v", path)
		}
	}
	fields := at.(map[string]any)
	key := path[len(path)-1]
	if remove {
		delete(fields, key)
	} else {
		fields[key] = value
	}
}

// The extension test (extension/test/agent-decide-v2-protocol.test.ts) and the
// published schema consume the same mutations. Schema exceptions are marked
// schema_valid: control-ID uniqueness across otherwise different controls and
// the DOI's UTF-8 byte bound.
func TestAgentDecideV2Conformance(t *testing.T) {
	var cases []agentV2Case
	raw, err := os.ReadFile(repoPath(t, "testdata", "protocol", "agent-decide-v2-cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	schema := compileSchema(t, "browser-v1.schema.json")
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			doc := readFixture(t, "valid", tc.Base+".json")
			mutateFixture(t, doc, tc.Path, tc.Value, tc.Remove)
			data, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			msg, err := DecodeBrowserMessage(data)
			if (err == nil) != tc.Valid {
				t.Errorf("Go accepted=%v, want %v: %v", err == nil, tc.Valid, err)
			}
			schemaValid := tc.Valid
			if tc.SchemaValid != nil {
				schemaValid = *tc.SchemaValid
			}
			if err := schema.Validate(doc); (err == nil) != schemaValid {
				t.Errorf("schema accepted=%v, want %v: %v", err == nil, schemaValid, err)
			}
			if tc.Valid && msg != nil {
				assertAgentDecideRoundTrip(t, msg)
			}
		})
	}
}

// A model-chosen DOI or title reaches the browser whole or not at all: the
// wire never truncates typed text.
func TestAgentActionV2TypedTextIsNeverTruncated(t *testing.T) {
	doi := "10.1234/" + strings.Repeat("a", 504)
	title := strings.Repeat("界", 400)
	for _, text := range []string{doi, title} {
		p := AgentDecideResultV2Payload{RequestID: "request-agent-v2-001", ObservationRevision: strings.Repeat("a", 64), Outcome: "decision",
			Action: &AgentActionV2{Kind: acquisitionagent.ActionType, Control: "control-2", Text: text}}
		if err := p.Validate(); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(BrowserMessage{Protocol: BrowserProtocolVersion, Type: MsgAgentDecideResultV2, MsgID: "message-agent-v2-002", JobID: "job-agent-001", Payload: p})
		if err != nil {
			t.Fatal(err)
		}
		msg, err := DecodeBrowserMessage(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := msg.Payload.(*AgentDecideResultV2Payload).Action.Text; got != text {
			t.Fatal("typed text changed on the wire")
		}
	}
	over := AgentActionV2{Kind: acquisitionagent.ActionType, Control: "control-2", Text: strings.Repeat("界", 513)}
	if over.Validate() == nil {
		t.Fatal("accepted 513 code points of typed text")
	}
}

// The daemon validates each action it builds before framing it, so a field of
// another kind is caught in the struct too, not only in an inbound frame.
func TestAgentActionV2ValidateRejectsForeignFields(t *testing.T) {
	for _, a := range []AgentActionV2{
		{Kind: acquisitionagent.ActionClick, Control: "control-1", Text: "x"},
		{Kind: acquisitionagent.ActionWait, Control: "control-1"},
		{Kind: acquisitionagent.ActionGoto, URL: "https://doi.org/10.1000/x", Option: new(0)},
		{Kind: acquisitionagent.ActionScroll, Direction: "down", Submit: true},
		{Kind: acquisitionagent.ActionBlocked, Blocker: "other", URL: "https://doi.org/"},
		{Kind: acquisitionagent.ActionType, Control: "control-2"},
	} {
		if a.Validate() == nil {
			t.Fatalf("accepted %+v", a)
		}
	}
}

// A Go caller that builds a request must send arrays: a nil list encodes as
// null, which every peer rejects.
func TestAgentDecideRequestV2ValidateRequiresArrays(t *testing.T) {
	base := AgentDecideRequestV2Payload{RequestID: "request-agent-v2-001", DriveAttemptID: "attempt-agent-001", Strategy: "generic", Revision: "1",
		Observation: acquisitionagent.ObservationV2{Revision: strings.Repeat("a", 64), DOI: "10.1000/example",
			Text: []string{}, Controls: []acquisitionagent.ControlV2{}, History: []string{}, TextSources: []string{}}}
	if err := base.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, clear := range []func(*acquisitionagent.ObservationV2){
		func(o *acquisitionagent.ObservationV2) { o.Text = nil },
		func(o *acquisitionagent.ObservationV2) { o.Controls = nil },
		func(o *acquisitionagent.ObservationV2) { o.History = nil },
		func(o *acquisitionagent.ObservationV2) { o.TextSources = nil },
	} {
		p := base
		clear(&p.Observation)
		if p.Validate() == nil {
			t.Fatal("accepted a nil list")
		}
	}
}
