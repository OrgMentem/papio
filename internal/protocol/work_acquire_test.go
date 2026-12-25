// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package protocol

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestWorkAcquireRoundTrip(t *testing.T) {
	off := false
	for _, tc := range []struct {
		typ     string
		payload any
	}{
		{MsgWorkAcquire, &WorkAcquirePayload{RequestID: "work-req-0001", Input: "arXiv:2301.08745"}},
		{MsgWorkAcquire, &WorkAcquirePayload{
			RequestID: "work-req-0001", Identifiers: &Identifiers{DOI: "10.1000/x", PMID: "1", ArXiv: "2301.08745", ISBN: "9781461330875", OpenAlex: "W1"},
			Title: "An Example Paper", Authors: []string{"A. Researcher"}, Year: 2026, Collection: "Reading", Label: "seminar", AutoImport: &off,
		}},
		{MsgWorkAcquireAck, &WorkAcquireAckPayload{RequestID: "work-req-0001", JobID: "job_work_0001", Duplicate: true, Outcome: "already_queued", Work: "pmid:1"}},
		{MsgWorkAcquireAck, &WorkAcquireAckPayload{RequestID: "work-req-0001", Error: "invalid DOI"}},
	} {
		data, err := json.Marshal(map[string]any{
			"protocol": BrowserProtocolVersion, "type": tc.typ, "msg_id": "work-acquire-001", "seq": 1, "payload": tc.payload,
		})
		if err != nil {
			t.Fatal(err)
		}
		msg, err := DecodeBrowserMessage(data)
		if err != nil {
			t.Fatalf("decode %s: %v", data, err)
		}
		if !reflect.DeepEqual(msg.Payload, tc.payload) {
			t.Errorf("round trip = %+v, want %+v", msg.Payload, tc.payload)
		}
	}
}

// Both decoders already read the shared corpus; this holds the published schema
// to the same verdicts for the work_acquire pair.
func TestWorkAcquireSchemaAgreesWithDecoder(t *testing.T) {
	schema := compileSchema(t, "browser-v1.schema.json")
	for _, dir := range []string{"valid", "invalid"} {
		paths, err := filepath.Glob(filepath.Join("..", "..", "testdata", "protocol", dir, "browser-work-acquire*.json"))
		if err != nil || len(paths) == 0 {
			t.Fatalf("no %s fixtures: %v", dir, err)
		}
		for _, path := range paths {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var doc any
			if err := json.NewDecoder(strings.NewReader(string(data))).Decode(&doc); err != nil {
				t.Fatal(err)
			}
			_, decodeErr := DecodeBrowserMessage(data)
			schemaErr := schema.Validate(doc)
			if (decodeErr == nil) != (dir == "valid") || (schemaErr == nil) != (dir == "valid") {
				t.Errorf("%s: decoder %v, schema %v", filepath.Base(path), decodeErr, schemaErr)
			}
		}
	}
}
