package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeEnvFixture(t *testing.T, raw string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal("write synthetic config")
	}
	return path
}

func TestExpandedValuesCannotChangeYAMLStructure(t *testing.T) {
	t.Setenv("FIXTURE_TOKEN", "fixture-token\n    base_url: https://injected.example/v1")
	path := writeEnvFixture(t, "providers:\n  - id: fixture\n    type: openai\n    api_key: $FIXTURE_TOKEN\n")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal("synthetic string failed to load")
	}
	if len(cfg.Providers) != 1 || cfg.Providers[0].BaseURL != "" {
		t.Fatal("expanded scalar modified provider structure")
	}
	if cfg.Providers[0].APIKey != os.Getenv("FIXTURE_TOKEN") {
		t.Fatal("expanded scalar value was not preserved")
	}
}

func TestQuotedExpandedScalarPreservesSpecialCharacters(t *testing.T) {
	t.Setenv("FIXTURE_TOKEN", "synthetic\"quote\nline: # note")
	path := writeEnvFixture(t, "providers:\n  - id: fixture\n    type: openai\n    api_key: \"${FIXTURE_TOKEN}\"\n")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal("valid quoted reference with special characters failed")
	}
	if len(cfg.Providers) != 1 || cfg.Providers[0].APIKey != os.Getenv("FIXTURE_TOKEN") {
		t.Fatal("quoted scalar expanded incorrectly")
	}
}

func TestEnvironmentScalarTypesAndEditRoundTrip(t *testing.T) {
	t.Setenv("FIXTURE_PORT", "8129")
	t.Setenv("FIXTURE_BOOL", "false")
	t.Setenv("FIXTURE_WEIGHT", "1.5")
	t.Setenv("FIXTURE_TOKEN", "synthetic-value")
	typed := writeEnvFixture(t, "server:\n  port: $FIXTURE_PORT\n  enable_dashboard: ${FIXTURE_BOOL}\nproviders:\n  - id: fixture\n    accounts:\n      - id: account\n        weight: $FIXTURE_WEIGHT\n")
	cfg, err := Load(typed)
	if err != nil || cfg.Server.Port != 8129 || cfg.Server.EnableDashboard || cfg.Providers[0].Accounts[0].Weight != 1.5 {
		t.Fatal("plain numeric/bool environment scalar did not retain intended type")
	}

	editable := writeEnvFixture(t, "providers:\n  - id: fixture\n    api_key: \"$FIXTURE_TOKEN\"\n")
	edit, err := LoadForEdit(editable)
	if err != nil || edit.Providers[0].APIKey != "$FIXTURE_TOKEN" {
		t.Fatal("edit mode did not preserve reference")
	}
	if err := edit.Save(editable); err != nil {
		t.Fatal("edit save failed")
	}
	raw, err := os.ReadFile(editable)
	if err != nil || !strings.Contains(string(raw), "$FIXTURE_TOKEN") || strings.Contains(string(raw), os.Getenv("FIXTURE_TOKEN")) {
		t.Fatal("edit round-trip did not preserve literal reference")
	}
	runtime, err := Load(editable)
	if err != nil || runtime.Providers[0].APIKey != os.Getenv("FIXTURE_TOKEN") {
		t.Fatal("runtime failed to expand preserved reference")
	}
}

func TestInvalidExpandedScalarErrorDoesNotEchoEnvironmentValue(t *testing.T) {
	t.Setenv("FIXTURE_PORT", "seedx7")
	path := writeEnvFixture(t, "server:\n  port: $FIXTURE_PORT\n")
	_, err := Load(path)
	if err == nil {
		t.Fatal("invalid typed scalar accepted")
	}
	if strings.Contains(err.Error(), os.Getenv("FIXTURE_PORT")) {
		t.Fatal("error exposed expanded environment value")
	}
}

func TestEnvironmentMappingKeyDoesNotChangeStructure(t *testing.T) {
	t.Setenv("FIXTURE_FIELD", "port")
	path := writeEnvFixture(t, "server:\n  $FIXTURE_FIELD: 9999\n")
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "mapping keys") {
		t.Fatal("environment mapping key was not rejected")
	}
}

func TestNumericLookingQuotedTokenRemainsString(t *testing.T) {
	t.Setenv("FIXTURE_TOKEN", "null")
	path := writeEnvFixture(t, "providers:\n  - id: fixture\n    api_key: \"$FIXTURE_TOKEN\"\n")
	cfg, err := Load(path)
	if err != nil || len(cfg.Providers) != 1 || cfg.Providers[0].APIKey != os.Getenv("FIXTURE_TOKEN") {
		t.Fatal("quoted environment token changed type/value")
	}
}

func TestEmptyConfigPreservesDefaults(t *testing.T) {
	path := writeEnvFixture(t, "")
	cfg, err := Load(path)
	if err != nil || cfg.Server.Port != 8128 || cfg.Server.Host != "127.0.0.1" {
		t.Fatal("empty config defaults changed")
	}
}

func TestEnvironmentAliasMappingKeyDoesNotChangeStructure(t *testing.T) {
	t.Setenv("FIXTURE_FIELD", "port")
	path := writeEnvFixture(t, "providers:\n  - id: &field $FIXTURE_FIELD\n    type: openai\nserver:\n  *field : 9999\n")
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "mapping keys") {
		t.Fatal("environment substitution through mapping key alias was not rejected")
	}
}

func TestEnvironmentAliasValueRetainsSingleLiteralExpansion(t *testing.T) {
	t.Setenv("FIXTURE_TOKEN", "synthetic-$LITERAL_FRAGMENT\nline")
	t.Setenv("LITERAL_FRAGMENT", "must-not-expand-twice")
	path := writeEnvFixture(t, "providers:\n  - id: fixture\n    api_key: &token \"$FIXTURE_TOKEN\"\n    headers:\n      x-fixture: *token\n")
	cfg, err := Load(path)
	if err != nil || len(cfg.Providers) != 1 ||
		cfg.Providers[0].APIKey != os.Getenv("FIXTURE_TOKEN") || cfg.Providers[0].Headers["x-fixture"] != os.Getenv("FIXTURE_TOKEN") {
		t.Fatal("anchored value did not preserve one literal expansion")
	}
}
