// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package acquisitionagent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"papio/internal/credential"
)

// OpenAIConfig configures a backend for an OpenAI-compatible chat-completions
// endpoint.
type OpenAIConfig struct {
	// BaseURL is the API root; the backend posts to BaseURL/chat/completions.
	BaseURL string
	Model   string
	// APIKey is sent as a bearer credential. It may be empty only for a
	// loopback endpoint.
	APIKey string
	// Timeout is the per-request ceiling; zero or less uses
	// DefaultRequestTimeout.
	Timeout time.Duration
	// Client is the offline testing seam, with the same rules as
	// TypeSafeConfig.Client.
	Client *http.Client
}

// OpenAI implements Backend with one chat-completions request per Decide.
// It retains the credential privately and never returns upstream error details.
type OpenAI struct {
	endpoint string
	model    string
	apiKey   string
	client   *http.Client
}

var _ Backend = (*OpenAI)(nil)

var modelNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,199}$`)

// IsModelName reports whether name is a model name a backend may request:
// at most 200 printable ASCII characters from a conservative set, starting
// with a letter or digit.
func IsModelName(name string) bool { return modelNamePattern.MatchString(name) }

// ValidateBaseURL checks an OpenAI-compatible API root: an absolute https
// URL, or http only for a loopback host, with no userinfo, query or
// fragment. It reports whether the host is loopback. Errors never quote the
// URL.
func ValidateBaseURL(raw string) (loopback bool, err error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" || strings.TrimSpace(raw) != raw {
		return false, errors.New("must be an absolute URL with a host")
	}
	if u.User != nil {
		return false, errors.New("must not contain userinfo")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.ContainsAny(raw, "?#") {
		return false, errors.New("must not contain a query or fragment")
	}
	loopback = credential.LoopbackHost(u.Hostname())
	switch {
	case u.Scheme == "https":
		return loopback, nil
	case u.Scheme == "http" && loopback:
		return true, nil
	}
	return false, errors.New("must use https (http is allowed only for a loopback host)")
}

// NewOpenAI checks the configuration and makes no request.
func NewOpenAI(cfg OpenAIConfig) (*OpenAI, error) {
	loopback, err := ValidateBaseURL(cfg.BaseURL)
	if err != nil {
		return nil, errors.New("acquisitionagent: OpenAI-compatible base URL " + err.Error())
	}
	if !IsModelName(cfg.Model) {
		return nil, errors.New("acquisitionagent: OpenAI-compatible backend needs a valid model name")
	}
	if cfg.APIKey == "" && !loopback {
		return nil, errors.New("acquisitionagent: OpenAI-compatible API key is required for a non-loopback endpoint")
	}
	if cfg.APIKey != "" && !bearerToken(cfg.APIKey) {
		return nil, errors.New("acquisitionagent: invalid OpenAI-compatible API key")
	}
	return &OpenAI{
		endpoint: strings.TrimRight(cfg.BaseURL, "/") + "/chat/completions",
		model:    cfg.Model, apiKey: cfg.APIKey,
		client: backendClient(cfg.Client, cfg.Timeout),
	}, nil
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// openAIRequest is the user message: the observation and the offered keys.
type openAIRequest struct {
	Observation ObservationV2 `json:"observation"`
	Actions     []string      `json:"actions"`
}

// Decide validates the observation before sending it and returns only a fully
// validated decision. Cancellation and deadline errors retain errors.Is
// support; all other errors omit response bodies, credentials, and request
// content.
func (b *OpenAI) Decide(ctx context.Context, o ObservationV2) (DecisionV2, error) {
	if err := o.Validate(); err != nil {
		return DecisionV2{}, err
	}
	if b == nil || b.client == nil || b.endpoint == "" {
		return DecisionV2{}, errors.New("acquisitionagent: OpenAI-compatible backend is not configured")
	}
	ctx, cancel := context.WithTimeout(ctx, b.client.Timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return DecisionV2{}, err
	}
	o = BoundObservation(o)
	p := NewPrompt(o)
	user, err := json.Marshal(openAIRequest{Observation: o, Actions: p.Actions})
	if err != nil {
		return DecisionV2{}, errors.New("acquisitionagent: cannot encode OpenAI-compatible request")
	}
	body, err := json.Marshal(struct {
		Model          string            `json:"model"`
		Messages       []chatMessage     `json:"messages"`
		Temperature    int               `json:"temperature"`
		ResponseFormat map[string]string `json:"response_format"`
	}{
		Model: b.model,
		Messages: []chatMessage{
			{Role: "system", Content: p.InstructionsWithAnswer()},
			{Role: "user", Content: string(user)},
		},
		ResponseFormat: map[string]string{"type": "json_object"},
	})
	if err != nil {
		return DecisionV2{}, errors.New("acquisitionagent: cannot encode OpenAI-compatible request")
	}
	raw, err := postJSON(ctx, b.client, "OpenAI-compatible", b.endpoint, b.apiKey, body)
	if err != nil {
		return DecisionV2{}, err
	}
	return b.parse(raw, o, p)
}

// parse reads the chat-completions envelope leniently, since compatible
// servers add their own fields, and the answer in the first choice strictly.
func (b *OpenAI) parse(raw []byte, o ObservationV2, p Prompt) (DecisionV2, error) {
	var envelope struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content *string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens     *int64 `json:"prompt_tokens"`
			CompletionTokens *int64 `json:"completion_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(raw, &envelope) != nil || len(envelope.Choices) == 0 || envelope.Choices[0].Message.Content == nil {
		return DecisionV2{}, errUnusableAnswer
	}
	action, err := p.ParseAnswer([]byte(*envelope.Choices[0].Message.Content))
	if err != nil {
		return DecisionV2{}, err
	}
	d := DecisionV2{Action: action, Model: b.model}
	if IsModelName(envelope.Model) {
		d.Model = envelope.Model
	}
	if u := envelope.Usage; u != nil {
		if (u.PromptTokens != nil && *u.PromptTokens < 0) || (u.CompletionTokens != nil && *u.CompletionTokens < 0) {
			return DecisionV2{}, errUnusableAnswer
		}
		if u.PromptTokens != nil {
			d.InputTokens = *u.PromptTokens
		}
		if u.CompletionTokens != nil {
			d.OutputTokens = *u.CompletionTokens
		}
	}
	if ValidateDecisionV2(o, d) != nil {
		return DecisionV2{}, errUnusableAnswer
	}
	return d, nil
}
