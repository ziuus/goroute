package proxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/ziuus/goroute/pkg/config"
	"github.com/ziuus/goroute/pkg/decisions"
)

func (s *Server) registerDecisionsRoutes() {
	// Native OpenAI Decisions (#18838). Its own wire format: never translated
	// to or from chat, never registered in the chat router.
	s.mux.Post("/v1/decisions", s.handleDecisions)
	s.mux.Post("/api/v1/decisions", s.handleDecisions)
}

func writeDecisionsError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"error": map[string]interface{}{"message": message, "type": "invalid_request_error"},
	})
}

func (s *Server) handleDecisions(w http.ResponseWriter, r *http.Request) {
	// A declared oversized body is refused before anything reads it.
	if r.ContentLength > decisions.MaxRequestBytes {
		writeDecisionsError(w, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("Decisions request body exceeds %d bytes", decisions.MaxRequestBytes))
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, decisions.MaxRequestBytes+1))
	if err != nil {
		writeDecisionsError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	if len(raw) > decisions.MaxRequestBytes {
		writeDecisionsError(w, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("Decisions request body exceeds %d bytes", decisions.MaxRequestBytes))
		return
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil {
		writeDecisionsError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	if err := decisions.Validate(body); err != nil {
		var bad *decisions.RequestError
		if errors.As(err, &bad) {
			writeDecisionsError(w, bad.Status, bad.Message)
			return
		}
		writeDecisionsError(w, http.StatusBadRequest, err.Error())
		return
	}
	var requested string
	_ = json.Unmarshal(body["model"], &requested)
	target, err := decisions.ResolveModel(requested)
	if err != nil {
		var bad *decisions.RequestError
		if errors.As(err, &bad) {
			writeDecisionsError(w, bad.Status, bad.Message)
			return
		}
		writeDecisionsError(w, http.StatusBadRequest, err.Error())
		return
	}

	cfg, _ := config.Load(s.cfgPath)
	if cfg == nil {
		cfg = &config.Config{}
	}
	chosen := findConfiguredProvider(cfg, decisions.ProviderID)
	if chosen == nil {
		writeDecisionsError(w, http.StatusBadRequest,
			"No active credentials for provider: "+decisions.ProviderID)
		return
	}
	credential := chosen.APIKey
	if credential == "" && len(chosen.Accounts) > 0 {
		credential = chosen.Accounts[0].APIKey
		if credential == "" {
			credential = chosen.Accounts[0].AccessToken
		}
	}
	if credential == "" {
		writeDecisionsError(w, http.StatusBadRequest,
			"No active credentials for provider: "+decisions.ProviderID)
		return
	}
	if decisions.IsSelfGateway(chosen.BaseURL, cfg.Server.Port) {
		writeDecisionsError(w, http.StatusBadRequest,
			"The openai connection base URL is not usable for Decisions "+
				"(http(s) only, no credentials, query or fragment, not this gateway)")
		return
	}
	endpoint, err := decisions.Endpoint(chosen.BaseURL)
	if err != nil {
		var bad *decisions.RequestError
		if errors.As(err, &bad) {
			writeDecisionsError(w, bad.Status, bad.Message)
			return
		}
		writeDecisionsError(w, http.StatusBadRequest, err.Error())
		return
	}

	out, err := decisions.Decide(r.Context(), decisions.Spec{
		ProviderID: decisions.ProviderID,
		URL:        endpoint,
		Credential: credential,
	}, body, target)
	if err != nil {
		var upstream *decisions.UpstreamError
		if errors.As(err, &upstream) {
			writeDecisionsError(w, upstream.StatusCode, upstream.Message)
			return
		}
		writeDecisionsError(w, http.StatusBadGateway, err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}
