package embedding

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDoOpenAIPassthrough(t *testing.T) {
	const reply = `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"model":"text-embedding-3-small","usage":{"prompt_tokens":3,"total_tokens":3}}`
	var gotAuth string
	var gotBody map[string]any
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(reply))
	}))
	defer stub.Close()

	res, err := Do(context.Background(), Spec{
		ProviderID: "openai",
		BaseURL:    stub.URL + "/v1/embeddings",
		AuthHeader: "bearer",
		Format:     "openai",
	}, "sk-test", []byte(`{"model":"text-embedding-3-small","input":["a","b"]}`))
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	if gotAuth != "Bearer sk-test" {
		t.Errorf("authorization = %q", gotAuth)
	}
	if gotBody["model"] != "text-embedding-3-small" {
		t.Errorf("upstream body = %v", gotBody)
	}
	if inputs, ok := gotBody["input"].([]any); !ok || len(inputs) != 2 {
		t.Errorf("input was not forwarded: %v", gotBody["input"])
	}
	if string(res.Body) != reply {
		t.Errorf("response was not relayed verbatim: %s", res.Body)
	}
}

func TestDoCohereMapsRequestAndResponse(t *testing.T) {
	var gotBody map[string]any
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		_, _ = w.Write([]byte(`{"embeddings":{"float":[[0.1,0.2],[0.3,0.4]]},"meta":{"billed_units":{"input_tokens":7}}}`))
	}))
	defer stub.Close()

	res, err := Do(context.Background(), Spec{
		ProviderID: "cohere",
		BaseURL:    stub.URL + "/v2/embed",
		AuthHeader: "bearer",
		Format:     "cohere",
	}, "key", []byte(`{"model":"embed-v4.0","input":["a","b"]}`))
	if err != nil {
		t.Fatalf("Do: %v", err)
	}

	if _, exists := gotBody["input"]; exists {
		t.Errorf("Cohere must not receive OpenAI's input field: %v", gotBody)
	}
	texts, _ := gotBody["texts"].([]any)
	if len(texts) != 2 || gotBody["input_type"] != "search_document" {
		t.Errorf("cohere body = %v", gotBody)
	}
	if types, _ := gotBody["embedding_types"].([]any); len(types) != 1 || types[0] != "float" {
		t.Errorf("embedding_types = %v", gotBody["embedding_types"])
	}

	var parsed struct {
		Object string `json:"object"`
		Data   []struct {
			Index     int       `json:"index"`
			Embedding []float64 `json:"embedding"`
		} `json:"data"`
		Usage struct {
			PromptTokens int `json:"prompt_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(res.Body, &parsed); err != nil {
		t.Fatalf("normalized body: %v", err)
	}
	if parsed.Object != "list" || len(parsed.Data) != 2 {
		t.Fatalf("normalized body = %s", res.Body)
	}
	if parsed.Data[1].Index != 1 || len(parsed.Data[1].Embedding) != 2 || parsed.Data[1].Embedding[1] != 0.4 {
		t.Errorf("vector mismatch: %+v", parsed.Data[1])
	}
	if parsed.Usage.PromptTokens != 7 {
		t.Errorf("usage = %d, want 7", parsed.Usage.PromptTokens)
	}
}

func TestDoClovaFansOutAndMerges(t *testing.T) {
	var texts []string
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Text string `json:"text"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		texts = append(texts, body.Text)
		_, _ = w.Write([]byte(`{"result":{"embedding":[1,2,3]},"usage":{"prompt_tokens":2}}`))
	}))
	defer stub.Close()

	res, err := Do(context.Background(), Spec{
		ProviderID: "clova-studio",
		BaseURL:    stub.URL + "/v1/api-tools/embedding/v2",
		AuthHeader: "bearer",
		Format:     "clova",
	}, "key", []byte(`{"model":"bge-m3","input":["one","two"]}`))
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	if len(texts) != 2 || texts[0] != "one" || texts[1] != "two" {
		t.Fatalf("upstream calls = %v", texts)
	}
	var parsed struct {
		Data []struct {
			Embedding []float64 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(res.Body, &parsed); err != nil {
		t.Fatalf("normalized body: %v", err)
	}
	if len(parsed.Data) != 2 || len(parsed.Data[0].Embedding) != 3 {
		t.Errorf("merged body = %s", res.Body)
	}
}

func TestDoRelaysUpstreamError(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"bad key"}`))
	}))
	defer stub.Close()

	res, err := Do(context.Background(), Spec{
		ProviderID: "openai",
		BaseURL:    stub.URL,
		AuthHeader: "bearer",
		Format:     "openai",
	}, "bad", []byte(`{"model":"m","input":"x"}`))
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	if res.StatusCode != http.StatusUnauthorized || string(res.Body) != `{"error":"bad key"}` {
		t.Errorf("error relay = %d %s", res.StatusCode, res.Body)
	}
}

func TestDoRejectsUnsupportedProtocol(t *testing.T) {
	_, err := Do(context.Background(), Spec{
		ProviderID: "vertex",
		BaseURL:    "http://127.0.0.1:1/embeddings",
		AuthHeader: "bearer",
		Format:     "vertex",
	}, "key", []byte(`{"model":"m","input":"x"}`))
	if err == nil {
		t.Fatal("expected an error for an unimplemented embedding protocol")
	}
}

// Bedrock signs InvokeModel with SigV4: the credential's AWS keys drive the
// Authorization header, one Titan invoke runs per input item, and the replies
// are merged into one OpenAI-shaped list.
func TestDoBedrockSignsWithSigV4(t *testing.T) {
	bedrockClock = func() time.Time { return time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC) }
	defer func() { bedrockClock = time.Now }()

	type call struct {
		path, authorization, amzDate, contentSHA string
		body                                     map[string]any
		raw                                      []byte
	}
	var calls []call
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		calls = append(calls, call{
			path:          r.URL.EscapedPath(),
			authorization: r.Header.Get("Authorization"),
			amzDate:       r.Header.Get("X-Amz-Date"),
			contentSHA:    r.Header.Get("X-Amz-Content-Sha256"),
			body:          body,
			raw:           raw,
		})
		_, _ = w.Write([]byte(`{"embedding":[0.1,0.2],"inputTextTokenCount":3}`))
	}))
	defer stub.Close()

	credential := `{"access_key_id":"AKIDEXAMPLE","secret_access_key":"secret","region":"eu-west-2"}`
	res, err := Do(context.Background(), Spec{
		ProviderID: "bedrock",
		BaseURL:    stub.URL + "/model/{model}/invoke",
		AuthHeader: "bearer",
		Format:     "bedrock",
	}, credential, []byte(`{"model":"amazon.titan-embed-text-v2:0","input":["one","two"]}`))
	if err != nil {
		t.Fatalf("Do: %v", err)
	}

	if len(calls) != 2 {
		t.Fatalf("Titan fan-out calls = %d, want 2", len(calls))
	}
	for _, c := range calls {
		if !strings.HasPrefix(c.authorization, "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20261129/eu-west-2/bedrock/aws4_request, SignedHeaders=") {
			t.Errorf("sigv4 authorization = %q", c.authorization)
		}
		if c.amzDate != "20261129T120000Z" {
			t.Errorf("x-amz-date = %q", c.amzDate)
		}
		if c.contentSHA == "" {
			t.Errorf("missing x-amz-content-sha256")
		}
		if want := fmt.Sprintf("%x", sha256.Sum256(c.raw)); c.contentSHA != want {
			t.Errorf("x-amz-content-sha256 = %q, want %q", c.contentSHA, want)
		}
		if c.path != "/model/amazon.titan-embed-text-v2%3A0/invoke" {
			t.Errorf("invoke path = %q", c.path)
		}
		if c.body["inputText"] == nil {
			t.Errorf("titan body = %v", c.body)
		}
		if _, ok := c.body["input"]; ok {
			t.Errorf("OpenAI input leaked into the Bedrock body: %v", c.body)
		}
	}
	if calls[0].body["inputText"] != "one" || calls[1].body["inputText"] != "two" {
		t.Errorf("fan-out order = %v / %v", calls[0].body["inputText"], calls[1].body["inputText"])
	}

	var parsed struct {
		Object string `json:"object"`
		Data   []struct {
			Index     int       `json:"index"`
			Embedding []float64 `json:"embedding"`
		} `json:"data"`
		Usage struct {
			PromptTokens int `json:"prompt_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(res.Body, &parsed); err != nil {
		t.Fatalf("normalized body: %v", err)
	}
	if parsed.Object != "list" || len(parsed.Data) != 2 || parsed.Data[1].Index != 1 {
		t.Fatalf("normalized body = %s", res.Body)
	}
	if parsed.Usage.PromptTokens != 6 {
		t.Errorf("prompt tokens = %d, want 6", parsed.Usage.PromptTokens)
	}
}

// A Bedrock API key (the registry's declared bearer credential) is used as-is
// when the connection has no AWS key pair, so both auth paths execute.
func TestDoBedrockUsesBearerAPIKey(t *testing.T) {
	var gotAuth string
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if r.Header.Get("X-Amz-Date") != "" {
			t.Errorf("API-key auth must not sign the request")
		}
		_, _ = w.Write([]byte(`{"embeddings":[[0.1],[0.2]],"inputTextTokenCount":4}`))
	}))
	defer stub.Close()

	res, err := Do(context.Background(), Spec{
		ProviderID: "bedrock",
		BaseURL:    stub.URL + "/model/{model}/invoke",
		AuthHeader: "bearer",
		Format:     "bedrock",
	}, "bedrock-api-key", []byte(`{"model":"cohere.embed-english-v3","input":["x","y"]}`))
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	if gotAuth != "Bearer bedrock-api-key" {
		t.Errorf("authorization = %q", gotAuth)
	}
	if res.StatusCode != 200 || !strings.Contains(string(res.Body), `"object":"list"`) {
		t.Errorf("cohere v3 reply was not normalized: %d %s", res.StatusCode, res.Body)
	}
}

// copilotStubState is a stub Copilot upstream: a token exchange that counts
// its calls plus an embeddings endpoint that records what reached it.
type copilotStubState struct {
	server           *httptest.Server
	exchanges        int
	exchangeAuth     string
	inferenceAuth    string
	inferenceHeaders http.Header
	inferenceBody    map[string]any
}

// copilotStub serves the exchange and inference endpoints. expiresIn sets the
// minted token's lifetime; zero omits expires_at entirely.
func copilotStub(t *testing.T, expiresIn time.Duration) *copilotStubState {
	t.Helper()
	state := &copilotStubState{inferenceHeaders: http.Header{}, inferenceBody: map[string]any{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/copilot_internal/v2/token", func(w http.ResponseWriter, r *http.Request) {
		state.exchanges++
		if r.Method != http.MethodGet {
			t.Errorf("token exchange method = %q", r.Method)
		}
		state.exchangeAuth = r.Header.Get("Authorization")
		if r.Header.Get("X-GitHub-Api-Version") == "" {
			t.Errorf("token exchange is missing the GitHub API version header")
		}
		if expiresIn == 0 {
			_, _ = w.Write([]byte(`{"token":"copilot-minted-token"}`))
			return
		}
		_, _ = fmt.Fprintf(w, `{"token":"copilot-minted-token","expires_at":%d}`, time.Now().Add(expiresIn).Unix())
	})
	mux.HandleFunc("/embeddings", func(w http.ResponseWriter, r *http.Request) {
		state.inferenceAuth = r.Header.Get("Authorization")
		state.inferenceHeaders = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &state.inferenceBody)
		_, _ = w.Write([]byte(`{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.5]}],"model":"text-embedding-3-small","usage":{"prompt_tokens":1,"total_tokens":1}}`))
	})
	state.server = httptest.NewServer(mux)
	t.Cleanup(state.server.Close)
	original := GitHubCopilotTokenURL
	GitHubCopilotTokenURL = state.server.URL + "/copilot_internal/v2/token"
	t.Cleanup(func() { GitHubCopilotTokenURL = original })
	resetCopilotTokens()
	t.Cleanup(resetCopilotTokens)
	return state
}

func copilotSpec(stub *httptest.Server) Spec {
	return Spec{
		ProviderID: "github",
		BaseURL:    stub.URL + "/embeddings",
		AuthHeader: "bearer",
		Format:     "github-copilot",
	}
}

// Copilot embeddings never receive the GitHub OAuth token: it is exchanged for
// a short-lived Copilot token, which authenticates the inference request along
// with the Copilot identity headers.
func TestDoGitHubCopilotExchangesToken(t *testing.T) {
	stub := copilotStub(t, time.Hour)

	res, err := Do(context.Background(), copilotSpec(stub.server), "gho_github_oauth", []byte(`{"model":"text-embedding-3-small","input":"hello"}`))
	if err != nil {
		t.Fatalf("Do: %v", err)
	}

	if stub.exchangeAuth != "Bearer gho_github_oauth" {
		t.Errorf("exchange authorization = %q", stub.exchangeAuth)
	}
	if stub.inferenceAuth != "Bearer copilot-minted-token" {
		t.Errorf("inference authorization = %q (OAuth token must never be forwarded)", stub.inferenceAuth)
	}
	if strings.Contains(fmt.Sprint(stub.inferenceHeaders), "gho_github_oauth") {
		t.Errorf("GitHub OAuth token leaked into the inference request headers")
	}
	if stub.inferenceHeaders.Get("copilot-integration-id") == "" || stub.inferenceHeaders.Get("editor-version") == "" {
		t.Errorf("Copilot identity headers missing: %v", stub.inferenceHeaders)
	}
	if inputs, ok := stub.inferenceBody["input"].([]any); !ok || len(inputs) != 1 || inputs[0] != "hello" {
		t.Errorf("Copilot requires array input, got %v", stub.inferenceBody["input"])
	}
	if res.StatusCode != 200 || !strings.Contains(string(res.Body), `"embedding":[0.5]`) {
		t.Errorf("reply not relayed: %d %s", res.StatusCode, res.Body)
	}
}

// A minted token is reused across requests until it nears expiry, instead of
// being exchanged on every call.
func TestDoGitHubCopilotCachesTokenUntilExpiry(t *testing.T) {
	stub := copilotStub(t, time.Hour)
	body := []byte(`{"model":"text-embedding-3-small","input":"hello"}`)

	for i := 0; i < 3; i++ {
		if _, err := Do(context.Background(), copilotSpec(stub.server), "gho_cached", body); err != nil {
			t.Fatalf("Do #%d: %v", i+1, err)
		}
	}
	if stub.exchanges != 1 {
		t.Errorf("three requests should share one exchange, got %d", stub.exchanges)
	}
	if stub.inferenceAuth != "Bearer copilot-minted-token" {
		t.Errorf("inference authorization = %q", stub.inferenceAuth)
	}

	// A different connection has its own token, so it must not reuse this one.
	other := []byte(`{"model":"text-embedding-3-small","input":"hello"}`)
	if _, err := Do(context.Background(), copilotSpec(stub.server), "gho_other_account", other); err != nil {
		t.Fatalf("Do (other account): %v", err)
	}
	if stub.exchanges != 2 {
		t.Errorf("a second account needs its own exchange, got %d", stub.exchanges)
	}
}

// A token inside the renewal skew is re-minted even though GitHub has not
// expired it yet, so a call can never start with a token about to lapse.
func TestDoGitHubCopilotRenewsTokenInsideSkew(t *testing.T) {
	stub := copilotStub(t, copilotTokenSkew/2)
	body := []byte(`{"model":"text-embedding-3-small","input":"hello"}`)

	for i := 0; i < 2; i++ {
		if _, err := Do(context.Background(), copilotSpec(stub.server), "gho_expiring", body); err != nil {
			t.Fatalf("Do #%d: %v", i+1, err)
		}
	}
	if stub.exchanges != 2 {
		t.Errorf("a token inside the %s renewal skew must be re-minted, got %d exchange(s)", copilotTokenSkew, stub.exchanges)
	}
}

// GitHub always announces expires_at; if one ever arrives without it the
// lifetime is unknown, so the token is not cached at all.
func TestDoGitHubCopilotDoesNotCacheUnknownExpiry(t *testing.T) {
	stub := copilotStub(t, 0)
	body := []byte(`{"model":"text-embedding-3-small","input":"hello"}`)

	for i := 0; i < 2; i++ {
		if _, err := Do(context.Background(), copilotSpec(stub.server), "gho_no_expiry", body); err != nil {
			t.Fatalf("Do #%d: %v", i+1, err)
		}
	}
	if stub.exchanges != 2 {
		t.Errorf("a token with no announced expiry must not be reused, got %d exchange(s)", stub.exchanges)
	}
}

// Concurrent calls on the same connection share one exchange rather than each
// minting their own token.
func TestDoGitHubCopilotSharesExchangeAcrossConcurrentRequests(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var mu sync.Mutex
	exchanges := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/copilot_internal/v2/token", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		exchanges++
		mu.Unlock()
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		_, _ = fmt.Fprintf(w, `{"token":"copilot-minted-token","expires_at":%d}`, time.Now().Add(time.Hour).Unix())
	})
	mux.HandleFunc("/embeddings", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"object":"list","data":[],"model":"text-embedding-3-small","usage":{"prompt_tokens":0,"total_tokens":0}}`))
	})
	stub := httptest.NewServer(mux)
	defer stub.Close()
	original := GitHubCopilotTokenURL
	GitHubCopilotTokenURL = stub.URL + "/copilot_internal/v2/token"
	defer func() { GitHubCopilotTokenURL = original }()
	resetCopilotTokens()
	defer resetCopilotTokens()

	const callers = 4
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	body := []byte(`{"model":"text-embedding-3-small","input":"hello"}`)

	wg.Add(1)
	go func() {
		defer wg.Done()
		if _, err := Do(context.Background(), copilotSpec(stub), "gho_concurrent", body); err != nil {
			errs <- err
		}
	}()

	// Hold the exchange open until a second caller is definitely in flight too.
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the token exchange never started")
	}
	for i := 1; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := Do(context.Background(), copilotSpec(stub), "gho_concurrent", body); err != nil {
				errs <- err
			}
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(release)

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent embeddings calls did not finish")
	}
	close(errs)
	for err := range errs {
		t.Errorf("Do: %v", err)
	}

	mu.Lock()
	got := exchanges
	mu.Unlock()
	if got != 1 {
		t.Errorf("%d concurrent calls must share one exchange, got %d", callers, got)
	}
}

// An already-expired minted token is not reused.
func TestDoGitHubCopilotRefreshesExpiredToken(t *testing.T) {
	stub := copilotStub(t, -time.Hour)
	body := []byte(`{"model":"text-embedding-3-small","input":"hello"}`)

	for i := 0; i < 2; i++ {
		if _, err := Do(context.Background(), copilotSpec(stub.server), "gho_expired", body); err != nil {
			t.Fatalf("Do #%d: %v", i+1, err)
		}
	}
	if stub.exchanges != 2 {
		t.Errorf("an expired token must be re-minted, got %d exchange(s)", stub.exchanges)
	}
}

// A rejected GitHub token is surfaced as an AuthError so the HTTP layer can
// answer 401 rather than blaming the provider with 502.
func TestDoGitHubCopilotFailsWhenExchangeFails(t *testing.T) {
	attempts := 0
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
	}))
	defer stub.Close()

	original := GitHubCopilotTokenURL
	GitHubCopilotTokenURL = stub.URL + "/copilot_internal/v2/token"
	defer func() { GitHubCopilotTokenURL = original }()
	resetCopilotTokens()
	defer resetCopilotTokens()

	_, err := Do(context.Background(), copilotSpec(stub), "gho_bad", []byte(`{"model":"text-embedding-3-small","input":"hello"}`))
	if err == nil {
		t.Fatal("expected the exchange failure to surface")
	}
	var authErr *AuthError
	if !errors.As(err, &authErr) {
		t.Fatalf("a rejected credential must be an AuthError, got %T: %v", err, err)
	}
	if !strings.Contains(authErr.Message, "401") {
		t.Errorf("error should name the exchange status: %v", authErr)
	}

	// A failed exchange is never cached.
	_, _ = Do(context.Background(), copilotSpec(stub), "gho_bad", []byte(`{"model":"text-embedding-3-small","input":"hello"}`))
	if attempts != 2 {
		t.Errorf("a failed exchange must be retried, got %d attempt(s)", attempts)
	}
}
