package quota

import (
	"os"
	"testing"
	"time"
)

func TestPercentLedgerParityApplyAndAttribute(t *testing.T) {
	now := int64(1_000)
	snapshot := PercentLedgerSnapshot{}
	state, changed := ApplyPercentReading(snapshot, 0.25, nil, now, now)
	if !changed || state.Rev != 1 || state.Last != 0.25 || state.Baseline != 0.25 {
		t.Fatalf("open book = %+v changed=%v", state, changed)
	}
	snapshot.State = &state
	snapshot.Counters = map[string]PercentLedgerCounter{
		"key-a": {Tokens: 2000, UpdatedAt: now},
	}
	attr := AttributePercentBook(snapshot, 1000)
	if attr.Internal < 0 || attr.External < 0 || attr.Internal+attr.External != 0.25 {
		t.Fatalf("attribution = %+v", attr)
	}
	if _, ok := attr.InternalByKey["key-a"]; !ok {
		t.Fatalf("missing key attribution: %+v", attr.InternalByKey)
	}
	if !IsPercentLedgerCurrentWithoutReading(&state, now) {
		t.Fatal("fresh untimed book should be current")
	}
}

func TestPercentLedgerParityStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/percent_ledger.db"
	store, err := OpenPercentLedgerStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now().UnixMilli()
	state, changed := ApplyPercentReading(PercentLedgerSnapshot{}, 0.4, nil, now, now, map[string]PercentLedgerCounter{
		"key-a": {Tokens: 1500, UpdatedAt: now},
	})
	if !changed {
		t.Fatal("expected changed open book")
	}
	if !store.Commit("pool", "conn", "5h", &state, 0) {
		t.Fatal("commit failed")
	}
	store.RecordTokens("pool", "conn", "key-a", 500, now+1)

	observed := ObservePercentLedger(store, "pool", "conn", "5h", 0.4, nil, now, now+1)
	if observed == nil || observed.State == nil {
		t.Fatal("observe returned nil")
	}
	readBack := store.Read("pool", "conn", "5h")
	if readBack.State == nil || readBack.State.Rev == 0 {
		t.Fatal("state did not persist")
	}
	if len(readBack.Counters) == 0 || readBack.Counters["key-a"].Tokens < 500 {
		t.Fatalf("counters did not persist: %+v", readBack.Counters)
	}

	status, preview := PreviewPercentLedger(store, "pool", "conn", "5h", 0.4, nil, now, now+1)
	if status != "book" || preview == nil {
		t.Fatalf("preview = %s %+v", status, preview)
	}

	if _, err := os.Stat(path); err != nil {
		t.Fatalf("database missing: %v", err)
	}
}
