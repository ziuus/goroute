package systemone

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const testAccountID = "0123456789abcdef0123456789abcdef"

func decodeBody(t *testing.T, r *http.Request) map[string]json.RawMessage {
	t.Helper()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Errorf("read body: %v", err)
		return nil
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Errorf("body %s: %v", raw, err)
		return nil
	}
	return body
}

// Workers AI has two request shapes: Jev posts the native body under `input`
// to /ai/run, while Clef posts the plain envelope to @cf/cloudflare/<model>.
func TestCloudflareRequestShapes(t *testing.T) {
	jev, payload, err := CloudflareRequest("https://cf.example/client/v4/accounts", testAccountID,
		Request{Model: "typesafe/jev", State: json.RawMessage(`"state"`), Questions: json.RawMessage(`{"route":{}}`)})
	if err != nil {
		t.Fatalf("jev: %v", err)
	}
	if jev != "https://cf.example/client/v4/accounts/"+testAccountID+"/ai/run" {
		t.Errorf("jev url = %q", jev)
	}
	var jevBody struct {
		Model string `json:"model"`
		Input struct {
			State     json.RawMessage `json:"state"`
			Questions json.RawMessage `json:"questions"`
		} `json:"input"`
	}
	if err := json.Unmarshal(payload, &jevBody); err != nil {
		t.Fatalf("jev body %s: %v", payload, err)
	}
	if jevBody.Model != "typesafe/jev" || string(jevBody.Input.State) != `"state"` ||
		!strings.Contains(string(jevBody.Input.Questions), `"route"`) {
		t.Errorf("jev body = %s", payload)
	}

	clef, payload, err := CloudflareRequest("https://cf.example/client/v4/accounts", testAccountID,
		Request{Model: "clef", State: json.RawMessage(`"state"`), Questions: json.RawMessage(`{"route":{}}`)})
	if err != nil {
		t.Fatalf("clef: %v", err)
	}
	if clef != "https://cf.example/client/v4/accounts/"+testAccountID+"/ai/run/@cf/cloudflare/clef" {
		t.Errorf("clef url = %q", clef)
	}
	var clefBody map[string]json.RawMessage
	if err := json.Unmarshal(payload, &clefBody); err != nil {
		t.Fatalf("clef body %s: %v", payload, err)
	}
	if string(clefBody["model"]) != `"clef"` || string(clefBody["state"]) != `"state"` {
		t.Errorf("clef body = %s", payload)
	}

	if _, _, err := CloudflareRequest("", "not-an-account", Request{Model: "clef"}); err == nil {
		t.Error("an invalid account id must be refused before any request")
	} else {
		var bad *RequestError
		if !errors.As(err, &bad) || !strings.Contains(bad.Message, "Account ID") {
			t.Errorf("account id error = %v", err)
		}
	}
}

// The Cloudflare envelope is unwrapped to the native {model, answers, usage}
// body so every backend answers the same shape.
func TestDecideUnwrapsCloudflareEnvelope(t *testing.T) {
	var gotPath, gotAuth string
	var gotBody map[string]json.RawMessage
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotBody = decodeBody(t, r)
		_, _ = w.Write([]byte(`{"success":true,"result":{"state":"Completed","result":{"model":"typesafe/jev","answers":{"route":{"type":"choice","choice":"a","confidence":0.8}},"usage":{"input_tokens":7,"output_tokens":2}}}}`))
	}))
	defer stub.Close()

	body, err := Decide(context.Background(), Spec{
		ProviderID: "cloudflare-ai",
		Backend:    BackendCloudflare,
		URL:        stub.URL,
		AccountID:  testAccountID,
		Credential: "cf-token",
		AuthHeader: "bearer",
	}, Request{Model: "typesafe/jev", State: json.RawMessage(`"s"`), Questions: json.RawMessage(`{"route":{}}`)})
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	if gotPath != "/"+testAccountID+"/ai/run" {
		t.Errorf("path = %q", gotPath)
	}
	if gotAuth != "Bearer cf-token" {
		t.Errorf("authorization = %q", gotAuth)
	}
	if string(gotBody["model"]) != `"typesafe/jev"` || len(gotBody["input"]) == 0 {
		t.Errorf("body = %+v", gotBody)
	}
	var native map[string]json.RawMessage
	if err := json.Unmarshal(body, &native); err != nil {
		t.Fatalf("result %s: %v", body, err)
	}
	if len(native["answers"]) == 0 || len(native["usage"]) == 0 {
		t.Errorf("unwrapped body = %s", body)
	}
	if string(native["state"]) != "" {
		t.Errorf("the envelope must not leak into the answer: %s", body)
	}
}

func TestDecideCloudflareFailures(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"success":false,"errors":[{"code":3040,"message":"neurons exhausted"}]}`))
	}))
	defer stub.Close()
	_, err := Decide(context.Background(), Spec{
		Backend: BackendCloudflare, URL: stub.URL, AccountID: testAccountID, Credential: "k",
	}, Request{Model: "typesafe/jev", State: json.RawMessage(`"s"`), Questions: json.RawMessage(`{"route":{}}`)})
	var upstream *UpstreamError
	if !errors.As(err, &upstream) || upstream.StatusCode != http.StatusBadGateway || upstream.Message != "neurons exhausted" {
		t.Fatalf("envelope failure = %v", err)
	}

	denied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"success":false,"errors":[{"code":10000,"message":"Authentication error"}]}`))
	}))
	defer denied.Close()
	_, err = Decide(context.Background(), Spec{
		Backend: BackendCloudflare, URL: denied.URL, AccountID: testAccountID, Credential: "k",
	}, Request{Model: "typesafe/jev", State: json.RawMessage(`"s"`), Questions: json.RawMessage(`{"route":{}}`)})
	if !errors.As(err, &upstream) || upstream.StatusCode != http.StatusForbidden || upstream.Message != "Authentication error" {
		t.Fatalf("http failure = %v", err)
	}
}

func TestOllamaURL(t *testing.T) {
	cases := []struct {
		base    string
		want    string
		wantErr bool
	}{
		{"", "http://localhost:11434/v1/systemone", false},
		{"http://localhost:11434/v1", "http://localhost:11434/v1/systemone", false},
		{"http://localhost:11434/v1/chat/completions", "http://localhost:11434/v1/systemone", false},
		{"http://localhost:11434/api/chat", "http://localhost:11434/v1/systemone", false},
		{"http://gpu-box:11434", "http://gpu-box:11434/v1/systemone", false},
		{"http://localhost:11434/v1/systemone", "http://localhost:11434/v1/systemone", false},
		{"https://ollama.com/v1", "", true},
		{"https://api.ollama.com", "", true},
		{"http://169.254.169.254/v1", "", true},
		{"ftp://localhost/v1", "", true},
		{"http://user:pass@localhost:11434/v1", "", true},
	}
	for _, tc := range cases {
		got, err := OllamaURL(tc.base)
		if tc.wantErr {
			if err == nil {
				t.Errorf("OllamaURL(%q) should fail", tc.base)
			}
			continue
		}
		if err != nil {
			t.Errorf("OllamaURL(%q): %v", tc.base, err)
			continue
		}
		if got != tc.want {
			t.Errorf("OllamaURL(%q) = %q, want %q", tc.base, got, tc.want)
		}
	}
}

// A local Ollama answers the same `{model, answers, usage}` shape and needs no
// key; images and keep_alive are forwarded verbatim.
func TestDecideOllamaWire(t *testing.T) {
	var gotPath, gotAuth string
	var gotBody map[string]json.RawMessage
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotBody = decodeBody(t, r)
		_, _ = w.Write([]byte(`{"model":"llama3.2:latest","answers":{"route":{"type":"choice","choice":"b","confidence":0.7}},"usage":{"input_tokens":4,"output_tokens":1}}`))
	}))
	defer stub.Close()

	body, err := Decide(context.Background(), Spec{
		ProviderID: "ollama-local",
		Backend:    BackendOllamaLocal,
		URL:        stub.URL + "/api/chat",
	}, Request{
		Model:     "llama3.2:latest",
		State:     json.RawMessage(`"pick"`),
		Questions: json.RawMessage(`{"route":{"type":"choice","criteria":{"a":"A","b":"B"}}}`),
		Images:    json.RawMessage(`["AAAA"]`),
		KeepAlive: json.RawMessage(`"5m"`),
	})
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	if gotPath != "/v1/systemone" {
		t.Errorf("path = %q, want the normalized /v1/systemone", gotPath)
	}
	if gotAuth != "" {
		t.Errorf("a keyless Ollama must send no Authorization header, got %q", gotAuth)
	}
	if string(gotBody["model"]) != `"llama3.2:latest"` || string(gotBody["keep_alive"]) != `"5m"` {
		t.Errorf("body = %+v", gotBody)
	}
	if string(gotBody["images"]) != `["AAAA"]` {
		t.Errorf("images = %s", gotBody["images"])
	}
	if !strings.Contains(string(body), `"answers"`) {
		t.Errorf("answers must pass through, got %s", body)
	}
}

func TestOllamaValidation(t *testing.T) {
	cases := []struct {
		name    string
		request Request
		status  int
		want    string
	}{
		{
			name: "too few candidates",
			request: Request{Model: "m", State: json.RawMessage(`"s"`),
				Questions: json.RawMessage(`{"route":{"type":"choice","criteria":{"a":"A"}}}`)},
			status: http.StatusBadRequest,
			want:   "2–26 candidates",
		},
		{
			name: "too many candidates",
			request: Request{Model: "m", State: json.RawMessage(`"s"`),
				Questions: json.RawMessage(`{"route":{"type":"score","criteria":[` + strings.Repeat(`"c",`, 26) + `"c"]}}`)},
			status: http.StatusBadRequest,
			want:   "2–26 candidates",
		},
		{
			name: "chat sampling field",
			request: Request{Model: "m", State: json.RawMessage(`"s"`),
				Questions:         json.RawMessage(`{"route":{"type":"choice","criteria":{"a":"A","b":"B"}}}`),
				UnsupportedFields: []string{"temperature"}},
			status: http.StatusBadRequest,
			want:   "does not support temperature",
		},
		{
			name: "bad keep_alive",
			request: Request{Model: "m", State: json.RawMessage(`"s"`),
				Questions: json.RawMessage(`{"route":{"type":"choice","criteria":{"a":"A","b":"B"}}}`),
				KeepAlive: json.RawMessage(`true`)},
			status: http.StatusBadRequest,
			want:   "keep_alive",
		},
		{
			name: "image url",
			request: Request{Model: "m", State: json.RawMessage(`"s"`),
				Questions: json.RawMessage(`{"route":{"type":"choice","criteria":{"a":"A","b":"B"}}}`),
				Images:    json.RawMessage(`["https://example.com/a.png"]`)},
			status: http.StatusBadRequest,
			want:   "raw base64",
		},
		{
			name: "oversized body",
			request: Request{Model: "m",
				State:     json.RawMessage(`"` + strings.Repeat("s", 70000) + `"`),
				Questions: json.RawMessage(`{"route":{"type":"choice","criteria":{"a":"A","b":"B"}}}`)},
			status: http.StatusRequestEntityTooLarge,
			want:   "64 KiB",
		},
	}
	for _, tc := range cases {
		_, err := Decide(context.Background(), Spec{Backend: BackendOllamaLocal, URL: "http://127.0.0.1:1"}, tc.request)
		var bad *RequestError
		if !errors.As(err, &bad) {
			t.Errorf("%s: want a request error, got %v", tc.name, err)
			continue
		}
		if bad.Status != tc.status || !strings.Contains(bad.Message, tc.want) {
			t.Errorf("%s: got %d %q, want %d containing %q", tc.name, bad.Status, bad.Message, tc.status, tc.want)
		}
	}
}

func TestBackendFlags(t *testing.T) {
	t.Setenv(FlagCloudflareBackend, "")
	t.Setenv(FlagOllamaLocalBackend, "")
	if BackendEnabled(BackendCloudflare) || BackendEnabled(BackendOllamaLocal) {
		t.Fatal("default-off backends must start disabled")
	}
	for _, value := range []string{"1", "true", "TRUE", "yes", "on"} {
		t.Setenv(FlagCloudflareBackend, value)
		if !BackendEnabled(BackendCloudflare) {
			t.Errorf("flag value %q should enable Cloudflare", value)
		}
	}
	for _, value := range []string{"0", "false", "off", ""} {
		t.Setenv(FlagOllamaLocalBackend, value)
		if BackendEnabled(BackendOllamaLocal) {
			t.Errorf("flag value %q should keep Ollama disabled", value)
		}
	}
	if !BackendEnabled(BackendTypeSafe) || !BackendEnabled(BackendOpenRouter) {
		t.Error("typesafe and openrouter are always available")
	}
	if FlagForBackend(BackendCloudflare) != FlagCloudflareBackend ||
		FlagForBackend(BackendOllamaLocal) != FlagOllamaLocalBackend ||
		FlagForBackend(BackendTypeSafe) != "" {
		t.Error("FlagForBackend must name the enabling flag")
	}
}

func TestResolveModelBackends(t *testing.T) {
	cases := []struct {
		model   string
		backend Backend
		want    string
		wantErr bool
	}{
		{"subq/subq-snap-preview", BackendSubQ, "subq-snap-preview", false},
		{"subq/other-model", "", "", true},
		{"cloudflare-ai/jev", BackendCloudflare, "typesafe/jev", false},
		{"cf/clef", BackendCloudflare, "clef", false},
		{"cloudflare-ai/clef-flash", BackendCloudflare, "clef-flash", false},
		{"cloudflare-ai/gpt-4o", "", "", true},
		{"ollama-local/llama3.2:latest", BackendOllamaLocal, "llama3.2:latest", false},
		{"ollama-local/", "", "", true},
	}
	for _, tc := range cases {
		target, err := ResolveModel(tc.model)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ResolveModel(%q) should fail", tc.model)
			}
			continue
		}
		if err != nil {
			t.Errorf("ResolveModel(%q): %v", tc.model, err)
			continue
		}
		if target.Backend != tc.backend || target.Model != tc.want || target.ProviderID == "" {
			t.Errorf("ResolveModel(%q) = %+v, want %s/%s", tc.model, target, tc.backend, tc.want)
		}
	}
}

// SubQ is a decisions-only provider: its single model posts to SubQ's own
// /v1/systemone, never to a chat base the connection happens to carry.
func TestSubQTarget(t *testing.T) {
	target, err := ResolveModel("subq/" + SubQDefaultModel)
	if err != nil {
		t.Fatalf("ResolveModel: %v", err)
	}
	if target.Backend != BackendSubQ || target.ProviderID != "subq" || target.Model != SubQDefaultModel {
		t.Errorf("target = %+v", target)
	}
	if target.URL != "https://api.subq.ai/v1/systemone" {
		t.Errorf("url = %q", target.URL)
	}
	if !BackendEnabled(BackendSubQ) || FlagForBackend(BackendSubQ) != "" {
		t.Error("subq is not flag-gated in OmniRoute")
	}
	for _, base := range []string{"", "https://api.subq.ai/v1/systemone", "https://elsewhere.example/v1"} {
		if got := Endpoint(BackendSubQ, base); got != "https://api.subq.ai/v1/systemone" {
			t.Errorf("Endpoint(subq, %q) = %q", base, got)
		}
	}
}

// A configured System One node is reached at its own /v1/systemone, and its
// prefix/model id is split without accepting a client-supplied URL.
func TestCustomEndpointAndSplit(t *testing.T) {
	endpoints := []struct {
		base    string
		want    string
		wantErr bool
	}{
		{"https://node.example", "https://node.example/v1/systemone", false},
		{"https://node.example/v1", "https://node.example/v1/systemone", false},
		{"https://node.example/v1/systemone", "https://node.example/v1/systemone", false},
		{"https://node.example/systemone", "https://node.example/systemone", false},
		{"https://node.example/v1?x=1", "", true},
		{"https://user:pass@node.example/v1", "", true},
		{"http://169.254.169.254/v1", "", true},
		{"", "", true},
	}
	for _, tc := range endpoints {
		got, err := CustomEndpoint(tc.base)
		if tc.wantErr {
			if err == nil {
				t.Errorf("CustomEndpoint(%q) should fail", tc.base)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("CustomEndpoint(%q) = %q, %v; want %q", tc.base, got, err, tc.want)
		}
	}

	cases := []struct {
		model        string
		wantPrefix   string
		wantUpstream string
		wantOK       bool
	}{
		{"acme/llama3.2", "acme", "llama3.2", true},
		{"acme/vendor/model", "acme", "vendor/model", true},
		{"typesafe/jev-1.13", "", "", false},
		{"ollama-local/llama3", "", "", false},
		{"openai/gpt-6-luna", "", "", false},
		{"acme/", "", "", false},
		{"no-slash", "", "", false},
	}
	for _, tc := range cases {
		prefix, upstream, ok := SplitCustomModel(tc.model)
		if ok != tc.wantOK || prefix != tc.wantPrefix || upstream != tc.wantUpstream {
			t.Errorf("SplitCustomModel(%q) = %q, %q, %v", tc.model, prefix, upstream, ok)
		}
	}
}

func TestListOllamaModels(t *testing.T) {
	var gotPath string
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = w.Write([]byte(`{"models":[{"name":"llama3.2:latest"},{"model":"qwen3:8b"}]}`))
	}))
	defer stub.Close()

	names, err := ListOllamaModels(context.Background(), stub.URL+"/v1")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if gotPath != "/api/tags" {
		t.Errorf("path = %q, want /api/tags", gotPath)
	}
	if len(names) != 2 || names[0] != "llama3.2:latest" || names[1] != "qwen3:8b" {
		t.Errorf("names = %v", names)
	}
}
