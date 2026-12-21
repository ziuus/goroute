package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ziuus/goroute/pkg/quota"
	"github.com/ziuus/goroute/pkg/router"
)

// providerStub is a provider account/models endpoint. usageOK=false makes the
// usage endpoint fail, so the first read has no snapshot (upstream's fail-open
// 0 / unavailable) and the second read returns the account percentages.
type providerStub struct {
	mu       sync.Mutex
	usageOK  bool
	fiveHour float64
	weekly   float64
	models   []string
}

func (p *providerStub) setUsage(ok bool, fiveHour, weekly float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.usageOK, p.fiveHour, p.weekly = ok, fiveHour, weekly
}

func (p *providerStub) setModels(models []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.models = append([]string(nil), models...)
}

func (p *providerStub) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		usageOK, fiveHour, weekly := p.usageOK, p.fiveHour, p.weekly
		models := append([]string(nil), p.models...)
		p.mu.Unlock()
		switch r.URL.Path {
		case "/api/oauth/usage":
			if !usageOK {
				http.Error(w, "upstream unavailable", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"five_hour": map[string]any{"utilization": fiveHour, "resets_at": "2026-01-01T00:00:00Z"},
				"seven_day": map[string]any{"utilization": weekly},
			})
		case "/v1/models":
			data := make([]map[string]string, 0, len(models))
			for _, id := range models {
				data = append(data, map[string]string{"id": id})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	})
}

const providerStateConfigYAML = "keys:\n" +
	"  - id: key_self\n    name: Self Key\n    key: sk-goroute-test-key\n    is_active: true\n" +
	"  - id: key_other\n    name: Other Key\n    key: sk-goroute-other-key\n    is_active: true\n"

func claudeProviderYAML(base string) string {
	return providerStateConfigYAML +
		"providers:\n  - id: claude\n    type: anthropic\n    base_url: " + base + "\n    api_key: sk-ant-test\n"
}

func createClaudePool(t *testing.T, base string) (poolID string) {
	t.Helper()
	status, body := compatDo(t, http.MethodPost, base+"/pools",
		strings.NewReader(`{"connectionId":"claude","name":"Claude Share","allocations":[`+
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
	return created.Pool.ID
}

type selfPercentView struct {
	Pools []struct {
		ID         string `json:"ref"`
		Dimensions []struct {
			Unit   string `json:"unit"`
			Window string `json:"window"`
			Total  struct {
				Used float64 `json:"used"`
			} `json:"total"`
		} `json:"dimensions"`
		Accounts []struct {
			Slot       int `json:"slot"`
			Dimensions []struct {
				Unit    string  `json:"unit"`
				Window  string  `json:"window"`
				Limit   float64 `json:"limit"`
				Account struct {
					Used   *float64 `json:"used"`
					Status string   `json:"status"`
				} `json:"account"`
				YourShare struct {
					Consumed *float64 `json:"consumed"`
					Status   string   `json:"status"`
				} `json:"yourShare"`
			} `json:"dimensions"`
		} `json:"accounts"`
	} `json:"pools"`
}

func readSelfPercentView(t *testing.T, base string) selfPercentView {
	t.Helper()
	status, body := compatDo(t, http.MethodGet, base+"/v1/me/quota/claude", nil, selfAuth)
	if status != http.StatusOK {
		t.Fatalf("self view = %d %s", status, body)
	}
	var view selfPercentView
	if err := json.Unmarshal([]byte(body), &view); err != nil || len(view.Pools) != 1 {
		t.Fatalf("self view = %s (%v)", body, err)
	}
	return view
}

func accountWindow(view selfPercentView, slot int, window string) (used *float64, consumed *float64, accountStatus, shareStatus string) {
	for _, account := range view.Pools[0].Accounts {
		if account.Slot != slot {
			continue
		}
		for _, dim := range account.Dimensions {
			if dim.Window != window {
				continue
			}
			return dim.Account.Used, dim.YourShare.Consumed, dim.Account.Status, dim.YourShare.Status
		}
	}
	return nil, nil, "", ""
}

// A provider usage endpoint drives the self-view percent windows, the pool
// usage percent aggregate and the preview's global saturation, with a
// before/after assertion around the first successful provider read; the same
// snapshot is then read by a fresh server over the same paths.
func TestProviderStatePercentWindowsUsageAndPreview(t *testing.T) {
	stub := &providerStub{models: []string{"claude-alpha"}}
	server := httptest.NewServer(stub.handler())
	defer server.Close()
	srv, ts := newCompatServer(t, claudeProviderYAML(server.URL))
	base := ts.URL + "/api/quota"
	poolID := createClaudePool(t, base)

	// No account reading yet: the usage endpoint fails and upstream's
	// saturation signal fails open to 0, so the percent windows are unavailable.
	view := readSelfPercentView(t, ts.URL)
	if _, _, accountStatus, _ := accountWindow(view, 1, "5h"); accountStatus != "unavailable" {
		t.Fatalf("account before snapshot = %+v", view.Pools[0].Accounts)
	}
	if status, body := compatDo(t, http.MethodGet, base+"/preview?apiKeyId=key_self&poolId="+poolID, nil, adminAuth); status != http.StatusOK ||
		!strings.Contains(body, `"kind":"allow"`) {
		t.Fatalf("preview before snapshot = %d %s", status, body)
	}

	// The provider now reports 100% of the 5h window and 20% of the weekly one.
	t.Setenv("GOROUTE_SATURATION_TTL_MS", "500")
	stub.setUsage(true, 100, 20)
	time.Sleep(10 * time.Millisecond)

	view = readSelfPercentView(t, ts.URL)
	used, consumed, accountStatus, shareStatus := accountWindow(view, 1, "5h")
	if accountStatus != "ok" || shareStatus != "ok" || used == nil || *used != 100 ||
		consumed == nil || *consumed != 50 {
		t.Fatalf("5h account window = %+v (used=%v consumed=%v)", view.Pools[0].Accounts, used, consumed)
	}
	used, consumed, _, _ = accountWindow(view, 1, "weekly")
	if used == nil || *used != 20 || consumed == nil || *consumed != 10 {
		t.Fatalf("weekly account window = %+v (used=%v consumed=%v)", view.Pools[0].Accounts, used, consumed)
	}

	// Pool usage reports the provider's saturation, split by the pool weights.
	status, body := compatDo(t, http.MethodGet, base+"/pools/"+poolID+"/usage", nil, adminAuth)
	if status != http.StatusOK || !strings.Contains(body, `"unit":"percent"`) ||
		!strings.Contains(body, `"consumedTotal":100`) || !strings.Contains(body, `"consumed":50`) ||
		!strings.Contains(body, `"consumedTotal":20`) {
		t.Fatalf("percent usage = %d %s", status, body)
	}

	// Preview reads globalUsedPercent from the same snapshot: the 5h window is
	// saturated (100/100), so the decision blocks with the saturation reason.
	status, body = compatDo(t, http.MethodGet, base+"/preview?apiKeyId=key_self&poolId="+poolID, nil, adminAuth)
	if status != http.StatusOK || !strings.Contains(body, `"kind":"block"`) ||
		!strings.Contains(body, "Provider claude quota window is saturated") {
		t.Fatalf("preview after snapshot = %d %s", status, body)
	}

	// A fresh server over the same paths reads the persisted provider snapshot.
	restarted := NewServer(router.NewRouter(), quota.NewLimiter(), false)
	t.Cleanup(restarted.Close)
	restarted.SetConfigPaths(srv.cfgPath, srv.storePath)
	if err := restarted.Reload(); err != nil {
		t.Fatalf("restart reload: %v", err)
	}
	tsRestarted := httptest.NewServer(restarted.Handler())
	t.Cleanup(tsRestarted.Close)
	view = readSelfPercentView(t, tsRestarted.URL)
	if used, consumed, accountStatus, _ := accountWindow(view, 1, "5h"); accountStatus != "ok" ||
		used == nil || *used != 100 || consumed == nil || *consumed != 50 {
		t.Fatalf("restart account window = %+v", view.Pools[0].Accounts)
	}
}

// The account snapshot survives a restart after the provider endpoint is gone:
// a fresh reading inside the saturation TTL is served from the persistent
// store without probing upstream.
func TestProviderStateSnapshotPersistsAcrossRestart(t *testing.T) {
	stub := &providerStub{usageOK: true, fiveHour: 42, weekly: 7, models: []string{"claude-alpha"}}
	server := httptest.NewServer(stub.handler())
	srv, ts := newCompatServer(t, claudeProviderYAML(server.URL))
	base := ts.URL + "/api/quota"
	createClaudePool(t, base)
	if used, _, status, _ := accountWindow(readSelfPercentView(t, ts.URL), 1, "5h"); status != "ok" || used == nil || *used != 42 {
		t.Fatalf("first snapshot = %v (%v)", used, status)
	}
	server.Close()

	restarted := NewServer(router.NewRouter(), quota.NewLimiter(), false)
	t.Cleanup(restarted.Close)
	restarted.SetConfigPaths(srv.cfgPath, srv.storePath)
	if err := restarted.Reload(); err != nil {
		t.Fatalf("restart reload: %v", err)
	}
	tsRestarted := httptest.NewServer(restarted.Handler())
	t.Cleanup(tsRestarted.Close)
	if used, _, status, _ := accountWindow(readSelfPercentView(t, tsRestarted.URL), 1, "5h"); status != "ok" || used == nil || *used != 42 {
		t.Fatalf("persisted snapshot = %v (%v)", used, status)
	}
}

// Combo rows and the key-models list come from the synced provider model list:
// both models appear first, an upstream shrink prunes the removed one, and
// deleting the pool empties the list.
func TestProviderModelsDriveCombosAndKeyModels(t *testing.T) {
	stub := &providerStub{models: []string{"claude-alpha", "claude-beta"}}
	server := httptest.NewServer(stub.handler())
	defer server.Close()
	srv, ts := newCompatServer(t, claudeProviderYAML(server.URL))
	base := ts.URL + "/api/quota"
	poolID := createClaudePool(t, base)

	for _, model := range []string{"claude-alpha", "claude-beta"} {
		if _, ok := srv.comboStore.GetByName("qtSd/claudeshare/claude/" + model); !ok {
			t.Fatalf("combo for %s missing", model)
		}
	}
	// The list is the synced one, not the static registry: a registry model the
	// stub never returned must not mint a combo.
	for _, combo := range srv.comboStore.List() {
		if strings.Contains(combo.Name, "gpt-") || strings.Contains(combo.Name, "claude-3-5") {
			t.Fatalf("registry model leaked into combos: %s", combo.Name)
		}
	}

	// Grant the key the pool scope; reload re-syncs combos from the same list.
	current, err := os.ReadFile(srv.cfgPath)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	granted := strings.Replace(string(current), "    is_active: true\n",
		"    is_active: true\n    allowed_quotas: [\""+poolID+"\"]\n", 1)
	writeServerConfig(t, srv.cfgPath, granted)
	if err := srv.Reload(); err != nil {
		t.Fatalf("reload: %v", err)
	}
	status, body := compatDo(t, http.MethodGet, base+"/keys/key_self/models", nil, adminAuth)
	if status != http.StatusOK || !strings.Contains(body, "qtSd/claudeshare/claude/claude-alpha") ||
		!strings.Contains(body, "qtSd/claudeshare/claude/claude-beta") {
		t.Fatalf("key models = %d %s", status, body)
	}
	if status, _ := compatDo(t, http.MethodGet, base+"/keys/missing/models", nil, adminAuth); status != http.StatusNotFound {
		t.Fatalf("unknown key = %d", status)
	}
	if status, _ := compatDo(t, http.MethodGet, base+"/keys/key_self/models", nil, nil); status != http.StatusUnauthorized {
		t.Fatalf("unauth key models = %d", status)
	}

	// The upstream list shrinks; a pool update re-syncs and prunes the removed id.
	stub.setModels([]string{"claude-alpha"})
	if status, body := compatDo(t, http.MethodPatch, base+"/pools/"+poolID,
		strings.NewReader(`{"memberBreakdown":true}`), adminAuth); status != http.StatusOK {
		t.Fatalf("patch pool = %d %s", status, body)
	}
	if _, ok := srv.comboStore.GetByName("qtSd/claudeshare/claude/claude-beta"); ok {
		t.Fatalf("removed upstream model kept its combo")
	}
	if _, ok := srv.comboStore.GetByName("qtSd/claudeshare/claude/claude-alpha"); !ok {
		t.Fatalf("kept upstream model lost its combo")
	}

	// Deleting the pool prunes the rest; the key then sees an empty list.
	if status, _ := compatDo(t, http.MethodDelete, base+"/pools/"+poolID, nil, adminAuth); status != http.StatusNoContent {
		t.Fatalf("delete pool = %d", status)
	}
	status, body = compatDo(t, http.MethodGet, base+"/keys/key_self/models", nil, adminAuth)
	if status != http.StatusOK || !strings.Contains(body, `"models":[]`) {
		t.Fatalf("models after delete = %d %s", status, body)
	}
	if status, _ := compatDo(t, http.MethodGet, base+"/preview?apiKeyId=key_self&poolId="+poolID+"&estimatedRequests=-1", nil, adminAuth); status != http.StatusBadRequest {
		t.Fatalf("preview validation = %d", status)
	}
}
