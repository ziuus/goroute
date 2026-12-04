// Package anthropic implements an upstream adapter for the Anthropic Messages
// API. It accepts the gateway's OpenAI-shaped ChatRequest and returns an
// OpenAI-shaped response (including streamed SSE), so Anthropic-format
// providers can be routed like any other provider.
package anthropic

import (
	"bufio"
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

const anthropicVersion = "2023-06-01"

type Provider struct {
	id          string
	baseURL     string
	apiKeys     []string
	accountKeys map[string]string
	strategy    string
	counter     uint64
	headers     map[string]string
	authHeader  string
	client      *http.Client
	mu          sync.RWMutex
}

// NewProvider builds an adapter for the Anthropic Messages API. It sends the
// key as both x-api-key and a bearer token, which covers the native API and the
// gateways that accept only one of the two.
func NewProvider(id, baseURL string, apiKeys []string, headers map[string]string) *Provider {
	return NewProviderWithAuth(id, baseURL, apiKeys, headers, "")
}

// NewProviderWithAuth lets a registry row declare the single header its
// Anthropic-compatible gateway authenticates with (x-api-key for Kimi Code,
// Bearer for gateways that reject x-api-key). An empty authHeader keeps the
// dual-header default.
func NewProviderWithAuth(id, baseURL string, apiKeys []string, headers map[string]string, authHeader string) *Provider {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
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
func (p *Provider) Type() string    { return "anthropic" }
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
	k := p.apiKeys[p.counter%uint64(len(p.apiKeys))]
	p.counter++
	return k
}

func (p *Provider) setHeaders(req *http.Request, key string) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("anthropic-version", anthropicVersion)
	if key != "" {
		switch p.authHeader {
		case "x-api-key", "api-key":
			req.Header.Set("x-api-key", key)
		case "bearer", "authorization":
			req.Header.Set("Authorization", "Bearer "+key)
		default:
			req.Header.Set("x-api-key", key)
			// Some Anthropic-compatible gateways only accept bearer auth.
			req.Header.Set("Authorization", "Bearer "+key)
		}
	}
	for k, v := range p.headers {
		req.Header.Set(k, v)
	}
}

// ── Request translation ──────────────────────────────────────────────────

type message struct {
	Role    string                   `json:"role"`
	Content []map[string]interface{} `json:"content"`
}

type messagesRequest struct {
	Model         string                   `json:"model"`
	MaxTokens     int                      `json:"max_tokens"`
	System        string                   `json:"system,omitempty"`
	Messages      []message                `json:"messages"`
	Temperature   *float64                 `json:"temperature,omitempty"`
	TopP          *float64                 `json:"top_p,omitempty"`
	StopSequences []string                 `json:"stop_sequences,omitempty"`
	Tools         []map[string]interface{} `json:"tools,omitempty"`
	ToolChoice    map[string]interface{}   `json:"tool_choice,omitempty"`
	Stream        bool                     `json:"stream,omitempty"`
}

func contentBlocks(content interface{}) []map[string]interface{} {
	var blocks []map[string]interface{}
	switch v := content.(type) {
	case string:
		if v != "" {
			blocks = append(blocks, map[string]interface{}{"type": "text", "text": v})
		}
	case []interface{}:
		for _, raw := range v {
			part, ok := raw.(map[string]interface{})
			if !ok {
				continue
			}
			typ, _ := part["type"].(string)
			switch typ {
			case "text", "input_text":
				if text, ok := part["text"].(string); ok && text != "" {
					blocks = append(blocks, map[string]interface{}{"type": "text", "text": text})
				}
			case "image_url", "input_image":
				url := ""
				switch iu := part["image_url"].(type) {
				case string:
					url = iu
				case map[string]interface{}:
					url, _ = iu["url"].(string)
				}
				if url == "" {
					if s, ok := part["image_url"].(string); ok {
						url = s
					}
				}
				if url == "" {
					continue
				}
				if rest, ok := strings.CutPrefix(url, "data:"); ok {
					// data:<mime>;base64,<payload>
					meta, payload, found := strings.Cut(rest, ",")
					if !found {
						continue
					}
					mime := strings.TrimSuffix(strings.SplitN(meta, ";", 2)[0], ";base64")
					blocks = append(blocks, map[string]interface{}{
						"type": "image",
						"source": map[string]interface{}{
							"type": "base64", "media_type": mime, "data": payload,
						},
					})
				} else {
					blocks = append(blocks, map[string]interface{}{
						"type":   "image",
						"source": map[string]interface{}{"type": "url", "url": url},
					})
				}
			}
		}
	}
	return blocks
}

func appendMessage(msgs []message, role string, blocks []map[string]interface{}) []message {
	if len(blocks) == 0 {
		return msgs
	}
	if n := len(msgs); n > 0 && msgs[n-1].Role == role {
		msgs[n-1].Content = append(msgs[n-1].Content, blocks...)
		return msgs
	}
	return append(msgs, message{Role: role, Content: blocks})
}

func convertTools(tools []interface{}) []map[string]interface{} {
	var out []map[string]interface{}
	for _, raw := range tools {
		tool, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		fn, ok := tool["function"].(map[string]interface{})
		if !ok {
			// Already Anthropic-shaped.
			if name, _ := tool["name"].(string); name != "" {
				out = append(out, tool)
			}
			continue
		}
		name, _ := fn["name"].(string)
		if name == "" {
			continue
		}
		entry := map[string]interface{}{"name": name}
		if desc, ok := fn["description"].(string); ok && desc != "" {
			entry["description"] = desc
		}
		if params, ok := fn["parameters"]; ok {
			entry["input_schema"] = params
		} else {
			entry["input_schema"] = map[string]interface{}{"type": "object", "properties": map[string]interface{}{}}
		}
		out = append(out, entry)
	}
	return out
}

func convertToolChoice(choice interface{}) map[string]interface{} {
	switch v := choice.(type) {
	case string:
		switch v {
		case "auto":
			return map[string]interface{}{"type": "auto"}
		case "required", "any":
			return map[string]interface{}{"type": "any"}
		case "none":
			return nil
		}
	case map[string]interface{}:
		if fn, ok := v["function"].(map[string]interface{}); ok {
			if name, ok := fn["name"].(string); ok && name != "" {
				return map[string]interface{}{"type": "tool", "name": name}
			}
		}
	}
	return nil
}

func buildRequest(req *providers.ChatRequest) *messagesRequest {
	out := &messagesRequest{
		Model:       req.Model,
		Temperature: req.Temperature,
		TopP:        req.TopP,
		Stream:      req.Stream,
		Tools:       convertTools(req.Tools),
		ToolChoice:  convertToolChoice(req.ToolChoice),
	}
	if req.MaxTokens != nil && *req.MaxTokens > 0 {
		out.MaxTokens = *req.MaxTokens
	} else {
		out.MaxTokens = 4096
	}
	if stop, ok := req.Stop.(string); ok {
		out.StopSequences = []string{stop}
	} else if stops, ok := req.Stop.([]interface{}); ok {
		for _, s := range stops {
			if str, ok := s.(string); ok {
				out.StopSequences = append(out.StopSequences, str)
			}
		}
	}

	var systemParts []string
	for _, msg := range req.Messages {
		switch msg.Role {
		case "system", "developer":
			if text, ok := msg.Content.(string); ok {
				systemParts = append(systemParts, text)
			} else {
				for _, block := range contentBlocks(msg.Content) {
					if block["type"] == "text" {
						systemParts = append(systemParts, block["text"].(string))
					}
				}
			}
		case "tool":
			block := map[string]interface{}{
				"type":        "tool_result",
				"tool_use_id": msg.ToolCallID,
				"content":     fmt.Sprint(msg.Content),
			}
			out.Messages = appendMessage(out.Messages, "user", []map[string]interface{}{block})
		case "assistant":
			blocks := contentBlocks(msg.Content)
			for _, raw := range msg.ToolCalls {
				call, ok := raw.(map[string]interface{})
				if !ok {
					continue
				}
				fn, _ := call["function"].(map[string]interface{})
				name, _ := fn["name"].(string)
				if name == "" {
					continue
				}
				args := fn["arguments"]
				if str, ok := args.(string); ok {
					args = json.RawMessage(str)
				}
				var input interface{} = map[string]interface{}{}
				if raw, err := json.Marshal(args); err == nil {
					_ = json.Unmarshal(raw, &input)
				}
				blocks = append(blocks, map[string]interface{}{
					"type":  "tool_use",
					"id":    call["id"],
					"name":  name,
					"input": input,
				})
			}
			out.Messages = appendMessage(out.Messages, "assistant", blocks)
		default:
			out.Messages = appendMessage(out.Messages, "user", contentBlocks(msg.Content))
		}
	}
	out.System = strings.Join(systemParts, "\n\n")
	return out
}

// ── Response translation ─────────────────────────────────────────────────

type responseContent struct {
	Type  string          `json:"type"`
	Text  string          `json:"text"`
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

type messagesResponse struct {
	ID         string            `json:"id"`
	Model      string            `json:"model"`
	Content    []responseContent `json:"content"`
	StopReason string            `json:"stop_reason"`
	Usage      struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

func finishReason(stop string) string {
	switch stop {
	case "max_tokens":
		return "length"
	case "tool_use":
		return "tool_calls"
	default:
		return "stop"
	}
}

func toOpenAI(id, model string, resp *messagesResponse) map[string]interface{} {
	var text strings.Builder
	var toolCalls []map[string]interface{}
	for _, block := range resp.Content {
		switch block.Type {
		case "text":
			text.WriteString(block.Text)
		case "tool_use":
			args := string(block.Input)
			if args == "" {
				args = "{}"
			}
			toolCalls = append(toolCalls, map[string]interface{}{
				"id":   block.ID,
				"type": "function",
				"function": map[string]interface{}{
					"name": block.Name, "arguments": args,
				},
			})
		}
	}
	message := map[string]interface{}{"role": "assistant", "content": text.String()}
	if len(toolCalls) > 0 {
		message["tool_calls"] = toolCalls
	}
	return map[string]interface{}{
		"id":      resp.ID,
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []map[string]interface{}{{
			"index":         0,
			"message":       message,
			"finish_reason": finishReason(resp.StopReason),
		}},
		"usage": map[string]interface{}{
			"prompt_tokens":     resp.Usage.InputTokens,
			"completion_tokens": resp.Usage.OutputTokens,
			"total_tokens":      resp.Usage.InputTokens + resp.Usage.OutputTokens,
		},
	}
}

func (p *Provider) ChatCompletion(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	payload, err := json.Marshal(buildRequest(req))
	if err != nil {
		return nil, false, 0, fmt.Errorf("marshal anthropic request: %w", err)
	}

	key := p.nextKey()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.messagesURL(), bytes.NewReader(payload))
	if err != nil {
		return nil, false, 0, fmt.Errorf("create anthropic request: %w", err)
	}
	p.setHeaders(httpReq, key)

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, false, http.StatusBadGateway, fmt.Errorf("anthropic call failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		return io.NopCloser(bytes.NewReader(body)), false, resp.StatusCode, nil
	}

	if req.Stream && strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		pr, pw := io.Pipe()
		go translateStream(resp.Body, pw, req.Model)
		return pr, true, http.StatusOK, nil
	}

	var parsed messagesResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		resp.Body.Close()
		return nil, false, http.StatusBadGateway, fmt.Errorf("decode anthropic response: %w", err)
	}
	resp.Body.Close()
	if parsed.Error != nil {
		body, _ := json.Marshal(map[string]interface{}{
			"error": map[string]interface{}{"type": parsed.Error.Type, "message": parsed.Error.Message},
		})
		return io.NopCloser(bytes.NewReader(body)), false, http.StatusBadGateway, nil
	}
	model := parsed.Model
	if model == "" {
		model = req.Model
	}
	out, err := json.Marshal(toOpenAI(parsed.ID, model, &parsed))
	if err != nil {
		return nil, false, http.StatusBadGateway, err
	}
	return io.NopCloser(bytes.NewReader(out)), false, http.StatusOK, nil
}

// translateStream converts Anthropic SSE events into OpenAI chat.completion
// chunks. It always closes the writer, so the reader sees EOF.
func translateStream(body io.ReadCloser, pw *io.PipeWriter, model string) {
	defer body.Close()
	defer pw.Close()

	write := func(payload interface{}) bool {
		data, err := json.Marshal(payload)
		if err != nil {
			return false
		}
		_, err = fmt.Fprintf(pw, "data: %s\n\n", data)
		return err == nil
	}
	chunk := func(delta map[string]interface{}, finish interface{}) map[string]interface{} {
		choice := map[string]interface{}{"index": 0, "delta": delta}
		if finish != nil {
			choice["finish_reason"] = finish
		}
		return map[string]interface{}{
			"id": "chatcmpl-anthropic", "object": "chat.completion.chunk",
			"created": time.Now().Unix(), "model": model,
			"choices": []map[string]interface{}{choice},
		}
	}

	if !write(chunk(map[string]interface{}{"role": "assistant", "content": ""}, nil)) {
		return
	}

	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	stopReason := ""
	toolIndex := 0
	for scanner.Scan() {
		line := scanner.Text()
		data, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "" || data == "[DONE]" {
			continue
		}
		var event struct {
			Type         string          `json:"type"`
			ContentBlock map[string]any  `json:"content_block"`
			Index        int             `json:"index"`
			Delta        map[string]any  `json:"delta"`
			Message      json.RawMessage `json:"message"`
		}
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			continue
		}
		switch event.Type {
		case "content_block_start":
			typ, _ := event.ContentBlock["type"].(string)
			if typ == "tool_use" {
				id, _ := event.ContentBlock["id"].(string)
				name, _ := event.ContentBlock["name"].(string)
				delta := map[string]interface{}{"tool_calls": []map[string]interface{}{{
					"index": toolIndex, "id": id, "type": "function",
					"function": map[string]interface{}{"name": name, "arguments": ""},
				}}}
				if !write(chunk(delta, nil)) {
					return
				}
				toolIndex++
			}
		case "content_block_delta":
			typ, _ := event.Delta["type"].(string)
			switch typ {
			case "text_delta":
				text, _ := event.Delta["text"].(string)
				if text != "" && !write(chunk(map[string]interface{}{"content": text}, nil)) {
					return
				}
			case "input_json_delta":
				partial, _ := event.Delta["partial_json"].(string)
				if partial != "" {
					idx := toolIndex - 1
					if idx < 0 {
						idx = 0
					}
					delta := map[string]interface{}{"tool_calls": []map[string]interface{}{{
						"index": idx, "function": map[string]interface{}{"arguments": partial},
					}}}
					if !write(chunk(delta, nil)) {
						return
					}
				}
			}
		case "message_delta":
			if stop, ok := event.Delta["stop_reason"].(string); ok {
				stopReason = stop
			}
		}
	}
	write(chunk(map[string]interface{}{}, finishReason(stopReason)))
	_, _ = io.WriteString(pw, "data: [DONE]\n\n")
}

// messagesURL returns the Messages endpoint. A registry base may be a plain API
// root (https://api.anthropic.com/v1) or the full endpoint with its own query
// (Kimi Code's .../v1/messages?beta=true); both are used verbatim here.
func (p *Provider) messagesURL() string {
	path := p.baseURL
	if index := strings.Index(path, "?"); index >= 0 {
		return path
	}
	if strings.HasSuffix(path, "/messages") {
		return path
	}
	return path + "/messages"
}

// modelsRoot strips the Messages endpoint and query so discovery stays on the
// API root.
func (p *Provider) modelsRoot() string {
	path := p.baseURL
	if index := strings.Index(path, "?"); index >= 0 {
		path = path[:index]
	}
	return strings.TrimSuffix(path, "/messages")
}

// Models returns the models Anthropic exposes to this key.
func (p *Provider) Models(ctx context.Context) ([]providers.ModelInfo, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, p.modelsRoot()+"/models?limit=1000", nil)
	if err != nil {
		return nil, err
	}
	p.setHeaders(httpReq, p.nextKey())
	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("anthropic models: HTTP %d", resp.StatusCode)
	}
	var data struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, err
	}
	out := make([]providers.ModelInfo, 0, len(data.Data))
	for _, m := range data.Data {
		out = append(out, providers.ModelInfo{ID: m.ID, Object: "model", OwnedBy: p.id})
	}
	return out, nil
}

// Embeddings is not supported by the Messages API.
func (p *Provider) Embeddings(context.Context, *providers.EmbeddingRequest) (*providers.EmbeddingResponse, error) {
	return nil, fmt.Errorf("anthropic messages API does not support embeddings")
}
