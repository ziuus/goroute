package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ziuus/goroute/pkg/config"
)

func TestComboTargets(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	path := filepath.Join(home, ".goroute", "config.yaml")
	add := func(targets string) error {
		cmd := NewComboCmd()
		cmd.SetArgs([]string{"add", "frontier", "--targets", targets})
		return cmd.Execute()
	}
	if err := add("primary/org/model, backup/model"); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Combos) != 1 || len(cfg.Combos[0].Targets) != 2 || cfg.Combos[0].Targets[0].Model != "org/model" || cfg.Combos[0].Targets[1].ProviderID != "backup" {
		t.Fatalf("unexpected combo: %+v", cfg.Combos)
	}
	for _, bad := range []string{"primary/model,broken", "/model", "provider/"} {
		if add(bad) == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	if err := os.WriteFile(path, []byte("invalid: ["), 0600); err != nil {
		t.Fatal(err)
	}
	if add("primary/model") == nil {
		t.Fatal("overwrote invalid config")
	}
}
