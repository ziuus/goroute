package proxy

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/ziuus/goroute/pkg/config"
	"github.com/ziuus/goroute/pkg/quota"
)

// ─── management quota pools ──────────────────────────────────────────────────
//
// OmniRoute exposes the quota-sharing admin surface at /api/quota/pools and
// /api/quota/groups (src/app/api/quota/pools/route.ts,
// src/app/api/quota/pools/[id]/route.ts, src/app/api/quota/groups/route.ts,
// src/app/api/quota/groups/[id]/route.ts, plus the pool usage/log/schedules
// siblings). Every route is management-authenticated, reads and writes the
// pool store, and returns the pool/group rows verbatim inside the same
// envelope ({pool}/{pools,total}/{group}/{groups}/{usage}/{events}/
// {schedules}).

func compatAdminError(w http.ResponseWriter, status int, message string) {
	errorType := "invalid_request_error"
	code := "invalid_request"
	switch {
	case status == http.StatusNotFound:
		errorType, code = "not_found_error", "not_found"
	case status == http.StatusConflict:
		errorType, code = "conflict_error", "conflict"
	case status >= 500:
		errorType, code = "server_error", "internal_error"
	case status == http.StatusUnauthorized:
		errorType, code = "authentication_error", "unauthorized"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": message, "type": errorType, "code": code},
	})
}

func (s *Server) requireManagement(w http.ResponseWriter, r *http.Request) bool {
	if s.managementAuthorized(r) {
		return true
	}
	compatAdminError(w, http.StatusUnauthorized, "Unauthorized")
	return false
}

func (s *Server) managementAuthorized(r *http.Request) bool {
	if key, ok := s.compatAuthorize(r); ok && key != nil {
		return true
	}
	if s.keyMgr == nil || !s.keyMgr.HasKeys() {
		// Open deployment: virtual-key auth is not required, but a presented
		// management token is still accepted.
	}
	if s.cliTokenValid(r) || s.dashboardSessionValid(r) {
		return true
	}
	// Trusted loopback internal callers are allowed, matching OmniRoute's
	// internal-service auth path.
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("X-OmniRoute-Peer-Locality")), "loopback") &&
		strings.TrimSpace(r.Header.Get("X-OmniRoute-Video-Bridge-Broker")) != "" {
		return true
	}
	return false
}

func (s *Server) readManagementToken(name string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	for _, path := range []string{
		filepath.Join(".", name),
	} {
		if raw, err := os.ReadFile(path); err == nil {
			if value := strings.TrimSpace(string(raw)); value != "" {
				return value
			}
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		for _, fileName := range []string{"cli_token", "dashboard_token"} {
			if raw, err := os.ReadFile(filepath.Join(home, ".goroute", fileName)); err == nil {
				if value := strings.TrimSpace(string(raw)); value != "" {
					// Only return when the requested name matches the file's role.
					if (name == "GOROUTE_CLI_TOKEN" && fileName == "cli_token") ||
						(name == "GOROUTE_DASHBOARD_TOKEN" && fileName == "dashboard_token") {
						return value
					}
				}
			}
		}
	}
	return ""
}

func (s *Server) cliTokenValid(r *http.Request) bool {
	token := s.readManagementToken("GOROUTE_CLI_TOKEN")
	if token == "" {
		return false
	}
	candidates := []string{
		strings.TrimSpace(r.Header.Get("X-CLI-Token")),
		strings.TrimSpace(r.Header.Get("X-OmniRoute-CLI-Token")),
	}
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		candidates = append(candidates, strings.TrimSpace(auth[7:]))
	}
	if cookie, err := r.Cookie("cli_token"); err == nil {
		candidates = append(candidates, strings.TrimSpace(cookie.Value))
	}
	if cookie, err := r.Cookie("goroute_cli_token"); err == nil {
		candidates = append(candidates, strings.TrimSpace(cookie.Value))
	}
	for _, candidate := range candidates {
		if candidate != "" && candidate == token {
			return true
		}
	}
	return false
}

func (s *Server) dashboardSessionValid(r *http.Request) bool {
	token := s.readManagementToken("GOROUTE_DASHBOARD_TOKEN")
	if token == "" {
		return false
	}
	candidates := []string{
		strings.TrimSpace(r.Header.Get("X-Dashboard-Token")),
	}
	for _, name := range []string{"goroute_session", "session", "auth_token"} {
		if cookie, err := r.Cookie(name); err == nil {
			candidates = append(candidates, strings.TrimSpace(cookie.Value))
		}
	}
	for _, candidate := range candidates {
		if candidate != "" && candidate == token {
			return true
		}
	}
	return false
}

func decodeAdminJSON(w http.ResponseWriter, r *http.Request) (map[string]any, bool) {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.UseNumber()
	var body map[string]any
	if err := decoder.Decode(&body); err != nil {
		return nil, false
	}
	return body, true
}

func adminString(body map[string]any, key string) (string, bool) {
	value, ok := body[key].(string)
	return value, ok
}

func parseAllocations(raw any) ([]quota.PoolAllocation, bool) {
	if raw == nil {
		return []quota.PoolAllocation{}, true
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, false
	}
	out := make([]quota.PoolAllocation, 0, len(items))
	for _, item := range items {
		entry, ok := item.(map[string]any)
		if !ok {
			return nil, false
		}
		apiKeyID, ok := adminString(entry, "apiKeyId")
		if !ok || apiKeyID == "" {
			return nil, false
		}
		weightRaw, ok := entry["weight"].(json.Number)
		if !ok {
			return nil, false
		}
		weight, err := weightRaw.Float64()
		if err != nil || weight < 0 || weight > 100 {
			return nil, false
		}
		policy, ok := adminString(entry, "policy")
		if !ok || (policy != "hard" && policy != "soft" && policy != "burst") {
			return nil, false
		}
		allocation := quota.PoolAllocation{APIKeyID: apiKeyID, Weight: weight, Policy: policy}
		if capValueRaw, present := entry["capValue"]; present {
			number, ok := capValueRaw.(json.Number)
			if !ok {
				return nil, false
			}
			value, err := number.Float64()
			if err != nil || value <= 0 {
				return nil, false
			}
			allocation.CapValue = &value
		}
		if capUnitRaw, present := entry["capUnit"]; present {
			unit, ok := capUnitRaw.(string)
			if !ok || (unit != "percent" && unit != "requests" && unit != "tokens" && unit != "usd") {
				return nil, false
			}
			allocation.CapUnit = unit
		}
		if (allocation.CapValue == nil) != (allocation.CapUnit == "") {
			return nil, false
		}
		out = append(out, allocation)
	}
	return out, true
}

func parseStringList(raw any) ([]string, bool) {
	if raw == nil {
		return nil, true
	}
	items, ok := raw.([]any)
	if !ok || len(items) == 0 {
		return nil, false
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		value, ok := item.(string)
		if !ok || value == "" {
			return nil, false
		}
		out = append(out, value)
	}
	return out, true
}

func validPoolName(name string) bool {
	trimmed := strings.TrimSpace(name)
	return trimmed != "" && len(trimmed) <= 120
}

// handleQuotaPools implements GET/POST /api/quota/pools.
func (s *Server) handleQuotaPools(w http.ResponseWriter, r *http.Request) {
	if !s.requireManagement(w, r) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		limit := 0
		offset := 0
		if raw := r.URL.Query().Get("limit"); raw != "" {
			value, err := strconv.Atoi(raw)
			if err != nil {
				compatAdminError(w, http.StatusInternalServerError, "Failed to list pools")
				return
			}
			limit = value
		}
		if raw := r.URL.Query().Get("offset"); raw != "" {
			value, err := strconv.Atoi(raw)
			if err != nil {
				compatAdminError(w, http.StatusInternalServerError, "Failed to list pools")
				return
			}
			offset = value
		}
		pools, total := s.poolStore.List(limit, offset)
		compatJSON(w, http.StatusOK, map[string]any{"pools": pools, "total": total})
	case http.MethodPost:
		body, ok := decodeAdminJSON(w, r)
		if !ok {
			compatAdminError(w, http.StatusBadRequest, "Expected a JSON object")
			return
		}
		connectionID, _ := adminString(body, "connectionId")
		name, _ := adminString(body, "name")
		if connectionID == "" || !validPoolName(name) {
			compatAdminError(w, http.StatusBadRequest, "Invalid pool body")
			return
		}
		connectionIDs, ok := parseStringList(body["connectionIds"])
		if !ok {
			compatAdminError(w, http.StatusBadRequest, "Invalid pool body")
			return
		}
		if connectionIDs != nil {
			found := false
			for _, id := range connectionIDs {
				if id == connectionID {
					found = true
				}
			}
			if !found {
				compatAdminError(w, http.StatusBadRequest, "primary connectionId must be one of connectionIds")
				return
			}
		}
		allocations, ok := parseAllocations(body["allocations"])
		if !ok {
			compatAdminError(w, http.StatusBadRequest, "Invalid pool body")
			return
		}
		groupId, _ := adminString(body, "groupId")
		borrowMode, _ := adminString(body, "borrowMode")
		if borrowMode != "" && borrowMode != "saturation" && borrowMode != "consent" {
			compatAdminError(w, http.StatusBadRequest, "Invalid pool body")
			return
		}
		input := quota.PoolCreate{
			ConnectionID: connectionID, ConnectionIDs: connectionIDs, Name: name,
			GroupID: groupId, Allocations: allocations, BorrowMode: borrowMode,
		}
		if r.URL.Query().Get("ensure") == "true" {
			pool, created, updated := s.poolStore.Ensure(input)
			s.syncQuotaCombos(pool.ID)
			status := http.StatusCreated
			if !created {
				status = http.StatusOK
			}
			compatJSON(w, status, map[string]any{"pool": pool, "created": created, "updated": updated})
			return
		}
		pool := s.poolStore.Create(input)
		s.syncQuotaCombos(pool.ID)
		compatJSON(w, http.StatusCreated, map[string]any{"pool": pool})
	default:
		compatAdminError(w, http.StatusMethodNotAllowed, "Method not allowed")
	}
}

// handleQuotaPoolByID implements GET/PATCH/DELETE /api/quota/pools/{id}.
func (s *Server) handleQuotaPoolByID(w http.ResponseWriter, r *http.Request) {
	if !s.requireManagement(w, r) {
		return
	}
	id := chi.URLParam(r, "id")
	switch r.Method {
	case http.MethodGet:
		pool, ok := s.poolStore.Get(id)
		if !ok {
			compatAdminError(w, http.StatusNotFound, "Pool not found")
			return
		}
		compatJSON(w, http.StatusOK, map[string]any{"pool": pool})
	case http.MethodPatch:
		body, ok := decodeAdminJSON(w, r)
		if !ok {
			compatAdminError(w, http.StatusBadRequest, "Expected a JSON object")
			return
		}
		update := quota.PoolUpdate{}
		if raw, present := body["name"]; present {
			name, ok := raw.(string)
			if !ok || !validPoolName(name) {
				compatAdminError(w, http.StatusBadRequest, "Invalid pool body")
				return
			}
			update.Name = &name
		}
		if raw, present := body["groupId"]; present {
			groupID, ok := raw.(string)
			if !ok {
				compatAdminError(w, http.StatusBadRequest, "Invalid pool body")
				return
			}
			update.GroupID = &groupID
		}
		if raw, present := body["connectionIds"]; present {
			connectionIDs, ok := parseStringList(raw)
			if !ok {
				compatAdminError(w, http.StatusBadRequest, "Invalid pool body")
				return
			}
			update.ConnectionIDs = connectionIDs
		}
		if raw, present := body["allocations"]; present {
			allocations, ok := parseAllocations(raw)
			if !ok {
				compatAdminError(w, http.StatusBadRequest, "Invalid pool body")
				return
			}
			update.Allocations = allocations
			update.AllocationsSet = true
		}
		if raw, present := body["exclusive"]; present {
			value, ok := raw.(bool)
			if !ok {
				compatAdminError(w, http.StatusBadRequest, "Invalid pool body")
				return
			}
			update.Exclusive = &value
		}
		if raw, present := body["memberBreakdown"]; present {
			value, ok := raw.(bool)
			if !ok {
				compatAdminError(w, http.StatusBadRequest, "Invalid pool body")
				return
			}
			update.MemberBreakdown = &value
		}
		if raw, present := body["borrowMode"]; present {
			mode, ok := raw.(string)
			if !ok || (mode != "saturation" && mode != "consent") {
				compatAdminError(w, http.StatusBadRequest, "Invalid pool body")
				return
			}
			update.BorrowMode = &mode
		}
		before, hadPool := s.poolStore.Get(id)
		oldGroupName := before.Name
		if group, ok := s.poolStore.GetGroup(before.GroupID); ok {
			oldGroupName = group.Name
		}
		pool, ok := s.poolStore.Update(id, update)
		if !ok {
			compatAdminError(w, http.StatusNotFound, "Pool not found")
			return
		}
		// A renamed pool or a pool moved to another group mints combos under the
		// new group slug; remove the old group+provider set first.
		if hadPool && (pool.Name != before.Name || pool.GroupID != before.GroupID ||
			strings.Join(pool.ConnectionIDs, ",") != strings.Join(before.ConnectionIDs, ",")) {
			s.pruneQuotaCombosForPool(before, oldGroupName)
		}
		s.syncQuotaCombos(id)
		compatJSON(w, http.StatusOK, map[string]any{"pool": pool})
	case http.MethodDelete:
		pool, hadPool := s.poolStore.Get(id)
		groupName := pool.Name
		if group, ok := s.poolStore.GetGroup(pool.GroupID); ok {
			groupName = group.Name
		}
		if !s.poolStore.Delete(id) {
			compatAdminError(w, http.StatusNotFound, "Pool not found")
			return
		}
		if hadPool {
			s.pruneQuotaCombosForPool(pool, groupName)
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		compatAdminError(w, http.StatusMethodNotAllowed, "Method not allowed")
	}
}

// handleQuotaPoolUsage implements GET /api/quota/pools/{id}/usage on top of the
// persistent quota_consumption ledger (the port of poolUsageWithDimensions +
// buildPoolUsageSnapshot, src/lib/quota/poolUsageSnapshot.ts).
func (s *Server) handleQuotaPoolUsage(w http.ResponseWriter, r *http.Request) {
	if !s.requireManagement(w, r) {
		return
	}
	id := chi.URLParam(r, "id")
	pool, ok := s.poolStore.Get(id)
	if !ok {
		compatAdminError(w, http.StatusNotFound, "Pool not found")
		return
	}
	cfg, _ := config.Load(s.cfgPath)
	if cfg == nil {
		cfg = &config.Config{}
	}
	now := time.Now().UTC()
	plan := s.resolvedPlanForPool(cfg, pool)
	connections := len(pool.ConnectionIDs)
	if connections == 0 {
		connections = 1
	}
	weights := effectiveWeights(pool.Allocations)
	dimensions := make([]map[string]any, 0, len(plan.Dimensions))
	for _, dim := range plan.Dimensions {
		if !(dim.Limit > math.Nextafter(0, 1)) {
			continue
		}
		limit := dim.Limit * float64(connections)
		total, perKey := s.poolConsumption(cfg, pool, dim, now)
		if dim.Unit == "percent" {
			total = 0
			perKey = map[string]float64{}
			if reading, ok := s.providerSaturation(pool.ConnectionID, plan.Provider, dim.Window); ok {
				total = math.Min(1, math.Max(0, reading.Used)) * limit
				_, _, _, _, _, _, consumedByKey, attrOK := s.percentAttribution(pool, pool.ConnectionID, plan.Provider, dim.Window, "", limit, reading, now)
				if attrOK {
					for _, allocation := range pool.Allocations {
						if value, ok := consumedByKey[allocation.APIKeyID]; ok {
							perKey[allocation.APIKeyID] = value
						} else {
							perKey[allocation.APIKeyID] = allocation.Weight / 100 * total
						}
					}
				} else {
					for _, allocation := range pool.Allocations {
						perKey[allocation.APIKeyID] = allocation.Weight / 100 * total
					}
				}
			}
		}
		entries := make([]map[string]any, 0, len(pool.Allocations))
		for i, allocation := range pool.Allocations {
			consumed := perKey[allocation.APIKeyID]
			fairShare := weights[i] / 100 * limit
			// buildPoolUsageSnapshot keeps the signed deficit and flags borrowing
			// whenever consumed exceeds the fair share (poolUsageSnapshot.ts:58-64).
			deficit := consumed - fairShare
			entries = append(entries, map[string]any{
				"apiKeyId": allocation.APIKeyID, "consumed": consumed,
				"fairShare": fairShare, "deficit": deficit, "borrowing": consumed > fairShare,
			})
		}
		dimensions = append(dimensions, map[string]any{
			"unit": dim.Unit, "window": dim.Window, "limit": limit,
			"consumedTotal": total, "perKey": entries,
		})
	}
	compatJSON(w, http.StatusOK, map[string]any{"usage": map[string]any{
		"poolId":      id,
		"generatedAt": now.Format(time.RFC3339Nano),
		"dimensions":  dimensions,
	}})
}

// handleQuotaPoolLog implements GET /api/quota/pools/{id}/log.
func (s *Server) handleQuotaPoolLog(w http.ResponseWriter, r *http.Request) {
	if !s.requireManagement(w, r) {
		return
	}
	id := chi.URLParam(r, "id")
	if _, ok := s.poolStore.Get(id); !ok {
		compatAdminError(w, http.StatusNotFound, "Pool not found")
		return
	}
	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			limit = parsed
			if limit > 200 {
				limit = 200
			}
		}
	}
	events := []quota.ConsumptionEvent{}
	if s.ledger != nil {
		events = s.ledger.ListForPool(id, limit)
	}
	compatJSON(w, http.StatusOK, map[string]any{"events": events})
}

// handleQuotaPoolSchedules implements GET/PUT /api/quota/pools/{id}/schedules.
func (s *Server) handleQuotaPoolSchedules(w http.ResponseWriter, r *http.Request) {
	if !s.requireManagement(w, r) {
		return
	}
	id := chi.URLParam(r, "id")
	if _, ok := s.poolStore.Get(id); !ok {
		compatAdminError(w, http.StatusNotFound, "Pool not found")
		return
	}
	if r.Method == http.MethodGet {
		compatJSON(w, http.StatusOK, map[string]any{"schedules": s.poolStore.Schedules(id)})
		return
	}
	if r.Method != http.MethodPut {
		compatAdminError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.UseNumber()
	var body struct {
		Schedules []map[string]any `json:"schedules"`
	}
	if err := decoder.Decode(&body); err != nil || body.Schedules == nil || len(body.Schedules) > 50 {
		compatAdminError(w, http.StatusBadRequest, "Invalid schedules body")
		return
	}
	for _, schedule := range body.Schedules {
		if !validQuotaSchedule(schedule) {
			compatAdminError(w, http.StatusBadRequest, "Invalid schedules body")
			return
		}
	}
	s.poolStore.ReplaceSchedules(id, body.Schedules)
	compatJSON(w, http.StatusOK, map[string]any{"schedules": s.poolStore.Schedules(id)})
}

func adminNumberField(schedule map[string]any, key string) (float64, bool) {
	raw, present := schedule[key]
	if !present {
		return 0, false
	}
	number, ok := raw.(json.Number)
	if !ok {
		return 0, false
	}
	value, err := number.Float64()
	if err != nil {
		return 0, false
	}
	return value, true
}

func validQuotaSchedule(schedule map[string]any) bool {
	daysRaw, ok := schedule["days"].([]any)
	if !ok || len(daysRaw) == 0 {
		return false
	}
	for _, dayRaw := range daysRaw {
		number, ok := dayRaw.(json.Number)
		if !ok {
			return false
		}
		day, err := number.Int64()
		if err != nil || day < 0 || day > 6 {
			return false
		}
	}
	start, ok := adminNumberField(schedule, "startMinute")
	if !ok || start < 0 || start > 1439 || start != float64(int64(start)) {
		return false
	}
	end, ok := adminNumberField(schedule, "endMinute")
	if !ok || end < 1 || end > 1440 || end != float64(int64(end)) {
		return false
	}
	if raw, present := schedule["mode"]; present {
		mode, ok := raw.(string)
		if !ok || (mode != "allow" && mode != "block") {
			return false
		}
	}
	if raw, present := schedule["budgetValue"]; present {
		value, ok := raw.(json.Number)
		if !ok {
			return false
		}
		number, err := value.Float64()
		if err != nil || number <= 0 {
			return false
		}
		if _, present := schedule["budgetUnit"]; !present {
			return false
		}
	}
	if raw, present := schedule["budgetUnit"]; present {
		unit, ok := raw.(string)
		if !ok || (unit != "requests" && unit != "tokens" && unit != "usd") {
			return false
		}
		if _, present := schedule["budgetValue"]; !present {
			return false
		}
	}
	for _, key := range []string{"label", "timezone"} {
		if raw, present := schedule[key]; present && raw != nil {
			if _, ok := raw.(string); !ok {
				return false
			}
		}
	}
	return true
}

// handleQuotaGroups implements GET/POST /api/quota/groups.
func (s *Server) handleQuotaGroups(w http.ResponseWriter, r *http.Request) {
	if !s.requireManagement(w, r) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		compatJSON(w, http.StatusOK, map[string]any{"groups": s.poolStore.ListGroups()})
	case http.MethodPost:
		body, ok := decodeAdminJSON(w, r)
		if !ok {
			compatAdminError(w, http.StatusBadRequest, "Expected a JSON object")
			return
		}
		name, _ := adminString(body, "name")
		if strings.TrimSpace(name) == "" || len(name) > 120 {
			compatAdminError(w, http.StatusBadRequest, "Invalid group name")
			return
		}
		compatJSON(w, http.StatusCreated, map[string]any{"group": s.poolStore.CreateGroup(name)})
	default:
		compatAdminError(w, http.StatusMethodNotAllowed, "Method not allowed")
	}
}

// handleQuotaGroupByID implements PATCH/DELETE /api/quota/groups/{id}.
func (s *Server) handleQuotaGroupByID(w http.ResponseWriter, r *http.Request) {
	if !s.requireManagement(w, r) {
		return
	}
	id := chi.URLParam(r, "id")
	switch r.Method {
	case http.MethodPatch:
		body, ok := decodeAdminJSON(w, r)
		if !ok {
			compatAdminError(w, http.StatusBadRequest, "Expected a JSON object")
			return
		}
		name, _ := adminString(body, "name")
		if strings.TrimSpace(name) == "" || len(name) > 120 {
			compatAdminError(w, http.StatusBadRequest, "Invalid group name")
			return
		}
		oldGroup, _ := s.poolStore.GetGroup(id)
		group, ok := s.poolStore.RenameGroup(id, name)
		if !ok {
			compatAdminError(w, http.StatusNotFound, "Group not found")
			return
		}
		// The group slug is part of every qtSd combo name: drop the old slug's
		// combos, then mint the new ones for each pool in the group.
		for _, pool := range s.poolStore.ListAll() {
			if pool.GroupID != id {
				continue
			}
			s.pruneQuotaCombosForPool(pool, oldGroup.Name)
			s.syncQuotaCombos(pool.ID)
		}
		compatJSON(w, http.StatusOK, map[string]any{"group": group})
	case http.MethodDelete:
		switch err := s.poolStore.DeleteGroup(id); {
		case errors.Is(err, quota.ErrGroupNotFound):
			compatAdminError(w, http.StatusNotFound, "Group not found")
		case errors.Is(err, quota.ErrGroupProtected):
			compatAdminError(w, http.StatusConflict, "Cannot delete protected group")
		case errors.Is(err, quota.ErrGroupInUse):
			compatAdminError(w, http.StatusConflict, "Cannot delete group")
		case err != nil:
			compatAdminError(w, http.StatusInternalServerError, "Failed to delete group")
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	default:
		compatAdminError(w, http.StatusMethodNotAllowed, "Method not allowed")
	}
}
