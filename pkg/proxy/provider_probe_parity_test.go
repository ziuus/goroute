package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ziuus/goroute/pkg/config"
)

func TestProviderProbeParityQuotaEndpointAndHeaders(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"usage": map[string]any{"used": 7, "limit": 10},
			"reset": "2026-02-02T00:00:00Z",
		})
	}))
	defer ts.Close()

	s := &Server{}
	provider := config.ProviderConfig{
		QuotaEndpoint: map[string]any{
			"url":    ts.URL,
			"used":   "$.usage.used",
			"total":  "$.usage.limit",
			"resetAt": "$.reset",
		},
	}
	windows, source, err := s.probeQuotaEndpoint(provider, provider.QuotaEndpoint, "")
	if err != nil {
		t.Fatal(err)
	}
	if source != "quota_endpoint" || windows["5h"].Used != 0.7 {
		t.Fatalf("endpoint probe = %s %+v", source, windows["5h"])
	}

	// Header saturation works for both map and http.Header inputs.
	StoreRateLimitHeaders("probe-conn", "openai", map[string]string{
		"X-Ratelimit-Limit": "100", "X-Ratelimit-Remaining": "10",
	})
	reading, ok := HeaderSaturation("probe-conn", "openai")
	if !ok || reading.Used != 0.9 {
		t.Fatalf("header saturation = %+v %v", reading, ok)
	}
	hdr := http.Header{}
	hdr.Set("X-Ratelimit-Limit", "50")
	hdr.Set("X-Ratelimit-Remaining", "25")
	StoreRateLimitHeaders("probe-conn-2", "openai", hdr)
	reading2, ok := HeaderSaturation("probe-conn-2", "openai")
	if !ok || reading2.Used != 0.5 {
		t.Fatalf("http.Header saturation = %+v %v", reading2, ok)
	}

	// Missing credentials / no endpoint fail open.
	if _, _, err := s.probeProviderUsage("missing", "openai"); err == nil {
		t.Fatal("expected fail-open error without credentials")
	}
}
