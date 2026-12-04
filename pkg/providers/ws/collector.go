package ws

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// collector translates socket events into OpenAI-shaped output. Every delta is
// kept so the same events can be replayed as SSE or assembled into one body.
type collector struct {
	id      string
	model   string
	created int64
	text    strings.Builder
	deltas  []string
	done    bool
}

func newCollector(id, model string) *collector {
	return &collector{id: id, model: model, created: time.Now().Unix()}
}

func (c *collector) append(delta string) {
	if delta == "" {
		return
	}
	c.deltas = append(c.deltas, delta)
	c.text.WriteString(delta)
}

func (c *collector) finish() { c.done = true }

func (c *collector) completionID() string {
	return fmt.Sprintf("chatcmpl-%s-%d", c.id, c.created)
}

func (c *collector) chunk(delta map[string]interface{}, finish interface{}) map[string]interface{} {
	return map[string]interface{}{
		"id":      c.completionID(),
		"object":  "chat.completion.chunk",
		"created": c.created,
		"model":   c.model,
		"choices": []interface{}{map[string]interface{}{
			"index":         0,
			"delta":         delta,
			"finish_reason": finish,
		}},
	}
}

// sse renders every collected delta as a chat.completion.chunk event plus the
// terminal [DONE] marker.
func (c *collector) sse() string {
	var out strings.Builder
	write := func(payload map[string]interface{}) {
		encoded, _ := json.Marshal(payload)
		out.WriteString("data: ")
		out.Write(encoded)
		out.WriteString("\n\n")
	}
	write(c.chunk(map[string]interface{}{"role": "assistant"}, nil))
	for _, delta := range c.deltas {
		write(c.chunk(map[string]interface{}{"content": delta}, nil))
	}
	write(c.chunk(map[string]interface{}{}, "stop"))
	out.WriteString("data: [DONE]\n\n")
	return out.String()
}

func (c *collector) json() (string, error) {
	payload := map[string]interface{}{
		"id":      c.completionID(),
		"object":  "chat.completion",
		"created": c.created,
		"model":   c.model,
		"choices": []interface{}{map[string]interface{}{
			"index":         0,
			"message":       map[string]interface{}{"role": "assistant", "content": c.text.String()},
			"finish_reason": "stop",
		}},
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}
