package rerank

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDoCoherePassthrough(t *testing.T) {
	const reply = `{"id":"r1","results":[{"index":0,"relevance_score":0.9,"document":{"text":"a"}}],"meta":{"api_version":{"version":"2"}}}`
	var gotPath, gotAuth string
	var gotBody map[string]any
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		_, _ = w.Write([]byte(reply))
	}))
	defer stub.Close()

	res, err := Do(context.Background(), Spec{
		ProviderID: "cohere",
		BaseURL:    stub.URL + "/v2/rerank",
		AuthHeader: "bearer",
		Format:     "cohere",
	}, "key", []byte(`{"model":"rerank-v3.5","query":"q","documents":["a","b"]}`))
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	if gotPath != "/v2/rerank" || gotAuth != "Bearer key" {
		t.Errorf("path/auth = %q %q", gotPath, gotAuth)
	}
	if gotBody["top_n"] != float64(2) || gotBody["return_documents"] != true {
		t.Errorf("defaults not applied: %v", gotBody)
	}
	if string(res.Body) != reply {
		t.Errorf("cohere reply not relayed verbatim: %s", res.Body)
	}
}

func TestDoNVIDIAMapsBothDirections(t *testing.T) {
	var gotBody map[string]any
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		_, _ = w.Write([]byte(`{"id":"n1","rankings":[{"index":1,"logit":0.8,"text":"b"},{"index":0,"logit":0.2,"text":"a"}]}`))
	}))
	defer stub.Close()

	res, err := Do(context.Background(), Spec{
		ProviderID: "nvidia",
		BaseURL:    stub.URL + "/v1/ranking",
		AuthHeader: "bearer",
		Format:     "nvidia",
	}, "key", []byte(`{"model":"nv-rerank","query":"q","documents":["a","b"]}`))
	if err != nil {
		t.Fatalf("Do: %v", err)
	}

	query, _ := gotBody["query"].(map[string]any)
	if query["text"] != "q" {
		t.Errorf("nvidia query = %v", gotBody["query"])
	}
	passages, _ := gotBody["passages"].([]any)
	if len(passages) != 2 {
		t.Errorf("nvidia passages = %v", gotBody["passages"])
	}
	if _, exists := gotBody["documents"]; exists {
		t.Errorf("nvidia must not receive documents: %v", gotBody)
	}

	var parsed struct {
		Results []struct {
			Index          int     `json:"index"`
			RelevanceScore float64 `json:"relevance_score"`
			Document       struct {
				Text string `json:"text"`
			} `json:"document"`
		} `json:"results"`
	}
	if err := json.Unmarshal(res.Body, &parsed); err != nil {
		t.Fatalf("normalized: %v", err)
	}
	if len(parsed.Results) != 2 || parsed.Results[0].Index != 1 || parsed.Results[0].RelevanceScore != 0.8 {
		t.Fatalf("normalized results = %s", res.Body)
	}
	if parsed.Results[0].Document.Text != "b" {
		t.Errorf("document text = %q", parsed.Results[0].Document.Text)
	}
}

func TestDoVoyageFiltersEmptyAndRemapsIndices(t *testing.T) {
	var gotBody map[string]any
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		_, _ = w.Write([]byte(`{"data":[{"index":1,"relevance_score":0.9},{"index":0,"relevance_score":0.2}],"usage":{"total_tokens":4}}`))
	}))
	defer stub.Close()

	res, err := Do(context.Background(), Spec{
		ProviderID: "voyage-ai",
		BaseURL:    stub.URL + "/v1/rerank",
		AuthHeader: "bearer",
		Format:     "voyage",
	}, "key", []byte(`{"model":"rerank-2.5","query":"q","documents":["a","","c"],"top_n":2}`))
	if err != nil {
		t.Fatalf("Do: %v", err)
	}

	docs, _ := gotBody["documents"].([]any)
	if len(docs) != 2 || docs[1] != "c" {
		t.Errorf("voyage documents = %v (empty strings must be dropped)", gotBody["documents"])
	}
	if gotBody["top_k"] != float64(2) || gotBody["return_documents"] != false {
		t.Errorf("voyage body = %v", gotBody)
	}

	var parsed struct {
		Results []struct {
			Index          int     `json:"index"`
			RelevanceScore float64 `json:"relevance_score"`
			Document       struct {
				Text string `json:"text"`
			} `json:"document"`
		} `json:"results"`
	}
	if err := json.Unmarshal(res.Body, &parsed); err != nil {
		t.Fatalf("normalized: %v", err)
	}
	if len(parsed.Results) != 2 {
		t.Fatalf("normalized results = %s", res.Body)
	}
	if parsed.Results[0].Index != 2 || parsed.Results[0].Document.Text != "c" {
		t.Errorf("index remap failed: %+v", parsed.Results[0])
	}
}

func TestDoDeepInfraUsesModelPathAndScores(t *testing.T) {
	var gotPath string
	var gotBody map[string]any
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		_, _ = w.Write([]byte(`{"scores":[0.5,0.9]}`))
	}))
	defer stub.Close()

	res, err := Do(context.Background(), Spec{
		ProviderID: "deepinfra",
		BaseURL:    stub.URL + "/v1/inference",
		AuthHeader: "bearer",
		Format:     "deepinfra",
	}, "key", []byte(`{"model":"BAAI/bge-reranker","query":"q","documents":["a","b"],"return_documents":false}`))
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	if gotPath != "/v1/inference/BAAI/bge-reranker" {
		t.Errorf("path = %q", gotPath)
	}
	if queries, _ := gotBody["queries"].([]any); len(queries) != 1 || queries[0] != "q" {
		t.Errorf("deepinfra queries = %v", gotBody["queries"])
	}

	var parsed struct {
		Results []struct {
			Index          int     `json:"index"`
			RelevanceScore float64 `json:"relevance_score"`
			Document       any     `json:"document"`
		} `json:"results"`
	}
	if err := json.Unmarshal(res.Body, &parsed); err != nil {
		t.Fatalf("normalized: %v", err)
	}
	if len(parsed.Results) != 2 || parsed.Results[0].Index != 1 {
		t.Fatalf("normalized results = %s", res.Body)
	}
	if parsed.Results[0].Document != nil {
		t.Errorf("return_documents=false must omit documents: %s", res.Body)
	}
}

func TestDoRelaysUpstreamError(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"bad model"}`))
	}))
	defer stub.Close()

	res, err := Do(context.Background(), Spec{
		ProviderID: "cohere",
		BaseURL:    stub.URL,
		AuthHeader: "bearer",
		Format:     "cohere",
	}, "key", []byte(`{"model":"m","query":"q","documents":["a"]}`))
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	if res.StatusCode != http.StatusBadRequest || !strings.Contains(string(res.Body), "bad model") {
		t.Errorf("error relay = %d %s", res.StatusCode, res.Body)
	}
}

func TestParseValidatesRequiredFields(t *testing.T) {
	if _, _, err := Parse([]byte(`{"model":"m"}`)); err == nil {
		t.Error("expected query/documents validation error")
	}
	if _, _, err := Parse([]byte(`{"query":"q","documents":["a"]}`)); err == nil {
		t.Error("expected model validation error")
	}
}
