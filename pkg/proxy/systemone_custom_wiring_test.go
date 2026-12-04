package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// A configured `systemone-compatible` node serves `<prefix>/<model>` through
// /v1/systemone: the destination comes from the node, the key from its
// connection, the upstream model from the request.
func TestSystemOneCustomNodeWire(t *testing.T) {
	var gotPath, gotAuth, gotModel string
	var hits int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		var body map[string]json.RawMessage
		_ = json.Unmarshal(raw, &body)
		_ = json.Unmarshal(body["model"], &gotModel)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"llama3.2","answers":{"route":{"type":"choice","choice":"a","confidence":0.7}},"usage":{"input_tokens":5,"output_tokens":1}}`))
	}))
	defer stub.Close()

	ts := newReloadedServer(t, "providers:\n  - id: node-1\n    type: systemone-compatible\n"+
		"    base_url: "+stub.URL+"\n    api_key: node-key\n"+
		"    headers:\n      prefix: acme\n")

	status, body := postJSON(t, ts.URL+"/v1/systemone",
		`{"model":"acme/llama3.2","state":"pick","questions":{"route":{"type":"choice","criteria":{"a":"A","b":"B"}}}}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d body = %s", status, body)
	}
	if gotPath != "/v1/systemone" {
		t.Errorf("path = %q, want the node's normalized /v1/systemone", gotPath)
	}
	if gotAuth != "Bearer node-key" {
		t.Errorf("authorization = %q", gotAuth)
	}
	if gotModel != "llama3.2" {
		t.Errorf("upstream model = %q, want the prefix-stripped id", gotModel)
	}
	if !strings.Contains(body, `"confidence":0.7`) {
		t.Errorf("answers must pass through, got %s", body)
	}

	// A decisions node is not a chat provider: chat must never dispatch to it.
	chatStatus, chatBody := postJSON(t, ts.URL+"/v1/chat/completions",
		`{"model":"acme/llama3.2","messages":[{"role":"user","content":"hi"}]}`)
	if chatStatus == http.StatusOK {
		t.Errorf("chat must not serve a System One node, got 200: %s", chatBody)
	}
	if atomic.LoadInt32(&hits) != 1 {
		t.Errorf("chat reached the System One node (%d upstream calls)", hits)
	}
}

// Without a separate prefix the node's configured id is the prefix.
func TestSystemOneCustomNodeUsesRowIDPrefix(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"answers":{"route":{"type":"choice","choice":"a","confidence":0.5}}}`))
	}))
	defer stub.Close()

	ts := newReloadedServer(t, "providers:\n  - id: mynode\n    type: systemone-compatible\n"+
		"    base_url: "+stub.URL+"\n    api_key: my-key\n")
	status, body := postJSON(t, ts.URL+"/v1/systemone",
		`{"model":"mynode/llama3.2","state":"pick","questions":{"route":{"type":"choice","criteria":{"a":"A","b":"B"}}}}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d body = %s", status, body)
	}
}

func TestSystemOneCustomNodeValidation(t *testing.T) {
	const questions = `"questions":{"route":{"type":"choice","criteria":{"a":"A","b":"B"}}}`

	ts := newReloadedServer(t, "providers:\n  - id: node-1\n    type: systemone-compatible\n"+
		"    base_url: http://127.0.0.1:1/v1\n    api_key: k\n    headers:\n      prefix: acme\n")

	status, body := postJSON(t, ts.URL+"/v1/systemone",
		`{"model":"nope/llama3.2","state":"pick",`+questions+`}`)
	if status != http.StatusBadRequest || !strings.Contains(body, "unknown decisions model") {
		t.Errorf("unknown prefix: status = %d body = %s", status, body)
	}

	noKey := newReloadedServer(t, "providers:\n  - id: node-2\n    type: systemone-compatible\n"+
		"    base_url: http://127.0.0.1:1/v1\n    headers:\n      prefix: beta\n")
	status, body = postJSON(t, noKey.URL+"/v1/systemone",
		`{"model":"beta/llama3.2","state":"pick",`+questions+`}`)
	if status != http.StatusBadRequest || !strings.Contains(body, "No active credentials for provider: node-2") {
		t.Errorf("missing key: status = %d body = %s", status, body)
	}

	for name, baseURL := range map[string]string{
		"query":    "http://127.0.0.1:1/v1?x=1",
		"metadata": "http://169.254.169.254/v1",
	} {
		srv := newReloadedServer(t, "providers:\n  - id: node-3\n    type: systemone-compatible\n"+
			"    base_url: \""+baseURL+"\"\n    api_key: k\n    headers:\n      prefix: gamma\n")
		status, body = postJSON(t, srv.URL+"/v1/systemone",
			`{"model":"gamma/llama3.2","state":"pick",`+questions+`}`)
		if status != http.StatusBadRequest || !strings.Contains(body, "Invalid or blocked System One base URL") {
			t.Errorf("%s base URL: status = %d body = %s", name, status, body)
		}
	}
}
