// Package ws carries chat over a browser-session WebSocket. Copilot's web
// chat and the Microsoft 365 Chathub have no HTTP completion endpoint, so the
// adapter dials their socket, authenticates the handshake and translates the
// streamed events into OpenAI JSON or SSE.
package ws

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/ziuus/goroute/pkg/providers"
)

// Config describes one browser-session socket provider.
type Config struct {
	ID string
	// Endpoint is the socket URL. For Copilot it includes api-version; the
	// adapter appends clientSessionId and accessToken.
	Endpoint string
	// Token authenticates the handshake (bearer header and accessToken query).
	Token string
	// Cookie carries the same session as a cookie when the wire expects it.
	Cookie string
	Mode   string
	Client *http.Client
}

// Provider implements providers.Provider for a socket-backed chat session.
type Provider struct {
	cfg    Config
	client *http.Client
	mu     sync.RWMutex
	health bool
}

func New(cfg Config) *Provider {
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: 120 * time.Second}
	}
	if cfg.Endpoint == "" {
		switch cfg.ID {
		case "copilot-web":
			cfg.Endpoint = "wss://copilot.microsoft.com/c/api/chat?api-version=2"
		case "copilot-m365-web":
			cfg.Endpoint = "wss://substrate.office.com/m365Copilot/Chathub"
		}
	}
	if cfg.Mode == "" {
		cfg.Mode = "chat"
	}
	return &Provider{cfg: cfg, client: cfg.Client, health: cfg.Token != "" || cfg.Cookie != ""}
}

func (p *Provider) ID() string   { return p.cfg.ID }
func (p *Provider) Type() string { return "ws" }

func (p *Provider) Models(context.Context) ([]providers.ModelInfo, error) {
	return nil, fmt.Errorf("%s models are listed by the catalog", p.cfg.ID)
}

func (p *Provider) Embeddings(context.Context, *providers.EmbeddingRequest) (*providers.EmbeddingResponse, error) {
	return nil, fmt.Errorf("%s does not serve embeddings", p.cfg.ID)
}

// SetAccountKey rotates the session credential used for the next dial.
func (p *Provider) SetAccountKey(key, _ string) {
	if key == "" {
		return
	}
	p.mu.Lock()
	p.cfg.Token = key
	p.health = true
	p.mu.Unlock()
}

func (p *Provider) IsHealthy() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.health
}

func (p *Provider) setHealthy(ok bool) {
	p.mu.Lock()
	p.health = ok
	p.mu.Unlock()
}

// ChatCompletion dials the socket, sends one chat frame and translates the
// streamed events. Stream=true returns SSE; otherwise the deltas are assembled
// into one chat.completion body.
func (p *Provider) ChatCompletion(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	if p.cfg.Token == "" && p.cfg.Cookie == "" {
		return nil, false, http.StatusUnauthorized, fmt.Errorf("%s needs a session access token or cookie", p.cfg.ID)
	}
	prompt := lastUserText(req.Messages)
	if prompt == "" {
		return nil, false, http.StatusBadRequest, fmt.Errorf("%s needs a user message", p.cfg.ID)
	}

	conn, resp, err := p.dial(ctx)
	if err != nil {
		status := http.StatusBadGateway
		if resp != nil && resp.StatusCode != 0 {
			status = resp.StatusCode
		}
		return nil, false, status, err
	}
	p.setHealthy(true)
	defer conn.Close()

	if err := p.sendChat(conn, prompt); err != nil {
		return nil, false, http.StatusBadGateway, err
	}

	collector := newCollector(p.cfg.ID, req.Model)
	readErr := p.readEvents(ctx, conn, collector)
	if readErr != nil && collector.text.Len() == 0 {
		return nil, false, http.StatusBadGateway, readErr
	}
	if req.Stream {
		return io.NopCloser(strings.NewReader(collector.sse())), true, http.StatusOK, nil
	}
	body, err := collector.json()
	if err != nil {
		return nil, false, http.StatusBadGateway, err
	}
	return io.NopCloser(strings.NewReader(body)), false, http.StatusOK, nil
}

func (p *Provider) dial(ctx context.Context) (*websocket.Conn, *http.Response, error) {
	endpoint, err := url.Parse(p.socketURL())
	if err != nil {
		return nil, nil, err
	}
	header := http.Header{}
	if p.cfg.Token != "" {
		header.Set("Authorization", "Bearer "+p.cfg.Token)
	}
	if p.cfg.Cookie != "" {
		header.Set("Cookie", p.cfg.Cookie)
	}
	header.Set("User-Agent", "Mozilla/5.0 (compatible; GoRoute)")
	dialer := websocket.Dialer{HandshakeTimeout: 20 * time.Second, Proxy: http.ProxyFromEnvironment}
	conn, resp, err := dialer.DialContext(ctx, endpoint.String(), header)
	if err != nil {
		p.setHealthy(false)
		return nil, resp, fmt.Errorf("%s handshake failed: %w", p.cfg.ID, err)
	}
	return conn, resp, nil
}

// socketURL adds the per-session fields both browser clients send: a random
// client session id and, for Copilot, the access token as a query parameter.
func (p *Provider) socketURL() string {
	parsed, err := url.Parse(p.cfg.Endpoint)
	if err != nil {
		return p.cfg.Endpoint
	}
	query := parsed.Query()
	if query.Get("clientSessionId") == "" {
		query.Set("clientSessionId", randomID())
	}
	if p.cfg.Token != "" {
		query.Set("accessToken", p.cfg.Token)
		query.Set("access_token", p.cfg.Token)
	}
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

func randomID() string {
	buffer := make([]byte, 16)
	if _, err := rand.Read(buffer); err != nil {
		return "goroute-session"
	}
	return hex.EncodeToString(buffer)
}

// sendChat writes the frame Copilot's browser client sends: a "send" event
// carrying one text content block.
func (p *Provider) sendChat(conn *websocket.Conn, prompt string) error {
	frame := map[string]interface{}{
		"event":          "send",
		"conversationId": randomID(),
		"content":        []interface{}{map[string]interface{}{"type": "text", "text": prompt}},
		"mode":           p.cfg.Mode,
	}
	if err := conn.WriteJSON(frame); err != nil {
		return fmt.Errorf("%s could not send chat frame: %w", p.cfg.ID, err)
	}
	return nil
}

// readEvents consumes server frames until the terminal event, a close, or the
// context ends. Event shapes follow the Copilot web protocol.
func (p *Provider) readEvents(ctx context.Context, conn *websocket.Conn, collector *collector) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, payload, err := conn.ReadMessage()
		if err != nil {
			if collector.done {
				return nil
			}
			return fmt.Errorf("%s socket closed before the answer completed: %w", p.cfg.ID, err)
		}
		var event struct {
			Event     string          `json:"event"`
			Type      string          `json:"type"`
			Text      string          `json:"text"`
			Message   string          `json:"message"`
			Method    string          `json:"method"`
			Parameter string          `json:"parameter"`
			Data      json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(payload, &event); err != nil {
			continue
		}
		kind := event.Event
		if kind == "" {
			kind = event.Type
		}
		switch kind {
		case "challenge":
			if event.Method == "hashcash" {
				token := solveHashcash(event.Parameter)
				answer, _ := json.Marshal(map[string]interface{}{
					"event": "challengeResponse", "token": token, "method": "hashcash",
				})
				if err := conn.WriteMessage(websocket.TextMessage, answer); err != nil {
					return fmt.Errorf("%s could not answer challenge: %w", p.cfg.ID, err)
				}
				continue
			}
			return fmt.Errorf("%s requires %q verification; use an authenticated session", p.cfg.ID, event.Method)
		case "appendText", "replaceText":
			collector.append(event.Text)
		case "done", "completed", "message":
			if kind == "message" && event.Text != "" {
				collector.append(event.Text)
			}
			collector.finish()
			return nil
		case "error":
			message := event.Message
			if message == "" {
				message = "session error"
			}
			return fmt.Errorf("%s returned an error frame: %s", p.cfg.ID, message)
		}
	}
}

// solveHashcash brute-forces the nonce Copilot's challenge expects: the first
// integer whose hex SHA-256 of parameter+nonce has the requested leading zeros.
func solveHashcash(parameter string) string {
	parts := strings.SplitN(parameter, ":", 2)
	if len(parts) < 2 {
		return ""
	}
	difficulty := 0
	fmt.Sscanf(parts[1], "%d", &difficulty)
	if difficulty <= 0 {
		difficulty = 1
	}
	prefix := strings.Repeat("0", difficulty)
	for nonce := 0; nonce < 5_000_000; nonce++ {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s%d", parts[0], nonce)))
		if strings.HasPrefix(hex.EncodeToString(sum[:]), prefix) {
			return fmt.Sprintf("%d", nonce)
		}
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
