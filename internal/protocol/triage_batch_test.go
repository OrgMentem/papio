// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package protocol

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func batchFrame(t *testing.T, msgType string, payload any) []byte {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"protocol": BrowserProtocolVersion, "type": msgType, "msg_id": "decide-batch-01", "seq": 1, "payload": payload,
	})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// The entry, id and detail caps are chosen so that no legal batch can cross the
// frame cap. "<" is the worst case: Go's encoder writes it as six bytes.
func TestLargestTriageBatchFitsTheFrameCap(t *testing.T) {
	request := TriageDecideBatchPayload{RequestID: strings.Repeat("r", 64)}
	result := TriageDecideBatchResultPayload{RequestID: request.RequestID}
	for i := range MaxTriageDecideBatch {
		id := fmt.Sprintf("hit:%02d:", i)
		id += strings.Repeat("<", MaxTriageBatchItemIDChars-len(id))
		request.Entries = append(request.Entries, TriageDecideBatchEntry{ItemID: id, Op: "dismiss"})
		result.Results = append(result.Results, TriageDecideBatchEntryResult{
			ItemID: id, Outcome: "already_applied", Detail: strings.Repeat("<", MaxTriageBatchDetailChars),
		})
	}
	for msgType, payload := range map[string]any{MsgTriageDecideBatch: request, MsgTriageDecideBatchResult: result} {
		data := batchFrame(t, msgType, payload)
		if len(data) > MaxBrowserMessageBytes {
			t.Fatalf("largest legal %s is %d bytes, cap %d", msgType, len(data), MaxBrowserMessageBytes)
		}
		if _, err := DecodeBrowserMessage(data); err != nil {
			t.Fatalf("largest legal %s refused: %v", msgType, err)
		}
	}
}

// The schema compares whole entries, so only the parsers can refuse two
// different decisions on one item.
func TestTriageBatchRefusesTwoDecisionsOnOneItem(t *testing.T) {
	_, err := DecodeBrowserMessage(batchFrame(t, MsgTriageDecideBatch, map[string]any{
		"request_id": "request-0101",
		"entries": []map[string]any{
			{"item_id": "hit:1:a", "op": "acquire"}, {"item_id": "hit:1:a", "op": "dismiss"},
		},
	}))
	if err == nil || !strings.Contains(err.Error(), "twice") {
		t.Fatalf("err = %v, want a duplicate refusal", err)
	}
}
