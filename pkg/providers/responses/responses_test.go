package responses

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

func TestChatCompletionTranslatesResponsesAPI(t *testing.T) {
	var gotPath string
	var gotBody map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"resp_1","model":"gpt-test","status":"completed",
			"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]}],
			"usage":{"input_tokens":7,"output_tokens":3,"total_tokens":10}
		}`))
	}))
	defer srv.Close()

	p := NewProvider("openai", srv.URL, []string{"secret"}, nil, "bearer")
	body, stream, status, err := p.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model: "gpt-test",
		Messages: []providers.ChatMessage{
			{Role: "system", Content: "be brief"},
			{Role: "user", Content: "hi"},
		},
	})
	if err != nil || stream || status != http.StatusOK {
		t.Fatalf("err=%v stream=%v status=%d", err, stream, status)
	}
	defer body.Close()
	if gotPath != "/responses" {
		t.Errorf("path = %q", gotPath)
	}
	if gotBody["instructions"] != "be brief" {
		t.Errorf("system prompt not mapped to instructions: %v", gotBody["instructions"])
	}
	raw, _ := io.ReadAll(body)
	var out struct {
		Object  string `json:"object"`
		Choices []struct {
			Message      struct{ Content string }
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode: %v (%s)", err, raw)
	}
	if out.Object != "chat.completion" || out.Choices[0].Message.Content != "hello" {
		t.Fatalf("unexpected translation: %s", raw)
	}
	if out.Usage.PromptTokens != 7 || out.Usage.CompletionTokens != 3 {
		t.Errorf("usage not mapped: %+v", out.Usage)
	}
}

func TestStreamTranslatesResponsesEvents(t *testing.T) {
	sse := strings.Join([]string{
		`event: response.created`,
		`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-test","output":[]}}`,
		``,
		`event: response.output_text.delta`,
		`data: {"type":"response.output_text.delta","delta":"Hel"}`,
		``,
		`event: response.output_text.delta`,
		`data: {"type":"response.output_text.delta","delta":"lo"}`,
		``,
		`event: response.completed`,
		`data: {"type":"response.completed","response":{"id":"resp_1","model":"gpt-test","output":[]}}`,
		``,
	}, "\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sse)
	}))
	defer srv.Close()

	p := NewProvider("openai", srv.URL, []string{"k"}, nil, "bearer")
	body, stream, _, err := p.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model: "gpt-test", Stream: true,
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil || !stream {
		t.Fatalf("err=%v stream=%v", err, stream)
	}
	defer body.Close()
	raw, _ := io.ReadAll(body)
	out := string(raw)
	for _, want := range []string{`"content":"Hel"`, `"content":"lo"`, `"finish_reason":"stop"`, "data: [DONE]"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in stream:\n%s", want, out)
		}
	}
}

func TestResponsesErrorBodyIsRelayed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"bad key","code":"invalid_api_key"}}`))
	}))
	defer srv.Close()

	p := NewProvider("openai", srv.URL, []string{"bad"}, nil, "bearer")
	body, _, status, err := p.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model: "gpt-test", Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("transport error: %v", err)
	}
	defer body.Close()
	if status != http.StatusUnauthorized {
		t.Fatalf("status = %d", status)
	}
	raw, _ := io.ReadAll(body)
	if !strings.Contains(string(raw), "bad key") {
		t.Errorf("upstream body lost: %s", raw)
	}
}
