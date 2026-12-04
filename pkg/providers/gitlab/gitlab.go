// Package gitlab implements GitLab's Code Suggestions wire protocol, which is a
// single-prompt completion API rather than an OpenAI chat surface. OmniRoute
// flattens the OpenAI message array into GitLab's small_file generation body and
// posts it to <root>/api/v4/code_suggestions/completions; this adapter mirrors
// that contract and converts the response back to OpenAI's chat shape.
package gitlab

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
)

type Provider struct {
	id          string
	baseURL     string
	keys        []string
	accountKeys map[string]string
	headers     map[string]string
	client      *http.Client
	mu          sync.Mutex
	counter     uint64
}

func NewProvider(id, baseURL string, keys []string, headers map[string]string) *Provider {
	if headers == nil {
		headers = map[string]string{}
	}
	return &Provider{
		id:          id,
		baseURL:     completionsURL(baseURL),
		keys:        keys,
		accountKeys: make(map[string]string),
		headers:     headers,
		client: &http.Client{
			Transport: &http.Transport{ResponseHeaderTimeout: 300 * time.Second},
			Timeout:   0,
		},
	}
}

func (p *Provider) ID() string      { return p.id }
func (p *Provider) Type() string    { return "gitlab" }
func (p *Provider) IsHealthy() bool { return true }

// SetAccountKey records a per-connection token so account-scoped calls can use
// it; the rotation list stays the source of truth for plain ChatCompletion.
func (p *Provider) SetAccountKey(accID, apiKey string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.accountKeys[accID] = apiKey
}

func (p *Provider) nextKey() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.keys) == 0 {
		return ""
	}
	key := p.keys[p.counter%uint64(len(p.keys))]
	p.counter++
	return key
}

// completionsURL accepts either a GitLab root (gitlab.com, a self-hosted
// instance, or an already-suffixed API path) and returns the Code Suggestions
// completions endpoint.
func completionsURL(base string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	switch {
	case base == "":
		return "https://gitlab.com/api/v4/code_suggestions/completions"
	case strings.HasSuffix(base, "/code_suggestions/completions"):
		return base
	case strings.HasSuffix(base, "/code_suggestions"):
		return base + "/completions"
	case strings.HasSuffix(base, "/api/v4"):
		return base + "/code_suggestions/completions"
	default:
		return base + "/api/v4/code_suggestions/completions"
	}
}

func (p *Provider) ChatCompletion(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	prompt := buildPrompt(req.Messages)
	payload, err := json.Marshal(map[string]interface{}{
		"current_file": map[string]interface{}{
			"file_name":            "snippet.txt",
			"content_above_cursor": prompt,
			"content_below_cursor": "",
		},
		"intent":           "generation",
		"generation_type":  "small_file",
		"stream":           false,
		"user_instruction": prompt,
	})
	if err != nil {
		return nil, false, 0, fmt.Errorf("marshal request: %w", err)
	}

	key := p.nextKey()
	httpReq, err := http.NewRequestWithContext(ctx, "POST", p.baseURL, bytes.NewReader(payload))
	if err != nil {
		return nil, false, 0, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	if key != "" {
		httpReq.Header.Set("Authorization", "Bearer "+key)
	}
	for k, v := range p.headers {
		httpReq.Header.Set(k, v)
	}

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, false, http.StatusBadGateway, fmt.Errorf("upstream call failed: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.Body, false, resp.StatusCode, nil
	}

	var upstream struct {
		Choices []struct {
			Text    string `json:"text"`
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Model string `json:"model"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
		} `json:"usage"`
	}
	raw, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if readErr != nil {
		return nil, false, http.StatusBadGateway, fmt.Errorf("read upstream response: %w", readErr)
	}
	if err := json.Unmarshal(raw, &upstream); err != nil {
		return nil, false, http.StatusBadGateway, fmt.Errorf("decode GitLab response: %w", err)
	}

	text := ""
	if len(upstream.Choices) > 0 {
		text = upstream.Choices[0].Text
		if text == "" {
			text = upstream.Choices[0].Message.Content
		}
	}
	model := req.Model
	if upstream.Model != "" {
		model = upstream.Model
	}

	if req.Stream {
		var b strings.Builder
		chunk := map[string]interface{}{
			"id":      "chatcmpl-gitlab",
			"object":  "chat.completion.chunk",
			"created": time.Now().Unix(),
			"model":   model,
			"choices": []map[string]interface{}{{
				"index":         0,
				"delta":         map[string]string{"role": "assistant", "content": text},
				"finish_reason": nil,
			}},
		}
		encoded, _ := json.Marshal(chunk)
		b.WriteString("data: ")
		b.Write(encoded)
		b.WriteString("\n\ndata: ")
		final, _ := json.Marshal(map[string]interface{}{
			"id":      "chatcmpl-gitlab",
			"object":  "chat.completion.chunk",
			"created": time.Now().Unix(),
			"model":   model,
			"choices": []map[string]interface{}{{
				"index":         0,
				"delta":         map[string]string{},
				"finish_reason": "stop",
			}},
		})
		b.Write(final)
		b.WriteString("\n\ndata: [DONE]\n\n")
		return io.NopCloser(strings.NewReader(b.String())), true, http.StatusOK, nil
	}

	out := map[string]interface{}{
		"id":      "chatcmpl-gitlab",
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []map[string]interface{}{{
			"index":         0,
			"message":       map[string]string{"role": "assistant", "content": text},
			"finish_reason": "stop",
		}},
		"usage": map[string]int{
			"prompt_tokens":     upstream.Usage.PromptTokens,
			"completion_tokens": upstream.Usage.CompletionTokens,
			"total_tokens":      upstream.Usage.TotalTokens,
		},
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return nil, false, http.StatusBadGateway, err
	}
	return io.NopCloser(bytes.NewReader(encoded)), false, http.StatusOK, nil
}

func (p *Provider) Models(ctx context.Context) ([]providers.ModelInfo, error) {
	return nil, nil
}

func (p *Provider) Embeddings(ctx context.Context, req *providers.EmbeddingRequest) (*providers.EmbeddingResponse, error) {
	return nil, fmt.Errorf("gitlab Code Suggestions does not serve embeddings")
}

// buildPrompt flattens OpenAI messages the way OmniRoute's GitLab executor does:
// system instructions plus the latest user turn for simple conversations, and a
// bounded labelled transcript when a tool exchange is present.
func buildPrompt(messages []providers.ChatMessage) string {
	if len(messages) == 0 {
		return ""
	}
	hasTool := false
	for _, m := range messages {
		if m.Role == "tool" || (m.Role == "assistant" && len(m.ToolCalls) > 0) {
			hasTool = true
			break
		}
	}
	if !hasTool {
		var system, user []string
		for _, m := range messages {
			text := contentText(m.Content)
			if text == "" {
				continue
			}
			switch m.Role {
			case "system", "developer":
				system = append(system, text)
			case "user":
				user = append(user, text)
			}
		}
		latest := ""
		if len(user) > 0 {
			latest = user[len(user)-1]
		}
		if len(system) == 0 {
			return latest
		}
		return strings.TrimSpace("System instructions:\n" + strings.Join(system, "\n\n") + "\n\n" + latest)
	}

	var system, convo []string
	for _, m := range messages {
		text := contentText(m.Content)
		switch m.Role {
		case "system", "developer":
			if text != "" {
				system = append(system, text)
			}
		case "user":
			if text != "" {
				convo = append(convo, "User: "+text)
			}
		case "assistant":
			line := text
			for _, tc := range m.ToolCalls {
				if rec, ok := tc.(map[string]interface{}); ok {
					fn, _ := rec["function"].(map[string]interface{})
					name, _ := fn["name"].(string)
					args, _ := fn["arguments"].(string)
					id, _ := rec["id"].(string)
					line += fmt.Sprintf("\nCalled tool %s [%s] with arguments: %s", name, id, args)
				}
			}
			if line != "" {
				convo = append(convo, "Assistant: "+line)
			}
		case "tool":
			convo = append(convo, fmt.Sprintf("Tool result (%s) for %s: %s", m.Name, m.ToolCallID, text))
		}
	}
	header := ""
	if len(system) > 0 {
		header = "System instructions:\n" + strings.Join(system, "\n\n") + "\n\n"
	}
	return strings.TrimSpace(header + strings.Join(convo, "\n\n") +
		"\n\nContinue the response using the tool result above; do not repeat the tool call.")
}

func contentText(content interface{}) string {
	switch v := content.(type) {
	case nil:
		return ""
	case string:
		return v
	case []interface{}:
		var parts []string
		for _, item := range v {
			rec, ok := item.(map[string]interface{})
			if !ok {
				continue
			}
			if text, ok := rec["text"].(string); ok && text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	case []map[string]interface{}:
		var parts []string
		for _, rec := range v {
			if text, ok := rec["text"].(string); ok && text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	default:
		encoded, err := json.Marshal(v)
		if err != nil {
			return ""
		}
		return string(encoded)
	}
}
