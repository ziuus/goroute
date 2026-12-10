package proxy

import (
	"net/http"
	"testing"
)

func TestManagementAuthParityTokens(t *testing.T) {
	t.Setenv("GOROUTE_CLI_TOKEN", "cli-parity-token")
	t.Setenv("GOROUTE_DASHBOARD_TOKEN", "dashboard-parity-token")

	_, ts := newCompatServer(t, compatTwoKeysYAML)
	base := ts.URL + "/api/quota/pools"

	// Virtual key still works.
	status, _ := compatDo(t, http.MethodGet, base, nil, adminAuth)
	if status != http.StatusOK {
		t.Fatalf("virtual key = %d", status)
	}

	// CLI token via header.
	cliHeaders := map[string]string{"X-CLI-Token": "cli-parity-token"}
	status, _ = compatDo(t, http.MethodGet, base, nil, cliHeaders)
	if status != http.StatusOK {
		t.Fatalf("cli header = %d", status)
	}

	// Dashboard session via cookie.
	req, _ := http.NewRequest(http.MethodGet, base, nil)
	req.Header.Set("Cookie", "goroute_session=dashboard-parity-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("dashboard cookie = %d", resp.StatusCode)
	}

	// Unauthenticated still rejected.
	status, _ = compatDo(t, http.MethodGet, base, nil, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated = %d", status)
	}

	// Wrong token rejected.
	wrongHeaders := map[string]string{"X-CLI-Token": "wrong"}
	status, _ = compatDo(t, http.MethodGet, base, nil, wrongHeaders)
	if status != http.StatusUnauthorized {
		t.Fatalf("wrong cli token = %d", status)
	}
}
