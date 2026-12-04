package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ziuus/goroute/pkg/quota"
	"github.com/ziuus/goroute/pkg/router"
	"github.com/ziuus/goroute/pkg/storage"
)

func TestNewEndpoints(t *testing.T) {
	r := router.NewRouter()
	limiter := quota.NewLimiter()
	srv := NewServer(r, limiter, false)

	handler := srv.Handler()

	// 1. GET /api/oauth/cliproxy-import
	req := httptest.NewRequest(http.MethodGet, "/api/oauth/cliproxy-import", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("cliproxy-import GET failed with status %d: %s", w.Code, w.Body.String())
	}

	// 2. POST /api/usage/budget
	bReq := storage.DomainBudget{
		APIKeyID:         "test-api-key",
		DailyLimitUSD:    10.0,
		WeeklyLimitUSD:   50.0,
		MonthlyLimitUSD:  200.0,
		WarningThreshold: 0.8,
		ResetInterval:    "daily",
	}
	body, _ := json.Marshal(bReq)
	req = httptest.NewRequest(http.MethodPost, "/api/usage/budget", bytes.NewReader(body))
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("usage budget POST failed with status %d: %s", w.Code, w.Body.String())
	}

	// 3. GET /api/usage/budget?apiKeyId=test-api-key
	req = httptest.NewRequest(http.MethodGet, "/api/usage/budget?apiKeyId=test-api-key", nil)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("usage budget GET failed with status %d: %s", w.Code, w.Body.String())
	}

	// 4. GET /api/usage/budget/bulk
	req = httptest.NewRequest(http.MethodGet, "/api/usage/budget/bulk", nil)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("usage budget bulk GET failed with status %d: %s", w.Code, w.Body.String())
	}

	// 5. GET & POST /api/admin/concurrency
	req = httptest.NewRequest(http.MethodGet, "/api/admin/concurrency", nil)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("admin concurrency GET failed: %d", w.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/admin/concurrency?action=reset-semaphores", nil)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("admin concurrency POST failed: %d", w.Code)
	}

	// 6. POST /api/webhooks/validate-url
	vBody := []byte(`{"url":"https://api.github.com/webhook"}`)
	req = httptest.NewRequest(http.MethodPost, "/api/webhooks/validate-url", bytes.NewReader(vBody))
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("webhook validate url POST failed: %d", w.Code)
	}

	// 7. GET /api/auth/status
	req = httptest.NewRequest(http.MethodGet, "/api/auth/status", nil)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("auth status GET failed: %d", w.Code)
	}

	// 8. GET /api/version-manager/status
	req = httptest.NewRequest(http.MethodGet, "/api/version-manager/status", nil)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("version manager status GET failed: %d", w.Code)
	}

	// 9. Ollama /api/tags & /api/version
	req = httptest.NewRequest(http.MethodGet, "/api/tags", nil)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("ollama /api/tags failed: %d", w.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/version", nil)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("ollama /api/version failed: %d", w.Code)
	}

	// 10. Provider direct /api/v1/providers/openai/models
	req = httptest.NewRequest(http.MethodGet, "/api/v1/providers/openai/models", nil)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("provider direct models failed: %d", w.Code)
	}

	// 11. VS Code tokenized path rewrite: /api/v1/vscode/token-abc-123/api/tags
	req = httptest.NewRequest(http.MethodGet, "/api/v1/vscode/token-abc-123/api/tags", nil)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("vscode tokenized path failed: %d", w.Code)
	}
	if req.Header.Get("Authorization") != "Bearer token-abc-123" {
		t.Errorf("expected token in Authorization header, got %s", req.Header.Get("Authorization"))
	}

	// 12. GET /api/db-backups
	req = httptest.NewRequest(http.MethodGet, "/api/db-backups", nil)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("db-backups GET failed: %d", w.Code)
	}

	// 13. GET /api/free-models & /api/free-tier/summary
	req = httptest.NewRequest(http.MethodGet, "/api/free-models", nil)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("free-models GET failed: %d", w.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/free-tier/summary", nil)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("free-tier summary GET failed: %d", w.Code)
	}

	// 14. Chaos testing /api/chaos/config & /api/chaos/run
	req = httptest.NewRequest(http.MethodGet, "/api/chaos/config", nil)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("chaos config GET failed: %d", w.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/chaos/run", bytes.NewReader([]byte(`{"task":"Test chaos"}`)))
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("chaos run POST failed: %d", w.Code)
	}
}

func TestSyncModelsEndpointAndScheduler(t *testing.T) {
	r := router.NewRouter()
	r.RegisterProvider(&dummyProvider{id: "test-sync-prov"})
	limiter := quota.NewLimiter()
	srv := NewServer(r, limiter, false)
	handler := srv.Handler()

	// Unknown provider returns 404
	req := httptest.NewRequest(http.MethodPost, "/api/providers/missing-prov/sync-models", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown provider, got %d", w.Code)
	}

	// Registered provider syncs models cleanly
	req = httptest.NewRequest(http.MethodPost, "/api/providers/test-sync-prov/sync-models", nil)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for sync-models, got %d: %s", w.Code, w.Body.String())
	}

	var resp map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("invalid json response: %v", err)
	}
	if resp["status"] != "ok" {
		t.Fatalf("expected status ok, got %v", resp["status"])
	}
	if count, ok := resp["count"].(float64); !ok || count < 1 {
		t.Fatalf("expected at least 1 synced model, got %v", resp["count"])
	}
	if _, ok := resp["pruned_count"]; !ok {
		t.Fatalf("expected pruned_count field in sync-models response")
	}
}
