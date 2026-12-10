// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package acquisitionagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// chatResponse wraps one answer content in a chat-completions envelope with
// fields a compatible server may add.
func chatResponse(content string) string {
	return `{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"served-model-1","system_fingerprint":"fp",` +
		`"choices":[{"index":0,"message":{"role":"assistant","content":` + strconv.Quote(content) + `},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":321,"completion_tokens":9,"total_tokens":330}}`
}

func newOpenAI(t *testing.T, baseURL, key string, transport roundTripFunc) *OpenAI {
	t.Helper()
	backend, err := NewOpenAI(OpenAIConfig{BaseURL: baseURL, Model: "model-a", APIKey: key, Client: &http.Client{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	return backend
}

type openAIRequestBody struct {
	Model    string `json:"model"`
	Messages []struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"messages"`
	Temperature    *float64          `json:"temperature"`
	ResponseFormat map[string]string `json:"response_format"`
}

func TestOpenAIRequestShapeAndAuth(t *testing.T) {
	o := proseObservation()
	p := NewPrompt(o)
	calls := 0
	backend := newOpenAI(t, "https://llm.example/v1/", "test-api-key", func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Method != "POST" || req.URL.String() != "https://llm.example/v1/chat/completions" {
			t.Errorf("unexpected method or endpoint: %s %s", req.Method, req.URL)
		}
		if req.Header.Get("Authorization") != "Bearer test-api-key" || req.Header.Get("Content-Type") != "application/json" {
			t.Error("missing auth or JSON headers")
		}
		if req.GetBody != nil {
			t.Error("request must not be replayable")
		}
		if deadline, ok := req.Context().Deadline(); !ok || time.Until(deadline) > 30*time.Second {
			t.Error("missing bounded request deadline")
		}
		raw, _ := io.ReadAll(req.Body)
		var body openAIRequestBody
		decoder := json.NewDecoder(strings.NewReader(string(raw)))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body.Model != "model-a" || body.Temperature == nil || *body.Temperature != 0 || body.ResponseFormat["type"] != "json_object" || len(body.ResponseFormat) != 1 {
			t.Fatalf("request settings: %s", raw)
		}
		if len(body.Messages) != 2 || body.Messages[0].Role != "system" || body.Messages[1].Role != "user" {
			t.Fatal("want one system and one user message")
		}
		if body.Messages[0].Content != p.InstructionsWithAnswer() || !strings.Contains(body.Messages[0].Content, `"action"`) {
			t.Fatal("system message is not the instructions with the answer shape")
		}
		var user struct {
			Observation ObservationV2 `json:"observation"`
			Actions     []string      `json:"actions"`
		}
		userDecoder := json.NewDecoder(strings.NewReader(body.Messages[1].Content))
		userDecoder.DisallowUnknownFields()
		if err := userDecoder.Decode(&user); err != nil || !reflect.DeepEqual(user.Observation, o) || !reflect.DeepEqual(user.Actions, p.Actions) {
			t.Fatalf("user message: %v", err)
		}
		if strings.Contains(body.Messages[0].Content, "Untrusted") {
			t.Fatal("page prose in the system message")
		}
		return response(200, chatResponse(`{"action":"open:pdf"}`)), nil
	})
	d, err := backend.Decide(context.Background(), o)
	want := DecisionV2{Action: BackendAction{Kind: ActionOpen, Control: "pdf"}, Model: "served-model-1", InputTokens: 321, OutputTokens: 9}
	if err != nil || !reflect.DeepEqual(d, want) || calls != 1 {
		t.Fatalf("decision=%+v err=%v calls=%d", d, err, calls)
	}
}

func TestOpenAIConstructor(t *testing.T) {
	for _, tc := range []struct {
		name, base, key, model string
		ok                     bool
	}{
		{"https", "https://llm.example/v1", "k", "m", true},
		{"https port", "https://llm.example:8443/v1", "k", "m", true},
		{"loopback http without key", "http://127.0.0.1:11434/v1", "", "m", true},
		{"localhost http without key", "http://localhost:8080", "", "m", true},
		{"ipv6 loopback", "http://[::1]:8080/v1", "", "m", true},
		{"non-loopback http", "http://llm.example/v1", "k", "m", false},
		{"loopback-looking name", "http://localhost.attacker.example/v1", "k", "m", false},
		{"https without key", "https://llm.example/v1", "", "m", false},
		{"userinfo", "https://user:secret@llm.example/v1", "k", "m", false},
		{"query", "https://llm.example/v1?key=secret", "k", "m", false},
		{"empty query", "https://llm.example/v1?", "k", "m", false},
		{"fragment", "https://llm.example/v1#secret", "k", "m", false},
		{"scheme", "ftp://llm.example/v1", "k", "m", false},
		{"relative", "/v1", "k", "m", false},
		{"empty", "", "k", "m", false},
		{"space", " https://llm.example/v1", "k", "m", false},
		{"key with space", "https://llm.example/v1", "secret key", "m", false},
		{"no model", "https://llm.example/v1", "k", "", false},
		{"bad model", "https://llm.example/v1", "k", "m\nx", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend, err := NewOpenAI(OpenAIConfig{BaseURL: tc.base, Model: tc.model, APIKey: tc.key})
			if (err == nil) != tc.ok || (err != nil && backend != nil) {
				t.Fatalf("backend=%v err=%v", backend, err)
			}
			if err != nil && strings.Contains(err.Error(), "secret") {
				t.Fatal("configuration value in error")
			}
		})
	}
}

func TestOpenAILoopbackWithoutCredential(t *testing.T) {
	backend := newOpenAI(t, "http://127.0.0.1:11434/v1", "", func(req *http.Request) (*http.Response, error) {
		if _, ok := req.Header["Authorization"]; ok || req.URL.String() != "http://127.0.0.1:11434/v1/chat/completions" {
			t.Errorf("loopback request: %s auth=%q", req.URL, req.Header.Get("Authorization"))
		}
		return response(200, `{"choices":[{"message":{"content":"{\"action\":\"wait\"}"}}]}`), nil
	})
	d, err := backend.Decide(context.Background(), observationV2())
	if err != nil || d != (DecisionV2{Action: BackendAction{Kind: ActionWait}, Model: "model-a"}) {
		t.Fatalf("decision=%+v err=%v", d, err)
	}
}

func TestOpenAIUnusableResponses(t *testing.T) {
	for name, body := range map[string]string{
		"not JSON":              "{",
		"choices empty":         `{"choices":[]}`,
		"choices missing":       `{"model":"m"}`,
		"null content":          `{"choices":[{"message":{"content":null}}]}`,
		"content not JSON":      chatResponse("wait"),
		"content extra field":   chatResponse(`{"action":"wait","reason":"loading"}`),
		"content not offered":   chatResponse(`{"action":"click:off"}`),
		"content invented key":  chatResponse(`{"action":"click:nowhere"}`),
		"content http goto":     chatResponse(`{"action":"goto","url":"http://other.example/"}`),
		"content userinfo goto": chatResponse(`{"action":"goto","url":"https://u:p@other.example/"}`),
		"content long goto":     chatResponse(`{"action":"goto","url":"https://other.example/` + strings.Repeat("a", MaxGotoURLBytes) + `"}`),
		"negative tokens":       strings.Replace(chatResponse(`{"action":"wait"}`), `"prompt_tokens":321`, `"prompt_tokens":-1`, 1),
		"string tokens":         strings.Replace(chatResponse(`{"action":"wait"}`), `"prompt_tokens":321`, `"prompt_tokens":"321"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			backend := newOpenAI(t, "https://llm.example/v1", "test-api-key", func(*http.Request) (*http.Response, error) {
				calls++
				return response(200, body), nil
			})
			d, err := backend.Decide(context.Background(), observationV2())
			if !sameSentinel(err, errUnusableAnswer) || d != (DecisionV2{}) || calls != 1 {
				t.Fatalf("decision=%+v err=%v calls=%d", d, err, calls)
			}
		})
	}
}

func TestOpenAITransportRules(t *testing.T) {
	const secret = "test-api-key private-response"
	for _, status := range []int{201, 204, 301, 302, 307, 400, 401, 429, 500, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			calls, redirects := 0, 0
			body := &countedBody{Reader: strings.NewReader(secret)}
			original := &http.Client{
				CheckRedirect: func(*http.Request, []*http.Request) error { redirects++; return nil },
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					calls++
					res := response(status, "")
					res.Body = body
					res.Header.Set("Location", "https://attacker.example/?private-response")
					res.Header.Set("Retry-After", "0")
					return res, nil
				}),
			}
			backend, err := NewOpenAI(OpenAIConfig{BaseURL: "https://llm.example/v1", Model: "m", APIKey: "test-api-key", Client: original})
			if err != nil {
				t.Fatal(err)
			}
			_, err = backend.Decide(context.Background(), observationV2())
			want := fmt.Sprintf("acquisitionagent: OpenAI-compatible HTTP status %d", status)
			if err == nil || err.Error() != want || calls != 1 || redirects != 0 || body.read != 0 || !body.closed {
				t.Fatalf("err=%v calls=%d redirects=%d read=%d closed=%t", err, calls, redirects, body.read, body.closed)
			}
		})
	}
	t.Run("transport error", func(t *testing.T) {
		calls := 0
		backend := newOpenAI(t, "https://llm.example/v1", "test-api-key", func(*http.Request) (*http.Response, error) {
			calls++
			return nil, errors.New(secret)
		})
		_, err := backend.Decide(context.Background(), observationV2())
		if err == nil || err.Error() != "acquisitionagent: OpenAI-compatible request failed" || calls != 1 {
			t.Fatalf("err=%v calls=%d", err, calls)
		}
	})
	t.Run("100 KiB body", func(t *testing.T) {
		body := &countedBody{Reader: strings.NewReader(chatResponse(`{"action":"wait"}`) + strings.Repeat(" ", 100<<10))}
		backend := newOpenAI(t, "https://llm.example/v1", "test-api-key", func(*http.Request) (*http.Response, error) {
			res := response(200, "")
			res.Body = body
			return res, nil
		})
		d, err := backend.Decide(context.Background(), observationV2())
		if err == nil || !strings.Contains(err.Error(), "exceeds 64 KiB") || d != (DecisionV2{}) || body.read > maxResponseBytes+1 || !body.closed {
			t.Fatalf("err=%v read=%d closed=%t", err, body.read, body.closed)
		}
	})
}

func TestOpenAIDeadlineAndCancellation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		caller  time.Duration
		want    time.Duration
	}{
		{"default ceiling", 0, time.Hour, 30 * time.Second},
		{"configured ceiling", 90 * time.Second, time.Hour, 90 * time.Second},
		{"caller deadline", 90 * time.Second, time.Second, time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				backend, err := NewOpenAI(OpenAIConfig{BaseURL: "https://llm.example/v1", Model: "m", APIKey: "k", Timeout: tc.timeout,
					Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						<-req.Context().Done()
						return nil, fmt.Errorf("private: %w", req.Context().Err())
					})}})
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), tc.caller)
				defer cancel()
				start := time.Now()
				_, err = backend.Decide(ctx, observationV2())
				if !sameSentinel(err, context.DeadlineExceeded) || time.Since(start) != tc.want {
					t.Fatalf("elapsed=%s err=%v", time.Since(start), err)
				}
			})
		})
	}
	started := make(chan struct{})
	backend := newOpenAI(t, "https://llm.example/v1", "k", func(req *http.Request) (*http.Response, error) {
		close(started)
		<-req.Context().Done()
		return nil, fmt.Errorf("private: %w", req.Context().Err())
	})
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { _, err := backend.Decide(ctx, observationV2()); result <- err }()
	<-started
	cancel()
	select {
	case err := <-result:
		if !sameSentinel(err, context.Canceled) {
			t.Fatalf("err=%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancellation did not stop the request")
	}
}

func TestOpenAIInvalidObservationMakesNoRequest(t *testing.T) {
	backend := newOpenAI(t, "https://llm.example/v1", "k", func(*http.Request) (*http.Response, error) {
		t.Fatal("invalid observation sent")
		return nil, nil
	})
	o := observationV2()
	o.Revision = "private"
	if _, err := backend.Decide(context.Background(), o); err == nil {
		t.Fatal("accepted invalid observation")
	}
}
