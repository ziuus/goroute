// Package venice implements Venice.ai's browser-session chat API.
//
// OmniRoute reaches Venice through its web app: the durable credential is the
// Clerk __client cookie, which is exchanged for a short-lived session JWT
// (GET /v1/client, then POST /v1/client/sessions/{id}/tokens on
// clerk.venice.ai). The JWT authenticates POST
// outerface.venice.ai/api/inference/chat, whose reply is newline-delimited JSON
// events ({"kind":"content"|"meta", ...}) rather than SSE. This adapter performs
// the same exchange and translates those events into OpenAI responses.
package venice

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
)

const (
	appURL            = "https://venice.ai"
	defaultClerkURL   = "https://clerk.venice.ai"
	defaultInferURL   = "https://outerface.venice.ai/api/inference/chat"
	browserUA         = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/149.0.0.0 Safari/537.36"
	expiryBuffer      = 10 * time.Second
	venueTokenDefault = 55 * time.Second
)

var clientCookiePattern = regexp.MustCompile(`(?:^|;\s*)__client=([^;\s]+)`)

// Provider is one Venice web connection.
type Provider struct {
	id          string
	inference   string
	clerk       string
	apiKeys     []string
	accountKeys map[string]string
	headers     map[string]string
	counter     uint64
	client      *http.Client
	now         func() time.Time

	mu    sync.Mutex
	jwts  map[string]cachedJWT
	fresh map[string]*sync.Mutex
}

type cachedJWT struct {
	jwt       string
	expiresAt time.Time
}

func NewProvider(id, baseURL string, apiKeys []string, headers map[string]string) *Provider {
	if headers == nil {
		headers = make(map[string]string)
	}
	inference := strings.TrimSpace(baseURL)
	if inference == "" {
		inference = defaultInferURL
	}
	return &Provider{
		id:          id,
		inference:   inference,
		clerk:       defaultClerkURL,
		apiKeys:     apiKeys,
		accountKeys: make(map[string]string),
		headers:     headers,
		jwts:        make(map[string]cachedJWT),
		fresh:       make(map[string]*sync.Mutex),
		now:         time.Now,
		client: &http.Client{
			Transport: &http.Transport{
				ResponseHeaderTimeout: 600 * time.Second,
				IdleConnTimeout:       120 * time.Second,
			},
		},
	}
}

func (p *Provider) ID() string         { return p.id }
func (p *Provider) Type() string       { return "venice" }
func (p *Provider) IsHealthy() bool    { return true }
func (p *Provider) SetStrategy(string) {}

func (p *Provider) SetAccountKey(accountID, apiKey string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.accountKeys[accountID] = apiKey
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

// extractClientJWT accepts `__client=<jwt>`, a full Cookie header, or the bare
// value.
func extractClientJWT(raw string) string {
	trimmed := strings.TrimSpace(raw)
	trimmed = strings.TrimSpace(regexp.MustCompile(`(?i)^cookie:\s*`).ReplaceAllString(trimmed, ""))
	if match := clientCookiePattern.FindStringSubmatch(trimmed); match != nil {
		return match[1]
	}
	return trimmed
}

func jwtSubject(jwt string) string {
	claims := decodeJWTPayload(jwt)
	if subject, ok := claims["sub"].(string); ok {
		return subject
	}
	return ""
}

func decodeJWTPayload(jwt string) map[string]interface{} {
	parts := strings.Split(jwt, ".")
	if len(parts) < 2 {
		return nil
	}
	decoded, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		if decoded, err = base64.URLEncoding.DecodeString(parts[1]); err != nil {
			return nil
		}
	}
	var claims map[string]interface{}
	if err := json.Unmarshal(decoded, &claims); err != nil {
		return nil
	}
	return claims
}

// sessionJWT returns a cached session JWT, minting one when it is missing or
// about to expire. Minting is single-flight per cookie.
func (p *Provider) sessionJWT(ctx context.Context, clientJWT string) (string, error) {
	now := p.now()

	p.mu.Lock()
	if hit, ok := p.jwts[clientJWT]; ok && now.Before(hit.expiresAt.Add(-expiryBuffer)) {
		p.mu.Unlock()
		return hit.jwt, nil
	}
	lock := p.fresh[clientJWT]
	if lock == nil {
		lock = &sync.Mutex{}
		p.fresh[clientJWT] = lock
	}
	p.mu.Unlock()

	lock.Lock()
	defer lock.Unlock()

	// Another request may have minted while this one waited.
	p.mu.Lock()
	if hit, ok := p.jwts[clientJWT]; ok && now.Before(hit.expiresAt.Add(-expiryBuffer)) {
		p.mu.Unlock()
		return hit.jwt, nil
	}
	p.mu.Unlock()

	jwt, expiresAt, err := p.mintJWT(ctx, clientJWT)
	if err != nil {
		return "", err
	}
	if expiresAt.IsZero() {
		expiresAt = now.Add(venueTokenDefault)
	}
	p.mu.Lock()
	p.jwts[clientJWT] = cachedJWT{jwt: jwt, expiresAt: expiresAt}
	p.mu.Unlock()
	return jwt, nil
}

func (p *Provider) mintJWT(ctx context.Context, clientJWT string) (string, time.Time, error) {
	headers := map[string]string{
		"Cookie":       "__client=" + clientJWT,
		"Content-Type": "application/json",
		"User-Agent":   browserUA,
		"Origin":       appURL,
	}

	sessionID, err := p.activeSession(ctx, headers)
	if err != nil {
		return "", time.Time{}, err
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodPost,
		p.clerk+"/v1/client/sessions/"+url.PathEscape(sessionID)+"/tokens", nil)
	if err != nil {
		return "", time.Time{}, err
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := p.client.Do(request)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("Clerk token refresh failed: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", time.Time{}, fmt.Errorf("Clerk token refresh returned HTTP %d", response.StatusCode)
	}
	var body struct {
		JWT string `json:"jwt"`
	}
	if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
		return "", time.Time{}, fmt.Errorf("unreadable Clerk token response: %w", err)
	}
	if !strings.HasPrefix(body.JWT, "eyJ") {
		return "", time.Time{}, fmt.Errorf("Clerk token refresh did not return a valid JWT")
	}
	var expiresAt time.Time
	if exp, ok := decodeJWTPayload(body.JWT)["exp"].(float64); ok {
		expiresAt = time.Unix(int64(exp), 0)
	}
	return body.JWT, expiresAt, nil
}

func (p *Provider) activeSession(ctx context.Context, headers map[string]string) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, p.clerk+"/v1/client", nil)
	if err != nil {
		return "", err
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := p.client.Do(request)
	if err != nil {
		return "", fmt.Errorf("Clerk session lookup failed: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("Clerk /v1/client returned HTTP %d - check the __client cookie", response.StatusCode)
	}
	var body struct {
		Response struct {
			Sessions []struct {
				ID     string `json:"id"`
				Status string `json:"status"`
			} `json:"sessions"`
		} `json:"response"`
	}
	if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
		return "", fmt.Errorf("unreadable Clerk session response: %w", err)
	}
	for _, session := range body.Response.Sessions {
		if session.Status == "active" && session.ID != "" {
			return session.ID, nil
		}
	}
	return "", fmt.Errorf("no active Clerk session - the __client cookie may be expired")
}

func lastUserText(messages []providers.ChatMessage) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != "user" {
			continue
		}
		switch content := messages[i].Content.(type) {
		case string:
			return content
		case []interface{}:
			var parts []string
			for _, raw := range content {
				if part, ok := raw.(map[string]interface{}); ok {
					if text, ok := part["text"].(string); ok {
						parts = append(parts, text)
					}
				}
			}
			return strings.Join(parts, "")
		}
	}
	return ""
}

func promptTurns(messages []providers.ChatMessage) []map[string]interface{} {
	turns := make([]map[string]interface{}, 0, len(messages))
	for _, message := range messages {
		content := ""
		switch value := message.Content.(type) {
		case string:
			content = value
		case []interface{}:
			var parts []string
			for _, raw := range value {
				if part, ok := raw.(map[string]interface{}); ok {
					if text, ok := part["text"].(string); ok {
						parts = append(parts, text)
					}
				}
			}
			content = strings.Join(parts, "")
		}
		turns = append(turns, map[string]interface{}{"role": message.Role, "content": content})
	}
	return turns
}

// requestBody mirrors Venice's web inference payload, whose prompt is an array
// of role/content turns rather than OpenAI messages.
func requestBody(req *providers.ChatRequest, model, userID string) map[string]interface{} {
	temperature := 0.7
	if req.Temperature != nil {
		temperature = *req.Temperature
	}
	topP := 0.9
	if req.TopP != nil {
		topP = *req.TopP
	}
	return map[string]interface{}{
		"modelId":                   model,
		"prompt":                    promptTurns(req.Messages),
		"reasoning":                 false,
		"temperature":               temperature,
		"topP":                      topP,
		"requestId":                 randomRequestID(),
		"userId":                    userID,
		"simpleMode":                false,
		"includeVeniceSystemPrompt": false,
		"webEnabled":                false,
		"webScrapeEnabled":          false,
		"xSearchEnabled":            false,
		"conversationType":          "text",
		"enableLargeContextChat":    false,
		"isCharacter":               false,
		"clientProcessingTime":      0,
	}
}

func randomRequestID() string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	out := make([]byte, 7)
	for i := range out {
		out[i] = alphabet[rand.Intn(len(alphabet))]
	}
	return string(out)
}

type veniceEvent struct {
	Kind             string `json:"kind"`
	Content          string `json:"content"`
	ReasoningContent string `json:"reasoning_content"`
}

func (p *Provider) setInferenceHeaders(request *http.Request, jwt string) {
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", browserUA)
	request.Header.Set("Accept", "*/*")
	request.Header.Set("Referer", appURL+"/")
	request.Header.Set("Origin", appURL)
	request.Header.Set("Authorization", "Bearer "+jwt)
	request.Header.Set("x-venice-request-timestamp-ms", fmt.Sprint(p.now().UnixMilli()))
	request.Header.Set("x-venice-version", "interface@web")
	request.Header.Set("x-venice-middleface-version", "outerface@web")
	for name, value := range p.headers {
		request.Header.Set(name, value)
	}
}

func (p *Provider) ChatCompletion(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	credential := p.nextKey()
	clientJWT := extractClientJWT(credential)
	if clientJWT == "" {
		return errorBody(http.StatusUnauthorized, "Venice requires the __client cookie from clerk.venice.ai", "auth_error"), false, http.StatusUnauthorized, nil
	}

	jwt, err := p.sessionJWT(ctx, clientJWT)
	if err != nil {
		status := http.StatusBadGateway
		return errorBody(status, "Venice auth failed: "+err.Error(), "auth_error"), false, status, nil
	}

	payload, err := json.Marshal(requestBody(req, req.Model, jwtSubject(jwt)))
	if err != nil {
		return errorBody(http.StatusBadRequest, "marshal Venice request: "+err.Error(), "invalid_request_error"), false, http.StatusBadRequest, nil
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, p.inference, bytes.NewReader(payload))
	if err != nil {
		return errorBody(http.StatusBadGateway, "create Venice request: "+err.Error(), "upstream_error"), false, http.StatusBadGateway, nil
	}
	p.setInferenceHeaders(request, jwt)

	response, err := p.client.Do(request)
	if err != nil {
		return errorBody(http.StatusBadGateway, "Venice request failed: "+err.Error(), "upstream_error"), false, http.StatusBadGateway, nil
	}
	if response.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(response.Body, 64*1024))
		response.Body.Close()
		if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
			p.mu.Lock()
			delete(p.jwts, clientJWT)
			p.mu.Unlock()
		}
		return io.NopCloser(bytes.NewReader(raw)), false, response.StatusCode, nil
	}

	if req.Stream {
		pr, pw := io.Pipe()
		go streamEvents(response.Body, pw, req.Model)
		return pr, true, http.StatusOK, nil
	}

	var content, reasoning strings.Builder
	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		event, ok := parseLine(scanner.Text())
		if !ok || event.Kind != "content" {
			continue
		}
		content.WriteString(event.Content)
		reasoning.WriteString(event.ReasoningContent)
	}
	response.Body.Close()
	if err := scanner.Err(); err != nil {
		return errorBody(http.StatusBadGateway, "read Venice stream: "+err.Error(), "upstream_error"), false, http.StatusBadGateway, nil
	}

	message := map[string]interface{}{"role": "assistant", "content": content.String()}
	if reasoning.Len() > 0 {
		message["reasoning_content"] = reasoning.String()
	}
	body, _ := json.Marshal(map[string]interface{}{
		"id":      "chatcmpl-venice-" + randomRequestID(),
		"object":  "chat.completion",
		"created": p.now().Unix(),
		"model":   req.Model,
		"choices": []interface{}{map[string]interface{}{
			"index":         0,
			"message":       message,
			"finish_reason": "stop",
		}},
	})
	return io.NopCloser(bytes.NewReader(body)), false, http.StatusOK, nil
}

func parseLine(line string) (veniceEvent, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return veniceEvent{}, false
	}
	var event veniceEvent
	if err := json.Unmarshal([]byte(trimmed), &event); err != nil {
		return veniceEvent{}, false
	}
	return event, true
}

func streamEvents(body io.ReadCloser, pw *io.PipeWriter, model string) {
	defer body.Close()
	defer pw.Close()

	write := func(delta map[string]interface{}, finish interface{}) bool {
		chunk, err := json.Marshal(map[string]interface{}{
			"id":      "chatcmpl-venice-stream",
			"object":  "chat.completion.chunk",
			"created": time.Now().Unix(),
			"model":   model,
			"choices": []interface{}{map[string]interface{}{
				"index":         0,
				"delta":         delta,
				"finish_reason": finish,
			}},
		})
		if err != nil {
			return false
		}
		_, err = fmt.Fprintf(pw, "data: %s\n\n", chunk)
		return err == nil
	}

	if !write(map[string]interface{}{"role": "assistant", "content": ""}, nil) {
		return
	}
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		event, ok := parseLine(scanner.Text())
		if !ok || event.Kind != "content" {
			continue
		}
		if event.Content != "" {
			if !write(map[string]interface{}{"content": event.Content}, nil) {
				return
			}
		} else if event.ReasoningContent != "" {
			if !write(map[string]interface{}{"reasoning_content": event.ReasoningContent}, nil) {
				return
			}
		}
	}
	if !write(map[string]interface{}{}, "stop") {
		return
	}
	_, _ = io.WriteString(pw, "data: [DONE]\n\n")
}

func errorBody(status int, message, kind string) io.ReadCloser {
	payload, _ := json.Marshal(map[string]interface{}{
		"error": map[string]interface{}{"message": message, "type": kind, "code": status},
	})
	return io.NopCloser(bytes.NewReader(payload))
}

func (p *Provider) Models(context.Context) ([]providers.ModelInfo, error) {
	return nil, fmt.Errorf("venice model list is provided by the catalog")
}

func (p *Provider) Embeddings(context.Context, *providers.EmbeddingRequest) (*providers.EmbeddingResponse, error) {
	return nil, fmt.Errorf("venice web API does not expose embeddings")
}
