package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// /v1/systemone dispatches the decisions-only TypeSafe row onto its native
// wire: model prefix stripped, state/questions forwarded, answers untouched.
func TestSystemOneRouteUsesTypeSafeWire(t *testing.T) {
	var gotPath, gotAuth, gotState, gotModel string
	var gotQuestions map[string]interface{}
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		var body struct {
			Model     string          `json:"model"`
			State     json.RawMessage `json:"state"`
			Questions json.RawMessage `json:"questions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decision body: %v", err)
		}
		gotModel = body.Model
		gotState = string(body.State)
		_ = json.Unmarshal(body.Questions, &gotQuestions)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"jev-1.13","answers":{"route":{"type":"choice","choice":"b","confidence":0.91,"probabilities":{"a":0.09,"b":0.91}}},"usage":{"input_tokens":21,"output_tokens":4}}`))
	}))
	defer stub.Close()

	ts := newReloadedServer(t, "providers:\n  - id: typesafe\n    type: systemone\n    base_url: "+stub.URL+"\n    api_key: ts-key\n")

	status, body := postJSON(t, ts.URL+"/v1/systemone",
		`{"model":"typesafe/jev-1.13","state":"pick a model","questions":{"route":{"type":"choice","criteria":{"a":"A","b":"B"}}}}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d body = %s", status, body)
	}
	if gotPath != "/v1/systemone" {
		t.Errorf("upstream path = %q, want /v1/systemone", gotPath)
	}
	if gotAuth != "Bearer ts-key" {
		t.Errorf("upstream authorization = %q", gotAuth)
	}
	if gotModel != "jev-1.13" {
		t.Errorf("upstream model = %q, want the prefix-stripped id", gotModel)
	}
	if gotState != `"pick a model"` {
		t.Errorf("upstream state = %s", gotState)
	}
	if _, ok := gotQuestions["route"]; !ok {
		t.Errorf("upstream questions = %+v", gotQuestions)
	}
	if !strings.Contains(body, `"choice":"b"`) || !strings.Contains(body, `"confidence":0.91`) {
		t.Errorf("answers must pass through untouched, got %s", body)
	}
	if !strings.Contains(body, `"usage"`) {
		t.Errorf("usage must pass through untouched, got %s", body)
	}

	// A bare model id is TypeSafe's default Jev alias.
	status, body = postJSON(t, ts.URL+"/v1/systemone",
		`{"state":"pick a model","questions":{"route":{"type":"choice","criteria":{"a":"A"}}}}`)
	if status != http.StatusOK {
		t.Fatalf("default alias status = %d body = %s", status, body)
	}
	if gotModel != "jev-latest" {
		t.Errorf("default model = %q, want jev-latest", gotModel)
	}
}

func TestSystemOneValidatesRequests(t *testing.T) {
	ts := newReloadedServer(t, "providers:\n  - id: typesafe\n    type: systemone\n    api_key: ts-key\n")

	status, body := postJSON(t, ts.URL+"/v1/systemone", `{"state":"pick","questions":{}}`)
	if status != http.StatusBadRequest || !strings.Contains(body, "questions") {
		t.Errorf("empty questions: status = %d body = %s", status, body)
	}

	status, body = postJSON(t, ts.URL+"/v1/systemone", `{"model":"gpt-4o","state":"pick","questions":{"route":{}}}`)
	if status != http.StatusBadRequest || !strings.Contains(body, "unknown decisions model") {
		t.Errorf("chat model on the decisions route: status = %d body = %s", status, body)
	}

	status, body = postJSON(t, ts.URL+"/v1/systemone",
		`{"provider":"openrouter","model":"openrouter/typesafe/jev-1.13","state":"pick","questions":{"route":{}}}`)
	if status != http.StatusBadRequest || !strings.Contains(body, "not configured") {
		t.Errorf("unconfigured decisions provider: status = %d body = %s", status, body)
	}
}

func TestSystemOneListsDecisionModels(t *testing.T) {
	ts := newReloadedServer(t, "providers: []\n")
	resp, err := http.Get(ts.URL + "/v1/systemone")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.StatusCode, raw)
	}
	var list struct {
		Object string `json:"object"`
		Data   []struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("body %s: %v", raw, err)
	}
	if list.Object != "list" || len(list.Data) == 0 {
		t.Fatalf("list = %s", raw)
	}
	for _, m := range list.Data {
		if !strings.HasPrefix(m.ID, "typesafe/") || m.Type != "decisions" {
			t.Errorf("decisions model = %+v", m)
		}
	}
}
