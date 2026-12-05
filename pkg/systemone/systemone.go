// Package systemone implements OmniRoute's System One typed-decision wire.
//
// POST {base}/v1/systemone takes a `state` plus a map of typed questions
// (`noul` / `choice` / `score`) and answers with calibrated probabilities.
// Four backends serve it, selected by the model id and gated like OmniRoute:
//
//	typesafe/<model>             api.typesafe.ai (native, always on)
//	jev-* / (no model)           api.typesafe.ai default alias
//	openrouter/<vendor>/<model>  OpenRouter alpha decisions (always on)
//	subq/subq-snap-preview       SubQ decisions (always on)
//	cloudflare-ai/<jev|clef|clef-flash>  Workers AI (SYSTEMONE_CLOUDFLARE_BACKEND_ENABLED)
//	ollama-local/<model>         a local Ollama host (SYSTEMONE_OLLAMA_LOCAL_BACKEND_ENABLED)
//
// The request is a model-rewriting passthrough: the gateway strips its own
// model prefix and forwards `state`, `questions`, the upstream `answers` and
// `usage` untouched. Cloudflare's `{success, result}` envelope is unwrapped so
// every backend answers with the same `{model, answers, usage}` body.
package systemone

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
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

	// SubQBaseURL is SubQ's decisions-only provider base; the single model it
	// serves is forwarded to SubQBaseURL + TypeSafePath.
	SubQBaseURL = "https://api.subq.ai"
	// SubQDefaultModel is the only model SubQ's registry entry advertises.
	SubQDefaultModel = "subq-snap-preview"

	// CloudflareAPIBase is the Workers AI account base. The account id and the
	// per-model path are appended per request.
	CloudflareAPIBase = "https://api.cloudflare.com/client/v4/accounts"

	// OllamaDefaultBaseURL is a stock local Ollama's OpenAI-compatible base.
	OllamaDefaultBaseURL = "http://localhost:11434/v1"

	// FlagCloudflareBackend is OmniRoute's default-off flag for the Workers AI
	// decisions backend.
	FlagCloudflareBackend = "SYSTEMONE_CLOUDFLARE_BACKEND_ENABLED"
	// FlagOllamaLocalBackend is OmniRoute's default-off flag for the local
	// Ollama decisions backend.
	FlagOllamaLocalBackend = "SYSTEMONE_OLLAMA_LOCAL_BACKEND_ENABLED"

	// MaxResponseBytes bounds the upstream body so a broken decider cannot make
	// the gateway buffer an unbounded answer.
	MaxResponseBytes = 64 << 10

	// DefaultTimeout bounds the whole round trip, body included.
	DefaultTimeout = 8 * time.Second

	// OllamaTextBodyMaxBytes / OllamaImageBodyMaxBytes mirror OmniRoute's
	// request caps for the local decisions wire.
	OllamaTextBodyMaxBytes  = 64 << 10
	OllamaImageBodyMaxBytes = 32 << 20
)

// Backend identifies which decisions service answers a model id.
type Backend string

const (
	// BackendTypeSafe is the native TypeSafe System One service.
	BackendTypeSafe Backend = "typesafe"
	// BackendOpenRouter is OpenRouter's alpha decisions endpoint.
	BackendOpenRouter Backend = "openrouter"
	// BackendSubQ is SubQ's decisions-only service.
	BackendSubQ Backend = "subq"
	// BackendCloudflare is Cloudflare Workers AI (Jev on AI Gateway, Clef on
	// Workers AI neurons).
	BackendCloudflare Backend = "cloudflare"
	// BackendOllamaLocal is a local Ollama host serving /v1/systemone.
	BackendOllamaLocal Backend = "ollama-local"
	// BackendCustom is a user-configured System One node
	// (type "systemone-compatible") reached through its prefix.
	BackendCustom Backend = "custom"
)

// NodeType is the provider type of a configured System One node, mirroring
// OmniRoute's SYSTEM_ONE_NODE_TYPE.
const NodeType = "systemone-compatible"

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
	// Backend selects the wire shape; the zero value is the plain
	// `{model, state, questions}` body (TypeSafe and OpenRouter).
	Backend Backend
	// URL is the decision endpoint for http backends, or the connection's base
	// URL for ollama-local (normalized by OllamaURL).
	URL string
	// Credential is the provider API key / token.
	Credential string
	// AuthHeader is the catalog auth scheme ("bearer", "x-api-key", ...).
	AuthHeader string
	// AccountID is the Cloudflare Workers AI account id (32 lowercase hex).
	AccountID string
}

// Request is one typed-decision request. State and Questions are forwarded
// verbatim: the upstream owns their shape (state is a string or an object,
// questions maps ids to noul/choice/score question objects).
type Request struct {
	Model     string
	State     json.RawMessage
	Questions json.RawMessage
	// Images and KeepAlive are Ollama-local extras, forwarded verbatim.
	Images    json.RawMessage
	KeepAlive json.RawMessage
	// UnsupportedFields names chat sampling fields the caller sent; the
	// ollama-local contract rejects them before any upstream call.
	UnsupportedFields []string
}

// UpstreamError is a non-2xx answer from the decisions service.
type UpstreamError struct {
	StatusCode int
	Message    string
}

func (e *UpstreamError) Error() string {
	return fmt.Sprintf("system one: %s (status %d)", e.Message, e.StatusCode)
}

// RequestError is a caller-side rejection (bad model, disabled backend,
// unsupported field) carrying the status and message the route returns.
type RequestError struct {
	Status  int
	Message string
}

func (e *RequestError) Error() string { return e.Message }

// ErrInvalidResponse reports an upstream body that is not a decision envelope.
var ErrInvalidResponse = errors.New("system one: upstream returned no answers")

var modelID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,199}$`)
var cloudflareAccountID = regexp.MustCompile(`^[a-f0-9]{32}$`)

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

// CloudflareDecisionModels is the allow-list of public decisions ids and the
// Workers AI model each one runs. The id becomes part of the request path, so
// it is never taken from the client.
var CloudflareDecisionModels = map[string]string{
	"jev":        "typesafe/jev",
	"clef":       "clef",
	"clef-flash": "clef-flash",
}

// BackendEnabled reports whether a backend is switched on. TypeSafe and
// OpenRouter are always available; Cloudflare and local Ollama follow
// OmniRoute's default-off flags, read from the same env names. An unreadable
// or absent flag keeps the backend refused (fail closed).
func BackendEnabled(backend Backend) bool {
	switch backend {
	case BackendCloudflare:
		return flagEnabled(FlagCloudflareBackend)
	case BackendOllamaLocal:
		return flagEnabled(FlagOllamaLocalBackend)
	}
	return true
}

func flagEnabled(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// FlagForBackend names the env flag that enables a backend, or "" when the
// backend is always available.
func FlagForBackend(backend Backend) string {
	switch backend {
	case BackendCloudflare:
		return FlagCloudflareBackend
	case BackendOllamaLocal:
		return FlagOllamaLocalBackend
	}
	return ""
}

// ResolveModel maps a client model id to the backend OmniRoute selects:
//
//	typesafe/<model>             → native TypeSafe   (model <model>)
//	jev-latest / (no model)      → native TypeSafe   (default alias)
//	jev-1.13, jev-preview, ...   → native TypeSafe   (verbatim)
//	openrouter/<vendor>/<model>  → OpenRouter alpha decisions (model verbatim)
//	cloudflare-ai/jev|clef|clef-flash (alias cf/) → Workers AI
//	ollama-local/<model>         → local Ollama (model <model>)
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
			return Target{}, &RequestError{Status: http.StatusBadRequest, Message: fmt.Sprintf("invalid decisions model %q", model)}
		}
		return Target{
			Backend:    BackendTypeSafe,
			ProviderID: "typesafe",
			URL:        TypeSafeBaseURL + TypeSafePath,
			Model:      id,
		}, nil
	}
	if trimmed == "subq/"+SubQDefaultModel {
		return Target{
			Backend:    BackendSubQ,
			ProviderID: "subq",
			URL:        SubQBaseURL + TypeSafePath,
			Model:      SubQDefaultModel,
		}, nil
	}
	if strings.HasPrefix(trimmed, "openrouter/") {
		id := strings.TrimSpace(strings.TrimPrefix(trimmed, "openrouter/"))
		if !validModel(id) {
			return Target{}, &RequestError{Status: http.StatusBadRequest, Message: fmt.Sprintf("invalid decisions model %q", model)}
		}
		return Target{
			Backend:    BackendOpenRouter,
			ProviderID: "openrouter",
			URL:        OpenRouterDecisionsURL,
			Model:      id,
		}, nil
	}
	for _, prefix := range []string{"cloudflare-ai/", "cf/"} {
		if !strings.HasPrefix(trimmed, prefix) {
			continue
		}
		id := strings.TrimSpace(strings.TrimPrefix(trimmed, prefix))
		upstream, ok := CloudflareDecisionModels[id]
		if !ok {
			return Target{}, &RequestError{
				Status:  http.StatusBadRequest,
				Message: fmt.Sprintf("unknown decisions model %q: Cloudflare Workers AI serves jev, clef and clef-flash", model),
			}
		}
		return Target{
			Backend:    BackendCloudflare,
			ProviderID: "cloudflare-ai",
			URL:        CloudflareAPIBase,
			Model:      upstream,
		}, nil
	}
	if strings.HasPrefix(trimmed, "ollama-local/") {
		id := strings.TrimSpace(strings.TrimPrefix(trimmed, "ollama-local/"))
		if !validModel(id) {
			return Target{}, &RequestError{Status: http.StatusBadRequest, Message: fmt.Sprintf("invalid decisions model %q", model)}
		}
		return Target{
			Backend:    BackendOllamaLocal,
			ProviderID: "ollama-local",
			URL:        OllamaDefaultBaseURL,
			Model:      id,
		}, nil
	}
	if strings.HasPrefix(trimmed, "jev-") || strings.HasPrefix(trimmed, "jev.") || trimmed == "jev" {
		if !validModel(trimmed) {
			return Target{}, &RequestError{Status: http.StatusBadRequest, Message: fmt.Sprintf("invalid decisions model %q", model)}
		}
		return Target{
			Backend:    BackendTypeSafe,
			ProviderID: "typesafe",
			URL:        TypeSafeBaseURL + TypeSafePath,
			Model:      trimmed,
		}, nil
	}
	return Target{}, &RequestError{
		Status: http.StatusBadRequest,
		Message: fmt.Sprintf(
			"unknown decisions model %q: use \"typesafe/<model>\", a bare jev-* alias, "+
				"\"openrouter/<vendor>/<model>\", \"subq/subq-snap-preview\", "+
				"\"cloudflare-ai/<jev|clef|clef-flash>\" (needs the %s feature flag), "+
				"\"ollama-local/<model>\" (needs the %s feature flag), "+
				"or \"<prefix>/<model>\" for a configured System One node",
			model, FlagCloudflareBackend, FlagOllamaLocalBackend),
	}
}

// Endpoint resolves a configured base URL to the decision URL of a backend. An
// empty base yields the backend default; a chat-style base such as
// https://api.typesafe.ai/v1 is normalized to the decisions path.
func Endpoint(backend Backend, base string) string {
	base = strings.TrimSpace(strings.TrimRight(base, "/"))
	if backend == BackendSubQ {
		// SubQ has one decisions endpoint; a connection row never changes it.
		return SubQBaseURL + TypeSafePath
	}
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

// CloudflareRequest builds the Workers AI URL and body for one decision.
//
//	typesafe/jev  POST {accounts}/{id}/ai/run
//	              { model: "typesafe/jev", input: { state, questions } }
//	clef[-flash]  POST {accounts}/{id}/ai/run/@cf/cloudflare/{model}
//	              { model, state, questions }
func CloudflareRequest(base, accountID string, req Request) (string, []byte, error) {
	if !cloudflareAccountID.MatchString(strings.TrimSpace(accountID)) {
		return "", nil, &RequestError{
			Status: http.StatusBadRequest,
			Message: "Provider cloudflare-ai needs a valid Account ID (32 lowercase hex characters) " +
				"in its connection settings (headers.account_id)",
		}
	}
	if strings.TrimSpace(req.Model) == "" {
		return "", nil, &RequestError{Status: http.StatusBadRequest, Message: "cloudflare decisions model is required"}
	}
	base = strings.TrimSpace(strings.TrimRight(base, "/"))
	if base == "" {
		base = CloudflareAPIBase
	}
	run := base + "/" + strings.TrimSpace(accountID) + "/ai/run"

	var (
		endpoint string
		payload  []byte
		err      error
	)
	if req.Model == "typesafe/jev" {
		endpoint = run
		payload, err = json.Marshal(struct {
			Model string `json:"model"`
			Input struct {
				State     json.RawMessage `json:"state"`
				Questions json.RawMessage `json:"questions"`
			} `json:"input"`
		}{Model: req.Model, Input: struct {
			State     json.RawMessage `json:"state"`
			Questions json.RawMessage `json:"questions"`
		}{State: req.State, Questions: req.Questions}})
	} else {
		endpoint = run + "/@cf/cloudflare/" + req.Model
		payload, err = decisionPayload(req.Model, req)
	}
	if err != nil {
		return "", nil, fmt.Errorf("system one: encode Cloudflare request: %w", err)
	}
	return endpoint, payload, nil
}

// unwrapCloudflare turns `{success, result}` into the native
// `{model, answers, usage}` body. A 200 without a usable result is a 502, as
// OmniRoute reports it.
func unwrapCloudflare(raw []byte) (json.RawMessage, error) {
	var envelope struct {
		Success bool            `json:"success"`
		Result  json.RawMessage `json:"result"`
		Errors  []struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, ErrInvalidResponse
	}
	if !envelope.Success || len(envelope.Result) == 0 {
		message := "Cloudflare returned no decision result"
		if len(envelope.Errors) > 0 && envelope.Errors[0].Message != "" {
			message = truncate(envelope.Errors[0].Message)
		}
		return nil, &UpstreamError{StatusCode: http.StatusBadGateway, Message: message}
	}
	var native map[string]json.RawMessage
	if err := json.Unmarshal(envelope.Result, &native); err != nil {
		return nil, ErrInvalidResponse
	}
	if string(native["state"]) == `"Completed"` {
		var inner map[string]json.RawMessage
		if err := json.Unmarshal(native["result"], &inner); err != nil {
			return nil, ErrInvalidResponse
		}
		native = inner
	}
	if len(native["answers"]) == 0 {
		return nil, &UpstreamError{StatusCode: http.StatusBadGateway, Message: "Cloudflare returned no decision result"}
	}
	return json.Marshal(native)
}

// OllamaURL normalizes a local Ollama connection's base URL into its
// `/v1/systemone` decision URL. A chat-style base (`…/v1`,
// `…/v1/chat/completions`, `…/api/chat`, a bare host) is accepted; Ollama
// cloud is refused because it does not serve System One.
func OllamaURL(base string) (string, error) {
	base = strings.TrimSpace(base)
	if base == "" {
		base = OllamaDefaultBaseURL
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", &RequestError{Status: http.StatusBadRequest, Message: "Invalid ollama-local base URL"}
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", &RequestError{Status: http.StatusBadRequest, Message: "Invalid ollama-local base URL: only http(s) is supported"}
	}
	if u.User != nil {
		return "", &RequestError{Status: http.StatusBadRequest, Message: "Invalid ollama-local base URL: embedded credentials are not allowed"}
	}
	host := strings.ToLower(u.Hostname())
	if host == "ollama.com" || strings.HasSuffix(host, ".ollama.com") {
		return "", &RequestError{
			Status:  http.StatusBadRequest,
			Message: "Ollama cloud does not support System One; configure a local Ollama connection",
		}
	}
	if IsMetadataHost(host) {
		return "", &RequestError{Status: http.StatusBadRequest, Message: "Invalid ollama-local base URL: cloud metadata hosts are blocked"}
	}

	path := strings.TrimRight(u.Path, "/")
	for _, suffix := range []string{"/chat/completions", "/completions", "/embeddings", "/systemone"} {
		if strings.HasSuffix(strings.ToLower(path), suffix) {
			path = path[:len(path)-len(suffix)]
			break
		}
	}
	if strings.HasSuffix(strings.ToLower(path), "/api/chat") {
		path = path[:len(path)-len("/api/chat")]
	}
	if strings.HasSuffix(strings.ToLower(path), "/v1") {
		path = path[:len(path)-len("/v1")]
	}
	u.Path = path + TypeSafePath
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

var nodePrefix = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// SplitCustomModel splits a `<prefix>/<model>` decisions id for a
// user-configured System One node. Built-in prefixes are excluded because
// ResolveModel owns them; the caller must still resolve the prefix against
// configured nodes and never against a client-supplied URL.
func SplitCustomModel(model string) (prefix, upstream string, ok bool) {
	trimmed := strings.TrimSpace(model)
	separator := strings.Index(trimmed, "/")
	if separator <= 0 || separator == len(trimmed)-1 {
		return "", "", false
	}
	prefix = strings.TrimSpace(trimmed[:separator])
	upstream = strings.TrimSpace(trimmed[separator+1:])
	switch strings.ToLower(prefix) {
	case "typesafe", "openrouter", "cloudflare-ai", "cf", "ollama-local", "openai":
		return "", "", false
	}
	if !nodePrefix.MatchString(strings.ToLower(prefix)) || !validModel(upstream) {
		return "", "", false
	}
	return prefix, upstream, true
}

// CustomEndpoint normalizes a configured System One node's base URL into its
// `/v1/systemone` URL. A base with credentials, a query, a fragment or a
// non-http(s) scheme, or one pointing at a metadata host, is refused so a key
// is never sent there.
func CustomEndpoint(base string) (string, error) {
	raw := strings.TrimSpace(base)
	if raw == "" {
		return "", &RequestError{Status: http.StatusBadRequest, Message: "The System One node has no usable base URL"}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" || IsMetadataHost(u.Hostname()) {
		return "", &RequestError{Status: http.StatusBadRequest, Message: "Invalid or blocked System One base URL"}
	}
	path := strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(strings.ToLower(path), "/systemone") {
		path = strings.TrimSuffix(path, "/v1")
		path += TypeSafePath
	}
	u.Path = path
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

// IsMetadataHost reports whether a host is a cloud metadata endpoint, which an
// upstream URL must never reach.
func IsMetadataHost(host string) bool {
	switch strings.ToLower(host) {
	case "169.254.169.254", "100.100.100.200", "metadata.google.internal", "metadata.goog":
		return true
	}
	return false
}

var ollamaUnsupportedFields = []string{"stream", "tools", "temperature", "top_p", "max_tokens"}
var rawBase64 = regexp.MustCompile(`^[A-Za-z0-9+/]+={0,2}$`)

// buildOllamaBody applies Ollama's narrower contract to a decision request and
// builds the upstream body: at most 64 questions, 2–26 candidates per
// choice/score question, no chat sampling fields, raw base64 images only, and
// OmniRoute's body caps.
func buildOllamaBody(req Request) ([]byte, error) {
	if strings.TrimSpace(req.Model) == "" {
		return nil, &RequestError{Status: http.StatusBadRequest, Message: "ollama-local decisions model is required"}
	}
	var questions map[string]json.RawMessage
	if err := json.Unmarshal(req.Questions, &questions); err != nil || len(questions) == 0 {
		return nil, &RequestError{Status: http.StatusBadRequest, Message: "questions must contain at least one question"}
	}
	if len(questions) > 64 {
		return nil, &RequestError{Status: http.StatusBadRequest, Message: "Ollama questions must contain 1–64 fields"}
	}
	for name, raw := range questions {
		var question struct {
			Type     string          `json:"type"`
			Criteria json.RawMessage `json:"criteria"`
		}
		if json.Unmarshal(raw, &question) != nil {
			continue
		}
		count := -1
		switch question.Type {
		case "choice":
			var criteria map[string]json.RawMessage
			if json.Unmarshal(question.Criteria, &criteria) == nil {
				count = len(criteria)
			}
		case "score":
			var criteria []json.RawMessage
			if json.Unmarshal(question.Criteria, &criteria) == nil {
				count = len(criteria)
			}
		}
		if count >= 0 && (count < 2 || count > 26) {
			return nil, &RequestError{
				Status:  http.StatusBadRequest,
				Message: fmt.Sprintf("%s.criteria must contain 2–26 candidates for ollama-local", name),
			}
		}
	}
	for _, field := range ollamaUnsupportedFields {
		for _, sent := range req.UnsupportedFields {
			if sent == field {
				return nil, &RequestError{Status: http.StatusBadRequest, Message: "Ollama System One does not support " + field}
			}
		}
	}

	hasImages := false
	var images []string
	if len(req.Images) > 0 && string(req.Images) != "null" {
		if err := json.Unmarshal(req.Images, &images); err != nil {
			return nil, &RequestError{Status: http.StatusBadRequest, Message: "images must be raw base64; URLs and data URLs are not supported"}
		}
		for _, image := range images {
			if !isRawBase64(image) {
				return nil, &RequestError{Status: http.StatusBadRequest, Message: "images must be raw base64; URLs and data URLs are not supported"}
			}
		}
		hasImages = len(images) > 0
	}

	var keepAlive json.RawMessage
	if len(req.KeepAlive) > 0 && string(req.KeepAlive) != "null" {
		var asString string
		var asNumber float64
		if json.Unmarshal(req.KeepAlive, &asString) != nil && json.Unmarshal(req.KeepAlive, &asNumber) != nil {
			return nil, &RequestError{Status: http.StatusBadRequest, Message: "keep_alive must be a duration string or finite number"}
		}
		keepAlive = req.KeepAlive
	}

	body := struct {
		Model     string          `json:"model"`
		State     json.RawMessage `json:"state"`
		Questions json.RawMessage `json:"questions"`
		Images    []string        `json:"images,omitempty"`
		KeepAlive json.RawMessage `json:"keep_alive,omitempty"`
	}{Model: req.Model, State: req.State, Questions: req.Questions, Images: images, KeepAlive: keepAlive}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("system one: encode Ollama request: %w", err)
	}
	maxBytes := OllamaTextBodyMaxBytes
	limit := "64 KiB"
	if hasImages {
		maxBytes = OllamaImageBodyMaxBytes
		limit = "32 MiB with images"
	}
	if len(payload) > maxBytes {
		return nil, &RequestError{Status: http.StatusRequestEntityTooLarge, Message: "Ollama request body must not exceed " + limit}
	}
	return payload, nil
}

func isRawBase64(value string) bool {
	if value == "" || len(value)%4 != 0 || !rawBase64.MatchString(value) {
		return false
	}
	_, err := base64.StdEncoding.DecodeString(value)
	return err == nil
}

// ListOllamaModels asks a local Ollama host which models it has installed
// (`GET /api/tags`), so the decisions catalog can advertise them. It never
// changes state and is bounded like a decision call.
func ListOllamaModels(ctx context.Context, base string) ([]string, error) {
	decisionURL, err := OllamaURL(base)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(decisionURL)
	if err != nil {
		return nil, err
	}
	u.Path = "/api/tags"
	u.RawQuery = ""
	u.Fragment = ""

	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("ollama tags: status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var tags struct {
		Models []struct {
			Name  string `json:"name"`
			Model string `json:"model"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &tags); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(tags.Models))
	for _, m := range tags.Models {
		switch {
		case m.Name != "":
			names = append(names, m.Name)
		case m.Model != "":
			names = append(names, m.Model)
		}
	}
	return names, nil
}

// Decide performs one System One round trip and returns the normalized
// upstream envelope (answers, calibrated probabilities and usage untouched).
func Decide(ctx context.Context, spec Spec, req Request) (json.RawMessage, error) {
	if len(req.State) == 0 || string(req.State) == "null" {
		return nil, &RequestError{Status: http.StatusBadRequest, Message: "state is required"}
	}
	if len(req.Questions) == 0 || string(req.Questions) == "null" {
		return nil, &RequestError{Status: http.StatusBadRequest, Message: "questions are required"}
	}
	if strings.TrimSpace(req.Model) == "" {
		if spec.Backend == BackendTypeSafe || spec.Backend == "" {
			req.Model = TypeSafeDefaultModel
		}
	}

	var (
		endpoint string
		payload  []byte
		err      error
	)
	switch spec.Backend {
	case BackendCloudflare:
		endpoint, payload, err = CloudflareRequest(spec.URL, spec.AccountID, req)
	case BackendOllamaLocal:
		endpoint, err = OllamaURL(spec.URL)
		if err == nil {
			payload, err = buildOllamaBody(req)
		}
	default:
		endpoint = strings.TrimSpace(spec.URL)
		if endpoint == "" {
			err = fmt.Errorf("system one: provider %q has no decision endpoint", spec.ProviderID)
			break
		}
		payload, err = decisionPayload(req.Model, req)
	}
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, DefaultTimeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("system one: build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	// A local Ollama needs no key; send one only when the connection has it.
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

	if spec.Backend == BackendCloudflare {
		return unwrapCloudflare(body)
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

func decisionPayload(model string, req Request) ([]byte, error) {
	payload, err := json.Marshal(struct {
		Model     string          `json:"model"`
		State     json.RawMessage `json:"state"`
		Questions json.RawMessage `json:"questions"`
	}{Model: model, State: req.State, Questions: req.Questions})
	if err != nil {
		return nil, fmt.Errorf("system one: encode request: %w", err)
	}
	return payload, nil
}

// upstreamMessage extracts the documented error text without echoing the body
// wholesale (an upstream can reflect the prompt or the key). Cloudflare wraps
// its message in `errors[0].message`.
func upstreamMessage(body []byte) string {
	var envelope struct {
		Message string `json:"message"`
		Error   struct {
			Message string `json:"message"`
		} `json:"error"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &envelope); err == nil {
		if envelope.Error.Message != "" {
			return truncate(envelope.Error.Message)
		}
		if envelope.Message != "" {
			return truncate(envelope.Message)
		}
		if len(envelope.Errors) > 0 && envelope.Errors[0].Message != "" {
			return truncate(envelope.Errors[0].Message)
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
