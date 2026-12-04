// Package stdio carries chat over a provider's local app-server process. The
// adapters spawn the tool's CLI in its stdio mode and exchange line-delimited
// JSON-RPC 2.0: one request per turn, streamed result frames until a done
// frame, and an error frame that becomes a typed error. The child is always
// killed and reaped, so a turn never leaves a zombie behind.
package stdio

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
)

// Config names the provider and, optionally, overrides where its app-server
// binary lives (a caller-set path, useful for non-standard installs and tests).
type Config struct {
	ID      string
	Command string
	Args    []string
	Env     []string
}

// Transport describes how to start one tool's app-server.
type Transport struct {
	Command string
	Args    []string
}

// transports are the documented stdio entry points of each supported tool.
var transports = map[string]Transport{
	"auggie":            {Command: "auggie", Args: []string{"app-server", "--stdio"}},
	"codex-app-server":  {Command: "codex", Args: []string{"app-server", "--stdio"}},
	"minimax-code":      {Command: "minimax", Args: []string{"code", "--stdio"}},
	"zcode":             {Command: "zcode", Args: []string{"app-server", "--stdio"}},
	"devin-cli":         {Command: "devin", Args: []string{"acp", "--agent-type", "summarizer"}},
	"devin-cli-agentic": {Command: "devin", Args: []string{"acp", "--agent-type", "summarizer"}},
}

// ErrBinaryMissing marks the actionable "install the CLI" failure.
var ErrBinaryMissing = errors.New("app-server binary not found")

// ErrorFrame is a JSON-RPC error returned by the tool.
type ErrorFrame struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *ErrorFrame) Error() string {
	return fmt.Sprintf("app-server error %d: %s", e.Code, e.Message)
}

type Provider struct {
	cfg       Config
	transport Transport
	mu        sync.RWMutex
	health    bool
	nextID    int64
}

// New builds an adapter for one stdio provider. A missing transport mapping is
// not silently turned into a generic process: the provider knows no such wire.
func New(cfg Config) *Provider {
	transport := transports[cfg.ID]
	if cfg.Command != "" {
		transport.Command = cfg.Command
	}
	if len(cfg.Args) > 0 {
		transport.Args = cfg.Args
	}
	_, err := exec.LookPath(transport.Command)
	return &Provider{cfg: cfg, transport: transport, health: err == nil}
}

func (p *Provider) ID() string   { return p.cfg.ID }
func (p *Provider) Type() string { return "stdio" }

func (p *Provider) Models(context.Context) ([]providers.ModelInfo, error) {
	return nil, fmt.Errorf("%s models are listed by the catalog", p.cfg.ID)
}

func (p *Provider) Embeddings(context.Context, *providers.EmbeddingRequest) (*providers.EmbeddingResponse, error) {
	return nil, fmt.Errorf("%s does not serve embeddings", p.cfg.ID)
}

// SetAccountKey is a no-op: stdio providers authenticate as the local user.
func (p *Provider) SetAccountKey(string, string) {}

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

// ChatCompletion spawns the app-server, sends exactly one JSON-RPC request and
// assembles the streamed result frames into an OpenAI-shaped body (or SSE).
func (p *Provider) ChatCompletion(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	if p.transport.Command == "" {
		return nil, false, 500, fmt.Errorf("%s has no stdio transport mapping", p.cfg.ID)
	}
	if _, err := exec.LookPath(p.transport.Command); err != nil {
		p.setHealthy(false)
		return nil, false, 503, fmt.Errorf("%w: %q is required for %s; install it or set its command, then retry",
			ErrBinaryMissing, p.transport.Command, p.cfg.ID)
	}

	command := exec.CommandContext(ctx, p.transport.Command, p.transport.Args...)
	if len(p.cfg.Env) > 0 {
		command.Env = append(os.Environ(), p.cfg.Env...)
	}
	stdin, err := command.StdinPipe()
	if err != nil {
		return nil, false, 500, err
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		return nil, false, 500, err
	}
	var stderr strings.Builder
	command.Stderr = &stderr
	if err := command.Start(); err != nil {
		p.setHealthy(false)
		return nil, false, 502, fmt.Errorf("%s app-server failed to start: %w", p.cfg.ID, err)
	}
	p.setHealthy(true)
	// Deterministic cleanup: close the pipe, kill the child, then wait so the
	// process is reaped even when the turn aborts mid-stream.
	defer func() {
		_ = stdin.Close()
		if command.Process != nil {
			_ = command.Process.Kill()
		}
		_ = command.Wait()
	}()

	if strings.HasPrefix(p.cfg.ID, "devin-cli") {
		return p.acpTurn(ctx, req, stdin, stdout)
	}

	id := atomic.AddInt64(&p.nextID, 1)
	request := map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "chat.completions",
		"params": map[string]interface{}{
			"model":    req.Model,
			"messages": req.Messages,
			"stream":   req.Stream,
		},
	}
	encoded, _ := json.Marshal(request)
	if _, err := stdin.Write(append(encoded, '\n')); err != nil {
		return nil, false, 502, fmt.Errorf("%s could not write request: %w", p.cfg.ID, err)
	}

	collector := newCollector(p.cfg.ID, req.Model)
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var frame struct {
			ID     interface{} `json:"id"`
			Result struct {
				Content string `json:"content"`
				Delta   string `json:"delta"`
				Done    bool   `json:"done"`
				Model   string `json:"model"`
			} `json:"result"`
			Error *ErrorFrame `json:"error"`
		}
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			return nil, false, 502, fmt.Errorf("%s sent an unreadable frame: %w", p.cfg.ID, err)
		}
		if frame.Error != nil {
			return nil, false, 502, frame.Error
		}
		if frame.Result.Delta != "" {
			collector.append(frame.Result.Delta)
		}
		if frame.Result.Content != "" {
			collector.append(frame.Result.Content)
		}
		if frame.Result.Done {
			collector.finish()
			break
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, false, 502, fmt.Errorf("%s stream failed: %w", p.cfg.ID, err)
	}
	if !collector.done {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return nil, false, 502, fmt.Errorf("%s app-server exited without a done frame: %s", p.cfg.ID, detail)
		}
		return nil, false, 502, fmt.Errorf("%s app-server exited without a done frame", p.cfg.ID)
	}
	if req.Stream {
		return io.NopCloser(strings.NewReader(collector.sse())), true, 200, nil
	}
	body, err := collector.json()
	if err != nil {
		return nil, false, 500, err
	}
	return io.NopCloser(strings.NewReader(body)), false, 200, nil
}

// WaitForExit blocks until the child has been reaped, which keeps tests and
// callers able to assert the process is really gone.
func waitTimeout(command *exec.Cmd, timeout time.Duration) error {
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(timeout):
		return fmt.Errorf("process did not exit within %s", timeout)
	}
}
