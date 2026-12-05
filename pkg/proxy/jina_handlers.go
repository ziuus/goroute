package proxy

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"

	"github.com/ziuus/goroute/pkg/config"
	"github.com/ziuus/goroute/pkg/jina"
)

// Jina Foundation passthroughs: OmniRoute serves classify and segment from the
// jina-ai connection (or JINA_AI_API_KEY) on fixed Jina hosts.
func (s *Server) registerJinaRoutes() {
	s.mux.Post("/v1/classify", s.handleJinaClassify)
	s.mux.Post("/api/v1/classify", s.handleJinaClassify)
	s.mux.Post("/v1/segment", s.handleJinaSegment)
	s.mux.Post("/api/v1/segment", s.handleJinaSegment)
}

func (s *Server) handleJinaClassify(w http.ResponseWriter, r *http.Request) {
	body, raw, ok := readJinaBody(w, r)
	if !ok {
		return
	}
	if err := validateClassify(raw); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.forwardJina(w, r, jina.FoundationBaseURL+"/v1/classify", body)
}

func (s *Server) handleJinaSegment(w http.ResponseWriter, r *http.Request) {
	body, raw, ok := readJinaBody(w, r)
	if !ok {
		return
	}
	if err := validateSegment(raw); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.forwardJina(w, r, jina.SegmentURL, body)
}

// readJinaBody decodes one JSON object and hands back both its bytes (forwarded
// unchanged) and its fields (for validation).
func readJinaBody(w http.ResponseWriter, r *http.Request) ([]byte, map[string]json.RawMessage, bool) {
	var raw map[string]json.RawMessage
	decoder := json.NewDecoder(r.Body)
	decoder.UseNumber()
	if err := decoder.Decode(&raw); err != nil || raw == nil {
		writeJSONError(w, http.StatusBadRequest, "Invalid JSON body")
		return nil, nil, false
	}
	body, err := json.Marshal(raw)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "Invalid JSON body")
		return nil, nil, false
	}
	return body, raw, true
}

// resolveJinaCredential prefers the configured jina-ai connection and falls
// back to JINA_AI_API_KEY, as OmniRoute's dashboard-then-env lookup does.
func (s *Server) resolveJinaCredential(cfg *config.Config) string {
	if cfg != nil {
		if p := findConfiguredProvider(cfg, jina.ProviderID); p != nil {
			if credential := providerCredential(p); credential != "" {
				return credential
			}
		}
	}
	return strings.TrimSpace(os.Getenv(jina.EnvAPIKey))
}

func (s *Server) forwardJina(w http.ResponseWriter, r *http.Request, url string, body []byte) {
	cfg, _ := config.Load(s.cfgPath)
	answer, err := jina.Post(r.Context(), url, s.resolveJinaCredential(cfg), body)
	if err != nil {
		var bad *jina.RequestError
		if errors.As(err, &bad) {
			writeJSONError(w, bad.Status, bad.Message)
			return
		}
		var upstream *jina.UpstreamError
		if errors.As(err, &upstream) {
			writeJSONError(w, upstream.StatusCode, upstream.Message)
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(answer)
}

// validateClassify enforces OmniRoute's v1ClassifySchema: input is a non-empty
// string or a non-empty array, labels (when present) is a non-empty list of
// names, and the optional ids are non-empty strings. Unknown fields pass
// through.
func validateClassify(raw map[string]json.RawMessage) error {
	input, ok := raw["input"]
	if !ok || len(input) == 0 {
		return errors.New("input is required")
	}
	var text string
	if json.Unmarshal(input, &text) == nil {
		if strings.TrimSpace(text) == "" {
			return errors.New("input must not be empty")
		}
	} else {
		var list []json.RawMessage
		if json.Unmarshal(input, &list) != nil {
			return errors.New("input must be a string or an array")
		}
		if len(list) == 0 {
			return errors.New("input must contain at least one item")
		}
	}
	if labels, ok := raw["labels"]; ok {
		var names []string
		if json.Unmarshal(labels, &names) != nil {
			return errors.New("labels must be an array of strings")
		}
		if len(names) == 0 {
			return errors.New("labels must contain at least one label")
		}
		for _, name := range names {
			if strings.TrimSpace(name) == "" {
				return errors.New("labels must not contain empty names")
			}
		}
	}
	for _, field := range []string{"model", "classifier_id"} {
		value, ok := raw[field]
		if !ok {
			continue
		}
		if json.Unmarshal(value, &text) != nil || strings.TrimSpace(text) == "" {
			return errors.New(field + " must be a non-empty string")
		}
	}
	return nil
}

// validateSegment enforces OmniRoute's v1SegmentSchema: content is required,
// tokenizer is a non-empty string when present, the return flags are booleans,
// and max_chunk_length is positive.
func validateSegment(raw map[string]json.RawMessage) error {
	content, ok := raw["content"]
	if !ok || len(content) == 0 {
		return errors.New("content is required")
	}
	var text string
	if json.Unmarshal(content, &text) != nil || strings.TrimSpace(text) == "" {
		return errors.New("content must be a non-empty string")
	}
	if tokenizer, ok := raw["tokenizer"]; ok {
		if json.Unmarshal(tokenizer, &text) != nil || strings.TrimSpace(text) == "" {
			return errors.New("tokenizer must be a non-empty string")
		}
	}
	for _, field := range []string{"return_tokens", "return_chunks"} {
		if value, ok := raw[field]; ok {
			var flag bool
			if json.Unmarshal(value, &flag) != nil {
				return errors.New(field + " must be a boolean")
			}
		}
	}
	if value, ok := raw["max_chunk_length"]; ok {
		var length float64
		if json.Unmarshal(value, &length) != nil || length <= 0 {
			return errors.New("max_chunk_length must be a positive number")
		}
	}
	return nil
}
