package proxy

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/ziuus/goroute/pkg/catalog"
	"github.com/ziuus/goroute/pkg/config"
	searchpkg "github.com/ziuus/goroute/pkg/search"
	"github.com/ziuus/goroute/pkg/webfetch"
	"github.com/ziuus/goroute/pkg/websearch"
)

func (s *Server) registerWebSearchRoutes() {
	// Web Fetch
	s.mux.Post("/v1/web/fetch", s.handleWebFetch)
	s.mux.Post("/api/v1/web/fetch", s.handleWebFetch)

	// Web Map
	s.mux.Post("/v1/web/map", s.handleWebMap)
	s.mux.Post("/api/v1/web/map", s.handleWebMap)

	// Search
	s.mux.Post("/v1/search", s.handleSearch)
	s.mux.Post("/api/v1/search", s.handleSearch)
	s.mux.Get("/v1/search", s.handleSearchGet)
	s.mux.Get("/api/v1/search", s.handleSearchGet)
}

func (s *Server) handleWebFetch(w http.ResponseWriter, r *http.Request) {
	var req websearch.FetchRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	// A named provider runs on its own registry wire (Jina Reader, TinyFish).
	// Without one, the built-in HTML fetcher handles the URL.
	if req.Provider != "" {
		s.providerWebFetch(w, r, req)
		return
	}

	resp, err := websearch.Fetch(r.Context(), req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// providerWebFetch serves the fetch-only catalog providers on /v1/web/fetch,
// using the same provider config and credential resolution as search.
func (s *Server) providerWebFetch(w http.ResponseWriter, r *http.Request, req websearch.FetchRequest) {
	cfg, _ := config.Load(s.cfgPath)
	if cfg == nil {
		cfg = &config.Config{}
	}

	var chosen *config.ProviderConfig
	for i := range cfg.Providers {
		p := &cfg.Providers[i]
		if p.ID == req.Provider {
			chosen = p
			break
		}
		if entry := catalog.FindEntry(req.Provider); entry != nil && entry.Alias != "" && p.ID == entry.Alias {
			chosen = p
			break
		}
	}
	if chosen == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "web-fetch provider " + req.Provider + " is not configured; add it first"})
		return
	}

	entry := catalog.FindEntry(chosen.ID)
	if entry == nil || entry.BaseURL == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "web-fetch provider " + chosen.ID + " has no endpoint in the catalog"})
		return
	}

	base := chosen.BaseURL
	if base == "" {
		base = entry.BaseURL
	}
	credential := chosen.APIKey
	if credential == "" && len(chosen.Accounts) > 0 {
		credential = chosen.Accounts[0].APIKey
		if credential == "" {
			credential = chosen.Accounts[0].AccessToken
		}
	}

	resp, err := webfetch.Fetch(r.Context(), webfetch.Spec{
		ProviderID: chosen.ID,
		BaseURL:    base,
		Credential: credential,
		AuthHeader: entry.AuthHeader,
	}, webfetch.Request{URL: req.URL, Format: req.Format, IncludeMetadata: req.IncludeMetadata})
	if err != nil {
		var upstream *webfetch.UpstreamError
		status := http.StatusBadGateway
		if errors.As(err, &upstream) {
			status = upstream.StatusCode
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "data": resp})
}

func (s *Server) handleWebMap(w http.ResponseWriter, r *http.Request) {
	var req websearch.MapRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	resp, err := websearch.Map(r.Context(), req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	var req websearch.SearchRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	if req.Provider != "" {
		s.providerSearch(w, r, req)
		return
	}

	resp, err := websearch.Search(r.Context(), req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// providerSearch calls a configured registry-backed search provider.
func (s *Server) providerSearch(w http.ResponseWriter, r *http.Request, req websearch.SearchRequest) {
	cfg, _ := config.Load(s.cfgPath)
	if cfg == nil {
		cfg = &config.Config{}
	}

	var chosen *config.ProviderConfig
	for i := range cfg.Providers {
		p := &cfg.Providers[i]
		if p.ID == req.Provider {
			chosen = p
			break
		}
		if entry := catalog.FindEntry(req.Provider); entry != nil && entry.Alias != "" && p.ID == entry.Alias {
			chosen = p
			break
		}
	}
	if chosen == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": map[string]interface{}{
			"message": "search provider " + req.Provider + " is not configured; add it first",
			"type":    "invalid_request_error",
		}})
		return
	}

	entry := catalog.FindEntry(chosen.ID)
	if entry == nil || entry.BaseURL == "" {
		http.Error(w, "search provider "+chosen.ID+" has no endpoint in the catalog", http.StatusBadRequest)
		return
	}

	credential := chosen.APIKey
	if credential == "" && len(chosen.Accounts) > 0 {
		credential = chosen.Accounts[0].APIKey
		if credential == "" {
			credential = chosen.Accounts[0].AccessToken
		}
	}

	spec := searchpkg.Spec{
		ProviderID: chosen.ID,
		BaseURL:    entry.BaseURL,
		AuthHeader: entry.AuthHeader,
	}
	resp, err := searchpkg.Do(r.Context(), spec, credential, searchpkg.Request{
		Query: req.Query, MaxResults: req.MaxResults, SearchType: req.SearchType,
	})
	if err != nil {
		var upstream *searchpkg.UpstreamError
		if errors.As(err, &upstream) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(upstream.StatusCode)
			_, _ = w.Write(upstream.Body)
			return
		}
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleSearchGet(w http.ResponseWriter, r *http.Request) {
	provider := r.URL.Query().Get("provider")
	if provider != "" {
		s.providerSearch(w, r, websearch.SearchRequest{
			Query:      r.URL.Query().Get("q"),
			Provider:   provider,
			MaxResults: 5,
			SearchType: r.URL.Query().Get("search_type"),
		})
		return
	}
	q := r.URL.Query().Get("q")
	if q == "" {
		q = r.URL.Query().Get("query")
	}
	if q == "" {
		http.Error(w, "q parameter is required", http.StatusBadRequest)
		return
	}

	maxResults := 10
	if mr := r.URL.Query().Get("max_results"); mr != "" {
		if n, err := strconv.Atoi(mr); err == nil && n > 0 {
			maxResults = n
		}
	}

	req := websearch.SearchRequest{
		Query:      q,
		Provider:   r.URL.Query().Get("provider"),
		MaxResults: maxResults,
		SearchType: r.URL.Query().Get("search_type"),
	}

	resp, err := websearch.Search(r.Context(), req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}
