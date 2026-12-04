package webcookie

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ziuus/goroute/pkg/providers"
)

func TestCookieCredentialAndExactEndpoint(t *testing.T) {
	var gotPath, gotCookie, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotCookie = r.Header.Get("Cookie")
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"message":{"content":"session answer"}}`))
	}))
	defer srv.Close()

	p := NewProvider("chatgpt-web", srv.URL+"/api/chat", []string{"session=abc123"}, nil, "cookie")
	body, stream, status, err := p.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:    "gpt-6",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil || stream || status != http.StatusOK {
		t.Fatalf("err=%v stream=%v status=%d", err, stream, status)
	}
	defer body.Close()
	if gotPath != "/api/chat" {
		t.Errorf("web endpoint path changed: %q", gotPath)
	}
	if gotCookie != "session=abc123" {
		t.Errorf("cookie header = %q", gotCookie)
	}
	if gotAuth != "" {
		t.Errorf("cookie providers must not send Authorization: %q", gotAuth)
	}
	raw, _ := io.ReadAll(body)
	var out struct {
		Choices []struct{ Message struct{ Content string } }
	}
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Choices) == 0 {
		t.Fatalf("response not normalized: %s", raw)
	}
	if out.Choices[0].Message.Content != "session answer" {
		t.Errorf("content = %q", out.Choices[0].Message.Content)
	}
}

func TestBearerWebProviderSendsBearer(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"ok"}`))
	}))
	defer srv.Close()

	p := NewProvider("deepseek-web", srv.URL, []string{"token-1"}, nil, "bearer")
	body, _, _, err := p.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model: "deepseek-chat", Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, body)
	body.Close()
	if gotAuth != "Bearer token-1" {
		t.Errorf("auth = %q", gotAuth)
	}
}

func TestUpstreamErrorIsRelayedVerbatim(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"detail":"session expired"}`))
	}))
	defer srv.Close()

	p := NewProvider("claude-web", srv.URL, []string{"stale"}, nil, "cookie")
	body, _, status, err := p.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model: "claude", Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	if status != http.StatusForbidden {
		t.Fatalf("status = %d", status)
	}
	raw, _ := io.ReadAll(body)
	if !strings.Contains(string(raw), "session expired") {
		t.Errorf("body lost: %s", raw)
	}
}
