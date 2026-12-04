package webfetch

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Jina Reader is a GET on the percent-encoded target with the bearer key and
// the return-format header; links mode also asks for the link summary.
func TestJinaFetchWire(t *testing.T) {
	var gotPath, gotAuth, gotFormat, gotLinks string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		gotAuth = r.Header.Get("Authorization")
		gotFormat = r.Header.Get("X-Return-Format")
		gotLinks = r.Header.Get("X-With-Links-Summary")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"content":"# Page","title":"T","description":"D","links":["https://a","https://b"]}}`))
	}))
	defer server.Close()

	resp, err := Fetch(context.Background(), Spec{ProviderID: "jina-reader", BaseURL: server.URL, Credential: "jina-key"}, Request{
		URL: "https://example.com/a b", Format: "links", IncludeMetadata: true,
	})
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if gotPath != "/https%3A%2F%2Fexample.com%2Fa%20b" {
		t.Errorf("target path = %q, want the whole URL percent-encoded", gotPath)
	}
	if gotAuth != "Bearer jina-key" || gotFormat != "links" || gotLinks != "true" {
		t.Errorf("headers auth=%q format=%q links=%q", gotAuth, gotFormat, gotLinks)
	}
	if resp.Content != "# Page" || resp.Metadata == nil || resp.Metadata.Title != "T" || len(resp.Links) != 2 {
		t.Errorf("response = %+v", resp)
	}
}

// TinyFish is a POST with the URL array, format and ttl, authenticated by
// X-API-Key, and its first result becomes the page content.
func TestTinyFishFetchWire(t *testing.T) {
	var gotKey, gotBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s", r.Method)
		}
		gotKey = r.Header.Get("X-API-Key")
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		_, _ = w.Write([]byte(`{"results":[{"text":"hello","title":"Tiny","description":"Desc"}]}`))
	}))
	defer server.Close()

	resp, err := Fetch(context.Background(), Spec{ProviderID: "tinyfish", BaseURL: server.URL, Credential: "tf-key"}, Request{
		URL: "https://example.com", Format: "markdown", IncludeMetadata: true,
	})
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	var sent struct {
		URLs   []string `json:"urls"`
		Format string   `json:"format"`
		TTL    *int     `json:"ttl"`
	}
	if err := json.Unmarshal([]byte(gotBody), &sent); err != nil {
		t.Fatalf("request body %q: %v", gotBody, err)
	}
	if len(sent.URLs) != 1 || sent.URLs[0] != "https://example.com" || sent.Format != "markdown" || sent.TTL == nil || *sent.TTL != 0 {
		t.Errorf("request body = %s", gotBody)
	}
	if gotKey != "tf-key" {
		t.Errorf("X-API-Key = %q", gotKey)
	}
	if resp.Provider != "tinyfish" || resp.Content != "hello" || resp.Metadata == nil || resp.Metadata.Title != "Tiny" {
		t.Errorf("response = %+v", resp)
	}
}

// A provider-side failure keeps the upstream status and message instead of
// looking like a successful empty fetch.
func TestFetchPropagatesUpstreamFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"bad key"}`))
	}))
	defer server.Close()

	_, err := Fetch(context.Background(), Spec{ProviderID: "jina-reader", BaseURL: server.URL, Credential: "x"}, Request{URL: "https://example.com"})
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected an upstream 401 error, got %v", err)
	}
}

// A named provider with no adapter is a precise error, never a silent generic
// fetch.
func TestFetchRejectsUnknownProvider(t *testing.T) {
	_, err := Fetch(context.Background(), Spec{ProviderID: "nope", BaseURL: "http://127.0.0.1:1"}, Request{URL: "https://example.com"})
	if err == nil || !strings.Contains(err.Error(), "no web-fetch adapter") {
		t.Fatalf("err = %v", err)
	}
}
