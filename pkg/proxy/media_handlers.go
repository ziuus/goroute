package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"

	"github.com/ziuus/goroute/pkg/catalog"
	"github.com/ziuus/goroute/pkg/config"
	"github.com/ziuus/goroute/pkg/media"
)

type mediaSelection struct {
	provider   *config.ProviderConfig
	entry      *catalog.CatalogEntry
	credential string
}

func credentialOf(p *config.ProviderConfig) string {
	if p.APIKey != "" {
		return p.APIKey
	}
	if len(p.Accounts) > 0 {
		if p.Accounts[0].APIKey != "" {
			return p.Accounts[0].APIKey
		}
		return p.Accounts[0].AccessToken
	}
	return ""
}

func mediaBase(e *catalog.CatalogEntry, kind string) (base, format, status string) {
	if kind == "image" {
		return e.ImageBaseURL, e.ImageFormat, e.ImageStatusURL
	}
	return e.VideoBaseURL, e.VideoFormat, e.VideoStatusURL
}

// selectMediaProvider finds the configured provider that owns a model
// ("provider/model" prefix or a model listed by the provider) for the endpoint.
func (s *Server) selectMediaProvider(kind, modelID, override string) (*mediaSelection, string) {
	cfg, _ := config.Load(s.cfgPath)
	if cfg == nil {
		cfg = &config.Config{}
	}

	want := strings.TrimSpace(override)
	if want == "" {
		if i := strings.Index(modelID, "/"); i > 0 {
			want = modelID[:i]
		}
	}

	var fallback *mediaSelection
	for i := range cfg.Providers {
		p := &cfg.Providers[i]
		entry := catalog.FindEntry(p.ID)
		if entry == nil {
			continue
		}
		base, _, _ := mediaBase(entry, kind)
		if base == "" {
			continue
		}
		sel := &mediaSelection{provider: p, entry: entry, credential: credentialOf(p)}
		if want != "" {
			if p.ID == want {
				return sel, ""
			}
			continue
		}
		if modelID != "" && mediaModelListed(entry.Models, modelID) {
			return sel, ""
		}
		if fallback == nil {
			fallback = sel
		}
	}
	if want != "" {
		return nil, fmt.Sprintf("media provider %q is not configured or has no %s endpoint", want, kind)
	}
	if fallback != nil {
		return fallback, ""
	}
	return nil, fmt.Sprintf("No %s-capable provider is configured; add one such as openai, black-forest-labs, stability-ai or runwayml", kind)
}

func mediaModelListed(models []string, model string) bool {
	for _, m := range models {
		if m == model || strings.HasSuffix(m, "/"+model) {
			return true
		}
	}
	return false
}

func upstreamModel(model, providerID string) string {
	if strings.HasPrefix(model, providerID+"/") {
		return strings.TrimPrefix(model, providerID+"/")
	}
	return model
}

func writeMediaError(w http.ResponseWriter, err error) {
	var upstream *media.UpstreamError
	if errors.As(err, &upstream) {
		contentType := "application/json"
		if len(upstream.Body) > 0 && !json.Valid(upstream.Body) {
			contentType = "text/plain; charset=utf-8"
		}
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(upstream.StatusCode)
		_, _ = w.Write(upstream.Body)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadGateway)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": map[string]interface{}{
		"message": err.Error(), "type": "upstream_error",
	}})
}

func (s *Server) handleImageGenerations(w http.ResponseWriter, r *http.Request) {
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}
	var req struct {
		Model          string `json:"model"`
		Prompt         string `json:"prompt"`
		Size           string `json:"size"`
		AspectRatio    string `json:"aspect_ratio"`
		N              int    `json:"n"`
		ResponseFormat string `json:"response_format"`
		Image          string `json:"image"`
	}
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if req.Prompt == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": map[string]interface{}{
			"message": "prompt is required", "type": "invalid_request_error",
		}})
		return
	}

	sel, msg := s.selectMediaProvider("image", req.Model, r.URL.Query().Get("provider"))
	if sel == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": map[string]interface{}{"message": msg, "type": "invalid_request_error"}})
		return
	}
	if !catalog.ImageFormatSupported(sel.entry.ImageFormat) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": map[string]interface{}{
			"message": "provider " + sel.provider.ID + " " + sel.entry.CredentialRequirement(),
			"type":    "invalid_request_error",
		}})
		return
	}

	spec := media.ImageSpec{
		ProviderID: sel.provider.ID,
		BaseURL:    sel.entry.ImageBaseURL,
		StatusURL:  sel.entry.ImageStatusURL,
		ProURL:     sel.entry.ImageProURL,
		Format:     sel.entry.ImageFormat,
		AuthHeader: sel.entry.AuthHeader,
	}
	result, err := media.DoImage(r.Context(), spec, sel.credential, media.ImageRequest{
		Model:          upstreamModel(req.Model, sel.provider.ID),
		Prompt:         req.Prompt,
		Size:           req.Size,
		AspectRatio:    req.AspectRatio,
		N:              req.N,
		ResponseFormat: req.ResponseFormat,
		ImageURL:       req.Image,
	})
	if err != nil {
		writeMediaError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

func (s *Server) handleImageEdits(w http.ResponseWriter, r *http.Request) {
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}
	contentType := r.Header.Get("Content-Type")
	model := multipartField(bodyBytes, contentType, "model")

	sel, msg := s.selectMediaProvider("image", model, r.URL.Query().Get("provider"))
	if sel == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": map[string]interface{}{"message": msg, "type": "invalid_request_error"}})
		return
	}
	if sel.entry.ImageFormat != "openai" && sel.entry.ImageFormat != "xai-image" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": map[string]interface{}{
			"message": fmt.Sprintf("image edits are not implemented for provider %s (%s format)", sel.provider.ID, sel.entry.ImageFormat),
			"type":    "invalid_request_error",
		}})
		return
	}

	spec := media.ImageSpec{
		ProviderID: sel.provider.ID,
		BaseURL:    sel.entry.ImageBaseURL,
		Format:     sel.entry.ImageFormat,
		AuthHeader: sel.entry.AuthHeader,
	}
	result, err := media.DoImageEdit(r.Context(), spec, sel.credential, contentType, bodyBytes)
	if err != nil {
		writeMediaError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

func (s *Server) handleVideoGenerations(w http.ResponseWriter, r *http.Request) {
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}
	var req struct {
		Model       string  `json:"model"`
		Prompt      string  `json:"prompt"`
		Image       string  `json:"image"`
		ImageURL    string  `json:"image_url"`
		AspectRatio string  `json:"aspect_ratio"`
		Resolution  string  `json:"resolution"`
		Duration    float64 `json:"duration"`
	}
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if req.Prompt == "" && req.Image == "" && req.ImageURL == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": map[string]interface{}{
			"message": "prompt or image is required", "type": "invalid_request_error",
		}})
		return
	}

	sel, msg := s.selectMediaProvider("video", req.Model, r.URL.Query().Get("provider"))
	if sel == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": map[string]interface{}{"message": msg, "type": "invalid_request_error"}})
		return
	}
	if !catalog.VideoFormatSupported(sel.entry.VideoFormat) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": map[string]interface{}{
			"message": "provider " + sel.provider.ID + " " + sel.entry.CredentialRequirement(),
			"type":    "invalid_request_error",
		}})
		return
	}

	imageURL := req.Image
	if imageURL == "" {
		imageURL = req.ImageURL
	}
	spec := media.VideoSpec{
		ProviderID: sel.provider.ID,
		BaseURL:    sel.entry.VideoBaseURL,
		StatusURL:  sel.entry.VideoStatusURL,
		Format:     sel.entry.VideoFormat,
		AuthHeader: sel.entry.AuthHeader,
	}
	result, err := media.DoVideo(r.Context(), spec, sel.credential, media.VideoRequest{
		Model:       upstreamModel(req.Model, sel.provider.ID),
		Prompt:      req.Prompt,
		ImageURL:    imageURL,
		AspectRatio: req.AspectRatio,
		Resolution:  req.Resolution,
		Duration:    req.Duration,
	})
	if err != nil {
		writeMediaError(w, err)
		return
	}
	// Persist the generated video so the response URL is served by this gateway
	// (OmniRoute's media sink) instead of an auth-gated provider URL.
	s.storeGeneratedVideoMedia(r, sel.credential, result)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

// multipartField reads one text field from an in-memory multipart body without
// consuming it (the original bytes are forwarded upstream unchanged).
func multipartField(body []byte, contentType, field string) string {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return ""
	}
	boundary := params["boundary"]
	if boundary == "" {
		return ""
	}
	reader := multipart.NewReader(bytes.NewReader(body), boundary)
	for {
		part, err := reader.NextPart()
		if err != nil {
			return ""
		}
		if part.FormName() == field {
			value, _ := io.ReadAll(io.LimitReader(part, 4096))
			part.Close()
			return strings.TrimSpace(string(value))
		}
		part.Close()
	}
}
