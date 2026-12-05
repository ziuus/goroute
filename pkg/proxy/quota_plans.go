package proxy

import (
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/ziuus/goroute/pkg/catalog"
	"github.com/ziuus/goroute/pkg/config"
	"github.com/ziuus/goroute/pkg/quota"
)

// ─── quota provider plans and dry-run preview ────────────────────────────────
//
// OmniRoute serves the provider-plan surface at /api/quota/plans and the
// per-connection plan at /api/quota/plans/{connectionId}
// (src/app/api/quota/plans/route.ts, plans/[connectionId]/route.ts), backed by
// the provider_plans table (src/lib/db/providerPlans.ts) and the catalog
// registry (src/lib/quota/planRegistry.ts) with resolver precedence from
// planResolver.ts. The dry-run /api/quota/preview route (preview/route.ts)
// validates the same query schema and returns `{decision}` from
// enforceQuotaShare without consuming anything.
//
// GoRoute stores manual overrides in pkg/quota.PlanStore, resolves plans with
// the same precedence, and derives consumption from its request log (the only
// consumption record it keeps).

const (
	planSourceAuto   = "auto"
	planSourceManual = "manual"
)

func windowDuration(window string) time.Duration {
	switch window {
	case "5h":
		return 5 * time.Hour
	case "hourly":
		return time.Hour
	case "daily":
		return 24 * time.Hour
	case "weekly":
		return 7 * 24 * time.Hour
	case "monthly":
		return 30 * 24 * time.Hour
	}
	return 0
}

func logConsumption(entry RequestLog, unit string) float64 {
	switch unit {
	case "requests":
		return 1
	case "tokens":
		return float64(entry.InputTokens + entry.OutputTokens)
	case "usd":
		if cost, ok := quota.EstimateCost(entry.Model, entry.InputTokens, entry.OutputTokens); ok {
			return cost
		}
	}
	return 0
}

// poolProviderNames returns the provider ids and aliases a pool's connections
// resolve to, used to attribute request-log rows to the pool.
func (s *Server) poolProviderNames(cfg *config.Config, pool quota.QuotaPool) map[string]bool {
	names := map[string]bool{}
	connections := pool.ConnectionIDs
	if len(connections) == 0 {
		connections = []string{pool.ConnectionID}
	}
	for _, connection := range connections {
		id, alias, ok := connectionProvider(cfg, connection)
		if !ok {
			continue
		}
		names[strings.ToLower(id)] = true
		if alias != "" {
			names[strings.ToLower(alias)] = true
		}
	}
	return names
}

// poolConsumption is the pool-wide (and per-key) consumption of one dimension
// over its window, read from the request log for the pool's provider.
func (s *Server) poolConsumption(cfg *config.Config, pool quota.QuotaPool, dim quota.QuotaDimension, now time.Time) (float64, map[string]float64) {
	names := s.poolProviderNames(cfg, pool)
	perKey := map[string]float64{}
	total := 0.0
	window := windowDuration(dim.Window)
	if window <= 0 || len(names) == 0 {
		return 0, perKey
	}
	start := now.Add(-window)
	allocated := map[string]bool{}
	for _, allocation := range pool.Allocations {
		allocated[allocation.APIKeyID] = true
	}
	for _, entry := range RecentLogs(0) {
		if entry.Timestamp.Before(start) || !names[strings.ToLower(entry.Provider)] {
			continue
		}
		if !allocated[entry.APIKeyID] {
			continue
		}
		value := logConsumption(entry, dim.Unit)
		perKey[entry.APIKeyID] += value
		total += value
	}
	return total, perKey
}

func (s *Server) keyPoolConsumption(cfg *config.Config, pool quota.QuotaPool, keyID string, dim quota.QuotaDimension, now time.Time) float64 {
	_, perKey := s.poolConsumption(cfg, pool, dim, now)
	return perKey[keyID]
}

// resolvedPlanForPool resolves the effective plan from the pool's canonical
// connection, as enforce.ts does (#13876).
func (s *Server) resolvedPlanForPool(cfg *config.Config, pool quota.QuotaPool) quota.ProviderPlan {
	provider := "unknown"
	if id, _, ok := poolProvider(cfg, pool); ok {
		provider = id
	}
	return s.planStore.Resolve(pool.ConnectionID, provider)
}

// ─── fair-share decision (port of src/lib/quota/fairShare.ts) ────────────────

type fairShareDimension struct {
	Unit              string
	Window            string
	Limit             float64
	ConsumedTotal     float64
	GlobalUsedPercent float64
	BorrowAvailable   *float64
}

type fairShareAllocation struct {
	Weight   float64
	CapValue *float64
	CapUnit  string
	Policy   string
}

type fairShareBlocked struct {
	Unit     string
	Window   string
	Consumed float64
	Ceiling  float64
}

type fairShareDecision struct {
	Kind      string
	Reason    string
	Penalized bool
	Blocked   *fairShareBlocked
}

func normalizePolicy(policy string) string {
	if policy == "hard" || policy == "soft" || policy == "burst" {
		return policy
	}
	return "hard"
}

func decideFairShare(dimensions []fairShareDimension, allocation fairShareAllocation,
	consumedByThisKey map[string]float64, threshold float64) fairShareDecision {
	if len(dimensions) == 0 {
		return fairShareDecision{Kind: "allow", Reason: "ok"}
	}
	policy := normalizePolicy(allocation.Policy)
	penalized := false
	blockAt := func(reason string, dim fairShareDimension, consumed, ceiling float64) fairShareDecision {
		return fairShareDecision{Kind: "block", Reason: reason, Blocked: &fairShareBlocked{
			Unit: dim.Unit, Window: dim.Window, Consumed: consumed, Ceiling: ceiling,
		}}
	}
	for _, dim := range dimensions {
		key := dim.Unit + ":" + dim.Window
		consumed := consumedByThisKey[key]
		fairShare := allocation.Weight / 100 * dim.Limit

		if allocation.CapValue != nil && allocation.CapUnit == dim.Unit && consumed >= *allocation.CapValue {
			return fairShareDecision{Kind: "block", Reason: "cap-absolute"}
		}
		if dim.ConsumedTotal >= dim.Limit {
			return blockAt("global-saturated", dim, dim.ConsumedTotal, dim.Limit)
		}
		strict := dim.BorrowAvailable != nil || dim.GlobalUsedPercent >= threshold
		if strict {
			switch policy {
			case "hard":
				ceiling := fairShare
				if dim.BorrowAvailable != nil {
					ceiling += *dim.BorrowAvailable
				}
				if consumed >= ceiling {
					return blockAt("fair-share", dim, consumed, ceiling)
				}
			case "soft":
				if consumed >= fairShare {
					penalized = true
				}
			}
			continue
		}
		switch policy {
		case "hard":
			if consumed >= dim.Limit {
				return blockAt("global-saturated", dim, consumed, dim.Limit)
			}
		case "soft":
			if consumed >= fairShare {
				penalized = true
			}
		}
	}
	return fairShareDecision{Kind: "allow", Reason: "ok", Penalized: penalized}
}

func fairShareMessage(reason, provider string) string {
	switch reason {
	case "fair-share":
		return "Quota share limit reached for your API key on " + provider
	case "cap-absolute":
		return "Absolute quota cap reached for your API key on " + provider
	case "global-saturated":
		return "Provider " + provider + " quota window is saturated; no shared capacity available"
	}
	return "Quota share enforcement blocked the request"
}

// enforcePreview is enforceQuotaShare's read-only path for /api/quota/preview:
// it never consumes, and an allocation miss allows (enforce.ts:71-104).
func (s *Server) enforcePreview(keyID, poolID string, now time.Time) map[string]any {
	pool, ok := s.poolStore.Get(poolID)
	if !ok {
		return nil
	}
	cfg, _ := config.Load(s.cfgPath)
	if cfg == nil {
		cfg = &config.Config{}
	}
	var allocation *quota.PoolAllocation
	index := -1
	for i := range pool.Allocations {
		if pool.Allocations[i].APIKeyID == keyID {
			index = i
			allocation = &pool.Allocations[i]
			break
		}
	}
	if allocation == nil {
		return map[string]any{"kind": "allow"}
	}
	plan := s.resolvedPlanForPool(cfg, pool)
	if len(plan.Dimensions) == 0 {
		return map[string]any{"kind": "allow"}
	}
	connections := len(pool.ConnectionIDs)
	if connections == 0 {
		connections = 1
	}
	weights := effectiveWeights(pool.Allocations)
	weight := weights[index]
	dimensions := make([]fairShareDimension, 0, len(plan.Dimensions))
	consumedByThisKey := map[string]float64{}
	for _, dim := range plan.Dimensions {
		if !(dim.Limit > math.Nextafter(0, 1)) {
			continue
		}
		limit := dim.Limit * float64(connections)
		total, perKey := s.poolConsumption(cfg, pool, dim, now)
		consumed := perKey[keyID]
		globalUsed := 0.0
		if limit > 0 {
			globalUsed = math.Min(1, total/limit)
		}
		entry := fairShareDimension{
			Unit: dim.Unit, Window: dim.Window, Limit: limit,
			ConsumedTotal: total, GlobalUsedPercent: globalUsed,
		}
		if pool.BorrowMode == "consent" {
			borrow := selfBorrowAvailable(pool, keyID, limit, now)
			entry.BorrowAvailable = &borrow
		}
		dimensions = append(dimensions, entry)
		consumedByThisKey[dim.Unit+":"+dim.Window] = consumed
	}
	decision := decideFairShare(dimensions, fairShareAllocation{
		Weight: weight, CapValue: allocation.CapValue, CapUnit: allocation.CapUnit,
		Policy: allocation.Policy,
	}, consumedByThisKey, 0.5)
	provider := plan.Provider
	if decision.Kind == "block" {
		body := map[string]any{
			"kind": "block", "reason": fairShareMessage(decision.Reason, provider),
			"httpStatus": 429,
		}
		return body
	}
	if decision.Penalized {
		return map[string]any{"kind": "allow", "deprioritize": true}
	}
	return map[string]any{"kind": "allow"}
}

// ─── admin routes ────────────────────────────────────────────────────────────

func (s *Server) resolvePlanProvider(connectionID string) string {
	cfg, _ := config.Load(s.cfgPath)
	if cfg == nil {
		return "unknown"
	}
	if id, _, ok := connectionProvider(cfg, connectionID); ok {
		return id
	}
	return "unknown"
}

func planJSON(plan quota.ProviderPlan) map[string]any {
	dimensions := make([]map[string]any, 0, len(plan.Dimensions))
	for _, dim := range plan.Dimensions {
		dimensions = append(dimensions, map[string]any{
			"unit": dim.Unit, "window": dim.Window, "limit": dim.Limit,
		})
	}
	var connectionID any
	if plan.ConnectionID != nil {
		connectionID = *plan.ConnectionID
	}
	return map[string]any{
		"connectionId": connectionID, "provider": plan.Provider,
		"dimensions": dimensions, "source": plan.Source,
	}
}

// handleQuotaPlans implements GET /api/quota/plans.
func (s *Server) handleQuotaPlans(w http.ResponseWriter, r *http.Request) {
	if !s.requireManagement(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		compatAdminError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	plans := s.planStore.ListMerged()
	out := make([]map[string]any, 0, len(plans))
	for _, plan := range plans {
		out = append(out, planJSON(plan))
	}
	compatJSON(w, http.StatusOK, map[string]any{"plans": out})
}

// handleQuotaPlanByConnection implements GET/PUT/DELETE
// /api/quota/plans/{connectionId}.
func (s *Server) handleQuotaPlanByConnection(w http.ResponseWriter, r *http.Request) {
	if !s.requireManagement(w, r) {
		return
	}
	connectionID := chi.URLParam(r, "connectionId")
	switch r.Method {
	case http.MethodGet:
		if plan, ok := s.planStore.Get(connectionID); ok {
			compatJSON(w, http.StatusOK, map[string]any{"plan": planJSON(plan)})
			return
		}
		provider := s.resolvePlanProvider(connectionID)
		compatJSON(w, http.StatusOK, map[string]any{
			"plan": planJSON(s.planStore.Resolve(connectionID, provider)),
		})
	case http.MethodPut:
		body, ok := decodeAdminJSON(w, r)
		if !ok {
			compatAdminError(w, http.StatusBadRequest, "Expected a JSON object")
			return
		}
		raw, present := body["dimensions"]
		if !present {
			compatAdminError(w, http.StatusBadRequest, "Invalid plan body")
			return
		}
		items, ok := raw.([]any)
		if !ok || len(items) == 0 {
			compatAdminError(w, http.StatusBadRequest, "Invalid plan body")
			return
		}
		dimensions := make([]quota.QuotaDimension, 0, len(items))
		for _, item := range items {
			entry, ok := item.(map[string]any)
			if !ok {
				compatAdminError(w, http.StatusBadRequest, "Invalid plan body")
				return
			}
			unit, _ := reasonString(entry["unit"])
			window, _ := reasonString(entry["window"])
			number, ok := entry["limit"].(json.Number)
			if !ok {
				compatAdminError(w, http.StatusBadRequest, "Invalid plan body")
				return
			}
			limit, err := number.Float64()
			if err != nil {
				compatAdminError(w, http.StatusBadRequest, "Invalid plan body")
				return
			}
			dim := quota.QuotaDimension{Unit: unit, Window: window, Limit: limit}
			if !quota.ValidDimension(dim) {
				compatAdminError(w, http.StatusBadRequest, "Invalid plan body")
				return
			}
			dimensions = append(dimensions, dim)
		}
		provider := s.resolvePlanProvider(connectionID)
		s.planStore.Upsert(connectionID, provider, dimensions, planSourceManual)
		if plan, ok := s.planStore.Get(connectionID); ok {
			compatJSON(w, http.StatusOK, map[string]any{"plan": planJSON(plan)})
			return
		}
		compatAdminError(w, http.StatusInternalServerError, "Failed to upsert plan")
	case http.MethodDelete:
		s.planStore.Delete(connectionID)
		w.WriteHeader(http.StatusNoContent)
	default:
		compatAdminError(w, http.StatusMethodNotAllowed, "Method not allowed")
	}
}

func reasonString(raw any) (string, bool) {
	value, ok := raw.(string)
	return value, ok
}

// handleQuotaPreview implements GET /api/quota/preview. The estimated* inputs
// are validated like QuotaPreviewQuerySchema but, exactly as enforce.ts does,
// they do not change the read-only decision.
func (s *Server) handleQuotaPreview(w http.ResponseWriter, r *http.Request) {
	if !s.requireManagement(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		compatAdminError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	query := r.URL.Query()
	keyID := query.Get("apiKeyId")
	poolID := query.Get("poolId")
	if strings.TrimSpace(keyID) == "" || strings.TrimSpace(poolID) == "" {
		compatAdminError(w, http.StatusBadRequest, "apiKeyId and poolId are required")
		return
	}
	for _, name := range []string{"estimatedTokens", "estimatedUsd"} {
		if raw := query.Get(name); raw != "" {
			value, err := strconv.ParseFloat(raw, 64)
			if err != nil || value < 0 || math.IsInf(value, 0) || math.IsNaN(value) {
				compatAdminError(w, http.StatusBadRequest, "estimatedTokens and estimatedUsd must be non-negative numbers")
				return
			}
		}
	}
	if raw := query.Get("estimatedRequests"); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 0 {
			compatAdminError(w, http.StatusBadRequest, "estimatedRequests must be a non-negative integer")
			return
		}
	}
	if _, ok := s.poolStore.Get(poolID); !ok {
		compatAdminError(w, http.StatusNotFound, "Pool not found")
		return
	}
	decision := s.enforcePreview(keyID, poolID, time.Now().UTC())
	if decision == nil {
		compatAdminError(w, http.StatusNotFound, "Pool not found")
		return
	}
	compatJSON(w, http.StatusOK, map[string]any{"decision": decision})
}

// ─── qtSd key models ─────────────────────────────────────────────────────────

// quotaKeyScope is quotaKey.resolveQuotaKeyScope: the group slugs a key's
// allowed pools reach, plus their providers, gated on a resolvable connection.
func (s *Server) quotaKeyScope(allowedQuotas []string) (map[string]bool, []string) {
	cfg, _ := config.Load(s.cfgPath)
	if cfg == nil {
		cfg = &config.Config{}
	}
	slugs := map[string]bool{}
	providers := []string{}
	seenProviders := map[string]bool{}
	if len(allowedQuotas) == 0 {
		return slugs, providers
	}
	groupIDs := map[string]bool{}
	for _, poolID := range allowedQuotas {
		if pool, ok := s.poolStore.Get(poolID); ok {
			groupIDs[pool.GroupID] = true
		}
	}
	for groupID := range groupIDs {
		groupName := groupID
		if group, ok := s.poolStore.GetGroup(groupID); ok {
			groupName = group.Name
		}
		groupHasConnection := false
		for _, pool := range s.poolStore.ListAll() {
			if pool.GroupID != groupID {
				continue
			}
			connections := pool.ConnectionIDs
			if len(connections) == 0 {
				connections = []string{pool.ConnectionID}
			}
			for _, connection := range connections {
				id, _, ok := connectionProvider(cfg, connection)
				if !ok {
					continue
				}
				groupHasConnection = true
				if !seenProviders[id] {
					seenProviders[id] = true
					providers = append(providers, id)
				}
			}
		}
		if groupHasConnection {
			slugs[quota.QuotaGroupSlug(groupName)] = true
		}
	}
	return slugs, providers
}

// quotaKeyModels builds the qtSd/<groupSlug>/<provider>/<model> ids a key sees,
// the equivalent of listQuotaKeyModels + filterModelsToQuotaPools over the
// pool groups' catalog models.
func (s *Server) quotaKeyModels(key *config.VirtualKey) []string {
	if key == nil || len(key.AllowedQuotas) == 0 {
		return []string{}
	}
	slugs, providers := s.quotaKeyScope(key.AllowedQuotas)
	if len(slugs) == 0 {
		return []string{}
	}
	out := []string{}
	seen := map[string]bool{}
	for _, provider := range providers {
		entry := catalog.FindEntry(provider)
		if entry == nil {
			continue
		}
		for _, model := range entry.Models {
			for slug := range slugs {
				id := "qtSd/" + slug + "/" + entry.ID + "/" + model
				if !seen[id] {
					seen[id] = true
					out = append(out, id)
				}
			}
		}
	}
	return out
}

// handleQuotaKeyModels implements GET /api/quota/keys/{id}/models.
func (s *Server) handleQuotaKeyModels(w http.ResponseWriter, r *http.Request) {
	if !s.requireManagement(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		compatAdminError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	cfg, _ := config.Load(s.cfgPath)
	if cfg == nil {
		cfg = &config.Config{}
	}
	id := chi.URLParam(r, "id")
	var key *config.VirtualKey
	for i := range cfg.Keys {
		if cfg.Keys[i].ID == id {
			key = &cfg.Keys[i]
			break
		}
	}
	if key == nil {
		compatAdminError(w, http.StatusNotFound, "API key not found")
		return
	}
	compatJSON(w, http.StatusOK, map[string]any{"models": s.quotaKeyModels(key)})
}
