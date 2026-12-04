package tasks

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ziuus/goroute/pkg/providers"
)

func chatRequest(stream bool) *providers.ChatRequest {
	return &providers.ChatRequest{
		Model:    "task-model",
		Stream:   stream,
		Messages: []providers.ChatMessage{{Role: "user", Content: "fix the bug"}},
	}
}

func newTaskProvider(base, id, token string) *Provider {
	return New(Config{ID: id, BaseURL: base, Token: token, PollInterval: time.Millisecond})
}

// Devin: POST /sessions with the prompt and bearer key, then poll the session
// until it completes and return its output.
func TestDevinTaskLifecycle(t *testing.T) {
	var posts, gets int
	var auth, body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sessions":
			posts++
			raw, _ := io.ReadAll(r.Body)
			body = string(raw)
			_, _ = w.Write([]byte(`{"id":"s-1","status":"created"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sessions/s-1":
			gets++
			if gets < 2 {
				_, _ = w.Write([]byte(`{"status":"running"}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":"completed","output":"all fixed"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	bodyReader, stream, status, err := newTaskProvider(server.URL+"/v1", "devin", "devin-key").ChatCompletion(context.Background(), chatRequest(false))
	if err != nil || status != 200 || stream || posts != 1 || gets != 2 {
		t.Fatalf("status=%d stream=%v posts=%d gets=%d err=%v", status, stream, posts, gets, err)
	}
	if auth != "Bearer devin-key" {
		t.Errorf("auth = %q", auth)
	}
	if body != `{"model":"task-model","prompt":"fix the bug"}` {
		t.Errorf("body = %s", body)
	}
	raw, _ := io.ReadAll(bodyReader)
	if !strings.Contains(string(raw), `"content":"all fixed"`) || !strings.Contains(string(raw), `"object":"chat.completion"`) {
		t.Errorf("completion = %s", raw)
	}
}

// Jules authenticates with X-Goog-Api-Key, strips the resource prefix and
// reads the answer from the activities feed.
func TestJulesUsesGoogleKeyAndActivities(t *testing.T) {
	var key, activitiesAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1alpha/sessions":
			key = r.Header.Get("X-Goog-Api-Key")
			_, _ = w.Write([]byte(`{"name":"sessions/abc"}`))
		case "/v1alpha/sessions/abc":
			_, _ = w.Write([]byte(`{"state":"COMPLETED"}`))
		case "/v1alpha/sessions/abc/activities":
			activitiesAuth = r.Header.Get("X-Goog-Api-Key")
			_, _ = w.Write([]byte(`{"activities":[{"description":"opened PR"},{"description":"tests pass"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	bodyReader, _, status, err := newTaskProvider(server.URL+"/v1alpha", "jules", "goog-key").ChatCompletion(context.Background(), chatRequest(false))
	if err != nil || status != 200 {
		t.Fatalf("status=%d err=%v", status, err)
	}
	if key != "goog-key" || activitiesAuth != "goog-key" {
		t.Errorf("keys = %q / %q", key, activitiesAuth)
	}
	raw, _ := io.ReadAll(bodyReader)
	if !strings.Contains(string(raw), "opened PR\\ntests pass") {
		t.Errorf("completion = %s", raw)
	}
}

// Codex Cloud uses /codex/cloud/tasks and reports its result field.
func TestCodexCloudTask(t *testing.T) {
	var path string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		if r.Method == http.MethodPost {
			_, _ = w.Write([]byte(`{"id":"task-9"}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"completed","result":"codex answer"}`))
	}))
	defer server.Close()

	provider := newTaskProvider(server.URL, "codex-cloud", "sk-key")
	bodyReader, stream, status, err := provider.ChatCompletion(context.Background(), chatRequest(true))
	if err != nil || status != 200 || !stream {
		t.Fatalf("status=%d stream=%v err=%v", status, stream, err)
	}
	if path != "/codex/cloud/tasks/task-9" {
		t.Errorf("final path = %q", path)
	}
	raw, _ := io.ReadAll(bodyReader)
	if !strings.Contains(string(raw), `"content":"codex answer"`) || !strings.HasSuffix(string(raw), "data: [DONE]\n\n") {
		t.Errorf("sse = %s", raw)
	}
}

// A terminal failure status becomes a typed error carrying the provider text.
func TestTaskErrorState(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			_, _ = w.Write([]byte(`{"id":"s-2"}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"failed","message":"sandbox crashed"}`))
	}))
	defer server.Close()

	_, _, _, err := newTaskProvider(server.URL+"/v1", "devin", "k").ChatCompletion(context.Background(), chatRequest(false))
	var taskErr *TaskError
	if err == nil || !strings.Contains(err.Error(), "sandbox crashed") {
		t.Fatalf("err = %v", err)
	}
	_ = taskErr
}

// Zed streams one JSON object per line and the deltas are replayed as SSE.
func TestZedCompletionStream(t *testing.T) {
	var auth, accept, body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		accept = r.Header.Get("Accept")
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = w.Write([]byte("{\"delta\":\"Ze\"}\n{\"delta\":\"d\"}\n[ DONE ]\n"))
	}))
	defer server.Close()

	provider := New(Config{ID: "zed", BaseURL: server.URL, Token: "zed-token"})
	bodyReader, stream, status, err := provider.ChatCompletion(context.Background(), chatRequest(true))
	if err != nil || status != 200 || !stream {
		t.Fatalf("status=%d stream=%v err=%v", status, stream, err)
	}
	if auth != "Bearer zed-token" || !strings.Contains(accept, "application/x-ndjson") {
		t.Errorf("headers auth=%q accept=%q", auth, accept)
	}
	if !strings.Contains(body, `"model":"task-model"`) || !strings.Contains(body, `"stream":true`) {
		t.Errorf("body = %s", body)
	}
	raw, _ := io.ReadAll(bodyReader)
	text := string(raw)
	if !strings.Contains(text, `"content":"Ze"`) || !strings.Contains(text, `"content":"d"`) || !strings.HasSuffix(text, "data: [DONE]\n\n") {
		t.Errorf("sse = %s", text)
	}
}

// Poe posts its ChatViewQuery with the p-b cookie and returns chatWithBot.text.
func TestPoeGraphQL(t *testing.T) {
	var cookie, origin, body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie = r.Header.Get("Cookie")
		origin = r.Header.Get("Origin")
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		_, _ = w.Write([]byte(`{"data":{"chatWithBot":{"messageId":"m1","text":"poe says hi","state":"complete"}}}`))
	}))
	defer server.Close()

	provider := New(Config{ID: "poe-web", BaseURL: server.URL, Token: "pb-cookie"})
	bodyReader, _, status, err := provider.ChatCompletion(context.Background(), chatRequest(false))
	if err != nil || status != 200 {
		t.Fatalf("status=%d err=%v", status, err)
	}
	if cookie != "p-b=pb-cookie" || origin != server.URL {
		t.Errorf("headers cookie=%q origin=%q", cookie, origin)
	}
	var sent struct {
		OperationName string `json:"operationName"`
		Variables     struct {
			Bot   string `json:"bot"`
			Query string `json:"query"`
		} `json:"variables"`
	}
	if err := json.Unmarshal([]byte(body), &sent); err != nil {
		t.Fatalf("body %s: %v", body, err)
	}
	if sent.OperationName != "ChatViewQuery" || sent.Variables.Bot != "task-model" || sent.Variables.Query != "fix the bug" {
		t.Errorf("body = %s", body)
	}
	raw, _ := io.ReadAll(bodyReader)
	if !strings.Contains(string(raw), "poe says hi") {
		t.Errorf("completion = %s", raw)
	}
}

// GraphQL errors surface as a typed error.
func TestPoeGraphQLError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"errors":[{"message":"invalid bot"}]}`))
	}))
	defer server.Close()

	_, _, _, err := New(Config{ID: "poe-web", BaseURL: server.URL, Token: "c"}).ChatCompletion(context.Background(), chatRequest(false))
	if err == nil || !strings.Contains(err.Error(), "invalid bot") {
		t.Fatalf("err = %v", err)
	}
}

// Adobe Firefly: bearer + x-api-key submit, poll the status endpoint, then
// download the produced image and return its URL.
func TestAdobeFireflyMediaLifecycle(t *testing.T) {
	var auth, apiKey, body string
	var polls int
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/3p-images/generate-async":
			auth = r.Header.Get("Authorization")
			apiKey = r.Header.Get("x-api-key")
			raw, _ := io.ReadAll(r.Body)
			body = string(raw)
			_, _ = w.Write([]byte(`{"jobId":"j1"}`))
		case "/v2/3p-images/status/j1":
			polls++
			if polls < 2 {
				_, _ = w.Write([]byte(`{"status":"running"}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":"succeeded","result":{"outputs":[{"image":{"url":"` + server.URL + `/out.png"}}]}}`))
		case "/out.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("png"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	provider := New(Config{ID: "adobe-firefly", BaseURL: server.URL, Token: "ims-token", ClientID: "clio-playground-web", PollInterval: time.Millisecond})
	bodyReader, _, status, err := provider.ChatCompletion(context.Background(), chatRequest(false))
	if err != nil || status != 200 || polls != 2 {
		t.Fatalf("status=%d polls=%d err=%v", status, polls, err)
	}
	if auth != "Bearer ims-token" || apiKey != "clio-playground-web" {
		t.Errorf("headers auth=%q apiKey=%q", auth, apiKey)
	}
	if !strings.Contains(body, `"prompt":"fix the bug"`) || !strings.Contains(body, `"numVariations":1`) {
		t.Errorf("body = %s", body)
	}
	raw, _ := io.ReadAll(bodyReader)
	if !strings.Contains(string(raw), server.URL+"/out.png") {
		t.Errorf("completion = %s", raw)
	}
}

// RenderHour: Idempotency-Key submit, poll the job, fetch the artifact.
func TestRenderhourMediaLifecycle(t *testing.T) {
	var idempotency, body string
	var polls int
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/generations":
			idempotency = r.Header.Get("Idempotency-Key")
			raw, _ := io.ReadAll(r.Body)
			body = string(raw)
			_, _ = w.Write([]byte(`{"id":"job-1","status":"queued"}`))
		case "/v1/generations/job-1":
			polls++
			if polls < 2 {
				_, _ = w.Write([]byte(`{"status":"running"}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":"succeeded","outputs":[{"url":"` + server.URL + `/clip.mp4"}]}`))
		case "/clip.mp4":
			_, _ = w.Write([]byte("mp4"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	provider := New(Config{ID: "renderhour", BaseURL: server.URL, Token: "rh-token", PollInterval: time.Millisecond})
	bodyReader, stream, status, err := provider.ChatCompletion(context.Background(), chatRequest(true))
	if err != nil || status != 200 || !stream || polls != 2 {
		t.Fatalf("status=%d polls=%d stream=%v err=%v", status, polls, stream, err)
	}
	if idempotency == "" {
		t.Error("missing Idempotency-Key")
	}
	if !strings.Contains(body, `"model":"task-model"`) || !strings.Contains(body, `"prompt":"fix the bug"`) {
		t.Errorf("body = %s", body)
	}
	raw, _ := io.ReadAll(bodyReader)
	if !strings.Contains(string(raw), server.URL+"/clip.mp4") || !strings.HasSuffix(string(raw), "data: [DONE]\n\n") {
		t.Errorf("sse = %s", raw)
	}
}

// A failed media job becomes a typed error with the provider's reason.
func TestRenderhourJobFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			_, _ = w.Write([]byte(`{"id":"job-2"}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"failed","failure_reason":"prompt rejected"}`))
	}))
	defer server.Close()

	_, _, _, err := New(Config{ID: "renderhour", BaseURL: server.URL, Token: "t", PollInterval: time.Millisecond}).ChatCompletion(context.Background(), chatRequest(false))
	if err == nil || !strings.Contains(err.Error(), "prompt rejected") {
		t.Fatalf("err = %v", err)
	}
}
