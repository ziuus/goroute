// Package responses implements the OpenAI Responses API upstream format.
// It accepts the gateway's OpenAI-shaped ChatRequest and emits OpenAI-shaped
// responses/SSE so Responses-format providers (chatgpt, openai /v1/responses,
// codex-style gateways) route like any other provider.
package responses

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

func NewProvider(id, baseURL string, apiKeys []string, headers map[string]string, authHeader string) *Provider {
	baseURL = strings.TrimSuffix(baseURL, "/")
	if headers == nil {
		headers = make(map[string]string)
	}
	if authHeader == "" {
		authHeader = "bearer"
	}
	return &Provider{
		id:          id,
		baseURL:     baseURL,
		apiKeys:     apiKeys,
		accountKeys: make(map[string]string),
		headers:     headers,
		authHeader:  strings.ToLower(authHeader),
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
func (p *Provider) Type() string    { return "openai-responses" }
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

func (p *Provider) setHeaders(req *http.Request, key string) {
	req.Header.Set("Content-Type", "application/json")
	if key != "" && p.authHeader != "none" {
		if p.authHeader == "bearer" || p.authHeader == "authorization" {
			req.Header.Set("Authorization", "Bearer "+key)
		} else {
			req.Header.Set(p.authHeader, key)
		}
	}
	for k, v := range p.headers {
		req.Header.Set(k, v)
	}
}

// ── Request translation ──────────────────────────────────────────────────

func responsesContent(content interface{}) []map[string]interface{} {
	var parts []map[string]interface{}
	switch v := content.(type) {
	case string:
		if v != "" {
			parts = append(parts, map[string]interface{}{"type": "input_text", "text": v})
		}
	case []interface{}:
		for _, raw := range v {
			part, ok := raw.(map[string]interface{})
			if !ok {
				continue
			}
			switch part["type"] {
			case "text", "input_text":
				if text, ok := part["text"].(string); ok {
					parts = append(parts, map[string]interface{}{"type": "input_text", "text": text})
				}
			case "image_url", "input_image":
				url := ""
				switch iu := part["image_url"].(type) {
				case string:
					url = iu
				case map[string]interface{}:
					url, _ = iu["url"].(string)
				}
				if url != "" {
					parts = append(parts, map[string]interface{}{"type": "input_image", "image_url": url})
				}
			}
		}
	}
	return parts
}

func buildRequest(req *providers.ChatRequest) map[string]interface{} {
	body := map[string]interface{}{
		"model":  req.Model,
		"stream": req.Stream,
	}
	if req.MaxTokens != nil && *req.MaxTokens > 0 {
		body["max_output_tokens"] = *req.MaxTokens
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		body["top_p"] = *req.TopP
	}

	var input []map[string]interface{}
	instructions := ""
	for _, msg := range req.Messages {
		switch msg.Role {
		case "system", "developer":
			if text, ok := msg.Content.(string); ok {
				if instructions != "" {
					instructions += "\n\n"
				}
				instructions += text
			}
		case "assistant":
			input = append(input, map[string]interface{}{
				"role":    "assistant",
				"content": responsesContent(msg.Content),
			})
			for _, raw := range msg.ToolCalls {
				call, ok := raw.(map[string]interface{})
				if !ok {
					continue
				}
				fn, _ := call["function"].(map[string]interface{})
				name, _ := fn["name"].(string)
				args, _ := fn["arguments"].(string)
				if name == "" {
					continue
				}
				input = append(input, map[string]interface{}{
					"type": "function_call", "call_id": call["id"], "name": name, "arguments": args,
				})
			}
		case "tool":
			input = append(input, map[string]interface{}{
				"type":    "function_call_output",
				"call_id": msg.ToolCallID,
				"output":  fmt.Sprint(msg.Content),
			})
		default:
			input = append(input, map[string]interface{}{
				"role":    "user",
				"content": responsesContent(msg.Content),
			})
		}
	}
	if input == nil {
		input = []map[string]interface{}{}
	}
	body["input"] = input
	if instructions != "" {
		body["instructions"] = instructions
	}

	var tools []map[string]interface{}
	for _, raw := range req.Tools {
		tool, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		if fn, ok := tool["function"].(map[string]interface{}); ok {
			entry := map[string]interface{}{"type": "function"}
			for _, k := range []string{"name", "description", "parameters"} {
				if v, ok := fn[k]; ok {
					entry[k] = v
				}
			}
			if _, ok := entry["name"]; ok {
				tools = append(tools, entry)
			}
		} else if _, ok := tool["name"]; ok {
			tools = append(tools, tool)
		}
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	return body
}

// ── Response translation ─────────────────────────────────────────────────

type outputItem struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	Role      string `json:"role"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	Content   []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
}

type responsesResponse struct {
	ID     string       `json:"id"`
	Model  string       `json:"model"`
	Status string       `json:"status"`
	Output []outputItem `json:"output"`
	Usage  struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
		TotalTokens  int `json:"total_tokens"`
	} `json:"usage"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func toOpenAI(resp *responsesResponse, model string) map[string]interface{} {
	var text strings.Builder
	var toolCalls []map[string]interface{}
	for _, item := range resp.Output {
		switch item.Type {
		case "message":
			for _, part := range item.Content {
				if part.Type == "output_text" || part.Type == "text" {
					text.WriteString(part.Text)
				}
			}
		case "function_call":
			args := item.Arguments
			if args == "" {
				args = "{}"
			}
			toolCalls = append(toolCalls, map[string]interface{}{
				"id":   item.CallID,
				"type": "function",
				"function": map[string]interface{}{
					"name": item.Name, "arguments": args,
				},
			})
		}
	}
	message := map[string]interface{}{"role": "assistant", "content": text.String()}
	finish := "stop"
	if len(toolCalls) > 0 {
		message["tool_calls"] = toolCalls
		finish = "tool_calls"
	}
	input, output := resp.Usage.InputTokens, resp.Usage.OutputTokens
	if resp.Usage.TotalTokens > 0 && input == 0 && output == 0 {
		input = resp.Usage.TotalTokens
	}
	return map[string]interface{}{
		"id":      resp.ID,
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []map[string]interface{}{{
			"index": 0, "message": message, "finish_reason": finish,
		}},
		"usage": map[string]interface{}{
			"prompt_tokens": input, "completion_tokens": output,
			"total_tokens": input + output,
		},
	}
}

func (p *Provider) ChatCompletion(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	payload, err := json.Marshal(buildRequest(req))
	if err != nil {
		return nil, false, 0, fmt.Errorf("marshal responses request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/responses", bytes.NewReader(payload))
	if err != nil {
		return nil, false, 0, fmt.Errorf("create responses request: %w", err)
	}
	p.setHeaders(httpReq, p.nextKey())
	if req.Stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, false, http.StatusBadGateway, fmt.Errorf("responses call failed: %w", err)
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

	var parsed responsesResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		resp.Body.Close()
		return nil, false, http.StatusBadGateway, fmt.Errorf("decode responses body: %w", err)
	}
	resp.Body.Close()
	if parsed.Error != nil {
		body, _ := json.Marshal(map[string]interface{}{
			"error": map[string]interface{}{"type": parsed.Error.Code, "message": parsed.Error.Message},
		})
		return io.NopCloser(bytes.NewReader(body)), false, http.StatusBadGateway, nil
	}
	model := parsed.Model
	if model == "" {
		model = req.Model
	}
	out, err := json.Marshal(toOpenAI(&parsed, model))
	if err != nil {
		return nil, false, http.StatusBadGateway, err
	}
	return io.NopCloser(bytes.NewReader(out)), false, http.StatusOK, nil
}

// translateStream converts Responses SSE events into OpenAI chat.completion
// chunks. It always closes the writer.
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
			"id": "chatcmpl-responses", "object": "chat.completion.chunk",
			"created": time.Now().Unix(), "model": model,
			"choices": []map[string]interface{}{choice},
		}
	}
	if !write(chunk(map[string]interface{}{"role": "assistant", "content": ""}, nil)) {
		return
	}

	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	toolIndex := -1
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
			Type     string          `json:"type"`
			Delta    string          `json:"delta"`
			ItemID   string          `json:"item_id"`
			Item     json.RawMessage `json:"item"`
			Response json.RawMessage `json:"response"`
		}
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			continue
		}
		switch event.Type {
		case "response.output_item.added":
			var item outputItem
			if json.Unmarshal(event.Item, &item) == nil && item.Type == "function_call" {
				toolIndex++
				delta := map[string]interface{}{"tool_calls": []map[string]interface{}{{
					"index": toolIndex, "id": item.CallID, "type": "function",
					"function": map[string]interface{}{"name": item.Name, "arguments": ""},
				}}}
				if !write(chunk(delta, nil)) {
					return
				}
			}
		case "response.output_text.delta":
			if event.Delta != "" && !write(chunk(map[string]interface{}{"content": event.Delta}, nil)) {
				return
			}
		case "response.function_call_arguments.delta":
			if event.Delta != "" {
				idx := toolIndex
				if idx < 0 {
					idx = 0
				}
				delta := map[string]interface{}{"tool_calls": []map[string]interface{}{{
					"index": idx, "function": map[string]interface{}{"arguments": event.Delta},
				}}}
				if !write(chunk(delta, nil)) {
					return
				}
			}
		case "response.completed", "response.incomplete":
			var parsed responsesResponse
			_ = json.Unmarshal(event.Response, &parsed)
			finish := "stop"
			for _, item := range parsed.Output {
				if item.Type == "function_call" {
					finish = "tool_calls"
				}
			}
			if !write(chunk(map[string]interface{}{}, finish)) {
				return
			}
		case "response.failed":
			var parsed responsesResponse
			_ = json.Unmarshal(event.Response, &parsed)
			msg := "upstream response failed"
			if parsed.Error != nil && parsed.Error.Message != "" {
				msg = parsed.Error.Message
			}
			write(map[string]interface{}{"error": map[string]interface{}{"message": msg, "type": "upstream_error"}})
			_, _ = io.WriteString(pw, "data: [DONE]\n\n")
			return
		}
	}
	write(chunk(map[string]interface{}{}, "stop"))
	_, _ = io.WriteString(pw, "data: [DONE]\n\n")
}

func (p *Provider) Models(ctx context.Context) ([]providers.ModelInfo, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/models", nil)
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
		return nil, fmt.Errorf("responses models: HTTP %d", resp.StatusCode)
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

func (p *Provider) Embeddings(context.Context, *providers.EmbeddingRequest) (*providers.EmbeddingResponse, error) {
	return nil, fmt.Errorf("responses API does not expose embeddings")
}
