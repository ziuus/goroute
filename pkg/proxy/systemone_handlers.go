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
	"github.com/ziuus/goroute/pkg/systemone"
)

func (s *Server) registerSystemOneRoutes() {
	// System One typed decisions (TypeSafe, OpenRouter alpha, Cloudflare
	// Workers AI, local Ollama). Decisions models never join chat routing: they
	// answer noul/choice/score questions with calibrated probabilities.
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

	target, err := systemone.ResolveModel(req.Model)
	if err != nil {
		var bad *systemone.RequestError
		if errors.As(err, &bad) {
			writeSystemOneError(w, bad.Status, "invalid_request_error", bad.Message)
			return
		}
		writeSystemOneError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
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
	cfg, _ := config.Load(s.cfgPath)
	if cfg == nil {
		cfg = &config.Config{}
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
		writeSystemOneError(w, http.StatusUnauthorized, "authentication_error",
			"No active credentials for provider: "+chosen.ID)
		return
	}

	spec := systemone.Spec{
		ProviderID: chosen.ID,
		Backend:    target.Backend,
		Credential: credential,
		AuthHeader: "bearer",
	}
	switch target.Backend {
	case systemone.BackendCloudflare:
		spec.URL = base
		spec.AccountID = headerValue(chosen.Headers, "account_id", "account-id")
	case systemone.BackendOllamaLocal:
		spec.URL = base
	default:
		spec.URL = systemone.Endpoint(target.Backend, base)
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

// handleSystemOneModels lists the decisions-capable models, as OmniRoute's
// /v1/systemone/models does. Flag-gated backends appear only when enabled; a
// configured local Ollama contributes the models it has installed.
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
	add := func(provider, id string) {
		full := provider + "/" + strings.TrimSpace(id)
		if strings.TrimSpace(id) == "" || seen[full] {
			return
		}
		seen[full] = true
		data = append(data, model{ID: full, Object: "model", Type: "decisions", Provider: provider, APIFormat: "systemone"})
	}

	for _, e := range catalog.All() {
		if e.Type != "systemone" {
			continue
		}
		for _, name := range e.Models {
			add(e.ID, name)
		}
	}
	if !seen["typesafe/"+systemone.TypeSafeDefaultModel] {
		add("typesafe", systemone.TypeSafeDefaultModel)
	}
	if systemone.BackendEnabled(systemone.BackendCloudflare) {
		for id := range systemone.CloudflareDecisionModels {
			add("cloudflare-ai", id)
		}
	}
	if systemone.BackendEnabled(systemone.BackendOllamaLocal) {
		cfg, _ := config.Load(s.cfgPath)
		if cfg != nil {
			if chosen := findConfiguredProvider(cfg, "ollama-local"); chosen != nil {
				if names, err := systemone.ListOllamaModels(r.Context(), chosen.BaseURL); err == nil {
					for _, name := range names {
						add("ollama-local", name)
					}
				}
			}
		}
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
