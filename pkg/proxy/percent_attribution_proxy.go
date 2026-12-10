package proxy

import (
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/ziuus/goroute/pkg/quota"
)

func parsePercentResetAt(raw string) *int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if n > 1e12 {
			v := n
			return &v
		}
		if n > 0 {
			v := time.Now().Add(time.Duration(n) * time.Second).UnixMilli()
			return &v
		}
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		v := t.UnixMilli()
		return &v
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		v := t.UnixMilli()
		return &v
	}
	return nil
}

func splitExternalUsageProxy(external, limit float64, weights []float64) (float64, []float64) {
	sanitized := make([]float64, len(weights))
	totalWeight := 0.0
	for i, w := range weights {
		if w > 0 && !math.IsNaN(w) && !math.IsInf(w, 0) {
			sanitized[i] = w
			totalWeight += w
		}
	}
	if totalWeight <= 0 {
		for i := range sanitized {
			sanitized[i] = 100 / float64(len(weights))
		}
		totalWeight = 100
	}
	unallocated := 0.0
	if limit > 0 {
		unallocated = (math.Max(0, 100-totalWeight) / 100) * limit
	}
	externalCharged := external - unallocated
	if externalCharged < 0 {
		externalCharged = 0
	}
	perKey := make([]float64, len(weights))
	if totalWeight > 0 {
		for i := range weights {
			perKey[i] = externalCharged * sanitized[i] / totalWeight
		}
	}
	return externalCharged, perKey
}

// percentAttributionResult computes the book-based attribution for one percent
// dimension. ok is false when there is no usable book.
func (s *Server) percentAttribution(pool quota.QuotaPool, connection, provider, window, apiKeyID string, limit float64, reading quota.ProviderWindow, now time.Time) (consumed, internal, external, externalCharged float64, internalByKey map[string]float64, externalByKey map[string]float64, consumedByKey map[string]float64, ok bool) {
	if s.percentLedger == nil {
		return 0, 0, 0, 0, nil, nil, nil, false
	}
	reset := parsePercentResetAt(reading.ResetAt)
	fetchedAt := now.UnixMilli()
	used := reading.Used
	snapshot := s.percentLedger.Read(pool.ID, connection, window)
	if snapshot.State == nil {
		return 0, 0, 0, 0, nil, nil, nil, false
	}
	newState, _ := quota.ApplyPercentReading(snapshot, used, reset, fetchedAt, now.UnixMilli(), snapshot.Counters)
	// usable check
	if newState.ResetAt != nil && *newState.ResetAt <= now.UnixMilli() {
		return 0, 0, 0, 0, nil, nil, nil, false
	}
	bookSnap := snapshot
	bookSnap.State = &newState
	attr := quota.AttributePercentBook(bookSnap, 1000)
	// scale
	internal = attr.Internal * limit
	external = attr.External * limit
	weights := make([]float64, len(pool.Allocations))
	for i, a := range pool.Allocations {
		weights[i] = a.Weight
	}
	ec, perKey := splitExternalUsageProxy(external, limit, weights)
	externalCharged = ec
	consumedByKey = map[string]float64{}
	internalByKey = map[string]float64{}
	externalByKey = map[string]float64{}
	for i, a := range pool.Allocations {
		own := (attr.InternalByKey[a.APIKeyID]) * limit
		internalByKey[a.APIKeyID] = own
		externalByKey[a.APIKeyID] = perKey[i]
		consumedByKey[a.APIKeyID] = own + perKey[i]
	}
	consumed = consumedByKey[apiKeyID]
	ok = true
	// apply reading to store? For self-view we should not write? OmniRoute preview never writes.
	// For consistency, observe (write) in background? Skip to avoid mutation in read.
	_ = provider
	_ = window
	return
}
