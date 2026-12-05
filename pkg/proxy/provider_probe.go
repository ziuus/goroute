package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ziuus/goroute/pkg/catalog"
	"github.com/ziuus/goroute/pkg/config"
	"github.com/ziuus/goroute/pkg/quota"
)

// ─── provider account/model probes ───────────────────────────────────────────
//
// OmniRoute reads the account saturation signal per provider in
// src/lib/quota/saturationSignals.ts:
//   - claude/anthropic → GET https://api.anthropic.com/api/oauth/usage, using
//     quotas["session (5h)"].used and quotas["weekly (7d)"].used (percent used
//     0..100), clamped to 0..1 (saturationSignals.ts:428-520,
//     planWindowReading.ts:130-146).
//   - codex → GET https://chatgpt.com/backend-api/wham/usage, using
//     rate_limit.primary_window / secondary_window percentUsed
//     (codexQuotaFetcher.ts:45, codexQuotaParser.ts:105-130,
//     saturationSignals.ts:306-345).
//   - every other provider → getUsageForProvider (saturationSignals.ts:616-628),
//     a per-provider fetcher table in open-sse/services/usage.ts. GoRoute has no
//     probe for those provider-specific endpoints, so it fails open with 0, the
//     same value getSaturation returns on a failed read
//     (saturationSignals.ts:676-690).
//
// The synced model list is OmniRoute's per-connection /models discovery stored
// in key_value/syncedAvailableModels (src/lib/db/models.ts:461-478), refreshed
// on connection create and by the 6-hour sync cycle
// (src/shared/services/modelSyncScheduler.ts:19, 283-330).

const providerProbeTimeout = 5 * time.Second

func providerHTTPClient() *http.Client {
	return &http.Client{Timeout: providerProbeTimeout}
}

func (s *Server) providerConfig(connection string) (config.ProviderConfig, bool) {
	cfg, _ := config.Load(s.cfgPath)
	if cfg == nil {
		return config.ProviderConfig{}, false
	}
	for _, provider := range cfg.Providers {
		if strings.EqualFold(provider.ID, connection) {
			return provider, true
		}
		for _, account := range provider.Accounts {
			if strings.EqualFold(account.ID, connection) {
				return provider, true
			}
		}
	}
	return config.ProviderConfig{}, false
}

func providerBaseURL(provider config.ProviderConfig, providerID string) string {
	if strings.TrimSpace(provider.BaseURL) != "" {
		return strings.TrimSuffix(provider.BaseURL, "/")
	}
	if entry := catalog.FindEntry(providerID); entry != nil && entry.BaseURL != "" {
		return strings.TrimSuffix(entry.BaseURL, "/")
	}
	return ""
}

func originOf(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return ""
	}
	return parsed.Scheme + "://" + parsed.Host
}

func modelsURL(base string) string {
	base = strings.TrimSuffix(base, "/")
	if strings.HasSuffix(base, "/v1") || strings.HasSuffix(base, "/v1beta/openai") {
		return base + "/models"
	}
	return base + "/v1/models"
}

func clampFraction(value float64) float64 {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0
	}
	return math.Min(1, math.Max(0, value))
}

func probeNumber(record map[string]any, key string) (float64, bool) {
	raw, ok := record[key]
	if !ok {
		return 0, false
	}
	switch value := raw.(type) {
	case float64:
		return value, true
	case json.Number:
		parsed, err := value.Float64()
		return parsed, err == nil
	}
	return 0, false
}

func probeString(record map[string]any, key string) string {
	if raw, ok := record[key].(string); ok {
		return raw
	}
	return ""
}

// probeProviderModels fetches the connection's live /models list, the input of
// OmniRoute's syncedAvailableModels sync. An unsuccessful read returns an error
// so the caller keeps the previous snapshot.
func (s *Server) probeProviderModels(connection, providerID string) ([]string, error) {
	provider, _ := s.providerConfig(connection)
	base := providerBaseURL(provider, providerID)
	if base == "" {
		return nil, fmt.Errorf("no base url for %s", connection)
	}
	req, err := http.NewRequest(http.MethodGet, modelsURL(base), nil)
	if err != nil {
		return nil, err
	}
	if provider.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+provider.APIKey)
	}
	for key, value := range provider.Headers {
		req.Header.Set(key, value)
	}
	resp, err := providerHTTPClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("models probe status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	var body struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, err
	}
	models := make([]string, 0, len(body.Data))
	seen := map[string]bool{}
	for _, model := range body.Data {
		id := strings.TrimSpace(model.ID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		models = append(models, id)
	}
	if len(models) == 0 {
		// persistNonEmptyDiscoveredModels keeps the previous catalog when a sync
		// finds nothing (src/lib/providerModels/modelDiscovery.ts:846).
		return nil, fmt.Errorf("models probe returned no models")
	}
	return models, nil
}

// probeProviderUsage reads the account's percent windows from the provider
// endpoint OmniRoute probes for that provider.
func (s *Server) probeProviderUsage(connection, providerID string) (map[string]quota.ProviderWindow, string, error) {
	provider, _ := s.providerConfig(connection)
	if provider.APIKey == "" {
		// No credential means the account read cannot authenticate; OmniRoute's
		// fetchers return 0 in that case and getSaturation fails open.
		return nil, "", fmt.Errorf("no credential for %s", connection)
	}
	base := providerBaseURL(provider, providerID)
	switch strings.ToLower(providerID) {
	case "claude", "anthropic":
		origin := originOf(base)
		if origin == "" {
			origin = "https://api.anthropic.com"
		}
		req, err := http.NewRequest(http.MethodGet, origin+"/api/oauth/usage", nil)
		if err != nil {
			return nil, "", err
		}
		req.Header.Set("Authorization", "Bearer "+provider.APIKey)
		req.Header.Set("anthropic-version", "2023-06-01")
		req.Header.Set("anthropic-beta", "oauth-2025-04-20")
		body, err := doProbeJSON(req)
		if err != nil {
			return nil, "", err
		}
		windows := map[string]quota.ProviderWindow{}
		for source, window := range map[string]string{
			"five_hour": "5h", "seven_day": "weekly",
		} {
			entry, ok := body[source].(map[string]any)
			if !ok {
				continue
			}
			used, ok := probeNumber(entry, "utilization")
			if !ok {
				continue
			}
			windows[window] = quota.ProviderWindow{
				Used:    clampFraction(used / 100),
				ResetAt: probeString(entry, "resets_at"),
			}
		}
		// OmniRoute treats the longer window as the weekly plan saturation for
		// Claude (saturationSignals.ts:472-483).
		if weekly, ok := windows["weekly"]; ok {
			windows["monthly"] = weekly
		}
		if len(windows) == 0 {
			return nil, "", fmt.Errorf("claude usage has no plan windows")
		}
		return windows, "anthropic:/api/oauth/usage", nil
	case "codex":
		origin := originOf(base)
		if origin == "" {
			origin = "https://chatgpt.com"
		}
		req, err := http.NewRequest(http.MethodGet, origin+"/backend-api/wham/usage", nil)
		if err != nil {
			return nil, "", err
		}
		req.Header.Set("Authorization", "Bearer "+provider.APIKey)
		body, err := doProbeJSON(req)
		if err != nil {
			return nil, "", err
		}
		rateLimit, _ := body["rate_limit"].(map[string]any)
		windows := map[string]quota.ProviderWindow{}
		for source, window := range map[string]string{
			"primary_window": "5h", "secondary_window": "weekly",
		} {
			entry, ok := rateLimit[source].(map[string]any)
			if !ok {
				continue
			}
			used, ok := probeNumber(entry, "used_percent")
			if !ok {
				continue
			}
			windows[window] = quota.ProviderWindow{
				Used:    clampFraction(used / 100),
				ResetAt: probeString(entry, "reset_at"),
			}
		}
		if len(windows) == 0 {
			return nil, "", fmt.Errorf("codex usage has no plan windows")
		}
		return windows, "chatgpt:/backend-api/wham/usage", nil
	default:
		return nil, "", fmt.Errorf("no usage probe for provider %s", providerID)
	}
}

func doProbeJSON(req *http.Request) (map[string]any, error) {
	resp, err := providerHTTPClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("usage probe status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, err
	}
	return body, nil
}

// refreshProviderModels syncs the connection's live model list into the
// provider-state store. A failed read leaves the previous list in place.
func (s *Server) refreshProviderModels(connection, providerID string) {
	if s.providerState == nil {
		return
	}
	models, err := s.probeProviderModels(connection, providerID)
	if err != nil {
		return
	}
	now := time.Now().UTC()
	s.providerState.Update(connection, func(snapshot *quota.ProviderSnapshot) {
		snapshot.Provider = providerID
		snapshot.Models = models
		snapshot.ModelsFetchedAt = now
	})
}

// ensureProviderUsage reads the account usage snapshot when the cached reading
// is older than the saturation TTL. A failed read keeps the previous snapshot
// and the reader fails open to 0, as getSaturation does.
func (s *Server) ensureProviderUsage(connection, providerID string) {
	if s.providerState == nil {
		return
	}
	now := time.Now().UTC()
	if snapshot, ok := s.providerState.Get(connection); ok && s.providerState.UsageFresh(snapshot, now) {
		return
	}
	windows, source, err := s.probeProviderUsage(connection, providerID)
	if err != nil {
		return
	}
	s.providerState.Update(connection, func(snapshot *quota.ProviderSnapshot) {
		snapshot.Provider = providerID
		snapshot.Windows = windows
		snapshot.UsageSource = source
		snapshot.FetchedAt = now
	})
}

// providerSaturation returns the account's current fraction for a plan window,
// or false when no fresh reading exists (0 / unavailable in OmniRoute terms).
func (s *Server) providerSaturation(connection, providerID, window string) (quota.ProviderWindow, bool) {
	if s.providerState == nil {
		return quota.ProviderWindow{}, false
	}
	s.ensureProviderUsage(connection, providerID)
	snapshot, ok := s.providerState.Get(connection)
	if !ok || !s.providerState.UsageFresh(snapshot, time.Now().UTC()) {
		return quota.ProviderWindow{}, false
	}
	reading, ok := snapshot.Windows[window]
	if !ok {
		return quota.ProviderWindow{}, false
	}
	return reading, true
}

// providerModels returns the connection's synced models when the snapshot is
// fresh (30 days, syncedCatalogFreshness.ts), else the provider registry list
// OmniRoute falls back to when nothing has been synced (quotaCombos.ts:97-107).
func (s *Server) providerModels(connection, providerID string) []string {
	if s.providerState != nil {
		if snapshot, ok := s.providerState.Get(connection); ok &&
			s.providerState.ModelsFresh(snapshot, time.Now().UTC()) {
			return append([]string(nil), snapshot.Models...)
		}
	}
	entry := catalog.FindEntry(providerID)
	if entry == nil {
		return nil
	}
	return append([]string(nil), entry.Models...)
}
