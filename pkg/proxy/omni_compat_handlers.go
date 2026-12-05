// OmniRoute-compatible support routes: routing explainability, self-service
// key views, files/media, cloud agents, leases, registered keys, plugin
// manifest, Muse Code catalog and the auto-combo candidate listing.
package proxy

import (
	"bytes"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/ziuus/goroute/pkg/catalog"
	"github.com/ziuus/goroute/pkg/config"
	"github.com/ziuus/goroute/pkg/resilience"
	"github.com/ziuus/goroute/pkg/search"
	"github.com/ziuus/goroute/pkg/websearch"
)

// ─── state ────────────────────────────────────────────────────────────────────

type compatFile struct {
	ID         string
	Filename   string
	Purpose    string
	MimeType   string
	Bytes      int
	OwnerKeyID string
	CreatedAt  time.Time
	ExpiresAt  *time.Time
	Content    []byte
}

type compatMedia struct {
	Content    []byte
	MimeType   string
	OwnerKeyID string
	CreatedAt  time.Time
}

type compatRegisteredKey struct {
	ID             string
	KeyPrefix      string
	Name           string
	Provider       string
	AccountID      string
	IdempotencyKey string
	DailyBudget    int
	HourlyBudget   int
	CreatedAt      time.Time
	ExpiresAt      *time.Time
	RevokedAt      *time.Time
}

type compatLease struct {
	Generation int
	State      string
	Provider   string
	Model      string
	OwnerID    string
	APIKeyID   string
	AcquiredAt time.Time
	RenewedAt  time.Time
	ExpiresAt  time.Time
}

type compatState struct {
	mu         sync.Mutex
	files      map[string]*compatFile
	media      map[string]compatMedia
	regKeys    map[string]*compatRegisteredKey
	leases     map[string]*compatLease
	agentCreds map[string]cloudAgentCredential
	tasks      map[string]*cloudAgentTask
	drilldown  map[string]any
}

func (s *Server) compat() *compatState {
	s.compatOnce.Do(func() {
		s.compatData = &compatState{
			files:      map[string]*compatFile{},
			media:      map[string]compatMedia{},
			regKeys:    map[string]*compatRegisteredKey{},
			leases:     map[string]*compatLease{},
			agentCreds: map[string]cloudAgentCredential{},
			tasks:      map[string]*cloudAgentTask{},
			drilldown:  map[string]any{},
		}
	})
	return s.compatData
}

// ─── errors and auth ──────────────────────────────────────────────────────────

func compatError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": message, "type": "invalid_request_error"},
	})
}

func compatPlainError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": message})
}

func compatJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func rawBearer(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) > 7 && strings.EqualFold(auth[:7], "bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	if key := strings.TrimSpace(r.Header.Get("x-api-key")); key != "" {
		return key
	}
	if key := strings.TrimSpace(r.Header.Get("x-goog-api-key")); key != "" {
		return key
	}
	return ""
}

// compatAuthorize resolves the caller's virtual key. In an open deployment
// (no keys configured) anonymous callers are allowed, matching OmniRoute's
// REQUIRE_API_KEY=false default; otherwise a configured key is required.
func (s *Server) compatAuthorize(r *http.Request) (*config.VirtualKey, bool) {
	if s.keyMgr == nil || !s.keyMgr.HasKeys() {
		return nil, true
	}
	token := rawBearer(r)
	if token == "" {
		return nil, false
	}
	ok, key, _ := s.keyMgr.Validate("Bearer "+token, "")
	if !ok {
		return nil, false
	}
	return key, true
}

func (s *Server) requireSelfService(w http.ResponseWriter, r *http.Request) (*config.VirtualKey, bool) {
	key, ok := s.compatAuthorize(r)
	if !ok {
		compatPlainError(w, http.StatusUnauthorized, "Unauthorized")
		return nil, false
	}
	if key == nil {
		compatPlainError(w, http.StatusUnauthorized, "Unauthorized")
		return nil, false
	}
	return key, true
}

// ─── routing explainability ───────────────────────────────────────────────────

type compatRoutingEvent struct {
	ID         string    `json:"id"`
	Timestamp  time.Time `json:"timestamp"`
	Provider   string    `json:"provider"`
	Model      string    `json:"model"`
	Endpoint   string    `json:"endpoint"`
	Strategy   string    `json:"strategy"`
	Status     int       `json:"status"`
	Outcome    string    `json:"outcome"`
	DurationMs int64     `json:"durationMs"`
	Tokens     int       `json:"tokens"`
	Error      string    `json:"error,omitempty"`
}

func (s *Server) handleRoutingExplain(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.compatAuthorize(r); !ok {
		compatError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			if n < 1 {
				n = 1
			}
			if n > 500 {
				n = 500
			}
			limit = n
		}
	}
	logs := RecentLogs(limit)
	events := make([]compatRoutingEvent, 0, len(logs))
	type agg struct {
		requests, successes int
		latencyMs           int64
	}
	byTarget := map[string]*agg{}
	keys := []string{}
	for _, entry := range logs {
		outcome := "success"
		if entry.StatusCode >= 400 || entry.Error != "" {
			outcome = "error"
		}
		events = append(events, compatRoutingEvent{
			ID: entry.ID, Timestamp: entry.Timestamp, Provider: entry.Provider, Model: entry.Model,
			Endpoint: entry.Endpoint, Strategy: "auto", Status: entry.StatusCode, Outcome: outcome,
			DurationMs: entry.DurationMs, Tokens: entry.Tokens, Error: entry.Error,
		})
		id := entry.Provider + "/" + entry.Model
		a := byTarget[id]
		if a == nil {
			a = &agg{}
			byTarget[id] = a
			keys = append(keys, id)
		}
		a.requests++
		a.latencyMs += entry.DurationMs
		if outcome == "success" {
			a.successes++
		}
	}
	sort.Strings(keys)
	quality := make([]map[string]any, 0, len(keys))
	for _, id := range keys {
		a := byTarget[id]
		rate := 0.0
		if a.requests > 0 {
			rate = float64(a.successes) / float64(a.requests)
		}
		classification := "healthy"
		if rate < 0.5 {
			classification = "unstable"
		} else if rate < 0.9 {
			classification = "degraded"
		}
		parts := strings.SplitN(id, "/", 2)
		quality = append(quality, map[string]any{
			"provider": parts[0], "model": parts[len(parts)-1], "requests": a.requests,
			"successes": a.successes, "failures": a.requests - a.successes,
			"successRate": rate, "avgLatencyMs": a.latencyMs / int64(maxInt(a.requests, 1)),
			"classification": classification,
		})
	}
	w.Header().Set("Cache-Control", "no-store")
	compatJSON(w, http.StatusOK, map[string]any{
		"object": "routing_explain", "sinks": []string{"memory"}, "otelEnabled": false,
		"events": events, "quality": quality,
		"otel": map[string]any{"enabled": false, "spans": 0},
	})
}

// ─── /v1/alpha/search ────────────────────────────────────────────────────────

func (s *Server) handleAlphaSearch(w http.ResponseWriter, r *http.Request) {
	var body map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body == nil {
		compatError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	var commands map[string]json.RawMessage
	if raw, ok := body["commands"]; ok {
		_ = json.Unmarshal(raw, &commands)
	}
	for _, unsupported := range []string{"open", "click", "find", "screenshot"} {
		var list []json.RawMessage
		if raw, ok := commands[unsupported]; ok && json.Unmarshal(raw, &list) == nil && len(list) > 0 {
			compatError(w, http.StatusBadRequest, "Unsupported operation for /v1/alpha/search: "+unsupported)
			return
		}
	}
	type queryItem struct {
		Q       string   `json:"q"`
		Recency int      `json:"recency"`
		Domains []string `json:"domains"`
	}
	var items []queryItem
	if raw, ok := commands["search_query"]; ok {
		if json.Unmarshal(raw, &items) != nil {
			compatError(w, http.StatusBadRequest, "commands.search_query must be an array")
			return
		}
	}
	for _, item := range items {
		if strings.TrimSpace(item.Q) == "" {
			compatError(w, http.StatusBadRequest, "commands.search_query[].q is required")
			return
		}
	}
	if len(items) == 0 {
		compatError(w, http.StatusBadRequest, "commands.search_query must contain at least one query")
		return
	}
	maxResults := 5
	if raw, ok := body["response_length"]; ok {
		var length string
		_ = json.Unmarshal(raw, &length)
		switch length {
		case "short":
			maxResults = 3
		case "long":
			maxResults = 10
		case "medium":
			maxResults = 5
		case "":
		default:
			compatError(w, http.StatusBadRequest, "response_length must be short, medium or long")
			return
		}
	}

	cfg, _ := config.Load(s.cfgPath)
	if cfg == nil {
		cfg = &config.Config{}
	}
	// Cheapest available: the first configured search provider; otherwise the
	// shared free chain (DuckDuckGo) /v1/search already falls back to.
	var spec *search.Spec
	var credential string
	for i := range cfg.Providers {
		entry := catalog.FindEntry(cfg.Providers[i].ID)
		if entry == nil || entry.Type != "search" || entry.BaseURL == "" {
			continue
		}
		base := cfg.Providers[i].BaseURL
		if base == "" {
			base = entry.BaseURL
		}
		spec = &search.Spec{ProviderID: entry.ID, BaseURL: base, AuthHeader: entry.AuthHeader}
		credential = providerCredential(&cfg.Providers[i])
		break
	}

	var results []map[string]any
	queriesUsed := 0
	for _, item := range items {
		if spec != nil {
			resp, err := search.Do(r.Context(), *spec, credential, search.Request{
				Query: item.Q, MaxResults: maxResults, SearchType: "web",
			})
			if err != nil {
				var upstream *search.UpstreamError
				if errors.As(err, &upstream) {
					compatError(w, upstream.StatusCode, strings.TrimSpace(string(upstream.Body)))
					return
				}
				compatError(w, http.StatusBadGateway, err.Error())
				return
			}
			for _, res := range resp.Results {
				results = append(results, map[string]any{"title": res.Title, "url": res.URL, "snippet": res.Snippet})
			}
		} else {
			resp, err := websearch.Search(r.Context(), websearch.SearchRequest{Query: item.Q, MaxResults: maxResults, SearchType: "web"})
			if err != nil {
				compatError(w, http.StatusBadGateway, err.Error())
				return
			}
			for _, res := range resp.Results {
				results = append(results, map[string]any{"title": res.Title, "url": res.URL, "snippet": res.Snippet})
			}
		}
		queriesUsed++
	}
	lines := make([]string, 0, len(results))
	for _, res := range results {
		lines = append(lines, fmt.Sprintf("%v — %v — %v", res["title"], res["url"], res["snippet"]))
	}
	compatJSON(w, http.StatusOK, map[string]any{
		"encrypted_output": nil,
		"output":           strings.Join(lines, "\n"),
		"results":          results,
		"usage":            map[string]any{"queries_used": queriesUsed, "search_cost_usd": 0},
	})
}

// ─── files ───────────────────────────────────────────────────────────────────

const compatMaxFileBytes = 512 * 1024 * 1024

func formatCompatFile(f *compatFile) map[string]any {
	body := map[string]any{
		"id": f.ID, "object": "file", "bytes": f.Bytes,
		"created_at": f.CreatedAt.Unix(), "filename": f.Filename, "purpose": f.Purpose,
	}
	if f.MimeType != "" {
		body["mime_type"] = f.MimeType
	}
	if f.ExpiresAt != nil {
		body["expires_at"] = f.ExpiresAt.Unix()
	}
	return body
}

func (s *Server) handleFiles(w http.ResponseWriter, r *http.Request) {
	key, ok := s.compatAuthorize(r)
	if !ok {
		compatError(w, http.StatusUnauthorized, "Invalid API key")
		return
	}
	owner := ""
	if key != nil {
		owner = key.ID
	}
	if r.Method == http.MethodPost {
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			compatError(w, http.StatusBadRequest, "Missing file or purpose")
			return
		}
		file, header, err := r.FormFile("file")
		if err != nil || header == nil {
			compatError(w, http.StatusBadRequest, "Missing file or purpose")
			return
		}
		defer file.Close()
		purpose := r.FormValue("purpose")
		if purpose == "" {
			compatError(w, http.StatusBadRequest, "Missing file or purpose")
			return
		}
		if header.Size > compatMaxFileBytes {
			compatError(w, http.StatusBadRequest, "File exceeds maximum allowed size of 512 MB")
			return
		}
		content, err := io.ReadAll(io.LimitReader(file, compatMaxFileBytes+1))
		if err != nil || len(content) > compatMaxFileBytes {
			compatError(w, http.StatusInternalServerError, "Upload failed")
			return
		}
		id := "file_" + randomHex(12)
		now := time.Now().UTC()
		record := &compatFile{
			ID: id, Filename: header.Filename, Purpose: purpose,
			MimeType: header.Header.Get("Content-Type"), Bytes: len(content),
			OwnerKeyID: owner, CreatedAt: now, Content: content,
		}
		if seconds, err := strconv.Atoi(r.FormValue("expires_after[seconds]")); err == nil &&
			r.FormValue("expires_after[anchor]") == "created_at" && seconds > 0 {
			expires := now.Add(time.Duration(seconds) * time.Second)
			record.ExpiresAt = &expires
		}
		state := s.compat()
		state.mu.Lock()
		state.files[id] = record
		state.mu.Unlock()
		compatJSON(w, http.StatusOK, formatCompatFile(record))
		return
	}

	limit := 20
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 10000 {
			compatError(w, http.StatusBadRequest, "limit must be between 1 and 10000")
			return
		}
		limit = n
	}
	order := "desc"
	if r.URL.Query().Get("order") == "asc" {
		order = "asc"
	}
	purpose := r.URL.Query().Get("purpose")
	state := s.compat()
	state.mu.Lock()
	list := make([]*compatFile, 0, len(state.files))
	for _, f := range state.files {
		if owner != "" && f.OwnerKeyID != "" && f.OwnerKeyID != owner {
			continue
		}
		if purpose != "" && f.Purpose != purpose {
			continue
		}
		list = append(list, f)
	}
	state.mu.Unlock()
	sort.Slice(list, func(i, j int) bool {
		if order == "asc" {
			return list[i].CreatedAt.Before(list[j].CreatedAt)
		}
		return list[i].CreatedAt.After(list[j].CreatedAt)
	})
	data := make([]map[string]any, 0, limit)
	for i, f := range list {
		if i >= limit {
			break
		}
		data = append(data, formatCompatFile(f))
	}
	var firstID, lastID any
	if len(data) > 0 {
		firstID, lastID = data[0]["id"], data[len(data)-1]["id"]
	}
	compatJSON(w, http.StatusOK, map[string]any{
		"object": "list", "data": data, "first_id": firstID, "last_id": lastID,
		"has_more": len(list) > limit, "total_count": len(list),
	})
}

func (s *Server) compatFileByID(r *http.Request) (*compatFile, bool) {
	key, ok := s.compatAuthorize(r)
	if !ok {
		return nil, false
	}
	owner := ""
	if key != nil {
		owner = key.ID
	}
	state := s.compat()
	state.mu.Lock()
	defer state.mu.Unlock()
	file := state.files[chi.URLParam(r, "id")]
	if file == nil {
		return nil, false
	}
	if owner != "" && file.OwnerKeyID != "" && file.OwnerKeyID != owner {
		return nil, false
	}
	return file, true
}

func (s *Server) handleFileByID(w http.ResponseWriter, r *http.Request) {
	file, ok := s.compatFileByID(r)
	if !ok {
		compatError(w, http.StatusNotFound, "File not found")
		return
	}
	if r.Method == http.MethodDelete {
		state := s.compat()
		state.mu.Lock()
		delete(state.files, file.ID)
		state.mu.Unlock()
		compatJSON(w, http.StatusOK, map[string]any{"id": file.ID, "object": "file", "deleted": true})
		return
	}
	compatJSON(w, http.StatusOK, formatCompatFile(file))
}

func (s *Server) handleFileContent(w http.ResponseWriter, r *http.Request) {
	file, ok := s.compatFileByID(r)
	if !ok {
		compatError(w, http.StatusNotFound, "File not found")
		return
	}
	contentType := file.MimeType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	filename := strings.Map(func(r rune) rune {
		if strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-()[] ", r) {
			return r
		}
		return '_'
	}, file.Filename)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(file.Content)
}

// ─── media ───────────────────────────────────────────────────────────────────

// ─── video bridge drilldown ──────────────────────────────────────────────────

func videoDrilldownEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("VIDEO_DRILLDOWN_REMOTE_ENABLED"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

var drilldownHandlePattern = func(handle string) bool {
	if len(handle) < 8 || len(handle) > 200 {
		return false
	}
	for _, r := range handle {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == '.' || r == '_' || r == '-' || r == ':' || r == '~') {
			return false
		}
	}
	return true
}

func (s *Server) handleVideoDrilldown(w http.ResponseWriter, r *http.Request) {
	if !videoDrilldownEnabled() {
		compatError(w, http.StatusForbidden, "Video Bridge drill-down remote access is disabled")
		return
	}
	if _, ok := s.compatAuthorize(r); !ok {
		compatError(w, http.StatusUnauthorized, "Authentication is required")
		return
	}
	handle := r.URL.Query().Get("handle")
	if !drilldownHandlePattern(handle) {
		compatError(w, http.StatusBadRequest, "A valid drill-down handle is required")
		return
	}
	state := s.compat()
	state.mu.Lock()
	page, found := state.drilldown[handle]
	if r.Method == http.MethodDelete {
		delete(state.drilldown, handle)
		state.mu.Unlock()
		compatJSON(w, http.StatusOK, map[string]any{"removed": found})
		return
	}
	state.mu.Unlock()
	if !found {
		compatError(w, http.StatusNotFound, "Video Bridge drill-down result was not found")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	compatJSON(w, http.StatusOK, page)
}

// ─── auto-combo candidates ───────────────────────────────────────────────────

func (s *Server) handleAutoComboCandidates(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.compatAuthorize(r); !ok {
		compatError(w, http.StatusUnauthorized, "Invalid API key")
		return
	}
	channel := chi.URLParam(r, "channel")
	if channel == "" || len(channel) > 128 {
		compatError(w, http.StatusBadRequest, "Invalid auto channel")
		return
	}
	for _, r := range channel {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == ':' || r == '_' || r == '-') {
			compatError(w, http.StatusBadRequest, "Invalid auto channel")
			return
		}
	}
	cfg, _ := config.Load(s.cfgPath)
	if cfg == nil {
		cfg = &config.Config{}
	}
	known := channel == "auto"
	comboNames := map[string]bool{}
	for _, combo := range cfg.Combos {
		comboNames[combo.Name] = true
		if combo.Name == channel {
			known = true
		}
	}
	if !known {
		compatError(w, http.StatusNotFound, "Unknown auto channel")
		return
	}
	candidates := []map[string]any{}
	for i := range cfg.Providers {
		p := &cfg.Providers[i]
		entry := catalog.FindEntry(p.ID)
		if entry == nil || entry.Type != "openai" && entry.Type != "anthropic" && entry.Type != "mistral" {
			continue
		}
		for _, model := range entry.Models {
			reachable := !resilience.GlobalCooldown.IsCooling(p.ID, model)
			candidates = append(candidates, map[string]any{
				"provider": p.ID, "connectionId": "", "model": model, "modelStr": p.ID + "/" + model,
				"excluded": false, "reachable": reachable, "breakerState": "CLOSED",
				"connectionCooldown": !reachable, "modelLocked": false, "freeAccessExclusion": nil,
			})
		}
	}
	compatJSON(w, http.StatusOK, map[string]any{"channel": channel, "candidates": candidates})
}

// ─── session leases ──────────────────────────────────────────────────────────

func leaseError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": message, "type": "lease_error", "code": code},
	})
}

func leaseLifecycle(l *compatLease) map[string]any {
	return map[string]any{
		"state": l.State, "generation": l.Generation,
		"acquiredAt": l.AcquiredAt.Format(time.RFC3339), "renewedAt": l.RenewedAt.Format(time.RFC3339),
		"expiresAt": l.ExpiresAt.Format(time.RFC3339),
	}
}

func (s *Server) handleSessionLeases(w http.ResponseWriter, r *http.Request) {
	key, ok := s.compatAuthorize(r)
	if !ok || key == nil {
		leaseError(w, http.StatusUnauthorized, "LEASE_AUTHENTICATION_REQUIRED", "Authentication required")
		return
	}
	contentType := strings.ToLower(strings.TrimSpace(strings.Split(r.Header.Get("Content-Type"), ";")[0]))
	if contentType != "application/json" {
		leaseError(w, http.StatusUnsupportedMediaType, "LEASE_CONTENT_TYPE_REQUIRED", "Content-Type must be application/json")
		return
	}
	var body struct {
		Action     string `json:"action"`
		Model      string `json:"model"`
		Generation int    `json:"generation"`
		Reason     string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		leaseError(w, http.StatusBadRequest, "LEASE_ACTION_INVALID", "Invalid lease lifecycle action")
		return
	}
	state := s.compat()
	state.mu.Lock()
	defer state.mu.Unlock()
	existing := state.leases[key.ID]
	now := time.Now().UTC()
	switch body.Action {
	case "acquire":
		if strings.TrimSpace(body.Model) == "" || len(body.Model) > 512 {
			leaseError(w, http.StatusBadRequest, "LEASE_ACTION_INVALID", "Invalid lease lifecycle action")
			return
		}
		provider := strings.SplitN(body.Model, "/", 2)[0]
		if catalog.FindEntry(provider) == nil {
			leaseError(w, http.StatusBadRequest, "LEASE_MODEL_INVALID", "The model is unavailable")
			return
		}
		lease := &compatLease{
			Generation: 1, State: "leased", Provider: provider, Model: body.Model,
			APIKeyID: key.ID, AcquiredAt: now, RenewedAt: now, ExpiresAt: now.Add(60 * time.Second),
		}
		state.leases[key.ID] = lease
		compatJSON(w, http.StatusOK, leaseLifecycle(lease))
	case "status", "renew", "release":
		if existing == nil || existing.Generation != body.Generation {
			leaseError(w, http.StatusConflict, "LEASE_FENCE_STALE", "The lease generation is stale")
			return
		}
		if body.Action == "status" {
			compatJSON(w, http.StatusOK, map[string]any{
				"state": existing.State, "generation": existing.Generation,
				"acquiredAt": existing.AcquiredAt.Format(time.RFC3339),
				"renewedAt":  existing.RenewedAt.Format(time.RFC3339),
				"expiresAt":  existing.ExpiresAt.Format(time.RFC3339),
				"connection": map[string]any{"displayName": existing.Provider, "provider": existing.Provider},
			})
			return
		}
		if body.Action == "renew" {
			existing.RenewedAt = now
			existing.ExpiresAt = now.Add(60 * time.Second)
			compatJSON(w, http.StatusOK, leaseLifecycle(existing))
			return
		}
		delete(state.leases, key.ID)
		existing.State = "released"
		compatJSON(w, http.StatusOK, leaseLifecycle(existing))
	default:
		leaseError(w, http.StatusBadRequest, "LEASE_ACTION_INVALID", "Invalid lease lifecycle action")
	}
}

// ─── registered keys ─────────────────────────────────────────────────────────

func randomHex(bytes int) string {
	raw := make([]byte, bytes)
	if _, err := rand.Read(raw); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(raw)
}

func compatRegisteredKeyView(k *compatRegisteredKey) map[string]any {
	view := map[string]any{
		"id": k.ID, "keyPrefix": k.KeyPrefix, "name": k.Name, "provider": k.Provider,
		"accountId": k.AccountID, "createdAt": k.CreatedAt.Format(time.RFC3339),
		"revokedAt": nil,
	}
	if k.ExpiresAt != nil {
		view["expiresAt"] = k.ExpiresAt.Format(time.RFC3339)
	} else {
		view["expiresAt"] = nil
	}
	if k.RevokedAt != nil {
		view["revokedAt"] = k.RevokedAt.Format(time.RFC3339)
	}
	return view
}

func (s *Server) handleRegisteredKeys(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.compatAuthorize(r); !ok {
		compatError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	state := s.compat()
	if r.Method == http.MethodPost {
		var body struct {
			Name           string `json:"name"`
			Provider       string `json:"provider"`
			AccountID      string `json:"accountId"`
			IdempotencyKey string `json:"idempotencyKey"`
			ExpiresAt      string `json:"expiresAt"`
			DailyBudget    int    `json:"dailyBudget"`
			HourlyBudget   int    `json:"hourlyBudget"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name == "" || len(body.Name) > 120 {
			compatPlainError(w, http.StatusBadRequest, "Invalid JSON body")
			return
		}
		var expires *time.Time
		if body.ExpiresAt != "" {
			parsed, err := time.Parse(time.RFC3339, body.ExpiresAt)
			if err != nil {
				compatPlainError(w, http.StatusBadRequest, "Invalid request body")
				return
			}
			expires = &parsed
		}
		state.mu.Lock()
		if body.IdempotencyKey != "" {
			for _, existing := range state.regKeys {
				if existing.IdempotencyKey == body.IdempotencyKey {
					state.mu.Unlock()
					compatJSON(w, http.StatusConflict, map[string]any{
						"error": "Idempotency key already used", "errorCode": "IDEMPOTENCY_CONFLICT",
						"existing": compatRegisteredKeyView(existing),
					})
					return
				}
			}
		}
		now := time.Now().UTC()
		daily, hourly := 0, 0
		for _, existing := range state.regKeys {
			if existing.Provider != body.Provider || existing.AccountID != body.AccountID || existing.RevokedAt != nil {
				continue
			}
			if existing.CreatedAt.After(now.Add(-24 * time.Hour)) {
				daily++
			}
			if existing.CreatedAt.After(now.Add(-time.Hour)) {
				hourly++
			}
		}
		if body.DailyBudget > 0 && daily >= body.DailyBudget {
			state.mu.Unlock()
			compatJSON(w, http.StatusTooManyRequests, map[string]any{
				"error": "Daily key issuance budget exhausted", "errorCode": "DAILY_BUDGET_EXCEEDED",
			})
			return
		}
		if body.HourlyBudget > 0 && hourly >= body.HourlyBudget {
			state.mu.Unlock()
			compatJSON(w, http.StatusTooManyRequests, map[string]any{
				"error": "Hourly key issuance budget exhausted", "errorCode": "HOURLY_BUDGET_EXCEEDED",
			})
			return
		}
		rawKey := "rk-" + randomHex(16)
		record := &compatRegisteredKey{
			ID: "rk_" + randomHex(8), KeyPrefix: rawKey[:11], Name: body.Name,
			Provider: body.Provider, AccountID: body.AccountID, IdempotencyKey: body.IdempotencyKey,
			DailyBudget: body.DailyBudget, HourlyBudget: body.HourlyBudget,
			CreatedAt: now, ExpiresAt: expires,
		}
		state.regKeys[record.ID] = record
		state.mu.Unlock()
		compatJSON(w, http.StatusCreated, map[string]any{
			"key": rawKey, "keyId": record.ID, "keyPrefix": record.KeyPrefix, "name": record.Name,
			"provider": record.Provider, "accountId": record.AccountID,
			"expiresAt": nullableTime(record.ExpiresAt), "createdAt": record.CreatedAt.Format(time.RFC3339),
			"warning": "Store this key securely — it will not be shown again.",
		})
		return
	}
	providerFilter := r.URL.Query().Get("provider")
	accountFilter := r.URL.Query().Get("accountId")
	state.mu.Lock()
	keys := make([]map[string]any, 0, len(state.regKeys))
	ids := make([]string, 0, len(state.regKeys))
	for id := range state.regKeys {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		key := state.regKeys[id]
		if providerFilter != "" && key.Provider != providerFilter {
			continue
		}
		if accountFilter != "" && key.AccountID != accountFilter {
			continue
		}
		keys = append(keys, compatRegisteredKeyView(key))
	}
	state.mu.Unlock()
	compatJSON(w, http.StatusOK, map[string]any{"keys": keys, "total": len(keys)})
}

func nullableTime(value *time.Time) any {
	if value == nil {
		return nil
	}
	return value.Format(time.RFC3339)
}

func (s *Server) handleRegisteredKeyByID(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.compatAuthorize(r); !ok {
		compatError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	id := chi.URLParam(r, "id")
	state := s.compat()
	state.mu.Lock()
	key := state.regKeys[id]
	if key == nil {
		state.mu.Unlock()
		compatPlainError(w, http.StatusNotFound, "Key not found")
		return
	}
	if r.Method == http.MethodDelete {
		if key.RevokedAt != nil {
			state.mu.Unlock()
			compatPlainError(w, http.StatusNotFound, "Key not found or already revoked")
			return
		}
		now := time.Now().UTC()
		key.RevokedAt = &now
		state.mu.Unlock()
		compatJSON(w, http.StatusOK, map[string]any{
			"success": true, "id": id, "revokedAt": now.Format(time.RFC3339),
		})
		return
	}
	state.mu.Unlock()
	compatJSON(w, http.StatusOK, map[string]any{"key": compatRegisteredKeyView(key)})
}

func (s *Server) handleRegisteredKeyRevoke(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.compatAuthorize(r); !ok {
		compatError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	id := chi.URLParam(r, "id")
	state := s.compat()
	state.mu.Lock()
	key := state.regKeys[id]
	if key == nil || key.RevokedAt != nil {
		state.mu.Unlock()
		compatPlainError(w, http.StatusNotFound, "Key not found or already revoked")
		return
	}
	now := time.Now().UTC()
	key.RevokedAt = &now
	state.mu.Unlock()
	compatJSON(w, http.StatusOK, map[string]any{
		"success": true, "id": id, "revokedAt": now.Format(time.RFC3339),
	})
}

// ─── issue reporting ─────────────────────────────────────────────────────────

var githubIssuesAPI = "https://api.github.com"

func (s *Server) handleIssueReport(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.compatAuthorize(r); !ok {
		compatError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	var body struct {
		Title     string         `json:"title"`
		Provider  string         `json:"provider"`
		AccountID string         `json:"accountId"`
		RequestID string         `json:"requestId"`
		ErrorCode string         `json:"errorCode"`
		Details   map[string]any `json:"details"`
		Labels    []string       `json:"labels"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Title == "" || len(body.Title) > 300 {
		compatPlainError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	repo := strings.TrimSpace(os.Getenv("GITHUB_ISSUES_REPO"))
	token := strings.TrimSpace(os.Getenv("GITHUB_ISSUES_TOKEN"))
	if repo == "" || token == "" {
		reason := "GITHUB_ISSUES_REPO not configured"
		if repo != "" {
			reason = "GITHUB_ISSUES_TOKEN not configured"
		}
		compatJSON(w, http.StatusAccepted, map[string]any{
			"logged": true, "githubIssueCreated": false, "reason": reason,
		})
		return
	}
	parts := strings.SplitN(repo, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		compatJSON(w, http.StatusAccepted, map[string]any{
			"logged": true, "githubIssueCreated": false, "reason": "GITHUB_ISSUES_REPO must be owner/repo",
		})
		return
	}
	issueBody := map[string]any{
		"title":  "[Key Issuer] " + body.Title,
		"body":   fmt.Sprintf("## %s\n\nProvider: %s\nAccount: %s\nRequest: %s\nReported: %s", body.Title, body.Provider, body.AccountID, body.RequestID, time.Now().UTC().Format(time.RFC3339)),
		"labels": append([]string{"key-issuer", "automated"}, body.Labels...),
	}
	raw, _ := json.Marshal(issueBody)
	req, err := http.NewRequest(http.MethodPost, githubIssuesAPI+"/repos/"+parts[0]+"/"+parts[1]+"/issues", bytes.NewReader(raw))
	if err != nil {
		compatJSON(w, http.StatusMultiStatus, map[string]any{
			"logged": true, "githubIssueCreated": false, "error": "GitHub request failed",
		})
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		compatJSON(w, http.StatusMultiStatus, map[string]any{
			"logged": true, "githubIssueCreated": false, "error": "GitHub request failed",
		})
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		compatJSON(w, http.StatusMultiStatus, map[string]any{
			"logged": true, "githubIssueCreated": false, "githubError": resp.StatusCode,
		})
		return
	}
	var created struct {
		HTMLURL string `json:"html_url"`
		Number  int    `json:"number"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&created)
	compatJSON(w, http.StatusOK, map[string]any{
		"logged": true, "githubIssueCreated": true,
		"githubIssueUrl": created.HTMLURL, "githubIssueNumber": created.Number,
	})
}

// ─── provider plugin manifest ────────────────────────────────────────────────

func (s *Server) buildPluginManifest() map[string]any {
	providers := []map[string]any{}
	for _, entry := range catalog.All() {
		models := []map[string]any{}
		for _, model := range entry.Models {
			models = append(models, map[string]any{"id": model, "name": model})
		}
		auth := map[string]any{"type": entry.AuthType, "header": entry.AuthHeader}
		if auth["header"] == "" {
			auth["header"] = "Authorization"
		}
		capabilities := []string{}
		if entry.AuthType == "oauth" {
			capabilities = append(capabilities, "oauth")
		} else {
			capabilities = append(capabilities, "apikey")
		}
		if entry.APIKind != "" {
			capabilities = append(capabilities, "custom-executor")
		}
		if len(entry.Models) == 0 {
			capabilities = append(capabilities, "passthrough-models")
		}
		provider := map[string]any{
			"id": entry.ID, "format": entry.Format, "executor": entry.Executor,
			"auth": auth, "endpoints": map[string]any{"baseUrl": entry.BaseURL},
			"capabilities": capabilities, "passthroughModels": len(entry.Models) == 0,
			"models": models, "sidecar": map[string]any{"eligible": entry.Executor == "default", "reasons": []string{}},
		}
		if entry.Alias != "" {
			provider["alias"] = entry.Alias
		}
		providers = append(providers, provider)
	}
	return map[string]any{
		"schemaVersion": 1, "generatedFrom": "open-sse/config/providers", "providers": providers,
	}
}

func (s *Server) handlePluginManifest(w http.ResponseWriter, r *http.Request) {
	raw, err := json.Marshal(s.buildPluginManifest())
	if err != nil {
		compatError(w, http.StatusInternalServerError, "Failed to build manifest")
		return
	}
	sum := sha1.Sum(raw)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	for _, candidate := range strings.Split(r.Header.Get("If-None-Match"), ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == etag || candidate == "*" || candidate == "W/"+etag {
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "public, max-age=60")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

// ─── muse-code ───────────────────────────────────────────────────────────────

func (s *Server) handleMuseCodeModels(w http.ResponseWriter, r *http.Request) {
	cfg, _ := config.Load(s.cfgPath)
	entry := catalog.FindEntry("muse-code")
	if entry == nil {
		compatError(w, http.StatusNotFound, "Provider not found")
		return
	}
	configured := false
	if cfg != nil {
		for i := range cfg.Providers {
			p := &cfg.Providers[i]
			if p.ID == entry.ID || (entry.Alias != "" && p.ID == entry.Alias) {
				configured = true
			}
		}
	}
	if !configured {
		compatError(w, http.StatusBadRequest, "Provider muse-code is not configured")
		return
	}
	models := entry.Models
	if len(models) == 0 {
		// OmniRoute reuses the provider's live model sync for this catalog. The
		// registry declares no static roster, so ask the configured upstream.
		var provider *config.ProviderConfig
		for i := range cfg.Providers {
			p := &cfg.Providers[i]
			if p.ID == entry.ID || (entry.Alias != "" && p.ID == entry.Alias) {
				provider = p
			}
		}
		if provider == nil {
			compatError(w, http.StatusBadRequest, "Provider muse-code is not configured")
			return
		}
		base := strings.TrimRight(provider.BaseURL, "/")
		if base == "" {
			base = strings.TrimRight(entry.BaseURL, "/")
		}
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, base+"/models", nil)
		if err != nil {
			compatError(w, http.StatusInternalServerError, "Failed to list models")
			return
		}
		if credential := providerCredential(provider); credential != "" {
			req.Header.Set("Authorization", "Bearer "+credential)
		}
		resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
		if err != nil {
			compatError(w, http.StatusBadGateway, err.Error())
			return
		}
		defer resp.Body.Close()
		var payload struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
			compatError(w, http.StatusBadGateway, "Invalid provider model list")
			return
		}
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			compatError(w, resp.StatusCode, "Provider model list failed")
			return
		}
		for _, item := range payload.Data {
			if item.ID != "" {
				models = append(models, item.ID)
			}
		}
	}
	now := time.Now().Unix()
	data := make([]map[string]any, 0, len(models))
	for _, model := range models {
		family := "llama"
		if strings.HasPrefix(model, "muse-") {
			family = "muse"
		} else if strings.Contains(model, "llama-4") {
			family = "llama-4"
		}
		data = append(data, map[string]any{
			"id": model, "object": "model", "created": now, "owned_by": "meta",
			"metadata": map[string]any{"name": model, "family": family, "modalities": []string{"text"}},
		})
	}
	w.Header().Set("Cache-Control", "private, no-store")
	compatJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

// ─── registration ────────────────────────────────────────────────────────────

func (s *Server) registerOmniCompatRoutes() {
	register := func(method, suffix string, handler http.HandlerFunc) {
		s.mux.Method(method, "/v1"+suffix, handler)
		s.mux.Method(method, "/api/v1"+suffix, handler)
	}
	register(http.MethodGet, "/explain/routing", s.handleRoutingExplain)
	register(http.MethodPost, "/alpha/search", s.handleAlphaSearch)
	register(http.MethodGet, "/me/status", s.handleSelfStatus)
	register(http.MethodGet, "/me/usage", s.handleSelfUsage)
	register(http.MethodGet, "/me/quota/{provider}", s.handleSelfQuota)
	register(http.MethodPatch, "/me/quota/{provider}", s.handleSelfQuota)
	register(http.MethodGet, "/me/sessions", s.handleSelfSessions)
	register(http.MethodGet, "/me/sessions/{id}", s.handleSelfSession)
	register(http.MethodGet, "/me/sessions/{id}/messages", s.handleSelfSessionMessages)
	register(http.MethodGet, "/media/{id}", s.handleCompatMedia)
	register(http.MethodGet, "/video-bridge/drilldown", s.handleVideoDrilldown)
	register(http.MethodDelete, "/video-bridge/drilldown", s.handleVideoDrilldown)
	register(http.MethodGet, "/agents/credentials", s.handleAgentCredentials)
	register(http.MethodPost, "/agents/credentials", s.handleAgentCredentials)
	register(http.MethodGet, "/agents/health", s.handleAgentHealth)
	register(http.MethodGet, "/agents/tasks", s.handleAgentTasks)
	register(http.MethodPost, "/agents/tasks", s.handleAgentTasks)
	register(http.MethodDelete, "/agents/tasks", s.handleAgentTasks)
	register(http.MethodGet, "/agents/tasks/{id}", s.handleAgentTaskByID)
	register(http.MethodPost, "/agents/tasks/{id}", s.handleAgentTaskByID)
	register(http.MethodDelete, "/agents/tasks/{id}", s.handleAgentTaskByID)
	register(http.MethodGet, "/auto-combo/{channel}/candidates", s.handleAutoComboCandidates)
	register(http.MethodPost, "/files", s.handleFiles)
	register(http.MethodGet, "/files", s.handleFiles)
	register(http.MethodGet, "/files/{id}", s.handleFileByID)
	register(http.MethodDelete, "/files/{id}", s.handleFileByID)
	register(http.MethodGet, "/files/{id}/content", s.handleFileContent)
	register(http.MethodPost, "/session-leases", s.handleSessionLeases)
	register(http.MethodGet, "/registered-keys", s.handleRegisteredKeys)
	register(http.MethodPost, "/registered-keys", s.handleRegisteredKeys)
	register(http.MethodGet, "/registered-keys/{id}", s.handleRegisteredKeyByID)
	register(http.MethodDelete, "/registered-keys/{id}", s.handleRegisteredKeyByID)
	register(http.MethodPost, "/registered-keys/{id}/revoke", s.handleRegisteredKeyRevoke)
	register(http.MethodPost, "/issues/report", s.handleIssueReport)
	register(http.MethodGet, "/provider-plugin-manifest", s.handlePluginManifest)
	register(http.MethodGet, "/muse-code/models", s.handleMuseCodeModels)
	register(http.MethodPost, "/multimodal-embeddings", s.handleEmbeddings)
	register(http.MethodGet, "/multimodal-embeddings", s.handleEmbeddings)

	// Quota-sharing admin surface (OmniRoute /api/quota/...). These are the
	// management routes, not key-scoped /v1 routes, so they keep OmniRoute's
	// exact paths.
	s.mux.Method(http.MethodGet, "/api/quota/pools", http.HandlerFunc(s.handleQuotaPools))
	s.mux.Method(http.MethodPost, "/api/quota/pools", http.HandlerFunc(s.handleQuotaPools))
	s.mux.Method(http.MethodGet, "/api/quota/pools/{id}", http.HandlerFunc(s.handleQuotaPoolByID))
	s.mux.Method(http.MethodPatch, "/api/quota/pools/{id}", http.HandlerFunc(s.handleQuotaPoolByID))
	s.mux.Method(http.MethodDelete, "/api/quota/pools/{id}", http.HandlerFunc(s.handleQuotaPoolByID))
	s.mux.Method(http.MethodGet, "/api/quota/pools/{id}/usage", http.HandlerFunc(s.handleQuotaPoolUsage))
	s.mux.Method(http.MethodGet, "/api/quota/pools/{id}/log", http.HandlerFunc(s.handleQuotaPoolLog))
	s.mux.Method(http.MethodGet, "/api/quota/pools/{id}/schedules", http.HandlerFunc(s.handleQuotaPoolSchedules))
	s.mux.Method(http.MethodPut, "/api/quota/pools/{id}/schedules", http.HandlerFunc(s.handleQuotaPoolSchedules))
	s.mux.Method(http.MethodGet, "/api/quota/groups", http.HandlerFunc(s.handleQuotaGroups))
	s.mux.Method(http.MethodPost, "/api/quota/groups", http.HandlerFunc(s.handleQuotaGroups))
	s.mux.Method(http.MethodPatch, "/api/quota/groups/{id}", http.HandlerFunc(s.handleQuotaGroupByID))
	s.mux.Method(http.MethodDelete, "/api/quota/groups/{id}", http.HandlerFunc(s.handleQuotaGroupByID))
	s.mux.Method(http.MethodGet, "/api/quota/plans", http.HandlerFunc(s.handleQuotaPlans))
	s.mux.Method(http.MethodGet, "/api/quota/plans/{connectionId}", http.HandlerFunc(s.handleQuotaPlanByConnection))
	s.mux.Method(http.MethodPut, "/api/quota/plans/{connectionId}", http.HandlerFunc(s.handleQuotaPlanByConnection))
	s.mux.Method(http.MethodDelete, "/api/quota/plans/{connectionId}", http.HandlerFunc(s.handleQuotaPlanByConnection))
	s.mux.Method(http.MethodGet, "/api/quota/preview", http.HandlerFunc(s.handleQuotaPreview))
	s.mux.Method(http.MethodGet, "/api/quota/keys/{id}/models", http.HandlerFunc(s.handleQuotaKeyModels))

	// Modality-bridge video drill-down producer (internal loopback broker auth).
	s.mux.Method(http.MethodPost, videoBridgeDrilldownPath, http.HandlerFunc(s.handleModalityVideoDrilldown))
	s.mux.Method(http.MethodGet, videoBridgeDrilldownPath, http.HandlerFunc(s.handleModalityVideoDrilldown))
	s.mux.Method(http.MethodDelete, videoBridgeDrilldownPath, http.HandlerFunc(s.handleModalityVideoDrilldown))
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
