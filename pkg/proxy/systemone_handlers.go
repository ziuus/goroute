package proxy

import (
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/ziuus/goroute/pkg/catalog"
	"github.com/ziuus/goroute/pkg/config"
	"github.com/ziuus/goroute/pkg/systemone"
)

func (s *Server) registerSystemOneRoutes() {
	// System One typed decisions (TypeSafe, OpenRouter alpha). Decisions
	// models never join chat routing: they answer noul/choice/score questions
	// with calibrated probabilities.
	s.mux.Post("/v1/systemone", s.handleSystemOne)
	s.mux.Post("/api/v1/systemone", s.handleSystemOne)
	s.mux.Get("/v1/systemone", s.handleSystemOneModels)
	s.mux.Get("/api/v1/systemone", s.handleSystemOneModels)
}

type systemOneRequest struct {
	// Provider optionally names the configured credential row that serves the
	// decision; without it the model prefix selects the provider.
	Provider  string          `json:"provider"`
	Model     string          `json:"model"`
	State     json.RawMessage `json:"state"`
	Questions json.RawMessage `json:"questions"`
}

func writeSystemOneError(w http.ResponseWriter, status int, kind, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"error": map[string]interface{}{"message": message, "type": kind},
	})
}

func (s *Server) handleSystemOne(w http.ResponseWriter, r *http.Request) {
	var req systemOneRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeSystemOneError(w, http.StatusBadRequest, "invalid_request_error", "Invalid JSON body")
		return
	}

	target, err := systemone.ResolveModel(req.Model)
	if err != nil {
		writeSystemOneError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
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

	body, err := systemone.Decide(r.Context(), systemone.Spec{
		ProviderID: chosen.ID,
		URL:        systemone.Endpoint(target.Backend, base),
		Credential: credential,
		AuthHeader: "bearer",
	}, systemone.Request{Model: target.Model, State: req.State, Questions: req.Questions})
	if err != nil {
		var upstream *systemone.UpstreamError
		if errors.As(err, &upstream) {
			writeSystemOneError(w, upstream.StatusCode, "upstream_error", upstream.Message)
			return
		}
		writeSystemOneError(w, http.StatusBadGateway, "upstream_error", err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// handleSystemOneModels lists the decisions-capable catalog models, as
// OmniRoute's GET /v1/systemone does.
func (s *Server) handleSystemOneModels(w http.ResponseWriter, _ *http.Request) {
	type model struct {
		ID       string `json:"id"`
		Object   string `json:"object"`
		Type     string `json:"type"`
		Provider string `json:"provider"`
	}
	seen := map[string]bool{}
	data := []model{}
	for _, e := range catalog.All() {
		if e.Type != "systemone" {
			continue
		}
		for _, name := range e.Models {
			id := e.ID + "/" + strings.TrimSpace(name)
			if seen[id] {
				continue
			}
			seen[id] = true
			data = append(data, model{ID: id, Object: "model", Type: "decisions", Provider: e.ID})
		}
	}
	if len(data) == 0 {
		data = append(data, model{ID: "typesafe/jev-latest", Object: "model", Type: "decisions", Provider: "typesafe"})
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
