package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ziuus/goroute/pkg/systemone"
)

const cfAccountID = "0123456789abcdef0123456789abcdef"

// /v1/systemone runs Cloudflare decisions on Workers AI: Jev posts under
// `input` to /ai/run, Clef posts the plain envelope to its model path, and the
// `{success, result}` envelope is unwrapped for the caller.
func TestSystemOneCloudflareBackend(t *testing.T) {
	t.Setenv(systemone.FlagCloudflareBackend, "1")

	var paths []string
	var auths []string
	var bodies []map[string]json.RawMessage
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		auths = append(auths, r.Header.Get("Authorization"))
		raw, _ := io.ReadAll(r.Body)
		var body map[string]json.RawMessage
		_ = json.Unmarshal(raw, &body)
		bodies = append(bodies, body)
		_, _ = w.Write([]byte(`{"success":true,"result":{"state":"Completed","result":{"model":"typesafe/jev","answers":{"route":{"type":"choice","choice":"a","confidence":0.93}},"usage":{"input_tokens":11,"output_tokens":3}}}}`))
	}))
	defer stub.Close()

	ts := newReloadedServer(t, "providers:\n  - id: cloudflare-ai\n    type: openai\n    base_url: "+stub.URL+
		"/client/v4/accounts\n    api_key: cf-token\n    headers:\n      account_id: "+cfAccountID+"\n")

	status, body := postJSON(t, ts.URL+"/v1/systemone",
		`{"model":"cloudflare-ai/jev","state":"pick","questions":{"route":{"type":"choice","criteria":{"a":"A","b":"B"}}}}`)
	if status != http.StatusOK {
		t.Fatalf("jev status = %d body = %s", status, body)
	}
	if len(paths) != 1 || paths[0] != "/client/v4/accounts/"+cfAccountID+"/ai/run" {
		t.Errorf("jev path = %v", paths)
	}
	if auths[0] != "Bearer cf-token" {
		t.Errorf("authorization = %q", auths[0])
	}
	if string(bodies[0]["model"]) != `"typesafe/jev"` || len(bodies[0]["input"]) == 0 {
		t.Errorf("jev body = %+v", bodies[0])
	}
	if !strings.Contains(body, `"confidence":0.93`) || strings.Contains(body, `"success"`) {
		t.Errorf("unwrapped answer = %s", body)
	}

	status, body = postJSON(t, ts.URL+"/v1/systemone",
		`{"model":"cf/clef","state":"pick","questions":{"route":{"type":"choice","criteria":{"a":"A","b":"B"}}}}`)
	if status != http.StatusOK {
		t.Fatalf("clef status = %d body = %s", status, body)
	}
	if paths[1] != "/client/v4/accounts/"+cfAccountID+"/ai/run/@cf/cloudflare/clef" {
		t.Errorf("clef path = %q", paths[1])
	}
	if string(bodies[1]["model"]) != `"clef"` {
		t.Errorf("clef body = %+v", bodies[1])
	}
}

func TestSystemOneCloudflareFlagOff(t *testing.T) {
	t.Setenv(systemone.FlagCloudflareBackend, "")

	var hits int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&hits, 1)
		_, _ = w.Write([]byte(`{"success":true,"result":{"answers":{"route":{}}}}`))
	}))
	defer stub.Close()

	ts := newReloadedServer(t, "providers:\n  - id: cloudflare-ai\n    type: openai\n    base_url: "+stub.URL+
		"\n    api_key: cf-token\n    headers:\n      account_id: "+cfAccountID+"\n")
	status, body := postJSON(t, ts.URL+"/v1/systemone",
		`{"model":"cloudflare-ai/jev","state":"pick","questions":{"route":{"type":"choice","criteria":{"a":"A","b":"B"}}}}`)
	if status != http.StatusBadRequest || !strings.Contains(body, systemone.FlagCloudflareBackend) {
		t.Fatalf("flag-off status = %d body = %s", status, body)
	}
	if atomic.LoadInt32(&hits) != 0 {
		t.Error("a disabled backend must not reach the upstream")
	}
}

// /v1/systemone runs a configured local Ollama: the connection's chat base is
// normalized to /v1/systemone, no key is sent, and Ollama's narrower contract
// is enforced before the upstream call.
func TestSystemOneOllamaBackend(t *testing.T) {
	t.Setenv(systemone.FlagOllamaLocalBackend, "1")

	var gotPath, gotAuth, gotModel string
	var gotBody map[string]json.RawMessage
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		_ = json.Unmarshal(gotBody["model"], &gotModel)
		_, _ = w.Write([]byte(`{"model":"llama3.2:latest","answers":{"route":{"type":"choice","choice":"b","confidence":0.6}},"usage":{"input_tokens":3,"output_tokens":1}}`))
	}))
	defer stub.Close()

	ts := newReloadedServer(t, "providers:\n  - id: ollama-local\n    type: openai\n    base_url: "+stub.URL+"/api/chat\n")

	status, body := postJSON(t, ts.URL+"/v1/systemone",
		`{"model":"ollama-local/llama3.2:latest","state":"pick","questions":{"route":{"type":"choice","criteria":{"a":"A","b":"B"}}},"keep_alive":"5m"}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d body = %s", status, body)
	}
	if gotPath != "/v1/systemone" {
		t.Errorf("path = %q, want the normalized /v1/systemone", gotPath)
	}
	if gotAuth != "" {
		t.Errorf("a keyless Ollama must send no Authorization header, got %q", gotAuth)
	}
	if gotModel != "llama3.2:latest" {
		t.Errorf("upstream model = %q", gotModel)
	}
	if string(gotBody["keep_alive"]) != `"5m"` {
		t.Errorf("keep_alive = %s", gotBody["keep_alive"])
	}
	if !strings.Contains(body, `"confidence":0.6`) {
		t.Errorf("answers must pass through, got %s", body)
	}

	status, body = postJSON(t, ts.URL+"/v1/systemone",
		`{"model":"ollama-local/llama3.2:latest","state":"pick","questions":{"route":{"type":"choice","criteria":{"a":"A","b":"B"}}},"temperature":0.2}`)
	if status != http.StatusBadRequest || !strings.Contains(body, "does not support temperature") {
		t.Errorf("sampling field status = %d body = %s", status, body)
	}
}

func TestSystemOneOllamaFlagOff(t *testing.T) {
	t.Setenv(systemone.FlagOllamaLocalBackend, "")

	ts := newReloadedServer(t, "providers:\n  - id: ollama-local\n    type: openai\n    base_url: http://127.0.0.1:1/v1\n")
	status, body := postJSON(t, ts.URL+"/v1/systemone",
		`{"model":"ollama-local/llama3.2:latest","state":"pick","questions":{"route":{"type":"choice","criteria":{"a":"A","b":"B"}}}}`)
	if status != http.StatusBadRequest || !strings.Contains(body, systemone.FlagOllamaLocalBackend) {
		t.Fatalf("flag-off status = %d body = %s", status, body)
	}
}

// GET /v1/systemone/models advertises decisions models: TypeSafe always, the
// Workers AI ids when its flag is on, and the models a configured local Ollama
// has installed.
func TestSystemOneListsFlaggedBackends(t *testing.T) {
	t.Setenv(systemone.FlagCloudflareBackend, "1")
	t.Setenv(systemone.FlagOllamaLocalBackend, "1")

	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/tags" {
			t.Errorf("tags path = %q", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"models":[{"name":"llama3.2:latest"},{"name":"qwen3:8b"}]}`))
	}))
	defer stub.Close()

	ts := newReloadedServer(t, "providers:\n  - id: ollama-local\n    type: openai\n    base_url: "+stub.URL+"/v1\n"+
		"  - id: openai\n    type: openai\n    base_url: http://127.0.0.1:1/v1\n    api_key: sk-openai\n"+
		"  - id: subq\n    type: systemone\n    base_url: https://api.subq.ai/v1/systemone\n    api_key: sq-key\n")

	for _, path := range []string{"/v1/systemone", "/v1/systemone/models", "/api/v1/systemone"} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s status = %d body = %s", path, resp.StatusCode, raw)
		}
		var list struct {
			Object string `json:"object"`
			Data   []struct {
				ID        string `json:"id"`
				Type      string `json:"type"`
				APIFormat string `json:"api_format"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &list); err != nil {
			t.Fatalf("%s body %s: %v", path, raw, err)
		}
		ids := map[string]string{}
		for _, row := range list.Data {
			ids[row.ID] = row.APIFormat
			if row.Type != "decisions" {
				t.Errorf("%s row %+v is not a decisions row", path, row)
			}
		}
		for _, want := range []string{"typesafe/jev-latest", "subq/subq-snap-preview", "cloudflare-ai/jev", "cloudflare-ai/clef", "cloudflare-ai/clef-flash", "ollama-local/llama3.2:latest", "ollama-local/qwen3:8b", "openai/gpt-6-luna"} {
			if _, ok := ids[want]; !ok {
				t.Errorf("%s is missing decisions model %q (got %v)", path, want, ids)
			}
		}
		if ids["cloudflare-ai/jev"] != "systemone" {
			t.Errorf("%s api_format = %q", path, ids["cloudflare-ai/jev"])
		}
		if ids["openai/gpt-6-luna"] != "decisions" {
			t.Errorf("%s native decisions api_format = %q", path, ids["openai/gpt-6-luna"])
		}
		if ids["subq/subq-snap-preview"] != "systemone" {
			t.Errorf("%s subq api_format = %q", path, ids["subq/subq-snap-preview"])
		}
	}
}

// SubQ has no connection by default, so its decisions model must not be
// advertised until the operator adds one.
func TestSystemOneSubQListedOnlyWhenConfigured(t *testing.T) {
	ts := newReloadedServer(t, "providers: []\n")
	resp, err := http.Get(ts.URL + "/v1/systemone/models")
	if err != nil {
		t.Fatalf("models: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.StatusCode, raw)
	}
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("body %s: %v", raw, err)
	}
	for _, row := range list.Data {
		if strings.HasPrefix(row.ID, "subq/") {
			t.Errorf("subq listed without a connection: %s", raw)
		}
	}
}
