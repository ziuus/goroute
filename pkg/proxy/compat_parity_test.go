package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ziuus/goroute/pkg/media"
	"github.com/ziuus/goroute/pkg/quota"
	"github.com/ziuus/goroute/pkg/router"
)

const compatTwoKeysYAML = "keys:\n" +
	"  - id: key_self\n    name: Self Key\n    key: sk-goroute-test-key\n    is_active: true\n    max_rpm: 60\n" +
	"  - id: key_other\n    name: Other Key\n    key: sk-goroute-other-key\n    is_active: true\n" +
	"providers: []\n"

func newCompatServer(t *testing.T, configYAML string) (*Server, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(configYAML), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	srv := NewServer(router.NewRouter(), quota.NewLimiter(), false)
	t.Cleanup(srv.Close)
	srv.SetConfigPaths(cfgPath, filepath.Join(dir, "store.json"))
	if err := srv.Reload(); err != nil {
		t.Fatalf("reload: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts
}

var selfAuth = map[string]string{"Authorization": "Bearer sk-goroute-test-key"}

// resetRequestLogs clears the shared ring so a test's counts are its own.
func resetRequestLogs() {
	globalLogHub.mu.Lock()
	globalLogHub.logs = globalLogHub.logs[:0]
	globalLogHub.mu.Unlock()
}

func recordSelfLog(entry RequestLog) {
	if entry.Timestamp.IsZero() {
		entry.Timestamp = time.Now().UTC()
	}
	RecordRequest(entry)
}

// /v1/me/status reports the calling key's own month, day and week with real
// token counts and a priced spend, never another key's traffic.
func TestSelfStatusPerKeyAttributionAndCost(t *testing.T) {
	resetRequestLogs()
	_, ts := newCompatServer(t, compatTwoKeysYAML)
	recordSelfLog(RequestLog{
		ID: "status-self-1", Model: "gpt-4o", Provider: "openai", StatusCode: 200,
		InputTokens: 1_000_000, OutputTokens: 1_000_000, DurationMs: 200,
		APIKeyID: "key_self", APIKeyName: "Self Key",
	})
	recordSelfLog(RequestLog{
		ID: "status-other-1", Model: "gpt-4o", Provider: "openai", StatusCode: 200,
		InputTokens: 9_000_000, OutputTokens: 9_000_000,
		APIKeyID: "key_other", APIKeyName: "Other Key",
	})

	status, body := compatDo(t, http.MethodGet, ts.URL+"/v1/me/status", nil, selfAuth)
	if status != http.StatusOK {
		t.Fatalf("status = %d %s", status, body)
	}
	var payload struct {
		APIKey struct{ ID, Name string } `json:"apiKey"`
		Usage  struct {
			Cost struct {
				Period string   `json:"period"`
				Used   float64  `json:"usedUsd"`
				Limit  *float64 `json:"limitUsd"`
				Start  string   `json:"periodStartAt"`
			} `json:"cost"`
			Tokens struct {
				Input int `json:"inputTokens"`
				Total int `json:"totalTokens"`
			} `json:"tokens"`
			Daily struct {
				Requests int     `json:"requests"`
				Cost     float64 `json:"costUsd"`
			} `json:"daily"`
		} `json:"usage"`
		Limits []struct {
			ID     string  `json:"id"`
			Source string  `json:"source"`
			Metric string  `json:"metric"`
			Limit  float64 `json:"limit"`
			Used   float64 `json:"used"`
		} `json:"limits"`
	}
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatalf("body %s: %v", body, err)
	}
	if payload.APIKey.ID != "key_self" || payload.APIKey.Name != "Self Key" {
		t.Errorf("apiKey = %+v", payload.APIKey)
	}
	if payload.Usage.Tokens.Input != 1_000_000 || payload.Usage.Tokens.Total != 2_000_000 {
		t.Errorf("tokens = %+v", payload.Usage.Tokens)
	}
	if payload.Usage.Cost.Used != 12.5 || payload.Usage.Cost.Period != "monthly" ||
		payload.Usage.Cost.Limit != nil || payload.Usage.Cost.Start == "" {
		t.Errorf("cost = %+v", payload.Usage.Cost)
	}
	if payload.Usage.Daily.Requests != 1 || payload.Usage.Daily.Cost != 12.5 {
		t.Errorf("daily = %+v", payload.Usage.Daily)
	}
	if len(payload.Limits) != 1 {
		t.Fatalf("limits = %+v", payload.Limits)
	}
	limit := payload.Limits[0]
	if limit.ID != "key_quota:rpm" || limit.Source != "key_quota" || limit.Metric != "requests" ||
		limit.Limit != 60 || limit.Used != 1 {
		t.Errorf("rpm limit = %+v", limit)
	}
}

// /v1/me/usage returns upstream's selfUsageResponseSchema with per-key rows.
func TestSelfUsageShapeAndFilters(t *testing.T) {
	resetRequestLogs()
	_, ts := newCompatServer(t, compatTwoKeysYAML)
	now := time.Now().UTC()
	recordSelfLog(RequestLog{
		ID: "usage-1", Timestamp: now.Add(-48 * time.Hour), Model: "gpt-4o",
		Provider: "openai", StatusCode: 200, InputTokens: 1000, OutputTokens: 500,
		DurationMs: 100, APIKeyID: "key_self",
	})
	recordSelfLog(RequestLog{
		ID: "usage-2", Timestamp: now.Add(-1 * time.Hour), Model: "claude-3-5-sonnet",
		Provider: "anthropic", StatusCode: 500, Error: "upstream", DurationMs: 300,
		APIKeyID: "key_self",
	})
	recordSelfLog(RequestLog{
		ID: "usage-other", Model: "gpt-4o", Provider: "openai", StatusCode: 200,
		InputTokens: 999_999, OutputTokens: 999_999, APIKeyID: "key_other",
	})

	status, body := compatDo(t, http.MethodGet, ts.URL+"/v1/me/usage?range=7d", nil, selfAuth)
	if status != http.StatusOK {
		t.Fatalf("usage = %d %s", status, body)
	}
	var payload struct {
		Range   string `json:"range"`
		Summary struct {
			Requests   int     `json:"requests"`
			Prompt     int     `json:"promptTokens"`
			Completion int     `json:"completionTokens"`
			Total      int     `json:"totalTokens"`
			Cost       float64 `json:"costUsd"`
			ListPrice  float64 `json:"listPriceUsd"`
			Success    int     `json:"successfulRequests"`
			Rate       float64 `json:"successRatePct"`
			Models     int     `json:"uniqueModels"`
			First      *string `json:"firstRequest"`
			Last       *string `json:"lastRequest"`
		} `json:"summary"`
		Coverage     map[string]any   `json:"coverage"`
		Daily        []map[string]any `json:"daily"`
		DailyByModel []map[string]any `json:"dailyByModel"`
		ByModel      []map[string]any `json:"byModel"`
		ByProvider   []map[string]any `json:"byProvider"`
		Truncated    bool             `json:"byModelTruncated"`
	}
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatalf("body %s: %v", body, err)
	}
	if payload.Range != "7d" {
		t.Errorf("range = %q", payload.Range)
	}
	if payload.Summary.Requests != 2 || payload.Summary.Prompt != 1000 ||
		payload.Summary.Completion != 500 || payload.Summary.Total != 1500 {
		t.Errorf("summary = %+v", payload.Summary)
	}
	if payload.Summary.Cost != 0.0075 || payload.Summary.ListPrice != 0.0075 {
		t.Errorf("cost = %+v", payload.Summary)
	}
	if payload.Summary.Success != 1 || payload.Summary.Rate != 50 || payload.Summary.Models != 2 {
		t.Errorf("success/models = %+v", payload.Summary)
	}
	if payload.Summary.First == nil || payload.Summary.Last == nil {
		t.Errorf("request dates = %+v", payload.Summary)
	}
	if len(payload.ByModel) != 2 || payload.Truncated {
		t.Errorf("byModel = %+v truncated=%v", payload.ByModel, payload.Truncated)
	}
	if len(payload.ByProvider) != 2 || payload.ByProvider[0]["provider"] != "anthropic" {
		t.Errorf("byProvider = %+v", payload.ByProvider)
	}
	if len(payload.Daily) != 2 || len(payload.DailyByModel) != 2 {
		t.Errorf("daily = %+v dailyByModel=%+v", payload.Daily, payload.DailyByModel)
	}
	for _, key := range []string{"from", "to", "retentionDays", "truncatedByRetention"} {
		if _, ok := payload.Coverage[key]; !ok {
			t.Errorf("coverage missing %s: %+v", key, payload.Coverage)
		}
	}

	// A key with no traffic gets an empty (not fabricated) series.
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/me/usage?range=1d", nil,
		map[string]string{"Authorization": "Bearer sk-goroute-other-key"})
	if status != http.StatusOK {
		t.Fatalf("other usage = %d %s", status, body)
	}
	var other struct {
		Summary struct {
			Requests   int `json:"requests"`
			Prompt     int `json:"promptTokens"`
			Completion int `json:"completionTokens"`
		} `json:"summary"`
		ByModel []any `json:"byModel"`
	}
	_ = json.Unmarshal([]byte(body), &other)
	if other.Summary.Requests != 1 || other.Summary.Prompt != 999999 ||
		other.Summary.Completion != 999999 || len(other.ByModel) != 1 {
		t.Errorf("other key usage should only see its own rows: %s", body)
	}

	for _, query := range []string{"range=all", "range=7d&range=30d", "range=bogus"} {
		status, _ = compatDo(t, http.MethodGet, ts.URL+"/v1/me/usage?"+query, nil, selfAuth)
		if status != http.StatusBadRequest {
			t.Errorf("%s = %d", query, status)
		}
	}
}

// /v1/me/quota derives pools from the provider the key can reach, with the
// key's RPM plan dimension and its own consumed requests.
func TestSelfQuotaPoolsAndLending(t *testing.T) {
	resetRequestLogs()
	configYAML := compatTwoKeysYAML + "" // providers added below
	configYAML = strings.Replace(configYAML, "providers: []\n",
		"providers:\n  - id: openai\n    type: openai\n    base_url: https://api.openai.com/v1\n    api_key: sk-up\n", 1)
	srv, ts := newCompatServer(t, configYAML)
	// No pool exists yet: the key is allocated nowhere, so the view is empty.
	status, body := compatDo(t, http.MethodGet, ts.URL+"/v1/me/quota/openai", nil, selfAuth)
	if status != http.StatusOK || !strings.Contains(body, `"pools":[]`) {
		t.Fatalf("unpooled view = %d %s", status, body)
	}

	// A pool created through the admin API becomes the self-service pool.
	status, body = compatDo(t, http.MethodPost, ts.URL+"/api/quota/pools",
		strings.NewReader(`{"connectionId":"openai","name":"Shared OpenAI","allocations":[{"apiKeyId":"key_self","weight":100,"policy":"hard"}]}`),
		map[string]string{"Authorization": "Bearer sk-goroute-test-key", "Content-Type": "application/json"})
	if status != http.StatusCreated || !strings.Contains(body, `"pool"`) {
		t.Fatalf("create pool = %d %s", status, body)
	}
	var created struct {
		Pool struct {
			ID string `json:"id"`
		} `json:"pool"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil || created.Pool.ID == "" {
		t.Fatalf("created pool = %s (%v)", body, err)
	}
	status, body = compatDo(t, http.MethodPatch, ts.URL+"/api/quota/pools/"+created.Pool.ID,
		strings.NewReader(`{"memberBreakdown":true}`),
		map[string]string{"Authorization": "Bearer sk-goroute-test-key", "Content-Type": "application/json"})
	if status != http.StatusOK || !strings.Contains(body, `"memberBreakdown":true`) {
		t.Fatalf("patch pool = %d %s", status, body)
	}

	// One completed request after the pool exists is recorded in the quota
	// consumption ledger and shows up as the pool's used total.
	srv.recordQuotaConsumption(RequestLog{
		ID: "quota-1", Model: "gpt-4o", Provider: "openai", StatusCode: 200,
		InputTokens: 10, OutputTokens: 5, APIKeyID: "key_self",
	})

	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/me/quota/openai", nil, selfAuth)
	if status != http.StatusOK {
		t.Fatalf("quota = %d %s", status, body)
	}
	var view struct {
		Provider string `json:"provider"`
		Pools    []struct {
			Ref        string `json:"ref"`
			Provider   string `json:"provider"`
			BorrowMode string `json:"borrowMode"`
			Dimensions []struct {
				Unit   string  `json:"unit"`
				Window string  `json:"window"`
				Limit  float64 `json:"limit"`
				Total  struct {
					Used int `json:"used"`
				} `json:"total"`
			} `json:"dimensions"`
		} `json:"pools"`
		AvailableModels []string       `json:"availableModels"`
		Blocks          map[string]any `json:"blocks"`
	}
	if err := json.Unmarshal([]byte(body), &view); err != nil {
		t.Fatalf("body %s: %v", body, err)
	}
	if view.Provider != "openai" || len(view.Pools) != 1 {
		t.Fatalf("view = %+v", view)
	}
	pool := view.Pools[0]
	if !strings.HasPrefix(pool.Ref, "qpr_") || len(pool.Ref) != 36 || pool.Provider != "openai" ||
		pool.BorrowMode != "saturation" || len(pool.Dimensions) != 1 {
		t.Errorf("pool = %+v", pool)
	}
	dimension := pool.Dimensions[0]
	if dimension.Unit != "requests" || dimension.Window != "hourly" || dimension.Limit != 3600 ||
		dimension.Total.Used != 1 {
		t.Errorf("dimension = %+v", dimension)
	}
	if len(view.AvailableModels) == 0 || !strings.HasPrefix(view.AvailableModels[0], "openai/") {
		t.Errorf("availableModels = %+v", view.AvailableModels)
	}
	if _, ok := view.Blocks["schedules"]; !ok {
		t.Errorf("blocks = %+v", view.Blocks)
	}

	// A provider the key has no pool in answers 200 with pools: [].
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/me/quota/anthropic", nil, selfAuth)
	if status != http.StatusOK || !strings.Contains(body, `"pools":[]`) {
		t.Errorf("empty provider = %d %s", status, body)
	}
	status, _ = compatDo(t, http.MethodGet, ts.URL+"/v1/me/quota/bad%20provider", nil, selfAuth)
	if status != http.StatusBadRequest {
		t.Errorf("invalid provider = %d", status)
	}

	patch := func(payload string) (int, string) {
		return compatDo(t, http.MethodPatch, ts.URL+"/v1/me/quota/openai",
			strings.NewReader(payload),
			map[string]string{"Authorization": "Bearer sk-goroute-test-key", "Content-Type": "application/json"})
	}
	status, body = patch(fmt.Sprintf(`{"pool":%q,"lendingPercent":50}`, pool.Ref))
	if status != http.StatusForbidden || !strings.Contains(body, "Lending is not enabled") {
		t.Errorf("lending consent = %d %s", status, body)
	}
	status, body = patch(fmt.Sprintf(`{"pool":%q,"lendingPercent":0}`, pool.Ref))
	if status != http.StatusOK || !strings.Contains(body, pool.Ref) {
		t.Errorf("withdraw = %d %s", status, body)
	}
	status, body = patch(`{"pool":"qpr_00000000000000000000000000000000","lendingPercent":0}`)
	if status != http.StatusNotFound || !strings.Contains(body, "Pool not found") {
		t.Errorf("unknown pool = %d %s", status, body)
	}
	status, _ = patch(`{"pool":"qpr_00000000000000000000000000000000","lendingPercent":50,"lendingUntil":1}`)
	if status != http.StatusBadRequest {
		t.Errorf("past deadline = %d", status)
	}
	status, _ = patch(`{"pool":"nope","lendingPercent":0}`)
	if status != http.StatusBadRequest {
		t.Errorf("bad body = %d", status)
	}
}

func TestSelfSessionsFiltersAndPaging(t *testing.T) {
	resetRequestLogs()
	_, ts := newCompatServer(t, compatTwoKeysYAML)
	now := time.Now().UTC()
	for i, entry := range []RequestLog{
		{ID: "sess-a-1", ClientSessionID: "sess-a", Client: "codex", ProjectName: "alpha",
			Model: "gpt-4o", Provider: "openai", StatusCode: 200, InputTokens: 10, OutputTokens: 5},
		{ID: "sess-a-2", ClientSessionID: "sess-a", Client: "codex", ProjectName: "alpha",
			Model: "gpt-4o", Provider: "openai", StatusCode: 500, Error: "boom"},
		{ID: "sess-b-1", ClientSessionID: "sess-b", Client: "claude-code", ProjectName: "beta",
			Model: "claude-3-5-sonnet", Provider: "anthropic", StatusCode: 200,
			InputTokens: 100, OutputTokens: 50},
	} {
		entry.Timestamp = now.Add(time.Duration(-i) * time.Minute)
		entry.APIKeyID = "key_self"
		recordSelfLog(entry)
	}

	status, body := compatDo(t, http.MethodGet, ts.URL+"/v1/me/sessions?sort=requests&order=desc&limit=1", nil, selfAuth)
	if status != http.StatusOK {
		t.Fatalf("sessions = %d %s", status, body)
	}
	var list struct {
		Sessions []selfSession `json:"sessions"`
		Total    int           `json:"total"`
		Limit    int           `json:"limit"`
	}
	_ = json.Unmarshal([]byte(body), &list)
	if list.Total != 2 || list.Limit != 1 || len(list.Sessions) != 1 {
		t.Fatalf("list = %+v", list)
	}
	top := list.Sessions[0]
	if top.ClientSessionID != "sess-a" || top.RequestCount != 2 || top.ErrorCount != 1 ||
		top.Tokens.Total != 15 || top.ProjectName != "alpha" || top.Client != "codex" ||
		top.CostUSD == 0 || top.APIKeyID != "key_self" {
		t.Errorf("top session = %+v", top)
	}

	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/me/sessions?project=beta", nil, selfAuth)
	if status != http.StatusOK {
		t.Fatalf("filtered = %d %s", status, body)
	}
	_ = json.Unmarshal([]byte(body), &list)
	if list.Total != 1 || list.Sessions[0].ClientSessionID != "sess-b" {
		t.Errorf("project filter = %+v", list)
	}

	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/me/sessions/"+top.ID, nil, selfAuth)
	if status != http.StatusOK || !strings.Contains(body, `"recentRequests"`) ||
		!strings.Contains(body, `"latencyMs"`) {
		t.Errorf("detail = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/me/sessions/"+top.ID+"/messages?limit=1", nil, selfAuth)
	if status != http.StatusOK || !strings.Contains(body, `"sessionId"`) {
		t.Errorf("messages = %d %s", status, body)
	}
	for _, query := range []string{"sort=bogus", "order=bogus", "limit=0", "offset=-1", "from=not-a-date"} {
		status, _ = compatDo(t, http.MethodGet, ts.URL+"/v1/me/sessions?"+query, nil, selfAuth)
		if status != http.StatusBadRequest {
			t.Errorf("%s = %d", query, status)
		}
	}
}

// The video pipeline persists generated bytes under the owner and the media
// route serves them back only to that owner.
func TestMediaCreateThenReadOwnership(t *testing.T) {
	resetRequestLogs()
	srv, ts := newCompatServer(t, compatTwoKeysYAML)
	content := []byte("generated-video-bytes")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write(content)
	}))
	defer upstream.Close()

	req := httptest.NewRequest(http.MethodPost, "http://gateway.local/v1/videos/generations", nil)
	req.Header.Set("Authorization", "Bearer sk-goroute-test-key")
	result := &media.VideoResult{Data: []media.VideoData{{URL: upstream.URL + "/video.mp4", Format: "mp4"}}}
	srv.storeGeneratedVideoMedia(req, "", result)

	mediaURL := result.Data[0].URL
	prefix := "http://gateway.local/api/v1/media/"
	if !strings.HasPrefix(mediaURL, prefix) {
		t.Fatalf("media url = %q", mediaURL)
	}
	id := strings.TrimPrefix(mediaURL, prefix)
	if !compatMediaIDPattern.MatchString(id) {
		t.Fatalf("media id = %q", id)
	}

	status, body := compatDo(t, http.MethodGet, ts.URL+"/api/v1/media/"+id, nil, selfAuth)
	if status != http.StatusOK || body != string(content) {
		t.Errorf("read = %d %q", status, body)
	}
	status, _ = compatDo(t, http.MethodGet, ts.URL+"/api/v1/media/"+id, nil,
		map[string]string{"Authorization": "Bearer sk-goroute-other-key"})
	if status != http.StatusNotFound {
		t.Errorf("other owner = %d", status)
	}
	status, _ = compatDo(t, http.MethodGet, ts.URL+"/api/v1/media/"+id, nil, nil)
	if status != http.StatusNotFound {
		t.Errorf("anonymous read of keyed media = %d", status)
	}
	status, _ = compatDo(t, http.MethodGet, ts.URL+"/api/v1/media/../../etc/passwd", nil, selfAuth)
	if status != http.StatusNotFound {
		t.Errorf("path traversal = %d", status)
	}
}

// Cloud agent adapters send upstream's exact create bodies and map upstream
// statuses, activities, results and failures.
func TestCloudAgentAdapterParity(t *testing.T) {
	resetRequestLogs()
	type captured struct {
		path string
		auth string
		body map[string]any
	}
	gets := map[string]map[string]any{
		"/sessions/jules-1": {
			"state": "COMPLETED",
			"outputs": []any{map[string]any{"pullRequest": map[string]any{
				"url": "https://github.com/o/r/pull/7", "title": "Fix", "description": "commit",
			}}},
		},
		"/sessions/jules-1/activities?pageSize=30": map[string]any{"activities": []any{
			map[string]any{"id": "a1", "createTime": "2026-01-01T00:00:00Z",
				"progressUpdated": map[string]any{"title": "step", "description": "work"}},
		}},
		"/sessions/devin-1": map[string]any{
			"status": "completed", "output": "done", "pr_url": "https://github.com/o/r/pull/8",
			"duration": 42, "messages": []any{map[string]any{"content": "hello", "created_at": "2026-01-01T00:00:00Z"}},
		},
		"/codex/cloud/tasks": map[string]any{"data": []any{}},
	}
	var last captured
	var seen []string
	stub := newStubServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		seen = append(seen, r.Method+" "+r.URL.Path)
		last = captured{path: r.URL.Path, auth: r.Header.Get("Authorization"), body: map[string]any{}}
		if googleKey := r.Header.Get("X-Goog-Api-Key"); googleKey != "" {
			last.auth = "X-Goog-Api-Key " + googleKey
		}
		if r.Method == http.MethodGet {
			if payload, ok := gets[r.URL.RequestURI()]; ok {
				_ = json.NewEncoder(w).Encode(payload)
				return
			}
			if r.URL.Path == "/sessions" || r.URL.Path == "/agents" || r.URL.Path == "/codex/cloud/tasks" {
				_, _ = w.Write([]byte(`{"sessions":[]}`))
				return
			}
		}
		_ = json.Unmarshal(body, &last.body)
		switch r.URL.Path {
		case "/sessions":
			if r.Header.Get("X-Goog-Api-Key") != "" {
				last.auth = "X-Goog-Api-Key " + r.Header.Get("X-Goog-Api-Key")
				_, _ = w.Write([]byte(`{"name":"sessions/jules-1"}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":"devin-1","status":"running"}`))
		case "/codex/cloud/tasks":
			_, _ = w.Write([]byte(`{"id":"codex-1","status":"pending"}`))
		case "/agents":
			_, _ = w.Write([]byte(`{"id":"cursor-1","status":"RUNNING"}`))
		case "/sessions/devin-1/message":
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/sessions/jules-1:approvePlan":
			_, _ = w.Write([]byte(`{}`))
		case "/sessions/jules-1:sendMessage":
			_, _ = w.Write([]byte(`{}`))
		case "/agents/cursor-1/followup":
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"bad request"}`))
		}
	})
	_, ts := newCompatServer(t, compatTwoKeysYAML)

	save := func(providerID string) {
		status, body := compatDo(t, http.MethodPost, ts.URL+"/v1/agents/credentials",
			strings.NewReader(fmt.Sprintf(`{"providerId":%q,"apiKey":"%s-key","baseUrl":%q}`, providerID, providerID, stub.URL)),
			map[string]string{"Authorization": "Bearer sk-goroute-test-key", "Content-Type": "application/json"})
		if status != http.StatusCreated {
			t.Fatalf("save %s = %d %s", providerID, status, body)
		}
	}
	save("devin")
	save("jules")
	save("codex-cloud")
	save("cursor-cloud")

	create := func(payload string) (int, map[string]any) {
		status, body := compatDo(t, http.MethodPost, ts.URL+"/v1/agents/tasks", strings.NewReader(payload),
			map[string]string{"Authorization": "Bearer sk-goroute-test-key", "Content-Type": "application/json"})
		var decoded struct {
			Data map[string]any `json:"data"`
		}
		_ = json.Unmarshal([]byte(body), &decoded)
		if status != http.StatusCreated {
			t.Logf("create response %d %s", status, body)
		}
		return status, decoded.Data
	}

	// Devin: prompt/repo_url/branch, Bearer auth, running status.
	status, task := create(`{"providerId":"devin","prompt":"fix","source":{"repoName":"r","repoUrl":"https://github.com/o/r","branch":"dev"},"options":{}}`)
	if status != http.StatusCreated {
		t.Fatalf("devin create = %d", status)
	}
	devinTaskID, _ := task["id"].(string)
	if last.path != "/sessions" || last.auth != "Bearer devin-key" ||
		last.body["prompt"] != "fix" || last.body["repo_url"] != "https://github.com/o/r" ||
		last.body["branch"] != "dev" || task["status"] != "running" || task["externalId"] != "devin-1" {
		t.Errorf("devin wire = %+v task=%+v", last, task)
	}

	// Jules: source resource name, starting branch, title, X-Goog-Api-Key.
	status, task = create(`{"providerId":"jules","prompt":"fix","source":{"repoName":"r","repoUrl":"https://github.com/o/r"},"options":{"autoCreatePr":true,"planApprovalRequired":true}}`)
	if status != http.StatusCreated {
		t.Fatalf("jules create = %d", status)
	}
	context, _ := last.body["sourceContext"].(map[string]any)
	githubCtx, _ := context["githubRepoContext"].(map[string]any)
	if last.path != "/sessions" || last.auth != "X-Goog-Api-Key jules-key" ||
		context["source"] != "sources/github/o/r" || githubCtx["startingBranch"] != "main" ||
		last.body["title"] != "r" || last.body["automationMode"] != "AUTO_CREATE_PR" ||
		last.body["requirePlanApproval"] != true || task["externalId"] != "jules-1" ||
		task["status"] != "queued" {
		t.Errorf("jules wire = %+v task=%+v", last, task)
	}

	// Codex Cloud: repository_context and environment.setup.
	status, task = create(`{"providerId":"codex-cloud","prompt":"fix","source":{"repoName":"r","repoUrl":"https://github.com/o/r","branch":"dev"},"options":{"environment":{"A":"1"}}}`)
	if status != http.StatusCreated {
		t.Fatalf("codex create = %d", status)
	}
	environment, _ := last.body["environment"].(map[string]any)
	setup, _ := environment["setup"].(map[string]any)
	if last.path != "/codex/cloud/tasks" || last.body["repository_context"] != "https://github.com/o/r" ||
		last.body["branch"] != "dev" || setup["A"] != "1" || task["status"] != "queued" {
		t.Errorf("codex wire = %+v task=%+v", last, task)
	}

	// Cursor Cloud: prompt.text / source.repository / autoCreatePr, status map.
	status, task = create(`{"providerId":"cursor-cloud","prompt":"fix","source":{"repoName":"r","repoUrl":"https://github.com/o/r","branch":"dev"},"options":{"autoCreatePr":true}}`)
	if status != http.StatusCreated {
		t.Fatalf("cursor create = %d", status)
	}
	prompt, _ := last.body["prompt"].(map[string]any)
	source, _ := last.body["source"].(map[string]any)
	if last.path != "/agents" || last.auth != "Bearer cursor-cloud-key" ||
		prompt["text"] != "fix" || source["repository"] != "https://github.com/o/r" ||
		source["ref"] != "dev" || last.body["autoCreatePr"] != true ||
		task["status"] != "running" || task["externalId"] != "cursor-1" {
		t.Errorf("cursor wire = %+v task=%+v", last, task)
	}

	// Task GET syncs the adapter's activities and result.
	status, body := compatDo(t, http.MethodGet, ts.URL+"/v1/agents/tasks/"+devinTaskID, nil, selfAuth)
	if status != http.StatusOK || !strings.Contains(body, `"completed"`) ||
		!strings.Contains(body, `"prUrl":"https://github.com/o/r/pull/8"`) ||
		!strings.Contains(body, `"content":"hello"`) {
		t.Errorf("devin sync = %d %s", status, body)
	}
	var listed struct {
		Data []map[string]any `json:"data"`
	}
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/agents/tasks?provider=jules", nil, selfAuth)
	if status != http.StatusOK {
		t.Fatalf("list = %d %s", status, body)
	}
	_ = json.Unmarshal([]byte(body), &listed)
	if len(listed.Data) != 1 || listed.Data[0]["providerId"] != "jules" {
		t.Errorf("jules list = %s", body)
	}

	// Message actions use each adapter's own path and body.
	post := func(taskID, payload string) (int, string) {
		return compatDo(t, http.MethodPost, ts.URL+"/v1/agents/tasks/"+taskID, strings.NewReader(payload),
			map[string]string{"Authorization": "Bearer sk-goroute-test-key", "Content-Type": "application/json"})
	}
	status, body = post(devinTaskID, `{"action":"message","message":"keep going"}`)
	if status != http.StatusOK || last.path != "/sessions/devin-1/message" ||
		last.body["content"] != "keep going" {
		t.Errorf("devin message = %d %s wire=%+v", status, body, last)
	}
	status, body = post(listed.Data[0]["id"].(string), `{"action":"approve"}`)
	if status != http.StatusOK || last.path != "/sessions/jules-1:approvePlan" {
		t.Errorf("jules approve = %d %s wire=%+v", status, body, last)
	}
	status, body = post(listed.Data[0]["id"].(string), `{"action":"message","message":"go"}`)
	if status != http.StatusOK || last.path != "/sessions/jules-1:sendMessage" ||
		last.body["prompt"] != "go" || last.auth != "X-Goog-Api-Key jules-key" {
		t.Errorf("jules message = %d %s wire=%+v", status, body, last)
	}
	status, body = post(listed.Data[0]["id"].(string), `{"action":"bogus"}`)
	if status != http.StatusBadRequest {
		t.Errorf("invalid action = %d %s", status, body)
	}

	// The collection DELETE removes a task by ?id= like upstream's route.
	status, body = compatDo(t, http.MethodDelete, ts.URL+"/v1/agents/tasks", nil,
		map[string]string{"Authorization": "Bearer sk-goroute-test-key"})
	if status != http.StatusBadRequest || !strings.Contains(body, "Task ID required") {
		t.Errorf("collection delete without id = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodDelete, ts.URL+"/v1/agents/tasks?id="+devinTaskID, nil,
		map[string]string{"Authorization": "Bearer sk-goroute-test-key"})
	if status != http.StatusOK || !strings.Contains(body, `"success":true`) {
		t.Errorf("collection delete = %d %s", status, body)
	}
	status, _ = compatDo(t, http.MethodGet, ts.URL+"/v1/agents/tasks/"+devinTaskID, nil, selfAuth)
	if status != http.StatusNotFound {
		t.Errorf("deleted task = %d", status)
	}

	// Upstream failure maps to the route's fixed 500 with the upstream body.
	failure := newStubServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"quota exhausted"}`))
	})
	status, body = compatDo(t, http.MethodPost, ts.URL+"/v1/agents/credentials",
		strings.NewReader(fmt.Sprintf(`{"providerId":"devin","apiKey":"devin-key","baseUrl":%q}`, failure.URL)),
		map[string]string{"Authorization": "Bearer sk-goroute-test-key", "Content-Type": "application/json"})
	if status != http.StatusCreated {
		t.Fatalf("resave devin = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodPost, ts.URL+"/v1/agents/tasks",
		strings.NewReader(`{"providerId":"devin","prompt":"x","source":{"repoName":"r","repoUrl":"https://github.com/o/r"}}`),
		map[string]string{"Authorization": "Bearer sk-goroute-test-key", "Content-Type": "application/json"})
	if status != http.StatusInternalServerError || !strings.Contains(body, "HTTP 400") ||
		!strings.Contains(body, "quota exhausted") {
		t.Errorf("upstream failure = %d %s", status, body)
	}
}
