package stdio

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/ziuus/goroute/pkg/providers"
)

// acpTurn drives the Devin CLI's ACP JSON-RPC session: initialize, open a
// session, then send the prompt and collect agent_message_chunk updates until
// the turn ends. This is the wire `devin acp --agent-type summarizer` speaks.
func (p *Provider) acpTurn(ctx context.Context, req *providers.ChatRequest, stdin io.Writer, stdout io.Reader) (io.ReadCloser, bool, int, error) {
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	write := func(id int, method string, params interface{}) error {
		encoded, _ := json.Marshal(map[string]interface{}{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		_, err := stdin.Write(append(encoded, '\n'))
		return err
	}
	read := func() (map[string]interface{}, error) {
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			frame := map[string]interface{}{}
			if json.Unmarshal([]byte(line), &frame) != nil {
				continue
			}
			return frame, nil
		}
		if err := scanner.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%s app-server closed the session", p.cfg.ID)
	}

	if err := write(1, "initialize", map[string]interface{}{"protocolVersion": 1, "clientCapabilities": map[string]interface{}{}}); err != nil {
		return nil, false, 502, err
	}
	if _, err := read(); err != nil {
		return nil, false, 502, err
	}

	if err := write(2, "session/new", map[string]interface{}{"cwd": "", "mcpServers": []interface{}{}}); err != nil {
		return nil, false, 502, err
	}
	frame, err := read()
	if err != nil {
		return nil, false, 502, err
	}
	if failure := rpcError(frame); failure != nil {
		return nil, false, 502, failure
	}
	session := ""
	if result, ok := frame["result"].(map[string]interface{}); ok {
		session, _ = result["sessionId"].(string)
	}
	if session == "" {
		return nil, false, 502, fmt.Errorf("%s session/new returned no sessionId", p.cfg.ID)
	}

	prompt := lastUserText(req.Messages)
	if err := write(3, "session/prompt", map[string]interface{}{
		"sessionId": session,
		"prompt":    []interface{}{map[string]interface{}{"type": "text", "text": prompt}},
	}); err != nil {
		return nil, false, 502, err
	}

	collector := newCollector(p.cfg.ID, req.Model)
	for {
		if err := ctx.Err(); err != nil {
			return nil, false, 504, err
		}
		frame, err := read()
		if err != nil {
			return nil, false, 502, err
		}
		if failure := rpcError(frame); failure != nil {
			return nil, false, 502, failure
		}
		if params, ok := frame["params"].(map[string]interface{}); ok {
			if update, ok := params["update"].(map[string]interface{}); ok {
				if kind, _ := update["sessionUpdate"].(string); kind == "agent_message_chunk" {
					if content, ok := update["content"].(map[string]interface{}); ok {
						if text, ok := content["text"].(string); ok {
							collector.append(text)
						}
					}
				}
				if reason, ok := update["stopReason"].(string); ok && reason != "" {
					break
				}
			}
		}
		if result, ok := frame["result"].(map[string]interface{}); ok {
			if reason, ok := result["stopReason"].(string); ok && reason != "" {
				break
			}
		}
	}
	collector.finish()
	if req.Stream {
		return io.NopCloser(strings.NewReader(collector.sse())), true, 200, nil
	}
	body, err := collector.json()
	if err != nil {
		return nil, false, 500, err
	}
	return io.NopCloser(strings.NewReader(body)), false, 200, nil
}

func rpcError(frame map[string]interface{}) error {
	raw, ok := frame["error"]
	if !ok || raw == nil {
		return nil
	}
	encoded, _ := json.Marshal(raw)
	var failure ErrorFrame
	if json.Unmarshal(encoded, &failure) == nil && failure.Message != "" {
		return &failure
	}
	return fmt.Errorf("app-server error: %s", encoded)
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
