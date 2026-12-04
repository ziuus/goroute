// Package bedrock implements Amazon Bedrock's native Converse chat API.
//
// OmniRoute reaches Bedrock through the AWS SDK: it converts the OpenAI chat
// request into Converse content blocks and calls
// bedrock-runtime.<region>.amazonaws.com/model/<model>/converse, or the
// /converse-stream variant for streaming. This adapter speaks the same wire
// format directly: it signs the request with AWS Signature Version 4 when the
// credential is an AWS access-key/secret pair, and falls back to the Bedrock API
// key as a bearer token exactly like OmniRoute's httpBearerAuth preference.
//
// Converse's streaming surface is the binary application/vnd.amazon.eventstream
// framing, not SSE, so this package decodes those frames and re-emits OpenAI
// chat-completion chunks.
package bedrock

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
	"github.com/ziuus/goroute/pkg/upstream"
)

const (
	// DefaultRegion is Bedrock's default when neither the credential nor the
	// endpoint names a region (OmniRoute's BEDROCK_DEFAULT_REGION).
	DefaultRegion = "us-east-1"
	service       = "bedrock"
)

// Provider is one configured Bedrock connection.
type Provider struct {
	id          string
	baseURL     string
	apiKeys     []string
	accountKeys map[string]string
	headers     map[string]string
	counter     uint64
	mu          sync.RWMutex
	client      *http.Client
	now         func() time.Time
}

// NewProvider builds a Bedrock provider. baseURL is optional: when empty the
// regional bedrock-runtime host is used. When set it may name a proxy root or a
// full Converse endpoint, and may carry {region}/{model} placeholders.
func NewProvider(id, baseURL string, apiKeys []string, headers map[string]string) *Provider {
	if headers == nil {
		headers = make(map[string]string)
	}
	return &Provider{
		id:          id,
		baseURL:     strings.TrimSuffix(strings.TrimSpace(baseURL), "/"),
		apiKeys:     apiKeys,
		accountKeys: make(map[string]string),
		headers:     headers,
		client: &http.Client{
			Transport: &http.Transport{
				ResponseHeaderTimeout: 600 * time.Second,
				IdleConnTimeout:       120 * time.Second,
			},
		},
		now: time.Now,
	}
}

func (p *Provider) ID() string      { return p.id }
func (p *Provider) Type() string    { return "bedrock" }
func (p *Provider) IsHealthy() bool { return true }

// SetStrategy accepts the router's load-balancing hint; a Bedrock key pool is
// used round-robin regardless.
func (p *Provider) SetStrategy(string) {}

func (p *Provider) SetAccountKey(accountID, apiKey string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.accountKeys == nil {
		p.accountKeys = make(map[string]string)
	}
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

// endpoint builds the Converse URL for a model and region.
func (p *Provider) endpoint(model, region string, stream bool) string {
	operation := "converse"
	if stream {
		operation = "converse-stream"
	}
	base := p.baseURL
	if base == "" {
		return "https://bedrock-runtime." + region + ".amazonaws.com/model/" + encodePathValue(model) + "/" + operation
	}
	base = strings.ReplaceAll(base, "{region}", region)
	if strings.Contains(base, "{model}") {
		return strings.ReplaceAll(base, "{model}", encodePathValue(model))
	}
	base = strings.TrimSuffix(base, "/")
	base = strings.TrimSuffix(base, "/converse-stream")
	base = strings.TrimSuffix(base, "/converse")
	return base + "/model/" + encodePathValue(model) + "/" + operation
}

// encodePathValue percent-encodes a model id as one path segment, the way the
// AWS SDKs serialize Converse's modelId (an ARN's colons and slashes included).
func encodePathValue(value string) string {
	return strings.ReplaceAll(url.QueryEscape(value), "+", "%20")
}

// regionFromEndpoint extracts the AWS region from a bedrock-runtime host.
func regionFromEndpoint(endpoint string) string {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Host == "" || strings.Contains(parsed.Host, "{") {
		return ""
	}
	parts := strings.Split(parsed.Host, ".")
	for i, part := range parts {
		if (part == "bedrock-runtime" || part == "bedrock") && i+1 < len(parts) {
			if region := parts[i+1]; region != "" && region != "amazonaws" {
				return region
			}
		}
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// credential splits a stored key into SigV4 credentials or a bearer API key.
func (p *Provider) credential(key string) (upstream.AWSCredentials, string, bool) {
	return upstream.ParseAWSCredentials(key)
}

func (p *Provider) ChatCompletion(ctx context.Context, req *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	key := p.nextKey()
	if key == "" {
		return errorBody(http.StatusUnauthorized, "no Bedrock credential configured", "auth_error"), false, http.StatusUnauthorized, nil
	}

	creds, credentialRegion, sigV4 := p.credential(key)
	region := firstNonEmpty(credentialRegion, regionFromEndpoint(p.baseURL), DefaultRegion)

	body, buildErr := buildConverseBody(req)
	if buildErr != nil {
		return errorBody(http.StatusBadRequest, buildErr.Error(), "invalid_request_error"), false, http.StatusBadRequest, nil
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return errorBody(http.StatusInternalServerError, "marshal Bedrock request: "+err.Error(), "internal_error"), false, http.StatusInternalServerError, nil
	}

	httpReq, err := upstream.NewJSONRequest(ctx, p.endpoint(req.Model, region, req.Stream), p.headers, payload)
	if err != nil {
		return errorBody(http.StatusBadGateway, "create Bedrock request: "+err.Error(), "upstream_error"), false, http.StatusBadGateway, nil
	}
	if sigV4 {
		upstream.SignV4(httpReq, payload, region, service, creds, p.now())
	} else {
		upstream.ApplyAuth(httpReq, "bearer", key)
	}

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return errorBody(http.StatusBadGateway, "Bedrock request failed: "+err.Error(), "upstream_error"), false, http.StatusBadGateway, nil
	}
	if resp.StatusCode != http.StatusOK {
		// Relay the provider's own error payload and status untouched.
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		resp.Body.Close()
		return io.NopCloser(bytes.NewReader(raw)), false, resp.StatusCode, nil
	}

	if req.Stream {
		pr, pw := io.Pipe()
		go streamConverse(resp.Body, pw, req.Model)
		return pr, true, http.StatusOK, nil
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32*1024*1024))
	resp.Body.Close()
	if err != nil {
		return errorBody(http.StatusBadGateway, "read Bedrock response: "+err.Error(), "upstream_error"), false, http.StatusBadGateway, nil
	}
	out, err := openAICompletion(raw, req.Model)
	if err != nil {
		return errorBody(http.StatusBadGateway, "unreadable Bedrock response: "+err.Error(), "upstream_error"), false, http.StatusBadGateway, nil
	}
	return io.NopCloser(bytes.NewReader(out)), false, http.StatusOK, nil
}

// Models is served from the catalog: discovering Bedrock foundation models and
// inference profiles needs the control-plane host, which this adapter does not
// call.
// Models discovers the foundation models and system inference profiles this
// account can call, the same control-plane listing OmniRoute's dashboard uses.
// The control plane only accepts SigV4 credentials; a Bedrock API key is a
// runtime-only credential.
func (p *Provider) Models(ctx context.Context) ([]providers.ModelInfo, error) {
	key := p.nextKey()
	if key == "" {
		return nil, fmt.Errorf("bedrock model discovery needs an AWS credential")
	}
	creds, credentialRegion, sigV4 := p.credential(key)
	if !sigV4 {
		return nil, fmt.Errorf("bedrock model discovery needs AWS SigV4 credentials (access key + secret); a Bedrock API key only authenticates the runtime API")
	}
	region := firstNonEmpty(credentialRegion, regionFromEndpoint(p.baseURL), DefaultRegion)
	control := p.controlPlaneURL(region)

	foundation, err := p.listFoundationModels(ctx, control, region, creds)
	if err != nil {
		return nil, err
	}
	profiles, _ := p.listInferenceProfiles(ctx, control, region, creds)

	seen := make(map[string]bool, len(foundation)+len(profiles))
	models := make([]providers.ModelInfo, 0, len(foundation)+len(profiles))
	add := func(id string) {
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		models = append(models, providers.ModelInfo{ID: id, Object: "model", OwnedBy: p.id})
	}
	for _, id := range foundation {
		add(id)
	}
	for _, id := range profiles {
		add(id)
	}
	return models, nil
}

// controlPlaneURL derives the bedrock control host from the runtime endpoint.
func (p *Provider) controlPlaneURL(region string) string {
	root := strings.TrimSuffix(p.baseURL, "/")
	root = strings.TrimSuffix(root, "/converse-stream")
	root = strings.TrimSuffix(root, "/converse")
	if index := strings.Index(root, "/model/"); index >= 0 {
		root = root[:index]
	}
	if parsed, err := url.Parse(root); err == nil && parsed.Host != "" {
		if strings.HasPrefix(parsed.Host, "bedrock-runtime.") {
			parsed.Host = strings.Replace(parsed.Host, "bedrock-runtime.", "bedrock.", 1)
			return parsed.Scheme + "://" + parsed.Host
		}
		if strings.HasPrefix(parsed.Host, "bedrock.") {
			return parsed.Scheme + "://" + parsed.Host
		}
		return root
	}
	return "https://bedrock." + region + ".amazonaws.com"
}

func (p *Provider) listFoundationModels(ctx context.Context, control, region string, creds upstream.AWSCredentials) ([]string, error) {
	body, err := p.controlGet(ctx, control+"/foundation-models?byOutputModality=TEXT", region, creds)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		ModelSummaries []struct {
			ModelID   string `json:"modelId"`
			ModelName string `json:"modelName"`
		} `json:"modelSummaries"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("unreadable Bedrock foundation-model list: %w", err)
	}
	ids := make([]string, 0, len(parsed.ModelSummaries))
	for _, summary := range parsed.ModelSummaries {
		ids = append(ids, summary.ModelID)
	}
	return ids, nil
}

func (p *Provider) listInferenceProfiles(ctx context.Context, control, region string, creds upstream.AWSCredentials) ([]string, error) {
	body, err := p.controlGet(ctx, control+"/inference-profiles?maxResults=100&typeEquals=SYSTEM_DEFINED", region, creds)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		InferenceProfileSummaries []struct {
			InferenceProfileID string `json:"inferenceProfileId"`
		} `json:"inferenceProfileSummaries"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("unreadable Bedrock inference-profile list: %w", err)
	}
	ids := make([]string, 0, len(parsed.InferenceProfileSummaries))
	for _, summary := range parsed.InferenceProfileSummaries {
		ids = append(ids, summary.InferenceProfileID)
	}
	return ids, nil
}

func (p *Provider) controlGet(ctx context.Context, endpoint, region string, creds upstream.AWSCredentials) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	upstream.SignV4(request, nil, region, service, creds, p.now())
	response, err := p.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 8*1024*1024))
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("bedrock control plane returned HTTP %d: %s", response.StatusCode, strings.TrimSpace(string(body)))
	}
	return body, nil
}

func (p *Provider) Embeddings(context.Context, *providers.EmbeddingRequest) (*providers.EmbeddingResponse, error) {
	return nil, fmt.Errorf("bedrock chat adapter does not serve embeddings; /v1/embeddings has a dedicated Bedrock path")
}

func errorBody(status int, message, kind string) io.ReadCloser {
	payload, _ := json.Marshal(map[string]interface{}{
		"error": map[string]interface{}{
			"message": message,
			"type":    kind,
			"code":    status,
		},
	})
	return io.NopCloser(bytes.NewReader(payload))
}

// ─── request conversion ─────────────────────────────────────────────────────

// buildConverseBody converts an OpenAI chat request into a Converse body.
func buildConverseBody(req *providers.ChatRequest) (map[string]interface{}, error) {
	if strings.TrimSpace(req.Model) == "" {
		return nil, fmt.Errorf("model is required")
	}

	var system []interface{}
	var turns []converseTurn
	cachePoints := 0
	useCachePoints := supportsCachePoints(req.Model)

	answered := answeredToolUseIDs(req.Messages)

	for _, message := range req.Messages {
		switch message.Role {
		case "system", "developer":
			if text := textOf(message.Content); strings.TrimSpace(text) != "" {
				system = append(system, map[string]interface{}{"text": text})
				if useCachePoints && cachePoints < maxCachePoints && hasCacheControl(message.Content) {
					system = append(system, cachePointBlock())
					cachePoints++
				}
			}
			continue
		case "tool":
			blocks := toolResultBlocks(message.Content)
			id := normalizeToolUseID(message.ToolCallID)
			if id == "" {
				continue
			}
			blocks = []interface{}{map[string]interface{}{"toolResult": map[string]interface{}{
				"toolUseId": id,
				"content":   blocks,
				"status":    "success",
			}}}
			turns = append(turns, converseTurn{role: "user", content: blocks})
			continue
		}

		role := "user"
		if message.Role == "assistant" {
			role = "assistant"
		}
		content := contentBlocks(message.Content)
		if role == "assistant" {
			content = append(content, toolUseBlocks(message.ToolCalls, answered)...)
		}
		if useCachePoints && cachePoints < maxCachePoints && hasCacheControl(message.Content) && len(content) > 0 {
			content = append(content, cachePointBlock())
			cachePoints++
		}
		if len(content) == 0 {
			content = []interface{}{map[string]interface{}{"text": " "}}
		}
		turns = append(turns, converseTurn{role: role, content: content})
	}

	if len(turns) == 0 {
		turns = append(turns, converseTurn{role: "user", content: []interface{}{map[string]interface{}{"text": " "}}})
	}
	merged := mergeTurns(turns)
	messages := make([]interface{}, 0, len(merged))
	for _, item := range merged {
		messages = append(messages, map[string]interface{}{"role": item.role, "content": item.content})
	}

	body := map[string]interface{}{"messages": messages}
	if len(system) > 0 {
		body["system"] = system
	}

	inference := map[string]interface{}{}
	if req.MaxTokens != nil && *req.MaxTokens > 0 {
		inference["maxTokens"] = *req.MaxTokens
	}
	if req.Temperature != nil {
		inference["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		inference["topP"] = *req.TopP
	}
	if stops := stopSequences(req.Stop); len(stops) > 0 {
		inference["stopSequences"] = stops
	}
	if len(inference) > 0 {
		body["inferenceConfig"] = inference
	}

	if config := toolConfig(req.Tools, req.ToolChoice); config != nil {
		body["toolConfig"] = config
	}
	// Extended thinking is a Claude-on-Bedrock field and uses the Anthropic
	// Messages shape, so a caller-provided thinking object passes through. An
	// adaptive request without an explicit display defaults to summarized, the
	// same way OmniRoute asks Claude to surface its reasoning.
	if thinking, ok := req.Thinking.(map[string]interface{}); ok && len(thinking) > 0 {
		if kind, _ := thinking["type"].(string); kind == "adaptive" {
			if _, hasDisplay := thinking["display"]; !hasDisplay {
				copy := make(map[string]interface{}, len(thinking)+1)
				for name, value := range thinking {
					copy[name] = value
				}
				copy["display"] = "summarized"
				thinking = copy
			}
		}
		body["additionalModelRequestFields"] = map[string]interface{}{"thinking": thinking}
	}
	return body, nil
}

const maxCachePoints = 4

// supportsCachePoints mirrors OmniRoute's rule: only Claude and Nova Converse
// models accept cachePoint blocks; other families reject the request.
func supportsCachePoints(model string) bool {
	id := strings.ToLower(model)
	if slash := strings.Index(id, "/"); slash >= 0 {
		id = id[slash+1:]
	}
	return strings.Contains(id, "anthropic.claude") || strings.Contains(id, "amazon.nova")
}

func cachePointBlock() map[string]interface{} {
	return map[string]interface{}{"cachePoint": map[string]interface{}{"type": "default"}}
}

// hasCacheControl reports whether any content part carries an Anthropic-style
// cache_control marker, which maps onto a Converse cachePoint after that block.
func hasCacheControl(content interface{}) bool {
	parts, ok := content.([]interface{})
	if !ok {
		return false
	}
	for _, raw := range parts {
		part, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		if part["cache_control"] != nil {
			return true
		}
	}
	return false
}

func textOf(content interface{}) string {
	switch value := content.(type) {
	case string:
		return value
	case []interface{}:
		var parts []string
		for _, raw := range value {
			part, ok := raw.(map[string]interface{})
			if !ok {
				continue
			}
			if text, ok := part["text"].(string); ok && strings.TrimSpace(text) != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

// contentBlocks maps OpenAI message content into Converse content blocks.
func contentBlocks(content interface{}) []interface{} {
	if text, ok := content.(string); ok {
		if text == "" {
			return nil
		}
		return []interface{}{map[string]interface{}{"text": text}}
	}
	parts, ok := content.([]interface{})
	if !ok {
		return nil
	}
	blocks := make([]interface{}, 0, len(parts))
	for _, raw := range parts {
		if text, ok := raw.(string); ok {
			if text != "" {
				blocks = append(blocks, map[string]interface{}{"text": text})
			}
			continue
		}
		part, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		if block := contentBlock(part); block != nil {
			blocks = append(blocks, block)
		}
	}
	return blocks
}

func contentBlock(part map[string]interface{}) interface{} {
	kind, _ := part["type"].(string)
	switch kind {
	case "text", "input_text", "":
		if text, ok := part["text"].(string); ok && text != "" {
			return map[string]interface{}{"text": text}
		}
	case "image_url", "input_image":
		if reference := imageReference(part); reference != nil {
			return map[string]interface{}{"image": reference}
		}
	case "image":
		if block := anthropicImage(part); block != nil {
			return map[string]interface{}{"image": block}
		}
	case "tool_result":
		id, _ := part["tool_use_id"].(string)
		if normalizeToolUseID(id) == "" {
			return nil
		}
		status := "success"
		if isError, ok := part["is_error"].(bool); ok && isError {
			status = "error"
		}
		return map[string]interface{}{"toolResult": map[string]interface{}{
			"toolUseId": normalizeToolUseID(id),
			"content":   toolResultBlocks(part["content"]),
			"status":    status,
		}}
	case "tool_use":
		id, _ := part["id"].(string)
		name, _ := part["name"].(string)
		if normalizeToolUseID(id) == "" || name == "" {
			return nil
		}
		input := part["input"]
		if input == nil {
			input = map[string]interface{}{}
		}
		return map[string]interface{}{"toolUse": map[string]interface{}{
			"toolUseId": normalizeToolUseID(id),
			"name":      name,
			"input":     input,
		}}
	}
	return nil
}

// imageReference parses an OpenAI image_url (data URL or bare https URL).
// Bedrock Converse carries the bytes inline, so a remote URL cannot be passed
// through and is refused by omitting the block rather than sending junk.
func imageReference(part map[string]interface{}) map[string]interface{} {
	reference := part["image_url"]
	var raw string
	switch value := reference.(type) {
	case string:
		raw = value
	case map[string]interface{}:
		raw, _ = value["url"].(string)
	}
	return dataURLImage(raw)
}

func anthropicImage(part map[string]interface{}) map[string]interface{} {
	source, _ := part["source"].(map[string]interface{})
	if source == nil {
		return nil
	}
	if kind, _ := source["type"].(string); kind != "base64" {
		return nil
	}
	data, _ := source["data"].(string)
	mediaType, _ := source["media_type"].(string)
	if data == "" {
		return nil
	}
	return map[string]interface{}{
		"format": imageFormat(mediaType),
		"source": map[string]interface{}{"bytes": data},
	}
}

func dataURLImage(raw string) map[string]interface{} {
	if !strings.HasPrefix(strings.ToLower(raw), "data:") {
		return nil
	}
	header, data, ok := strings.Cut(raw, ",")
	if !ok || !strings.Contains(strings.ToLower(header), ";base64") || data == "" {
		return nil
	}
	mediaType := strings.TrimSuffix(strings.TrimPrefix(header, "data:"), ";base64")
	if index := strings.Index(mediaType, ";"); index >= 0 {
		mediaType = mediaType[:index]
	}
	return map[string]interface{}{
		"format": imageFormat(mediaType),
		"source": map[string]interface{}{"bytes": data},
	}
}

func imageFormat(mediaType string) string {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "image/jpg", "image/jpeg":
		return "jpeg"
	case "image/gif":
		return "gif"
	case "image/webp":
		return "webp"
	default:
		return "png"
	}
}

func toolResultBlocks(content interface{}) []interface{} {
	if text, ok := content.(string); ok {
		if text == "" {
			text = " "
		}
		return []interface{}{map[string]interface{}{"text": text}}
	}
	parts, _ := content.([]interface{})
	blocks := make([]interface{}, 0, len(parts))
	for _, raw := range parts {
		if text, ok := raw.(string); ok {
			blocks = append(blocks, map[string]interface{}{"text": text})
			continue
		}
		part, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		if text, ok := part["text"].(string); ok {
			blocks = append(blocks, map[string]interface{}{"text": text})
		} else if part["content"] != nil {
			blocks = append(blocks, map[string]interface{}{"text": toText(part["content"])})
		}
	}
	if len(blocks) == 0 {
		blocks = append(blocks, map[string]interface{}{"text": " "})
	}
	return blocks
}

func toText(value interface{}) string {
	switch typed := value.(type) {
	case string:
		return typed
	case nil:
		return ""
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	return string(encoded)
}

// answeredToolUseIDs collects every tool call id that has a matching result, so
// an assistant toolUse without one is not sent (Converse rejects the turn).
func answeredToolUseIDs(messages []providers.ChatMessage) map[string]bool {
	answered := make(map[string]bool)
	for _, message := range messages {
		if message.Role == "tool" {
			if id := normalizeToolUseID(message.ToolCallID); id != "" {
				answered[id] = true
			}
		}
		parts, _ := message.Content.([]interface{})
		for _, raw := range parts {
			part, ok := raw.(map[string]interface{})
			if !ok {
				continue
			}
			if kind, _ := part["type"].(string); kind != "tool_result" {
				continue
			}
			id, _ := part["tool_use_id"].(string)
			if normalized := normalizeToolUseID(id); normalized != "" {
				answered[normalized] = true
			}
		}
	}
	return answered
}

func toolUseBlocks(calls []interface{}, answered map[string]bool) []interface{} {
	blocks := make([]interface{}, 0, len(calls))
	for _, raw := range calls {
		call, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		id := normalizeToolUseID(stringField(call, "id"))
		function, _ := call["function"].(map[string]interface{})
		name, _ := function["name"].(string)
		if id == "" || name == "" || !answered[id] {
			continue
		}
		input := map[string]interface{}{}
		if arguments, ok := function["arguments"].(string); ok && strings.TrimSpace(arguments) != "" {
			if err := json.Unmarshal([]byte(arguments), &input); err != nil {
				input = map[string]interface{}{"arguments": arguments}
			}
		}
		blocks = append(blocks, map[string]interface{}{"toolUse": map[string]interface{}{
			"toolUseId": id,
			"name":      name,
			"input":     input,
		}})
	}
	return blocks
}

func stringField(record map[string]interface{}, key string) string {
	value, _ := record[key].(string)
	return value
}

// normalizeToolUseID keeps Converse's [a-zA-Z0-9_-]+ tool id rule, deriving a
// stable id for callers that send OpenAI-style ids (toolu_01…, call_abc…).
func normalizeToolUseID(id string) string {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return ""
	}
	valid := true
	for _, char := range trimmed {
		if (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') ||
			(char >= '0' && char <= '9') || char == '_' || char == '-' {
			continue
		}
		valid = false
		break
	}
	if valid {
		return trimmed
	}
	var sanitized strings.Builder
	for _, char := range trimmed {
		if (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') ||
			(char >= '0' && char <= '9') || char == '_' || char == '-' {
			sanitized.WriteRune(char)
		} else {
			sanitized.WriteByte('_')
		}
	}
	if sanitized.Len() > 48 {
		return sanitized.String()[:48]
	}
	return sanitized.String()
}

// converseTurn is one role/content pair before Converse's same-role merge.
type converseTurn struct {
	role    string
	content []interface{}
}

// mergeTurns collapses consecutive same-role turns as Converse expects. A plain
// user turn is not merged into a following tool-result turn, so a result stays
// adjacent to the assistant call that produced it.
func mergeTurns(turns []converseTurn) []converseTurn {
	merged := make([]converseTurn, 0, len(turns))
	for _, item := range turns {
		if len(merged) == 0 {
			merged = append(merged, item)
			continue
		}
		previous := &merged[len(merged)-1]
		if previous.role != item.role {
			merged = append(merged, item)
			continue
		}
		if item.role == "user" && hasToolResult(item.content) && !hasToolResult(previous.content) {
			merged = append(merged, item)
			continue
		}
		previous.content = append(previous.content, item.content...)
	}
	return merged
}

func hasToolResult(blocks []interface{}) bool {
	for _, block := range blocks {
		record, ok := block.(map[string]interface{})
		if !ok {
			continue
		}
		if _, ok := record["toolResult"]; ok {
			return true
		}
	}
	return false
}

func stopSequences(stop interface{}) []string {
	switch value := stop.(type) {
	case string:
		if value != "" {
			return []string{value}
		}
	case []interface{}:
		sequences := make([]string, 0, len(value))
		for _, item := range value {
			if text, ok := item.(string); ok && text != "" {
				sequences = append(sequences, text)
			}
		}
		return sequences
	}
	return nil
}

func toolConfig(tools []interface{}, choice interface{}) map[string]interface{} {
	if len(tools) == 0 {
		return nil
	}
	specs := make([]interface{}, 0, len(tools))
	for _, raw := range tools {
		tool, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		function := tool
		if kind, _ := tool["type"].(string); kind == "function" {
			if nested, ok := tool["function"].(map[string]interface{}); ok {
				function = nested
			}
		}
		name, _ := function["name"].(string)
		if strings.TrimSpace(name) == "" {
			continue
		}
		spec := map[string]interface{}{"name": name}
		if description, ok := function["description"].(string); ok && description != "" {
			spec["description"] = description
		}
		parameters := function["parameters"]
		if parameters == nil {
			parameters = map[string]interface{}{"type": "object"}
		}
		spec["inputSchema"] = map[string]interface{}{"json": parameters}
		specs = append(specs, map[string]interface{}{"toolSpec": spec})
	}
	if len(specs) == 0 {
		return nil
	}
	config := map[string]interface{}{"tools": specs}
	switch value := choice.(type) {
	case string:
		switch value {
		case "required", "any":
			config["toolChoice"] = map[string]interface{}{"any": map[string]interface{}{}}
		case "auto":
			config["toolChoice"] = map[string]interface{}{"auto": map[string]interface{}{}}
		}
	case map[string]interface{}:
		if function, ok := value["function"].(map[string]interface{}); ok {
			if name, ok := function["name"].(string); ok && name != "" {
				config["toolChoice"] = map[string]interface{}{"tool": map[string]interface{}{"name": name}}
			}
		}
	}
	return config
}

// ─── response conversion ────────────────────────────────────────────────────

type converseUsage struct {
	InputTokens           float64 `json:"inputTokens"`
	OutputTokens          float64 `json:"outputTokens"`
	TotalTokens           float64 `json:"totalTokens"`
	CacheReadInputTokens  float64 `json:"cacheReadInputTokens"`
	CacheWriteInputTokens float64 `json:"cacheWriteInputTokens"`
}

type converseBlock struct {
	Text             *string `json:"text"`
	ReasoningContent *struct {
		ReasoningText *struct {
			Text string `json:"text"`
		} `json:"reasoningText"`
	} `json:"reasoningContent"`
	ToolUse *struct {
		ToolUseID string          `json:"toolUseId"`
		Name      string          `json:"name"`
		Input     json.RawMessage `json:"input"`
	} `json:"toolUse"`
}

type converseResponse struct {
	Output struct {
		Message struct {
			Content []converseBlock `json:"content"`
		} `json:"message"`
	} `json:"output"`
	StopReason string        `json:"stopReason"`
	Usage      converseUsage `json:"usage"`
}

func openAIUsage(usage converseUsage) map[string]interface{} {
	prompt := usage.InputTokens + usage.CacheReadInputTokens + usage.CacheWriteInputTokens
	total := usage.TotalTokens
	if total == 0 {
		total = prompt + usage.OutputTokens
	}
	return map[string]interface{}{
		"prompt_tokens":               prompt,
		"completion_tokens":           usage.OutputTokens,
		"total_tokens":                total,
		"cache_read_input_tokens":     usage.CacheReadInputTokens,
		"cache_creation_input_tokens": usage.CacheWriteInputTokens,
	}
}

func openAICompletion(raw []byte, model string) ([]byte, error) {
	var response converseResponse
	if err := json.Unmarshal(raw, &response); err != nil {
		return nil, err
	}

	var text, reasoning strings.Builder
	toolCalls := make([]interface{}, 0)
	for _, block := range response.Output.Message.Content {
		if block.Text != nil {
			text.WriteString(*block.Text)
		}
		if block.ReasoningContent != nil && block.ReasoningContent.ReasoningText != nil {
			reasoning.WriteString(block.ReasoningContent.ReasoningText.Text)
		}
		if block.ToolUse != nil {
			arguments := "{}"
			if len(block.ToolUse.Input) > 0 {
				arguments = string(block.ToolUse.Input)
			}
			toolCalls = append(toolCalls, map[string]interface{}{
				"id":   block.ToolUse.ToolUseID,
				"type": "function",
				"function": map[string]interface{}{
					"name":      block.ToolUse.Name,
					"arguments": arguments,
				},
			})
		}
	}

	message := map[string]interface{}{"role": "assistant", "content": text.String()}
	if reasoning.Len() > 0 {
		message["reasoning_content"] = reasoning.String()
	}
	if len(toolCalls) > 0 {
		if text.Len() == 0 {
			message["content"] = nil
		}
		message["tool_calls"] = toolCalls
	}

	body := map[string]interface{}{
		"id":      "chatcmpl-bedrock-" + shortHash(string(raw)),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []interface{}{map[string]interface{}{
			"index":         0,
			"message":       message,
			"finish_reason": finishReason(response.StopReason),
		}},
		"usage": openAIUsage(response.Usage),
	}
	return json.Marshal(body)
}

func shortHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:6])
}

func finishReason(stopReason string) string {
	switch stopReason {
	case "tool_use":
		return "tool_calls"
	case "max_tokens", "model_context_window_exceeded":
		return "length"
	case "content_filtered", "guardrail_intervened":
		return "content_filter"
	default:
		return "stop"
	}
}

// ─── streaming ──────────────────────────────────────────────────────────────

// streamConverse decodes the Bedrock event stream and writes OpenAI SSE chunks.
func streamConverse(body io.ReadCloser, pw *io.PipeWriter, model string) {
	defer body.Close()
	defer pw.Close()

	write := func(delta map[string]interface{}, finish interface{}, usage map[string]interface{}) bool {
		chunk := map[string]interface{}{
			"id":      "chatcmpl-bedrock-" + model,
			"object":  "chat.completion.chunk",
			"created": time.Now().Unix(),
			"model":   model,
			"choices": []interface{}{map[string]interface{}{
				"index":         0,
				"delta":         delta,
				"finish_reason": finish,
			}},
		}
		if usage != nil {
			chunk["usage"] = usage
		}
		encoded, err := json.Marshal(chunk)
		if err != nil {
			return false
		}
		_, err = fmt.Fprintf(pw, "data: %s\n\n", encoded)
		return err == nil
	}

	if !write(map[string]interface{}{"role": "assistant"}, nil, nil) {
		return
	}

	toolIndexes := make(map[int]int)
	nextToolIndex := 0
	toolHeaders := make(map[int]bool)
	finish := "stop"
	var finalUsage map[string]interface{}

	emitToolHeader := func(blockIndex int, id, name string) bool {
		index, ok := toolIndexes[blockIndex]
		if !ok {
			index = nextToolIndex
			toolIndexes[blockIndex] = index
			nextToolIndex++
		}
		if toolHeaders[index] {
			return true
		}
		toolHeaders[index] = true
		return write(map[string]interface{}{
			"tool_calls": []interface{}{map[string]interface{}{
				"index": index,
				"id":    id,
				"type":  "function",
				"function": map[string]interface{}{
					"name":      name,
					"arguments": "",
				},
			}},
		}, nil, nil)
	}

	err := readEventStream(body, func(headers map[string]string, payload []byte) error {
		if headers[":message-type"] == "exception" {
			var exception struct {
				Message string `json:"message"`
			}
			_ = json.Unmarshal(payload, &exception)
			message := exception.Message
			if message == "" {
				message = headers[":exception-type"]
			}
			failure, _ := json.Marshal(map[string]interface{}{
				"error": map[string]interface{}{
					"message": message,
					"type":    "upstream_error",
					"code":    headers[":exception-type"],
				},
			})
			_, writeErr := fmt.Fprintf(pw, "data: %s\n\n", failure)
			return writeErr
		}

		var event struct {
			ContentBlockStart *struct {
				ContentBlockIndex int `json:"contentBlockIndex"`
				Start             *struct {
					ToolUse *struct {
						ToolUseID string          `json:"toolUseId"`
						Name      string          `json:"name"`
						Input     json.RawMessage `json:"input"`
					} `json:"toolUse"`
				} `json:"start"`
			} `json:"contentBlockStart"`
			ContentBlockDelta *struct {
				ContentBlockIndex int `json:"contentBlockIndex"`
				Delta             *struct {
					Text             *string `json:"text"`
					ReasoningContent *struct {
						Text string `json:"text"`
					} `json:"reasoningContent"`
					ToolUse *struct {
						Input *string `json:"input"`
					} `json:"toolUse"`
				} `json:"delta"`
			} `json:"contentBlockDelta"`
			MessageStop *struct {
				StopReason string `json:"stopReason"`
			} `json:"messageStop"`
			Metadata *struct {
				Usage converseUsage `json:"usage"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(payload, &event); err != nil {
			return nil
		}

		if start := event.ContentBlockStart; start != nil && start.Start != nil && start.Start.ToolUse != nil {
			tool := start.Start.ToolUse
			if !emitToolHeader(start.ContentBlockIndex, tool.ToolUseID, tool.Name) {
				return io.ErrClosedPipe
			}
			if len(tool.Input) > 0 && string(tool.Input) != "{}" {
				index := toolIndexes[start.ContentBlockIndex]
				if !write(map[string]interface{}{
					"tool_calls": []interface{}{map[string]interface{}{
						"index":    index,
						"function": map[string]interface{}{"arguments": string(tool.Input)},
					}},
				}, nil, nil) {
					return io.ErrClosedPipe
				}
			}
			return nil
		}

		if delta := event.ContentBlockDelta; delta != nil && delta.Delta != nil {
			value := delta.Delta
			if value.Text != nil && *value.Text != "" {
				if !write(map[string]interface{}{"content": *value.Text}, nil, nil) {
					return io.ErrClosedPipe
				}
			}
			if value.ReasoningContent != nil && value.ReasoningContent.Text != "" {
				if !write(map[string]interface{}{"reasoning_content": value.ReasoningContent.Text}, nil, nil) {
					return io.ErrClosedPipe
				}
			}
			if value.ToolUse != nil && value.ToolUse.Input != nil && *value.ToolUse.Input != "" {
				index, ok := toolIndexes[delta.ContentBlockIndex]
				if !ok {
					index = nextToolIndex
					toolIndexes[delta.ContentBlockIndex] = index
					nextToolIndex++
				}
				if !emitToolHeader(delta.ContentBlockIndex, "", "") {
					return io.ErrClosedPipe
				}
				if !write(map[string]interface{}{
					"tool_calls": []interface{}{map[string]interface{}{
						"index":    index,
						"function": map[string]interface{}{"arguments": *value.ToolUse.Input},
					}},
				}, nil, nil) {
					return io.ErrClosedPipe
				}
			}
			return nil
		}

		if stop := event.MessageStop; stop != nil && stop.StopReason != "" {
			finish = finishReason(stop.StopReason)
			return nil
		}
		if meta := event.Metadata; meta != nil {
			finalUsage = openAIUsage(meta.Usage)
		}
		return nil
	})

	if err != nil && err != io.ErrClosedPipe {
		failure, _ := json.Marshal(map[string]interface{}{
			"error": map[string]interface{}{"message": err.Error(), "type": "upstream_error"},
		})
		_, _ = fmt.Fprintf(pw, "data: %s\n\n", failure)
	}
	if err == io.ErrClosedPipe {
		return
	}
	if !write(map[string]interface{}{}, finish, finalUsage) {
		return
	}
	_, _ = io.WriteString(pw, "data: [DONE]\n\n")
}

// readEventStream decodes AWS event-stream frames:
//
//	[total length][headers length][prelude CRC][headers][payload][message CRC]
func readEventStream(reader io.Reader, handler func(headers map[string]string, payload []byte) error) error {
	buffered := bufio.NewReaderSize(reader, 64*1024)
	var prelude [12]byte
	for {
		if _, err := io.ReadFull(buffered, prelude[:]); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		total := int(binary.BigEndian.Uint32(prelude[0:4]))
		headersLength := int(binary.BigEndian.Uint32(prelude[4:8]))
		if total < 16 || headersLength < 0 || headersLength > total-16 {
			return fmt.Errorf("malformed Bedrock event frame (total %d, headers %d)", total, headersLength)
		}
		frame := make([]byte, total-12)
		if _, err := io.ReadFull(buffered, frame); err != nil {
			return err
		}
		headers, err := decodeEventHeaders(frame[:headersLength])
		if err != nil {
			return err
		}
		payload := frame[headersLength : len(frame)-4]
		if err := handler(headers, payload); err != nil {
			return err
		}
	}
}

func decodeEventHeaders(raw []byte) (map[string]string, error) {
	headers := make(map[string]string)
	for index := 0; index < len(raw); {
		nameLength := int(raw[index])
		index++
		if index+nameLength+3 > len(raw) {
			return headers, fmt.Errorf("malformed Bedrock event headers")
		}
		name := string(raw[index : index+nameLength])
		index += nameLength
		if index+3 > len(raw) {
			return headers, fmt.Errorf("malformed Bedrock event header")
		}
		valueType := raw[index]
		index++
		valueLength := int(binary.BigEndian.Uint16(raw[index : index+2]))
		index += 2
		if index+valueLength > len(raw) {
			return headers, fmt.Errorf("malformed Bedrock event header value")
		}
		value := raw[index : index+valueLength]
		index += valueLength
		if valueType == 7 { // string
			headers[name] = string(value)
		}
	}
	return headers, nil
}
