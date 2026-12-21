package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/ziuus/goroute/pkg/quota"
	"github.com/ziuus/goroute/pkg/router"
)

// A completed request through the proxy is written to the persistent
// quota_consumption ledger, the self view / pool usage / preview read those
// figures, they survive a server restart, and qtSd ids come from the managed
// combo rows minted for the pool's group.
func TestQuotaConsumptionLedgerProxyRestartAndCombos(t *testing.T) {
	resetRequestLogs()
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"cmpl-1","object":"chat.completion","choices":[` +
			`{"index":0,"message":{"role":"assistant","content":"ledger hi"},"finish_reason":"stop"}],` +
			`"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
	}))
	defer stub.Close()

	cfg := "keys:\n" +
		"  - id: key_self\n    name: Self Key\n    key: sk-goroute-test-key\n    is_active: true\n    max_rpm: 60\n" +
		"  - id: key_other\n    name: Other Key\n    key: sk-goroute-other-key\n    is_active: true\n" +
		"providers:\n  - id: openai\n    type: openai\n    base_url: " + stub.URL + "\n    api_key: sk-openai\n"
	srv, ts := newCompatServer(t, cfg)
	base := ts.URL + "/api/quota"
	jsonAuth := map[string]string{
		"Authorization": "Bearer sk-goroute-test-key", "Content-Type": "application/json",
	}

	// The manual plan the pool is governed by (10 requests/hour).
	if status, body := compatDo(t, http.MethodPut, base+"/plans/openai",
		strings.NewReader(`{"dimensions":[{"unit":"requests","window":"hourly","limit":10}]}`), adminAuth); status != http.StatusOK {
		t.Fatalf("upsert plan = %d %s", status, body)
	}

	status, body := compatDo(t, http.MethodPost, base+"/pools",
		strings.NewReader(`{"connectionId":"openai","name":"Shared Ledger","allocations":[`+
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

	// Before any traffic the ledger is empty.
	status, body = compatDo(t, http.MethodGet, base+"/pools/"+poolID+"/usage", nil, adminAuth)
	if status != http.StatusOK || !strings.Contains(body, `"consumedTotal":0`) {
		t.Fatalf("fresh usage = %d %s", status, body)
	}

	// One real request through the proxy writes the ledger.
	status, body = compatDo(t, http.MethodPost, ts.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"openai/gpt-4o","messages":[{"role":"user","content":"hi"}]}`), jsonAuth)
	if status != http.StatusOK || !strings.Contains(body, "ledger hi") {
		t.Fatalf("proxied request = %d %s", status, body)
	}
	assertSelfQuotaConsumed(t, ts, 1)
	assertPoolUsage(t, base, poolID, 1, false)

	// Five more requests: the ledger, the self view and the preview all move.
	for i := 0; i < 5; i++ {
		if status, body := compatDo(t, http.MethodPost, ts.URL+"/v1/chat/completions",
			strings.NewReader(`{"model":"openai/gpt-4o","messages":[{"role":"user","content":"again"}]}`), jsonAuth); status != http.StatusOK {
			t.Fatalf("proxied request %d = %d %s", i, status, body)
		}
	}
	assertSelfQuotaConsumed(t, ts, 6)
	assertPoolUsage(t, base, poolID, 6, true)

	status, body = compatDo(t, http.MethodGet, base+"/preview?apiKeyId=key_self&poolId="+poolID, nil, adminAuth)
	if status != http.StatusOK || !strings.Contains(body, `"kind":"block"`) ||
		!strings.Contains(body, "Quota share limit reached for your API key on openai") {
		t.Fatalf("preview after traffic = %d %s", status, body)
	}

	// The pool log is the ledger's event list, not a stub.
	status, body = compatDo(t, http.MethodGet, base+"/pools/"+poolID+"/log?limit=10", nil, adminAuth)
	if status != http.StatusOK || !strings.Contains(body, `"dimensionKey":"`+poolID+`:requests:hourly"`) ||
		!strings.Contains(body, `"apiKeyId":"key_self"`) {
		t.Fatalf("pool log = %d %s", status, body)
	}

	// Restart: a fresh server over the same config/store paths reloads pools,
	// the manual plan and the ledger, and keeps reporting the same numbers.
	restarted := NewServer(router.NewRouter(), quota.NewLimiter(), false)
	t.Cleanup(restarted.Close)
	restarted.SetConfigPaths(srv.cfgPath, srv.storePath)
	if err := restarted.Reload(); err != nil {
		t.Fatalf("restart reload: %v", err)
	}
	tsRestarted := httptest.NewServer(restarted.Handler())
	t.Cleanup(tsRestarted.Close)
	assertSelfQuotaConsumed(t, tsRestarted, 6)
	assertPoolUsage(t, tsRestarted.URL+"/api/quota", poolID, 6, true)
	if status, body := compatDo(t, http.MethodGet, tsRestarted.URL+"/api/quota/plans/openai", nil, adminAuth); status != http.StatusOK ||
		!strings.Contains(body, `"limit":10`) || !strings.Contains(body, `"source":"manual"`) {
		t.Fatalf("persisted plan = %d %s", status, body)
	}
	// The persisted ledger accepts a new request after the restart.
	if status, body := compatDo(t, http.MethodPost, tsRestarted.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"openai/gpt-4o","messages":[{"role":"user","content":"post restart"}]}`), jsonAuth); status != http.StatusOK {
		t.Fatalf("post-restart request = %d %s", status, body)
	}
	assertSelfQuotaConsumed(t, tsRestarted, 7)

	// Grant the key the pool scope: the qtSd ids are the combo rows minted for
	// the pool's group ("Shared Ledger" → sharedledger), not catalog lookups.
	granted := strings.Replace(cfg, "    max_rpm: 60\n",
		"    max_rpm: 60\n    allowed_quotas: [\""+poolID+"\"]\n", 1)
	writeServerConfig(t, srv.cfgPath, granted)
	if err := srv.Reload(); err != nil {
		t.Fatalf("reload granted config: %v", err)
	}
	status, body = compatDo(t, http.MethodGet, base+"/keys/key_self/models", nil, adminAuth)
	if status != http.StatusOK || !strings.Contains(body, `qtSd/sharedledger/openai/`) {
		t.Fatalf("combo models = %d %s", status, body)
	}
	if combo, ok := srv.comboStore.GetByName("qtSd/sharedledger/openai/gpt-4o"); !ok ||
		combo.Strategy != "quota-share" || !combo.IsHidden || len(combo.Models) != 1 ||
		combo.Models[0].ConnectionID != "openai" || combo.Models[0].Weight != 100 {
		t.Fatalf("combo row = %+v (ok=%v)", combo, ok)
	}

	// Deleting the pool prunes its combos: the same key now sees no qtSd ids.
	if status, _ := compatDo(t, http.MethodDelete, base+"/pools/"+poolID, nil, adminAuth); status != http.StatusNoContent {
		t.Fatalf("delete pool = %d", status)
	}
	if _, ok := srv.comboStore.GetByName("qtSd/sharedledger/openai/gpt-4o"); ok {
		t.Fatalf("combo survived pool deletion")
	}
	status, body = compatDo(t, http.MethodGet, base+"/keys/key_self/models", nil, adminAuth)
	if status != http.StatusOK || !strings.Contains(body, `"models":[]`) {
		t.Fatalf("models after delete = %d %s", status, body)
	}
}

func writeServerConfig(t *testing.T, path, yaml string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
}

func assertSelfQuotaConsumed(t *testing.T, ts *httptest.Server, want float64) {
	t.Helper()
	status, body := compatDo(t, http.MethodGet, ts.URL+"/v1/me/quota/openai", nil, selfAuth)
	if status != http.StatusOK {
		t.Fatalf("self view = %d %s", status, body)
	}
	var view struct {
		Pools []struct {
			Dimensions []struct {
				Unit      string  `json:"unit"`
				Window    string  `json:"window"`
				Limit     float64 `json:"limit"`
				YourShare struct {
					Consumed float64 `json:"consumed"`
				} `json:"yourShare"`
			} `json:"dimensions"`
		} `json:"pools"`
	}
	if err := json.Unmarshal([]byte(body), &view); err != nil || len(view.Pools) != 1 ||
		len(view.Pools[0].Dimensions) != 1 {
		t.Fatalf("self view = %s (%v)", body, err)
	}
	dim := view.Pools[0].Dimensions[0]
	if dim.Unit != "requests" || dim.Window != "hourly" || dim.Limit != 10 || dim.YourShare.Consumed != want {
		t.Fatalf("self dimension = %+v, want consumed %v", dim, want)
	}
}

func assertPoolUsage(t *testing.T, base, poolID string, want float64, wantBorrowing bool) {
	t.Helper()
	status, body := compatDo(t, http.MethodGet, base+"/pools/"+poolID+"/usage", nil, adminAuth)
	if status != http.StatusOK {
		t.Fatalf("usage = %d %s", status, body)
	}
	var usage struct {
		Usage struct {
			Dimensions []struct {
				Unit          string  `json:"unit"`
				Window        string  `json:"window"`
				Limit         float64 `json:"limit"`
				ConsumedTotal float64 `json:"consumedTotal"`
				PerKey        []struct {
					APIKeyID  string  `json:"apiKeyId"`
					Consumed  float64 `json:"consumed"`
					FairShare float64 `json:"fairShare"`
					Deficit   float64 `json:"deficit"`
					Borrowing bool    `json:"borrowing"`
				} `json:"perKey"`
			} `json:"dimensions"`
		} `json:"usage"`
	}
	if err := json.Unmarshal([]byte(body), &usage); err != nil || len(usage.Usage.Dimensions) != 1 {
		t.Fatalf("usage = %s (%v)", body, err)
	}
	dim := usage.Usage.Dimensions[0]
	if dim.ConsumedTotal != want || dim.Limit != 10 {
		t.Fatalf("usage dimension = %+v", dim)
	}
	found := false
	for i := range dim.PerKey {
		entry := dim.PerKey[i]
		if entry.APIKeyID != "key_self" {
			continue
		}
		found = true
		if entry.Consumed != want || entry.FairShare != 5 || entry.Borrowing != wantBorrowing {
			t.Fatalf("usage perKey = %+v", dim.PerKey)
		}
		if wantBorrowing && entry.Deficit <= 0 {
			t.Fatalf("borrowing deficit = %v", entry.Deficit)
		}
	}
	if !found {
		t.Fatalf("usage perKey = %+v", dim.PerKey)
	}
}
