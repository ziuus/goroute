package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ziuus/goroute/pkg/jina"
)

// /v1/classify and /v1/segment forward to Jina's fixed hosts with the jina-ai
// connection's bearer key; the caller's JSON passes through unchanged.
func TestJinaFoundationPassthrough(t *testing.T) {
	var gotPaths, gotAuths []string
	var gotBodies []map[string]any
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPaths = append(gotPaths, r.URL.Path)
		gotAuths = append(gotAuths, r.Header.Get("Authorization"))
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		gotBodies = append(gotBodies, body)
		_, _ = w.Write([]byte(`{"data":[{"index":0,"prediction":"billing"}]}`))
	}))
	defer stub.Close()
	oldBase, oldSegment := jina.FoundationBaseURL, jina.SegmentURL
	jina.FoundationBaseURL, jina.SegmentURL = stub.URL, stub.URL+"/"
	defer func() { jina.FoundationBaseURL, jina.SegmentURL = oldBase, oldSegment }()

	ts := newReloadedServer(t, "providers:\n  - id: jina-ai\n    type: rerank\n    api_key: jina-key\n")

	status, body := postJSON(t, ts.URL+"/v1/classify",
		`{"model":"jina-clip-v2","input":["invoice total"],"labels":["billing","support"]}`)
	if status != http.StatusOK {
		t.Fatalf("classify status = %d body = %s", status, body)
	}
	if gotPaths[0] != "/v1/classify" || gotAuths[0] != "Bearer jina-key" {
		t.Errorf("classify wire = %q %q", gotPaths[0], gotAuths[0])
	}
	if gotBodies[0]["model"] != "jina-clip-v2" {
		t.Errorf("classify body = %+v", gotBodies[0])
	}
	if !strings.Contains(body, `"prediction":"billing"`) {
		t.Errorf("classify answer = %s", body)
	}

	status, body = postJSON(t, ts.URL+"/v1/segment",
		`{"content":"one two three","return_chunks":true,"max_chunk_length":2}`)
	if status != http.StatusOK {
		t.Fatalf("segment status = %d body = %s", status, body)
	}
	if gotPaths[1] != "/" || gotAuths[1] != "Bearer jina-key" {
		t.Errorf("segment wire = %q %q", gotPaths[1], gotAuths[1])
	}
	if gotBodies[1]["content"] != "one two three" || gotBodies[1]["return_chunks"] != true {
		t.Errorf("segment body = %+v", gotBodies[1])
	}
}

// Without a connection the credential comes from JINA_AI_API_KEY, and with
// neither the route refuses before any upstream call.
func TestJinaFoundationCredentials(t *testing.T) {
	hits := 0
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer stub.Close()
	oldBase := jina.FoundationBaseURL
	jina.FoundationBaseURL = stub.URL
	defer func() { jina.FoundationBaseURL = oldBase }()

	ts := newReloadedServer(t, "providers: []\n")
	t.Setenv(jina.EnvAPIKey, "env-jina-key")
	status, body := postJSON(t, ts.URL+"/v1/classify", `{"input":"hello"}`)
	if status != http.StatusOK {
		t.Fatalf("env credential status = %d body = %s", status, body)
	}
	if hits != 1 {
		t.Errorf("upstream hits = %d", hits)
	}

	t.Setenv(jina.EnvAPIKey, "")
	status, body = postJSON(t, ts.URL+"/v1/classify", `{"input":"hello"}`)
	if status != http.StatusBadRequest ||
		!strings.Contains(body, "No credentials for provider: jina-ai") {
		t.Fatalf("missing credential status = %d body = %s", status, body)
	}
	if hits != 1 {
		t.Errorf("a rejected call must not reach Jina, hits = %d", hits)
	}
}

func TestJinaFoundationValidation(t *testing.T) {
	hits := 0
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		_, _ = w.Write([]byte(`{}`))
	}))
	defer stub.Close()
	oldBase, oldSegment := jina.FoundationBaseURL, jina.SegmentURL
	jina.FoundationBaseURL, jina.SegmentURL = stub.URL, stub.URL+"/"
	defer func() { jina.FoundationBaseURL, jina.SegmentURL = oldBase, oldSegment }()

	ts := newReloadedServer(t, "providers:\n  - id: jina-ai\n    type: rerank\n    api_key: k\n")
	cases := []struct {
		path string
		body string
		want string
	}{
		{"/v1/classify", `{}`, "input is required"},
		{"/v1/classify", `{"input":[]}`, "input must contain at least one item"},
		{"/v1/classify", `{"input":"hi","labels":[]}`, "labels must contain at least one label"},
		{"/v1/classify", `{"input":"hi","model":""}`, "model must be a non-empty string"},
		{"/v1/classify", `not json`, "Invalid JSON body"},
		{"/v1/segment", `{}`, "content is required"},
		{"/v1/segment", `{"content":"   "}`, "content must be a non-empty string"},
		{"/v1/segment", `{"content":"x","tokenizer":""}`, "tokenizer must be a non-empty string"},
		{"/v1/segment", `{"content":"x","return_tokens":"yes"}`, "return_tokens must be a boolean"},
		{"/v1/segment", `{"content":"x","max_chunk_length":0}`, "max_chunk_length must be a positive number"},
	}
	for _, tc := range cases {
		status, body := postJSON(t, ts.URL+tc.path, tc.body)
		if status != http.StatusBadRequest || !strings.Contains(body, tc.want) {
			t.Errorf("%s %s = %d %s, want 400 %q", tc.path, tc.body, status, body, tc.want)
		}
	}
	if hits != 0 {
		t.Errorf("invalid bodies reached Jina %d times", hits)
	}
}
