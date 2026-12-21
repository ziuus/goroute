package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/ziuus/goroute/pkg/catalog"
	"github.com/ziuus/goroute/pkg/quota"
	"github.com/ziuus/goroute/pkg/router"
)

// newReloadedServer builds a proxy over a config file and performs the same
// startup reload that `goroute serve` uses, so router registration is real.
func newReloadedServer(t *testing.T, configYAML string) *httptest.Server {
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
	return ts
}

// A configured azure-openai row must reach the deployment chat path with the
// api-key header, not <base>/chat/completions with a bearer token.
func TestConfiguredAzureOpenAIProviderUsesDeploymentPath(t *testing.T) {
	var gotPath, gotQuery, gotKey, gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.Query().Get("api-version")
		gotKey = r.Header.Get("api-key")
		gotAuth = r.Header.Get("Authorization")
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer upstream.Close()

	ts := newReloadedServer(t, "providers:\n  - id: azure-openai\n    type: openai\n    base_url: "+upstream.URL+"\n    api_key: az-key\n")
	status, body := postJSON(t, ts.URL+"/api/providers/azure-openai/test-model", `{"model":"gpt-4o"}`)
	if status != http.StatusOK {
		t.Fatalf("test-model status = %d body = %s", status, body)
	}
	if gotPath != "/openai/deployments/gpt-4o/chat/completions" {
		t.Errorf("upstream path = %q", gotPath)
	}
	if gotQuery != "2024-12-01-preview" {
		t.Errorf("api-version = %q", gotQuery)
	}
	if gotKey != "az-key" {
		t.Errorf("api-key header = %q", gotKey)
	}
	if gotAuth != "" {
		t.Errorf("azure must not send Authorization bearer, got %q", gotAuth)
	}
}

// Registry-declared headers travel with the request the way upstream's
// default executor sends them; a header set on the configured provider wins.
func TestConfiguredProviderSendsRegistryHeaders(t *testing.T) {
	var kiloEditor, meldFunding string
	kilo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kiloEditor = r.Header.Get("X-KILOCODE-EDITORNAME")
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer kilo.Close()
	meld := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		meldFunding = r.Header.Get("X-Meldport-Funding")
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer meld.Close()

	ts := newReloadedServer(t, "providers:\n  - id: kilocode\n    type: openai\n    base_url: "+kilo.URL+
		"\n    api_key: k\n  - id: meldport\n    type: openai\n    base_url: "+meld.URL+
		"\n    api_key: m\n    headers:\n      X-Meldport-Funding: wallet\n")

	if status, body := postJSON(t, ts.URL+"/api/providers/kilocode/test-model",
		`{"model":"kilo-model"}`); status != http.StatusOK {
		t.Fatalf("kilocode status = %d body = %s", status, body)
	}
	if kiloEditor != "GoRoute" {
		t.Errorf("X-KILOCODE-EDITORNAME = %q, want the registry value", kiloEditor)
	}
	if status, body := postJSON(t, ts.URL+"/api/providers/meldport/test-model",
		`{"model":"meld-model"}`); status != http.StatusOK {
		t.Fatalf("meldport status = %d body = %s", status, body)
	}
	if meldFunding != "wallet" {
		t.Errorf("X-Meldport-Funding = %q, want the configured override", meldFunding)
	}
}

// A needs_base row (SAP, Azure, 360ai, ...) must not be registered with an
// empty endpoint: it is skipped with a precise reason until base_url is set.
func TestNeedsBaseProviderIsNotRegisteredWithoutBaseURL(t *testing.T) {
	ts := newReloadedServer(t, "providers:\n  - id: azure-openai\n    type: openai\n    api_key: az-key\n")
	status, body := postJSON(t, ts.URL+"/api/providers/azure-openai/test-model", `{"model":"gpt-4o"}`)
	if status != http.StatusNotFound {
		t.Fatalf("unconfigured azure-openai should not be registered, got %d: %s", status, body)
	}
	if !strings.Contains(body, "provider not found") {
		t.Errorf("unexpected body: %s", body)
	}
}

// A configured gitlab row routes through the Code Suggestions adapter, not the
// generic OpenAI chat path.
func TestConfiguredGitLabProviderUsesCodeSuggestionsAdapter(t *testing.T) {
	var gotPath, gotAuth string
	var gotIntent string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		var body map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotIntent, _ = body["intent"].(string)
		_, _ = w.Write([]byte(`{"choices":[{"text":"ok"}]}`))
	}))
	defer upstream.Close()

	ts := newReloadedServer(t, "providers:\n  - id: gitlab\n    type: gitlab\n    base_url: "+upstream.URL+"\n    api_key: glpat\n")
	status, body := postJSON(t, ts.URL+"/api/providers/gitlab/test-model", `{"model":"claude-sonnet-4-6"}`)
	if status != http.StatusOK {
		t.Fatalf("test-model status = %d body = %s", status, body)
	}
	if gotPath != "/api/v4/code_suggestions/completions" {
		t.Errorf("gitlab upstream path = %q", gotPath)
	}
	if gotAuth != "Bearer glpat" || gotIntent != "generation" {
		t.Errorf("gitlab request auth=%q intent=%q", gotAuth, gotIntent)
	}
}

// watsonx normalizes a regional host to its /ml/gateway/v1 OpenAI surface.
func TestConfiguredWatsonxProviderNormalizesGatewayPath(t *testing.T) {
	var gotPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	defer upstream.Close()

	ts := newReloadedServer(t, "providers:\n  - id: watsonx\n    type: openai\n    base_url: "+upstream.URL+"\n    api_key: wx-key\n")
	status, body := postJSON(t, ts.URL+"/api/providers/watsonx/test-model", `{"model":"ibm/granite"}`)
	if status != http.StatusOK {
		t.Fatalf("test-model status = %d body = %s", status, body)
	}
	if gotPath != "/ml/gateway/v1/chat/completions" {
		t.Errorf("watsonx upstream path = %q", gotPath)
	}
}

// Kimi Code is an Anthropic-format gateway: the catalog's full endpoint is used
// as-is and the OAuth token goes out only as x-api-key.
func TestKimiCodingRoutesThroughAnthropicWire(t *testing.T) {
	var gotPath, gotKey, gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		gotKey = r.Header.Get("x-api-key")
		gotAuth = r.Header.Get("Authorization")
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte(`{"id":"msg_1","model":"k3","stop_reason":"end_turn","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer upstream.Close()
	overrideRegistryEndpoint(t, "kimi-coding", "chat", upstream.URL)

	ts := newReloadedServer(t, "providers:\n  - id: kimi-coding\n    type: anthropic\n    api_key: kmc-token\n")
	status, body := postJSON(t, ts.URL+"/api/providers/kimi-coding/test-model", `{"model":"k3"}`)
	if status != http.StatusOK {
		t.Fatalf("test-model status = %d body = %s", status, body)
	}
	if gotPath != "/messages" {
		t.Errorf("kimi-coding path = %q, want /messages", gotPath)
	}
	if gotKey != "kmc-token" || gotAuth != "" {
		t.Errorf("kimi-coding auth: x-api-key=%q Authorization=%q", gotKey, gotAuth)
	}
}

// The v0 web row is a cookie-authenticated chat POST, so it routes through the
// browser-session adapter at the endpoint the catalog declares.
func TestV0WebRoutesThroughCookieAdapter(t *testing.T) {
	var gotPath, gotCookie string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotCookie = r.Header.Get("Cookie")
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer upstream.Close()
	overrideRegistryEndpoint(t, "v0-vercel-web", "chat", upstream.URL+"/api/chat")

	ts := newReloadedServer(t, "providers:\n  - id: v0-vercel-web\n    type: web-cookie\n    api_key: 'sess=abc'\n")
	status, body := postJSON(t, ts.URL+"/api/providers/v0-vercel-web/test-model", `{"model":"v0-default"}`)
	if status != http.StatusOK {
		t.Fatalf("test-model status = %d body = %s", status, body)
	}
	if gotPath != "/api/chat" {
		t.Errorf("v0 path = %q", gotPath)
	}
	if gotCookie != "sess=abc" {
		t.Errorf("v0 cookie = %q", gotCookie)
	}
}

// A configured bedrock row routes through the Converse adapter: the regional
// /model/<id>/converse path with the Bedrock API key as a bearer credential.
func TestBedrockProviderUsesConverseAdapter(t *testing.T) {
	var gotPath, gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte(`{"output":{"message":{"content":[{"text":"OK"}]}},"stopReason":"end_turn","usage":{"inputTokens":3,"outputTokens":1,"totalTokens":4}}`))
	}))
	defer upstream.Close()

	ts := newReloadedServer(t, "providers:\n  - id: bedrock\n    type: bedrock\n    base_url: "+upstream.URL+"\n    api_key: bedrock-key\n")
	status, body := postJSON(t, ts.URL+"/api/providers/bedrock/test-model", `{"model":"anthropic.claude-sonnet-4-5"}`)
	if status != http.StatusOK {
		t.Fatalf("test-model status = %d body = %s", status, body)
	}
	if gotPath != "/model/anthropic.claude-sonnet-4-5/converse" {
		t.Errorf("bedrock upstream path = %q", gotPath)
	}
	if gotAuth != "Bearer bedrock-key" {
		t.Errorf("bedrock auth = %q", gotAuth)
	}
}

// An AWS access-key credential on the same row is SigV4-signed instead of
// sent as a bearer token.
func TestBedrockProviderSignsSigV4Credential(t *testing.T) {
	var gotAuth, gotDate string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotDate = r.Header.Get("X-Amz-Date")
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte(`{"output":{"message":{"content":[{"text":"OK"}]}},"stopReason":"end_turn","usage":{"inputTokens":3,"outputTokens":1,"totalTokens":4}}`))
	}))
	defer upstream.Close()

	config := "providers:\n  - id: bedrock\n    type: bedrock\n    base_url: " + upstream.URL +
		"\n    api_key: '{\"access_key_id\":\"AKID\",\"secret_access_key\":\"secret\",\"region\":\"eu-west-2\"}'\n"
	ts := newReloadedServer(t, config)
	status, body := postJSON(t, ts.URL+"/api/providers/bedrock/test-model", `{"model":"amazon.nova-lite-v1:0"}`)
	if status != http.StatusOK {
		t.Fatalf("test-model status = %d body = %s", status, body)
	}
	if !strings.HasPrefix(gotAuth, "AWS4-HMAC-SHA256 Credential=AKID/") || !strings.Contains(gotAuth, "/eu-west-2/bedrock/") {
		t.Errorf("bedrock request was not SigV4-signed: %q", gotAuth)
	}
	if gotDate == "" {
		t.Error("SigV4 request is missing X-Amz-Date")
	}
}

// model:"auto" is GoRoute's own router picking a configured provider, the
// semantics upstream's zero-config entry exposes.
func TestAutoModelRoutesToConfiguredProvider(t *testing.T) {
	var hits int
	var gotModel string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		var body map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel, _ = body["model"].(string)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	defer upstream.Close()

	ts := newReloadedServer(t, "providers:\n  - id: groq\n    type: openai\n    base_url: "+upstream.URL+"\n    api_key: gsk\n")
	status, body := postJSON(t, ts.URL+"/v1/chat/completions", `{"model":"auto","messages":[{"role":"user","content":"hi"}]}`)
	if status != http.StatusOK || hits != 1 {
		t.Fatalf("auto status = %d hits = %d body = %s", status, hits, body)
	}
	if gotModel == "" || gotModel == "auto" {
		t.Errorf("auto routed with model %q; expected the provider's first catalog model", gotModel)
	}
}

// /v1/web/fetch dispatches a named registry provider onto its own wire and
// returns upstream's success envelope.
func TestWebFetchRoutesToRegistryProvider(t *testing.T) {
	var gotAuth, gotFormat string
	fetchStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotFormat = r.Header.Get("X-Return-Format")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"content":"# Fetched"}}`))
	}))
	defer fetchStub.Close()

	ts := newReloadedServer(t, "providers:\n  - id: jina-reader\n    type: fetch\n    base_url: "+fetchStub.URL+"\n    api_key: jina-key\n")
	status, body := postJSON(t, ts.URL+"/v1/web/fetch", `{"provider":"jina-reader","url":"https://example.com/page","format":"markdown"}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d body = %s", status, body)
	}
	var envelope struct {
		Success bool `json:"success"`
		Data    struct {
			Provider string `json:"provider"`
			Content  string `json:"content"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &envelope); err != nil {
		t.Fatalf("body %s: %v", body, err)
	}
	if !envelope.Success || envelope.Data.Provider != "jina-reader" || envelope.Data.Content != "# Fetched" {
		t.Errorf("envelope = %+v", envelope)
	}
	if gotAuth != "Bearer jina-key" || gotFormat != "markdown" {
		t.Errorf("upstream headers auth=%q format=%q", gotAuth, gotFormat)
	}
}

// A ws catalog row is selectable through /v1/chat/completions: the router finds
// the configured provider by its catalog model and the WS adapter answers.
func TestWebSocketProviderServesChat(t *testing.T) {
	upgrader := websocket.Upgrader{}
	socket := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer session-token" {
			t.Errorf("handshake auth = %q", r.Header.Get("Authorization"))
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		var frame map[string]interface{}
		if err := conn.ReadJSON(&frame); err != nil {
			t.Errorf("frame: %v", err)
			return
		}
		_ = conn.WriteJSON(map[string]interface{}{"event": "appendText", "text": "from socket"})
		_ = conn.WriteJSON(map[string]interface{}{"event": "done"})
	}))
	defer socket.Close()

	entry := catalog.FindEntry("copilot-web")
	if entry == nil || len(entry.Models) == 0 {
		t.Fatal("copilot-web has no catalog models")
	}
	ts := newReloadedServer(t, "providers:\n  - id: copilot-web\n    type: ws\n    base_url: ws"+strings.TrimPrefix(socket.URL, "http")+"\n    api_key: session-token\n")
	status, body := postJSON(t, ts.URL+"/v1/chat/completions", `{"model":"`+entry.Models[0]+`","messages":[{"role":"user","content":"hi"}]}`)
	if status != http.StatusOK || !strings.Contains(body, "from socket") {
		t.Fatalf("status = %d body = %s", status, body)
	}
}

// A task-API row is selectable through /v1/chat/completions: submit, poll the
// terminal session, and stream the answer back to the client.
func TestTaskProviderServesChat(t *testing.T) {
	session := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer devin-key" {
			t.Errorf("auth = %q", r.Header.Get("Authorization"))
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sessions":
			_, _ = w.Write([]byte(`{"id":"s-7"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sessions/s-7":
			_, _ = w.Write([]byte(`{"status":"completed","output":"task finished"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer session.Close()

	ts := newReloadedServer(t, "providers:\n  - id: devin\n    type: task\n    base_url: "+session.URL+"/v1\n    api_key: devin-key\n")
	// A task row has no catalog model list, so it is selected explicitly.
	status, body := postJSON(t, ts.URL+"/v1/chat/completions", `{"model":"devin/any-model","messages":[{"role":"user","content":"do it"}]}`)
	if status != http.StatusOK || !strings.Contains(body, "task finished") {
		t.Fatalf("status = %d body = %s", status, body)
	}
}
