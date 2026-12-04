package embedding

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/ziuus/goroute/pkg/upstream"
)

// Bedrock has no OpenAI-compatible embeddings endpoint: each model family has
// its own InvokeModel body and response shape, and requests are signed with AWS
// Signature Version 4 (or, when the connection carries a Bedrock API key,
// authenticated with a bearer token the registry already declares).
//
// The shapes below mirror OmniRoute's bedrockEmbeddings module, which captured
// them from live bedrock-runtime invokes:
//
//	amazon.titan-embed-text-*    req {inputText}                 resp {embedding, inputTextTokenCount}
//	amazon.titan-embed-image-*   req {inputText?, inputImage?}   resp {embedding, failureCount, message}
//	cohere.embed-*-v3            req {texts[]|images[], input_type}  resp {embeddings: [[…]]}
//	cohere.embed-v4:0            req {texts[]|images[], input_type}  resp {embeddings: {float: [[…]]}}
const (
	bedrockDefaultRegion = "us-east-1"
	bedrockService       = "bedrock"
)

const (
	bedrockTitanText       = "titan-text"
	bedrockTitanMultimodal = "titan-multimodal"
	bedrockCohere          = "cohere"
)

// bedrockClock is the SigV4 timestamp source; tests override it.
var bedrockClock = time.Now

// RejectedError marks a failure caused by the caller's input rather than by the
// upstream, so the handler can answer 400 instead of blaming the provider.
type RejectedError struct{ Message string }

func (e *RejectedError) Error() string { return e.Message }

// BedrockRegionFromEndpoint extracts the AWS region from a configured Bedrock
// endpoint such as https://bedrock-runtime.eu-west-2.amazonaws.com. It returns
// "" when the URL carries no recognizable region or is still a template.
func BedrockRegionFromEndpoint(endpoint string) string {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Host == "" || strings.Contains(parsed.Host, "{") {
		return ""
	}
	parts := strings.Split(parsed.Host, ".")
	if len(parts) < 4 || !strings.HasPrefix(parts[0], "bedrock") {
		return ""
	}
	return parts[1]
}

// bedrockFamily classifies a model id into the family that decides its wire
// shape. Cross-region inference prefixes (us./eu./apac./global.) are peeled
// first, and an ARN-shaped id ("<vendor>.<model>") is matched on its tail.
func bedrockFamily(model string) string {
	id := strings.ToLower(strings.TrimSpace(model))
	if slash := strings.Index(id, "/"); slash >= 0 {
		id = id[slash+1:]
	}
	for _, prefix := range []string{"us-gov.", "us.", "eu.", "apac.", "jp.", "au.", "ca.", "sa.", "global."} {
		if strings.HasPrefix(id, prefix) {
			id = strings.TrimPrefix(id, prefix)
			break
		}
	}
	switch {
	case strings.HasPrefix(id, "cohere.embed"):
		return bedrockCohere
	case strings.HasPrefix(id, "amazon.titan-embed-image"):
		return bedrockTitanMultimodal
	case strings.HasPrefix(id, "amazon.titan-embed-text"):
		return bedrockTitanText
	}
	return ""
}

// bedrockURL fills the registry template's {region} and {model} placeholders.
// Values are encoded the way AWS SDKs encode a path segment (the model id's
// colon becomes %3A), so the signed canonical URI and the request path agree.
func bedrockURL(template, region, model string) string {
	endpoint := strings.ReplaceAll(template, "{region}", encodePathValue(region))
	return strings.ReplaceAll(endpoint, "{model}", encodePathValue(model))
}

func encodePathValue(value string) string {
	return strings.ReplaceAll(url.QueryEscape(value), "+", "%20")
}

// bedrockItem is one embedding input after parsing: text, a base64 image, or
// both (Titan multimodal accepts a pair).
type bedrockItem struct {
	text        *string
	imageBase64 *string
}

// bedrockInput flattens an OpenAI `input` into Bedrock items. It accepts a bare
// string, an array of strings, and the canonical structured item
// {type:"text"|"image", text|source:{type:"base64", data, media_type}}. A remote
// image URL is refused explicitly: fetching it would need the media pipeline,
// not a silent skip that would shift every later index.
func bedrockInput(input any) ([]bedrockItem, error) {
	raw, ok := input.([]any)
	if !ok {
		raw = []any{input}
	}
	items := make([]bedrockItem, 0, len(raw))
	for position, entry := range raw {
		item, err := bedrockItemAt(position, entry)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, nil
}

func bedrockItemAt(position int, entry any) (bedrockItem, error) {
	if text, ok := entry.(string); ok {
		if strings.TrimSpace(text) == "" {
			return bedrockItem{}, &RejectedError{Message: fmt.Sprintf("embedding input item %d is empty text", position)}
		}
		return bedrockItem{text: &text}, nil
	}
	if _, ok := entry.(float64); ok {
		return bedrockItem{}, &RejectedError{Message: "Bedrock embeddings accept text and images only, not token arrays"}
	}
	if tokens, ok := entry.([]any); ok {
		allNumbers := len(tokens) > 0
		for _, token := range tokens {
			if _, ok := token.(float64); !ok {
				allNumbers = false
				break
			}
		}
		if allNumbers {
			return bedrockItem{}, &RejectedError{Message: "Bedrock embeddings accept text and images only, not token arrays"}
		}
	}
	part, ok := entry.(map[string]any)
	if !ok {
		return bedrockItem{}, &RejectedError{Message: fmt.Sprintf("embedding input item %d is not a supported text/image shape", position)}
	}

	itemType, _ := part["type"].(string)
	if itemType == "text" || itemType == "input_text" {
		if text, ok := part["text"].(string); ok && strings.TrimSpace(text) != "" {
			return bedrockItem{text: &text}, nil
		}
		return bedrockItem{}, &RejectedError{Message: fmt.Sprintf("embedding input item %d has no text", position)}
	}
	if itemType == "image" {
		return bedrockImageItem(position, part)
	}

	// Jina-native shorthand without a type discriminator: exactly one of text/image.
	text, hasText := part["text"].(string)
	_, hasImage := part["image"].(string)
	if hasText && hasImage {
		return bedrockItem{}, &RejectedError{Message: "Bedrock embeddings take text OR an image per input item, not both"}
	}
	if hasImage {
		return bedrockImageItem(position, part)
	}
	if hasText && strings.TrimSpace(text) != "" {
		return bedrockItem{text: &text}, nil
	}
	return bedrockItem{}, &RejectedError{Message: fmt.Sprintf("embedding input item %d is empty or not a supported text/image shape", position)}
}

func bedrockImageItem(position int, part map[string]any) (bedrockItem, error) {
	source, _ := part["source"].(map[string]any)
	if source != nil {
		if data, ok := source["data"].(string); ok && strings.TrimSpace(data) != "" {
			mediaType, _ := source["media_type"].(string)
			encoded, err := bedrockImageData(data, mediaType)
			if err != nil {
				return bedrockItem{}, err
			}
			return bedrockItem{imageBase64: &encoded}, nil
		}
		if _, ok := source["url"].(string); ok {
			return bedrockItem{}, &RejectedError{Message: "Bedrock image embeddings need inline base64 data: GoRoute does not fetch remote image URLs"}
		}
	}
	if image, ok := part["image"].(string); ok && strings.TrimSpace(image) != "" {
		encoded, err := bedrockImageData(image, "")
		if err != nil {
			return bedrockItem{}, err
		}
		return bedrockItem{imageBase64: &encoded}, nil
	}
	return bedrockItem{}, &RejectedError{Message: fmt.Sprintf("embedding input item %d has no image data", position)}
}

// bedrockImageData validates an inline image reference (a base64 data URL or
// bare base64) and returns the payload plus its MIME type. Only image/* is
// accepted so a data URL cannot smuggle another content type upstream.
func bedrockImageData(ref, mediaType string) (string, error) {
	if strings.HasPrefix(strings.ToLower(ref), "http://") || strings.HasPrefix(strings.ToLower(ref), "https://") {
		return "", &RejectedError{Message: "Bedrock image embeddings need inline base64 data: GoRoute does not fetch remote image URLs"}
	}
	payload := ref
	if strings.HasPrefix(strings.ToLower(ref), "data:") {
		header, data, ok := strings.Cut(ref, ",")
		if !ok || !strings.Contains(strings.ToLower(header), ";base64") {
			return "", &RejectedError{Message: "Bedrock image data URLs must be base64-encoded"}
		}
		mediaType = strings.TrimSuffix(strings.TrimPrefix(header, "data:"), ";base64")
		if index := strings.Index(mediaType, ";"); index >= 0 {
			mediaType = mediaType[:index]
		}
		payload = data
	}
	mediaType = strings.TrimSpace(mediaType)
	if mediaType == "" {
		mediaType = "image/png"
	}
	if !strings.HasPrefix(strings.ToLower(mediaType), "image/") {
		return "", &RejectedError{Message: fmt.Sprintf("Bedrock image embeddings require an image/* media type, got %s", mediaType)}
	}
	return mediaType + ";" + payload, nil
}

// bedrockBodies groups the parsed items into InvokeModel bodies: Titan embeds
// one item per call, Cohere takes the whole batch in a single call.
func bedrockBodies(family string, items []bedrockItem, fields map[string]any) ([]map[string]any, error) {
	dimensions, hasDimensions := fields["dimensions"].(float64)
	inputType, _ := fields["input_type"].(string)
	normalize, hasNormalize := fields["normalize"].(bool)

	if family == bedrockCohere {
		var texts, images []string
		for _, item := range items {
			if item.text != nil {
				texts = append(texts, *item.text)
			}
			if item.imageBase64 != nil {
				images = append(images, "data:"+*item.imageBase64)
			}
		}
		if len(texts) > 0 && len(images) > 0 {
			return nil, &RejectedError{Message: "Bedrock Cohere embeddings accept either texts or images in one request, not both"}
		}
		body := map[string]any{"input_type": inputType}
		if body["input_type"] == "" {
			if len(images) > 0 {
				body["input_type"] = "image"
			} else {
				body["input_type"] = "search_document"
			}
		}
		if len(images) > 0 {
			body["images"] = images
		} else {
			body["texts"] = texts
		}
		if hasDimensions {
			body["output_dimension"] = dimensions
		}
		return []map[string]any{body}, nil
	}

	bodies := make([]map[string]any, 0, len(items))
	for _, item := range items {
		body := map[string]any{}
		switch family {
		case bedrockTitanText:
			if item.text == nil {
				return nil, &RejectedError{Message: "Titan text embeddings require a text input"}
			}
			body["inputText"] = *item.text
			if hasDimensions {
				body["dimensions"] = dimensions
			}
			if hasNormalize {
				body["normalize"] = normalize
			}
		case bedrockTitanMultimodal:
			if item.text != nil {
				body["inputText"] = *item.text
			}
			if item.imageBase64 != nil {
				_, payload, _ := strings.Cut(*item.imageBase64, ";")
				body["inputImage"] = payload
			}
			if len(body) == 0 {
				return nil, &RejectedError{Message: "Titan multimodal embeddings require inputText or inputImage"}
			}
			if hasDimensions {
				body["embeddingConfig"] = map[string]any{"outputEmbeddingLength": dimensions}
			}
		default:
			return nil, &RejectedError{Message: fmt.Sprintf("unsupported Bedrock embedding model family for %q", family)}
		}
		bodies = append(bodies, body)
	}
	return bodies, nil
}

// bedrockVectors pulls the float vectors out of one InvokeModel reply, in
// request order (Titan: one vector; Cohere: one per input).
func bedrockVectors(family string, body []byte) ([][]float64, error) {
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	if family == bedrockCohere {
		if vectors, ok := floatMatrix(parsed["embeddings"]); ok {
			return vectors, nil
		}
		if keyed, ok := parsed["embeddings"].(map[string]any); ok {
			if vectors, ok := floatMatrix(keyed["float"]); ok {
				return vectors, nil
			}
		}
		return nil, fmt.Errorf("no float embeddings in response")
	}
	if vector, ok := floatVector(parsed["embedding"]); ok {
		return [][]float64{vector}, nil
	}
	if keyed, ok := parsed["embeddingsByType"].(map[string]any); ok {
		if vector, ok := floatVector(keyed["float"]); ok {
			return [][]float64{vector}, nil
		}
	}
	return nil, fmt.Errorf("no embedding in response")
}

func floatVector(value any) ([]float64, bool) {
	list, ok := value.([]any)
	if !ok || len(list) == 0 {
		return nil, false
	}
	vector := make([]float64, 0, len(list))
	for _, item := range list {
		number, ok := item.(float64)
		if !ok {
			return nil, false
		}
		vector = append(vector, number)
	}
	return vector, true
}

func floatMatrix(value any) ([][]float64, bool) {
	list, ok := value.([]any)
	if !ok || len(list) == 0 {
		return nil, false
	}
	matrix := make([][]float64, 0, len(list))
	for _, item := range list {
		vector, ok := floatVector(item)
		if !ok {
			return nil, false
		}
		matrix = append(matrix, vector)
	}
	return matrix, true
}

// bedrockCredential splits the configured credential into either SigV4
// credentials (a JSON object with access_key_id/secret_access_key, optionally
// session_token and region) or a Bedrock API key, which the registry declares
// as a bearer token.
func bedrockCredential(credential string) (upstream.AWSCredentials, string, bool) {
	return upstream.ParseAWSCredentials(credential)
}

func bedrockRegion(spec Spec, credentialRegion string) string {
	if credentialRegion != "" {
		return credentialRegion
	}
	if spec.Region != "" {
		return spec.Region
	}
	if region := BedrockRegionFromEndpoint(spec.BaseURL); region != "" {
		return region
	}
	return bedrockDefaultRegion
}

func doBedrock(ctx context.Context, spec Spec, credential string, fields map[string]any) (*Result, error) {
	model := modelID(fields)
	family := bedrockFamily(model)
	if family == "" {
		return nil, &RejectedError{Message: fmt.Sprintf("unsupported Bedrock embedding model %q", model)}
	}
	items, err := bedrockInput(fields["input"])
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, &RejectedError{Message: "embedding input was empty"}
	}
	bodies, err := bedrockBodies(family, items, fields)
	if err != nil {
		return nil, err
	}

	creds, credentialRegion, useSigV4 := bedrockCredential(credential)
	region := bedrockRegion(spec, credentialRegion)
	endpoint := bedrockURL(spec.BaseURL, region, model)

	vectors := make([][]float64, 0, len(items))
	tokens := 0
	for _, body := range bodies {
		payload, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		req, err := upstream.NewJSONRequest(ctx, endpoint, nil, payload)
		if err != nil {
			return nil, err
		}
		if useSigV4 {
			upstream.SignV4(req, payload, region, bedrockService, creds, bedrockClock())
		} else {
			upstream.ApplyAuth(req, spec.AuthHeader, credential)
		}

		resp, err := upstream.Execute(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != 200 {
			return resp, nil
		}

		var raw map[string]any
		if err := json.Unmarshal(resp.Body, &raw); err != nil {
			return nil, fmt.Errorf("provider %s returned an unreadable embedding response: %w", spec.ProviderID, err)
		}
		if failures, ok := raw["failureCount"].(float64); ok && failures > 0 {
			message := fmt.Sprintf("Bedrock embedding reported %v failed item(s)", failures)
			if detail, ok := raw["message"].(string); ok && detail != "" {
				message += ": " + detail
			}
			return nil, &RejectedError{Message: message}
		}
		batch, err := bedrockVectors(family, resp.Body)
		if err != nil {
			return nil, fmt.Errorf("provider %s returned an unreadable embedding response: %w", spec.ProviderID, err)
		}
		vectors = append(vectors, batch...)
		if count, ok := raw["inputTextTokenCount"].(float64); ok {
			tokens += int(count)
		}
	}

	if len(vectors) != len(items) {
		return nil, fmt.Errorf("provider %s returned %d embedding(s) for %d input item(s)", spec.ProviderID, len(vectors), len(items))
	}
	normalized := make([]openAIEmbedding, 0, len(vectors))
	for i, vector := range vectors {
		normalized = append(normalized, openAIEmbedding{Object: "embedding", Index: i, Embedding: vector})
	}
	body, err := marshalOpenAI(model, normalized, tokens)
	if err != nil {
		return nil, err
	}
	return &Result{StatusCode: 200, ContentType: "application/json", Body: body}, nil
}
