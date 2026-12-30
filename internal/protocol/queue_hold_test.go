// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package protocol

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestQueueHoldRoundTrip(t *testing.T) {
	schema := compileSchema(t, "browser-v1.schema.json")
	for _, reason := range []string{
		"drive_slot", "provider_lease", "challenge_cooldown", "permission", "control",
		"engagement", "offer_missing", "session_evidence", "session_gate", "sign_in",
		"presence", "effect_lane", "pause",
	} {
		want := &BrowserMessage{
			Protocol: BrowserProtocolVersion, Type: MsgQueueHoldV1, MsgID: "hold_0001", JobID: "job_hold_001", Seq: 1,
			Payload: &QueueHoldV1Payload{OfferID: "offer_001", Reason: reason},
		}
		data, err := json.Marshal(want)
		if err != nil {
			t.Fatal(err)
		}
		got, err := DecodeBrowserMessage(data)
		if err != nil {
			t.Errorf("%s: %v", reason, err)
			continue
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: round trip = %+v, want %+v", reason, got, want)
		}
		var doc any
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		if err := schema.Validate(doc); err != nil {
			t.Errorf("%s: schema: %v", reason, err)
		}
	}
}

// The decoder and the published schema must refuse the same frames.
func TestQueueHoldFailsClosed(t *testing.T) {
	const (
		job     = `"job_id":"job_hold_001",`
		payload = `{"offer_id":"offer_001","reason":"drive_slot"}`
	)
	schema := compileSchema(t, "browser-v1.schema.json")
	for _, tc := range []struct{ name, typ, job, payload string }{
		{"no job", MsgQueueHoldV1, "", payload},
		{"null job", MsgQueueHoldV1, `"job_id":null,`, payload},
		{"empty job", MsgQueueHoldV1, `"job_id":"",`, payload},
		{"short job", MsgQueueHoldV1, `"job_id":"short",`, payload},
		{"noncanonical job", MsgQueueHoldV1, `"Job_ID":"job_hold_001",`, payload},
		{"unknown envelope field", MsgQueueHoldV1, job + `"reason":"drive_slot",`, payload},
		{"newer frame", "queue_hold_v2", job, payload},
		{"newer reason", MsgQueueHoldV1, job, `{"offer_id":"offer_001","reason":"future_reason"}`},
		{"null payload", MsgQueueHoldV1, job, `null`},
		{"list payload", MsgQueueHoldV1, job, `[]`},
		{"empty payload", MsgQueueHoldV1, job, `{}`},
		{"no offer", MsgQueueHoldV1, job, `{"reason":"drive_slot"}`},
		{"null offer", MsgQueueHoldV1, job, `{"offer_id":null,"reason":"drive_slot"}`},
		{"numeric offer", MsgQueueHoldV1, job, `{"offer_id":12345678,"reason":"drive_slot"}`},
		{"short offer", MsgQueueHoldV1, job, `{"offer_id":"short","reason":"drive_slot"}`},
		{"long offer", MsgQueueHoldV1, job, `{"offer_id":"` + strings.Repeat("a", 65) + `","reason":"drive_slot"}`},
		{"offer charset", MsgQueueHoldV1, job, `{"offer_id":"offer 001","reason":"drive_slot"}`},
		{"offer newline", MsgQueueHoldV1, job, `{"offer_id":"offer_001\n","reason":"drive_slot"}`},
		{"no reason", MsgQueueHoldV1, job, `{"offer_id":"offer_001"}`},
		{"null reason", MsgQueueHoldV1, job, `{"offer_id":"offer_001","reason":null}`},
		{"empty reason", MsgQueueHoldV1, job, `{"offer_id":"offer_001","reason":""}`},
		{"reason case", MsgQueueHoldV1, job, `{"offer_id":"offer_001","reason":"Drive_Slot"}`},
		{"free text reason", MsgQueueHoldV1, job, `{"offer_id":"offer_001","reason":"waiting for publisher.example"}`},
		{"extra field", MsgQueueHoldV1, job, `{"offer_id":"offer_001","reason":"drive_slot","detail":"text"}`},
		{"job in payload", MsgQueueHoldV1, job, `{"offer_id":"offer_001","reason":"drive_slot","job_id":"job_hold_001"}`},
		{"noncanonical field", MsgQueueHoldV1, job, `{"offer_id":"offer_001","Reason":"drive_slot"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := `{"protocol":"papio-browser/1","type":"` + tc.typ + `","msg_id":"hold_0001",` + tc.job + `"seq":1,"payload":` + tc.payload + `}`
			var doc any
			if err := json.Unmarshal([]byte(raw), &doc); err != nil {
				t.Fatal(err)
			}
			if _, err := DecodeBrowserMessage([]byte(raw)); err == nil {
				t.Errorf("decoder accepted %s", raw)
			}
			if err := schema.Validate(doc); err == nil {
				t.Errorf("schema accepted %s", raw)
			}
		})
	}
}

// A host built before this frame ends the session on it, so the daemon must be
// able to tell that host apart.
func TestQueueHoldNeedsADeclaringHost(t *testing.T) {
	for _, feature := range []string{MsgQueueHoldV1, HandoffPermissionYieldFeature} {
		if !slices.Contains(HostRelayedFeatures, feature) {
			t.Errorf("%s is missing from HostRelayedFeatures", feature)
		}
	}
}
