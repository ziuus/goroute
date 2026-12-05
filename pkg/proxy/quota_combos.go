package proxy

import (
	"strings"

	"github.com/ziuus/goroute/pkg/config"
	"github.com/ziuus/goroute/pkg/quota"
)

// quotaShareStrategy is quotaCombos.ts's QUOTA_SHARE_STRATEGY.
const quotaShareStrategy = "quota-share"

// syncQuotaCombos is the GoRoute port of syncQuotaCombos
// (src/lib/quota/quotaCombos.ts:176-316): for every member connection of a
// pool, mint (or update) one managed combo per provider model, named
// qtSd/<groupSlug>/<provider>/<model> with one pinned model step per
// connection, strategy "quota-share" and isHidden true; then prune that
// group+provider's combos that are no longer desired. A missing pool prunes
// nothing because the group/provider can no longer be scoped.
func (s *Server) syncQuotaCombos(poolID string) {
	if s.comboStore == nil {
		return
	}
	pool, ok := s.poolStore.Get(poolID)
	if !ok {
		return
	}
	cfg, _ := config.Load(s.cfgPath)
	if cfg == nil {
		cfg = &config.Config{}
	}
	groupName := pool.Name
	if group, ok := s.poolStore.GetGroup(pool.GroupID); ok {
		groupName = group.Name
	}
	groupSlug := quota.QuotaGroupSlug(groupName)

	connections := pool.ConnectionIDs
	if len(connections) == 0 {
		connections = []string{pool.ConnectionID}
	}
	type modelTarget struct {
		Model    string
		Provider string
		ConnID   string
	}
	targets := []modelTarget{}
	desired := map[string]bool{}
	poolProvider := ""
	for _, connection := range connections {
		provider, _, ok := connectionProvider(cfg, connection)
		if !ok {
			continue
		}
		if poolProvider == "" {
			poolProvider = provider
		}
		// Refresh the connection's live model list first; the combos below use the
		// synced list (src/lib/db/models.ts syncedAvailableModels), falling back
		// to the provider registry when nothing has been synced.
		s.refreshProviderModels(connection, provider)
		for _, model := range s.providerModels(connection, provider) {
			targets = append(targets, modelTarget{Model: model, Provider: provider, ConnID: connection})
			desired[quota.QuotaModelName(groupName, provider, model)] = true
		}
	}
	for name := range desired {
		parts, ok := quota.ParseQuotaModelName(name)
		if !ok {
			continue
		}
		steps := []quota.ComboStep{}
		for _, target := range targets {
			if target.Provider != parts.Provider || target.Model != parts.Model {
				continue
			}
			steps = append(steps, quota.ComboStep{
				Kind:         "model",
				Model:        target.Provider + "/" + target.Model,
				ProviderID:   target.Provider,
				ConnectionID: target.ConnID,
				Weight:       100,
			})
		}
		if len(steps) == 0 {
			continue
		}
		s.comboStore.Upsert(name, steps, quotaShareStrategy, true)
	}
	if poolProvider == "" {
		return
	}
	for _, combo := range s.comboStore.List() {
		parts, ok := quota.ParseQuotaModelName(combo.Name)
		if !ok || parts.GroupSlug != groupSlug || parts.Provider != poolProvider {
			continue
		}
		if !desired[combo.Name] {
			s.comboStore.DeleteByName(combo.Name)
		}
	}
}

// pruneQuotaCombosForPool is removeQuotaCombosForPool
// (src/lib/quota/quotaCombos.ts:369-441): delete the group+provider's managed
// combos for a pool that is being removed. The caller passes the pool row and
// group name read before deletion, because the lookup can no longer scope it
// afterwards.
func (s *Server) pruneQuotaCombosForPool(pool quota.QuotaPool, groupName string) {
	if s.comboStore == nil {
		return
	}
	cfg, _ := config.Load(s.cfgPath)
	if cfg == nil {
		cfg = &config.Config{}
	}
	provider := ""
	connections := pool.ConnectionIDs
	if len(connections) == 0 {
		connections = []string{pool.ConnectionID}
	}
	for _, connection := range connections {
		if id, _, ok := connectionProvider(cfg, connection); ok {
			provider = id
			break
		}
	}
	if provider == "" {
		return
	}
	s.pruneQuotaComboScope(groupName, provider)
}

// pruneQuotaComboScope deletes the managed combos of one group slug + provider.
func (s *Server) pruneQuotaComboScope(groupName, provider string) {
	if s.comboStore == nil || provider == "" {
		return
	}
	groupSlug := quota.QuotaGroupSlug(groupName)
	for _, combo := range s.comboStore.List() {
		parts, ok := quota.ParseQuotaModelName(combo.Name)
		if !ok || parts.GroupSlug != groupSlug || parts.Provider != provider {
			continue
		}
		s.comboStore.DeleteByName(combo.Name)
	}
}

// quotaKeyModels is listQuotaKeyModels + filterModelsToQuotaPools
// (src/lib/quota/quotaKeyModels.ts:50-70): the managed combo names whose parsed
// group slug is in the key's quota scope. Fail-closed: no scope → no models.
func (s *Server) quotaKeyModels(key *config.VirtualKey) []string {
	if key == nil || len(key.AllowedQuotas) == 0 || s.comboStore == nil {
		return []string{}
	}
	slugs := s.quotaKeyScope(key.AllowedQuotas)
	if len(slugs) == 0 {
		return []string{}
	}
	out := []string{}
	for _, combo := range s.comboStore.List() {
		if !strings.HasPrefix(combo.Name, quota.QuotaModelPrefix) {
			continue
		}
		parts, ok := quota.ParseQuotaModelName(combo.Name)
		if !ok || !slugs[parts.GroupSlug] {
			continue
		}
		out = append(out, combo.Name)
	}
	return out
}
