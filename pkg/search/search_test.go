package search

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestBraveSearchWireFormat(t *testing.T) {
	var gotPath, gotToken, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotToken = r.Header.Get("x-subscription-token")
		gotQuery = r.URL.Query().Get("q")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"web":{"results":[
				{"title":"Result A","url":"https://a.example","description":"snippet a"},
				{"title":"Result B","url":"https://b.example","description":"snippet b"}
			]}
		}`))
	}))
	defer srv.Close()

	resp, err := Do(context.Background(), Spec{
		ProviderID: "brave-search", BaseURL: srv.URL + "/res/v1", AuthHeader: "x-subscription-token",
	}, "secret-token", Request{Query: "golang", MaxResults: 5})
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	if gotPath != "/res/v1/web/search" {
		t.Errorf("path = %q", gotPath)
	}
	if gotToken != "secret-token" {
		t.Errorf("subscription token header = %q", gotToken)
	}
	if gotQuery != "golang" {
		t.Errorf("query = %q", gotQuery)
	}
	if len(resp.Results) != 2 || resp.Results[0].URL != "https://a.example" {
		t.Fatalf("unexpected results: %+v", resp.Results)
	}
	if resp.Results[1].Snippet != "snippet b" {
		t.Errorf("snippet = %q", resp.Results[1].Snippet)
	}
}

func TestTavilySearchPostsJSON(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if r.Method != http.MethodPost {
			t.Errorf("method = %s", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[{"title":"T","url":"https://t.example","content":"c"}]}`))
	}))
	defer srv.Close()

	resp, err := Do(context.Background(), Spec{
		ProviderID: "tavily-search", BaseURL: srv.URL + "/search", AuthHeader: "bearer",
	}, "tvly-key", Request{Query: "q"})
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	if gotPath != "/search" || len(resp.Results) != 1 {
		t.Fatalf("path=%q results=%+v", gotPath, resp.Results)
	}
}

func TestUpstreamSearchErrorIsReturned(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid subscription token"}`))
	}))
	defer srv.Close()

	_, err := Do(context.Background(), Spec{
		ProviderID: "brave-search", BaseURL: srv.URL, AuthHeader: "x-subscription-token",
	}, "bad", Request{Query: "q"})
	var upstream *UpstreamError
	if !errors.As(err, &upstream) {
		t.Fatalf("expected UpstreamError, got %v", err)
	}
	if upstream.StatusCode != http.StatusUnauthorized || len(upstream.Body) == 0 {
		t.Fatalf("upstream = %+v body=%q", upstream, upstream.Body)
	}
}
