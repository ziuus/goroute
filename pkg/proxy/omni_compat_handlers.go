// OmniRoute-compatible support routes: routing explainability, self-service
// key views, files/media, cloud agents, leases, registered keys, plugin
// manifest, Muse Code catalog and the auto-combo candidate listing.
package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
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

type compatAgentCredential struct {
	ProviderID string
	APIKey     string
	BaseURL    string
}

type compatAgentTask struct {
	ID         string    `json:"id"`
	ProviderID string    `json:"providerId"`
	ExternalID string    `json:"externalId,omitempty"`
	Status     string    `json:"status"`
	Prompt     string    `json:"prompt"`
	Source     any       `json:"source"`
	Options    any       `json:"options,omitempty"`
	Activities []any     `json:"activities"`
	Error      string    `json:"error,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
	UpdatedAt  time.Time `json:"updatedAt"`
}

type compatState struct {
	mu         sync.Mutex
	files      map[string]*compatFile
	media      map[string]compatMedia
	regKeys    map[string]*compatRegisteredKey
	leases     map[string]*compatLease
	agentCreds map[string]compatAgentCredential
	tasks      map[string]*compatAgentTask
	drilldown  map[string]any
}

func (s *Server) compat() *compatState {
	s.compatOnce.Do(func() {
		s.compatData = &compatState{
			files:      map[string]*compatFile{},
			media:      map[string]compatMedia{},
			regKeys:    map[string]*compatRegisteredKey{},
			leases:     map[string]*compatLease{},
			agentCreds: map[string]compatAgentCredential{},
			tasks:      map[string]*compatAgentTask{},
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

// ─── self-service (/v1/me/*) ─────────────────────────────────────────────────

func monthStart(now time.Time) time.Time {
	return time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
}

func dayStart(now time.Time) time.Time {
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
}

func weekStart(now time.Time) time.Time {
	start := dayStart(now)
	return start.AddDate(0, 0, -int(start.Weekday()))
}

func usageWindow(entries []RequestLog, since time.Time) (requests, input, output int) {
	for _, e := range entries {
		if e.Timestamp.Before(since) {
			continue
		}
		requests++
		input += e.InputTokens
		output += e.OutputTokens
	}
	return
}

func (s *Server) handleSelfStatus(w http.ResponseWriter, r *http.Request) {
	key, ok := s.requireSelfService(w, r)
	if !ok {
		return
	}
	now := time.Now().UTC()
	logs := RecentLogs(500)
	monthReq, monthIn, monthOut := usageWindow(logs, monthStart(now))
	dayReq, dayIn, dayOut := usageWindow(logs, dayStart(now))
	weekReq, weekIn, weekOut := usageWindow(logs, weekStart(now))
	window := func(since time.Time, requests, in, out int) map[string]any {
		return map[string]any{
			"periodStartAt": since.Format(time.RFC3339),
			"requests":      requests,
			"inputTokens":   in,
			"outputTokens":  out,
			"totalTokens":   in + out,
			"costUsd":       0.0,
		}
	}
	compatJSON(w, http.StatusOK, map[string]any{
		"apiKey":      map[string]any{"id": key.ID, "name": key.Name},
		"generatedAt": now.Format(time.RFC3339),
		"usage": map[string]any{
			"cost": map[string]any{
				"periodStartAt": monthStart(now).Format(time.RFC3339),
				"totalUsd":      0.0, "listPriceUsd": 0.0,
			},
			"tokens": map[string]any{
				"periodStartAt": monthStart(now).Format(time.RFC3339),
				"input":         monthIn, "output": monthOut, "total": monthIn + monthOut,
			},
			"daily":  window(dayStart(now), dayReq, dayIn, dayOut),
			"weekly": window(weekStart(now), weekReq, weekIn, weekOut),
		},
		"limits": map[string]any{
			"rpm":                key.MaxRPM,
			"usageLimitEnabled":  false,
			"dailyUsageLimitUsd": nil, "weeklyUsageLimitUsd": nil,
			"totalRequests": monthReq,
		},
	})
}

var selfUsageRanges = map[string]time.Duration{
	"1d": 24 * time.Hour, "7d": 7 * 24 * time.Hour, "30d": 30 * 24 * time.Hour,
	"90d": 90 * 24 * time.Hour,
}

func (s *Server) handleSelfUsage(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireSelfService(w, r); !ok {
		return
	}
	ranges := r.URL.Query()["range"]
	selected := "30d"
	if len(ranges) > 1 {
		compatPlainError(w, http.StatusBadRequest, "Invalid range")
		return
	}
	if len(ranges) == 1 {
		selected = ranges[0]
		if selected != "all" {
			if _, ok := selfUsageRanges[selected]; !ok {
				compatPlainError(w, http.StatusBadRequest, "Invalid range")
				return
			}
		}
	}
	now := time.Now().UTC()
	since := now.Add(-selfUsageRanges[selected])
	if selected == "all" {
		since = time.Time{}
	}
	type bucket struct{ requests, input, output int }
	byDay := map[string]*bucket{}
	logs := RecentLogs(500)
	for _, e := range logs {
		if e.Timestamp.Before(since) {
			continue
		}
		day := e.Timestamp.UTC().Format("2006-01-02")
		b := byDay[day]
		if b == nil {
			b = &bucket{}
			byDay[day] = b
		}
		b.requests++
		b.input += e.InputTokens
		b.output += e.OutputTokens
	}
	days := make([]string, 0, len(byDay))
	for day := range byDay {
		days = append(days, day)
	}
	sort.Strings(days)
	series := make([]map[string]any, 0, len(days))
	totalReq, totalIn, totalOut := 0, 0, 0
	for _, day := range days {
		b := byDay[day]
		totalReq += b.requests
		totalIn += b.input
		totalOut += b.output
		series = append(series, map[string]any{
			"date": day, "requests": b.requests, "inputTokens": b.input,
			"outputTokens": b.output, "totalTokens": b.input + b.output, "costUsd": 0.0,
		})
	}
	w.Header().Set("Cache-Control", "no-store")
	compatJSON(w, http.StatusOK, map[string]any{
		"object": "usage", "range": selected, "series": series,
		"totals": map[string]any{
			"requests": totalReq, "inputTokens": totalIn, "outputTokens": totalOut,
			"totalTokens": totalIn + totalOut, "costUsd": 0.0,
		},
	})
}

func (s *Server) handleSelfQuota(w http.ResponseWriter, r *http.Request) {
	key, ok := s.requireSelfService(w, r)
	if !ok {
		return
	}
	provider := strings.TrimSpace(chi.URLParam(r, "provider"))
	if provider == "" || len(provider) > 80 || strings.ContainsAny(provider, "/?# ") {
		compatPlainError(w, http.StatusBadRequest, "Invalid provider")
		return
	}
	if r.Method == http.MethodPatch {
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body == nil {
			compatPlainError(w, http.StatusBadRequest, "Invalid JSON body")
			return
		}
		consented := false
		if raw, ok := body["consent"]; ok {
			_ = json.Unmarshal(raw, &consented)
		}
		compatJSON(w, http.StatusOK, map[string]any{
			"provider": provider,
			"apiKey":   map[string]any{"id": key.ID, "name": key.Name},
			"lending":  map[string]any{"mode": "consent", "consented": consented},
		})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	compatJSON(w, http.StatusOK, map[string]any{
		"provider":    provider,
		"apiKey":      map[string]any{"id": key.ID, "name": key.Name},
		"generatedAt": time.Now().UTC().Format(time.RFC3339),
		"pools":       []any{},
	})
}

type compatSession struct {
	ID              string    `json:"id"`
	Project         string    `json:"project"`
	Client          string    `json:"client"`
	ClientSessionID string    `json:"clientSessionId"`
	FirstSeen       time.Time `json:"firstSeen"`
	LastSeen        time.Time `json:"lastSeen"`
	Requests        int       `json:"requests"`
	InputTokens     int       `json:"inputTokens"`
	OutputTokens    int       `json:"outputTokens"`
	Tokens          int       `json:"tokens"`
	CostUSD         float64   `json:"costUsd"`
}

func compatSessionsFromLogs(logs []RequestLog, since time.Time) []compatSession {
	byID := map[string]*compatSession{}
	for _, e := range logs {
		if !since.IsZero() && e.Timestamp.Before(since) {
			continue
		}
		raw := e.Provider + "|" + e.Model
		sum := sha1.Sum([]byte(raw))
		id := "sess_" + hex.EncodeToString(sum[:8])
		sess := byID[id]
		if sess == nil {
			sess = &compatSession{ID: id, Project: "", Client: "goroute", FirstSeen: e.Timestamp}
			byID[id] = sess
		}
		if e.Timestamp.Before(sess.FirstSeen) {
			sess.FirstSeen = e.Timestamp
		}
		if e.Timestamp.After(sess.LastSeen) {
			sess.LastSeen = e.Timestamp
		}
		sess.Requests++
		sess.InputTokens += e.InputTokens
		sess.OutputTokens += e.OutputTokens
		sess.Tokens += e.InputTokens + e.OutputTokens
	}
	out := make([]compatSession, 0, len(byID))
	for _, sess := range byID {
		out = append(out, *sess)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastSeen.After(out[j].LastSeen) })
	return out
}

func (s *Server) handleSelfSessions(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireSelfService(w, r); !ok {
		return
	}
	query := r.URL.Query()
	limit := 20
	if raw := query.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			compatPlainError(w, http.StatusBadRequest, "Invalid query parameters")
			return
		}
		limit = n
	}
	offset := 0
	if raw := query.Get("offset"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			compatPlainError(w, http.StatusBadRequest, "Invalid query parameters")
			return
		}
		offset = n
	}
	if order := query.Get("order"); order != "" && order != "asc" && order != "desc" {
		compatPlainError(w, http.StatusBadRequest, "Invalid query parameters")
		return
	}
	sessions := compatSessionsFromLogs(RecentLogs(500), time.Time{})
	total := len(sessions)
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	compatJSON(w, http.StatusOK, map[string]any{
		"sessions": sessions[offset:end], "total": total, "limit": limit, "offset": offset,
	})
}

func (s *Server) handleSelfSession(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireSelfService(w, r); !ok {
		return
	}
	id := chi.URLParam(r, "id")
	for _, sess := range compatSessionsFromLogs(RecentLogs(500), time.Time{}) {
		if sess.ID != id {
			continue
		}
		matches := []map[string]any{}
		for _, e := range RecentLogs(200) {
			raw := e.Provider + "|" + e.Model
			sum := sha1.Sum([]byte(raw))
			if "sess_"+hex.EncodeToString(sum[:8]) != id {
				continue
			}
			matches = append(matches, map[string]any{
				"id": e.ID, "timestamp": e.Timestamp, "endpoint": e.Endpoint,
				"provider": e.Provider, "model": e.Model, "status": e.StatusCode,
				"inputTokens": e.InputTokens, "outputTokens": e.OutputTokens,
				"durationMs": e.DurationMs,
			})
		}
		compatJSON(w, http.StatusOK, map[string]any{"session": sess, "recentRequests": matches})
		return
	}
	compatPlainError(w, http.StatusNotFound, "Session not found")
}

func (s *Server) handleSelfSessionMessages(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireSelfService(w, r); !ok {
		return
	}
	id := chi.URLParam(r, "id")
	for _, sess := range compatSessionsFromLogs(RecentLogs(500), time.Time{}) {
		if sess.ID != id {
			continue
		}
		limit := 50
		if raw := r.URL.Query().Get("limit"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 || n > 100 {
				compatPlainError(w, http.StatusBadRequest, "Invalid query parameters")
				return
			}
			limit = n
		}
		_ = limit
		compatJSON(w, http.StatusOK, map[string]any{
			"sessionId": id, "capturing": false, "messages": []any{}, "nextCursor": nil,
		})
		return
	}
	compatPlainError(w, http.StatusNotFound, "Session not found")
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

func (s *Server) handleCompatMedia(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" || len(id) > 160 || strings.ContainsAny(id, "/\\") || strings.Contains(id, "..") {
		compatError(w, http.StatusNotFound, "Media not found")
		return
	}
	state := s.compat()
	state.mu.Lock()
	media, ok := state.media[id]
	state.mu.Unlock()
	if !ok {
		compatError(w, http.StatusNotFound, "Media not found")
		return
	}
	contentType := media.MimeType
	if contentType == "" {
		contentType = mime.TypeByExtension(path.Ext(id))
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(media.Content)))
	w.Header().Set("Content-Disposition", fmt.Sprintf("inline; filename=%q", id))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(media.Content)
}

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

// ─── cloud agents ────────────────────────────────────────────────────────────

var compatAgentProviders = []string{"jules", "devin", "codex-cloud", "cursor-cloud"}

type compatAgentSpec struct {
	Base, CreatePath, StatusPath, FollowupPath, AuthHeader, AuthPrefix string
}

var compatAgentSpecs = map[string]compatAgentSpec{
	"devin":        {"https://api.devin.ai/v1", "/sessions", "/sessions/", "/sessions/%s/message", "Authorization", "Bearer "},
	"jules":        {"https://jules.googleapis.com/v1alpha", "/sessions", "/sessions/", "/sessions/%s:sendMessage", "X-Goog-Api-Key", ""},
	"codex-cloud":  {"https://api.openai.com/v1", "/codex/cloud/tasks", "/codex/cloud/tasks/", "/codex/cloud/tasks/%s/followup", "Authorization", "Bearer "},
	"cursor-cloud": {"https://api.cursor.com/v0", "/agents", "/agents/", "/agents/%s/followup", "Authorization", "Bearer "},
}

func (s *Server) compatAgentCredential(providerID string) (compatAgentCredential, bool) {
	state := s.compat()
	state.mu.Lock()
	cred, ok := state.agentCreds[providerID]
	state.mu.Unlock()
	if ok {
		return cred, true
	}
	cfg, _ := config.Load(s.cfgPath)
	if cfg != nil {
		for i := range cfg.Providers {
			p := &cfg.Providers[i]
			entry := catalog.FindEntry(providerID)
			if p.ID != providerID && (entry == nil || p.ID != entry.Alias) {
				continue
			}
			apiKey := providerCredential(p)
			if apiKey == "" {
				continue
			}
			return compatAgentCredential{ProviderID: providerID, APIKey: apiKey, BaseURL: p.BaseURL}, true
		}
	}
	return compatAgentCredential{}, false
}

func maskCompatKey(key string) string {
	if len(key) <= 8 {
		return "****"
	}
	return key[:4] + "…" + key[len(key)-4:]
}

func (s *Server) handleAgentCredentials(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.compatAuthorize(r); !ok {
		compatError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	state := s.compat()
	if r.Method == http.MethodPost {
		var body struct {
			ProviderID string `json:"providerId"`
			APIKey     string `json:"apiKey"`
			BaseURL    string `json:"baseUrl"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			compatPlainError(w, http.StatusBadRequest, "Validation failed")
			return
		}
		known := false
		for _, id := range compatAgentProviders {
			if id == body.ProviderID {
				known = true
			}
		}
		if !known || body.APIKey == "" {
			compatPlainError(w, http.StatusBadRequest, "Validation failed")
			return
		}
		if body.BaseURL != "" && !strings.HasPrefix(body.BaseURL, "http://") && !strings.HasPrefix(body.BaseURL, "https://") {
			compatPlainError(w, http.StatusBadRequest, "Validation failed")
			return
		}
		state.mu.Lock()
		state.agentCreds[body.ProviderID] = compatAgentCredential{
			ProviderID: body.ProviderID, APIKey: body.APIKey, BaseURL: body.BaseURL,
		}
		state.mu.Unlock()
		compatJSON(w, http.StatusCreated, map[string]any{"data": map[string]any{
			"providerId": body.ProviderID, "apiKey": maskCompatKey(body.APIKey),
			"baseUrl": nullableString(body.BaseURL),
		}})
		return
	}
	data := []map[string]any{}
	state.mu.Lock()
	for _, cred := range state.agentCreds {
		data = append(data, map[string]any{
			"providerId": cred.ProviderID, "apiKey": maskCompatKey(cred.APIKey),
			"baseUrl": nullableString(cred.BaseURL),
		})
	}
	state.mu.Unlock()
	sort.Slice(data, func(i, j int) bool {
		return data[i]["providerId"].(string) < data[j]["providerId"].(string)
	})
	compatJSON(w, http.StatusOK, map[string]any{"data": data})
}

func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func (s *Server) handleAgentHealth(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.compatAuthorize(r); !ok {
		compatError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	names := map[string]string{"jules": "Jules", "devin": "Devin", "codex-cloud": "Codex Cloud", "cursor-cloud": "Cursor Cloud"}
	type health struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		Connected bool   `json:"connected"`
		LatencyMs int64  `json:"latencyMs"`
		Error     string `json:"error,omitempty"`
	}
	results := make([]health, 0, len(compatAgentProviders))
	for _, id := range compatAgentProviders {
		row := health{ID: id, Name: names[id]}
		cred, ok := s.compatAgentCredential(id)
		if !ok {
			row.Error = "No credentials configured"
			results = append(results, row)
			continue
		}
		spec := compatAgentSpecs[id]
		start := time.Now()
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		probe := strings.TrimRight(cred.BaseURL, "/")
		if probe == "" {
			probe = spec.Base
		}
		if probe == "" {
			cancel()
			row.Error = "No credentials configured"
			results = append(results, row)
			continue
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, probe+spec.CreatePath, nil)
		req.Header.Set(spec.AuthHeader, spec.AuthPrefix+cred.APIKey)
		resp, err := http.DefaultClient.Do(req)
		cancel()
		row.LatencyMs = time.Since(start).Milliseconds()
		if err != nil {
			row.Error = err.Error()
		} else {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			row.Connected = resp.StatusCode < 400
			if !row.Connected {
				row.Error = fmt.Sprintf("Provider returned HTTP %d", resp.StatusCode)
			}
		}
		results = append(results, row)
	}
	compatJSON(w, http.StatusOK, map[string]any{"providers": results})
}

func (s *Server) agentTaskRequest(cred compatAgentCredential, spec compatAgentSpec, method, path string, body any) (map[string]any, int, error) {
	base := strings.TrimRight(cred.BaseURL, "/")
	if base == "" {
		base = spec.Base
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, base+path, reader)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(spec.AuthHeader, spec.AuthPrefix+cred.APIKey)
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var decoded map[string]any
	_ = json.Unmarshal(raw, &decoded)
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		message := strings.TrimSpace(string(raw))
		if decoded != nil {
			if m, ok := decoded["error"].(map[string]any); ok {
				if msg, ok := m["message"].(string); ok {
					message = msg
				}
			} else if msg, ok := decoded["message"].(string); ok {
				message = msg
			}
		}
		if message == "" {
			message = fmt.Sprintf("Provider returned HTTP %d", resp.StatusCode)
		}
		return nil, resp.StatusCode, errors.New(message)
	}
	return decoded, resp.StatusCode, nil
}

func (s *Server) handleAgentTasks(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.compatAuthorize(r); !ok {
		compatError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	state := s.compat()
	if r.Method == http.MethodPost {
		var body struct {
			ProviderID string         `json:"providerId"`
			Prompt     string         `json:"prompt"`
			Source     map[string]any `json:"source"`
			Options    map[string]any `json:"options"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Prompt == "" || len(body.Prompt) > 10000 {
			compatPlainError(w, http.StatusBadRequest, "Validation failed")
			return
		}
		repoURL, _ := body.Source["repoUrl"].(string)
		if repoURL == "" {
			compatPlainError(w, http.StatusBadRequest, "Validation failed")
			return
		}
		spec, known := compatAgentSpecs[body.ProviderID]
		if !known {
			compatPlainError(w, http.StatusBadRequest, "Unknown provider: "+body.ProviderID)
			return
		}
		cred, ok := s.compatAgentCredential(body.ProviderID)
		if !ok {
			compatPlainError(w, http.StatusBadRequest, "No active credentials configured for cloud agent provider: "+body.ProviderID)
			return
		}
		var createBody map[string]any
		switch body.ProviderID {
		case "devin":
			createBody = map[string]any{"prompt": body.Prompt, "repo_url": repoURL}
			if branch, _ := body.Source["branch"].(string); branch != "" {
				createBody["branch"] = branch
			}
		case "jules":
			createBody = map[string]any{
				"prompt": body.Prompt, "title": body.Source["repoName"],
				"sourceContext": map[string]any{
					"source":            repoURL,
					"githubRepoContext": map[string]any{"startingBranch": body.Source["branch"]},
				},
			}
		case "codex-cloud":
			createBody = map[string]any{"prompt": body.Prompt, "repository": repoURL}
		case "cursor-cloud":
			source := map[string]any{"repository": repoURL}
			if branch, _ := body.Source["branch"].(string); branch != "" {
				source["ref"] = branch
			}
			createBody = map[string]any{"prompt": map[string]any{"text": body.Prompt}, "source": source}
		}
		result, status, err := s.agentTaskRequest(cred, spec, http.MethodPost, spec.CreatePath, createBody)
		if err != nil {
			compatPlainError(w, status, err.Error())
			return
		}
		externalID := ""
		if id, ok := result["id"].(string); ok {
			externalID = id
		}
		now := time.Now().UTC()
		task := &compatAgentTask{
			ID: "task_" + randomHex(8), ProviderID: body.ProviderID, ExternalID: externalID,
			Status: "queued", Prompt: body.Prompt, Source: body.Source, Options: body.Options,
			Activities: []any{}, CreatedAt: now, UpdatedAt: now,
		}
		state.mu.Lock()
		state.tasks[task.ID] = task
		state.mu.Unlock()
		compatJSON(w, http.StatusOK, map[string]any{"data": task})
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
	providerFilter := r.URL.Query().Get("provider")
	statusFilter := r.URL.Query().Get("status")
	state.mu.Lock()
	tasks := make([]*compatAgentTask, 0, len(state.tasks))
	for _, task := range state.tasks {
		if providerFilter != "" && task.ProviderID != providerFilter {
			continue
		}
		if statusFilter != "" && task.Status != statusFilter {
			continue
		}
		tasks = append(tasks, task)
	}
	state.mu.Unlock()
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].CreatedAt.After(tasks[j].CreatedAt) })
	if len(tasks) > limit {
		tasks = tasks[:limit]
	}
	compatJSON(w, http.StatusOK, map[string]any{"data": tasks})
}

func (s *Server) handleAgentTaskByID(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.compatAuthorize(r); !ok {
		compatError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	id := chi.URLParam(r, "id")
	state := s.compat()
	state.mu.Lock()
	task := state.tasks[id]
	state.mu.Unlock()
	if task == nil {
		compatPlainError(w, http.StatusNotFound, "Task not found")
		return
	}
	if r.Method == http.MethodDelete {
		state.mu.Lock()
		delete(state.tasks, id)
		state.mu.Unlock()
		compatJSON(w, http.StatusOK, map[string]any{"success": true, "id": id})
		return
	}
	spec := compatAgentSpecs[task.ProviderID]
	cred, hasCred := s.compatAgentCredential(task.ProviderID)
	if r.Method == http.MethodGet && task.ExternalID != "" && hasCred {
		if result, _, err := s.agentTaskRequest(cred, spec, http.MethodGet, spec.StatusPath+task.ExternalID, nil); err == nil {
			if status, ok := result["status"].(string); ok && status != "" {
				task.Status = strings.ToLower(status)
			}
			if activities, ok := result["activities"].([]any); ok {
				task.Activities = activities
			}
			task.UpdatedAt = time.Now().UTC()
		}
	}
	if r.Method == http.MethodPost {
		var body struct {
			Action  string `json:"action"`
			Message string `json:"message"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			compatPlainError(w, http.StatusBadRequest, "Validation failed")
			return
		}
		switch body.Action {
		case "cancel":
			if task.ExternalID != "" && hasCred {
				_, _, _ = s.agentTaskRequest(cred, spec, http.MethodPost,
					spec.FollowupPath[:strings.LastIndex(spec.FollowupPath, "/")]+"/"+task.ExternalID+"/cancel", map[string]any{})
			}
			task.Status = "cancelled"
		case "approve":
			if task.ExternalID != "" && hasCred {
				_, _, _ = s.agentTaskRequest(cred, spec, http.MethodPost,
					spec.FollowupPath[:strings.LastIndex(spec.FollowupPath, "/")]+"/"+task.ExternalID+"/approve", map[string]any{})
			}
			task.Status = "running"
		case "message":
			if body.Message == "" {
				compatPlainError(w, http.StatusBadRequest, "Validation failed")
				return
			}
			if task.ExternalID != "" && hasCred {
				if _, _, err := s.agentTaskRequest(cred, spec, http.MethodPost,
					fmt.Sprintf(spec.FollowupPath, task.ExternalID), map[string]any{"message": body.Message}); err != nil {
					compatPlainError(w, http.StatusBadGateway, err.Error())
					return
				}
			}
		default:
			compatPlainError(w, http.StatusBadRequest, "Validation failed")
			return
		}
		task.UpdatedAt = time.Now().UTC()
	}
	compatJSON(w, http.StatusOK, map[string]any{"data": task})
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
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
