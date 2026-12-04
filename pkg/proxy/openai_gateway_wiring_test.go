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
