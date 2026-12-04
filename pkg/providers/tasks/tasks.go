// Package tasks executes the provider rows whose only chat surface is an
// asynchronous task API (Codex Cloud, Devin, Jules) or a line-delimited
// completion stream (Zed) and Poe's browser GraphQL endpoint. Every adapter
// models the real lifecycle: submit, poll or read until a terminal state, then
// translate into OpenAI JSON or SSE.
package tasks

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

// Config describes one configured provider.
type Config struct {
	ID           string
	BaseURL      string
	Token        string
	PollInterval time.Duration
	Client       *http.Client
	// ClientID is Adobe's x-api-key (the IMS web client id), not a secret.
	ClientID string
}

// TaskError is a provider-reported task failure, kept distinct from transport
// errors so callers can map it to a 502 with the provider's own message.
type TaskError struct {
	Provider string
	Status   string
	Message  string
}

func (e *TaskError) Error() string {
	return fmt.Sprintf("%s task failed (%s): %s", e.Provider, e.Status, e.Message)
}

type profile struct {
	createPath  string
	statusPath  string
	statusField string
	resultField string
	authHeader  string
	authPrefix  string
}

var profiles = map[string]profile{
	"codex-cloud": {
		createPath: "/codex/cloud/tasks", statusPath: "/codex/cloud/tasks/",
		statusField: "status", resultField: "result",
		authHeader: "Authorization", authPrefix: "Bearer ",
	},
	"devin": {
		createPath: "/sessions", statusPath: "/sessions/",
		statusField: "status", resultField: "output",
		authHeader: "Authorization", authPrefix: "Bearer ",
	},
	"jules": {
		createPath: "/sessions", statusPath: "/sessions/",
		statusField: "state", resultField: "",
		authHeader: "X-Goog-Api-Key", authPrefix: "",
	},
}

type Provider struct {
	cfg     Config
	profile profile
	mu      sync.RWMutex
	health  bool
}

func New(cfg Config) *Provider {
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: 120 * time.Second}
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 2 * time.Second
	}
	return &Provider{cfg: cfg, profile: profiles[cfg.ID], health: cfg.Token != ""}
}

func (p *Provider) ID() string   { return p.cfg.ID }
func (p *Provider) Type() string { return "task" }

func (p *Provider) Models(context.Context) ([]providers.ModelInfo, error) {
	return nil, fmt.Errorf("%s models are listed by the catalog", p.cfg.ID)
}

func (p *Provider) Embeddings(context.Context, *providers.EmbeddingRequest) (*providers.EmbeddingResponse, error) {
	return nil, fmt.Errorf("%s does not serve embeddings", p.cfg.ID)
}

func (p *Provider) IsHealthy() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.health
}

func (p *Provider) SetAccountKey(key, _ string) {
	if key == "" {
		return
	}
	p.mu.Lock()
	p.cfg.Token = key
	p.health = true
	p.mu.Unlock()
}

// ChatCompletion dispatches on the row's wire.
func (p *Provider) ChatCompletion(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	if p.cfg.Token == "" {
		return nil, false, http.StatusUnauthorized, fmt.Errorf("%s needs an API key or session cookie", p.cfg.ID)
	}
	prompt := lastUserText(req.Messages)
	if prompt == "" {
		return nil, false, http.StatusBadRequest, fmt.Errorf("%s needs a user message", p.cfg.ID)
	}
	switch p.cfg.ID {
	case "zed":
		return p.zedChat(ctx, req, prompt)
	case "poe-web":
		return p.poeChat(ctx, req, prompt)
	case "adobe-firefly", "renderhour":
		return p.mediaChat(ctx, req, prompt)
	}
	return p.taskChat(ctx, req, prompt)
}

func (p *Provider) baseURL() string {
	base := strings.TrimSuffix(p.cfg.BaseURL, "/")
	if base != "" {
		return base
	}
	switch p.cfg.ID {
	case "codex-cloud":
		return "https://api.openai.com/v1"
	case "devin":
		return "https://api.devin.ai/v1"
	case "jules":
		return "https://jules.googleapis.com/v1alpha"
	}
	return ""
}

func (p *Provider) auth(request *http.Request) {
	if p.cfg.ID == "poe-web" {
		request.Header.Set("Cookie", "p-b="+p.cfg.Token)
		return
	}
	if p.profile.authHeader == "" {
		return
	}
	request.Header.Set(p.profile.authHeader, p.profile.authPrefix+p.cfg.Token)
}

func (p *Provider) doJSON(ctx context.Context, method, endpoint string, body interface{}) (map[string]interface{}, int, error) {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return nil, 0, err
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	request.Header.Set("Accept", "application/json")
	p.auth(request)
	response, err := p.cfg.Client.Do(request)
	if err != nil {
		return nil, 0, err
	}
	defer response.Body.Close()
	payload, _ := io.ReadAll(io.LimitReader(response.Body, 8*1024*1024))
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, response.StatusCode, &TaskError{Provider: p.cfg.ID, Status: fmt.Sprintf("HTTP %d", response.StatusCode), Message: strings.TrimSpace(string(payload))}
	}
	decoded := map[string]interface{}{}
	if len(bytes.TrimSpace(payload)) > 0 {
		if err := json.Unmarshal(payload, &decoded); err != nil {
			return nil, response.StatusCode, fmt.Errorf("%s returned unreadable JSON: %w", p.cfg.ID, err)
		}
	}
	return decoded, response.StatusCode, nil
}

// taskChat runs submit -> poll -> result, exactly the lifecycle the provider
// API exposes.
func (p *Provider) taskChat(ctx context.Context, req *providers.ChatRequest, prompt string) (io.ReadCloser, bool, int, error) {
	if p.profile.createPath == "" {
		return nil, false, http.StatusBadRequest, fmt.Errorf("%s has no task-API mapping", p.cfg.ID)
	}
	body := map[string]interface{}{"prompt": prompt}
	if req.Model != "" {
		body["model"] = req.Model
	}
	created, status, err := p.doJSON(ctx, http.MethodPost, p.baseURL()+p.profile.createPath, body)
	if err != nil {
		p.fail(status)
		return nil, false, http.StatusBadGateway, err
	}
	taskID := stringField(created, "id", "task_id", "sessionId", "session_id", "name")
	if taskID == "" {
		return nil, false, http.StatusBadGateway, fmt.Errorf("%s create response carried no task id", p.cfg.ID)
	}
	// Google's resource names come back as "sessions/<id>"; the status path
	// takes the identifier alone.
	if slash := strings.LastIndex(taskID, "/"); slash >= 0 {
		taskID = taskID[slash+1:]
	}

	var result string
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, false, http.StatusGatewayTimeout, ctx.Err()
			case <-time.After(p.cfg.PollInterval):
			}
		}
		state, _, err := p.doJSON(ctx, http.MethodGet, p.baseURL()+p.profile.statusPath+taskID, nil)
		if err != nil {
			p.fail(status)
			return nil, false, http.StatusBadGateway, err
		}
		statusValue := strings.ToLower(stringField(state, p.profile.statusField))
		switch statusValue {
		case "completed", "succeeded", "done", "finished":
			result = p.result(ctx, taskID, state)
			goto finished
		case "failed", "error", "cancelled", "canceled", "expired":
			return nil, false, http.StatusBadGateway, &TaskError{Provider: p.cfg.ID, Status: statusValue, Message: stringField(state, "message", "error", "detail")}
		}
		if attempt > 900 {
			return nil, false, http.StatusGatewayTimeout, fmt.Errorf("%s task %s did not finish", p.cfg.ID, taskID)
		}
	}
finished:
	p.mu.Lock()
	p.health = true
	p.mu.Unlock()
	return p.respond(req, result)
}

// result extracts the assistant text of a finished task. Jules reports it in
// its activities feed rather than on the session resource.
func (p *Provider) result(ctx context.Context, taskID string, state map[string]interface{}) string {
	if p.profile.resultField != "" {
		if text := stringField(state, p.profile.resultField, "pr_url", "output_text"); text != "" {
			return text
		}
	}
	if p.cfg.ID == "jules" {
		activities, _, err := p.doJSON(ctx, http.MethodGet, p.baseURL()+"/sessions/"+taskID+"/activities?pageSize=30", nil)
		if err == nil {
			if list, ok := activities["activities"].([]interface{}); ok {
				var parts []string
				for _, item := range list {
					entry, ok := item.(map[string]interface{})
					if !ok {
						continue
					}
					if text := stringField(entry, "description", "text", "message"); text != "" {
						parts = append(parts, text)
					}
				}
				if len(parts) > 0 {
					return strings.Join(parts, "\n")
				}
			}
		}
	}
	return stringField(state, "message", "summary")
}

// zedChat streams cloud.zed.dev/completions, whose body is one JSON object per
// line (or SSE frames), and turns the text deltas into a completion.
func (p *Provider) zedChat(ctx context.Context, req *providers.ChatRequest, prompt string) (io.ReadCloser, bool, int, error) {
	body := map[string]interface{}{
		"model":    req.Model,
		"messages": []interface{}{map[string]interface{}{"role": "user", "content": prompt}},
		"stream":   true,
	}
	encoded, _ := json.Marshal(body)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL()+"/completions", bytes.NewReader(encoded))
	if err != nil {
		return nil, false, http.StatusBadGateway, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/x-ndjson, text/event-stream, */*")
	request.Header.Set("Authorization", "Bearer "+p.cfg.Token)
	response, err := p.cfg.Client.Do(request)
	if err != nil {
		return nil, false, http.StatusBadGateway, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		payload, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		return nil, false, response.StatusCode, &TaskError{Provider: p.cfg.ID, Status: fmt.Sprintf("HTTP %d", response.StatusCode), Message: strings.TrimSpace(string(payload))}
	}
	collector := newCollector(p.cfg.ID, req.Model)
	scanner := newLineScanner(response.Body)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "event:") || strings.HasPrefix(line, ":") {
			continue
		}
		line = strings.TrimPrefix(line, "data:")
		line = strings.TrimSpace(line)
		if line == "[DONE]" {
			break
		}
		var frame map[string]interface{}
		if json.Unmarshal([]byte(line), &frame) != nil {
			continue
		}
		if text := deltaText(frame); text != "" {
			collector.append(text)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, false, http.StatusBadGateway, fmt.Errorf("%s stream failed: %w", p.cfg.ID, err)
	}
	collector.finish()
	return p.respondCollector(req, collector)
}

// poeChat posts Poe's browser GraphQL query with the p-b session cookie.
func (p *Provider) poeChat(ctx context.Context, req *providers.ChatRequest, prompt string) (io.ReadCloser, bool, int, error) {
	body := map[string]interface{}{
		"operationName": "ChatViewQuery",
		"query":         "query ChatViewQuery($bot: String!, $query: String!) { chatWithBot(bot: $bot, query: $query) { messageId text state } }",
		"variables":     map[string]interface{}{"bot": req.Model, "query": prompt},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL()+"/api/gql_POST", nil)
	if err != nil {
		return nil, false, http.StatusBadGateway, err
	}
	encoded, _ := json.Marshal(body)
	request.Body = io.NopCloser(bytes.NewReader(encoded))
	request.ContentLength = int64(len(encoded))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Origin", p.baseURL())
	request.Header.Set("Referer", p.baseURL()+"/")
	request.Header.Set("Cookie", "p-b="+p.cfg.Token)
	response, err := p.cfg.Client.Do(request)
	if err != nil {
		return nil, false, http.StatusBadGateway, err
	}
	defer response.Body.Close()
	payload, _ := io.ReadAll(io.LimitReader(response.Body, 8*1024*1024))
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, false, response.StatusCode, &TaskError{Provider: p.cfg.ID, Status: fmt.Sprintf("HTTP %d", response.StatusCode), Message: strings.TrimSpace(string(payload))}
	}
	var decoded struct {
		Data struct {
			ChatWithBot struct {
				Text  string `json:"text"`
				State string `json:"state"`
			} `json:"chatWithBot"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		return nil, false, http.StatusBadGateway, fmt.Errorf("unreadable Poe GraphQL response: %w", err)
	}
	if len(decoded.Errors) > 0 {
		return nil, false, http.StatusBadGateway, &TaskError{Provider: p.cfg.ID, Status: "graphql", Message: decoded.Errors[0].Message}
	}
	return p.respond(req, decoded.Data.ChatWithBot.Text)
}

// mediaChat runs a media provider's documented async job: submit, poll to a
// terminal state, then fetch the produced artifact and return it. Adobe
// Firefly submits images at /v2/3p-images/generate-async and reports the job at
// /v2/3p-images/status/<jobId>; RenderHour submits at /v1/generations with an
// Idempotency-Key and polls /v1/generations/<id>.
func (p *Provider) mediaChat(ctx context.Context, req *providers.ChatRequest, prompt string) (io.ReadCloser, bool, int, error) {
	base := p.baseURL()
	if p.cfg.ID == "adobe-firefly" && base == "" {
		base = "https://firefly-3p.ff.adobe.io"
	}
	if p.cfg.ID == "renderhour" && base == "" {
		base = "https://renderhour.com"
	}
	var submitPath, idField, clientID string
	body := map[string]interface{}{"prompt": prompt}
	submitHeaders := map[string]string{}
	switch p.cfg.ID {
	case "adobe-firefly":
		submitPath = "/v2/3p-images/generate-async"
		idField = "jobId"
		clientID = p.cfg.ClientID
		if clientID == "" {
			clientID = "clio-playground-web"
		}
		body["numVariations"] = 1
		submitHeaders["x-api-key"] = clientID
	case "renderhour":
		submitPath = "/v1/generations"
		idField = "id"
		body["model"] = req.Model
		submitHeaders["Idempotency-Key"] = fmt.Sprintf("goroute-%d", time.Now().UnixNano())
	}
	encoded, _ := json.Marshal(body)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, base+submitPath, bytes.NewReader(encoded))
	if err != nil {
		return nil, false, http.StatusBadGateway, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Authorization", "Bearer "+p.cfg.Token)
	for name, value := range submitHeaders {
		request.Header.Set(name, value)
	}
	response, err := p.cfg.Client.Do(request)
	if err != nil {
		return nil, false, http.StatusBadGateway, err
	}
	payload, _ := io.ReadAll(io.LimitReader(response.Body, 4*1024*1024))
	response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, false, http.StatusBadGateway, &TaskError{Provider: p.cfg.ID, Status: fmt.Sprintf("HTTP %d", response.StatusCode), Message: strings.TrimSpace(string(payload))}
	}
	created := map[string]interface{}{}
	if err := json.Unmarshal(payload, &created); err != nil {
		return nil, false, http.StatusBadGateway, fmt.Errorf("%s returned unreadable JSON: %w", p.cfg.ID, err)
	}
	jobID := stringField(created, idField, "id", "jobId")
	if jobID == "" {
		return nil, false, http.StatusBadGateway, fmt.Errorf("%s submit response carried no job id", p.cfg.ID)
	}

	statusPath := "/v2/3p-images/status/" + jobID
	if p.cfg.ID == "renderhour" {
		statusPath = "/v1/generations/" + jobID
	}
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, false, http.StatusGatewayTimeout, ctx.Err()
			case <-time.After(p.cfg.PollInterval):
			}
		}
		job, _, err := p.doJSON(ctx, http.MethodGet, base+statusPath, nil)
		if err != nil {
			p.fail(0)
			return nil, false, http.StatusBadGateway, err
		}
		state := strings.ToLower(stringField(job, "status"))
		if state == "failed" || state == "error" || state == "cancelled" {
			return nil, false, http.StatusBadGateway, &TaskError{Provider: p.cfg.ID, Status: state, Message: stringField(job, "failure_reason", "message", "error")}
		}
		if state == "succeeded" || state == "completed" || state == "success" {
			artifact := artifactURL(job)
			if artifact == "" {
				return nil, false, http.StatusBadGateway, fmt.Errorf("%s job %s finished without an artifact URL", p.cfg.ID, jobID)
			}
			if err := p.fetchArtifact(ctx, artifact); err != nil {
				return nil, false, http.StatusBadGateway, err
			}
			return p.respond(req, artifact)
		}
		if attempt > 900 {
			return nil, false, http.StatusGatewayTimeout, fmt.Errorf("%s job %s did not finish", p.cfg.ID, jobID)
		}
	}
}

// artifactURL reads the artifact location from either provider's result shape.
func artifactURL(job map[string]interface{}) string {
	if outputs, ok := job["outputs"].([]interface{}); ok && len(outputs) > 0 {
		if first, ok := outputs[0].(map[string]interface{}); ok {
			if url := stringField(first, "url", "image_url"); url != "" {
				return url
			}
			if files, ok := first["files"].([]interface{}); ok && len(files) > 0 {
				if file, ok := files[0].(map[string]interface{}); ok {
					if url := stringField(file, "url", "image_url"); url != "" {
						return url
					}
				}
			}
		}
	}
	if result, ok := job["result"].(map[string]interface{}); ok {
		if url := stringField(result, "url"); url != "" {
			return url
		}
		if outputs, ok := result["outputs"].([]interface{}); ok && len(outputs) > 0 {
			if first, ok := outputs[0].(map[string]interface{}); ok {
				if image, ok := first["image"].(map[string]interface{}); ok {
					if url := stringField(image, "url"); url != "" {
						return url
					}
				}
				if url := stringField(first, "url"); url != "" {
					return url
				}
			}
		}
	}
	return ""
}

// fetchArtifact confirms the produced artifact is retrievable.
func (p *Provider) fetchArtifact(ctx context.Context, artifact string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, artifact, nil)
	if err != nil {
		return nil
	}
	response, err := p.cfg.Client.Do(request)
	if err != nil {
		return fmt.Errorf("%s artifact fetch failed: %w", p.cfg.ID, err)
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<20))
	if response.StatusCode != http.StatusOK {
		return &TaskError{Provider: p.cfg.ID, Status: fmt.Sprintf("HTTP %d", response.StatusCode), Message: "artifact download failed"}
	}
	return nil
}

func (p *Provider) respond(req *providers.ChatRequest, text string) (io.ReadCloser, bool, int, error) {
	collector := newCollector(p.cfg.ID, req.Model)
	collector.append(text)
	collector.finish()
	return p.respondCollector(req, collector)
}

func (p *Provider) respondCollector(req *providers.ChatRequest, collector *collector) (io.ReadCloser, bool, int, error) {
	if req.Stream {
		return io.NopCloser(strings.NewReader(collector.sse())), true, http.StatusOK, nil
	}
	body, err := collector.json()
	if err != nil {
		return nil, false, http.StatusInternalServerError, err
	}
	return io.NopCloser(strings.NewReader(body)), false, http.StatusOK, nil
}

func (p *Provider) fail(status int) {
	if status >= 400 {
		p.mu.Lock()
		p.health = false
		p.mu.Unlock()
	}
}

func stringField(object map[string]interface{}, names ...string) string {
	for _, name := range names {
		value, ok := object[name]
		if !ok || value == nil {
			continue
		}
		if text, ok := value.(string); ok && text != "" {
			return text
		}
	}
	return ""
}

func deltaText(frame map[string]interface{}) string {
	for _, key := range []string{"delta", "text", "content"} {
		if text, ok := frame[key].(string); ok && text != "" {
			return text
		}
	}
	choices, _ := frame["choices"].([]interface{})
	if len(choices) == 0 {
		return ""
	}
	choice, _ := choices[0].(map[string]interface{})
	if delta, ok := choice["delta"].(map[string]interface{}); ok {
		if text, ok := delta["content"].(string); ok {
			return text
		}
	}
	if text, ok := choice["text"].(string); ok {
		return text
	}
	return ""
}

func lastUserText(messages []providers.ChatMessage) string {
	for index := len(messages) - 1; index >= 0; index-- {
		if messages[index].Role != "user" {
			continue
		}
		if text, ok := messages[index].Content.(string); ok {
			return text
		}
	}
	return ""
}
