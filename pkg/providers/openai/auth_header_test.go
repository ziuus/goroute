package openai

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ziuus/goroute/pkg/providers"
)

func TestProviderUsesDeclaredAuthHeader(t *testing.T) {
	var gotAuthorization, gotAPIKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuthorization = r.Header.Get("Authorization")
		gotAPIKey = r.Header.Get("X-API-Key")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	p := NewProviderWithOptions("custom", srv.URL, []string{"secret"}, nil, "x-api-key")
	body, _, status, err := p.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:    "m",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("chat completion: %v", err)
	}
	defer body.Close()
	_, _ = io.Copy(io.Discard, body)

	if status != http.StatusOK {
		t.Fatalf("expected 200, got %d", status)
	}
	if gotAPIKey != "secret" {
		t.Errorf("expected x-api-key header, got %q", gotAPIKey)
	}
	if gotAuthorization != "" {
		t.Errorf("expected no Authorization header for x-api-key providers, got %q", gotAuthorization)
	}
}

func TestProviderDefaultsToBearer(t *testing.T) {
	var gotAuthorization string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuthorization = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	p := NewProviderWithKeys("custom", srv.URL, []string{"secret"}, nil)
	body, _, _, err := p.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:    "m",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("chat completion: %v", err)
	}
	defer body.Close()
	_, _ = io.Copy(io.Discard, body)

	if gotAuthorization != "Bearer secret" {
		t.Errorf("expected bearer auth, got %q", gotAuthorization)
	}
}
