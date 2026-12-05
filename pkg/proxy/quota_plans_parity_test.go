package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
)

const quotaPlanConfigYAML = "keys:\n" +
	"  - id: key_self\n    name: Self Key\n    key: sk-goroute-test-key\n    is_active: true\n    max_rpm: 60\n" +
	"  - id: key_other\n    name: Other Key\n    key: sk-goroute-other-key\n    is_active: true\n" +
	"providers:\n  - id: codex\n    type: codex\n    base_url: https://chatgpt.com/backend-api/codex\n"

// The provider-plan surface resolves manual overrides over the catalog
// registry, the self-service view and pool usage read the resolved plan, and
// the dry-run preview returns enforce.ts's decision without consuming.
func TestQuotaPlansPreviewAndPlanDrivenUsage(t *testing.T) {
	resetRequestLogs()
	srv, ts := newCompatServer(t, quotaPlanConfigYAML)
	base := ts.URL + "/api/quota"

	if status, _ := compatDo(t, http.MethodGet, base+"/plans", nil, nil); status != http.StatusUnauthorized {
		t.Errorf("unauthenticated plans = %d", status)
	}

	// Catalog plans are listed first; codex carries its percent windows.
	status, body := compatDo(t, http.MethodGet, base+"/plans", nil, adminAuth)
	if status != http.StatusOK || !strings.Contains(body, `"provider":"codex"`) ||
		!strings.Contains(body, `"source":"auto"`) || !strings.Contains(body, `"unit":"percent"`) {
		t.Fatalf("plans = %d %s", status, body)
	}
	var list struct {
		Plans []struct {
			ConnectionID *string `json:"connectionId"`
			Provider     string  `json:"provider"`
			Source       string  `json:"source"`
			Dimensions   []struct {
				Unit   string  `json:"unit"`
				Window string  `json:"window"`
				Limit  float64 `json:"limit"`
			} `json:"dimensions"`
		} `json:"plans"`
	}
	if err := json.Unmarshal([]byte(body), &list); err != nil || len(list.Plans) < 10 {
		t.Fatalf("plans body = %s (%v)", body, err)
	}
	for _, plan := range list.Plans {
		if plan.Provider == "codex" {
			if plan.ConnectionID != nil || plan.Source != "auto" || len(plan.Dimensions) != 2 ||
				plan.Dimensions[0].Unit != "percent" || plan.Dimensions[0].Window != "5h" ||
				plan.Dimensions[0].Limit != 100 {
				t.Errorf("codex auto plan = %+v", plan)
			}
		}
	}

	// A configured connection resolves its catalog plan; an unknown provider is
	// an empty manual plan.
	status, body = compatDo(t, http.MethodGet, base+"/plans/codex", nil, adminAuth)
	if status != http.StatusOK || !strings.Contains(body, `"source":"auto"`) ||
		!strings.Contains(body, `"window":"5h"`) {
		t.Errorf("codex plan = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodGet, base+"/plans/openai", nil, adminAuth)
	if status != http.StatusOK || !strings.Contains(body, `"dimensions":[]`) ||
		!strings.Contains(body, `"source":"manual"`) {
		t.Errorf("openai plan = %d %s", status, body)
	}

	// Validation failures never reach the store.
	for _, invalid := range []string{
		`{}`,
		`{"dimensions":[]}`,
		`{"dimensions":[{"unit":"percent","window":"5h","limit":0}]}`,
		`{"dimensions":[{"unit":"nope","window":"5h","limit":1}]}`,
		`{"dimensions":[{"unit":"percent","window":"nope","limit":1}]}`,
		`{"dimensions":[{"unit":"percent","window":"5h","limit":"x"}]}`,
		`not-json`,
	} {
		if status, _ := compatDo(t, http.MethodPut, base+"/plans/codex",
			strings.NewReader(invalid), adminAuth); status != http.StatusBadRequest {
			t.Errorf("invalid plan %s = %d", invalid, status)
		}
	}

	// A manual override wins and is what both views read.
	status, body = compatDo(t, http.MethodPut, base+"/plans/codex",
		strings.NewReader(`{"dimensions":[{"unit":"requests","window":"hourly","limit":10}]}`), adminAuth)
	if status != http.StatusOK || !strings.Contains(body, `"source":"manual"`) ||
		!strings.Contains(body, `"connectionId":"codex"`) || !strings.Contains(body, `"limit":10`) {
		t.Fatalf("upsert plan = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodGet, base+"/plans/codex", nil, adminAuth)
	if status != http.StatusOK || !strings.Contains(body, `"unit":"requests"`) {
		t.Errorf("override plan = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodGet, base+"/plans", nil, adminAuth)
	if !strings.Contains(body, `"provider":"codex"`) || !strings.Contains(body, `"limit":10`) {
		t.Errorf("merged plans = %d %s", status, body)
	}

	// Create the pool the plan governs, then record consumption.
	status, body = compatDo(t, http.MethodPost, base+"/pools",
		strings.NewReader(`{"connectionId":"codex","name":"Codex Share","allocations":[`+
			`{"apiKeyId":"key_self","weight":50,"policy":"hard"},`+
			`{"apiKeyId":"key_other","weight":50,"policy":"hard"}]}`), adminAuth)
	if status != http.StatusCreated {
		t.Fatalf("create pool = %d %s", status, body)
	}
	var created struct {
		Pool struct {
			ID string `json:"id"`
		} `json:"pool"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil || created.Pool.ID == "" {
		t.Fatalf("created pool = %s (%v)", body, err)
	}
	poolID := created.Pool.ID
	compatDo(t, http.MethodPatch, base+"/pools/"+poolID, strings.NewReader(`{"memberBreakdown":true}`), adminAuth)

	// Six completed codex requests through the spend-recorder path land in the
	// persistent quota_consumption ledger.
	for i := 0; i < 6; i++ {
		srv.recordQuotaConsumption(RequestLog{
			ID: fmt.Sprintf("plan-%d", i), Model: "codex/gpt-5.5", Provider: "codex", StatusCode: 200,
			InputTokens: 10, OutputTokens: 5, APIKeyID: "key_self",
		})
	}

	// The self-service dimension now comes from the manual plan, not max_rpm.
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/me/quota/codex", nil, selfAuth)
	if status != http.StatusOK {
		t.Fatalf("self view = %d %s", status, body)
	}
	var view struct {
		Pools []struct {
			Ref        string `json:"ref"`
			Dimensions []struct {
				Unit   string  `json:"unit"`
				Window string  `json:"window"`
				Limit  float64 `json:"limit"`
				Total  struct {
					Used float64 `json:"used"`
				} `json:"total"`
				YourShare struct {
					Consumed float64 `json:"consumed"`
				} `json:"yourShare"`
			} `json:"dimensions"`
			Accounts []struct {
				Slot       int `json:"slot"`
				Dimensions []struct {
					Unit   string `json:"unit"`
					Window string `json:"window"`
				} `json:"dimensions"`
			} `json:"accounts"`
		} `json:"pools"`
	}
	if err := json.Unmarshal([]byte(body), &view); err != nil || len(view.Pools) != 1 {
		t.Fatalf("self view = %s (%v)", body, err)
	}
	if len(view.Pools[0].Dimensions) != 1 || view.Pools[0].Dimensions[0].Limit != 10 ||
		view.Pools[0].Dimensions[0].Unit != "requests" || view.Pools[0].Dimensions[0].YourShare.Consumed != 6 ||
		view.Pools[0].Dimensions[0].Total.Used != 6 {
		t.Errorf("plan-driven dimension = %+v", view.Pools[0].Dimensions)
	}

	// Pool usage reports the plan dimension and the per-key shares.
	status, body = compatDo(t, http.MethodGet, base+"/pools/"+poolID+"/usage", nil, adminAuth)
	if status != http.StatusOK || !strings.Contains(body, `"consumedTotal":6`) ||
		!strings.Contains(body, `"apiKeyId":"key_self"`) || !strings.Contains(body, `"fairShare":5`) ||
		!strings.Contains(body, `"borrowing":true`) {
		t.Errorf("usage = %d %s", status, body)
	}

	// Preview: validation, unknown pool, unallocated key and no-consume blocks.
	if status, _ := compatDo(t, http.MethodGet, base+"/preview", nil, adminAuth); status != http.StatusBadRequest {
		t.Errorf("preview without ids = %d", status)
	}
	if status, _ := compatDo(t, http.MethodGet, base+"/preview?apiKeyId=key_self&poolId=nope", nil, adminAuth); status != http.StatusNotFound {
		t.Errorf("preview unknown pool = %d", status)
	}
	if status, _ := compatDo(t, http.MethodGet, base+"/preview?apiKeyId=key_self&poolId="+poolID+"&estimatedRequests=-1", nil, adminAuth); status != http.StatusBadRequest {
		t.Errorf("preview bad estimate = %d", status)
	}
	if status, _ := compatDo(t, http.MethodGet, base+"/preview?apiKeyId=key_self&poolId="+poolID+"&estimatedTokens=x", nil, adminAuth); status != http.StatusBadRequest {
		t.Errorf("preview bad tokens = %d", status)
	}
	status, body = compatDo(t, http.MethodGet, base+"/preview?apiKeyId=missing_key&poolId="+poolID, nil, adminAuth)
	if status != http.StatusOK || !strings.Contains(body, `"kind":"allow"`) {
		t.Errorf("preview unallocated = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodGet, base+"/preview?apiKeyId=key_other&poolId="+poolID+"&estimatedRequests=1000", nil, adminAuth)
	if status != http.StatusOK || !strings.Contains(body, `"kind":"allow"`) {
		t.Errorf("preview estimates ignored = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodGet, base+"/preview?apiKeyId=key_self&poolId="+poolID, nil, adminAuth)
	if status != http.StatusOK || !strings.Contains(body, `"kind":"block"`) ||
		!strings.Contains(body, `"httpStatus":429`) ||
		!strings.Contains(body, "Quota share limit reached for your API key on codex") {
		t.Fatalf("preview block = %d %s", status, body)
	}
	// Preview is read-only: the same decision and the same consumption again.
	status, body = compatDo(t, http.MethodGet, base+"/preview?apiKeyId=key_self&poolId="+poolID, nil, adminAuth)
	if status != http.StatusOK || !strings.Contains(body, `"kind":"block"`) {
		t.Errorf("preview repeat = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodGet, base+"/pools/"+poolID+"/usage", nil, adminAuth)
	if !strings.Contains(body, `"consumedTotal":6`) {
		t.Errorf("preview consumed = %d %s", status, body)
	}

	// Deleting the override reverts to the catalog plan: percent account windows.
	if status, _ = compatDo(t, http.MethodDelete, base+"/plans/codex", nil, adminAuth); status != http.StatusNoContent {
		t.Errorf("delete plan = %d", status)
	}
	status, body = compatDo(t, http.MethodGet, base+"/plans/codex", nil, adminAuth)
	if status != http.StatusOK || !strings.Contains(body, `"source":"auto"`) {
		t.Errorf("plan after delete = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/me/quota/codex", nil, selfAuth)
	if !strings.Contains(body, `"unit":"percent"`) || !strings.Contains(body, `"window":"weekly"`) {
		t.Errorf("self view after revert = %d %s", status, body)
	}
	if status, _ := compatDo(t, http.MethodDelete, base+"/plans/codex", nil, adminAuth); status != http.StatusNoContent {
		t.Errorf("delete plan twice = %d", status)
	}
	_ = srv
}

// A quota-scoped key sees its qtSd/<group>/<provider>/<model> ids from the admin
// key-models route and from /v1/models, and its self-service view lists them.
func TestQuotaKeyModelsParity(t *testing.T) {
	srv, ts := newCompatServer(t, quotaPlanConfigYAML)
	base := ts.URL + "/api/quota"

	status, body := compatDo(t, http.MethodPost, base+"/pools",
		strings.NewReader(`{"connectionId":"codex","name":"Shared Group","allocations":[`+
			`{"apiKeyId":"key_self","weight":100,"policy":"hard"}]}`), adminAuth)
	if status != http.StatusCreated {
		t.Fatalf("create pool = %d %s", status, body)
	}
	var created struct {
		Pool struct {
			ID string `json:"id"`
		} `json:"pool"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil || created.Pool.ID == "" {
		t.Fatalf("created pool = %s (%v)", body, err)
	}

	// A key without allowed_quotas sees no quota models.
	status, body = compatDo(t, http.MethodGet, base+"/keys/key_self/models", nil, adminAuth)
	if status != http.StatusOK || !strings.Contains(body, `"models":[]`) {
		t.Errorf("no-quota key models = %d %s", status, body)
	}
	if status, _ = compatDo(t, http.MethodGet, base+"/keys/missing/models", nil, adminAuth); status != http.StatusNotFound {
		t.Errorf("missing key = %d", status)
	}
	if status, _ = compatDo(t, http.MethodGet, base+"/keys/key_self/models", nil, nil); status != http.StatusUnauthorized {
		t.Errorf("unauth key models = %d", status)
	}

	// Grant the key the pool through its config, then reload; the pool has no
	// explicit group row, so combos use the pool-name fallback slug.
	configYAML := strings.Replace(quotaPlanConfigYAML,
		"    max_rpm: 60\n",
		"    max_rpm: 60\n    allowed_quotas: [\""+created.Pool.ID+"\"]\n", 1)
	if err := os.WriteFile(srv.cfgPath, []byte(configYAML), 0o600); err != nil {
		t.Fatalf("rewrite config: %v", err)
	}
	if err := srv.Reload(); err != nil {
		t.Fatalf("reload: %v", err)
	}

	status, body = compatDo(t, http.MethodGet, base+"/keys/key_self/models", nil, adminAuth)
	if status != http.StatusOK || !strings.Contains(body, `qtSd/sharedgroup/codex/`) {
		t.Fatalf("key models = %d %s", status, body)
	}
	var models struct {
		Models []string `json:"models"`
	}
	if err := json.Unmarshal([]byte(body), &models); err != nil || len(models.Models) == 0 {
		t.Fatalf("key models body = %s (%v)", body, err)
	}
	for _, id := range models.Models {
		if !strings.HasPrefix(id, "qtSd/sharedgroup/codex/") {
			t.Errorf("quota model id = %s", id)
		}
	}

	// /v1/models advertises the same virtual ids for the key.
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/models", nil, selfAuth)
	if status != http.StatusOK || !strings.Contains(body, `"qtSd/sharedgroup/codex/`) ||
		!strings.Contains(body, `"quota_shared":true`) {
		t.Errorf("/v1/models = %d %s", status, body)
	}

	// The self-service view's availableModels is the qtSd list for a quota key.
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/me/quota/codex", nil, selfAuth)
	if status != http.StatusOK || !strings.Contains(body, `"availableModels":["qtSd/`) {
		t.Errorf("self models = %d %s", status, body)
	}
}
