// Package systemone implements OmniRoute's System One typed-decision wire.
//
// POST {base}/v1/systemone takes a `state` plus a map of typed questions
// (`noul` / `choice` / `score`) and answers with calibrated probabilities.
// The providers that serve it have no chat surface, so the catalog dispatches
// them only from /v1/systemone: TypeSafe natively (api.typesafe.ai) and
// OpenRouter's alpha decisions endpoint for OpenRouter-hosted decisions models.
//
// The request is a model-rewriting passthrough: the gateway strips its own
// model prefix and forwards `state`, `questions`, the upstream `answers` and
// `usage` untouched, exactly like OmniRoute's /v1/systemone handler.
package systemone

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const (
	// TypeSafeBaseURL is the native decisions service.
	TypeSafeBaseURL = "https://api.typesafe.ai"
	// TypeSafePath is the decisions path on the native service.
	TypeSafePath = "/v1/systemone"
	// TypeSafeDefaultModel is the alias TypeSafe answers a bare/missing model with.
	TypeSafeDefaultModel = "jev-latest"

	// OpenRouterDecisionsURL is the alpha decisions endpoint for decisions
	// models hosted by OpenRouter.
	OpenRouterDecisionsURL = "https://openrouter.ai/api/alpha/decisions"

	// MaxResponseBytes bounds the upstream body so a broken decider cannot make
	// the gateway buffer an unbounded answer.
	MaxResponseBytes = 64 << 10

	// DefaultTimeout bounds the whole round trip, body included.
	DefaultTimeout = 8 * time.Second
)

// Backend identifies which decisions service answers a model id.
type Backend string

const (
	// BackendTypeSafe is the native TypeSafe System One service.
	BackendTypeSafe Backend = "typesafe"
	// BackendOpenRouter is OpenRouter's alpha decisions endpoint.
	BackendOpenRouter Backend = "openrouter"
)

// Target is a client model id resolved onto the backend that serves it.
type Target struct {
	Backend    Backend
	ProviderID string
	URL        string
	Model      string
}

// Spec is the resolved outbound endpoint of one decision call.
type Spec struct {
	ProviderID string
	// URL is the decision endpoint; use Endpoint to build it from a base.
	URL string
	// Credential is the provider API key.
	Credential string
	// AuthHeader is the catalog auth scheme ("bearer", "x-api-key", ...).
	AuthHeader string
}

// Request is one typed-decision request. State and Questions are forwarded
// verbatim: the upstream owns their shape (state is a string or an object,
// questions maps ids to noul/choice/score question objects).
type Request struct {
	Model     string
	State     json.RawMessage
	Questions json.RawMessage
}

// UpstreamError is a non-2xx answer from the decisions service.
type UpstreamError struct {
	StatusCode int
	Message    string
}

func (e *UpstreamError) Error() string {
	return fmt.Sprintf("system one: %s (status %d)", e.Message, e.StatusCode)
}

// ErrInvalidResponse reports an upstream body that is not a decision envelope.
var ErrInvalidResponse = errors.New("system one: upstream returned no answers")

var modelID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,199}$`)

var httpClient = &http.Client{
	Timeout: DefaultTimeout,
	// Decisions are never redirected: a 3xx is a failure, not a new target.
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func validModel(id string) bool {
	return modelID.MatchString(id) && !strings.Contains(id, "..")
}

// ResolveModel maps a client model id to the backend OmniRoute selects:
//
//	typesafe/<model>            → native TypeSafe   (model <model>)
//	jev-latest / (no model)     → native TypeSafe   (default alias)
//	jev-1.13, jev-preview, ...  → native TypeSafe   (verbatim)
//	openrouter/<vendor>/<model> → OpenRouter alpha decisions (model verbatim)
func ResolveModel(model string) (Target, error) {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" || trimmed == TypeSafeDefaultModel {
		return Target{
			Backend:    BackendTypeSafe,
			ProviderID: "typesafe",
			URL:        TypeSafeBaseURL + TypeSafePath,
			Model:      TypeSafeDefaultModel,
		}, nil
	}
	if strings.HasPrefix(trimmed, "typesafe/") {
		id := strings.TrimSpace(strings.TrimPrefix(trimmed, "typesafe/"))
		if !validModel(id) {
			return Target{}, fmt.Errorf("invalid decisions model %q", model)
		}
		return Target{
			Backend:    BackendTypeSafe,
			ProviderID: "typesafe",
			URL:        TypeSafeBaseURL + TypeSafePath,
			Model:      id,
		}, nil
	}
	if strings.HasPrefix(trimmed, "openrouter/") {
		id := strings.TrimSpace(strings.TrimPrefix(trimmed, "openrouter/"))
		if !validModel(id) {
			return Target{}, fmt.Errorf("invalid decisions model %q", model)
		}
		return Target{
			Backend:    BackendOpenRouter,
			ProviderID: "openrouter",
			URL:        OpenRouterDecisionsURL,
			Model:      id,
		}, nil
	}
	if strings.HasPrefix(trimmed, "jev-") || strings.HasPrefix(trimmed, "jev.") || trimmed == "jev" {
		if !validModel(trimmed) {
			return Target{}, fmt.Errorf("invalid decisions model %q", model)
		}
		return Target{
			Backend:    BackendTypeSafe,
			ProviderID: "typesafe",
			URL:        TypeSafeBaseURL + TypeSafePath,
			Model:      trimmed,
		}, nil
	}
	return Target{}, fmt.Errorf(
		"unknown decisions model %q: use \"typesafe/<model>\", a bare jev-* alias, or "+
			"\"openrouter/<vendor>/<model>\"", model)
}

// Endpoint resolves a configured base URL to the decision URL of a backend. An
// empty base yields the backend default; a chat-style base such as
// https://api.typesafe.ai/v1 is normalized to the decisions path.
func Endpoint(backend Backend, base string) string {
	base = strings.TrimSpace(strings.TrimRight(base, "/"))
	path := TypeSafePath
	if backend == BackendOpenRouter {
		path = "/api/alpha/decisions"
	}
	if base == "" {
		if backend == BackendOpenRouter {
			return OpenRouterDecisionsURL
		}
		return TypeSafeBaseURL + TypeSafePath
	}
	if strings.HasSuffix(base, path) {
		return base
	}
	if backend == BackendOpenRouter {
		// An OpenAI-compatible chat base is never the decisions endpoint.
		return OpenRouterDecisionsURL
	}
	base = strings.TrimSuffix(base, "/v1")
	return base + path
}

// Decide performs one System One round trip and returns the validated upstream
// envelope (answers, calibrated probabilities and usage untouched).
func Decide(ctx context.Context, spec Spec, req Request) (json.RawMessage, error) {
	if strings.TrimSpace(spec.URL) == "" {
		return nil, fmt.Errorf("system one: provider %q has no decision endpoint", spec.ProviderID)
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = TypeSafeDefaultModel
	}
	if len(req.State) == 0 || string(req.State) == "null" {
		return nil, errors.New("system one: state is required")
	}
	if len(req.Questions) == 0 || string(req.Questions) == "null" {
		return nil, errors.New("system one: questions are required")
	}

	payload, err := json.Marshal(struct {
		Model     string          `json:"model"`
		State     json.RawMessage `json:"state"`
		Questions json.RawMessage `json:"questions"`
	}{Model: model, State: req.State, Questions: req.Questions})
	if err != nil {
		return nil, fmt.Errorf("system one: encode request: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, DefaultTimeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, spec.URL, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("system one: build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	if spec.Credential != "" {
		switch strings.ToLower(strings.TrimSpace(spec.AuthHeader)) {
		case "x-api-key":
			httpReq.Header.Set("x-api-key", spec.Credential)
		case "authorization-key":
			httpReq.Header.Set("Authorization-Key", spec.Credential)
		default:
			httpReq.Header.Set("Authorization", "Bearer "+spec.Credential)
		}
	}

	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("system one: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("system one: read response: %w", err)
	}
	if len(body) > MaxResponseBytes {
		return nil, fmt.Errorf("system one: response exceeded %d bytes", MaxResponseBytes)
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &UpstreamError{StatusCode: resp.StatusCode, Message: upstreamMessage(body)}
	}

	var envelope struct {
		Answers json.RawMessage `json:"answers"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, ErrInvalidResponse
	}
	var answers map[string]json.RawMessage
	if len(envelope.Answers) == 0 || json.Unmarshal(envelope.Answers, &answers) != nil || len(answers) == 0 {
		return nil, ErrInvalidResponse
	}
	return json.RawMessage(body), nil
}

// upstreamMessage extracts the documented error text without echoing the body
// wholesale (an upstream can reflect the prompt or the key).
func upstreamMessage(body []byte) string {
	var envelope struct {
		Message string `json:"message"`
		Error   struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err == nil {
		if envelope.Error.Message != "" {
			return truncate(envelope.Error.Message)
		}
		if envelope.Message != "" {
			return truncate(envelope.Message)
		}
	}
	return "upstream rejected the decision request"
}

func truncate(text string) string {
	const limit = 500
	text = strings.TrimSpace(text)
	if len(text) > limit {
		return text[:limit]
	}
	return text
}
