// Package webcookie implements the browser-session (web-cookie) provider
// family. OmniRoute reaches these providers through their private web APIs
// using a session cookie or bearer token captured from the browser. This
// adapter speaks that wire path generically: it posts the requested messages
// to the registry-declared endpoint with the user's credential, forwards the
// upstream status/body verbatim on failure, and normalizes JSON or SSE chat
// output into OpenAI-shaped responses.
package webcookie

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
)

const browserUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/139.0.0.0 Safari/537.36"

type Provider struct {
	id          string
	baseURL     string
	apiKeys     []string
	accountKeys map[string]string
	strategy    string
	headers     map[string]string
	authHeader  string
	counter     uint64
	client      *http.Client
	mu          sync.RWMutex
}

func NewProvider(id, baseURL string, apiKeys []string, headers map[string]string, authHeader string) *Provider {
	baseURL = strings.TrimSuffix(baseURL, "/")
	if headers == nil {
		headers = make(map[string]string)
	}
	return &Provider{
		id:          id,
		baseURL:     baseURL,
		apiKeys:     apiKeys,
		accountKeys: make(map[string]string),
		headers:     headers,
		authHeader:  strings.ToLower(strings.TrimSpace(authHeader)),
		client: &http.Client{
			Transport: &http.Transport{
				ResponseHeaderTimeout: 300 * time.Second,
				IdleConnTimeout:       120 * time.Second,
			},
			Timeout: 0,
		},
	}
}

func (p *Provider) ID() string      { return p.id }
func (p *Provider) Type() string    { return "web-cookie" }
func (p *Provider) IsHealthy() bool { return true }

func (p *Provider) SetStrategy(s string) {
	p.mu.Lock()
	p.strategy = s
	p.mu.Unlock()
}

func (p *Provider) SetAccountKey(accID, apiKey string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.accountKeys == nil {
		p.accountKeys = make(map[string]string)
	}
	p.accountKeys[accID] = apiKey
}

func (p *Provider) nextKey() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.apiKeys) == 0 {
		return ""
	}
	key := p.apiKeys[p.counter%uint64(len(p.apiKeys))]
	p.counter++
	return key
}

func (p *Provider) setHeaders(req *http.Request, credential string) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream, application/json")
	req.Header.Set("User-Agent", browserUA)
	if u, err := url.Parse(p.baseURL); err == nil {
		req.Header.Set("Origin", u.Scheme+"://"+u.Host)
		req.Header.Set("Referer", u.Scheme+"://"+u.Host+"/")
	}
	if credential != "" {
		switch p.authHeader {
		case "cookie":
			if strings.Contains(credential, "=") {
				req.Header.Set("Cookie", credential)
			} else {
				req.Header.Set("Cookie", "session="+credential)
			}
		case "bearer", "authorization":
			req.Header.Set("Authorization", "Bearer "+credential)
		case "none", "":
			// no credential
		default:
			req.Header.Set(p.authHeader, credential)
		}
	}
	for k, v := range p.headers {
		req.Header.Set(k, v)
	}
}

// buildChatBody produces a body that satisfies the common private-web-chat
// shapes. Extra fields are ignored by the endpoints that do not need them.
func buildChatBody(req *providers.ChatRequest) map[string]interface{} {
	body := map[string]interface{}{
		"model":    req.Model,
		"messages": req.Messages,
		"stream":   req.Stream,
	}
	if prompt := lastUserText(req.Messages); prompt != "" {
		body["input"] = prompt
		body["prompt"] = prompt
		body["message"] = prompt
	}
	if req.MaxTokens != nil {
		body["max_tokens"] = *req.MaxTokens
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	return body
}

func lastUserText(messages []providers.ChatMessage) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != "user" {
			continue
		}
		switch v := messages[i].Content.(type) {
		case string:
			return v
		case []interface{}:
			var b strings.Builder
			for _, raw := range v {
				if part, ok := raw.(map[string]interface{}); ok {
					if text, ok := part["text"].(string); ok {
						b.WriteString(text)
					}
				}
			}
			return b.String()
		}
	}
	return ""
}

// extractText pulls assistant text out of the common JSON response shapes.
func extractText(raw []byte) string {
	var data interface{}
	if err := json.Unmarshal(raw, &data); err != nil {
		return ""
	}
	return findText(data, 0)
}

func findText(node interface{}, depth int) string {
	if depth > 6 {
		return ""
	}
	switch v := node.(type) {
	case string:
		return v
	case []interface{}:
		for _, item := range v {
			if s := findText(item, depth+1); s != "" {
				return s
			}
		}
	case map[string]interface{}:
		// Prefer well-known response containers in order.
		for _, key := range []string{"choices", "message", "delta", "content", "text", "response", "data", "output"} {
			if child, ok := v[key]; ok {
				if s := findText(child, depth+1); s != "" {
					return s
				}
			}
		}
		// content arrays: [{type:"text", text:"..."}]
		if parts, ok := v["parts"].([]interface{}); ok {
			var b strings.Builder
			for _, part := range parts {
				b.WriteString(findText(part, depth+1))
			}
			if b.Len() > 0 {
				return b.String()
			}
		}
	}
	return ""
}

func (p *Provider) ChatCompletion(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	payload, err := json.Marshal(buildChatBody(req))
	if err != nil {
		return nil, false, 0, fmt.Errorf("marshal web request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL, bytes.NewReader(payload))
	if err != nil {
		return nil, false, 0, fmt.Errorf("create web request: %w", err)
	}
	p.setHeaders(httpReq, p.nextKey())

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, false, http.StatusBadGateway, fmt.Errorf("web provider call failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		return io.NopCloser(bytes.NewReader(body)), false, resp.StatusCode, nil
	}

	contentType := resp.Header.Get("Content-Type")
	if req.Stream && strings.Contains(contentType, "text/event-stream") {
		pr, pw := io.Pipe()
		go streamSSE(resp.Body, pw, req.Model)
		return pr, true, http.StatusOK, nil
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	resp.Body.Close()
	if err != nil {
		return nil, false, http.StatusBadGateway, err
	}
	text := extractText(raw)
	if text == "" {
		// Unknown shape: hand the upstream body back untouched so callers can
		// see exactly what the provider said instead of a fabricated answer.
		return io.NopCloser(bytes.NewReader(raw)), false, http.StatusOK, nil
	}
	out, _ := json.Marshal(map[string]interface{}{
		"id":      "chatcmpl-" + p.id,
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   req.Model,
		"choices": []map[string]interface{}{{
			"index":         0,
			"message":       map[string]interface{}{"role": "assistant", "content": text},
			"finish_reason": "stop",
		}},
	})
	return io.NopCloser(bytes.NewReader(out)), false, http.StatusOK, nil
}

func streamSSE(body io.ReadCloser, pw *io.PipeWriter, model string) {
	defer body.Close()
	defer pw.Close()

	write := func(delta string) bool {
		if delta == "" {
			return true
		}
		data, err := json.Marshal(map[string]interface{}{
			"id": "chatcmpl-web", "object": "chat.completion.chunk",
			"created": time.Now().Unix(), "model": model,
			"choices": []map[string]interface{}{{
				"index": 0, "delta": map[string]interface{}{"content": delta},
			}},
		})
		if err != nil {
			return false
		}
		_, err = fmt.Fprintf(pw, "data: %s\n\n", data)
		return err == nil
	}

	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "event:") || strings.HasPrefix(line, "id:") {
			continue
		}
		data, ok := strings.CutPrefix(line, "data:")
		if !ok {
			data = line
		}
		data = strings.TrimSpace(data)
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			break
		}
		if !write(extractText([]byte(data))) {
			return
		}
	}
	_, _ = io.WriteString(pw, "data: [DONE]\n\n")
}

func (p *Provider) Models(ctx context.Context) ([]providers.ModelInfo, error) {
	// Web endpoints do not expose a model list; the catalog owns it.
	return nil, fmt.Errorf("web provider %s does not expose a models endpoint", p.id)
}

func (p *Provider) Embeddings(context.Context, *providers.EmbeddingRequest) (*providers.EmbeddingResponse, error) {
	return nil, fmt.Errorf("web provider %s does not expose embeddings", p.id)
}
