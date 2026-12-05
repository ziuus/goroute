package jina

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPostForwardsBearerAndBody(t *testing.T) {
	var gotAuth, gotContentType, gotPath string
	var gotBody map[string]any
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotContentType = r.Header.Get("Content-Type")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		_, _ = w.Write([]byte(`{"data":[{"index":0,"prediction":"billing"}]}`))
	}))
	defer stub.Close()

	answer, err := Post(context.Background(), stub.URL+"/v1/classify", "jina-key",
		[]byte(`{"model":"jina-clip-v2","input":"hello","labels":["a","b"]}`))
	if err != nil {
		t.Fatalf("Post: %v", err)
	}
	if gotPath != "/v1/classify" {
		t.Errorf("path = %q", gotPath)
	}
	if gotAuth != "Bearer jina-key" {
		t.Errorf("authorization = %q", gotAuth)
	}
	if gotContentType != "application/json" {
		t.Errorf("content-type = %q", gotContentType)
	}
	if gotBody["input"] != "hello" || gotBody["model"] != "jina-clip-v2" {
		t.Errorf("body = %+v", gotBody)
	}
	if string(answer) != `{"data":[{"index":0,"prediction":"billing"}]}` {
		t.Errorf("answer = %s", answer)
	}
}

func TestPostErrors(t *testing.T) {
	_, err := Post(context.Background(), "https://api.jina.ai/v1/classify", "  ", []byte(`{}`))
	var bad *RequestError
	if !errors.As(err, &bad) || bad.Status != http.StatusBadRequest ||
		bad.Message != "No credentials for provider: jina-ai" {
		t.Fatalf("missing credential = %v", err)
	}

	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limited"}}`))
	}))
	defer stub.Close()
	_, err = Post(context.Background(), stub.URL, "key", []byte(`{}`))
	var upstream *UpstreamError
	if !errors.As(err, &upstream) || upstream.StatusCode != http.StatusTooManyRequests ||
		upstream.Message != "rate limited" {
		t.Fatalf("upstream error = %v", err)
	}

	stub200 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`not json`))
	}))
	defer stub200.Close()
	answer, err := Post(context.Background(), stub200.URL, "key", []byte(`{}`))
	if err != nil {
		t.Fatalf("non-json success: %v", err)
	}
	var envelope map[string]string
	if json.Unmarshal(answer, &envelope) != nil || envelope["error"] != "not json" {
		t.Errorf("non-json answer = %s", answer)
	}
}
