package proxy

import (
	"path/filepath"
	"strings"
	"time"

	"github.com/ziuus/goroute/pkg/catalog"
	"github.com/ziuus/goroute/pkg/config"
	"github.com/ziuus/goroute/pkg/quota"
)

// attachQuotaData wires the quota data stores to the server's config
// directory: pools/groups/schedules are reloaded from their snapshot and the
// quota_consumption ledger is opened there, so both survive a restart. Managed
// qtSd combos are re-synced from the loaded pools, the way upstream's
// quotaCombos sync keeps them in step with the pool rows.
func (s *Server) attachQuotaData() {
	dir := filepath.Dir(s.storePath)
	if s.poolStore == nil {
		s.poolStore = quota.NewPoolStore()
	}
	_ = s.poolStore.SetPersistence(filepath.Join(dir, "quota_pools.json"))
	if s.planStore == nil {
		s.planStore = quota.NewPlanStore()
	}
	_ = s.planStore.SetPersistence(filepath.Join(dir, "provider_plans.json"))
	if s.providerState == nil {
		s.providerState = quota.NewProviderStateStore()
	}
	_ = s.providerState.SetPersistence(filepath.Join(dir, "provider_state.json"))

	ledgerPath := filepath.Join(dir, "quota_consumption.db")
	if s.ledger == nil || s.quotaDataDir != ledgerPath {
		if s.ledger != nil {
			_ = s.ledger.Close()
		}
		if store, err := quota.OpenConsumptionStore(ledgerPath); err == nil {
			s.ledger = store
		} else {
			s.ledger = nil
		}
		if s.percentLedger != nil {
			_ = s.percentLedger.Close()
			s.percentLedger = nil
		}
		s.quotaDataDir = ledgerPath
	}
	if s.percentLedger == nil {
		if store, err := quota.OpenPercentLedgerStore(filepath.Join(dir, "percent_ledger.db")); err == nil {
			s.percentLedger = store
		}
	}
	if s.comboStore == nil {
		s.comboStore = quota.NewComboStore()
	}
	for _, pool := range s.poolStore.ListAll() {
		s.syncQuotaCombos(pool.ID)
	}
}

// Close releases SQLite ledger handles owned by the server.
func (s *Server) Close() {
	if s.ledger != nil {
		_ = s.ledger.Close()
		s.ledger = nil
	}
	if s.percentLedger != nil {
		_ = s.percentLedger.Close()
		s.percentLedger = nil
	}
}

// entryProvider resolves the provider a request log row belongs to. Successful
// chat/messages logs do not always carry Provider, so a "provider/model" model
// id is used as the fallback; an unattributable request records no consumption.
func (s *Server) entryProvider(entry RequestLog) string {
	if entry.Provider != "" {
		return strings.ToLower(entry.Provider)
	}
	if idx := strings.Index(entry.Model, "/"); idx > 0 {
		prefix := strings.ToLower(entry.Model[:idx])
		if catalog.FindEntry(prefix) != nil {
			return prefix
		}
	}
	return ""
}

func quotaUnitCost(entry RequestLog, unit string) float64 {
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

// recordQuotaConsumption is the GoRoute port of upstream's spendRecorder path
// (src/lib/quota/spendRecorder.ts, src/lib/quota/enforce.ts recordConsumption):
// after a successful proxied request it adds the request's tokens, USD and one
// request to every pool that allocates the calling key and whose provider
// serves it, once per resolved plan dimension. A pool with no plan dimensions
// records the requests/hourly fallback the self view also reports.
func (s *Server) recordQuotaConsumption(entry RequestLog) {
	if s.ledger == nil || entry.APIKeyID == "" || entry.StatusCode >= 400 {
		return
	}
	provider := s.entryProvider(entry)
	if provider == "" {
		return
	}
	cfg, _ := config.Load(s.cfgPath)
	if cfg == nil {
		cfg = &config.Config{}
	}
	for _, pool := range s.poolStore.ListAll() {
		allocated := false
		for _, allocation := range pool.Allocations {
			if allocation.APIKeyID == entry.APIKeyID {
				allocated = true
				break
			}
		}
		if !allocated {
			continue
		}
		if !s.poolProviderNames(cfg, pool)[provider] {
			continue
		}
		plan := s.resolvedPlanForPool(cfg, pool)
		dimensions := plan.Dimensions
		if len(dimensions) == 0 {
			dimensions = []quota.QuotaDimension{{Unit: "requests", Window: "hourly"}}
		}
		hasPercent := false
		for _, dim := range dimensions {
			if dim.Unit == "percent" {
				hasPercent = true
				continue
			}
			dim.PoolID = pool.ID
			s.ledger.Consume(entry.APIKeyID, dim, quotaUnitCost(entry, dim.Unit))
		}
		if hasPercent && s.percentLedger != nil {
			tokens := float64(entry.InputTokens + entry.OutputTokens)
			if tokens > 0 {
				s.percentLedger.RecordTokens(pool.ID, pool.ConnectionID, entry.APIKeyID, tokens, time.Now().UnixMilli())
			}
		}
	}
}
