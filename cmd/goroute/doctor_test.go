package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDoctorDiagnostics(t *testing.T) {
	healthy := `{"status":"ok","engine":"GoRoute (Go Core + Rust SIMD Accelerator)","providers_count":1}`
	models := `{"object":"list","data":[{"id":"fixture-model","object":"model"}]}`
	cooldowns := `{"status":"ok","count":0}`
	for _, tc := range []struct {
		name, health, models, cooldowns, want string
		healthStatus, modelStatus, cooldownStatus int
		configMode string
		fail bool
	}{
		{"healthy", healthy, models, cooldowns, "Gateway diagnostic checks passed", 200, 200, 200, "valid", false},
		{"gateway HTTP 503", "not a gateway", models, cooldowns, "HTTP 503", 503, 200, 200, "valid", true},
		{"different service", `{"status":"ok","engine":"other"}`, models, cooldowns, "not a healthy GoRoute gateway", 200, 200, 200, "valid", true},
		{"malformed health", "<html>", models, cooldowns, "invalid gateway JSON", 200, 200, 200, "valid", true},
		{"no providers", `{"status":"ok","engine":"GoRoute","providers_count":0}`, models, cooldowns, "No providers registered", 200, 200, 200, "valid", true},
		{"models HTTP 401", healthy, models, cooldowns, "HTTP 401", 200, 401, 200, "valid", true},
		{"malformed models", healthy, "not JSON", cooldowns, "invalid gateway JSON", 200, 200, 200, "valid", true},
		{"models missing", healthy, `{"object":"list"}`, cooldowns, "unexpected model-list response", 200, 200, 200, "valid", true},
		{"models empty", healthy, `{"object":"list","data":[]}`, cooldowns, "No models advertised", 200, 200, 200, "valid", true},
		{"cooldown HTTP 503", healthy, models, cooldowns, "HTTP 503", 200, 200, 503, "valid", true},
		{"cooldown missing", healthy, models, `{"status":"ok"}`, "unexpected cooldown response", 200, 200, 200, "valid", true},
		{"active cooldown", healthy, models, `{"status":"ok","count":1}`, "1 model targets temporarily in cooldown", 200, 200, 200, "valid", true},
		{"config missing", healthy, models, cooldowns, "MISSING", 200, 200, 200, "missing", true},
		{"config invalid", healthy, models, cooldowns, "UNREADABLE or INVALID", 200, 200, 200, "invalid", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/health":
					w.WriteHeader(tc.healthStatus)
					_, _ = w.Write([]byte(tc.health))
				case "/v1/models":
					w.WriteHeader(tc.modelStatus)
					_, _ = w.Write([]byte(tc.models))
				case "/api/resilience/model-cooldowns":
					w.WriteHeader(tc.cooldownStatus)
					_, _ = w.Write([]byte(tc.cooldowns))
				default:
					t.Errorf("unexpected diagnostic request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			home := t.TempDir()
			configPath := filepath.Join(home, "config.yaml")
			switch tc.configMode {
			case "valid":
				if err := os.WriteFile(configPath, []byte("providers: []\ncombos: []\n"), 0600); err != nil {
					t.Fatal(err)
				}
			case "invalid":
				if err := os.WriteFile(configPath, []byte("providers: [fixture-invalid"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var out bytes.Buffer
			err := runDoctor(context.Background(), &out, home, configPath, server.URL, server.Client())
			if (err != nil) != tc.fail {
				t.Fatalf("unexpected failure state: %v\n%s", err, out.String())
			}
			if !strings.Contains(out.String(), tc.want) {
				t.Fatalf("missing %q in %s", tc.want, out.String())
			}
			if tc.fail && strings.Contains(out.String(), "Gateway diagnostic checks passed") {
				t.Fatalf("failed check reported success: %s", out.String())
			}
			if strings.Contains(out.String(), "fixture-invalid") {
				t.Fatalf("raw malformed configuration exposed: %s", out.String())
			}
		})
	}
}

func TestDoctorTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer server.Close()
	client := server.Client()
	client.Timeout = 30 * time.Millisecond
	var data any
	if err := doctorJSON(context.Background(), client, server.URL, &data); err == nil {
		t.Fatal("expected timeout to report an error")
	}
}

func TestDoctorRejectsInvalidPort(t *testing.T) {
	cmd := NewDoctorCmd()
	cmd.SetArgs([]string{"--port", "65536"})
	if err := cmd.Execute(); err == nil {
		t.Fatal("invalid port must fail without making a request")
	}
}
