package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ziuus/goroute/pkg/decisions"
)

// POST /v1/decisions forwards one native Decisions request to the openai
// connection's Decisions endpoint: model stripped, bearer key, idempotency key,
// answers passed through.
func TestDecisionsRouteUsesNativeWire(t *testing.T) {
	const upstream = `{"model":"gpt-6-luna","answers":[{"decision":true,"confidence":0.9}],"usage":{"input_tokens":9,"output_tokens":1}}`

	var gotPath, gotAuth, gotMarker, gotIdempotency, gotModel string
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotMarker = r.Header.Get(decisions.DecisionHeader)
		gotIdempotency = r.Header.Get("Idempotency-Key")
		raw, _ := io.ReadAll(r.Body)
		var body map[string]json.RawMessage
		_ = json.Unmarshal(raw, &body)
		_ = json.Unmarshal(body["model"], &gotModel)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(upstream))
	}))
	defer stub.Close()

	ts := newReloadedServer(t, "providers:\n  - id: openai\n    type: openai\n    base_url: "+stub.URL+
		"/v1/chat/completions\n    api_key: sk-openai\n")

	status, body := postJSON(t, ts.URL+"/v1/decisions",
		`{"model":"openai/gpt-6-luna","input":"is it green?","questions":[{"type":"predicate","instructions":"answer yes or no"}]}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d body = %s", status, body)
	}
	if gotPath != "/v1/decisions" {
		t.Errorf("upstream path = %q, want /v1/decisions", gotPath)
	}
	if gotAuth != "Bearer sk-openai" {
		t.Errorf("authorization = %q", gotAuth)
	}
	if gotMarker != "1" {
		t.Errorf("decision marker = %q", gotMarker)
	}
	if len(gotIdempotency) != 36 {
		t.Errorf("idempotency key = %q", gotIdempotency)
	}
	if gotModel != "gpt-6-luna" {
		t.Errorf("upstream model = %q", gotModel)
	}
	if string(body) != upstream {
		t.Errorf("answers must pass through untouched, got %s", body)
	}
}

func TestDecisionsRouteValidation(t *testing.T) {
	ts := newReloadedServer(t, "providers:\n  - id: openai\n    type: openai\n    base_url: http://127.0.0.1:1/v1\n    api_key: sk-openai\n")

	// A System One `state` is not part of the Decisions wire.
	status, body := postJSON(t, ts.URL+"/v1/decisions",
		`{"model":"gpt-6-luna","input":"q","questions":[{"type":"predicate","instructions":"x"}],"state":"pick"}`)
	if status != http.StatusBadRequest || !strings.Contains(body, "state") {
		t.Errorf("state field: status = %d body = %s", status, body)
	}

	// Only gpt-6-luna is a Decisions model.
	status, body = postJSON(t, ts.URL+"/v1/decisions",
		`{"model":"typesafe/jev-1.13","input":"q","questions":[{"type":"predicate","instructions":"x"}]}`)
	if status != http.StatusBadRequest || !strings.Contains(body, "gpt-6-luna") ||
		!strings.Contains(body, "/v1/systemone") {
		t.Errorf("unknown model: status = %d body = %s", status, body)
	}

	// No openai connection means no credentials, exactly as OmniRoute reports it.
	bare := newReloadedServer(t, "providers: []\n")
	status, body = postJSON(t, bare.URL+"/v1/decisions",
		`{"model":"gpt-6-luna","input":"q","questions":[{"type":"predicate","instructions":"x"}]}`)
	if status != http.StatusBadRequest || !strings.Contains(body, "No active credentials for provider: openai") {
		t.Errorf("unconfigured: status = %d body = %s", status, body)
	}

	// An oversized body is refused with 413 before any upstream call.
	oversized := `{"model":"gpt-6-luna","input":"` + strings.Repeat("a", decisions.MaxRequestBytes) +
		`","questions":[{"type":"predicate","instructions":"x"}]}`
	status, body = postJSON(t, ts.URL+"/v1/decisions", oversized)
	if status != http.StatusRequestEntityTooLarge || !strings.Contains(body, "exceeds") {
		t.Errorf("oversized: status = %d body = %.120s", status, body)
	}

	// A base URL that points back at this gateway is refused before any call.
	self := newReloadedServer(t, "server:\n  port: 9999\nproviders:\n  - id: openai\n    type: openai\n    base_url: http://127.0.0.1:9999/v1\n    api_key: sk-openai\n")
	status, body = postJSON(t, self.URL+"/v1/decisions",
		`{"model":"gpt-6-luna","input":"q","questions":[{"type":"predicate","instructions":"x"}]}`)
	if status != http.StatusBadRequest || !strings.Contains(body, "not usable for Decisions") {
		t.Errorf("self gateway: status = %d body = %s", status, body)
	}
}
