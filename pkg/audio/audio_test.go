package audio

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDoAppliesDeclaredAuthHeader(t *testing.T) {
	var gotAuth, gotPath, gotContentType string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		gotContentType = r.Header.Get("Content-Type")
		w.Header().Set("Content-Type", "audio/mpeg")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("AUDIO"))
	}))
	defer srv.Close()

	resp, err := Do(context.Background(), Spec{
		ProviderID: "openai", BaseURL: srv.URL + "/v1/audio/speech", AuthHeader: "bearer",
	}, "sk-key", http.MethodPost, "application/json", bytes.NewReader([]byte(`{"model":"tts-1"}`)))
	if err != nil {
		t.Fatalf("audio call: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if string(raw) != "AUDIO" || resp.StatusCode != 200 {
		t.Fatalf("body=%q status=%d", raw, resp.StatusCode)
	}
	if gotPath != "/v1/audio/speech" {
		t.Errorf("path = %q", gotPath)
	}
	if gotAuth != "Bearer sk-key" {
		t.Errorf("auth = %q", gotAuth)
	}
	if gotContentType != "application/json" {
		t.Errorf("content type = %q", gotContentType)
	}
}

func TestDoRelaysUpstreamError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"bad audio key"}}`))
	}))
	defer srv.Close()

	resp, err := Do(context.Background(), Spec{
		ProviderID: "openai", BaseURL: srv.URL, AuthHeader: "bearer",
	}, "bad", http.MethodPost, "application/json", bytes.NewReader([]byte(`{}`)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	raw, _ := io.ReadAll(resp.Body)
	if !bytes.Contains(raw, []byte("bad audio key")) {
		t.Errorf("body lost: %s", raw)
	}
}

func TestBasicAuthHeader(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	resp, err := Do(context.Background(), Spec{
		ProviderID: "custom", BaseURL: srv.URL, AuthHeader: "basic",
	}, "user:pass", http.MethodPost, "application/json", bytes.NewReader(nil))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("user:pass"))
	if gotAuth != want {
		t.Errorf("auth = %q, want %q", gotAuth, want)
	}
}

func TestUnsupportedSigningHeaderIsRejected(t *testing.T) {
	_, err := Do(context.Background(), Spec{
		ProviderID: "aws-polly", BaseURL: "https://example.invalid", AuthHeader: "aws-sigv4",
	}, "k", http.MethodPost, "application/json", bytes.NewReader(nil))
	if err == nil {
		t.Fatal("expected explicit rejection for aws-sigv4")
	}
}
