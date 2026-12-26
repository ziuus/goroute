package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/ziuus/goroute/pkg/config"
)

func NewDoctorCmd() *cobra.Command {
	var port int
	var cfgPath string
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Run gateway diagnostics and report unsuccessful checks",
		RunE: func(cmd *cobra.Command, args []string) error {
			if port < 1 || port > 65535 {
				return errors.New("doctor port must be between 1 and 65535")
			}
			home, err := os.UserHomeDir()
			if err != nil {
				return errors.New("could not determine the home directory")
			}
			if cfgPath == "" {
				cfgPath = filepath.Join(home, ".goroute", "config.yaml")
			}
			// Only talk to the selected local gateway, without following
			// redirects to other services or consulting proxy settings.
			client := &http.Client{
				Timeout:       5 * time.Second,
				Transport:     &http.Transport{},
				CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			}
			defer client.CloseIdleConnections()
			return runDoctor(cmd.Context(), cmd.OutOrStdout(), home, cfgPath, fmt.Sprintf("http://127.0.0.1:%d", port), client)
		},
	}
	cmd.Flags().IntVarP(&port, "port", "p", 8128, "Local gateway port to check (match goroute serve --port)")
	cmd.Flags().StringVarP(&cfgPath, "config", "c", "", "Configuration file to check (default: ~/.goroute/config.yaml)")
	return cmd
}

func doctorJSON(ctx context.Context, client *http.Client, url string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return errors.New("invalid local request")
	}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("gateway unreachable or not responding within timeout")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	// Don't print malformed response bodies, which could include sensitive data.
	decoder := json.NewDecoder(io.LimitReader(resp.Body, 8<<20))
	if err := decoder.Decode(dst); err != nil {
		return errors.New("invalid gateway JSON")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return errors.New("invalid trailing gateway response")
	}
	return nil
}

func runDoctor(ctx context.Context, out io.Writer, home, cfgPath, baseURL string, client *http.Client) error {
	fmt.Fprintln(out, "🩺 Running GoRoute Health & Usability Diagnostics...")
	fmt.Fprintln(out)
	failed := false

	fmt.Fprintf(out, " [1/5] Gateway Server (%s): ", baseURL)
	var health struct {
		Status         string `json:"status"`
		Engine         string `json:"engine"`
		ProvidersCount int    `json:"providers_count"`
	}
	err := doctorJSON(ctx, client, baseURL+"/health", &health)
	if err == nil && (health.Status != "ok" || !strings.HasPrefix(health.Engine, "GoRoute")) {
		err = errors.New("response is not a healthy GoRoute gateway")
	}
	gatewayOK := err == nil
	if !gatewayOK {
		failed = true
		fmt.Fprintf(out, "❌ FAILED (%v)\n", err)
		fmt.Fprintln(out, "       Start with 'goroute serve' and match its --port.")
	} else {
		fmt.Fprintf(out, "✅ ACTIVE (%d registered providers)\n", health.ProvidersCount)
		if health.ProvidersCount == 0 {
			failed = true
			fmt.Fprintln(out, "       No providers registered. Connect a provider before routing requests.")
		}
	}

	fmt.Fprintf(out, " [2/5] Configuration (%s): ", cfgPath)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		failed = true
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(out, "❌ MISSING (start goroute serve to create defaults)")
		} else {
			fmt.Fprintln(out, "❌ UNREADABLE or INVALID (check file permissions and YAML; details omitted)")
		}
	} else {
		fmt.Fprintf(out, "✅ OK (%d Providers, %d Combos configured)\n", len(cfg.Providers), len(cfg.Combos))
	}
	fmt.Fprint(out, " [3/5] Universal OpenAI Endpoint (/v1/models): ")
	if !gatewayOK {
		fmt.Fprintln(out, "⚠️  Skipped: gateway check failed")
	} else {
		var models struct {
			Object string            `json:"object"`
			Data   []json.RawMessage `json:"data"`
		}
		err := doctorJSON(ctx, client, baseURL+"/v1/models", &models)
		if err == nil && (models.Object != "list" || models.Data == nil) {
			err = errors.New("unexpected model-list response")
		}
		if err != nil {
			failed = true
			fmt.Fprintf(out, "❌ FAILED (%v)\n", err)
		} else if len(models.Data) == 0 {
			failed = true
			fmt.Fprintln(out, "⚠️  No models advertised; connect a provider and check its configuration")
		} else {
			fmt.Fprintf(out, "✅ OK (%d advertised models; generation not tested)\n", len(models.Data))
		}
	}

	fmt.Fprintln(out, " [4/5] Agent Readiness on this machine (file presence only):")
	agents := []struct {
		name string
		bin  string
		path string
	}{
		{"Claude Code", "claude", filepath.Join(home, ".claude", "settings.json")},
		{"OpenCode", "opencode", filepath.Join(home, ".config", "opencode", "opencode.json")},
		{"Codex CLI", "codex", filepath.Join(home, ".codex", "config.toml")},
		{"Hermes Agent", "hermes", filepath.Join(home, ".hermes", "config.yaml")},
		{"OpenClaw", "openclaw", filepath.Join(home, ".openclaw", "openclaw.json")},
		{"Cursor / Cline", "cursor", ""},
	}
	for _, ag := range agents {
		binStatus := "not in PATH"
		if _, err := exec.LookPath(ag.bin); err == nil {
			binStatus = "installed"
		}
		confStatus := "file not found"
		if ag.path == "" {
			confStatus = "configuration not checked"
		} else if _, err := os.Stat(ag.path); err == nil {
			confStatus = "file present (not validated)"
		} else if !errors.Is(err, os.ErrNotExist) {
			confStatus = "file status unavailable"
		}
		fmt.Fprintf(out, "       • %-15s: %s, %s\n", ag.name, binStatus, confStatus)
	}

	fmt.Fprint(out, " [5/5] Resilience & Quarantine: ")
	if !gatewayOK {
		fmt.Fprintln(out, "⚠️  Skipped: gateway check failed")
	} else {
		var cooldowns struct {
			Status string `json:"status"`
			Count  *int   `json:"count"`
		}
		err := doctorJSON(ctx, client, baseURL+"/api/resilience/model-cooldowns", &cooldowns)
		if err == nil && (cooldowns.Status != "ok" || cooldowns.Count == nil || *cooldowns.Count < 0) {
			err = errors.New("unexpected cooldown response")
		}
		if err != nil {
			failed = true
			fmt.Fprintf(out, "❌ FAILED (%v)\n", err)
		} else if *cooldowns.Count == 0 {
			fmt.Fprintln(out, "✅ No active cooldowns reported (upstream health not tested)")
		} else {
			fmt.Fprintf(out, "⚠️  %d model targets temporarily in cooldown quarantine\n", *cooldowns.Count)
			failed = true
		}
	}
	if failed {
		fmt.Fprintln(out, "\n⚠️  Diagnostic complete with failed or incomplete checks.")
		return errors.New("GoRoute diagnostic checks failed; see results above")
	}
	fmt.Fprintln(out, "\n✅ Gateway diagnostic checks passed. No model generation was attempted.")
	return nil
}
