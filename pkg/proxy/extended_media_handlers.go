package proxy

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/ziuus/goroute/pkg/audio"
	"github.com/ziuus/goroute/pkg/catalog"
	"github.com/ziuus/goroute/pkg/config"
	"github.com/ziuus/goroute/pkg/media"
)

// familyTarget is the resolved upstream for one music / OCR / upscale request.
type familyTarget struct {
	provider   *config.ProviderConfig
	entry      *catalog.CatalogEntry
	credential string
	base       string
	status     string
	format     string
	authHeader string
	models     []string
}

// familyMetadata returns the catalog endpoint, protocol, status URL, auth
// header and model list for a non-chat media family.
func familyMetadata(entry *catalog.CatalogEntry, kind string) (base, status, format, authHeader string, models []string) {
	if entry == nil {
		return
	}
	switch kind {
	case "music":
		return entry.MusicBaseURL, entry.MusicStatusURL, entry.MusicFormat, entry.AuthHeader, entry.MusicModels
	case "ocr":
		header := entry.OCRAuthHeader
		if header == "" {
			header = entry.AuthHeader
		}
		return entry.OCRBaseURL, "", entry.OCRFormat, header, entry.OCRModels
	case "upscale":
		return entry.UpscaleBaseURL, "", entry.UpscaleFormat, entry.AuthHeader, entry.UpscaleModels
	case "audio":
		return entry.AudioBaseURL, "", entry.AudioFormat, entry.AuthHeader, entry.Models
	}
	return
}

// familyConfigured reports whether the family has a callable endpoint. OCR
// providers such as Azure Document Intelligence and Vertex DeepSeek OCR carry
// no registry base because the caller supplies the resource endpoint, so the
// provider's own base_url fills in.
func familyConfigured(entry *catalog.CatalogEntry, provider *config.ProviderConfig, kind string) bool {
	base, _, _, _, _ := familyMetadata(entry, kind)
	return base != "" || (kind == "ocr" && provider != nil && provider.BaseURL != "")
}

// selectFamilyProvider resolves the configured provider that owns a model for a
// non-chat media family ("provider/model", a listed family model, or an
// explicit ?provider= override).
func (s *Server) selectFamilyProvider(kind, modelID, override string) (*familyTarget, string) {
	cfg, _ := config.Load(s.cfgPath)
	if cfg == nil {
		cfg = &config.Config{}
	}
	want := strings.TrimSpace(override)
	if want == "" {
		for _, configured := range cfg.Providers {
			if i := strings.Index(modelID, "/"); i > 0 {
				prefix := modelID[:i]
				if configured.ID == prefix || catalogEntryAlias(configured.ID) == prefix {
					want = configured.ID
				}
				break
			}
		}
	}

	var fallback *familyTarget
	for i := range cfg.Providers {
		p := &cfg.Providers[i]
		entry := catalog.FindEntry(p.ID)
		if entry == nil || !familyConfigured(entry, p, kind) {
			continue
		}
		base, status, format, header, models := familyMetadata(entry, kind)
		if base == "" && kind == "ocr" {
			base = p.BaseURL
		}
		target := &familyTarget{
			provider: p, entry: entry, credential: credentialOf(p),
			base: base, status: status, format: format, authHeader: header, models: models,
		}
		if want != "" {
			if p.ID == want {
				return target, ""
			}
			continue
		}
		if modelID != "" && familyModelListed(target.models, modelID, p.ID) {
			return target, ""
		}
		if fallback == nil {
			fallback = target
		}
	}
	if want != "" {
		return nil, "media provider " + want + " is not configured for " + kind
	}
	if fallback != nil {
		return fallback, ""
	}
	return nil, "No " + kind + "-capable provider is configured"
}

func catalogEntryAlias(id string) string {
	if entry := catalog.FindEntry(id); entry != nil {
		return entry.Alias
	}
	return ""
}

func familyModelListed(models []string, model, providerID string) bool {
	stripped := strings.TrimPrefix(model, providerID+"/")
	for _, candidate := range models {
		if candidate == model || candidate == stripped || strings.HasSuffix(candidate, "/"+stripped) {
			return true
		}
	}
	return false
}

func writeFamilyError(w http.ResponseWriter, err error) {
	var invalid *media.InvalidInputError
	if errors.As(err, &invalid) {
		writeFamilyJSONError(w, http.StatusBadRequest, "invalid_request_error", invalid.Message)
		return
	}
	var credential *media.CredentialError
	if errors.As(err, &credential) {
		writeFamilyJSONError(w, http.StatusUnauthorized, "authentication_error", credential.Message)
		return
	}
	writeMediaError(w, err)
}

func writeFamilyJSONError(w http.ResponseWriter, status int, kind, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": map[string]interface{}{
		"message": message, "type": kind,
	}})
}

func decodeBodyMap(w http.ResponseWriter, r *http.Request) (map[string]interface{}, bool) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		writeFamilyJSONError(w, http.StatusBadRequest, "invalid_request_error", "failed to read body")
		return nil, false
	}
	var body map[string]interface{}
	if err := json.Unmarshal(raw, &body); err != nil {
		writeFamilyJSONError(w, http.StatusBadRequest, "invalid_request_error", "invalid request body")
		return nil, false
	}
	return body, true
}

func stringField(body map[string]interface{}, key string) string {
	value, _ := body[key].(string)
	return value
}

func numberField(body map[string]interface{}, key string) float64 {
	value, _ := body[key].(float64)
	return value
}

func boolField(body map[string]interface{}, key string) bool {
	value, _ := body[key].(bool)
	return value
}

// handleMusicGenerations serves POST /v1/music/generations.
func (s *Server) handleMusicGenerations(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBodyMap(w, r)
	if !ok {
		return
	}
	model := stringField(body, "model")
	prompt := stringField(body, "prompt")
	if strings.TrimSpace(prompt) == "" {
		writeFamilyJSONError(w, http.StatusBadRequest, "invalid_request_error", "prompt is required")
		return
	}
	if model == "" {
		writeFamilyJSONError(w, http.StatusBadRequest, "invalid_request_error", "model is required (provider/model)")
		return
	}
	target, msg := s.selectFamilyProvider("music", model, r.URL.Query().Get("provider"))
	if target == nil {
		writeFamilyJSONError(w, http.StatusBadRequest, "invalid_request_error", msg)
		return
	}
	if !catalog.MusicFormatSupported(target.format) {
		writeFamilyJSONError(w, http.StatusBadRequest, "invalid_request_error",
			"provider "+target.provider.ID+" support for the \""+target.format+"\" music protocol (not implemented)")
		return
	}
	options := map[string]interface{}{}
	for key, value := range body {
		switch key {
		case "model", "prompt", "lyrics", "duration", "instrumental", "output_format":
			continue
		}
		options[key] = value
	}
	result, err := media.DoMusic(r.Context(), media.MusicSpec{
		ProviderID: target.provider.ID,
		BaseURL:    target.base,
		StatusURL:  target.status,
		Format:     target.format,
		AuthHeader: target.authHeader,
	}, target.credential, media.MusicRequest{
		Model:        upstreamModel(model, target.provider.ID),
		Prompt:       prompt,
		Lyrics:       stringField(body, "lyrics"),
		Duration:     numberField(body, "duration"),
		Instrumental: boolField(body, "instrumental"),
		OutputFormat: stringField(body, "output_format"),
		Options:      options,
	})
	if err != nil {
		writeFamilyError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

// handleOCR serves POST /v1/ocr using the Mistral request shape.
func (s *Server) handleOCR(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBodyMap(w, r)
	if !ok {
		return
	}
	document, _ := body["document"].(map[string]interface{})
	if document == nil {
		writeFamilyJSONError(w, http.StatusBadRequest, "invalid_request_error", "document is required")
		return
	}
	model := stringField(body, "model")
	if model == "" {
		model = "mistral-ocr-latest"
	}
	target, msg := s.selectFamilyProvider("ocr", model, r.URL.Query().Get("provider"))
	if target == nil {
		writeFamilyJSONError(w, http.StatusBadRequest, "invalid_request_error", msg)
		return
	}
	if !catalog.OCRFormatSupported(target.format) {
		writeFamilyJSONError(w, http.StatusBadRequest, "invalid_request_error",
			"provider "+target.provider.ID+" support for the \""+target.format+"\" OCR protocol (not implemented)")
		return
	}
	if target.base == "" {
		writeFamilyJSONError(w, http.StatusBadRequest, "invalid_request_error",
			"provider "+target.provider.ID+" needs its resource endpoint in the provider base_url")
		return
	}
	result, err := media.DoOCR(r.Context(), media.OCRSpec{
		ProviderID: target.provider.ID,
		BaseURL:    target.base,
		Format:     target.format,
		AuthHeader: target.authHeader,
	}, target.credential, media.OCRRequest{
		Model:    upstreamModel(model, target.provider.ID),
		Document: document,
	})
	if err != nil {
		writeFamilyError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

// handleImageUpscale serves POST /v1/images/upscale.
func (s *Server) handleImageUpscale(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBodyMap(w, r)
	if !ok {
		return
	}
	model := stringField(body, "model")
	image := stringField(body, "image")
	if image == "" {
		image = stringField(body, "image_url")
	}
	if model == "" || image == "" {
		writeFamilyJSONError(w, http.StatusBadRequest, "invalid_request_error", "model and image are required")
		return
	}
	target, msg := s.selectFamilyProvider("upscale", model, r.URL.Query().Get("provider"))
	if target == nil {
		writeFamilyJSONError(w, http.StatusBadRequest, "invalid_request_error", msg)
		return
	}
	if !catalog.UpscaleFormatSupported(target.format) {
		writeFamilyJSONError(w, http.StatusBadRequest, "invalid_request_error",
			"provider "+target.provider.ID+" support for the \""+target.format+"\" upscale protocol (not implemented)")
		return
	}
	options := map[string]interface{}{}
	for key, value := range body {
		switch key {
		case "model", "image", "image_url", "prompt", "factor", "creativity", "output_format", "response_format":
			continue
		}
		options[key] = value
	}
	factor := int(numberField(body, "factor"))
	if factor == 0 {
		factor = 2
	}
	result, err := media.DoUpscale(r.Context(), media.UpscaleSpec{
		ProviderID: target.provider.ID,
		BaseURL:    target.base,
		Format:     target.format,
		AuthHeader: target.authHeader,
	}, target.credential, media.UpscaleRequest{
		Model:          upstreamModel(model, target.provider.ID),
		Image:          image,
		Prompt:         stringField(body, "prompt"),
		Factor:         factor,
		Creativity:     numberField(body, "creativity"),
		OutputFormat:   stringField(body, "output_format"),
		ResponseFormat: stringField(body, "response_format"),
		Options:        options,
	})
	if err != nil {
		writeFamilyError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

// elevenlabsTarget resolves the ElevenLabs connection used by the native
// sound-generation and voices passthroughs.
func (s *Server) elevenlabsTarget() (*config.ProviderConfig, string, string, string) {
	cfg, _ := config.Load(s.cfgPath)
	if cfg == nil {
		return nil, "", "", ""
	}
	for i := range cfg.Providers {
		p := &cfg.Providers[i]
		entry := catalog.FindEntry(p.ID)
		if entry == nil || entry.AudioFormat != "elevenlabs" || entry.AudioBaseURL == "" {
			continue
		}
		root := strings.TrimSuffix(entry.AudioBaseURL, "/text-to-speech")
		root = strings.TrimSuffix(root, "/")
		return p, root, entry.AuthHeader, credentialOf(p)
	}
	return nil, "", "", ""
}

// handleSoundGeneration proxies POST /v1/sound-generation to ElevenLabs.
func (s *Server) handleSoundGeneration(w http.ResponseWriter, r *http.Request) {
	provider, root, authHeader, credential := s.elevenlabsTarget()
	if provider == nil || root == "" {
		writeFamilyJSONError(w, http.StatusBadRequest, "invalid_request_error",
			"the native /v1/sound-generation endpoint requires an ElevenLabs connection")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		writeFamilyJSONError(w, http.StatusBadRequest, "invalid_request_error", "failed to read body")
		return
	}
	var payload map[string]interface{}
	if err := json.Unmarshal(body, &payload); err != nil {
		writeFamilyJSONError(w, http.StatusBadRequest, "invalid_request_error", "invalid request body")
		return
	}
	if _, ok := payload["model_id"]; !ok {
		payload["model_id"] = "eleven_text_to_sound_v2"
	}
	body, _ = json.Marshal(payload)
	response, err := audio.Do(r.Context(), audio.Spec{
		ProviderID: provider.ID, BaseURL: root + "/sound-generation",
		AuthHeader: authHeader, Format: "elevenlabs",
	}, credential, http.MethodPost, "application/json", strings.NewReader(string(body)))
	if err != nil {
		writeFamilyError(w, err)
		return
	}
	defer response.Body.Close()
	if response.ContentType != "" {
		w.Header().Set("Content-Type", response.ContentType)
	}
	w.WriteHeader(response.StatusCode)
	_, _ = io.Copy(w, response.Body)
}

// handleVoices proxies GET /v1/voices to ElevenLabs.
func (s *Server) handleVoices(w http.ResponseWriter, r *http.Request) {
	provider, root, authHeader, credential := s.elevenlabsTarget()
	if provider == nil || root == "" {
		writeFamilyJSONError(w, http.StatusBadRequest, "invalid_request_error",
			"the native /v1/voices endpoint requires an ElevenLabs connection")
		return
	}
	endpoint := root + "/voices"
	if r.URL.RawQuery != "" {
		endpoint += "?" + r.URL.RawQuery
	}
	response, err := audio.Do(r.Context(), audio.Spec{
		ProviderID: provider.ID, BaseURL: endpoint,
		AuthHeader: authHeader, Format: "elevenlabs",
	}, credential, http.MethodGet, "", nil)
	if err != nil {
		writeFamilyError(w, err)
		return
	}
	defer response.Body.Close()
	if response.ContentType != "" {
		w.Header().Set("Content-Type", response.ContentType)
	}
	w.WriteHeader(response.StatusCode)
	_, _ = io.Copy(w, response.Body)
}
