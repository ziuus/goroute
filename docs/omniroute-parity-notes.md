# OmniRoute parity notes

Source of truth: OmniRoute checkout at `27d9b3e2` (paths below are relative to
that repository). GoRoute ports the contracts; where GoRoute has no equivalent
store or pipeline, the difference is recorded here rather than hidden.

## Quota pools

OmniRoute's pool model is `quota_pools`, `quota_pool_connections`,
`quota_allocations`, `quota_groups` and `quota_schedules`
(`src/lib/db/quotaPools.ts:75-131`, `src/lib/db/quotaGroups.ts`,
`src/lib/db/quotaSchedules.ts`). The admin surface is:

- `GET|POST /api/quota/pools` — list (`{pools,total}`, `limit`/`offset`) and
  create (`201 {pool}`; `?ensure=true` answers `200 {pool,created,updated}`)
  (`src/app/api/quota/pools/route.ts:29-79`).
- `GET|PATCH|DELETE /api/quota/pools/{id}` — `{pool}` reads/updates, `204` on
  delete, `404 "Pool not found"` (`src/app/api/quota/pools/[id]/route.ts:36-166`).
- `GET /api/quota/pools/{id}/usage`, `GET .../log`, `GET|PUT .../schedules`
  (`src/app/api/quota/pools/[id]/{usage,log,schedules}/route.ts`).
- `GET|POST /api/quota/groups`, `PATCH|DELETE /api/quota/groups/{id}` — `409`
  for the protected `group-demo` and for groups still holding pools
  (`src/app/api/quota/groups/{route.ts,[id]/route.ts}`).

GoRoute implements that route group in `pkg/proxy/quota_admin.go`, backed by
`pkg/quota/pools.go` (pools, allocations, groups, schedules). The self-service
view (`pkg/proxy/self_service_handlers.go`, `buildSelfQuotaView`) now resolves
the calling key's allocations from that same store, the way
`src/lib/quota/selfView.ts` does:

- Only pools whose member connections resolve to the requested provider and
  that hold an allocation for the key are visible; a key allocated nowhere gets
  `200 {pools: []}`.
- `ref` is `qpr_` + the first 32 hex chars of
  HMAC-SHA256(secret, JSON(`["quota-pool-ref:v1", apiKeyId, poolId]`)), the
  construction in `src/lib/quota/selfPoolRef.ts` (the secret is GoRoute's
  build constant `goroute-quota-pool-ref:v1`).
- `weight` is the effective weight (`src/lib/quota/consentBorrow.ts:55-63`:
  own weight, equal split when no weight is positive), `limit` is the plan
  dimension times the pool's connection count, `yourShare.fairShare` is
  `weight / 100 × limit`, and `borrowAvailable` is
  `computeBorrowAvailable` over the other allocations' active lending.
- `PATCH /v1/me/quota/{provider}` writes the key's `lendingPercent` /
  `lendingUntil` onto its allocation in the store, requires a `consent` pool
  for a positive percentage, and returns the refreshed view.

Consumption and plan sources:

- `consumed` is the key's sliding-window value in GoRoute's
  `quota_consumption` ledger and `total` is the pool-wide sum for the same
  dimension, exactly the reads `selfView.ts:363` (`store.peek`) and
  `selfView.ts:382` (`store.poolConsumedTotal`) perform. The ledger schema is
  `src/lib/db/migrations/078_quota_consumption.sql:11-18` and the sliding
  window formula is `src/lib/quota/sqliteQuotaStore.ts:70-81`.
- `PATCH /v1/me/quota/{provider}` writes the key's `lendingPercent` /
  `lendingUntil` onto its allocation in the store, requires a `consent` pool
  for a positive percentage, and returns the refreshed view.

Closed gaps (implemented in this repository; covered by persistent stub-based tests in
`pkg/quota/percent_ledger_parity_test.go`, `pkg/proxy/provider_probe_parity_test.go`,
`pkg/proxy/model_sync_parity_test.go`, and `pkg/proxy/management_auth_parity_test.go`):

- Percent attribution now uses a persistent percent ledger
  (`pkg/quota/percent_ledger.go`, SQLite `percent_ledger.db`) implementing
  `applyReading`, `attributeBook`, observation and preview, with per-key
  routed-token counters recorded on every proxied request
  (`recordQuotaConsumption` → `PercentLedgerStore.RecordTokens`). Self-view
  percent windows, pool usage aggregates and preview `globalUsedPercent`
  report `internal`, `external`, `externalCharged`, `internalByKey` and
  `externalByKey` separately instead of applying `splitExternalUsage` to the
  whole account figure. Provider reset times and fail-open behaviour are
  preserved; a missing/unusable book still reports
  `percent_attribution_unavailable`.
- Provider coverage is no longer Claude/Codex only. `probeProviderUsage`
  dispatches Claude and Codex natively, and any provider with an operator
  `quota_endpoint` (on the provider or account) is probed through
  `probeQuotaEndpoint` with JSON-path mapping (`resolvePath`) and
  percent/used/total/remaining/resetAt handling. Rate-limit headers are
  captured by `StoreRateLimitHeaders` and surfaced through `HeaderSaturation`
  with a 5-minute freshness window, so providers without a native leaf still
  report saturation from upstream headers. Missing credentials and probe
  errors fail open to 0.
- Model sync already runs as a persistent loop:
  `Server.StartModelSyncScheduler` performs an initial sync and refreshes every
  provider on a ticker (6 hours in production wiring), in addition to pool
  create/update and startup triggers. `SyncProviderModels` discovers models
  through each provider's `Models()` implementation, upserts them and prunes
  removed ids; synced lists are persisted in `provider_state.json` with the
  30-day freshness rule.
- Management auth now accepts a virtual key, a CLI token (header/cookie/env/file),
  or a dashboard session token (cookie/header/env/file) in addition to trusted
  loopback internal callers (`requireManagement`/`managementAuthorized` in
  `pkg/proxy/quota_admin.go`).

### Provider account state: percent windows and synced models

`pkg/quota/provider_state.go` is a persistent per-connection snapshot beside the
other quota stores (`provider_state.json`, atomic temp+rename). It holds:

- `windows`: for every percent plan window, `used` as a fraction 0..1 and the
  provider reset time. This is OmniRoute's saturation cache entry
  (`src/lib/quota/saturationSignals.ts:60-70`) and plan-window reading
  (`src/lib/quota/planWindowReading.ts:130-146`). The TTL is the same 30
  seconds (`CACHE_TTL_MS`, `saturationSignals.ts:60-62`; overridable in GoRoute
  with `GOROUTE_SATURATION_TTL_MS`), and a window with no fresh reading is
  reported `unavailable` rather than zero.
- `models` + `modelsFetchedAt`: the connection's synced model list, the
  `syncedAvailableModels` row OmniRoute stores per provider+connection
  (`src/lib/db/models.ts:461-478`) with the 30-day freshness rule
  (`src/lib/db/models/syncedCatalogFreshness.ts:1-13`).

Probes (`pkg/proxy/provider_probe.go`) use the endpoints and fields OmniRoute
probes:

- `claude` / `anthropic`: `GET <origin>/api/oauth/usage` with the bearer
  credential, reading `five_hour.utilization` and `seven_day.utilization`
  (percent used 0..100, divided by 100 and clamped 0..1; the weekly figure also
  serves a `monthly` plan window). This is
  `saturationSignals.ts:428-520` over `usage/claude.ts:44-60,119-142` and
  `planWindowReading.ts:130-146`.
- `codex`: `GET <origin>/backend-api/wham/usage`, reading
  `rate_limit.primary_window.used_percent` (5h) and
  `rate_limit.secondary_window.used_percent` (weekly)
  (`codexQuotaFetcher.ts:45`, `codexQuotaParser.ts:105-130`,
  `saturationSignals.ts:306-345`).

The read is lazy: any percent reader calls the probe when the snapshot is older
than the saturation TTL, exactly like `getSaturationEntry`
(`saturationSignals.ts:640-676`); a failed read keeps the previous snapshot and
the reader fails open to 0. The model list is refreshed when a pool is created
or updated and on startup when the stored list is missing or stale, matching
OmniRoute's create-time trigger (`autoModelSyncTrigger.ts:1-30`) and 6-hour sync
cycle (`src/shared/services/modelSyncScheduler.ts:19,283-330`).

Percent readers now use the snapshot, not a placeholder:

- `/v1/me/quota/{provider}` account windows report `account.used =
  saturation × limit` and `yourShare.consumed = weight / 100 × account.used`
  with the provider's reset time, or `unavailable` /
  `percent_attribution_unavailable` when no fresh reading exists.
- `/api/quota/pools/{id}/usage` percent dimensions report
  `consumedTotal = saturation × limit` and the same weight split per key.
- `/api/quota/preview` feeds `consumedTotal` and `globalUsedPercent` from the
  provider saturation (`percentAttribution.ts:219-222`), so a saturated
  account blocks with `Provider <provider> quota window is saturated`.

Managed combos use the synced list: `syncQuotaCombos` refreshes the connection
models and mints one combo per synced model, falling back to the provider
registry only when nothing fresh was ever synced (the same union
`quotaCombos.ts:97-107` starts from). An upstream shrink changes the desired
set, so the removed ids are pruned; deleting the pool removes the rest.

### The consumption ledger and the proxy write path

`pkg/quota/consumption_store.go` is a SQLite port of `quota_consumption`
(`src/lib/db/migrations/078_quota_consumption.sql:11-18`): primary key
`(api_key_id, dimension_key, bucket_index)`, `dimension_key =
"<poolId>:<unit>:<window>"` and `bucket_index = floor(now_ms / window_ms)`
with `WINDOW_MS` from `src/lib/quota/dimensions.ts:69-75`. `Consume` is the
same atomic `INSERT ... ON CONFLICT DO UPDATE` as
`src/lib/db/quotaConsumption.ts:96-118`; `Peek`, `PoolConsumedTotal`,
`listConsumptionForPool` and the GC boundary (`updated_at < threshold`) mirror
`src/lib/quota/sqliteQuotaStore.ts:111-137` and
`src/lib/db/quotaConsumption.ts:170-274`. It lives in
`<config dir>/quota_consumption.db`, so the counters survive a restart.

The write path is GoRoute's `recordRequest` → `recordQuotaConsumption`
(`pkg/proxy/quota_ledger.go`), the port of OmniRoute's post-response
`scheduleQuotaShareConsumption` → `scheduleRecordConsumption` →
`recordConsumption` chain (`open-sse/handlers/chatCore/quotaShareConsumption.ts`,
`src/lib/quota/spendRecorder.ts`, `src/lib/quota/enforce.ts:350-...`). For a
successful proxied request it finds every pool that allocates the key and
whose member connection resolves to the request's provider, resolves that
pool's plan, and adds one request, `prompt_tokens + completion_tokens` tokens
(`spendRecorder.ts:50-64`) and the priced USD to each countable dimension.
A pool with no plan dimensions records the `requests/hourly` fallback the self
view reports. Percent dimensions are never counted (they are provider reads).

Readers, all against the ledger:

- `/v1/me/quota/{provider}` — `poolConsumption`/`keyPoolConsumption` in
  `pkg/proxy/quota_plans.go` use `PoolConsumedTotal` and `Peek`.
- `GET /api/quota/pools/{id}/usage` — `consumedTotal` from
  `buildPoolUsageSnapshot`'s sum of per-key peeks, `perKey` with the signed
  deficit and `borrowing = consumed > fairShare`
  (`src/lib/quota/poolUsageSnapshot.ts:29-64`).
- `GET /api/quota/preview` — `consumedTotal` from `poolConsumedTotal` and the
  key's own `peek`, the same two reads `enforceQuotaShare` performs
  (`src/lib/quota/enforce.ts:254-272`).
- `GET /api/quota/pools/{id}/log` — `listConsumptionForPool`
  (`src/app/api/quota/pools/[id]/log/route.ts`), with `limit` default 50 and
  max 200.

Pool rows, groups, schedules and manual plans are persisted next to the ledger
(`quota_pools.json`, `provider_plans.json`) as GoRoute's stand-in for
OmniRoute's SQLite tables (`src/lib/db/quotaPools.ts`, `quotaGroups.ts`,
`quotaSchedules.ts`, `providerPlans.ts`), so a restarted server reports the same
per-key and pool totals.

### Provider plans, dry-run preview and qtSd key models

These adjacent `/api/quota` resources are ported (in `pkg/quota/plans.go` and
`pkg/proxy/quota_plans.go`):

- `GET /api/quota/plans` — the merged list from
  `src/app/api/quota/plans/route.ts`: every catalog provider plan
  (`src/lib/quota/planRegistry.ts`, source `auto`, `connectionId: null`) first,
  replaced by a manual provider override when one exists, then non-catalog
  manual plans. GoRoute stores manual plans in `PlanStore` (the
  `provider_plans` table shape from `src/lib/db/providerPlans.ts`).
- `GET|PUT|DELETE /api/quota/plans/{connectionId}` — manual lookup, upsert
  (`PlanUpsertSchema`: `dimensions` non-empty, unit/window enums, positive
  limit), and 204 delete that reverts to `auto`. `resolvePlan` precedence is
  the same as `src/lib/quota/planResolver.ts`: manual override with dimensions,
  then the catalog plan, then an empty manual plan. The provider for a
  connection is `src/lib/quota/connectionProvider.ts`'s resolution over
  GoRoute's configured connections, defaulting to `unknown`.
- `GET /api/quota/preview` — `QuotaPreviewQuerySchema` validation
  (`apiKeyId`, `poolId`, non-negative numeric estimates), 404 for an unknown
  pool, then the read-only decision. `decideFairShare`
  (`src/lib/quota/fairShare.ts`) is ported whole; the decision body is
  `EnforceDecision` (`{kind:"allow", deprioritize?}` or
  `{kind:"block", reason, httpStatus:429, retryAfterSeconds?}`) with
  `enforceQuotaShare`'s reason strings (`enforce.ts:622-633`). It never
  consumes. The `estimated*` inputs are accepted and validated but do not
  affect the decision, exactly as `enforceQuotaShare` reads neither field
  (`enforce.ts:231-245` only peeks the store).
- `GET /api/quota/keys/{id}/models` — a key's managed combo names.
  `syncQuotaCombos` is the port of `src/lib/quota/quotaCombos.ts:176-316`: for
  every member connection it resolves the provider, unions the provider
  registry's model ids (`quotaCombos.ts:97-107`), and upserts one combo per
  model named `qtSd/<groupSlug>/<provider>/<model>` (the group name, falling
  back to the pool name, `quotaCombos.ts:63-77`) with one pinned model step per
  connection, `weight: 100`, strategy `quota-share` and `isHidden: true`
  (`quotaCombos.ts:250-274`). Pool create/update/delete and group rename call
  the sync/prune (`quotaCombos.ts:277-316` and `369-441`). The key-models route
  is `listQuotaKeyModels` (`quotaKeyModels.ts:50-70`): scope slugs from
  `quotaKey.resolveQuotaKeyScope`, then `filterModelsToQuotaPools`
  (`quotaCombos.ts:330-347`) over the combo rows. `allowed_quotas` is a
  GoRoute key field; a key with it also sees these ids in `/v1/models` and as
  `availableModels` in `/v1/me/quota/{provider}`. Deleting the pool prunes its
  combos, so the same key then sees `[]`.

There is no `/api/quota/qtSd/**` route in OmniRoute at this tip: the `qtSd/`
surface is the model naming scheme plus the key-models route above (grep for
`qtSd` finds only `src/lib/quota/quotaModelNaming.ts`, `quotaKeyModels.ts`,
`quotaKey.ts`, `quotaCombos.ts` and the models catalog; `find src/app/api -path
"*qtSd*"` is empty).

How plan data now drives the other endpoints:

- `/v1/me/quota/{provider}` builds its countable dimensions from
  `resolvePlan(pool.connectionId, provider)`; `limit` is the plan limit times
  the pool's connection count, and `consumed`/`total` are ledger peeks and the
  pool-wide ledger sum for the dimension window. An empty plan falls back to
  the key's `max_rpm` requests/hourly dimension, which the write path also
  records in the ledger.
- `/api/quota/pools/{id}/usage` reports one entry per resolved plan dimension
  with `limit × connections`, `consumedTotal` and `perKey`
  (`consumed`, `fairShare`, signed `deficit`, `borrowing`), the
  `PoolUsageSnapshot` shape from `src/lib/quota/types.ts:22-38`.
- The write path and every reader are described in "The consumption ledger and
  the proxy write path" above.

## Video-bridge drill-down: producer vs consumer

OmniRoute has two separate drill-down caches:

1. **Producer (HTTP).** `POST|GET|DELETE /api/modality-bridge/video/drilldown`
   (`src/app/api/modality-bridge/video/drilldown/route.ts`) is the only HTTP
   entry point that writes drill-down records. It is authenticated as an
   internal loopback broker request: `x-omniroute-peer-locality: loopback`
   plus the process token `x-omniroute-video-bridge-broker`, with the principal
   in `x-omniroute-video-bridge-principal`
   (`src/lib/guardrails/videoBridgeBrokerAuth.ts:56-88`). It stores frames in a
   module-scoped cache created at `route.ts:142`, keyed by
   (principal, sessionId, videoRef), and serves reads (with `start`/`end`/
   `frames`) and session deletes from that cache.
2. **Consumer (handles).** `GET|DELETE /v1/video-bridge/drilldown` reads opaque
   `v1.<43 base64url>` handles from `getSharedVideoDrilldownLifecycle()`
   (`src/app/api/v1/video-bridge/drilldown/route.ts:162`). Handles are minted
   only by `VideoDrilldownLifecycle.produce`, called from the chat guardrail
   pipeline: `videoBridge.ts:248` composes `createVideoDrilldownAdapter`, and
   that adapter calls `lifecycle.produce(...)` at
   `src/lib/guardrails/videoBridgeDrilldownAdapter.ts:43-44`.

There is no HTTP route that calls `lifecycle.produce`. The lifecycle is created
per process in `videoBridgeDrilldownStore.ts` and reached only from
`VideoBridgeGuardrail.preCall` while describing video parts of a chat request;
the producer route above uses a different `VideoDrilldownCache` instance. So a
record written through the producer route is not addressable as a consumer
handle in OmniRoute either, and a produce→read round trip across the two routes
is not part of OmniRoute's contract.

GoRoute ports both halves faithfully:

- `pkg/proxy/modality_bridge.go` serves the producer route at the exact path
  with the same loopback/token/principal auth, strict JSON body (unknown fields
  rejected), duration/frame/resolution/derivation validation, `201
  {stored:true}`, windowed/paged reads with `focusWindow`, `{removed:n}`
  deletes, `400`/`403`/`404`/`413`/`405` mappings, and a principal-bound entry
  store with OmniRoute's 10-minute TTL and entry cap. `srv.VideoBridgeBrokerToken()`
  exposes the process token to internal callers and tests.
- The consumer route keeps the exact handle contract (remote-access gate,
  `v1.<43>`/legacy 64-hex handle pattern, variant/pagination fields,
  principal-bound 404s) that the previous port added.

Because OmniRoute exposes no HTTP producer for lifecycle handles, GoRoute does
not invent one: the consumer's handles stay internal, and the producer round
trip is proved against the producer route (create → list → window/page →
frames → delete) in `pkg/proxy/video_bridge_producer_test.go`.
