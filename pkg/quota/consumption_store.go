package quota

import (
	"database/sql"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// ConsumptionStore is GoRoute's port of OmniRoute's quota_consumption ledger
// (src/lib/db/quotaConsumption.ts, src/lib/quota/sqliteQuotaStore.ts). It is a
// persistent SQLite table of 2-bucket sliding-window counters keyed on
// (api_key_id, dimension_key, bucket_index), where
// dimension_key = "<poolId>:<unit>:<window>" and bucket_index is
// floor(now_ms / window_ms) with the WINDOW_MS table from
// src/lib/quota/dimensions.ts:69-75.
//
// Writers add one row per completed proxied request (the spendRecorder path,
// src/lib/quota/spendRecorder.ts); readers apply
// effective = prev × (1 − elapsed/window) + curr
// (src/lib/quota/sqliteQuotaStore.ts:70-81).
type ConsumptionStore struct {
	db *sql.DB
	mu sync.Mutex
}

// ConsumptionEvent is one quota_consumption row as
// listConsumptionForPool returns it (src/lib/db/quotaConsumption.ts:44-59).
type ConsumptionEvent struct {
	APIKeyID     string  `json:"apiKeyId"`
	DimensionKey string  `json:"dimensionKey"`
	Unit         string  `json:"unit"`
	Window       string  `json:"window"`
	BucketIndex  int64   `json:"bucketIndex"`
	Consumed     float64 `json:"consumed"`
	UpdatedAt    int64   `json:"updatedAt"`
}

// consumptionWindowMs is OmniRoute's WINDOW_MS table.
func consumptionWindowMs(window string) int64 {
	switch window {
	case "hourly":
		return 60 * 60 * 1000
	case "5h":
		return 5 * 60 * 60 * 1000
	case "daily":
		return 24 * 60 * 60 * 1000
	case "weekly":
		return 7 * 24 * 60 * 60 * 1000
	case "monthly":
		return 30 * 24 * 60 * 60 * 1000
	}
	return 0
}

// ConsumptionDimensionKey is dimensionKeyToString: "<poolId>:<unit>:<window>".
func ConsumptionDimensionKey(poolID, unit, window string) string {
	return poolID + ":" + unit + ":" + window
}

// OpenConsumptionStore opens (or creates) the ledger database at path.
func OpenConsumptionStore(path string) (*ConsumptionStore, error) {
	if path == "" {
		return nil, fmt.Errorf("consumption store path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create consumption store dir: %w", err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open consumption store: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`
		PRAGMA journal_mode = WAL;
		PRAGMA synchronous = NORMAL;
		PRAGMA busy_timeout = 5000;
		CREATE TABLE IF NOT EXISTS quota_consumption (
			api_key_id TEXT NOT NULL,
			dimension_key TEXT NOT NULL,
			bucket_index INTEGER NOT NULL,
			consumed REAL NOT NULL DEFAULT 0,
			updated_at INTEGER NOT NULL,
			PRIMARY KEY (api_key_id, dimension_key, bucket_index)
		);
		CREATE INDEX IF NOT EXISTS idx_quota_consumption_dimension
			ON quota_consumption (dimension_key, bucket_index);
		CREATE INDEX IF NOT EXISTS idx_quota_consumption_updated
			ON quota_consumption (updated_at);
	`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init consumption store: %w", err)
	}
	return &ConsumptionStore{db: db}, nil
}

// Close releases the database handle.
func (s *ConsumptionStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *ConsumptionStore) bucketPair(apiKeyID, dimensionKey string, current int64) (float64, float64) {
	var curr, prev float64
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.db.QueryRow(`SELECT consumed FROM quota_consumption
		WHERE api_key_id = ? AND dimension_key = ? AND bucket_index = ?`,
		apiKeyID, dimensionKey, current).Scan(&curr)
	_ = s.db.QueryRow(`SELECT consumed FROM quota_consumption
		WHERE api_key_id = ? AND dimension_key = ? AND bucket_index = ?`,
		apiKeyID, dimensionKey, current-1).Scan(&prev)
	return curr, prev
}

func slidingWindowEffective(curr, prev float64, nowMs, windowMs int64) float64 {
	currentBucketStart := (nowMs / windowMs) * windowMs
	elapsed := nowMs - currentBucketStart
	weight := 1 - float64(elapsed)/float64(windowMs)
	return prev*weight + curr
}

// Consume atomically adds cost to the current bucket and returns the effective
// sliding-window total for (apiKeyId, dim), matching
// sqliteQuotaStore.consume (src/lib/quota/sqliteQuotaStore.ts:92-106).
func (s *ConsumptionStore) Consume(apiKeyID string, dim QuotaDimension, cost float64) float64 {
	windowMs := consumptionWindowMs(dim.Window)
	if s == nil || s.db == nil || apiKeyID == "" || windowMs == 0 || cost <= 0 || math.IsNaN(cost) || math.IsInf(cost, 0) {
		return 0
	}
	nowMs := time.Now().UnixMilli()
	bucket := nowMs / windowMs
	dimKey := ConsumptionDimensionKey(dim.PoolID, dim.Unit, dim.Window)

	s.mu.Lock()
	_, _ = s.db.Exec(`INSERT INTO quota_consumption (api_key_id, dimension_key, bucket_index, consumed, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(api_key_id, dimension_key, bucket_index)
		DO UPDATE SET consumed = consumed + excluded.consumed, updated_at = excluded.updated_at`,
		apiKeyID, dimKey, bucket, cost, nowMs)
	s.mu.Unlock()

	curr, prev := s.bucketPair(apiKeyID, dimKey, bucket)
	return slidingWindowEffective(curr, prev, nowMs, windowMs)
}

// Peek is sqliteQuotaStore.peek: the effective per-key consumption without
// changing any counter.
func (s *ConsumptionStore) Peek(apiKeyID string, dim QuotaDimension) float64 {
	windowMs := consumptionWindowMs(dim.Window)
	if s == nil || s.db == nil || apiKeyID == "" || windowMs == 0 {
		return 0
	}
	nowMs := time.Now().UnixMilli()
	dimKey := ConsumptionDimensionKey(dim.PoolID, dim.Unit, dim.Window)
	curr, prev := s.bucketPair(apiKeyID, dimKey, nowMs/windowMs)
	return slidingWindowEffective(curr, prev, nowMs, windowMs)
}

// PoolConsumedTotal is sqliteQuotaStore.poolConsumedTotal: the sum of every
// key's buckets for one dimension, with the sliding-window formula applied once
// to the pool totals.
func (s *ConsumptionStore) PoolConsumedTotal(poolID string, dim QuotaDimension) float64 {
	windowMs := consumptionWindowMs(dim.Window)
	if s == nil || s.db == nil || poolID == "" || windowMs == 0 {
		return 0
	}
	nowMs := time.Now().UnixMilli()
	current := nowMs / windowMs
	dimKey := ConsumptionDimensionKey(poolID, dim.Unit, dim.Window)
	var curr, prev float64
	s.mu.Lock()
	_ = s.db.QueryRow(`SELECT COALESCE(SUM(consumed), 0) FROM quota_consumption
		WHERE dimension_key = ? AND bucket_index = ?`, dimKey, current).Scan(&curr)
	_ = s.db.QueryRow(`SELECT COALESCE(SUM(consumed), 0) FROM quota_consumption
		WHERE dimension_key = ? AND bucket_index = ?`, dimKey, current-1).Scan(&prev)
	s.mu.Unlock()
	return slidingWindowEffective(curr, prev, nowMs, windowMs)
}

// ListForPool is listConsumptionForPool: the most recent rows of a pool,
// ordered by updated_at DESC, with the unit/window split back out of
// dimension_key ("<poolId>:<unit>:<window>").
func (s *ConsumptionStore) ListForPool(poolID string, limit int) []ConsumptionEvent {
	if s == nil || s.db == nil || poolID == "" {
		return []ConsumptionEvent{}
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(poolID)
	rows, err := s.db.Query(`SELECT api_key_id, dimension_key, bucket_index, consumed, updated_at
		FROM quota_consumption
		WHERE dimension_key LIKE ? ESCAPE '\'
		ORDER BY updated_at DESC
		LIMIT ?`, escaped+":%", limit)
	if err != nil {
		return []ConsumptionEvent{}
	}
	defer rows.Close()
	out := []ConsumptionEvent{}
	for rows.Next() {
		var event ConsumptionEvent
		if err := rows.Scan(&event.APIKeyID, &event.DimensionKey, &event.BucketIndex,
			&event.Consumed, &event.UpdatedAt); err != nil {
			continue
		}
		parts := strings.Split(event.DimensionKey, ":")
		if len(parts) >= 2 {
			event.Unit = parts[1]
			event.Window = strings.Join(parts[2:], ":")
		}
		out = append(out, event)
	}
	return out
}

// GCOlderThan deletes rows updated before thresholdMs (strictly older),
// matching gcOlderThan's boundary semantics.
func (s *ConsumptionStore) GCOlderThan(thresholdMs int64) int64 {
	if s == nil || s.db == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	result, err := s.db.Exec(`DELETE FROM quota_consumption WHERE updated_at < ?`, thresholdMs)
	if err != nil {
		return 0
	}
	deleted, _ := result.RowsAffected()
	return deleted
}
