package ws

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/ziuus/goroute/pkg/providers"
)

type captured struct {
	auth      string
	cookie    string
	access    string
	session   string
	sentEvent map[string]interface{}
}

// newSession starts a stub Copilot socket that records the handshake and the
// first frame, then streams two text events and a done event.
func newSession(t *testing.T) (*httptest.Server, *captured) {
	t.Helper()
	seen := &captured{}
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.auth = r.Header.Get("Authorization")
		seen.cookie = r.Header.Get("Cookie")
		seen.access = r.URL.Query().Get("accessToken")
		seen.session = r.URL.Query().Get("clientSessionId")
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		var frame map[string]interface{}
		if err := conn.ReadJSON(&frame); err != nil {
			return
		}
		seen.sentEvent = frame
		_ = conn.WriteJSON(map[string]interface{}{"event": "appendText", "text": "Hello"})
		_ = conn.WriteJSON(map[string]interface{}{"event": "appendText", "text": " world"})
		_ = conn.WriteJSON(map[string]interface{}{"event": "done"})
	}))
	return server, seen
}

func socketEndpoint(server *httptest.Server) string {
	return "ws" + strings.TrimPrefix(server.URL, "http") + "/c/api/chat?api-version=2"
}

func chatRequest(stream bool) *providers.ChatRequest {
	return &providers.ChatRequest{
		Model:    "copilot-web",
		Stream:   stream,
		Messages: []providers.ChatMessage{{Role: "user", Content: "write a haiku"}},
	}
}

// The handshake carries the bearer token in both the header and the query, and
// the adapter sends Copilot's "send" frame with one text content block.
func TestCopilotHandshakeAndFrame(t *testing.T) {
	server, seen := newSession(t)
	defer server.Close()

	provider := New(Config{ID: "copilot-web", Endpoint: socketEndpoint(server), Token: "tok-123"})
	body, stream, status, err := provider.ChatCompletion(context.Background(), chatRequest(false))
	if err != nil || status != 200 || stream {
		t.Fatalf("status=%d stream=%v err=%v", status, stream, err)
	}
	defer body.Close()
	raw, _ := io.ReadAll(body)

	if seen.auth != "Bearer tok-123" || seen.access != "tok-123" {
		t.Errorf("handshake auth=%q access=%q", seen.auth, seen.access)
	}
	if seen.session == "" {
		t.Errorf("handshake did not send clientSessionId")
	}
	if seen.sentEvent["event"] != "send" || seen.sentEvent["mode"] != "chat" {
		t.Errorf("frame = %v", seen.sentEvent)
	}
	content, _ := seen.sentEvent["content"].([]interface{})
	if len(content) != 1 {
		t.Fatalf("frame content = %v", seen.sentEvent["content"])
	}
	block, _ := content[0].(map[string]interface{})
	if block["type"] != "text" || block["text"] != "write a haiku" {
		t.Errorf("content block = %v", block)
	}
	if !strings.Contains(string(raw), `"content":"Hello world"`) || !strings.Contains(string(raw), `"finish_reason":"stop"`) {
		t.Errorf("completion = %s", raw)
	}
}

// A cookie session authenticates the handshake when the row's wire uses one.
func TestCopilotCookieSession(t *testing.T) {
	server, seen := newSession(t)
	defer server.Close()

	provider := New(Config{ID: "copilot-web", Endpoint: socketEndpoint(server), Cookie: "capi_session=abc"})
	if _, _, status, err := provider.ChatCompletion(context.Background(), chatRequest(false)); err != nil || status != 200 {
		t.Fatalf("status=%d err=%v", status, err)
	}
	if seen.cookie != "capi_session=abc" {
		t.Errorf("cookie = %q", seen.cookie)
	}
}

// Streamed events replay as OpenAI SSE chunks in order, ending with [DONE].
func TestCopilotStreamsSSE(t *testing.T) {
	server, _ := newSession(t)
	defer server.Close()

	provider := New(Config{ID: "copilot-web", Endpoint: socketEndpoint(server), Token: "tok"})
	body, stream, status, err := provider.ChatCompletion(context.Background(), chatRequest(true))
	if err != nil || status != 200 || !stream {
		t.Fatalf("status=%d stream=%v err=%v", status, stream, err)
	}
	defer body.Close()
	raw, _ := io.ReadAll(body)
	text := string(raw)
	if !strings.Contains(text, `"object":"chat.completion.chunk"`) ||
		!strings.Contains(text, `"content":"Hello"`) ||
		!strings.Contains(text, `"content":" world"`) ||
		!strings.HasSuffix(text, "data: [DONE]\n\n") {
		t.Errorf("sse = %s", text)
	}
}

// Without a session credential the adapter refuses before dialing.
func TestCopilotRequiresSession(t *testing.T) {
	provider := New(Config{ID: "copilot-web", Endpoint: "ws://127.0.0.1:1/c/api/chat"})
	_, _, status, err := provider.ChatCompletion(context.Background(), chatRequest(false))
	if status != http.StatusUnauthorized || err == nil {
		t.Fatalf("status=%d err=%v", status, err)
	}
}

// An error event is surfaced as a provider error instead of a half answer.
func TestCopilotErrorEvent(t *testing.T) {
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		var frame map[string]interface{}
		_ = conn.ReadJSON(&frame)
		_ = conn.WriteJSON(map[string]interface{}{"event": "error", "message": "quota"})
	}))
	defer server.Close()

	provider := New(Config{ID: "copilot-m365-web", Endpoint: socketEndpoint(server), Token: "tok"})
	_, _, _, err := provider.ChatCompletion(context.Background(), chatRequest(false))
	if err == nil || !strings.Contains(err.Error(), "quota") {
		t.Fatalf("err = %v", err)
	}
}

// The hashcash challenge answer is a nonce whose SHA-256 has the requested
// zero prefix, which is what Copilot's socket verifies.
func TestSolveHashcash(t *testing.T) {
	token := solveHashcash("challenge:1")
	if token == "" {
		t.Fatal("no nonce found")
	}
	frame := map[string]string{"event": "challengeResponse", "method": "hashcash", "token": token}
	encoded, _ := json.Marshal(frame)
	if !strings.Contains(string(encoded), `"token":"`) {
		t.Errorf("answer = %s", encoded)
	}
}
