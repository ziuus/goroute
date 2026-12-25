package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"
)

type ServerConfig struct {
	Port             int    `yaml:"port" json:"port"`
	Host             string `yaml:"host" json:"host"`
	StorageDir       string `yaml:"storage_dir" json:"storage_dir"`
	DisableDashboard bool   `yaml:"disable_dashboard,omitempty" json:"disable_dashboard,omitempty"`
	EnableDashboard  bool   `yaml:"enable_dashboard,omitempty" json:"enable_dashboard,omitempty"`
}

type AccountConfig struct {
	ID            string         `yaml:"id" json:"id"`
	Pool          string         `yaml:"pool,omitempty" json:"pool,omitempty"`
	Email         string         `yaml:"email,omitempty" json:"email,omitempty"`
	RefreshToken  string         `yaml:"refresh_token,omitempty" json:"refresh_token,omitempty"`
	AccessToken   string         `yaml:"access_token,omitempty" json:"access_token,omitempty"`
	ExpiresAt     time.Time      `yaml:"expires_at,omitempty" json:"expires_at,omitempty"`
	ProjectID     string         `yaml:"project_id,omitempty" json:"project_id,omitempty"`
	ProfileARN    string         `yaml:"profile_arn,omitempty" json:"profile_arn,omitempty"`
	APIKey        string         `yaml:"api_key,omitempty" json:"api_key,omitempty"`
	QuotaEndpoint map[string]any `yaml:"quota_endpoint,omitempty" json:"quota_endpoint,omitempty"`
	AccountID     string         `yaml:"account_id,omitempty" json:"account_id,omitempty"`
	Status        string         `yaml:"status,omitempty" json:"status,omitempty"`
	Disabled      bool           `yaml:"disabled,omitempty" json:"disabled,omitempty"`
	Weight        float64        `yaml:"weight,omitempty" json:"weight,omitempty"`
}

type ProviderConfig struct {
	ID            string            `yaml:"id"`
	Type          string            `yaml:"type"` // "openai", "antigravity", "kiro"
	BaseURL       string            `yaml:"base_url,omitempty"`
	APIKey        string            `yaml:"api_key,omitempty"`
	RefreshToken  string            `yaml:"refresh_token,omitempty"`
	ProfileARN    string            `yaml:"profile_arn,omitempty"`
	Strategy      string            `yaml:"strategy,omitempty"` // "priority", "round_robin", "balanced"
	Headers       map[string]string `yaml:"headers,omitempty"`
	QuotaEndpoint map[string]any    `yaml:"quota_endpoint,omitempty"`
	Accounts      []AccountConfig   `yaml:"accounts,omitempty"`
}

type ComboTarget struct {
	ProviderID   string  `yaml:"provider_id" json:"provider_id"`
	Model        string  `yaml:"model" json:"model"`
	QuotaPercent float64 `yaml:"quota_percent,omitempty" json:"quota_percent,omitempty"`
}

type ComboConfig struct {
	Name     string        `yaml:"name" json:"name"`
	Strategy string        `yaml:"strategy" json:"strategy"` // "failover", "round_robin"
	Targets  []ComboTarget `yaml:"targets" json:"targets"`
}

type VirtualKey struct {
	ID              string    `yaml:"id" json:"id"`
	Name            string    `yaml:"name" json:"name"`
	Key             string    `yaml:"key" json:"key"` // e.g. "sk-goroute-..."
	IsActive        bool      `yaml:"is_active" json:"is_active"`
	AllowedModels   []string  `yaml:"allowed_models,omitempty" json:"allowed_models,omitempty"`
	AllowedQuotas   []string  `yaml:"allowed_quotas,omitempty" json:"allowed_quotas,omitempty"`
	MaxRPM          int       `yaml:"max_rpm,omitempty" json:"max_rpm,omitempty"`
	TotalTokensUsed int       `yaml:"total_tokens_used,omitempty" json:"total_tokens_used,omitempty"`
	CreatedAt       time.Time `yaml:"created_at" json:"created_at"`
}

type Config struct {
	Server    ServerConfig     `yaml:"server"`
	Providers []ProviderConfig `yaml:"providers"`
	Combos    []ComboConfig    `yaml:"combos"`
	Keys      []VirtualKey     `yaml:"keys,omitempty" json:"keys,omitempty"`
}

func DefaultConfig() *Config {
	home, _ := os.UserHomeDir()
	return &Config{
		Server: ServerConfig{
			Port:             8128,
			Host:             "127.0.0.1",
			StorageDir:       filepath.Join(home, ".goroute"),
			EnableDashboard:  true,
			DisableDashboard: false,
		},
		Providers: []ProviderConfig{},
		Combos:    []ComboConfig{},
	}
}

func Load(path string) (*Config, error) {
	return load(path, true)
}

// LoadForEdit keeps environment references intact when writing the config back.
func LoadForEdit(path string) (*Config, error) {
	cfg, err := load(path, false)
	if errors.Is(err, os.ErrNotExist) {
		return DefaultConfig(), nil
	}
	return cfg, err
}

func load(path string, expand bool) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config file: %w", err)
	}

	cfg := DefaultConfig()
	if !expand {
		if err := yaml.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("parse yaml: %w", err)
		}
		return cfg, nil
	}

	// Parse the document structure before substituting environment values.
	// A credential containing quotes or newlines must remain a scalar, not
	// become YAML syntax, a new provider, or an unexpected endpoint.
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return nil, fmt.Errorf("parse yaml: %w", err)
	}
	// Validate all keys before mutating any scalar; a mapping key can be
	// an alias to an anchor elsewhere in the document.
	if err := validateConfigKeys(&document, make(map[*yaml.Node]bool)); err != nil {
		return nil, err
	}
	expandConfigScalars(&document)
	if err := document.Decode(cfg); err != nil {
		// yaml.TypeError can include the actual expanded scalar (e.g. a
		// misplaced credential). Do not return it to CLI/server logs.
		return nil, errors.New("invalid config value or type after scalar expansion (value details suppressed)")
	}
	return cfg, nil
}

// Mapping keys are fixed configuration structure, including aliases to
// scalars or complex keys. Detect substitution syntax independent of the
// current environment so a value cannot change after this check.
func containsEnvironmentReference(node *yaml.Node, visited map[*yaml.Node]bool) bool {
	if node == nil || visited[node] {
		return false
	}
	visited[node] = true
	if node.Kind == yaml.ScalarNode {
		found := false
		_ = os.Expand(node.Value, func(string) string {
			found = true
			return ""
		})
		if found {
			return true
		}
	}
	if containsEnvironmentReference(node.Alias, visited) {
		return true
	}
	for _, child := range node.Content {
		if containsEnvironmentReference(child, visited) {
			return true
		}
	}
	return false
}

func validateConfigKeys(node *yaml.Node, visited map[*yaml.Node]bool) error {
	if node == nil || visited[node] {
		return nil
	}
	visited[node] = true
	if node.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(node.Content); i += 2 {
			if containsEnvironmentReference(node.Content[i], make(map[*yaml.Node]bool)) {
				return errors.New("environment substitution in YAML mapping keys is unsupported")
			}
		}
	}
	if err := validateConfigKeys(node.Alias, visited); err != nil {
		return err
	}
	for _, child := range node.Content {
		if err := validateConfigKeys(child, visited); err != nil {
			return err
		}
	}
	return nil
}

// expandConfigScalars never reparses the document after inserting values.
// Aliases refer to the already visited anchored scalar; don't expand twice.
func expandConfigScalars(node *yaml.Node) {
	switch node.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			expandConfigScalars(node.Content[i+1])
		}
	case yaml.DocumentNode, yaml.SequenceNode:
		for _, child := range node.Content {
			expandConfigScalars(child)
		}
	case yaml.ScalarNode:
		expanded := os.ExpandEnv(node.Value)
		if expanded == node.Value {
			return
		}
		// For plain, unquoted references, retain the original supported
		// numeric/bool scalar semantics (e.g. port: $PORT). Only inspect
		// the tag of a standalone scalar; never replace node.Kind or its
		// children with parsed environment content. Quoted values stay
		// strings, including literal quotes/newlines.
		if node.Tag == "!!str" && node.Style == 0 {
			var scalar yaml.Node
			if yaml.Unmarshal([]byte(expanded), &scalar) == nil && len(scalar.Content) == 1 {
				value := scalar.Content[0]
				if value.Kind == yaml.ScalarNode && value.Style == 0 && value.Value == expanded {
					switch value.Tag {
					case "!!int", "!!float", "!!bool", "!!timestamp":
						node.Tag = value.Tag
					}
				}
			}
		}
		node.Value = expanded
	}
}

func (c *Config) Save(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}

	data, err := yaml.Marshal(c)
	if err != nil {
		return fmt.Errorf("serialize yaml: %w", err)
	}

	return os.WriteFile(path, data, 0600)
}
