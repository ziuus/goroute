package anthropic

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

// An Anthropic-compatible gateway with a full endpoint (Kimi Code's
// .../v1/messages?beta=true) and a declared x-api-key scheme must keep the path
// and query intact and send only that header.
func TestFullEndpointKeepsQueryAndSingleAuthHeader(t *testing.T) {
	var gotPath, gotQuery, gotKey, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotKey = r.Header.Get("x-api-key")
		gotAuth = r.Header.Get("Authorization")
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_1","model":"k3","stop_reason":"end_turn","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer srv.Close()

	p := NewProviderWithAuth("kimi-coding", srv.URL+"/v1/messages?beta=true", []string{"kmc-token"}, nil, "x-api-key")
	body, _, status, err := p.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:    "k3",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil || status != http.StatusOK {
		t.Fatalf("err=%v status=%d", err, status)
	}
	body.Close()
	if gotPath != "/v1/messages" || gotQuery != "beta=true" {
		t.Errorf("endpoint = %q?%q, want the registry's full path and query", gotPath, gotQuery)
	}
	if gotKey != "kmc-token" {
		t.Errorf("x-api-key = %q", gotKey)
	}
	if gotAuth != "" {
		t.Errorf("x-api-key provider must not also send Authorization, got %q", gotAuth)
	}
}

func TestChatCompletionTranslatesRequestAndResponse(t *testing.T) {
	var gotPath, gotKey, gotVersion string
	var gotBody map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotKey = r.Header.Get("x-api-key")
		gotVersion = r.Header.Get("anthropic-version")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"msg_1","model":"claude-test","stop_reason":"end_turn",
			"content":[{"type":"text","text":"hello"}],
			"usage":{"input_tokens":11,"output_tokens":5}
		}`))
	}))
	defer srv.Close()

	p := NewProvider("anthropic", srv.URL, []string{"secret"}, nil)
	body, stream, status, err := p.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model: "claude-test",
		Messages: []providers.ChatMessage{
			{Role: "system", Content: "be terse"},
			{Role: "user", Content: "hi"},
		},
	})
	if err != nil {
		t.Fatalf("chat completion: %v", err)
	}
	defer body.Close()
	if stream || status != http.StatusOK {
		t.Fatalf("stream=%v status=%d", stream, status)
	}
	if gotPath != "/messages" {
		t.Errorf("path = %q, want /messages", gotPath)
	}
	if gotKey != "secret" || gotVersion == "" {
		t.Errorf("missing anthropic auth headers: key=%q version=%q", gotKey, gotVersion)
	}
	if gotBody["system"] != "be terse" {
		t.Errorf("system prompt not extracted: %v", gotBody["system"])
	}
	if gotBody["max_tokens"] != float64(4096) {
		t.Errorf("default max_tokens = %v", gotBody["max_tokens"])
	}

	raw, _ := io.ReadAll(body)
	var out struct {
		Object  string `json:"object"`
		Choices []struct {
			Message      struct{ Role, Content string }
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode translated response: %v (%s)", err, raw)
	}
	if out.Object != "chat.completion" || len(out.Choices) != 1 {
		t.Fatalf("unexpected translated response: %s", raw)
	}
	if out.Choices[0].Message.Role != "assistant" || out.Choices[0].Message.Content != "hello" {
		t.Errorf("unexpected message: %+v", out.Choices[0].Message)
	}
	if out.Choices[0].FinishReason != "stop" {
		t.Errorf("finish_reason = %q", out.Choices[0].FinishReason)
	}
	if out.Usage.PromptTokens != 11 || out.Usage.CompletionTokens != 5 {
		t.Errorf("usage not mapped: %+v", out.Usage)
	}
}

func TestChatCompletionTranslatesStream(t *testing.T) {
	sse := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_1","model":"claude-test","usage":{"input_tokens":3,"output_tokens":0}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hel"}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"lo"}}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sse)
	}))
	defer srv.Close()

	p := NewProvider("anthropic", srv.URL, []string{"secret"}, nil)
	body, stream, status, err := p.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:    "claude-test",
		Stream:   true,
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("stream completion: %v", err)
	}
	defer body.Close()
	if !stream || status != http.StatusOK {
		t.Fatalf("stream=%v status=%d", stream, status)
	}
	raw, _ := io.ReadAll(body)
	out := string(raw)
	for _, want := range []string{`"role":"assistant"`, `"content":"Hel"`, `"content":"lo"`, `"finish_reason":"stop"`, "data: [DONE]"} {
		if !strings.Contains(out, want) {
			t.Errorf("stream missing %q in:\n%s", want, out)
		}
	}
}

func TestChatCompletionPassesUpstreamErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"type":"authentication_error","message":"bad key"}}`))
	}))
	defer srv.Close()

	p := NewProvider("anthropic", srv.URL, []string{"bad"}, nil)
	_, _, status, err := p.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:    "claude-test",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("unexpected transport error: %v", err)
	}
	if status != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", status)
	}
}
