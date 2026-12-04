package decisions

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func validBody(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	var body map[string]json.RawMessage
	raw := `{"model":"openai/gpt-6-luna","input":"Is the build green?","questions":[` +
		`{"type":"predicate","instructions":"Answer yes or no"},` +
		`{"type":"choice","name":"pick","instructions":[{"text":"Choose one"}],"choices":[{"value":"a"},{"value":"b"}]},` +
		`{"type":"score","name":"rate","instructions":"Rate it","levels":[{"label":"low"},{"label":"high"}]}],` +
		`"prompt_cache_key":"cache-1","safety_identifier":"user-1"}`
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	return body
}

func TestResolveModel(t *testing.T) {
	for _, id := range []string{"openai/gpt-6-luna", "gpt-6-luna", "  gpt-6-luna "} {
		target, err := ResolveModel(id)
		if err != nil {
			t.Fatalf("ResolveModel(%q): %v", id, err)
		}
		if target.Qualified != "openai/gpt-6-luna" || target.Upstream != "gpt-6-luna" {
			t.Errorf("ResolveModel(%q) = %+v", id, target)
		}
	}
	_, err := ResolveModel("typesafe/jev-1.13")
	var bad *RequestError
	if !errors.As(err, &bad) || bad.Status != http.StatusBadRequest {
		t.Fatalf("a System One model must be refused: %v", err)
	}
	if !strings.Contains(bad.Message, "gpt-6-luna") || !strings.Contains(bad.Message, "/v1/systemone") {
		t.Errorf("message = %q", bad.Message)
	}
}

func TestEndpoint(t *testing.T) {
	cases := []struct {
		base    string
		want    string
		wantErr bool
	}{
		{"", "https://api.openai.com/v1/decisions", false},
		{"https://api.openai.com/v1", "https://api.openai.com/v1/decisions", false},
		{"https://api.openai.com/v1/chat/completions", "https://api.openai.com/v1/decisions", false},
		{"https://api.openai.com/v1/responses", "https://api.openai.com/v1/decisions", false},
		{"https://proxy.example", "https://proxy.example/v1/decisions", false},
		{"https://proxy.example/openai/v1/", "https://proxy.example/openai/v1/decisions", false},
		{"https://user:pass@proxy.example/v1", "", true},
		{"https://proxy.example/v1?x=1", "", true},
		{"https://proxy.example/v1#frag", "", true},
		{"ftp://proxy.example/v1", "", true},
	}
	for _, tc := range cases {
		got, err := Endpoint(tc.base)
		if tc.wantErr {
			if err == nil {
				t.Errorf("Endpoint(%q) should fail", tc.base)
			}
			continue
		}
		if err != nil {
			t.Errorf("Endpoint(%q): %v", tc.base, err)
			continue
		}
		if got != tc.want {
			t.Errorf("Endpoint(%q) = %q, want %q", tc.base, got, tc.want)
		}
	}
}

func TestIsSelfGateway(t *testing.T) {
	cases := []struct {
		base string
		port int
		want bool
	}{
		{"http://127.0.0.1:8128/v1", 8128, true},
		{"http://localhost:8128", 8128, true},
		{"http://[::1]:8128/v1", 8128, true},
		{"http://127.0.0.1:9000/v1", 8128, false},
		{"https://api.openai.com/v1", 8128, false},
		{"http://127.0.0.1/v1", 80, true},
	}
	for _, tc := range cases {
		if got := IsSelfGateway(tc.base, tc.port); got != tc.want {
			t.Errorf("IsSelfGateway(%q, %d) = %v, want %v", tc.base, tc.port, got, tc.want)
		}
	}
}

func TestValidateRejects(t *testing.T) {
	cases := []struct {
		name  string
		patch func(map[string]json.RawMessage)
		want  string
	}{
		{"system one state", func(b map[string]json.RawMessage) {
			b["state"] = json.RawMessage(`"x"`)
		}, "state"},
		{"unknown field", func(b map[string]json.RawMessage) {
			b["tools"] = json.RawMessage(`[]`)
		}, "tools"},
		{"missing input", func(b map[string]json.RawMessage) {
			delete(b, "input")
		}, "input"},
		{"empty questions", func(b map[string]json.RawMessage) {
			b["questions"] = json.RawMessage(`[]`)
		}, "1–400"},
		{"one choice", func(b map[string]json.RawMessage) {
			b["questions"] = json.RawMessage(`[{"type":"choice","instructions":"x","choices":[{"value":"a"}]}]`)
		}, "2–255"},
		{"too many levels", func(b map[string]json.RawMessage) {
			b["questions"] = json.RawMessage(`[{"type":"score","instructions":"x","levels":[` +
				`{"label":"a"},{"label":"b"},{"label":"c"},{"label":"d"},{"label":"e"},` +
				`{"label":"f"},{"label":"g"},{"label":"h"},{"label":"i"},{"label":"j"},{"label":"k"}]}]`)
		}, "2–10"},
		{"duplicate names", func(b map[string]json.RawMessage) {
			b["questions"] = json.RawMessage(`[{"type":"predicate","name":"q","instructions":"x"},` +
				`{"type":"predicate","name":"q","instructions":"y"}]`)
		}, "unique"},
		{"unknown question type", func(b map[string]json.RawMessage) {
			b["questions"] = json.RawMessage(`[{"type":"noul","instructions":"x"}]`)
		}, "predicate, choice or score"},
	}
	for _, tc := range cases {
		body := validBody(t)
		tc.patch(body)
		err := Validate(body)
		if err == nil {
			t.Errorf("%s: should be refused", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error = %q, want it to mention %q", tc.name, err, tc.want)
		}
	}
	if err := Validate(validBody(t)); err != nil {
		t.Fatalf("valid body refused: %v", err)
	}
}

// The Decisions wire is POST <endpoint> with a bearer key, an idempotency key
// and the decision marker header; the upstream envelope passes through.
func TestDecideWire(t *testing.T) {
	const upstream = `{"model":"gpt-6-luna","answers":[{"decision":true}],"usage":{"input_tokens":12,"output_tokens":2}}`

	var gotPath, gotAuth, gotIdempotency, gotMarker, gotContentType, gotModel string
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotIdempotency = r.Header.Get("Idempotency-Key")
		gotMarker = r.Header.Get(DecisionHeader)
		gotContentType = r.Header.Get("Content-Type")
		raw, _ := io.ReadAll(r.Body)
		var body map[string]json.RawMessage
		_ = json.Unmarshal(raw, &body)
		_ = json.Unmarshal(body["model"], &gotModel)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(upstream))
	}))
	defer stub.Close()

	body := validBody(t)
	out, err := Decide(context.Background(), Spec{
		ProviderID: "openai",
		URL:        stub.URL + "/v1/decisions",
		Credential: "sk-test",
	}, body, Target{Qualified: "openai/gpt-6-luna", Upstream: "gpt-6-luna"})
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	if gotPath != "/v1/decisions" {
		t.Errorf("path = %q", gotPath)
	}
	if gotAuth != "Bearer sk-test" {
		t.Errorf("authorization = %q", gotAuth)
	}
	if len(gotIdempotency) != 36 || strings.Count(gotIdempotency, "-") != 4 {
		t.Errorf("idempotency key = %q", gotIdempotency)
	}
	if gotMarker != "1" {
		t.Errorf("decision marker = %q", gotMarker)
	}
	if gotContentType != "application/json" {
		t.Errorf("content type = %q", gotContentType)
	}
	if gotModel != "gpt-6-luna" {
		t.Errorf("upstream model = %q, want the prefix-stripped id", gotModel)
	}
	if string(out) != upstream {
		t.Errorf("answers must pass through untouched, got %s", out)
	}
}

func TestDecideErrorMapping(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    string
		want    int
		message string
	}{
		{"client error", http.StatusBadRequest, `{"error":{"message":"bad"}}`, http.StatusBadRequest, "Decisions upstream returned HTTP 400"},
		{"server error", http.StatusInternalServerError, `{}`, http.StatusBadGateway, "Decisions upstream returned HTTP 500"},
		{"no answers", http.StatusOK, `{"model":"gpt-6-luna"}`, http.StatusBadGateway, "no answers array"},
		{"answers not an array", http.StatusOK, `{"answers":{"a":1}}`, http.StatusBadGateway, "no answers array"},
		{"not json", http.StatusOK, `<html>`, http.StatusBadGateway, "was not bounded JSON"},
	}
	for _, tc := range cases {
		stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		}))
		_, err := Decide(context.Background(), Spec{ProviderID: "openai", URL: stub.URL, Credential: "k"},
			validBody(t), Target{Qualified: "openai/gpt-6-luna", Upstream: "gpt-6-luna"})
		stub.Close()
		var upstream *UpstreamError
		if !errors.As(err, &upstream) {
			t.Errorf("%s: want a typed upstream error, got %v", tc.name, err)
			continue
		}
		if upstream.StatusCode != tc.want || !strings.Contains(upstream.Message, tc.message) {
			t.Errorf("%s: got %d %q, want %d containing %q", tc.name, upstream.StatusCode, upstream.Message, tc.want, tc.message)
		}
	}
}

func TestDecideTimeoutAndRedirectRefusal(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(250 * time.Millisecond)
		_, _ = w.Write([]byte(`{"answers":[]}`))
	}))
	defer slow.Close()
	_, err := Decide(context.Background(), Spec{
		ProviderID: "openai", URL: slow.URL, Credential: "k", Timeout: 50 * time.Millisecond,
	}, validBody(t), Target{Qualified: "openai/gpt-6-luna", Upstream: "gpt-6-luna"})
	var upstream *UpstreamError
	if !errors.As(err, &upstream) || upstream.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("timeout = %v", err)
	}

	var redirected int
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirected++
		_, _ = w.Write([]byte(`{"answers":[]}`))
	}))
	defer destination.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL, http.StatusFound)
	}))
	defer redirector.Close()
	_, err = Decide(context.Background(), Spec{ProviderID: "openai", URL: redirector.URL, Credential: "k"},
		validBody(t), Target{Qualified: "openai/gpt-6-luna", Upstream: "gpt-6-luna"})
	if !errors.As(err, &upstream) {
		t.Fatalf("redirect should fail: %v", err)
	}
	if redirected != 0 {
		t.Error("a redirected decision call must not reach the destination")
	}
}
