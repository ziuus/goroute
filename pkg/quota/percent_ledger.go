package quota

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"

	_ "modernc.org/sqlite"
)

// PercentLedgerStore persists OmniRoute's percent attribution books
// (src/lib/quota/percentLedger.ts) keyed by (pool, connection, window), plus
// the per-key routed-token counters those books attribute against.
type PercentLedgerStore struct {
	db *sql.DB
	mu sync.Mutex
}

type PercentLedgerKeyState struct {
	StartTokens float64 `json:"startTokens"`
}

type PercentLedgerState struct {
	Rev       int                              `json:"rev"`
	Last      float64                          `json:"last"`
	Baseline  float64                          `json:"baseline"`
	ResetAt   *int64                           `json:"resetAt"`
	ReadAt    int64                            `json:"readAt"`
	UpdatedAt int64                            `json:"updatedAt"`
	Keys      map[string]PercentLedgerKeyState `json:"keys"`
}

type PercentLedgerCounter struct {
	Tokens    float64 `json:"tokens"`
	UpdatedAt int64   `json:"updatedAt"`
}

type PercentLedgerSnapshot struct {
	State    *PercentLedgerState
	Counters map[string]PercentLedgerCounter
}

type PercentLedgerBookAttribution struct {
	InternalByKey map[string]float64
	Internal      float64
	External      float64
}

const percentLedgerDefaultMinTokensPerPct = 1000.0

func OpenPercentLedgerStore(path string) (*PercentLedgerStore, error) {
	if path == "" {
		return nil, fmt.Errorf("percent ledger path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create percent ledger dir: %w", err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open percent ledger: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`
		PRAGMA journal_mode = WAL;
		PRAGMA synchronous = NORMAL;
		PRAGMA busy_timeout = 5000;
		CREATE TABLE IF NOT EXISTS percent_ledger_state (
			pool_id TEXT NOT NULL,
			connection_id TEXT NOT NULL,
			window TEXT NOT NULL,
			rev INTEGER NOT NULL,
			last REAL NOT NULL,
			baseline REAL NOT NULL,
			reset_at INTEGER,
			read_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			keys_json TEXT NOT NULL,
			PRIMARY KEY (pool_id, connection_id, window)
		);
		CREATE TABLE IF NOT EXISTS percent_ledger_counter (
			pool_id TEXT NOT NULL,
			connection_id TEXT NOT NULL,
			api_key_id TEXT NOT NULL,
			tokens REAL NOT NULL,
			updated_at INTEGER NOT NULL,
			PRIMARY KEY (pool_id, connection_id, api_key_id)
		);
	`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init percent ledger: %w", err)
	}
	return &PercentLedgerStore{db: db}, nil
}

func (s *PercentLedgerStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *PercentLedgerStore) RecordTokens(poolID, connectionID, apiKeyID string, tokens float64, nowMs int64) {
	if s == nil || s.db == nil || poolID == "" || connectionID == "" || apiKeyID == "" {
		return
	}
	if !(tokens > 0) || math.IsNaN(tokens) || math.IsInf(tokens, 0) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.db.Exec(`INSERT INTO percent_ledger_counter (pool_id, connection_id, api_key_id, tokens, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(pool_id, connection_id, api_key_id)
		DO UPDATE SET tokens = tokens + excluded.tokens, updated_at = excluded.updated_at`,
		poolID, connectionID, apiKeyID, tokens, nowMs)
}

func (s *PercentLedgerStore) readCounters(poolID, connectionID string) map[string]PercentLedgerCounter {
	out := map[string]PercentLedgerCounter{}
	if s == nil || s.db == nil {
		return out
	}
	rows, err := s.db.Query(`SELECT api_key_id, tokens, updated_at FROM percent_ledger_counter
		WHERE pool_id = ? AND connection_id = ?`, poolID, connectionID)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var counter PercentLedgerCounter
		if err := rows.Scan(&key, &counter.Tokens, &counter.UpdatedAt); err == nil {
			out[key] = counter
		}
	}
	return out
}

func (s *PercentLedgerStore) Read(poolID, connectionID, window string) PercentLedgerSnapshot {
	snap := PercentLedgerSnapshot{Counters: s.readCounters(poolID, connectionID)}
	if s == nil || s.db == nil {
		return snap
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var rev int
	var last, baseline float64
	var resetAt sql.NullInt64
	var readAt, updatedAt int64
	var keysJSON string
	err := s.db.QueryRow(`SELECT rev, last, baseline, reset_at, read_at, updated_at, keys_json
		FROM percent_ledger_state WHERE pool_id = ? AND connection_id = ? AND window = ?`,
		poolID, connectionID, window).Scan(&rev, &last, &baseline, &resetAt, &readAt, &updatedAt, &keysJSON)
	if err != nil {
		return snap
	}
	state := &PercentLedgerState{
		Rev: rev, Last: last, Baseline: baseline, ReadAt: readAt, UpdatedAt: updatedAt,
		Keys: map[string]PercentLedgerKeyState{},
	}
	if resetAt.Valid {
		value := resetAt.Int64
		state.ResetAt = &value
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(keysJSON), &raw); err == nil {
		for key, value := range raw {
			if entry, ok := value.(map[string]any); ok {
				if st, ok := entry["startTokens"].(float64); ok {
					state.Keys[key] = PercentLedgerKeyState{StartTokens: st}
				}
			}
		}
	}
	snap.State = state
	return snap
}

func (s *PercentLedgerStore) Commit(poolID, connectionID, window string, next *PercentLedgerState, prevRev int) bool {
	if s == nil || s.db == nil || next == nil {
		return false
	}
	if !isStorablePercentLedgerState(next) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var currentRev int
	err := s.db.QueryRow(`SELECT rev FROM percent_ledger_state
		WHERE pool_id = ? AND connection_id = ? AND window = ?`,
		poolID, connectionID, window).Scan(&currentRev)
	if err != nil && err != sql.ErrNoRows {
		return false
	}
	if err == sql.ErrNoRows {
		currentRev = 0
	}
	if currentRev != prevRev {
		return false
	}
	keysJSON, err := json.Marshal(next.Keys)
	if err != nil {
		return false
	}
	var resetAt any
	if next.ResetAt != nil {
		resetAt = *next.ResetAt
	}
	_, err = s.db.Exec(`INSERT INTO percent_ledger_state
		(pool_id, connection_id, window, rev, last, baseline, reset_at, read_at, updated_at, keys_json)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(pool_id, connection_id, window)
		DO UPDATE SET rev=excluded.rev, last=excluded.last, baseline=excluded.baseline,
		reset_at=excluded.reset_at, read_at=excluded.read_at, updated_at=excluded.updated_at,
		keys_json=excluded.keys_json`,
		poolID, connectionID, window, next.Rev, next.Last, next.Baseline, resetAt,
		next.ReadAt, next.UpdatedAt, string(keysJSON))
	return err == nil
}

func isStorablePercentLedgerState(state *PercentLedgerState) bool {
	if state == nil {
		return false
	}
	numbers := []float64{float64(state.Rev), state.Last, state.Baseline, float64(state.ReadAt), float64(state.UpdatedAt)}
	if state.ResetAt != nil {
		numbers = append(numbers, float64(*state.ResetAt))
	}
	for _, n := range numbers {
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return false
		}
	}
	if state.Baseline < 0 {
		return false
	}
	for _, key := range state.Keys {
		if math.IsNaN(key.StartTokens) || math.IsInf(key.StartTokens, 0) || key.StartTokens < 0 {
			return false
		}
	}
	return true
}

// ---- pure transition helpers (port of percentLedger.ts) ----

func clamp01Percent(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return math.Min(1, math.Max(0, v))
}

func usableTokensPercent(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return v
}

func resetShiftPercent(state *PercentLedgerState, readingUsed float64, readingReset *int64, fetchedAt int64) *int64 {
	if state.ResetAt == nil || readingReset == nil {
		return nil
	}
	v := *readingReset - *state.ResetAt
	return &v
}

func isOldReadingPercent(state *PercentLedgerState, fetchedAt int64, shift *int64) bool {
	if fetchedAt < state.ReadAt {
		return true
	}
	if shift != nil && -*shift > 30*60*1000 {
		return true
	}
	return false
}

func isSameOpenWindowPercent(state *PercentLedgerState, readingReset *int64, fetchedAt int64, shift *int64) bool {
	if shift == nil {
		return false
	}
	if math.Abs(float64(*shift)) > 30*60*1000 {
		return false
	}
	if state.ResetAt == nil {
		return false
	}
	return *state.ResetAt > fetchedAt
}

func hasStoredWindowEndedPercent(state *PercentLedgerState, fetchedAt int64) bool {
	if state.ResetAt == nil {
		return false
	}
	return *state.ResetAt <= fetchedAt
}

func classifyDropPercent(state *PercentLedgerState, g float64, fetchedAt int64, shift *int64) string {
	if fetchedAt-state.ReadAt < 2*60*1000 {
		return "keep"
	}
	if isSameOpenWindowPercent(state, nil, fetchedAt, shift) {
		return "keep"
	}
	if state.Last-g <= 0.01+1e-9 {
		return "keep"
	}
	return "turn"
}

func classifyPercent(state *PercentLedgerState, g float64, fetchedAt int64, readingReset *int64) string {
	shift := resetShiftPercent(state, g, readingReset, fetchedAt)
	if isOldReadingPercent(state, fetchedAt, shift) {
		return "keep"
	}
	if shift != nil && *shift > 30*60*1000 {
		return "turn"
	}
	if hasStoredWindowEndedPercent(state, fetchedAt) {
		return "turn"
	}
	if g-state.Last > 1e-9 {
		return "rise"
	}
	if g >= state.Last-1e-9 {
		return "equal"
	}
	// classifyDrop needs shift for same-open check; recompute with readingReset
	shift2 := resetShiftPercent(state, g, readingReset, fetchedAt)
	if isSameOpenWindowPercent(state, readingReset, fetchedAt, shift2) {
		return "keep"
	}
	if fetchedAt-state.ReadAt < 2*60*1000 {
		return "keep"
	}
	if state.Last-g <= 0.01+1e-9 {
		return "keep"
	}
	return "turn"
}

func resetAheadPercent(readingReset *int64, fetchedAt int64) *int64 {
	if readingReset != nil && *readingReset > fetchedAt {
		return readingReset
	}
	return nil
}

// ApplyPercentReading implements applyReading. Returns new state and changed.
func ApplyPercentReading(snapshot PercentLedgerSnapshot, readingUsed float64, readingReset *int64, fetchedAt int64, nowMs int64, counters ...map[string]PercentLedgerCounter) (PercentLedgerState, bool) {
	g := clamp01Percent(readingUsed)
	if snapshot.State == nil {
		// open book
		resolvedCounters := map[string]PercentLedgerCounter{}
		if len(counters) > 0 && counters[0] != nil {
			resolvedCounters = counters[0]
		}
		keys := map[string]PercentLedgerKeyState{}
		for apiKey, counter := range resolvedCounters {
			tokens := usableTokensPercent(counter.Tokens)
			keys[apiKey] = PercentLedgerKeyState{StartTokens: tokens}
		}
		reset := resetAheadPercent(readingReset, fetchedAt)
		return PercentLedgerState{
			Rev: 1, Last: g, Baseline: g, ResetAt: reset,
			ReadAt: fetchedAt, UpdatedAt: nowMs, Keys: keys,
		}, true
	}
	state := *snapshot.State
	if state.Keys == nil {
		state.Keys = map[string]PercentLedgerKeyState{}
	}
	transition := classifyPercent(&state, g, fetchedAt, readingReset)
	if transition == "equal" {
		// learned reset time
		reset := resetAheadPercent(readingReset, fetchedAt)
		if state.ResetAt == nil && reset != nil {
			state.Rev++
			state.ResetAt = reset
			state.UpdatedAt = nowMs
			return state, true
		}
		return state, false
	}
	if transition == "keep" {
		return state, false
	}
	// rise or turn
	var book PercentLedgerState
	if transition == "rise" {
		reset := resetAheadPercent(readingReset, fetchedAt)
		if reset == nil {
			reset = state.ResetAt
		}
		book = PercentLedgerState{
			Rev: state.Rev + 1, Last: g, Baseline: state.Baseline, ResetAt: reset,
			ReadAt: fetchedAt, UpdatedAt: nowMs, Keys: state.Keys,
		}
	} else {
		resolvedCounters := map[string]PercentLedgerCounter{}
		if len(counters) > 0 && counters[0] != nil {
			resolvedCounters = counters[0]
		}
		keys := map[string]PercentLedgerKeyState{}
		for apiKey, counter := range resolvedCounters {
			tokens := usableTokensPercent(counter.Tokens)
			keys[apiKey] = PercentLedgerKeyState{StartTokens: tokens}
		}
		reset := resetAheadPercent(readingReset, fetchedAt)
		book = PercentLedgerState{
			Rev: state.Rev + 1, Last: g, Baseline: g, ResetAt: reset,
			ReadAt: fetchedAt, UpdatedAt: nowMs, Keys: keys,
		}
	}
	return book, true
}

func AttributePercentBook(snapshot PercentLedgerSnapshot, minTokensPerPct float64) PercentLedgerBookAttribution {
	if minTokensPerPct < 1 || math.IsNaN(minTokensPerPct) || math.IsInf(minTokensPerPct, 0) {
		minTokensPerPct = percentLedgerDefaultMinTokensPerPct
	}
	last := clamp01Percent(0)
	baseline := clamp01Percent(0)
	if snapshot.State != nil {
		last = clamp01Percent(snapshot.State.Last)
		baseline = clamp01Percent(snapshot.State.Baseline)
	}
	routed := map[string]float64{}
	if snapshot.State != nil {
		for apiKey, counter := range snapshot.Counters {
			tokens := usableTokensPercent(counter.Tokens)
			start := 0.0
			if keyState, ok := snapshot.State.Keys[apiKey]; ok && !math.IsNaN(keyState.StartTokens) && keyState.StartTokens >= 0 {
				start = keyState.StartTokens
			}
			if tokens >= start {
				routed[apiKey] = tokens - start
			} else {
				routed[apiKey] = tokens
			}
		}
	}
	total := 0.0
	for _, v := range routed {
		total += v
	}
	growth := last - baseline
	if growth < 0 {
		growth = 0
	}
	internal := 0.0
	if total > 0 {
		internal = math.Min(growth, total/minTokensPerPct/100)
	}
	internalByKey := map[string]float64{}
	if total > 0 {
		for apiKey, tokens := range routed {
			if tokens > 0 {
				internalByKey[apiKey] = internal * tokens / total
			}
		}
	}
	return PercentLedgerBookAttribution{
		InternalByKey: internalByKey,
		Internal:      internal,
		External:      math.Max(0, last-internal),
	}
}

func IsPercentLedgerCurrentWithoutReading(state *PercentLedgerState, nowMs int64) bool {
	if state == nil {
		return false
	}
	if state.ResetAt != nil {
		return *state.ResetAt > nowMs
	}
	return nowMs-state.ReadAt <= 15*60*1000
}

func ObservePercentLedger(store *PercentLedgerStore, poolID, connectionID, window string, readingUsed float64, readingReset *int64, fetchedAt int64, nowMs int64) *PercentLedgerSnapshot {
	if store == nil {
		return nil
	}
	snapshot := store.Read(poolID, connectionID, window)
	if snapshot.State == nil {
		return nil
	}
	// apply reading if provided? We'll apply when readingReset != nil || fetchedAt > 0
	// For simplicity apply always with provided reading.
	newState, changed := ApplyPercentReading(snapshot, readingUsed, readingReset, fetchedAt, nowMs, snapshot.Counters)
	if changed {
		prevRev := 0
		if snapshot.State != nil {
			prevRev = snapshot.State.Rev
		}
		if store.Commit(poolID, connectionID, window, &newState, prevRev) {
			snapshot.State = &newState
		} else {
			// reread
			snapshot = store.Read(poolID, connectionID, window)
		}
	} else {
		snapshot.State = &newState
	}
	if snapshot.State == nil {
		return nil
	}
	if snapshot.State.ResetAt != nil && *snapshot.State.ResetAt <= nowMs {
		return nil
	}
	return &snapshot
}

func PreviewPercentLedger(store *PercentLedgerStore, poolID, connectionID, window string, readingUsed float64, readingReset *int64, fetchedAt int64, nowMs int64) (string, *PercentLedgerSnapshot) {
	if store == nil {
		return "failed", nil
	}
	snapshot := store.Read(poolID, connectionID, window)
	if snapshot.State == nil {
		return "none", nil
	}
	newState, _ := ApplyPercentReading(snapshot, readingUsed, readingReset, fetchedAt, nowMs, snapshot.Counters)
	usable := newState
	if usable.ResetAt != nil && *usable.ResetAt <= nowMs {
		return "ended", nil
	}
	snap := snapshot
	snap.State = &newState
	return "book", &snap
}
