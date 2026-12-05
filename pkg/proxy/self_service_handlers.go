package proxy

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/ziuus/goroute/pkg/catalog"
	"github.com/ziuus/goroute/pkg/config"
	"github.com/ziuus/goroute/pkg/quota"
	"github.com/ziuus/goroute/pkg/storage"
)

// ─── self-service (/v1/me/*) ─────────────────────────────────────────────────
//
// These ports follow OmniRoute's self-service contracts
// (src/server/selfService/*.ts, src/lib/usage/apiKeySelfService.ts,
// src/lib/quota/selfView.ts) but read GoRoute's own stores: request logs carry
// the calling key and client session, and spend is priced from the ledger's
// model table. OmniRoute's rows come from its SQLite usage history; GoRoute
// keeps the same fields in its request log.

var selfUsageRanges = map[string]time.Duration{
	"1d": 24 * time.Hour, "7d": 7 * 24 * time.Hour,
	"30d": 30 * 24 * time.Hour, "90d": 90 * 24 * time.Hour,
}

const selfUsageMaxPairs = 50

type selfTokens struct {
	Input         int `json:"input"`
	Output        int `json:"output"`
	CacheRead     int `json:"cacheRead"`
	CacheCreation int `json:"cacheCreation"`
	Reasoning     int `json:"reasoning"`
	Total         int `json:"total"`
}

type selfSummaryTokens struct {
	Input         int `json:"inputTokens"`
	Output        int `json:"outputTokens"`
	CacheRead     int `json:"cacheReadTokens"`
	CacheCreation int `json:"cacheCreationTokens"`
	Reasoning     int `json:"reasoningTokens"`
	Total         int `json:"totalTokens"`
}

type selfAggregate struct {
	Requests   int
	Tokens     selfTokens
	CostUSD    float64
	Unpriced   int
	Successes  int
	LatencySum int64
	First      time.Time
	Last       time.Time
	Models     map[string]struct{}
}

func (a *selfAggregate) add(entry RequestLog) {
	a.Requests++
	a.Tokens.Input += entry.InputTokens
	a.Tokens.Output += entry.OutputTokens
	a.Tokens.Total = a.Tokens.Input + a.Tokens.Output
	if entry.StatusCode >= 200 && entry.StatusCode < 400 {
		a.Successes++
	}
	a.LatencySum += entry.DurationMs
	if cost, ok := quota.EstimateCost(entry.Model, entry.InputTokens, entry.OutputTokens); ok {
		a.CostUSD += cost
	} else if entry.InputTokens > 0 || entry.OutputTokens > 0 {
		a.Unpriced++
	}
	if a.First.IsZero() || entry.Timestamp.Before(a.First) {
		a.First = entry.Timestamp
	}
	if entry.Timestamp.After(a.Last) {
		a.Last = entry.Timestamp
	}
	if a.Models == nil {
		a.Models = map[string]struct{}{}
	}
	a.Models[entry.Model] = struct{}{}
}

func (a *selfAggregate) successRate() float64 {
	if a.Requests == 0 {
		return 0
	}
	return roundTo(float64(a.Successes)*100/float64(a.Requests), 2)
}

func (a *selfAggregate) avgLatency() float64 {
	if a.Requests == 0 {
		return 0
	}
	return roundTo(float64(a.LatencySum)/float64(a.Requests), 2)
}

func roundTo(value float64, places int) float64 {
	factor := math.Pow(10, float64(places))
	return math.Round(value*factor) / factor
}

func isoOrNull(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func utcDayWindow(now time.Time) (time.Time, time.Time) {
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	return start, start.AddDate(0, 0, 1)
}

func utcISOWeekWindow(now time.Time) (time.Time, time.Time) {
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	offset := (int(day.Weekday()) + 6) % 7
	start := day.AddDate(0, 0, -offset)
	return start, start.AddDate(0, 0, 7)
}

func utcMonthWindow(now time.Time) (time.Time, time.Time) {
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	return start, start.AddDate(0, 1, 0)
}

func inWindow(entry RequestLog, start, end time.Time) bool {
	return !entry.Timestamp.Before(start) && (end.IsZero() || entry.Timestamp.Before(end))
}

func selfKeyLogs(keyID string) []RequestLog {
	return RecentLogsForKey(keyID, 0)
}

// selfRetention reports the store's own retention horizon, which is the age of
// the oldest request still retained (OmniRoute reports its configured usage
// retention here).
func selfRetention(logs []RequestLog, now time.Time) (time.Time, int) {
	oldest := now
	for _, entry := range logs {
		if entry.Timestamp.Before(oldest) {
			oldest = entry.Timestamp
		}
	}
	days := int(math.Ceil(now.Sub(oldest).Hours() / 24))
	return oldest, days
}

func (s *Server) handleSelfStatus(w http.ResponseWriter, r *http.Request) {
	key, ok := s.requireSelfService(w, r)
	if !ok {
		return
	}
	now := time.Now().UTC()
	logs := selfKeyLogs(key.ID)
	monthStartAt, monthReset := utcMonthWindow(now)
	dayStartAt, dayReset := utcDayWindow(now)
	weekStartAt, weekReset := utcISOWeekWindow(now)

	monthAgg := &selfAggregate{}
	dayAgg := &selfAggregate{}
	weekAgg := &selfAggregate{}
	for _, entry := range logs {
		if inWindow(entry, monthStartAt, monthReset) {
			monthAgg.add(entry)
		}
		if inWindow(entry, dayStartAt, dayReset) {
			dayAgg.add(entry)
		}
		if inWindow(entry, weekStartAt, weekReset) {
			weekAgg.add(entry)
		}
	}

	// Budget configuration is real store data; spend is priced from the log.
	period := "monthly"
	used := monthAgg.CostUSD
	limit := 0.0
	warning := 0.0
	periodStartAt, resetAt := monthStartAt, monthReset
	var summary storage.BudgetSummary
	if db := storage.GetDB(); db != nil {
		if got, err := db.GetCostSummary(key.ID); err == nil {
			summary = got
			if summary.WarningThreshold > 0 {
				warning = summary.WarningThreshold
			}
			if summary.ActiveLimitUSD > 0 {
				switch summary.ResetInterval {
				case "daily", "weekly", "monthly":
					period = summary.ResetInterval
				}
				limit = roundTo(summary.ActiveLimitUSD, 6)
				switch period {
				case "daily":
					used, periodStartAt, resetAt = dayAgg.CostUSD, dayStartAt, dayReset
				case "weekly":
					used, periodStartAt, resetAt = weekAgg.CostUSD, weekStartAt, weekReset
				}
			}
		}
	}
	used = roundTo(used, 6)
	var limitValue, remaining, usedPercent, warningValue any
	if limit > 0 {
		remaining = roundTo(math.Max(limit-used, 0), 6)
		usedPercent = roundTo(used/limit*100, 2)
		limitValue = limit
		warningValue = warning
	}

	window := func(agg *selfAggregate, periodStart, reset time.Time) map[string]any {
		return map[string]any{
			"periodStartAt": periodStart.Format(time.RFC3339Nano),
			"resetAt":       reset.Format(time.RFC3339Nano),
			"costUsd":       roundTo(agg.CostUSD, 6),
			"listPriceUsd":  roundTo(agg.CostUSD, 6),
			"requests":      agg.Requests,
			"tokens":        agg.Tokens,
		}
	}

	compatJSONWithNoStore(w, http.StatusOK, map[string]any{
		"apiKey":      map[string]any{"id": key.ID, "name": key.Name},
		"generatedAt": now.Format(time.RFC3339Nano),
		"usage": map[string]any{
			"cost": map[string]any{
				"period":           period,
				"currency":         "USD",
				"usedUsd":          used,
				"limitUsd":         limitValue,
				"remainingUsd":     remaining,
				"usedPercent":      usedPercent,
				"warningThreshold": warningValue,
				"resetAt":          resetAt.Format(time.RFC3339Nano),
				"periodStartAt":    periodStartAt.Format(time.RFC3339Nano),
				"costUsd":          used,
				"listPriceUsd":     used,
			},
			"tokens": map[string]any{
				"periodStartAt":       monthStartAt.Format(time.RFC3339Nano),
				"inputTokens":         monthAgg.Tokens.Input,
				"outputTokens":        monthAgg.Tokens.Output,
				"cacheReadTokens":     0,
				"cacheCreationTokens": 0,
				"reasoningTokens":     0,
				"totalTokens":         monthAgg.Tokens.Total,
			},
			"daily":  window(dayAgg, dayStartAt, dayReset),
			"weekly": window(weekAgg, weekStartAt, weekReset),
		},
		"limits": selfLimits(key, logs, now, summary),
	})
}

func (s *Server) handleSelfUsage(w http.ResponseWriter, r *http.Request) {
	key, ok := s.requireSelfService(w, r)
	if !ok {
		return
	}
	values := r.URL.Query()["range"]
	selected := "30d"
	if len(values) > 1 {
		compatPlainError(w, http.StatusBadRequest, "Invalid range")
		return
	}
	if len(values) == 1 {
		selected = values[0]
		if _, ok := selfUsageRanges[selected]; !ok {
			compatPlainError(w, http.StatusBadRequest, "Invalid range")
			return
		}
	}
	now := time.Now().UTC()
	from := now.Add(-selfUsageRanges[selected])
	logs := selfKeyLogs(key.ID)
	retained, retentionDays := selfRetention(logs, now)
	truncated := retained.After(from)
	coverageFrom := from
	if truncated {
		coverageFrom = retained
	}

	type bucket struct {
		date string
		selfAggregate
	}
	byDay := map[string]*bucket{}
	type modelBucket struct {
		date     string
		provider string
		model    string
		selfAggregate
	}
	byModel := map[string]*modelBucket{}
	byProvider := map[string]*selfAggregate{}
	dailyByModel := map[string]*modelBucket{}

	for _, entry := range logs {
		if entry.Timestamp.Before(from) {
			continue
		}
		date := entry.Timestamp.UTC().Format("2006-01-02")
		if byDay[date] == nil {
			byDay[date] = &bucket{date: date}
		}
		byDay[date].add(entry)

		pair := entry.Provider + "\x00" + entry.Model
		if byModel[pair] == nil {
			byModel[pair] = &modelBucket{provider: entry.Provider, model: entry.Model}
		}
		byModel[pair].add(entry)
		if byProvider[entry.Provider] == nil {
			byProvider[entry.Provider] = &selfAggregate{}
		}
		byProvider[entry.Provider].add(entry)
		dayKey := date + "\x00" + entry.Model
		if dailyByModel[dayKey] == nil {
			dailyByModel[dayKey] = &modelBucket{provider: entry.Provider, model: entry.Model}
		}
		dailyByModel[dayKey].add(entry)
	}

	dates := make([]string, 0, len(byDay))
	for date := range byDay {
		dates = append(dates, date)
	}
	sort.Strings(dates)
	daily := make([]map[string]any, 0, len(dates))
	total := &selfAggregate{}
	for _, date := range dates {
		agg := byDay[date]
		total.merge(&agg.selfAggregate)
		daily = append(daily, map[string]any{
			"date": date, "requests": agg.Requests,
			"promptTokens": agg.Tokens.Input, "completionTokens": agg.Tokens.Output,
			"totalTokens": agg.Tokens.Total, "costUsd": roundTo(agg.CostUSD, 6),
			"listPriceUsd": roundTo(agg.CostUSD, 6),
		})
	}

	dailyModels := make([]map[string]any, 0, len(dailyByModel))
	for _, item := range dailyByModel {
		dailyModels = append(dailyModels, map[string]any{
			"date": item.date, "model": item.model, "totalTokens": item.Tokens.Total,
			"costUsd": roundTo(item.CostUSD, 6), "listPriceUsd": roundTo(item.CostUSD, 6),
		})
	}
	sort.Slice(dailyModels, func(i, j int) bool {
		if dailyModels[i]["date"] == dailyModels[j]["date"] {
			return dailyModels[i]["model"].(string) < dailyModels[j]["model"].(string)
		}
		return dailyModels[i]["date"].(string) < dailyModels[j]["date"].(string)
	})

	pairs := make([]*modelBucket, 0, len(byModel))
	for _, item := range byModel {
		pairs = append(pairs, item)
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].Requests > pairs[j].Requests })
	truncatedPairs := len(pairs) > selfUsageMaxPairs
	if truncatedPairs {
		pairs = pairs[:selfUsageMaxPairs]
	}
	modelRows := make([]map[string]any, 0, len(pairs))
	for _, item := range pairs {
		modelRows = append(modelRows, map[string]any{
			"model": item.model, "provider": item.provider,
			"requests": item.Requests, "promptTokens": item.Tokens.Input,
			"completionTokens": item.Tokens.Output, "totalTokens": item.Tokens.Total,
			"costUsd": roundTo(item.CostUSD, 6), "listPriceUsd": roundTo(item.CostUSD, 6),
			"avgLatencyMs": item.avgLatency(), "successRatePct": item.successRate(),
			"lastUsed": isoOrNull(item.Last),
		})
	}

	providers := make([]*selfAggregate, 0, len(byProvider))
	names := make([]string, 0, len(byProvider))
	for name := range byProvider {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		providers = append(providers, byProvider[name])
	}
	providerRows := make([]map[string]any, 0, len(providers))
	for i, agg := range providers {
		providerRows = append(providerRows, map[string]any{
			"provider": names[i], "requests": agg.Requests,
			"promptTokens": agg.Tokens.Input, "completionTokens": agg.Tokens.Output,
			"totalTokens": agg.Tokens.Total, "costUsd": roundTo(agg.CostUSD, 6),
			"listPriceUsd": roundTo(agg.CostUSD, 6),
			"avgLatencyMs": agg.avgLatency(), "successRatePct": agg.successRate(),
		})
	}

	compatJSONWithNoStore(w, http.StatusOK, map[string]any{
		"range":       selected,
		"generatedAt": now.Format(time.RFC3339Nano),
		"coverage": map[string]any{
			"from": coverageFrom.Format(time.RFC3339Nano),
			"to":   now.Format(time.RFC3339Nano), "retentionDays": retentionDays,
			"truncatedByRetention": truncated,
		},
		"summary": map[string]any{
			"requests": total.Requests, "promptTokens": total.Tokens.Input,
			"completionTokens": total.Tokens.Output, "totalTokens": total.Tokens.Total,
			"costUsd": roundTo(total.CostUSD, 6), "listPriceUsd": roundTo(total.CostUSD, 6),
			"successfulRequests": total.Successes, "successRatePct": total.successRate(),
			"uniqueModels": len(total.Models), "avgLatencyMs": total.avgLatency(),
			"firstRequest": isoOrNull(total.First), "lastRequest": isoOrNull(total.Last),
		},
		"daily":            daily,
		"dailyByModel":     dailyModels,
		"byModel":          modelRows,
		"byModelTruncated": truncatedPairs,
		"byProvider":       providerRows,
	})
}

func (a *selfAggregate) merge(other *selfAggregate) {
	a.Requests += other.Requests
	a.Tokens.Input += other.Tokens.Input
	a.Tokens.Output += other.Tokens.Output
	a.Tokens.Total = a.Tokens.Input + a.Tokens.Output
	a.CostUSD += other.CostUSD
	a.Unpriced += other.Unpriced
	a.Successes += other.Successes
	a.LatencySum += other.LatencySum
	if !other.First.IsZero() && (a.First.IsZero() || other.First.Before(a.First)) {
		a.First = other.First
	}
	if other.Last.After(a.Last) {
		a.Last = other.Last
	}
	for model := range other.Models {
		if a.Models == nil {
			a.Models = map[string]struct{}{}
		}
		a.Models[model] = struct{}{}
	}
}

// selfLimits mirrors OmniRoute's normalized limit list: the enforcer's own
// window and comparison for the key's budget and RPM quota.
func selfLimits(key *config.VirtualKey, logs []RequestLog, now time.Time, summary storage.BudgetSummary) []map[string]any {
	limits := []map[string]any{}
	add := func(id, source, metric, window, scopeType string, scopeValue any, limit, used float64, start, reset time.Time) {
		remaining := math.Max(limit-used, 0)
		utilization := 0.0
		if limit > 0 {
			utilization = math.Min(used/limit, 1)
		}
		limits = append(limits, map[string]any{
			"id": id, "source": source, "metric": metric, "window": window,
			"scope": map[string]any{"type": scopeType, "value": scopeValue},
			"limit": limit, "used": roundTo(used, 6), "remaining": roundTo(remaining, 6),
			"utilization": roundTo(utilization, 6), "exceeded": used >= limit && limit > 0,
			"periodStartAt": start.Format(time.RFC3339Nano), "resetAt": reset.Format(time.RFC3339Nano),
		})
	}
	if summary.DailyLimitUSD > 0 {
		start, reset := utcDayWindow(now)
		used := 0.0
		for _, entry := range logs {
			if inWindow(entry, start, reset) {
				if cost, ok := quota.EstimateCost(entry.Model, entry.InputTokens, entry.OutputTokens); ok {
					used += cost
				}
			}
		}
		add("usage_limit:daily", "usage_limit", "usd", "daily", "global", nil, summary.DailyLimitUSD, used, start, reset)
	}
	if summary.WeeklyLimitUSD > 0 {
		start, reset := utcISOWeekWindow(now)
		used := 0.0
		for _, entry := range logs {
			if inWindow(entry, start, reset) {
				if cost, ok := quota.EstimateCost(entry.Model, entry.InputTokens, entry.OutputTokens); ok {
					used += cost
				}
			}
		}
		add("usage_limit:weekly", "usage_limit", "usd", "weekly", "global", nil, summary.WeeklyLimitUSD, used, start, reset)
	}
	if summary.MonthlyLimitUSD > 0 {
		start, reset := utcMonthWindow(now)
		used := 0.0
		for _, entry := range logs {
			if inWindow(entry, start, reset) {
				if cost, ok := quota.EstimateCost(entry.Model, entry.InputTokens, entry.OutputTokens); ok {
					used += cost
				}
			}
		}
		add("budget:monthly", "budget", "usd", "monthly", "global", nil, summary.MonthlyLimitUSD, used, start, reset)
	}
	if key.MaxRPM > 0 {
		start := now.Add(-time.Minute)
		used := 0.0
		for _, entry := range logs {
			if !entry.Timestamp.Before(start) {
				used++
			}
		}
		add("key_quota:rpm", "key_quota", "requests", "minute", "global", nil, float64(key.MaxRPM), used, start, now)
	}
	return limits
}

// ─── quota pools ─────────────────────────────────────────────────────────────

type selfQuotaPool struct {
	Ref            string           `json:"ref"`
	Name           string           `json:"name"`
	Provider       string           `json:"provider"`
	BorrowMode     string           `json:"borrowMode"`
	LendingPercent int              `json:"lendingPercent"`
	LendingUntil   any              `json:"lendingUntil"`
	LendingActive  bool             `json:"lendingActive"`
	Policy         string           `json:"policy"`
	Weight         float64          `json:"weight"`
	Cap            any              `json:"cap"`
	AccountVisible bool             `json:"accountVisible"`
	Dimensions     []map[string]any `json:"dimensions"`
	Accounts       []map[string]any `json:"accounts"`
}

func selfPoolRef(provider, account string) string {
	sum := sha1.Sum([]byte("goroute-pool\x00" + provider + "\x00" + account))
	return "qpr_" + hex.EncodeToString(sum[:16])
}

func selfProviderSegment(value string) (string, bool) {
	segment := strings.ToLower(strings.TrimSpace(value))
	if segment == "" || len(segment) > 64 {
		return "", false
	}
	for i, r := range segment {
		valid := r >= 'a' && r <= 'z' || r >= '0' && r <= '9' ||
			r == '.' || r == '_' || r == '-'
		if i == 0 && !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9') {
			return "", false
		}
		if !valid {
			return "", false
		}
	}
	return segment, true
}

func selfKeyAllowsProvider(key *config.VirtualKey, providerID, alias string) bool {
	if len(key.AllowedModels) == 0 {
		return true
	}
	for _, allowed := range key.AllowedModels {
		name := strings.ToLower(allowed)
		if name == providerID || name == strings.ToLower(alias) ||
			strings.HasPrefix(name, providerID+"/") ||
			(alias != "" && strings.HasPrefix(name, strings.ToLower(alias)+"/")) {
			return true
		}
	}
	return false
}

// buildSelfQuotaView is OmniRoute's selfQuotaResponseSchema, fed from the
// configured provider accounts, the key's own RPM plan dimension and the key's
// recorded requests.
func (s *Server) buildSelfQuotaView(key *config.VirtualKey, provider string, now time.Time) map[string]any {
	cfg, _ := config.Load(s.cfgPath)
	if cfg == nil {
		cfg = &config.Config{}
	}
	pools := []selfQuotaPool{}
	models := []string{}
	for i := range cfg.Providers {
		entry := catalog.FindEntry(cfg.Providers[i].ID)
		if entry == nil {
			continue
		}
		names := []string{entry.ID}
		if entry.Alias != "" {
			names = append(names, entry.Alias)
		}
		matches := false
		for _, name := range names {
			if strings.EqualFold(name, provider) {
				matches = true
			}
		}
		if !matches || !selfKeyAllowsProvider(key, strings.ToLower(entry.ID), entry.Alias) {
			continue
		}
		for _, model := range entry.Models {
			models = append(models, entry.ID+"/"+model)
		}
		accounts := []string{""}
		if len(cfg.Providers[i].Accounts) > 0 {
			accounts = nil
			for _, account := range cfg.Providers[i].Accounts {
				accounts = append(accounts, account.ID)
			}
		}
		for slot, account := range accounts {
			pool := selfQuotaPool{
				Ref: selfPoolRef(entry.ID, account), Name: entry.Name,
				Provider: entry.ID, BorrowMode: "saturation", Policy: "hard",
				Weight: 100, Cap: nil, AccountVisible: false,
				LendingUntil: nil, Dimensions: []map[string]any{}, Accounts: []map[string]any{},
			}
			if key.MaxRPM > 0 {
				windowStart := now.Add(-time.Hour)
				used := 0
				for _, log := range selfKeyLogs(key.ID) {
					if log.Provider != entry.ID && log.Provider != entry.Alias {
						continue
					}
					if !log.Timestamp.Before(windowStart) {
						used++
					}
				}
				limit := float64(key.MaxRPM * 60)
				pool.Dimensions = append(pool.Dimensions, map[string]any{
					"unit": "requests", "window": "hourly", "limit": limit,
					"total": map[string]any{
						"used": used, "status": "ok",
						"resetAt": windowStart.Add(time.Hour).Format(time.RFC3339Nano),
					},
					"yourShare": map[string]any{
						"fairShare": limit, "consumed": used,
						"remaining": math.Max(limit-float64(used), 0), "status": "ok",
					},
				})
			}
			if len(cfg.Providers[i].Accounts) > 0 {
				pool.Accounts = append(pool.Accounts, map[string]any{
					"slot": slot + 1, "label": fmt.Sprintf("Account %d", slot+1),
					"dimensions": []any{},
				})
			}
			pools = append(pools, pool)
		}
	}
	expires := any(nil)
	return map[string]any{
		"provider": provider, "generatedAt": now.Format(time.RFC3339Nano),
		"pools": pools, "availableModels": models, "expiresAt": expires,
		"apiBaseUrl": any(nil),
		"blocks":     map[string]any{"schedules": []any{}, "modelCaps": []any{}},
	}
}

func (s *Server) handleSelfQuota(w http.ResponseWriter, r *http.Request) {
	key, ok := s.requireSelfService(w, r)
	if !ok {
		return
	}
	segment, valid := selfProviderSegment(chi.URLParam(r, "provider"))
	if !valid {
		compatPlainError(w, http.StatusBadRequest, "Invalid provider")
		return
	}
	provider := segment
	if entry := catalog.FindEntry(segment); entry != nil {
		provider = strings.ToLower(entry.ID)
	}
	now := time.Now().UTC()

	if r.Method == http.MethodPatch {
		if r.ContentLength > 4096 {
			compatPlainError(w, http.StatusBadRequest, "Body must be { pool, lendingPercent, lendingUntil }. lendingPercent is an integer from 0 to 100.")
			return
		}
		var body struct {
			Pool           string   `json:"pool"`
			LendingPercent *int     `json:"lendingPercent"`
			LendingUntil   *float64 `json:"lendingUntil"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&body); err != nil || body.LendingPercent == nil ||
			body.Pool == "" || len(body.Pool) != 36 || !strings.HasPrefix(body.Pool, "qpr_") {
			compatPlainError(w, http.StatusBadRequest, "Body must be { pool, lendingPercent, lendingUntil }. lendingPercent is an integer from 0 to 100.")
			return
		}
		percent := *body.LendingPercent
		if percent < 0 || percent > 100 {
			compatPlainError(w, http.StatusBadRequest, "Body must be { pool, lendingPercent, lendingUntil }. lendingPercent is an integer from 0 to 100.")
			return
		}
		if percent > 0 {
			if body.LendingUntil != nil && *body.LendingUntil <= float64(now.UnixMilli()) {
				compatPlainError(w, http.StatusBadRequest, "lendingUntil must be in the future")
				return
			}
		}
		view := s.buildSelfQuotaView(key, provider, now)
		found := false
		for _, pool := range view["pools"].([]selfQuotaPool) {
			if pool.Ref == body.Pool {
				found = true
			}
		}
		if !found {
			compatPlainError(w, http.StatusNotFound, "Pool not found")
			return
		}
		if percent > 0 {
			compatPlainError(w, http.StatusForbidden, "Lending is not enabled for this pool")
			return
		}
		compatJSONWithNoStore(w, http.StatusOK, view)
		return
	}

	compatJSONWithNoStore(w, http.StatusOK, s.buildSelfQuotaView(key, provider, now))
}

// ─── sessions ────────────────────────────────────────────────────────────────

type selfSessionTokens struct {
	Input         int `json:"input"`
	Output        int `json:"output"`
	CacheRead     int `json:"cacheRead"`
	CacheCreation int `json:"cacheCreation"`
	Reasoning     int `json:"reasoning"`
	UncachedInput int `json:"uncachedInput"`
	Total         int `json:"total"`
}

type selfSession struct {
	ID              string            `json:"id"`
	APIKeyID        string            `json:"apiKeyId"`
	APIKeyName      string            `json:"apiKeyName"`
	Client          string            `json:"client"`
	ClientSessionID string            `json:"clientSessionId"`
	ProjectName     string            `json:"projectName"`
	ProjectRepo     string            `json:"projectRepo"`
	ProjectPath     string            `json:"projectPath"`
	ProjectSource   string            `json:"projectSource"`
	GitBranch       string            `json:"gitBranch"`
	FirstSeenAt     time.Time         `json:"firstSeenAt"`
	LastSeenAt      time.Time         `json:"lastSeenAt"`
	RequestCount    int               `json:"requestCount"`
	ErrorCount      int               `json:"errorCount"`
	Tokens          selfSessionTokens `json:"tokens"`
	CostUSD         float64           `json:"costUsd"`
	UnpricedCount   int               `json:"unpricedCount"`
	LastProvider    string            `json:"lastProvider"`
	LastModel       string            `json:"lastModel"`
}

func selfSessionKey(clientSessionID string) string {
	sum := sha1.Sum([]byte("goroute-session\x00" + clientSessionID))
	return "ags_" + hex.EncodeToString(sum[:8])
}

func selfSessions(key *config.VirtualKey, logs []RequestLog) []selfSession {
	byID := map[string]*selfSession{}
	for _, entry := range logs {
		if entry.ClientSessionID == "" {
			continue
		}
		id := selfSessionKey(entry.ClientSessionID)
		session := byID[id]
		if session == nil {
			session = &selfSession{
				ID: id, APIKeyID: key.ID, APIKeyName: key.Name,
				ClientSessionID: entry.ClientSessionID,
				FirstSeenAt:     entry.Timestamp,
			}
			byID[id] = session
		}
		if entry.Timestamp.Before(session.FirstSeenAt) {
			session.FirstSeenAt = entry.Timestamp
		}
		if entry.Timestamp.After(session.LastSeenAt) {
			session.LastSeenAt = entry.Timestamp
			session.LastProvider = entry.Provider
			session.LastModel = entry.Model
		}
		if session.Client == "" {
			session.Client = entry.Client
		}
		if session.ProjectName == "" {
			session.ProjectName = entry.ProjectName
			session.ProjectRepo = entry.ProjectRepo
			session.ProjectPath = entry.ProjectPath
			session.ProjectSource = entry.ProjectSource
		}
		if session.GitBranch == "" {
			session.GitBranch = entry.GitBranch
		}
		session.RequestCount++
		if entry.StatusCode >= 400 || entry.Error != "" {
			session.ErrorCount++
		}
		session.Tokens.Input += entry.InputTokens
		session.Tokens.Output += entry.OutputTokens
		session.Tokens.Total = session.Tokens.Input + session.Tokens.Output
		if cost, ok := quota.EstimateCost(entry.Model, entry.InputTokens, entry.OutputTokens); ok {
			session.CostUSD += cost
		} else if entry.InputTokens > 0 || entry.OutputTokens > 0 {
			session.UnpricedCount++
		}
	}
	out := make([]selfSession, 0, len(byID))
	for _, session := range byID {
		session.CostUSD = roundTo(session.CostUSD, 6)
		out = append(out, *session)
	}
	return out
}

func parseSelfTimestamp(value string) (time.Time, bool) {
	if value == "" {
		return time.Time{}, true
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, false
	}
	return parsed, true
}

func (s *Server) handleSelfSessions(w http.ResponseWriter, r *http.Request) {
	key, ok := s.requireSelfService(w, r)
	if !ok {
		return
	}
	query := r.URL.Query()
	limit := 20
	if raw := query.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			selfInvalidQuery(w)
			return
		}
		limit = n
	}
	offset := 0
	if raw := query.Get("offset"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			selfInvalidQuery(w)
			return
		}
		offset = n
	}
	sortField := query.Get("sort")
	switch sortField {
	case "", "lastSeen", "firstSeen", "requests", "tokens", "cost":
	default:
		selfInvalidQuery(w)
		return
	}
	order := query.Get("order")
	if order != "" && order != "asc" && order != "desc" {
		selfInvalidQuery(w)
		return
	}
	clientSessionID := query.Get("clientSessionId")
	if len(clientSessionID) > 128 {
		selfInvalidQuery(w)
		return
	}
	from, okFrom := parseSelfTimestamp(query.Get("from"))
	to, okTo := parseSelfTimestamp(query.Get("to"))
	if !okFrom || !okTo {
		selfInvalidQuery(w)
		return
	}

	sessions := selfSessions(key, selfKeyLogs(key.ID))
	filtered := sessions[:0]
	for _, session := range sessions {
		if project := query.Get("project"); project != "" && session.ProjectName != project {
			continue
		}
		if client := query.Get("client"); client != "" && session.Client != client {
			continue
		}
		if clientSessionID != "" && session.ClientSessionID != clientSessionID {
			continue
		}
		if !from.IsZero() && session.LastSeenAt.Before(from) {
			continue
		}
		if !to.IsZero() && session.FirstSeenAt.After(to) {
			continue
		}
		filtered = append(filtered, session)
	}
	less := func(i, j int) bool {
		left, right := filtered[i], filtered[j]
		switch sortField {
		case "firstSeen":
			return left.FirstSeenAt.Before(right.FirstSeenAt)
		case "requests":
			return left.RequestCount < right.RequestCount
		case "tokens":
			return left.Tokens.Total < right.Tokens.Total
		case "cost":
			return left.CostUSD < right.CostUSD
		default:
			return left.LastSeenAt.Before(right.LastSeenAt)
		}
	}
	ascending := order == "asc"
	sort.SliceStable(filtered, func(i, j int) bool {
		if ascending {
			return less(i, j)
		}
		return less(j, i)
	})
	total := len(filtered)
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	compatJSONWithNoStore(w, http.StatusOK, map[string]any{
		"sessions": filtered[offset:end], "total": total, "limit": limit, "offset": offset,
	})
}

func selfInvalidQuery(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": "Invalid query parameters", "details": []any{},
	})
}

func selfRecentRequests(logs []RequestLog, sessionID string) []map[string]any {
	items := []map[string]any{}
	for i := len(logs) - 1; i >= 0 && len(items) < 50; i-- {
		entry := logs[i]
		if entry.ClientSessionID == "" || selfSessionKey(entry.ClientSessionID) != sessionID {
			continue
		}
		status := "success"
		if entry.StatusCode >= 400 || entry.Error != "" {
			status = "error"
		}
		items = append(items, map[string]any{
			"id": entry.ID, "timestamp": entry.Timestamp.UTC().Format(time.RFC3339Nano),
			"provider": nullableOr(entry.Provider), "model": nullableOr(entry.Model),
			"tokens": map[string]any{
				"input": entry.InputTokens, "output": entry.OutputTokens,
				"cacheRead": 0, "cacheCreation": 0, "reasoning": 0,
				"uncachedInput": entry.InputTokens,
			},
			"latencyMs": entry.DurationMs, "ttftMs": entry.TTFBMs,
			"status": status, "success": status == "success",
		})
	}
	return items
}

func nullableOr(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func (s *Server) handleSelfSession(w http.ResponseWriter, r *http.Request) {
	key, ok := s.requireSelfService(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "id")
	logs := selfKeyLogs(key.ID)
	for _, session := range selfSessions(key, logs) {
		if session.ID != id {
			continue
		}
		compatJSONWithNoStore(w, http.StatusOK, map[string]any{
			"session": session, "recentRequests": selfRecentRequests(logs, id),
		})
		return
	}
	compatPlainError(w, http.StatusNotFound, "Session not found")
}

func (s *Server) handleSelfSessionMessages(w http.ResponseWriter, r *http.Request) {
	key, ok := s.requireSelfService(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "id")
	query := r.URL.Query()
	limit := 50
	if raw := query.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			selfInvalidQuery(w)
			return
		}
		limit = n
	}
	cursor := 0
	if raw := query.Get("cursor"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			selfInvalidQuery(w)
			return
		}
		cursor = n
	}
	order := query.Get("order")
	if order != "" && order != "asc" && order != "desc" {
		selfInvalidQuery(w)
		return
	}
	logs := selfKeyLogs(key.ID)
	found := false
	for _, session := range selfSessions(key, logs) {
		if session.ID == id {
			found = true
		}
	}
	if !found {
		compatPlainError(w, http.StatusNotFound, "Session not found")
		return
	}

	type selfMessage struct {
		ID        int      `json:"id"`
		SessionID string   `json:"sessionId"`
		APIKeyID  string   `json:"apiKeyId"`
		Timestamp string   `json:"timestamp"`
		Provider  any      `json:"provider"`
		Model     any      `json:"model"`
		Success   bool     `json:"success"`
		User      any      `json:"user"`
		Assistant any      `json:"assistant"`
		Tools     []string `json:"tools"`
		Truncated bool     `json:"truncated"`
	}
	matches := []RequestLog{}
	for _, entry := range logs {
		if entry.ClientSessionID != "" && selfSessionKey(entry.ClientSessionID) == id {
			matches = append(matches, entry)
		}
	}
	messages := []selfMessage{}
	seq := 0
	for _, entry := range matches {
		seq++
		if cursor > 0 && seq <= cursor {
			continue
		}
		messages = append(messages, selfMessage{
			ID: seq, SessionID: id, APIKeyID: key.ID,
			Timestamp: entry.Timestamp.UTC().Format(time.RFC3339Nano),
			Provider:  nullableOr(entry.Provider), Model: nullableOr(entry.Model),
			Success: entry.StatusCode >= 200 && entry.StatusCode < 400 && entry.Error == "",
			User:    nullableOr(entry.PromptPreview), Assistant: nullableOr(entry.ResponsePreview),
			Tools: append([]string{}, entry.ToolNames...), Truncated: true,
		})
	}
	hasMore := len(messages) > limit
	if hasMore {
		messages = messages[:limit]
	}
	var nextCursor any
	if hasMore && len(messages) > 0 {
		nextCursor = messages[len(messages)-1].ID
	}
	compatJSONWithNoStore(w, http.StatusOK, map[string]any{
		"sessionId": id, "capturing": true, "messages": messages, "nextCursor": nextCursor,
	})
}

func compatJSONWithNoStore(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Cache-Control", "no-store")
	compatJSON(w, status, body)
}
