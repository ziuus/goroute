package storage

import (
	"path/filepath"
	"testing"
)

func TestRadarStoreInsertAndPruneModels(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "radar_test.db")
	db, err := InitDB(dbPath)
	if err != nil {
		t.Fatalf("InitDB failed: %v", err)
	}
	defer db.Close()

	store := &RadarStore{db: db}
	store.ensureTable()

	saved, err := store.InsertOrUpdateModels("prov-a", []string{"model-1", "model-2", "model-3"})
	if err != nil || saved != 3 {
		t.Fatalf("expected 3 saved models, got %d (err=%v)", saved, err)
	}
	if _, err := store.InsertOrUpdateModels("prov-b", []string{"other-1"}); err != nil {
		t.Fatalf("InsertOrUpdateModels prov-b failed: %v", err)
	}

	// Empty list must not wipe existing models
	pruned, err := store.PruneRemovedModels("prov-a", nil)
	if err != nil || pruned != 0 {
		t.Fatalf("expected 0 pruned on empty list, got %d (err=%v)", pruned, err)
	}

	// Prune model-2 while keeping model-1, model-3, and prov-b's other-1
	pruned, err = store.PruneRemovedModels("prov-a", []string{"model-1", "model-3"})
	if err != nil || pruned != 1 {
		t.Fatalf("expected 1 pruned model, got %d (err=%v)", pruned, err)
	}

	entries, err := store.ListEntries()
	if err != nil {
		t.Fatalf("ListEntries failed: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("expected 3 remaining entries (2 prov-a + 1 prov-b), got %d", len(entries))
	}
	for _, e := range entries {
		if e.Provider == "prov-a" && e.Model == "model-2" {
			t.Fatalf("stale model-2 should have been pruned")
		}
	}
}

func TestModelSyncSurfacesStorageFailures(t *testing.T) {
	db, err := InitDB(filepath.Join(t.TempDir(), "failure.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := &RadarStore{db: db}
	store.ensureTable()
	if _, err := store.InsertOrUpdateModels("prov", []string{"a", "b"}); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"INSERT", "DELETE"} {
		if _, err := db.db.Exec("CREATE TRIGGER reject_" + op + " BEFORE " + op + " ON radar_catalog BEGIN SELECT RAISE(ABORT, 'read only'); END"); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := store.InsertOrUpdateModels("prov", []string{"c"}); err == nil || n != 0 {
		t.Fatalf("insert returned %d, %v", n, err)
	}
	if n, err := store.PruneRemovedModels("prov", []string{"c"}); err == nil || n != 0 {
		t.Fatalf("prune returned %d, %v", n, err)
	}
	if rows, err := store.ListEntries(); err != nil || len(rows) != 2 {
		t.Fatalf("catalog changed: %v, %v", rows, err)
	}
}
