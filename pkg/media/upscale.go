package media

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// UpscaleSpec is the catalog subset needed to call an upscale endpoint.
type UpscaleSpec struct {
	ProviderID string
	BaseURL    string
	Format     string
	AuthHeader string
}

// UpscaleRequest is the wire-agnostic image upscale request.
type UpscaleRequest struct {
	Model          string
	Image          string // data: URL or http(s) URL
	Prompt         string
	Factor         int
	Creativity     float64 // 0-100 percent
	OutputFormat   string
	ResponseFormat string
	Options        map[string]interface{}
}

type UpscaleResult struct {
	Created int64                  `json:"created"`
	Data    []ImageData            `json:"data"`
	Upscale map[string]interface{} `json:"upscale,omitempty"`
}

// DoUpscale dispatches one upscale request to the provider's wire protocol.
func DoUpscale(ctx context.Context, spec UpscaleSpec, credential string, req UpscaleRequest) (*UpscaleResult, error) {
	if spec.BaseURL == "" {
		return nil, invalidInput("provider %s has no upscale endpoint", spec.ProviderID)
	}
	if strings.TrimSpace(req.Image) == "" {
		return nil, invalidInput("an image is required")
	}
	base := strings.TrimSuffix(spec.BaseURL, "/")
	switch spec.Format {
	case "stability-upscale":
		return upscaleStability(ctx, spec, credential, req, base)
	case "topaz-upscale":
		return upscaleTopaz(ctx, spec, credential, req, base)
	case "syntx-upscale":
		return upscaleSyntx(ctx, spec, credential, req, base)
	}
	return nil, fmt.Errorf("upscale format %q is not implemented", spec.Format)
}

// readImageSource decodes a data: URL or downloads an http(s) image.
func readImageSource(ctx context.Context, source string) ([]byte, string, error) {
	source = strings.TrimSpace(source)
	if strings.HasPrefix(source, "data:") {
		comma := strings.Index(source, ",")
		if comma < 0 {
			return nil, "", invalidInput("malformed data URL")
		}
		header := source[len("data:"):comma]
		mimeType := strings.Split(header, ";")[0]
		payload := source[comma+1:]
		if strings.Contains(header, "base64") {
			raw, err := base64.StdEncoding.DecodeString(payload)
			if err != nil {
				return nil, "", invalidInput("could not decode the base64 image")
			}
			return raw, mimeType, nil
		}
		decoded, err := url.QueryUnescape(payload)
		if err != nil {
			return nil, "", invalidInput("could not decode the data URL image")
		}
		return []byte(decoded), mimeType, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return nil, "", invalidInput("image source is not a valid URL")
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("image download returned HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32*1024*1024))
	if err != nil {
		return nil, "", err
	}
	return raw, resp.Header.Get("Content-Type"), nil
}

func normalizeImageFormat(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "jpeg", "jpg":
		return "jpeg"
	case "webp":
		return "webp"
	default:
		return "png"
	}
}

func upscaleResult(url, b64 string, meta map[string]interface{}) *UpscaleResult {
	data := ImageData{URL: url, B64JSON: b64}
	return &UpscaleResult{Created: time.Now().Unix(), Data: []ImageData{data}, Upscale: meta}
}

func upscaleStability(ctx context.Context, spec UpscaleSpec, cred string, req UpscaleRequest, base string) (*UpscaleResult, error) {
	model := req.Model
	switch model {
	case "fast", "conservative", "creative":
	default:
		return nil, invalidInput("unsupported stability upscale model %q (use fast, conservative or creative)", model)
	}
	prompt := strings.TrimSpace(req.Prompt)
	if (model == "conservative" || model == "creative") && prompt == "" {
		return nil, invalidInput("stability %q upscale requires a prompt; use \"fast\" for a prompt-free 4x upscale", model)
	}
	imageBytes, mimeType, err := readImageSource(ctx, req.Image)
	if err != nil {
		return nil, err
	}
	outputFormat := normalizeImageFormat(req.OutputFormat)
	creativity := ""
	if model == "conservative" || model == "creative" {
		min, max, fallback := 0.2, 0.5, 0.35
		if model == "creative" {
			min, max, fallback = 0, 0.35, 0.3
		}
		value := fallback
		if req.Creativity > 0 {
			value = min + (req.Creativity/100)*(max-min)
		}
		creativity = fmt.Sprintf("%.3f", value)
	}

	form, contentType := buildUpscaleForm(map[string]string{
		"prompt":          prompt,
		"output_format":   outputFormat,
		"creativity":      creativity,
		"negative_prompt": optionString(req.Options, "negative_prompt"),
		"seed":            optionString(req.Options, "seed"),
	}, imageBytes, mimeType)

	status, raw, err := uploadForm(ctx, base+"/v2beta/stable-image/upscale/"+model, spec.AuthHeader, cred, form, contentType)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &UpstreamError{StatusCode: status, Body: raw, Provider: spec.ProviderID}
	}
	data := decodeJSON(raw)
	if b64, _ := data["image"].(string); b64 != "" {
		return upscaleResult("", b64, map[string]interface{}{"provider": spec.ProviderID, "model": model, "factor": 4}), nil
	}
	jobID, _ := data["id"].(string)
	if jobID == "" {
		return nil, fmt.Errorf("stability upscale returned neither an image nor a job id")
	}
	var resultB64 string
	err = poll(ctx, func() (bool, error) {
		st, pollRaw, err := doJSON(ctx, http.MethodGet, base+"/v2beta/results/"+jobID, spec.AuthHeader, cred, nil, nil)
		if err != nil {
			return false, err
		}
		if st == http.StatusAccepted {
			return false, nil
		}
		if st < 200 || st >= 300 {
			return false, &UpstreamError{StatusCode: st, Body: pollRaw, Provider: spec.ProviderID}
		}
		resultB64, _ = decodeJSON(pollRaw)["image"].(string)
		if resultB64 == "" {
			return false, fmt.Errorf("stability upscale job finished without an image")
		}
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return upscaleResult("", resultB64, map[string]interface{}{"provider": spec.ProviderID, "model": model, "factor": 4}), nil
}

func upscaleTopaz(ctx context.Context, spec UpscaleSpec, cred string, req UpscaleRequest, base string) (*UpscaleResult, error) {
	imageBytes, mimeType, err := readImageSource(ctx, req.Image)
	if err != nil {
		return nil, err
	}
	outputFormat := normalizeImageFormat(req.OutputFormat)
	factor := req.Factor
	if factor <= 0 {
		factor = 2
	}
	fields := map[string]string{
		"output_format": outputFormat,
		"sharpen":       optionString(req.Options, "sharpen"),
		"denoise":       optionString(req.Options, "denoise"),
		"model":         optionString(req.Options, "topaz_model"),
	}
	if width, height, ok := scaleImageDimensions(imageBytes, factor); ok {
		fields["output_width"] = fmt.Sprintf("%d", width)
		fields["output_height"] = fmt.Sprintf("%d", height)
	}
	form, contentType := buildUpscaleForm(fields, imageBytes, mimeType)
	reqHTTP, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/image/v1/enhance", form)
	if err != nil {
		return nil, err
	}
	reqHTTP.Header.Set("Content-Type", contentType)
	reqHTTP.Header.Set("Accept", "image/*")
	setAuth(reqHTTP, spec.AuthHeader, cred)
	resp, err := httpClient.Do(reqHTTP)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &UpstreamError{StatusCode: resp.StatusCode, Body: raw, Provider: spec.ProviderID}
	}
	if strings.Contains(resp.Header.Get("Content-Type"), "application/json") {
		if parsed := parseOpenAIImages(raw); len(parsed.Data) > 0 {
			return upscaleResult(parsed.Data[0].URL, parsed.Data[0].B64JSON,
				map[string]interface{}{"provider": spec.ProviderID, "model": req.Model, "factor": factor}), nil
		}
		return nil, fmt.Errorf("topaz returned JSON instead of an image")
	}
	return upscaleResult("", toBase64(raw), map[string]interface{}{
		"provider": spec.ProviderID, "model": req.Model, "factor": factor,
	}), nil
}

func upscaleSyntx(ctx context.Context, spec UpscaleSpec, cred string, req UpscaleRequest, base string) (*UpscaleResult, error) {
	token, err := syntxToken(cred)
	if err != nil {
		return nil, err
	}
	sourceURL := strings.TrimSpace(req.Image)
	if strings.HasPrefix(sourceURL, "data:") {
		raw, mimeType, err := readImageSource(ctx, sourceURL)
		if err != nil {
			return nil, err
		}
		if mimeType == "" {
			mimeType = "image/png"
		}
		uploaded, err := syntxUploadFile(ctx, base, token, "source.png", mimeType, raw)
		if err != nil {
			return nil, err
		}
		sourceURL = uploaded
	}
	aiName, _ := syntxTarget(req.Model, "magnific")
	settings := map[string]interface{}{"image_url": []string{sourceURL}}
	if req.Factor > 0 {
		settings["scale_factor"] = req.Factor
	}
	if req.Creativity > 0 {
		settings["creativity"] = req.Creativity
	}
	if aiName == "ideogram" {
		settings["mode"] = "upscale"
	}
	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		prompt = "upscale"
	}
	urls, err := syntxDesignGenerate(ctx, base, token, req.Model, prompt, "upscale", settings)
	if err != nil {
		return nil, err
	}
	if len(urls) == 0 {
		return nil, fmt.Errorf("syntx upscale completed without an image URL")
	}
	meta := map[string]interface{}{"provider": spec.ProviderID, "model": req.Model, "factor": req.Factor}
	if strings.EqualFold(req.ResponseFormat, "b64_json") {
		b64, err := fetchBinary(ctx, urls[0])
		if err != nil {
			return nil, err
		}
		return upscaleResult("", b64, meta), nil
	}
	return upscaleResult(urls[0], "", meta), nil
}

// ─── helpers ────────────────────────────────────────────────────────────────

func buildUpscaleForm(fields map[string]string, imageBytes []byte, mimeType string) (*bytes.Buffer, string) {
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	if mimeType == "" {
		mimeType = "image/png"
	}
	part, _ := writer.CreateFormFile("image", "image")
	_, _ = part.Write(imageBytes)
	for key, value := range fields {
		if value != "" {
			_ = writer.WriteField(key, value)
		}
	}
	writer.Close()
	return &buf, writer.FormDataContentType()
}

func uploadForm(ctx context.Context, endpoint, authHeader, credential string, body *bytes.Buffer, contentType string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	setAuth(req, authHeader, credential)
	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024*1024))
	return resp.StatusCode, raw, nil
}

func optionString(options map[string]interface{}, key string) string {
	if options == nil {
		return ""
	}
	value, ok := options[key]
	if !ok || value == nil {
		return ""
	}
	switch v := value.(type) {
	case string:
		return v
	case float64:
		return fmt.Sprintf("%g", v)
	case bool:
		if v {
			return "true"
		}
		return "false"
	}
	return ""
}

// scaleImageDimensions reads the source dimensions from the container header so
// Topaz gets the absolute output size it requires.
func scaleImageDimensions(data []byte, factor int) (int, int, bool) {
	if factor < 1 {
		factor = 1
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return 0, 0, false
	}
	const maxEdge = 16000
	width, height := cfg.Width*factor, cfg.Height*factor
	if width > maxEdge || height > maxEdge {
		return 0, 0, false
	}
	return width, height, true
}
