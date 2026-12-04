package gitlab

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

func TestChatCompletionUsesCodeSuggestionsContract(t *testing.T) {
	var gotPath, gotAuth string
	var gotBody map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"text":"hello from gitlab"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`)
	}))
	defer srv.Close()

	p := NewProvider("gitlab", srv.URL, []string{"pat"}, nil)
	body, stream, status, err := p.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model: "claude-sonnet-4-6",
		Messages: []providers.ChatMessage{
			{Role: "system", Content: "be terse"},
			{Role: "user", Content: "say hi"},
		},
	})
	if err != nil || status != http.StatusOK {
		t.Fatalf("ChatCompletion err=%v status=%d", err, status)
	}
	if stream {
		t.Error("GitLab Code Suggestions response should be emitted as a non-stream completion")
	}
	if gotPath != "/api/v4/code_suggestions/completions" {
		t.Errorf("path = %q", gotPath)
	}
	if gotAuth != "Bearer pat" {
		t.Errorf("Authorization = %q", gotAuth)
	}
	if gotBody["intent"] != "generation" || gotBody["generation_type"] != "small_file" {
		t.Errorf("unexpected GitLab body: %+v", gotBody)
	}
	current, _ := gotBody["current_file"].(map[string]interface{})
	if !strings.Contains(current["content_above_cursor"].(string), "say hi") ||
		!strings.Contains(current["content_above_cursor"].(string), "be terse") {
		t.Errorf("prompt did not flatten messages: %+v", current)
	}

	raw, _ := io.ReadAll(body)
	body.Close()
	var out struct {
		Object  string `json:"object"`
		Choices []struct {
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage map[string]int `json:"usage"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode adapter response: %v (%s)", err, raw)
	}
	if out.Object != "chat.completion" || len(out.Choices) != 1 ||
		out.Choices[0].Message.Content != "hello from gitlab" ||
		out.Choices[0].Message.Role != "assistant" {
		t.Errorf("unexpected OpenAI-shaped response: %+v", out)
	}
	if out.Usage["total_tokens"] != 7 {
		t.Errorf("usage not carried over: %+v", out.Usage)
	}
}

func TestChatCompletionStreamsOpenAIChunks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"text":"streamed"}]}`)
	}))
	defer srv.Close()

	p := NewProvider("gitlab", srv.URL, nil, nil)
	body, stream, status, err := p.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:    "claude-sonnet-4-6",
		Stream:   true,
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil || status != http.StatusOK {
		t.Fatalf("err=%v status=%d", err, status)
	}
	if !stream {
		t.Fatal("expected a synthesized SSE stream")
	}
	raw, _ := io.ReadAll(body)
	body.Close()
	text := string(raw)
	if !strings.Contains(text, `"content":"streamed"`) || !strings.Contains(text, "data: [DONE]") {
		t.Errorf("unexpected SSE body: %s", text)
	}
}

func TestUpstreamErrorStatusIsPreserved(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":"bad token"}`)
	}))
	defer srv.Close()

	p := NewProvider("gitlab", srv.URL, []string{"bad"}, nil)
	body, _, status, err := p.ChatCompletion(context.Background(), &providers.ChatRequest{
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("unexpected transport error: %v", err)
	}
	if status != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", status)
	}
	if body != nil {
		body.Close()
	}
}

func TestCompletionsURL(t *testing.T) {
	cases := map[string]string{
		"":                                  "https://gitlab.com/api/v4/code_suggestions/completions",
		"https://gitlab.example.com":        "https://gitlab.example.com/api/v4/code_suggestions/completions",
		"https://gitlab.example.com/api/v4": "https://gitlab.example.com/api/v4/code_suggestions/completions",
		"https://gitlab.com/api/v4/code_suggestions": "https://gitlab.com/api/v4/code_suggestions/completions",
	}
	for in, want := range cases {
		if got := completionsURL(in); got != want {
			t.Errorf("completionsURL(%q) = %q, want %q", in, got, want)
		}
	}
}
