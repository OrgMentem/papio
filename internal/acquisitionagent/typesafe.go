// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package acquisitionagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	typeSafeEndpoint = "https://api.typesafe.ai/v1/systemone"
	typeSafeModel    = "jev-latest"
	// DefaultRequestTimeout is a backend's per-request ceiling when its
	// configuration names none.
	DefaultRequestTimeout = 30 * time.Second
	maxResponseBytes      = 64 << 10
	// MaxChoices is the TypeSafe Choice API's limit on options.
	MaxChoices = 255

	typeSafeQuestion = " The observation is state. Each choice is one offered action key."
)

// TypeSafeConfig configures the TypeSafe backend.
type TypeSafeConfig struct {
	APIKey string
	// Model overrides the requested model; empty requests jev-latest.
	Model string
	// Timeout is the per-request ceiling; zero or less uses
	// DefaultRequestTimeout.
	Timeout time.Duration
	// Client is the offline testing seam: its transport and a shorter
	// positive timeout are reused, its redirect policy and cookie jar are
	// not, and it is never modified. Nil uses the default transport.
	// Transports must honor request contexts and not retry.
	Client *http.Client
}

// TypeSafe implements Backend using one paid TypeSafe Choice request per Decide.
// It retains the credential privately and never returns upstream error details.
type TypeSafe struct {
	apiKey string
	model  string
	client *http.Client
}

var _ Backend = (*TypeSafe)(nil)

// NewTypeSafe creates a backend for the fixed TypeSafe production endpoint.
// No constructor request is made, and Decide never automatically retries.
func NewTypeSafe(cfg TypeSafeConfig) (*TypeSafe, error) {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("acquisitionagent: TypeSafe API key is required")
	}
	if !bearerToken(cfg.APIKey) {
		return nil, errors.New("acquisitionagent: invalid TypeSafe API key")
	}
	model := typeSafeModel
	if cfg.Model != "" {
		if !IsModelName(cfg.Model) {
			return nil, errors.New("acquisitionagent: invalid TypeSafe model name")
		}
		model = cfg.Model
	}
	return &TypeSafe{apiKey: cfg.APIKey, model: model, client: backendClient(cfg.Client, cfg.Timeout)}, nil
}

// bearerToken reports whether key is a non-empty printable ASCII token
// without spaces, safe in an Authorization header.
func bearerToken(key string) bool {
	if key == "" {
		return false
	}
	for _, c := range key {
		if c < '!' || c > '~' {
			return false
		}
	}
	return true
}

// backendClient builds the client every HTTP backend uses: no redirects, no
// cookie jar, and a timeout no longer than the configured ceiling.
func backendClient(client *http.Client, timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = DefaultRequestTimeout
	}
	httpClient := &http.Client{
		Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	if client != nil {
		httpClient.Transport = client.Transport
		if client.Timeout > 0 && client.Timeout < httpClient.Timeout {
			httpClient.Timeout = client.Timeout
		}
	}
	return httpClient
}

// postJSON sends one JSON POST and returns the body of a 200 response, read
// to at most 64 KiB. Each call is one attempt: the request is not
// replayable. Errors name the backend and a status, never a body,
// credential, or request content; cancellation and deadline stay sentinels.
func postJSON(ctx context.Context, client *http.Client, name, endpoint, bearer string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("acquisitionagent: cannot create %s request", name)
	}
	// Also disable the standard transport's replay of unwritten requests on a
	// failed reused connection. Each call is one attempt, including failures.
	req.GetBody = nil
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, safeRequestError(ctx, err, name)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("acquisitionagent: %s HTTP status %d", name, resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, safeRequestError(ctx, err, name)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(raw) > maxResponseBytes {
		return nil, fmt.Errorf("acquisitionagent: %s response exceeds 64 KiB", name)
	}
	return raw, nil
}

type choiceQuestion struct {
	Type         string            `json:"type"`
	Instructions string            `json:"instructions"`
	Criteria     map[string]string `json:"criteria"`
}

// typeSafeChoices keeps the first MaxChoices offered keys. The prompt lists
// the fixed keys first, so pruning drops only trailing control actions, and
// the same observation always keeps the same keys.
func typeSafeChoices(p Prompt) []string {
	return p.Actions[:min(len(p.Actions), MaxChoices)]
}

// Decide validates the observation before sending it and returns only a fully
// validated decision. Cancellation and deadline errors retain errors.Is support;
// all other errors omit response bodies, credentials, and request content.
// The request is one Choice question whose state is the observation and whose
// choices are the offered action keys; a goto is offered only by url source.
func (t *TypeSafe) Decide(ctx context.Context, o ObservationV2) (DecisionV2, error) {
	if err := o.Validate(); err != nil {
		return DecisionV2{}, err
	}
	if t == nil || t.client == nil || t.apiKey == "" {
		return DecisionV2{}, errors.New("acquisitionagent: TypeSafe backend is not configured")
	}
	ctx, cancel := context.WithTimeout(ctx, t.client.Timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return DecisionV2{}, err
	}
	o = BoundObservation(o)
	keys := typeSafeChoices(NewPrompt(o))
	criteria := make(map[string]string, len(keys))
	for _, key := range keys {
		criteria[key] = choiceCriterion(key)
	}
	// A hint changes neither the allowed actions nor response validation.
	// Never copy history prose into criteria.
	const stalledHint = "No progress on this page. Prefer a different action. "
	for i := len(o.History) - 1; i >= 0; i-- {
		key, stalled := stalledStep(o.History[i])
		if !stalled {
			break
		}
		if criterion, offered := criteria[key]; offered && !strings.HasPrefix(criterion, stalledHint) {
			criteria[key] = stalledHint + criterion
		}
	}
	requestBody := struct {
		Model     string                    `json:"model"`
		State     ObservationV2             `json:"state"`
		Questions map[string]choiceQuestion `json:"questions"`
	}{t.model, o, map[string]choiceQuestion{
		"action": {Type: "choice", Instructions: Instructions + typeSafeQuestion, Criteria: criteria},
	}}
	body, err := json.Marshal(requestBody)
	if err != nil {
		return DecisionV2{}, errors.New("acquisitionagent: cannot encode TypeSafe request")
	}
	raw, err := postJSON(ctx, t.client, "TypeSafe", typeSafeEndpoint, t.apiKey, body)
	if err != nil {
		return DecisionV2{}, err
	}
	return parseResponse(raw, o, criteria)
}

// choiceCriterion describes one action key from fixed text and the key's own
// opaque handles; page prose stays in state.
func choiceCriterion(key string) string {
	a, err := ParseActionKey(key)
	if err != nil {
		return ""
	}
	switch a.Kind {
	case ActionWait:
		return "The observation indicates loading or a pending operation; wait for it to finish."
	case ActionBack:
		return "Go back in the tab's history."
	case ActionDone:
		return "A download of the main PDF is actually in progress, not just a click, viewer or failed transfer."
	case ActionScroll:
		return "Scroll the page one screen " + a.Direction + " to reveal more of it."
	case ActionGoto:
		if a.URLSource == URLSourceDOI {
			return "Load the work's DOI address, https://doi.org/ followed by state.doi."
		}
		return "Load the job's library route address again."
	case ActionSavePDF:
		if a.Control == "" {
			return "Save the PDF the tab shows: state.page.content_type is application/pdf."
		}
		return fmt.Sprintf("Read the PDF file of the link with id %q in state.controls from this page.", a.Control)
	case ActionBlocked:
		return blockerCriteria[a.Blocker]
	case ActionClick:
		return fmt.Sprintf("Click the enabled control with id %q in state.controls if it safely advances the main article PDF goal.", a.Control)
	case ActionOpen:
		return fmt.Sprintf("Load the address of the link with id %q in state.controls.", a.Control)
	case ActionType:
		text := fmt.Sprintf("Replace the value of the text field with id %q in state.controls with %s, which papio fills in", a.Control, textSourceNames[a.TextSource])
		if a.Submit {
			return text + ", then press Enter."
		}
		return text + "."
	case ActionSelect:
		return fmt.Sprintf("Choose option %s, counted from 0, of the select control with id %q in state.controls.", strconv.Itoa(*a.Option), a.Control)
	}
	return ""
}

var (
	textSourceNames = map[string]string{
		TextSourceInstitution: "the institution name",
		TextSourceDOI:         "the work's DOI",
		TextSourceTitle:       "the work's title",
	}
	blockerCriteria = map[string]string{
		"no_access": "Blocked: the page says this institution or user has no access to this item.",
		"sign_in":   "Blocked: the page requires credentials before showing content. A header sign-in link alone does not qualify.",
		"challenge": "Blocked: a CAPTCHA or bot check must be solved, which stays with the user.",
		"payment":   "Blocked: the item is offered only for purchase or rental.",
		"terms":     "Blocked: terms must be accepted, which stays with the user.",
		"not_found": "Blocked: the page says the item does not exist.",
		"other":     "Blocked: no offered action safely advances acquisition of the main article PDF, or proceeding needs other human permission. Uncertainty between safe acquisition routes alone does not block progress.",
	}
)

func safeRequestError(ctx context.Context, err error, name string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	return fmt.Errorf("acquisitionagent: %s request failed", name)
}

var (
	errInvalidResponse   = errors.New("acquisitionagent: invalid TypeSafe response")
	responseModelPattern = regexp.MustCompile(`^jev-[A-Za-z0-9._-]{1,96}$`)
)

// The wire shape follows https://docs.typesafe.ai/api.md and
// https://docs.typesafe.ai/primitives/choice.md (checked 2026-12-10: at most
// 255 options), also used by extension/tools/jev-trial.ts. Confidence is
// validated, never thresholded.
func parseResponse(raw []byte, o ObservationV2, criteria map[string]string) (DecisionV2, error) {
	root, err := exactObject(raw, "model", "answers", "usage")
	if err != nil {
		return DecisionV2{}, errInvalidResponse
	}
	var model string
	if json.Unmarshal(root["model"], &model) != nil || !responseModelPattern.MatchString(model) {
		return DecisionV2{}, errInvalidResponse
	}
	answers, err := exactObject(root["answers"], "action")
	if err != nil {
		return DecisionV2{}, errInvalidResponse
	}
	action, err := exactObject(answers["action"], "type", "choice", "probabilities", "confidence")
	if err != nil {
		return DecisionV2{}, errInvalidResponse
	}
	var kind, choice string
	if json.Unmarshal(action["type"], &kind) != nil || kind != "choice" || json.Unmarshal(action["choice"], &choice) != nil {
		return DecisionV2{}, errInvalidResponse
	}
	if _, ok := criteria[choice]; !ok {
		return DecisionV2{}, errInvalidResponse
	}
	if _, ok := probability(action["confidence"]); !ok {
		return DecisionV2{}, errInvalidResponse
	}
	keys := make([]string, 0, len(criteria))
	for key := range criteria {
		keys = append(keys, key)
	}
	probabilities, err := exactObject(action["probabilities"], keys...)
	if err != nil {
		return DecisionV2{}, errInvalidResponse
	}
	selected, ok := probability(probabilities[choice])
	if !ok {
		return DecisionV2{}, errInvalidResponse
	}
	sum := 0.0
	for _, rawProbability := range probabilities {
		p, ok := probability(rawProbability)
		if !ok || p > selected {
			return DecisionV2{}, errInvalidResponse
		}
		sum += p
	}
	if math.Abs(sum-1) > 1e-6 {
		return DecisionV2{}, errInvalidResponse
	}
	usage, err := exactObject(root["usage"], "input_tokens", "output_tokens")
	if err != nil {
		return DecisionV2{}, errInvalidResponse
	}
	var inputTokens, outputTokens *int64
	if json.Unmarshal(usage["input_tokens"], &inputTokens) != nil || inputTokens == nil || *inputTokens < 0 ||
		json.Unmarshal(usage["output_tokens"], &outputTokens) != nil || outputTokens == nil || *outputTokens < 0 {
		return DecisionV2{}, errInvalidResponse
	}
	chosen, err := ParseActionKey(choice)
	if err != nil {
		return DecisionV2{}, errInvalidResponse
	}
	d := DecisionV2{Action: chosen, Model: model, InputTokens: *inputTokens, OutputTokens: *outputTokens}
	if ValidateDecisionV2(o, d) != nil {
		return DecisionV2{}, errInvalidResponse
	}
	return d, nil
}

func probability(raw json.RawMessage) (float64, bool) {
	var p *float64
	if json.Unmarshal(raw, &p) != nil || p == nil {
		return 0, false
	}
	return *p, !math.IsNaN(*p) && !math.IsInf(*p, 0) && *p >= 0 && *p <= 1
}

// exactObject rejects duplicate keys (including escaped aliases), missing or
// unknown keys, nulls, non-objects, trailing JSON, and invalid UTF-8. A struct
// decoder alone accepts duplicate and case-insensitive field names.
func exactObject(raw []byte, keys ...string) (map[string]json.RawMessage, error) {
	if !utf8.Valid(raw) {
		return nil, errInvalidResponse
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errInvalidResponse
	}
	fields := make(map[string]json.RawMessage, len(keys))
	for _, key := range keys {
		fields[key] = nil
	}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, errInvalidResponse
		}
		key, ok := tok.(string)
		if !ok {
			return nil, errInvalidResponse
		}
		previous, allowed := fields[key]
		if !allowed || previous != nil {
			return nil, errInvalidResponse
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, errInvalidResponse
		}
		fields[key] = value
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return nil, errInvalidResponse
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errInvalidResponse
	}
	for _, value := range fields {
		if value == nil {
			return nil, errInvalidResponse
		}
	}
	return fields, nil
}
