# Bounded metadata

Each API replica keeps a bounded amount of workspace metadata in memory.
Startup prepares the journal and catalog before admitting requests.

Anything marked **to be confirmed** is not determined by the code and needs a
decision or a test by the operator or the maintainers before you rely on it.

## What it does

Each replica does the following.

- keeps workspace policy data (teams, team settings, workspace settings) of
  every workspace in a resident, paged form. Its evictable row and decoded
  image caches and concurrent work each use a share of `FLOW_METADATA_MEMORY_BYTES`;
- installs one logical source per workspace, charged 128 KiB each against a
  descriptor budget (`FLOW_METADATA_SOURCE_BYTES`). All generations of a
  workspace share the charge. Sources are spooled to temporary files
  within the [disk budget](#tuning). Every workspace is
  resident from startup on, so these budgets grow with the number of
  workspaces (see [Tuning](#tuning));
- reads records through the record tables and journal rather than copying the
  whole workspace;
- sorts every HTTP route into **HOT** (proven to touch only bounded data) or
  **COLD** (still needs a whole-workspace view). HOT routes run normally.
  COLD routes run in a COLD scope with configurable concurrency per replica.

The route table is generated into
`api/cmd/server/route_temperature.go`. A route missing from the
table runs COLD.

## Related settings

| Variable | Notes |
| --- | --- |
| `FLOW_RECORD_SPOOL_MAX_BYTES` | Shared temporary file budget for record reads and downloads. The default is `268435456` bytes (256 MiB). Zero leaves no space for these files. Negative or invalid values use the default. |

## Activation

| Setting | State | Effect |
| --- | --- | --- |
| `FLOW_RECORD_PEER_SYNC` | `off` (default) | Uses Redis workspace versions and event envelopes for legacy reload and publication. Unrecognized values also select `off`. |
| | `on` | Installs a covered SQL journal page before publishing replayed events. Reloads on gaps or unsupported pages. Sends a compact Redis head hint when a durable event has a journal cursor. |

The poller needs Redis coordination. Keep `off` during the upgrade and
switch all servers together if you later enable `on`.

Catalog **complete** is persisted coverage. Startup reuses completed
checkpoints. Before loading a workspace, Flow checks
the stored records, completed catalog entries and journal coverage.
Stop all older background workers first. They can reset completed entries.
The catalog tests, `TestBoundedRollout*`, `TestMetadataPrepareCommandReadiesBoundedStart`,
`TestScaleActivationGuard*` and `TestScaleCatalogFirstRecordThenColdWrite`
cover the catalog, preparation and activation guards.

See the [activation runbook](bounded-metadata-activation.md) for the full
fleet cutover and rollback.

## Prerequisites

1. The record journal is on. Scoped reads and writes always hydrate their selected records.
2. `FLOW_RECORD_PEER_SYNC` is `off` or `on` across the fleet. With
   `FLOW_RECORD_PEER_SYNC=on` the journal must also be ready on that replica,
   or peer sync logs `Peer sync disabled: FLOW_RECORD_PEER_SYNC=on requires an
   enabled, ready record journal` and stays off.
3. The metadata catalog is complete for every workspace (see below).
4. Every consumer of whole-workspace data is either migrated to HOT or
   reviewed as COLD. A build with unreviewed consumers refuses startup (see
   [Startup refusals](#startup-refusals)).

Upgrading a database that had journal capture disabled marks each
existing workspace as needing journal repair. Startup repairs gaps in batches,
resumes interrupted work and tells clients to refresh affected workspaces.

### Preparing a database

The first server prepares the database automatically. For an optional full
scan, follow the [upgrade steps](bounded-metadata-activation.md#upgrade-from-an-earlier-version)
before running `/app/flow-api metadata-prepare`. It can replace triggers.
If a renamed workspace has document versions in file storage, let the
server migrate first. The command cannot copy those files.

The command repairs workspaces with journal gaps. It also resets and rescans
completed collections on every run, pausing up to 25 ms between catalog batches.
Measure a full run on the copy when planning downtime. If interrupted, run it
again. It saves progress in the database.

It writes progress to stderr and a JSON report to stdout:

| Field | Meaning |
| --- | --- |
| `journal.workspaces`, `journal.repaired` | Workspaces that needed the journal repair, and those finished. |
| `journal.incomplete` | Workspaces not finished, with the error. |
| `journal.discarded` | Number of missing workspaces whose leftover journal entries were removed. |
| `catalog.collections`, `catalog.completed` | Collections scanned, and those whose catalog is complete. |
| `catalog.normalized` | Canonical rows stored as SQLite text, rewritten as blobs (see below). |
| `catalog.skipped` | Collections that failed, with `workspace`, `field` and `error`. |
| `journalSeconds`, `catalogSeconds` | Wall time of each step. |
| `uncoveredWorkspaces`, `incompleteCollections`, `ready` | Remaining journal and catalog gaps. `ready` is true when both counts are 0. |
| `uncovered` | The first 20 uncovered workspace keys: `workspace`, `workspaceExists`, `activationWalk` (the walk after the journal was enabled is unfinished) and `pending`, the keys old writers changed by `field` (`@authz` for memberships and permissions, `@core` for the workspace root), `source` table and count. Also printed on stderr. |

Exit status 0 means ready, 1 that something is still incomplete (see
`journal.incomplete`, `uncovered` and `catalog.skipped`), 2 an error (the
message is on stderr; the progress made so far is kept).

Writers outside the app (an older binary, a bulk copy of tables with the
journal triggers installed) can leave journal keys under a workspace key no
workspace owns: a workspace an older binary deleted, or the empty key, under
which memberships copied in before their `workspace_states` rows are
journaled. Nothing can publish those keys, so the repair removes them and
counts the key in `journal.discarded`; a workspace whose root is copied in
later journals its own root and is repaired as a whole. Copy
`workspace_states` before the membership tables to avoid them altogether.

On MySQL, the record, catalog and journal tables can sort keys differently.
Preparation reads each table in its own order. Keep the existing sort rules.

For scale: on a SQLite database with 2520 small workspaces (25,200
collections), on a busy development machine, the journal repair took 30
seconds and the catalog 44 seconds (49 seconds for a second run, which
rescans everything).

### Completing the metadata catalog

Startup stops if repair fails or the workspace data exceeds the configured
limits. After migration, `/app/flow-api record-journal-capture status` reports
journal coverage. `/app/flow-api audit-verify` checks the audit logs. Neither
command runs migrations.

Preparation continues past a collection it cannot catalog. The command's
`catalog.skipped` report lists the workspace, field and error for each such
collection. Fix or remove the affected record and repeat preparation. A
bounded start refuses the workspace while the collection is incomplete.

Older SQLite writers stored some canonical rows as text instead of blobs.
Preparation rewrites those rows as blobs with the same bytes. PostgreSQL and
MySQL already store bytes. Check `catalog.normalized` in the preparation report.

Check [journal status and catalog counts](bounded-metadata-activation.md#verify)
even if the command returned exit 0 and `"ready": true`. A real server also
checks each workspace before loading it.

## Startup refusals

The serving open checks the consumer inventory and collaboration engine
before connecting. A failed check aborts startup with
`bounded metadata coverage is incomplete` and a reason.

| Message after the prefix | Meaning | Fix |
| --- | --- | --- |
| `N unreviewed full-workspace consumers (owners)` | This build has HOT consumers that still require migration. | Use a build with a complete review. |
| a coverage review error | The consumer inventory in this build is inconsistent. | Report the error and use a build with a complete review. |
| a collaboration-engine runtime error | The process could not load the pinned collaboration engine. | Report the error and verify the binary and its runtime dependencies. |

Once the database is open, a workspace is admitted only if its data is
covered. These errors use the same `bounded metadata coverage is incomplete`
prefix:

| Message | Meaning |
| --- | --- |
| `record journal is not authoritative` | The replica could not certify journal readiness. |
| `record journal authority: ...` (`record journal writer coverage is incomplete`) | Journal activation or writes from older replicas left gaps in coverage. Run `/app/flow-api metadata-prepare` to repair them. |
| `canonical records, catalog or old-writer repair is incomplete for "<workspace>"` | Repair is pending or the catalog is incomplete. Run `/app/flow-api metadata-prepare` again and fix the records it reports as skipped. |
| `canonical field "<name>" is outside the collection manifest` | The workspace holds a collection this build does not know. |
| `unsplit field "<name>"` | A large legacy field has not been split into records. |

A start also refuses when every workspace cannot be resident within the
budgets. These messages start with `metadata process work budget exceeded`:

| Message | Fix |
| --- | --- |
| `N workspaces need X MiB of installed workspace sources (128 KiB each plus 16 MiB for reloads), over FLOW_METADATA_SOURCE_BYTES (Y MiB); set FLOW_METADATA_SOURCE_BYTES to at least Z` | Checked before any workspace is read. Set the variable to at least the bytes named. |
| `the resident policy of K of N workspaces takes X MiB, over FLOW_METADATA_POLICY_BYTES (Y MiB); all N need about Z MiB, so set FLOW_METADATA_POLICY_BYTES to at least B` | The estimate extrapolates from the workspaces read so far and adds a quarter. Set the variable as suggested and start again. |
| `recover logical workspace: metadata process work budget exceeded: installed workspace sources use all of FLOW_METADATA_SOURCE_BYTES` | Sources outgrew the budget during recovery; raise `FLOW_METADATA_SOURCE_BYTES`. |

On failure, check the log for `reason` and, when available, `collection`
and `action`.

- `process_spool_disk_budget` means temporary files need more space. Check
  `spool_disk_used_bytes` and `spool_disk_budget_bytes`, then check free disk
  space and adjust [the disk budget](#tuning). Startup reserves room for a
  second copy of the largest workspace source, at least 16 MiB.
- `logical_file_capacity` concerns a single file. Compare `file_offset_bytes`
  with `file_capacity_bytes` (256 TiB).
- `record_work_limit` means a record needs more memory than one operation
  can reserve. Compare `record_cost_bytes` with `record_cost_limit_bytes`
  and `record_work_bytes` with `record_work_limit_bytes`. Allow at least
  `record_work_bytes` in `FLOW_METADATA_WORK_BYTES`.
- `metadata_work_budget` can mean concurrent requests have used the available
  memory budget. Rehearse with the deployment limits before raising it.

## Recommended rollout

Follow [Upgrade from an earlier version](bounded-metadata-activation.md#upgrade-from-an-earlier-version).
See [Tuning](#tuning) for memory limits and [Backup boundary](operations.md#backup-boundary)
for what to save.

## What changes for users

- **HOT routes** skip the COLD queue. Issue bootstrap requests have their
  own slot and queue limits. While a coordinated server catches up, some
  signed-in browser requests can use a workspace snapshot. Large project
  changes can still make those requests wait for the refresh.
- **COLD routes** take one of the replica's COLD slots for each whole-workspace
  operation. Waiters queue in arrival order. COLD requests also use their own
  projection gate, so they cannot hold a slot a HOT request needs.
- A full queue or an expired wait can return **503**. Follow the
  `Retry-After` header. COLD slot refusals specify five seconds.
  Projection waits can give a different delay.
- Background work that needs a whole workspace (for example some workers) runs
  under the same COLD slot.
- Response bodies and URLs do not change.

## Tuning

Set `FLOW_METADATA_MEMORY_BYTES` to the per-replica memory target in bytes.
The automatic target is 70% of the smaller of the process's Linux cgroup
limit and detected physical RAM. It has a 1 GiB floor where possible and
uses at most 80% of detected memory when the floor cannot fit. A lower
`GOMEMLIMIT` reduces the automatic target. With bounded metadata enabled,
the runtime uses the lower of its existing soft memory limit and the target.

The target controls accounted caches and work. Process RSS also includes
live requests, runtime overhead, and native memory. Leave room above the
target in the deployment limit and verify RSS with your workload. Tier
overrides can spend additional headroom. Sizing is per replica.

| Variable | Default | Description |
| --- | --- | --- |
| `FLOW_COLD_QUEUE_LIMIT` | `64` | Waiters allowed for the COLD slot, for the legacy-view lane and for the COLD projection gate. Positive integer; anything else uses the default. |
| `FLOW_COLD_QUEUE_TIMEOUT` | `15s` | How long a COLD waiter waits before it is refused. Go duration such as `30s`. Positive; anything else uses the default. |
| `FLOW_COLD_PROJECTION_CONCURRENCY` | One per 512 MiB, from 2 to 8 | Concurrent COLD projections per replica. Positive integer. |
| `FLOW_COLD_SLOTS` | One per GiB, from 1 to 4 | Concurrent COLD facades. Each owns a private copy of the decoded workspace. COLD writes still serialize. Positive integer. |
| `FLOW_COLD_VIEW_LANES` | One per GiB, from 1 to 4 | Concurrent legacy views. Read-only projections clone their output from the shared image. Other views use private copies. Positive integer. |
| `FLOW_METADATA_READ_CONCURRENCY` | One per 512 MiB, from 4 to 16 | Concurrent issue bootstrap requests. Readers of one generation share its immutable image and reserve their own projection work. Positive integer. |
| `FLOW_METADATA_READ_QUEUE_LIMIT` | `64` | Maximum number of issue bootstrap requests waiting for a slot. |
| `FLOW_METADATA_READ_QUEUE_TIMEOUT` | `20s` | The read queue timeout is capped at 2 seconds for `GET /api/issue-records/bootstrap`. The first-byte deadline can shorten this wait. |
| `FLOW_METADATA_READ_WRITE_TIMEOUT` | `2m` | Response write deadline after admission. |
| `FLOW_COLD_DECODE_CACHE_BYTES` | 35% of the target | Budget for decoded workspace images, including record memos and indexes. The cache evicts entire workspaces in least-recently-used order. An image too large for this budget falls back to request-local reads. `0` turns the cache off. Each first page load then rebuilds its data, which can take more than a second in a large workspace. |
| `FLOW_COLD_DECODE_CACHE_IDLE` | `5m` | A cached image unused this long is dropped. Go duration. |
| Encoded bootstrap cache | 1/16 of the target | Memory shared by retained JSON and the active cache producer. The issue bootstrap reuses encoded project, initiative and document fields for the same generation and visibility scope after computing live authorization and decorations. Fields that depend on file URL signing are encoded per request. |
| `FLOW_RECORD_SPOOL_MAX_BYTES` | `268435456` | See [Related settings](#related-settings). |
| `FLOW_SLOW_MUTATION_MS` | `500` | Threshold for the `slow workspace mutation` log line. `0` disables it. |
| `FLOW_METADATA_WORK_BYTES` | 25% of the target | Aggregate admission across concurrent metadata operations. Startup needs at least 194 MiB for one whole-policy admission. A larger database or individual records may require more. A shortage can log `metadata_work_budget` at startup. |
| `FLOW_METADATA_POLICY_BYTES` | 1/16 of the target | Resident policy of all workspaces together, in bytes. One workspace's policy may take at most 192 MiB. |
| `FLOW_METADATA_SOURCE_BYTES` | 1/32 of the target | Memory budget for installed workspace sources. Each workspace uses a 128 KiB descriptor charge. At startup, 16 MiB must remain free for request work and new workspaces. |
| `metadataSpoolBytes` (YAML only) | 4 GiB | Temporary disk space for workspace sources and scratch files. Use an integer of at least `16777217` bytes. |

Set the disk budget in the server file as follows (default shown).

```yaml
server:
  database:
    metadataSpoolBytes: 4294967296
```

With Helm, use `--set database.metadataSpoolBytes=4294967296`. A value in
`config.file` takes precedence. If using `config.fileConfigMap.name`, set it
in the external file instead. Flow rejects invalid YAML values.

Memory budgets take positive whole numbers of bytes, except for the cache-off
value. Invalid environment values use the default. These limits track usage.
Each workspace counts as 128 KiB against the source budget even when it uses
less memory. For example, 2520 workspaces need `FLOW_METADATA_SOURCE_BYTES` of at least
`347078656` (331 MiB); the resident policy of small workspaces takes about
60 KiB each, about 150 MiB for 2520, and more for workspaces with many teams
or large settings. A start that does not fit says what it needs (see
[Startup refusals](#startup-refusals)). A bounded start reads every
workspace once: with 2520 small workspaces on SQLite it took 83 seconds and
about 160 MiB of heap (150 MiB of accounted policy, 315 MiB of source
budget in use, 42 MiB of spool). Large workspaces take longer.

Every installed workspace keeps its policy and logical source. Decoded
images and the row cache (1/32 of the target) are evictable.

Raise `FLOW_COLD_QUEUE_LIMIT` or the timeout only if 503s appear under normal
load and the slot is not the bottleneck. **To be confirmed:** sizing guidance
per workspace size; use the load rig to measure it.

## Monitoring

`bounded metadata memory` logs the per-replica target and its source, the
cache and work budgets, and the effective Go runtime limit at startup.

| Log line (warning) | Meaning |
| --- | --- |
| `bounded metadata: COLD slot wait timed out` | A COLD request waited the full timeout. Attributes: `timeout`, `waiting`, `cold_scope_route` (the route), `cold_work_or_scope`. Users see 503. |
| `bounded metadata: legacy view wait refused` | A whole-workspace read was refused (queue full or timeout). Attributes: `accessor`, `reason`, `timeout`, `waiting`. Users see 503 with `Retry-After`. |
| `slow workspace mutation` | A write or its workspace lock hold exceeded `FLOW_SLOW_MUTATION_MS`. Includes per-stage timings. |
| `record journal deferred to bounded repair` | A very large transaction skipped journal sidecars; the catalog is unavailable for those keys until repair runs. |
| `Peer sync disabled: FLOW_RECORD_PEER_SYNC=on requires an enabled, ready record journal` | Peer sync fell back to `off`. |

Repeated COLD slot or legacy-view refusals on a route mean that route is
doing whole-workspace work often. The route name in `cold_scope_route` is the
pattern from the route table. A route that runs COLD is listed there as
`cold: <first legacy consumer>`.

### Summary lines

Each server logs **`bounded metadata: catalog`** at startup. It reports
`complete` and totals for `workspaces`, `collections` and `incompleteCollections`.
The level is `INFO` for a complete catalog and `WARN` otherwise.

**`bounded metadata: cold path`** (`INFO`), once per interval and only when
something changed since the previous line:

| Field | Meaning |
| --- | --- |
| `interval` | The reporting period. |
| `slotWaits`, `slotWaitAvg` | COLD slot waits in the period and their average. |
| `slotWaitMax` | Longest slot wait since start. |
| `slotRefusals` | COLD slot refusals in the period. |
| `slotsHeld`, `slotWaiting` | COLD slots held and callers waiting now. |
| `viewRefusals` | Legacy-view lane refusals in the period. |
| `facadeDecodes`, `facadeDecodeAvg`, `facadeDecodeMax` | COLD facade decodes: count and average in the period, maximum since start. |
| `viewDecodes`, `viewDecodeAvg`, `viewDecodeMax`, `viewFailures` | Legacy-view decodes, the same way, plus failures in the period. |
| `lockWaits`, `lockWaitAvg`, `lockWaitMax` | Writers that waited on the store write lock. |
| `coldLockWaits`, `coldLockWaitAvg`, `coldLockWaitMax` | The same for COLD facade writers. |
| `coldWriteLockHolds` | COLD legacy writes that held the shared lock in the period. |
| `decodeImageHits`, `decodeImageBuilds` | COLD decoded-image cache copies and image decodes in the period. |
| `decodeImageOversizeSkips` | Reads that skipped building a workspace image already known not to fit the decoded-image budget. |
| `residentImageHits`, `residentImageBuilds`, `residentImageRefusals` | The shared image of the paged bootstrap and resident writers: cache hits, builds, and builds refused as larger than the budget. |
| `residentImageSharedBuilds`, `residentImageWaitFallbacks` | Reads that waited for another read's build, and reads that stopped waiting and read the bounded projection. |
| `residentImageDecodeAvg`, `residentImageDecodeMax` | Shared image decode time: average in the period, maximum since start. |

`FLOW_BOUNDED_METADATA_STATS_INTERVAL` sets the period (a Go duration such as
`30s`, or whole seconds). The default is 60 s; `0` turns the summary off.

## Rollback

Follow the [rollback procedure](bounded-metadata-activation.md#roll-back)
to return to an earlier release. For an interrupted startup repair, see
[recovery](bounded-metadata-activation.md#backup-and-recovery).
After admission, a workspace coverage failure affects that workspace's requests.

## Pre-production check: the load rig

From the repository root, run a mixed workload against a fresh copy of the seed.

```bash
scripts/loadrig/loadrig.sh build
SCALE=10 scripts/loadrig/loadrig.sh seed pg2
scripts/loadrig/loadrig.sh start pg2
scripts/loadrig/loadrig.sh drive release-candidate
scripts/loadrig/loadrig.sh stop
```

- Topologies include `sqlite` (one replica), `pg2` (two replicas on
  PostgreSQL) and `mysql2` (two replicas on MySQL 8.4). Both two-replica
  topologies use Redis coordination.
- `seed` uses the server's normal startup and writes batches through the
  bounded writer. Each `start` uses a fresh copy and runs startup readiness.
- Settings include `SCALE`, `VUS`, `DURATION`, `WARMUP`, `THINK`, `MIX`,
  `MODEL`, `GOMAXPROCS_REPLICA` and `GOMEMLIMIT_REPLICA`. Reports go to
  the `reports` directory under `LOADRIG_HOME`.
- `LOADRIG_MYSQL_MEMORY` sets the MySQL container limit for `mysql2`
  (default `1536m`). Use the same limit across runs you plan to compare.
- Set `LOADRIG_CONTAINER_PREFIX` alongside `LOADRIG_HOME` when the rig needs
  dedicated container names and a separate reports directory.

Run `scripts/loadrig/loadrig.sh compare previous.json current.json report.md`
with the paths to the two reports and the output file.

## To be confirmed

- Observation period and exit criteria between the single-replica and fleet-wide steps.
- Sizing guidance for `FLOW_COLD_QUEUE_LIMIT`, `FLOW_COLD_QUEUE_TIMEOUT` and `FLOW_COLD_PROJECTION_CONCURRENCY`.
- Load-rig pass/fail thresholds.
