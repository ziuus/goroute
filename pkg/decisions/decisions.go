// Package decisions implements OmniRoute's native OpenAI Decisions wire
// (POST /v1/decisions, #18838).
//
// A Decisions request is its own format: `input` plus an ordered `questions`
// array answered in an ordered `answers` array. It is never translated to or
// from chat or to the System One `state`/`questions` map. The outbound call
// follows the same guarded decision transport OmniRoute uses: redirects
// refused, a 5 s timeout, a 64 KiB answer cap and status-only failures.
package decisions

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// ProviderID is the connection whose credentials serve Decisions.
	ProviderID = "openai"
	// DefaultAPIBase is api.openai.com's API root.
	DefaultAPIBase = "https://api.openai.com/v1"
	// DefaultModelID is the only model the Decisions API accepts.
	DefaultModelID = "gpt-6-luna"
	// MaxRequestBytes caps the inbound body.
	MaxRequestBytes = 4 << 20
	// MaxResponseBytes caps the upstream answer.
	MaxResponseBytes = 64 << 10
	// DefaultTimeout is the decision timeout ceiling.
	DefaultTimeout = 5 * time.Second
	// DecisionHeader marks an outbound request as a decision-model call, as
	// OmniRoute's decision transport does.
	DecisionHeader = "x-omniroute-decision-model"
)

// RequestError is a caller-side rejection carrying the status and message the
// route returns.
type RequestError struct {
	Status  int
	Message string
}

func (e *RequestError) Error() string { return e.Message }

// UpstreamError is a failed decision call, already mapped to the client-facing
// status OmniRoute returns (4xx keeps its status, everything else is a 502,
// timeouts are 504).
type UpstreamError struct {
	StatusCode int
	Message    string
}

func (e *UpstreamError) Error() string {
	return fmt.Sprintf("decisions: %s (status %d)", e.Message, e.StatusCode)
}

// ErrInvalidResponse reports an upstream body that is not a decision envelope.
var ErrInvalidResponse = errors.New("decisions: upstream answer had no answers array")

// Target is a client model id resolved onto the upstream model.
type Target struct {
	// Qualified is the id used for policy and logs ("openai/gpt-6-luna").
	Qualified string
	// Upstream is the id sent upstream ("gpt-6-luna").
	Upstream string
}

// Spec is the resolved connection for one decision call.
type Spec struct {
	ProviderID string
	URL        string
	Credential string
	// Timeout overrides DefaultTimeout (tests use a short one).
	Timeout time.Duration
}

var modelIDs = map[string]bool{DefaultModelID: true}

// ResolveModel maps `openai/gpt-6-luna` or the bare `gpt-6-luna` to the
// upstream id. Anything else is not a Decisions model.
func ResolveModel(model string) (Target, error) {
	trimmed := strings.TrimSpace(model)
	prefix := ProviderID + "/"
	bare := strings.TrimPrefix(trimmed, prefix)
	if !modelIDs[bare] {
		return Target{}, &RequestError{
			Status: http.StatusBadRequest,
			Message: fmt.Sprintf(
				"Unknown Decisions model: %s. POST /v1/decisions serves \"openai/%s\"; "+
					"System One models (typesafe/…, jev-*, openrouter/…) use POST /v1/systemone.",
				model, DefaultModelID),
		}
	}
	return Target{Qualified: prefix + bare, Upstream: bare}, nil
}

// Endpoint resolves an `openai` connection's base URL to its Decisions URL. An
// empty base uses api.openai.com; a chat base (`…/v1`, `…/chat/completions`,
// `…/chat`, `…/responses`) is normalized. A base with credentials, a query, a
// fragment or a non-http(s) scheme is refused so a key is never sent there.
func Endpoint(base string) (string, error) {
	raw := strings.TrimSpace(base)
	if raw == "" {
		return DefaultAPIBase + "/decisions", nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", &RequestError{Status: http.StatusBadRequest, Message: unusableBaseURL}
	}
	path := strings.TrimRight(u.Path, "/")
	for _, suffix := range []string{"/chat/completions", "/chat", "/responses"} {
		if strings.HasSuffix(strings.ToLower(path), suffix) {
			path = path[:len(path)-len(suffix)]
			break
		}
	}
	if !strings.HasSuffix(strings.ToLower(path), "/v1") {
		path += "/v1"
	}
	u.Path = path + "/decisions"
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

const unusableBaseURL = "The openai connection base URL is not usable for Decisions " +
	"(http(s) only, no credentials, query or fragment, not this gateway)"

// IsSelfGateway reports whether a base URL points back at this gateway
// (loopback host on the server's own port), where a decision call would
// re-enter the router.
func IsSelfGateway(base string, port int) bool {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	loopback := host == "127.0.0.1" || host == "localhost" || host == "::1" || host == "[::1]"
	if !loopback {
		return false
	}
	effective := u.Port()
	if effective == "" {
		if u.Scheme == "https" {
			effective = "443"
		} else {
			effective = "80"
		}
	}
	if port <= 0 {
		port = 8128
	}
	return effective == fmt.Sprintf("%d", port)
}

var allowedFields = map[string]bool{
	"model": true, "input": true, "questions": true,
	"prompt_cache_key": true, "prompt_cache_options": true, "safety_identifier": true,
}

// Validate checks a Decisions body against the wire contract. The top level is
// strict (a System One `state` or any unknown field is refused instead of being
// forwarded); question parts pass through because the upstream stays
// authoritative for their content.
func Validate(body map[string]json.RawMessage) error {
	for field := range body {
		if !allowedFields[field] {
			return &RequestError{Status: http.StatusBadRequest, Message: fmt.Sprintf("unrecognized field %q", field)}
		}
	}

	model, err := requireString(body["model"], "model", 200)
	if err != nil {
		return err
	}
	if strings.TrimSpace(model) == "" {
		return &RequestError{Status: http.StatusBadRequest, Message: "model must not be empty"}
	}

	if err := validateInput(body["input"]); err != nil {
		return err
	}
	if err := validateQuestions(body["questions"]); err != nil {
		return err
	}

	if raw, ok := body["prompt_cache_key"]; ok {
		if _, err := requireString(raw, "prompt_cache_key", 64); err != nil {
			return err
		}
	}
	if raw, ok := body["safety_identifier"]; ok && string(raw) != "null" {
		if _, err := requireString(raw, "safety_identifier", 128); err != nil {
			return err
		}
	}
	if raw, ok := body["prompt_cache_options"]; ok && string(raw) != "null" {
		var options map[string]json.RawMessage
		if err := json.Unmarshal(raw, &options); err != nil {
			return &RequestError{Status: http.StatusBadRequest, Message: "prompt_cache_options must be an object"}
		}
	}
	return nil
}

func validateInput(raw json.RawMessage) error {
	if len(raw) == 0 || string(raw) == "null" {
		return &RequestError{Status: http.StatusBadRequest, Message: "input is required"}
	}
	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil {
		if strings.TrimSpace(asString) == "" {
			return &RequestError{Status: http.StatusBadRequest, Message: "input must not be empty"}
		}
		return nil
	}
	var asArray []json.RawMessage
	if err := json.Unmarshal(raw, &asArray); err != nil || len(asArray) == 0 {
		return &RequestError{Status: http.StatusBadRequest, Message: "input must be a non-empty string or an array of objects"}
	}
	for _, item := range asArray {
		var object map[string]json.RawMessage
		if err := json.Unmarshal(item, &object); err != nil {
			return &RequestError{Status: http.StatusBadRequest, Message: "input must be a non-empty string or an array of objects"}
		}
	}
	return nil
}

type questionWire struct {
	Type         string            `json:"type"`
	Name         *string           `json:"name"`
	Instructions json.RawMessage   `json:"instructions"`
	Choices      []json.RawMessage `json:"choices"`
	Levels       []json.RawMessage `json:"levels"`
}

func validateQuestions(raw json.RawMessage) error {
	if len(raw) == 0 || string(raw) == "null" {
		return &RequestError{Status: http.StatusBadRequest, Message: "questions are required"}
	}
	var questions []json.RawMessage
	if err := json.Unmarshal(raw, &questions); err != nil {
		return &RequestError{Status: http.StatusBadRequest, Message: "questions must be an array"}
	}
	if len(questions) < 1 || len(questions) > 400 {
		return &RequestError{Status: http.StatusBadRequest, Message: "questions must contain 1–400 entries"}
	}
	names := map[string]bool{}
	for _, item := range questions {
		var question questionWire
		if err := json.Unmarshal(item, &question); err != nil {
			return &RequestError{Status: http.StatusBadRequest, Message: "each question must be an object"}
		}
		if question.Name != nil {
			name := strings.TrimSpace(*question.Name)
			if name == "" || len(name) > 256 {
				return &RequestError{Status: http.StatusBadRequest, Message: "question names must be 1–256 characters"}
			}
			if names[name] {
				return &RequestError{Status: http.StatusBadRequest, Message: "question names must be unique"}
			}
			names[name] = true
		}
		if err := validateInstructions(question.Instructions); err != nil {
			return err
		}
		switch question.Type {
		case "predicate":
		case "choice":
			if err := validateChoices(question.Choices); err != nil {
				return err
			}
		case "score":
			if err := validateLevels(question.Levels); err != nil {
				return err
			}
		default:
			return &RequestError{Status: http.StatusBadRequest, Message: "question type must be predicate, choice or score"}
		}
	}
	return nil
}

func validateInstructions(raw json.RawMessage) error {
	if len(raw) == 0 || string(raw) == "null" {
		return &RequestError{Status: http.StatusBadRequest, Message: "question instructions are required"}
	}
	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil {
		if strings.TrimSpace(asString) == "" {
			return &RequestError{Status: http.StatusBadRequest, Message: "question instructions must not be empty"}
		}
		return nil
	}
	var asArray []json.RawMessage
	if err := json.Unmarshal(raw, &asArray); err != nil || len(asArray) < 1 || len(asArray) > 16384 {
		return &RequestError{Status: http.StatusBadRequest, Message: "question instructions must be a string or a non-empty array of objects"}
	}
	for _, part := range asArray {
		var object map[string]json.RawMessage
		if err := json.Unmarshal(part, &object); err != nil {
			return &RequestError{Status: http.StatusBadRequest, Message: "question instructions must be a string or a non-empty array of objects"}
		}
	}
	return nil
}

func validateChoices(raw []json.RawMessage) error {
	if len(raw) < 2 || len(raw) > 255 {
		return &RequestError{Status: http.StatusBadRequest, Message: "choice questions need 2–255 choices"}
	}
	seen := map[string]bool{}
	for _, item := range raw {
		var choice struct {
			Value json.RawMessage `json:"value"`
		}
		if err := json.Unmarshal(item, &choice); err != nil || len(choice.Value) == 0 {
			return &RequestError{Status: http.StatusBadRequest, Message: "each choice needs a value"}
		}
		var asString string
		var asBool bool
		if json.Unmarshal(choice.Value, &asString) != nil && json.Unmarshal(choice.Value, &asBool) != nil {
			return &RequestError{Status: http.StatusBadRequest, Message: "choice values must be strings or booleans"}
		}
		key := string(choice.Value)
		if seen[key] {
			return &RequestError{Status: http.StatusBadRequest, Message: "choice values must be unique"}
		}
		seen[key] = true
	}
	return nil
}

func validateLevels(raw []json.RawMessage) error {
	if len(raw) < 2 || len(raw) > 10 {
		return &RequestError{Status: http.StatusBadRequest, Message: "score questions need 2–10 levels"}
	}
	for _, item := range raw {
		var level struct {
			Label string `json:"label"`
		}
		if err := json.Unmarshal(item, &level); err != nil || strings.TrimSpace(level.Label) == "" {
			return &RequestError{Status: http.StatusBadRequest, Message: "each score level needs a label"}
		}
	}
	return nil
}

// Decide forwards one validated Decisions request and returns the upstream
// envelope untouched. Failures carry the client-facing status OmniRoute maps:
// a 4xx upstream status is kept, timeouts are 504, everything else is 502.
func Decide(ctx context.Context, spec Spec, body map[string]json.RawMessage, target Target) (json.RawMessage, error) {
	if strings.TrimSpace(spec.URL) == "" {
		return nil, errors.New("decisions: no endpoint for " + spec.ProviderID)
	}
	forward := make(map[string]json.RawMessage, len(body))
	for key, value := range body {
		forward[key] = value
	}
	modelJSON, err := json.Marshal(target.Upstream)
	if err != nil {
		return nil, fmt.Errorf("decisions: encode model: %w", err)
	}
	forward["model"] = modelJSON
	payload, err := json.Marshal(forward)
	if err != nil {
		return nil, fmt.Errorf("decisions: encode request: %w", err)
	}

	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, spec.URL, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("decisions: build request: %w", err)
	}
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set(DecisionHeader, "1")
	httpReq.Header.Set("Idempotency-Key", newIdempotencyKey())
	if spec.Credential != "" {
		httpReq.Header.Set("Authorization", "Bearer "+spec.Credential)
	}

	resp, err := httpClient.Do(httpReq)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, &UpstreamError{StatusCode: http.StatusGatewayTimeout, Message: "Decisions upstream timed out"}
		}
		return nil, &UpstreamError{StatusCode: http.StatusBadGateway, Message: "Decisions upstream request failed"}
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return nil, &UpstreamError{StatusCode: http.StatusBadGateway, Message: "Decisions upstream request failed"}
	}
	if len(raw) > MaxResponseBytes {
		return nil, &UpstreamError{StatusCode: http.StatusBadGateway, Message: "Decisions upstream answer was not bounded JSON"}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		status := http.StatusBadGateway
		if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			status = resp.StatusCode
		}
		return nil, &UpstreamError{
			StatusCode: status,
			Message:    fmt.Sprintf("Decisions upstream returned HTTP %d", resp.StatusCode),
		}
	}

	var envelope struct {
		Answers json.RawMessage `json:"answers"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, &UpstreamError{StatusCode: http.StatusBadGateway, Message: "Decisions upstream answer was not bounded JSON"}
	}
	var answers []json.RawMessage
	if len(envelope.Answers) == 0 || json.Unmarshal(envelope.Answers, &answers) != nil {
		return nil, &UpstreamError{StatusCode: http.StatusBadGateway, Message: "Decisions upstream answer had no answers array"}
	}
	return json.RawMessage(raw), nil
}

var httpClient = &http.Client{
	Timeout: DefaultTimeout,
	// Decisions are never redirected: a 3xx is a failure, not a new target.
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// newIdempotencyKey mints a fresh v4 UUID for one attempt.
func newIdempotencyKey() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "00000000-0000-4000-8000-000000000000"
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	hexed := hex.EncodeToString(b[:])
	return hexed[0:8] + "-" + hexed[8:12] + "-" + hexed[12:16] + "-" + hexed[16:20] + "-" + hexed[20:32]
}

func requireString(raw json.RawMessage, field string, max int) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", &RequestError{Status: http.StatusBadRequest, Message: field + " is required"}
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", &RequestError{Status: http.StatusBadRequest, Message: field + " must be a string"}
	}
	if len(value) > max {
		return "", &RequestError{Status: http.StatusBadRequest, Message: fmt.Sprintf("%s must be at most %d characters", field, max)}
	}
	return value, nil
}
