package proxy

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

var adminAuth = map[string]string{
	"Authorization": "Bearer sk-goroute-test-key",
	"Content-Type":  "application/json",
}

func adminJSON(t *testing.T, method, url, body string) (int, string) {
	t.Helper()
	return compatDo(t, method, url, strings.NewReader(body), adminAuth)
}

// The quota-sharing admin group (OmniRoute /api/quota/pools and
// /api/quota/groups) creates pools that the key's /v1/me/quota view then
// serves: create, update and delete through the API are visible to the key.
func TestQuotaPoolAdminParity(t *testing.T) {
	configYAML := strings.Replace(compatTwoKeysYAML, "providers: []\n",
		"providers:\n  - id: openai\n    type: openai\n    base_url: https://api.openai.com/v1\n    api_key: sk-up\n", 1)
	_, ts := newCompatServer(t, configYAML)
	base := ts.URL + "/api/quota"

	// Management auth: every route rejects an unauthenticated caller.
	if status, _ := compatDo(t, http.MethodGet, base+"/pools", nil, nil); status != http.StatusUnauthorized {
		t.Errorf("unauthenticated list = %d", status)
	}

	status, body := compatDo(t, http.MethodGet, base+"/pools", nil, adminAuth)
	if status != http.StatusOK || !strings.Contains(body, `"pools":[]`) || !strings.Contains(body, `"total":0`) {
		t.Fatalf("empty list = %d %s", status, body)
	}

	// Validation never reaches the store.
	for _, invalid := range []string{
		`{"connectionId":"openai"}`,
		`{"connectionId":"openai","name":""}`,
		`{"connectionId":"openai","name":"Shared","connectionIds":["other"],"allocations":[]}`,
		`{"connectionId":"openai","name":"Shared","allocations":[{"apiKeyId":"key_self","weight":101,"policy":"hard"}]}`,
		`{"connectionId":"openai","name":"Shared","allocations":[{"apiKeyId":"key_self","weight":10,"policy":"nope"}]}`,
		`{"connectionId":"openai","name":"Shared","borrowMode":"nope"}`,
		`not-json`,
	} {
		if status, _ := adminJSON(t, http.MethodPost, base+"/pools", invalid); status != http.StatusBadRequest {
			t.Errorf("invalid create %s = %d", invalid, status)
		}
	}

	status, body = adminJSON(t, http.MethodPost, base+"/pools",
		`{"connectionId":"openai","name":"Shared OpenAI","groupIds":[],"allocations":[{"apiKeyId":"key_self","weight":100,"policy":"hard","capValue":500,"capUnit":"requests"}]}`)
	if status != http.StatusCreated || !strings.Contains(body, `"borrowMode":"saturation"`) ||
		!strings.Contains(body, `"connectionIds":["openai"]`) || !strings.Contains(body, `"capValue":500`) {
		t.Fatalf("create = %d %s", status, body)
	}
	var created struct {
		Pool struct {
			ID          string `json:"id"`
			GroupID     string `json:"groupId"`
			CreatedAt   string `json:"createdAt"`
			Allocations []struct {
				APIKeyID string `json:"apiKeyId"`
			} `json:"allocations"`
		} `json:"pool"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil || created.Pool.ID == "" ||
		created.Pool.GroupID != "group-demo" || created.Pool.CreatedAt == "" || len(created.Pool.Allocations) != 1 {
		t.Fatalf("created pool = %s (%v)", body, err)
	}
	poolID := created.Pool.ID

	// ensure=true reuses the same pool instead of duplicating it.
	status, body = adminJSON(t, http.MethodPost, base+"/pools?ensure=true",
		`{"connectionId":"openai","name":"Shared OpenAI","allocations":[{"apiKeyId":"key_self","weight":100,"policy":"hard"}]}`)
	if status != http.StatusOK || !strings.Contains(body, `"created":false`) || !strings.Contains(body, poolID) {
		t.Fatalf("ensure = %d %s", status, body)
	}

	status, body = compatDo(t, http.MethodGet, base+"/pools?limit=1&offset=0", nil, adminAuth)
	if status != http.StatusOK || !strings.Contains(body, `"total":1`) || !strings.Contains(body, poolID) {
		t.Errorf("list = %d %s", status, body)
	}
	if status, body = compatDo(t, http.MethodGet, base+"/pools?offset=5", nil, adminAuth); status != http.StatusOK ||
		!strings.Contains(body, `"pools":[]`) {
		t.Errorf("offset list = %d %s", status, body)
	}

	// PATCH renames, adds the second key and switches the pool to consent.
	status, body = adminJSON(t, http.MethodPatch, base+"/pools/"+poolID,
		`{"name":"Shared Renamed","borrowMode":"consent","memberBreakdown":true,`+
			`"allocations":[{"apiKeyId":"key_self","weight":60,"policy":"hard","capValue":500,"capUnit":"requests"},`+
			`{"apiKeyId":"key_other","weight":40,"policy":"hard"}]}`)
	if status != http.StatusOK || !strings.Contains(body, "Shared Renamed") ||
		!strings.Contains(body, `"borrowMode":"consent"`) || !strings.Contains(body, `"memberBreakdown":true`) {
		t.Fatalf("patch = %d %s", status, body)
	}
	if status, _ = adminJSON(t, http.MethodPatch, base+"/pools/missing", `{"name":"x"}`); status != http.StatusNotFound {
		t.Errorf("patch missing = %d", status)
	}

	// The self-service view now reflects the stored pool, its share and total.
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/me/quota/openai", nil, selfAuth)
	if status != http.StatusOK {
		t.Fatalf("self view = %d %s", status, body)
	}
	var view struct {
		Pools []struct {
			Ref            string  `json:"ref"`
			Name           string  `json:"name"`
			BorrowMode     string  `json:"borrowMode"`
			LendingPercent int     `json:"lendingPercent"`
			LendingActive  bool    `json:"lendingActive"`
			Weight         float64 `json:"weight"`
			Cap            struct {
				Unit  string  `json:"unit"`
				Value float64 `json:"value"`
			} `json:"cap"`
			Dimensions []struct {
				Limit float64 `json:"limit"`
				Total struct {
					Used int `json:"used"`
				} `json:"total"`
				YourShare struct {
					FairShare      float64  `json:"fairShare"`
					Consumed       float64  `json:"consumed"`
					BorrowAvailble *float64 `json:"borrowAvailable"`
				} `json:"yourShare"`
			} `json:"dimensions"`
			Accounts []any `json:"accounts"`
		} `json:"pools"`
		Blocks struct {
			Schedules []struct {
				Pool  string `json:"pool"`
				State string `json:"state"`
			} `json:"schedules"`
		} `json:"blocks"`
	}
	if err := json.Unmarshal([]byte(body), &view); err != nil {
		t.Fatalf("view body %s: %v", body, err)
	}
	if len(view.Pools) != 1 {
		t.Fatalf("view pools = %s", body)
	}
	pool := view.Pools[0]
	if pool.Name != "Shared Renamed" || pool.BorrowMode != "consent" || pool.Weight != 60 ||
		pool.Cap.Unit != "requests" || pool.Cap.Value != 500 || len(pool.Accounts) != 1 {
		t.Errorf("self pool = %+v", pool)
	}
	if len(pool.Dimensions) != 1 || pool.Dimensions[0].Limit != 3600 ||
		pool.Dimensions[0].YourShare.FairShare != 2160 {
		t.Errorf("self dimension = %+v", pool.Dimensions)
	}

	// The second key sees the same pool under a different ref and weight.
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/me/quota/openai", nil,
		map[string]string{"Authorization": "Bearer sk-goroute-other-key"})
	if status != http.StatusOK || !strings.Contains(body, `"weight":40`) {
		t.Fatalf("other key view = %d %s", status, body)
	}
	var otherView struct {
		Pools []struct {
			Ref string `json:"ref"`
		} `json:"pools"`
	}
	_ = json.Unmarshal([]byte(body), &otherView)
	if len(otherView.Pools) != 1 || otherView.Pools[0].Ref == pool.Ref {
		t.Errorf("other pool ref = %+v (self %s)", otherView, pool.Ref)
	}

	// The other key lends half its idle share, then this key's view reports it.
	status, body = compatDo(t, http.MethodPatch, ts.URL+"/v1/me/quota/openai",
		strings.NewReader(`{"pool":"`+otherView.Pools[0].Ref+`","lendingPercent":50}`),
		map[string]string{"Authorization": "Bearer sk-goroute-other-key", "Content-Type": "application/json"})
	if status != http.StatusOK || !strings.Contains(body, `"lendingActive":true`) {
		t.Fatalf("other lending = %d %s", status, body)
	}

	// Consent lending is persisted on the allocation and reflected back.
	status, body = compatDo(t, http.MethodPatch, ts.URL+"/v1/me/quota/openai",
		strings.NewReader(`{"pool":"`+pool.Ref+`","lendingPercent":50}`),
		map[string]string{"Authorization": "Bearer sk-goroute-test-key", "Content-Type": "application/json"})
	if status != http.StatusOK || !strings.Contains(body, `"lendingPercent":50`) ||
		!strings.Contains(body, `"lendingActive":true`) || !strings.Contains(body, `"borrowAvailable":720`) {
		t.Fatalf("lending consent = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodPatch, ts.URL+"/v1/me/quota/openai",
		strings.NewReader(`{"pool":"`+pool.Ref+`","lendingPercent":0}`),
		map[string]string{"Authorization": "Bearer sk-goroute-test-key", "Content-Type": "application/json"})
	if status != http.StatusOK || !strings.Contains(body, `"lendingPercent":0`) {
		t.Fatalf("lending withdraw = %d %s", status, body)
	}

	// Pool schedules are the view's blocks.
	status, body = adminJSON(t, http.MethodPut, base+"/pools/"+poolID+"/schedules",
		`{"schedules":[{"label":"Weekday hours","days":[1,2,3,4,5],"startMinute":0,"endMinute":1440,"mode":"allow"}]}`)
	if status != http.StatusOK || !strings.Contains(body, "Weekday hours") {
		t.Fatalf("schedules put = %d %s", status, body)
	}
	if status, _ = adminJSON(t, http.MethodPut, base+"/pools/"+poolID+"/schedules", `{"schedules":[{"days":[]}]}`); status != http.StatusBadRequest {
		t.Errorf("invalid schedule = %d", status)
	}
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/me/quota/openai", nil, selfAuth)
	if !strings.Contains(body, `"schedules":[{"budget"`) || !strings.Contains(body, pool.Ref) {
		t.Errorf("blocks = %s", body)
	}

	// Sibling pool routes.
	status, body = compatDo(t, http.MethodGet, base+"/pools/"+poolID+"/usage", nil, adminAuth)
	if status != http.StatusOK || !strings.Contains(body, `"poolId":"`+poolID+`"`) || !strings.Contains(body, `"dimensions":[]`) {
		t.Errorf("usage = %d %s", status, body)
	}
	status, body = compatDo(t, http.MethodGet, base+"/pools/"+poolID+"/log?limit=10", nil, adminAuth)
	if status != http.StatusOK || !strings.Contains(body, `"events":[]`) {
		t.Errorf("log = %d %s", status, body)
	}
	if status, _ = compatDo(t, http.MethodGet, base+"/pools/missing/usage", nil, adminAuth); status != http.StatusNotFound {
		t.Errorf("missing usage = %d", status)
	}

	// Groups: create, list, rename, refusal to delete while in use.
	status, body = adminJSON(t, http.MethodPost, base+"/groups", `{"name":"Team A"}`)
	if status != http.StatusCreated {
		t.Fatalf("create group = %d %s", status, body)
	}
	var group struct {
		Group struct {
			ID string `json:"id"`
		} `json:"group"`
	}
	_ = json.Unmarshal([]byte(body), &group)
	status, body = compatDo(t, http.MethodGet, base+"/groups", nil, adminAuth)
	if status != http.StatusOK || !strings.Contains(body, "Team A") {
		t.Errorf("groups = %d %s", status, body)
	}
	if status, body = adminJSON(t, http.MethodPatch, base+"/groups/"+group.Group.ID, `{"name":"Team B"}`); status != http.StatusOK ||
		!strings.Contains(body, "Team B") {
		t.Errorf("rename group = %d %s", status, body)
	}
	if status, _ = adminJSON(t, http.MethodDelete, base+"/groups/group-demo", ``); status != http.StatusConflict {
		t.Errorf("protected group = %d", status)
	}
	if status, _ = adminJSON(t, http.MethodDelete, base+"/groups/missing", ``); status != http.StatusNotFound {
		t.Errorf("missing group = %d", status)
	}
	// Move the pool into the group, then the group cannot be deleted.
	adminJSON(t, http.MethodPatch, base+"/pools/"+poolID, `{"groupId":"`+group.Group.ID+`"}`)
	if status, _ = adminJSON(t, http.MethodDelete, base+"/groups/"+group.Group.ID, ``); status != http.StatusConflict {
		t.Errorf("group in use = %d", status)
	}

	// Delete the pool: the key's view drops it and the pool route 404s.
	if status, _ = adminJSON(t, http.MethodDelete, base+"/pools/"+poolID, ``); status != http.StatusNoContent {
		t.Fatalf("delete pool = %d", status)
	}
	if status, _ = compatDo(t, http.MethodGet, base+"/pools/"+poolID, nil, adminAuth); status != http.StatusNotFound {
		t.Errorf("deleted pool = %d", status)
	}
	status, body = compatDo(t, http.MethodGet, ts.URL+"/v1/me/quota/openai", nil, selfAuth)
	if status != http.StatusOK || !strings.Contains(body, `"pools":[]`) {
		t.Errorf("view after delete = %d %s", status, body)
	}
	if status, _ = adminJSON(t, http.MethodDelete, base+"/pools/"+poolID, ``); status != http.StatusNotFound {
		t.Errorf("delete twice = %d", status)
	}
}
