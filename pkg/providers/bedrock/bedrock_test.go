package bedrock

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ziuus/goroute/pkg/providers"
)

func chatRequest(stream bool) *providers.ChatRequest {
	maxTokens := 256
	temperature := 0.2
	return &providers.ChatRequest{
		Model:       "anthropic.claude-sonnet-4-5",
		Stream:      stream,
		MaxTokens:   &maxTokens,
		Temperature: &temperature,
		Messages: []providers.ChatMessage{
			{Role: "system", Content: "be brief"},
			{Role: "user", Content: []interface{}{
				map[string]interface{}{"type": "text", "text": "what is this?"},
				map[string]interface{}{"type": "image_url", "image_url": map[string]interface{}{
					"url": "data:image/jpeg;base64,AAAA",
				}},
			}},
			{Role: "assistant", Content: "", ToolCalls: []interface{}{
				map[string]interface{}{
					"id":   "call.abc/1",
					"type": "function",
					"function": map[string]interface{}{
						"name":      "lookup",
						"arguments": `{"q":"x"}`,
					},
				},
			}},
			{Role: "tool", ToolCallID: "call.abc/1", Content: "found it"},
		},
		Tools: []interface{}{
			map[string]interface{}{"type": "function", "function": map[string]interface{}{
				"name":        "lookup",
				"description": "look something up",
				"parameters":  map[string]interface{}{"type": "object"},
			}},
		},
	}
}

// A SigV4 credential must sign the Converse request against the regional
// bedrock-runtime host and send Converse content blocks, not OpenAI messages.
func TestConverseRequestIsSigV4SignedAndConverted(t *testing.T) {
	var gotPath, gotAuth, gotDate string
	var body map[string]interface{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		gotAuth = r.Header.Get("Authorization")
		gotDate = r.Header.Get("X-Amz-Date")
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"output":{"message":{"role":"assistant","content":[
				{"text":"answer "},
				{"toolUse":{"toolUseId":"call_abc_1","name":"lookup","input":{"q":"x"}}}
			]}},
			"stopReason":"tool_use",
			"usage":{"inputTokens":10,"outputTokens":5,"totalTokens":15,"cacheReadInputTokens":2,"cacheWriteInputTokens":1}
		}`))
	}))
	defer upstream.Close()

	key := `{"access_key_id":"AKID","secret_access_key":"secret","region":"eu-west-2"}`
	provider := NewProvider("bedrock", upstream.URL, []string{key}, nil)
	reader, stream, status, err := provider.ChatCompletion(context.Background(), chatRequest(false))
	if err != nil || stream || status != http.StatusOK {
		t.Fatalf("err=%v stream=%v status=%d", err, stream, status)
	}
	defer reader.Close()

	if gotPath != "/model/anthropic.claude-sonnet-4-5/converse" {
		t.Errorf("upstream path = %q", gotPath)
	}
	if !strings.HasPrefix(gotAuth, "AWS4-HMAC-SHA256 Credential=AKID/") ||
		!strings.Contains(gotAuth, "/eu-west-2/bedrock/aws4_request") {
		t.Errorf("request was not signed for eu-west-2/bedrock: %q", gotAuth)
	}
	if gotDate == "" {
		t.Error("SigV4 request is missing X-Amz-Date")
	}

	system, _ := body["system"].([]interface{})
	if len(system) != 1 {
		t.Fatalf("system blocks = %v", body["system"])
	}
	if text, _ := system[0].(map[string]interface{})["text"].(string); text != "be brief" {
		t.Errorf("system text = %q", text)
	}
	inference, _ := body["inferenceConfig"].(map[string]interface{})
	if inference["maxTokens"] != float64(256) || inference["temperature"] != 0.2 {
		t.Errorf("inferenceConfig = %v", inference)
	}
	toolConfig, _ := body["toolConfig"].(map[string]interface{})
	if tools, _ := toolConfig["tools"].([]interface{}); len(tools) != 1 {
		t.Errorf("toolConfig = %v", body["toolConfig"])
	}

	messages, _ := body["messages"].([]interface{})
	if len(messages) != 3 {
		t.Fatalf("messages = %d, want user/assistant/tool-result: %v", len(messages), messages)
	}
	firstUser := messages[0].(map[string]interface{})
	if firstUser["role"] != "user" {
		t.Errorf("first role = %v", firstUser["role"])
	}
	blocks := firstUser["content"].([]interface{})
	image, _ := blocks[1].(map[string]interface{})["image"].(map[string]interface{})
	if image == nil || image["format"] != "jpeg" {
		t.Fatalf("image block not converted to Converse bytes: %v", blocks[1])
	}
	source, _ := image["source"].(map[string]interface{})
	if source["bytes"] != "AAAA" {
		t.Errorf("image bytes = %v", source["bytes"])
	}

	assistant := messages[1].(map[string]interface{})
	toolUse, _ := assistant["content"].([]interface{})[0].(map[string]interface{})["toolUse"].(map[string]interface{})
	if toolUse == nil {
		t.Fatalf("assistant turn has no toolUse block: %v", assistant)
	}
	if toolUse["toolUseId"] != "call_abc_1" {
		t.Errorf("toolUseId = %v, want a Converse-safe id", toolUse["toolUseId"])
	}

	result := messages[2].(map[string]interface{})
	resultBlock, _ := result["content"].([]interface{})[0].(map[string]interface{})["toolResult"].(map[string]interface{})
	if resultBlock == nil || resultBlock["toolUseId"] != toolUse["toolUseId"] {
		t.Errorf("toolResult does not answer the toolUse: %v", result)
	}

	raw, _ := io.ReadAll(reader)
	var completion struct {
		Choices []struct {
			Message struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Name string `json:"name"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage map[string]float64 `json:"usage"`
	}
	if err := json.Unmarshal(raw, &completion); err != nil {
		t.Fatalf("response is not OpenAI JSON: %v (%s)", err, raw)
	}
	choice := completion.Choices[0]
	if choice.Message.Content != "answer " || choice.FinishReason != "tool_calls" {
		t.Errorf("choice = %+v", choice)
	}
	if len(choice.Message.ToolCalls) != 1 || choice.Message.ToolCalls[0].Function.Name != "lookup" {
		t.Errorf("tool calls = %+v", choice.Message.ToolCalls)
	}
	if completion.Usage["prompt_tokens"] != 13 { // inputTokens + cache read + cache write
		t.Errorf("prompt_tokens = %v, want 13 (cached tokens included)", completion.Usage["prompt_tokens"])
	}
}

// A plain Bedrock API key is a bearer credential, matching OmniRoute's
// httpBearerAuth preference, and must not produce SigV4 headers.
func TestAPIKeyUsesBearerAuth(t *testing.T) {
	var gotAuth, gotAMZ string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotAMZ = r.Header.Get("X-Amz-Date")
		_, _ = w.Write([]byte(`{"output":{"message":{"content":[{"text":"ok"}]}},"stopReason":"end_turn","usage":{"inputTokens":1,"outputTokens":1,"totalTokens":2}}`))
	}))
	defer upstream.Close()

	provider := NewProvider("bedrock", upstream.URL, []string{"bedrock-api-key"}, nil)
	reader, _, status, err := provider.ChatCompletion(context.Background(), &providers.ChatRequest{
		Model:    "amazon.nova-lite-v1:0",
		Messages: []providers.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil || status != http.StatusOK {
		t.Fatalf("err=%v status=%d", err, status)
	}
	reader.Close()
	if gotAuth != "Bearer bedrock-api-key" {
		t.Errorf("Authorization = %q", gotAuth)
	}
	if gotAMZ != "" {
		t.Errorf("bearer credential must not be SigV4-signed, got X-Amz-Date %q", gotAMZ)
	}
}

// ConverseStream is AWS event-stream framing; the adapter must translate it
// into OpenAI chat-completion chunks including tool arguments and usage.
func TestConverseStreamIsTranslatedToSSE(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/converse-stream") {
			t.Errorf("streaming request path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		frames := [][]byte{
			eventFrame("messageStart", []byte(`{"messageStart":{"role":"assistant"}}`)),
			eventFrame("contentBlockDelta", []byte(`{"contentBlockDelta":{"contentBlockIndex":0,"delta":{"text":"Hel"}}}`)),
			eventFrame("contentBlockDelta", []byte(`{"contentBlockDelta":{"contentBlockIndex":0,"delta":{"text":"lo"}}}`)),
			eventFrame("contentBlockStart", []byte(`{"contentBlockStart":{"contentBlockIndex":1,"start":{"toolUse":{"toolUseId":"toolu_1","name":"lookup"}}}}`)),
			eventFrame("contentBlockDelta", []byte(`{"contentBlockDelta":{"contentBlockIndex":1,"delta":{"toolUse":{"input":"{\"q\""}}}}`)),
			eventFrame("contentBlockDelta", []byte(`{"contentBlockDelta":{"contentBlockIndex":1,"delta":{"toolUse":{"input":":\"x\"}"}}}}`)),
			eventFrame("messageStop", []byte(`{"messageStop":{"stopReason":"tool_use"}}`)),
			eventFrame("metadata", []byte(`{"metadata":{"usage":{"inputTokens":10,"outputTokens":5,"totalTokens":15,"cacheReadInputTokens":2}}}`)),
		}
		for _, frame := range frames {
			_, _ = w.Write(frame)
		}
	}))
	defer upstream.Close()

	provider := NewProvider("bedrock", upstream.URL, []string{"key"}, nil)
	reader, stream, status, err := provider.ChatCompletion(context.Background(), chatRequest(true))
	if err != nil || !stream || status != http.StatusOK {
		t.Fatalf("err=%v stream=%v status=%d", err, stream, status)
	}
	raw, _ := io.ReadAll(reader)
	reader.Close()
	output := string(raw)

	for _, want := range []string{
		`"role":"assistant"`,
		`"content":"Hel"`,
		`"content":"lo"`,
		`"name":"lookup"`,
		`"arguments":"{\"q\""`,
		`"arguments":":\"x\"}"`,
		`"finish_reason":"tool_calls"`,
		`"prompt_tokens":12`,
		"data: [DONE]",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("stream is missing %s\n%s", want, output)
		}
	}
}

// The provider's own error payload and status are relayed, never replaced by a
// fabricated completion.
func TestUpstreamErrorIsPassedThrough(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"message":"ThrottlingException"}`))
	}))
	defer upstream.Close()

	provider := NewProvider("bedrock", upstream.URL, []string{"key"}, nil)
	reader, stream, status, err := provider.ChatCompletion(context.Background(), chatRequest(false))
	if err != nil || stream || status != http.StatusTooManyRequests {
		t.Fatalf("err=%v stream=%v status=%d", err, stream, status)
	}
	defer reader.Close()
	raw, _ := io.ReadAll(reader)
	if string(raw) != `{"message":"ThrottlingException"}` {
		t.Errorf("error body = %s", raw)
	}
}

// eventFrame encodes one AWS event-stream frame. The decoder intentionally does
// not verify the CRC bytes, so they are left zero here.
func eventFrame(eventType string, payload []byte) []byte {
	var headers []byte
	headers = appendHeader(headers, ":event-type", eventType)
	headers = appendHeader(headers, ":content-type", "application/json")
	headers = appendHeader(headers, ":message-type", "event")

	total := 12 + len(headers) + len(payload) + 4
	frame := make([]byte, 12, total)
	binary.BigEndian.PutUint32(frame[0:4], uint32(total))
	binary.BigEndian.PutUint32(frame[4:8], uint32(len(headers)))
	frame = append(frame, headers...)
	frame = append(frame, payload...)
	frame = append(frame, 0, 0, 0, 0)
	return frame
}

func appendHeader(target []byte, name, value string) []byte {
	target = append(target, byte(len(name)))
	target = append(target, name...)
	target = append(target, 7) // string value type
	var length [2]byte
	binary.BigEndian.PutUint16(length[:], uint16(len(value)))
	target = append(target, length[:]...)
	target = append(target, value...)
	return target
}

// The control plane listing is signed with SigV4 and merges foundation models
// with system inference profiles, as OmniRoute's model list does.
func TestModelsDiscoversFoundationModelsAndInferenceProfiles(t *testing.T) {
	var gotAuth string
	var paths []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path+"?"+r.URL.RawQuery)
		gotAuth = r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/foundation-models":
			_, _ = w.Write([]byte(`{"modelSummaries":[{"modelId":"anthropic.claude-sonnet-4-5"},{"modelId":"amazon.nova-lite-v1:0"},{"modelId":"anthropic.claude-sonnet-4-5"}]}`))
		case "/inference-profiles":
			_, _ = w.Write([]byte(`{"inferenceProfileSummaries":[{"inferenceProfileId":"us.anthropic.claude-sonnet-4-5"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	key := `{"access_key_id":"AKID","secret_access_key":"secret","region":"eu-west-2"}`
	provider := NewProvider("bedrock", upstream.URL, []string{key}, nil)
	models, err := provider.Models(context.Background())
	if err != nil {
		t.Fatalf("models: %v", err)
	}
	if len(models) != 3 {
		t.Fatalf("models = %+v, want 3 unique ids", models)
	}
	if models[0].ID != "anthropic.claude-sonnet-4-5" || models[2].ID != "us.anthropic.claude-sonnet-4-5" {
		t.Errorf("model order = %+v", models)
	}
	if !strings.HasPrefix(gotAuth, "AWS4-HMAC-SHA256 Credential=AKID/") || !strings.Contains(gotAuth, "/eu-west-2/bedrock/") {
		t.Errorf("control-plane request was not SigV4-signed: %q", gotAuth)
	}
	if len(paths) != 2 || !strings.Contains(paths[0], "byOutputModality=TEXT") || !strings.Contains(paths[1], "typeEquals=SYSTEM_DEFINED") {
		t.Errorf("control-plane paths = %v", paths)
	}
}

// A Bedrock API key cannot list models: the adapter says so instead of
// pretending the runtime key works on the control plane.
func TestModelsRejectsRuntimeOnlyAPIKey(t *testing.T) {
	provider := NewProvider("bedrock", "", []string{"bedrock-api-key"}, nil)
	if _, err := provider.Models(context.Background()); err == nil || !strings.Contains(err.Error(), "SigV4") {
		t.Fatalf("expected a SigV4 explanation, got %v", err)
	}
}

// Cache markers become Converse cachePoint blocks (capped at four) and adaptive
// thinking defaults to a summarized display.
func TestCachePointsAndAdaptiveThinking(t *testing.T) {
	cached := func(text string) map[string]interface{} {
		return map[string]interface{}{"type": "text", "text": text, "cache_control": map[string]interface{}{"type": "ephemeral"}}
	}
	body, err := buildConverseBody(&providers.ChatRequest{
		Model: "anthropic.claude-sonnet-4-5",
		Thinking: map[string]interface{}{
			"type":          "adaptive",
			"budget_tokens": float64(2048),
		},
		Messages: []providers.ChatMessage{
			{Role: "system", Content: []interface{}{cached("rules")}},
			{Role: "user", Content: []interface{}{cached("one")}},
			{Role: "assistant", Content: []interface{}{cached("two")}},
			{Role: "user", Content: []interface{}{cached("three")}},
			{Role: "assistant", Content: []interface{}{cached("four")}},
			{Role: "user", Content: []interface{}{cached("five")}},
			{Role: "assistant", Content: []interface{}{cached("six")}},
		},
	})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	encoded, _ := json.Marshal(body)
	if count := strings.Count(string(encoded), `"cachePoint"`); count != 4 {
		t.Errorf("cache points = %d, want the Converse maximum of 4", count)
	}
	fields, _ := body["additionalModelRequestFields"].(map[string]interface{})
	thinking, _ := fields["thinking"].(map[string]interface{})
	if thinking["display"] != "summarized" || thinking["budget_tokens"] != float64(2048) {
		t.Errorf("adaptive thinking = %v", thinking)
	}

	// Non-Claude/Nova families reject cache points, so they are not sent.
	other, err := buildConverseBody(&providers.ChatRequest{
		Model:    "openai.gpt-oss-120b-1:0",
		Messages: []providers.ChatMessage{{Role: "user", Content: []interface{}{cached("hi")}}},
	})
	if err != nil {
		t.Fatalf("build other: %v", err)
	}
	if encoded, _ := json.Marshal(other); strings.Contains(string(encoded), "cachePoint") {
		t.Errorf("cache point sent to a model that rejects it: %s", encoded)
	}
}
