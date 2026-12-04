// Package rerank implements the /v1/rerank family. Endpoints and wire protocols
// come from the catalog generated from OmniRoute's rerank registry.
//
// Cohere-compatible upstreams receive the caller's body and answer in Cohere's
// shape, which is relayed verbatim. NVIDIA, Voyage and DeepInfra each use a
// different request/response shape and are translated in both directions.
package rerank

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/ziuus/goroute/pkg/upstream"
)

// Spec is the subset of a catalog entry needed to call a rerank endpoint.
type Spec struct {
	ProviderID string
	BaseURL    string
	AuthHeader string
	Format     string
}

// Result is the upstream reply, relayed or normalized to the Cohere shape.
type Result = upstream.Response

// Request is the parsed caller request in Cohere's terms.
type Request struct {
	Model           string
	Query           string
	Documents       []string
	TopN            int
	ReturnDocuments bool
}

// Do sends a rerank request. The body must already carry the upstream model id.
func Do(ctx context.Context, spec Spec, credential string, body []byte) (*Result, error) {
	if spec.BaseURL == "" {
		return nil, fmt.Errorf("provider %s has no rerank endpoint", spec.ProviderID)
	}
	if !upstream.SupportedAuthHeader(spec.AuthHeader) {
		return nil, fmt.Errorf("provider %s requires %q authentication, which GoRoute does not implement", spec.ProviderID, spec.AuthHeader)
	}

	req, fields, err := Parse(body)
	if err != nil {
		return nil, err
	}

	switch spec.Format {
	case "", "cohere", "alibaba-qwen3":
		payload, err := coherePayload(fields, req, spec.Format == "alibaba-qwen3")
		if err != nil {
			return nil, err
		}
		return upstream.PostJSON(ctx, spec.BaseURL, spec.AuthHeader, credential, payload)
	case "nvidia":
		return doNVIDIA(ctx, spec, credential, req)
	case "voyage":
		return doVoyage(ctx, spec, credential, req)
	case "deepinfra":
		return doDeepInfra(ctx, spec, credential, req)
	default:
		return nil, fmt.Errorf("provider %s uses the %q rerank protocol, which GoRoute does not implement", spec.ProviderID, spec.Format)
	}
}

// Parse decodes a Cohere-shaped rerank body.
func Parse(body []byte) (*Request, map[string]any, error) {
	var fields map[string]any
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, nil, fmt.Errorf("invalid request body: %w", err)
	}
	req := &Request{ReturnDocuments: true}
	if model, ok := fields["model"].(string); ok {
		req.Model = model
	}
	if req.Model == "" {
		return nil, nil, fmt.Errorf("model is required")
	}
	if query, ok := fields["query"].(string); ok {
		req.Query = query
	}
	if req.Query == "" {
		return nil, nil, fmt.Errorf("query is required")
	}
	rawDocs, ok := fields["documents"].([]any)
	if !ok || len(rawDocs) == 0 {
		return nil, nil, fmt.Errorf("documents must be a non-empty array")
	}
	for _, raw := range rawDocs {
		req.Documents = append(req.Documents, documentText(raw))
	}
	if topN, ok := fields["top_n"].(float64); ok && topN > 0 {
		req.TopN = int(topN)
	} else {
		req.TopN = len(req.Documents)
	}
	if returnDocs, ok := fields["return_documents"].(bool); ok {
		req.ReturnDocuments = returnDocs
	}
	return req, fields, nil
}

func documentText(raw any) string {
	switch typed := raw.(type) {
	case string:
		return typed
	case map[string]any:
		if text, ok := typed["text"].(string); ok {
			return text
		}
	}
	return ""
}

// coherePayload fills the Cohere defaults the providers expect: top_n and
// return_documents are always explicit. alibaba-qwen3 rejects return_documents.
func coherePayload(fields map[string]any, req *Request, dropReturnDocuments bool) ([]byte, error) {
	fields["model"] = req.Model
	fields["query"] = req.Query
	fields["top_n"] = req.TopN
	docs := make([]any, 0, len(req.Documents))
	for _, text := range req.Documents {
		docs = append(docs, text)
	}
	fields["documents"] = docs
	if dropReturnDocuments {
		delete(fields, "return_documents")
	} else {
		fields["return_documents"] = req.ReturnDocuments
	}
	return json.Marshal(fields)
}

func doNVIDIA(ctx context.Context, spec Spec, credential string, req *Request) (*Result, error) {
	passages := make([]map[string]string, 0, len(req.Documents))
	for _, text := range req.Documents {
		passages = append(passages, map[string]string{"text": text})
	}
	payload, err := json.Marshal(map[string]any{
		"model":    req.Model,
		"query":    map[string]string{"text": req.Query},
		"passages": passages,
		"top_n":    req.TopN,
	})
	if err != nil {
		return nil, err
	}
	resp, err := upstream.PostJSON(ctx, spec.BaseURL, spec.AuthHeader, credential, payload)
	if err != nil || resp.StatusCode != 200 {
		return resp, err
	}

	var parsed struct {
		ID       any `json:"id"`
		Rankings []struct {
			Index int     `json:"index"`
			Logit float64 `json:"logit"`
			Score float64 `json:"score"`
			Text  string  `json:"text"`
		} `json:"rankings"`
	}
	if err := json.Unmarshal(resp.Body, &parsed); err != nil {
		return nil, fmt.Errorf("provider %s returned an unreadable rerank response: %w", spec.ProviderID, err)
	}
	results := make([]map[string]any, 0, len(parsed.Rankings))
	for _, ranking := range parsed.Rankings {
		score := ranking.Logit
		if score == 0 {
			score = ranking.Score
		}
		text := ranking.Text
		if text == "" && ranking.Index >= 0 && ranking.Index < len(req.Documents) {
			text = req.Documents[ranking.Index]
		}
		entry := map[string]any{"index": ranking.Index, "relevance_score": score}
		if req.ReturnDocuments {
			entry["document"] = map[string]string{"text": text}
		}
		results = append(results, entry)
	}
	return normalize(resp, results, parsed.ID), nil
}

func doVoyage(ctx context.Context, spec Spec, credential string, req *Request) (*Result, error) {
	// Voyage rejects exact empty strings, and top_k must not exceed the number of
	// documents actually sent. Original positions are restored on the way back.
	indexMap := make([]int, 0, len(req.Documents))
	texts := make([]string, 0, len(req.Documents))
	for i, text := range req.Documents {
		if text == "" {
			continue
		}
		indexMap = append(indexMap, i)
		texts = append(texts, text)
	}
	topK := req.TopN
	if topK > len(texts) {
		topK = len(texts)
	}
	payload, err := json.Marshal(map[string]any{
		"model":            req.Model,
		"query":            req.Query,
		"documents":        texts,
		"top_k":            topK,
		"return_documents": false,
	})
	if err != nil {
		return nil, err
	}
	resp, err := upstream.PostJSON(ctx, spec.BaseURL, spec.AuthHeader, credential, payload)
	if err != nil || resp.StatusCode != 200 {
		return resp, err
	}

	var parsed struct {
		Data []struct {
			Index          int     `json:"index"`
			RelevanceScore float64 `json:"relevance_score"`
		} `json:"data"`
	}
	if err := json.Unmarshal(resp.Body, &parsed); err != nil {
		return nil, fmt.Errorf("provider %s returned an unreadable rerank response: %w", spec.ProviderID, err)
	}
	scored := make([]map[string]any, 0, len(parsed.Data))
	for _, entry := range parsed.Data {
		original := entry.Index
		if entry.Index >= 0 && entry.Index < len(indexMap) {
			original = indexMap[entry.Index]
		}
		result := map[string]any{"index": original, "relevance_score": entry.RelevanceScore}
		if req.ReturnDocuments {
			text := ""
			if original >= 0 && original < len(req.Documents) {
				text = req.Documents[original]
			}
			result["document"] = map[string]string{"text": text}
		}
		scored = append(scored, result)
	}
	sort.SliceStable(scored, func(i, j int) bool {
		return scored[i]["relevance_score"].(float64) > scored[j]["relevance_score"].(float64)
	})
	if req.TopN > 0 && len(scored) > req.TopN {
		scored = scored[:req.TopN]
	}
	return normalize(resp, scored, nil), nil
}

func doDeepInfra(ctx context.Context, spec Spec, credential string, req *Request) (*Result, error) {
	// DeepInfra puts the model in the path and answers with positional scores.
	url := strings.TrimRight(spec.BaseURL, "/") + "/" + req.Model
	payload, err := json.Marshal(map[string]any{
		"queries":   []string{req.Query},
		"documents": req.Documents,
	})
	if err != nil {
		return nil, err
	}
	resp, err := upstream.PostJSON(ctx, url, spec.AuthHeader, credential, payload)
	if err != nil || resp.StatusCode != 200 {
		return resp, err
	}

	var parsed struct {
		Scores []float64 `json:"scores"`
	}
	if err := json.Unmarshal(resp.Body, &parsed); err != nil {
		return nil, fmt.Errorf("provider %s returned an unreadable rerank response: %w", spec.ProviderID, err)
	}
	scored := make([]map[string]any, 0, len(parsed.Scores))
	for index, score := range parsed.Scores {
		result := map[string]any{"index": index, "relevance_score": score}
		if req.ReturnDocuments {
			text := ""
			if index < len(req.Documents) {
				text = req.Documents[index]
			}
			result["document"] = map[string]string{"text": text}
		}
		scored = append(scored, result)
	}
	sort.SliceStable(scored, func(i, j int) bool {
		return scored[i]["relevance_score"].(float64) > scored[j]["relevance_score"].(float64)
	})
	if req.TopN > 0 && len(scored) > req.TopN {
		scored = scored[:req.TopN]
	}
	return normalize(resp, scored, nil), nil
}

func normalize(resp *Result, results []map[string]any, id any) *Result {
	identifier := "rerank"
	if id != nil {
		if text, ok := id.(string); ok && text != "" {
			identifier = text
		}
	}
	body, err := json.Marshal(map[string]any{
		"id":      identifier,
		"results": results,
		"meta": map[string]any{
			"api_version":  map[string]string{"version": "2"},
			"billed_units": map[string]int{"search_units": 1},
		},
	})
	if err != nil {
		return resp
	}
	return &Result{StatusCode: resp.StatusCode, ContentType: "application/json", Body: body}
}
