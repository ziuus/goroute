package proxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/ziuus/goroute/pkg/catalog"
	"github.com/ziuus/goroute/pkg/config"
	"github.com/ziuus/goroute/pkg/decisions"
	"github.com/ziuus/goroute/pkg/systemone"
)

func (s *Server) registerSystemOneRoutes() {
	// System One typed decisions (TypeSafe, OpenRouter alpha, Cloudflare
	// Workers AI, local Ollama and configured System One nodes). Decisions
	// models never join chat routing: they answer noul/choice/score questions
	// with calibrated probabilities.
	s.mux.Post("/v1/systemone", s.handleSystemOne)
	s.mux.Post("/api/v1/systemone", s.handleSystemOne)
	s.mux.Get("/v1/systemone", s.handleSystemOneModels)
	s.mux.Get("/api/v1/systemone", s.handleSystemOneModels)
	s.mux.Get("/v1/systemone/models", s.handleSystemOneModels)
	s.mux.Get("/api/v1/systemone/models", s.handleSystemOneModels)
}

type systemOneRequest struct {
	// Provider optionally names the configured credential row that serves the
	// decision; without it the model prefix selects the provider.
	Provider  string          `json:"provider"`
	Model     string          `json:"model"`
	State     json.RawMessage `json:"state"`
	Questions json.RawMessage `json:"questions"`
	Images    json.RawMessage `json:"images"`
	KeepAlive json.RawMessage `json:"keep_alive"`
}

func writeSystemOneError(w http.ResponseWriter, status int, kind, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"error": map[string]interface{}{"message": message, "type": kind},
	})
}

func (s *Server) handleSystemOne(w http.ResponseWriter, r *http.Request) {
	var raw map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
		writeSystemOneError(w, http.StatusBadRequest, "invalid_request_error", "Invalid JSON body")
		return
	}
	var req systemOneRequest
	encoded, _ := json.Marshal(raw)
	_ = json.Unmarshal(encoded, &req)

	cfg, _ := config.Load(s.cfgPath)
	if cfg == nil {
		cfg = &config.Config{}
	}

	target, resolveErr := s.resolveSystemOneTarget(cfg, req.Model)
	if resolveErr != nil {
		var bad *systemone.RequestError
		if errors.As(resolveErr, &bad) {
			writeSystemOneError(w, bad.Status, "invalid_request_error", bad.Message)
			return
		}
		writeSystemOneError(w, http.StatusBadRequest, "invalid_request_error", resolveErr.Error())
		return
	}
	// Default-off backends are refused before any credential lookup, exactly as
	// OmniRoute's decisions route does.
	if !systemone.BackendEnabled(target.Backend) {
		label := "Cloudflare Workers AI"
		if target.Backend == systemone.BackendOllamaLocal {
			label = "local Ollama"
		}
		writeSystemOneError(w, http.StatusBadRequest, "invalid_request_error", fmt.Sprintf(
			"Decisions model %s needs the %s backend, which is off. Enable the %s feature flag to use it.",
			req.Model, label, systemone.FlagForBackend(target.Backend)))
		return
	}
	if len(req.State) == 0 || string(req.State) == "null" {
		writeSystemOneError(w, http.StatusBadRequest, "invalid_request_error", "state is required")
		return
	}
	var questions map[string]json.RawMessage
	if len(req.Questions) == 0 || json.Unmarshal(req.Questions, &questions) != nil || len(questions) == 0 {
		writeSystemOneError(w, http.StatusBadRequest, "invalid_request_error",
			"questions must contain at least one question")
		return
	}

	providerID := target.ProviderID
	if req.Provider != "" {
		providerID = req.Provider
	}
	chosen := findConfiguredProvider(cfg, providerID)
	if chosen == nil {
		writeSystemOneError(w, http.StatusBadRequest, "invalid_request_error",
			"system one provider "+providerID+" is not configured; add it first")
		return
	}

	base := chosen.BaseURL
	if base == "" {
		if entry := catalog.FindEntry(chosen.ID); entry != nil {
			base = entry.BaseURL
		}
	}
	credential := chosen.APIKey
	if credential == "" && len(chosen.Accounts) > 0 {
		credential = chosen.Accounts[0].APIKey
		if credential == "" {
			credential = chosen.Accounts[0].AccessToken
		}
	}
	// A local Ollama needs no key; every other backend refuses an empty one.
	if credential == "" && target.Backend != systemone.BackendOllamaLocal {
		writeSystemOneError(w, http.StatusBadRequest, "invalid_request_error",
			"No active credentials for provider: "+chosen.ID)
		return
	}

	spec := systemone.Spec{
		ProviderID: chosen.ID,
		Backend:    target.Backend,
		Credential: credential,
		AuthHeader: "bearer",
	}
	var endpointErr error
	switch target.Backend {
	case systemone.BackendCloudflare:
		spec.URL = base
		spec.AccountID = headerValue(chosen.Headers, "account_id", "account-id")
	case systemone.BackendOllamaLocal:
		spec.URL = base
	case systemone.BackendCustom:
		// The destination always comes from the configured node, never from the
		// request.
		spec.URL, endpointErr = systemone.CustomEndpoint(base)
	default:
		spec.URL = systemone.Endpoint(target.Backend, base)
	}
	if endpointErr != nil {
		var bad *systemone.RequestError
		if errors.As(endpointErr, &bad) {
			writeSystemOneError(w, bad.Status, "invalid_request_error", bad.Message)
			return
		}
		writeSystemOneError(w, http.StatusBadRequest, "invalid_request_error", endpointErr.Error())
		return
	}

	body, err := systemone.Decide(r.Context(), spec, systemone.Request{
		Model:             target.Model,
		State:             req.State,
		Questions:         req.Questions,
		Images:            req.Images,
		KeepAlive:         req.KeepAlive,
		UnsupportedFields: presentFields(raw, "stream", "tools", "temperature", "top_p", "max_tokens"),
	})
	if err != nil {
		var bad *systemone.RequestError
		if errors.As(err, &bad) {
			writeSystemOneError(w, bad.Status, "invalid_request_error", bad.Message)
			return
		}
		var upstream *systemone.UpstreamError
		if errors.As(err, &upstream) {
			writeSystemOneError(w, upstream.StatusCode, "upstream_error", upstream.Message)
			return
		}
		if errors.Is(err, systemone.ErrInvalidResponse) {
			writeSystemOneError(w, http.StatusBadGateway, "upstream_error", err.Error())
			return
		}
		writeSystemOneError(w, http.StatusInternalServerError, "upstream_error",
			"System One request failed: "+err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// resolveSystemOneTarget resolves a built-in decisions model, then a
// `<prefix>/<model>` id for a configured System One node. A node is never
// resolved from a client-supplied URL: only its configured row is consulted.
func (s *Server) resolveSystemOneTarget(cfg *config.Config, model string) (systemone.Target, error) {
	target, err := systemone.ResolveModel(model)
	if err == nil {
		return target, nil
	}
	if prefix, upstream, ok := systemone.SplitCustomModel(model); ok {
		if node := findSystemOneNode(cfg, prefix); node != nil {
			return systemone.Target{
				Backend:    systemone.BackendCustom,
				ProviderID: node.ID,
				Model:      upstream,
			}, nil
		}
	}
	return target, err
}

// handleSystemOneModels lists the decisions-capable models, as OmniRoute's
// /v1/systemone/models does. Flag-gated backends appear only when enabled; a
// configured local Ollama contributes the models it has installed, and a
// configured openai connection contributes the native Decisions model.
func (s *Server) handleSystemOneModels(w http.ResponseWriter, r *http.Request) {
	type model struct {
		ID        string `json:"id"`
		Object    string `json:"object"`
		Type      string `json:"type"`
		Provider  string `json:"provider"`
		APIFormat string `json:"api_format"`
	}
	seen := map[string]bool{}
	data := []model{}
	add := func(provider, id, apiFormat string) {
		full := provider + "/" + strings.TrimSpace(id)
		if strings.TrimSpace(id) == "" || seen[full] {
			return
		}
		seen[full] = true
		data = append(data, model{ID: full, Object: "model", Type: "decisions", Provider: provider, APIFormat: apiFormat})
	}

	cfg, _ := config.Load(s.cfgPath)
	if cfg == nil {
		cfg = &config.Config{}
	}

	for _, e := range catalog.All() {
		if e.Type != "systemone" {
			continue
		}
		for _, name := range e.Models {
			add(e.ID, name, "systemone")
		}
	}
	if !seen["typesafe/"+systemone.TypeSafeDefaultModel] {
		add("typesafe", systemone.TypeSafeDefaultModel, "systemone")
	}
	// SubQ is decisions-only: its single model is listed while its connection
	// exists, mirroring OmniRoute's active-provider catalog projection.
	if findConfiguredProvider(cfg, "subq") != nil {
		add("subq", systemone.SubQDefaultModel, "systemone")
	}
	if systemone.BackendEnabled(systemone.BackendCloudflare) {
		for id := range systemone.CloudflareDecisionModels {
			add("cloudflare-ai", id, "systemone")
		}
	}
	if systemone.BackendEnabled(systemone.BackendOllamaLocal) {
		if chosen := findConfiguredProvider(cfg, "ollama-local"); chosen != nil {
			if names, err := systemone.ListOllamaModels(r.Context(), chosen.BaseURL); err == nil {
				for _, name := range names {
					add("ollama-local", name, "systemone")
				}
			}
		}
	}
	// Native Decisions models are listed only when their connection exists,
	// mirroring OmniRoute's authorized-catalog projection.
	if findConfiguredProvider(cfg, decisions.ProviderID) != nil {
		add(decisions.ProviderID, decisions.DefaultModelID, "decisions")
	}
	sort.Slice(data, func(i, j int) bool { return data[i].ID < data[j].ID })

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"object": "list", "data": data})
}

// findConfiguredProvider resolves a configured row by id or by its catalog alias.
func findConfiguredProvider(cfg *config.Config, id string) *config.ProviderConfig {
	entry := catalog.FindEntry(id)
	for i := range cfg.Providers {
		p := &cfg.Providers[i]
		if p.ID == id {
			return p
		}
		if entry != nil && entry.Alias != "" && p.ID == entry.Alias {
			return p
		}
	}
	return nil
}

// findSystemOneNode resolves a configured System One node by its prefix
// (headers.prefix, or the row id when no separate prefix is set).
func findSystemOneNode(cfg *config.Config, prefix string) *config.ProviderConfig {
	for i := range cfg.Providers {
		p := &cfg.Providers[i]
		if p.Type != systemone.NodeType {
			continue
		}
		nodePrefix := headerValue(p.Headers, "prefix")
		if nodePrefix == "" {
			nodePrefix = p.ID
		}
		if strings.EqualFold(strings.TrimSpace(nodePrefix), strings.TrimSpace(prefix)) {
			return p
		}
	}
	return nil
}

func headerValue(headers map[string]string, keys ...string) string {
	for _, key := range keys {
		for name, value := range headers {
			if strings.EqualFold(name, key) {
				return strings.TrimSpace(value)
			}
		}
	}
	return ""
}

// presentFields reports which of the named fields the caller actually sent.
func presentFields(raw map[string]json.RawMessage, fields ...string) []string {
	var found []string
	for _, field := range fields {
		if _, ok := raw[field]; ok {
			found = append(found, field)
		}
	}
	return found
}
