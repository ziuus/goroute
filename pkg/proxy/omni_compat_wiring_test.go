package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// newStubServer captures the request body for wire assertions.
func newStubServer(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, body []byte)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		handler(w, r, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

const compatKeyYAML = "keys:\n  - id: key_self\n    name: Self Key\n    key: sk-goroute-test-key\n    is_active: true\n    max_rpm: 60\nproviders: []\n"

func compatDo(t *testing.T, method, url string, body io.Reader, headers map[string]string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func compatJSONPost(t *testing.T, url, body string) (int, string) {
	t.Helper()
	return compatDo(t, http.MethodPost, url, strings.NewReader(body), map[string]string{"Content-Type": "application/json"})
}

// Every support route exists and enforces the key when one is configured.
func TestOmniCompatRoutesRequireKey(t *testing.T) {
	ts := newReloadedServer(t, compatKeyYAML)
	gets := []string{
		"/v1/explain/routing", "/v1/me/status", "/v1/me/usage", "/v1/me/sessions",
		"/v1/me/quota/openai", "/v1/files", "/v1/registered-keys", "/v1/agents/credentials",
		"/v1/agents/health", "/v1/agents/tasks",
	}
	for _, path := range gets {
		status, body := compatDo(t, http.MethodGet, ts.URL+path, nil, nil)
		if status != http.StatusUnauthorized {
			t.Errorf("GET %s without a key = %d %s", path, status, body)
		}
	}
	status, body := compatJSONPost(t, ts.URL+"/v1/session-leases", `{"action":"status","generation":1}`)
	if status != http.StatusUnauthorized && status != http.StatusUnsupportedMediaType {
		t.Errorf("session-leases without a key = %d %s", status, body)
	}

	auth := map[string]string{"Authorization": "Bearer sk-goroute-test-key"}
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/me/status", nil, auth)
	if status != http.StatusOK || !strings.Contains(body, `"apiKey"`) || !strings.Contains(body, "key_self") {
		t.Errorf("me/status = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/explain/routing?limit=5", nil, auth)
	if status != http.StatusOK || !strings.Contains(body, `"routing_explain"`) {
		t.Errorf("explain/routing = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/me/usage?range=bogus", nil, auth)
	if status != http.StatusBadRequest || !strings.Contains(body, "Invalid range") {
		t.Errorf("me/usage invalid range = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/me/quota/openai", nil, auth)
	if status != http.StatusOK || !strings.Contains(body, `"pools":[]`) {
		t.Errorf("me/quota = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodPatch, ts.URL+"/v1/me/quota/openai", strings.NewReader(`{"consent":true}`),
		map[string]string{"Content-Type": "application/json"})
	if status != http.StatusUnauthorized {
		t.Errorf("me/quota PATCH without key = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodPatch, ts.URL+"/v1/me/quota/openai",
		strings.NewReader(`{"consent":true}`),
		map[string]string{"Authorization": "Bearer sk-goroute-test-key", "Content-Type": "application/json"})
	if status != http.StatusBadRequest || !strings.Contains(body, "lendingPercent") {
		t.Errorf("me/quota PATCH validation = %d %s", status, body)
	}
}

func TestOmniCompatExplainReflectsRequests(t *testing.T) {
	ts := newReloadedServer(t, "providers: []\n")
	RecordRequest(RequestLog{
		ID: "explain-1", Timestamp: time.Now(), Endpoint: "/v1/chat/completions",
		Model: "gpt-5", Provider: "openai", StatusCode: 200, DurationMs: 120,
		InputTokens: 10, OutputTokens: 5, Tokens: 15,
	})
	status, body := compatDo(t, http.MethodGet, ts.URL+"/v1/explain/routing?limit=50", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("status = %d %s", status, body)
	}
	var payload struct {
		Object string `json:"object"`
		Events []struct {
			Provider string `json:"provider"`
			Model    string `json:"model"`
			Outcome  string `json:"outcome"`
		} `json:"events"`
		Quality []struct {
			Provider       string  `json:"provider"`
			SuccessRate    float64 `json:"successRate"`
			Classification string  `json:"classification"`
		} `json:"quality"`
	}
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatalf("body %s: %v", body, err)
	}
	if payload.Object != "routing_explain" || len(payload.Events) == 0 {
		t.Fatalf("payload = %+v", payload)
	}
	found := false
	for _, event := range payload.Events {
		if event.Provider == "openai" && event.Model == "gpt-5" && event.Outcome == "success" {
			found = true
		}
	}
	if !found {
		t.Errorf("explain events missing the recorded request: %+v", payload.Events)
	}
	if len(payload.Quality) == 0 || payload.Quality[0].Classification == "" ||
		payload.Quality[0].SuccessRate != 1 {
		t.Errorf("quality = %+v", payload.Quality)
	}
}

func TestOmniCompatFilesLifecycle(t *testing.T) {
	ts := newReloadedServer(t, "providers: []\n")

	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	part, _ := writer.CreateFormFile("file", "notes.txt")
	_, _ = part.Write([]byte("hello goroute"))
	_ = writer.WriteField("purpose", "batch")
	_ = writer.Close()
	status, body := compatDo(t, http.MethodPost, ts.URL+"/v1/files", &buf,
		map[string]string{"Content-Type": writer.FormDataContentType()})
	if status != http.StatusOK || !strings.Contains(body, `"filename":"notes.txt"`) ||
		!strings.Contains(body, `"purpose":"batch"`) || !strings.Contains(body, `"bytes":13`) {
		t.Fatalf("upload = %d %s", status, body)
	}
	var uploaded struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &uploaded); err != nil || uploaded.ID == "" {
		t.Fatalf("upload body %s: %v", body, err)
	}

	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/files?limit=5", nil, nil)
	if status != http.StatusOK || !strings.Contains(body, uploaded.ID) || !strings.Contains(body, `"total_count":1`) {
		t.Errorf("list = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/files/"+uploaded.ID+"/content", nil, nil)
	if status != http.StatusOK || body != "hello goroute" {
		t.Errorf("content = %d %q", status, body)
	}
	status, body = compatDo(t, http.MethodDelete, ts.URL+"/v1/files/"+uploaded.ID, nil, nil)
	if status != http.StatusOK || !strings.Contains(body, `"deleted":true`) {
		t.Errorf("delete = %d %s", status, body)
	}
	status, _ = compatDo(t, http.MethodGet, ts.URL+"/v1/files/"+uploaded.ID, nil, nil)
	if status != http.StatusNotFound {
		t.Errorf("deleted file read = %d", status)
	}
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/files?limit=0", nil, nil)
	if status != http.StatusBadRequest || !strings.Contains(body, "limit must be between") {
		t.Errorf("invalid limit = %d %s", status, body)
	}
}

func TestOmniCompatRegisteredKeys(t *testing.T) {
	ts := newReloadedServer(t, "providers: []\n")
	status, body := compatJSONPost(t, ts.URL+"/v1/registered-keys",
		`{"name":"ci","provider":"openai","accountId":"acct","idempotencyKey":"idem-1"}`)
	if status != http.StatusCreated || !strings.Contains(body, `"key":"rk-`) ||
		!strings.Contains(body, "will not be shown again") {
		t.Fatalf("issue = %d %s", status, body)
	}
	var issued struct {
		KeyID string `json:"keyId"`
	}
	_ = json.Unmarshal([]byte(body), &issued)
	status, body = compatJSONPost(t, ts.URL+"/v1/registered-keys",
		`{"name":"ci-2","provider":"openai","accountId":"acct","idempotencyKey":"idem-1"}`)
	if status != http.StatusConflict || !strings.Contains(body, "IDEMPOTENCY_CONFLICT") {
		t.Errorf("idempotency conflict = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/registered-keys?provider=openai", nil, nil)
	if status != http.StatusOK || !strings.Contains(body, issued.KeyID) || strings.Contains(body, `"key":`) {
		t.Errorf("list = %d %s", status, body)
	}
	status, body = compatJSONPost(t, ts.URL+"/v1/registered-keys/"+issued.KeyID+"/revoke", `{}`)
	if status != http.StatusOK || !strings.Contains(body, `"success":true`) {
		t.Errorf("revoke = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodDelete, ts.URL+"/v1/registered-keys/"+issued.KeyID, nil, nil)
	if status != http.StatusNotFound {
		t.Errorf("double revoke = %d %s", status, body)
	}
	status, body = compatJSONPost(t, ts.URL+"/v1/registered-keys", `{"name":""}`)
	if status != http.StatusBadRequest {
		t.Errorf("invalid issue = %d %s", status, body)
	}
}

func TestOmniCompatSessionLeases(t *testing.T) {
	ts := newReloadedServer(t, compatKeyYAML)
	auth := map[string]string{"Authorization": "Bearer sk-goroute-test-key"}

	status, body := compatDo(t, http.MethodPost, ts.URL+"/v1/session-leases",
		strings.NewReader(`{"action":"acquire","model":"openai/gpt-5"}`),
		map[string]string{"Authorization": "Bearer sk-goroute-test-key", "Content-Type": "text/plain"})
	if status != http.StatusUnsupportedMediaType || !strings.Contains(body, "LEASE_CONTENT_TYPE_REQUIRED") {
		t.Fatalf("content type = %d %s", status, body)
	}
	post := func(payload string) (int, string) {
		return compatDo(t, http.MethodPost, ts.URL+"/v1/session-leases", strings.NewReader(payload),
			map[string]string{"Authorization": "Bearer sk-goroute-test-key", "Content-Type": "application/json"})
	}
	status, body = post(`{"action":"acquire","model":"openai/gpt-5"}`)
	if status != http.StatusOK || !strings.Contains(body, `"generation":1`) || !strings.Contains(body, "leased") {
		t.Fatalf("acquire = %d %s", status, body)
	}
	status, body = post(`{"action":"status","generation":2}`)
	if status != http.StatusConflict || !strings.Contains(body, "LEASE_FENCE_STALE") {
		t.Errorf("stale status = %d %s", status, body)
	}
	status, body = post(`{"action":"renew","generation":1}`)
	if status != http.StatusOK {
		t.Errorf("renew = %d %s", status, body)
	}
	status, body = post(`{"action":"release","generation":1,"reason":"CLIENT_CANCELLED"}`)
	if status != http.StatusOK || !strings.Contains(body, "released") {
		t.Errorf("release = %d %s", status, body)
	}
	status, body = post(`{"action":"status","generation":1}`)
	if status != http.StatusConflict {
		t.Errorf("status after release = %d %s", status, body)
	}
	status, body = post(`{"action":"acquire","model":"not-a-provider/model"}`)
	if status != http.StatusBadRequest || !strings.Contains(body, "LEASE_MODEL_INVALID") {
		t.Errorf("unknown model = %d %s", status, body)
	}
	_ = auth
}

func TestOmniCompatCloudAgents(t *testing.T) {
	var createBody map[string]any
	var createAuth, createPath string
	stub := newStubServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/sessions":
			_, _ = w.Write([]byte(`{"sessions":[]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/sessions":
			createAuth = r.Header.Get("Authorization")
			createPath = r.URL.Path
			_ = json.Unmarshal(body, &createBody)
			_, _ = w.Write([]byte(`{"id":"devin-1","status":"created"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/sessions/devin-1":
			_, _ = w.Write([]byte(`{"status":"completed"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ts := newReloadedServer(t, "providers: []\n")

	status, body := compatJSONPost(t, ts.URL+"/v1/agents/credentials",
		fmt.Sprintf(`{"providerId":"devin","apiKey":"agent-secret-value","baseUrl":%q}`, stub.URL))
	if status != http.StatusCreated || strings.Contains(body, "agent-secret-value") {
		t.Fatalf("save credential = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/agents/credentials", nil, nil)
	if status != http.StatusOK || !strings.Contains(body, `"providerId":"devin"`) ||
		strings.Contains(body, "agent-secret-value") {
		t.Errorf("list credentials = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/agents/health", nil, nil)
	if status != http.StatusOK || !strings.Contains(body, `"id":"devin"`) ||
		!strings.Contains(body, `"connected":true`) {
		t.Errorf("health = %d %s", status, body)
	}

	status, body = compatJSONPost(t, ts.URL+"/v1/agents/tasks",
		`{"providerId":"devin","prompt":"fix the build","source":{"repoName":"r","repoUrl":"https://github.com/o/r"}}`)
	if status != http.StatusCreated || !strings.Contains(body, `"externalId":"devin-1"`) {
		t.Fatalf("create task = %d %s", status, body)
	}
	if createPath != "/sessions" || createAuth != "Bearer agent-secret-value" {
		t.Errorf("create wire = %q %q", createPath, createAuth)
	}
	if createBody["prompt"] != "fix the build" || createBody["repo_url"] != "https://github.com/o/r" {
		t.Errorf("create body = %+v", createBody)
	}
	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(body), &created)

	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/agents/tasks/"+created.Data.ID, nil, nil)
	if status != http.StatusOK || !strings.Contains(body, `"status":"completed"`) {
		t.Errorf("task status = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodDelete, ts.URL+"/v1/agents/tasks/"+created.Data.ID, nil, nil)
	if status != http.StatusOK || !strings.Contains(body, `"success":true`) {
		t.Errorf("delete task = %d %s", status, body)
	}
	status, body = compatJSONPost(t, ts.URL+"/v1/agents/tasks",
		`{"providerId":"nope","prompt":"x","source":{"repoName":"r","repoUrl":"https://github.com/o/r"}}`)
	if status != http.StatusBadRequest || !strings.Contains(body, "Unknown provider") {
		t.Errorf("unknown provider = %d %s", status, body)
	}
	status, body = compatJSONPost(t, ts.URL+"/v1/agents/tasks", `{"providerId":"jules","prompt":"x"}`)
	if status != http.StatusBadRequest {
		t.Errorf("missing source = %d %s", status, body)
	}
}

func TestOmniCompatAlphaSearch(t *testing.T) {
	var gotPath, gotAuth, gotQuery string
	var gotMax float64
	hits := 0
	stub := newStubServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		hits++
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		var payload map[string]any
		_ = json.Unmarshal(body, &payload)
		gotQuery, _ = payload["query"].(string)
		gotMax, _ = payload["max_results"].(float64)
		_, _ = w.Write([]byte(`{"results":[{"title":"T","url":"https://example.com","snippet":"S"}]}`))
	})
	ts := newReloadedServer(t, "providers:\n  - id: tavily-search\n    type: search\n    base_url: "+stub.URL+"\n    api_key: tvly-key\n")

	status, body := compatJSONPost(t, ts.URL+"/v1/alpha/search",
		`{"commands":{"search_query":[{"q":"hello"}]},"response_length":"short"}`)
	if status != http.StatusOK || !strings.Contains(body, `"queries_used":1`) ||
		!strings.Contains(body, "T — https://example.com — S") {
		t.Fatalf("alpha search = %d %s", status, body)
	}
	if gotPath != "/" || gotAuth != "Bearer tvly-key" || gotQuery != "hello" || gotMax != 3 {
		t.Errorf("search wire = %q %q %q %v", gotPath, gotAuth, gotQuery, gotMax)
	}

	before := hits
	for _, payload := range []string{
		`{"commands":{"open":[{"url":"x"}]}}`,
		`{"commands":{"search_query":[]}}`,
		`{"commands":{"search_query":[{"q":"  "}]}}`,
		`not json`,
	} {
		status, body := compatJSONPost(t, ts.URL+"/v1/alpha/search", payload)
		if status != http.StatusBadRequest {
			t.Errorf("%s = %d %s", payload, status, body)
		}
	}
	if hits != before {
		t.Errorf("invalid alpha-search bodies reached the provider (%d -> %d)", before, hits)
	}
}

func TestOmniCompatManifestMuseAndUnifiedModels(t *testing.T) {
	var museAuth, musePath string
	muse := newStubServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		museAuth = r.Header.Get("Authorization")
		musePath = r.URL.Path
		_, _ = w.Write([]byte(`{"data":[{"id":"muse-1"},{"id":"llama-4-maverick"}]}`))
	})
	ts := newReloadedServer(t, "providers:\n  - id: subq\n    type: systemone\n    base_url: https://api.subq.ai/v1/systemone\n    api_key: sq\n  - id: muse-code\n    type: openai\n    base_url: "+muse.URL+"\n    api_key: mk\n")
	status, body := compatDo(t, http.MethodGet, ts.URL+"/v1/provider-plugin-manifest", nil, nil)
	if status != http.StatusOK || !strings.Contains(body, `"schemaVersion":1`) ||
		!strings.Contains(body, `"generatedFrom":"open-sse/config/providers"`) {
		t.Fatalf("manifest = %d %s", status, body)
	}
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/provider-plugin-manifest", nil)
	req.Header.Set("If-None-Match", `"etag-does-not-match"`)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("manifest etag: %v", err)
	}
	etag := resp.Header.Get("ETag")
	resp.Body.Close()
	if etag == "" {
		t.Fatal("manifest has no ETag")
	}
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/v1/provider-plugin-manifest", nil)
	req.Header.Set("If-None-Match", etag)
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotModified {
		t.Errorf("manifest revalidation = %d", resp.StatusCode)
	}

	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/muse-code/models", nil, nil)
	if status != http.StatusOK || !strings.Contains(body, `"object":"list"`) ||
		!strings.Contains(body, `"owned_by":"meta"`) || !strings.Contains(body, `"id":"muse-1"`) {
		t.Errorf("muse-code models = %d %s", status, body)
	}
	if musePath != "/models" || museAuth != "Bearer mk" {
		t.Errorf("muse-code wire = %q %q", musePath, museAuth)
	}
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/models", nil, nil)
	if status != http.StatusOK || !strings.Contains(body, "subq/subq-snap-preview") ||
		!strings.Contains(body, `"type":"decisions"`) {
		t.Errorf("unified models = %d %s", status, body)
	}
	if strings.Count(body, "subq/subq-snap-preview") != 1 {
		t.Errorf("subq decisions row must be advertised once: %s", body)
	}
}

func TestOmniCompatAutoComboCandidates(t *testing.T) {
	ts := newReloadedServer(t, "providers:\n  - id: openai\n    type: openai\n    base_url: https://api.openai.com/v1\n    api_key: sk\n")
	status, body := compatDo(t, http.MethodGet, ts.URL+"/v1/auto-combo/auto/candidates", nil, nil)
	if status != http.StatusOK || !strings.Contains(body, `"channel":"auto"`) ||
		!strings.Contains(body, `"provider":"openai"`) || !strings.Contains(body, `"reachable":true`) {
		t.Fatalf("candidates = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/auto-combo/unknown-channel/candidates", nil, nil)
	if status != http.StatusNotFound {
		t.Errorf("unknown channel = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/auto-combo/bad.channel/candidates", nil, nil)
	if status != http.StatusBadRequest {
		t.Errorf("invalid channel = %d %s", status, body)
	}
}

func TestOmniCompatMediaAndDrilldown(t *testing.T) {
	ts := newReloadedServer(t, "providers: []\n")
	status, body := compatDo(t, http.MethodGet, ts.URL+"/v1/media/unknown.png", nil, nil)
	if status != http.StatusNotFound || !strings.Contains(body, "Media not found") {
		t.Errorf("media = %d %s", status, body)
	}
	t.Setenv("VIDEO_DRILLDOWN_REMOTE_ENABLED", "")
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/video-bridge/drilldown?handle=abcdefgh", nil, nil)
	if status != http.StatusForbidden {
		t.Errorf("drilldown disabled = %d %s", status, body)
	}
	t.Setenv("VIDEO_DRILLDOWN_REMOTE_ENABLED", "1")
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/video-bridge/drilldown?handle=bad", nil, nil)
	if status != http.StatusBadRequest {
		t.Errorf("drilldown bad handle = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/video-bridge/drilldown?handle=abcdefgh", nil, nil)
	if status != http.StatusNotFound {
		t.Errorf("drilldown unknown handle = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodDelete, ts.URL+"/v1/video-bridge/drilldown?handle=abcdefgh", nil, nil)
	if status != http.StatusOK || !strings.Contains(body, `"removed":false`) {
		t.Errorf("drilldown delete = %d %s", status, body)
	}
}

func TestOmniCompatIssueReport(t *testing.T) {
	ts := newReloadedServer(t, "providers: []\n")
	t.Setenv("GITHUB_ISSUES_REPO", "")
	t.Setenv("GITHUB_ISSUES_TOKEN", "")
	status, body := compatJSONPost(t, ts.URL+"/v1/issues/report", `{"title":"quota"}`)
	if status != http.StatusAccepted || !strings.Contains(body, `"githubIssueCreated":false`) ||
		!strings.Contains(body, "GITHUB_ISSUES_REPO not configured") {
		t.Fatalf("unconfigured report = %d %s", status, body)
	}

	var gotAuth, gotPath string
	var gotTitle string
	stub := newStubServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		var payload map[string]any
		_ = json.Unmarshal(body, &payload)
		gotTitle, _ = payload["title"].(string)
		_, _ = w.Write([]byte(`{"html_url":"https://github.com/o/r/issues/1","number":1}`))
	})
	oldAPI := githubIssuesAPI
	githubIssuesAPI = stub.URL
	defer func() { githubIssuesAPI = oldAPI }()
	t.Setenv("GITHUB_ISSUES_REPO", "o/r")
	t.Setenv("GITHUB_ISSUES_TOKEN", "gh-token")
	status, body = compatJSONPost(t, ts.URL+"/v1/issues/report", `{"title":"quota","errorCode":"E1"}`)
	if status != http.StatusOK || !strings.Contains(body, `"githubIssueCreated":true`) {
		t.Fatalf("configured report = %d %s", status, body)
	}
	if gotPath != "/repos/o/r/issues" || gotAuth != "Bearer gh-token" || gotTitle != "[Key Issuer] quota" {
		t.Errorf("github wire = %q %q %q", gotPath, gotAuth, gotTitle)
	}
	status, body = compatJSONPost(t, ts.URL+"/v1/issues/report", `{"title":""}`)
	if status != http.StatusBadRequest {
		t.Errorf("invalid report = %d %s", status, body)
	}
}

func TestOmniCompatMultimodalEmbeddingsAlias(t *testing.T) {
	ts := newReloadedServer(t, "providers: []\n")
	status, body := compatJSONPost(t, ts.URL+"/v1/multimodal-embeddings", `not json`)
	if status != http.StatusBadRequest || !strings.Contains(body, "invalid request json") {
		t.Errorf("multimodal alias = %d %s", status, body)
	}
}

func TestOmniCompatSelfSessions(t *testing.T) {
	ts := newReloadedServer(t, compatKeyYAML)
	RecordRequest(RequestLog{
		ID: "session-log-1", Timestamp: time.Now(), Endpoint: "/v1/chat/completions",
		Model: "gpt-4o", Provider: "openai", StatusCode: 200, InputTokens: 4, OutputTokens: 2,
		APIKeyID: "key_self", APIKeyName: "Self Key", Client: "codex",
		ClientSessionID: "client-sess-1", ProjectName: "proj", PromptPreview: "hello",
		ResponsePreview: "hi there",
	})
	auth := map[string]string{"Authorization": "Bearer sk-goroute-test-key"}
	status, body := compatDo(t, http.MethodGet, ts.URL+"/v1/me/sessions", nil, auth)
	if status != http.StatusOK || !strings.Contains(body, `"sessions"`) || !strings.Contains(body, `"total":`) {
		t.Fatalf("sessions = %d %s", status, body)
	}
	var list struct {
		Sessions []struct {
			ID string `json:"id"`
		} `json:"sessions"`
	}
	_ = json.Unmarshal([]byte(body), &list)
	if len(list.Sessions) == 0 {
		t.Fatalf("no sessions: %s", body)
	}
	id := list.Sessions[0].ID
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/me/sessions/"+id, nil, auth)
	if status != http.StatusOK || !strings.Contains(body, `"recentRequests"`) {
		t.Errorf("session detail = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/me/sessions/"+id+"/messages", nil, auth)
	if status != http.StatusOK || !strings.Contains(body, `"capturing":true`) ||
		!strings.Contains(body, `"user":"hello"`) || !strings.Contains(body, `"assistant":"hi there"`) {
		t.Errorf("session messages = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/me/sessions/sess_missing", nil, auth)
	if status != http.StatusNotFound {
		t.Errorf("unknown session = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/me/sessions?limit=0", nil, auth)
	if status != http.StatusBadRequest {
		t.Errorf("invalid sessions query = %d %s", status, body)
	}
}
