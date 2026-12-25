package a2a

import (
	"path/filepath"
	"testing"

	"github.com/ziuus/goroute/pkg/storage"
)

func TestA2AWorkerKeepsOriginatingStore(t *testing.T) {
	original, err := storage.InitDB(filepath.Join(t.TempDir(), "original.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer original.Close()
	task := &storage.A2ATask{ID: "synthetic-origin", Skill: "synthetic", State: "submitted"}
	if err := original.UpsertA2ATask(task); err != nil {
		t.Fatal(err)
	}
	replacement, err := storage.InitDB(filepath.Join(t.TempDir(), "replacement.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Close()

	// The global store changed before this worker got scheduled. Its simulated
	// transition must be confined to the original store.
	executeTask(original, task)
	got, err := original.GetA2ATask(task.ID)
	if err != nil || got == nil || got.State != "completed" {
		t.Fatalf("original task was not updated: %+v, %v", got, err)
	}
	if got, err := replacement.GetA2ATask(task.ID); err != nil || got != nil {
		t.Fatalf("worker leaked task into replacement store: %+v, %v", got, err)
	}
}

func TestA2AWorkerStopsOnClosedOrigin(t *testing.T) {
	original, err := storage.InitDB(filepath.Join(t.TempDir(), "original.db"))
	if err != nil {
		t.Fatal(err)
	}
	task := &storage.A2ATask{ID: "synthetic-closed", Skill: "synthetic", State: "submitted"}
	if err := original.UpsertA2ATask(task); err != nil {
		t.Fatal(err)
	}
	if err := original.Close(); err != nil {
		t.Fatal(err)
	}
	replacement, err := storage.InitDB(filepath.Join(t.TempDir(), "replacement.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Close()

	executeTask(original, task)
	if task.State == "completed" {
		t.Fatal("closed origin unexpectedly completed task")
	}
	if got, err := replacement.GetA2ATask(task.ID); err != nil || got != nil {
		t.Fatalf("closed origin wrote into replacement store: %+v, %v", got, err)
	}
}
