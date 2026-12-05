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

Remaining differences (recorded, not stubs):

- OmniRoute's plan dimensions come from the provider plan resolver and account
  quota snapshots. GoRoute has no provider-plan catalog, so the countable
  dimension is `requests/hourly` with `limit = key.max_rpm × 60 ×
  connectionCount` and `consumed` from the key's own request log for that
  provider in the last hour. Pools with no `max_rpm` plan show no dimensions,
  as `selfView.ts` skips placeholder dimensions.
- `usage`/`log` answer with the route's "no plan dimensions configured"
  fallback (`{usage:{poolId,generatedAt,dimensions:[]}}`) and no events,
  because GoRoute keeps no `quota_consumption` ledger.
- Management auth: OmniRoute's `requireManagementAuth` accepts a dashboard
  session or the CLI token. GoRoute's admin group requires a valid virtual key
  (`compatAuthorize`), the same credential the rest of the compat surface uses.

Adjacent `/api/quota` resources are **not** ported yet, because they depend on
OmniRoute subsystems GoRoute does not have: provider plans
(`/api/quota/plans`, `/api/quota/plans/{connectionId}` over
`src/lib/db/providerPlans.ts` + `planRegistry.ts`), the dry-run enforcement
decision (`/api/quota/preview` over `enforceQuotaShare`), and `qtSd/` quota-key
model ids (`/api/quota/keys/{id}/models` over `quotaKeyModels.ts`). Their
absence is a known gap, not a stub: no GoRoute route answers for them.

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
