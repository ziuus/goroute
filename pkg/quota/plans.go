package quota

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// QuotaDimension is one measured window of a provider plan
// (src/lib/quota/dimensions.ts).
type QuotaDimension struct {
	Unit   string  `json:"unit"`
	Window string  `json:"window"`
	Limit  float64 `json:"limit"`
	// PoolID is the quota_consumption dimension key's pool segment. It is not
	// part of OmniRoute's provider plan JSON (dimensions.ts DimensionKey adds it
	// at read time), so it never appears in a plan response.
	PoolID string `json:"-"`
}

// ProviderPlan mirrors OmniRoute's ProviderPlan
// (src/lib/db/providerPlans.ts:22-28 and dimensions.ts): a manual per-connection
// override, or the auto plan the catalog registry resolves for a provider.
type ProviderPlan struct {
	ConnectionID *string          `json:"connectionId"`
	Provider     string           `json:"provider"`
	Dimensions   []QuotaDimension `json:"dimensions"`
	Source       string           `json:"source"`
}

// epsilon is OmniRoute's Number.EPSILON placeholder limit: a dimension whose
// limit is unknown and must be configured manually.
var epsilon = math.Nextafter(0, 1)

func knownPlans() map[string][]QuotaDimension {
	pct := func(windows ...string) []QuotaDimension {
		out := make([]QuotaDimension, 0, len(windows))
		for _, window := range windows {
			out = append(out, QuotaDimension{Unit: "percent", Window: window, Limit: 100})
		}
		return out
	}
	tokensUnknown := func(windows ...string) []QuotaDimension {
		out := make([]QuotaDimension, 0, len(windows))
		for _, window := range windows {
			out = append(out, QuotaDimension{Unit: "tokens", Window: window, Limit: epsilon})
		}
		return out
	}
	return map[string][]QuotaDimension{
		"codex":                  pct("5h", "weekly"),
		"claude":                 pct("5h", "weekly"),
		"glm":                    tokensUnknown("5h", "weekly"),
		"minimax":                tokensUnknown("5h", "weekly"),
		"deepseek":               {{Unit: "usd", Window: "monthly", Limit: epsilon}},
		"bailian":                pct("5h", "weekly", "monthly"),
		"kimi":                   {{Unit: "requests", Window: "hourly", Limit: 1500}},
		"kimi-coding":            tokensUnknown("5h", "weekly"),
		"muse-code":              tokensUnknown("weekly"),
		"xiaomi-mimo":            {{Unit: "tokens", Window: "monthly", Limit: 4_100_000_000}},
		"xiaomi-mimo-token-plan": {{Unit: "tokens", Window: "monthly", Limit: 4_100_000_000}},
		"alibaba":                {{Unit: "requests", Window: "monthly", Limit: 90_000}},
		"grok-cli": {
			{Unit: "requests", Window: "daily", Limit: 864},
			{Unit: "tokens", Window: "daily", Limit: 18_000_000},
			{Unit: "requests", Window: "weekly", Limit: 6048},
			{Unit: "tokens", Window: "weekly", Limit: 126_000_000},
		},
	}
}

// KnownProviders is planRegistry.knownProviders(): the catalog provider slugs
// that carry an auto plan, in registry order.
func KnownProviders() []string {
	return []string{
		"codex", "claude", "glm", "minimax", "deepseek", "bailian", "kimi",
		"kimi-coding", "muse-code", "xiaomi-mimo", "xiaomi-mimo-token-plan",
		"alibaba", "grok-cli",
	}
}

// KnownPlan is planRegistry.getKnownPlan.
func KnownPlan(provider string) ([]QuotaDimension, bool) {
	dims, ok := knownPlans()[provider]
	if !ok {
		return nil, false
	}
	return append([]QuotaDimension{}, dims...), true
}

// ValidDimension implements the zod QuotaDimensionSchema: unit and window
// enums, positive limit.
func ValidDimension(dim QuotaDimension) bool {
	switch dim.Unit {
	case "percent", "requests", "tokens", "usd":
	default:
		return false
	}
	switch dim.Window {
	case "5h", "hourly", "daily", "weekly", "monthly":
	default:
		return false
	}
	return dim.Limit > 0 && !math.IsInf(dim.Limit, 0) && !math.IsNaN(dim.Limit)
}

// PlanStore is the provider_plans table (src/lib/db/providerPlans.ts) plus the
// catalog registry and planResolver precedence. Manual overrides win over the
// catalog plan; an unknown provider resolves to an empty manual plan.
type PlanStore struct {
	mu    sync.Mutex
	plans map[string]ProviderPlan
	order []string
	now   func() time.Time
	path  string
}

// NewPlanStore returns an empty store.
func NewPlanStore() *PlanStore {
	return &PlanStore{plans: map[string]ProviderPlan{}, now: func() time.Time { return time.Now().UTC() }}
}

// SetPersistence points the store at a JSON snapshot of the provider_plans
// rows and loads it when present, so manual plans survive a restart like the
// SQLite table they port.
func (s *PlanStore) SetPersistence(path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.path = path
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var plans []ProviderPlan
	if err := json.Unmarshal(raw, &plans); err != nil {
		return fmt.Errorf("load provider plans: %w", err)
	}
	s.plans = map[string]ProviderPlan{}
	s.order = nil
	for _, plan := range plans {
		if plan.ConnectionID == nil || *plan.ConnectionID == "" {
			continue
		}
		s.plans[*plan.ConnectionID] = copyPlan(plan)
		s.order = append(s.order, *plan.ConnectionID)
	}
	return nil
}

func (s *PlanStore) persistLocked() {
	if s.path == "" {
		return
	}
	plans := make([]ProviderPlan, 0, len(s.order))
	for _, id := range s.order {
		if plan, ok := s.plans[id]; ok {
			plans = append(plans, copyPlan(plan))
		}
	}
	raw, err := json.Marshal(plans)
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, s.path)
}

func copyDimensions(dims []QuotaDimension) []QuotaDimension {
	if dims == nil {
		return []QuotaDimension{}
	}
	return append([]QuotaDimension{}, dims...)
}

func copyPlan(plan ProviderPlan) ProviderPlan {
	out := plan
	out.Dimensions = copyDimensions(plan.Dimensions)
	if plan.ConnectionID != nil {
		id := *plan.ConnectionID
		out.ConnectionID = &id
	}
	return out
}

// Get returns the manual override for a connection (getPlan).
func (s *PlanStore) Get(connectionID string) (ProviderPlan, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	plan, ok := s.plans[connectionID]
	if !ok {
		return ProviderPlan{}, false
	}
	return copyPlan(plan), true
}

// Upsert stores a manual plan (upsertPlan).
func (s *PlanStore) Upsert(connectionID, provider string, dimensions []QuotaDimension, source string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.plans[connectionID]; !exists {
		s.order = append(s.order, connectionID)
	}
	id := connectionID
	s.plans[connectionID] = ProviderPlan{
		ConnectionID: &id,
		Provider:     provider,
		Dimensions:   copyDimensions(dimensions),
		Source:       source,
	}
	s.persistLocked()
}

// Delete clears a connection's override (deletePlan).
func (s *PlanStore) Delete(connectionID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.plans[connectionID]; !ok {
		return false
	}
	delete(s.plans, connectionID)
	next := s.order[:0]
	for _, id := range s.order {
		if id != connectionID {
			next = append(next, id)
		}
	}
	s.order = next
	s.persistLocked()
	return true
}

// List returns the manual plans ordered by provider ascending, matching the
// provider_plans query.
func (s *PlanStore) List() []ProviderPlan {
	s.mu.Lock()
	out := make([]ProviderPlan, 0, len(s.plans))
	for _, plan := range s.plans {
		out = append(out, copyPlan(plan))
	}
	s.mu.Unlock()
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		left, right := "", ""
		if out[i].ConnectionID != nil {
			left = *out[i].ConnectionID
		}
		if out[j].ConnectionID != nil {
			right = *out[j].ConnectionID
		}
		return left < right
	})
	return out
}

// ListMerged reproduces GET /api/quota/plans: every known catalog provider
// first (source auto, connectionId null), replaced by a manual override when one
// exists for that provider, then any non-catalog manual plans.
func (s *PlanStore) ListMerged() []ProviderPlan {
	manual := s.List()
	byProvider := map[string]ProviderPlan{}
	for _, plan := range manual {
		byProvider[plan.Provider] = plan
	}
	merged := make([]ProviderPlan, 0, len(manual)+len(KnownProviders()))
	for _, provider := range KnownProviders() {
		if override, ok := byProvider[provider]; ok {
			merged = append(merged, override)
			delete(byProvider, provider)
			continue
		}
		dims, _ := KnownPlan(provider)
		merged = append(merged, ProviderPlan{
			ConnectionID: nil, Provider: provider, Dimensions: dims, Source: "auto",
		})
	}
	for _, plan := range manual {
		if _, ok := byProvider[plan.Provider]; ok {
			merged = append(merged, plan)
			delete(byProvider, plan.Provider)
		}
	}
	return merged
}

// Resolve is planResolver.resolvePlan: manual override with dimensions first,
// then the known catalog plan, then an empty manual plan.
func (s *PlanStore) Resolve(connectionID, provider string) ProviderPlan {
	if plan, ok := s.Get(connectionID); ok && len(plan.Dimensions) > 0 {
		return plan
	}
	if dims, ok := KnownPlan(provider); ok {
		return ProviderPlan{ConnectionID: nil, Provider: provider, Dimensions: dims, Source: "auto"}
	}
	return ProviderPlan{ConnectionID: nil, Provider: provider, Dimensions: []QuotaDimension{}, Source: "manual"}
}

// QuotaGroupSlug is quotaModelNaming.quotaGroupSlug: lowercase and keep only
// [a-z0-9], falling back to "pool".
func QuotaGroupSlug(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "pool"
	}
	return b.String()
}
