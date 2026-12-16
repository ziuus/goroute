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

func TestComboPreservesKeyReference(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PRIMARY_KEY", "test-only-value")
	path := filepath.Join(home, ".goroute", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("providers:\n  - id: primary\n    api_key: $PRIMARY_KEY\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := NewComboCmd()
	cmd.SetArgs([]string{"add", "frontier", "--targets", "primary/org/model"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	raw, err := config.LoadForEdit(path)
	if err != nil || len(raw.Providers) != 1 || raw.Providers[0].APIKey != "$PRIMARY_KEY" {
		t.Fatal("lost environment reference", err)
	}
	live, err := config.Load(path)
	if err != nil || live.Providers[0].APIKey != "test-only-value" {
		t.Fatal("runtime expansion failed", err)
	}
}

func TestServeRejectsInvalidConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	const invalid = "providers: ["
	if err := os.WriteFile(path, []byte(invalid), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := NewServeCmd()
	cmd.SetArgs([]string{"--config", path})
	if err := cmd.Execute(); err == nil {
		t.Fatal("accepted invalid config")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != invalid {
		t.Fatal("modified invalid config", err)
	}
}
