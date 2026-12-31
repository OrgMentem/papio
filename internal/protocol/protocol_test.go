// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// The shared fixture corpus is the conformance contract: every file under
// testdata/protocol/valid must decode, every file under testdata/protocol/invalid
// must be rejected — by this package and by the extension's TypeScript parser.

package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func decodeByPrefix(t *testing.T, name string, data []byte) error {
	t.Helper()
	switch {
	case strings.HasPrefix(name, "work-request-"):
		_, err := DecodeWorkRequest(data)
		return err
	case strings.HasPrefix(name, "acquisition-bundle-"):
		_, err := DecodeAcquisitionBundle(data)
		return err
	case strings.HasPrefix(name, "browser-"):
		_, err := DecodeBrowserMessage(data)
		return err
	default:
		t.Fatalf("fixture %q has no decoder prefix", name)
		return nil
	}
}

func corpusDir(t *testing.T, kind string) string {
	t.Helper()
	return filepath.Join("..", "..", "testdata", "protocol", kind)
}

func TestValidCorpusDecodes(t *testing.T) {
	dir := corpusDir(t, "valid")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read corpus: %v", err)
	}
	if len(entries) < 8 {
		t.Fatalf("valid corpus has %d fixtures, want at least 8", len(entries))
	}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		if derr := decodeByPrefix(t, e.Name(), data); derr != nil {
			t.Errorf("valid fixture %s rejected: %v", e.Name(), derr)
		}
	}
}

func TestInvalidCorpusFailsClosed(t *testing.T) {
	dir := corpusDir(t, "invalid")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read corpus: %v", err)
	}
	if len(entries) < 8 {
		t.Fatalf("invalid corpus has %d fixtures, want at least 8", len(entries))
	}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		if derr := decodeByPrefix(t, e.Name(), data); derr == nil {
			t.Errorf("invalid fixture %s was accepted; the contract must fail closed", e.Name())
		}
	}
}

func TestStrictDecodeRejectsTrailingDocuments(t *testing.T) {
	data, err := json.Marshal(WorkRequest{
		SchemaVersion:  WorkRequestSchemaVersion,
		RequestID:      "request-0001",
		Identifiers:    &Identifiers{DOI: "10.1000/example"},
		DesiredVersion: "any",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, trailing := range []string{`{}`, `trailing`} {
		if _, err := DecodeWorkRequest(append(data, trailing...)); err == nil {
			t.Fatalf("DecodeWorkRequest accepted trailing %q", trailing)
		}
	}
}

func TestZotioItemKeyValidationMatchesV1Schema(t *testing.T) {
	bundleFixture, err := os.ReadFile(filepath.Join(corpusDir(t, "valid"), "acquisition-bundle-min.json"))
	if err != nil {
		t.Fatal(err)
	}
	var bundleFields map[string]any
	if err := json.Unmarshal(bundleFixture, &bundleFields); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		key     string
		wantErr bool
	}{
		{key: "A"},
		{key: "ab12CD34"},
		{key: strings.Repeat("a", 32)},
		{key: "ab-12", wantErr: true},
		{key: strings.Repeat("a", 33), wantErr: true},
	} {
		t.Run(tc.key, func(t *testing.T) {
			requestData, err := json.Marshal(WorkRequest{
				SchemaVersion:  WorkRequestSchemaVersion,
				RequestID:      "request-0001",
				Identifiers:    &Identifiers{DOI: "10.1000/example"},
				ZotioItemKey:   tc.key,
				DesiredVersion: "any",
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := DecodeWorkRequest(requestData); (err != nil) != tc.wantErr {
				t.Fatalf("DecodeWorkRequest() error = %v, want error %t", err, tc.wantErr)
			}

			bundleFields["zotio_item_key"] = tc.key
			bundleData, err := json.Marshal(bundleFields)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := DecodeAcquisitionBundle(bundleData); (err != nil) != tc.wantErr {
				t.Fatalf("DecodeAcquisitionBundle() error = %v, want error %t", err, tc.wantErr)
			}
		})
	}
}

func TestHelloAckPayloadRoundTripAndBounds(t *testing.T) {
	frame := func(payload any) []byte {
		t.Helper()
		data, err := json.Marshal(map[string]any{
			"protocol": BrowserProtocolVersion,
			"type":     MsgHelloAck,
			"msg_id":   "daemon-ack-001",
			"seq":      1,
			"payload":  payload,
		})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}

	msg, err := DecodeBrowserMessage(frame(HelloAckPayload{
		DaemonVersion: "0.1.0",
		Features:      []string{"browser_handoff"},
	}))
	if err != nil {
		t.Fatalf("decode hello_ack: %v", err)
	}
	payload := msg.Payload.(*HelloAckPayload)
	if payload.DaemonVersion != "0.1.0" || len(payload.Features) != 1 || payload.Features[0] != "browser_handoff" {
		t.Fatalf("round-trip payload = %#v", payload)
	}
	if _, err := DecodeBrowserMessage(frame(EmptyPayload{})); err != nil {
		t.Fatalf("empty hello_ack rejected: %v", err)
	}
	if _, err := DecodeBrowserMessage(frame(map[string]any{"daemon_version": strings.Repeat("v", 51)})); err == nil {
		t.Fatal("hello_ack accepted daemon_version longer than 50 chars")
	}
	features := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("feature_%02d_v1", i)
		}
		return out
	}
	if _, err := DecodeBrowserMessage(frame(HelloAckPayload{Features: features(MaxHelloAckFeatures)})); err != nil {
		t.Fatalf("hello_ack rejected %d features: %v", MaxHelloAckFeatures, err)
	}
	if _, err := DecodeBrowserMessage(frame(HelloAckPayload{Features: features(MaxHelloAckFeatures + 1)})); err == nil || !strings.Contains(err.Error(), "hello_ack.features capped at 64") {
		t.Fatalf("hello_ack with %d features: err = %v, want the 64 cap", MaxHelloAckFeatures+1, err)
	}
	if _, err := DecodeBrowserMessage(frame(map[string]any{"features": []any{nil}})); err == nil {
		t.Fatal("hello_ack accepted null feature entry")
	}
	acked, err := DecodeBrowserMessage(frame(HelloAckPayload{
		ResolverOrigins: []string{"https://onesearch.library.example.edu", "https://example.primo.exlibrisgroup.com"},
	}))
	if err != nil {
		t.Fatalf("decode resolver_origins: %v", err)
	}
	if got := acked.Payload.(*HelloAckPayload).ResolverOrigins; len(got) != 2 || got[0] != "https://onesearch.library.example.edu" {
		t.Fatalf("resolver_origins round-trip = %#v", got)
	}
	if _, err := DecodeBrowserMessage(frame(map[string]any{"resolver_origins": make([]string, 33)})); err == nil {
		t.Fatal("hello_ack accepted more than 32 resolver_origins")
	}
	if _, err := DecodeBrowserMessage(frame(map[string]any{"resolver_origins": []any{nil}})); err == nil {
		t.Fatal("hello_ack accepted null resolver_origin entry")
	}
	for _, bad := range []string{"http://insecure.example.edu", "https://example.edu/path", "https://example.edu?x=1", "ftp://example.edu"} {
		if _, err := DecodeBrowserMessage(frame(map[string]any{"resolver_origins": []string{bad}})); err == nil {
			t.Fatalf("hello_ack accepted invalid resolver origin %q", bad)
		}
	}
	// role: the acknowledged session's slot state. Absent means holder, so an
	// older daemon's silent ack must keep decoding (the empty-payload case
	// above already pins that); a value outside the pair must not.
	for _, role := range []string{"holder", "pending"} {
		msg, err := DecodeBrowserMessage(frame(HelloAckPayload{Role: role}))
		if err != nil {
			t.Fatalf("decode hello_ack role %q: %v", role, err)
		}
		if got := msg.Payload.(*HelloAckPayload).Role; got != role {
			t.Fatalf("role round-trip = %q, want %q", got, role)
		}
	}
	for _, bad := range []string{"observer", "Holder", "pending ", "primary", " "} {
		if _, err := DecodeBrowserMessage(frame(map[string]any{"role": bad})); err == nil {
			t.Fatalf("hello_ack accepted role %q", bad)
		}
	}
	if _, err := DecodeBrowserMessage(frame(map[string]any{"role": nil})); err == nil {
		t.Fatal("hello_ack accepted null role")
	}
}

func TestHelloAckBrowserHolderGenerationRejectsNullButAllowsOmission(t *testing.T) {
	frame := func(payload map[string]any) []byte {
		t.Helper()
		data, err := json.Marshal(map[string]any{
			"protocol": BrowserProtocolVersion,
			"type":     MsgHelloAck,
			"msg_id":   "daemon-ack-generation-001",
			"seq":      1,
			"payload":  payload,
		})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}

	if _, err := DecodeBrowserMessage(frame(map[string]any{
		"role":                      "holder",
		"browser_holder_generation": nil,
	})); err == nil {
		t.Fatal("hello_ack accepted null browser_holder_generation")
	}

	msg, err := DecodeBrowserMessage(frame(map[string]any{"role": "holder"}))
	if err != nil {
		t.Fatalf("hello_ack rejected omitted browser_holder_generation: %v", err)
	}
	payload := msg.Payload.(*HelloAckPayload)
	if payload.BrowserHolderGeneration != nil {
		t.Fatalf("omitted browser_holder_generation decoded as %v", *payload.BrowserHolderGeneration)
	}
	if err := payload.validate(); err != nil {
		t.Fatalf("hello_ack with omitted browser_holder_generation failed validation: %v", err)
	}
}

// TestPdfGrabResultReasonVocabulary pins the machine-readable refusal
// classifier. The popup switches on reason to pick its own copy, so an
// unclassified value must never reach it, and reason must stay confined to the
// two refusal outcomes — anywhere else it would imply a failure that did not
// happen. Absent on a refusal stays legal: an older daemon classified nothing.
func TestPdfGrabResultReasonVocabulary(t *testing.T) {
	frame := func(payload any) []byte {
		t.Helper()
		data, err := json.Marshal(map[string]any{
			"protocol": BrowserProtocolVersion,
			"type":     MsgPdfGrabResult,
			"msg_id":   "pdf-grab-result-reason",
			"seq":      31,
			"payload":  payload,
		})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	const requestID = "pdf-grab-request-frame"
	const grabID = "grab_0123456789abcdef01234567"

	reasons := []string{
		"no_session", "extension_outdated", "daemon_unsupported", "busy",
		"not_configured", "adoption_unhealthy", "tab_unusable", "internal",
	}
	for _, outcome := range []string{"unavailable", "not_supported"} {
		for _, reason := range reasons {
			msg, err := DecodeBrowserMessage(frame(PdfGrabResultPayload{
				RequestID: requestID,
				GrabID:    grabID,
				Outcome:   outcome,
				Reason:    reason,
			}))
			if err != nil {
				t.Fatalf("decode %s refusal reason %q: %v", outcome, reason, err)
			}
			if got := msg.Payload.(*PdfGrabResultPayload).Reason; got != reason {
				t.Fatalf("reason round-trip = %q, want %q", got, reason)
			}
		}
		if _, err := DecodeBrowserMessage(frame(PdfGrabResultPayload{
			RequestID: requestID,
			Outcome:   outcome,
			Detail:    "no classifier from an older daemon",
		})); err != nil {
			t.Fatalf("%s refusal without reason rejected: %v", outcome, err)
		}
	}
	// session_elsewhere is deliberately absent from the vocabulary: a grab is
	// user-initiated and self-routing, so holdership never refuses one.
	for _, bad := range []string{"session_elsewhere", "Busy", "unknown", "busy ", " "} {
		if _, err := DecodeBrowserMessage(frame(map[string]any{
			"request_id": requestID,
			"outcome":    "unavailable",
			"reason":     bad,
		})); err == nil {
			t.Fatalf("pdf_grab_result accepted reason %q", bad)
		}
	}
	if _, err := DecodeBrowserMessage(frame(map[string]any{
		"request_id": requestID,
		"outcome":    "unavailable",
		"reason":     nil,
	})); err == nil {
		t.Fatal("pdf_grab_result accepted null reason")
	}

	nonRefusals := []PdfGrabResultPayload{
		{RequestID: requestID, GrabID: grabID, Outcome: "steering", SteeringPath: "papio/grabs/" + grabID + "/", Reason: "busy"},
		{RequestID: requestID, GrabID: grabID, Outcome: "existing", Reason: "busy"},
		{GrabID: grabID, Outcome: "job_created", Reason: "internal"},
		{GrabID: grabID, Outcome: "already_owned", Reason: "internal"},
		{GrabID: grabID, Outcome: "needs_identifier", Reason: "internal"},
		{GrabID: grabID, Outcome: "failed_validation", Reason: "internal"},
		{GrabID: grabID, Outcome: "abandoned", Reason: "internal"},
	}
	for _, p := range nonRefusals {
		if _, err := DecodeBrowserMessage(frame(p)); err == nil {
			t.Fatalf("pdf_grab_result accepted reason on %s outcome", p.Outcome)
		}
	}
}

func TestHelloPayloadFeaturesStrictBoundsAndParity(t *testing.T) {
	frame := func(payload any) []byte {
		t.Helper()
		data, err := json.Marshal(map[string]any{
			"protocol": BrowserProtocolVersion,
			"type":     MsgHello,
			"msg_id":   "client-hello-1",
			"seq":      0,
			"payload":  payload,
		})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	msg, err := DecodeBrowserMessage(frame(HelloPayload{
		ExtensionVersion: "0.14.0",
		Features:         []string{InstitutionalMaterializationFeature, "future_capability"},
	}))
	if err != nil {
		t.Fatalf("hello with negotiated features rejected: %v", err)
	}
	if got := msg.Payload.(*HelloPayload).Features; !slices.Equal(got, []string{InstitutionalMaterializationFeature, "future_capability"}) {
		t.Fatalf("decoded hello features = %#v", got)
	}
	features := make([]string, 33)
	for i := range features {
		features[i] = fmt.Sprintf("future_%d", i)
	}
	for name, payload := range map[string]any{
		"unknown field":     map[string]any{"extension_version": "0.14.0", "unknown": true},
		"duplicate feature": map[string]any{"extension_version": "0.14.0", "features": []string{"future_capability", "future_capability"}},
		"invalid feature":   map[string]any{"extension_version": "0.14.0", "features": []string{"Future"}},
		"over 32 features":  map[string]any{"extension_version": "0.14.0", "features": features},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := DecodeBrowserMessage(frame(payload)); err == nil {
				t.Fatalf("hello payload accepted: %#v", payload)
			}
		})
	}
}

func TestHelloBrowserOptionalVocabularyRoundTrip(t *testing.T) {
	for _, browser := range []string{"", "chrome", "firefox", "other"} {
		t.Run(browser, func(t *testing.T) {
			frame, err := json.Marshal(&BrowserMessage{
				Protocol: BrowserProtocolVersion,
				Type:     MsgHello,
				MsgID:    "client-hello-browser",
				Seq:      0,
				Payload:  &HelloPayload{ExtensionVersion: "0.15.0", Browser: browser},
			})
			if err != nil {
				t.Fatal(err)
			}
			msg, err := DecodeBrowserMessage(frame)
			if err != nil {
				t.Fatal(err)
			}
			if got := msg.Payload.(*HelloPayload).Browser; got != browser {
				t.Fatalf("browser = %q, want %q", got, browser)
			}
			if browser == "" && bytes.Contains(frame, []byte(`"browser"`)) {
				t.Fatalf("absent browser was emitted: %s", frame)
			}
		})
	}
	for _, browser := range []any{"", "safari", "Chrome", nil, 3} {
		frame, err := json.Marshal(map[string]any{
			"protocol": BrowserProtocolVersion,
			"type":     MsgHello,
			"msg_id":   "client-hello-browser",
			"seq":      0,
			"payload":  map[string]any{"extension_version": "0.15.0", "browser": browser},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := DecodeBrowserMessage(frame); err == nil {
			t.Fatalf("accepted browser %v", browser)
		}
	}
}

func TestHandoffFocusPayloadRoundTripAndScope(t *testing.T) {
	frame := func(jobID string, payload any) []byte {
		t.Helper()
		env := map[string]any{
			"protocol": BrowserProtocolVersion,
			"type":     MsgHandoffFocus,
			"msg_id":   "daemon-focus-001",
			"seq":      1,
			"payload":  payload,
		}
		if jobID != "" {
			env["job_id"] = jobID
		}
		data, err := json.Marshal(env)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}

	msg, err := DecodeBrowserMessage(frame("job_focus_001", EmptyPayload{}))
	if err != nil {
		t.Fatalf("decode handoff_focus: %v", err)
	}
	if msg.Type != MsgHandoffFocus || msg.JobID != "job_focus_001" {
		t.Fatalf("handoff_focus envelope = %#v", msg)
	}
	if _, ok := msg.Payload.(*EmptyPayload); !ok {
		t.Fatalf("handoff_focus payload = %T, want *EmptyPayload", msg.Payload)
	}
	if _, err := DecodeBrowserMessage(frame("", EmptyPayload{})); err == nil {
		t.Fatal("handoff_focus without job_id was accepted")
	}
	if _, err := DecodeBrowserMessage(frame("job_focus_001", map[string]bool{"unexpected": true})); err == nil {
		t.Fatal("handoff_focus with non-empty payload was accepted")
	}
}

func TestProviderDriveEpochScopeAndOutcomes(t *testing.T) {
	frame := func(typ string, jobID any, payload map[string]any) []byte {
		t.Helper()
		env := map[string]any{
			"protocol": BrowserProtocolVersion,
			"type":     typ,
			"msg_id":   "epoch-msg-001",
			"seq":      1,
			"payload":  payload,
		}
		if jobID != nil {
			env["job_id"] = jobID
		}
		data, err := json.Marshal(env)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	base := map[string]any{
		"drive_attempt_id": "epoch-attempt-001",
		"ordinal":          0,
		"strategy":         "generic",
		"revision":         "1",
	}
	for _, tc := range []struct {
		typ     string
		outcome string
	}{
		{MsgProviderDriveEpochStartRequest, ""},
		{MsgProviderDriveEpochStartResult, "started"},
		{MsgProviderDriveEpochResultRequest, "strategy_outcome"},
		{MsgProviderDriveEpochResult, "applied"},
	} {
		t.Run(tc.typ+"/valid", func(t *testing.T) {
			payload := map[string]any{}
			for key, value := range base {
				payload[key] = value
			}
			if tc.outcome != "" {
				payload["outcome"] = tc.outcome
			}
			if _, err := DecodeBrowserMessage(frame(tc.typ, "job-epoch-001", payload)); err != nil {
				t.Fatalf("valid epoch frame rejected: %v", err)
			}
		})
		for _, missing := range []struct {
			name  string
			jobID any
		}{
			{name: "missing", jobID: nil},
			{name: "empty", jobID: ""},
		} {
			t.Run(tc.typ+"/job_id_"+missing.name, func(t *testing.T) {
				payload := map[string]any{}
				for key, value := range base {
					payload[key] = value
				}
				if tc.outcome != "" {
					payload["outcome"] = tc.outcome
				}
				if _, err := DecodeBrowserMessage(frame(tc.typ, missing.jobID, payload)); err == nil {
					t.Fatalf("epoch frame with %s job_id was accepted", missing.name)
				}
			})
		}
	}
	start := map[string]any{}
	for key, value := range base {
		start[key] = value
	}
	start["outcome"] = "applied"
	if _, err := DecodeBrowserMessage(frame(MsgProviderDriveEpochStartResult, "job-epoch-001", start)); err == nil {
		t.Fatal("start result accepted terminal outcome")
	}
	terminal := map[string]any{}
	for key, value := range base {
		terminal[key] = value
	}
	terminal["outcome"] = "started"
	if _, err := DecodeBrowserMessage(frame(MsgProviderDriveEpochResult, "job-epoch-001", terminal)); err == nil {
		t.Fatal("terminal result accepted start outcome")
	}
}

func TestPageAcquirePayloadRoundTripAndValidation(t *testing.T) {
	frame := func(typ string, payload any) []byte {
		t.Helper()
		data, err := json.Marshal(map[string]any{
			"protocol": BrowserProtocolVersion,
			"type":     typ,
			"msg_id":   "page-acquire-001",
			"seq":      1,
			"payload":  payload,
		})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}

	valid := PageAcquirePayload{
		URL: "https://publisher.example.edu/article/42",
		DOI: "10.1000/Example.42", Title: "An Example Paper", Source: "popup",
	}
	msg, err := DecodeBrowserMessage(frame(MsgPageAcquire, valid))
	if err != nil {
		t.Fatalf("decode page_acquire: %v", err)
	}
	if got := msg.Payload.(*PageAcquirePayload); *got != valid {
		t.Fatalf("round-trip payload = %#v, want %#v", got, valid)
	}

	for _, tc := range []struct {
		name    string
		payload map[string]any
	}{
		{name: "missing URL", payload: map[string]any{}},
		{name: "bad scheme", payload: map[string]any{"url": "ftp://publisher.example.edu/article/42"}},
		{name: "oversize DOI", payload: map[string]any{
			"url": "https://publisher.example.edu/article/42", "doi": strings.Repeat("d", 513),
		}},
		{name: "null optional field", payload: map[string]any{
			"url": "https://publisher.example.edu/article/42", "title": nil,
		}},
		{name: "unknown field", payload: map[string]any{
			"url": "https://publisher.example.edu/article/42", "debug": "no",
		}},
		{name: "NUL URL", payload: map[string]any{
			"url": "https://publisher.example.edu/article/\x00",
		}},
		{name: "NUL DOI", payload: map[string]any{
			"url": "https://publisher.example.edu/article/42", "doi": "10.1000/\x00example",
		}},
		{name: "NUL title", payload: map[string]any{
			"url": "https://publisher.example.edu/article/42", "title": "Example\x00 Paper",
		}},
		{name: "NUL source", payload: map[string]any{
			"url": "https://publisher.example.edu/article/42", "source": "pop\x00up",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DecodeBrowserMessage(frame(MsgPageAcquire, tc.payload)); err == nil {
				t.Fatal("page_acquire was accepted")
			}
		})
	}

	errorAck, err := DecodeBrowserMessage(frame(MsgPageAcquireAck, PageAcquireAckPayload{
		Error: "page has no DOI",
	}))
	if err != nil {
		t.Fatalf("decode page_acquire error ack: %v", err)
	}
	if got := errorAck.Payload.(*PageAcquireAckPayload); got.Error != "page has no DOI" || got.JobID != "" || got.Duplicate {
		t.Fatalf("round-trip error ack = %#v", got)
	}

	ack, err := DecodeBrowserMessage(frame(MsgPageAcquireAck, PageAcquireAckPayload{
		JobID: "job_page_acquire_001", Duplicate: true, Outcome: "already_queued",
	}))
	if err != nil {
		t.Fatalf("decode page_acquire_ack: %v", err)
	}
	if got := ack.Payload.(*PageAcquireAckPayload); got.JobID != "job_page_acquire_001" || !got.Duplicate || got.Outcome != "already_queued" {
		t.Fatalf("round-trip ack = %#v", got)
	}
	submitted, err := DecodeBrowserMessage(frame(MsgPageAcquireAck, PageAcquireAckPayload{
		JobID: "job_page_acquire_002", Outcome: "submitted",
	}))
	if err != nil {
		t.Fatalf("decode submitted page_acquire_ack: %v", err)
	}
	if got := submitted.Payload.(*PageAcquireAckPayload); got.Outcome != "submitted" || got.Duplicate {
		t.Fatalf("round-trip submitted ack = %#v", got)
	}
	for _, payload := range []map[string]any{
		{"job_id": "job_page_acquire_001", "outcome": "submitted", "duplicate": true},
		{"job_id": "job_page_acquire_001", "outcome": "already_queued"},
		{"job_id": "job_page_acquire_001", "outcome": "already_validated", "duplicate": false},
		{"job_id": "job_page_acquire_001", "outcome": "unknown"},
	} {
		if _, err := DecodeBrowserMessage(frame(MsgPageAcquireAck, payload)); err == nil {
			t.Fatalf("page_acquire_ack payload %#v was accepted", payload)
		}
	}
	for _, payload := range []map[string]any{
		{"job_id": nil},
		{"duplicate": nil},
		{"error": strings.Repeat("e", 1001)},
		{"unexpected": true},
		{},
		{"duplicate": true},
		{"job_id": "job_page_acquire_001", "error": "already queued"},
		{"error": "bad\x00error"},
		{"error": ""},
		{"job_id": "", "error": "page has no DOI"},
	} {
		if _, err := DecodeBrowserMessage(frame(MsgPageAcquireAck, payload)); err == nil {
			t.Fatalf("page_acquire_ack payload %#v was accepted", payload)
		}
	}
}

func TestPageCapturePayloadRoundTripAndValidation(t *testing.T) {
	frame := func(jobID string, payload any) []byte {
		t.Helper()
		env := map[string]any{
			"protocol": BrowserProtocolVersion,
			"type":     MsgPageCapture,
			"msg_id":   "page-capture-001",
			"seq":      1,
			"payload":  payload,
		}
		if jobID != "" {
			env["job_id"] = jobID
		}
		data, err := json.Marshal(env)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}

	valid := PageCapturePayload{
		Host: "journals.sagepub.com", Scenario: "observed",
		AdapterID: "sage", AdapterVersion: "0.2.0",
		Encoding: "gzip+base64", Bytes: 56,
		Body: "H4sIAAAAAAACE7NRTMlPLqksSFXIKMnNsbOBkEn5KZV2aZkVJaVFqQrJiQUg2kYfLGqjD1YCAN4m2uc4AAAA",
	}
	msg, err := DecodeBrowserMessage(frame("job_capture_001", valid))
	if err != nil {
		t.Fatalf("decode page_capture: %v", err)
	}
	if got := msg.Payload.(*PageCapturePayload); *got != valid {
		t.Fatalf("round-trip payload = %#v, want %#v", got, valid)
	}
	if msg.JobID != "job_capture_001" {
		t.Fatalf("page_capture job_id = %q", msg.JobID)
	}
	if _, err := DecodeBrowserMessage(frame("", valid)); err != nil {
		t.Fatalf("unscoped page_capture rejected: %v", err)
	}

	// request_id is optional — an unsolicited capture omits it, and that
	// absence is what lets the daemon refuse to bind it to a pending request
	// (papio-85a7420f4cd2564f). A requested capture echoes one, which must
	// round-trip and must be a real correlation id.
	echoed := valid
	echoed.RequestID = "DRA6SOdBEB1ZgMIRV8qfqQ"
	msg, err = DecodeBrowserMessage(frame("", echoed))
	if err != nil {
		t.Fatalf("decode page_capture with request_id: %v", err)
	}
	if got := msg.Payload.(*PageCapturePayload); *got != echoed {
		t.Fatalf("round-trip echoed payload = %#v, want %#v", got, echoed)
	}

	for _, tc := range []struct {
		name    string
		payload PageCapturePayload
	}{
		{name: "wrong encoding", payload: func() PageCapturePayload {
			p := valid
			p.Encoding = "base64"
			return p
		}()},
		{name: "malformed base64", payload: func() PageCapturePayload {
			p := valid
			p.Body = "not base64!"
			return p
		}()},
		{name: "oversize bytes", payload: func() PageCapturePayload {
			p := valid
			p.Bytes = 2<<20 + 1
			return p
		}()},
		{name: "bad host", payload: func() PageCapturePayload {
			p := valid
			p.Host = "https://journals.sagepub.com"
			return p
		}()},
		{name: "unknown scenario", payload: func() PageCapturePayload {
			p := valid
			p.Scenario = "unexpected"
			return p
		}()},
		{name: "malformed request_id", payload: func() PageCapturePayload {
			p := valid
			p.RequestID = "short"
			return p
		}()},
		{name: "request_id with illegal charset", payload: func() PageCapturePayload {
			p := valid
			p.RequestID = "has spaces in it"
			return p
		}()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DecodeBrowserMessage(frame("", tc.payload)); err == nil {
				t.Fatal("page_capture was accepted")
			}
		})
	}

	// The struct table above cannot express these: `omitempty` drops an empty
	// string, so a present-but-empty field only exists on the wire. Both the
	// TS parser and the schema reject "" (their charset bound has a minimum
	// length), and an absent field is the only shape that means "unsolicited",
	// so Go must not quietly treat "" as absence.
	for _, field := range []string{"adapter_id", "request_id"} {
		t.Run("empty "+field, func(t *testing.T) {
			payload := map[string]any{
				"host": valid.Host, "scenario": valid.Scenario,
				"encoding": valid.Encoding, "bytes": valid.Bytes, "body": valid.Body,
				field: "",
			}
			if _, err := DecodeBrowserMessage(frame("", payload)); err == nil {
				t.Fatalf("page_capture with an empty %s was accepted", field)
			}
		})
	}
}

func TestPageCaptureRequestRoundTripAndValidation(t *testing.T) {
	frame := func(typ string, payload any) []byte {
		t.Helper()
		data, err := json.Marshal(map[string]any{
			"protocol": BrowserProtocolVersion,
			"type":     typ,
			"msg_id":   "capture-request-frame",
			"seq":      2,
			"payload":  payload,
		})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	settle := int64(2500)
	request := PageCaptureRequestPayload{
		RequestID: "capture-request-001",
		URL:       "https://journals.example.org/article/42",
		Provider:  "example_provider",
		Scenario:  "success",
		SettleMS:  &settle,
	}
	msg, err := DecodeBrowserMessage(frame(MsgPageCaptureRequest, request))
	if err != nil {
		t.Fatalf("decode page_capture_request: %v", err)
	}
	gotRequest := msg.Payload.(*PageCaptureRequestPayload)
	if gotRequest.RequestID != request.RequestID || gotRequest.URL != request.URL ||
		gotRequest.Provider != request.Provider || gotRequest.Scenario != request.Scenario ||
		gotRequest.SettleMS == nil || *gotRequest.SettleMS != settle {
		t.Fatalf("round-trip request = %#v, want %#v", gotRequest, request)
	}
	result := PageCaptureRequestResultPayload{
		RequestID: request.RequestID,
		Outcome:   "captured",
		Detail:    "stored",
	}
	msg, err = DecodeBrowserMessage(frame(MsgPageCaptureRequestResult, result))
	if err != nil {
		t.Fatalf("decode page_capture_request_result: %v", err)
	}
	if got := msg.Payload.(*PageCaptureRequestResultPayload); *got != result {
		t.Fatalf("round-trip result = %#v, want %#v", got, result)
	}

	for _, payload := range []map[string]any{
		{"request_id": request.RequestID, "url": "http://example.org/article", "provider": "example", "scenario": "success"},
		{"request_id": request.RequestID, "url": request.URL, "provider": "bad provider", "scenario": "success"},
		{"request_id": request.RequestID, "url": request.URL, "provider": "example", "scenario": "observed"},
		{"request_id": request.RequestID, "url": request.URL, "provider": "example", "scenario": "success", "settle_ms": 10001},
		{"request_id": request.RequestID, "url": request.URL, "provider": "example", "scenario": "success", "settle_ms": nil},
	} {
		if _, err := DecodeBrowserMessage(frame(MsgPageCaptureRequest, payload)); err == nil {
			t.Fatalf("invalid page_capture_request payload %#v was accepted", payload)
		}
	}
	for _, payload := range []map[string]any{
		{"request_id": request.RequestID, "outcome": "unknown"},
		{"request_id": request.RequestID, "outcome": "captured", "detail": nil},
		{"request_id": "short", "outcome": "captured"},
	} {
		if _, err := DecodeBrowserMessage(frame(MsgPageCaptureRequestResult, payload)); err == nil {
			t.Fatalf("invalid page_capture_request_result payload %#v was accepted", payload)
		}
	}
}

// The IdP privacy invariant is structural: auth payloads cannot carry a URL.
func TestAuthPayloadRejectsURLFields(t *testing.T) {
	msg := []byte(`{"protocol":"papio-browser/1","type":"auth_returned","msg_id":"m_auth_ret1","job_id":"job_0002_tyler","seq":5,"payload":{"url":"https://idp.example.edu/sso?token=SECRET"}}`)
	if _, err := DecodeBrowserMessage(msg); err == nil {
		t.Fatal("auth_returned payload with url field was accepted")
	}
}

func TestOfferInstitutionNameBounds(t *testing.T) {
	for _, typ := range []string{MsgJobOffer, MsgInstitutionalCandidateOffer} {
		payload := map[string]any{
			"expires_at":     "2026-08-11T12:00:00Z",
			"provider_hosts": []string{"resolver.example"},
		}
		if typ == MsgJobOffer {
			payload["openurl"] = "https://resolver.example/openurl"
		} else {
			payload["candidate_id"] = "candidate-001"
			payload["materialization_kind"] = "browser_tab"
		}
		for _, tc := range []struct {
			name any
			ok   bool
		}{
			{strings.Repeat("𐐀", 200), true},
			{strings.Repeat("x", 201), false},
			{"Example\nUniversity", false},
			{"Example\u0085University", false},
			{nil, false},
		} {
			payload["institution_name"] = tc.name
			_, err := DecodeBrowserMessage(institutionalFrame(t, typ, "job-inst-001", payload))
			if (err == nil) != tc.ok {
				t.Fatalf("%s institution_name=%v: %v", typ, tc.name, err)
			}
		}
	}
}

func TestJobOfferOptionalFieldValidation(t *testing.T) {
	cases := []struct {
		field       string
		without     string
		withValid   string
		withInvalid string
		wantValid   string
		accessor    func(*JobOfferPayload) string
	}{
		{
			field:       "login_entity_id",
			without:     `{"protocol":"papio-browser/1","type":"job_offer","msg_id":"offer-msg-1","job_id":"job_offer_1","seq":1,"payload":{"openurl":"https://resolver.example.edu/openurl","provider_hosts":["example.edu"],"access_mode":"delegated","expires_at":"2026-07-17T12:00:00Z"}}`,
			withValid:   `{"protocol":"papio-browser/1","type":"job_offer","msg_id":"offer-msg-2","job_id":"job_offer_2","seq":2,"payload":{"openurl":"https://resolver.example.edu/openurl","provider_hosts":["example.edu"],"access_mode":"delegated","login_entity_id":"https://idp.example.edu/entity","expires_at":"2026-07-17T12:00:00Z"}}`,
			withInvalid: `{"protocol":"papio-browser/1","type":"job_offer","msg_id":"offer-msg-3","job_id":"job_offer_3","seq":3,"payload":{"openurl":"https://resolver.example.edu/openurl","provider_hosts":["example.edu"],"access_mode":"delegated","login_entity_id":"http://idp.example.edu/entity","expires_at":"2026-07-17T12:00:00Z"}}`,
			wantValid:   "https://idp.example.edu/entity",
			accessor:    func(p *JobOfferPayload) string { return p.LoginEntityID },
		},
		{
			field:       "proquest_account_id",
			without:     `{"protocol":"papio-browser/1","type":"job_offer","msg_id":"offer-msg-1","job_id":"job_offer_1","seq":1,"payload":{"openurl":"https://resolver.example.edu/openurl","provider_hosts":["example.edu"],"access_mode":"delegated","expires_at":"2026-07-17T12:00:00Z"}}`,
			withValid:   `{"protocol":"papio-browser/1","type":"job_offer","msg_id":"offer-msg-2","job_id":"job_offer_2","seq":2,"payload":{"openurl":"https://resolver.example.edu/openurl","provider_hosts":["example.edu"],"access_mode":"delegated","proquest_account_id":"12345","expires_at":"2026-07-17T12:00:00Z"}}`,
			withInvalid: `{"protocol":"papio-browser/1","type":"job_offer","msg_id":"offer-msg-3","job_id":"job_offer_3","seq":3,"payload":{"openurl":"https://resolver.example.edu/openurl","provider_hosts":["example.edu"],"access_mode":"delegated","proquest_account_id":"12345x","expires_at":"2026-07-17T12:00:00Z"}}`,
			wantValid:   "12345",
			accessor:    func(p *JobOfferPayload) string { return p.ProquestAccountID },
		},
	}
	for _, tc := range cases {
		t.Run(tc.field, func(t *testing.T) {
			msg, err := DecodeBrowserMessage([]byte(tc.withValid))
			if err != nil {
				t.Fatalf("job_offer with %s %q rejected: %v", tc.field, tc.wantValid, err)
			}
			if got := tc.accessor(msg.Payload.(*JobOfferPayload)); got != tc.wantValid {
				t.Fatalf("%s = %q, want %q", tc.field, got, tc.wantValid)
			}
			if _, err := DecodeBrowserMessage([]byte(tc.withInvalid)); err == nil {
				t.Fatalf("job_offer with invalid %s accepted", tc.field)
			}
			if _, err := DecodeBrowserMessage([]byte(tc.without)); err != nil {
				t.Fatalf("job_offer without %s rejected: %v", tc.field, err)
			}
		})
	}
}

// Both offer shapes carry requires_auth even when it is false. An omitted
// field reads as "unknown" to the extension, which held a handoff that needs
// no sign-in behind another paper's sign-in page (spec agent-actions-v2 §7
// item 1); only an explicit false lets it through.
func TestOfferPayloadsEncodeExplicitRequiresAuthFalse(t *testing.T) {
	for _, tc := range []struct {
		typ     string
		payload any
	}{
		{MsgJobOffer, JobOfferPayload{
			OpenURL: "https://doi.org/10.1234/example", ProviderHosts: []string{"doi.org"},
			ExpiresAt: "2026-12-10T12:00:00Z",
		}},
		{MsgInstitutionalCandidateOffer, InstitutionalCandidateOfferPayload{
			CandidateID: "candidate-001", MaterializationKind: "browser_tab",
			ExpiresAt: "2026-12-10T12:00:00Z", ProviderHosts: []string{"doi.org"},
		}},
	} {
		t.Run(tc.typ, func(t *testing.T) {
			encoded, err := json.Marshal(tc.payload)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(encoded, &fields); err != nil {
				t.Fatal(err)
			}
			if got, ok := fields["requires_auth"]; !ok || string(got) != "false" {
				t.Fatalf("%s requires_auth = %q (present=%v), want an explicit false: %s", tc.typ, got, ok, encoded)
			}
			frame, err := json.Marshal(map[string]any{
				"protocol": BrowserProtocolVersion, "type": tc.typ, "msg_id": "offer-explicit-false",
				"seq": 1, "job_id": "job-explicit-false", "payload": json.RawMessage(encoded),
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := DecodeBrowserMessage(frame); err != nil {
				t.Fatalf("%s with explicit requires_auth false rejected: %v", tc.typ, err)
			}
		})
	}
}

func TestBrowserMessageSizeCap(t *testing.T) {
	big := append([]byte(`{"protocol":"papio-browser/1","type":"ack","msg_id":"m_ack_00001","seq":0,"payload":{}} `), make([]byte, MaxBrowserMessageBytes)...)
	if _, err := DecodeBrowserMessage(big); err == nil || !strings.Contains(err.Error(), "exceeds cap") {
		t.Fatalf("oversized frame err = %v, want size-cap rejection", err)
	}
}

// The bundle path must be exactly its content address (cross-field invariant
// stronger than the JSON Schema alone).
func TestBundlePathMustMatchSHA(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(corpusDir(t, "invalid"), "acquisition-bundle-path-mismatch.json"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	if _, derr := DecodeAcquisitionBundle(data); derr == nil || !strings.Contains(derr.Error(), "must equal") {
		t.Fatalf("path-mismatch err = %v, want content-address mismatch", derr)
	}
}

// Identity invariants are route-aware: a new-item bundle (no zotio_item_key)
// must carry full bibliographic identity, but an attach-to-existing bundle only
// carries an item key + file, so its identity is descriptive and optional. This
// is the `acquire --from-zotio` unblock — authorless Zotero items must still
// attach.
func TestBundleIdentityInvariantsAreRouteAware(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(corpusDir(t, "valid"), "acquisition-bundle-min.json"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	base, err := DecodeAcquisitionBundle(data)
	if err != nil {
		t.Fatalf("decode base fixture: %v", err)
	}

	t.Run("new_item_requires_authors", func(t *testing.T) {
		b := *base
		b.ZotioItemKey = ""
		b.Identity.Authors = nil
		if err := b.Validate(); err == nil || !strings.Contains(err.Error(), "authors") {
			t.Fatalf("authorless new-item bundle err = %v, want authors invariant", err)
		}
	})

	t.Run("new_item_requires_title", func(t *testing.T) {
		b := *base
		b.ZotioItemKey = ""
		b.Identity.Title = "ab"
		if err := b.Validate(); err == nil || !strings.Contains(err.Error(), "title") {
			t.Fatalf("short-title new-item bundle err = %v, want title invariant", err)
		}
	})

	t.Run("attach_allows_missing_identity", func(t *testing.T) {
		b := *base
		b.ZotioItemKey = "AB12CD34"
		b.Identity.Authors = nil
		b.Identity.Title = ""
		if err := b.Validate(); err != nil {
			t.Fatalf("authorless attach bundle rejected: %v", err)
		}
	})

	t.Run("attach_still_bounds_authors", func(t *testing.T) {
		b := *base
		b.ZotioItemKey = "AB12CD34"
		big := make([]string, 101)
		for i := range big {
			big[i] = "x"
		}
		b.Identity.Authors = big
		if err := b.Validate(); err == nil || !strings.Contains(err.Error(), "authors") {
			t.Fatalf("101-author attach bundle err = %v, want upper-bound rejection", err)
		}
	})
}

func TestTriageFixturePayloadRoundTrips(t *testing.T) {
	cases := map[string]string{
		"browser-triage-snapshot-request.json":                   MsgTriageSnapshotRequest,
		"browser-triage-snapshot-request-v4.json":                MsgTriageSnapshotRequest,
		"browser-triage-snapshot-response.json":                  MsgTriageSnapshotResponse,
		"browser-triage-snapshot-response-v3.json":               MsgTriageSnapshotResponse,
		"browser-triage-snapshot-response-v4.json":               MsgTriageSnapshotResponse,
		"browser-triage-snapshot-downloads-access-required.json": MsgTriageSnapshotResponse,
		"browser-triage-counts-request.json":                     MsgTriageCountsRequest,
		"browser-triage-counts-request-v2.json":                  MsgTriageCountsRequest,
		"browser-triage-counts-response.json":                    MsgTriageCountsResponse,
		"browser-triage-counts-response-v2.json":                 MsgTriageCountsResponse,
		"browser-session-evidence.json":                          MsgSessionEvidence,
		"browser-triage-decide.json":                             MsgTriageDecide,
		"browser-triage-decide-retry.json":                       MsgTriageDecide,
		"browser-triage-decide-result.json":                      MsgTriageDecideResult,
		"browser-triage-decide-batch.json":                       MsgTriageDecideBatch,
		"browser-triage-decide-batch-result.json":                MsgTriageDecideBatchResult,
		"browser-human-action-resolve.json":                      MsgHumanActionResolve,
		"browser-human-action-resolve-result.json":               MsgHumanActionResolveResult,
		"browser-review-forget-request.json":                     MsgReviewForgetRequest,
		"browser-review-forget-result.json":                      MsgReviewForgetResult,
		"browser-review-preview-request.json":                    MsgReviewPreviewRequest,
		"browser-review-preview-result.json":                     MsgReviewPreviewResult,
		"browser-zotero-auto-fetch-request.json":                 MsgZoteroAutoFetchRequest,
		"browser-zotero-auto-fetch-result.json":                  MsgZoteroAutoFetchResult,
		"browser-watch-list-request.json":                        MsgWatchListRequest,
		"browser-watch-list-response.json":                       MsgWatchListResponse,
		"browser-watch-manage-create.json":                       MsgWatchManageRequest,
		"browser-watch-manage-create-citations.json":             MsgWatchManageRequest,
		"browser-watch-manage-edit.json":                         MsgWatchManageRequest,
		"browser-watch-manage-remove-discard.json":               MsgWatchManageRequest,
		"browser-watch-manage-result.json":                       MsgWatchManageResult,
		"browser-stats-request.json":                             MsgStatsRequest,
		"browser-stats-response.json":                            MsgStatsResponse,
		"browser-activity-request.json":                          MsgActivityRequest,
		"browser-unavailable-list-request.json":                  MsgUnavailableListRequest,
		"browser-unavailable-list-response.json":                 MsgUnavailableListResponse,
		"browser-pdf-supply-request.json":                        MsgPdfSupplyRequest,
		"browser-pdf-supply-result.json":                         MsgPdfSupplyResult,
		"browser-activity-request-default.json":                  MsgActivityRequest,
		"browser-activity-response.json":                         MsgActivityResponse,
		"browser-page-bulk-status-request.json":                  MsgPageBulkStatusRequest,
		"browser-page-bulk-status-result.json":                   MsgPageBulkStatusResult,
		"browser-page-bulk-submit-request.json":                  MsgPageBulkSubmitRequest,
		"browser-page-bulk-submit-result.json":                   MsgPageBulkSubmitResult,
		"browser-handoff-link-request.json":                      MsgHandoffLinkRequest,
		"browser-handoff-link-result-opened.json":                MsgHandoffLinkResult,
		"browser-handoff-link-result-refusal.json":               MsgHandoffLinkResult,
	}
	for name, wantType := range cases {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(corpusDir(t, "valid"), name))
			if err != nil {
				t.Fatal(err)
			}
			message, err := DecodeBrowserMessage(data)
			if err != nil {
				t.Fatal(err)
			}
			if message.Type != wantType {
				t.Fatalf("type = %q, want %q", message.Type, wantType)
			}
			encoded, err := json.Marshal(map[string]any{
				"protocol": message.Protocol, "type": message.Type, "msg_id": message.MsgID,
				"seq": message.Seq, "payload": message.Payload,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := DecodeBrowserMessage(encoded); err != nil {
				t.Fatalf("round-trip decode: %v", err)
			}
		})
	}
}

func TestActivityRequestDefaultsLimit(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(corpusDir(t, "valid"), "browser-activity-request-default.json"))
	if err != nil {
		t.Fatal(err)
	}
	message, err := DecodeBrowserMessage(data)
	if err != nil {
		t.Fatal(err)
	}
	payload := message.Payload.(*ActivityRequestPayload)
	if payload.Limit != 20 {
		t.Fatalf("activity request limit = %d, want default 20", payload.Limit)
	}
}

func TestPageBulkPayloadRoundTripAndValidation(t *testing.T) {
	frame := func(typ string, payload any) []byte {
		t.Helper()
		data, err := json.Marshal(map[string]any{
			"protocol": BrowserProtocolVersion,
			"type":     typ,
			"msg_id":   "page-bulk-msg-0001",
			"seq":      1,
			"payload":  payload,
		})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}

	hint := int64(12)
	statusRequest := PageBulkStatusRequestPayload{
		RequestID: "request-bulk-0001", ScanID: "scan-bulk-0001",
		Identifiers: []PageBulkIdentifier{
			{LocalID: "row-1", Kind: "doi", Value: "10.1000/example.42"},
			{LocalID: "row-2", Kind: "pmid", Value: "12345678"},
			{LocalID: "row-3", Kind: "openalex", Value: "W2741809807"},
		},
		RenderedRecordCountHint: &hint,
	}
	msg, err := DecodeBrowserMessage(frame(MsgPageBulkStatusRequest, statusRequest))
	if err != nil {
		t.Fatalf("decode page_bulk_status_request: %v", err)
	}
	got := msg.Payload.(*PageBulkStatusRequestPayload)
	if got.RequestID != statusRequest.RequestID || got.ScanID != statusRequest.ScanID || len(got.Identifiers) != 3 ||
		got.RenderedRecordCountHint == nil || *got.RenderedRecordCountHint != hint {
		t.Fatalf("round-trip status request = %#v, want %#v", got, statusRequest)
	}

	noHintRequest := PageBulkStatusRequestPayload{
		RequestID: "request-bulk-0001", ScanID: "scan-bulk-0001",
		Identifiers: []PageBulkIdentifier{{LocalID: "row-1", Kind: "doi", Value: "10.1000/example.42"}},
	}
	msg, err = DecodeBrowserMessage(frame(MsgPageBulkStatusRequest, noHintRequest))
	if err != nil {
		t.Fatalf("decode page_bulk_status_request without hint: %v", err)
	}
	if got := msg.Payload.(*PageBulkStatusRequestPayload); got.RenderedRecordCountHint != nil {
		t.Fatalf("rendered_record_count_hint = %v, want nil when absent", *got.RenderedRecordCountHint)
	}

	statusResult := PageBulkStatusResultPayload{
		RequestID: "request-bulk-0001", ScanID: "scan-bulk-0001",
		Items: []PageBulkStatusItem{
			{LocalID: "row-1", CanonicalKey: "work-key-1", Status: "eligible", OwnershipComplete: false},
			{LocalID: "row-2", CanonicalKey: "work-key-2", Status: "queued", OwnershipComplete: false, JobID: "job_bulk_00001"},
			{LocalID: "row-3", Status: "invalid", OwnershipComplete: false},
		},
		Truncated: true,
	}
	msg, err = DecodeBrowserMessage(frame(MsgPageBulkStatusResult, statusResult))
	if err != nil {
		t.Fatalf("decode page_bulk_status_result: %v", err)
	}
	if got := msg.Payload.(*PageBulkStatusResultPayload); !got.Truncated || len(got.Items) != 3 || got.Items[2].CanonicalKey != "" {
		t.Fatalf("round-trip status result = %#v, want %#v", got, statusResult)
	}

	submitRequest := PageBulkSubmitRequestPayload{
		RequestID: "request-bulk-0002", ScanID: "scan-bulk-0001",
		CanonicalKeys: []string{"work-key-1", "work-key-2"},
		Source:        PageBulkSubmitSource{Kind: "browser_page", Origin: "https://scholar.example.edu", Detector: "generic-identifiers/1"},
	}
	msg, err = DecodeBrowserMessage(frame(MsgPageBulkSubmitRequest, submitRequest))
	if err != nil {
		t.Fatalf("decode page_bulk_submit_request: %v", err)
	}
	got2 := msg.Payload.(*PageBulkSubmitRequestPayload)
	if got2.RequestID != submitRequest.RequestID || got2.ScanID != submitRequest.ScanID ||
		!slices.Equal(got2.CanonicalKeys, submitRequest.CanonicalKeys) || got2.Source != submitRequest.Source {
		t.Fatalf("round-trip submit request = %#v, want %#v", got2, submitRequest)
	}

	submitResult := PageBulkSubmitResultPayload{
		RequestID: "request-bulk-0002", ScanID: "scan-bulk-0001",
		Submitted: 1, Joined: 1, AlreadyOwned: 0, Invalid: 0, BatchID: "batch_bulk_00001",
	}
	msg, err = DecodeBrowserMessage(frame(MsgPageBulkSubmitResult, submitResult))
	if err != nil {
		t.Fatalf("decode page_bulk_submit_result: %v", err)
	}
	if got := msg.Payload.(*PageBulkSubmitResultPayload); *got != submitResult {
		t.Fatalf("round-trip submit result = %#v, want %#v", got, submitResult)
	}

	manyIdentifiers := func(n int) []map[string]any {
		out := make([]map[string]any, n)
		for i := range out {
			out[i] = map[string]any{"local_id": fmt.Sprintf("row-%d", i), "kind": "doi", "value": fmt.Sprintf("10.1000/example.%d", i)}
		}
		return out
	}
	for _, tc := range []struct {
		name    string
		payload map[string]any
	}{
		{name: "no identifiers", payload: map[string]any{
			"request_id": "request-bulk-0001", "scan_id": "scan-bulk-0001", "identifiers": []any{},
		}},
		{name: "201 identifiers", payload: map[string]any{
			"request_id": "request-bulk-0001", "scan_id": "scan-bulk-0001", "identifiers": manyIdentifiers(201),
		}},
		{name: "bad kind", payload: map[string]any{
			"request_id": "request-bulk-0001", "scan_id": "scan-bulk-0001",
			"identifiers": []map[string]any{{"local_id": "row-1", "kind": "isbn", "value": "9780000000002"}},
		}},
		{name: "duplicate local_id", payload: map[string]any{
			"request_id": "request-bulk-0001", "scan_id": "scan-bulk-0001",
			"identifiers": []map[string]any{
				{"local_id": "row-1", "kind": "doi", "value": "10.1000/a"},
				{"local_id": "row-1", "kind": "doi", "value": "10.1000/b"},
			},
		}},
		{name: "empty value", payload: map[string]any{
			"request_id": "request-bulk-0001", "scan_id": "scan-bulk-0001",
			"identifiers": []map[string]any{{"local_id": "row-1", "kind": "doi", "value": ""}},
		}},
		{name: "malformed scan_id", payload: map[string]any{
			"request_id": "request-bulk-0001", "scan_id": "short",
			"identifiers": []map[string]any{{"local_id": "row-1", "kind": "doi", "value": "10.1000/a"}},
		}},
		{name: "negative rendered_record_count_hint", payload: map[string]any{
			"request_id": "request-bulk-0001", "scan_id": "scan-bulk-0001",
			"identifiers":                []map[string]any{{"local_id": "row-1", "kind": "doi", "value": "10.1000/a"}},
			"rendered_record_count_hint": -1,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DecodeBrowserMessage(frame(MsgPageBulkStatusRequest, tc.payload)); err == nil {
				t.Fatal("page_bulk_status_request was accepted")
			}
		})
	}

	for _, tc := range []struct {
		name    string
		payload map[string]any
	}{
		{name: "canonical_key present for invalid", payload: map[string]any{
			"request_id": "request-bulk-0001", "scan_id": "scan-bulk-0001", "truncated": false,
			"items": []map[string]any{{"local_id": "row-1", "canonical_key": "work-key-1", "status": "invalid", "ownership_complete": false}},
		}},
		{name: "canonical_key missing for eligible", payload: map[string]any{
			"request_id": "request-bulk-0001", "scan_id": "scan-bulk-0001", "truncated": false,
			"items": []map[string]any{{"local_id": "row-1", "status": "eligible", "ownership_complete": false}},
		}},
		{name: "job_id on non-queued status", payload: map[string]any{
			"request_id": "request-bulk-0001", "scan_id": "scan-bulk-0001", "truncated": false,
			"items": []map[string]any{{"local_id": "row-1", "canonical_key": "work-key-1", "status": "eligible", "ownership_complete": false, "job_id": "job_bulk_00001"}},
		}},
		{name: "malformed job_id", payload: map[string]any{
			"request_id": "request-bulk-0001", "scan_id": "scan-bulk-0001", "truncated": false,
			"items": []map[string]any{{"local_id": "row-1", "canonical_key": "work-key-1", "status": "queued", "ownership_complete": false, "job_id": "short"}},
		}},
		{name: "unknown status", payload: map[string]any{
			"request_id": "request-bulk-0001", "scan_id": "scan-bulk-0001", "truncated": false,
			"items": []map[string]any{{"local_id": "row-1", "canonical_key": "work-key-1", "status": "unexpected", "ownership_complete": false}},
		}},
		{name: "201 items", payload: map[string]any{
			"request_id": "request-bulk-0001", "scan_id": "scan-bulk-0001", "truncated": false,
			"items": func() []map[string]any {
				out := make([]map[string]any, 201)
				for i := range out {
					out[i] = map[string]any{"local_id": fmt.Sprintf("row-%d", i), "canonical_key": "wk", "status": "eligible", "ownership_complete": false}
				}
				return out
			}(),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DecodeBrowserMessage(frame(MsgPageBulkStatusResult, tc.payload)); err == nil {
				t.Fatal("page_bulk_status_result was accepted")
			}
		})
	}

	manyKeys := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("work-key-%d", i)
		}
		return out
	}
	validSource := map[string]any{"kind": "browser_page", "origin": "https://scholar.example.edu", "detector": "generic-identifiers/1"}
	for _, tc := range []struct {
		name    string
		payload map[string]any
	}{
		{name: "no keys", payload: map[string]any{
			"request_id": "request-bulk-0002", "scan_id": "scan-bulk-0001", "canonical_keys": []string{}, "source": validSource,
		}},
		{name: "51 keys", payload: map[string]any{
			"request_id": "request-bulk-0002", "scan_id": "scan-bulk-0001", "canonical_keys": manyKeys(51), "source": validSource,
		}},
		{name: "duplicate key", payload: map[string]any{
			"request_id": "request-bulk-0002", "scan_id": "scan-bulk-0001",
			"canonical_keys": []string{"work-key-1", "work-key-1"}, "source": validSource,
		}},
		{name: "origin with path", payload: map[string]any{
			"request_id": "request-bulk-0002", "scan_id": "scan-bulk-0001", "canonical_keys": []string{"work-key-1"},
			"source": map[string]any{"kind": "browser_page", "origin": "https://scholar.example.edu/path", "detector": "generic-identifiers/1"},
		}},
		{name: "origin with query", payload: map[string]any{
			"request_id": "request-bulk-0002", "scan_id": "scan-bulk-0001", "canonical_keys": []string{"work-key-1"},
			"source": map[string]any{"kind": "browser_page", "origin": "https://scholar.example.edu?x=1", "detector": "generic-identifiers/1"},
		}},
		{name: "origin with uppercase host", payload: map[string]any{
			"request_id": "request-bulk-0002", "scan_id": "scan-bulk-0001", "canonical_keys": []string{"work-key-1"},
			"source": map[string]any{"kind": "browser_page", "origin": "https://Scholar.Example.EDU", "detector": "generic-identifiers/1"},
		}},
		{name: "non-https origin", payload: map[string]any{
			"request_id": "request-bulk-0002", "scan_id": "scan-bulk-0001", "canonical_keys": []string{"work-key-1"},
			"source": map[string]any{"kind": "browser_page", "origin": "http://scholar.example.edu", "detector": "generic-identifiers/1"},
		}},
		{name: "empty detector", payload: map[string]any{
			"request_id": "request-bulk-0002", "scan_id": "scan-bulk-0001", "canonical_keys": []string{"work-key-1"},
			"source": map[string]any{"kind": "browser_page", "origin": "https://scholar.example.edu", "detector": ""},
		}},
		{name: "wrong source kind", payload: map[string]any{
			"request_id": "request-bulk-0002", "scan_id": "scan-bulk-0001", "canonical_keys": []string{"work-key-1"},
			"source": map[string]any{"kind": "extension", "origin": "https://scholar.example.edu", "detector": "generic-identifiers/1"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DecodeBrowserMessage(frame(MsgPageBulkSubmitRequest, tc.payload)); err == nil {
				t.Fatal("page_bulk_submit_request was accepted")
			}
		})
	}

	for _, payload := range []map[string]any{
		{"request_id": "request-bulk-0003", "scan_id": "scan-bulk-0001", "submitted": -1, "joined": 0, "already_owned": 0, "invalid": 0, "batch_id": "batch_bulk_00001"},
		{"request_id": "request-bulk-0003", "scan_id": "scan-bulk-0001", "submitted": 0, "joined": 0, "already_owned": 0, "invalid": 0, "batch_id": "short"},
		{"request_id": "request-bulk-0003", "scan_id": "scan-bulk-0001", "submitted": 0, "joined": 0, "already_owned": 0, "invalid": 0},
	} {
		if _, err := DecodeBrowserMessage(frame(MsgPageBulkSubmitResult, payload)); err == nil {
			t.Fatalf("page_bulk_submit_result payload %#v was accepted", payload)
		}
	}
}

// triageFrame loads a valid triage-snapshot corpus fixture as a mutable frame.
func triageFrame(t *testing.T, fixture string) (frame map[string]any, items []any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(corpusDir(t, "valid"), fixture))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &frame); err != nil {
		t.Fatal(err)
	}
	return frame, frame["payload"].(map[string]any)["items"].([]any)
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// Schema 2 rejects both an unknown blocked_by value and a v3-only one.
func TestTriageSnapshotSchema2RejectsBlockedByOutsideEnum(t *testing.T) {
	for _, value := range []string{"captcha", "login"} {
		frame, items := triageFrame(t, "browser-triage-snapshot-response.json")
		items[1].(map[string]any)["blocked_by"] = value
		if _, err := DecodeBrowserMessage(mustMarshal(t, frame)); err == nil || !strings.Contains(err.Error(), "blocked_by") {
			t.Fatalf("schema-2 blocked_by=%q err = %v, want rejection", value, err)
		}
	}
}

func TestTriageSnapshotSchema1RejectsAccessFieldsButAllowsTheirAbsence(t *testing.T) {
	frame, items := triageFrame(t, "browser-triage-snapshot-response.json")
	frame["payload"].(map[string]any)["schema"] = float64(1)
	action := items[1].(map[string]any)
	delete(action, "requires_auth")
	delete(action, "blocked_by")
	if _, err := DecodeBrowserMessage(mustMarshal(t, frame)); err != nil {
		t.Fatalf("schema-1 snapshot without access fields rejected: %v", err)
	}

	action["requires_auth"] = true
	action["blocked_by"] = "paywall"
	if _, err := DecodeBrowserMessage(mustMarshal(t, frame)); err == nil || !strings.Contains(err.Error(), "schema 1") {
		t.Fatalf("schema-1 snapshot with access fields err = %v, want rejection", err)
	}
}

func TestTriageDeliveryOfferedRoundTrips(t *testing.T) {
	payload := TriageSnapshotResponsePayload{
		RequestID: "request-offered-001", Schema: 3, GeneratedAt: "2026-01-01T00:00:00Z",
		Counts: TriageCounts{PendingTotal: 1, Actions: 1},
		Items: []TriageSnapshotItem{{
			Kind: "human_action", ID: "action_offered_001", Rank: 1, Title: "delivery",
			Facts: []TriageFact{}, Links: []TriageLink{},
			ActionID: 1, JobID: "job_offered_001", ActionKind: "document_delivery",
			JobState: "awaiting_human", Revision: 1, RouteClass: "document_delivery",
			AuthRequirement: "unknown", Attention: "required",
			Ops:      []string{"open_request_history", "confirm_request_exists", "confirm_request_absent"},
			Delivery: &TriageDelivery{Provider: "provider", State: "offered"},
		}},
		HasMore: false, UnsupportedItemsCount: 0,
	}
	frame := map[string]any{
		"protocol": BrowserProtocolVersion, "type": MsgTriageSnapshotResponse,
		"msg_id": "offered-roundtrip", "seq": 1, "payload": payload,
	}
	raw, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	message, err := DecodeBrowserMessage(raw)
	if err != nil {
		t.Fatalf("offered delivery rejected: %v", err)
	}
	roundTripped, err := json.Marshal(map[string]any{
		"protocol": BrowserProtocolVersion, "type": MsgTriageSnapshotResponse,
		"msg_id": "offered-roundtrip-2", "seq": 2, "payload": message.Payload,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeBrowserMessage(roundTripped); err != nil {
		t.Fatalf("offered delivery failed round-trip validation: %v", err)
	}
}

func TestTriageSnapshotV3RequiresAttentionAndRouteFields(t *testing.T) {
	const fixture = "browser-triage-snapshot-response-v3.json"
	for _, tc := range []struct {
		item  int
		field string
	}{{0, "attention"}, {1, "route_class"}, {1, "auth_requirement"}} {
		frame, items := triageFrame(t, fixture)
		delete(items[tc.item].(map[string]any), tc.field)
		if _, err := DecodeBrowserMessage(mustMarshal(t, frame)); err == nil || !strings.Contains(err.Error(), tc.field) {
			t.Fatalf("v3 item %d missing %s err = %v, want rejection", tc.item, tc.field, err)
		}
	}

	// The valid fixture itself decodes and the document_delivery item's
	// delivery sub-object round-trips.
	data, err := os.ReadFile(filepath.Join(corpusDir(t, "valid"), fixture))
	if err != nil {
		t.Fatal(err)
	}
	message, err := DecodeBrowserMessage(data)
	if err != nil {
		t.Fatalf("valid v3 fixture rejected: %v", err)
	}
	payload := message.Payload.(*TriageSnapshotResponsePayload)
	var deliveryItem *TriageSnapshotItem
	for i := range payload.Items {
		if payload.Items[i].ActionKind == "document_delivery" {
			deliveryItem = &payload.Items[i]
		}
	}
	if deliveryItem == nil || deliveryItem.Delivery == nil || deliveryItem.Delivery.Provider != "illiad" ||
		deliveryItem.Delivery.State != "unknown_outcome" || deliveryItem.AuthRequirement != "unknown" {
		t.Fatalf("document_delivery item = %+v, want delivery+auth_requirement populated", deliveryItem)
	}
}

func TestTriageSnapshotDeliveryGatedToDocumentDelivery(t *testing.T) {
	frame, items := triageFrame(t, "browser-triage-snapshot-response-v3.json")
	items[1].(map[string]any)["delivery"] = map[string]any{"provider": "illiad", "state": "pending"}
	if _, err := DecodeBrowserMessage(mustMarshal(t, frame)); err == nil || !strings.Contains(err.Error(), "delivery") {
		t.Fatalf("delivery on a non-document_delivery item err = %v, want rejection", err)
	}
}

func TestDeliveryReconcilePayloadRoundTripsAndValidates(t *testing.T) {
	frame := func(payload any) []byte {
		t.Helper()
		data, err := json.Marshal(map[string]any{
			"protocol": BrowserProtocolVersion, "type": MsgDeliveryReconcileRequest,
			"msg_id": "delivery-reconcile-0001", "seq": 1, "payload": payload,
		})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	valid := DeliveryReconcilePayload{
		RequestID: "request-delivery-0001", JobID: "job_delivery_0001",
		Operation: "confirm_request_exists", ProviderReference: "TN-42",
	}
	msg, err := DecodeBrowserMessage(frame(valid))
	if err != nil {
		t.Fatalf("valid delivery_reconcile_request rejected: %v", err)
	}
	got := msg.Payload.(*DeliveryReconcilePayload)
	if *got != valid {
		t.Fatalf("round-trip = %#v, want %#v", got, valid)
	}

	absent := DeliveryReconcilePayload{
		RequestID: "request-delivery-0002", JobID: "job_delivery_0001", Operation: "confirm_request_absent",
	}
	if _, err := DecodeBrowserMessage(frame(absent)); err != nil {
		t.Fatalf("valid confirm_request_absent rejected: %v", err)
	}

	for _, tc := range []struct {
		name    string
		payload map[string]any
	}{
		{name: "confirm_request_exists without provider_reference", payload: map[string]any{
			"request_id": "request-delivery-0003", "job_id": "job_delivery_0001", "operation": "confirm_request_exists",
		}},
		{name: "confirm_request_absent with provider_reference", payload: map[string]any{
			"request_id": "request-delivery-0004", "job_id": "job_delivery_0001", "operation": "confirm_request_absent", "provider_reference": "TN-42",
		}},
		// Presence, not value: an explicit "" must be rejected exactly like a
		// non-empty value — p.ProviderReference == "" alone cannot tell
		// "absent" from "present and empty" apart, so this pins the
		// raw-field presence check in the delivery_reconcile_request decode
		// case, matching extension/src/protocol.ts and the JSON schema's
		// "not": {"required": ["provider_reference"]}.
		{name: "confirm_request_absent with empty-string provider_reference", payload: map[string]any{
			"request_id": "request-delivery-0006", "job_id": "job_delivery_0001", "operation": "confirm_request_absent", "provider_reference": "",
		}},
		{name: "unknown operation", payload: map[string]any{
			"request_id": "request-delivery-0005", "job_id": "job_delivery_0001", "operation": "open_request_history",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DecodeBrowserMessage(frame(tc.payload)); err == nil {
				t.Fatal("invalid delivery_reconcile_request was accepted")
			}
		})
	}

	result := DeliveryReconcileResultPayload{RequestID: "request-delivery-0001", Outcome: "applied"}
	resultFrame, err := json.Marshal(map[string]any{
		"protocol": BrowserProtocolVersion, "type": MsgDeliveryReconcileResult,
		"msg_id": "delivery-reconcile-0002", "seq": 2, "payload": result,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeBrowserMessage(resultFrame); err != nil {
		t.Fatalf("valid delivery_reconcile_result rejected: %v", err)
	}
}

func TestHandoffLinkRejectsInvalidWireShapes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		typ     string
		payload map[string]any
	}{
		{
			name: "request",
			typ:  MsgHandoffLinkRequest,
			payload: map[string]any{
				"request_id": "", "job_id": "job_handoff_0001",
			},
		},
		{
			name: "request with noncanonical request id",
			typ:  MsgHandoffLinkRequest,
			payload: map[string]any{
				"Request_ID": "handoff-request-001", "job_id": "job_handoff_0001",
			},
		},
		{
			name: "request with case-colliding job id",
			typ:  MsgHandoffLinkRequest,
			payload: map[string]any{
				"job_id": "job_handoff_0001", "Job_ID": "job_handoff_0002",
			},
		},
		{
			name: "result",
			typ:  MsgHandoffLinkResult,
			payload: map[string]any{
				"request_id": "", "outcome": "unavailable", "detail": "not available",
			},
		},
		{
			name: "result with noncanonical request id",
			typ:  MsgHandoffLinkResult,
			payload: map[string]any{
				"Request_ID": "handoff-request-001", "outcome": "unavailable", "detail": "not available",
			},
		},
		{
			name: "result with case-colliding outcome",
			typ:  MsgHandoffLinkResult,
			payload: map[string]any{
				"outcome": "unavailable", "Outcome": "opened", "detail": "not available",
			},
		},
		{
			name: "result with noncanonical URL",
			typ:  MsgHandoffLinkResult,
			payload: map[string]any{
				"request_id": "handoff-request-001", "outcome": "opened",
				"URL": "https://resolver.example.edu/openurl",
			},
		},
		{
			name: "result with noncanonical detail",
			typ:  MsgHandoffLinkResult,
			payload: map[string]any{
				"request_id": "handoff-request-001", "outcome": "unavailable",
				"Detail": "not available",
			},
		},
		{
			name: "result with raw space in URL",
			typ:  MsgHandoffLinkResult,
			payload: map[string]any{
				"request_id": "handoff-request-001", "outcome": "opened",
				"url": "https://resolver.example.edu/openurl?title=A Paper",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame, err := json.Marshal(map[string]any{
				"protocol": BrowserProtocolVersion,
				"type":     tc.typ,
				"msg_id":   "handoff-empty-request-id",
				"seq":      1,
				"payload":  tc.payload,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := DecodeBrowserMessage(frame); err == nil {
				t.Fatal("invalid handoff link frame was accepted")
			}
		})
	}
}

func TestAcquisitionBundleValidatesEntitlementRef(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(corpusDir(t, "valid"), "acquisition-bundle-v2-entitlement.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		ref  string
		ok   bool
	}{
		{"omitted", "", true},
		{"source", "entitlement:source:elsevier", true},
		{"sha256", "entitlement:sha256:" + strings.Repeat("a", 64), true},
		{"raw account", "raw-account-123", false},
		{"short hash", "entitlement:sha256:abc", false},
		{"proxy URL", "https://proxy.example/x", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bundle, err := DecodeAcquisitionBundle(data)
			if err != nil {
				t.Fatal(err)
			}
			bundle.Candidate.Entitlement.EntitlementRef = tc.ref
			err = bundle.Validate()
			if tc.ok {
				if err != nil {
					t.Fatalf("valid entitlement reference rejected: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "invalid candidate.entitlement.entitlement_ref") {
				t.Fatalf("invalid entitlement reference: got %v, want entitlement_ref error", err)
			}
		})
	}
}

// TestEntitlementWireShapeIsCaseInsensitive pins the fail-open a review found
// in the guard itself. encoding/json matches struct fields case-insensitively,
// so `"Entitlement": null` populates the decoded struct — while a raw map
// lookup is case-sensitive and would miss it, letting a v1 document carry a key
// its frozen schema forbids.
func TestEntitlementWireShapeIsCaseInsensitive(t *testing.T) {
	base, err := os.ReadFile(filepath.Join(corpusDir(t, "valid"), "acquisition-bundle-v2-entitlement.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		from string
		to   string
	}{
		{name: "null entitlement in v1", from: `"schema_version": "acquisition-bundle/2"`, to: `"schema_version": "acquisition-bundle/1"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := strings.Replace(string(base), tc.from, tc.to, 1)
			doc = regexp.MustCompile(`(?s)"entitlement": \{.*?\}`).ReplaceAllString(doc, `"Entitlement": null`)
			if _, err := DecodeAcquisitionBundle([]byte(doc)); err == nil {
				t.Fatal("a v1 bundle carrying \"Entitlement\": null was accepted")
			}
		})
	}

	mixed := regexp.MustCompile(`"entitlement_ref": "[^"]*"`).ReplaceAllString(string(base), `"Entitlement_Ref": ""`)
	if _, err := DecodeAcquisitionBundle([]byte(mixed)); err == nil {
		t.Fatal("an empty \"Entitlement_Ref\" was accepted")
	}
}

// TestBareRouteIsNeverLaxerThanThePublishedSchema keeps the Go validator at
// least as strict as `^https://[^/?#@]+$`. url.Parse lowercases the scheme, so
// a u.Scheme comparison silently accepted "HTTPS://host" that the published
// pattern rejects — laxer than the contract, in the direction that matters.
func TestBareRouteIsNeverLaxerThanThePublishedSchema(t *testing.T) {
	pattern := regexp.MustCompile(`^https://[^/?#@]+$`)
	for _, route := range []string{
		"https://example.org",
		"https://example.org:8443",
		"https://[2001:db8::1]:443",
		"HTTPS://example.org",
		"HttpS://example.org",
		"https://example.org/",
		"https://example.org/paper.pdf",
		"https://user:pass@example.org",
		"https://example.org?a=b",
		"https://example.org#f",
		"http://example.org",
		"https://",
		"",
		"https://" + strings.Repeat("a", 2100),
	} {
		goOK := validateBareRoute(route) == nil
		schemaOK := pattern.MatchString(route) && utf8.RuneCountInString(route) <= 2000
		if goOK && !schemaOK {
			t.Errorf("route %q: Go accepts what the published schema rejects", route)
		}
	}
}

func TestJobAcceptPermissionYield(t *testing.T) {
	for _, tc := range []struct {
		payload string
		valid   bool
	}{
		{`{"disposition":"queued","yield_offer_id":"offer_001"}`, true},
		{`{"yield_offer_id":"offer_001"}`, false},
		{`{"disposition":"driving","yield_offer_id":"offer_001"}`, false},
		{`{"disposition":"queued","yield_offer_id":null}`, false},
		{`{"disposition":"queued","yield_offer_id":"short"}`, false},
	} {
		raw := `{"protocol":"papio-browser/1","type":"job_accept","msg_id":"accept_001","job_id":"job_yield_001","seq":1,"payload":` + tc.payload + `}`
		if _, err := DecodeBrowserMessage([]byte(raw)); (err == nil) != tc.valid {
			t.Errorf("%s: valid = %v, err = %v", tc.payload, tc.valid, err)
		}
	}
}

func TestJobAcceptDispositionPresenceValidation(t *testing.T) {
	tests := []struct {
		name      string
		present   bool
		value     any
		want      string
		wantError bool
	}{
		{name: "absent", want: JobAcceptDispositionDriving},
		{name: "driving", present: true, value: JobAcceptDispositionDriving, want: JobAcceptDispositionDriving},
		{name: "queued", present: true, value: JobAcceptDispositionQueued, want: JobAcceptDispositionQueued},
		{name: "empty", present: true, value: "", wantError: true},
		{name: "null", present: true, value: nil, wantError: true},
		{name: "bogus", present: true, value: "bogus", wantError: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			payload := map[string]any{}
			if tc.present {
				payload["disposition"] = tc.value
			}
			frame := map[string]any{
				"protocol": BrowserProtocolVersion,
				"type":     MsgJobAccept,
				"msg_id":   "msg_job_accept_disposition",
				"job_id":   "job_job_accept_disposition",
				"seq":      1,
				"payload":  payload,
			}
			raw, err := json.Marshal(frame)
			if err != nil {
				t.Fatal(err)
			}
			msg, err := DecodeBrowserMessage(raw)
			if tc.wantError {
				if err == nil {
					t.Fatalf("accepted invalid disposition %v", tc.value)
				}
				return
			}
			if err != nil {
				t.Fatalf("valid disposition rejected: %v", err)
			}
			got := msg.Payload.(*JobAcceptPayload).Disposition
			if got == "" {
				got = JobAcceptDispositionDriving
			}
			if got != tc.want {
				t.Fatalf("disposition = %q, want %q", got, tc.want)
			}
		})
	}
}

// The extension parser and published schema must agree with the native host
// about exactly which completions can carry an adapter receipt.
func TestAdapterDownloadReceipt(t *testing.T) {
	var cases []struct {
		Name   string
		Path   []string
		Value  any
		Remove bool
		Valid  bool
	}
	raw, err := os.ReadFile(repoPath(t, "testdata", "protocol", "adapter-download-receipt-cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	schema := compileSchema(t, "browser-v1.schema.json")
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			doc := readFixture(t, "valid", "browser-download-complete-adapter-receipt.json")
			mutateFixture(t, doc, tc.Path, tc.Value, tc.Remove)
			if err := schema.Validate(doc); (err == nil) != tc.Valid {
				t.Errorf("schema accepted=%v, want %v: %v", err == nil, tc.Valid, err)
			}
			data, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			msg, err := DecodeBrowserMessage(data)
			if (err == nil) != tc.Valid {
				t.Fatalf("Go accepted=%v, want %v: %v", err == nil, tc.Valid, err)
			}
			if !tc.Valid {
				return
			}
			// The host relays ordinal zero explicitly and never synthesizes a producer.
			data, err = json.Marshal(msg.Payload)
			if err != nil {
				t.Fatal(err)
			}
			var payload map[string]any
			if err := json.Unmarshal(data, &payload); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(payload, doc.(map[string]any)["payload"]) {
				t.Errorf("download_complete changed on relay: %s", data)
			}
		})
	}
}

// TestDownloadIDRejectsZero pins the fail-closed floor introduced for
// download_id. Delivery provenance correlates on
// browserDownloadKey{JobID, DownloadID} (internal/browser/bridge.go): two
// downloads reported as download_id 0 for the same job collide on that key,
// so a download_complete for the second overwrites the pending entry's
// CandidateID from the first, and a delivery_context meant for the first
// download then applies its access_basis to the second, unrelated candidate —
// the mis-binding class delivery provenance exists to prevent, reached
// through the correlation key instead of the candidate id. This is
// fail-closed hardening rather than a live-bug fix: chrome.downloads
// allocates ids starting at 1 and increasing, so no genuine extension ever
// sends 0, and the floor must therefore still accept 1.
func TestDownloadIDRejectsZero(t *testing.T) {
	const downloadStarted = `{"protocol":"papio-browser/1","type":"download_started","msg_id":"m_dls_id_%d","job_id":"job_dls_id_case","seq":1,"payload":{"download_id":%d,"filename":"paper.pdf"}}`
	const downloadComplete = `{"protocol":"papio-browser/1","type":"download_complete","msg_id":"m_dlc_id_%d","job_id":"job_dlc_id_case","seq":1,"payload":{"download_id":%d,"filename":"paper.pdf","size_bytes":100}}`
	const deliveryContext = `{"protocol":"papio-browser/1","type":"delivery_context","msg_id":"m_dctx_id_%d","job_id":"job_dctx_id_case","seq":1,"payload":{"download_id":%d,"route":"direct","session_evidence":"none"}}`

	for _, tmpl := range []string{downloadStarted, downloadComplete, deliveryContext} {
		if _, err := DecodeBrowserMessage([]byte(fmt.Sprintf(tmpl, 1, 0))); err == nil {
			t.Fatalf("download_id 0 accepted: %s", tmpl)
		}
		if _, err := DecodeBrowserMessage([]byte(fmt.Sprintf(tmpl, 2, -1))); err == nil {
			t.Fatalf("download_id -1 accepted: %s", tmpl)
		}
		if _, err := DecodeBrowserMessage([]byte(fmt.Sprintf(tmpl, 3, 1))); err != nil {
			t.Fatalf("download_id 1 rejected: %s: %v", tmpl, err)
		}
	}
}

// TestPageHostSchemaAndValidatorAgree pins papio-a82ab8e6906fda25: the
// published `^[a-z0-9.-]{3,128}$` pattern alone silently admitted ".abc",
// "abc.", and "a..b" — shapes DeliveryContextPayload.validate already
// rejected explicitly, so the schema documented a contract neither
// executable parser honoured. The schema now adds a "not" clause encoding
// the same three rejections; this test keeps that clause and the Go
// validator in lockstep by re-deriving each side's accept/reject decision
// independently and comparing them, the same shape as
// TestBareRouteIsNeverLaxerThanThePublishedSchema above.
func TestPageHostSchemaAndValidatorAgree(t *testing.T) {
	schemaPattern := regexp.MustCompile(`^[a-z0-9.-]{3,128}$`)
	schemaNot := regexp.MustCompile(`(^\.)|(\.$)|(\.\.)`)
	for _, host := range []string{
		"publisher.example.edu",
		"a.b",
		".abc",
		"abc.",
		"a..b",
		".",
		"..",
	} {
		goOK := browserTextLen(host) <= 128 && hostRE.MatchString(host) &&
			!strings.Contains(host, "..") && !strings.HasPrefix(host, ".") && !strings.HasSuffix(host, ".")
		schemaOK := schemaPattern.MatchString(host) && !schemaNot.MatchString(host)
		if goOK != schemaOK {
			t.Errorf("page_host %q: Go accept=%v schema accept=%v, want equal", host, goOK, schemaOK)
		}
	}
}

// TestPageHostRejectsDotEdgeCases decodes real delivery_context frames for
// the three shapes above, pinning the corpus fixtures under
// testdata/protocol/invalid/browser-delivery-context-page-host-*.json
// through the actual decode path rather than a hand-rolled reimplementation
// of validate().
func TestPageHostRejectsDotEdgeCases(t *testing.T) {
	const frame = `{"protocol":"papio-browser/1","type":"delivery_context","msg_id":"m_dctx_host_case","job_id":"job_dctx_host_case","seq":1,"payload":{"download_id":1,"route":"direct","session_evidence":"none","page_host":"%s"}}`
	for _, host := range []string{".abc", "abc.", "a..b"} {
		if _, err := DecodeBrowserMessage([]byte(fmt.Sprintf(frame, host))); err == nil {
			t.Errorf("page_host %q accepted; want rejected", host)
		}
	}
	if _, err := DecodeBrowserMessage([]byte(fmt.Sprintf(frame, "publisher.example.edu"))); err != nil {
		t.Errorf("page_host %q rejected: %v", "publisher.example.edu", err)
	}
}

// provider_outcome.host reuses page_host's grammar, so it must reuse its
// rejections too. A drift observation is the one place attribution matters
// most, and a malformed host there would be recorded durably and then ranked.
func TestProviderOutcomeHostRejectsDotEdgeCases(t *testing.T) {
	const frame = `{"protocol":"papio-browser/1","type":"provider_outcome","msg_id":"m_po_host","job_id":"job_po_host","seq":1,"payload":{"outcome":"ui_changed","host":"%s"}}`
	for _, host := range []string{".abc", "abc.", "a..b", "HAS.UPPER.CASE", "has space.edu"} {
		if _, err := DecodeBrowserMessage([]byte(fmt.Sprintf(frame, host))); err == nil {
			t.Errorf("provider_outcome.host %q accepted; want rejected", host)
		}
	}
	for _, host := range []string{"example.primo.exlibrisgroup.com", "www.sciencedirect.com"} {
		if _, err := DecodeBrowserMessage([]byte(fmt.Sprintf(frame, host))); err != nil {
			t.Errorf("provider_outcome.host %q rejected: %v", host, err)
		}
	}
	// The field stays optional: an older extension omits it entirely.
	const bare = `{"protocol":"papio-browser/1","type":"provider_outcome","msg_id":"m_po_bare","job_id":"job_po_bare","seq":1,"payload":{"outcome":"ui_changed"}}`
	if _, err := DecodeBrowserMessage([]byte(bare)); err != nil {
		t.Errorf("provider_outcome without host rejected: %v", err)
	}
}

// provider_outcome.host reuses page_host's published grammar, so the schema's
// pattern plus its "not" clause and the Go validator must reach the same
// verdict on every shape. Same construction as
// TestPageHostSchemaAndValidatorAgree above: derive each side independently
// and compare, so a future edit to one leg fails here rather than silently
// diverging on the wire.
func TestProviderOutcomeHostSchemaAndValidatorAgree(t *testing.T) {
	schemaPattern := regexp.MustCompile(`^[a-z0-9.-]{3,128}$`)
	schemaNot := regexp.MustCompile(`(^\.)|(\.$)|(\.\.)`)
	for _, host := range []string{
		"example.primo.exlibrisgroup.com",
		"www.sciencedirect.com",
		"a.b",
		"ab",
		".abc",
		"abc.",
		"a..b",
		".",
		"..",
		"UPPER.example.edu",
		"has space.edu",
		"host_underscore.edu",
		strings.Repeat("a", 129),
	} {
		goOK := browserTextLen(host) <= 128 && hostRE.MatchString(host) &&
			!strings.Contains(host, "..") && !strings.HasPrefix(host, ".") && !strings.HasSuffix(host, ".")
		schemaOK := schemaPattern.MatchString(host) && !schemaNot.MatchString(host)
		if goOK != schemaOK {
			t.Errorf("provider_outcome.host %q: Go accept=%v schema accept=%v, want equal", host, goOK, schemaOK)
		}
	}
}

// TestOriginHintSchemaAndValidatorAgree keeps validateResolverOriginHint at
// least as strict as the published schema pattern below, the same
// one-directional shape TestBareRouteIsNeverLaxerThanThePublishedSchema
// uses for candidate.route: it fails only when Go accepts a value the
// schema pattern rejects, never the reverse. Full bidirectional parity is
// not asserted because it does not hold, and closing the remaining gap
// would mean duplicating the WHATWG URL parser's reparsing rules in Go —
// see validateResolverOriginHint's doc comment for the accepted-gap list:
// a purely numeric single-label host (reparsed as IPv4 by the WHATWG
// parser) and a zero-padded port both pass Go and this schema pattern but
// fail the TypeScript round-trip check, and neither is reachable from a
// genuine producer. An explicit empty origin_hint never reaches this
// function (validate treats "" as omitted); DecodeBrowserMessage rejects it
// in the session_evidence branch, pinned by the corpus fixture
// testdata/protocol/invalid/browser-session-evidence-origin-hint-empty.json.
//
// "https://123" (a bare numeric host — the multi-label requirement that
// used to exclude it was dropped as a release-blocker fix; see
// TestOriginHintAcceptsLegitimateHosts) and the port cases
// ("https://library:123456" over-length, "https://library:" a bare
// trailing colon with no digits, "https://library:08443" zero-padded, and
// "https://library:443" ordinary) are included below because they are
// exactly the shapes that relaxation and a Hostname()-only port check
// could diverge on. validateResolverOriginHint now validates the port
// explicitly, so Go must never be laxer than this pattern for any of them.
func TestOriginHintSchemaAndValidatorAgree(t *testing.T) {
	schemaPattern := regexp.MustCompile(`^https://[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*(:[0-9]{1,5})?$`)
	for _, hint := range []string{
		"https://resolver.example.edu",
		"https://resolver.example.edu:8443",
		"https://a.b",
		"https://EXAMPLE.com",
		"https://a",
		"https://library",
		"https://123",
		"https://localhost",
		"https://localhost:8443",
		"https://127.0.0.1",
		"https://127.0.0.1:8443",
		"https://library:443",
		"https://library:08443",
		"https://library:123456",
		"https://library:",
		"https://[::1]",
		"https://[::1]:8443",
		"HTTPS://resolver.example.edu",
		"https://resolver.example.edu/path",
		"https://resolver.example.edu?x=1",
		"https://user@resolver.example.edu",
		"https://.abc.example.edu",
		"https://abc.example.edu.",
		"https://abc..example.edu",
	} {
		goOK := validateResolverOriginHint(hint) == nil
		schemaOK := schemaPattern.MatchString(hint) && utf8.RuneCountInString(hint) <= 300
		if goOK && !schemaOK {
			t.Errorf("origin_hint %q: Go accepts what the published schema rejects", hint)
		}
	}
}

// TestOriginHintAcceptsLegitimateHosts is the release-blocker regression
// test: a single-label intranet resolver, localhost (with and without a
// port), and an IPv4 literal are all values a valid papio config
// (internal/config/config.go's validateOpenURLBase requires only an https
// scheme and a non-empty host) can produce, so the wire validator must
// accept every one of them. It previously rejected the whole
// session_evidence frame outbound (Bridge.send self-validates and drops
// silently) and fatally on decode inbound under version skew — see
// validateResolverOriginHint's doc comment for the full incident.
func TestOriginHintAcceptsLegitimateHosts(t *testing.T) {
	for _, hint := range []string{
		"https://library",
		"https://localhost",
		"https://localhost:8443",
		"https://127.0.0.1",
	} {
		if err := validateResolverOriginHint(hint); err != nil {
			t.Errorf("origin_hint %q rejected: %v", hint, err)
		}
	}
}

// TestOriginHintRejectsUppercaseHost decodes a real session_evidence frame
// for the mixed-case disagreement value named in papio-26fa531528e29798,
// pinning the corpus fixture under
// testdata/protocol/invalid/browser-session-evidence-origin-hint-uppercase-host.json
// through the actual decode path. The single-label counterpart of this test
// moved to testdata/protocol/valid: a single-label host is a legitimate
// origin_hint value now, not an invalid one — see
// TestOriginHintAcceptsLegitimateHosts.
func TestOriginHintRejectsUppercaseHost(t *testing.T) {
	const frame = `{"protocol":"papio-browser/1","type":"session_evidence","msg_id":"m_origin_case","seq":1,"payload":{"evidence":"warm_verified","origin_hint":"%s","at":"2026-08-03T12:00:00Z"}}`
	if _, err := DecodeBrowserMessage([]byte(fmt.Sprintf(frame, "https://EXAMPLE.com"))); err == nil {
		t.Errorf("origin_hint %q accepted; want rejected", "https://EXAMPLE.com")
	}
	if _, err := DecodeBrowserMessage([]byte(fmt.Sprintf(frame, "https://resolver.example.edu"))); err != nil {
		t.Errorf("origin_hint %q rejected: %v", "https://resolver.example.edu", err)
	}
}

func TestProviderDirectGetTupleValidation(t *testing.T) {
	base := BrowserMessage{
		Protocol: BrowserProtocolVersion,
		Type:     MsgProviderDirectGetRequest,
		MsgID:    "msg-direct-1",
		JobID:    "job-direct-1",
		Seq:      1,
		Payload: ProviderDirectGetRequestPayload{
			DriveAttemptID:     "attempt-0001",
			Ordinal:            0,
			RouteRevision:      "sage-doi-pdf/1",
			ExpectedIdentifier: "doi:10.1234/example",
			URL:                "https://journals.sagepub.com/doi/pdf/10.1234/example?download=true",
			AllowedOrigin:      "https://journals.sagepub.com",
			PathFamily:         "/doi/pdf/{doi}",
			TermsPolicy:        "none",
		},
	}
	wire, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeBrowserMessage(wire); err != nil {
		t.Fatalf("valid direct request rejected: %v", err)
	}
	base.Payload = ProviderDirectGetRequestPayload{
		DriveAttemptID:     "attempt-0001",
		Ordinal:            0,
		RouteRevision:      "sage-doi-pdf/1",
		ExpectedIdentifier: "doi:10.1234/example",
		URL:                "https://journals.sagepub.com/doi/pdf/10.1234/example?token=secret",
		AllowedOrigin:      "https://journals.sagepub.com",
		PathFamily:         "/doi/pdf/{doi}",
		TermsPolicy:        "none",
	}
	wire, err = json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeBrowserMessage(wire); err == nil {
		t.Fatal("secret-bearing direct URL accepted")
	}
}

func TestProviderDirectGetResultValidation(t *testing.T) {
	base := ProviderDirectGetResultPayload{
		DriveAttemptID: "attempt-0001",
		Ordinal:        1,
		RouteRevision:  "sage-doi-pdf/1",
		Outcome:        "success",
		FinalHost:      "journals.sagepub.com",
		FinalPath:      "/doi/pdf/10.1234/example",
		LandingClass:   "pdf",
	}
	for _, tc := range []struct {
		name    string
		change  func(*ProviderDirectGetResultPayload)
		wantErr string
	}{
		{name: "success"},
		{name: "timeout without final envelope", change: func(p *ProviderDirectGetResultPayload) {
			p.Outcome, p.LandingClass = "timeout", "unknown"
			p.FinalHost, p.FinalPath = "", ""
		}},
		{"invalid correlation id", func(p *ProviderDirectGetResultPayload) { p.DriveAttemptID = "attempt with spaces" }, "drive_attempt_id"},
		{"negative ordinal", func(p *ProviderDirectGetResultPayload) { p.Ordinal = -1 }, "ordinal"},
		{"ordinal above maximum", func(p *ProviderDirectGetResultPayload) { p.Ordinal = MaxBrowserInteger + 1 }, "ordinal"},
		{"malformed route revision", func(p *ProviderDirectGetResultPayload) { p.RouteRevision = "sage-doi-pdf" }, "route_revision"},
		{"invalid outcome", func(p *ProviderDirectGetResultPayload) { p.Outcome = "done" }, "outcome"},
		{"invalid landing class", func(p *ProviderDirectGetResultPayload) { p.LandingClass = "image" }, "landing_class"},
		{"uppercase host", func(p *ProviderDirectGetResultPayload) { p.FinalHost = "Journals.sagepub.com" }, "final_host"},
		{"host with port", func(p *ProviderDirectGetResultPayload) { p.FinalHost += ":443" }, "final_host"},
		{"path with query", func(p *ProviderDirectGetResultPayload) { p.FinalPath += "?download=true" }, "final_path"},
		{"path with fragment", func(p *ProviderDirectGetResultPayload) { p.FinalPath += "#page=1" }, "final_path"},
		{"path with control character", func(p *ProviderDirectGetResultPayload) { p.FinalPath += "\x00" }, "final_path"},
		{"detail above maximum", func(p *ProviderDirectGetResultPayload) { p.Detail = strings.Repeat("a", 501) }, "detail"},
		{"success without pdf landing", func(p *ProviderDirectGetResultPayload) { p.LandingClass = "html" }, "success requires pdf landing"},
		{"success without final host", func(p *ProviderDirectGetResultPayload) { p.FinalHost = "" }, "success requires pdf landing"},
		{"success without final path", func(p *ProviderDirectGetResultPayload) { p.FinalPath = "" }, "success requires pdf landing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := base
			if tc.change != nil {
				tc.change(&payload)
			}
			wire, err := json.Marshal(BrowserMessage{
				Protocol: BrowserProtocolVersion,
				Type:     MsgProviderDirectGetResult,
				MsgID:    "msg-direct-1",
				JobID:    "job-direct-1",
				Seq:      1,
				Payload:  payload,
			})
			if err != nil {
				t.Fatal(err)
			}
			msg, err := DecodeBrowserMessage(wire)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("DecodeBrowserMessage() error = %v, want error containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got, ok := msg.Payload.(*ProviderDirectGetResultPayload); !ok || *got != payload {
				t.Fatalf("decoded payload = %#v, want %#v", msg.Payload, payload)
			}
		})
	}
}

func TestInstitutionalMaterializationPayloadsRoundTripAndDisposition(t *testing.T) {
	generation := int64(0)
	frames := []struct {
		name, typ, jobID string
		payload          any
	}{
		{"claim", MsgInstitutionalClaimRequest, "job_inst_001", InstitutionalClaimRequestPayload{RequestID: "req_inst_001", CandidateID: "cand_001", MaterializationKind: "browser_tab"}},
		{"claim_response", MsgInstitutionalClaimResponse, "job_inst_001", InstitutionalClaimResponsePayload{RequestID: "req_inst_001", Outcome: "claimed", CandidateID: "cand_001", ClaimID: "claim_001", BindingID: "bind_001", BrowserHolderGeneration: &generation, LeaseUntil: "2026-08-11T12:00:00Z"}},
		{"bind", MsgInstitutionalBindRequest, "job_inst_001", InstitutionalBindRequestPayload{RequestID: "req_inst_001", ClaimID: "claim_001", BindingID: "bind_001", TabID: 7}},
		{"route", MsgInstitutionalRouteResponse, "job_inst_001", InstitutionalRouteResponsePayload{RequestID: "req_inst_001", Outcome: "issued", ClaimID: "claim_001", BindingID: "bind_001", RouteIssuanceOrdinal: 1, EffectOrdinal: 1, InstitutionalRequestID: "inst_req_001", URL: "https://resolver.example/route"}},
		{"navigated", MsgInstitutionalNavigatedRequest, "job_inst_001", InstitutionalNavigatedRequestPayload{RequestID: "req_inst_001", ClaimID: "claim_001", BindingID: "bind_001", RouteIssuanceOrdinal: 1, EffectOrdinal: 1, InstitutionalRequestID: "inst_req_001", TabID: 7}},
		{"reconcile", MsgInstitutionalReconcileRequest, "", InstitutionalReconcileRequestPayload{RequestID: "req_inst_001", Bindings: []InstitutionalReconcileBinding{{BindingID: "bind_001", TabID: 7}}}},
	}
	for _, tc := range frames {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]any{"protocol": BrowserProtocolVersion, "type": tc.typ, "msg_id": "msg_inst_001", "seq": 1, "payload": tc.payload}
			if tc.jobID != "" {
				env["job_id"] = tc.jobID
			}
			raw, err := json.Marshal(env)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := DecodeBrowserMessage(raw); err != nil {
				t.Fatalf("round trip: %v", err)
			}
		})
	}
	disabled := InstitutionalRouteResponsePayload{RequestID: "req_inst_002", Outcome: "feature_disabled", Detail: "dark"}
	raw, _ := json.Marshal(map[string]any{"protocol": BrowserProtocolVersion, "type": MsgInstitutionalRouteResponse, "msg_id": "msg_inst_002", "seq": 2, "job_id": "job_inst_001", "payload": disabled})
	if _, err := DecodeBrowserMessage(raw); err != nil {
		t.Fatalf("disabled response: %v", err)
	}
	for _, bad := range []map[string]any{
		{"outcome": "issued", "claim_id": "claim_001", "binding_id": "bind_001"},
		{"outcome": "feature_disabled", "url": "https://resolver.example/route"},
		{"request_id": "req_inst_003", "outcome": "stale", "requires_auth": false},
	} {
		raw, _ := json.Marshal(map[string]any{"protocol": BrowserProtocolVersion, "type": MsgInstitutionalRouteResponse, "msg_id": "msg_inst_003", "seq": 3, "job_id": "job_inst_001", "payload": bad})
		if _, err := DecodeBrowserMessage(raw); err == nil {
			t.Fatalf("invalid route response accepted: %#v", bad)
		}
	}
}

func TestInstitutionalNavigatedUnusedPermit(t *testing.T) {
	const job = "job_inst_001"
	request := InstitutionalNavigatedRequestPayload{
		RequestID: "request_001", ClaimID: "claim_001", BindingID: "bind_001", TabID: 7,
		RouteIssuanceOrdinal: 2, EffectOrdinal: 5, InstitutionalRequestID: "inst_req_001",
	}
	if _, present := protocolPayloadMap(t, request)["not_dispatched"]; present {
		t.Fatal("ordinary navigation must omit not_dispatched for older peers")
	}
	request.NotDispatched = true
	response := InstitutionalNavigatedResponsePayload{
		RequestID: request.RequestID, Outcome: "unused", ClaimID: request.ClaimID, BindingID: request.BindingID,
	}
	for typ, payload := range map[string]any{
		MsgInstitutionalNavigatedRequest:  &request,
		MsgInstitutionalNavigatedResponse: &response,
	} {
		raw := institutionalFrame(t, typ, job, payload)
		msg, err := DecodeBrowserMessage(raw)
		if err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
		if !reflect.DeepEqual(msg.Payload, payload) {
			t.Fatalf("%s decoded as %#v, want %#v", typ, msg.Payload, payload)
		}
		if _, err := DecodeBrowserMessageWithLegacyInstitutionalNavigation(raw); err == nil {
			t.Fatalf("legacy decoder accepted %s for an unused permit", typ)
		}
	}

	req := protocolPayloadMap(t, request)
	for _, value := range []any{false, nil, "true", 1} {
		req["not_dispatched"] = value
		expectFrameRejected(t, institutionalFrame(t, MsgInstitutionalNavigatedRequest, job, req), fmt.Sprintf("not_dispatched=%#v", value))
	}
	req["not_dispatched"] = true
	for _, bad := range []map[string]any{
		withFields(req, "effect_ordinal", nil),
		withFields(req, "institutional_request_id", nil),
		withFields(req, "route_issuance_ordinal", 0),
		withFields(req, "not_dispatched", nil, "NOT_DISPATCHED", true),
	} {
		expectFrameRejected(t, institutionalFrame(t, MsgInstitutionalNavigatedRequest, job, bad), fmt.Sprint(bad))
	}

	resp := protocolPayloadMap(t, response)
	for _, bad := range []map[string]any{
		withFields(resp, "claim_id", nil),
		withFields(resp, "binding_id", nil),
		withFields(resp, "detail", ""),
		withFields(resp, "detail", "not a failure"),
		withFields(resp, "outcome", "stale"),
	} {
		expectFrameRejected(t, institutionalFrame(t, MsgInstitutionalNavigatedResponse, job, bad), fmt.Sprint(bad))
	}
}

func TestInstitutionalNavigatedLegacyDecoderIsExplicitAndPaired(t *testing.T) {
	env := map[string]any{
		"protocol": BrowserProtocolVersion,
		"type":     MsgInstitutionalNavigatedRequest,
		"msg_id":   "msg_inst_legacy",
		"seq":      1,
		"job_id":   "job_inst_legacy",
		"payload": map[string]any{
			"request_id":             "req_inst_legacy",
			"claim_id":               "claim_inst_legacy",
			"binding_id":             "bind_inst_legacy",
			"route_issuance_ordinal": 2,
			"tab_id":                 7,
		},
	}
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeBrowserMessage(raw); err == nil {
		t.Fatal("legacy navigation accepted by strict current-v1 decoder")
	}
	if _, err := DecodeBrowserMessageWithLegacyInstitutionalNavigation(raw); err != nil {
		t.Fatalf("legacy cleanup decoder rejected old shape: %v", err)
	}
	for field, value := range map[string]any{"effect_ordinal": 1, "institutional_request_id": "inst_req_legacy", "not_dispatched": true} {
		payload := env["payload"].(map[string]any)
		payload[field] = value
		mutated, marshalErr := json.Marshal(env)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if _, decodeErr := DecodeBrowserMessageWithLegacyInstitutionalNavigation(mutated); decodeErr == nil {
			t.Fatalf("legacy decoder accepted one-sided new field %q", field)
		}
		delete(payload, field)
	}
	payload := env["payload"].(map[string]any)
	payload["effect_ordinal"] = 1
	payload["institutional_request_id"] = "inst_req_legacy"
	currentShaped, marshalErr := json.Marshal(env)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	if _, decodeErr := DecodeBrowserMessageWithLegacyInstitutionalNavigation(currentShaped); decodeErr == nil {
		t.Fatal("legacy cleanup decoder accepted current-shaped navigation")
	}
}

// expectDecodeError asserts that raw is rejected for the named reason, so a
// negative case cannot pass because an unrelated required field is missing.
func expectDecodeError(t *testing.T, raw []byte, want string) {
	t.Helper()
	_, err := DecodeBrowserMessage(raw)
	if err == nil {
		t.Fatalf("frame accepted; want error containing %q", want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v; want it to contain %q", err, want)
	}
}

// institutionalFrame builds a browser frame; jobID "" omits job_id.
func institutionalFrame(t *testing.T, typ, jobID string, payload any) []byte {
	t.Helper()
	env := map[string]any{"protocol": BrowserProtocolVersion, "type": typ, "msg_id": "msg_inst_004", "seq": 4, "payload": payload}
	if jobID != "" {
		env["job_id"] = jobID
	}
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// withFields returns a copy of base with each key set, or removed when the
// value is nil.
func withFields(base map[string]any, kv ...any) map[string]any {
	out := make(map[string]any, len(base))
	for k, v := range base {
		out[k] = v
	}
	for i := 0; i < len(kv); i += 2 {
		if kv[i+1] == nil {
			delete(out, kv[i].(string))
		} else {
			out[kv[i].(string)] = kv[i+1]
		}
	}
	return out
}

func TestInstitutionalMaterializationBoundsAndScope(t *testing.T) {
	claim := map[string]any{"request_id": "req_inst_004", "candidate_id": "cand_001", "materialization_kind": "browser_tab"}
	bind := map[string]any{"request_id": "req_inst_006", "claim_id": "claim_001", "binding_id": "bind_001", "tab_id": MaxBrowserInteger}
	navigated := map[string]any{
		"request_id": "req_inst_009", "claim_id": "claim_001", "binding_id": "bind_001",
		"route_issuance_ordinal": 1, "effect_ordinal": 1, "institutional_request_id": "inst_req_001", "tab_id": 0,
	}
	bindings := func(n int) []any {
		out := make([]any, n)
		for i := range out {
			out[i] = map[string]any{"binding_id": fmt.Sprintf("bind_%04d", i), "tab_id": i}
		}
		return out
	}
	reconcile := map[string]any{"request_id": "req_inst_005", "bindings": bindings(32)}

	// Every base is accepted, so each rejection below is caused by its one mutation.
	for name, raw := range map[string][]byte{
		"claim":     institutionalFrame(t, MsgInstitutionalClaimRequest, "job_inst_001", claim),
		"bind":      institutionalFrame(t, MsgInstitutionalBindRequest, "job_inst_001", bind),
		"navigated": institutionalFrame(t, MsgInstitutionalNavigatedRequest, "job_inst_001", navigated),
		"reconcile": institutionalFrame(t, MsgInstitutionalReconcileRequest, "", reconcile),
	} {
		if _, err := DecodeBrowserMessage(raw); err != nil {
			t.Fatalf("valid %s base rejected: %v", name, err)
		}
	}

	cases := []struct {
		name string
		raw  []byte
		want string
	}{
		{"job-scoped request without job_id", institutionalFrame(t, MsgInstitutionalClaimRequest, "", claim), "requires a valid job_id"},
		{"oversized reconcile bindings", institutionalFrame(t, MsgInstitutionalReconcileRequest, "", withFields(reconcile, "bindings", bindings(33))), "bindings capped at 32"},
		{"oversized tab id", institutionalFrame(t, MsgInstitutionalBindRequest, "job_inst_001", withFields(bind, "tab_id", MaxBrowserInteger+1)), "institutional_bind_request.tab_id must be in range"},
		{"negative tab id", institutionalFrame(t, MsgInstitutionalBindRequest, "job_inst_001", withFields(bind, "tab_id", -1)), "institutional_bind_request.tab_id must be in range"},
		{"negative navigated tab id", institutionalFrame(t, MsgInstitutionalNavigatedRequest, "job_inst_001", withFields(navigated, "tab_id", -1)), "institutional_navigated_request.tab_id must be in range"},
		{"negative reconcile tab id", institutionalFrame(t, MsgInstitutionalReconcileRequest, "", withFields(reconcile, "bindings", []any{map[string]any{"binding_id": "bind_001", "tab_id": -1}})), "institutional_reconcile_request.tab_id must be in range"},
		{"session-scoped reconcile with job_id", institutionalFrame(t, MsgInstitutionalReconcileRequest, "job_inst_001", reconcile), "must not carry job_id"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expectDecodeError(t, tc.raw, tc.want)
		})
	}
}

func TestInstitutionalMaterializationClosedOutcomesAndOpaqueIDs(t *testing.T) {
	t.Run("cross-family outcomes are rejected", func(t *testing.T) {
		cases := []struct {
			name, typ, what, jobID, outcome string
		}{
			{"claim rejects issued", MsgInstitutionalClaimResponse, "institutional_claim_response", "job_inst_001", "issued"},
			{"bind rejects claimed", MsgInstitutionalBindResponse, "institutional_bind_response", "job_inst_001", "claimed"},
			{"route rejects acknowledged", MsgInstitutionalRouteResponse, "institutional_route_response", "job_inst_001", "acknowledged"},
			{"navigated rejects bound", MsgInstitutionalNavigatedResponse, "institutional_navigated_response", "job_inst_001", "bound"},
			{"reconcile rejects busy", MsgInstitutionalReconcileResponse, "institutional_reconcile_response", "", "busy"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				// "error" is legal for every family, so the same frame with
				// only the outcome changed is the accepted control.
				payload := map[string]any{"request_id": "req_inst_011", "outcome": "error"}
				if _, err := DecodeBrowserMessage(institutionalFrame(t, tc.typ, tc.jobID, payload)); err != nil {
					t.Fatalf("control outcome rejected: %v", err)
				}
				expectDecodeError(t, institutionalFrame(t, tc.typ, tc.jobID, withFields(payload, "outcome", tc.outcome)),
					fmt.Sprintf("invalid %s.outcome %q", tc.what, tc.outcome))
			})
		}
	})

	t.Run("opaque IDs require at least eight characters", func(t *testing.T) {
		claim := map[string]any{"request_id": "req_inst_012", "candidate_id": "cand_001", "materialization_kind": "browser_tab"}
		bind := map[string]any{"request_id": "req_inst_013", "claim_id": "claim_001", "binding_id": "binding_01", "tab_id": 1}
		for name, raw := range map[string][]byte{
			"claim": institutionalFrame(t, MsgInstitutionalClaimRequest, "job_inst_001", claim),
			"bind":  institutionalFrame(t, MsgInstitutionalBindRequest, "job_inst_001", bind),
		} {
			if _, err := DecodeBrowserMessage(raw); err != nil {
				t.Fatalf("valid %s base rejected: %v", name, err)
			}
		}
		expectDecodeError(t, institutionalFrame(t, MsgInstitutionalClaimRequest, "job_inst_001", withFields(claim, "candidate_id", "short")),
			"institutional_claim_request.candidate_id must be a bounded opaque ID")
		expectDecodeError(t, institutionalFrame(t, MsgInstitutionalBindRequest, "job_inst_001", withFields(bind, "claim_id", "short")),
			"institutional_bind_request.claim_id must be a bounded opaque ID")
	})

	t.Run("success outcomes forbid detail", func(t *testing.T) {
		successes := []struct {
			name, typ, jobID string
			payload          map[string]any
		}{
			{"claim", MsgInstitutionalClaimResponse, "job_inst_001", map[string]any{
				"request_id": "req_inst_014", "outcome": "claimed", "candidate_id": "cand_001", "claim_id": "claim_001",
				"binding_id": "bind_001", "browser_holder_generation": 0, "lease_until": "2026-08-11T12:00:00Z",
			}},
			{"bind", MsgInstitutionalBindResponse, "job_inst_001", map[string]any{
				"request_id": "req_inst_015", "outcome": "bound", "claim_id": "claim_001", "binding_id": "bind_001",
			}},
			{"route", MsgInstitutionalRouteResponse, "job_inst_001", map[string]any{
				"request_id": "req_inst_016", "outcome": "issued", "claim_id": "claim_001", "binding_id": "bind_001",
				"route_issuance_ordinal": 1, "effect_ordinal": 1, "institutional_request_id": "inst_req_001",
				"url": "https://resolver.example/route",
			}},
			{"navigated", MsgInstitutionalNavigatedResponse, "job_inst_001", map[string]any{
				"request_id": "req_inst_017", "outcome": "acknowledged", "claim_id": "claim_001", "binding_id": "bind_001",
			}},
			{"reconcile", MsgInstitutionalReconcileResponse, "", map[string]any{
				"request_id": "req_inst_018", "outcome": "reconciled",
				"claims": []any{map[string]any{"claim_id": "claim_001", "binding_id": "bind_001", "candidate_id": "cand_001", "phase": "bound", "tab_id": 7}},
			}},
		}
		for _, tc := range successes {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := DecodeBrowserMessage(institutionalFrame(t, tc.typ, tc.jobID, tc.payload)); err != nil {
					t.Fatalf("%s success without detail rejected: %v", tc.name, err)
				}
				expectDecodeError(t, institutionalFrame(t, tc.typ, tc.jobID, withFields(tc.payload, "detail", "forbidden")),
					"must not carry detail")
			})
		}
	})
}

func TestInstitutionalReconcileResponseDecodesClaimsAndBounds(t *testing.T) {
	claim := func(i int) map[string]any {
		return map[string]any{
			"claim_id": fmt.Sprintf("claim_%04d", i), "binding_id": fmt.Sprintf("bind_%04d", i),
			"candidate_id": fmt.Sprintf("cand_%04d", i), "phase": "navigated", "tab_id": i,
		}
	}
	claims := func(n int) []any {
		out := make([]any, n)
		for i := range out {
			out[i] = claim(i)
		}
		return out
	}
	reconciled := map[string]any{"request_id": "req_inst_020", "outcome": "reconciled", "claims": claims(32)}
	frame := func(payload map[string]any) []byte {
		return institutionalFrame(t, MsgInstitutionalReconcileResponse, "", payload)
	}

	msg, err := DecodeBrowserMessage(frame(reconciled))
	if err != nil {
		t.Fatalf("32-claim reconciled response rejected: %v", err)
	}
	got, ok := msg.Payload.(*InstitutionalReconcileResponsePayload)
	if !ok || got.RequestID != "req_inst_020" || got.Outcome != "reconciled" || len(got.Claims) != 32 {
		t.Fatalf("decoded payload = %#v", msg.Payload)
	}
	last := got.Claims[31]
	if last.ClaimID != "claim_0031" || last.BindingID != "bind_0031" || last.CandidateID != "cand_0031" ||
		last.Phase != "navigated" || last.TabID == nil || *last.TabID != 31 {
		t.Fatalf("decoded claim = %#v", last)
	}
	tabless := withFields(claim(0), "tab_id", nil, "phase", "claimed")
	msg, err = DecodeBrowserMessage(frame(withFields(reconciled, "claims", []any{tabless})))
	if err != nil {
		t.Fatalf("claim without tab_id rejected: %v", err)
	}
	if c := msg.Payload.(*InstitutionalReconcileResponsePayload).Claims[0]; c.TabID != nil || c.Phase != "claimed" {
		t.Fatalf("decoded tab-less claim = %#v", c)
	}
	for _, outcome := range []string{"feature_disabled", "error"} {
		msg, err := DecodeBrowserMessage(frame(map[string]any{"request_id": "req_inst_021", "outcome": outcome, "detail": "not now"}))
		if err != nil {
			t.Fatalf("%s response rejected: %v", outcome, err)
		}
		if p := msg.Payload.(*InstitutionalReconcileResponsePayload); p.Outcome != outcome || p.Detail != "not now" || p.Claims != nil {
			t.Fatalf("decoded %s payload = %#v", outcome, p)
		}
	}

	cases := []struct {
		name    string
		payload map[string]any
		want    string
	}{
		{"33 claims", withFields(reconciled, "claims", claims(33)), "claims capped at 32"},
		{"unknown phase", withFields(reconciled, "claims", []any{withFields(claim(0), "phase", "opened")}), `invalid institutional_reconcile_response.phase "opened"`},
		{"negative tab id", withFields(reconciled, "claims", []any{withFields(claim(0), "tab_id", -1)}), "institutional_reconcile_response.tab_id must be in range"},
		{"oversized tab id", withFields(reconciled, "claims", []any{withFields(claim(0), "tab_id", MaxBrowserInteger+1)}), "institutional_reconcile_response.tab_id must be in range"},
		{"short claim id", withFields(reconciled, "claims", []any{withFields(claim(0), "claim_id", "short")}), "institutional_reconcile_response.claim_id must be a bounded opaque ID"},
		{"claims on error", withFields(reconciled, "outcome", "error", "claims", claims(1)), "institutional_reconcile_response.error forbids claims"},
		{"claims on feature_disabled", withFields(reconciled, "outcome", "feature_disabled", "claims", claims(1)), "institutional_reconcile_response.feature_disabled forbids claims"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expectDecodeError(t, frame(tc.payload), tc.want)
		})
	}
}

func TestInstitutionalCandidateOfferRoundTripScopeAndBounds(t *testing.T) {
	// frame omits job_id when jobID is "", so the missing-scope case tests an
	// absent job_id rather than an explicit empty one.
	frame := func(jobID string, payload map[string]any) []byte {
		t.Helper()
		return institutionalFrame(t, MsgInstitutionalCandidateOffer, jobID, payload)
	}
	valid := map[string]any{
		"candidate_id":         "candidate-001",
		"materialization_kind": "browser_tab",
		"expires_at":           "2026-08-11T12:00:00Z",
		"provider_hosts":       []string{"resolver.example"},
		"expected":             map[string]any{"doi": "10.1234/example", "title": "Example work"},
		"access_mode":          "delegated",
		"login_entity_id":      "https://idp.example/entity",
		"proquest_account_id":  "12345",
		"requires_auth":        true,
		"drive_attempt_id":     "attempt-001",
		"drive_ordinal":        int64(0),
		"drive_strategy":       "generic",
		"drive_revision":       "rev-1",
	}
	msg, err := DecodeBrowserMessage(frame("job-inst-001", valid))
	if err != nil {
		t.Fatalf("valid candidate offer rejected: %v", err)
	}
	payload, ok := msg.Payload.(*InstitutionalCandidateOfferPayload)
	if !ok || payload.CandidateID != "candidate-001" || payload.MaterializationKind != "browser_tab" ||
		payload.ExpiresAt != "2026-08-11T12:00:00Z" {
		t.Fatalf("decoded payload = %#v", msg.Payload)
	}
	roundTrip, err := json.Marshal(map[string]any{
		"protocol": BrowserProtocolVersion, "type": MsgInstitutionalCandidateOffer,
		"msg_id": "candidate-offer-002", "seq": 2, "job_id": "job-inst-001", "payload": payload,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeBrowserMessage(roundTrip); err != nil {
		t.Fatalf("round-trip rejected: %v", err)
	}

	// Each negative case mutates exactly one field of the accepted offer above,
	// so it reaches the check it names instead of failing on a missing
	// required field such as provider_hosts.
	cases := []struct {
		name  string
		jobID string
		raw   map[string]any
		want  string
	}{
		{"missing job scope", "", valid, "requires a valid job_id"},
		{"missing provider_hosts", "job-inst-001", withFields(valid, "provider_hosts", nil), `field "provider_hosts" is required`},
		{"unknown URL field", "job-inst-001", withFields(valid, "url", "https://resolver.example"), `unknown field "url"`},
		{"invalid kind", "job-inst-001", withFields(valid, "materialization_kind", "direct_download"), "institutional_candidate_offer.materialization_kind"},
		{"invalid expiry", "job-inst-001", withFields(valid, "expires_at", "not-a-time"), "institutional_candidate_offer.expires_at must be RFC3339"},
		{"short candidate ID", "job-inst-001", withFields(valid, "candidate_id", "short"), "institutional_candidate_offer.candidate_id must be a bounded opaque ID"},
		{"long candidate ID", "job-inst-001", withFields(valid, "candidate_id", strings.Repeat("x", 129)), "institutional_candidate_offer.candidate_id must be a bounded opaque ID"},
		{"frame size cap", "job-inst-001", withFields(valid, "extra", strings.Repeat("x", MaxBrowserMessageBytes)), "exceeds cap"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expectDecodeError(t, frame(tc.jobID, tc.raw), tc.want)
		})
	}
	if _, err := DecodeBrowserMessage(frame("job-inst-001", withFields(valid, "candidate_id", strings.Repeat("x", 128)))); err != nil {
		t.Fatalf("128-char candidate ID rejected: %v", err)
	}
}
func TestEffectPermitReconcilePayloadsRoundTripAndValidation(t *testing.T) {
	ordinal := int64(4)
	effectOrdinal := int64(1)
	tabID := int64(7)
	tests := []struct {
		name    string
		kind    string
		payload EffectPermitReconcileRequestPayload
	}{
		{"generic drive", "generic_drive", EffectPermitReconcileRequestPayload{
			RequestID: "request-001", PermitID: "permit-001", EffectKind: "generic_drive",
			DriveAttemptID: "attempt-001", Ordinal: &ordinal, Strategy: "download", Revision: "rev-001",
		}},
		{"direct get", "direct_get", EffectPermitReconcileRequestPayload{
			RequestID: "request-002", PermitID: "permit-002", EffectKind: "direct_get",
			DriveAttemptID: "attempt-002", Ordinal: &ordinal, Strategy: "direct_get", Revision: "rev-002",
		}},
		{"pdf grab", "pdf_grab", EffectPermitReconcileRequestPayload{
			RequestID: "request-003", PermitID: "permit-003", EffectKind: "pdf_grab", GrabID: "grab-001",
		}},
		{"terms", "terms", EffectPermitReconcileRequestPayload{
			RequestID: "request-004", PermitID: "permit-004", EffectKind: "terms", TermsOccurrenceID: "terms-001",
		}},
		{"institutional", "institutional", EffectPermitReconcileRequestPayload{
			RequestID: "request-005", PermitID: "permit-005", EffectKind: "institutional",
			ClaimID: "claim-001", BindingID: "binding-001", EffectOrdinal: &effectOrdinal,
			InstitutionalRequestID: "institutional-001", TabID: &tabID,
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			frame := effectPermitTestFrame(t, MsgEffectPermitReconcileRequest, tt.payload)
			wantJobID := "job-effect-1"
			if tt.kind == "pdf_grab" {
				frame = protocolTestFrame(t, MsgEffectPermitReconcileRequest, tt.payload)
				wantJobID = ""
			}
			got, err := DecodeBrowserMessage(frame)
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if got.JobID != wantJobID {
				t.Fatalf("job id = %q, want %q", got.JobID, wantJobID)
			}
			if !reflect.DeepEqual(got.Payload, &tt.payload) {
				t.Fatalf("payload mismatch:\n got %#v\nwant %#v", got.Payload, &tt.payload)
			}
		})
	}
	response := EffectPermitReconcileResponsePayload{
		RequestID: "request-006", PermitID: "permit-006", Outcome: "recorded",
		Dispatched: true, DownloadPresent: false, Acknowledged: true, TabPresent: true,
	}
	got, err := DecodeBrowserMessage(effectPermitTestFrame(t, MsgEffectPermitReconcileResponse, response))
	if err != nil {
		t.Fatalf("response decode: %v", err)
	}
	if !reflect.DeepEqual(got.Payload, &response) {
		t.Fatalf("response mismatch:\n got %#v\nwant %#v", got.Payload, &response)
	}

}
func TestEffectPermitReconcileJoblessPDFScope(t *testing.T) {
	pdf := map[string]any{
		"request_id": "request-pdf-001", "permit_id": "permit-pdf-001",
		"effect_kind": "pdf_grab", "grab_id": "grab-pdf-001",
	}
	msg, err := DecodeBrowserMessage(protocolTestFrame(t, MsgEffectPermitReconcileRequest, pdf))
	if err != nil {
		t.Fatalf("jobless pdf request rejected: %v", err)
	}
	if msg.JobID != "" {
		t.Fatalf("jobless pdf request job_id = %q", msg.JobID)
	}
	if _, err := DecodeBrowserMessage(effectPermitTestFrame(t, MsgEffectPermitReconcileRequest, pdf)); err == nil {
		t.Fatal("job-scoped pdf request was accepted")
	}
	generic := map[string]any{
		"request_id": "request-generic-001", "permit_id": "permit-generic-001",
		"effect_kind": "generic_drive", "drive_attempt_id": "attempt-generic-001",
		"ordinal": 0, "strategy": "fallback", "revision": "rev-1",
	}
	if _, err := DecodeBrowserMessage(protocolTestFrame(t, MsgEffectPermitReconcileRequest, generic)); err == nil {
		t.Fatal("jobless generic request was accepted")
	}
	response := map[string]any{
		"request_id": "request-pdf-002", "permit_id": "permit-pdf-001",
		"outcome": "recorded", "dispatched": false, "download_present": false,
		"acknowledged": false, "tab_present": false,
	}
	if _, err := DecodeBrowserMessage(protocolTestFrame(t, MsgEffectPermitReconcileResponse, response)); err != nil {
		t.Fatalf("jobless response rejected: %v", err)
	}
}

func TestEffectPermitReconcileRejectsUnknownNullAndForbiddenFields(t *testing.T) {
	base := map[string]any{
		"request_id": "request-001", "permit_id": "permit-001", "effect_kind": "generic_drive",
		"drive_attempt_id": "attempt-001", "ordinal": 1, "strategy": "download", "revision": "rev-001",
	}
	expectProtocolReject(t, MsgEffectPermitReconcileRequest, func() map[string]any {
		p := mapsClone(base)
		p["unexpected"] = true
		return p
	}())
	expectProtocolReject(t, MsgEffectPermitReconcileRequest, func() map[string]any {
		p := mapsClone(base)
		p["revision"] = nil
		return p
	}())
	expectProtocolReject(t, MsgEffectPermitReconcileResponse, map[string]any{
		"request_id": "request-004", "permit_id": "permit-004", "outcome": "recorded",
		"dispatched": false, "download_present": false, "acknowledged": false, "tab_present": false,
		"unexpected": true,
	})
	expectProtocolReject(t, MsgEffectPermitReconcileResponse, map[string]any{
		"request_id": "request-005", "permit_id": "permit-005", "outcome": "recorded",
		"dispatched": false, "download_present": false, "acknowledged": false, "tab_present": false,
		"detail": "provider returned /tmp/private.pdf",
	})
	expectProtocolReject(t, MsgEffectPermitReconcileRequest, map[string]any{
		"request_id": "request-006", "permit_id": "permit-006", "effect_kind": "institutional",
		"claim_id": "claim-006", "binding_id": "binding-006", "effect_ordinal": 0,
		"institutional_request_id": "institutional-006",
	})
	for _, tc := range []struct {
		kind  string
		field string
		value any
	}{
		{"generic_drive", "grab_id", "grab-001"},
		{"direct_get", "terms_occurrence_id", "terms-001"},
		{"pdf_grab", "ordinal", 1},
		{"terms", "tab_id", 1},
		{"institutional", "drive_attempt_id", "attempt-001"},
	} {
		t.Run(tc.kind+"/"+tc.field, func(t *testing.T) {
			p := map[string]any{"request_id": "request-002", "permit_id": "permit-002", "effect_kind": tc.kind}
			switch tc.kind {
			case "generic_drive", "direct_get":
				p["drive_attempt_id"], p["ordinal"], p["strategy"], p["revision"] = "attempt-002", 1, "download", "rev-002"
				if tc.kind == "direct_get" {
					p["strategy"] = "direct_get"
				}
			case "pdf_grab":
				p["grab_id"] = "grab-002"
			case "terms":
				p["terms_occurrence_id"] = "terms-002"
			case "institutional":
				p["claim_id"], p["binding_id"], p["effect_ordinal"], p["institutional_request_id"] = "claim-002", "binding-002", 1, "institutional-002"
			}
			p[tc.field] = tc.value
			expectProtocolReject(t, MsgEffectPermitReconcileRequest, p)
		})
	}
	for _, outcome := range []string{"applied", "started", "", "unknown"} {
		t.Run("invalid response outcome "+outcome, func(t *testing.T) {
			expectProtocolReject(t, MsgEffectPermitReconcileResponse, map[string]any{
				"request_id": "request-003", "permit_id": "permit-003", "outcome": outcome,
				"dispatched": false, "download_present": false, "acknowledged": false, "tab_present": false,
			})
		})
	}
}

func TestEffectPermitReconcileGrabIDIsCorrelationID(t *testing.T) {
	valid := strings.Repeat("a", 64)
	invalid := strings.Repeat("a", 65)
	if _, err := DecodeBrowserMessage(protocolTestFrame(t, MsgEffectPermitReconcileRequest, map[string]any{
		"request_id": "request-001", "permit_id": "permit-001", "effect_kind": "pdf_grab", "grab_id": valid,
	})); err != nil {
		t.Fatalf("64-char grab_id rejected: %v", err)
	}
	expectProtocolReject(t, MsgEffectPermitReconcileRequest, map[string]any{
		"request_id": "request-001", "permit_id": "permit-001", "effect_kind": "pdf_grab", "grab_id": invalid,
	})
}

func TestProviderDriveEpochStartUnsupportedRemainsAccepted(t *testing.T) {
	msg, err := DecodeBrowserMessage(effectPermitTestFrame(t, MsgProviderDriveEpochStartResult, map[string]any{
		"request_id": "request-unsupported", "drive_attempt_id": "attempt-unsupported",
		"ordinal": 1, "strategy": "download", "revision": "rev-unsupported", "outcome": "unsupported",
	}))
	if err != nil {
		t.Fatalf("unsupported start result rejected: %v", err)
	}
	p, ok := msg.Payload.(*ProviderDriveEpochStartResultPayload)
	if !ok || p.Outcome != "unsupported" {
		t.Fatalf("unexpected payload %#v", msg.Payload)
	}
}

func mapsClone(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func protocolTestFrame(t *testing.T, typ string, payload any) []byte {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"protocol": BrowserProtocolVersion,
		"type":     typ,
		"msg_id":   "msg-new-wire-0001",
		"seq":      1,
		"payload":  payload,
	})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func protocolPayloadMap(t *testing.T, payload any) map[string]any {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func protocolFrameMap(t *testing.T, typ string, payload map[string]any) []byte {
	t.Helper()
	return protocolTestFrame(t, typ, payload)
}

func effectPermitTestFrame(t *testing.T, typ string, payload any) []byte {
	t.Helper()
	var frame map[string]any
	if err := json.Unmarshal(protocolTestFrame(t, typ, payload), &frame); err != nil {
		t.Fatal(err)
	}
	frame["job_id"] = "job-effect-1"
	data, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func expectProtocolReject(t *testing.T, typ string, payload any) {
	t.Helper()
	frame := protocolTestFrame(t, typ, payload)
	if typ == MsgEffectPermitReconcileRequest || typ == MsgEffectPermitReconcileResponse {
		frame = effectPermitTestFrame(t, typ, payload)
	}
	if _, err := DecodeBrowserMessage(frame); err == nil {
		t.Fatalf("%s payload was accepted: %#v", typ, payload)
	}
}

// jobScopedFrame stamps the job_id a job-scoped message type requires, so a
// payload assertion cannot pass for the wrong reason (a missing job_id is
// rejected before any payload rule runs).
func jobScopedFrame(t *testing.T, typ string, payload any, jobID string) []byte {
	t.Helper()
	var frame map[string]any
	if err := json.Unmarshal(protocolTestFrame(t, typ, payload), &frame); err != nil {
		t.Fatal(err)
	}
	frame["job_id"] = jobID
	data, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func expectFrameAccepted(t *testing.T, frame []byte, what string) {
	t.Helper()
	if _, err := DecodeBrowserMessage(frame); err != nil {
		t.Fatalf("%s was rejected: %v", what, err)
	}
}

func expectFrameRejected(t *testing.T, frame []byte, what string) {
	t.Helper()
	if _, err := DecodeBrowserMessage(frame); err == nil {
		t.Fatalf("%s was accepted", what)
	}
}

func int64Ptr(v int64) *int64 { return &v }
func boolPtr(v bool) *bool    { return &v }

func fullWorkPulsePayload() *WorkPulseResponsePayload {
	return &WorkPulseResponsePayload{
		RequestID:          "request-0001",
		Schema:             1,
		GeneratedAt:        "2026-01-01T00:00:00Z",
		NonterminalTotal:   int64Ptr(10),
		ProjectionComplete: boolPtr(true),
		InFlight:           int64Ptr(2),
		Scheduled:          int64Ptr(2),
		WaitingRequired:    int64Ptr(2),
		Continuing:         int64Ptr(2),
		Stalled:            int64Ptr(2),
		EffectCapacity:     &WorkPulseCapacity{Busy: 1, Limit: 2, Waiting: 3},
		EffectPermits:      []WorkPulseEffectPermit{{PermitID: "permit-0001", Status: "held", Since: "2026-01-01T00:00:00Z"}},
		HumanSurfaceCapacity: &WorkPulseHumanSurfaceCapacity{
			Busy: 1, Limit: 2, WaitingClaims: 3,
		},
		LastForwardAt:          "2026-01-01T00:00:00Z",
		LastFinishedAt:         "2025-12-31T23:00:00Z",
		StallEpisodes:          []WorkPulseStallEpisode{{EpisodeKey: "episode-0001", CauseKind: "execution_lease_overdue", PublicLabel: "Lease overdue", Since: "2026-01-01T00:00:00Z", Count: 2}},
		StallEpisodesTruncated: boolPtr(false),
		NextAction:             &WorkPulseNextAction{At: "2026-01-01T01:00:00Z", Kind: "retry", Source: "openalex", Count: int64Ptr(2)},
		Gates:                  []WorkPulseGate{{Kind: "source_budget", Source: "openalex", Until: "2026-01-01T02:00:00Z", Count: 2}},
		GatesTruncated:         boolPtr(false),
		LatestBatch: &WorkPulseLatestBatch{
			BatchID: "batch-0001", Label: "January batch", StartedAt: "2026-01-01T00:00:00Z",
			SettledAt: "2026-01-01T03:00:00Z", Membership: "complete", ProjectionComplete: boolPtr(true),
			Total: int64Ptr(15), Settled: int64Ptr(5), NonterminalTotal: int64Ptr(10),
			InFlight: int64Ptr(2), Scheduled: int64Ptr(2), Continuing: int64Ptr(2),
			WaitingRequired: int64Ptr(2), Stalled: int64Ptr(2), Unavailable: int64Ptr(1),
		},
	}
}

func fullActivityPageResponse() *ActivityPageResponsePayload {
	return &ActivityPageResponsePayload{
		RequestID: "request-0001", GeneratedAt: "2026-01-01T00:00:00Z",
		Entries: []ActivityEntryPayload{{Seq: 1, At: "2026-01-01T00:00:00Z", JobID: "job-000001", Kind: "watch.alert", Text: "new work", Title: "A title"}},
		HasMore: true, Cursor: "2", LatestSeq: 2, NewCountSince: int64Ptr(1),
	}
}

func fullV2SubmitRequest() *PageBulkSubmitV2RequestPayload {
	return &PageBulkSubmitV2RequestPayload{
		RequestID: "request-0001", ScanID: "scan-0001", CohortID: "cohort-0001",
		Source:      PageBulkSubmitSource{Kind: "browser_page", Origin: "https://scholar.example.edu", Detector: "generic-identifiers/1"},
		CohortTotal: 1, ChunkIndex: 0, FinalChunk: true, CanonicalKeys: []string{"work-key-1"},
	}
}

func fullV2SubmitResult() *PageBulkSubmitV2ResultPayload {
	return &PageBulkSubmitV2ResultPayload{
		RequestID: "request-0001", ScanID: "scan-0001", CohortID: "cohort-0001",
		ChunkIndex: 0, FinalChunk: true, BatchID: "batch-0001", Membership: "complete",
		CohortTotal: int64Ptr(1), PersistedMembers: 1, Submitted: 1, Joined: 0, AlreadyOwned: 0, Invalid: 0,
	}
}

func fullCountsV3() *TriageCounts {
	return &TriageCounts{
		PendingTotal: 1, TurnsRequired: int64Ptr(1), TurnsWorking: int64Ptr(0),
		FamilyBreakdownComplete: boolPtr(true),
		FamilyRuns:              []TriageFamilyRun{{RunKey: "run-0001", FirstRank: 0, RouteClass: "manual_download", ActionKind: "manual_download", NextActor: "researcher", GuidanceVariant: "manual_download", OperationVariant: "dismiss_only", Count: 1}},
		RequiredTurnsComplete:   boolPtr(true),
		RequiredTurns:           []TriageRequiredTurn{{ItemID: "item-0001", ItemKind: "human_action", ActionID: int64Ptr(1), JobID: "job-000001", RouteClass: "manual_download", DependentJobs: 0}},
		WatchHits:               0, Actions: 1, ActionsRequiresAuth: int64Ptr(0), Retractions: 0, JobsWorking: 0, JobsNeedsReview: 0, FailureGroups7d: 0,
	}
}

func fullSnapshotV5() *TriageSnapshotResponsePayload {
	counts := *fullCountsV3()
	counts.ActionsRequiresAuth = nil
	return &TriageSnapshotResponsePayload{
		RequestID: "request-0001", Schema: 5, GeneratedAt: "2026-01-01T00:00:00Z",
		Counts: counts,
		Items: []TriageSnapshotItem{{
			Kind: "human_action", ID: "item-0001", Rank: 0, Title: "Download",
			Facts: []TriageFact{}, Links: []TriageLink{}, Ops: []string{"dismiss"}, Attention: "required",
			ActionID: 1, JobID: "job-000001", ActionKind: "manual_download", JobState: "waiting", Revision: 1,
			RequiresAuth: boolPtr(false), BlockedBy: "login", RouteClass: "manual_download", AuthRequirement: "false",
			RunKey: "run-0001", NextActor: "researcher", GuidanceVariant: "manual_download", OperationVariant: "dismiss_only",
		}},
		HasMore: false, UnsupportedItemsCount: 0,
	}
}

func TestNewBrowserFramesRoundTripAllFields(t *testing.T) {
	cases := []struct {
		name string
		typ  string
		in   any
	}{
		{"surface_presence", MsgSurfacePresence, &SurfacePresencePayload{RequestID: "request-0001", InstanceID: "instance-0001", Surface: "popup", Focused: true, At: "2026-01-01T00:00:00Z"}},
		{"surface_presence_ack", MsgSurfacePresenceAck, &SurfacePresenceAckPayload{RequestID: "request-0001", Accepted: true}},
		{"work_pulse_request", MsgWorkPulseRequest, &WorkPulseRequestPayload{RequestID: "request-0001", SchemaVersions: []int64{1}}},
		{"work_pulse_response", MsgWorkPulseResponse, fullWorkPulsePayload()},
		{"activity_page_request", MsgActivityPageRequest, &ActivityPageRequestPayload{RequestID: "request-0001", Limit: 50, BeforeSeq: "42", SeenThroughSeq: "41"}},
		{"activity_page_response", MsgActivityPageResponse, fullActivityPageResponse()},
		{"page_bulk_submit_v2_request", MsgPageBulkSubmitV2Request, fullV2SubmitRequest()},
		{"page_bulk_submit_v2_result", MsgPageBulkSubmitV2Result, fullV2SubmitResult()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg, err := DecodeBrowserMessage(protocolTestFrame(t, tc.typ, tc.in))
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if !reflect.DeepEqual(msg.Payload, tc.in) {
				t.Fatalf("payload round-trip = %#v, want %#v", msg.Payload, tc.in)
			}
		})
	}
}

func TestNewBrowserFramesRejectUnknownAndNullFields(t *testing.T) {
	cases := []struct {
		name string
		typ  string
		base any
		key  string
	}{
		{"presence", MsgSurfacePresence, &SurfacePresencePayload{RequestID: "request-0001", InstanceID: "instance-0001", Surface: "popup", Focused: true, At: "2026-01-01T00:00:00Z"}, "surface"},
		{"presence_ack", MsgSurfacePresenceAck, &SurfacePresenceAckPayload{RequestID: "request-0001", Accepted: true}, "accepted"},
		{"pulse_request", MsgWorkPulseRequest, &WorkPulseRequestPayload{RequestID: "request-0001", SchemaVersions: []int64{1}}, "schema_versions"},
		{"pulse_response", MsgWorkPulseResponse, fullWorkPulsePayload(), "schema"},
		{"activity_request", MsgActivityPageRequest, &ActivityPageRequestPayload{RequestID: "request-0001"}, "request_id"},
		{"activity_response", MsgActivityPageResponse, fullActivityPageResponse(), "generated_at"},
		{"bulk_request", MsgPageBulkSubmitV2Request, fullV2SubmitRequest(), "cohort_id"},
		{"bulk_result", MsgPageBulkSubmitV2Result, fullV2SubmitResult(), "membership"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			unknown := protocolPayloadMap(t, tc.base)
			unknown["unexpected"] = true
			expectProtocolReject(t, tc.typ, unknown)
			nullField := protocolPayloadMap(t, tc.base)
			nullField[tc.key] = nil
			expectProtocolReject(t, tc.typ, nullField)
		})
	}
}

func TestNewBrowserFramesClosedEnumsAndIdentifiers(t *testing.T) {
	invalid := []struct {
		name string
		typ  string
		p    map[string]any
	}{
		{name: "surface", typ: MsgSurfacePresence, p: map[string]any{
			"request_id": "request-0001", "instance_id": "instance-0001", "surface": "sidebar", "focused": true, "at": "2026-01-01T00:00:00Z",
		}},
		{name: "cause_kind", typ: MsgWorkPulseResponse, p: map[string]any{
			"request_id": "request-0001", "schema": 1, "generated_at": "2026-01-01T00:00:00Z",
			"stall_episodes": []any{map[string]any{"episode_key": "episode-0001", "cause_kind": "unknown", "public_label": "bad", "since": "2026-01-01T00:00:00Z", "count": 1}}, "stalled": 1,
		}},
		{name: "next_action_kind", typ: MsgWorkPulseResponse, p: map[string]any{
			"request_id": "request-0001", "schema": 1, "generated_at": "2026-01-01T00:00:00Z",
			"next_action": map[string]any{"at": "2026-01-01T00:00:00Z", "kind": "eta"},
		}},
		{name: "gate_kind", typ: MsgWorkPulseResponse, p: map[string]any{
			"request_id": "request-0001", "schema": 1, "generated_at": "2026-01-01T00:00:00Z",
			"gates": []any{map[string]any{"kind": "quota", "source": "openalex", "until": "2026-01-01T00:00:00Z", "count": 1}},
		}},
		{name: "membership", typ: MsgWorkPulseResponse, p: map[string]any{
			"request_id": "request-0001", "schema": 1, "generated_at": "2026-01-01T00:00:00Z",
			"latest_batch": map[string]any{"batch_id": "batch-0001", "started_at": "2026-01-01T00:00:00Z", "membership": "sealed"},
		}},
		{name: "bulk_membership", typ: MsgPageBulkSubmitV2Result, p: map[string]any{
			"request_id": "request-0001", "scan_id": "scan-0001", "cohort_id": "cohort-0001", "chunk_index": 0, "final_chunk": true,
			"batch_id": "batch-0001", "membership": "sealed", "persisted_members": 0, "submitted": 0, "joined": 0, "already_owned": 0, "invalid": 0,
		}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) { expectProtocolReject(t, tc.typ, tc.p) })
	}
	pulse := protocolPayloadMap(t, fullWorkPulsePayload())
	pulse["next_action"].(map[string]any)["kind"] = "eta"
	expectProtocolReject(t, MsgWorkPulseResponse, pulse)
	snapshot := protocolPayloadMap(t, fullSnapshotV5())
	item := snapshot["items"].([]any)[0].(map[string]any)
	item["next_actor"] = "daemon"
	expectProtocolReject(t, MsgTriageSnapshotResponse, snapshot)
	// Mutate through a fresh map because the previous item is intentionally detached.
	snapshot = protocolPayloadMap(t, fullSnapshotV5())
	snapshot["items"].([]any)[0].(map[string]any)["guidance_variant"] = "guess"
	expectProtocolReject(t, MsgTriageSnapshotResponse, snapshot)
	snapshot = protocolPayloadMap(t, fullSnapshotV5())
	snapshot["items"].([]any)[0].(map[string]any)["operation_variant"] = "guess"
	expectProtocolReject(t, MsgTriageSnapshotResponse, snapshot)
	counts := protocolPayloadMap(t, &TriageCountsResponsePayload{RequestID: "request-0001", Counts: *fullCountsV3()})
	counts["counts"].(map[string]any)["required_turns"].([]any)[0].(map[string]any)["item_kind"] = "watch_hit"
	expectProtocolReject(t, MsgTriageCountsResponse, counts)
}
func TestPageBulkSubmitV2ChunkOutcomeSums(t *testing.T) {
	first := protocolPayloadMap(t, fullV2SubmitResult())
	first["final_chunk"], first["chunk_index"], first["cohort_total"] = false, 0, int64(100)
	first["persisted_members"], first["submitted"], first["joined"], first["already_owned"], first["invalid"] = int64(0), int64(50), int64(0), int64(0), int64(0)
	if _, err := DecodeBrowserMessage(protocolTestFrame(t, MsgPageBulkSubmitV2Result, first)); err != nil {
		t.Fatalf("first chunk rejected: %v", err)
	}
	second := protocolPayloadMap(t, fullV2SubmitResult())
	second["final_chunk"], second["chunk_index"], second["cohort_total"] = true, 1, int64(100)
	second["persisted_members"], second["submitted"], second["joined"], second["already_owned"], second["invalid"] = int64(50), int64(50), int64(0), int64(0), int64(0)
	if _, err := DecodeBrowserMessage(protocolTestFrame(t, MsgPageBulkSubmitV2Result, second)); err != nil {
		t.Fatalf("second chunk rejected: %v", err)
	}
	for _, payload := range []map[string]any{first, second} {
		payload["submitted"], payload["joined"], payload["already_owned"], payload["invalid"] = int64(0), int64(0), int64(0), int64(0)
		expectProtocolReject(t, MsgPageBulkSubmitV2Result, payload)
	}
}

func TestNewBrowserFramesRejectMalformedIDsTimesAndLabels(t *testing.T) {
	presence := protocolPayloadMap(t, &SurfacePresencePayload{RequestID: "request-0001", InstanceID: "instance-0001", Surface: "popup", Focused: true, At: "2026-01-01T00:00:00Z"})
	presence["request_id"] = "bad"
	expectProtocolReject(t, MsgSurfacePresence, presence)
	presence = protocolPayloadMap(t, &SurfacePresencePayload{RequestID: "request-0001", InstanceID: "instance-0001", Surface: "popup", Focused: true, At: "2026-01-01T00:00:00Z"})
	presence["instance_id"] = "bad"
	expectProtocolReject(t, MsgSurfacePresence, presence)
	presence["instance_id"] = strings.Repeat("i", 65)
	expectProtocolReject(t, MsgSurfacePresence, presence)
	presence = protocolPayloadMap(t, &SurfacePresencePayload{RequestID: "request-0001", InstanceID: "instance-0001", Surface: "popup", Focused: true, At: "not-a-time"})
	expectProtocolReject(t, MsgSurfacePresence, presence)
	pulse := protocolPayloadMap(t, fullWorkPulsePayload())
	pulse["generated_at"] = strings.Repeat("x", 65)
	expectProtocolReject(t, MsgWorkPulseResponse, pulse)
	pulse = protocolPayloadMap(t, fullWorkPulsePayload())
	pulse["latest_batch"].(map[string]any)["label"] = strings.Repeat("x", 257)
	expectProtocolReject(t, MsgWorkPulseResponse, pulse)
	pulse = protocolPayloadMap(t, fullWorkPulsePayload())
	pulse["latest_batch"].(map[string]any)["batch_id"] = strings.Repeat("b", 65)
	expectProtocolReject(t, MsgWorkPulseResponse, pulse)
	pulse = protocolPayloadMap(t, fullWorkPulsePayload())
	pulse["stall_episodes"].([]any)[0].(map[string]any)["episode_key"] = strings.Repeat("e", 65)
	expectProtocolReject(t, MsgWorkPulseResponse, pulse)
	pulse = protocolPayloadMap(t, fullWorkPulsePayload())
	pulse["stall_episodes"].([]any)[0].(map[string]any)["public_label"] = "bad\nlabel"
	expectProtocolReject(t, MsgWorkPulseResponse, pulse)
	pulse = protocolPayloadMap(t, fullWorkPulsePayload())
	pulse["effect_permits"].([]any)[0].(map[string]any)["permit_id"] = strings.Repeat("p", 65)
	expectProtocolReject(t, MsgWorkPulseResponse, pulse)
}

func TestWorkPulseBoundsAndAlgebra(t *testing.T) {
	t.Run("episode and gate bounds", func(t *testing.T) {
		p := fullWorkPulsePayload()
		p.StallEpisodes = make([]WorkPulseStallEpisode, 17)
		for i := range p.StallEpisodes {
			p.StallEpisodes[i] = WorkPulseStallEpisode{EpisodeKey: fmt.Sprintf("episode-%04d", i), CauseKind: "execution_lease_overdue", PublicLabel: "stall", Since: "2026-01-01T00:00:00Z", Count: 1}
		}
		p.Stalled, p.NonterminalTotal = int64Ptr(17), int64Ptr(25)
		p.StallEpisodes = []WorkPulseStallEpisode{
			{EpisodeKey: "episode-0001", CauseKind: "execution_lease_overdue", PublicLabel: "stall", Since: "2026-01-01T00:00:00Z", Count: 1},
			{EpisodeKey: "episode-0002", CauseKind: "execution_lease_overdue", PublicLabel: "stall", Since: "2026-01-01T00:00:00Z", Count: 1},
		}
		p.Stalled, p.NonterminalTotal = int64Ptr(2), int64Ptr(10)
		p.InFlight, p.Scheduled, p.WaitingRequired, p.Continuing = int64Ptr(2), int64Ptr(2), int64Ptr(2), int64Ptr(2)
		p.StallEpisodesTruncated = boolPtr(false)
		if _, err := DecodeBrowserMessage(protocolTestFrame(t, MsgWorkPulseResponse, p)); err != nil {
			t.Fatalf("two ordered episodes rejected: %v", err)
		}
		p.StallEpisodes = make([]WorkPulseStallEpisode, 17)
		for i := range p.StallEpisodes {
			p.StallEpisodes[i] = WorkPulseStallEpisode{EpisodeKey: fmt.Sprintf("episode-%04d", i), CauseKind: "execution_lease_overdue", PublicLabel: "stall", Since: "2026-01-01T00:00:00Z", Count: 1}
		}
		p.Stalled, p.NonterminalTotal = int64Ptr(17), int64Ptr(25)
		p.StallEpisodesTruncated = boolPtr(true)
		expectProtocolReject(t, MsgWorkPulseResponse, p)
		p.StallEpisodes = p.StallEpisodes[:16]
		if _, err := DecodeBrowserMessage(protocolTestFrame(t, MsgWorkPulseResponse, p)); err != nil {
			t.Fatalf("16 episodes rejected: %v", err)
		}
		p.Gates = make([]WorkPulseGate, 16)
		for i := range p.Gates {
			p.Gates[i] = WorkPulseGate{Kind: "source_budget", Source: fmt.Sprintf("source-%04d", i), Until: "2026-01-01T00:00:00Z", Count: 1}
		}
		if _, err := DecodeBrowserMessage(protocolTestFrame(t, MsgWorkPulseResponse, p)); err != nil {
			t.Fatalf("16 gates rejected: %v", err)
		}
		p.Gates = append(p.Gates, WorkPulseGate{Kind: "source_budget", Source: "source-0016", Until: "2026-01-01T00:00:00Z", Count: 1})
		expectProtocolReject(t, MsgWorkPulseResponse, p)
	})
	t.Run("effect permit bounds and identity", func(t *testing.T) {
		p := fullWorkPulsePayload()
		p.EffectPermits = make([]WorkPulseEffectPermit, 5)
		for i := range p.EffectPermits {
			p.EffectPermits[i] = WorkPulseEffectPermit{
				PermitID: fmt.Sprintf("permit-%04d", i), Status: "held", Since: "2026-01-01T00:00:00Z",
			}
		}
		expectProtocolReject(t, MsgWorkPulseResponse, p)
		p.EffectPermits = p.EffectPermits[:2]
		p.EffectPermits[1].PermitID = p.EffectPermits[0].PermitID
		expectProtocolReject(t, MsgWorkPulseResponse, p)
		p.EffectPermits[1].PermitID = "permit-0002"
		p.EffectPermits[1].Status = "settled"
		expectProtocolReject(t, MsgWorkPulseResponse, p)
	})
	t.Run("episode uniqueness and order", func(t *testing.T) {
		p := fullWorkPulsePayload()
		p.StallEpisodes = []WorkPulseStallEpisode{
			{EpisodeKey: "episode-0001", CauseKind: "execution_lease_overdue", PublicLabel: "stall", Since: "2026-01-01T00:00:00Z", Count: 1},
			{EpisodeKey: "episode-0001", CauseKind: "execution_lease_overdue", PublicLabel: "stall", Since: "2026-01-01T00:00:00Z", Count: 1},
		}
		p.Stalled, p.NonterminalTotal, p.InFlight, p.Scheduled, p.WaitingRequired, p.Continuing = int64Ptr(2), int64Ptr(10), int64Ptr(2), int64Ptr(2), int64Ptr(2), int64Ptr(2)
		expectProtocolReject(t, MsgWorkPulseResponse, p)
		p.StallEpisodes[1].EpisodeKey, p.StallEpisodes[1].Since = "episode-0002", "2025-01-01T00:00:00Z"
		expectProtocolReject(t, MsgWorkPulseResponse, p)
	})
	t.Run("count and uniqueness bounds", func(t *testing.T) {
		p := protocolPayloadMap(t, fullWorkPulsePayload())
		p["nonterminal_total"] = 1000001
		expectProtocolReject(t, MsgWorkPulseResponse, p)
		p = protocolPayloadMap(t, fullWorkPulsePayload())
		p["stall_episodes"].([]any)[0].(map[string]any)["count"] = 0
		expectProtocolReject(t, MsgWorkPulseResponse, p)
		p = protocolPayloadMap(t, fullWorkPulsePayload())
		p["gates"] = []any{p["gates"].([]any)[0], p["gates"].([]any)[0]}
		expectProtocolReject(t, MsgWorkPulseResponse, p)
	})
	t.Run("projection algebra", func(t *testing.T) {
		p := protocolPayloadMap(t, fullWorkPulsePayload())
		p["continuing"] = 3
		expectProtocolReject(t, MsgWorkPulseResponse, p)
		p = protocolPayloadMap(t, fullWorkPulsePayload())
		delete(p, "scheduled")
		expectProtocolReject(t, MsgWorkPulseResponse, p)
		p = protocolPayloadMap(t, fullWorkPulsePayload())
		p["continuing"] = 2
		if _, err := DecodeBrowserMessage(protocolFrameMap(t, MsgWorkPulseResponse, p)); err != nil {
			t.Fatalf("exact bucket sum rejected: %v", err)
		}
	})
	t.Run("capacity and stall equations", func(t *testing.T) {
		p := protocolPayloadMap(t, fullWorkPulsePayload())
		p["effect_capacity"].(map[string]any)["busy"] = 3
		expectProtocolReject(t, MsgWorkPulseResponse, p)
		p = protocolPayloadMap(t, fullWorkPulsePayload())
		p["human_surface_capacity"].(map[string]any)["busy"] = 3
		expectProtocolReject(t, MsgWorkPulseResponse, p)
		p = protocolPayloadMap(t, fullWorkPulsePayload())
		p["stalled"] = 1
		delete(p, "stall_episodes")
		expectProtocolReject(t, MsgWorkPulseResponse, p)
		p = protocolPayloadMap(t, fullWorkPulsePayload())
		p["stall_episodes"].([]any)[0].(map[string]any)["count"] = 1
		expectProtocolReject(t, MsgWorkPulseResponse, p)
		p = protocolPayloadMap(t, fullWorkPulsePayload())
		p["stall_episodes_truncated"] = true
		p["stall_episodes"].([]any)[0].(map[string]any)["count"] = 3
		expectProtocolReject(t, MsgWorkPulseResponse, p)
	})
	t.Run("latest batch equations", func(t *testing.T) {
		p := protocolPayloadMap(t, fullWorkPulsePayload())
		p["latest_batch"].(map[string]any)["settled"] = 4
		expectProtocolReject(t, MsgWorkPulseResponse, p)
		p = protocolPayloadMap(t, fullWorkPulsePayload())
		p["latest_batch"].(map[string]any)["settled"] = 5
		if _, err := DecodeBrowserMessage(protocolFrameMap(t, MsgWorkPulseResponse, p)); err != nil {
			t.Fatalf("exact latest batch identity rejected: %v", err)
		}
		p = protocolPayloadMap(t, fullWorkPulsePayload())
		p["latest_batch"].(map[string]any)["unavailable"] = 6
		expectProtocolReject(t, MsgWorkPulseResponse, p)
	})
}

func TestWorkPulseMaximumLegalSize(t *testing.T) {
	p := fullWorkPulsePayload()
	p.StallEpisodes = make([]WorkPulseStallEpisode, 16)
	for i := range p.StallEpisodes {
		p.StallEpisodes[i] = WorkPulseStallEpisode{
			EpisodeKey: fmt.Sprintf("%064d", i), CauseKind: "execution_lease_overdue",
			PublicLabel: strings.Repeat("L", 64), Since: "2026-01-01T00:00:00Z", Count: 1,
		}
	}
	p.Stalled, p.NonterminalTotal = int64Ptr(16), int64Ptr(20)
	p.InFlight, p.Scheduled, p.WaitingRequired, p.Continuing = int64Ptr(1), int64Ptr(1), int64Ptr(1), int64Ptr(1)
	p.Gates = make([]WorkPulseGate, 16)
	for i := range p.Gates {
		p.Gates[i] = WorkPulseGate{Kind: "source_budget", Source: fmt.Sprintf("%064d", i), Until: "2026-01-01T00:00:00Z", Count: 1000000}
	}
	p.LatestBatch.Label = strings.Repeat("B", 256)
	p.LatestBatch.Total, p.LatestBatch.Settled, p.LatestBatch.NonterminalTotal = int64Ptr(25), int64Ptr(5), int64Ptr(20)
	p.LatestBatch.InFlight, p.LatestBatch.Scheduled, p.LatestBatch.WaitingRequired, p.LatestBatch.Continuing, p.LatestBatch.Stalled = int64Ptr(1), int64Ptr(1), int64Ptr(1), int64Ptr(1), int64Ptr(16)
	data := protocolTestFrame(t, MsgWorkPulseResponse, p)
	if len(data) >= 32<<10 || len(data) >= MaxBrowserMessageBytes {
		t.Fatalf("maximum legal pulse frame size = %d, want < 32 KiB and < MaxBrowserMessageBytes", len(data))
	}
	if _, err := DecodeBrowserMessage(data); err != nil {
		t.Fatalf("maximum legal pulse rejected: %v", err)
	}
}

// TestWorkPulseLabelCapCountsBytesNotRunes pins the unit of the
// latest_batch.label bound. TestWorkPulseMaximumLegalSize already accepts 256
// ASCII bytes, which a rune-counting validator would also accept, so it cannot
// tell the two rules apart. A producer that truncated to 256 RUNES shipped a
// label of up to 1024 bytes; the daemon self-validates its outbound frames, so
// that failure dropped the whole browser session instead of one field.
func TestWorkPulseLabelCapCountsBytesNotRunes(t *testing.T) {
	// 200 two-byte runes: under any rune-based cap, over the byte cap at 400.
	p := fullWorkPulsePayload()
	p.LatestBatch.Label = strings.Repeat("é", 200)
	expectProtocolReject(t, MsgWorkPulseResponse, p)

	// The byte cap is reachable exactly with multibyte runes, and a label that
	// fills it must still be accepted: the rule is a byte bound, not a ban.
	full := fullWorkPulsePayload()
	full.LatestBatch.Label = strings.Repeat("é", 128)
	if len(full.LatestBatch.Label) != 256 {
		t.Fatalf("fixture = %d bytes, want exactly the 256-byte cap", len(full.LatestBatch.Label))
	}
	if _, err := DecodeBrowserMessage(protocolTestFrame(t, MsgWorkPulseResponse, full)); err != nil {
		t.Fatalf("a label filling the byte cap exactly was rejected: %v", err)
	}
}

func TestActivityAndBulkV2Bounds(t *testing.T) {
	t.Run("activity page 51 entries", func(t *testing.T) {
		p := fullActivityPageResponse()
		p.HasMore, p.Cursor = false, ""
		p.Entries = make([]ActivityEntryPayload, 51)
		for i := range p.Entries {
			p.Entries[i] = ActivityEntryPayload{Seq: int64(i), At: "2026-01-01T00:00:00Z", Kind: "event", Text: "text"}
		}
		expectProtocolReject(t, MsgActivityPageResponse, p)
	})
	t.Run("cohort bounds", func(t *testing.T) {
		for _, total := range []int64{0, 201} {
			p := fullV2SubmitRequest()
			p.CohortTotal = total
			expectProtocolReject(t, MsgPageBulkSubmitV2Request, p)
		}
		p := fullV2SubmitRequest()
		p.ChunkIndex, p.CohortTotal, p.CanonicalKeys, p.FinalChunk = 4, 200, []string{"work-key-1"}, false
		expectProtocolReject(t, MsgPageBulkSubmitV2Request, p)
		p = fullV2SubmitRequest()
		p.CohortTotal, p.CanonicalKeys = 51, make([]string, 51)
		for i := range p.CanonicalKeys {
			p.CanonicalKeys[i] = fmt.Sprintf("work-key-%d", i)
		}
		p.ChunkIndex, p.FinalChunk = 0, false
		expectProtocolReject(t, MsgPageBulkSubmitV2Request, p)
		p = fullV2SubmitRequest()
		p.CohortTotal, p.CanonicalKeys = 2, []string{"work-key-1", "work-key-1"}
		expectProtocolReject(t, MsgPageBulkSubmitV2Request, p)
	})
}

func TestTriageSchemaNegotiationAndV3Bounds(t *testing.T) {
	for _, versions := range [][]int64{{1}, {2}, {3}} {
		p := &TriageCountsRequestPayload{RequestID: "request-0001", SchemaVersions: versions}
		if _, err := DecodeBrowserMessage(protocolTestFrame(t, MsgTriageCountsRequest, p)); err != nil {
			t.Fatalf("counts versions %v rejected: %v", versions, err)
		}
	}
	for _, versions := range [][]int64{{4}, {3, 2}} {
		expectProtocolReject(t, MsgTriageCountsRequest, &TriageCountsRequestPayload{RequestID: "request-0001", SchemaVersions: versions})
	}
	for _, versions := range [][]int64{{1}, {2}, {3}, {4}, {5}, {6}, {4, 3}, {5, 4}} {
		p := &TriageSnapshotRequestPayload{RequestID: "request-0001", SchemaVersions: versions}
		if _, err := DecodeBrowserMessage(protocolTestFrame(t, MsgTriageSnapshotRequest, p)); err != nil {
			t.Fatalf("snapshot versions %v rejected: %v", versions, err)
		}
	}
	for _, versions := range [][]int64{{7}, {5, 3}, {3, 4}} {
		expectProtocolReject(t, MsgTriageSnapshotRequest, &TriageSnapshotRequestPayload{RequestID: "request-0001", SchemaVersions: versions})
	}
	counts := protocolPayloadMap(t, &TriageCountsResponsePayload{RequestID: "request-0001", Counts: *fullCountsV3()})
	if _, err := DecodeBrowserMessage(protocolFrameMap(t, MsgTriageCountsResponse, counts)); err != nil {
		t.Fatalf("v3 counts rejected: %v", err)
	}
	// Counts responses intentionally carry no schema discriminator. The
	// requesting peer gates v1/v2/v3 fields by the schema it requested; the
	// bridge population tests pin that negotiation. Here we pin strict
	// validation of every v3 field when present.
	t.Run("complete list omission", func(t *testing.T) {
		m := protocolPayloadMap(t, &TriageCountsResponsePayload{RequestID: "request-0001", Counts: *fullCountsV3()})
		delete(m["counts"].(map[string]any), "family_runs")
		expectProtocolReject(t, MsgTriageCountsResponse, m)

		m = protocolPayloadMap(t, &TriageCountsResponsePayload{RequestID: "request-0001", Counts: *fullCountsV3()})
		delete(m["counts"].(map[string]any), "required_turns")
		expectProtocolReject(t, MsgTriageCountsResponse, m)
	})

	t.Run("required turn field gating", func(t *testing.T) {
		for name, mutate := range map[string]func(map[string]any){
			"human missing action": func(m map[string]any) { delete(m, "action_id") },
			"human missing job":    func(m map[string]any) { delete(m, "job_id") },
			"human grab":           func(m map[string]any) { m["grab_id"] = "grab-0001" },
			"pdf missing grab": func(m map[string]any) {
				m["item_kind"] = "pdf_grab"
				m["route_class"] = "pdf_identifier_needed"
				delete(m, "action_id")
				delete(m, "job_id")
			},
			"pdf action": func(m map[string]any) {
				m["item_kind"] = "pdf_grab"
				m["route_class"] = "pdf_identifier_needed"
				delete(m, "action_id")
				delete(m, "job_id")
				m["grab_id"] = "grab-0001"
				m["action_id"] = int64(1)
			},
			"pdf job": func(m map[string]any) {
				m["item_kind"] = "pdf_grab"
				m["route_class"] = "pdf_identifier_needed"
				delete(m, "action_id")
				m["grab_id"] = "grab-0001"
			},
			"pdf gate": func(m map[string]any) {
				m["item_kind"] = "pdf_grab"
				m["route_class"] = "pdf_identifier_needed"
				delete(m, "action_id")
				delete(m, "job_id")
				m["grab_id"] = "grab-0001"
				m["gate_claim_id"] = "claim-0001"
			},
			"pdf dependent": func(m map[string]any) {
				m["item_kind"] = "pdf_grab"
				m["route_class"] = "pdf_identifier_needed"
				delete(m, "action_id")
				delete(m, "job_id")
				m["grab_id"] = "grab-0001"
				m["dependent_jobs"] = 1
			},
		} {
			t.Run(name, func(t *testing.T) {
				m := protocolPayloadMap(t, &TriageCountsResponsePayload{RequestID: "request-0001", Counts: *fullCountsV3()})
				turn := m["counts"].(map[string]any)["required_turns"].([]any)[0].(map[string]any)
				mutate(turn)
				expectProtocolReject(t, MsgTriageCountsResponse, m)
			})
		}
	})
	t.Run("family bounds and uniqueness", func(t *testing.T) {
		m := protocolPayloadMap(t, &TriageCountsResponsePayload{RequestID: "request-0001", Counts: *fullCountsV3()})
		runs := make([]any, 129)
		for i := range runs {
			runs[i] = map[string]any{"run_key": fmt.Sprintf("run-%04d", i), "first_rank": i, "route_class": "manual_download", "action_kind": "manual_download", "next_actor": "researcher", "guidance_variant": "manual_download", "operation_variant": "dismiss_only", "count": 1}
		}
		m["counts"].(map[string]any)["turns_required"] = 129
		m["counts"].(map[string]any)["family_runs"] = runs
		expectProtocolReject(t, MsgTriageCountsResponse, m)
		m = protocolPayloadMap(t, &TriageCountsResponsePayload{RequestID: "request-0001", Counts: *fullCountsV3()})
		cm := m["counts"].(map[string]any)
		cm["turns_required"] = 2
		cm["family_runs"] = append(cm["family_runs"].([]any), map[string]any{
			"run_key": "run-0002", "first_rank": 1, "route_class": "manual_download", "action_kind": "manual_download",
			"next_actor": "researcher", "guidance_variant": "manual_download", "operation_variant": "dismiss_only", "count": 1,
		})
		cm["family_runs"].([]any)[0].(map[string]any)["run_key"] = "run-0002"
		expectProtocolReject(t, MsgTriageCountsResponse, m)
		m = protocolPayloadMap(t, &TriageCountsResponsePayload{RequestID: "request-0001", Counts: *fullCountsV3()})
		cm = m["counts"].(map[string]any)
		cm["turns_required"] = 2
		cm["family_runs"] = append(cm["family_runs"].([]any), map[string]any{
			"run_key": "run-0000", "first_rank": 0, "route_class": "manual_download", "action_kind": "manual_download",
			"next_actor": "researcher", "guidance_variant": "manual_download", "operation_variant": "dismiss_only", "count": 1,
		})
		expectProtocolReject(t, MsgTriageCountsResponse, m)
	})
	t.Run("required turn cap and duplicate item", func(t *testing.T) {
		m := protocolPayloadMap(t, &TriageCountsResponsePayload{RequestID: "request-0001", Counts: *fullCountsV3()})
		turns := make([]any, 1025)
		for i := range turns {
			turns[i] = map[string]any{"item_id": fmt.Sprintf("item-%04d", i), "item_kind": "human_action", "action_id": i + 1, "job_id": "job-000001", "route_class": "manual_download", "dependent_jobs": 0}
		}
		m["counts"].(map[string]any)["required_turns"] = turns
		expectProtocolReject(t, MsgTriageCountsResponse, m)
		m = protocolPayloadMap(t, &TriageCountsResponsePayload{RequestID: "request-0001", Counts: *fullCountsV3()})
		required := m["counts"].(map[string]any)["required_turns"].([]any)
		required = append(required, map[string]any{"item_id": "item-0001", "item_kind": "human_action", "action_id": 2, "job_id": "job-000001", "route_class": "manual_download", "dependent_jobs": 0})
		m["counts"].(map[string]any)["required_turns"] = required
		expectProtocolReject(t, MsgTriageCountsResponse, m)
	})
}

func TestReviewEvidenceRejectsOutOfScopeAndUnboundedData(t *testing.T) {
	schema := compileSchema(t, "browser-v1.schema.json")
	for name, change := range map[string]func(p, i, e map[string]any){
		"older schema":  func(p, i, e map[string]any) { p["schema"] = 5 },
		"other action":  func(p, i, e map[string]any) { i["action_kind"] = "manual_download" },
		"excerpt":       func(p, i, e map[string]any) { e["excerpt"] = "private" },
		"unknown doubt": func(p, i, e map[string]any) { e["reason"] = "unexpected" },
		"control":       func(p, i, e map[string]any) { e["text"] = "one\ntwo" },
		"too long":      func(p, i, e map[string]any) { e["requested_title"] = strings.Repeat("本", 201) },
		"null":          func(p, i, e map[string]any) { i["review_evidence"] = nil },
		"null field":    func(p, i, e map[string]any) { e["ocr_used"] = nil },
	} {
		t.Run(name, func(t *testing.T) {
			doc := readFixture(t, "valid", "browser-triage-snapshot-review-evidence.json")
			p := doc.(map[string]any)["payload"].(map[string]any)
			i := p["items"].([]any)[0].(map[string]any)
			change(p, i, i["review_evidence"].(map[string]any))
			expectProtocolReject(t, MsgTriageSnapshotResponse, p)
			if err := schema.Validate(doc); err == nil {
				t.Fatal("published schema accepted invalid evidence")
			}
		})
	}
}

func TestTriageSnapshotV5QuartetContract(t *testing.T) {
	if _, err := DecodeBrowserMessage(protocolTestFrame(t, MsgTriageSnapshotResponse, fullSnapshotV5())); err != nil {
		t.Fatalf("full human-action quartet rejected: %v", err)
	}
	for _, kind := range []string{"watch_hit", "retraction"} {
		t.Run(kind+" quartet forbidden", func(t *testing.T) {
			p := fullSnapshotV5()
			p.Items[0] = TriageSnapshotItem{Kind: kind, ID: "item-0001", Rank: 0, Title: "item", Ops: nil, Attention: "advisory"}
			if kind == "watch_hit" {
				p.Items[0].Work = &TriageWork{DOI: "10.1000/example", Title: "title", Authors: "author", Year: 2020}
				p.Items[0].Watches = []TriageWatch{{ID: 1, Label: "watch"}}
				p.Items[0].Abstract = "abstract"
				p.Items[0].FirstSeenAt = "2026-01-01T00:00:00Z"
			} else {
				p.Items[0].DOI, p.Items[0].Nature, p.Items[0].NoticedAt = "10.1000/example", "retraction", "2026-01-01T00:00:00Z"
			}
			p.Items[0].RunKey, p.Items[0].NextActor, p.Items[0].GuidanceVariant, p.Items[0].OperationVariant = "run-0001", "reference", "manual_download", "none"
			expectProtocolReject(t, MsgTriageSnapshotResponse, p)
		})
	}
	t.Run("partial and below schema five", func(t *testing.T) {
		for n := 1; n <= 3; n++ {
			p := protocolPayloadMap(t, fullSnapshotV5())
			item := p["items"].([]any)[0].(map[string]any)
			for _, field := range []string{"next_actor", "guidance_variant", "operation_variant"}[:n] {
				delete(item, field)
			}
			expectProtocolReject(t, MsgTriageSnapshotResponse, p)
		}
		p := fullSnapshotV5()
		p.Schema = 4
		expectProtocolReject(t, MsgTriageSnapshotResponse, p)
	})
	t.Run("pdf grab quartet accepted only in v5", func(t *testing.T) {
		p := fullSnapshotV5()
		p.Items[0] = TriageSnapshotItem{Kind: "pdf_grab", Label: "PDF", Grab: &TriageGrab{GrabID: "grab-0001", State: "awaiting_file"}, RouteClass: "pdf_identifier_needed", BlockedBy: "identifier_missing", Attention: "required", Ops: []string{"provide_identifier", "dismiss"}, RunKey: "run-0001", NextActor: "researcher", GuidanceVariant: "pdf_identifier", OperationVariant: "provide_identifier_or_dismiss"}
		p.Counts.PendingTotal, p.Counts.Actions = 1, 0
		p.Counts.TurnsRequired, p.Counts.TurnsWorking = int64Ptr(0), int64Ptr(0)
		p.Counts.FamilyBreakdownComplete = boolPtr(false)
		p.Counts.FamilyRuns = nil
		p.Counts.RequiredTurnsComplete = boolPtr(false)
		p.Counts.RequiredTurns = nil
		if _, err := DecodeBrowserMessage(protocolTestFrame(t, MsgTriageSnapshotResponse, p)); err != nil {
			t.Fatalf("pdf grab v5 quartet rejected: %v", err)
		}
		p.Schema = 4
		expectProtocolReject(t, MsgTriageSnapshotResponse, p)
	})
}

func TestTriageSnapshotQuartetForbiddenForWatchAndRetractionAcrossSchemas(t *testing.T) {
	for _, kind := range []string{"watch_hit", "retraction"} {
		for schema := int64(1); schema <= 5; schema++ {
			t.Run(fmt.Sprintf("%s_schema_%d", kind, schema), func(t *testing.T) {
				p := protocolPayloadMap(t, fullSnapshotV5())
				p["schema"] = schema
				counts := p["counts"].(map[string]any)
				counts["pending_total"], counts["actions"], counts["watch_hits"], counts["retractions"] = 1, 0, 0, 0
				if kind == "watch_hit" {
					counts["watch_hits"] = 1
				} else {
					counts["retractions"] = 1
				}
				item := map[string]any{
					"kind": kind, "id": "item-0001", "rank": 0, "title": "item",
					"facts": []any{}, "links": []any{}, "ops": []any{},
					"run_key": "run-0001", "next_actor": "reference",
					"guidance_variant": "manual_download", "operation_variant": "none",
				}
				if schema >= 3 {
					item["attention"] = "advisory"
				}
				if kind == "watch_hit" {
					item["work"] = map[string]any{"doi": "10.1000/example", "title": "title", "authors": "author", "year": 2020, "is_oa": true}
					item["abstract"] = "abstract"
					item["watches"] = []any{map[string]any{"id": 1, "label": "watch"}}
					item["first_seen_at"] = "2026-01-01T00:00:00Z"
				} else {
					item["doi"], item["nature"], item["noticed_at"] = "10.1000/example", "retraction", "2026-01-01T00:00:00Z"
				}
				p["items"] = []any{item}
				expectProtocolReject(t, MsgTriageSnapshotResponse, p)
			})
		}
	}
}

// The daemon-orchestrated pipeline has no consult, so the bind is the only
// frame that can carry the identity a browser needs to report its surface's
// loss. Half an identity cannot key an observation, so the pair is all-or-
// nothing rather than something the extension has to reason about.
func TestInstitutionalBindResponseCarriesClaimIdentityAsAPair(t *testing.T) {
	base := func() map[string]any {
		return map[string]any{
			"request_id": "bind-request-0001",
			"outcome":    "bound",
			"claim_id":   "claim-bind-0001",
			"binding_id": "binding-bind-0001",
		}
	}
	frame := func(p map[string]any) []byte {
		return jobScopedFrame(t, MsgInstitutionalBindResponse, p, "job-bind-identity")
	}
	t.Run("absent is accepted", func(t *testing.T) {
		expectFrameAccepted(t, frame(base()), "bound without identity")
	})
	t.Run("both accepted", func(t *testing.T) {
		p := base()
		p["authentication_claim_id"] = "claim-auth-0001"
		p["gate_occurrence_id"] = "gate-occ-0001"
		expectFrameAccepted(t, frame(p), "bound with the identity pair")
	})
	for _, half := range []string{"authentication_claim_id", "gate_occurrence_id"} {
		t.Run("half rejected/"+half, func(t *testing.T) {
			p := base()
			p[half] = "identity-half-0001"
			expectFrameRejected(t, frame(p), "bound with only "+half)
		})
	}
	t.Run("forbidden on a refusal", func(t *testing.T) {
		expectFrameRejected(t, frame(map[string]any{
			"request_id":              "bind-request-0002",
			"outcome":                 "not_eligible",
			"detail":                  "another sign-in for this institution is in progress",
			"authentication_claim_id": "claim-auth-0002",
			"gate_occurrence_id":      "gate-occ-0002",
		}), "a refusal carrying the identity pair")
	})
}

// surface_tab_id is the first surface-scoped field on a message whose every
// other field is binding-scoped, so its presence is a promise about which
// disposition is being asserted. Both directions are fail-closed: the one
// disposition that needs it cannot omit it, and no other disposition may carry
// it - a sender that does means something papio cannot verify.
func TestSurfaceCloseSupersededRequiresItsTab(t *testing.T) {
	frame := func(disposition string, extra string) []byte {
		t.Helper()
		payload := `{"request_id":"req-superseded-1","binding_id":"binding-superseded-1",` +
			`"browser_holder_generation":3,"disposition":"` + disposition + `"` + extra + `}`
		data, err := json.Marshal(map[string]any{
			"protocol": BrowserProtocolVersion,
			"type":     MsgSurfaceCloseRequest,
			"msg_id":   "ext-superseded-001",
			"seq":      1,
			"payload":  json.RawMessage(payload),
		})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	for _, tc := range []struct {
		name    string
		raw     []byte
		wantErr string
	}{
		{name: "superseded with a tab decodes", raw: frame("surface_superseded", `,"surface_tab_id":41`)},
		{name: "superseded without a tab is refused", raw: frame("surface_superseded", ""),
			wantErr: "surface_close_request.surface_superseded requires surface_tab_id"},
		{name: "another disposition may not carry a tab", raw: frame("handoff_parked", `,"surface_tab_id":41`),
			wantErr: "surface_tab_id"},
		{name: "a negative tab is refused", raw: frame("surface_superseded", `,"surface_tab_id":-1`),
			wantErr: "surface_close_request.surface_tab_id must not be negative"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg, err := DecodeBrowserMessage(tc.raw)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("decode error = %v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			p, ok := msg.Payload.(*SurfaceCloseRequestPayload)
			if !ok {
				t.Fatalf("payload type = %T", msg.Payload)
			}
			if p.SurfaceTabID == nil || *p.SurfaceTabID != 41 {
				t.Fatalf("surface_tab_id = %v, want 41", p.SurfaceTabID)
			}
		})
	}
}

func TestDevReloadRoundTrip(t *testing.T) {
	reloadID := "reload_abcdefgh"
	msg, err := DecodeBrowserMessage(protocolTestFrame(t, MsgDevReload, &DevReloadPayload{ReloadID: reloadID}))
	if err != nil {
		t.Fatalf("valid dev_reload rejected: %v", err)
	}
	if msg.Type != MsgDevReload {
		t.Fatalf("type = %q, want %q", msg.Type, MsgDevReload)
	}
	got, ok := msg.Payload.(*DevReloadPayload)
	if !ok {
		t.Fatalf("payload type = %T, want *DevReloadPayload", msg.Payload)
	}
	if got.ReloadID != reloadID {
		t.Fatalf("reload_id = %q, want %q", got.ReloadID, reloadID)
	}
}

func TestDevReloadMissingReloadIDRejected(t *testing.T) {
	if _, err := DecodeBrowserMessage(protocolTestFrame(t, MsgDevReload, map[string]any{})); err == nil {
		t.Fatal("dev_reload without reload_id was accepted")
	}
	// Explicit null must also be rejected.
	if _, err := DecodeBrowserMessage(protocolTestFrame(t, MsgDevReload, map[string]any{"reload_id": nil})); err == nil {
		t.Fatal("dev_reload with null reload_id was accepted")
	}
}

func TestDevReloadInvalidReloadIDRejected(t *testing.T) {
	for _, tc := range []struct {
		name string
		id   string
	}{
		{name: "too short", id: "short"},
		{name: "illegal char", id: "bad!char"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DecodeBrowserMessage(protocolTestFrame(t, MsgDevReload, map[string]any{"reload_id": tc.id})); err == nil {
				t.Fatalf("dev_reload with reload_id %q was accepted", tc.id)
			}
		})
	}
}

func TestDevReloadRejectsUnknownExtraField(t *testing.T) {
	m := protocolPayloadMap(t, &DevReloadPayload{ReloadID: "reload_abcdefgh"})
	m["unexpected"] = true
	expectProtocolReject(t, MsgDevReload, m)
}

func TestDevReloadIsNotJobScopedAndDecodesWithoutJobID(t *testing.T) {
	if jobScoped[MsgDevReload] {
		t.Fatalf("dev_reload is job-scoped; the contract requires it to be job-free")
	}
	msg, err := DecodeBrowserMessage(protocolTestFrame(t, MsgDevReload, &DevReloadPayload{ReloadID: "reload_abcdefgh"}))
	if err != nil {
		t.Fatalf("dev_reload without job_id rejected: %v", err)
	}
	if msg.JobID != "" {
		t.Fatalf("dev_reload job_id = %q, want empty", msg.JobID)
	}
	if msg.Type != MsgDevReload {
		t.Fatalf("type = %q, want %q", msg.Type, MsgDevReload)
	}
}

func TestDevReloadWithJobIDRejected(t *testing.T) {
	var frame map[string]any
	if err := json.Unmarshal(protocolTestFrame(t, MsgDevReload, &DevReloadPayload{ReloadID: "reload_abcdefgh"}), &frame); err != nil {
		t.Fatal(err)
	}
	frame["job_id"] = "job_reload_001"
	data, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeBrowserMessage(data); err == nil {
		t.Fatal("dev_reload with job_id was accepted")
	}
}

// A fully qualified resolver host (trailing dot) is advertised in hello_ack,
// but page origins the extension sends back keep the dot-free grammar, so an
// older daemon never meets a trailing-dot origin in a strict decode.
func TestTrailingDotResolverOriginOnlyInHelloAck(t *testing.T) {
	origin, err := ResolverOrigin("https://library.example./openurl")
	if err != nil || origin != "https://library.example." {
		t.Fatalf("ResolverOrigin = %q, %v; want https://library.example.", origin, err)
	}
	if !validResolverOrigin(origin) {
		t.Fatalf("hello_ack refuses resolver origin %q", origin)
	}
	for _, bad := range []string{"https://library.example..", "https://.", "https://1.2.3.4.", "https://library.123."} {
		if validResolverOrigin(bad) {
			t.Errorf("hello_ack accepts resolver origin %q", bad)
		}
	}
	if err := validateResolverOriginHint(origin); err == nil {
		t.Fatalf("origin_hint accepts trailing-dot origin %q", origin)
	}
}
