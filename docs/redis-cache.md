# Shared Redis cache tier

API replicas behind a load balancer can share results through the Redis
instance they already use for coordination. SQL remains authoritative for
data versions and authorization.

## Goal

When a replica computes a result from a particular SQL version and access
scope, another replica can reuse it. This reduces repeated database reads
and projection work across replicas.

## What Redis does today

Existing Redis uses in `api/internal/coordination` share the
`FLOW_REDIS_PREFIX` namespace.

| Use | Keys | Notes |
| --- | --- | --- |
| Workspace and operation locks | `lock:{slot}` | Renewable `SET NX` lease for workspace-wide, catalog and fallback operations. Record-fenced writes use SQL. |
| Peer change signals | pub/sub channel | Wakes other replicas; SQL stays authoritative. |
| Workspace version (flag off) | `c:{slot}:statever` | `INCR` per committed change; a replica behind it reloads. |
| Presence | `presence:*` | Sorted set and hash with TTL. |
| Rate limits | `rate:*`, `bucket:*` | Fixed window and token bucket scripts. |
| Issue records | `c:{slot}:issue:<id>` | Served only while the row's version still matches (one SQL check). |
| Issue list pages and group counts | `c:{slot}:iq2:*`, `c:{slot}:ig:*` | Keyed by workspace identity, issue revision and a generation counter. Older replicas use `iq` for pages. |
| Project directory pages | `c:{slot}:pq:*` | Keyed by the metadata cache revision. |
| Metadata records (flag off) | `c:{slot}:mr:*`, `mfill`, `mgen` | Hashes per collection, filled on reload. |

Measured on the load rig (mysql2, flag on, default mix, 120 s): about 6,000
Redis commands per run, 22 MiB in use, hit ratio 70% on GETs. Flag off writes
140,000 `HSET`s per run (the metadata record cache refilled on every reload).

## Where cross-replica repetition costs time

Method: the load rig (`scripts/loadrig/loadrig.sh`, topology mysql2: two
replicas, MySQL 8.4, `redis:7-alpine`) driven with the default mix (10 VUs,
300 ms think time) for 120 s, with a 20 s runtime trace of replica 0. The
trace's network-blocking profile (`go tool trace -pprof=net`) attributes every
wait on a database or Redis round trip to its call stack, so it shows which
request paths spend the shared database's time.

Baseline, flag on, 20 s window, replica 0 (network wait summed over request
goroutines; 40.1 s in total):

| Path | Wait | Share | Depends on |
| --- | ---: | ---: | --- |
| Metadata search candidates (`SearchMetadata`) | 31.8 s | 79% | Collection state, query text and filters |
| Realtime event projection (`eventSourceForAuthority`, `readRealtimeIssueSource`) | 1.5 s | 4% | journal head, authorization epoch, credential scope |
| Request authorization (`authorizeWorkspaceRequest`, `AuthenticateSession`, `IssueQueryAccess`) | 2.0 s | 5% | session row, authorization epoch, principal |
| Sync change pages (`collectSyncChanges`) | 0.5 s | 1% | journal head, authorization epoch, credential scope |
| Issue list pages (`QueryIssueRecords`) | 0.4 s | 1% | already cached in Redis |

Search was the clear outlier: a metadata search runs one full-text page query
per resource kind (projects, documents, initiatives, members, customers,
releases, views) against `metadata_search_documents` and
`workspace_metadata_records`, 1.1 s p50 and 15 s p95 (the handler's deadline)
for a workspace with 2,321 projects. Every replica repeats it for every
keystroke-level query, and at 30 VUs with 50 ms think time the concurrent
full-text queries pushed the MySQL container (1.5 GiB) out of memory.

Route classes for the same runs (flag off, then flag on):

| class | req/s | p50 ms | p95 ms | p99 ms |
| --- | --- | --- | --- | --- |
| overall | 10.4 / 16.4 | 91 / 43 | 3012 / 1205 | 4900 / 3350 |
| hot-read | 6.66 / 10.16 | 47 / 24 | 2715 / 492 | 3021 / 1049 |
| search | 0.47 / 0.79 | 1424 / 1119 | 15017 / 15006 | 15034 / 15015 |
| sync | 0.56 / 0.91 | 213 / 119 | 2257 / 1046 | 3322 / 1457 |

## Artifacts and versions

| Kind | Value | Key material |
| --- | --- | --- |
| `search-meta` | Ordered metadata search results for one collection after its visibility checks | Journal generation, workspace ID, collection version, index repair revision, authorization epoch, dialect and index cap, query and effective viewer policy, credential ID when present |
| `viewer` | An active workspace member's role and team memberships | Journal generation, workspace ID, authorization epoch and viewer ID |
| `sync-page` | Projected issue journal page | Workspace ID, journal head and page digest, source metadata and issue revisions, authorization epoch, principal, credential scope and permission fingerprint, cursor and limit |

**Metadata search.** Journal capture advances a record's version in the same
transaction as the canonical change and retains deletion versions. The sum
of these versions moves forward for each collection. Views and initiatives
also depend on the project version. Index-only repairs advance a separate
revision with the repaired rows. The first implementation used a single
workspace metadata revision and hit 7% of the time in a mixed run. Collection
versions avoid retiring search results when an unrelated collection changes.
Regular and semantic search use the same tier. Recent items, releases,
application keys, borrowed snapshots and stores without a ready journal use
live reads.

**Viewer access.** `IssueQueryAccess` reads the user profile and live epoch
together. It shares only workspace role and team memberships. The journal
triggers advance the epoch on membership and policy changes. Session and API
key authentication, expiry and revocation checks run through their existing
live paths.

**Sync.** The server checks the committed page, cursor floor and journal
coverage before looking in Redis. Cacheable pages contain only issue
upserts and any associated issue field history. Field history produces the
existing collection invalidation. Other invalidation fallbacks, including
transient projection budget failures, bypass storage. Metadata projections
that depend on an installed view and pages with deletions use live reads.
The server validates each caller's epoch, credential and source revisions
before delivering a cached page. This also covers callers that join a flight.

**Bootstrap.** The resident branch's `cdafdf64b` adds an in-process encoding
cache interface. Wiring a Redis tier awaits that interface on bounded
integration. The current image generation is process-local. A Redis key
needs canonical SQL version stamps for the field's live dependencies, plus
its field identity and visibility scope. Encodings with request-specific
signed URLs stay local to the response.

## Keys and admission

Each Redis key is a hash shard named `<prefix>:sc:{result-N}`, for `N` from
0 to 31. A field is `<kind>:<format and version>:<digest>`. Length-prefixed
inputs feed BLAKE2b-256 and the first 128 bits form the digest. Principal,
workspace and credential identifiers and query text stay out of key names.
Values contain scope-checked results or the viewer's own membership data.
Raw credentials and tokens stay in the authentication path.

Fills confirm their versions after computation. Batched MySQL fills confirm
the stamp in the same SQL snapshot as their candidates and rows. Committed
writes and revocations change key material as soon as a new request reads
the SQL authority. Old fields expire with their shard. Concurrent lookups
for one key share one flight per replica. A waiter can compute locally
when the leader's request ends or its result cannot be shared.

Each replica waits until it has seen three searches for the same workspace,
principal, credential and normalized terms within 15 seconds before reading
the SQL version stamp or looking in Redis. It keeps 1,024 hashed observations
with fixed storage. The Redis lookup still uses the full versioned key above.
The load rig counts searches that bypass this lookup as
`redisCacheSearchBypasses`.

| Setting | Default | Behavior |
| --- | --- | --- |
| `FLOW_REDIS_CACHE` | `off` | Set to `on` to enable the result tier when Redis coordination is configured |
| `FLOW_REDIS_CACHE_VIEWER` | `false` | Set to `true` to cache viewer memberships |
| `FLOW_REDIS_CACHE_SYNC_PAGE` | `false` | Set to `true` to cache eligible projected sync pages |
| `FLOW_REDIS_CACHE_TTL` | `5m` | Starts when a shard first fills. Later admissions keep the original expiration |
| `FLOW_REDIS_CACHE_TIMEOUT` | `25ms` | Deadline per Redis operation on a separate connection pool |
| `FLOW_REDIS_CACHE_MAX_ENTRY_BYTES` | `1048576` | Caps encoded entries. Values above 2 KiB use deflate and decoded values are capped at 16 MiB |
| `FLOW_REDIS_CACHE_MAX_BYTES` | `67108864` | Admission budget per namespace, divided evenly among the 32 shards |

A Lua script atomically accounts for field and encoded value bytes and a
128-byte entry allowance. When a shard fills, new entries in that shard
bypass storage until expiration or eviction. Eviction removes both entries
and accounting. Keep the settings consistent on all replicas. The budget
estimates cache storage and Redis also needs capacity for the allocator,
connections and coordination keys.

On a timeout, connection error or unreadable value, the replica computes
locally. Three consecutive Redis operation failures skip the result cache
for two seconds. A deployment without Redis or with the result tier disabled
uses the ordinary read paths. Traditional Redis coordination has its own
availability and eviction requirements.

Enable the result tier for deployments with measurable reuse of stable
metadata searches. The mixed workload mostly bypassed or missed the tier.
Viewer memberships and sync pages each require an additional opt-in.
Focused viewer and sync tests reached the client's pacing limit with live
reads, and the default mix rarely reuses an eligible sync page.

## Operations

Give `maxmemory` headroom for coordination. Eviction policies that remove
expiring keys can evict a coordination lock. Result shards are safe to evict.
The load rig reports aggregate and per-kind hits and misses, timeouts and
errors, breaker skips, single-flight waiters, size and budget rejections, and
bytes read and written per replica.
