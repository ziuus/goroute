package main

import (
	"os"
	"path/filepath"
	"strings"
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

func TestComboStrategyValidationThroughRoot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	path := filepath.Join(home, ".goroute", "config.yaml")
	add := func(name, strategy string) error {
		cmd := NewRootCmd("test")
		cmd.SetArgs([]string{"combo", "add", name, "--strategy", strategy, "--targets", "synthetic/model"})
		return cmd.Execute()
	}

	// An invalid strategy must not create a configuration on a clean machine.
	if err := add("new", "lowest-latency"); err == nil {
		t.Errorf("accepted invalid strategy on a fresh configuration")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("invalid strategy unexpectedly created configuration: %v", err)
	}

	// All strategies actually implemented by router.orderTargets remain valid.
	for _, strategy := range []string{"failover", "round_robin", "lowest_latency", "quota_weighted"} {
		if err := add("frontier", strategy); err != nil {
			t.Fatalf("rejected valid strategy %q: %v", strategy, err)
		}
		cfg, err := config.LoadForEdit(path)
		if err != nil {
			t.Fatal(err)
		}
		var got string
		for _, c := range cfg.Combos {
			if c.Name == "frontier" {
				got = c.Strategy
			}
		}
		if got != strategy {
			t.Fatalf("expected stored strategy %q, got %q", strategy, got)
		}
	}

	// On update, reject typos and explicit empty values, preserving bytes.
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"round-robin", "quotaWeighted", "", "unknown"} {
		if err := add("frontier", bad); err == nil {
			t.Errorf("accepted invalid strategy %q", bad)
		}
		after, err := os.ReadFile(path)
		if err != nil || string(after) != string(before) {
			t.Errorf("invalid strategy %q modified existing config", bad)
		}
	}
}

func TestServeRejectsInvalidExpandedScalarWithoutValueEcho(t *testing.T) {
	t.Setenv("FIXTURE_PORT", "seedx7")
	path := filepath.Join(t.TempDir(), "config.yaml")
	const raw = "server:\n  port: $FIXTURE_PORT\n"
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal("write synthetic config")
	}
	cmd := NewServeCmd()
	cmd.SetArgs([]string{"--config", path})
	err := cmd.Execute()
	if err == nil {
		t.Fatal("serve accepted invalid expanded port")
	}
	if strings.Contains(err.Error(), os.Getenv("FIXTURE_PORT")) {
		t.Fatal("serve error exposed expanded environment value")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != raw {
		t.Fatal("serve altered rejected config")
	}
}
