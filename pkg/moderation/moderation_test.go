package moderation

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDoCallsProviderAndReturnsVerdictVerbatim(t *testing.T) {
	const verdict = `{"id":"modr-stub","model":"omni-moderation-latest","results":[{"flagged":true,"categories":{"violence":true},"category_scores":{"violence":0.93}}]}`

	var gotPath, gotAuth string
	var gotBody map[string]any
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(verdict))
	}))
	defer stub.Close()

	res, err := Do(context.Background(), Spec{
		ProviderID: "openai",
		BaseURL:    stub.URL + "/v1/moderations",
		AuthHeader: "bearer",
		Format:     "openai",
	}, "sk-test", "omni-moderation-latest", json.RawMessage(`"some text"`))
	if err != nil {
		t.Fatalf("Do: %v", err)
	}

	if gotPath != "/v1/moderations" {
		t.Errorf("path = %q, want /v1/moderations", gotPath)
	}
	if gotAuth != "Bearer sk-test" {
		t.Errorf("authorization = %q, want Bearer sk-test", gotAuth)
	}
	if gotBody["model"] != "omni-moderation-latest" || gotBody["input"] != "some text" {
		t.Errorf("upstream body = %v", gotBody)
	}
	if res.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", res.StatusCode)
	}
	if string(res.Body) != verdict {
		t.Errorf("verdict was not relayed verbatim:\n got %s\nwant %s", res.Body, verdict)
	}
}

func TestDoRelaysUpstreamError(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid api key"}}`))
	}))
	defer stub.Close()

	res, err := Do(context.Background(), Spec{
		ProviderID: "mistral",
		BaseURL:    stub.URL,
		AuthHeader: "bearer",
		Format:     "openai",
	}, "bad", "mistral-moderation-latest", json.RawMessage(`["x"]`))
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	if res.StatusCode != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", res.StatusCode)
	}
	if string(res.Body) != `{"error":{"message":"invalid api key"}}` {
		t.Errorf("error body was not relayed: %s", res.Body)
	}
}

func TestDoRejectsUnsupportedProtocol(t *testing.T) {
	_, err := Do(context.Background(), Spec{
		ProviderID: "x",
		BaseURL:    "http://127.0.0.1:1/moderations",
		AuthHeader: "bearer",
		Format:     "grpc",
	}, "key", "m", json.RawMessage(`"x"`))
	if err == nil {
		t.Fatal("expected an error for an unimplemented moderation protocol")
	}
}
