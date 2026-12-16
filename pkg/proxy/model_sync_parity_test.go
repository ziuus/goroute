package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/ziuus/goroute/pkg/providers"
	"github.com/ziuus/goroute/pkg/quota"
	"github.com/ziuus/goroute/pkg/router"
)

type modelSyncProvider struct {
	id     string
	mu     sync.Mutex
	models []string
}

func (p *modelSyncProvider) ID() string      { return p.id }
func (p *modelSyncProvider) Type() string    { return "stub" }
func (p *modelSyncProvider) IsHealthy() bool { return true }
func (p *modelSyncProvider) ChatCompletion(context.Context, *providers.ChatRequest) (io.ReadCloser, bool, int, error) {
	return nil, false, 501, nil
}
func (p *modelSyncProvider) Embeddings(context.Context, *providers.EmbeddingRequest) (*providers.EmbeddingResponse, error) {
	return nil, nil
}
func (p *modelSyncProvider) Models(context.Context) ([]providers.ModelInfo, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]providers.ModelInfo, 0, len(p.models))
	for _, id := range p.models {
		out = append(out, providers.ModelInfo{ID: id, Object: "model"})
	}
	return out, nil
}
func (p *modelSyncProvider) setModels(models []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.models = append([]string(nil), models...)
}

func TestModelSyncParityLoopAndPrune(t *testing.T) {
	r := router.NewRouter()
	provider := &modelSyncProvider{id: "syncprov", models: []string{"model-a", "model-b"}}
	r.RegisterProvider(provider)
	srv := NewServer(r, quota.NewLimiter(), false)

	models, saved, pruned, err := srv.SyncProviderModels(context.Background(), "syncprov")
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 || saved < 1 {
		t.Fatalf("first sync = %v saved=%d pruned=%d", models, saved, pruned)
	}

	provider.setModels([]string{" ", ""})
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/providers/syncprov/sync-models", nil))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("empty catalog returned %d: %s", rec.Code, rec.Body)
	}

	// The second model should still be available to prune after an empty sync.
	provider.setModels([]string{" model-a ", "model-a"})
	models, saved, pruned, err = srv.SyncProviderModels(context.Background(), "syncprov")
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 1 || pruned < 1 {
		t.Fatalf("shrink sync = %v saved=%d pruned=%d", models, saved, pruned)
	}

	// Persistent 6-hour scheduler starts and stops without blocking.
	ctx, cancel := context.WithCancel(context.Background())
	srv.StartModelSyncScheduler(ctx, 0) // disabled
	cancel()
	srv.StartModelSyncScheduler(ctx, 1) // enabled but canceled immediately
	cancel()
}
