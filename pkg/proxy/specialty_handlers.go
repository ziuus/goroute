package proxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/ziuus/goroute/pkg/catalog"
	"github.com/ziuus/goroute/pkg/config"
	"github.com/ziuus/goroute/pkg/embedding"
	"github.com/ziuus/goroute/pkg/moderation"
	"github.com/ziuus/goroute/pkg/rerank"
	"github.com/ziuus/goroute/pkg/upstream"
)

const (
	specialtyEmbedding  = "embedding"
	specialtyRerank     = "rerank"
	specialtyModeration = "moderation"
)

// specialtyTarget is the resolved upstream for one moderation / embedding /
// rerank request.
type specialtyTarget struct {
	provider   *config.ProviderConfig
	entry      *catalog.CatalogEntry
	model      string
	endpoint   string
	format     string
	authHeader string
}

func specialtyEndpoint(entry *catalog.CatalogEntry, kind string) (string, string) {
	if entry == nil {
		return "", ""
	}
	switch kind {
	case specialtyEmbedding:
		return entry.EmbeddingBaseURL, entry.EmbeddingFormat
	case specialtyRerank:
		return entry.RerankBaseURL, entry.RerankFormat
	case specialtyModeration:
		return entry.ModerationBaseURL, entry.ModerationFormat
	}
	return "", ""
}

// specialtyAuthHeader returns the auth shape the family's own registry declares.
// It falls back to the entry's chat auth header only when the family endpoint
// carries none, so a provider that authenticates differently per API is called
// the way its registry says.
func specialtyAuthHeader(entry *catalog.CatalogEntry, kind string) string {
	if entry == nil {
		return "bearer"
	}
	switch kind {
	case specialtyEmbedding:
		if entry.EmbeddingAuthHeader != "" {
			return entry.EmbeddingAuthHeader
		}
	case specialtyRerank:
		if entry.RerankAuthHeader != "" {
			return entry.RerankAuthHeader
		}
	case specialtyModeration:
		if entry.ModerationAuthHeader != "" {
			return entry.ModerationAuthHeader
		}
	}
	if entry.AuthHeader != "" {
		return entry.AuthHeader
	}
	return "bearer"
}

// specialtyAuthRequired reports whether a credential must be present. Registries
// mark local/no-auth providers with authType "none" even when the entry still
// carries a bearer header, and those must not demand credentials.
func specialtyAuthRequired(entry *catalog.CatalogEntry, authHeader, kind string) bool {
	if strings.EqualFold(authHeader, "none") {
		return false
	}
	if entry == nil {
		return true
	}
	authType := ""
	switch kind {
	case specialtyEmbedding:
		authType = entry.EmbeddingAuthType
	case specialtyRerank:
		authType = entry.RerankAuthType
	case specialtyModeration:
		authType = entry.ModerationAuthType
	}
	return !strings.EqualFold(authType, "none")
}

func specialtyModels(entry *catalog.CatalogEntry, kind string) []string {
	if entry == nil {
		return nil
	}
	switch kind {
	case specialtyEmbedding:
		return entry.EmbeddingModels
	case specialtyRerank:
		return entry.RerankModels
	case specialtyModeration:
		return entry.ModerationModels
	}
	return nil
}

func specialtyPath(kind string) string {
	switch kind {
	case specialtyEmbedding:
		return "/embeddings"
	case specialtyRerank:
		return "/rerank"
	case specialtyModeration:
		return "/moderations"
	}
	return ""
}

// specialtyDefaultFormat is the wire protocol assumed for a generic provider the
// caller named explicitly, mirroring the industry-standard shape for the family.
func specialtyDefaultFormat(kind string) string {
	switch kind {
	case specialtyRerank:
		return "cohere"
	default:
		return "openai"
	}
}

func specialtyFormatSupported(kind, format string) bool {
	switch kind {
	case specialtyEmbedding:
		return catalog.EmbeddingFormatSupported(format)
	case specialtyRerank:
		return catalog.RerankFormatSupported(format)
	case specialtyModeration:
		return catalog.ModerationFormatSupported(format)
	}
	return false
}

func configuredProvider(cfg *config.Config, id string) *config.ProviderConfig {
	for i := range cfg.Providers {
		if cfg.Providers[i].ID == id {
			return &cfg.Providers[i]
		}
	}
	return nil
}

func providerCredential(p *config.ProviderConfig) string {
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

// availableSpecialtyProviders lists the configured providers that declare an
// endpoint for this family, so error messages name real options.
func availableSpecialtyProviders(cfg *config.Config, kind string) []string {
	var ids []string
	for i := range cfg.Providers {
		entry := catalog.FindEntry(cfg.Providers[i].ID)
		if endpoint, _ := specialtyEndpoint(entry, kind); endpoint != "" {
			ids = append(ids, cfg.Providers[i].ID)
		}
	}
	sort.Strings(ids)
	return ids
}

// resolveSpecialty picks the upstream for a family request. It never guesses:
// the provider comes from ?provider=, from a "provider/model" prefix, or from an
// exact model match in that family's registry — otherwise the request fails and
// names the providers it could have used.
func (s *Server) resolveSpecialty(cfg *config.Config, kind, requested, model string) (*specialtyTarget, error) {
	if requested == "" && strings.Contains(model, "/") {
		prefix, rest := model[:strings.Index(model, "/")], model[strings.Index(model, "/")+1:]
		if configuredProvider(cfg, prefix) != nil {
			requested, model = prefix, rest
		}
	}

	if requested != "" {
		p := configuredProvider(cfg, requested)
		if p == nil {
			return nil, fmt.Errorf("provider %q is not configured", requested)
		}
		entry := catalog.FindEntry(requested)
		endpoint, format := specialtyEndpoint(entry, kind)
		authHeader := specialtyAuthHeader(entry, kind)
		if endpoint == "" {
			// Generic fallback: only for a provider the caller named explicitly.
			base := strings.TrimRight(p.BaseURL, "/")
			if base == "" {
				return nil, fmt.Errorf("provider %q has no %s endpoint configured", requested, kind)
			}
			endpoint = base + specialtyPath(kind)
			format = specialtyDefaultFormat(kind)
			if entry != nil && strings.EqualFold(entry.Credential, "none") {
				authHeader = "none"
			}
		}
		return &specialtyTarget{
			provider: p, entry: entry, model: model,
			endpoint: endpoint, format: format, authHeader: authHeader,
		}, nil
	}

	if model == "" {
		return nil, fmt.Errorf("model is required")
	}
	for i := range cfg.Providers {
		p := &cfg.Providers[i]
		entry := catalog.FindEntry(p.ID)
		endpoint, format := specialtyEndpoint(entry, kind)
		if endpoint == "" {
			continue
		}
		for _, known := range specialtyModels(entry, kind) {
			if known == model {
				return &specialtyTarget{
					provider: p, entry: entry, model: model,
					endpoint: endpoint, format: format, authHeader: specialtyAuthHeader(entry, kind),
				}, nil
			}
		}
	}

	available := availableSpecialtyProviders(cfg, kind)
	if len(available) == 0 {
		return nil, fmt.Errorf("no %s-capable provider is configured; add one to use /v1/%s", kind, map[string]string{
			specialtyEmbedding: "embeddings", specialtyRerank: "rerank", specialtyModeration: "moderations",
		}[kind])
	}
	return nil, fmt.Errorf("model %q is not in the %s registry of any configured provider (%s); prefix the model with a provider id or pass ?provider=<id>", model, kind, strings.Join(available, ", "))
}

// specialtyBlockedMessage explains exactly why a declared family endpoint cannot
// be used, using the catalog's per-family reason when one exists.
func specialtyBlockedMessage(target *specialtyTarget, kind string) string {
	reason := ""
	if target.entry != nil {
		switch kind {
		case specialtyEmbedding:
			reason = target.entry.EmbeddingUnsupportedReason
		case specialtyRerank:
			reason = target.entry.RerankUnsupportedReason
		case specialtyModeration:
			reason = target.entry.ModerationUnsupportedReason
		}
	}
	if reason == "" {
		reason = fmt.Sprintf("support for the %q %s protocol (not implemented)", target.format, kind)
	}
	return fmt.Sprintf("provider %s cannot serve %s: it needs %s", target.provider.ID, kind, reason)
}

func writeJSONError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": message, "type": "invalid_request_error"},
	})
}

func relayUpstream(w http.ResponseWriter, res *upstream.Response) {
	contentType := res.ContentType
	if contentType == "" {
		contentType = "application/json"
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(res.StatusCode)
	_, _ = w.Write(res.Body)
}

func (s *Server) loadConfigForSpecialty() *config.Config {
	cfg, _ := config.Load(s.cfgPath)
	if cfg == nil {
		cfg = &config.Config{}
	}
	return cfg
}

// handleModerations dispatches to a real provider from the moderation registry.
// There is no synthetic verdict: a missing or unsupported provider is an error.
func (s *Server) handleModerations(w http.ResponseWriter, r *http.Request) {
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to read body: "+err.Error())
		return
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(bodyBytes, &fields); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request json: "+err.Error())
		return
	}
	input, ok := fields["input"]
	if !ok || len(input) == 0 {
		writeJSONError(w, http.StatusBadRequest, "input is required")
		return
	}
	model := "omni-moderation-latest"
	if raw, ok := fields["model"]; ok {
		if parsed := strings.TrimSpace(string(raw)); parsed != "" && parsed != "null" {
			_ = json.Unmarshal(raw, &model)
		}
	}

	cfg := s.loadConfigForSpecialty()
	target, err := s.resolveSpecialty(cfg, specialtyModeration, r.URL.Query().Get("provider"), model)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !specialtyFormatSupported(specialtyModeration, target.format) {
		writeJSONError(w, http.StatusBadRequest, specialtyBlockedMessage(target, specialtyModeration))
		return
	}
	credential := providerCredential(target.provider)
	if credential == "" && specialtyAuthRequired(target.entry, target.authHeader, specialtyModeration) {
		writeJSONError(w, http.StatusUnauthorized, fmt.Sprintf("provider %s has no credential configured", target.provider.ID))
		return
	}

	res, err := moderation.Do(r.Context(), moderation.Spec{
		ProviderID: target.provider.ID,
		BaseURL:    target.endpoint,
		AuthHeader: target.authHeader,
		Format:     target.format,
	}, credential, target.model, input)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	relayUpstream(w, res)
}

// handleEmbeddings dispatches to a provider from the embedding registry.
func (s *Server) handleEmbeddings(w http.ResponseWriter, r *http.Request) {
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to read body: "+err.Error())
		return
	}
	var fields map[string]any
	if err := json.Unmarshal(bodyBytes, &fields); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request json: "+err.Error())
		return
	}
	model, _ := fields["model"].(string)
	if model == "" {
		writeJSONError(w, http.StatusBadRequest, "model is required")
		return
	}

	cfg := s.loadConfigForSpecialty()
	target, err := s.resolveSpecialty(cfg, specialtyEmbedding, r.URL.Query().Get("provider"), model)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !specialtyFormatSupported(specialtyEmbedding, target.format) {
		writeJSONError(w, http.StatusBadRequest, specialtyBlockedMessage(target, specialtyEmbedding))
		return
	}
	credential := providerCredential(target.provider)
	if credential == "" && specialtyAuthRequired(target.entry, target.authHeader, specialtyEmbedding) {
		writeJSONError(w, http.StatusUnauthorized, fmt.Sprintf("provider %s has no credential configured", target.provider.ID))
		return
	}

	fields["model"] = target.model
	payload, err := json.Marshal(fields)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := embedding.Do(r.Context(), embedding.Spec{
		ProviderID: target.provider.ID,
		BaseURL:    target.endpoint,
		AuthHeader: target.authHeader,
		Format:     target.format,
		Region:     embedding.BedrockRegionFromEndpoint(target.provider.BaseURL),
	}, credential, payload)
	if err != nil {
		// A caller-side input problem is a 400, not a provider failure.
		var rejected *embedding.RejectedError
		if errors.As(err, &rejected) {
			writeJSONError(w, http.StatusBadRequest, rejected.Message)
			return
		}
		// A credential the provider rejects is the caller's to fix, not a
		// provider outage.
		var authErr *embedding.AuthError
		if errors.As(err, &authErr) {
			writeJSONError(w, http.StatusUnauthorized, authErr.Message)
			return
		}
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	relayUpstream(w, res)
}

// handleRerank dispatches to a provider from the rerank registry.
func (s *Server) handleRerank(w http.ResponseWriter, r *http.Request) {
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to read body: "+err.Error())
		return
	}
	var fields map[string]any
	if err := json.Unmarshal(bodyBytes, &fields); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request json: "+err.Error())
		return
	}
	model, _ := fields["model"].(string)
	if model == "" {
		writeJSONError(w, http.StatusBadRequest, "model is required")
		return
	}

	cfg := s.loadConfigForSpecialty()
	target, err := s.resolveSpecialty(cfg, specialtyRerank, r.URL.Query().Get("provider"), model)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !specialtyFormatSupported(specialtyRerank, target.format) {
		writeJSONError(w, http.StatusBadRequest, specialtyBlockedMessage(target, specialtyRerank))
		return
	}
	credential := providerCredential(target.provider)
	if credential == "" && specialtyAuthRequired(target.entry, target.authHeader, specialtyRerank) {
		writeJSONError(w, http.StatusUnauthorized, fmt.Sprintf("provider %s has no credential configured", target.provider.ID))
		return
	}

	fields["model"] = target.model
	payload, err := json.Marshal(fields)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := rerank.Do(r.Context(), rerank.Spec{
		ProviderID: target.provider.ID,
		BaseURL:    target.endpoint,
		AuthHeader: target.authHeader,
		Format:     target.format,
	}, credential, payload)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	relayUpstream(w, res)
}
