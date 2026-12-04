// Package embedding implements the /v1/embeddings family. Endpoints and wire
// protocols come from the catalog generated from OmniRoute's embedding registry.
//
// OpenAI-compatible upstreams receive the caller's body unchanged and their
// reply is relayed verbatim. Providers with a different wire protocol (Cohere
// v2, Clova Studio v2, Bedrock InvokeModel) are translated in both directions
// and answered in the OpenAI embedding shape. GitHub Copilot keeps OpenAI's
// shape but authenticates with a token minted from the connection's OAuth
// token, cached until it expires.
package embedding

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/ziuus/goroute/pkg/upstream"
)

// Spec is the subset of a catalog entry needed to call an embeddings endpoint.
type Spec struct {
	ProviderID string
	BaseURL    string
	AuthHeader string
	Format     string
	// Region is the AWS region for the "bedrock" protocol. A region carried by
	// the credential wins; otherwise this value is used, then the region in the
	// configured endpoint, then us-east-1.
	Region string
}

// Result is the upstream reply. OpenAI-compatible providers are relayed as-is.
type Result = upstream.Response

// Do sends an embeddings request. The body must already carry the upstream model
// id (the caller strips any "provider/" routing prefix).
func Do(ctx context.Context, spec Spec, credential string, body []byte) (*Result, error) {
	if spec.BaseURL == "" {
		return nil, fmt.Errorf("provider %s has no embeddings endpoint", spec.ProviderID)
	}
	if !upstream.SupportedAuthHeader(spec.AuthHeader) {
		return nil, fmt.Errorf("provider %s requires %q authentication, which GoRoute does not implement", spec.ProviderID, spec.AuthHeader)
	}

	fields, err := decodeObject(body)
	if err != nil {
		return nil, fmt.Errorf("invalid request body: %w", err)
	}

	switch spec.Format {
	case "", "openai":
		payload, err := json.Marshal(fields)
		if err != nil {
			return nil, err
		}
		return upstream.PostJSON(ctx, spec.BaseURL, spec.AuthHeader, credential, payload)
	case "cohere":
		return doCohere(ctx, spec, credential, fields)
	case "clova":
		return doClova(ctx, spec, credential, fields)
	case "bedrock":
		return doBedrock(ctx, spec, credential, fields)
	case "github-copilot":
		return doGitHubCopilot(ctx, spec, credential, fields)
	default:
		return nil, fmt.Errorf("provider %s uses the %q embedding protocol, which GoRoute does not implement", spec.ProviderID, spec.Format)
	}
}

func decodeObject(body []byte) (map[string]any, error) {
	var fields map[string]any
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	if fields == nil {
		return nil, fmt.Errorf("body must be a JSON object")
	}
	return fields, nil
}

func modelID(fields map[string]any) string {
	if m, ok := fields["model"].(string); ok {
		return m
	}
	return ""
}

// textInputs extracts OpenAI's `input` when it is a string or a list of strings.
func textInputs(v any) ([]string, bool) {
	switch typed := v.(type) {
	case string:
		return []string{typed}, true
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			s, ok := item.(string)
			if !ok {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	}
	return nil, false
}

func doCohere(ctx context.Context, spec Spec, credential string, fields map[string]any) (*Result, error) {
	texts, ok := textInputs(fields["input"])
	if !ok {
		return nil, fmt.Errorf("provider %s only accepts text input for embeddings", spec.ProviderID)
	}
	model := modelID(fields)
	payload := map[string]any{
		"model":           model,
		"texts":           texts,
		"input_type":      "search_document",
		"embedding_types": []string{"float"},
	}
	if inputType, ok := fields["input_type"].(string); ok && inputType != "" {
		payload["input_type"] = inputType
	}
	if dimensions, ok := fields["dimensions"]; ok {
		payload["output_dimension"] = dimensions
	}
	if truncate, ok := fields["truncate"].(string); ok && truncate != "" {
		payload["truncate"] = truncate
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	resp, err := upstream.PostJSON(ctx, spec.BaseURL, spec.AuthHeader, credential, body)
	if err != nil || resp.StatusCode != 200 {
		return resp, err
	}
	normalized, err := cohereToOpenAI(resp.Body, model)
	if err != nil {
		return nil, fmt.Errorf("provider %s returned an unreadable embedding response: %w", spec.ProviderID, err)
	}
	return &Result{StatusCode: 200, ContentType: "application/json", Body: normalized}, nil
}

// cohereToOpenAI converts Cohere v2's {"embeddings":{"float":[[...]]}} reply.
func cohereToOpenAI(body []byte, model string) ([]byte, error) {
	var parsed struct {
		Embeddings struct {
			Float [][]float64 `json:"float"`
		} `json:"embeddings"`
		Meta struct {
			BilledUnits struct {
				InputTokens float64 `json:"input_tokens"`
			} `json:"billed_units"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	if len(parsed.Embeddings.Float) == 0 {
		return nil, fmt.Errorf("no float embeddings in response")
	}
	items := make([]openAIEmbedding, 0, len(parsed.Embeddings.Float))
	for i, vec := range parsed.Embeddings.Float {
		items = append(items, openAIEmbedding{Object: "embedding", Index: i, Embedding: vec})
	}
	tokens := int(parsed.Meta.BilledUnits.InputTokens)
	return marshalOpenAI(model, items, tokens)
}

// doClova calls Clova Studio's single-text endpoint once per input item and
// merges the vectors into one OpenAI-shaped list response.
func doClova(ctx context.Context, spec Spec, credential string, fields map[string]any) (*Result, error) {
	texts, ok := textInputs(fields["input"])
	if !ok {
		return nil, fmt.Errorf("provider %s only accepts text input for embeddings", spec.ProviderID)
	}
	model := modelID(fields)
	items := make([]openAIEmbedding, 0, len(texts))
	totalTokens := 0
	for i, text := range texts {
		payload, err := json.Marshal(map[string]any{"text": text})
		if err != nil {
			return nil, err
		}
		resp, err := upstream.PostJSON(ctx, spec.BaseURL, spec.AuthHeader, credential, payload)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != 200 {
			return resp, nil
		}
		var parsed struct {
			Result struct {
				Embedding []float64 `json:"embedding"`
			} `json:"result"`
			Usage struct {
				PromptTokens int `json:"prompt_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal(resp.Body, &parsed); err != nil {
			return nil, fmt.Errorf("provider %s returned an unreadable embedding response: %w", spec.ProviderID, err)
		}
		items = append(items, openAIEmbedding{Object: "embedding", Index: i, Embedding: parsed.Result.Embedding})
		totalTokens += parsed.Usage.PromptTokens
	}
	normalized, err := marshalOpenAI(model, items, totalTokens)
	if err != nil {
		return nil, err
	}
	return &Result{StatusCode: 200, ContentType: "application/json", Body: normalized}, nil
}

type openAIEmbedding struct {
	Object    string    `json:"object"`
	Index     int       `json:"index"`
	Embedding []float64 `json:"embedding"`
}

func marshalOpenAI(model string, items []openAIEmbedding, promptTokens int) ([]byte, error) {
	return json.Marshal(map[string]any{
		"object": "list",
		"data":   items,
		"model":  model,
		"usage": map[string]int{
			"prompt_tokens": promptTokens,
			"total_tokens":  promptTokens,
		},
	})
}
