package venice

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
)

// fakeJWT builds an unsigned JWT-shaped token whose claims carry a subject and
// expiry, the two fields the adapter reads.
func fakeJWT(t *testing.T, subject string, expires time.Time) string {
	t.Helper()
	payload, err := json.Marshal(map[string]interface{}{"sub": subject, "exp": expires.Unix()})
	if err != nil {
		t.Fatal(err)
	}
	return "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

func newVeniceStubs(t *testing.T, inference http.HandlerFunc) (*Provider, string, *[]string) {
	t.Helper()
	jwt := fakeJWT(t, "user_42", time.Now().Add(time.Hour))
	var calls []string
	clerk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		if cookie := r.Header.Get("Cookie"); cookie != "__client=client-token" {
			t.Errorf("clerk cookie = %q", cookie)
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/client":
			_, _ = w.Write([]byte(`{"response":{"sessions":[{"id":"sess_1","status":"active"}]}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/client/sessions/sess_1/tokens":
			_, _ = fmt.Fprintf(w, `{"jwt":%q}`, jwt)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(clerk.Close)

	infer := httptest.NewServer(inference)
	t.Cleanup(infer.Close)

	provider := NewProvider("venice-web", infer.URL, []string{"__client=client-token"}, nil)
	provider.clerk = clerk.URL
	return provider, jwt, &calls
}

// The __client cookie is exchanged for a session JWT, which authenticates the
// inference POST with Venice's web headers and payload shape.
func TestCookieIsExchangedForJWTAndInferenceUsesWebPayload(t *testing.T) {
	var gotAuth, gotTimestamp, gotVersion string
	var body map[string]interface{}
	provider, jwt, calls := newVeniceStubs(t, func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotTimestamp = r.Header.Get("x-venice-request-timestamp-ms")
		gotVersion = r.Header.Get("x-venice-version")
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("{\"kind\":\"content\",\"content\":\"Hel\"}\n{\"kind\":\"content\",\"content\":\"lo\"}\n{\"kind\":\"meta\"}\n"))
	})

	temperature := 0.3
	reader, stream, status, err := provider.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:       "venice-default",
		Temperature: &temperature,
		Messages: []providers.ChatMessage{
			{Role: "system", Content: "be brief"},
			{Role: "user", Content: "hi"},
		},
	})
	if err != nil || stream || status != http.StatusOK {
		t.Fatalf("err=%v stream=%v status=%d", err, stream, status)
	}
	defer reader.Close()

	if gotAuth != "Bearer "+jwt {
		t.Errorf("inference Authorization = %q", gotAuth)
	}
	if gotTimestamp == "" || gotVersion != "interface@web" {
		t.Errorf("Venice web headers missing: timestamp=%q version=%q", gotTimestamp, gotVersion)
	}
	if body["modelId"] != "venice-default" || body["userId"] != "user_42" {
		t.Errorf("payload = %v", body)
	}
	if body["temperature"] != 0.3 || body["topP"] != 0.9 {
		t.Errorf("sampling = %v / %v", body["temperature"], body["topP"])
	}
	prompt, _ := body["prompt"].([]interface{})
	if len(prompt) != 2 {
		t.Fatalf("prompt turns = %v", body["prompt"])
	}

	raw, _ := io.ReadAll(reader)
	var completion struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &completion); err != nil {
		t.Fatalf("response is not OpenAI JSON: %v (%s)", err, raw)
	}
	if completion.Choices[0].Message.Content != "Hello" || completion.Choices[0].FinishReason != "stop" {
		t.Errorf("choice = %+v", completion.Choices[0])
	}
	if len(*calls) != 2 || (*calls)[0] != "GET /v1/client" || (*calls)[1] != "POST /v1/client/sessions/sess_1/tokens" {
		t.Errorf("clerk calls = %v", *calls)
	}

	// A second request reuses the cached JWT instead of minting again.
	reader2, _, _, err := provider.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:    "venice-default",
		Messages: []providers.ChatMessage{{Role: "user", Content: "again"}},
	})
	if err != nil {
		t.Fatalf("second call: %v", err)
	}
	reader2.Close()
	if len(*calls) != 2 {
		t.Errorf("session JWT was not cached, clerk calls = %v", *calls)
	}
}

// Streaming turns the newline-delimited events into OpenAI chunks.
func TestStreamingTranslatesNDJSONEvents(t *testing.T) {
	provider, _, _ := newVeniceStubs(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("{\"kind\":\"content\",\"content\":\"Hel\"}\n{\"kind\":\"content\",\"content\":\"lo\"}\n{\"kind\":\"content\",\"reasoning_content\":\"why\"}\n"))
	})

	reader, stream, status, err := provider.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:    "venice-default",
		Stream:   true,
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil || !stream || status != http.StatusOK {
		t.Fatalf("err=%v stream=%v status=%d", err, stream, status)
	}
	raw, _ := io.ReadAll(reader)
	reader.Close()
	output := string(raw)
	for _, want := range []string{
		`"role":"assistant"`,
		`"content":"Hel"`,
		`"content":"lo"`,
		`"reasoning_content":"why"`,
		`"finish_reason":"stop"`,
		"data: [DONE]",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("stream is missing %s\n%s", want, output)
		}
	}
}

// An upstream rejection is relayed verbatim, and the cached JWT is dropped so a
// retry mints a fresh one.
func TestUpstreamErrorIsRelayedAndJWTEvicted(t *testing.T) {
	provider, _, calls := newVeniceStubs(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"session expired"}`))
	})
	reader, _, status, err := provider.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:    "venice-default",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil || status != http.StatusUnauthorized {
		t.Fatalf("err=%v status=%d", err, status)
	}
	raw, _ := io.ReadAll(reader)
	reader.Close()
	if string(raw) != `{"error":"session expired"}` {
		t.Errorf("error body = %s", raw)
	}
	provider.mu.Lock()
	_, cached := provider.jwts["client-token"]
	provider.mu.Unlock()
	if cached {
		t.Error("rejected JWT stayed cached")
	}

	// The next call mints a new JWT (two more Clerk calls).
	_, _, _, _ = provider.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:    "venice-default",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if len(*calls) < 4 {
		t.Errorf("expected a fresh Clerk exchange, calls = %v", *calls)
	}
}

func TestMissingCookieIsRejectedBeforeCallingUpstream(t *testing.T) {
	provider := NewProvider("venice-web", "https://outerface.venice.ai/api/inference/chat", nil, nil)
	body, stream, status, err := provider.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:    "venice-default",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil || stream || status != http.StatusUnauthorized {
		t.Fatalf("err=%v stream=%v status=%d", err, stream, status)
	}
	defer body.Close()
	raw, _ := io.ReadAll(body)
	if !strings.Contains(string(raw), "__client") {
		t.Errorf("error does not name the missing credential: %s", raw)
	}
}
