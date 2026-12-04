package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ziuus/goroute/pkg/catalog"
	"github.com/ziuus/goroute/pkg/config"
	"github.com/ziuus/goroute/pkg/embedding"
	"github.com/ziuus/goroute/pkg/quota"
	"github.com/ziuus/goroute/pkg/router"
)

// overrideRegistryEndpoint points a generated registry entry at a stub upstream
// so the full dispatch path can be exercised without network access.
func overrideRegistryEndpoint(t *testing.T, id, family, endpoint string) {
	t.Helper()
	for i := range catalog.OmniRouteRegistry {
		entry := &catalog.OmniRouteRegistry[i]
		if entry.ID != id {
			continue
		}
		index := i
		switch family {
		case "embedding":
			original := entry.EmbeddingBaseURL
			entry.EmbeddingBaseURL = endpoint
			t.Cleanup(func() { catalog.OmniRouteRegistry[index].EmbeddingBaseURL = original })
		case "rerank":
			original := entry.RerankBaseURL
			entry.RerankBaseURL = endpoint
			t.Cleanup(func() { catalog.OmniRouteRegistry[index].RerankBaseURL = original })
		case "moderation":
			original := entry.ModerationBaseURL
			entry.ModerationBaseURL = endpoint
			t.Cleanup(func() { catalog.OmniRouteRegistry[index].ModerationBaseURL = original })
		case "chat":
			original := entry.BaseURL
			entry.BaseURL = endpoint
			t.Cleanup(func() { catalog.OmniRouteRegistry[index].BaseURL = original })
		default:
			t.Fatalf("unknown family %q", family)
		}
		return
	}
	t.Fatalf("registry entry %q not found", id)
}

func newSpecialtyServer(t *testing.T, configYAML string) *httptest.Server {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if configYAML != "" {
		if err := os.WriteFile(cfgPath, []byte(configYAML), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
	}
	srv := NewServer(router.NewRouter(), quota.NewLimiter(), false)
	srv.SetConfigPaths(cfgPath, "")
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func postJSON(t *testing.T, url, body string) (int, string) {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post %s: %v", url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

// The canned "nothing was flagged" success must be gone: with no moderation
// backend configured the request has to fail loudly.
func TestModerationsWithoutProviderFailsLoudly(t *testing.T) {
	ts := newSpecialtyServer(t, "providers: []\n")
	status, body := postJSON(t, ts.URL+"/v1/moderations", `{"model":"omni-moderation-latest","input":"hello"}`)

	if status < 400 {
		t.Fatalf("expected an error status, got %d: %s", status, body)
	}
	if strings.Contains(body, `"flagged"`) {
		t.Fatalf("a fabricated moderation verdict was returned: %s", body)
	}
	if !strings.Contains(body, "moderation-capable provider") {
		t.Errorf("error should explain what is missing: %s", body)
	}
}

// An explicitly chosen provider is called for real and its verdict is relayed.
func TestModerationsDispatchesToConfiguredProvider(t *testing.T) {
	const verdict = `{"id":"modr-stub","model":"text-moderation-latest","results":[{"flagged":true,"categories":{"hate":true},"category_scores":{"hate":0.97}}]}`
	var gotPath, gotAuth string
	var gotBody map[string]any
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(verdict))
	}))
	defer stub.Close()

	cfg := fmt.Sprintf("providers:\n  - id: stubmod\n    type: openai\n    base_url: %s\n    api_key: stub-key\n", stub.URL)
	ts := newSpecialtyServer(t, cfg)

	status, body := postJSON(t, ts.URL+"/v1/moderations?provider=stubmod", `{"model":"text-moderation-latest","input":["hello"]}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d body = %s", status, body)
	}
	if body != verdict {
		t.Errorf("verdict not relayed verbatim: %s", body)
	}
	if gotPath != "/moderations" {
		t.Errorf("upstream path = %q, want /moderations", gotPath)
	}
	if gotAuth != "Bearer stub-key" {
		t.Errorf("authorization = %q", gotAuth)
	}
	if gotBody["model"] != "text-moderation-latest" {
		t.Errorf("upstream body = %v", gotBody)
	}
}

// Registry resolution: a known embedding model routes to the provider that
// declares it, at the catalog endpoint, without any guessing.
func TestResolveSpecialtyUsesEmbeddingRegistry(t *testing.T) {
	srv := NewServer(router.NewRouter(), quota.NewLimiter(), false)
	cfg := &config.Config{Providers: []config.ProviderConfig{
		{ID: "openai", Type: "openai", APIKey: "k", BaseURL: "https://api.openai.com/v1"},
	}}

	target, err := srv.resolveSpecialty(cfg, specialtyEmbedding, "", "text-embedding-3-small")
	if err != nil {
		t.Fatalf("resolveSpecialty: %v", err)
	}
	if target.provider.ID != "openai" {
		t.Errorf("provider = %q, want openai", target.provider.ID)
	}
	if target.endpoint != "https://api.openai.com/v1/embeddings" {
		t.Errorf("endpoint = %q", target.endpoint)
	}
	if target.format != "openai" {
		t.Errorf("format = %q", target.format)
	}
}

func TestResolveSpecialtyRejectsUnknownModel(t *testing.T) {
	srv := NewServer(router.NewRouter(), quota.NewLimiter(), false)
	cfg := &config.Config{Providers: []config.ProviderConfig{
		{ID: "openai", Type: "openai", APIKey: "k", BaseURL: "https://api.openai.com/v1"},
	}}

	if _, err := srv.resolveSpecialty(cfg, specialtyEmbedding, "", "totally-unknown-model"); err == nil {
		t.Fatal("expected an error for a model outside the embedding registry")
	} else if !strings.Contains(err.Error(), "embedding registry") {
		t.Errorf("error should name the registry: %v", err)
	}
}

// The Bedrock registry entry executes end-to-end: the handler resolves it,
// signs the InvokeModel call with SigV4 and normalizes the reply.
func TestEmbeddingsDispatchesBedrockWithSigV4(t *testing.T) {
	var gotAuth string
	var gotBody map[string]any
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		_, _ = w.Write([]byte(`{"embedding":[0.1,0.2],"inputTextTokenCount":2}`))
	}))
	defer stub.Close()
	overrideRegistryEndpoint(t, "bedrock", "embedding", stub.URL+"/model/{model}/invoke")

	cfg := "providers:\n  - id: bedrock\n    type: openai\n    api_key: '{\"access_key_id\":\"AKID\",\"secret_access_key\":\"secret\",\"region\":\"us-east-1\"}'\n"
	ts := newSpecialtyServer(t, cfg)

	status, body := postJSON(t, ts.URL+"/v1/embeddings?provider=bedrock", `{"model":"amazon.titan-embed-text-v2:0","input":"hello"}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d body = %s", status, body)
	}
	if !strings.HasPrefix(gotAuth, "AWS4-HMAC-SHA256 Credential=AKID/") {
		t.Errorf("bedrock request was not SigV4-signed: %q", gotAuth)
	}
	if gotBody["inputText"] != "hello" {
		t.Errorf("InvokeModel body = %v", gotBody)
	}
	if !strings.Contains(body, `"object":"list"`) || !strings.Contains(body, `"prompt_tokens":2`) {
		t.Errorf("normalized reply = %s", body)
	}
}

// The GitHub registry entry executes end-to-end through the Copilot token
// exchange, so the OAuth token never reaches the inference endpoint.
func TestEmbeddingsDispatchesGitHubWithCopilotToken(t *testing.T) {
	var exchangeAuth, inferenceAuth string
	mux := http.NewServeMux()
	mux.HandleFunc("/copilot_internal/v2/token", func(w http.ResponseWriter, r *http.Request) {
		exchangeAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"token":"copilot-minted"}`))
	})
	mux.HandleFunc("/embeddings", func(w http.ResponseWriter, r *http.Request) {
		inferenceAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"object":"list","data":[],"model":"text-embedding-3-small","usage":{"prompt_tokens":0,"total_tokens":0}}`))
	})
	stub := httptest.NewServer(mux)
	defer stub.Close()
	overrideRegistryEndpoint(t, "github", "embedding", stub.URL+"/embeddings")

	original := embedding.GitHubCopilotTokenURL
	embedding.GitHubCopilotTokenURL = stub.URL + "/copilot_internal/v2/token"
	t.Cleanup(func() { embedding.GitHubCopilotTokenURL = original })

	cfg := "providers:\n  - id: github\n    type: openai\n    api_key: gho_oauth\n"
	ts := newSpecialtyServer(t, cfg)

	status, body := postJSON(t, ts.URL+"/v1/embeddings?provider=github", `{"model":"text-embedding-3-small","input":"hello"}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d body = %s", status, body)
	}
	if exchangeAuth != "Bearer gho_oauth" {
		t.Errorf("exchange authorization = %q", exchangeAuth)
	}
	if inferenceAuth != "Bearer copilot-minted" {
		t.Errorf("inference authorization = %q", inferenceAuth)
	}
}

// The minted Copilot token is cached across requests: a second embeddings call
// on the same connection must not exchange the GitHub token again.
func TestEmbeddingsGitHubReusesCopilotToken(t *testing.T) {
	exchanges, inferenceHits := 0, 0
	mux := http.NewServeMux()
	mux.HandleFunc("/copilot_internal/v2/token", func(w http.ResponseWriter, r *http.Request) {
		exchanges++
		_, _ = fmt.Fprintf(w, `{"token":"copilot-minted","expires_at":%d}`, time.Now().Add(time.Hour).Unix())
	})
	mux.HandleFunc("/embeddings", func(w http.ResponseWriter, r *http.Request) {
		inferenceHits++
		_, _ = w.Write([]byte(`{"object":"list","data":[],"model":"text-embedding-3-small","usage":{"prompt_tokens":0,"total_tokens":0}}`))
	})
	stub := httptest.NewServer(mux)
	defer stub.Close()
	overrideRegistryEndpoint(t, "github", "embedding", stub.URL+"/embeddings")

	original := embedding.GitHubCopilotTokenURL
	embedding.GitHubCopilotTokenURL = stub.URL + "/copilot_internal/v2/token"
	t.Cleanup(func() { embedding.GitHubCopilotTokenURL = original })

	cfg := "providers:\n  - id: github\n    type: openai\n    api_key: gho_cached_oauth\n"
	ts := newSpecialtyServer(t, cfg)

	for i := 0; i < 2; i++ {
		status, body := postJSON(t, ts.URL+"/v1/embeddings?provider=github", `{"model":"text-embedding-3-small","input":"hello"}`)
		if status != http.StatusOK {
			t.Fatalf("request %d: status = %d body = %s", i+1, status, body)
		}
	}
	if exchanges != 1 {
		t.Errorf("two requests should share one Copilot token exchange, got %d", exchanges)
	}
	if inferenceHits != 2 {
		t.Errorf("both requests should reach the embeddings endpoint, got %d", inferenceHits)
	}
}

// A GitHub token the exchange rejects is the caller's credential problem, so it
// answers 401 instead of reporting a provider outage — for both statuses GitHub
// uses to reject a credential.
func TestEmbeddingsGitHubRejectedTokenIsUnauthorized(t *testing.T) {
	for _, exchangeStatus := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(exchangeStatus), func(t *testing.T) {
			inferenceHits := 0
			mux := http.NewServeMux()
			mux.HandleFunc("/copilot_internal/v2/token", func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(exchangeStatus)
				_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
			})
			mux.HandleFunc("/embeddings", func(w http.ResponseWriter, r *http.Request) {
				inferenceHits++
				w.WriteHeader(http.StatusOK)
			})
			stub := httptest.NewServer(mux)
			defer stub.Close()
			overrideRegistryEndpoint(t, "github", "embedding", stub.URL+"/embeddings")

			original := embedding.GitHubCopilotTokenURL
			embedding.GitHubCopilotTokenURL = stub.URL + "/copilot_internal/v2/token"
			t.Cleanup(func() { embedding.GitHubCopilotTokenURL = original })

			cfg := "providers:\n  - id: github\n    type: openai\n    api_key: gho_revoked_oauth\n"
			ts := newSpecialtyServer(t, cfg)

			status, body := postJSON(t, ts.URL+"/v1/embeddings?provider=github", `{"model":"text-embedding-3-small","input":"hello"}`)
			if status != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401 (body = %s)", status, body)
			}
			if !strings.Contains(body, "Bad credentials") {
				t.Errorf("the rejection should be surfaced: %s", body)
			}
			if inferenceHits != 0 {
				t.Errorf("a rejected exchange must not reach the inference endpoint, got %d call(s)", inferenceHits)
			}
		})
	}
}

// Only a rejected credential is a 401; any other exchange failure is still
// blamed on the upstream, at 502.
func TestEmbeddingsGitHubExchangeFailureIsBadGateway(t *testing.T) {
	inferenceHits := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/copilot_internal/v2/token", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"GitHub is having trouble"}`))
	})
	mux.HandleFunc("/embeddings", func(w http.ResponseWriter, r *http.Request) {
		inferenceHits++
		w.WriteHeader(http.StatusOK)
	})
	stub := httptest.NewServer(mux)
	defer stub.Close()
	overrideRegistryEndpoint(t, "github", "embedding", stub.URL+"/embeddings")

	original := embedding.GitHubCopilotTokenURL
	embedding.GitHubCopilotTokenURL = stub.URL + "/copilot_internal/v2/token"
	t.Cleanup(func() { embedding.GitHubCopilotTokenURL = original })

	cfg := "providers:\n  - id: github\n    type: openai\n    api_key: gho_transient_failure\n"
	ts := newSpecialtyServer(t, cfg)

	status, body := postJSON(t, ts.URL+"/v1/embeddings?provider=github", `{"model":"text-embedding-3-small","input":"hello"}`)
	if status != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (body = %s)", status, body)
	}
	if !strings.Contains(body, "500") {
		t.Errorf("the exchange failure should be surfaced: %s", body)
	}
	if inferenceHits != 0 {
		t.Errorf("a failed exchange must not reach the inference endpoint, got %d call(s)", inferenceHits)
	}
}

// A registry entry whose protocol GoRoute cannot speak is rejected honestly
// instead of being called with the wrong wire format.
func TestEmbeddingsRejectsUnsupportedProtocol(t *testing.T) {
	hits := 0
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusOK)
	}))
	defer stub.Close()
	overrideRegistryEndpoint(t, "bedrock", "embedding", stub.URL+"/model/{model}/invoke")

	// An unknown protocol must be refused before any HTTP call is made.
	_, err := embedding.Do(context.Background(), embedding.Spec{
		ProviderID: "bedrock",
		BaseURL:    stub.URL,
		AuthHeader: "bearer",
		Format:     "vertex",
	}, "key", []byte(`{"model":"m","input":"x"}`))
	if err == nil {
		t.Fatal("expected an error for an unimplemented embedding protocol")
	}
	if hits != 0 {
		t.Errorf("unsupported protocol must be refused before the upstream call, got %d request(s)", hits)
	}
}

// Naming a provider that is not configured is still an error, not a fallback.
func TestModerationsRejectsExplicitlyUnconfiguredProvider(t *testing.T) {
	ts := newSpecialtyServer(t, "providers: []\n")
	status, body := postJSON(t, ts.URL+"/v1/moderations?provider=openai", `{"model":"omni-moderation-latest","input":"hello"}`)
	if status < 400 {
		t.Fatalf("expected an error for an unconfigured provider, got %d: %s", status, body)
	}
	if strings.Contains(body, `"flagged"`) {
		t.Fatalf("a fabricated moderation verdict was returned: %s", body)
	}
	if !strings.Contains(body, "not configured") {
		t.Errorf("error should say the provider is not configured: %s", body)
	}
}

// The generic OpenAI-compatible fallback still works, but only for a provider
// the caller named explicitly.
func TestEmbeddingsGenericFallbackRequiresExplicitProvider(t *testing.T) {
	const reply = `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.5]}],"model":"m","usage":{"prompt_tokens":1,"total_tokens":1}}`
	var gotPath string
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = w.Write([]byte(reply))
	}))
	defer stub.Close()

	cfg := fmt.Sprintf("providers:\n  - id: stubemb\n    type: openai\n    base_url: %s\n    api_key: stub-key\n", stub.URL)
	ts := newSpecialtyServer(t, cfg)

	status, body := postJSON(t, ts.URL+"/v1/embeddings?provider=stubemb", `{"model":"m","input":"hello"}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d body = %s", status, body)
	}
	if body != reply {
		t.Errorf("reply not relayed: %s", body)
	}
	if gotPath != "/embeddings" {
		t.Errorf("upstream path = %q, want /embeddings", gotPath)
	}

	// Same provider, but not named: the model is not in any registry, so the
	// request must fail rather than silently borrow this provider.
	status, body = postJSON(t, ts.URL+"/v1/embeddings", `{"model":"m","input":"hello"}`)
	if status < 400 || !strings.Contains(body, "embedding") {
		t.Errorf("unprefixed unknown model should fail: %d %s", status, body)
	}
}

func TestRerankGenericFallbackUsesExplicitProvider(t *testing.T) {
	var gotPath string
	var gotBody map[string]any
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		_, _ = w.Write([]byte(`{"id":"r","results":[{"index":0,"relevance_score":0.7}]}`))
	}))
	defer stub.Close()

	cfg := fmt.Sprintf("providers:\n  - id: stubrank\n    type: openai\n    base_url: %s\n    api_key: stub-key\n", stub.URL)
	ts := newSpecialtyServer(t, cfg)

	status, body := postJSON(t, ts.URL+"/v1/rerank?provider=stubrank", `{"model":"m","query":"q","documents":["a","b"]}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d body = %s", status, body)
	}
	if gotPath != "/rerank" {
		t.Errorf("upstream path = %q, want /rerank", gotPath)
	}
	if gotBody["top_n"] != float64(2) {
		t.Errorf("top_n default missing: %v", gotBody)
	}
	if !strings.Contains(body, "relevance_score") {
		t.Errorf("reply not relayed: %s", body)
	}
}

// A known model resolves to its registry provider and the upstream is called
// with the registry path and bearer credential.
func TestModerationsDispatchesToRegistryBackend(t *testing.T) {
	const verdict = `{"id":"modr-openai","results":[{"flagged":true}]}`
	var gotPath, gotAuth string
	var gotBody map[string]any
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		_, _ = w.Write([]byte(verdict))
	}))
	defer stub.Close()
	overrideRegistryEndpoint(t, "openai", "moderation", stub.URL+"/v1/moderations")

	cfg := "providers:\n  - id: openai\n    type: openai\n    api_key: registry-key\n    base_url: https://api.openai.com/v1\n"
	ts := newSpecialtyServer(t, cfg)

	status, body := postJSON(t, ts.URL+"/v1/moderations", `{"model":"omni-moderation-latest","input":"hello"}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d body = %s", status, body)
	}
	if body != verdict {
		t.Errorf("verdict not relayed verbatim: %s", body)
	}
	if gotPath != "/v1/moderations" {
		t.Errorf("upstream path = %q", gotPath)
	}
	if gotAuth != "Bearer registry-key" {
		t.Errorf("authorization = %q", gotAuth)
	}
	if gotBody["model"] != "omni-moderation-latest" {
		t.Errorf("upstream body = %v", gotBody)
	}
}

func TestEmbeddingsDispatchesToRegistryBackend(t *testing.T) {
	const reply = `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.25]}],"model":"text-embedding-3-small","usage":{"prompt_tokens":1,"total_tokens":1}}`
	var gotPath string
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = w.Write([]byte(reply))
	}))
	defer stub.Close()
	overrideRegistryEndpoint(t, "openai", "embedding", stub.URL+"/v1/embeddings")

	cfg := "providers:\n  - id: openai\n    type: openai\n    api_key: registry-key\n    base_url: https://api.openai.com/v1\n"
	ts := newSpecialtyServer(t, cfg)

	status, body := postJSON(t, ts.URL+"/v1/embeddings", `{"model":"text-embedding-3-small","input":"hello"}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d body = %s", status, body)
	}
	if body != reply {
		t.Errorf("embedding reply not relayed verbatim: %s", body)
	}
	if gotPath != "/v1/embeddings" {
		t.Errorf("upstream path = %q", gotPath)
	}
}

func TestRerankDispatchesToRegistryBackend(t *testing.T) {
	const reply = `{"id":"r1","results":[{"index":1,"relevance_score":0.88}]}`
	var gotPath, gotAuth string
	var gotBody map[string]any
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		_, _ = w.Write([]byte(reply))
	}))
	defer stub.Close()
	overrideRegistryEndpoint(t, "cohere", "rerank", stub.URL+"/v2/rerank")

	cfg := "providers:\n  - id: cohere\n    type: openai\n    api_key: registry-key\n"
	ts := newSpecialtyServer(t, cfg)

	status, body := postJSON(t, ts.URL+"/v1/rerank", `{"model":"rerank-v3.5","query":"q","documents":["a","b"]}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d body = %s", status, body)
	}
	if body != reply {
		t.Errorf("rerank reply not relayed verbatim: %s", body)
	}
	if gotPath != "/v2/rerank" || gotAuth != "Bearer registry-key" {
		t.Errorf("path/auth = %q %q", gotPath, gotAuth)
	}
	if gotBody["model"] != "rerank-v3.5" || gotBody["top_n"] != float64(2) {
		t.Errorf("upstream body = %v", gotBody)
	}
}

// Registries mark local providers authType "none" even though they carry a
// bearer header; such a provider must run without a configured credential.
func TestEmbeddingsAllowsRegistryNoAuthProvider(t *testing.T) {
	const reply = `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1]}],"model":"local-model","usage":{"prompt_tokens":1,"total_tokens":1}}`
	var gotAuth string
	hit := false
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(reply))
	}))
	defer stub.Close()
	overrideRegistryEndpoint(t, "llama-cpp", "embedding", stub.URL+"/v1/embeddings")

	cfg := "providers:\n  - id: llama-cpp\n    type: embedding\n    base_url: http://127.0.0.1:8080/v1\n"
	ts := newSpecialtyServer(t, cfg)

	status, body := postJSON(t, ts.URL+"/v1/embeddings?provider=llama-cpp", `{"model":"local-model","input":"hi"}`)
	if status != http.StatusOK {
		t.Fatalf("no-auth registry provider should run without a key: %d %s", status, body)
	}
	if !hit || body != reply {
		t.Errorf("provider reply not relayed: %s", body)
	}
	if gotAuth != "" {
		t.Errorf("authType=none provider must not send an Authorization header, got %q", gotAuth)
	}
}

// A bearer-authenticated registry provider without a credential fails loudly.
func TestRegistryProviderWithoutCredentialIsRejected(t *testing.T) {
	cfg := "providers:\n  - id: cohere\n    type: openai\n"
	ts := newSpecialtyServer(t, cfg)

	status, body := postJSON(t, ts.URL+"/v1/rerank?provider=cohere", `{"model":"rerank-v3.5","query":"q","documents":["a"]}`)
	if status != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", status, body)
	}
	if !strings.Contains(body, "no credential") {
		t.Errorf("error should say the credential is missing: %s", body)
	}
}

func TestRerankUnknownModelFailsWithoutGuessing(t *testing.T) {
	ts := newSpecialtyServer(t, "providers: []\n")
	status, body := postJSON(t, ts.URL+"/v1/rerank", `{"model":"m","query":"q","documents":["a"]}`)
	if status < 400 {
		t.Fatalf("status = %d body = %s", status, body)
	}
	if !strings.Contains(body, "rerank") {
		t.Errorf("error should mention the rerank family: %s", body)
	}
}
