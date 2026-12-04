package systemone

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The TypeSafe wire is POST {base}/v1/systemone with a bearer key; the body is
// the model-rewritten envelope and the upstream answers pass through untouched.
func TestDecidePostsTypeSafeWire(t *testing.T) {
	const upstreamBody = `{"model":"jev-1.13","answers":{"route":{"type":"choice","choice":"b","confidence":0.87,"probabilities":{"a":0.13,"b":0.87}}},"usage":{"input_tokens":12,"output_tokens":3}}`

	var gotPath, gotAuth, gotContentType string
	var gotBody map[string]json.RawMessage
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotContentType = r.Header.Get("Content-Type")
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &gotBody); err != nil {
			t.Errorf("upstream body %s: %v", raw, err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(upstreamBody))
	}))
	defer stub.Close()

	body, err := Decide(context.Background(), Spec{
		ProviderID: "typesafe",
		URL:        stub.URL + TypeSafePath,
		Credential: "ts-key",
		AuthHeader: "bearer",
	}, Request{
		Model:     "jev-1.13",
		State:     json.RawMessage(`"pick one of the configured models"`),
		Questions: json.RawMessage(`{"route":{"type":"choice","criteria":{"a":"model A","b":"model B"}}}`),
	})
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	if gotPath != "/v1/systemone" {
		t.Errorf("upstream path = %q, want /v1/systemone", gotPath)
	}
	if gotAuth != "Bearer ts-key" {
		t.Errorf("authorization = %q", gotAuth)
	}
	if gotContentType != "application/json" {
		t.Errorf("content type = %q", gotContentType)
	}
	if string(gotBody["model"]) != `"jev-1.13"` {
		t.Errorf("upstream model = %s, want the prefix-stripped id", gotBody["model"])
	}
	if !strings.Contains(string(gotBody["state"]), "configured models") {
		t.Errorf("upstream state = %s", gotBody["state"])
	}
	if !strings.Contains(string(gotBody["questions"]), `"criteria"`) {
		t.Errorf("upstream questions = %s", gotBody["questions"])
	}
	if string(body) != upstreamBody {
		t.Errorf("answers must pass through untouched, got %s", body)
	}
}

// A non-2xx answer is a typed upstream error carrying the documented message.
func TestDecideMapsUpstreamError(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"Rate limit exceeded"}}`))
	}))
	defer stub.Close()

	_, err := Decide(context.Background(), Spec{ProviderID: "typesafe", URL: stub.URL + TypeSafePath, Credential: "k"},
		Request{Model: "jev-latest", State: json.RawMessage(`"s"`), Questions: json.RawMessage(`{"route":{}}`)})
	var upstream *UpstreamError
	if !errors.As(err, &upstream) {
		t.Fatalf("want a typed upstream error, got %v", err)
	}
	if upstream.StatusCode != http.StatusTooManyRequests || upstream.Message != "Rate limit exceeded" {
		t.Errorf("upstream error = %+v", upstream)
	}
}

// An envelope without answers is a protocol failure, not a decision.
func TestDecideRejectsNonDecisionEnvelope(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"hi"}}]}`))
	}))
	defer stub.Close()

	_, err := Decide(context.Background(), Spec{ProviderID: "typesafe", URL: stub.URL + TypeSafePath},
		Request{Model: "jev-latest", State: json.RawMessage(`"s"`), Questions: json.RawMessage(`{"route":{}}`)})
	if !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("want ErrInvalidResponse, got %v", err)
	}
}

func TestResolveModelAndEndpoint(t *testing.T) {
	cases := []struct {
		model   string
		backend Backend
		want    string
		wantErr bool
	}{
		{"", BackendTypeSafe, TypeSafeDefaultModel, false},
		{"jev-latest", BackendTypeSafe, TypeSafeDefaultModel, false},
		{"jev-1.13", BackendTypeSafe, "jev-1.13", false},
		{"typesafe/jev-1.14", BackendTypeSafe, "jev-1.14", false},
		{"openrouter/typesafe/jev-1.13", BackendOpenRouter, "typesafe/jev-1.13", false},
		{"gpt-4o", "", "", true},
		{"typesafe/", "", "", true},
	}
	for _, tc := range cases {
		target, err := ResolveModel(tc.model)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ResolveModel(%q) should fail", tc.model)
			}
			continue
		}
		if err != nil {
			t.Errorf("ResolveModel(%q): %v", tc.model, err)
			continue
		}
		if target.Backend != tc.backend || target.Model != tc.want {
			t.Errorf("ResolveModel(%q) = %s/%s, want %s/%s", tc.model, target.Backend, target.Model, tc.backend, tc.want)
		}
		if target.ProviderID == "" || target.URL == "" {
			t.Errorf("ResolveModel(%q) left provider/url empty: %+v", tc.model, target)
		}
	}

	endpoints := []struct {
		backend Backend
		base    string
		want    string
	}{
		{BackendTypeSafe, "", TypeSafeBaseURL + TypeSafePath},
		{BackendTypeSafe, "https://api.typesafe.ai/", TypeSafeBaseURL + TypeSafePath},
		{BackendTypeSafe, "https://gateway.internal/v1", "https://gateway.internal/v1/systemone"},
		{BackendTypeSafe, "https://gateway.internal/v1/systemone", "https://gateway.internal/v1/systemone"},
		{BackendOpenRouter, "", OpenRouterDecisionsURL},
		{BackendOpenRouter, "https://openrouter.ai/api/v1", OpenRouterDecisionsURL},
	}
	for _, tc := range endpoints {
		if got := Endpoint(tc.backend, tc.base); got != tc.want {
			t.Errorf("Endpoint(%s, %q) = %q, want %q", tc.backend, tc.base, got, tc.want)
		}
	}
}
