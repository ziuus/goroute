package quota

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

// ProviderStateStore is GoRoute's persistent provider-state store. It holds the
// per-connection account usage snapshot that OmniRoute keeps in the saturation
// cache (src/lib/quota/saturationSignals.ts:60-70, 30s TTL) and the synced
// model list OmniRoute persists per connection in
// key_value/syncedAvailableModels with a 30-day freshness rule
// (src/lib/db/models.ts:461-478, src/lib/db/models/syncedCatalogFreshness.ts).
// OmniRoute's cache is in-memory; GoRoute keeps the snapshot on disk so a
// freshly restarted server reports the same provider percentages until the TTL
// expires, and reuses the model list across restarts.
type ProviderStateStore struct {
	mu    sync.Mutex
	path  string
	snaps map[string]ProviderSnapshot
	now   func() time.Time
}

// ProviderWindow is one account plan window as the saturation signal reports it:
// Used is a fraction 0..1 (clamped from the provider's percentage, as
// saturationSignals.ts does with Math.min(1, Math.max(0, pct))).
type ProviderWindow struct {
	Used    float64 `json:"used"`
	ResetAt string  `json:"resetAt,omitempty"`
}

// ProviderSnapshot is one connection's provider account state.
type ProviderSnapshot struct {
	ConnectionID    string                    `json:"connectionId"`
	Provider        string                    `json:"provider"`
	FetchedAt       time.Time                 `json:"fetchedAt"`
	UsageSource     string                    `json:"usageSource,omitempty"`
	Windows         map[string]ProviderWindow `json:"windows,omitempty"`
	Models          []string                  `json:"models,omitempty"`
	ModelsFetchedAt time.Time                 `json:"modelsFetchedAt,omitempty"`
}

// SaturationTTL is the saturation cache TTL: OmniRoute's CACHE_TTL_MS is 30
// seconds (src/lib/quota/saturationSignals.ts:60-62). GOROUTE_SATURATION_TTL_MS
// overrides it for tests and operations.
func SaturationTTL() time.Duration {
	if raw := os.Getenv("GOROUTE_SATURATION_TTL_MS"); raw != "" {
		if ms, err := strconv.ParseInt(raw, 10, 64); err == nil && ms > 0 {
			return time.Duration(ms) * time.Millisecond
		}
	}
	return 30 * time.Second
}

// SyncedCatalogStaleAfter is OmniRoute's DEFAULT_SYNCED_CATALOG_STALE_AFTER_MS
// (30 days, src/lib/db/models/syncedCatalogFreshness.ts:1-10), overridable with
// the same OMNIROUTE_SYNCED_CATALOG_STALE_AFTER_MS env var.
func SyncedCatalogStaleAfter() time.Duration {
	if raw := os.Getenv("OMNIROUTE_SYNCED_CATALOG_STALE_AFTER_MS"); raw != "" {
		if ms, err := strconv.ParseInt(raw, 10, 64); err == nil && ms > 0 {
			return time.Duration(ms) * time.Millisecond
		}
	}
	return 30 * 24 * time.Hour
}

// NewProviderStateStore returns an empty store.
func NewProviderStateStore() *ProviderStateStore {
	return &ProviderStateStore{
		snaps: map[string]ProviderSnapshot{},
		now:   func() time.Time { return time.Now().UTC() },
	}
}

// SetPersistence loads the store from path (when present) and saves later
// updates there atomically, like the other quota stores.
func (s *ProviderStateStore) SetPersistence(path string) error {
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
	var snaps []ProviderSnapshot
	if err := json.Unmarshal(raw, &snaps); err != nil {
		return fmt.Errorf("load provider state: %w", err)
	}
	s.snaps = map[string]ProviderSnapshot{}
	for _, snapshot := range snaps {
		if snapshot.ConnectionID == "" {
			continue
		}
		s.snaps[snapshot.ConnectionID] = snapshot
	}
	return nil
}

func copySnapshot(snapshot ProviderSnapshot) ProviderSnapshot {
	out := snapshot
	out.Models = append([]string(nil), snapshot.Models...)
	if snapshot.Windows != nil {
		out.Windows = make(map[string]ProviderWindow, len(snapshot.Windows))
		for key, window := range snapshot.Windows {
			out.Windows[key] = window
		}
	}
	return out
}

func (s *ProviderStateStore) persistLocked() {
	if s.path == "" {
		return
	}
	snaps := make([]ProviderSnapshot, 0, len(s.snaps))
	for _, snapshot := range s.snaps {
		snaps = append(snaps, copySnapshot(snapshot))
	}
	raw, err := json.Marshal(snaps)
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

// Get returns the stored snapshot for a connection.
func (s *ProviderStateStore) Get(connectionID string) (ProviderSnapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	snapshot, ok := s.snaps[connectionID]
	if !ok {
		return ProviderSnapshot{}, false
	}
	return copySnapshot(snapshot), true
}

// Put stores a snapshot and writes the store to disk.
func (s *ProviderStateStore) Put(snapshot ProviderSnapshot) {
	if snapshot.ConnectionID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.snaps[snapshot.ConnectionID] = copySnapshot(snapshot)
	s.persistLocked()
}

// Update runs fn against the stored snapshot under the store lock and persists
// the result, so a failed fetch can keep earlier values instead of erasing them.
func (s *ProviderStateStore) Update(connectionID string, fn func(*ProviderSnapshot)) {
	if connectionID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	snapshot := s.snaps[connectionID]
	snapshot.ConnectionID = connectionID
	fn(&snapshot)
	s.snaps[connectionID] = copySnapshot(snapshot)
	s.persistLocked()
}

// UsageFresh reports whether the snapshot's usage reading is inside the
// saturation TTL.
func (s *ProviderStateStore) UsageFresh(snapshot ProviderSnapshot, now time.Time) bool {
	if snapshot.FetchedAt.IsZero() || len(snapshot.Windows) == 0 {
		return false
	}
	return now.Sub(snapshot.FetchedAt) <= SaturationTTL()
}

// ModelsFresh reports whether the synced model list is inside OmniRoute's
// 30-day freshness window.
func (s *ProviderStateStore) ModelsFresh(snapshot ProviderSnapshot, now time.Time) bool {
	if snapshot.ModelsFetchedAt.IsZero() {
		return false
	}
	return now.Sub(snapshot.ModelsFetchedAt) <= SyncedCatalogStaleAfter()
}
