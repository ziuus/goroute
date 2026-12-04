package stdio

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
)

const fixture = "testdata/fakebins/fake-app-server.sh"

func newFake(t *testing.T, mode string) (Config, string) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "requests.log")
	return Config{
		ID:      "auggie",
		Command: fixture,
		Env:     []string{"FAKE_MODE=" + mode, "FAKE_LOG=" + log},
	}, log
}

func userRequest(stream bool) *providers.ChatRequest {
	return &providers.ChatRequest{
		Model:    "fake-model",
		Stream:   stream,
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	}
}

// The adapter sends exactly one JSON-RPC request line with the normalized chat
// payload, and assembles the streamed result frames into one completion.
func TestStdioSendsExactRequestAndAssemblesResult(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture is a POSIX shell script")
	}
	cfg, log := newFake(t, "happy")
	provider := New(cfg)

	body, stream, status, err := provider.ChatCompletion(context.Background(), userRequest(false))
	if err != nil || status != 200 || stream {
		t.Fatalf("status=%d stream=%v err=%v", status, stream, err)
	}
	defer body.Close()
	raw, _ := io.ReadAll(body)

	var sent struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int    `json:"id"`
		Method  string `json:"method"`
		Params  struct {
			Model    string                   `json:"model"`
			Messages []map[string]interface{} `json:"messages"`
			Stream   bool                     `json:"stream"`
		} `json:"params"`
	}
	line, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("request was not logged: %v", err)
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(line))), &sent); err != nil {
		t.Fatalf("request line %q: %v", line, err)
	}
	if sent.JSONRPC != "2.0" || sent.ID != 1 || sent.Method != "chat.completions" ||
		sent.Params.Model != "fake-model" || len(sent.Params.Messages) != 1 || sent.Params.Stream {
		t.Errorf("request = %s", line)
	}

	var completion struct {
		Object  string `json:"object"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &completion); err != nil {
		t.Fatalf("body %s: %v", raw, err)
	}
	if completion.Object != "chat.completion" || len(completion.Choices) != 1 ||
		completion.Choices[0].Message.Content != "hello" || completion.Choices[0].FinishReason != "stop" {
		t.Errorf("completion = %s", raw)
	}
}

// Multiple turns use increasing JSON-RPC ids and arrive in order.
func TestStdioOrdersRequests(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture is a POSIX shell script")
	}
	cfg, log := newFake(t, "happy")
	provider := New(cfg)
	for i := 0; i < 2; i++ {
		body, _, _, err := provider.ChatCompletion(context.Background(), userRequest(false))
		if err != nil {
			t.Fatalf("turn %d: %v", i, err)
		}
		body.Close()
	}
	raw, _ := os.ReadFile(log)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("logged %d requests: %q", len(lines), raw)
	}
	for index, line := range lines {
		var sent struct {
			ID int `json:"id"`
		}
		_ = json.Unmarshal([]byte(line), &sent)
		if sent.ID != index+1 {
			t.Errorf("line %d id = %d", index, sent.ID)
		}
	}
}

// A streamed turn emits OpenAI SSE chunks ending with [DONE].
func TestStdioStreamsSSE(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture is a POSIX shell script")
	}
	cfg, _ := newFake(t, "happy")
	body, stream, status, err := New(cfg).ChatCompletion(context.Background(), userRequest(true))
	if err != nil || status != 200 || !stream {
		t.Fatalf("status=%d stream=%v err=%v", status, stream, err)
	}
	defer body.Close()
	raw, _ := io.ReadAll(body)
	text := string(raw)
	if !strings.Contains(text, `"content":"hel"`) || !strings.Contains(text, `"content":"lo"`) ||
		!strings.Contains(text, `"finish_reason":"stop"`) || !strings.HasSuffix(text, "data: [DONE]\n\n") {
		t.Errorf("sse = %s", text)
	}
}

// An error frame becomes a typed *ErrorFrame, not a generic failure.
func TestStdioPropagatesErrorFrame(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture is a POSIX shell script")
	}
	cfg, _ := newFake(t, "error")
	_, _, _, err := New(cfg).ChatCompletion(context.Background(), userRequest(false))
	var frame *ErrorFrame
	if !errors.As(err, &frame) || frame.Code != 42 || frame.Message != "boom" {
		t.Fatalf("err = %v", err)
	}
}

// A missing binary is an actionable reject, not a silent failure.
func TestStdioMissingBinary(t *testing.T) {
	provider := New(Config{ID: "zcode", Command: "/nonexistent/goroute-app-server"})
	_, _, status, err := provider.ChatCompletion(context.Background(), userRequest(false))
	if !errors.Is(err, ErrBinaryMissing) || status != 503 {
		t.Fatalf("status=%d err=%v", status, err)
	}
	if !strings.Contains(err.Error(), "install it or set its command") {
		t.Errorf("error is not actionable: %v", err)
	}
}

// The spawned process is killed and reaped before the turn returns.
func TestStdioReapsChild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture is a POSIX shell script")
	}
	pidfile := filepath.Join(t.TempDir(), "pid")
	cfg := Config{ID: "auggie", Command: fixture, Env: []string{"FAKE_PIDFILE=" + pidfile}}
	body, _, _, err := New(cfg).ChatCompletion(context.Background(), userRequest(false))
	if err != nil {
		t.Fatalf("turn: %v", err)
	}
	body.Close()

	raw, err := os.ReadFile(pidfile)
	if err != nil {
		t.Fatalf("pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("pid %q: %v", raw, err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("child %d is still alive after the turn: %v", pid, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Devin CLI runs the ACP session: initialize, session/new, then the prompt in
// one text block, and the agent_message_chunk updates become the answer.
func TestDevinCLIAcpSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture is a POSIX shell script")
	}
	log := filepath.Join(t.TempDir(), "acp.log")
	cfg := Config{ID: "devin-cli", Command: "testdata/fakebins/fake-acp.sh", Env: []string{"FAKE_LOG=" + log}}
	body, stream, status, err := New(cfg).ChatCompletion(context.Background(), userRequest(false))
	if err != nil || status != 200 || stream {
		t.Fatalf("status=%d stream=%v err=%v", status, stream, err)
	}
	defer body.Close()
	raw, _ := io.ReadAll(body)

	lines, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("request log: %v", err)
	}
	frames := strings.Split(strings.TrimSpace(string(lines)), "\n")
	if len(frames) != 3 {
		t.Fatalf("sent %d frames: %q", len(frames), lines)
	}
	for index, method := range []string{"initialize", "session/new", "session/prompt"} {
		var sent struct {
			JSONRPC string                 `json:"jsonrpc"`
			Method  string                 `json:"method"`
			Params  map[string]interface{} `json:"params"`
		}
		if err := json.Unmarshal([]byte(frames[index]), &sent); err != nil {
			t.Fatalf("frame %d %q: %v", index, frames[index], err)
		}
		if sent.JSONRPC != "2.0" || sent.Method != method {
			t.Errorf("frame %d = %s", index, frames[index])
		}
		if method == "session/prompt" {
			if sent.Params["sessionId"] != "sess-1" {
				t.Errorf("sessionId = %v", sent.Params["sessionId"])
			}
			blocks, _ := sent.Params["prompt"].([]interface{})
			if len(blocks) != 1 {
				t.Fatalf("prompt blocks = %v", sent.Params["prompt"])
			}
			block, _ := blocks[0].(map[string]interface{})
			if block["type"] != "text" || block["text"] != "hi" {
				t.Errorf("prompt block = %v", block)
			}
		}
	}
	if !strings.Contains(string(raw), `"content":"ACP"`) {
		t.Errorf("completion = %s", raw)
	}
}

// An ACP error frame surfaces as the typed ErrorFrame.
func TestDevinCLIAcpErrorFrame(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture is a POSIX shell script")
	}
	cfg := Config{ID: "devin-cli-agentic", Command: "testdata/fakebins/fake-acp.sh", Env: []string{"FAKE_MODE=error"}}
	_, _, _, err := New(cfg).ChatCompletion(context.Background(), userRequest(false))
	var frame *ErrorFrame
	if !errors.As(err, &frame) || frame.Message != "no session" {
		t.Fatalf("err = %v", err)
	}
}
