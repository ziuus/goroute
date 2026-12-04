package media

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// OCRSpec is the catalog subset needed to call an OCR endpoint.
type OCRSpec struct {
	ProviderID string
	BaseURL    string
	Format     string
	AuthHeader string
}

// OCRRequest carries the Mistral-shaped OCR request; Document is forwarded (or
// translated) per provider.
type OCRRequest struct {
	Model    string
	Document map[string]interface{}
}

type OCRPage struct {
	Index    int    `json:"index"`
	Markdown string `json:"markdown"`
}

type OCRResult struct {
	Pages     []OCRPage              `json:"pages"`
	Model     string                 `json:"model"`
	UsageInfo map[string]interface{} `json:"usage_info,omitempty"`
}

// DoOCR dispatches an OCR request to the provider's wire protocol and
// normalizes the reply into Mistral's {pages, model, usage_info} shape.
func DoOCR(ctx context.Context, spec OCRSpec, credential string, req OCRRequest) (*OCRResult, error) {
	if spec.BaseURL == "" {
		return nil, invalidInput("provider %s requires its endpoint in the provider base URL", spec.ProviderID)
	}
	switch spec.Format {
	case "mistral":
		return ocrMistral(ctx, spec, credential, req)
	case "azure-di":
		return ocrAzure(ctx, spec, credential, req)
	case "vertex-deepseek":
		return ocrVertexDeepSeek(ctx, spec, credential, req)
	}
	return nil, fmt.Errorf("OCR format %q is not implemented", spec.Format)
}

func ocrMistral(ctx context.Context, spec OCRSpec, cred string, req OCRRequest) (*OCRResult, error) {
	body := map[string]interface{}{}
	for k, v := range req.Document {
		body[k] = v
	}
	if req.Document == nil {
		return nil, invalidInput("document is required")
	}
	body["model"] = req.Model
	status, raw, err := doJSON(ctx, http.MethodPost, spec.BaseURL, spec.AuthHeader, cred, body, nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &UpstreamError{StatusCode: status, Body: raw, Provider: spec.ProviderID}
	}
	var result OCRResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("mistral OCR returned an unreadable body: %w", err)
	}
	if result.Model == "" {
		result.Model = req.Model
	}
	return &result, nil
}

func ocrAzure(ctx context.Context, spec OCRSpec, cred string, req OCRRequest) (*OCRResult, error) {
	model := req.Model
	if model == "" {
		model = "prebuilt-read"
	}
	root := strings.TrimSuffix(spec.BaseURL, "/")
	endpoint := root + "/documentintelligence/documentModels/" + url.PathEscape(model) +
		":analyze?api-version=2024-11-30&outputContentFormat=markdown"
	source := map[string]string{}
	for _, key := range []string{"document_url", "image_url"} {
		value, _ := req.Document[key].(string)
		if value == "" {
			continue
		}
		if strings.HasPrefix(value, "data:") {
			comma := strings.Index(value, ",")
			if comma >= 0 {
				source["base64Source"] = value[comma+1:]
			}
		} else {
			source["urlSource"] = value
		}
		break
	}
	if len(source) == 0 {
		return nil, invalidInput("azure document intelligence needs document.document_url or image_url")
	}
	payload, err := json.Marshal(source)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	setAuth(httpReq, spec.AuthHeader, cred)
	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
	// Azure answers 202 with the operation URL in a header.
	pollURL := resp.Header.Get("Operation-Location")
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &UpstreamError{StatusCode: resp.StatusCode, Body: body, Provider: spec.ProviderID}
	}
	if pollURL == "" {
		return nil, fmt.Errorf("azure document intelligence returned no operation location")
	}
	parsed, _ := url.Parse(pollURL)
	baseParsed, _ := url.Parse(root)
	if parsed == nil || baseParsed == nil || !strings.EqualFold(parsed.Host, baseParsed.Host) {
		return nil, fmt.Errorf("azure document intelligence returned a poll URL outside its endpoint")
	}
	var analyzed map[string]interface{}
	err = poll(ctx, func() (bool, error) {
		st, pollRaw, err := doJSON(ctx, http.MethodGet, pollURL, spec.AuthHeader, cred, nil, nil)
		if err != nil {
			return false, err
		}
		if st < 200 || st >= 300 {
			return false, &UpstreamError{StatusCode: st, Body: pollRaw, Provider: spec.ProviderID}
		}
		job := decodeJSON(pollRaw)
		switch strings.ToLower(fmt.Sprint(job["status"])) {
		case "succeeded":
			analyzed = job
			return true, nil
		case "failed":
			return false, fmt.Errorf("azure document intelligence analysis failed")
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	analysis, _ := analyzed["analyzeResult"].(map[string]interface{})
	content, _ := analysis["content"].(string)
	pages, _ := analysis["pages"].([]interface{})
	pageCount := len(pages)
	if pageCount == 0 {
		pageCount = 1
	}
	return &OCRResult{
		Pages:     []OCRPage{{Index: 0, Markdown: content}},
		Model:     model,
		UsageInfo: map[string]interface{}{"pages_processed": pageCount},
	}, nil
}

func ocrVertexDeepSeek(ctx context.Context, spec OCRSpec, cred string, req OCRRequest) (*OCRResult, error) {
	if req.Model == "deepseek-ocr-maas" {
		return nil, invalidInput("deepseek-ocr-maas was retired by Google on 2026-10-21; self-deploy DeepSeek-OCR and pass its model id")
	}
	source := ""
	for _, key := range []string{"document_url", "image_url"} {
		if value, _ := req.Document[key].(string); value != "" {
			source = value
			break
		}
	}
	if source == "" {
		return nil, invalidInput("vertex deepseek OCR needs document.document_url or image_url")
	}
	body := map[string]interface{}{
		"model": req.Model,
		"messages": []map[string]interface{}{{
			"role": "user",
			"content": []map[string]interface{}{{
				"type": "image_url", "image_url": source,
			}},
		}},
	}
	status, raw, err := doJSON(ctx, http.MethodPost, spec.BaseURL, spec.AuthHeader, cred, body, nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &UpstreamError{StatusCode: status, Body: raw, Provider: spec.ProviderID}
	}
	data := decodeJSON(raw)
	model, _ := data["model"].(string)
	if model == "" {
		model = req.Model
	}
	usage, _ := data["usage"].(map[string]interface{})
	choices, _ := data["choices"].([]interface{})
	var content string
	if len(choices) > 0 {
		if first, ok := choices[0].(map[string]interface{}); ok {
			if message, ok := first["message"].(map[string]interface{}); ok {
				content, _ = message["content"].(string)
			}
		}
	}
	trimmed := strings.TrimSpace(content)
	if strings.HasPrefix(trimmed, "{") {
		var parsed struct {
			Pages     []OCRPage              `json:"pages"`
			Model     string                 `json:"model"`
			UsageInfo map[string]interface{} `json:"usage_info"`
		}
		if json.Unmarshal([]byte(trimmed), &parsed) == nil && len(parsed.Pages) > 0 {
			if parsed.Model == "" {
				parsed.Model = model
			}
			if parsed.UsageInfo == nil {
				parsed.UsageInfo = usage
			}
			return &OCRResult{Pages: parsed.Pages, Model: parsed.Model, UsageInfo: parsed.UsageInfo}, nil
		}
	}
	return &OCRResult{
		Pages:     []OCRPage{{Index: 0, Markdown: content}},
		Model:     model,
		UsageInfo: usage,
	}, nil
}
