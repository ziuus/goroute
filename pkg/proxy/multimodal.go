package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/ziuus/goroute/pkg/audio"
	"github.com/ziuus/goroute/pkg/catalog"
	"github.com/ziuus/goroute/pkg/config"
)

func (s *Server) handleAudioSpeech(w http.ResponseWriter, r *http.Request) {
	s.proxyAudio(w, r)
}

func (s *Server) handleAudioTranscriptions(w http.ResponseWriter, r *http.Request) {
	s.proxyAudio(w, r)
}

func (s *Server) handleAudioTranslations(w http.ResponseWriter, r *http.Request) {
	s.proxyAudio(w, r)
}

// proxyAudio forwards TTS/STT requests to a configured provider's declared
// audio endpoint. The upstream status and body are relayed untouched.
func (s *Server) proxyAudio(w http.ResponseWriter, r *http.Request) {
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 128<<20))
	if err != nil {
		http.Error(w, "failed to read body: "+err.Error(), http.StatusBadRequest)
		return
	}

	cfg, _ := config.Load(s.cfgPath)
	if cfg == nil {
		cfg = &config.Config{}
	}

	providerID := r.URL.Query().Get("provider")
	contentType := r.Header.Get("Content-Type")
	if providerID == "" && strings.HasPrefix(contentType, "application/json") {
		var probe struct {
			Model string `json:"model"`
		}
		if json.Unmarshal(bodyBytes, &probe) == nil {
			if parts := strings.SplitN(probe.Model, "/", 2); len(parts) == 2 {
				providerID = parts[0]
			}
		}
	}

	var chosen *config.ProviderConfig
	var entry *catalog.CatalogEntry
	for i := range cfg.Providers {
		p := &cfg.Providers[i]
		e := catalog.FindEntry(p.ID)
		if e == nil || e.AudioBaseURL == "" {
			continue
		}
		if providerID != "" && p.ID != providerID {
			continue
		}
		chosen, entry = p, e
		break
	}
	if chosen == nil || entry == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		msg := "No audio-capable provider is configured. Add one (for example openai, deepgram or elevenlabs) to use audio endpoints."
		if providerID != "" {
			msg = fmt.Sprintf("Audio provider %q is not configured or has no audio endpoint.", providerID)
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": map[string]interface{}{"message": msg, "type": "invalid_request_error"}})
		return
	}

	credential := chosen.APIKey
	if credential == "" && len(chosen.Accounts) > 0 {
		credential = chosen.Accounts[0].APIKey
		if credential == "" {
			credential = chosen.Accounts[0].AccessToken
		}
	}

	spec := audio.Spec{
		ProviderID: chosen.ID,
		BaseURL:    entry.AudioBaseURL,
		AuthHeader: entry.AuthHeader,
		Format:     entry.AudioFormat,
		Credential: entry.Credential,
	}
	if !audio.SupportedAuthHeader(entry.AuthHeader) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": map[string]interface{}{
			"message": fmt.Sprintf("provider %s requires %q authentication, which GoRoute does not implement", chosen.ID, entry.AuthHeader),
			"type":    "invalid_request_error",
		}})
		return
	}

	resp, err := audio.Do(r.Context(), spec, credential, r.Method, contentType, bytes.NewReader(bodyBytes))
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": map[string]interface{}{"message": err.Error(), "type": "upstream_error"}})
		return
	}
	defer resp.Body.Close()

	if resp.ContentType != "" {
		w.Header().Set("Content-Type", resp.ContentType)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}
