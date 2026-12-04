package media

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// DoImage dispatches an image generation request to the provider's wire
// protocol. Non-2xx upstream replies are returned as *UpstreamError so callers
// relay the provider's own status and error body.
func DoImage(ctx context.Context, spec ImageSpec, credential string, req ImageRequest) (*ImageResult, error) {
	if spec.BaseURL == "" {
		return nil, fmt.Errorf("provider %s has no image endpoint", spec.ProviderID)
	}
	if req.N <= 0 {
		req.N = 1
	}
	base := strings.TrimSuffix(spec.BaseURL, "/")

	switch spec.Format {
	case "openai", "xai-image":
		return imageOpenAI(ctx, spec, credential, req, base)
	case "black-forest-labs":
		return imageBFL(ctx, spec, credential, req, base)
	case "stability-ai":
		return imageStability(ctx, spec, credential, req, base)
	case "fal-ai":
		return imageFal(ctx, spec, credential, req, base)
	case "ideogram-image":
		return imageIdeogram(ctx, spec, credential, req, base)
	case "recraft":
		return imageRecraft(ctx, spec, credential, req, base)
	case "minimax-image":
		return imageMinimax(ctx, spec, credential, req, base)
	case "hyperbolic":
		return imageHyperbolic(ctx, spec, credential, req, base)
	case "nvidia-nim":
		return imageNvidia(ctx, spec, credential, req, base)
	case "gemini-ai-image":
		return imageGemini(ctx, spec, credential, req, base)
	case "huggingface-image":
		return imageHuggingFace(ctx, spec, credential, req, base)
	case "segmind":
		return imageSegmind(ctx, spec, credential, req, base)
	case "nanobanana":
		return imageNanoBanana(ctx, spec, credential, req, base)
	}
	return nil, fmt.Errorf("image format %q is not implemented", spec.Format)
}

// DoImageEdit forwards a multipart image-edit/variation request unchanged to
// the provider's edit endpoint (OpenAI-image style protocols).
func DoImageEdit(ctx context.Context, spec ImageSpec, credential, contentType string, body []byte) (*ImageResult, error) {
	base := strings.TrimSuffix(spec.BaseURL, "/")
	var endpoint string
	switch {
	case strings.HasSuffix(base, "/images/generations"):
		endpoint = strings.TrimSuffix(base, "/images/generations") + "/images/edits"
	case strings.HasSuffix(base, "/images/edits"):
		endpoint = base
	default:
		endpoint = base + "/images/edits"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	setAuth(req, spec.AuthHeader, credential)
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 32*1024*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &UpstreamError{StatusCode: resp.StatusCode, Body: raw, Provider: spec.ProviderID}
	}
	return parseOpenAIImages(raw), nil
}

func imageOpenAI(ctx context.Context, spec ImageSpec, cred string, req ImageRequest, base string) (*ImageResult, error) {
	endpoint := base
	if !strings.HasSuffix(endpoint, "/images/generations") {
		endpoint += "/images/generations"
	}
	body := map[string]interface{}{
		"model": req.Model, "prompt": req.Prompt, "n": req.N,
	}
	if req.ResponseFormat != "" {
		body["response_format"] = req.ResponseFormat
	}
	if req.Size != "" {
		body["size"] = req.Size
	}
	if spec.Format == "xai-image" {
		delete(body, "size")
		if req.AspectRatio != "" {
			body["aspect_ratio"] = req.AspectRatio
		} else if req.Size != "" {
			body["aspect_ratio"] = sizeToAspect(req.Size)
		}
	}
	status, raw, err := doJSON(ctx, http.MethodPost, endpoint, spec.AuthHeader, cred, body, nil)
	if err != nil {
		return nil, err
	}
	if err := relay(spec.ProviderID, status, raw); err != nil {
		return nil, err
	}
	return parseOpenAIImages(raw), nil
}

func imageBFL(ctx context.Context, spec ImageSpec, cred string, req ImageRequest, base string) (*ImageResult, error) {
	endpoint := base + "/v1/" + req.Model
	body := map[string]interface{}{"prompt": req.Prompt, "output_format": "png"}
	if req.Size != "" {
		if w, h := splitSize(req.Size); w > 0 {
			body["width"], body["height"] = w, h
		} else if req.Size != "auto" {
			body["aspect_ratio"] = req.Size
		}
	}
	status, raw, err := doJSON(ctx, http.MethodPost, endpoint, spec.AuthHeader, cred, body, nil)
	if err != nil {
		return nil, err
	}
	if err := relay(spec.ProviderID, status, raw); err != nil {
		return nil, err
	}
	data := decodeJSON(raw)
	pollURL, _ := data["polling_url"].(string)
	if pollURL == "" {
		if url := firstImageURL(data); url != "" {
			return &ImageResult{Created: time.Now().Unix(), Data: []ImageData{{URL: url, RevisedPrompt: req.Prompt}}}, nil
		}
		return nil, fmt.Errorf("black-forest-labs did not return a polling URL")
	}

	var resultURL string
	err = poll(ctx, func() (bool, error) {
		st, bodyRaw, err := doJSON(ctx, http.MethodGet, pollURL, spec.AuthHeader, cred, nil, nil)
		if err != nil {
			return false, err
		}
		if err := relay(spec.ProviderID, st, bodyRaw); err != nil {
			return false, err
		}
		job := decodeJSON(bodyRaw)
		switch strings.ToLower(fmt.Sprint(job["status"])) {
		case "ready":
			if result, ok := job["result"].(map[string]interface{}); ok {
				resultURL, _ = result["sample"].(string)
			}
			return true, nil
		case "error", "failed", "content moderated", "request moderated":
			return false, fmt.Errorf("black-forest-labs job failed: %s", strings.TrimSpace(string(bodyRaw)))
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	return &ImageResult{Created: time.Now().Unix(), Data: []ImageData{{URL: resultURL, RevisedPrompt: req.Prompt}}}, nil
}

func imageStability(ctx context.Context, spec ImageSpec, cred string, req ImageRequest, base string) (*ImageResult, error) {
	endpoint := base + "/v2beta/stable-image/generate/core"
	buf, contentType := bytesToMultipart(map[string]string{
		"prompt": req.Prompt, "output_format": "png",
	})
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, buf)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", contentType)
	httpReq.Header.Set("Accept", "image/*")
	setAuth(httpReq, spec.AuthHeader, cred)
	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 32*1024*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &UpstreamError{StatusCode: resp.StatusCode, Body: raw, Provider: spec.ProviderID}
	}
	if strings.Contains(resp.Header.Get("Content-Type"), "application/json") {
		return parseOpenAIImages(raw), nil
	}
	return &ImageResult{Created: time.Now().Unix(), Data: []ImageData{{B64JSON: toBase64(raw), RevisedPrompt: req.Prompt}}}, nil
}

func imageFal(ctx context.Context, spec ImageSpec, cred string, req ImageRequest, base string) (*ImageResult, error) {
	endpoint := base + "/" + strings.TrimPrefix(req.Model, "/")
	body := map[string]interface{}{"prompt": req.Prompt, "num_images": req.N}
	if req.Size != "" {
		body["image_size"] = req.Size
	}
	status, raw, err := doJSON(ctx, http.MethodPost, endpoint, spec.AuthHeader, cred, body, nil)
	if err != nil {
		return nil, err
	}
	if err := relay(spec.ProviderID, status, raw); err != nil {
		return nil, err
	}
	if data := parseOpenAIImages(raw); len(data.Data) > 0 {
		return data, nil
	}
	return nil, fmt.Errorf("fal-ai returned no images: %s", strings.TrimSpace(string(raw)))
}

func imageIdeogram(ctx context.Context, spec ImageSpec, cred string, req ImageRequest, base string) (*ImageResult, error) {
	aspect := "ASPECT_16_9"
	switch sizeToAspect(req.Size) {
	case "1:1":
		aspect = "ASPECT_1_1"
	case "9:16":
		aspect = "ASPECT_9_16"
	case "4:3":
		aspect = "ASPECT_4_3"
	case "3:4":
		aspect = "ASPECT_3_4"
	}
	body := map[string]interface{}{"prompt": req.Prompt, "aspect_ratio": aspect}
	if req.Model != "" {
		body["model"] = req.Model
	}
	status, raw, err := doJSON(ctx, http.MethodPost, base, spec.AuthHeader, cred, body, nil)
	if err != nil {
		return nil, err
	}
	if err := relay(spec.ProviderID, status, raw); err != nil {
		return nil, err
	}
	return parseOpenAIImages(raw), nil
}

func imageRecraft(ctx context.Context, spec ImageSpec, cred string, req ImageRequest, base string) (*ImageResult, error) {
	body := map[string]interface{}{
		"model": req.Model, "prompt": req.Prompt, "n": req.N, "response_format": "url",
	}
	if req.Size != "" {
		body["size"] = req.Size
	}
	status, raw, err := doJSON(ctx, http.MethodPost, base+"/v1/images/generations", spec.AuthHeader, cred, body, nil)
	if err != nil {
		return nil, err
	}
	if err := relay(spec.ProviderID, status, raw); err != nil {
		return nil, err
	}
	return parseOpenAIImages(raw), nil
}

func imageMinimax(ctx context.Context, spec ImageSpec, cred string, req ImageRequest, base string) (*ImageResult, error) {
	body := map[string]interface{}{
		"model": req.Model, "prompt": req.Prompt, "n": req.N,
		"response_format": "url", "aspect_ratio": sizeToAspect(req.Size),
	}
	status, raw, err := doJSON(ctx, http.MethodPost, base, spec.AuthHeader, cred, body, nil)
	if err != nil {
		return nil, err
	}
	if err := relay(spec.ProviderID, status, raw); err != nil {
		return nil, err
	}
	data := decodeJSON(raw)
	out := &ImageResult{Created: time.Now().Unix()}
	if d, ok := data["data"].(map[string]interface{}); ok {
		if urls, ok := d["image_urls"].([]interface{}); ok {
			for _, u := range urls {
				if s, ok := u.(string); ok {
					out.Data = append(out.Data, ImageData{URL: s, RevisedPrompt: req.Prompt})
				}
			}
		}
	}
	if len(out.Data) == 0 {
		return parseOpenAIImages(raw), nil
	}
	return out, nil
}

func imageHyperbolic(ctx context.Context, spec ImageSpec, cred string, req ImageRequest, base string) (*ImageResult, error) {
	w, h := splitSize(req.Size)
	if w == 0 {
		w, h = 1024, 1024
	}
	body := map[string]interface{}{
		"model_name": req.Model, "prompt": req.Prompt,
		"width": w, "height": h, "backend": "auto",
	}
	status, raw, err := doJSON(ctx, http.MethodPost, base, spec.AuthHeader, cred, body, nil)
	if err != nil {
		return nil, err
	}
	if err := relay(spec.ProviderID, status, raw); err != nil {
		return nil, err
	}
	data := decodeJSON(raw)
	out := &ImageResult{Created: time.Now().Unix()}
	if images, ok := data["images"].([]interface{}); ok {
		for _, item := range images {
			if m, ok := item.(map[string]interface{}); ok {
				b64, _ := m["image"].(string)
				if b64 != "" {
					out.Data = append(out.Data, ImageData{B64JSON: b64, RevisedPrompt: req.Prompt})
				}
			}
		}
	}
	if len(out.Data) > 0 {
		return out, nil
	}
	return parseOpenAIImages(raw), nil
}

func imageNvidia(ctx context.Context, spec ImageSpec, cred string, req ImageRequest, base string) (*ImageResult, error) {
	endpoint := base + "/" + strings.TrimPrefix(req.Model, "/")
	body := map[string]interface{}{"prompt": req.Prompt}
	if w, h := splitSize(req.Size); w > 0 {
		body["width"], body["height"] = w, h
	}
	status, raw, err := doJSON(ctx, http.MethodPost, endpoint, spec.AuthHeader, cred, body, nil)
	if err != nil {
		return nil, err
	}
	if err := relay(spec.ProviderID, status, raw); err != nil {
		return nil, err
	}
	if out := parseOpenAIImages(raw); len(out.Data) > 0 {
		return out, nil
	}
	return nil, fmt.Errorf("nvidia-nim returned no images: %s", strings.TrimSpace(string(raw)))
}

func imageGemini(ctx context.Context, spec ImageSpec, cred string, req ImageRequest, base string) (*ImageResult, error) {
	if req.Model == "" {
		return nil, fmt.Errorf("gemini image generation needs a model")
	}
	endpoint := base + "/" + req.Model + ":generateContent"
	body := map[string]interface{}{
		"contents": []map[string]interface{}{{
			"parts": []map[string]interface{}{{"text": req.Prompt}},
		}},
	}
	status, raw, err := doJSON(ctx, http.MethodPost, endpoint, spec.AuthHeader, cred, body, nil)
	if err != nil {
		return nil, err
	}
	if err := relay(spec.ProviderID, status, raw); err != nil {
		return nil, err
	}
	data := decodeJSON(raw)
	out := &ImageResult{Created: time.Now().Unix()}
	if candidates, ok := data["candidates"].([]interface{}); ok {
		for _, c := range candidates {
			cm, _ := c.(map[string]interface{})
			content, _ := cm["content"].(map[string]interface{})
			parts, _ := content["parts"].([]interface{})
			for _, p := range parts {
				pm, _ := p.(map[string]interface{})
				inline, _ := pm["inlineData"].(map[string]interface{})
				if inline == nil {
					continue
				}
				if d, _ := inline["data"].(string); d != "" {
					out.Data = append(out.Data, ImageData{B64JSON: d, RevisedPrompt: req.Prompt})
				}
			}
		}
	}
	if len(out.Data) == 0 {
		return nil, fmt.Errorf("gemini returned no inline image data: %s", strings.TrimSpace(string(raw)))
	}
	return out, nil
}

func imageHuggingFace(ctx context.Context, spec ImageSpec, cred string, req ImageRequest, base string) (*ImageResult, error) {
	endpoint := base + "/" + strings.TrimPrefix(req.Model, "/")
	payload, _ := json.Marshal(map[string]interface{}{"inputs": req.Prompt})
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "image/png")
	setAuth(httpReq, spec.AuthHeader, cred)
	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 32*1024*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &UpstreamError{StatusCode: resp.StatusCode, Body: raw, Provider: spec.ProviderID}
	}
	if strings.Contains(resp.Header.Get("Content-Type"), "application/json") {
		if result := parseOpenAIImages(raw); len(result.Data) > 0 {
			return result, nil
		}
		return nil, fmt.Errorf("huggingface returned JSON instead of an image: %s", strings.TrimSpace(string(raw)))
	}
	return &ImageResult{Created: time.Now().Unix(), Data: []ImageData{{B64JSON: toBase64(raw), RevisedPrompt: req.Prompt}}}, nil
}

// parseOpenAIImages normalizes the many OpenAI-shaped image envelopes
// (data[], images[], artifacts[], output[]) into one result.
func parseOpenAIImages(raw []byte) *ImageResult {
	data := decodeJSON(raw)
	out := &ImageResult{Created: time.Now().Unix()}
	if ts, ok := data["created"].(float64); ok && ts > 0 {
		out.Created = int64(ts)
	}
	appendItem := func(m map[string]interface{}) {
		item := ImageData{}
		for _, key := range []string{"url", "link"} {
			if s, ok := m[key].(string); ok && s != "" {
				item.URL = s
			}
		}
		for _, key := range []string{"b64_json", "base64", "image"} {
			if s, ok := m[key].(string); ok && s != "" {
				item.B64JSON = s
			}
		}
		if s, ok := m["revised_prompt"].(string); ok {
			item.RevisedPrompt = s
		}
		if item.URL != "" || item.B64JSON != "" {
			out.Data = append(out.Data, item)
		}
	}
	for _, key := range []string{"data", "images", "artifacts", "output", "results"} {
		list, ok := data[key].([]interface{})
		if !ok {
			continue
		}
		for _, item := range list {
			switch v := item.(type) {
			case map[string]interface{}:
				appendItem(v)
			case string:
				if strings.HasPrefix(v, "http") {
					out.Data = append(out.Data, ImageData{URL: v})
				} else if v != "" {
					out.Data = append(out.Data, ImageData{B64JSON: v})
				}
			}
		}
		if len(out.Data) > 0 {
			return out
		}
	}
	return out
}

func firstImageURL(data map[string]interface{}) string {
	for _, key := range []string{"data", "images"} {
		if list, ok := data[key].([]interface{}); ok && len(list) > 0 {
			if m, ok := list[0].(map[string]interface{}); ok {
				if s, ok := m["url"].(string); ok {
					return s
				}
			}
		}
	}
	return ""
}

func sizeToAspect(size string) string {
	switch size {
	case "1792x1024", "1536x1024", "1344x768":
		return "16:9"
	case "1024x1792", "1024x1536", "768x1344":
		return "9:16"
	case "1024x1024", "":
		return "1:1"
	}
	return "1:1"
}

func splitSize(size string) (int, int) {
	var w, h int
	if _, err := fmt.Sscanf(size, "%dx%d", &w, &h); err != nil {
		return 0, 0
	}
	return w, h
}
