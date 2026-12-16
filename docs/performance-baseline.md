# Performance baseline

The recorded run series began 2026-11-28T22:18:05.162Z. Host information was last captured 2026-11-29T13:42:00.076Z. The benchmark checkout started at `ef338a85b054f5db74036b0b0ea0a5ea858c3294`.

## Method

The harness runs one isolated workload at a time through `~/.flow-local/heavy.sh` with `GOMAXPROCS=2` and `GOFLAGS=-p=1`. Each server run records route latency, throughput, response codes, realtime delivery lag, process CPU, peak RSS, heap and goroutine samples, metadata admission and write-lock timing. The committed JSON retains the comparison metrics for each repetition. Raw reports, logs and profiles live under the benchmark scratch directory.

The default matrix uses MySQL first, PostgreSQL second and SQLite third. One database container stays alive for a complete database pass. Each workspace size is seeded once, and subsequent runs clone the saved snapshot. Containers use the `flow-codex-perf-benchmark-` prefix and are removed after each database pass. The runner aborts below 25% free memory and pauses below 15 GiB free disk. It keeps `MAX_LOAD=20` and waits up to 10 minutes for 1-minute load below 8 before each 200-user or burst run. Replica request logs run at WARN and are gzipped after each run.

The API points used 3 repetitions with `2s` of arrivals and `0s` warmup. Requests already in flight could finish after arrivals stopped and had a 30-second timeout. The sessions reused replicas across mixes at the same load and flag. Each API point is a short stress snapshot, so sparse percentiles and runs that hit the timeout should be read with their sample counts. Rollups use the nearest-rank median across successful repetitions. PostgreSQL and MySQL used two replicas with Redis, while the SQLite API lane used one. The API/SDK/MCP load mix measures API-key REST and related HTTP calls. The document benchmark separately probes the SDK and MCP document read.

API small targets 1,000 issues and 20 users across six teams. Medium targets 50,000 issues and 300 users across 30 teams. In the API and startup lanes, the flag controls bounded metadata. The document lane toggles checkpoint acceptance while keeping bounded metadata enabled. The browser and memory lanes use one configuration. The 1-, 10-, 50- and 200-user mixes use a 300 ms pause between requests. Burst uses 200 users with zero pause.

The document rows call `scripts/bench-document-perf.mjs` with checkpoint acceptance off and on at 50 KB, 3 MB and 24 MB. Each repetition attempts five one-character edits. The script submits checkpoint deltas for the 3 MB and 24 MB cases with the flag on and uses full saves at 50 KB in both settings. The first canonical open and subsequent editor opens have separate timings. The memory test uses two in-process replicas sharing one SQLite database and miniredis. It holds issue count at 80 and scales the synthetic metadata collections by 0.1 and 1 for small and medium.

The browser suite serves a Vite production build with one Playwright worker. The desktop viewport is 1440 x 900. The phone viewport is 390 x 844 with touch enabled. The small and medium fixtures contain 50 and 300 issues, respectively. Each cold load starts a fresh browser context against a seeded API. Each transition starts from a loaded app and uses a real click or tap. Navigation ends when destination content is visible and two animation frames have elapsed. Cold LCP and CLS use web-vitals. The transition INP column gives the longest eligible Event Timing entry for the action window. Missing entries are unmeasured. The same-document rows use route readiness for render timing. Long-task values cover navigation and the following 600 ms. Heap is used JavaScript heap after forced GC and excludes DOM and native memory.

The benchmark used darwin 25.6.0 on an arm64 Apple M4 with 10 logical CPUs, 16.0 GiB RAM and 25.3 GiB free disk at capture. The runner reported Node v22.16.0, Go `go version go1.26.3 darwin/arm64` and Docker 29.7.2. The DB images were `mysql:8.4` and `postgres:17-alpine`. SQLite used the application's `modernc.org/sqlite` driver.

## Worst hot spots

Fixture failures and repeated save refusals rank first because they block the affected workflows. Latency rows use repeated tail timings relative to an investigation threshold, with weights for observed request volume, the share of 5xx, timeouts or transport errors, and concurrency. The thresholds are ranking inputs. SQL and lock stages describe work across the replica session or request mix, and their timings can overlap.

| # | operation | scenario | database | size/users | flag/run | tail ms | errors / samples | stage breakdown |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 1 | large-seed.recovery | startup | mysql | large/seed | not measured | not measured | blocked | bounded-default (logical metadata collection recovery, 256 MiB configured spool) record spool byte budget exhausted, bounded-raised (logical metadata collection recovery, 2048 MiB configured spool) record spool byte budget exhausted (29 min), legacy (legacy full seed writer, 8192 MiB configured spool) incomplete and stopped after approximately 90 minutes (90 min) |
| 2 | fixture.authentication | search | mysql | medium/burst | off/3 | not measured | 110534 / 110534 | HTTP 401 dominated 430 repetitions. The shown repetition recorded 110534 denials in 110534 requests. |
| 3 | document.save-refusal | documents | sqlite | large/1 | off/1 | not measured | 3 / 6 | 3 repetitions stopped at HTTP 503. Completed saves in the shown repetition had p95 13223.8 ms and wrote 161504032 B of WAL per edit., load=44ms fallback:callback-read-a-lookup=2ms lock_wait=0ms load=46ms callback=2ms image=50ms records=2760ms metadata=6616ms publication=2ms commit=3087ms rest=14ms |
| 4 | admin.webhooks | integrations | postgres | medium/50 | off/1 | 24227.16 | 16 / 19 | request p95 24227.16 ms, SQL cumulative export (replica session) 1115203.2 ms |
| 5 | search | search | sqlite | medium/200 | off/1 | 27173.99 | 106 / 137 | request p95 27173.99 ms, SQL cumulative export (replica session) 21525658.74 ms |
| 6 | document.update | realtime | postgres | medium/50 | off/2 | 30002.02 | 8 / 13 | request p95 30002.02 ms, SQL cumulative export (replica session) 421779.62 ms, writer lock wait avg (max replica avg) 104.63 ms, max workspace lock hold (run-wide) 8272.63 ms |
| 7 | project.update | realtime | postgres | medium/50 | off/2 | 30001.81 | 8 / 13 | request p95 30001.81 ms, SQL cumulative export (replica session) 421779.62 ms, writer lock wait avg (max replica avg) 104.63 ms, max workspace lock hold (run-wide) 8272.63 ms |
| 8 | workflow.run | integrations | sqlite | medium/50 | off/2 | 30001.14 | 2 / 2 | request p95 30001.14 ms, SQL cumulative export (replica session) 3728437.08 ms |
| 9 | workflow.runs | integrations | sqlite | medium/50 | off/1 | 18504.41 | 14 / 15 | request p95 18504.41 ms, SQL cumulative export (replica session) 3651439.64 ms |
| 10 | project.list | integrations | sqlite | medium/50 | off/1 | 18383.47 | 6 / 6 | request p95 18383.47 ms, SQL cumulative export (replica session) 3651439.64 ms |
| 11 | document.detail | search | sqlite | medium/200 | off/3 | 21211.93 | 19 / 19 | request p95 21211.93 ms, SQL cumulative export (replica session) 28398053.88 ms |
| 12 | document.create | documents-api | postgres | medium/200 | off/1 | 30001.31 | 7 / 16 | request p95 30001.31 ms, SQL cumulative export (replica session) 2530598.84 ms, max workspace lock hold (run-wide) 4468.4 ms |
| 13 | team.settings | mixed | sqlite | medium/200 | off/3 | 17648.89 | 4 / 4 | request p95 17648.89 ms, SQL cumulative export (replica session) 4074824 ms, max workspace lock hold (run-wide) 4700.72 ms |
| 14 | admin.api-keys | mixed | postgres | small/200 | off/3 | 16053.16 | 4 / 4 | request p95 16053.16 ms, SQL cumulative export (replica session) 579913.85 ms, writer lock wait avg (max replica avg) 679.83 ms, max workspace lock hold (run-wide) 3678.5 ms |
| 15 | account.settings | mixed | postgres | small/200 | off/3 | 15731.16 | 5 / 6 | request p95 15731.16 ms, SQL cumulative export (replica session) 579913.85 ms, writer lock wait avg (max replica avg) 679.83 ms, max workspace lock hold (run-wide) 3678.5 ms |

1. **large-seed.recovery**. Stream metadata collection recovery and bound each collection independently, with an explicit disk-backed admission budget before attempting a 200k-issue seed.
2. **fixture.authentication**. Check seeded sessions for each replica after restoring or cloning a snapshot. Compare session row presence and expiry without exposing credentials, then confirm authenticated reads before driving the workload.
3. **document.save-refusal**. Compare full-save metadata and record work with checkpoint deltas. Trace admission, commit and retained allocations on the second edit. Use the document size and flag in the table to reproduce the refusal.
4. **admin.webhooks**. Profile the administrative list with a large workspace and load only webhook rows and the policy required to authorize them.
5. **search**. Batch search candidates and decode only selected result rows. Keep search work inside an explicit admission budget.
6. **document.update**. Prepare document writes from the resident image before the workspace lock and fold large bodies incrementally.
7. **project.update**. Prepare project mutations outside the write lock and publish only changed records.
8. **workflow.run**. Profile the route against a single operation mix and isolate database work, decoding and serialization before changing it.
9. **workflow.runs**. Index due and recent runs by workspace and status, then page scheduler reads.
10. **project.list**. Use a stable project directory snapshot with pagination and encoded response reuse.
11. **document.detail**. Reuse installed document snapshots and avoid repeated body decode for summary reads.
12. **document.create**. Profile the route against a single operation mix and isolate database work, decoding and serialization before changing it.
13. **team.settings**. Profile the route against a single operation mix and isolate database work, decoding and serialization before changing it.
14. **admin.api-keys**. Profile the route against a single operation mix and isolate database work, decoding and serialization before changing it.
15. **account.settings**. Profile the route against a single operation mix and isolate database work, decoding and serialization before changing it.

## Diagnostic evidence

### MySQL recovery and fixture authentication

The 200,000-issue tier exhausted both the 256 MiB and 2 GiB spools during logical metadata collection recovery. The 2 GiB attempt lasted about 29 minutes. The legacy seed writer was stopped after approximately 90 minutes. The raw matrix preserves the attempt records and log paths.

The small and medium restore logs reported success four seconds before the first 401-heavy repetition of each tier. MySQL restore recreated the snapshot database and ran `docker exec` without `-i`, so the client received no SQL. The script treated gzip's broken pipe as success. Both replicas then used a clone without the session rows for the saved fixture cookies. In the small `issues / burst / off / run 1` report, all 100,183 requests returned HTTP 401.

The harness now forwards stdin for both snapshot formats and fails if either side of a MySQL snapshot pipeline fails. The driver checks a seeded reader session on each replica before measuring traffic. Repeat the workload with `--scenario issues --database mysql --size small --concurrency burst --flag off --runs 1 --duration 2s --warmup 0s`.

### SQLite search CPU and connection wait

In `search / medium / 50 / off`, repetition 2 recorded an 18.81 s search p95 and 3 HTTP 503s in 38 search requests. The 3.12 s CPU profile from repetition 1 sampled 2.42 CPU seconds, with 73.55% cumulative in `database/sql.(*DB).QueryContext` and 17.36% flat in `runtime.memmove`. A one-second Go trace from repetition 2 attributed 22.74 of 27.03 summed synchronization-delay seconds to `database/sql.(*DB).conn`. These profiles cover the mixed replica workload. The trace sums waits across goroutines. Measure pool wait and per-query execution separately on a diagnostic reproduction. Files are under `$FLOW_PERF_SCRATCH/results/replica-profiles`.

### Document checkpoint tradeoff

At 3 MB, the median per-run save p95 fell from 3,097.7 ms to 11.1 ms with checkpoints enabled. Median first canonical open rose from 32.2 to 91.3 ms. At 24 MB with checkpoints off, all three runs completed one full save in 12.28 to 13.22 s, then received HTTP 503 on the second edit. The completed full saves wrote 161,504,032 WAL bytes each and peak save RSS reached 4,421.6 MiB. The collaboration join also hit the frame budget in all three off runs. With checkpoints on, all 15 delta saves completed, median save p95 was 54.9 ms, WAL was 23,104 bytes per edit, and median first canonical open was 574.3 ms. Both flags hit HTTP 413 in the separate attempt to create an issue with the same 24 MB content. Use `--scenario documents --size large --concurrency 1 --flag off --runs 3` to reproduce the full-save refusal and join diagnostic.

### Browser cold load and transition timing

Chromium 151.0.7922.34 captured all 84 cold LCP readings and 83 of 84 transition interaction readings. The slowest LCP was 828 ms on the medium desktop inbox, with 2.9 ms of TTFB and 825.1 ms of element render delay. The slowest transition was 368.8 ms on the small desktop issues route. Its action window included a 144 ms interaction, 59 ms of long tasks and a 3.1 ms longest completed API request before readiness. The instrumented pilot is archived under `$FLOW_PERF_SCRATCH/diagnostics/frontend-observer-pilot`. Its init script could not resolve the web-vitals export on `window`. The six production repetitions used the corrected observer.

### SQLite memory stress at 50 users

The first medium repetition recorded 738 MiB peak RSS and 494 MiB peak heap in use. Heap in use settled at 224 MiB after two seconds and a forced GC. Bootstrap returned HTTP 503 on 123 of 169 requests and issue list returned 503 on 18 of 59. The process-wide CPU profile recorded 27.58 CPU seconds across 23.44 s including setup. `encodeHydratedJSON` accounted for 17.62% cumulative CPU. `bootstrapEncodingCapture.Write` accounted for 47.11% of sampled in-use heap at profile time. The profiles represent different observation windows from the peak counters. Measure response encoding and projection admission during cross-replica writes in a follow-up. CPU and heap files for both fixtures are under `$FLOW_PERF_SCRATCH/results/memory`.

### PostgreSQL admission and coverage

Two repetitions of `api-sdk-mcp / medium / 50 / on` were refused before traffic at a 1-minute load of 20.78. Both passed on retry. The original outcomes are in `previousAttempts`. The optional PostgreSQL 200,000-issue tier remains unrun.

### flow-dev 2-vCPU host: project list and workflow lock fixes (2026-12-16)

Measured on the flow-dev host (2 vCPU, 7.6 GiB RAM, Linux), not the host above: PostgreSQL 17 small seed (1,000 issues, 20 users, 6 teams, 2,321 projects), two replicas with Redis, fake model, 50 virtual users, 300 ms think time, 20 s runs (60 s for the write mix), each run on a fresh copy of the same seed. PostgreSQL JIT compiled the project issue-count query on every call (53.8 ms, 30.5 ms of it JIT, against 1.7 ms without JIT); Flow connections now turn JIT off unless the DSN sets it. project.list alone went from p50 1,968 / p95 3,460 ms at 18.8 requests per second to p50 1,139 / p95 2,038 ms at 33.0 requests per second. When the installed source is behind, the project list reads records from SQL; each nested value used a 16 KiB scanner buffer (6.75 MB allocated for a 3 KB record). With value-sized buffers the mixed API run's project.list p95 went from 29.9, 29.7 and 30.0 s (timeouts in every run) to 13.7 and 14.4 s with no timeouts. Resource-free scheduled workflow runs no longer recount issues under the write lock: their lock time per 60 s write run fell from 3.8 s and 11.9 s to 1.3 s and 1.4 s. Write routes still miss the 1 s target (issue.update and project.update p95 8 to 12 s with 503 refusals while a replica reload waits for the writer mutex). Runs at 50 users on this host vary widely (the same build gave mixed p95 of 3.7, 20.4 and 30.0 s), so every run is quoted.

### flow-dev 2-vCPU host: search and document routes (2026-12-16)

Measured on the flow-dev host (2 vCPU, 7.6 GiB RAM, Linux), not the host above: small seeds (1,000 issues, 20 users, 6 teams, 2,321 projects), fake model, 50 virtual users, 300 ms think time, 20 s runs, three runs per point. PostgreSQL 17 and MySQL 8.4 used two replicas, SQLite one. Each comparison ran main and branch binaries on the same seed, so only the server and driver differ.

The load rig now runs ANALYZE on PostgreSQL snapshots and seeds with the server's database settings. Restored databases previously had no planner statistics, so the search match scanned every search document instead of using the trigram index. The seed also recorded different search index rules, so every replica start rewrote the whole search index. Seeds and snapshots taken before these changes should be recreated before comparing runs.

| route | database | main p95 ms (runs) | branch p95 ms (runs) | main 503s | branch 503s |
| --- | --- | --- | --- | --- | --- |
| search | postgres | 15050 / 15071 / 15070 | 7394 / 6322 / 6981 | 36 / 17 / 19 | 13 / 0 / 0 |
| search | sqlite | 2894 / 1902 / 1980 | 1180 / 784 / 780 | 0 / 0 / 0 | 0 / 0 / 0 |
| search | mysql | 8481 / 7150 / 7186 | 6964 / 6730 / 4421 | 11 / 0 / 0 | 0 / 0 / 0 |
| document.create | postgres | 30002 / 29981 / 30001 | 27750 / 30001 / 28922 | 7 / 10 / 8 | 17 / 13 / 13 |
| document.update | postgres | 6750 / 1948 / 2562 | 4164 / 5741 / 1772 | 48 / 60 / 49 | 58 / 59 / 65 |

On an idle host, single PostgreSQL searches fell from 130-200 ms to 30-50 ms for ordinary terms. For a term that matches every project they fell from 0.75-2.6 s to 155-230 ms. Search still misses the 500 ms read target on all three databases. Under 50 users PostgreSQL is CPU-bound on case-insensitive text matching. The fixture's issue texts contain every search word, so each search scans all 1,005 issue documents with ILIKE (about 13 ms), and a term that matches every project scans all metadata documents (about 90 ms). MySQL did not change materially. The main document.update runs also had 8-12 HTTP 403 responses each, from the old driver editing as a team member. Document edits are refused with 503 while a replica reload waits behind writers, and document create and delete still time out at 30 s. Both are writer-design questions recorded with the task.

### flow-dev 2-vCPU host: project list round 2 and workflow lock holds (2026-12-16)

Measured on the flow-dev host (2 vCPU, 7.6 GiB RAM, Linux), not the host above, with the setup of the first flow-dev section. The load fixture now uses the API's ID prefixes (`project_load_*` projects and `issue_`, `comment_`, `activity_` and `relation_` load rig records), so ID lookups take the same path as real data. The round 2 project list fixes were each measured by the work they remove. A page of 40 installed projects took 15,929 spool reads and now takes 7,769. A page of 30 database records over 8 KiB took 33 statements and now takes 5. Matching a plain JSON field name took 6 allocations and now takes at most 1. End to end, project.list alone ran at p50 984 and 1,146 ms (33.9 and 16.4 requests per second) before these fixes and 1,122 and 939 ms (18.7 and 27.5 requests per second) after, so the runs do not separate the builds. Every run has 3-10 s write-lock holds by seeded scheduled workflow runs, and reads wait behind the reloads that follow. Those holds come from the writer's snapshot clone: the first clone in a newly started replica walks the 111 MB projects field (2.3-4.4 s). A clone of a generation that copied unchanged records now reuses the original records' check. In the 60 s write mix that took the clone from 414-743 ms down to 21-210 ms, and write p95 still did not separate the builds. In a PostgreSQL lock-wait log, 31 of 33 waits over 100 ms were writers queueing for the workspace's authorization epoch row (up to 1 s). Write routes still miss the 1 s target: issue.update p95 is 14.7-18.8 s and project.update 12.9-13.6 s, with 503 refusals while a replica reload waits behind writers.

## Matrix coverage

546 rollups have a successful measurement. 112 points were blocked during fixture setup. 230 catalog points remain unrun.

| database | size | API points attempted | all repetitions comparable | some repetitions comparable | zero comparable repetitions |
| --- | --- | --- | --- | --- | --- |
| mysql | small | 112 | 45 | 1 | 66 |
| mysql | medium | 112 | 35 | 0 | 77 |
| postgres | small | 112 | 112 | 0 | 0 |
| postgres | medium | 112 | 112 | 0 | 0 |
| sqlite | small | 112 | 112 | 0 | 0 |
| sqlite | medium | 112 | 112 | 0 | 0 |

HTTP 401 accounted for at least half of all requests in 430 completed repetitions across 144 points. These repetitions have comparison status `auth-rejected`. The original driver status and response counts remain in the JSON and the operation table. Comparison rollups and latency rankings exclude them. The API error rate in the main table covers 5xx and transport errors. The operation table includes 4xx.

| scenario | database | size | users | flag | status |
| --- | --- | --- | --- | --- | --- |
| mixed | mysql | small | 1 | off | ok |
| mixed | mysql | small | 1 | on | ok |
| mixed | mysql | small | 10 | off | ok |
| mixed | mysql | small | 10 | on | ok |
| mixed | mysql | small | 50 | off | ok |
| mixed | mysql | small | 50 | on | auth-rejected |
| mixed | mysql | small | 200 | off | auth-rejected |
| mixed | mysql | small | 200 | on | auth-rejected |
| mixed | mysql | small | burst | off | auth-rejected |
| mixed | mysql | small | burst | on | auth-rejected |
| mixed | postgres | small | 1 | off | ok |
| mixed | postgres | small | 1 | on | ok |
| mixed | postgres | small | 10 | off | ok |
| mixed | postgres | small | 10 | on | ok |
| mixed | postgres | small | 50 | off | ok |
| mixed | postgres | small | 50 | on | ok |
| mixed | postgres | small | 200 | off | ok |
| mixed | postgres | small | 200 | on | ok |
| mixed | postgres | small | burst | off | ok |
| mixed | postgres | small | burst | on | ok |
| mixed | sqlite | small | 1 | off | ok |
| mixed | sqlite | small | 1 | on | ok |
| mixed | sqlite | small | 10 | off | ok |
| mixed | sqlite | small | 10 | on | ok |
| mixed | sqlite | small | 50 | off | ok |
| mixed | sqlite | small | 50 | on | ok |
| mixed | sqlite | small | 200 | off | ok |
| mixed | sqlite | small | 200 | on | ok |
| mixed | sqlite | small | burst | off | ok |
| mixed | sqlite | small | burst | on | ok |
| mixed | mysql | medium | 1 | off | ok |
| mixed | mysql | medium | 1 | on | ok |
| mixed | mysql | medium | 10 | off | ok |
| mixed | mysql | medium | 10 | on | auth-rejected |
| mixed | mysql | medium | 50 | off | auth-rejected |
| mixed | mysql | medium | 50 | on | auth-rejected |
| mixed | mysql | medium | 200 | off | auth-rejected |
| mixed | mysql | medium | 200 | on | auth-rejected |
| mixed | mysql | medium | burst | off | auth-rejected |
| mixed | mysql | medium | burst | on | auth-rejected |
| mixed | postgres | medium | 1 | off | ok |
| mixed | postgres | medium | 1 | on | ok |
| mixed | postgres | medium | 10 | off | ok |
| mixed | postgres | medium | 10 | on | ok |
| mixed | postgres | medium | 50 | off | ok |
| mixed | postgres | medium | 50 | on | ok |
| mixed | postgres | medium | 200 | off | ok |
| mixed | postgres | medium | 200 | on | ok |
| mixed | postgres | medium | burst | off | ok |
| mixed | postgres | medium | burst | on | ok |
| mixed | sqlite | medium | 1 | off | ok |
| mixed | sqlite | medium | 1 | on | ok |
| mixed | sqlite | medium | 10 | off | ok |
| mixed | sqlite | medium | 10 | on | ok |
| mixed | sqlite | medium | 50 | off | ok |
| mixed | sqlite | medium | 50 | on | ok |
| mixed | sqlite | medium | 200 | off | ok |
| mixed | sqlite | medium | 200 | on | ok |
| mixed | sqlite | medium | burst | off | ok |
| mixed | sqlite | medium | burst | on | ok |
| mixed | mysql | large | 1 | off | blocked |
| mixed | mysql | large | 1 | on | blocked |
| mixed | mysql | large | 10 | off | blocked |
| mixed | mysql | large | 10 | on | blocked |
| mixed | mysql | large | 50 | off | blocked |
| mixed | mysql | large | 50 | on | blocked |
| mixed | mysql | large | 200 | off | blocked |
| mixed | mysql | large | 200 | on | blocked |
| mixed | mysql | large | burst | off | blocked |
| mixed | mysql | large | burst | on | blocked |
| mixed | postgres | large | 1 | off | not-run |
| mixed | postgres | large | 1 | on | not-run |
| mixed | postgres | large | 10 | off | not-run |
| mixed | postgres | large | 10 | on | not-run |
| mixed | postgres | large | 50 | off | not-run |
| mixed | postgres | large | 50 | on | not-run |
| mixed | postgres | large | 200 | off | not-run |
| mixed | postgres | large | 200 | on | not-run |
| mixed | postgres | large | burst | off | not-run |
| mixed | postgres | large | burst | on | not-run |
| mixed | sqlite | large | 1 | off | not-run |
| mixed | sqlite | large | 1 | on | not-run |
| mixed | sqlite | large | 10 | off | not-run |
| mixed | sqlite | large | 10 | on | not-run |
| mixed | sqlite | large | 50 | off | not-run |
| mixed | sqlite | large | 50 | on | not-run |
| mixed | sqlite | large | 200 | off | not-run |
| mixed | sqlite | large | 200 | on | not-run |
| mixed | sqlite | large | burst | off | not-run |
| mixed | sqlite | large | burst | on | not-run |
| startup | mysql | small | 1 | off | ok |
| startup | mysql | small | 1 | on | ok |
| startup | postgres | small | 1 | off | ok |
| startup | postgres | small | 1 | on | ok |
| startup | sqlite | small | 1 | off | ok |
| startup | sqlite | small | 1 | on | ok |
| startup | mysql | medium | 1 | off | ok |
| startup | mysql | medium | 1 | on | ok |
| startup | postgres | medium | 1 | off | ok |
| startup | postgres | medium | 1 | on | ok |
| startup | sqlite | medium | 1 | off | ok |
| startup | sqlite | medium | 1 | on | ok |
| startup | mysql | large | 1 | off | blocked |
| startup | mysql | large | 1 | on | blocked |
| startup | postgres | large | 1 | off | not-run |
| startup | postgres | large | 1 | on | not-run |
| startup | sqlite | large | 1 | off | not-run |
| startup | sqlite | large | 1 | on | not-run |
| session | mysql | small | 1 | off | ok |
| session | mysql | small | 1 | on | ok |
| session | mysql | small | 10 | off | ok |
| session | mysql | small | 10 | on | ok |
| session | mysql | small | 50 | off | ok |
| session | mysql | small | 50 | on | auth-rejected |
| session | mysql | small | 200 | off | auth-rejected |
| session | mysql | small | 200 | on | auth-rejected |
| session | mysql | small | burst | off | auth-rejected |
| session | mysql | small | burst | on | auth-rejected |
| session | postgres | small | 1 | off | ok |
| session | postgres | small | 1 | on | ok |
| session | postgres | small | 10 | off | ok |
| session | postgres | small | 10 | on | ok |
| session | postgres | small | 50 | off | ok |
| session | postgres | small | 50 | on | ok |
| session | postgres | small | 200 | off | ok |
| session | postgres | small | 200 | on | ok |
| session | postgres | small | burst | off | ok |
| session | postgres | small | burst | on | ok |
| session | sqlite | small | 1 | off | ok |
| session | sqlite | small | 1 | on | ok |
| session | sqlite | small | 10 | off | ok |
| session | sqlite | small | 10 | on | ok |
| session | sqlite | small | 50 | off | ok |
| session | sqlite | small | 50 | on | ok |
| session | sqlite | small | 200 | off | ok |
| session | sqlite | small | 200 | on | ok |
| session | sqlite | small | burst | off | ok |
| session | sqlite | small | burst | on | ok |
| session | mysql | medium | 1 | off | ok |
| session | mysql | medium | 1 | on | ok |
| session | mysql | medium | 10 | off | ok |
| session | mysql | medium | 10 | on | auth-rejected |
| session | mysql | medium | 50 | off | auth-rejected |
| session | mysql | medium | 50 | on | auth-rejected |
| session | mysql | medium | 200 | off | auth-rejected |
| session | mysql | medium | 200 | on | auth-rejected |
| session | mysql | medium | burst | off | auth-rejected |
| session | mysql | medium | burst | on | auth-rejected |
| session | postgres | medium | 1 | off | ok |
| session | postgres | medium | 1 | on | ok |
| session | postgres | medium | 10 | off | ok |
| session | postgres | medium | 10 | on | ok |
| session | postgres | medium | 50 | off | ok |
| session | postgres | medium | 50 | on | ok |
| session | postgres | medium | 200 | off | ok |
| session | postgres | medium | 200 | on | ok |
| session | postgres | medium | burst | off | ok |
| session | postgres | medium | burst | on | ok |
| session | sqlite | medium | 1 | off | ok |
| session | sqlite | medium | 1 | on | ok |
| session | sqlite | medium | 10 | off | ok |
| session | sqlite | medium | 10 | on | ok |
| session | sqlite | medium | 50 | off | ok |
| session | sqlite | medium | 50 | on | ok |
| session | sqlite | medium | 200 | off | ok |
| session | sqlite | medium | 200 | on | ok |
| session | sqlite | medium | burst | off | ok |
| session | sqlite | medium | burst | on | ok |
| session | mysql | large | 1 | off | blocked |
| session | mysql | large | 1 | on | blocked |
| session | mysql | large | 10 | off | blocked |
| session | mysql | large | 10 | on | blocked |
| session | mysql | large | 50 | off | blocked |
| session | mysql | large | 50 | on | blocked |
| session | mysql | large | 200 | off | blocked |
| session | mysql | large | 200 | on | blocked |
| session | mysql | large | burst | off | blocked |
| session | mysql | large | burst | on | blocked |
| session | postgres | large | 1 | off | not-run |
| session | postgres | large | 1 | on | not-run |
| session | postgres | large | 10 | off | not-run |
| session | postgres | large | 10 | on | not-run |
| session | postgres | large | 50 | off | not-run |
| session | postgres | large | 50 | on | not-run |
| session | postgres | large | 200 | off | not-run |
| session | postgres | large | 200 | on | not-run |
| session | postgres | large | burst | off | not-run |
| session | postgres | large | burst | on | not-run |
| session | sqlite | large | 1 | off | not-run |
| session | sqlite | large | 1 | on | not-run |
| session | sqlite | large | 10 | off | not-run |
| session | sqlite | large | 10 | on | not-run |
| session | sqlite | large | 50 | off | not-run |
| session | sqlite | large | 50 | on | not-run |
| session | sqlite | large | 200 | off | not-run |
| session | sqlite | large | 200 | on | not-run |
| session | sqlite | large | burst | off | not-run |
| session | sqlite | large | burst | on | not-run |
| issues | mysql | small | 1 | off | ok |
| issues | mysql | small | 1 | on | ok |
| issues | mysql | small | 10 | off | ok |
| issues | mysql | small | 10 | on | ok |
| issues | mysql | small | 50 | off | ok |
| issues | mysql | small | 50 | on | auth-rejected |
| issues | mysql | small | 200 | off | auth-rejected |
| issues | mysql | small | 200 | on | auth-rejected |
| issues | mysql | small | burst | off | auth-rejected |
| issues | mysql | small | burst | on | auth-rejected |
| issues | postgres | small | 1 | off | ok |
| issues | postgres | small | 1 | on | ok |
| issues | postgres | small | 10 | off | ok |
| issues | postgres | small | 10 | on | ok |
| issues | postgres | small | 50 | off | ok |
| issues | postgres | small | 50 | on | ok |
| issues | postgres | small | 200 | off | ok |
| issues | postgres | small | 200 | on | ok |
| issues | postgres | small | burst | off | ok |
| issues | postgres | small | burst | on | ok |
| issues | sqlite | small | 1 | off | ok |
| issues | sqlite | small | 1 | on | ok |
| issues | sqlite | small | 10 | off | ok |
| issues | sqlite | small | 10 | on | ok |
| issues | sqlite | small | 50 | off | ok |
| issues | sqlite | small | 50 | on | ok |
| issues | sqlite | small | 200 | off | ok |
| issues | sqlite | small | 200 | on | ok |
| issues | sqlite | small | burst | off | ok |
| issues | sqlite | small | burst | on | ok |
| issues | mysql | medium | 1 | off | ok |
| issues | mysql | medium | 1 | on | ok |
| issues | mysql | medium | 10 | off | ok |
| issues | mysql | medium | 10 | on | auth-rejected |
| issues | mysql | medium | 50 | off | auth-rejected |
| issues | mysql | medium | 50 | on | auth-rejected |
| issues | mysql | medium | 200 | off | auth-rejected |
| issues | mysql | medium | 200 | on | auth-rejected |
| issues | mysql | medium | burst | off | auth-rejected |
| issues | mysql | medium | burst | on | auth-rejected |
| issues | postgres | medium | 1 | off | ok |
| issues | postgres | medium | 1 | on | ok |
| issues | postgres | medium | 10 | off | ok |
| issues | postgres | medium | 10 | on | ok |
| issues | postgres | medium | 50 | off | ok |
| issues | postgres | medium | 50 | on | ok |
| issues | postgres | medium | 200 | off | ok |
| issues | postgres | medium | 200 | on | ok |
| issues | postgres | medium | burst | off | ok |
| issues | postgres | medium | burst | on | ok |
| issues | sqlite | medium | 1 | off | ok |
| issues | sqlite | medium | 1 | on | ok |
| issues | sqlite | medium | 10 | off | ok |
| issues | sqlite | medium | 10 | on | ok |
| issues | sqlite | medium | 50 | off | ok |
| issues | sqlite | medium | 50 | on | ok |
| issues | sqlite | medium | 200 | off | ok |
| issues | sqlite | medium | 200 | on | ok |
| issues | sqlite | medium | burst | off | ok |
| issues | sqlite | medium | burst | on | ok |
| issues | mysql | large | 1 | off | blocked |
| issues | mysql | large | 1 | on | blocked |
| issues | mysql | large | 10 | off | blocked |
| issues | mysql | large | 10 | on | blocked |
| issues | mysql | large | 50 | off | blocked |
| issues | mysql | large | 50 | on | blocked |
| issues | mysql | large | 200 | off | blocked |
| issues | mysql | large | 200 | on | blocked |
| issues | mysql | large | burst | off | blocked |
| issues | mysql | large | burst | on | blocked |
| issues | postgres | large | 1 | off | not-run |
| issues | postgres | large | 1 | on | not-run |
| issues | postgres | large | 10 | off | not-run |
| issues | postgres | large | 10 | on | not-run |
| issues | postgres | large | 50 | off | not-run |
| issues | postgres | large | 50 | on | not-run |
| issues | postgres | large | 200 | off | not-run |
| issues | postgres | large | 200 | on | not-run |
| issues | postgres | large | burst | off | not-run |
| issues | postgres | large | burst | on | not-run |
| issues | sqlite | large | 1 | off | not-run |
| issues | sqlite | large | 1 | on | not-run |
| issues | sqlite | large | 10 | off | not-run |
| issues | sqlite | large | 10 | on | not-run |
| issues | sqlite | large | 50 | off | not-run |
| issues | sqlite | large | 50 | on | not-run |
| issues | sqlite | large | 200 | off | not-run |
| issues | sqlite | large | 200 | on | not-run |
| issues | sqlite | large | burst | off | not-run |
| issues | sqlite | large | burst | on | not-run |
| comments | mysql | small | 1 | off | ok |
| comments | mysql | small | 1 | on | ok |
| comments | mysql | small | 10 | off | ok |
| comments | mysql | small | 10 | on | ok |
| comments | mysql | small | 50 | off | ok,auth-rejected |
| comments | mysql | small | 50 | on | auth-rejected |
| comments | mysql | small | 200 | off | auth-rejected |
| comments | mysql | small | 200 | on | auth-rejected |
| comments | mysql | small | burst | off | auth-rejected |
| comments | mysql | small | burst | on | auth-rejected |
| comments | postgres | small | 1 | off | ok |
| comments | postgres | small | 1 | on | ok |
| comments | postgres | small | 10 | off | ok |
| comments | postgres | small | 10 | on | ok |
| comments | postgres | small | 50 | off | ok |
| comments | postgres | small | 50 | on | ok |
| comments | postgres | small | 200 | off | ok |
| comments | postgres | small | 200 | on | ok |
| comments | postgres | small | burst | off | ok |
| comments | postgres | small | burst | on | ok |
| comments | sqlite | small | 1 | off | ok |
| comments | sqlite | small | 1 | on | ok |
| comments | sqlite | small | 10 | off | ok |
| comments | sqlite | small | 10 | on | ok |
| comments | sqlite | small | 50 | off | ok |
| comments | sqlite | small | 50 | on | ok |
| comments | sqlite | small | 200 | off | ok |
| comments | sqlite | small | 200 | on | ok |
| comments | sqlite | small | burst | off | ok |
| comments | sqlite | small | burst | on | ok |
| comments | mysql | medium | 1 | off | ok |
| comments | mysql | medium | 1 | on | ok |
| comments | mysql | medium | 10 | off | ok |
| comments | mysql | medium | 10 | on | auth-rejected |
| comments | mysql | medium | 50 | off | auth-rejected |
| comments | mysql | medium | 50 | on | auth-rejected |
| comments | mysql | medium | 200 | off | auth-rejected |
| comments | mysql | medium | 200 | on | auth-rejected |
| comments | mysql | medium | burst | off | auth-rejected |
| comments | mysql | medium | burst | on | auth-rejected |
| comments | postgres | medium | 1 | off | ok |
| comments | postgres | medium | 1 | on | ok |
| comments | postgres | medium | 10 | off | ok |
| comments | postgres | medium | 10 | on | ok |
| comments | postgres | medium | 50 | off | ok |
| comments | postgres | medium | 50 | on | ok |
| comments | postgres | medium | 200 | off | ok |
| comments | postgres | medium | 200 | on | ok |
| comments | postgres | medium | burst | off | ok |
| comments | postgres | medium | burst | on | ok |
| comments | sqlite | medium | 1 | off | ok |
| comments | sqlite | medium | 1 | on | ok |
| comments | sqlite | medium | 10 | off | ok |
| comments | sqlite | medium | 10 | on | ok |
| comments | sqlite | medium | 50 | off | ok |
| comments | sqlite | medium | 50 | on | ok |
| comments | sqlite | medium | 200 | off | ok |
| comments | sqlite | medium | 200 | on | ok |
| comments | sqlite | medium | burst | off | ok |
| comments | sqlite | medium | burst | on | ok |
| comments | mysql | large | 1 | off | blocked |
| comments | mysql | large | 1 | on | blocked |
| comments | mysql | large | 10 | off | blocked |
| comments | mysql | large | 10 | on | blocked |
| comments | mysql | large | 50 | off | blocked |
| comments | mysql | large | 50 | on | blocked |
| comments | mysql | large | 200 | off | blocked |
| comments | mysql | large | 200 | on | blocked |
| comments | mysql | large | burst | off | blocked |
| comments | mysql | large | burst | on | blocked |
| comments | postgres | large | 1 | off | not-run |
| comments | postgres | large | 1 | on | not-run |
| comments | postgres | large | 10 | off | not-run |
| comments | postgres | large | 10 | on | not-run |
| comments | postgres | large | 50 | off | not-run |
| comments | postgres | large | 50 | on | not-run |
| comments | postgres | large | 200 | off | not-run |
| comments | postgres | large | 200 | on | not-run |
| comments | postgres | large | burst | off | not-run |
| comments | postgres | large | burst | on | not-run |
| comments | sqlite | large | 1 | off | not-run |
| comments | sqlite | large | 1 | on | not-run |
| comments | sqlite | large | 10 | off | not-run |
| comments | sqlite | large | 10 | on | not-run |
| comments | sqlite | large | 50 | off | not-run |
| comments | sqlite | large | 50 | on | not-run |
| comments | sqlite | large | 200 | off | not-run |
| comments | sqlite | large | 200 | on | not-run |
| comments | sqlite | large | burst | off | not-run |
| comments | sqlite | large | burst | on | not-run |
| documents-api | mysql | small | 1 | off | auth-rejected |
| documents-api | mysql | small | 1 | on | auth-rejected |
| documents-api | mysql | small | 10 | off | auth-rejected |
| documents-api | mysql | small | 10 | on | auth-rejected |
| documents-api | mysql | small | 50 | off | auth-rejected |
| documents-api | mysql | small | 50 | on | auth-rejected |
| documents-api | mysql | small | 200 | off | auth-rejected |
| documents-api | mysql | small | 200 | on | auth-rejected |
| documents-api | mysql | small | burst | off | auth-rejected |
| documents-api | mysql | small | burst | on | auth-rejected |
| documents-api | postgres | small | 1 | off | ok |
| documents-api | postgres | small | 1 | on | ok |
| documents-api | postgres | small | 10 | off | ok |
| documents-api | postgres | small | 10 | on | ok |
| documents-api | postgres | small | 50 | off | ok |
| documents-api | postgres | small | 50 | on | ok |
| documents-api | postgres | small | 200 | off | ok |
| documents-api | postgres | small | 200 | on | ok |
| documents-api | postgres | small | burst | off | ok |
| documents-api | postgres | small | burst | on | ok |
| documents-api | sqlite | small | 1 | off | ok |
| documents-api | sqlite | small | 1 | on | ok |
| documents-api | sqlite | small | 10 | off | ok |
| documents-api | sqlite | small | 10 | on | ok |
| documents-api | sqlite | small | 50 | off | ok |
| documents-api | sqlite | small | 50 | on | ok |
| documents-api | sqlite | small | 200 | off | ok |
| documents-api | sqlite | small | 200 | on | ok |
| documents-api | sqlite | small | burst | off | ok |
| documents-api | sqlite | small | burst | on | ok |
| documents-api | mysql | medium | 1 | off | ok |
| documents-api | mysql | medium | 1 | on | ok |
| documents-api | mysql | medium | 10 | off | ok |
| documents-api | mysql | medium | 10 | on | auth-rejected |
| documents-api | mysql | medium | 50 | off | auth-rejected |
| documents-api | mysql | medium | 50 | on | auth-rejected |
| documents-api | mysql | medium | 200 | off | auth-rejected |
| documents-api | mysql | medium | 200 | on | auth-rejected |
| documents-api | mysql | medium | burst | off | auth-rejected |
| documents-api | mysql | medium | burst | on | auth-rejected |
| documents-api | postgres | medium | 1 | off | ok |
| documents-api | postgres | medium | 1 | on | ok |
| documents-api | postgres | medium | 10 | off | ok |
| documents-api | postgres | medium | 10 | on | ok |
| documents-api | postgres | medium | 50 | off | ok |
| documents-api | postgres | medium | 50 | on | ok |
| documents-api | postgres | medium | 200 | off | ok |
| documents-api | postgres | medium | 200 | on | ok |
| documents-api | postgres | medium | burst | off | ok |
| documents-api | postgres | medium | burst | on | ok |
| documents-api | sqlite | medium | 1 | off | ok |
| documents-api | sqlite | medium | 1 | on | ok |
| documents-api | sqlite | medium | 10 | off | ok |
| documents-api | sqlite | medium | 10 | on | ok |
| documents-api | sqlite | medium | 50 | off | ok |
| documents-api | sqlite | medium | 50 | on | ok |
| documents-api | sqlite | medium | 200 | off | ok |
| documents-api | sqlite | medium | 200 | on | ok |
| documents-api | sqlite | medium | burst | off | ok |
| documents-api | sqlite | medium | burst | on | ok |
| documents-api | mysql | large | 1 | off | blocked |
| documents-api | mysql | large | 1 | on | blocked |
| documents-api | mysql | large | 10 | off | blocked |
| documents-api | mysql | large | 10 | on | blocked |
| documents-api | mysql | large | 50 | off | blocked |
| documents-api | mysql | large | 50 | on | blocked |
| documents-api | mysql | large | 200 | off | blocked |
| documents-api | mysql | large | 200 | on | blocked |
| documents-api | mysql | large | burst | off | blocked |
| documents-api | mysql | large | burst | on | blocked |
| documents-api | postgres | large | 1 | off | not-run |
| documents-api | postgres | large | 1 | on | not-run |
| documents-api | postgres | large | 10 | off | not-run |
| documents-api | postgres | large | 10 | on | not-run |
| documents-api | postgres | large | 50 | off | not-run |
| documents-api | postgres | large | 50 | on | not-run |
| documents-api | postgres | large | 200 | off | not-run |
| documents-api | postgres | large | 200 | on | not-run |
| documents-api | postgres | large | burst | off | not-run |
| documents-api | postgres | large | burst | on | not-run |
| documents-api | sqlite | large | 1 | off | not-run |
| documents-api | sqlite | large | 1 | on | not-run |
| documents-api | sqlite | large | 10 | off | not-run |
| documents-api | sqlite | large | 10 | on | not-run |
| documents-api | sqlite | large | 50 | off | not-run |
| documents-api | sqlite | large | 50 | on | not-run |
| documents-api | sqlite | large | 200 | off | not-run |
| documents-api | sqlite | large | 200 | on | not-run |
| documents-api | sqlite | large | burst | off | not-run |
| documents-api | sqlite | large | burst | on | not-run |
| projects | mysql | small | 1 | off | ok |
| projects | mysql | small | 1 | on | ok |
| projects | mysql | small | 10 | off | ok |
| projects | mysql | small | 10 | on | ok |
| projects | mysql | small | 50 | off | auth-rejected |
| projects | mysql | small | 50 | on | auth-rejected |
| projects | mysql | small | 200 | off | auth-rejected |
| projects | mysql | small | 200 | on | auth-rejected |
| projects | mysql | small | burst | off | auth-rejected |
| projects | mysql | small | burst | on | auth-rejected |
| projects | postgres | small | 1 | off | ok |
| projects | postgres | small | 1 | on | ok |
| projects | postgres | small | 10 | off | ok |
| projects | postgres | small | 10 | on | ok |
| projects | postgres | small | 50 | off | ok |
| projects | postgres | small | 50 | on | ok |
| projects | postgres | small | 200 | off | ok |
| projects | postgres | small | 200 | on | ok |
| projects | postgres | small | burst | off | ok |
| projects | postgres | small | burst | on | ok |
| projects | sqlite | small | 1 | off | ok |
| projects | sqlite | small | 1 | on | ok |
| projects | sqlite | small | 10 | off | ok |
| projects | sqlite | small | 10 | on | ok |
| projects | sqlite | small | 50 | off | ok |
| projects | sqlite | small | 50 | on | ok |
| projects | sqlite | small | 200 | off | ok |
| projects | sqlite | small | 200 | on | ok |
| projects | sqlite | small | burst | off | ok |
| projects | sqlite | small | burst | on | ok |
| projects | mysql | medium | 1 | off | ok |
| projects | mysql | medium | 1 | on | ok |
| projects | mysql | medium | 10 | off | ok |
| projects | mysql | medium | 10 | on | auth-rejected |
| projects | mysql | medium | 50 | off | auth-rejected |
| projects | mysql | medium | 50 | on | auth-rejected |
| projects | mysql | medium | 200 | off | auth-rejected |
| projects | mysql | medium | 200 | on | auth-rejected |
| projects | mysql | medium | burst | off | auth-rejected |
| projects | mysql | medium | burst | on | auth-rejected |
| projects | postgres | medium | 1 | off | ok |
| projects | postgres | medium | 1 | on | ok |
| projects | postgres | medium | 10 | off | ok |
| projects | postgres | medium | 10 | on | ok |
| projects | postgres | medium | 50 | off | ok |
| projects | postgres | medium | 50 | on | ok |
| projects | postgres | medium | 200 | off | ok |
| projects | postgres | medium | 200 | on | ok |
| projects | postgres | medium | burst | off | ok |
| projects | postgres | medium | burst | on | ok |
| projects | sqlite | medium | 1 | off | ok |
| projects | sqlite | medium | 1 | on | ok |
| projects | sqlite | medium | 10 | off | ok |
| projects | sqlite | medium | 10 | on | ok |
| projects | sqlite | medium | 50 | off | ok |
| projects | sqlite | medium | 50 | on | ok |
| projects | sqlite | medium | 200 | off | ok |
| projects | sqlite | medium | 200 | on | ok |
| projects | sqlite | medium | burst | off | ok |
| projects | sqlite | medium | burst | on | ok |
| projects | mysql | large | 1 | off | blocked |
| projects | mysql | large | 1 | on | blocked |
| projects | mysql | large | 10 | off | blocked |
| projects | mysql | large | 10 | on | blocked |
| projects | mysql | large | 50 | off | blocked |
| projects | mysql | large | 50 | on | blocked |
| projects | mysql | large | 200 | off | blocked |
| projects | mysql | large | 200 | on | blocked |
| projects | mysql | large | burst | off | blocked |
| projects | mysql | large | burst | on | blocked |
| projects | postgres | large | 1 | off | not-run |
| projects | postgres | large | 1 | on | not-run |
| projects | postgres | large | 10 | off | not-run |
| projects | postgres | large | 10 | on | not-run |
| projects | postgres | large | 50 | off | not-run |
| projects | postgres | large | 50 | on | not-run |
| projects | postgres | large | 200 | off | not-run |
| projects | postgres | large | 200 | on | not-run |
| projects | postgres | large | burst | off | not-run |
| projects | postgres | large | burst | on | not-run |
| projects | sqlite | large | 1 | off | not-run |
| projects | sqlite | large | 1 | on | not-run |
| projects | sqlite | large | 10 | off | not-run |
| projects | sqlite | large | 10 | on | not-run |
| projects | sqlite | large | 50 | off | not-run |
| projects | sqlite | large | 50 | on | not-run |
| projects | sqlite | large | 200 | off | not-run |
| projects | sqlite | large | 200 | on | not-run |
| projects | sqlite | large | burst | off | not-run |
| projects | sqlite | large | burst | on | not-run |
| inbox | mysql | small | 1 | off | ok |
| inbox | mysql | small | 1 | on | ok |
| inbox | mysql | small | 10 | off | ok |
| inbox | mysql | small | 10 | on | ok |
| inbox | mysql | small | 50 | off | auth-rejected |
| inbox | mysql | small | 50 | on | auth-rejected |
| inbox | mysql | small | 200 | off | auth-rejected |
| inbox | mysql | small | 200 | on | auth-rejected |
| inbox | mysql | small | burst | off | auth-rejected |
| inbox | mysql | small | burst | on | auth-rejected |
| inbox | postgres | small | 1 | off | ok |
| inbox | postgres | small | 1 | on | ok |
| inbox | postgres | small | 10 | off | ok |
| inbox | postgres | small | 10 | on | ok |
| inbox | postgres | small | 50 | off | ok |
| inbox | postgres | small | 50 | on | ok |
| inbox | postgres | small | 200 | off | ok |
| inbox | postgres | small | 200 | on | ok |
| inbox | postgres | small | burst | off | ok |
| inbox | postgres | small | burst | on | ok |
| inbox | sqlite | small | 1 | off | ok |
| inbox | sqlite | small | 1 | on | ok |
| inbox | sqlite | small | 10 | off | ok |
| inbox | sqlite | small | 10 | on | ok |
| inbox | sqlite | small | 50 | off | ok |
| inbox | sqlite | small | 50 | on | ok |
| inbox | sqlite | small | 200 | off | ok |
| inbox | sqlite | small | 200 | on | ok |
| inbox | sqlite | small | burst | off | ok |
| inbox | sqlite | small | burst | on | ok |
| inbox | mysql | medium | 1 | off | ok |
| inbox | mysql | medium | 1 | on | ok |
| inbox | mysql | medium | 10 | off | ok |
| inbox | mysql | medium | 10 | on | auth-rejected |
| inbox | mysql | medium | 50 | off | auth-rejected |
| inbox | mysql | medium | 50 | on | auth-rejected |
| inbox | mysql | medium | 200 | off | auth-rejected |
| inbox | mysql | medium | 200 | on | auth-rejected |
| inbox | mysql | medium | burst | off | auth-rejected |
| inbox | mysql | medium | burst | on | auth-rejected |
| inbox | postgres | medium | 1 | off | ok |
| inbox | postgres | medium | 1 | on | ok |
| inbox | postgres | medium | 10 | off | ok |
| inbox | postgres | medium | 10 | on | ok |
| inbox | postgres | medium | 50 | off | ok |
| inbox | postgres | medium | 50 | on | ok |
| inbox | postgres | medium | 200 | off | ok |
| inbox | postgres | medium | 200 | on | ok |
| inbox | postgres | medium | burst | off | ok |
| inbox | postgres | medium | burst | on | ok |
| inbox | sqlite | medium | 1 | off | ok |
| inbox | sqlite | medium | 1 | on | ok |
| inbox | sqlite | medium | 10 | off | ok |
| inbox | sqlite | medium | 10 | on | ok |
| inbox | sqlite | medium | 50 | off | ok |
| inbox | sqlite | medium | 50 | on | ok |
| inbox | sqlite | medium | 200 | off | ok |
| inbox | sqlite | medium | 200 | on | ok |
| inbox | sqlite | medium | burst | off | ok |
| inbox | sqlite | medium | burst | on | ok |
| inbox | mysql | large | 1 | off | blocked |
| inbox | mysql | large | 1 | on | blocked |
| inbox | mysql | large | 10 | off | blocked |
| inbox | mysql | large | 10 | on | blocked |
| inbox | mysql | large | 50 | off | blocked |
| inbox | mysql | large | 50 | on | blocked |
| inbox | mysql | large | 200 | off | blocked |
| inbox | mysql | large | 200 | on | blocked |
| inbox | mysql | large | burst | off | blocked |
| inbox | mysql | large | burst | on | blocked |
| inbox | postgres | large | 1 | off | not-run |
| inbox | postgres | large | 1 | on | not-run |
| inbox | postgres | large | 10 | off | not-run |
| inbox | postgres | large | 10 | on | not-run |
| inbox | postgres | large | 50 | off | not-run |
| inbox | postgres | large | 50 | on | not-run |
| inbox | postgres | large | 200 | off | not-run |
| inbox | postgres | large | 200 | on | not-run |
| inbox | postgres | large | burst | off | not-run |
| inbox | postgres | large | burst | on | not-run |
| inbox | sqlite | large | 1 | off | not-run |
| inbox | sqlite | large | 1 | on | not-run |
| inbox | sqlite | large | 10 | off | not-run |
| inbox | sqlite | large | 10 | on | not-run |
| inbox | sqlite | large | 50 | off | not-run |
| inbox | sqlite | large | 50 | on | not-run |
| inbox | sqlite | large | 200 | off | not-run |
| inbox | sqlite | large | 200 | on | not-run |
| inbox | sqlite | large | burst | off | not-run |
| inbox | sqlite | large | burst | on | not-run |
| realtime | mysql | small | 1 | off | ok |
| realtime | mysql | small | 1 | on | ok |
| realtime | mysql | small | 10 | off | ok |
| realtime | mysql | small | 10 | on | ok |
| realtime | mysql | small | 50 | off | auth-rejected |
| realtime | mysql | small | 50 | on | auth-rejected |
| realtime | mysql | small | 200 | off | auth-rejected |
| realtime | mysql | small | 200 | on | auth-rejected |
| realtime | mysql | small | burst | off | auth-rejected |
| realtime | mysql | small | burst | on | auth-rejected |
| realtime | postgres | small | 1 | off | ok |
| realtime | postgres | small | 1 | on | ok |
| realtime | postgres | small | 10 | off | ok |
| realtime | postgres | small | 10 | on | ok |
| realtime | postgres | small | 50 | off | ok |
| realtime | postgres | small | 50 | on | ok |
| realtime | postgres | small | 200 | off | ok |
| realtime | postgres | small | 200 | on | ok |
| realtime | postgres | small | burst | off | ok |
| realtime | postgres | small | burst | on | ok |
| realtime | sqlite | small | 1 | off | ok |
| realtime | sqlite | small | 1 | on | ok |
| realtime | sqlite | small | 10 | off | ok |
| realtime | sqlite | small | 10 | on | ok |
| realtime | sqlite | small | 50 | off | ok |
| realtime | sqlite | small | 50 | on | ok |
| realtime | sqlite | small | 200 | off | ok |
| realtime | sqlite | small | 200 | on | ok |
| realtime | sqlite | small | burst | off | ok |
| realtime | sqlite | small | burst | on | ok |
| realtime | mysql | medium | 1 | off | ok |
| realtime | mysql | medium | 1 | on | ok |
| realtime | mysql | medium | 10 | off | ok |
| realtime | mysql | medium | 10 | on | auth-rejected |
| realtime | mysql | medium | 50 | off | auth-rejected |
| realtime | mysql | medium | 50 | on | auth-rejected |
| realtime | mysql | medium | 200 | off | auth-rejected |
| realtime | mysql | medium | 200 | on | auth-rejected |
| realtime | mysql | medium | burst | off | auth-rejected |
| realtime | mysql | medium | burst | on | auth-rejected |
| realtime | postgres | medium | 1 | off | ok |
| realtime | postgres | medium | 1 | on | ok |
| realtime | postgres | medium | 10 | off | ok |
| realtime | postgres | medium | 10 | on | ok |
| realtime | postgres | medium | 50 | off | ok |
| realtime | postgres | medium | 50 | on | ok |
| realtime | postgres | medium | 200 | off | ok |
| realtime | postgres | medium | 200 | on | ok |
| realtime | postgres | medium | burst | off | ok |
| realtime | postgres | medium | burst | on | ok |
| realtime | sqlite | medium | 1 | off | ok |
| realtime | sqlite | medium | 1 | on | ok |
| realtime | sqlite | medium | 10 | off | ok |
| realtime | sqlite | medium | 10 | on | ok |
| realtime | sqlite | medium | 50 | off | ok |
| realtime | sqlite | medium | 50 | on | ok |
| realtime | sqlite | medium | 200 | off | ok |
| realtime | sqlite | medium | 200 | on | ok |
| realtime | sqlite | medium | burst | off | ok |
| realtime | sqlite | medium | burst | on | ok |
| realtime | mysql | large | 1 | off | blocked |
| realtime | mysql | large | 1 | on | blocked |
| realtime | mysql | large | 10 | off | blocked |
| realtime | mysql | large | 10 | on | blocked |
| realtime | mysql | large | 50 | off | blocked |
| realtime | mysql | large | 50 | on | blocked |
| realtime | mysql | large | 200 | off | blocked |
| realtime | mysql | large | 200 | on | blocked |
| realtime | mysql | large | burst | off | blocked |
| realtime | mysql | large | burst | on | blocked |
| realtime | postgres | large | 1 | off | not-run |
| realtime | postgres | large | 1 | on | not-run |
| realtime | postgres | large | 10 | off | not-run |
| realtime | postgres | large | 10 | on | not-run |
| realtime | postgres | large | 50 | off | not-run |
| realtime | postgres | large | 50 | on | not-run |
| realtime | postgres | large | 200 | off | not-run |
| realtime | postgres | large | 200 | on | not-run |
| realtime | postgres | large | burst | off | not-run |
| realtime | postgres | large | burst | on | not-run |
| realtime | sqlite | large | 1 | off | not-run |
| realtime | sqlite | large | 1 | on | not-run |
| realtime | sqlite | large | 10 | off | not-run |
| realtime | sqlite | large | 10 | on | not-run |
| realtime | sqlite | large | 50 | off | not-run |
| realtime | sqlite | large | 50 | on | not-run |
| realtime | sqlite | large | 200 | off | not-run |
| realtime | sqlite | large | 200 | on | not-run |
| realtime | sqlite | large | burst | off | not-run |
| realtime | sqlite | large | burst | on | not-run |
| search | mysql | small | 1 | off | ok |
| search | mysql | small | 1 | on | ok |
| search | mysql | small | 10 | off | ok |
| search | mysql | small | 10 | on | ok |
| search | mysql | small | 50 | off | auth-rejected |
| search | mysql | small | 50 | on | auth-rejected |
| search | mysql | small | 200 | off | auth-rejected |
| search | mysql | small | 200 | on | auth-rejected |
| search | mysql | small | burst | off | auth-rejected |
| search | mysql | small | burst | on | auth-rejected |
| search | postgres | small | 1 | off | ok |
| search | postgres | small | 1 | on | ok |
| search | postgres | small | 10 | off | ok |
| search | postgres | small | 10 | on | ok |
| search | postgres | small | 50 | off | ok |
| search | postgres | small | 50 | on | ok |
| search | postgres | small | 200 | off | ok |
| search | postgres | small | 200 | on | ok |
| search | postgres | small | burst | off | ok |
| search | postgres | small | burst | on | ok |
| search | sqlite | small | 1 | off | ok |
| search | sqlite | small | 1 | on | ok |
| search | sqlite | small | 10 | off | ok |
| search | sqlite | small | 10 | on | ok |
| search | sqlite | small | 50 | off | ok |
| search | sqlite | small | 50 | on | ok |
| search | sqlite | small | 200 | off | ok |
| search | sqlite | small | 200 | on | ok |
| search | sqlite | small | burst | off | ok |
| search | sqlite | small | burst | on | ok |
| search | mysql | medium | 1 | off | ok |
| search | mysql | medium | 1 | on | ok |
| search | mysql | medium | 10 | off | ok |
| search | mysql | medium | 10 | on | auth-rejected |
| search | mysql | medium | 50 | off | auth-rejected |
| search | mysql | medium | 50 | on | auth-rejected |
| search | mysql | medium | 200 | off | auth-rejected |
| search | mysql | medium | 200 | on | auth-rejected |
| search | mysql | medium | burst | off | auth-rejected |
| search | mysql | medium | burst | on | auth-rejected |
| search | postgres | medium | 1 | off | ok |
| search | postgres | medium | 1 | on | ok |
| search | postgres | medium | 10 | off | ok |
| search | postgres | medium | 10 | on | ok |
| search | postgres | medium | 50 | off | ok |
| search | postgres | medium | 50 | on | ok |
| search | postgres | medium | 200 | off | ok |
| search | postgres | medium | 200 | on | ok |
| search | postgres | medium | burst | off | ok |
| search | postgres | medium | burst | on | ok |
| search | sqlite | medium | 1 | off | ok |
| search | sqlite | medium | 1 | on | ok |
| search | sqlite | medium | 10 | off | ok |
| search | sqlite | medium | 10 | on | ok |
| search | sqlite | medium | 50 | off | ok |
| search | sqlite | medium | 50 | on | ok |
| search | sqlite | medium | 200 | off | ok |
| search | sqlite | medium | 200 | on | ok |
| search | sqlite | medium | burst | off | ok |
| search | sqlite | medium | burst | on | ok |
| search | mysql | large | 1 | off | blocked |
| search | mysql | large | 1 | on | blocked |
| search | mysql | large | 10 | off | blocked |
| search | mysql | large | 10 | on | blocked |
| search | mysql | large | 50 | off | blocked |
| search | mysql | large | 50 | on | blocked |
| search | mysql | large | 200 | off | blocked |
| search | mysql | large | 200 | on | blocked |
| search | mysql | large | burst | off | blocked |
| search | mysql | large | burst | on | blocked |
| search | postgres | large | 1 | off | not-run |
| search | postgres | large | 1 | on | not-run |
| search | postgres | large | 10 | off | not-run |
| search | postgres | large | 10 | on | not-run |
| search | postgres | large | 50 | off | not-run |
| search | postgres | large | 50 | on | not-run |
| search | postgres | large | 200 | off | not-run |
| search | postgres | large | 200 | on | not-run |
| search | postgres | large | burst | off | not-run |
| search | postgres | large | burst | on | not-run |
| search | sqlite | large | 1 | off | not-run |
| search | sqlite | large | 1 | on | not-run |
| search | sqlite | large | 10 | off | not-run |
| search | sqlite | large | 10 | on | not-run |
| search | sqlite | large | 50 | off | not-run |
| search | sqlite | large | 50 | on | not-run |
| search | sqlite | large | 200 | off | not-run |
| search | sqlite | large | 200 | on | not-run |
| search | sqlite | large | burst | off | not-run |
| search | sqlite | large | burst | on | not-run |
| integrations | mysql | small | 1 | off | ok |
| integrations | mysql | small | 1 | on | ok |
| integrations | mysql | small | 10 | off | ok |
| integrations | mysql | small | 10 | on | ok |
| integrations | mysql | small | 50 | off | auth-rejected |
| integrations | mysql | small | 50 | on | auth-rejected |
| integrations | mysql | small | 200 | off | auth-rejected |
| integrations | mysql | small | 200 | on | auth-rejected |
| integrations | mysql | small | burst | off | auth-rejected |
| integrations | mysql | small | burst | on | auth-rejected |
| integrations | postgres | small | 1 | off | ok |
| integrations | postgres | small | 1 | on | ok |
| integrations | postgres | small | 10 | off | ok |
| integrations | postgres | small | 10 | on | ok |
| integrations | postgres | small | 50 | off | ok |
| integrations | postgres | small | 50 | on | ok |
| integrations | postgres | small | 200 | off | ok |
| integrations | postgres | small | 200 | on | ok |
| integrations | postgres | small | burst | off | ok |
| integrations | postgres | small | burst | on | ok |
| integrations | sqlite | small | 1 | off | ok |
| integrations | sqlite | small | 1 | on | ok |
| integrations | sqlite | small | 10 | off | ok |
| integrations | sqlite | small | 10 | on | ok |
| integrations | sqlite | small | 50 | off | ok |
| integrations | sqlite | small | 50 | on | ok |
| integrations | sqlite | small | 200 | off | ok |
| integrations | sqlite | small | 200 | on | ok |
| integrations | sqlite | small | burst | off | ok |
| integrations | sqlite | small | burst | on | ok |
| integrations | mysql | medium | 1 | off | ok |
| integrations | mysql | medium | 1 | on | ok |
| integrations | mysql | medium | 10 | off | ok |
| integrations | mysql | medium | 10 | on | auth-rejected |
| integrations | mysql | medium | 50 | off | auth-rejected |
| integrations | mysql | medium | 50 | on | auth-rejected |
| integrations | mysql | medium | 200 | off | auth-rejected |
| integrations | mysql | medium | 200 | on | auth-rejected |
| integrations | mysql | medium | burst | off | auth-rejected |
| integrations | mysql | medium | burst | on | auth-rejected |
| integrations | postgres | medium | 1 | off | ok |
| integrations | postgres | medium | 1 | on | ok |
| integrations | postgres | medium | 10 | off | ok |
| integrations | postgres | medium | 10 | on | ok |
| integrations | postgres | medium | 50 | off | ok |
| integrations | postgres | medium | 50 | on | ok |
| integrations | postgres | medium | 200 | off | ok |
| integrations | postgres | medium | 200 | on | ok |
| integrations | postgres | medium | burst | off | ok |
| integrations | postgres | medium | burst | on | ok |
| integrations | sqlite | medium | 1 | off | ok |
| integrations | sqlite | medium | 1 | on | ok |
| integrations | sqlite | medium | 10 | off | ok |
| integrations | sqlite | medium | 10 | on | ok |
| integrations | sqlite | medium | 50 | off | ok |
| integrations | sqlite | medium | 50 | on | ok |
| integrations | sqlite | medium | 200 | off | ok |
| integrations | sqlite | medium | 200 | on | ok |
| integrations | sqlite | medium | burst | off | ok |
| integrations | sqlite | medium | burst | on | ok |
| integrations | mysql | large | 1 | off | blocked |
| integrations | mysql | large | 1 | on | blocked |
| integrations | mysql | large | 10 | off | blocked |
| integrations | mysql | large | 10 | on | blocked |
| integrations | mysql | large | 50 | off | blocked |
| integrations | mysql | large | 50 | on | blocked |
| integrations | mysql | large | 200 | off | blocked |
| integrations | mysql | large | 200 | on | blocked |
| integrations | mysql | large | burst | off | blocked |
| integrations | mysql | large | burst | on | blocked |
| integrations | postgres | large | 1 | off | not-run |
| integrations | postgres | large | 1 | on | not-run |
| integrations | postgres | large | 10 | off | not-run |
| integrations | postgres | large | 10 | on | not-run |
| integrations | postgres | large | 50 | off | not-run |
| integrations | postgres | large | 50 | on | not-run |
| integrations | postgres | large | 200 | off | not-run |
| integrations | postgres | large | 200 | on | not-run |
| integrations | postgres | large | burst | off | not-run |
| integrations | postgres | large | burst | on | not-run |
| integrations | sqlite | large | 1 | off | not-run |
| integrations | sqlite | large | 1 | on | not-run |
| integrations | sqlite | large | 10 | off | not-run |
| integrations | sqlite | large | 10 | on | not-run |
| integrations | sqlite | large | 50 | off | not-run |
| integrations | sqlite | large | 50 | on | not-run |
| integrations | sqlite | large | 200 | off | not-run |
| integrations | sqlite | large | 200 | on | not-run |
| integrations | sqlite | large | burst | off | not-run |
| integrations | sqlite | large | burst | on | not-run |
| api-sdk-mcp | mysql | small | 1 | off | ok |
| api-sdk-mcp | mysql | small | 1 | on | ok |
| api-sdk-mcp | mysql | small | 10 | off | ok |
| api-sdk-mcp | mysql | small | 10 | on | ok |
| api-sdk-mcp | mysql | small | 50 | off | auth-rejected |
| api-sdk-mcp | mysql | small | 50 | on | auth-rejected |
| api-sdk-mcp | mysql | small | 200 | off | auth-rejected |
| api-sdk-mcp | mysql | small | 200 | on | auth-rejected |
| api-sdk-mcp | mysql | small | burst | off | auth-rejected |
| api-sdk-mcp | mysql | small | burst | on | auth-rejected |
| api-sdk-mcp | postgres | small | 1 | off | ok |
| api-sdk-mcp | postgres | small | 1 | on | ok |
| api-sdk-mcp | postgres | small | 10 | off | ok |
| api-sdk-mcp | postgres | small | 10 | on | ok |
| api-sdk-mcp | postgres | small | 50 | off | ok |
| api-sdk-mcp | postgres | small | 50 | on | ok |
| api-sdk-mcp | postgres | small | 200 | off | ok |
| api-sdk-mcp | postgres | small | 200 | on | ok |
| api-sdk-mcp | postgres | small | burst | off | ok |
| api-sdk-mcp | postgres | small | burst | on | ok |
| api-sdk-mcp | sqlite | small | 1 | off | ok |
| api-sdk-mcp | sqlite | small | 1 | on | ok |
| api-sdk-mcp | sqlite | small | 10 | off | ok |
| api-sdk-mcp | sqlite | small | 10 | on | ok |
| api-sdk-mcp | sqlite | small | 50 | off | ok |
| api-sdk-mcp | sqlite | small | 50 | on | ok |
| api-sdk-mcp | sqlite | small | 200 | off | ok |
| api-sdk-mcp | sqlite | small | 200 | on | ok |
| api-sdk-mcp | sqlite | small | burst | off | ok |
| api-sdk-mcp | sqlite | small | burst | on | ok |
| api-sdk-mcp | mysql | medium | 1 | off | ok |
| api-sdk-mcp | mysql | medium | 1 | on | ok |
| api-sdk-mcp | mysql | medium | 10 | off | ok |
| api-sdk-mcp | mysql | medium | 10 | on | auth-rejected |
| api-sdk-mcp | mysql | medium | 50 | off | auth-rejected |
| api-sdk-mcp | mysql | medium | 50 | on | auth-rejected |
| api-sdk-mcp | mysql | medium | 200 | off | auth-rejected |
| api-sdk-mcp | mysql | medium | 200 | on | auth-rejected |
| api-sdk-mcp | mysql | medium | burst | off | auth-rejected |
| api-sdk-mcp | mysql | medium | burst | on | auth-rejected |
| api-sdk-mcp | postgres | medium | 1 | off | ok |
| api-sdk-mcp | postgres | medium | 1 | on | ok |
| api-sdk-mcp | postgres | medium | 10 | off | ok |
| api-sdk-mcp | postgres | medium | 10 | on | ok |
| api-sdk-mcp | postgres | medium | 50 | off | ok |
| api-sdk-mcp | postgres | medium | 50 | on | ok |
| api-sdk-mcp | postgres | medium | 200 | off | ok |
| api-sdk-mcp | postgres | medium | 200 | on | ok |
| api-sdk-mcp | postgres | medium | burst | off | ok |
| api-sdk-mcp | postgres | medium | burst | on | ok |
| api-sdk-mcp | sqlite | medium | 1 | off | ok |
| api-sdk-mcp | sqlite | medium | 1 | on | ok |
| api-sdk-mcp | sqlite | medium | 10 | off | ok |
| api-sdk-mcp | sqlite | medium | 10 | on | ok |
| api-sdk-mcp | sqlite | medium | 50 | off | ok |
| api-sdk-mcp | sqlite | medium | 50 | on | ok |
| api-sdk-mcp | sqlite | medium | 200 | off | ok |
| api-sdk-mcp | sqlite | medium | 200 | on | ok |
| api-sdk-mcp | sqlite | medium | burst | off | ok |
| api-sdk-mcp | sqlite | medium | burst | on | ok |
| api-sdk-mcp | mysql | large | 1 | off | blocked |
| api-sdk-mcp | mysql | large | 1 | on | blocked |
| api-sdk-mcp | mysql | large | 10 | off | blocked |
| api-sdk-mcp | mysql | large | 10 | on | blocked |
| api-sdk-mcp | mysql | large | 50 | off | blocked |
| api-sdk-mcp | mysql | large | 50 | on | blocked |
| api-sdk-mcp | mysql | large | 200 | off | blocked |
| api-sdk-mcp | mysql | large | 200 | on | blocked |
| api-sdk-mcp | mysql | large | burst | off | blocked |
| api-sdk-mcp | mysql | large | burst | on | blocked |
| api-sdk-mcp | postgres | large | 1 | off | not-run |
| api-sdk-mcp | postgres | large | 1 | on | not-run |
| api-sdk-mcp | postgres | large | 10 | off | not-run |
| api-sdk-mcp | postgres | large | 10 | on | not-run |
| api-sdk-mcp | postgres | large | 50 | off | not-run |
| api-sdk-mcp | postgres | large | 50 | on | not-run |
| api-sdk-mcp | postgres | large | 200 | off | not-run |
| api-sdk-mcp | postgres | large | 200 | on | not-run |
| api-sdk-mcp | postgres | large | burst | off | not-run |
| api-sdk-mcp | postgres | large | burst | on | not-run |
| api-sdk-mcp | sqlite | large | 1 | off | not-run |
| api-sdk-mcp | sqlite | large | 1 | on | not-run |
| api-sdk-mcp | sqlite | large | 10 | off | not-run |
| api-sdk-mcp | sqlite | large | 10 | on | not-run |
| api-sdk-mcp | sqlite | large | 50 | off | not-run |
| api-sdk-mcp | sqlite | large | 50 | on | not-run |
| api-sdk-mcp | sqlite | large | 200 | off | not-run |
| api-sdk-mcp | sqlite | large | 200 | on | not-run |
| api-sdk-mcp | sqlite | large | burst | off | not-run |
| api-sdk-mcp | sqlite | large | burst | on | not-run |
| memory | sqlite | small | 1 | on | ok |
| memory | sqlite | small | 10 | on | ok |
| memory | sqlite | small | 50 | on | ok |
| memory | sqlite | small | 200 | on | ok |
| memory | sqlite | small | burst | on | ok |
| memory | sqlite | medium | 1 | on | ok |
| memory | sqlite | medium | 10 | on | ok |
| memory | sqlite | medium | 50 | on | ok |
| memory | sqlite | medium | 200 | on | ok |
| memory | sqlite | medium | burst | on | ok |
| memory | sqlite | large | 1 | on | not-run |
| memory | sqlite | large | 10 | on | not-run |
| memory | sqlite | large | 50 | on | not-run |
| memory | sqlite | large | 200 | on | not-run |
| memory | sqlite | large | burst | on | not-run |
| documents | sqlite | small | 1 | off | ok |
| documents | sqlite | small | 1 | on | ok |
| documents | sqlite | medium | 1 | off | ok |
| documents | sqlite | medium | 1 | on | ok |
| documents | sqlite | large | 1 | off | failed |
| documents | sqlite | large | 1 | on | ok |
| frontend | sqlite | small | 1 | on | ok |
| frontend | sqlite | medium | 1 | on | ok |
| frontend | sqlite | large | 1 | on | not-run |

## Blocked tiers

| database | size | status | workspace | reason |
| --- | --- | --- | --- | --- |
| mysql | large | blocked | 200000 issues, 1000 users, 4998 documents, 100 teams | Large MySQL seed could not complete within the measured recovery and seed attempts. The 200k-issue workspace cannot currently be seeded or recovered under the bounded settings used by the benchmark. |

## Results

| scenario | database | size | users | flag | status | comparable / attempted | p50 ms | p95 ms | p95 range ms | p99 ms | req/s | errors | peak RSS MiB | DB queries | DB time ms | metadata refusals |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| mixed | mysql | small | 1 | off | ok | 3 / 3 | 31.67 | 400.19 | 44.4 to 932.88 | 400.19 | 2.51 | 0 | 422.81 | 850 | 91256.57 | 0 |
| mixed | mysql | small | 1 | on | ok | 3 / 3 | 21.06 | 759.59 | 21.91 to 872.77 | 759.59 | 1.5 | 0 | 121.58 | 2271 | 102537.73 | 0 |
| startup | mysql | small | 1 | off | ok | 3 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | 0 |
| startup | mysql | small | 1 | on | ok | 3 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | 0 |
| session | mysql | small | 1 | off | ok | 3 / 3 | 37.31 | 167.11 | 159.57 to 465.66 | 167.11 | 2.01 | 0 | 440.89 | 839 | 96592 | 0 |
| session | mysql | small | 1 | on | ok | 3 / 3 | 13.94 | 622.08 | 611.58 to 701.05 | 622.08 | 3 | 0 | 283.55 | 2242 | 87588.53 | 0 |
| issues | mysql | small | 1 | off | ok | 3 / 3 | 39.13 | 291.18 | 117.4 to 15010.26 | 291.18 | 3.01 | 0 | 438.95 | 931 | 95298.7 | 0 |
| issues | mysql | small | 1 | on | ok | 3 / 3 | 20.72 | 85.73 | 26.9 to 335.24 | 85.73 | 1.5 | 0 | 113.89 | 2348 | 92025.37 | 0 |
| comments | mysql | small | 1 | off | ok | 3 / 3 | 62.1 | 86.84 | 75.09 to 15012.96 | 86.84 | 2.51 | 0 | 453.38 | 2346 | 20770.98 | 0 |
| projects | mysql | small | 1 | off | ok | 3 / 3 | 22.84 | 543.98 | 38.04 to 835.27 | 543.98 | 2.01 | 0 | 453.69 | 3115 | 21982.27 | 0 |
| inbox | mysql | small | 1 | off | ok | 3 / 3 | 10.28 | 413.85 | 22.87 to 827.48 | 413.85 | 2 | 0 | 462.25 | 3367 | 22738.58 | 0 |
| realtime | mysql | small | 1 | off | ok | 3 / 3 | 67.98 | 115.22 | 71.94 to 128.94 | 115.22 | 3 | 0 | 463.31 | 4236 | 23357.24 | 0 |
| search | mysql | small | 1 | off | ok | 3 / 3 | 30.23 | 837.56 | 442.58 to 15007.11 | 837.56 | 1.5 | 0 | 463.58 | 5458 | 39359.06 | 0 |
| integrations | mysql | small | 1 | off | ok | 3 / 3 | 34.26 | 110.47 | 97.14 to 728.58 | 110.47 | 2 | 0 | 498.31 | 5948 | 39749.39 | 0 |
| api-sdk-mcp | mysql | small | 1 | off | ok | 3 / 3 | 37.39 | 40.65 | 40.06 to 841.74 | 40.65 | 1.5 | 0 | 557.97 | 6278 | 40676.14 | 0 |
| comments | mysql | small | 1 | on | ok | 3 / 3 | 18.82 | 110.19 | 88.41 to 204.27 | 110.19 | 3 | 0 | 108.67 | 2598 | 1090.51 | 0 |
| projects | mysql | small | 1 | on | ok | 3 / 3 | 32.63 | 70.99 | 33.31 to 833.46 | 70.99 | 2 | 0 | 314.28 | 4663 | 104107.51 | 0 |
| inbox | mysql | small | 1 | on | ok | 3 / 3 | 10.32 | 28.49 | 18.31 to 32.33 | 28.49 | 3.01 | 0 | 314.77 | 6301 | 2582.46 | 0 |
| realtime | mysql | small | 1 | on | ok | 3 / 3 | 69.01 | 90.73 | 77.11 to 156.04 | 90.73 | 2 | 0 | 469.94 | 6903 | 3140.14 | 0 |
| search | mysql | small | 1 | on | ok | 3 / 3 | 40.95 | 67.75 | 61.61 to 69.89 | 67.75 | 3 | 0 | 506.66 | 8055 | 3857.84 | 0 |
| integrations | mysql | small | 1 | on | ok | 3 / 3 | 41.36 | 76.06 | 42.27 to 109.61 | 76.06 | 2.5 | 0 | 507.08 | 8434 | 4194.25 | 0 |
| api-sdk-mcp | mysql | small | 1 | on | ok | 3 / 3 | 29.41 | 57.76 | 47.6 to 59.3 | 57.76 | 3 | 0 | 507.45 | 8734 | 4500.54 | 0 |
| mixed | mysql | small | 10 | off | ok | 3 / 3 | 21.7 | 876.81 | 46.94 to 910.22 | 936.46 | 17.56 | 0 | 524.67 | 1398 | 1555.46 | 0 |
| session | mysql | small | 10 | off | ok | 3 / 3 | 19.31 | 187.28 | 148.99 to 1088.78 | 630.12 | 22.53 | 0 | 526.53 | 2678 | 2790.01 | 0 |
| issues | mysql | small | 10 | off | ok | 3 / 3 | 12.48 | 568.83 | 313.18 to 636.93 | 680.85 | 25.05 | 0 | 527.3 | 6372 | 100094.75 | 0 |
| comments | mysql | small | 10 | off | ok | 3 / 3 | 26.76 | 245.12 | 48.05 to 631.68 | 691.01 | 23.57 | 0 | 528 | 7727 | 21567.72 | 0 |
| projects | mysql | small | 10 | off | ok | 3 / 3 | 31.08 | 704.86 | 669.64 to 1081.5 | 1435.42 | 18.55 | 0 | 594.39 | 11206 | 39460.75 | 0 |
| inbox | mysql | small | 10 | off | ok | 3 / 3 | 5.35 | 542.03 | 21.91 to 552.02 | 640.82 | 25.07 | 0 | 642.83 | 12064 | 41570.35 | 0 |
| realtime | mysql | small | 10 | off | ok | 3 / 3 | 59.16 | 1052.53 | 1014.39 to 1361.18 | 1185.81 | 19.05 | 0 | 643.42 | 15778 | 43658.62 | 0 |
| search | mysql | small | 10 | off | ok | 3 / 3 | 621.3 | 15004.81 | 884.46 to 15006.97 | 15006.5 | 12.03 | 0.06452 | 643.58 | 16435 | 66098.83 | 0 |
| integrations | mysql | small | 10 | off | ok | 3 / 3 | 66.82 | 748.92 | 715.7 to 1281.9 | 1711.34 | 21.55 | 0 | 644.13 | 18083 | 85759.51 | 0 |
| api-sdk-mcp | mysql | small | 10 | off | ok | 3 / 3 | 12.41 | 652.72 | 35.52 to 668.21 | 1312.35 | 21.56 | 0 | 644.52 | 19928 | 104536.34 | 0 |
| mixed | mysql | small | 10 | on | ok | 3 / 3 | 17.78 | 573.89 | 203.92 to 800.79 | 978.39 | 23.59 | 0 | 509.23 | 5596 | 104619.81 | 0 |
| session | mysql | small | 10 | on | ok | 3 / 3 | 20.69 | 158.41 | 152.02 to 1689.14 | 187.39 | 23.56 | 0 | 510.58 | 8815 | 107434.33 | 0 |
| issues | mysql | small | 10 | on | ok | 3 / 3 | 11.87 | 124.19 | 67.82 to 196.79 | 187.51 | 27.05 | 0 | 510.58 | 12154 | 108482.7 | 0 |
| comments | mysql | small | 10 | on | ok | 3 / 3 | 34.54 | 71.75 | 61.56 to 466.81 | 90.72 | 23.06 | 0 | 510.58 | 18467 | 110413.8 | 0 |
| projects | mysql | small | 10 | on | ok | 3 / 3 | 20.29 | 203.58 | 44.08 to 1334.65 | 583.02 | 21.55 | 0 | 510.58 | 21615 | 112896.69 | 0 |
| inbox | mysql | small | 10 | on | ok | 3 / 3 | 7.29 | 43.38 | 29.26 to 49.57 | 56.13 | 28.56 | 0 | 510.58 | 23831 | 114305.84 | 0 |
| realtime | mysql | small | 10 | on | ok | 3 / 3 | 33.65 | 262.35 | 94.36 to 317.47 | 528.26 | 22.55 | 0 | 510.58 | 26952 | 13140.32 | 0 |
| search | mysql | small | 10 | on | ok | 3 / 3 | 29.8 | 180.05 | 54.22 to 180.2 | 210.7 | 24.54 | 0 | 510.58 | 33169 | 119737.57 | 0 |
| integrations | mysql | small | 10 | on | ok | 3 / 3 | 31.18 | 509.95 | 101.96 to 733.52 | 980.8 | 21.03 | 0 | 572.28 | 35304 | 121365.64 | 0 |
| api-sdk-mcp | mysql | small | 10 | on | ok | 3 / 3 | 14.76 | 36.59 | 34.3 to 40.01 | 39.33 | 28.54 | 0 | 572.59 | 36926 | 122189.75 | 0 |
| mixed | mysql | small | 50 | off | ok | 3 / 3 | 36.85 | 1545.79 | 1476.97 to 4707 | 2506.35 | 70.07 | 0 | 560.11 | 5522 | 13280.14 | 0 |
| session | mysql | small | 50 | off | ok | 3 / 3 | 26.83 | 2082.76 | 1608.6 to 2169.52 | 2993.45 | 85.73 | 0.00621 | 622.48 | 12604 | 41575.32 | 0 |
| issues | mysql | small | 50 | off | ok | 3 / 3 | 39.01 | 1102.42 | 791.38 to 1910.92 | 2050.14 | 93.39 | 0.00538 | 653.53 | 19513 | 57140.68 | 0 |
| comments | mysql | small | 50 | off | ok, auth-rejected | 2 / 3 | 67.54 | 1511.66 | 1511.66 to 30004.16 | 1579.58 | 24.25 | 0.00658 | 653.75 | 28072 | 135574.8 | 0 |
| documents-api | mysql | small | 1 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| documents-api | mysql | small | 1 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| documents-api | mysql | small | 10 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| documents-api | mysql | small | 10 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| documents-api | mysql | small | 50 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| projects | mysql | small | 50 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| inbox | mysql | small | 50 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| realtime | mysql | small | 50 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| search | mysql | small | 50 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| integrations | mysql | small | 50 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| api-sdk-mcp | mysql | small | 50 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| mixed | mysql | small | 50 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| session | mysql | small | 50 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| issues | mysql | small | 50 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| comments | mysql | small | 50 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| documents-api | mysql | small | 50 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| projects | mysql | small | 50 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| inbox | mysql | small | 50 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| realtime | mysql | small | 50 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| search | mysql | small | 50 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| integrations | mysql | small | 50 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| api-sdk-mcp | mysql | small | 50 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| mixed | mysql | small | 200 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| session | mysql | small | 200 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| issues | mysql | small | 200 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| comments | mysql | small | 200 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| documents-api | mysql | small | 200 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| projects | mysql | small | 200 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| inbox | mysql | small | 200 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| realtime | mysql | small | 200 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| search | mysql | small | 200 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| integrations | mysql | small | 200 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| api-sdk-mcp | mysql | small | 200 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| mixed | mysql | small | 200 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| session | mysql | small | 200 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| issues | mysql | small | 200 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| comments | mysql | small | 200 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| documents-api | mysql | small | 200 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| projects | mysql | small | 200 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| inbox | mysql | small | 200 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| realtime | mysql | small | 200 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| search | mysql | small | 200 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| integrations | mysql | small | 200 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| api-sdk-mcp | mysql | small | 200 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| mixed | mysql | small | burst | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| session | mysql | small | burst | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| issues | mysql | small | burst | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| comments | mysql | small | burst | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| documents-api | mysql | small | burst | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| projects | mysql | small | burst | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| inbox | mysql | small | burst | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| realtime | mysql | small | burst | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| search | mysql | small | burst | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| integrations | mysql | small | burst | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| api-sdk-mcp | mysql | small | burst | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| mixed | mysql | small | burst | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| session | mysql | small | burst | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| issues | mysql | small | burst | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| comments | mysql | small | burst | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| documents-api | mysql | small | burst | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| projects | mysql | small | burst | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| inbox | mysql | small | burst | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| realtime | mysql | small | burst | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| search | mysql | small | burst | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| integrations | mysql | small | burst | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| api-sdk-mcp | mysql | small | burst | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| startup | mysql | medium | 1 | off | ok | 3 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | 0 |
| startup | mysql | medium | 1 | on | ok | 3 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | 0 |
| mixed | mysql | medium | 1 | off | ok | 3 / 3 | 31.27 | 79.88 | 40.8 to 935.66 | 79.88 | 2.01 | 0 | 959.72 | 899 | 828.26 | 0 |
| session | mysql | medium | 1 | off | ok | 3 / 3 | 23.17 | 173.99 | 82.29 to 2020.41 | 173.99 | 2 | 0 | 1485.69 | 1264 | 3018.99 | 0 |
| issues | mysql | medium | 1 | off | ok | 3 / 3 | 13.89 | 1750.71 | 101.13 to 15003 | 1750.71 | 2.51 | 0 | 1486.91 | 3719 | 221310.21 | 0 |
| comments | mysql | medium | 1 | off | ok | 3 / 3 | 35.56 | 65.1 | 46.53 to 529.44 | 65.1 | 2.51 | 0 | 1534.03 | 4328 | 223294.54 | 0 |
| documents-api | mysql | medium | 1 | off | ok | 3 / 3 | 76.07 | 92.81 | 91.17 to 1173.29 | 92.81 | 2.51 | 0 | 1534.03 | 5196 | 224980.52 | 0 |
| projects | mysql | medium | 1 | off | ok | 3 / 3 | 21.23 | 591.02 | 43.29 to 796.49 | 591.02 | 2.01 | 0 | 1534.03 | 3164 | 22514.79 | 0 |
| inbox | mysql | medium | 1 | off | ok | 3 / 3 | 12.98 | 20.41 | 16.61 to 32.92 | 20.41 | 2.51 | 0 | 1534.03 | 7437 | 228026.06 | 0 |
| realtime | mysql | medium | 1 | off | ok | 3 / 3 | 2496.05 | 2496.05 | 257.59 to 5032.35 | 2496.05 | 0.5 | 0 | 1534.03 | 7844 | 230757.25 | 0 |
| search | mysql | medium | 1 | off | ok | 3 / 3 | 1830.47 | 1830.47 | 1212.27 to 15011.83 | 1830.47 | 0.5 | 0 | 1534.03 | 4940 | 30014.03 | 0 |
| integrations | mysql | medium | 1 | off | ok | 3 / 3 | 37.79 | 2177.9 | 2144.35 to 2631.57 | 2177.9 | 1 | 0 | 1534.03 | 5214 | 45409.29 | 0 |
| api-sdk-mcp | mysql | medium | 1 | off | ok | 3 / 3 | 23.92 | 1186.64 | 80.15 to 1406.74 | 1186.64 | 1.5 | 0 | 1534.03 | 5463 | 46080.86 | 0 |
| mixed | mysql | medium | 1 | on | ok | 3 / 3 | 23.45 | 590.25 | 43.97 to 662.39 | 590.25 | 2 | 0 | 380.23 | 8291 | 2714.55 | 0 |
| session | mysql | medium | 1 | on | ok | 3 / 3 | 38.89 | 118.23 | 67.38 to 489.87 | 118.23 | 2 | 0 | 528.02 | 9659 | 233626.46 | 0 |
| issues | mysql | medium | 1 | on | ok | 3 / 3 | 29.85 | 419.58 | 115.65 to 1142.47 | 419.58 | 2 | 0 | 582.03 | 11840 | 5260.14 | 0 |
| comments | mysql | medium | 1 | on | ok | 3 / 3 | 79.41 | 102.97 | 79.28 to 1449.05 | 102.97 | 2 | 0 | 583.84 | 13667 | 236486.44 | 0 |
| documents-api | mysql | medium | 1 | on | ok | 3 / 3 | 62.06 | 491.78 | 111.45 to 1049.42 | 491.78 | 2 | 0 | 583.84 | 13102 | 9676.55 | 0 |
| projects | mysql | medium | 1 | on | ok | 3 / 3 | 59.43 | 66.52 | 64.08 to 366.03 | 66.52 | 1.5 | 0 | 587.98 | 13612 | 10231.05 | 0 |
| inbox | mysql | medium | 1 | on | ok | 3 / 3 | 11.82 | 37.66 | 22.41 to 45.32 | 37.66 | 3.01 | 0 | 588.19 | 13952 | 10520.45 | 0 |
| realtime | mysql | medium | 1 | on | ok | 3 / 3 | 72.38 | 107.35 | 90 to 152.7 | 107.35 | 2.01 | 0 | 588.33 | 15348 | 11335.88 | 0 |
| search | mysql | medium | 1 | on | ok | 3 / 3 | 587.13 | 721.37 | 558.35 to 1491.37 | 721.37 | 1 | 0 | 588.52 | 18474 | 244716.27 | 0 |
| integrations | mysql | medium | 1 | on | ok | 3 / 3 | 42.71 | 2227.67 | 1837.88 to 2767.44 | 2227.67 | 1 | 0 | 652.56 | 16327 | 17811.5 | 0 |
| api-sdk-mcp | mysql | medium | 1 | on | ok | 3 / 3 | 46.35 | 679.15 | 52.34 to 930.09 | 679.15 | 1.5 | 0 | 1215 | 19264 | 248828.8 | 0 |
| mixed | mysql | medium | 10 | off | ok | 3 / 3 | 97.38 | 3842.66 | 3013.69 to 30002.14 | 3871.74 | 10.03 | 0.23529 | 1014.75 | 1297 | 228871.22 | 0 |
| session | mysql | medium | 10 | off | ok | 3 / 3 | 1.68 | 4.63 | 4.48 to 12508.68 | 5.4 | 21.54 | 1 | 1086.11 | 1631 | 471647.83 | 0 |
| issues | mysql | medium | 10 | off | ok | 3 / 3 | 1.32 | 2.4 | 1.92 to 4.26 | 4.96 | 28.07 | 1 | 1086.11 | 1735 | 471670.89 | 0 |
| comments | mysql | medium | 10 | off | ok | 3 / 3 | 1.26 | 1.75 | 1.7 to 1.82 | 2.11 | 27.55 | 1 | 1086.11 | 1846 | 471693.78 | 0 |
| documents-api | mysql | medium | 10 | off | ok | 3 / 3 | 1.11 | 1.79 | 1.69 to 4.16 | 1.96 | 27.57 | 1 | 1086.11 | 1926 | 471713.76 | 0 |
| projects | mysql | medium | 10 | off | ok | 3 / 3 | 1.44 | 1.95 | 1.85 to 2.16 | 3.14 | 27.04 | 1 | 1086.11 | 2036 | 471740.12 | 0 |
| inbox | mysql | medium | 10 | off | ok | 3 / 3 | 1.35 | 1.76 | 1.73 to 1.8 | 2.32 | 24.07 | 1 | 1086.11 | 2178 | 471773.33 | 0 |
| realtime | mysql | medium | 10 | off | ok | 3 / 3 | 1.25 | 1.85 | 1.82 to 2.03 | 2.9 | 26.04 | 1 | 1086.11 | 2279 | 471796.43 | 0 |
| search | mysql | medium | 10 | off | ok | 3 / 3 | 1.43 | 1.81 | 1.66 to 1.82 | 2.21 | 28.54 | 1 | 1086.11 | 2391 | 471821.93 | 0 |
| integrations | mysql | medium | 10 | off | ok | 3 / 3 | 1.35 | 1.84 | 1.71 to 1.96 | 2.13 | 26.06 | 1 | 1086.11 | 2446 | 471820.59 | 0 |
| api-sdk-mcp | mysql | medium | 10 | off | ok | 3 / 3 | 1.34 | 3.43 | 3.33 to 3.63 | 4.57 | 30.08 | 1 | 1086.11 | 2597 | 471854.9 | 0 |
| mixed | mysql | medium | 10 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| session | mysql | medium | 10 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| issues | mysql | medium | 10 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| comments | mysql | medium | 10 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| documents-api | mysql | medium | 10 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| projects | mysql | medium | 10 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| inbox | mysql | medium | 10 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| realtime | mysql | medium | 10 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| search | mysql | medium | 10 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| integrations | mysql | medium | 10 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| api-sdk-mcp | mysql | medium | 10 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| mixed | mysql | medium | 50 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| session | mysql | medium | 50 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| issues | mysql | medium | 50 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| comments | mysql | medium | 50 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| documents-api | mysql | medium | 50 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| projects | mysql | medium | 50 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| inbox | mysql | medium | 50 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| realtime | mysql | medium | 50 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| search | mysql | medium | 50 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| integrations | mysql | medium | 50 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| api-sdk-mcp | mysql | medium | 50 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| mixed | mysql | medium | 50 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| session | mysql | medium | 50 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| issues | mysql | medium | 50 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| comments | mysql | medium | 50 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| documents-api | mysql | medium | 50 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| projects | mysql | medium | 50 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| inbox | mysql | medium | 50 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| realtime | mysql | medium | 50 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| search | mysql | medium | 50 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| integrations | mysql | medium | 50 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| api-sdk-mcp | mysql | medium | 50 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| mixed | mysql | medium | 200 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| session | mysql | medium | 200 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| issues | mysql | medium | 200 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| comments | mysql | medium | 200 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| documents-api | mysql | medium | 200 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| projects | mysql | medium | 200 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| inbox | mysql | medium | 200 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| realtime | mysql | medium | 200 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| search | mysql | medium | 200 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| integrations | mysql | medium | 200 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| api-sdk-mcp | mysql | medium | 200 | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| mixed | mysql | medium | 200 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| session | mysql | medium | 200 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| issues | mysql | medium | 200 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| comments | mysql | medium | 200 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| documents-api | mysql | medium | 200 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| projects | mysql | medium | 200 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| inbox | mysql | medium | 200 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| realtime | mysql | medium | 200 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| search | mysql | medium | 200 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| integrations | mysql | medium | 200 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| api-sdk-mcp | mysql | medium | 200 | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| mixed | mysql | medium | burst | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| session | mysql | medium | burst | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| issues | mysql | medium | burst | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| comments | mysql | medium | burst | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| documents-api | mysql | medium | burst | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| projects | mysql | medium | burst | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| inbox | mysql | medium | burst | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| realtime | mysql | medium | burst | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| search | mysql | medium | burst | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| integrations | mysql | medium | burst | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| api-sdk-mcp | mysql | medium | burst | off | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| mixed | mysql | medium | burst | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| session | mysql | medium | burst | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| issues | mysql | medium | burst | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| comments | mysql | medium | burst | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| documents-api | mysql | medium | burst | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| projects | mysql | medium | burst | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| inbox | mysql | medium | burst | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| realtime | mysql | medium | burst | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| search | mysql | medium | burst | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| integrations | mysql | medium | burst | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| api-sdk-mcp | mysql | medium | burst | on | auth-rejected | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| startup | postgres | small | 1 | off | ok | 3 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | 0 |
| startup | postgres | small | 1 | on | ok | 3 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | 0 |
| mixed | postgres | small | 1 | off | ok | 3 / 3 | 22.31 | 15009.57 | 102.09 to 15009.93 | 15009.57 | 2 | 0.25 | 489.53 | 809 | 489.48 | 0 |
| session | postgres | small | 1 | off | ok | 3 / 3 | 23.43 | 174.65 | 173.16 to 15008.83 | 174.65 | 2.5 | 0 | 501.66 | 1128 | 45757.04 | 0 |
| issues | postgres | small | 1 | off | ok | 3 / 3 | 24.81 | 65.6 | 63.66 to 205.41 | 65.6 | 2 | 0 | 501.66 | 1606 | 46203.52 | 0 |
| comments | postgres | small | 1 | off | ok | 3 / 3 | 26.8 | 72.71 | 54.62 to 82.59 | 72.71 | 1.5 | 0 | 501.66 | 2174 | 46611.93 | 0 |
| documents-api | postgres | small | 1 | off | ok | 3 / 3 | 35.39 | 204.57 | 67.36 to 1076.46 | 204.57 | 2 | 0 | 501.66 | 2541 | 47077.87 | 0 |
| projects | postgres | small | 1 | off | ok | 3 / 3 | 22.04 | 53.08 | 39.39 to 116.85 | 53.08 | 2 | 0 | 501.66 | 3000 | 47389.44 | 0 |
| inbox | postgres | small | 1 | off | ok | 3 / 3 | 17.35 | 192.14 | 15.94 to 220.1 | 192.14 | 2.5 | 0 | 501.66 | 3286 | 47873.25 | 0 |
| realtime | postgres | small | 1 | off | ok | 3 / 3 | 54.11 | 72.71 | 67.34 to 123.51 | 72.71 | 2.51 | 0 | 501.66 | 4222 | 48496.89 | 0 |
| search | postgres | small | 1 | off | ok | 3 / 3 | 47.95 | 213.45 | 192.85 to 8046.03 | 213.45 | 1.5 | 0 | 501.66 | 4363 | 56140.74 | 0 |
| integrations | postgres | small | 1 | off | ok | 3 / 3 | 43.75 | 144.44 | 137.1 to 192.32 | 144.44 | 2.5 | 0 | 501.66 | 4668 | 56908.56 | 0 |
| api-sdk-mcp | postgres | small | 1 | off | ok | 3 / 3 | 20.3 | 211.77 | 25.25 to 228.27 | 211.77 | 3 | 0 | 501.66 | 4955 | 57494.91 | 0 |
| mixed | postgres | small | 1 | on | ok | 3 / 3 | 26.91 | 110.65 | 87.32 to 247.12 | 110.65 | 2.51 | 0 | 108.14 | 2290 | 1524.71 | 0 |
| session | postgres | small | 1 | on | ok | 3 / 3 | 17.18 | 179.61 | 169.21 to 594.97 | 179.61 | 2.01 | 0 | 346.58 | 4041 | 5417.59 | 0 |
| issues | postgres | small | 1 | on | ok | 3 / 3 | 28.75 | 101.47 | 82.76 to 175.42 | 101.47 | 2.5 | 0 | 388.16 | 5572 | 3926.43 | 0 |
| comments | postgres | small | 1 | on | ok | 3 / 3 | 65.15 | 96.31 | 86.95 to 105.57 | 96.31 | 2.5 | 0 | 389.42 | 6187 | 4519.66 | 0 |
| documents-api | postgres | small | 1 | on | ok | 3 / 3 | 21.59 | 44.82 | 42.18 to 63.46 | 44.82 | 2.5 | 0 | 389.92 | 6864 | 5241.35 | 0 |
| projects | postgres | small | 1 | on | ok | 3 / 3 | 24.15 | 58.11 | 31.89 to 266.98 | 58.11 | 2.5 | 0 | 390.27 | 7755 | 6072.78 | 0 |
| inbox | postgres | small | 1 | on | ok | 3 / 3 | 11.18 | 20.5 | 20.48 to 52.28 | 20.5 | 2.5 | 0 | 390.27 | 8023 | 6386.29 | 0 |
| realtime | postgres | small | 1 | on | ok | 3 / 3 | 44.75 | 214.33 | 79.29 to 541.43 | 214.33 | 2.51 | 0 | 390.27 | 8741 | 7174.87 | 0 |
| search | postgres | small | 1 | on | ok | 3 / 3 | 59.7 | 152.62 | 150.16 to 829.19 | 152.62 | 2 | 0 | 390.27 | 9646 | 8898.15 | 0 |
| integrations | postgres | small | 1 | on | ok | 3 / 3 | 42.08 | 54.14 | 53.28 to 119.24 | 54.14 | 2 | 0 | 390.27 | 10055 | 9068.77 | 0 |
| api-sdk-mcp | postgres | small | 1 | on | ok | 3 / 3 | 33.06 | 60.01 | 28.8 to 120.22 | 60.01 | 3 | 0 | 390.27 | 10435 | 9547.64 | 0 |
| mixed | postgres | small | 10 | off | ok | 3 / 3 | 18.4 | 558.44 | 544.75 to 15005.08 | 972.86 | 21.07 | 0 | 563.48 | 1663 | 31303.48 | 0 |
| session | postgres | small | 10 | off | ok | 3 / 3 | 15.8 | 270.11 | 201.44 to 627.57 | 474.67 | 22.06 | 0 | 602.38 | 3810 | 8188.69 | 0 |
| issues | postgres | small | 10 | off | ok | 3 / 3 | 33.66 | 533.96 | 463.92 to 616.5 | 725.57 | 21.05 | 0 | 627.75 | 4813 | 49626.17 | 0 |
| comments | postgres | small | 10 | off | ok | 3 / 3 | 9.36 | 179.83 | 41.87 to 288.71 | 452.7 | 25.07 | 0 | 648.27 | 7545 | 51017.23 | 0 |
| documents-api | postgres | small | 10 | off | ok | 3 / 3 | 232.31 | 2023.66 | 1582.51 to 2332.71 | 8146.69 | 13.54 | 0 | 648.27 | 10182 | 68393.27 | 0 |
| projects | postgres | small | 10 | off | ok | 3 / 3 | 12.4 | 928.37 | 403.56 to 1146.3 | 1154.09 | 18.55 | 0 | 667.13 | 11497 | 77135.59 | 0 |
| inbox | postgres | small | 10 | off | ok | 3 / 3 | 6.27 | 191.44 | 20.2 to 193.63 | 8311.89 | 25.55 | 0 | 667.13 | 16966 | 28004.79 | 0 |
| realtime | postgres | small | 10 | off | ok | 3 / 3 | 43.98 | 881.43 | 607.83 to 1166.9 | 1139.2 | 18.55 | 0 | 667.13 | 15651 | 102021.69 | 0 |
| search | postgres | small | 10 | off | ok | 3 / 3 | 501.81 | 13939.49 | 9028.55 to 15004.88 | 14011.07 | 14.54 | 0 | 667.13 | 22123 | 68494.96 | 0 |
| integrations | postgres | small | 10 | off | ok | 3 / 3 | 81.05 | 1116.57 | 897.29 to 2457.36 | 2784.53 | 20.55 | 0 | 667.13 | 23627 | 75763.69 | 0 |
| api-sdk-mcp | postgres | small | 10 | off | ok | 3 / 3 | 11.83 | 460.26 | 448.44 to 463.44 | 489.55 | 24.54 | 0 | 667.13 | 19963 | 204702.79 | 0 |
| mixed | postgres | small | 10 | on | ok | 3 / 3 | 20.56 | 1401.94 | 1068.02 to 2513.77 | 2104.36 | 19.55 | 0 | 537.19 | 4538 | 5265.63 | 0 |
| session | postgres | small | 10 | on | ok | 3 / 3 | 15.79 | 146.88 | 137.67 to 147.86 | 178.78 | 23.05 | 0 | 542.22 | 9446 | 9542.18 | 0 |
| issues | postgres | small | 10 | on | ok | 3 / 3 | 13.04 | 104.55 | 98.13 to 152.48 | 300.56 | 25.06 | 0 | 542.22 | 11379 | 13743.98 | 0 |
| comments | postgres | small | 10 | on | ok | 3 / 3 | 11.75 | 90.61 | 55.73 to 95.33 | 98.8 | 26.57 | 0 | 542.22 | 14059 | 15205.85 | 0 |
| documents-api | postgres | small | 10 | on | ok | 3 / 3 | 20.32 | 1004.24 | 406.88 to 2352.91 | 2341.39 | 21.57 | 0 | 542.22 | 22563 | 21969.31 | 0 |
| projects | postgres | small | 10 | on | ok | 3 / 3 | 17.03 | 1414.66 | 336.13 to 1976.7 | 2377.88 | 19.05 | 0 | 542.22 | 20634 | 26229.28 | 0 |
| inbox | postgres | small | 10 | on | ok | 3 / 3 | 7.23 | 29.42 | 21.92 to 58.3 | 122.49 | 27.07 | 0 | 542.22 | 22205 | 27402.87 | 0 |
| realtime | postgres | small | 10 | on | ok | 3 / 3 | 28.32 | 407.32 | 83.35 to 505.73 | 475.02 | 23.06 | 0 | 542.22 | 25602 | 30894.25 | 0 |
| search | postgres | small | 10 | on | ok | 3 / 3 | 86.9 | 791.43 | 131.37 to 810.88 | 1173.45 | 22.05 | 0 | 542.22 | 27956 | 35445.16 | 0 |
| integrations | postgres | small | 10 | on | ok | 3 / 3 | 19.13 | 530.47 | 110.61 to 1433.08 | 1360.34 | 22.55 | 0 | 542.22 | 29864 | 39400.26 | 0 |
| api-sdk-mcp | postgres | small | 10 | on | ok | 3 / 3 | 16.87 | 96.32 | 93.09 to 780.67 | 123.22 | 24.56 | 0 | 542.22 | 31775 | 41224.54 | 0 |
| mixed | postgres | small | 50 | off | ok | 3 / 3 | 91.58 | 2103.33 | 1948.91 to 4466.93 | 3199.87 | 67.21 | 0 | 557.88 | 4293 | 15236.07 | 0 |
| session | postgres | small | 50 | off | ok | 3 / 3 | 31.64 | 1660.85 | 1600.99 to 2205.95 | 2746.93 | 90.78 | 0 | 668.94 | 10332 | 30164.34 | 0 |
| issues | postgres | small | 50 | off | ok | 3 / 3 | 84.72 | 1529.95 | 1342.34 to 2537.84 | 2036.49 | 88.25 | 0 | 696.19 | 17041 | 74842.4 | 0 |
| comments | postgres | small | 50 | off | ok | 3 / 3 | 43.91 | 777.08 | 748.96 to 1069.52 | 821.18 | 91.77 | 0 | 696.83 | 30581 | 108811.95 | 0 |
| documents-api | postgres | small | 50 | off | ok | 3 / 3 | 705.67 | 6636.25 | 6190.96 to 7529.89 | 8669.32 | 50.66 | 0 | 697.59 | 40778 | 154274.1 | 0 |
| projects | postgres | small | 50 | off | ok | 3 / 3 | 30.41 | 1775.77 | 1624.56 to 5053.9 | 2617.64 | 74.71 | 0 | 719.63 | 43392 | 165736.21 | 0 |
| inbox | postgres | small | 50 | off | ok | 3 / 3 | 10.22 | 764.35 | 103.77 to 1466.29 | 925.87 | 106.94 | 0 | 719.8 | 48337 | 180240.73 | 0 |
| realtime | postgres | small | 50 | off | ok | 3 / 3 | 264.9 | 6244.69 | 5301.77 to 6372.64 | 7715.75 | 64.19 | 0 | 719.8 | 54859 | 201314.97 | 0 |
| search | postgres | small | 50 | off | ok | 3 / 3 | 3800.98 | 15007.34 | 4585.09 to 15029.19 | 15189.43 | 32.68 | 0.06757 | 719.8 | 60767 | 516149.32 | 0 |
| integrations | postgres | small | 50 | off | ok | 3 / 3 | 677.47 | 3728.23 | 2184.67 to 4212.28 | 11707.8 | 53.63 | 0.00877 | 725.63 | 64782 | 616169.41 | 0 |
| api-sdk-mcp | postgres | small | 50 | off | ok | 3 / 3 | 19.83 | 289.93 | 279.64 to 2008.92 | 2131.1 | 120.87 | 0 | 725.83 | 70066 | 649961.65 | 0 |
| mixed | postgres | small | 50 | on | ok | 3 / 3 | 44.19 | 2551.89 | 2542.99 to 3875.2 | 3793.04 | 80.73 | 0.00535 | 468.45 | 10361 | 20007.94 | 0 |
| session | postgres | small | 50 | on | ok | 3 / 3 | 230 | 833.85 | 562.14 to 945.39 | 1088.17 | 78.49 | 0.09155 | 602.53 | 17729 | 52677.22 | 0 |
| issues | postgres | small | 50 | on | ok | 3 / 3 | 49.06 | 901.3 | 889.7 to 930.41 | 1453.83 | 95 | 0 | 603.2 | 32225 | 105591.66 | 0 |
| comments | postgres | small | 50 | on | ok | 3 / 3 | 60.24 | 1217.68 | 795.71 to 1288.19 | 1314.35 | 80.75 | 0 | 604.02 | 45439 | 138908.01 | 0 |
| documents-api | postgres | small | 50 | on | ok | 3 / 3 | 60.75 | 5017.41 | 1467.48 to 5036.39 | 5118.66 | 100.36 | 0.04739 | 604.02 | 60499 | 178468.55 | 0 |
| projects | postgres | small | 50 | on | ok | 3 / 3 | 28.07 | 1337.53 | 894.92 to 5028.28 | 4388.88 | 100.33 | 0 | 689.44 | 74460 | 199038.32 | 0 |
| inbox | postgres | small | 50 | on | ok | 3 / 3 | 6.99 | 129.59 | 126.06 to 132.37 | 1066.86 | 123.15 | 0 | 689.44 | 78848 | 218673.81 | 0 |
| realtime | postgres | small | 50 | on | ok | 3 / 3 | 63.17 | 1386.75 | 1256.5 to 2201.29 | 3725.53 | 75.69 | 0 | 689.44 | 91172 | 245280.79 | 0 |
| search | postgres | small | 50 | on | ok | 3 / 3 | 348.71 | 2515.14 | 2273.04 to 3025.28 | 5029.73 | 58.13 | 0 | 689.44 | 103858 | 322808.28 | 0 |
| integrations | postgres | small | 50 | on | ok | 3 / 3 | 138.21 | 3799.48 | 3005.49 to 4641.88 | 5026.02 | 71.23 | 0.0137 | 689.44 | 104338 | 379806.24 | 0 |
| api-sdk-mcp | postgres | small | 50 | on | ok | 3 / 3 | 16.98 | 72.11 | 43.68 to 274.79 | 811.36 | 124.97 | 0 | 689.44 | 112283 | 406634.77 | 0 |
| mixed | postgres | small | 200 | off | ok | 3 / 3 | 205.86 | 15051.08 | 13760.91 to 15156.26 | 18038.76 | 211.06 | 0.13474 | 665.48 | 13160 | 424586.4 | 0 |
| mixed | postgres | small | burst | off | ok | 3 / 3 | 771.69 | 14746.49 | 10916.75 to 15620.79 | 15184.88 | 240.99 | 0.13351 | 571.75 | 8893 | 348800.05 | 0 |
| comments | postgres | small | burst | off | ok | 3 / 3 | 259.77 | 3131.48 | 3072.83 to 11890.12 | 3314.04 | 310.97 | 0.00284 | 618.25 | 40380 | 1157740.85 | 0 |
| documents-api | postgres | small | burst | off | ok | 3 / 3 | 4324.37 | 22357.59 | 18088.65 to 29996.93 | 28804.07 | 141.6 | 0.32384 | 619.34 | 61508 | 1374119.6 | 0 |
| projects | postgres | small | burst | off | ok | 3 / 3 | 485.55 | 15367.3 | 6075.34 to 16278.11 | 22146.13 | 240.41 | 0.1512 | 683.42 | 76385 | 1751750.61 | 0 |
| inbox | postgres | small | burst | off | ok | 3 / 3 | 256.31 | 3296.77 | 1134 to 4669.29 | 5131.57 | 419.72 | 0.0049 | 754.28 | 91575 | 2419160.18 | 0 |
| realtime | postgres | small | burst | off | ok | 3 / 3 | 154.88 | 13317.83 | 2989.22 to 20736.41 | 21109.44 | 253.62 | 0 | 762.92 | 136062 | 2745326.06 | 0 |
| search | postgres | small | burst | off | ok | 3 / 3 | 15727.83 | 19819 | 18944.9 to 20438.01 | 22901.79 | 104.1 | 0.4 | 762.92 | 142506 | 5829790.9 | 0 |
| integrations | postgres | small | burst | off | ok | 3 / 3 | 4981.02 | 15096.15 | 15058.03 to 15109.68 | 17220.63 | 146.44 | 0.09428 | 801.09 | 162229 | 7419880.74 | 0 |
| api-sdk-mcp | postgres | small | burst | off | ok | 3 / 3 | 634.44 | 4459.34 | 3307.72 to 4671.5 | 15159.66 | 231.23 | 0.01468 | 814.48 | 171230 | 7829769.15 | 0 |
| startup | postgres | medium | 1 | off | ok | 3 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | 0 |
| startup | postgres | medium | 1 | on | ok | 3 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | 0 |
| mixed | postgres | medium | 1 | off | ok | 3 / 3 | 33.96 | 165.37 | 23.54 to 3115.26 | 165.37 | 1.5 | 0 | 786.13 | 732 | 2970.95 | 0 |
| session | postgres | medium | 1 | off | ok | 3 / 3 | 30.29 | 102.67 | 99.3 to 148 | 102.67 | 2.51 | 0 | 1439.41 | 1112 | 3399.68 | 0 |
| issues | postgres | medium | 1 | off | ok | 3 / 3 | 128.17 | 8510.59 | 211.57 to 9042.85 | 8510.59 | 1.51 | 0 | 1580.67 | 4676 | 13740.8 | 0 |
| comments | postgres | medium | 1 | off | ok | 3 / 3 | 64.76 | 68.21 | 65.5 to 1928.73 | 68.21 | 2 | 0 | 1580.67 | 2469 | 5654.43 | 0 |
| documents-api | postgres | medium | 1 | off | ok | 3 / 3 | 65.14 | 795.63 | 116.42 to 924.19 | 795.63 | 1.5 | 0 | 1580.67 | 2723 | 6822.29 | 0 |
| projects | postgres | medium | 1 | off | ok | 3 / 3 | 34.87 | 162.46 | 134.44 to 186.76 | 162.46 | 2.01 | 0 | 1580.67 | 3250 | 8404.81 | 0 |
| inbox | postgres | medium | 1 | off | ok | 3 / 3 | 20.67 | 117.92 | 46.59 to 15007.84 | 117.92 | 3.02 | 0 | 1580.67 | 8355 | 34034.13 | 0 |
| realtime | postgres | medium | 1 | off | ok | 3 / 3 | 77.52 | 112.85 | 97.29 to 1997.17 | 112.85 | 1.51 | 0 | 1580.67 | 4137 | 24174.14 | 0 |
| search | postgres | medium | 1 | off | ok | 3 / 3 | 54.5 | 769.36 | 759.51 to 815.8 | 769.36 | 1.5 | 0 | 1580.67 | 10232 | 37914.5 | 0 |
| integrations | postgres | medium | 1 | off | ok | 3 / 3 | 240.7 | 2899.75 | 2528.47 to 9896.22 | 2899.75 | 1 | 0 | 1580.67 | 5626 | 29631.56 | 0 |
| api-sdk-mcp | postgres | medium | 1 | off | ok | 3 / 3 | 65.42 | 122.43 | 99.4 to 139.12 | 122.43 | 2.5 | 0 | 1582.72 | 11656 | 41510.66 | 0 |
| mixed | postgres | medium | 1 | on | ok | 3 / 3 | 29.41 | 611.07 | 580.6 to 679.47 | 611.07 | 1 | 0 | 119.73 | 7869 | 4487.03 | 0 |
| session | postgres | medium | 1 | on | ok | 3 / 3 | 21.34 | 111.4 | 55.42 to 735.03 | 111.4 | 2 | 0 | 402.61 | 10341 | 5474.73 | 0 |
| issues | postgres | medium | 1 | on | ok | 3 / 3 | 92.2 | 209.7 | 207.28 to 739.87 | 209.7 | 1.5 | 0 | 424.66 | 10741 | 5950.62 | 0 |
| comments | postgres | medium | 1 | on | ok | 3 / 3 | 25.36 | 123.08 | 86.21 to 623.76 | 123.08 | 2 | 0 | 425.34 | 11203 | 7276.71 | 0 |
| documents-api | postgres | medium | 1 | on | ok | 3 / 3 | 69.11 | 99.5 | 68.73 to 689.57 | 99.5 | 2.01 | 0 | 476.27 | 11958 | 8340.65 | 0 |
| projects | postgres | medium | 1 | on | ok | 3 / 3 | 41.26 | 175.87 | 57.18 to 419.82 | 175.87 | 2 | 0 | 488.14 | 12496 | 8752.47 | 0 |
| inbox | postgres | medium | 1 | on | ok | 3 / 3 | 10.17 | 25.35 | 24.55 to 26.21 | 25.35 | 2.51 | 0 | 488.14 | 12590 | 20781.85 | 0 |
| realtime | postgres | medium | 1 | on | ok | 3 / 3 | 72.65 | 127.02 | 106.05 to 260.15 | 127.02 | 2.5 | 0 | 488.14 | 14629 | 22979.68 | 0 |
| search | postgres | medium | 1 | on | ok | 3 / 3 | 112.46 | 670.66 | 636.12 to 5061.49 | 670.66 | 1 | 0 | 488.14 | 14250 | 11477.91 | 0 |
| integrations | postgres | medium | 1 | on | ok | 3 / 3 | 2368.6 | 2481.03 | 2368.6 to 2623.93 | 2481.03 | 0.5 | 0 | 1383.72 | 14547 | 17177.4 | 0 |
| api-sdk-mcp | postgres | medium | 1 | on | ok | 3 / 3 | 32.69 | 604.96 | 108.42 to 646.28 | 604.96 | 2.5 | 0 | 1384.75 | 14760 | 18521.11 | 0 |
| mixed | postgres | medium | 10 | off | ok | 3 / 3 | 49.93 | 5248.99 | 3027.92 to 8859.98 | 5966.36 | 13.55 | 0.11111 | 1047.75 | 1160 | 3721.16 | 0 |
| session | postgres | medium | 10 | off | ok | 3 / 3 | 88.58 | 242.8 | 218.15 to 2426.63 | 1150.57 | 20.15 | 0 | 1547.8 | 4380 | 15040.43 | 0 |
| issues | postgres | medium | 10 | off | ok | 3 / 3 | 49.64 | 2264.36 | 999.05 to 9200.15 | 3120.32 | 16.55 | 0 | 1547.8 | 3710 | 17939.5 | 0 |
| comments | postgres | medium | 10 | off | ok | 3 / 3 | 10.53 | 784.32 | 70.29 to 798.38 | 830.1 | 23.07 | 0 | 1547.8 | 6498 | 22180.57 | 0 |
| documents-api | postgres | medium | 10 | off | ok | 3 / 3 | 50.06 | 3053.84 | 2399.74 to 9986.62 | 4048 | 14.6 | 0 | 1547.8 | 7544 | 25475 | 0 |
| projects | postgres | medium | 10 | off | ok | 3 / 3 | 43.57 | 4883.89 | 3261.63 to 4947.18 | 5022.19 | 18.03 | 0.02222 | 1547.8 | 8674 | 35088.98 | 0 |
| inbox | postgres | medium | 10 | off | ok | 3 / 3 | 16.13 | 2292.86 | 1832.52 to 2482.93 | 2544.71 | 22.11 | 0 | 1559.22 | 17371 | 47504.3 | 0 |
| realtime | postgres | medium | 10 | off | ok | 3 / 3 | 28.12 | 3123.65 | 3031.56 to 4067.67 | 3743.01 | 16.54 | 0 | 1572.03 | 12284 | 47073.88 | 0 |
| search | postgres | medium | 10 | off | ok | 3 / 3 | 2095.47 | 4123.23 | 2203.19 to 15006.49 | 4123.23 | 7.53 | 0 | 1572.03 | 12945 | 71152.61 | 0 |
| integrations | postgres | medium | 10 | off | ok | 3 / 3 | 5923.74 | 19429.34 | 17877.52 to 20749.62 | 19429.34 | 7.03 | 0.16667 | 1643.09 | 14236 | 102353.81 | 0 |
| api-sdk-mcp | postgres | medium | 10 | off | ok | 3 / 3 | 59.74 | 2415.94 | 2353.11 to 3016.95 | 2834.61 | 18.63 | 0 | 1643.09 | 15073 | 109211.56 | 0 |
| mixed | postgres | medium | 10 | on | ok | 3 / 3 | 31.7 | 4464.57 | 4219.88 to 5054.82 | 5322.21 | 19.53 | 0 | 1301.98 | 9810 | 6665.84 | 0 |
| session | postgres | medium | 10 | on | ok | 3 / 3 | 41.61 | 102.77 | 91.17 to 278.73 | 644.68 | 25.07 | 0.06 | 1421.2 | 16849 | 36543.06 | 0 |
| issues | postgres | medium | 10 | on | ok | 3 / 3 | 21.55 | 628.53 | 141.26 to 644.9 | 658.96 | 23.54 | 0 | 1421.2 | 19185 | 39169.38 | 0 |
| comments | postgres | medium | 10 | on | ok | 3 / 3 | 8.49 | 583.73 | 578.77 to 609.12 | 601.07 | 24.05 | 0 | 1421.2 | 21583 | 43422.48 | 0 |
| documents-api | postgres | medium | 10 | on | ok | 3 / 3 | 102.12 | 1196.54 | 1098.04 to 1621.57 | 1203.94 | 16.54 | 0 | 1421.2 | 20835 | 32929.55 | 0 |
| projects | postgres | medium | 10 | on | ok | 3 / 3 | 79.98 | 1895.59 | 465.27 to 1908.6 | 2502.1 | 18.53 | 0 | 1421.2 | 30129 | 68385.68 | 0 |
| inbox | postgres | medium | 10 | on | ok | 3 / 3 | 6.41 | 590.96 | 46.11 to 613.34 | 798.62 | 24.54 | 0 | 1421.2 | 23561 | 47076.26 | 0 |
| realtime | postgres | medium | 10 | on | ok | 3 / 3 | 22.66 | 369.98 | 165.68 to 603.14 | 581.37 | 23.04 | 0 | 1421.2 | 26495 | 50152.11 | 0 |
| search | postgres | medium | 10 | on | ok | 3 / 3 | 833.86 | 6012.11 | 1170.4 to 6819.6 | 6088.47 | 11.02 | 0 | 1421.2 | 28851 | 94193.79 | 0 |
| integrations | postgres | medium | 10 | on | ok | 3 / 3 | 555.04 | 15074.95 | 13301.82 to 15575.34 | 15575.34 | 9.54 | 0 | 1478.45 | 30261 | 107950.52 | 0 |
| api-sdk-mcp | postgres | medium | 10 | on | ok | 3 / 3 | 32.25 | 5858.21 | 202.74 to 10120.93 | 5877.07 | 21.56 | 0 | 1541.06 | 31521 | 128365.92 | 0 |
| mixed | postgres | medium | 50 | off | ok | 3 / 3 | 3011.19 | 10634.03 | 6857 to 11344.76 | 16146.25 | 37.17 | 0.39726 | 1531.41 | 1517 | 15628.15 | 0 |
| session | postgres | medium | 50 | off | ok | 3 / 3 | 142.15 | 1973.22 | 1815.11 to 3559.6 | 2869.04 | 78.36 | 0.00613 | 2042.2 | 4634 | 46874.41 | 0 |
| issues | postgres | medium | 50 | off | ok | 3 / 3 | 406.44 | 3582.28 | 3083.3 to 7961.74 | 4080.62 | 52.78 | 0.00862 | 2042.2 | 10431 | 148233.91 | 0 |
| comments | postgres | medium | 50 | off | ok | 3 / 3 | 80.3 | 1966.1 | 1158.55 to 2813.45 | 3429.64 | 81.8 | 0 | 2042.2 | 20815 | 240836.89 | 0 |
| documents-api | postgres | medium | 50 | off | ok | 3 / 3 | 3028.26 | 19793.03 | 4570.61 to 20200.29 | 23350.68 | 31.84 | 0.45455 | 2042.2 | 23865 | 267024.48 | 0 |
| projects | postgres | medium | 50 | off | ok | 3 / 3 | 849.35 | 3092.68 | 3065.31 to 15014.75 | 15040.54 | 41.88 | 0.30488 | 2042.2 | 33049 | 405208.15 | 0 |
| inbox | postgres | medium | 50 | off | ok | 3 / 3 | 35.95 | 3789.05 | 2376.94 to 4738.41 | 5769.94 | 97.91 | 0.00541 | 2042.2 | 29444 | 382993.21 | 0 |
| realtime | postgres | medium | 50 | off | ok | 3 / 3 | 60.82 | 19696.5 | 3077.63 to 30000.46 | 30001.81 | 67.56 | 0.11034 | 2042.2 | 37623 | 421779.62 | 0 |
| search | postgres | medium | 50 | off | ok | 3 / 3 | 15015.78 | 15185.38 | 9555.79 to 16358.57 | 16528.96 | 30.6 | 0.53333 | 2042.2 | 41245 | 834606.64 | 0 |
| integrations | postgres | medium | 50 | off | ok | 3 / 3 | 13491.31 | 16388.81 | 15302.83 to 20118.59 | 30001.16 | 31.77 | 0.475 | 2042.2 | 44199 | 1181475.38 | 0 |
| api-sdk-mcp | postgres | medium | 50 | off | ok | 3 / 3 | 115.87 | 6638.57 | 6294.76 to 6815.34 | 7861.23 | 78.31 | 0.00641 | 2042.2 | 48744 | 1332766.86 | 0 |
| mixed | postgres | medium | 50 | on | ok | 3 / 3 | 508.74 | 4355.46 | 2195.46 to 5510.78 | 7938.64 | 53.17 | 0 | 1270.25 | 15994 | 90734.3 | 0 |
| session | postgres | medium | 50 | on | ok | 3 / 3 | 68.74 | 599.75 | 489.01 to 663.77 | 1844.05 | 102.93 | 0.21267 | 1471.95 | 22597 | 159636.94 | 0 |
| issues | postgres | medium | 50 | on | ok | 3 / 3 | 302.57 | 2664.59 | 2553.97 to 3567.17 | 4096.35 | 59.74 | 0.01681 | 1471.95 | 32824 | 316558.07 | 0 |
| comments | postgres | medium | 50 | on | ok | 3 / 3 | 49.86 | 1340.36 | 1119.13 to 1770.14 | 1495.1 | 86.37 | 0 | 1471.95 | 45748 | 374469.14 | 0 |
| documents-api | postgres | medium | 50 | on | ok | 3 / 3 | 663.82 | 3433.03 | 3018.5 to 4720.77 | 10803.55 | 48.15 | 0.01099 | 1471.95 | 49988 | 471101 | 0 |
| projects | postgres | medium | 50 | on | ok | 3 / 3 | 488.18 | 5112.95 | 5048.41 to 5229.77 | 5401.84 | 56.71 | 0.05344 | 1471.95 | 56914 | 599611.55 | 0 |
| inbox | postgres | medium | 50 | on | ok | 3 / 3 | 14.77 | 1055.72 | 965.76 to 1269.5 | 1730.71 | 109.41 | 0 | 1471.95 | 62039 | 674942.61 | 0 |
| realtime | postgres | medium | 50 | on | ok | 3 / 3 | 43.19 | 2068.82 | 1378.61 to 3950.32 | 4986.87 | 84.83 | 0.00641 | 1471.95 | 69936 | 713402.3 | 0 |
| search | postgres | medium | 50 | on | ok | 3 / 3 | 7139.6 | 9956.85 | 8934.07 to 13678.45 | 15174.99 | 29.35 | 0.03509 | 1471.95 | 76151 | 1068589.54 | 0 |
| integrations | postgres | medium | 50 | on | ok | 3 / 3 | 6560.16 | 18805.56 | 17609.9 to 20491.15 | 18824.41 | 37.61 | 0.01333 | 1471.95 | 86788 | 1284111.03 | 0 |
| api-sdk-mcp | postgres | medium | 50 | on | ok | 3 / 3 | 307.84 | 15011.34 | 4045.78 to 15029.64 | 15176.46 | 69.12 | 0.06587 | 359.33 | 16316 | 209106.24 | 0 |
| mixed | postgres | medium | 200 | on | ok | 3 / 3 | 2965.54 | 6386.85 | 6008.72 to 7182.75 | 13532.99 | 122.11 | 0.03734 | 736.28 | 18755 | 597506.57 | 0 |
| session | postgres | medium | 200 | on | ok | 3 / 3 | 1344.13 | 2299.43 | 2195.04 to 3598.08 | 4067.06 | 164.1 | 0.30216 | 1415.34 | 29194 | 1331564.49 | 0 |
| issues | postgres | medium | 200 | on | ok | 3 / 3 | 4035.06 | 7745.41 | 6721.42 to 12278.74 | 8177.13 | 114.29 | 0.03556 | 1415.34 | 43212 | 2432809.06 | 0 |
| comments | postgres | medium | 200 | on | ok | 3 / 3 | 166.18 | 4794.95 | 4240.02 to 6721.45 | 5030.63 | 243.6 | 0.00211 | 1415.34 | 65342 | 3079100.97 | 0 |
| documents-api | postgres | medium | 200 | on | ok | 3 / 3 | 3388.08 | 8189.67 | 6934.78 to 8696.2 | 9599.05 | 128.27 | 0.19531 | 1415.34 | 85175 | 3982339.36 | 0 |
| projects | postgres | medium | 200 | on | ok | 3 / 3 | 4499.24 | 8788.45 | 8502.32 to 9057.22 | 10013.05 | 117.74 | 0.02941 | 1415.34 | 104642 | 5216319.68 | 0 |
| inbox | postgres | medium | 200 | on | ok | 3 / 3 | 1413.88 | 3343.59 | 2912.44 to 5506.53 | 6671.14 | 175.97 | 0 | 1415.34 | 118013 | 6195158.55 | 0 |
| realtime | postgres | medium | 200 | on | ok | 3 / 3 | 161.26 | 3153.71 | 2162.63 to 4429.31 | 5479.47 | 249.4 | 0.10923 | 1415.34 | 130213 | 6751447.08 | 0 |
| search | postgres | medium | 200 | on | ok | 3 / 3 | 13810.75 | 23593.94 | 19977.15 to 25672.32 | 24005.62 | 104.24 | 0.22477 | 698.84 | 17058 | 2696794.78 | 0 |
| session | postgres | small | 200 | off | ok | 3 / 3 | 158.81 | 16307.23 | 7990.35 to 16382.46 | 17149.13 | 238.79 | 0.02128 | 522.17 | 11697 | 141887.78 | 0 |
| issues | postgres | small | 200 | off | ok | 3 / 3 | 400.6 | 3534.99 | 3522.84 to 4095.63 | 3675 | 223.32 | 0 | 645.19 | 34863 | 404914.7 | 0 |
| comments | postgres | small | 200 | off | ok | 3 / 3 | 166.47 | 2930.63 | 2383.58 to 3717.44 | 3040.13 | 221.88 | 0.00227 | 844.78 | 65079 | 641208.1 | 0 |
| documents-api | postgres | small | 200 | off | ok | 3 / 3 | 7482.3 | 17585 | 16667.07 to 28597.1 | 24475.81 | 133.63 | 0.10909 | 844.78 | 86617 | 803152.07 | 0 |
| projects | postgres | small | 200 | off | ok | 3 / 3 | 1673.91 | 15045.09 | 5606.96 to 15690.25 | 15258.27 | 182.98 | 0.12798 | 844.78 | 100548 | 964814.17 | 0 |
| inbox | postgres | small | 200 | off | ok | 3 / 3 | 155.51 | 3070.32 | 653.02 to 15007.35 | 4703.57 | 316.87 | 0.00638 | 844.78 | 100349 | 1154212.81 | 0 |
| realtime | postgres | small | 200 | off | ok | 3 / 3 | 46.71 | 12211.25 | 12135.78 to 17466.74 | 21020.73 | 246.87 | 0.00402 | 660.83 | 27973 | 303628.57 | 0 |
| search | postgres | small | 200 | off | ok | 3 / 3 | 13266.12 | 15751.06 | 15029.24 to 16366.36 | 17663.71 | 107.15 | 0.06364 | 760.25 | 46604 | 2377662.91 | 0 |
| integrations | postgres | small | 200 | off | ok | 3 / 3 | 3450.11 | 10682.83 | 10599.03 to 15132.47 | 12310.02 | 148.18 | 0.00339 | 907.45 | 59844 | 3758434.31 | 0 |
| api-sdk-mcp | postgres | small | 200 | off | ok | 3 / 3 | 503.54 | 3286.72 | 2518.87 to 3687.23 | 13472.41 | 219.5 | 0.00644 | 907.97 | 71773 | 3984038.01 | 0 |
| mixed | postgres | small | 200 | on | ok | 3 / 3 | 262.97 | 2872.16 | 2210.79 to 3477.09 | 6812.14 | 240.47 | 0.01227 | 1079.28 | 26638 | 201206.42 | 0 |
| session | postgres | small | 200 | on | ok | 3 / 3 | 279.42 | 633.13 | 490.05 to 694.29 | 871.55 | 298.46 | 0.25758 | 1079.28 | 48871 | 422570.51 | 0 |
| issues | postgres | small | 200 | on | ok | 3 / 3 | 156.64 | 2534.95 | 2405.65 to 2753.27 | 2809.2 | 305.04 | 0.01483 | 1079.28 | 79482 | 647243.22 | 0 |
| comments | postgres | small | 200 | on | ok | 3 / 3 | 58.25 | 2470.18 | 1967.26 to 2497.5 | 2565.06 | 289.45 | 0 | 1079.28 | 118565 | 781250.09 | 0 |
| documents-api | postgres | small | 200 | on | ok | 3 / 3 | 323.42 | 5261.81 | 5087.39 to 5274.42 | 6053.76 | 241.81 | 0.08376 | 1079.28 | 156197 | 1018226.86 | 0 |
| projects | postgres | small | 200 | on | ok | 3 / 3 | 236 | 3458.53 | 1954.82 to 5067.02 | 5552.75 | 266.5 | 0.04528 | 1079.28 | 185121 | 1250120.48 | 0 |
| inbox | postgres | small | 200 | on | ok | 3 / 3 | 54.17 | 226.33 | 185.74 to 259.14 | 548.29 | 440.64 | 0 | 1079.28 | 205401 | 1459895.7 | 0 |
| realtime | postgres | small | 200 | on | ok | 3 / 3 | 58.93 | 4270.01 | 4056.5 to 4473.27 | 5144.66 | 253.05 | 0.04571 | 1079.28 | 240910 | 1515348.8 | 0 |
| search | postgres | small | 200 | on | ok | 3 / 3 | 1157.51 | 4722.02 | 3958.39 to 4736.75 | 7043.58 | 170.01 | 0 | 1079.28 | 264985 | 2096596.57 | 0 |
| integrations | postgres | small | 200 | on | ok | 3 / 3 | 1012.48 | 8996.13 | 7463.1 to 9264.61 | 9415.12 | 195.94 | 0.03846 | 1079.28 | 285971 | 2426982.19 | 0 |
| api-sdk-mcp | postgres | small | 200 | on | ok | 3 / 3 | 266.06 | 596.85 | 470.73 to 610.27 | 1210.61 | 317.74 | 0 | 1079.28 | 303579 | 2620798.95 | 0 |
| session | postgres | small | burst | off | ok | 3 / 3 | 64.03 | 9830.51 | 9563.83 to 10411.31 | 12434.52 | 314.04 | 0 | 659.83 | 23610 | 191090.83 | 0 |
| issues | postgres | small | burst | off | ok | 3 / 3 | 341.32 | 3458.16 | 3179.48 to 4039.57 | 4018.01 | 271.47 | 0.00311 | 840.7 | 46183 | 500387.74 | 0 |
| mixed | postgres | small | burst | on | ok | 3 / 3 | 273.12 | 3112.61 | 2139.3 to 3344.21 | 5302.19 | 408.3 | 0.09164 | 702.98 | 37129 | 345933.43 | 0 |
| session | postgres | small | burst | on | ok | 3 / 3 | 324.9 | 1464.22 | 1064.09 to 1740.88 | 2015.86 | 452.05 | 0.26768 | 736.03 | 69530 | 759227.53 | 0 |
| issues | postgres | small | burst | on | ok | 3 / 3 | 260.15 | 3093.84 | 2746.3 to 3181.65 | 3392.99 | 408.84 | 0.02326 | 736.03 | 112605 | 1206978.78 | 0 |
| comments | postgres | small | burst | on | ok | 3 / 3 | 100.58 | 3398.02 | 3148.99 to 4137.22 | 4114.25 | 499.21 | 0 | 736.03 | 172985 | 1649965.23 | 0 |
| documents-api | postgres | small | burst | on | ok | 3 / 3 | 521.88 | 5334.64 | 5225.6 to 5357.65 | 5929.16 | 278.36 | 0.10055 | 736.03 | 227167 | 2159214.02 | 0 |
| projects | postgres | small | burst | on | ok | 3 / 3 | 256.64 | 3145.13 | 2684.81 to 3910.43 | 5730.68 | 395.26 | 0.14569 | 740.13 | 251969 | 2424829.13 | 0 |
| inbox | postgres | small | burst | on | ok | 3 / 3 | 195.96 | 617.42 | 578.8 to 704.19 | 1130.01 | 730.3 | 0 | 750.39 | 282798 | 2788995.21 | 0 |
| realtime | postgres | small | burst | on | ok | 3 / 3 | 49.8 | 2041.86 | 1899.12 to 2248.58 | 5092.63 | 737.48 | 0.05027 | 1229.61 | 333447 | 3322003.96 | 0 |
| search | postgres | small | burst | on | ok | 3 / 3 | 1403.34 | 4961.95 | 4442.13 to 5901.96 | 7996.48 | 190.72 | 0 | 1229.61 | 405096 | 4261565.44 | 0 |
| integrations | postgres | small | burst | on | ok | 3 / 3 | 1527.55 | 8875.24 | 8579.24 to 9309.67 | 9084.95 | 205.04 | 0.03325 | 1229.61 | 419203 | 4659328.48 | 0 |
| api-sdk-mcp | postgres | small | burst | on | ok | 3 / 3 | 487.57 | 1125.23 | 933.44 to 1307.97 | 1671.04 | 340.28 | 0 | 1229.61 | 454849 | 5192894.61 | 0 |
| mixed | postgres | medium | 200 | off | ok | 3 / 3 | 3163.34 | 18241.1 | 18060.88 to 18344.42 | 24895.14 | 120.07 | 0.18 | 1865.16 | 9227 | 608768.25 | 0 |
| session | postgres | medium | 200 | off | ok | 3 / 3 | 1469.84 | 6477.09 | 5022.6 to 7728.44 | 7279.12 | 154.11 | 0.0027 | 1865.16 | 22282 | 1097809.25 | 0 |
| issues | postgres | medium | 200 | off | ok | 3 / 3 | 3311.53 | 10891.87 | 8311.71 to 18683.37 | 15040.74 | 118.83 | 0.01271 | 1865.16 | 29597 | 1625946.73 | 0 |
| comments | postgres | medium | 200 | off | ok | 3 / 3 | 382.28 | 5578.48 | 3454.67 to 7580.52 | 7680.84 | 185.15 | 0.22071 | 1865.16 | 57530 | 2354111.96 | 0 |
| documents-api | postgres | medium | 200 | off | ok | 3 / 3 | 6033.7 | 30000.18 | 5563.55 to 30000.45 | 30000.65 | 122.89 | 0.4386 | 1865.16 | 75012 | 2605235.89 | 0 |
| projects | postgres | medium | 200 | off | ok | 3 / 3 | 3154.92 | 16695.88 | 10810.3 to 16742.12 | 20099.84 | 117.62 | 0.09957 | 1865.16 | 82863 | 3064741.34 | 0 |
| inbox | postgres | medium | 200 | off | ok | 3 / 3 | 382.47 | 5096.13 | 1643.32 to 7151.66 | 6670.76 | 256.63 | 0.00589 | 1865.16 | 94428 | 3650853.19 | 0 |
| realtime | postgres | medium | 200 | off | ok | 3 / 3 | 70.81 | 30000.26 | 30000.13 to 30000.4 | 30001.76 | 268.07 | 0.08364 | 1865.16 | 112652 | 4004574.94 | 0 |
| search | postgres | medium | 200 | off | ok | 3 / 3 | 15941.42 | 18970.4 | 18712.79 to 20264.9 | 19498.64 | 103 | 0.55392 | 1865.16 | 131760 | 6568539.52 | 0 |
| integrations | postgres | medium | 200 | off | ok | 3 / 3 | 15045.09 | 16077.11 | 15581.66 to 18227.85 | 30001.09 | 110.71 | 0.67619 | 1865.16 | 140840 | 8109876.1 | 0 |
| api-sdk-mcp | postgres | medium | 200 | off | ok | 3 / 3 | 2232.38 | 12530.55 | 9818.66 to 16117.62 | 15228.75 | 133.75 | 0.01509 | 1865.16 | 149956 | 8974783.71 | 0 |
| integrations | postgres | medium | 200 | on | ok | 3 / 3 | 10763.53 | 18302.77 | 17901.62 to 18542.59 | 18558.47 | 121.58 | 0.03957 | 1633.92 | 24082 | 2962634.54 | 0 |
| api-sdk-mcp | postgres | medium | 200 | on | ok | 3 / 3 | 1732.3 | 5445 | 5142.15 to 5619.47 | 6224.1 | 156 | 0 | 1633.92 | 36148 | 3784398.75 | 0 |
| mixed | postgres | medium | burst | off | ok | 3 / 3 | 3023.21 | 16192.55 | 8200.19 to 18209.92 | 26972.39 | 128.91 | 0.09163 | 1839.88 | 10399 | 550250.12 | 0 |
| session | postgres | medium | burst | off | ok | 3 / 3 | 1498.93 | 5307.87 | 5213.97 to 7017.21 | 6333.72 | 182.35 | 0 | 1839.88 | 25012 | 1080681.88 | 0 |
| issues | postgres | medium | burst | off | ok | 3 / 3 | 3009.35 | 7677.42 | 5835.16 to 8682.95 | 8225.29 | 133.36 | 0.00417 | 1839.88 | 35884 | 1478136.79 | 0 |
| comments | postgres | medium | burst | off | ok | 3 / 3 | 441.28 | 9696.44 | 4487.44 to 14367.23 | 10741.45 | 257.37 | 0.00485 | 1839.88 | 57353 | 2409086.7 | 0 |
| documents-api | postgres | medium | burst | off | ok | 3 / 3 | 14713.75 | 30000.42 | 30000.1 to 30000.97 | 30002.09 | 132.47 | 0.37218 | 1839.88 | 67526 | 2781511.49 | 0 |
| projects | postgres | medium | burst | off | ok | 3 / 3 | 2531.25 | 17120.51 | 7166.31 to 21551.86 | 27975.36 | 140.17 | 0.17687 | 1839.88 | 80003 | 3419551.14 | 0 |
| inbox | postgres | medium | burst | off | ok | 3 / 3 | 790.9 | 2841.38 | 2302.85 to 3716.1 | 11202.12 | 230.54 | 0.00945 | 1839.88 | 93518 | 4452929.1 | 0 |
| realtime | postgres | medium | burst | off | ok | 3 / 3 | 118.1 | 20311.11 | 15742.59 to 30000.55 | 30001.58 | 398.2 | 0.11041 | 1839.88 | 120548 | 4654140.74 | 0 |
| search | postgres | medium | burst | off | ok | 3 / 3 | 17692.3 | 27236.32 | 25177.86 to 30000.14 | 27466.98 | 104.35 | 0.70854 | 1839.88 | 133161 | 7838838.88 | 0 |
| integrations | postgres | medium | burst | off | ok | 3 / 3 | 15040.61 | 15666.22 | 15235.43 to 16150.68 | 30001.17 | 111.32 | 0.69333 | 1839.88 | 151552 | 10096801.19 | 0 |
| api-sdk-mcp | postgres | medium | burst | off | ok | 3 / 3 | 4632.59 | 16418.04 | 15408.98 to 17018.41 | 17032.24 | 122.91 | 0.12217 | 1839.88 | 159506 | 11466992.48 | 0 |
| mixed | postgres | medium | burst | on | ok | 3 / 3 | 2945.82 | 10321.05 | 7003.14 to 10813.71 | 14102.87 | 119.46 | 0.03797 | 570.75 | 22483 | 806148.34 | 0 |
| session | postgres | medium | burst | on | ok | 3 / 3 | 1888.53 | 3643.42 | 2603.36 to 3733.54 | 5155.43 | 125.13 | 0.30242 | 1451.06 | 35020 | 1926495.33 | 0 |
| issues | postgres | medium | burst | on | ok | 3 / 3 | 4292.08 | 9443.13 | 7290.16 to 13879.77 | 10545.67 | 113.2 | 0.0093 | 1451.06 | 49528 | 3161805.29 | 0 |
| comments | postgres | medium | burst | on | ok | 3 / 3 | 613.99 | 6301.73 | 4425.87 to 7350.29 | 6922.76 | 230.1 | 0.00192 | 1451.06 | 72238 | 4353017.56 | 0 |
| documents-api | postgres | medium | burst | on | ok | 3 / 3 | 2483.38 | 7622.41 | 6634.33 to 10593.17 | 11413.66 | 156.19 | 0.26349 | 1451.06 | 94660 | 5410464.25 | 0 |
| projects | postgres | medium | burst | on | ok | 3 / 3 | 5395.35 | 9561.47 | 9465.02 to 9916.83 | 10630.14 | 110.01 | 0.0339 | 1451.06 | 107587 | 7190997.21 | 0 |
| inbox | postgres | medium | burst | on | ok | 3 / 3 | 948.57 | 2437.29 | 1991.57 to 4414.75 | 3785.09 | 190.02 | 0 | 1451.06 | 124207 | 8156465.9 | 0 |
| realtime | postgres | medium | burst | on | ok | 3 / 3 | 90.1 | 2324.17 | 1803.96 to 2493.76 | 5278.16 | 625.88 | 0.10646 | 1451.06 | 161778 | 8729385.21 | 0 |
| search | postgres | medium | burst | on | ok | 3 / 3 | 15209.65 | 24595.28 | 23984.88 to 27935.7 | 25002.44 | 104.51 | 0.27404 | 1451.06 | 185356 | 11936509.16 | 0 |
| integrations | postgres | medium | burst | on | ok | 3 / 3 | 9846.91 | 19243.93 | 18742.03 to 23884.5 | 19307.57 | 123.07 | 0.02643 | 1451.06 | 196590 | 13934883.77 | 0 |
| api-sdk-mcp | postgres | medium | burst | on | ok | 3 / 3 | 3709.51 | 7177.36 | 7098.45 to 10410.98 | 7839.66 | 110.05 | 0.01376 | 1451.06 | 211045 | 15235802.83 | 0 |
| startup | sqlite | small | 1 | off | ok | 3 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | 0 |
| startup | sqlite | small | 1 | on | ok | 3 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | 0 |
| mixed | sqlite | small | 1 | off | ok | 3 / 3 | 14.04 | 27.1 | 11.48 to 43.44 | 27.1 | 2 | 0 | 306.73 | 1002 | 1466.3 | 0 |
| session | sqlite | small | 1 | off | ok | 3 / 3 | 5.66 | 13.68 | 13.61 to 149.3 | 13.68 | 3 | 0 | 307.48 | 1378 | 1526.51 | 0 |
| issues | sqlite | small | 1 | off | ok | 3 / 3 | 14.23 | 60.36 | 56.94 to 67.22 | 60.36 | 2.5 | 0 | 333.28 | 2367 | 1678.69 | 0 |
| comments | sqlite | small | 1 | off | ok | 3 / 3 | 17.26 | 19.14 | 19.01 to 261.27 | 19.14 | 2 | 0 | 356.64 | 3052 | 1809.35 | 0 |
| documents-api | sqlite | small | 1 | off | ok | 3 / 3 | 36.62 | 79.86 | 26.76 to 93.11 | 79.86 | 2 | 0 | 382.05 | 3362 | 1899.08 | 0 |
| projects | sqlite | small | 1 | off | ok | 3 / 3 | 4.37 | 5.27 | 4.77 to 48.8 | 5.27 | 2 | 0 | 382.05 | 3788 | 1936.37 | 0 |
| inbox | sqlite | small | 1 | off | ok | 3 / 3 | 2.55 | 4.28 | 3.21 to 6.84 | 4.28 | 3 | 0 | 382.05 | 4042 | 1962.95 | 0 |
| realtime | sqlite | small | 1 | off | ok | 3 / 3 | 5.15 | 22.21 | 19.6 to 45.71 | 22.21 | 2 | 0 | 382.05 | 4923 | 2095.77 | 0 |
| search | sqlite | small | 1 | off | ok | 3 / 3 | 77.9 | 83.69 | 80.06 to 746.59 | 83.69 | 1.5 | 0 | 382.05 | 5296 | 2340.11 | 0 |
| integrations | sqlite | small | 1 | off | ok | 3 / 3 | 15.97 | 177.81 | 166.82 to 180.28 | 177.81 | 3 | 0 | 404.25 | 5754 | 3138.2 | 0 |
| api-sdk-mcp | sqlite | small | 1 | off | ok | 3 / 3 | 11.31 | 18.62 | 16.45 to 78.28 | 18.62 | 2.5 | 0 | 411.61 | 6145 | 3218.09 | 0 |
| mixed | sqlite | small | 1 | on | ok | 3 / 3 | 11.04 | 52.25 | 48.62 to 184.7 | 52.25 | 2 | 0 | 148.2 | 2446 | 1619.17 | 0 |
| session | sqlite | small | 1 | on | ok | 3 / 3 | 136.73 | 575.96 | 143.54 to 587.12 | 575.96 | 2 | 0 | 364.78 | 2894 | 1697.54 | 0 |
| issues | sqlite | small | 1 | on | ok | 3 / 3 | 5.26 | 27.49 | 9.41 to 185.57 | 27.49 | 2.5 | 0 | 445.84 | 3989 | 1807.91 | 0 |
| comments | sqlite | small | 1 | on | ok | 3 / 3 | 18.04 | 61.29 | 22.12 to 136.9 | 61.29 | 2 | 0 | 447.97 | 4705 | 1999.24 | 0 |
| documents-api | sqlite | small | 1 | on | ok | 3 / 3 | 17.08 | 255.58 | 16.95 to 327.3 | 255.58 | 2 | 0 | 450.47 | 5700 | 2101.15 | 0 |
| projects | sqlite | small | 1 | on | ok | 3 / 3 | 14.4 | 33.98 | 19.33 to 690.26 | 33.98 | 2 | 0 | 450.55 | 6028 | 2154.78 | 0 |
| inbox | sqlite | small | 1 | on | ok | 3 / 3 | 2.27 | 3.46 | 3.37 to 9.88 | 3.46 | 3.5 | 0 | 508.19 | 6394 | 2182.38 | 0 |
| realtime | sqlite | small | 1 | on | ok | 3 / 3 | 24.69 | 175.05 | 30.51 to 616.37 | 175.05 | 1.5 | 0 | 508.69 | 7605 | 2381.65 | 0 |
| search | sqlite | small | 1 | on | ok | 3 / 3 | 17.38 | 136.88 | 37.29 to 137.09 | 136.88 | 2.5 | 0 | 509.25 | 8034 | 2697.65 | 0 |
| integrations | sqlite | small | 1 | on | ok | 3 / 3 | 22.78 | 107.07 | 85.25 to 464.73 | 107.07 | 2 | 0 | 510.92 | 8418 | 2921.87 | 0 |
| api-sdk-mcp | sqlite | small | 1 | on | ok | 3 / 3 | 9.37 | 24.86 | 14.66 to 32.69 | 24.86 | 2.5 | 0 | 511.44 | 8695 | 2981.12 | 0 |
| mixed | sqlite | small | 10 | off | ok | 3 / 3 | 5.27 | 52.28 | 43.35 to 105.9 | 122.92 | 26.04 | 0 | 361.89 | 3220 | 1911.25 | 0 |
| session | sqlite | small | 10 | off | ok | 3 / 3 | 7.02 | 195.23 | 186.38 to 206.12 | 368.86 | 23.52 | 0 | 374.06 | 6664 | 3082.86 | 0 |
| issues | sqlite | small | 10 | off | ok | 3 / 3 | 6.11 | 77.9 | 56.55 to 128.45 | 118.92 | 28.05 | 0 | 399.78 | 11700 | 4509.61 | 0 |
| comments | sqlite | small | 10 | off | ok | 3 / 3 | 7.66 | 31.32 | 29.52 to 65.48 | 65.48 | 25.04 | 0 | 400 | 18571 | 5782.01 | 0 |
| documents-api | sqlite | small | 10 | off | ok | 3 / 3 | 24.41 | 127.76 | 121.49 to 170.93 | 167.62 | 26.53 | 0 | 416.97 | 23999 | 7290.42 | 0 |
| projects | sqlite | small | 10 | off | ok | 3 / 3 | 3.6 | 59.29 | 58.86 to 619.26 | 79.88 | 28.03 | 0 | 430.3 | 28519 | 13509.96 | 0 |
| inbox | sqlite | small | 10 | off | ok | 3 / 3 | 2.91 | 69.84 | 27.7 to 298.21 | 112.34 | 26.52 | 0 | 430.48 | 31172 | 16646.74 | 0 |
| realtime | sqlite | small | 10 | off | ok | 3 / 3 | 7.12 | 61.29 | 52.43 to 82.94 | 179.7 | 28.53 | 0 | 442.48 | 37254 | 18248.04 | 0 |
| search | sqlite | small | 10 | off | ok | 3 / 3 | 1505.96 | 1993.46 | 1520.55 to 2138.08 | 1993.46 | 6.01 | 0 | 442.48 | 42087 | 44202.93 | 0 |
| integrations | sqlite | small | 10 | off | ok | 3 / 3 | 67.25 | 803.55 | 113.39 to 1124.22 | 830.01 | 18.52 | 0 | 446.7 | 44190 | 77282.69 | 0 |
| api-sdk-mcp | sqlite | small | 10 | off | ok | 3 / 3 | 7.61 | 110.08 | 60.66 to 673.3 | 161.34 | 26.54 | 0 | 451.16 | 47462 | 79461.9 | 0 |
| mixed | sqlite | small | 10 | on | ok | 3 / 3 | 5.52 | 482.25 | 133.21 to 616.34 | 581.03 | 23.52 | 0 | 403.5 | 4861 | 5122.46 | 0 |
| session | sqlite | small | 10 | on | ok | 3 / 3 | 26.55 | 218.91 | 192.5 to 1745.92 | 288.24 | 21.53 | 0.02326 | 488.47 | 9157 | 6040.4 | 0 |
| issues | sqlite | small | 10 | on | ok | 3 / 3 | 3.63 | 148.35 | 72.52 to 157.65 | 160.01 | 27.04 | 0 | 642.02 | 14309 | 7191.17 | 0 |
| comments | sqlite | small | 10 | on | ok | 3 / 3 | 8.14 | 32.03 | 28.13 to 550.73 | 311.9 | 25.04 | 0 | 643 | 23507 | 8842.71 | 0 |
| documents-api | sqlite | small | 10 | on | ok | 3 / 3 | 7.09 | 303.79 | 153.8 to 630.65 | 382.36 | 26.03 | 0 | 648.81 | 31725 | 12672.41 | 0 |
| projects | sqlite | small | 10 | on | ok | 3 / 3 | 9.87 | 109.55 | 93.76 to 2858.89 | 153.35 | 26.53 | 0 | 788.5 | 36573 | 16059.68 | 0 |
| inbox | sqlite | small | 10 | on | ok | 3 / 3 | 2.68 | 31.43 | 10.45 to 35.8 | 38.39 | 26.53 | 0 | 788.5 | 39524 | 16621.03 | 0 |
| realtime | sqlite | small | 10 | on | ok | 3 / 3 | 6.21 | 170.21 | 75.77 to 349.19 | 248.28 | 29.04 | 0 | 788.5 | 45999 | 17945.93 | 0 |
| search | sqlite | small | 10 | on | ok | 3 / 3 | 11.47 | 41.83 | 30.25 to 175.11 | 292.04 | 25.04 | 0 | 788.5 | 51765 | 20703.11 | 0 |
| integrations | sqlite | small | 10 | on | ok | 3 / 3 | 71.45 | 568.15 | 83.29 to 2043.31 | 1289.86 | 22.03 | 0 | 788.5 | 55021 | 24540.7 | 0 |
| api-sdk-mcp | sqlite | small | 10 | on | ok | 3 / 3 | 3.12 | 17.94 | 13.44 to 21.05 | 19.18 | 26.54 | 0 | 788.5 | 57909 | 26295.65 | 0 |
| mixed | sqlite | small | 50 | off | ok | 3 / 3 | 76.37 | 1043.48 | 89.84 to 1138.38 | 1151.84 | 68.12 | 0 | 429.8 | 13836 | 52001.5 | 0 |
| session | sqlite | small | 50 | off | ok | 3 / 3 | 6.8 | 2902.17 | 2698.17 to 3740.71 | 3886.36 | 87.65 | 0 | 479.02 | 26361 | 99056.49 | 0 |
| issues | sqlite | small | 50 | off | ok | 3 / 3 | 30.18 | 1162.98 | 828.77 to 2168.85 | 1252.6 | 110.66 | 0 | 480.08 | 46599 | 207576.77 | 0 |
| comments | sqlite | small | 50 | off | ok | 3 / 3 | 12.96 | 1117.28 | 163.9 to 2216.42 | 1176.58 | 72.13 | 0 | 542.17 | 63595 | 411308.51 | 0 |
| documents-api | sqlite | small | 50 | off | ok | 3 / 3 | 777.13 | 2205.89 | 944.58 to 3565.7 | 2231.41 | 59.11 | 0 | 548.55 | 83328 | 499332.21 | 0 |
| projects | sqlite | small | 50 | off | ok | 3 / 3 | 32.74 | 907.79 | 396.46 to 2489.5 | 995.02 | 93.13 | 0 | 557.56 | 96685 | 582678.52 | 0 |
| inbox | sqlite | small | 50 | off | ok | 3 / 3 | 0.96 | 675.07 | 171.88 to 810.05 | 785.67 | 90.18 | 0 | 557.56 | 108150 | 640003.37 | 0 |
| realtime | sqlite | small | 50 | off | ok | 3 / 3 | 34.22 | 526.34 | 116.66 to 808.98 | 617.39 | 107.71 | 0 | 557.56 | 139869 | 723627.16 | 0 |
| search | sqlite | small | 50 | off | ok | 3 / 3 | 5215.43 | 6048.48 | 5831.87 to 7909.27 | 6181.69 | 30.04 | 0 | 557.56 | 157979 | 1186969.94 | 0 |
| integrations | sqlite | small | 50 | off | ok | 3 / 3 | 1020.16 | 2101.81 | 2038.24 to 3923.03 | 2134.34 | 54.09 | 0 | 557.56 | 166538 | 1505029.48 | 0 |
| api-sdk-mcp | sqlite | small | 50 | off | ok | 3 / 3 | 162.22 | 1186.47 | 1052.08 to 2347.83 | 1270.11 | 61.12 | 0 | 557.56 | 175716 | 1615830.5 | 0 |
| mixed | sqlite | small | 50 | on | ok | 3 / 3 | 121.06 | 1256.99 | 766.86 to 2677.92 | 2324.81 | 83.63 | 0 | 567.44 | 15471 | 57404.57 | 0 |
| session | sqlite | small | 50 | on | ok | 3 / 3 | 163.53 | 1499.07 | 614.07 to 5504.58 | 1655.38 | 77.7 | 0.10323 | 687.8 | 28413 | 121342.35 | 0 |
| issues | sqlite | small | 50 | on | ok | 3 / 3 | 36.58 | 293.52 | 246.18 to 294.14 | 390.68 | 108.21 | 0 | 699.95 | 49666 | 152341.82 | 0 |
| comments | sqlite | small | 50 | on | ok | 3 / 3 | 17.11 | 110.26 | 100.74 to 572.27 | 143.54 | 128.85 | 0 | 700.67 | 96738 | 207210.6 | 0 |
| documents-api | sqlite | small | 50 | on | ok | 3 / 3 | 172.34 | 2670.7 | 1882.06 to 2957.22 | 4732.54 | 72.24 | 0 | 700.67 | 133937 | 288114.03 | 0 |
| projects | sqlite | small | 50 | on | ok | 3 / 3 | 39.68 | 1778.79 | 1161.4 to 1781.21 | 3050.56 | 95.17 | 0 | 700.67 | 148882 | 395888.31 | 0 |
| inbox | sqlite | small | 50 | on | ok | 3 / 3 | 1.05 | 18.36 | 3.05 to 1621.8 | 360.8 | 131.26 | 0 | 700.67 | 158594 | 478491.82 | 0 |
| realtime | sqlite | small | 50 | on | ok | 3 / 3 | 29.04 | 3733.79 | 675.47 to 22662.01 | 5237.9 | 92.68 | 0 | 1727.7 | 190936 | 505226.05 | 0 |
| search | sqlite | small | 50 | on | ok | 3 / 3 | 72.6 | 647.67 | 571.77 to 720.65 | 773.83 | 91.67 | 0 | 1729.78 | 214330 | 560715.17 | 0 |
| integrations | sqlite | small | 50 | on | ok | 3 / 3 | 1249.6 | 5884.15 | 4575.06 to 6180.75 | 6350.65 | 47.12 | 0 | 1732.05 | 223971 | 596688.97 | 0 |
| api-sdk-mcp | sqlite | small | 50 | on | ok | 3 / 3 | 4.39 | 37.45 | 19.27 to 372.36 | 166.21 | 132.37 | 0 | 1732.05 | 236048 | 612586.54 | 0 |
| mixed | sqlite | small | 200 | off | ok | 3 / 3 | 1879.23 | 5765.42 | 5023.86 to 8273.87 | 6012.31 | 182.81 | 0 | 507.39 | 20652 | 1330474.53 | 0 |
| session | sqlite | small | 200 | off | ok | 3 / 3 | 155.47 | 13732.55 | 12183.8 to 14924.25 | 16062.97 | 242.93 | 0 | 555.56 | 48056 | 2023054.38 | 0 |
| issues | sqlite | small | 200 | off | ok | 3 / 3 | 772.09 | 2529.33 | 2347.21 to 8923.16 | 3749.53 | 175.51 | 0 | 763.66 | 80731 | 3216096.4 | 0 |
| comments | sqlite | small | 200 | off | ok | 3 / 3 | 4056.22 | 5308.41 | 2725.49 to 10142.18 | 5416.05 | 146.75 | 0 | 946.64 | 112623 | 4567740.26 | 0 |
| documents-api | sqlite | small | 200 | off | ok | 3 / 3 | 4211.18 | 5944.74 | 3698.45 to 11242.59 | 6067.13 | 119.43 | 0.03361 | 946.64 | 141022 | 6156984.22 | 0 |
| projects | sqlite | small | 200 | off | ok | 3 / 3 | 1533.18 | 6436.6 | 3326.84 to 7449.34 | 6765.88 | 137.98 | 0 | 946.64 | 159989 | 7662670.68 | 0 |
| inbox | sqlite | small | 200 | off | ok | 3 / 3 | 1492.48 | 3166.66 | 2836.36 to 4444.37 | 3976.74 | 185.72 | 0 | 946.64 | 182624 | 8743949.82 | 0 |
| realtime | sqlite | small | 200 | off | ok | 3 / 3 | 90.95 | 3010.73 | 2761.31 to 3821.07 | 3306.82 | 319.44 | 0 | 946.64 | 235566 | 9497562.66 | 0 |
| search | sqlite | small | 200 | off | ok | 3 / 3 | 17287.95 | 22134.04 | 19982.13 to 26646.74 | 22479.94 | 108.39 | 0.51613 | 946.64 | 268932 | 15156392.51 | 0 |
| integrations | sqlite | small | 200 | off | ok | 3 / 3 | 4361.61 | 10008.5 | 9214.41 to 13739.04 | 10716.26 | 132.44 | 0.14773 | 946.64 | 289438 | 18853272.49 | 18 |
| api-sdk-mcp | sqlite | small | 200 | off | ok | 3 / 3 | 2877.99 | 5287.82 | 5260.25 to 8830.31 | 5443.17 | 134.06 | 0 | 946.64 | 308608 | 20120014.42 | 0 |
| mixed | sqlite | small | 200 | on | ok | 3 / 3 | 611.72 | 2632.1 | 2578.43 to 3740.24 | 5774.35 | 231.37 | 0.01558 | 706.95 | 31384 | 499096.86 | 0 |
| session | sqlite | small | 200 | on | ok | 3 / 3 | 827.56 | 2230.98 | 2164.42 to 2233 | 2409.79 | 178.28 | 0.22188 | 706.95 | 61044 | 1239431.99 | 0 |
| issues | sqlite | small | 200 | on | ok | 3 / 3 | 522.78 | 1974.49 | 1973.12 to 2136.39 | 2200.23 | 201.08 | 0.02 | 706.95 | 98148 | 1921893.69 | 0 |
| comments | sqlite | small | 200 | on | ok | 3 / 3 | 84 | 1322.12 | 1199.76 to 1945.21 | 1376.68 | 311.98 | 0 | 706.95 | 164022 | 2202346.59 | 0 |
| documents-api | sqlite | small | 200 | on | ok | 3 / 3 | 1353.65 | 7298.41 | 6523.61 to 7778.67 | 16686.52 | 174.13 | 0.00576 | 743.17 | 235863 | 2883061.12 | 0 |
| projects | sqlite | small | 200 | on | ok | 3 / 3 | 249.03 | 2926.56 | 2516.05 to 3080.85 | 4855.36 | 229.46 | 0.09409 | 933.14 | 270022 | 3753176.2 | 0 |
| inbox | sqlite | small | 200 | on | ok | 3 / 3 | 1.32 | 18.87 | 17.76 to 26.71 | 31.16 | 545.73 | 0 | 934.23 | 308317 | 3972916.24 | 0 |
| realtime | sqlite | small | 200 | on | ok | 3 / 3 | 258.39 | 2302.36 | 1949.71 to 3714.72 | 30000.78 | 255.94 | 0.1022 | 934.23 | 367894 | 4232534.66 | 0 |
| search | sqlite | small | 200 | on | ok | 3 / 3 | 1023.83 | 3893.86 | 3736.18 to 4954.57 | 4379.04 | 183.98 | 0 | 2041.66 | 405490 | 4526040.76 | 0 |
| integrations | sqlite | small | 200 | on | ok | 3 / 3 | 3722.04 | 13914.28 | 13126.83 to 14146.09 | 17973.28 | 149.59 | 0 | 2041.66 | 432491 | 4974547.83 | 6 |
| api-sdk-mcp | sqlite | small | 200 | on | ok | 3 / 3 | 349.78 | 947.55 | 757.3 to 980.17 | 1181.9 | 282.1 | 0 | 2041.66 | 463812 | 5503409.8 | 0 |
| mixed | sqlite | small | burst | off | ok | 3 / 3 | 1537.63 | 5311.78 | 4424.83 to 6150.73 | 5699.08 | 190.42 | 0 | 574.42 | 24844 | 1020417.63 | 0 |
| session | sqlite | small | burst | off | ok | 3 / 3 | 1296.44 | 14832.84 | 11073.06 to 16007.26 | 16743.89 | 191.03 | 0 | 599.23 | 54453 | 1725061.67 | 0 |
| issues | sqlite | small | burst | off | ok | 3 / 3 | 2197.37 | 4181.93 | 2826.91 to 5460.9 | 5162.29 | 165.78 | 0 | 963.63 | 92450 | 3077964.44 | 0 |
| comments | sqlite | small | burst | off | ok | 3 / 3 | 2172.78 | 3654.76 | 3485.76 to 9619.16 | 3760.93 | 175.59 | 0 | 1046.95 | 130663 | 4884342.84 | 0 |
| documents-api | sqlite | small | burst | off | ok | 3 / 3 | 7387.42 | 8963.74 | 6507.87 to 9193.01 | 9148.44 | 119.07 | 0.00488 | 1056.47 | 163726 | 6381514.32 | 0 |
| projects | sqlite | small | burst | off | ok | 3 / 3 | 831.18 | 6107.84 | 3640.98 to 6354.89 | 6326.66 | 203.91 | 0 | 1056.47 | 198745 | 7368200.07 | 0 |
| inbox | sqlite | small | burst | off | ok | 3 / 3 | 980.27 | 3027.49 | 2293.41 to 7376.82 | 4756.98 | 251.1 | 0 | 1056.47 | 224407 | 8785486.06 | 0 |
| realtime | sqlite | small | burst | off | ok | 3 / 3 | 79.57 | 2897.07 | 2578.91 to 3269.88 | 4173.05 | 717.32 | 0 | 1056.47 | 313778 | 10052925.27 | 0 |
| search | sqlite | small | burst | off | ok | 3 / 3 | 12933.55 | 16357.16 | 14439.08 to 18377.36 | 16550.91 | 109.08 | 0.01478 | 1057.19 | 364263 | 14727813.76 | 0 |
| integrations | sqlite | small | burst | off | ok | 3 / 3 | 2458.25 | 9675.23 | 8790.71 to 10063.87 | 10306.12 | 153.16 | 0.17705 | 1057.19 | 391000 | 17194595.39 | 26 |
| api-sdk-mcp | sqlite | small | burst | off | ok | 3 / 3 | 3132.75 | 6645.73 | 5671.78 to 9350.01 | 6732.36 | 131.66 | 0 | 1057.19 | 413272 | 18783294.38 | 0 |
| mixed | sqlite | small | burst | on | ok | 3 / 3 | 790.77 | 3278.32 | 2369.66 to 4000.47 | 7953.19 | 241.55 | 0.03116 | 949.25 | 31222 | 937654.87 | 0 |
| session | sqlite | small | burst | on | ok | 3 / 3 | 527.74 | 4475.88 | 3739.8 to 4938.31 | 5673.98 | 304.18 | 0.16694 | 1031.63 | 78987 | 1818448.1 | 35 |
| issues | sqlite | small | burst | on | ok | 3 / 3 | 601.94 | 2328.13 | 2316.18 to 2972.62 | 2645.54 | 289.41 | 0.0191 | 1032.73 | 129890 | 2698837.69 | 0 |
| comments | sqlite | small | burst | on | ok | 3 / 3 | 124.92 | 1952.26 | 1900.7 to 2068.04 | 2169.79 | 494.94 | 0 | 1033.97 | 212762 | 3353213.73 | 0 |
| documents-api | sqlite | small | burst | on | ok | 3 / 3 | 1830.88 | 7170.84 | 5961.95 to 7387.9 | 17407.99 | 142.26 | 0.00353 | 1048.7 | 293054 | 4186870.52 | 0 |
| projects | sqlite | small | burst | on | ok | 3 / 3 | 717.62 | 2932.28 | 2826.19 to 3258.73 | 5212.76 | 250.87 | 0.19216 | 1054.19 | 333899 | 5302035.02 | 0 |
| inbox | sqlite | small | burst | on | ok | 3 / 3 | 132.34 | 597.06 | 424.03 to 789.24 | 1018.05 | 844.5 | 0 | 1054.19 | 391723 | 6193393.03 | 0 |
| realtime | sqlite | small | burst | on | ok | 3 / 3 | 201.53 | 1469.03 | 1436 to 4877.38 | 26442.16 | 529.26 | 0.17474 | 1750.33 | 470124 | 6972301.5 | 0 |
| search | sqlite | small | burst | on | ok | 3 / 3 | 1665.99 | 4321.16 | 3457.56 to 6717.89 | 4686.68 | 183.87 | 0 | 2251.17 | 520971 | 7357495.38 | 0 |
| integrations | sqlite | small | burst | on | ok | 3 / 3 | 4432.44 | 14050.64 | 11685.63 to 15556.41 | 30002.04 | 155.88 | 0.01942 | 2251.17 | 556943 | 8439871.61 | 9 |
| api-sdk-mcp | sqlite | small | burst | on | ok | 3 / 3 | 102.05 | 4661.01 | 1186.09 to 4957.94 | 4888.22 | 268.89 | 0 | 2251.17 | 590823 | 10216606 | 0 |
| startup | sqlite | medium | 1 | off | ok | 3 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | 0 |
| startup | sqlite | medium | 1 | on | ok | 3 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | 0 |
| mixed | sqlite | medium | 1 | off | ok | 3 / 3 | 3.59 | 20.8 | 9.71 to 27.18 | 20.8 | 2.5 | 0 | 516.08 | 894 | 8024.06 | 0 |
| session | sqlite | medium | 1 | off | ok | 3 / 3 | 3.32 | 117.92 | 98.22 to 6142.33 | 117.92 | 3.01 | 0 | 516.08 | 1382 | 8061.96 | 0 |
| issues | sqlite | medium | 1 | off | ok | 3 / 3 | 178.07 | 6652.79 | 3359.84 to 16696.69 | 6652.79 | 1 | 0 | 1672.72 | 3685 | 66638.87 | 0 |
| comments | sqlite | medium | 1 | off | ok | 3 / 3 | 2.85 | 21.19 | 6.74 to 22.86 | 21.19 | 2.5 | 0 | 1688.11 | 5089 | 68385.75 | 0 |
| documents-api | sqlite | medium | 1 | off | ok | 3 / 3 | 19.99 | 307.99 | 9.8 to 7520.08 | 307.99 | 3 | 0 | 1688.11 | 7220 | 77702.27 | 0 |
| projects | sqlite | medium | 1 | off | ok | 3 / 3 | 1.9 | 40.07 | 2.25 to 259.93 | 40.07 | 2 | 0 | 1688.11 | 7621 | 78239.18 | 0 |
| inbox | sqlite | medium | 1 | off | ok | 3 / 3 | 1.02 | 2.55 | 2.21 to 342.45 | 2.55 | 3.5 | 0 | 1688.11 | 7944 | 78568.51 | 0 |
| realtime | sqlite | medium | 1 | off | ok | 3 / 3 | 8.65 | 35.37 | 21.24 to 43.05 | 35.37 | 2.5 | 0 | 1688.11 | 8642 | 78680.81 | 0 |
| search | sqlite | medium | 1 | off | ok | 3 / 3 | 534.51 | 2563.97 | 240.95 to 2948.99 | 2563.97 | 1 | 0 | 1706.3 | 8995 | 87773.96 | 0 |
| integrations | sqlite | medium | 1 | off | ok | 3 / 3 | 9.23 | 10.93 | 9.68 to 8610.58 | 10.93 | 1.5 | 0 | 1706.3 | 10785 | 106649.79 | 0 |
| api-sdk-mcp | sqlite | medium | 1 | off | ok | 3 / 3 | 5.07 | 231.66 | 9.7 to 786.12 | 231.66 | 2 | 0 | 1706.3 | 11123 | 114263.47 | 0 |
| mixed | sqlite | medium | 1 | on | ok | 3 / 3 | 5.74 | 40.31 | 3.59 to 863.98 | 40.31 | 1.5 | 0 | 179.89 | 8181 | 6171.98 | 0 |
| session | sqlite | medium | 1 | on | ok | 3 / 3 | 43.73 | 818.1 | 75.38 to 2257.07 | 818.1 | 2 | 0 | 553.58 | 8700 | 6218.2 | 0 |
| issues | sqlite | medium | 1 | on | ok | 3 / 3 | 11.82 | 686.25 | 188.69 to 705.28 | 686.25 | 2 | 0 | 587.09 | 9854 | 11621.75 | 0 |
| comments | sqlite | medium | 1 | on | ok | 3 / 3 | 11.13 | 57.99 | 12.95 to 422.25 | 57.99 | 2 | 0 | 587.97 | 12901 | 12693.71 | 0 |
| documents-api | sqlite | medium | 1 | on | ok | 3 / 3 | 8.59 | 174.6 | 10.37 to 175.98 | 174.6 | 2.5 | 0 | 588.2 | 13444 | 12900.8 | 0 |
| projects | sqlite | medium | 1 | on | ok | 3 / 3 | 11.54 | 21.1 | 18.75 to 142.31 | 21.1 | 2.5 | 0 | 588.78 | 13898 | 13133.96 | 0 |
| inbox | sqlite | medium | 1 | on | ok | 3 / 3 | 0.92 | 1.24 | 1.08 to 184.2 | 1.24 | 2 | 0 | 588.84 | 14168 | 13322.06 | 0 |
| realtime | sqlite | medium | 1 | on | ok | 3 / 3 | 28.19 | 104.9 | 38.92 to 424.34 | 104.9 | 2.5 | 0 | 602.22 | 15769 | 13717.09 | 0 |
| search | sqlite | medium | 1 | on | ok | 3 / 3 | 169.17 | 611.27 | 594.93 to 952.35 | 611.27 | 1.5 | 0 | 602.59 | 17442 | 15610.59 | 0 |
| integrations | sqlite | medium | 1 | on | ok | 3 / 3 | 18 | 3035.23 | 806.17 to 3695.37 | 3035.23 | 1 | 0 | 946.06 | 17986 | 20146.32 | 0 |
| api-sdk-mcp | sqlite | medium | 1 | on | ok | 3 / 3 | 30.59 | 165.1 | 32.17 to 677.31 | 165.1 | 1.5 | 0 | 1686.44 | 18261 | 21969.4 | 0 |
| mixed | sqlite | medium | 10 | off | ok | 3 / 3 | 4649.26 | 6626.89 | 3937.56 to 13717.6 | 13429.69 | 5.01 | 0 | 887.59 | 2819 | 123272.99 | 0 |
| session | sqlite | medium | 10 | off | ok | 3 / 3 | 103.65 | 1779.44 | 788.18 to 5900.7 | 1956.74 | 15.06 | 0 | 1525.94 | 4710 | 247509.96 | 0 |
| issues | sqlite | medium | 10 | off | ok | 3 / 3 | 322.31 | 1046.17 | 920.16 to 1400.02 | 1199.92 | 13.53 | 0 | 1525.94 | 6930 | 277183.7 | 0 |
| comments | sqlite | medium | 10 | off | ok | 3 / 3 | 7.63 | 773.34 | 45.46 to 15016.32 | 1010.38 | 21.04 | 0 | 1525.94 | 10951 | 389800.04 | 0 |
| documents-api | sqlite | medium | 10 | off | ok | 3 / 3 | 128.19 | 475.53 | 358.19 to 9574.17 | 522.87 | 20.52 | 0 | 1525.94 | 16734 | 436355.52 | 0 |
| projects | sqlite | medium | 10 | off | ok | 3 / 3 | 28.33 | 298.15 | 275.4 to 328.81 | 360.64 | 23.03 | 0 | 1664.95 | 20295 | 445392.63 | 0 |
| inbox | sqlite | medium | 10 | off | ok | 3 / 3 | 0.68 | 172.79 | 2.16 to 14169.68 | 216.75 | 25.03 | 0 | 1665.09 | 22550 | 506116.2 | 0 |
| realtime | sqlite | medium | 10 | off | ok | 3 / 3 | 9.47 | 66.79 | 52.03 to 69.27 | 106.03 | 26.03 | 0 | 1668.95 | 27985 | 510219.93 | 0 |
| search | sqlite | medium | 10 | off | ok | 3 / 3 | 4101.85 | 12654.02 | 9586.77 to 17101.69 | 12654.02 | 5.51 | 0 | 1709.05 | 31592 | 675887.08 | 0 |
| integrations | sqlite | medium | 10 | off | ok | 3 / 3 | 6134.22 | 13771.76 | 9452.88 to 14814.74 | 13771.76 | 6.01 | 0 | 1790.3 | 33842 | 790477.55 | 0 |
| api-sdk-mcp | sqlite | medium | 10 | off | ok | 3 / 3 | 9.04 | 492.49 | 296.07 to 2806.98 | 590.73 | 20.53 | 0 | 1790.88 | 36330 | 823324.93 | 0 |
| mixed | sqlite | medium | 10 | on | ok | 3 / 3 | 19.94 | 1120.62 | 799.03 to 1309.28 | 1176.74 | 18.02 | 0 | 807.83 | 10174 | 11724.52 | 0 |
| session | sqlite | medium | 10 | on | ok | 3 / 3 | 30 | 431.2 | 374.91 to 1207.08 | 809.78 | 24.03 | 0.11628 | 867.94 | 14423 | 29699.22 | 0 |
| issues | sqlite | medium | 10 | on | ok | 3 / 3 | 3.23 | 386.02 | 124.27 to 434.13 | 694.19 | 22.02 | 0 | 869.66 | 17818 | 35138.13 | 0 |
| comments | sqlite | medium | 10 | on | ok | 3 / 3 | 3.9 | 210.35 | 39.86 to 299.19 | 344.83 | 25.03 | 0 | 870.66 | 25152 | 42036.7 | 0 |
| documents-api | sqlite | medium | 10 | on | ok | 3 / 3 | 47.56 | 849.27 | 573.58 to 1076.75 | 1091.69 | 20.02 | 0 | 873.44 | 31348 | 54032.73 | 0 |
| projects | sqlite | medium | 10 | on | ok | 3 / 3 | 20.3 | 511.52 | 248.4 to 872.34 | 1154.18 | 20.53 | 0 | 875.7 | 35103 | 60380.08 | 0 |
| inbox | sqlite | medium | 10 | on | ok | 3 / 3 | 0.76 | 245.04 | 167.57 to 272.39 | 306.36 | 26.03 | 0 | 876.23 | 38238 | 71166.86 | 0 |
| realtime | sqlite | medium | 10 | on | ok | 3 / 3 | 16.08 | 344.62 | 150.69 to 2434.95 | 447.31 | 27.54 | 0 | 922.34 | 45256 | 75455.32 | 0 |
| search | sqlite | medium | 10 | on | ok | 3 / 3 | 637.71 | 2069.2 | 1860.36 to 2456.15 | 2617.81 | 10.03 | 0 | 922.89 | 49285 | 110428.61 | 0 |
| integrations | sqlite | medium | 10 | on | ok | 3 / 3 | 5696.5 | 18353.86 | 13062.4 to 20242.25 | 18353.86 | 5.52 | 0 | 1621.48 | 50898 | 260071.41 | 0 |
| api-sdk-mcp | sqlite | medium | 10 | on | ok | 3 / 3 | 12.71 | 844.44 | 202.23 to 1972.48 | 1231.75 | 18.03 | 0 | 1621.48 | 52726 | 362469.05 | 0 |
| mixed | sqlite | medium | 50 | off | ok | 3 / 3 | 2435.56 | 3022.28 | 2499.82 to 20531.85 | 6356.94 | 29.58 | 0 | 1607.88 | 3908 | 231208.34 | 0 |
| session | sqlite | medium | 50 | off | ok | 3 / 3 | 52.68 | 2161.19 | 2071.3 to 2252.75 | 2580.54 | 73.7 | 0 | 2070.05 | 15349 | 604187.66 | 0 |
| issues | sqlite | medium | 50 | off | ok | 3 / 3 | 517.33 | 2793.19 | 1353.85 to 6663.68 | 4771.34 | 51.64 | 0 | 2070.05 | 24859 | 841089.6 | 0 |
| comments | sqlite | medium | 50 | off | ok | 3 / 3 | 391.32 | 2243.66 | 1070.02 to 6248.71 | 2659.84 | 55.14 | 0 | 2073.36 | 35347 | 1114676.62 | 0 |
| documents-api | sqlite | medium | 50 | off | ok | 3 / 3 | 1597.05 | 9005.44 | 2846.49 to 9077.45 | 9100.91 | 44.11 | 0 | 2073.36 | 46936 | 1298119.56 | 0 |
| projects | sqlite | medium | 50 | off | ok | 3 / 3 | 958.37 | 15728.15 | 813.26 to 16879.7 | 16691.77 | 47.11 | 0.17045 | 2075.53 | 56572 | 1496635.78 | 0 |
| inbox | sqlite | medium | 50 | off | ok | 3 / 3 | 152.78 | 1411.85 | 513.03 to 2173.11 | 3053.46 | 99.27 | 0 | 2075.53 | 63149 | 1856746.74 | 0 |
| realtime | sqlite | medium | 50 | off | ok | 3 / 3 | 53.78 | 577.46 | 313.8 to 8771.38 | 831.66 | 100.26 | 0 | 2076.97 | 82555 | 2029910.85 | 0 |
| search | sqlite | medium | 50 | off | ok | 3 / 3 | 8869.35 | 18805.35 | 17010.93 to 21555.11 | 20296.23 | 28.57 | 0.12281 | 2076.97 | 95056 | 2881412.38 | 0 |
| integrations | sqlite | medium | 50 | off | ok | 3 / 3 | 15333.81 | 19214.4 | 17858.91 to 26075.81 | 30001.14 | 30.08 | 0.66667 | 2077.88 | 103489 | 3728437.08 | 0 |
| api-sdk-mcp | sqlite | medium | 50 | off | ok | 3 / 3 | 1110.59 | 7650.38 | 3112.74 to 18596.97 | 9590.48 | 43.29 | 0.00794 | 2077.88 | 111245 | 4462112.49 | 0 |
| mixed | sqlite | medium | 50 | on | ok | 3 / 3 | 3921.2 | 4554.5 | 3149.97 to 8164.12 | 5461.63 | 35.15 | 0 | 801.41 | 15875 | 441903.34 | 0 |
| session | sqlite | medium | 50 | on | ok | 3 / 3 | 82.84 | 772.3 | 277.79 to 939.48 | 1297.7 | 91.46 | 0.23626 | 1500 | 25635 | 713461.9 | 0 |
| issues | sqlite | medium | 50 | on | ok | 3 / 3 | 239.74 | 2420.98 | 1822.55 to 2835.14 | 2956.15 | 58.26 | 0.00575 | 1500 | 38960 | 886803.34 | 0 |
| comments | sqlite | medium | 50 | on | ok | 3 / 3 | 37.29 | 1300.91 | 1219.82 to 1840.38 | 1957.61 | 89.2 | 0 | 1500 | 59171 | 995862.63 | 0 |
| documents-api | sqlite | medium | 50 | on | ok | 3 / 3 | 481.19 | 3878.68 | 3651.29 to 3890.3 | 4562.41 | 54.1 | 0 | 1500 | 78349 | 1124908.81 | 0 |
| projects | sqlite | medium | 50 | on | ok | 3 / 3 | 282.7 | 4478.14 | 3641.12 to 6267.25 | 5320.93 | 53.17 | 0 | 1500 | 89960 | 1328140.65 | 0 |
| inbox | sqlite | medium | 50 | on | ok | 3 / 3 | 1.18 | 1273.22 | 789.88 to 2264.52 | 1689.8 | 96.83 | 0 | 1500 | 98652 | 1471255.57 | 0 |
| realtime | sqlite | medium | 50 | on | ok | 3 / 3 | 48.44 | 2839.17 | 2296.1 to 8114.16 | 3226.98 | 78.22 | 0 | 1564.83 | 116369 | 1554624.91 | 0 |
| search | sqlite | medium | 50 | on | ok | 3 / 3 | 3983.73 | 11360.55 | 10536.54 to 14760.53 | 12256.87 | 36.6 | 0 | 1564.83 | 127409 | 2272537.87 | 0 |
| integrations | sqlite | medium | 50 | on | ok | 3 / 3 | 11243.73 | 23564.93 | 21433.1 to 24387.67 | 23699.32 | 29.07 | 0 | 1775.33 | 133001 | 3075133.98 | 0 |
| api-sdk-mcp | sqlite | medium | 50 | on | ok | 3 / 3 | 138.27 | 3538.75 | 3455.97 to 4083.65 | 4748.53 | 69.57 | 0 | 1775.33 | 139743 | 3481593.21 | 0 |
| mixed | sqlite | medium | 200 | off | ok | 3 / 3 | 4969.02 | 27821.84 | 8850.8 to 30000.53 | 28080.93 | 125.35 | 0.14458 | 1666.64 | 14917 | 2402696.95 | 0 |
| session | sqlite | medium | 200 | off | ok | 3 / 3 | 9220.91 | 15464.56 | 15093.2 to 25147.3 | 16012.29 | 136.76 | 0 | 2321.28 | 39679 | 4424396.7 | 0 |
| issues | sqlite | medium | 200 | off | ok | 3 / 3 | 3679.59 | 20985.15 | 6423.35 to 30001.09 | 21450.92 | 129.84 | 0.0229 | 2363.52 | 59723 | 8292795.9 | 0 |
| comments | sqlite | medium | 200 | off | ok | 3 / 3 | 3336.72 | 13266.6 | 9693.87 to 18895.93 | 13465.6 | 133.83 | 0.00985 | 2363.52 | 85879 | 11130918.33 | 0 |
| documents-api | sqlite | medium | 200 | off | ok | 3 / 3 | 16183.49 | 20211.26 | 17791.6 to 20374.61 | 20620.01 | 109.58 | 0.36929 | 2363.52 | 107253 | 13517118.44 | 0 |
| projects | sqlite | medium | 200 | off | ok | 3 / 3 | 2748.42 | 20662.12 | 13989.83 to 25088.33 | 21185.8 | 144.05 | 0.20492 | 2363.52 | 126709 | 15657315.15 | 0 |
| inbox | sqlite | medium | 200 | off | ok | 3 / 3 | 1361.9 | 10720.51 | 3955.02 to 15361.21 | 15071.08 | 187.19 | 0.00293 | 2363.52 | 145898 | 17241904.85 | 0 |
| realtime | sqlite | medium | 200 | off | ok | 3 / 3 | 283.29 | 3414.75 | 3156.98 to 4117.63 | 3646.79 | 234.5 | 0 | 2363.52 | 183409 | 18538976.28 | 0 |
| search | sqlite | medium | 200 | off | ok | 3 / 3 | 17781.1 | 26396.9 | 24269.03 to 30000.18 | 28964.7 | 101.45 | 0.64762 | 2363.52 | 207558 | 24952667.76 | 0 |
| integrations | sqlite | medium | 200 | off | ok | 3 / 3 | 15205.99 | 18866.84 | 17251.02 to 19629.12 | 30002.11 | 107.88 | 0.66154 | 2363.52 | 221809 | 29598550.98 | 0 |
| api-sdk-mcp | sqlite | medium | 200 | off | ok | 3 / 3 | 6851.03 | 16963.15 | 16937.98 to 17984.52 | 20259.38 | 104.17 | 0.20812 | 2363.52 | 236004 | 32637289.07 | 0 |
| mixed | sqlite | medium | 200 | on | ok | 3 / 3 | 3496.83 | 8574.72 | 6100.71 to 12068.88 | 9493.85 | 142.61 | 0.06513 | 1877 | 28564 | 1844860.59 | 0 |
| session | sqlite | medium | 200 | on | ok | 3 / 3 | 468.04 | 2165.58 | 1269.7 to 2430.52 | 2614.09 | 232.44 | 0.27523 | 1899.94 | 53126 | 3173343.33 | 0 |
| issues | sqlite | medium | 200 | on | ok | 3 / 3 | 879.86 | 4727.73 | 4560.36 to 5789.76 | 5274.01 | 199.5 | 0.08696 | 1899.94 | 85517 | 4196061.06 | 0 |
| comments | sqlite | medium | 200 | on | ok | 3 / 3 | 211.32 | 4164.98 | 3917.62 to 5329.96 | 4779.43 | 228.89 | 0.00422 | 1899.94 | 129250 | 5083239.16 | 0 |
| documents-api | sqlite | medium | 200 | on | ok | 3 / 3 | 2075.05 | 9259.46 | 8888.87 to 10817.52 | 11655.37 | 151.4 | 0 | 1899.94 | 178010 | 5742849.44 | 0 |
| projects | sqlite | medium | 200 | on | ok | 3 / 3 | 1492.17 | 9430.81 | 7851.98 to 9876.65 | 11876.82 | 164.78 | 0.16038 | 1899.94 | 210864 | 7444911.77 | 0 |
| inbox | sqlite | medium | 200 | on | ok | 3 / 3 | 0.76 | 4172.99 | 2347.63 to 5644.74 | 5658.83 | 338.18 | 0 | 1899.94 | 238516 | 8484826.01 | 0 |
| realtime | sqlite | medium | 200 | on | ok | 3 / 3 | 63.62 | 977.47 | 928.33 to 1515.44 | 1457.45 | 379.82 | 0.16898 | 1899.94 | 286640 | 9239301.88 | 0 |
| search | sqlite | medium | 200 | on | ok | 3 / 3 | 15000.68 | 15051.8 | 15043.84 to 17664.58 | 17121.99 | 122.62 | 0.47222 | 1899.94 | 327130 | 13483856.1 | 0 |
| integrations | sqlite | medium | 200 | on | ok | 3 / 3 | 15015.93 | 23152.6 | 22302.32 to 26239.05 | 25652.07 | 121.06 | 0.00837 | 1899.94 | 347068 | 17304665.16 | 0 |
| api-sdk-mcp | sqlite | medium | 200 | on | ok | 3 / 3 | 741.79 | 8380.08 | 3328.12 to 9266.04 | 9792.56 | 198.42 | 0 | 1899.94 | 371004 | 18984451.52 | 0 |
| mixed | sqlite | medium | burst | off | ok | 3 / 3 | 3461.46 | 17402.83 | 15522.37 to 19053.01 | 17822.87 | 135.29 | 0.10037 | 1696.28 | 19458 | 2006741.07 | 0 |
| session | sqlite | medium | burst | off | ok | 3 / 3 | 3401.93 | 14745.13 | 10469.02 to 19375.87 | 15620.1 | 147.84 | 0 | 1734.16 | 48217 | 3434270.25 | 0 |
| issues | sqlite | medium | burst | off | ok | 3 / 3 | 2583.53 | 9788.96 | 5214.52 to 18663.13 | 10117.9 | 162.82 | 0 | 1734.16 | 76318 | 6926573.05 | 0 |
| comments | sqlite | medium | burst | off | ok | 3 / 3 | 3927.36 | 12253.71 | 11742.91 to 25065.48 | 12595.32 | 126.22 | 0 | 1941.97 | 109177 | 9153635.18 | 0 |
| documents-api | sqlite | medium | burst | off | ok | 3 / 3 | 15069.72 | 17998.77 | 12798.11 to 23071.87 | 18393.71 | 113.72 | 0.38017 | 1984.31 | 137800 | 11632653.09 | 0 |
| projects | sqlite | medium | burst | off | ok | 3 / 3 | 2484.58 | 15845.37 | 11634.15 to 17363.97 | 15950.6 | 154.99 | 0.11321 | 1986.5 | 166069 | 12967159.7 | 0 |
| inbox | sqlite | medium | burst | off | ok | 3 / 3 | 1525.12 | 11808.08 | 11622.37 to 16255.61 | 15855.21 | 182.14 | 0.01105 | 1989.75 | 188769 | 15137891.2 | 0 |
| realtime | sqlite | medium | burst | off | ok | 3 / 3 | 321.63 | 4696.88 | 4470.7 to 8699.21 | 5245.13 | 277.84 | 0 | 1989.75 | 231592 | 16595658.62 | 0 |
| search | sqlite | medium | burst | off | ok | 3 / 3 | 18398.4 | 27654.31 | 27016.94 to 30000.31 | 29708.74 | 101.49 | 0.66502 | 1989.75 | 261079 | 23955886.43 | 0 |
| integrations | sqlite | medium | burst | off | ok | 3 / 3 | 15458.47 | 19574.83 | 18815.46 to 30000.12 | 30002.12 | 109.26 | 0.6682 | 1989.75 | 279184 | 29125842.59 | 0 |
| api-sdk-mcp | sqlite | medium | burst | off | ok | 3 / 3 | 6513.53 | 18110.46 | 17484.9 to 19886.46 | 20019.26 | 116.32 | 0.25974 | 1989.75 | 298813 | 33069340.33 | 0 |
| mixed | sqlite | medium | burst | on | ok | 3 / 3 | 2015.65 | 6091.58 | 5463.01 to 7109.09 | 7268.28 | 163.45 | 0.05051 | 885.8 | 30689 | 1213293.98 | 0 |
| session | sqlite | medium | burst | on | ok | 3 / 3 | 804.08 | 1995.02 | 1990.19 to 1995.51 | 2933.45 | 233.41 | 0.29526 | 1840.14 | 65049 | 2905813.26 | 0 |
| issues | sqlite | medium | burst | on | ok | 3 / 3 | 1096.14 | 4499.6 | 4469.64 to 5372 | 5202.54 | 201.13 | 0.04852 | 1840.14 | 99805 | 4254784.89 | 0 |
| comments | sqlite | medium | burst | on | ok | 3 / 3 | 80.94 | 6670.45 | 6563.34 to 8610.23 | 7310.22 | 303.11 | 0.01208 | 1840.14 | 152557 | 5718329.51 | 0 |
| documents-api | sqlite | medium | burst | on | ok | 3 / 3 | 3066.24 | 8954.94 | 8861.41 to 11731.99 | 12596.58 | 143.57 | 0 | 1840.14 | 210970 | 6559121.39 | 0 |
| projects | sqlite | medium | burst | on | ok | 3 / 3 | 1687.99 | 11640.72 | 7577.61 to 12646.25 | 13929.48 | 174.06 | 0.09091 | 1840.14 | 245486 | 8376817.43 | 0 |
| inbox | sqlite | medium | burst | on | ok | 3 / 3 | 40.76 | 7371.51 | 7338.48 to 10306.57 | 10138.58 | 388.2 | 0 | 1840.14 | 278317 | 11205833.67 | 0 |
| realtime | sqlite | medium | burst | on | ok | 3 / 3 | 263.62 | 1321.08 | 1062.62 to 1516.93 | 9000.25 | 493.93 | 0.14788 | 1840.14 | 335819 | 12171345.56 | 0 |
| search | sqlite | medium | burst | on | ok | 3 / 3 | 14881.9 | 15035.41 | 15018.38 to 15068.19 | 15292.35 | 128.76 | 0.48485 | 1840.14 | 385325 | 14391566.17 | 0 |
| integrations | sqlite | medium | burst | on | ok | 3 / 3 | 15187.09 | 24714.84 | 23928.75 to 25087.38 | 24987.89 | 113.71 | 0.00452 | 1874.39 | 408928 | 18731127.93 | 0 |
| api-sdk-mcp | sqlite | medium | burst | on | ok | 3 / 3 | 1155.9 | 10529.55 | 9107.9 to 10570.44 | 13331.63 | 194 | 0 | 1874.39 | 438969 | 20785195.24 | 0 |
| frontend | sqlite | small | 1 | on | ok | 3 / 3 | 249.3 | 487.6 | 482.2 to 607 | 495.1 | not measured | 0 | not measured | not measured | not measured | 0 |
| frontend | sqlite | medium | 1 | on | ok | 3 / 3 | 228.4 | 909 | 488.5 to 1124.8 | 1008 | not measured | 0 | not measured | not measured | not measured | 0 |
| documents | sqlite | small | 1 | off | ok | 3 / 3 | 56.6 | 58.6 | 51.6 to 62.2 | not measured | not measured | not measured | 120.9 | not measured | not measured | 0 |
| documents | sqlite | small | 1 | on | ok | 3 / 3 | 57.8 | 59.4 | 51.4 to 73 | not measured | not measured | not measured | 120.5 | not measured | not measured | 0 |
| documents | sqlite | medium | 1 | off | ok | 3 / 3 | 2831.7 | 3097.7 | 2109.4 to 3680.8 | not measured | not measured | not measured | 849.7 | not measured | not measured | 0 |
| documents | sqlite | medium | 1 | on | ok | 3 / 3 | 7.5 | 11.1 | 10.8 to 20.7 | not measured | not measured | not measured | 456.6 | not measured | not measured | 0 |
| documents | sqlite | large | 1 | off | failed | 0 / 3 | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured | not measured |
| documents | sqlite | large | 1 | on | ok | 3 / 3 | 36.3 | 54.9 | 53.4 to 56 | not measured | not measured | not measured | 2797.9 | not measured | not measured | 0 |
| memory | sqlite | small | 1 | on | ok | 3 / 3 | not measured | not measured | not measured | not measured | not measured | 0 | 189 | not measured | not measured | 0 |
| memory | sqlite | small | 10 | on | ok | 3 / 3 | not measured | not measured | not measured | not measured | not measured | 0 | 229 | not measured | not measured | 0 |
| memory | sqlite | small | 50 | on | ok | 3 / 3 | not measured | not measured | not measured | not measured | not measured | 0 | 254 | not measured | not measured | 0 |
| memory | sqlite | small | 200 | on | ok | 3 / 3 | not measured | not measured | not measured | not measured | not measured | 0 | 292 | not measured | not measured | 0 |
| memory | sqlite | small | burst | on | ok | 3 / 3 | not measured | not measured | not measured | not measured | not measured | 0.21373 | 344 | not measured | not measured | 0 |
| memory | sqlite | medium | 1 | on | ok | 3 / 3 | not measured | not measured | not measured | not measured | not measured | 0 | 615 | not measured | not measured | 0 |
| memory | sqlite | medium | 10 | on | ok | 3 / 3 | not measured | not measured | not measured | not measured | not measured | 0.0219 | 682 | not measured | not measured | 0 |
| memory | sqlite | medium | 50 | on | ok | 3 / 3 | not measured | not measured | not measured | not measured | not measured | 0.21997 | 727 | not measured | not measured | 0 |
| memory | sqlite | medium | 200 | on | ok | 3 / 3 | not measured | not measured | not measured | not measured | not measured | 0.52562 | 742 | not measured | not measured | 0 |
| memory | sqlite | medium | burst | on | ok | 3 / 3 | not measured | not measured | not measured | not measured | not measured | 0.4271 | 693 | not measured | not measured | 0 |

The report preserves the last observed cumulative OTLP export. It can include earlier mixes on the same replicas and background queries. The original collector can overwrite a series shared by both replicas. SQL seconds sum concurrent work and may exceed wall time. Use request timings and driver counters for per-run comparisons. Database-internal CPU, rows examined and lock waits were unavailable.

## Startup and restart

Seconds from replica launch to healthy response per replica. Seed and clone durations are outside these timings.

| database | size | flag | run | cold seconds | restart seconds | status |
| --- | --- | --- | --- | --- | --- | --- |
| mysql | small | off | 1 | 103 / 2 | 102 / 2 | ok |
| mysql | small | on | 1 | 93 / 5 | 102 / 5 | ok |
| mysql | small | off | 2 | 90 / 3 | 95 / 2 | ok |
| mysql | small | on | 2 | 108 / 5 | 102 / 5 | ok |
| mysql | small | off | 3 | 103 / 2 | 103 / 2 | ok |
| mysql | small | on | 3 | 100 / 5 | 104 / 5 | ok |
| mysql | medium | off | 1 | 225 / 3 | 231 / 3 | ok |
| mysql | medium | on | 1 | 240 / 8 | 228 / 9 | ok |
| mysql | medium | off | 2 | 231 / 3 | 231 / 3 | ok |
| mysql | medium | on | 2 | 206 / 8 | 231 / 8 | ok |
| mysql | medium | off | 3 | 202 / 4 | 203 / 3 | ok |
| mysql | medium | on | 3 | 208 / 8 | 222 / 8 | ok |
| postgres | small | off | 1 | 9 / 2 | 5 / 2 | ok |
| postgres | small | on | 1 | 10 / 6 | 9 / 6 | ok |
| postgres | small | off | 2 | 5 / 2 | 5 / 2 | ok |
| postgres | small | on | 2 | 9 / 6 | 10 / 6 | ok |
| postgres | small | off | 3 | 5 / 2 | 5 / 2 | ok |
| postgres | small | on | 3 | 9 / 6 | 9 / 6 | ok |
| postgres | medium | off | 1 | 11 / 3 | 10 / 3 | ok |
| postgres | medium | on | 1 | 16 / 8 | 15 / 8 | ok |
| postgres | medium | off | 2 | 10 / 3 | 10 / 3 | ok |
| postgres | medium | on | 2 | 16 / 8 | 15 / 8 | ok |
| postgres | medium | off | 3 | 10 / 3 | 9 / 3 | ok |
| postgres | medium | on | 3 | 15 / 8 | 15 / 8 | ok |
| sqlite | small | off | 1 | 8 | 3 | ok |
| sqlite | small | on | 1 | 6 | 6 | ok |
| sqlite | small | off | 2 | 4 | 3 | ok |
| sqlite | small | on | 2 | 6 | 6 | ok |
| sqlite | small | off | 3 | 3 | 3 | ok |
| sqlite | small | on | 3 | 6 | 6 | ok |
| sqlite | medium | off | 1 | 9 | 9 | ok |
| sqlite | medium | on | 1 | 14 | 15 | ok |
| sqlite | medium | off | 2 | 9 | 9 | ok |
| sqlite | medium | on | 2 | 20 | 21 | ok |
| sqlite | medium | off | 3 | 14 | 14 | ok |
| sqlite | medium | on | 3 | 18 | 20 | ok |

## Memory stress

| size | concurrency | run | arrival seconds | reads | max in flight | peak RSS MiB | peak heap in use MiB | settled heap MiB | GC pauses ms | writes | write errors | errors | status |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| small | 1 | 1 | 10 | 33 | 1 | 189 | 79 | 43 | 0.326833 | 10 | 0 | 0 | ok |
| small | 1 | 2 | 10 | 33 | 1 | 189 | 78 | 43 | 0.275335 | 10 | 0 | 0 | ok |
| small | 1 | 3 | 10 | 33 | 1 | 194 | 82 | 44 | 0.310627 | 8 | 0 | 0 | ok |
| small | 10 | 1 | 10 | 329 | 10 | 229 | 119 | 55 | 1.305205 | 10 | 0 | 0 | ok |
| small | 10 | 2 | 10 | 329 | 10 | 238 | 117 | 56 | 0.903585 | 8 | 0 | 0 | ok |
| small | 10 | 3 | 10 | 329 | 10 | 227 | 108 | 55 | 1.215162 | 10 | 0 | 0 | ok |
| small | 50 | 1 | 10 | 1626 | 50 | 254 | 128 | 56 | 2.606627 | 8 | 0 | 0 | ok |
| small | 50 | 2 | 10 | 1634 | 50 | 250 | 129 | 57 | 2.802455 | 10 | 0 | 0 | ok |
| small | 50 | 3 | 10 | 1637 | 50 | 255 | 134 | 59 | 2.62512 | 8 | 0 | 0 | ok |
| small | 200 | 1 | 10 | 5063 | 200 | 292 | 151 | 63 | 8.995424 | 10 | 0 | 0 | ok |
| small | 200 | 2 | 10 | 5089 | 200 | 292 | 155 | 63 | 6.055628 | 8 | 0 | 0 | ok |
| small | 200 | 3 | 10 | 3930 | 200 | 405 | 234 | 65 | 4.664335 | 8 | 0 | 165 | ok |
| small | burst | 1 | 10 | 16417 | 200 | 330 | 162 | 65 | 5.978424 | 8 | 0 | 3520 | ok |
| small | burst | 2 | 10 | 16731 | 200 | 348 | 190 | 66 | 5.642087 | 8 | 0 | 3576 | ok |
| small | burst | 3 | 10 | 16560 | 200 | 344 | 165 | 65 | 5.551673 | 8 | 0 | 3535 | ok |
| medium | 1 | 1 | 10 | 25 | 1 | 615 | 442 | 208 | 0.716373 | 8 | 0 | 0 | ok |
| medium | 1 | 2 | 10 | 25 | 1 | 616 | 442 | 202 | 0.742167 | 8 | 0 | 0 | ok |
| medium | 1 | 3 | 10 | 25 | 1 | 598 | 435 | 202 | 0.701212 | 10 | 0 | 0 | ok |
| medium | 10 | 1 | 10 | 274 | 10 | 732 | 545 | 208 | 1.655789 | 10 | 0 | 6 | ok |
| medium | 10 | 2 | 10 | 271 | 10 | 682 | 513 | 214 | 1.835082 | 8 | 0 | 4 | ok |
| medium | 10 | 3 | 10 | 265 | 10 | 676 | 502 | 214 | 1.573335 | 10 | 0 | 7 | ok |
| medium | 50 | 1 | 10 | 641 | 50 | 738 | 494 | 224 | 1.225202 | 8 | 0 | 141 | ok |
| medium | 50 | 2 | 10 | 401 | 50 | 659 | 484 | 219 | 1.086045 | 8 | 0 | 109 | ok |
| medium | 50 | 3 | 10 | 570 | 50 | 727 | 507 | 219 | 1.499997 | 10 | 0 | 117 | ok |
| medium | 200 | 1 | 10 | 3318 | 200 | 742 | 551 | 224 | 1.573881 | 8 | 0 | 1744 | ok |
| medium | 200 | 2 | 10 | 3721 | 200 | 756 | 510 | 224 | 1.784247 | 10 | 0 | 1812 | ok |
| medium | 200 | 3 | 10 | 3195 | 200 | 725 | 510 | 220 | 1.376713 | 8 | 0 | 2031 | ok |
| medium | burst | 1 | 10 | 3587 | 200 | 674 | 455 | 224 | 0.872372 | 8 | 0 | 1532 | ok |
| medium | burst | 2 | 10 | 4157 | 200 | 723 | 499 | 225 | 1.052039 | 8 | 0 | 1761 | ok |
| medium | burst | 3 | 10 | 49635 | 200 | 693 | 456 | 218 | 1.452621 | 8 | 0 | 48829 | ok |

## Server operation results

| scenario | database | size | users | flag | operation | comparison status | reps | count | p50 ms | p95 ms | p99 ms | req/s | errors | HTTP 401 |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| integrations | sqlite | medium | burst | off | workflow.run | ok | 3 | 10 | 30002.07 | 30002.16 | 30002.16 | 5.13 | 10 | 0 |
| mixed | mysql | medium | 10 | off | admin.webhooks | ok | 1 | 1 | 30002.14 | 30002.14 | 30002.14 | 0.5 | 1 | 0 |
| mixed | mysql | medium | 10 | off | loop.settings | ok | 1 | 1 | 30002.14 | 30002.14 | 30002.14 | 0.5 | 1 | 0 |
| integrations | sqlite | medium | 200 | off | workflow.run | ok | 3 | 8 | 30002.07 | 30002.14 | 30002.14 | 4.12 | 8 | 0 |
| integrations | postgres | medium | 200 | off | workflow.run | ok | 3 | 6 | 30000.29 | 30002.13 | 30002.13 | 3.09 | 6 | 0 |
| integrations | sqlite | small | burst | on | workflow.run | ok | 3 | 12 | 30000.32 | 30002.11 | 30002.11 | 6.08 | 12 | 0 |
| realtime | postgres | medium | 200 | off | project.update | ok | 3 | 29 | 30000.18 | 30002.09 | 30002.12 | 14.64 | 18 | 0 |
| documents-api | postgres | medium | burst | off | document.update | ok | 3 | 43 | 21171.74 | 30002.09 | 30002.15 | 21.92 | 43 | 0 |
| realtime | postgres | medium | burst | off | project.update | ok | 3 | 29 | 30000.46 | 30002.09 | 30002.11 | 14.65 | 20 | 0 |
| integrations | postgres | medium | burst | off | workflow.run | ok | 3 | 9 | 30001.08 | 30002.06 | 30002.06 | 4.7 | 9 | 0 |
| realtime | postgres | medium | 50 | off | document.update | ok | 3 | 13 | 7483.59 | 30002.02 | 30002.02 | 6.55 | 13 | 0 |
| realtime | postgres | medium | burst | off | document.update | ok | 3 | 36 | 29124.16 | 30001.94 | 30002.13 | 18.19 | 35 | 0 |
| documents-api | postgres | medium | burst | off | document.create | ok | 3 | 15 | 21197.41 | 30001.86 | 30001.86 | 7.65 | 7 | 0 |
| realtime | postgres | medium | 50 | off | project.update | ok | 3 | 7 | 17343.29 | 30001.81 | 30001.81 | 3.53 | 4 | 0 |
| realtime | postgres | medium | 200 | off | document.update | ok | 3 | 35 | 30000.18 | 30001.76 | 30002.11 | 17.85 | 35 | 0 |
| mixed | postgres | medium | 200 | off | label.create | ok | 1 | 2 | 18954.67 | 30001.36 | 30001.36 | 1.01 | 2 | 0 |
| documents-api | postgres | medium | 200 | off | document.create | ok | 3 | 16 | 18478.4 | 30001.31 | 30001.31 | 8.07 | 7 | 0 |
| integrations | postgres | medium | 50 | off | workflow.run | ok | 3 | 1 | 24891.64 | 30001.16 | 30001.16 | 0.51 | 1 | 0 |
| integrations | sqlite | medium | 50 | off | workflow.run | ok | 3 | 2 | 30001.07 | 30001.14 | 30001.14 | 1.02 | 2 | 0 |
| mixed | sqlite | medium | 200 | off | page.bootstrap | ok | 1 | 2 | 24472.61 | 30001.14 | 30001.14 | 1.01 | 2 | 0 |
| mixed | sqlite | medium | 50 | off | label.create | ok | 1 | 1 | 30001.13 | 30001.13 | 30001.13 | 0.5 | 1 | 0 |
| realtime | sqlite | small | 200 | on | project.update | ok | 3 | 32 | 3488.12 | 30001.09 | 30001.1 | 16.06 | 22 | 0 |
| documents-api | postgres | medium | 200 | off | document.update | ok | 3 | 42 | 16830.08 | 30000.64 | 30000.77 | 21.26 | 42 | 0 |
| mixed | sqlite | medium | 50 | off | document.create | ok | 1 | 1 | 30000.25 | 30000.25 | 30000.25 | 0.5 | 1 | 0 |
| mixed | sqlite | medium | burst | off | loop.settings.update | ok | 1 | 2 | 29770.9 | 29963.58 | 29963.58 | 1.01 | 0 | 0 |
| search | sqlite | medium | burst | off | document.detail | ok | 3 | 18 | 17005.55 | 29927.59 | 29927.59 | 9.09 | 16 | 0 |
| realtime | sqlite | small | burst | on | project.update | ok | 3 | 82 | 140.85 | 29922.03 | 30002.12 | 41.23 | 68 | 0 |
| mixed | postgres | medium | 200 | off | document.update | ok | 2 | 4 | 24859.9 | 29888.95 | 29888.95 | 2.04 | 4 | 0 |
| documents-api | postgres | medium | 50 | off | document.delete | ok | 1 | 1 | 29792.36 | 29792.36 | 29792.36 | 0.51 | 1 | 0 |
| mixed | sqlite | medium | burst | off | document.create | ok | 1 | 1 | 29735.15 | 29735.15 | 29735.15 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | burst | off | view.delete | ok | 1 | 1 | 29423.65 | 29423.65 | 29423.65 | 0.5 | 0 | 0 |
| documents-api | postgres | small | burst | off | document.update | ok | 3 | 41 | 15230.31 | 28852.7 | 30001.27 | 20.66 | 38 | 0 |
| projects | postgres | medium | burst | off | project.update | ok | 3 | 23 | 20709.37 | 28552.97 | 28552.97 | 11.64 | 9 | 0 |
| search | sqlite | medium | burst | off | search | ok | 3 | 138 | 19422.49 | 28205.63 | 29708.74 | 69.68 | 116 | 0 |
| mixed | sqlite | medium | 200 | off | document.update | ok | 3 | 3 | 28125.33 | 28160.5 | 28160.5 | 1.51 | 3 | 0 |
| mixed | sqlite | medium | 200 | off | apikey.create | ok | 2 | 1 | 28080.93 | 28080.93 | 28080.93 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | 200 | off | loop.settings.update | ok | 1 | 1 | 28080.18 | 28080.18 | 28080.18 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | 200 | off | issue.delete.create | ok | 3 | 2 | 19469.35 | 27901.82 | 27901.82 | 1.01 | 0 | 0 |
| mixed | sqlite | medium | 200 | off | issue.create | ok | 3 | 3 | 27790.05 | 27896.14 | 27896.14 | 1.51 | 0 | 0 |
| mixed | sqlite | medium | 200 | off | document.create | ok | 3 | 1 | 27873.61 | 27873.61 | 27873.61 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | 200 | off | issue.update | ok | 3 | 18 | 10734.39 | 27870.55 | 28039.77 | 9.08 | 6 | 0 |
| mixed | sqlite | medium | 200 | off | issue.comment | ok | 3 | 6 | 11856.47 | 27715.51 | 27715.51 | 3.02 | 0 | 0 |
| mixed | sqlite | medium | 200 | off | project.update | ok | 3 | 3 | 27596.75 | 27596.75 | 27596.75 | 1.51 | 0 | 0 |
| search | postgres | medium | burst | off | search | ok | 3 | 139 | 18284.32 | 27365.68 | 27520.17 | 70.41 | 125 | 0 |
| search | sqlite | medium | 200 | off | search | ok | 3 | 137 | 18125.68 | 27173.99 | 29386.73 | 68.84 | 109 | 0 |
| mixed | postgres | medium | burst | off | document.update | ok | 2 | 3 | 21906.14 | 26994.31 | 26994.31 | 1.54 | 3 | 0 |
| mixed | postgres | medium | burst | off | label.create | ok | 2 | 1 | 11978.06 | 26972.39 | 26972.39 | 0.51 | 0 | 0 |
| mixed | postgres | medium | burst | off | view.create | ok | 1 | 1 | 26943.2 | 26943.2 | 26943.2 | 0.52 | 0 | 0 |
| documents-api | postgres | small | burst | off | document.create | ok | 3 | 13 | 15813.8 | 26900.03 | 26900.03 | 6.55 | 1 | 0 |
| integrations | sqlite | medium | 200 | on | workflow.run | ok | 3 | 8 | 18405.67 | 25912.08 | 25912.08 | 4.02 | 0 | 0 |
| search | sqlite | medium | 200 | off | sync.changes | ok | 3 | 11 | 19990.55 | 25470.1 | 25470.1 | 5.53 | 4 | 0 |
| mixed | postgres | medium | 200 | off | document.create | ok | 2 | 1 | 25440.81 | 25440.81 | 25440.81 | 0.51 | 0 | 0 |
| mixed | sqlite | medium | 200 | off | sync.changes | ok | 3 | 13 | 10269.15 | 25381.09 | 25381.09 | 6.55 | 6 | 0 |
| integrations | sqlite | medium | burst | on | workflow.run | ok | 3 | 8 | 16120.06 | 25217.25 | 25217.25 | 4.02 | 0 | 0 |
| integrations | sqlite | medium | burst | on | workflow.runs | ok | 3 | 58 | 24581.54 | 24980.08 | 24999.33 | 29.18 | 0 | 0 |
| search | sqlite | medium | burst | off | issue.list | ok | 3 | 22 | 12687.27 | 24953.58 | 25080.42 | 11.11 | 0 | 0 |
| mixed | postgres | medium | burst | off | page.bootstrap | ok | 2 | 3 | 4721.75 | 24941.38 | 24941.38 | 1.54 | 1 | 0 |
| search | postgres | medium | burst | on | search | ok | 3 | 138 | 18118.57 | 24661.94 | 25228.9 | 70.68 | 54 | 0 |
| documents-api | postgres | small | 200 | off | document.create | ok | 3 | 18 | 14394.08 | 24475.81 | 24475.81 | 9.04 | 0 | 0 |
| documents-api | postgres | small | 200 | off | document.update | ok | 3 | 46 | 11709.95 | 24251.25 | 26666.48 | 23.11 | 43 | 0 |
| integrations | postgres | medium | 50 | off | admin.webhooks | ok | 3 | 14 | 15029.04 | 24227.16 | 24227.16 | 7.09 | 10 | 0 |
| search | postgres | medium | 200 | on | search | ok | 3 | 139 | 16267.95 | 23720.05 | 26538.75 | 70 | 48 | 0 |
| integrations | sqlite | medium | 50 | on | workflow.runs | ok | 3 | 14 | 20998.04 | 23699.32 | 23699.32 | 7.02 | 0 | 0 |
| integrations | sqlite | medium | 50 | on | admin.webhooks | ok | 3 | 15 | 19061.36 | 23388.15 | 23388.15 | 7.52 | 0 | 0 |
| documents-api | postgres | medium | 50 | off | document.update | ok | 3 | 11 | 4216.76 | 23350.68 | 23350.68 | 5.56 | 11 | 0 |
| integrations | sqlite | medium | 200 | on | workflow.runs | ok | 3 | 55 | 22582.03 | 23307.79 | 23382.58 | 27.86 | 0 | 0 |
| search | postgres | medium | burst | off | issue.list | ok | 3 | 24 | 12639.83 | 22797.45 | 23123.01 | 12.17 | 0 | 0 |
| search | postgres | medium | burst | off | document.detail | ok | 3 | 22 | 17530.62 | 22702.3 | 25031.23 | 11.16 | 18 | 0 |
| search | sqlite | medium | burst | off | sync.changes | ok | 3 | 11 | 7962.54 | 22555.35 | 22555.35 | 5.55 | 4 | 0 |
| search | sqlite | small | 200 | off | search | ok | 3 | 145 | 17598.69 | 22273.09 | 22580.65 | 72.76 | 91 | 0 |
| projects | postgres | small | burst | off | project.update | ok | 3 | 25 | 17887.66 | 22244.33 | 22404.55 | 12.76 | 0 | 0 |
| search | postgres | medium | burst | off | sync.changes | ok | 3 | 12 | 5198.63 | 21904.89 | 21904.89 | 6.08 | 2 | 0 |
| issues | sqlite | medium | 200 | off | page.bootstrap | ok | 3 | 8 | 20316.6 | 21745.22 | 21745.22 | 4.05 | 0 | 0 |
| mixed | postgres | medium | 200 | off | admin.webhooks | ok | 3 | 3 | 15529.27 | 21673.95 | 21673.95 | 1.52 | 2 | 0 |
| realtime | postgres | small | burst | off | project.update | ok | 3 | 21 | 16516.1 | 21602.61 | 21602.61 | 10.62 | 0 | 0 |
| issues | sqlite | medium | 200 | off | issue.delete.create | ok | 3 | 5 | 21029.2 | 21544.68 | 21544.68 | 2.53 | 0 | 0 |
| search | sqlite | medium | 200 | off | issue.list | ok | 3 | 22 | 9626.17 | 21321.85 | 23775.52 | 11.07 | 0 | 0 |
| projects | sqlite | medium | 200 | off | project.update | ok | 3 | 19 | 20795.68 | 21269.01 | 21269.01 | 9.61 | 0 | 0 |
| issues | sqlite | medium | 200 | off | issue.update | ok | 3 | 25 | 16688.17 | 21231.47 | 21426.32 | 12.65 | 10 | 0 |
| realtime | postgres | small | 200 | off | document.update | ok | 3 | 27 | 14681.98 | 21221.52 | 21417.46 | 13.58 | 23 | 0 |
| search | sqlite | medium | 200 | off | document.detail | ok | 3 | 19 | 16974.66 | 21211.93 | 24970.58 | 9.59 | 19 | 0 |
| realtime | postgres | small | burst | off | document.update | ok | 3 | 31 | 16073.56 | 21180.57 | 21510.34 | 15.76 | 27 | 0 |
| search | postgres | medium | burst | on | sync.changes | ok | 3 | 13 | 10328.26 | 21104.82 | 21104.82 | 6.56 | 1 | 0 |
| issues | sqlite | medium | 200 | off | issue.comment | ok | 3 | 11 | 14777.1 | 21092.75 | 21092.75 | 5.56 | 4 | 0 |
| issues | sqlite | medium | 200 | off | issue.create | ok | 3 | 7 | 20503.74 | 21067.18 | 21067.18 | 3.54 | 0 | 0 |
| realtime | postgres | small | 200 | off | project.update | ok | 3 | 21 | 13532.07 | 21020.73 | 21381.52 | 10.56 | 0 | 0 |
| search | sqlite | small | 200 | off | document.detail | ok | 3 | 20 | 17155.02 | 21010.44 | 22006.75 | 10.03 | 18 | 0 |
| integrations | sqlite | small | 200 | on | workflow.run | ok | 3 | 10 | 10762.48 | 20948.12 | 20948.12 | 5.02 | 0 | 0 |
| documents-api | sqlite | medium | 200 | off | document.create | ok | 3 | 11 | 19466.92 | 20620.01 | 20620.01 | 5.53 | 0 | 0 |
| documents-api | sqlite | medium | 200 | off | document.update | ok | 3 | 43 | 19369.25 | 20392.83 | 20716.13 | 21.6 | 42 | 0 |
| mixed | postgres | small | 200 | off | view.create | ok | 2 | 1 | 20301.83 | 20301.83 | 20301.83 | 0.5 | 0 | 0 |
| search | sqlite | small | 200 | off | sync.changes | ok | 3 | 10 | 3382.96 | 20130.87 | 20130.87 | 5.02 | 2 | 0 |
| projects | postgres | medium | 200 | off | project.update | ok | 3 | 14 | 16936.69 | 20115.52 | 20115.52 | 7.06 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | burst | off | document.detail | ok | 3 | 28 | 16053.38 | 20019.26 | 20061.49 | 14.39 | 28 | 0 |
| mixed | postgres | small | burst | off | label.create | ok | 1 | 3 | 17984.09 | 19983.69 | 19983.69 | 1.51 | 1 | 0 |
| mixed | sqlite | medium | 200 | off | search | ok | 3 | 16 | 12719.82 | 19880.05 | 19880.05 | 8.05 | 4 | 0 |
| search | postgres | small | burst | off | search | ok | 3 | 148 | 17207.67 | 19863.3 | 25045.36 | 74.39 | 72 | 0 |
| integrations | sqlite | medium | burst | on | admin.webhooks | ok | 3 | 64 | 19099.64 | 19818.86 | 23508.17 | 32.21 | 0 | 0 |
| search | postgres | medium | burst | on | document.detail | ok | 3 | 19 | 9318.74 | 19770.18 | 20218.93 | 9.9 | 0 | 0 |
| mixed | sqlite | medium | 200 | off | project.list | ok | 3 | 7 | 15288.18 | 19655.03 | 19655.03 | 3.53 | 2 | 0 |
| api-sdk-mcp | sqlite | medium | burst | off | search | ok | 3 | 31 | 15384.27 | 19562.77 | 19919.64 | 15.93 | 10 | 0 |
| search | sqlite | small | 200 | off | issue.list | ok | 3 | 26 | 9174.78 | 19515.75 | 21195.76 | 13.04 | 0 | 0 |
| mixed | sqlite | medium | 200 | off | admin.webhooks | ok | 2 | 1 | 15285.01 | 19453.95 | 19453.95 | 0.5 | 1 | 0 |
| integrations | postgres | medium | 10 | off | workflow.run | ok | 3 | 1 | 11420.34 | 19429.34 | 19429.34 | 0.5 | 1 | 0 |
| integrations | sqlite | medium | 200 | off | admin.webhooks | ok | 3 | 50 | 15641.75 | 19424.18 | 19629.12 | 25.62 | 50 | 0 |
| integrations | sqlite | medium | 200 | on | admin.webhooks | ok | 3 | 57 | 15170.11 | 19334.11 | 20024.16 | 28.88 | 0 | 0 |
| search | sqlite | medium | 200 | off | notifications | ok | 3 | 8 | 3356.19 | 19295.4 | 19295.4 | 4.04 | 0 | 0 |
| integrations | postgres | medium | burst | on | workflow.runs | ok | 3 | 62 | 18375.49 | 19293.55 | 19351.25 | 31.53 | 0 | 0 |
| search | postgres | medium | 200 | off | search | ok | 3 | 142 | 16420.51 | 19174.99 | 21361.2 | 71.7 | 96 | 0 |
| integrations | sqlite | medium | burst | on | search | ok | 3 | 14 | 10213.52 | 19116.51 | 19116.51 | 7.04 | 1 | 0 |
| search | sqlite | medium | 50 | off | document.detail | ok | 3 | 6 | 15634.49 | 19030.13 | 19030.13 | 3.01 | 3 | 0 |
| mixed | sqlite | medium | burst | off | project.update | ok | 3 | 1 | 18985.17 | 18985.17 | 18985.17 | 0.5 | 0 | 0 |
| integrations | postgres | small | burst | off | workflow.run | ok | 3 | 12 | 11547.83 | 18837.54 | 18837.54 | 6.09 | 0 | 0 |
| search | postgres | small | burst | off | document.detail | ok | 3 | 21 | 17389.5 | 18820.97 | 19023.47 | 10.56 | 8 | 0 |
| integrations | postgres | medium | 50 | on | workflow.runs | ok | 3 | 22 | 16577.44 | 18817.19 | 18824.41 | 11.03 | 0 | 0 |
| search | sqlite | medium | 50 | off | search | ok | 3 | 37 | 9819.3 | 18805.35 | 20296.23 | 18.55 | 3 | 0 |
| integrations | postgres | medium | 50 | on | admin.webhooks | ok | 3 | 18 | 15121.97 | 18792.87 | 18792.87 | 9.11 | 0 | 0 |
| mixed | postgres | medium | 200 | off | page.bootstrap | ok | 2 | 1 | 18713.08 | 18713.08 | 18713.08 | 0.51 | 0 | 0 |
| issues | sqlite | medium | 200 | off | search | ok | 3 | 17 | 9517.91 | 18651.08 | 18651.08 | 8.59 | 2 | 0 |
| integrations | postgres | medium | 200 | on | workflow.runs | ok | 3 | 65 | 17910.86 | 18523.68 | 18584.36 | 32.88 | 0 | 0 |
| integrations | sqlite | medium | 50 | off | admin.webhooks | ok | 3 | 16 | 15533.88 | 18522.02 | 18522.02 | 8.02 | 13 | 0 |
| integrations | sqlite | medium | 50 | off | workflow.runs | ok | 3 | 15 | 18239.14 | 18504.41 | 18504.41 | 7.58 | 15 | 0 |
| mixed | postgres | small | 200 | off | project.update | ok | 3 | 2 | 12449.26 | 18431.38 | 18431.38 | 1.01 | 0 | 0 |
| documents-api | sqlite | medium | burst | off | document.update | ok | 3 | 45 | 17838.46 | 18414.69 | 18625.85 | 22.66 | 44 | 0 |
| mixed | postgres | medium | burst | on | search | ok | 3 | 14 | 9333.65 | 18390.54 | 18390.54 | 7.06 | 1 | 0 |
| integrations | sqlite | medium | 50 | off | project.list | ok | 3 | 6 | 15135.88 | 18383.47 | 18383.47 | 3.01 | 6 | 0 |
| integrations | sqlite | medium | 200 | off | search | ok | 3 | 13 | 9675.66 | 18368.39 | 18368.39 | 6.66 | 1 | 0 |
| integrations | sqlite | medium | 10 | on | admin.webhooks | ok | 3 | 3 | 8939.78 | 18353.86 | 18353.86 | 1.51 | 0 | 0 |
| documents-api | sqlite | medium | burst | off | document.create | ok | 3 | 18 | 17814.95 | 18279.45 | 18279.45 | 9.06 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | burst | off | project.list | ok | 3 | 23 | 15916.13 | 18246.76 | 18484.2 | 11.58 | 23 | 0 |
| integrations | sqlite | medium | 200 | on | search | ok | 3 | 14 | 11856.32 | 18179.05 | 18179.05 | 7.03 | 2 | 0 |
| mixed | postgres | medium | 200 | off | project.list | ok | 3 | 5 | 16074.29 | 18173.43 | 18173.43 | 2.53 | 5 | 0 |
| mixed | sqlite | medium | 50 | off | view.create | ok | 1 | 1 | 18100.36 | 18100.36 | 18100.36 | 0.5 | 0 | 0 |
| mixed | postgres | medium | 200 | off | workflow.runs | ok | 3 | 2 | 15317.72 | 18060.88 | 18060.88 | 1.02 | 2 | 0 |
| api-sdk-mcp | sqlite | medium | 200 | off | project.list | ok | 3 | 24 | 16395.96 | 17984.52 | 18214.84 | 12.07 | 24 | 0 |
| mixed | postgres | medium | 200 | off | project.update | ok | 2 | 2 | 17342.84 | 17835.78 | 17835.78 | 1.02 | 2 | 0 |
| search | sqlite | medium | burst | off | notifications | ok | 3 | 6 | 5633.96 | 17834.84 | 17834.84 | 3.02 | 0 | 0 |
| mixed | sqlite | medium | burst | off | view.create | ok | 2 | 1 | 888.99 | 17822.87 | 17822.87 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | burst | off | page.bootstrap | ok | 3 | 1 | 17666.6 | 17822.09 | 17822.09 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | 200 | off | apikey.issue.list | ok | 3 | 8 | 2815.48 | 17793.03 | 17793.03 | 4.03 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | burst | off | sync.changes | ok | 3 | 13 | 6400.14 | 17776.81 | 17776.81 | 6.68 | 0 | 0 |
| mixed | sqlite | medium | burst | off | document.update | ok | 3 | 1 | 17762.99 | 17762.99 | 17762.99 | 0.5 | 1 | 0 |
| documents-api | sqlite | medium | 200 | off | search | ok | 3 | 25 | 9045.44 | 17749.35 | 18418.49 | 12.56 | 2 | 0 |
| mixed | sqlite | medium | burst | off | document.detail | ok | 3 | 8 | 15100.42 | 17745.19 | 17745.19 | 4.02 | 8 | 0 |
| search | postgres | medium | burst | on | notifications | ok | 3 | 13 | 4725.91 | 17727.11 | 17727.11 | 6.56 | 0 | 0 |
| mixed | sqlite | medium | burst | off | label.create | ok | 2 | 2 | 17402.83 | 17712.76 | 17712.76 | 1.01 | 0 | 0 |
| mixed | sqlite | medium | burst | off | team.settings | ok | 3 | 4 | 16011.35 | 17703.69 | 17703.69 | 2.01 | 3 | 0 |
| integrations | sqlite | medium | burst | off | workflow.runs | ok | 3 | 57 | 16014.05 | 17697.8 | 18564.66 | 28.7 | 55 | 0 |
| search | postgres | medium | 200 | off | document.detail | ok | 3 | 21 | 16561.28 | 17681.66 | 17810.98 | 10.57 | 13 | 0 |
| mixed | postgres | small | 200 | off | label.create | ok | 2 | 2 | 13741.01 | 17670.52 | 17670.52 | 1.01 | 0 | 0 |
| mixed | sqlite | medium | burst | off | admin.api-keys | ok | 3 | 4 | 16729.45 | 17651.09 | 17651.09 | 2.01 | 4 | 0 |
| api-sdk-mcp | sqlite | medium | 200 | off | search | ok | 3 | 22 | 11590.29 | 17650.83 | 20259.38 | 11.18 | 2 | 0 |
| mixed | sqlite | medium | 200 | off | team.settings | ok | 3 | 3 | 15109.82 | 17648.89 | 17648.89 | 1.51 | 3 | 0 |
| mixed | sqlite | medium | 200 | off | document.detail | ok | 3 | 4 | 15233.56 | 17606.81 | 17606.81 | 2.02 | 3 | 0 |
| search | postgres | medium | burst | on | issue.list | ok | 3 | 22 | 8588.52 | 17588.92 | 17595.18 | 11.46 | 0 | 0 |
| mixed | sqlite | medium | burst | off | project.list | ok | 3 | 6 | 16933.97 | 17586.92 | 17586.92 | 3.02 | 6 | 0 |
| mixed | postgres | small | 200 | off | search | ok | 3 | 15 | 15071.71 | 17531.97 | 17531.97 | 7.65 | 15 | 0 |
| mixed | sqlite | medium | burst | off | search | ok | 3 | 14 | 6813.44 | 17472.41 | 17472.41 | 7.04 | 2 | 0 |
| inbox | sqlite | medium | 200 | off | search | ok | 3 | 18 | 5453.05 | 17467.06 | 17467.06 | 9.06 | 1 | 0 |
| api-sdk-mcp | sqlite | medium | 200 | off | document.detail | ok | 3 | 16 | 16423.32 | 17455.97 | 20846.15 | 8.13 | 16 | 0 |
| mixed | postgres | medium | 200 | off | search | ok | 3 | 15 | 9137.38 | 17435.12 | 17435.12 | 7.6 | 1 | 0 |
| documents-api | sqlite | small | burst | on | document.update | ok | 3 | 51 | 1603.98 | 17407.99 | 17813.92 | 25.65 | 40 | 0 |
| search | postgres | medium | 200 | on | sync.changes | ok | 3 | 10 | 10458.08 | 17379.07 | 17379.07 | 5.04 | 1 | 0 |
| integrations | sqlite | medium | burst | off | admin.webhooks | ok | 3 | 54 | 16106.09 | 17369.55 | 18815.46 | 27.47 | 54 | 0 |
| integrations | sqlite | medium | burst | off | project.list | ok | 3 | 25 | 15971.44 | 17346.03 | 17470.99 | 12.72 | 25 | 0 |
| mixed | postgres | medium | 200 | off | admin.api-keys | ok | 2 | 1 | 16392.02 | 17342.01 | 17342.01 | 0.51 | 0 | 0 |
| search | postgres | medium | 200 | off | sync.changes | ok | 3 | 12 | 3375.31 | 17316 | 17316 | 6.17 | 0 | 0 |
| mixed | postgres | medium | 200 | off | team.settings | ok | 3 | 5 | 15771.4 | 17294.4 | 17294.4 | 2.53 | 4 | 0 |
| integrations | sqlite | medium | 200 | off | project.list | ok | 3 | 22 | 15727.7 | 17270.09 | 17668.02 | 11.27 | 22 | 0 |
| mixed | postgres | medium | 200 | off | document.detail | ok | 3 | 10 | 15651.12 | 17255.79 | 17255.79 | 5.11 | 7 | 0 |
| search | postgres | medium | 200 | on | notifications | ok | 3 | 12 | 5925.11 | 17234.95 | 17234.95 | 6.17 | 0 | 0 |
| documents-api | sqlite | medium | 200 | off | document.detail | ok | 3 | 84 | 16246.92 | 17222.18 | 18101.87 | 42.21 | 80 | 0 |
| search | sqlite | small | 200 | off | notifications | ok | 3 | 11 | 6179.47 | 17186.86 | 17186.86 | 5.52 | 0 | 0 |
| integrations | postgres | medium | burst | on | admin.webhooks | ok | 3 | 67 | 15653.71 | 17106.3 | 19119.69 | 34.07 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 200 | off | sync.changes | ok | 3 | 13 | 9952.11 | 17042.97 | 17042.97 | 6.54 | 1 | 0 |
| api-sdk-mcp | postgres | medium | burst | off | search | ok | 3 | 33 | 16137.51 | 17033.07 | 17611.19 | 16.67 | 26 | 0 |
| mixed | postgres | medium | burst | off | admin.oauth-apps | ok | 3 | 2 | 16067.14 | 17011.61 | 17011.61 | 1.03 | 1 | 0 |
| search | postgres | small | burst | off | issue.list | ok | 3 | 16 | 7545.37 | 16948.23 | 16948.23 | 8.05 | 0 | 0 |
| session | postgres | small | 200 | off | page.bootstrap | ok | 3 | 145 | 10236.91 | 16905.86 | 17528.98 | 73.02 | 0 | 0 |
| search | postgres | medium | 200 | off | issue.list | ok | 3 | 18 | 5200.42 | 16893.13 | 16893.13 | 9.25 | 0 | 0 |
| search | postgres | medium | 200 | on | document.detail | ok | 3 | 23 | 5645.42 | 16874.73 | 18299.79 | 11.58 | 0 | 0 |
| mixed | postgres | small | 200 | off | document.update | ok | 3 | 5 | 8797.21 | 16856.44 | 16856.44 | 2.54 | 3 | 0 |
| integrations | sqlite | medium | 200 | off | workflow.runs | ok | 3 | 50 | 15685.26 | 16833.29 | 17251.02 | 26.57 | 50 | 0 |
| projects | sqlite | medium | 200 | off | project.list | ok | 3 | 76 | 15682.11 | 16830.78 | 17273.54 | 38.2 | 49 | 0 |
| search | sqlite | small | burst | off | document.detail | ok | 3 | 23 | 16381.69 | 16803.21 | 16803.21 | 11.56 | 3 | 0 |
| integrations | sqlite | medium | 50 | off | search | ok | 3 | 3 | 4656.59 | 16744.13 | 16744.13 | 1.53 | 0 | 0 |
| projects | postgres | medium | 200 | off | project.list | ok | 3 | 54 | 13884.74 | 16742.12 | 16828.14 | 27.26 | 23 | 0 |
| documents-api | sqlite | medium | 200 | off | sync.changes | ok | 3 | 23 | 6607.72 | 16712.52 | 16712.52 | 11.56 | 1 | 0 |
| projects | postgres | medium | burst | off | project.list | ok | 3 | 66 | 13813.9 | 16702.56 | 17120.51 | 33.4 | 30 | 0 |
| issues | sqlite | medium | 1 | off | search | ok | 1 | 1 | 16696.69 | 16696.69 | 16696.69 | 0.5 | 1 | 0 |
| documents-api | sqlite | small | 200 | on | document.update | ok | 3 | 64 | 847.32 | 16686.52 | 19242.81 | 32.14 | 56 | 0 |
| integrations | sqlite | medium | burst | off | search | ok | 3 | 16 | 7472.95 | 16604.01 | 17401.06 | 8.14 | 2 | 0 |
| documents-api | postgres | small | 200 | off | document.detail | ok | 3 | 105 | 12501.19 | 16507.88 | 16667.07 | 52.75 | 29 | 0 |
| mixed | postgres | medium | 200 | off | issue.comment | ok | 3 | 7 | 3775.43 | 16479.32 | 16479.32 | 3.55 | 2 | 0 |
| search | postgres | small | 200 | off | search | ok | 3 | 137 | 14036.02 | 16474.28 | 19162.37 | 69.46 | 12 | 0 |
| session | sqlite | small | burst | off | page.bootstrap | ok | 3 | 122 | 9095.42 | 16457.04 | 17147.04 | 61.33 | 0 | 0 |
| search | postgres | medium | 200 | on | issue.list | ok | 3 | 26 | 5646.54 | 16454.6 | 16454.6 | 13.09 | 0 | 0 |
| mixed | postgres | medium | 200 | off | issue.update | ok | 3 | 20 | 5850.45 | 16424.82 | 16454.79 | 10.13 | 3 | 0 |
| integrations | postgres | medium | 200 | on | admin.webhooks | ok | 3 | 66 | 15184.19 | 16374.77 | 18414.91 | 33.3 | 0 | 0 |
| mixed | postgres | medium | burst | off | account.settings | ok | 3 | 4 | 6409.67 | 16363.4 | 16363.4 | 2.07 | 2 | 0 |
| documents-api | postgres | medium | burst | on | search | ok | 3 | 35 | 7014.58 | 16358.56 | 16798.17 | 18.1 | 2 | 0 |
| documents-api | sqlite | medium | burst | off | document.detail | ok | 3 | 85 | 15165.96 | 16240.84 | 17522.62 | 42.77 | 79 | 0 |
| documents-api | postgres | small | burst | off | document.detail | ok | 3 | 123 | 15012.13 | 16232.18 | 17946.22 | 61.98 | 70 | 0 |
| mixed | postgres | medium | burst | off | project.list | ok | 3 | 5 | 7979.35 | 16192.55 | 16192.55 | 2.57 | 1 | 0 |
| mixed | postgres | medium | burst | off | search | ok | 3 | 11 | 7784.33 | 16192.41 | 16192.41 | 5.65 | 2 | 0 |
| search | sqlite | medium | 200 | on | issue.list | ok | 3 | 25 | 12858.73 | 16184.98 | 17508.74 | 12.57 | 0 | 0 |
| mixed | postgres | medium | 200 | off | issue.create | ok | 3 | 1 | 16170.34 | 16170.34 | 16170.34 | 0.51 | 0 | 0 |
| mixed | postgres | medium | burst | off | document.detail | ok | 3 | 5 | 10687.59 | 16151.93 | 16151.93 | 2.57 | 4 | 0 |
| inbox | sqlite | medium | burst | off | search | ok | 3 | 18 | 7132.82 | 16148.98 | 16531.71 | 9.06 | 4 | 0 |
| inbox | postgres | medium | burst | off | search | ok | 3 | 20 | 9882.85 | 16126.03 | 16126.03 | 10.18 | 4 | 0 |
| mixed | sqlite | medium | burst | off | account.settings | ok | 3 | 3 | 15701.15 | 16111.37 | 16111.37 | 1.51 | 2 | 0 |
| projects | sqlite | medium | burst | off | project.update | ok | 3 | 18 | 15789.62 | 16074.65 | 16074.65 | 9.06 | 0 | 0 |
| integrations | sqlite | medium | burst | on | issue.list | ok | 3 | 33 | 7178.88 | 16073 | 17018.2 | 16.6 | 0 | 0 |
| projects | sqlite | medium | 200 | off | search | ok | 3 | 16 | 6439.07 | 16055.71 | 16055.71 | 8.04 | 1 | 0 |
| mixed | sqlite | medium | burst | off | issue.delete.create | ok | 2 | 1 | 15417.24 | 16053.7 | 16053.7 | 0.5 | 0 | 0 |
| mixed | postgres | small | 200 | off | admin.api-keys | ok | 3 | 3 | 8429.98 | 16053.16 | 16053.16 | 1.51 | 1 | 0 |
| integrations | postgres | medium | 10 | off | admin.webhooks | ok | 3 | 4 | 11268.11 | 16044.32 | 16044.32 | 2.02 | 1 | 0 |
| search | sqlite | small | burst | off | search | ok | 3 | 142 | 13286.76 | 16040.97 | 16457.22 | 71.35 | 0 | 0 |
| session | sqlite | medium | 200 | off | page.bootstrap | ok | 3 | 80 | 14197.76 | 15916.24 | 16399.11 | 40.22 | 0 | 0 |
| projects | sqlite | medium | burst | off | project.list | ok | 3 | 85 | 15297.08 | 15902.6 | 15992.26 | 42.77 | 29 | 0 |
| mixed | postgres | medium | 200 | off | admin.oauth-apps | ok | 3 | 2 | 15267.41 | 15887.33 | 15887.33 | 1.01 | 1 | 0 |
| mixed | postgres | medium | 200 | off | account.settings | ok | 3 | 3 | 15164.19 | 15884.86 | 15884.86 | 1.52 | 2 | 0 |
| issues | postgres | medium | 200 | off | search | ok | 3 | 15 | 8693.54 | 15859.21 | 15859.21 | 7.55 | 3 | 0 |
| session | sqlite | small | 200 | off | page.bootstrap | ok | 3 | 133 | 8984.42 | 15837.35 | 16318.21 | 66.8 | 0 | 0 |
| issues | postgres | medium | burst | off | search | ok | 3 | 14 | 5247.58 | 15741.6 | 15741.6 | 7.14 | 1 | 0 |
| mixed | postgres | small | 200 | off | account.settings | ok | 3 | 6 | 13641.74 | 15731.16 | 15731.16 | 3.04 | 4 | 0 |
| mixed | postgres | medium | 200 | off | loop.settings | ok | 3 | 1 | 15687.27 | 15721.14 | 15721.14 | 0.52 | 1 | 0 |
| projects | sqlite | medium | 50 | off | search | ok | 3 | 7 | 1116.25 | 15688.98 | 15688.98 | 3.51 | 1 | 0 |
| projects | sqlite | medium | 50 | off | project.list | ok | 3 | 23 | 15350.4 | 15686.32 | 15728.15 | 11.53 | 11 | 0 |
| documents-api | postgres | medium | burst | off | document.detail | ok | 3 | 103 | 15027.02 | 15663.79 | 15829.32 | 52.08 | 69 | 0 |
| mixed | postgres | small | 200 | off | project.list | ok | 3 | 11 | 9782.05 | 15654.3 | 15654.3 | 5.53 | 5 | 0 |
| mixed | sqlite | medium | burst | off | admin.oauth-apps | ok | 1 | 3 | 15301.95 | 15653.1 | 15653.1 | 1.51 | 3 | 0 |
| integrations | postgres | medium | 200 | off | admin.webhooks | ok | 3 | 53 | 15097.51 | 15591.31 | 16035.04 | 27.78 | 53 | 0 |
| integrations | postgres | medium | 200 | off | project.list | ok | 3 | 32 | 15093.13 | 15581.66 | 15924.3 | 16.78 | 32 | 0 |
| integrations | postgres | medium | 10 | on | admin.webhooks | ok | 3 | 5 | 9300.92 | 15575.34 | 15575.34 | 2.51 | 0 | 0 |
| mixed | postgres | small | burst | off | document.update | ok | 3 | 2 | 12989.38 | 15561.9 | 15561.9 | 1.01 | 2 | 0 |
| search | postgres | small | burst | off | sync.changes | ok | 3 | 10 | 8736.85 | 15527.22 | 15527.22 | 5.06 | 2 | 0 |
| mixed | sqlite | medium | burst | off | admin.webhooks | ok | 3 | 1 | 15175.33 | 15517 | 15517 | 0.5 | 1 | 0 |
| mixed | postgres | small | 200 | off | team.settings | ok | 3 | 5 | 11854.84 | 15509.7 | 15509.7 | 2.55 | 1 | 0 |
| integrations | postgres | medium | 200 | off | workflow.runs | ok | 3 | 64 | 15073.28 | 15476.7 | 15850.58 | 32.25 | 63 | 0 |
| mixed | sqlite | medium | burst | off | loop.settings | ok | 2 | 3 | 15072.39 | 15469.84 | 15469.84 | 1.51 | 3 | 0 |
| mixed | postgres | small | burst | off | search | ok | 3 | 27 | 15083.02 | 15467.53 | 15467.53 | 13.61 | 17 | 0 |
| search | postgres | medium | 50 | off | search | ok | 3 | 42 | 15065.38 | 15452.61 | 16528.96 | 21.42 | 32 | 0 |
| inbox | sqlite | medium | burst | off | sync.changes | ok | 3 | 68 | 7012.96 | 15407.39 | 15855.21 | 34.22 | 0 | 0 |
| mixed | sqlite | medium | burst | off | issue.update | ok | 3 | 19 | 10461.36 | 15395.49 | 16164.54 | 9.56 | 5 | 0 |
| session | sqlite | medium | burst | off | page.bootstrap | ok | 3 | 93 | 12657.7 | 15376.6 | 15752.45 | 46.77 | 0 | 0 |
| documents-api | sqlite | medium | burst | off | search | ok | 3 | 26 | 6420.73 | 15371.28 | 15371.28 | 13.08 | 1 | 0 |
| projects | postgres | small | burst | off | project.list | ok | 3 | 119 | 15021.8 | 15367.3 | 16236.86 | 60.74 | 69 | 0 |
| api-sdk-mcp | postgres | medium | burst | off | document.detail | ok | 3 | 24 | 9090.55 | 15352.54 | 15433.91 | 12.13 | 1 | 0 |
| mixed | postgres | small | burst | off | project.list | ok | 3 | 9 | 14332.77 | 15350.99 | 15350.99 | 4.53 | 2 | 0 |
| api-sdk-mcp | postgres | medium | 200 | off | search | ok | 3 | 32 | 9972.24 | 15346.56 | 17193.44 | 16.2 | 3 | 0 |
| api-sdk-mcp | postgres | medium | burst | off | project.list | ok | 3 | 20 | 9113.69 | 15327.66 | 15331.19 | 10.37 | 2 | 0 |
| api-sdk-mcp | postgres | small | burst | off | search | ok | 3 | 54 | 2655.97 | 15298.07 | 15397.38 | 27.19 | 7 | 0 |
| mixed | sqlite | medium | burst | off | workflow.runs | ok | 2 | 1 | 15132.87 | 15290.96 | 15290.96 | 0.5 | 1 | 0 |
| integrations | postgres | medium | burst | off | admin.webhooks | ok | 3 | 52 | 15080.84 | 15288.51 | 16498.99 | 27.18 | 51 | 0 |
| projects | postgres | small | 200 | off | project.update | ok | 3 | 28 | 11630.08 | 15286.13 | 15378.06 | 14.22 | 0 | 0 |
| documents-api | postgres | medium | 200 | off | document.detail | ok | 3 | 96 | 15014.57 | 15281.33 | 15319.33 | 48.35 | 83 | 0 |
| inbox | postgres | small | burst | off | search | ok | 3 | 49 | 4572.33 | 15263.7 | 15409.85 | 24.66 | 5 | 0 |
| api-sdk-mcp | postgres | medium | 50 | on | search | ok | 3 | 16 | 15011.34 | 15251.58 | 15251.58 | 8.07 | 11 | 0 |
| search | postgres | small | burst | off | notifications | ok | 3 | 8 | 3611.64 | 15233.42 | 15233.42 | 4.02 | 0 | 0 |
| comments | postgres | small | burst | off | search | ok | 3 | 22 | 1291.33 | 15227.48 | 15250.17 | 11.07 | 1 | 0 |
| search | postgres | small | 200 | off | document.detail | ok | 3 | 27 | 13633.44 | 15212.76 | 15356.8 | 13.59 | 1 | 0 |
| projects | sqlite | medium | burst | off | search | ok | 3 | 18 | 4370.12 | 15197.39 | 15197.39 | 9.06 | 1 | 0 |
| integrations | postgres | medium | 200 | off | search | ok | 3 | 12 | 5525.44 | 15193.35 | 15243.85 | 6.18 | 2 | 0 |
| mixed | postgres | small | burst | off | admin.webhooks | ok | 3 | 4 | 13719.77 | 15189.69 | 15189.69 | 2.02 | 1 | 0 |
| integrations | postgres | medium | burst | off | project.list | ok | 3 | 32 | 15069.78 | 15179.02 | 15666.22 | 16.45 | 32 | 0 |
| integrations | postgres | medium | 50 | off | project.list | ok | 3 | 9 | 15017.57 | 15161.13 | 15161.13 | 4.56 | 7 | 0 |
| integrations | postgres | medium | burst | off | workflow.runs | ok | 3 | 57 | 15066.13 | 15160.59 | 15231.08 | 29.79 | 57 | 0 |
| mixed | sqlite | medium | 200 | off | admin.oauth-apps | ok | 2 | 1 | 15159.43 | 15159.43 | 15159.43 | 0.5 | 0 | 0 |
| comments | postgres | medium | burst | off | search | ok | 3 | 19 | 3681.72 | 15151.71 | 15165.49 | 9.77 | 3 | 0 |
| mixed | postgres | small | burst | off | admin.api-keys | ok | 3 | 3 | 11433.73 | 15151.58 | 15151.58 | 1.51 | 1 | 0 |
| integrations | postgres | medium | 50 | off | workflow.runs | ok | 3 | 19 | 15024.3 | 15120.53 | 15201.25 | 9.74 | 11 | 0 |
| mixed | sqlite | medium | 200 | off | loop.settings | ok | 3 | 1 | 15075.09 | 15113.29 | 15113.29 | 0.5 | 1 | 0 |
| integrations | postgres | small | burst | off | admin.webhooks | ok | 3 | 78 | 9492.84 | 15109.68 | 15209.41 | 39.25 | 11 | 0 |
| issues | postgres | small | burst | off | search | ok | 3 | 34 | 1068.82 | 15104.1 | 15207.15 | 17.11 | 2 | 0 |
| integrations | postgres | small | burst | off | project.list | ok | 3 | 39 | 8919.14 | 15102.46 | 15127.23 | 19.63 | 5 | 0 |
| session | postgres | small | 200 | off | search | ok | 3 | 10 | 15007 | 15098.8 | 15098.8 | 5.04 | 9 | 0 |
| api-sdk-mcp | sqlite | medium | 50 | off | search | ok | 3 | 10 | 2306.79 | 15095.01 | 15095.01 | 5.05 | 1 | 0 |
| integrations | postgres | small | burst | off | workflow.runs | ok | 3 | 66 | 9155.42 | 15084 | 15119.44 | 33.5 | 12 | 0 |
| projects | postgres | small | burst | off | search | ok | 3 | 26 | 3800.6 | 15080.44 | 15297.37 | 13.14 | 3 | 0 |
| mixed | postgres | small | burst | off | document.detail | ok | 3 | 12 | 13364.98 | 15078.12 | 15078.12 | 6.08 | 5 | 0 |
| search | postgres | small | 50 | off | search | ok | 3 | 46 | 4414.47 | 15072.34 | 15189.43 | 23.48 | 5 | 0 |
| integrations | postgres | medium | 10 | on | workflow.runs | ok | 3 | 3 | 4533.09 | 15069.58 | 15069.58 | 1.5 | 0 | 0 |
| mixed | postgres | small | burst | off | team.settings | ok | 3 | 6 | 3400.56 | 15065 | 15065 | 3.02 | 2 | 0 |
| projects | postgres | small | 200 | off | project.list | ok | 3 | 83 | 14666.78 | 15062.7 | 15075.75 | 41.72 | 34 | 0 |
| inbox | postgres | small | 200 | off | search | ok | 3 | 35 | 4036.9 | 15060.88 | 15287.62 | 17.63 | 4 | 0 |
| documents-api | postgres | medium | burst | off | search | ok | 3 | 20 | 6767.93 | 15058.45 | 15094.25 | 10.19 | 3 | 0 |
| comments | postgres | medium | 200 | off | search | ok | 3 | 16 | 3587.75 | 15052.81 | 15052.81 | 8.06 | 5 | 0 |
| mixed | sqlite | medium | 200 | off | admin.api-keys | ok | 3 | 1 | 15050.65 | 15050.65 | 15050.65 | 0.5 | 1 | 0 |
| documents-api | postgres | small | burst | off | search | ok | 3 | 26 | 2960.34 | 15050.55 | 15071.13 | 13.11 | 6 | 0 |
| api-sdk-mcp | postgres | medium | 50 | off | search | ok | 3 | 16 | 6534.31 | 15046.81 | 15046.81 | 8.03 | 1 | 0 |
| documents-api | postgres | medium | 50 | off | document.detail | ok | 3 | 24 | 3635.78 | 15037.43 | 15103.03 | 12.12 | 11 | 0 |
| search | sqlite | medium | burst | on | search | ok | 3 | 181 | 15001.87 | 15031.02 | 15057.55 | 91.04 | 128 | 0 |
| mixed | postgres | small | 200 | off | document.detail | ok | 3 | 12 | 11911.44 | 15024.38 | 15024.38 | 6.12 | 2 | 0 |
| search | sqlite | medium | 200 | on | search | ok | 3 | 165 | 15001.64 | 15024.08 | 15037.84 | 82.98 | 114 | 0 |
| projects | postgres | medium | 50 | off | search | ok | 3 | 4 | 3381.86 | 15015.53 | 15015.53 | 2.02 | 1 | 0 |
| integrations | postgres | small | burst | off | search | ok | 3 | 17 | 1744.65 | 15015.29 | 15015.29 | 8.56 | 1 | 0 |
| documents-api | postgres | medium | 50 | off | search | ok | 3 | 7 | 3029.24 | 15015.24 | 15015.24 | 3.55 | 4 | 0 |
| issues | postgres | medium | 50 | off | search | ok | 3 | 10 | 3791.22 | 15013.3 | 15013.3 | 5.03 | 1 | 0 |
| comments | mysql | small | 1 | off | search | ok | 1 | 1 | 15012.96 | 15012.96 | 15012.96 | 0.5 | 1 | 0 |
| integrations | postgres | small | 50 | off | search | ok | 3 | 8 | 867.28 | 15011.52 | 15011.52 | 4.01 | 1 | 0 |
| issues | mysql | small | 50 | off | search | ok | 3 | 8 | 1157.95 | 15010.81 | 15010.81 | 4.02 | 1 | 0 |
| issues | mysql | small | 1 | off | search | ok | 1 | 1 | 15010.26 | 15010.26 | 15010.26 | 0.5 | 1 | 0 |
| mixed | postgres | small | 1 | off | search | ok | 2 | 1 | 15009.57 | 15009.57 | 15009.57 | 0.5 | 1 | 0 |
| comments | mysql | small | 50 | off | search | ok | 2 | 5 | 1195.52 | 15009.51 | 15009.51 | 2.53 | 1 | 0 |
| session | postgres | small | 1 | off | search | ok | 1 | 1 | 15008.83 | 15008.83 | 15008.83 | 0.5 | 1 | 0 |
| inbox | postgres | medium | 1 | off | search | ok | 1 | 1 | 15007.84 | 15007.84 | 15007.84 | 0.5 | 1 | 0 |
| search | postgres | medium | 50 | on | search | ok | 3 | 37 | 7756.27 | 15007.62 | 15174.99 | 18.58 | 2 | 0 |
| issues | postgres | small | 50 | off | search | ok | 3 | 10 | 722.15 | 15007.35 | 15007.35 | 5.01 | 0 | 0 |
| integrations | postgres | medium | 10 | off | workflow.runs | ok | 3 | 2 | 861.53 | 15006.72 | 15006.72 | 1.01 | 1 | 0 |
| session | mysql | small | 50 | off | search | ok | 3 | 7 | 752.52 | 15006.54 | 15006.54 | 3.51 | 1 | 0 |
| session | postgres | medium | 200 | off | search | ok | 3 | 6 | 4344.38 | 15006.51 | 15006.51 | 3.02 | 1 | 0 |
| search | mysql | small | 10 | off | search | ok | 3 | 18 | 636.48 | 15006.5 | 15006.5 | 9.01 | 2 | 0 |
| inbox | postgres | medium | 50 | off | search | ok | 3 | 13 | 3828.71 | 15005.21 | 15005.21 | 6.55 | 1 | 0 |
| mixed | postgres | small | 200 | off | workflow.runs | ok | 3 | 2 | 13380.21 | 14979.31 | 14979.31 | 1.01 | 0 | 0 |
| mixed | postgres | small | burst | off | loop.settings | ok | 3 | 2 | 9784.64 | 14945.42 | 14945.42 | 1.01 | 0 | 0 |
| mixed | postgres | small | 200 | off | apikey.revoke | ok | 1 | 1 | 14784.7 | 14784.7 | 14784.7 | 0.51 | 0 | 0 |
| mixed | postgres | small | burst | off | account.settings | ok | 3 | 2 | 3536.88 | 14719.29 | 14719.29 | 1.01 | 1 | 0 |
| search | postgres | medium | burst | off | notifications | ok | 3 | 9 | 2986.21 | 14712.7 | 14712.7 | 4.61 | 0 | 0 |
| api-sdk-mcp | postgres | small | 200 | off | search | ok | 3 | 55 | 1623.77 | 14710.53 | 15141.29 | 27.63 | 3 | 0 |
| projects | postgres | medium | burst | on | search | ok | 3 | 16 | 9148.54 | 14697.86 | 14697.86 | 8.06 | 0 | 0 |
| mixed | postgres | medium | burst | off | issue.update | ok | 3 | 19 | 5031.08 | 14693.86 | 14693.86 | 9.83 | 7 | 0 |
| mixed | postgres | small | burst | off | document.create | ok | 3 | 2 | 11574.07 | 14669.88 | 14669.88 | 1.01 | 0 | 0 |
| mixed | postgres | small | burst | off | apikey.create | ok | 2 | 1 | 7570.64 | 14668.37 | 14668.37 | 0.5 | 0 | 0 |
| mixed | postgres | small | burst | off | page.bootstrap | ok | 3 | 4 | 12651.65 | 14582.55 | 14582.55 | 2.01 | 0 | 0 |
| documents-api | postgres | medium | 200 | on | search | ok | 3 | 22 | 7477.44 | 14484.06 | 15543.13 | 11.08 | 1 | 0 |
| mixed | postgres | medium | burst | off | issue.create | ok | 3 | 1 | 13306.43 | 14456.34 | 14456.34 | 0.51 | 0 | 0 |
| inbox | sqlite | medium | 200 | off | sync.changes | ok | 3 | 68 | 3531.32 | 14451.73 | 15169.16 | 34.22 | 0 | 0 |
| mixed | postgres | medium | 50 | off | project.update | ok | 3 | 2 | 5287.49 | 14441.22 | 14441.22 | 1.01 | 1 | 0 |
| mixed | postgres | medium | burst | off | issue.delete.create | ok | 1 | 2 | 7200.71 | 14298.73 | 14298.73 | 1.03 | 0 | 0 |
| mixed | postgres | medium | burst | on | admin.webhooks | ok | 2 | 2 | 14028.97 | 14102.87 | 14102.87 | 1.01 | 0 | 0 |
| integrations | sqlite | small | burst | on | workflow.runs | ok | 3 | 81 | 13966.27 | 14050.61 | 14099.14 | 41.02 | 0 | 0 |
| mixed | sqlite | medium | burst | off | issue.comment | ok | 3 | 5 | 7077.1 | 14041.22 | 14041.22 | 2.51 | 3 | 0 |
| projects | sqlite | medium | burst | on | project.update | ok | 3 | 20 | 13197 | 13990.22 | 13995.63 | 10.07 | 0 | 0 |
| integrations | sqlite | medium | 10 | on | workflow.runs | ok | 3 | 3 | 6317 | 13971.46 | 13971.46 | 1.5 | 0 | 0 |
| search | postgres | small | 10 | off | search | ok | 3 | 20 | 546.26 | 13939.49 | 14011.07 | 10.02 | 0 | 0 |
| integrations | sqlite | small | 200 | on | workflow.runs | ok | 3 | 88 | 13844.01 | 13936.34 | 13948.96 | 44.16 | 0 | 0 |
| mixed | postgres | small | 200 | off | admin.oauth-apps | ok | 3 | 2 | 13542.94 | 13786.62 | 13786.62 | 1.01 | 0 | 0 |
| mixed | postgres | small | burst | off | admin.oauth-apps | ok | 2 | 2 | 6756.58 | 13784.32 | 13784.32 | 1.01 | 0 | 0 |
| search | sqlite | medium | burst | on | sync.changes | ok | 3 | 13 | 650.57 | 13731.19 | 13731.19 | 6.54 | 0 | 0 |
| comments | postgres | medium | burst | on | search | ok | 3 | 22 | 3544.64 | 13648.45 | 15066.12 | 11.11 | 1 | 0 |
| api-sdk-mcp | sqlite | medium | burst | off | issue.detail | ok | 3 | 25 | 3888.09 | 13608.97 | 14333.19 | 12.59 | 10 | 0 |
| mixed | postgres | small | 200 | off | loop.settings | ok | 3 | 4 | 9064.36 | 13580.17 | 13580.17 | 2.03 | 1 | 0 |
| integrations | sqlite | medium | 10 | off | project.list | ok | 3 | 3 | 6489.79 | 13518.55 | 13518.55 | 1.5 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | burst | off | issue.list | ok | 3 | 38 | 3939.2 | 13512.56 | 16062.88 | 19.53 | 0 | 0 |
| search | postgres | small | 200 | off | issue.list | ok | 3 | 26 | 6074.78 | 13498.25 | 13884.39 | 13.09 | 0 | 0 |
| mixed | postgres | small | burst | off | project.update | ok | 3 | 2 | 9035.65 | 13493.31 | 13493.31 | 1.01 | 0 | 0 |
| mixed | sqlite | medium | burst | off | sync.changes | ok | 3 | 18 | 6950.86 | 13465.72 | 13465.72 | 9.05 | 0 | 0 |
| comments | sqlite | medium | 200 | off | issue.update | ok | 3 | 33 | 10194.47 | 13449.7 | 13664.87 | 16.6 | 9 | 0 |
| comments | sqlite | medium | 200 | off | search | ok | 3 | 12 | 4901.95 | 13449.3 | 13449.3 | 6.04 | 0 | 0 |
| mixed | postgres | medium | burst | on | workflow.runs | ok | 3 | 2 | 3283.24 | 13404.08 | 13404.08 | 1.01 | 0 | 0 |
| comments | sqlite | medium | 200 | off | issue.comment | ok | 3 | 73 | 9309.72 | 13331.72 | 13485.55 | 36.73 | 21 | 0 |
| integrations | postgres | medium | 200 | on | search | ok | 3 | 15 | 4157.2 | 12999.25 | 12999.25 | 7.56 | 0 | 0 |
| search | sqlite | small | burst | off | issue.list | ok | 3 | 27 | 7096.69 | 12908.78 | 13083.7 | 13.57 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | burst | on | search | ok | 3 | 48 | 8011.77 | 12898.57 | 13602.75 | 24.14 | 0 | 0 |
| mixed | postgres | medium | burst | off | workflow.runs | ok | 3 | 2 | 3091.02 | 12870.48 | 12870.48 | 1.02 | 1 | 0 |
| projects | sqlite | medium | burst | on | search | ok | 3 | 19 | 8094.77 | 12812.49 | 12812.49 | 9.56 | 0 | 0 |
| issues | postgres | medium | 200 | on | search | ok | 3 | 16 | 7871.37 | 12771.55 | 12771.55 | 8.47 | 0 | 0 |
| comments | sqlite | medium | burst | off | issue.update | ok | 3 | 31 | 11134.6 | 12711.17 | 12777.44 | 15.59 | 11 | 0 |
| integrations | sqlite | medium | 200 | on | issue.list | ok | 3 | 34 | 4982.4 | 12685.53 | 13974.87 | 17.08 | 0 | 0 |
| documents-api | sqlite | medium | burst | on | document.create | ok | 3 | 18 | 9831.69 | 12676.51 | 12843.2 | 9.05 | 0 | 0 |
| mixed | sqlite | medium | burst | off | issue.create | ok | 3 | 2 | 9938.22 | 12659.4 | 12659.4 | 1.01 | 0 | 0 |
| search | sqlite | medium | 10 | off | search | ok | 3 | 9 | 4189.57 | 12654.02 | 12654.02 | 4.51 | 0 | 0 |
| session | sqlite | medium | 200 | off | document.detail | ok | 3 | 21 | 12259.97 | 12619.24 | 12648.87 | 10.56 | 0 | 0 |
| session | sqlite | medium | 200 | off | project.list | ok | 3 | 26 | 12216.45 | 12596.61 | 12659.5 | 13.07 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 200 | off | project.list | ok | 3 | 29 | 6087.71 | 12580.14 | 12589.62 | 14.64 | 0 | 0 |
| api-sdk-mcp | postgres | medium | burst | on | search | ok | 3 | 29 | 7107.43 | 12516.95 | 14691.69 | 14.64 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 200 | off | document.detail | ok | 3 | 24 | 5990.43 | 12507.54 | 12507.54 | 12.09 | 0 | 0 |
| comments | postgres | medium | 200 | on | search | ok | 3 | 16 | 2795.64 | 12475.78 | 12475.78 | 8.12 | 0 | 0 |
| comments | sqlite | medium | burst | off | issue.comment | ok | 3 | 71 | 10181.79 | 12463.03 | 12595.32 | 35.7 | 19 | 0 |
| mixed | postgres | medium | 200 | off | apikey.create | ok | 2 | 1 | 12432.35 | 12432.35 | 12432.35 | 0.51 | 1 | 0 |
| mixed | postgres | medium | burst | off | issue.comment | ok | 3 | 6 | 5224.03 | 12363.36 | 12363.36 | 3.08 | 2 | 0 |
| documents-api | sqlite | medium | 200 | on | document.create | ok | 3 | 22 | 10135.07 | 12349.86 | 13053.12 | 11.05 | 0 | 0 |
| integrations | postgres | small | 200 | off | workflow.run | ok | 3 | 13 | 8164.67 | 12334.09 | 12334.09 | 6.6 | 0 | 0 |
| integrations | sqlite | small | 200 | on | admin.webhooks | ok | 3 | 72 | 6003.14 | 12288.06 | 12370.89 | 36.14 | 0 | 0 |
| comments | sqlite | medium | burst | off | search | ok | 3 | 15 | 5192.07 | 12230.7 | 12230.7 | 7.55 | 0 | 0 |
| projects | sqlite | medium | 200 | on | project.update | ok | 3 | 21 | 9752.32 | 12178.83 | 12178.83 | 10.55 | 6 | 0 |
| integrations | sqlite | small | burst | on | admin.webhooks | ok | 3 | 78 | 6786.04 | 12163.24 | 13891.39 | 39.35 | 0 | 0 |
| issues | postgres | medium | burst | on | search | ok | 3 | 17 | 8594.56 | 12134.78 | 12134.78 | 8.82 | 0 | 0 |
| issues | postgres | medium | 50 | on | search | ok | 3 | 7 | 3603.07 | 12130.82 | 12130.82 | 3.52 | 0 | 0 |
| session | sqlite | medium | 200 | off | search | ok | 3 | 8 | 2966.38 | 12113.49 | 12113.49 | 4.02 | 0 | 0 |
| integrations | postgres | small | 200 | off | search | ok | 3 | 14 | 1074.16 | 12091.39 | 14965.71 | 7.03 | 0 | 0 |
| projects | sqlite | medium | burst | on | issue.list | ok | 3 | 59 | 2163.09 | 11960.81 | 13194.62 | 29.68 | 0 | 0 |
| mixed | sqlite | medium | burst | off | apikey.create | ok | 2 | 1 | 11920.29 | 11920.29 | 11920.29 | 0.5 | 0 | 0 |
| projects | postgres | medium | burst | on | project.update | ok | 3 | 10 | 10296.1 | 11893.82 | 11893.82 | 5.04 | 8 | 0 |
| documents-api | postgres | small | 200 | off | search | ok | 3 | 24 | 2100.29 | 11774.22 | 15224.83 | 12.07 | 1 | 0 |
| search | postgres | small | 200 | off | sync.changes | ok | 3 | 17 | 4693.69 | 11683.39 | 11683.39 | 8.56 | 1 | 0 |
| session | postgres | small | burst | off | page.bootstrap | ok | 3 | 203 | 5843.33 | 11590.92 | 12856.93 | 102.16 | 0 | 0 |
| search | sqlite | medium | 50 | on | search | ok | 3 | 44 | 6825.4 | 11478.82 | 12256.87 | 22.07 | 0 | 0 |
| issues | postgres | small | 200 | off | search | ok | 3 | 24 | 2833.67 | 11433.17 | 11730.41 | 12.06 | 0 | 0 |
| search | sqlite | small | burst | off | sync.changes | ok | 3 | 14 | 4409.96 | 11364.89 | 11364.89 | 7.04 | 1 | 0 |
| mixed | postgres | medium | 50 | off | issue.update | ok | 3 | 5 | 847.17 | 11343.58 | 11343.58 | 2.52 | 4 | 0 |
| documents-api | sqlite | medium | 200 | on | document.delete | ok | 3 | 1 | 11327.89 | 11327.89 | 11327.89 | 0.5 | 0 | 0 |
| inbox | postgres | medium | 200 | on | search | ok | 3 | 19 | 5104.35 | 11290.08 | 11666.72 | 9.57 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 200 | off | issue.list | ok | 3 | 46 | 5953.67 | 11278.82 | 14983.14 | 23.37 | 0 | 0 |
| integrations | postgres | medium | burst | off | search | ok | 3 | 14 | 7245.21 | 11194.14 | 11194.14 | 7.32 | 0 | 0 |
| inbox | sqlite | medium | burst | on | search | ok | 3 | 33 | 6863.95 | 11189.24 | 11343.11 | 16.66 | 0 | 0 |
| mixed | sqlite | medium | 200 | off | loop.list | ok | 3 | 5 | 4563.41 | 11173.41 | 11173.41 | 2.52 | 0 | 0 |
| integrations | postgres | medium | 10 | off | project.list | ok | 2 | 1 | 10462.44 | 11162.49 | 11162.49 | 0.5 | 0 | 0 |
| integrations | postgres | small | 200 | off | workflow.runs | ok | 3 | 71 | 6683.94 | 11012.81 | 12240.56 | 36.03 | 0 | 0 |
| integrations | sqlite | small | 200 | off | workflow.run | ok | 3 | 10 | 7339.78 | 11010.19 | 11010.19 | 5.02 | 0 | 0 |
| mixed | postgres | small | burst | off | workflow.runs | ok | 3 | 1 | 3781.84 | 10916.75 | 10916.75 | 0.51 | 1 | 0 |
| api-sdk-mcp | postgres | medium | 200 | on | search | ok | 3 | 34 | 5314.34 | 10891.84 | 13274.93 | 17.11 | 0 | 0 |
| integrations | sqlite | small | burst | off | workflow.run | ok | 3 | 11 | 8219.74 | 10860.91 | 10860.91 | 5.52 | 0 | 0 |
| documents-api | postgres | medium | 50 | on | search | ok | 3 | 13 | 2960.29 | 10803.55 | 10803.55 | 6.52 | 0 | 0 |
| integrations | postgres | small | 200 | off | admin.webhooks | ok | 3 | 76 | 6523.74 | 10802.62 | 12310.02 | 38.18 | 0 | 0 |
| issues | sqlite | medium | 50 | off | search | ok | 3 | 5 | 907 | 10798.85 | 10798.85 | 2.51 | 0 | 0 |
| mixed | postgres | medium | burst | on | issue.update | ok | 3 | 17 | 6644.83 | 10789.4 | 10789.4 | 8.57 | 8 | 0 |
| mixed | postgres | medium | burst | off | team.settings | ok | 3 | 3 | 10720.05 | 10720.05 | 10720.05 | 1.53 | 0 | 0 |
| documents-api | sqlite | small | 200 | on | document.create | ok | 3 | 20 | 5370.06 | 10690.8 | 10690.8 | 10.04 | 0 | 0 |
| comments | postgres | medium | burst | off | issue.update | ok | 3 | 53 | 1191.97 | 10688.69 | 10858.4 | 26.8 | 25 | 0 |
| mixed | postgres | medium | burst | on | issue.comment | ok | 3 | 5 | 6652.78 | 10681.92 | 10681.92 | 2.53 | 2 | 0 |
| projects | postgres | medium | 200 | on | project.update | ok | 3 | 11 | 9156.92 | 10668.83 | 10668.83 | 5.55 | 7 | 0 |
| mixed | postgres | medium | 200 | on | admin.webhooks | ok | 2 | 1 | 10665.59 | 10665.59 | 10665.59 | 0.51 | 0 | 0 |
| comments | postgres | medium | burst | off | issue.comment | ok | 3 | 133 | 8125.47 | 10645.34 | 10727.96 | 67.25 | 50 | 0 |
| issues | postgres | medium | burst | on | issue.update | ok | 3 | 25 | 8387.39 | 10628.28 | 10775.86 | 12.97 | 6 | 0 |
| integrations | sqlite | small | 200 | off | workflow.runs | ok | 3 | 58 | 6312.16 | 10606.37 | 10645.22 | 29.1 | 9 | 0 |
| api-sdk-mcp | sqlite | medium | burst | on | issue.detail | ok | 3 | 40 | 2174.16 | 10485.53 | 11545.82 | 20.16 | 15 | 0 |
| integrations | postgres | small | 200 | off | project.list | ok | 3 | 38 | 6775.25 | 10468.11 | 11945.7 | 19.09 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 200 | off | issue.detail | ok | 3 | 23 | 4296.46 | 10410.91 | 16305.84 | 11.69 | 9 | 0 |
| issues | sqlite | medium | burst | off | page.bootstrap | ok | 3 | 11 | 9692.66 | 10380.16 | 10380.16 | 5.53 | 0 | 0 |
| search | sqlite | medium | 50 | off | issue.list | ok | 3 | 3 | 1884.8 | 10363.71 | 10363.71 | 1.5 | 0 | 0 |
| session | postgres | small | burst | off | search | ok | 3 | 12 | 344.36 | 10361.27 | 10361.27 | 6.04 | 0 | 0 |
| projects | sqlite | medium | burst | on | issue.detail | ok | 3 | 8 | 807.54 | 10359.1 | 10359.1 | 4.03 | 8 | 0 |
| integrations | sqlite | small | 200 | off | admin.webhooks | ok | 3 | 74 | 5429.77 | 10357.03 | 10716.26 | 37.14 | 24 | 0 |
| mixed | postgres | medium | 50 | off | document.update | ok | 3 | 1 | 10349.13 | 10349.13 | 10349.13 | 0.5 | 1 | 0 |
| mixed | sqlite | small | 200 | on | view.create | ok | 1 | 2 | 10118.92 | 10337.98 | 10337.98 | 1 | 0 | 0 |
| mixed | sqlite | medium | 200 | off | issue.list | ok | 3 | 48 | 3218.17 | 10326.19 | 11737.72 | 24.21 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 200 | off | apikey.issue.list | ok | 3 | 50 | 5971.64 | 10323.36 | 14025.01 | 25.41 | 0 | 0 |
| mixed | postgres | medium | burst | on | project.update | ok | 3 | 1 | 9768.79 | 10321.05 | 10321.05 | 0.5 | 1 | 0 |
| mixed | postgres | medium | 50 | off | issue.comment | ok | 2 | 3 | 1479.38 | 10293.44 | 10293.44 | 1.51 | 1 | 0 |
| api-sdk-mcp | sqlite | medium | burst | off | apikey.issue.list | ok | 3 | 50 | 3291.45 | 10254.4 | 16098.15 | 25.17 | 0 | 0 |
| documents-api | sqlite | small | burst | on | document.delete | ok | 3 | 2 | 7170.84 | 10144.51 | 10144.51 | 1.01 | 0 | 0 |
| comments | sqlite | medium | burst | off | sync.changes | ok | 3 | 30 | 4250.11 | 10142.19 | 10280.01 | 15.09 | 0 | 0 |
| documents-api | postgres | medium | 50 | off | document.create | ok | 3 | 6 | 3027.01 | 10139.2 | 10139.2 | 3.03 | 1 | 0 |
| issues | sqlite | medium | burst | off | issue.delete.create | ok | 3 | 6 | 9788.96 | 10117.9 | 10117.9 | 3.02 | 0 | 0 |
| search | sqlite | medium | 200 | on | sync.changes | ok | 3 | 11 | 905.5 | 10087.56 | 11897.61 | 5.53 | 0 | 0 |
| mixed | sqlite | medium | 200 | on | issue.update | ok | 3 | 22 | 3687.5 | 10073.7 | 10073.7 | 11.06 | 13 | 0 |
| inbox | postgres | medium | burst | on | search | ok | 3 | 16 | 3518.31 | 10059.72 | 10059.72 | 8.09 | 0 | 0 |
| documents-api | postgres | small | 200 | off | document.delete | ok | 3 | 1 | 10041.64 | 10041.64 | 10041.64 | 0.5 | 0 | 0 |
| issues | sqlite | medium | burst | off | issue.update | ok | 3 | 33 | 8243.51 | 10041.05 | 10068.21 | 16.6 | 11 | 0 |
| issues | postgres | medium | 200 | off | issue.comment | ok | 3 | 8 | 5478.99 | 10017.75 | 10017.75 | 4.1 | 5 | 0 |
| issues | sqlite | medium | burst | off | issue.create | ok | 3 | 8 | 9809.58 | 10009.11 | 10009.11 | 4.02 | 0 | 0 |
| integrations | sqlite | small | 200 | off | project.list | ok | 3 | 37 | 5754.06 | 9980.27 | 10643.49 | 18.57 | 6 | 0 |
| mixed | sqlite | medium | 200 | off | issue.history | ok | 3 | 11 | 1591.24 | 9975.45 | 9975.45 | 5.55 | 7 | 0 |
| search | sqlite | medium | 200 | on | document.detail | ok | 3 | 24 | 899.54 | 9946.94 | 11748.84 | 12.06 | 0 | 0 |
| issues | sqlite | medium | burst | off | issue.comment | ok | 3 | 14 | 8963.11 | 9943.32 | 9943.32 | 7.04 | 3 | 0 |
| integrations | postgres | medium | 1 | off | workflow.run | ok | 1 | 1 | 9896.22 | 9896.22 | 9896.22 | 0.5 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | burst | on | issue.list | ok | 3 | 73 | 1798.89 | 9894.56 | 11119.15 | 36.78 | 0 | 0 |
| issues | postgres | medium | burst | on | issue.delete.create | ok | 3 | 5 | 8085.27 | 9816.79 | 9816.79 | 2.67 | 0 | 0 |
| projects | sqlite | medium | 200 | on | search | ok | 3 | 23 | 6282.37 | 9815.72 | 10001.58 | 11.56 | 0 | 0 |
| integrations | sqlite | small | burst | off | workflow.runs | ok | 3 | 71 | 6297.63 | 9813.97 | 10271.78 | 35.66 | 16 | 0 |
| issues | postgres | medium | 200 | off | issue.create | ok | 3 | 8 | 6971.91 | 9792.83 | 9792.83 | 4.03 | 0 | 0 |
| mixed | postgres | small | burst | off | view.create | ok | 3 | 2 | 6503.39 | 9783.21 | 9783.21 | 1.01 | 0 | 0 |
| mixed | postgres | small | 200 | off | admin.webhooks | ok | 3 | 1 | 8973.33 | 9732.97 | 9732.97 | 0.51 | 0 | 0 |
| issues | postgres | medium | burst | on | issue.comment | ok | 3 | 8 | 6267.07 | 9732.95 | 9732.95 | 4.27 | 2 | 0 |
| api-sdk-mcp | sqlite | medium | 200 | on | search | ok | 3 | 50 | 6364.41 | 9668.55 | 10066.04 | 25.12 | 0 | 0 |
| issues | postgres | medium | 200 | off | issue.delete.create | ok | 3 | 6 | 6360.57 | 9663.18 | 9663.18 | 3.07 | 0 | 0 |
| mixed | sqlite | medium | 200 | off | project.detail | ok | 3 | 7 | 528.55 | 9646.5 | 9646.5 | 3.53 | 0 | 0 |
| realtime | sqlite | medium | burst | on | project.update | ok | 3 | 75 | 238.82 | 9642.96 | 9713.53 | 37.72 | 75 | 0 |
| api-sdk-mcp | sqlite | medium | 50 | off | project.list | ok | 3 | 13 | 2926.45 | 9590.48 | 9590.48 | 6.54 | 0 | 0 |
| search | sqlite | medium | burst | on | document.detail | ok | 3 | 21 | 161.31 | 9578.28 | 9578.28 | 10.56 | 0 | 0 |
| integrations | sqlite | small | burst | off | project.list | ok | 3 | 35 | 5779.96 | 9535.79 | 10035.05 | 17.58 | 12 | 0 |
| issues | postgres | medium | 200 | off | issue.update | ok | 3 | 23 | 5172.56 | 9531.78 | 9635.78 | 11.58 | 8 | 0 |
| issues | postgres | medium | 10 | off | issue.create | ok | 1 | 2 | 209.96 | 9472.01 | 9472.01 | 1 | 0 | 0 |
| mixed | postgres | medium | 10 | off | apikey.create | ok | 1 | 1 | 9471.52 | 9471.52 | 9471.52 | 0.5 | 1 | 0 |
| issues | sqlite | medium | 200 | off | issue.list | ok | 3 | 66 | 2324.57 | 9456.05 | 11849.64 | 33.33 | 0 | 0 |
| integrations | sqlite | medium | 10 | off | workflow.run | ok | 2 | 1 | 9436.73 | 9436.73 | 9436.73 | 0.5 | 0 | 0 |
| issues | sqlite | medium | 200 | off | issue.groups | ok | 3 | 20 | 2053.74 | 9424.39 | 9424.39 | 10.1 | 0 | 0 |
| integrations | sqlite | small | burst | off | admin.webhooks | ok | 3 | 67 | 4678.35 | 9418.79 | 10306.12 | 33.65 | 26 | 0 |
| integrations | postgres | small | 200 | on | workflow.runs | ok | 3 | 92 | 7535.71 | 9415.12 | 9481.77 | 46.22 | 0 | 0 |
| documents-api | postgres | medium | 200 | on | document.create | ok | 3 | 17 | 6544.49 | 9414.01 | 9414.01 | 8.56 | 13 | 0 |
| mixed | sqlite | medium | 200 | off | workflow.runs | ok | 1 | 3 | 8889.78 | 9408.2 | 9408.2 | 1.51 | 0 | 0 |
| mixed | sqlite | small | burst | on | project.update | ok | 3 | 5 | 7960.02 | 9388.34 | 9388.34 | 2.51 | 0 | 0 |
| integrations | postgres | medium | burst | on | workflow.run | ok | 3 | 7 | 6083.54 | 9386.3 | 9386.3 | 3.56 | 6 | 0 |
| documents-api | sqlite | small | 200 | on | document.delete | ok | 3 | 2 | 9230.02 | 9370.08 | 9370.08 | 1 | 0 | 0 |
| mixed | postgres | small | 200 | off | document.create | ok | 3 | 2 | 9356.47 | 9356.47 | 9356.47 | 1.01 | 0 | 0 |
| documents-api | sqlite | medium | burst | on | document.update | ok | 3 | 48 | 2041.54 | 9355.42 | 10549.84 | 24.15 | 47 | 0 |
| issues | postgres | medium | burst | on | issue.create | ok | 3 | 4 | 6477.59 | 9350.62 | 9350.62 | 2.05 | 0 | 0 |
| api-sdk-mcp | postgres | small | 50 | off | search | ok | 3 | 23 | 286.15 | 9342.36 | 14536.46 | 11.54 | 0 | 0 |
| documents-api | sqlite | small | burst | on | document.create | ok | 3 | 22 | 5554.81 | 9315.19 | 9846.36 | 11.06 | 0 | 0 |
| mixed | sqlite | medium | 200 | on | issue.create | ok | 3 | 5 | 6100.71 | 9297.06 | 9297.06 | 2.51 | 3 | 0 |
| mixed | postgres | medium | 200 | on | issue.delete.create | ok | 1 | 1 | 9231.24 | 9231.24 | 9231.24 | 0.5 | 0 | 0 |
| documents-api | sqlite | small | burst | off | document.update | ok | 3 | 37 | 8230.16 | 9222.59 | 9415.31 | 18.6 | 32 | 0 |
| integrations | sqlite | medium | 10 | off | admin.webhooks | ok | 3 | 2 | 6168.79 | 9219.36 | 9219.36 | 1 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 50 | off | document.detail | ok | 3 | 4 | 2696.3 | 9210.28 | 9210.28 | 2.02 | 0 | 0 |
| search | sqlite | small | burst | off | notifications | ok | 3 | 10 | 2992.09 | 9192.86 | 9192.86 | 5.03 | 0 | 0 |
| documents-api | sqlite | medium | 50 | off | document.update | ok | 3 | 15 | 8658.8 | 9100.91 | 9100.91 | 7.52 | 15 | 0 |
| integrations | postgres | medium | 200 | on | workflow.run | ok | 3 | 12 | 5201.93 | 9081.51 | 9081.51 | 6.05 | 11 | 0 |
| mixed | sqlite | medium | 200 | on | issue.comment | ok | 3 | 7 | 3966.93 | 9079.1 | 9079.1 | 3.53 | 5 | 0 |
| mixed | sqlite | medium | 200 | on | project.update | ok | 3 | 2 | 3994.98 | 9078.28 | 9078.28 | 1.01 | 1 | 0 |
| mixed | sqlite | medium | 200 | on | issue.delete.create | ok | 3 | 1 | 8369.18 | 9072.64 | 9072.64 | 0.5 | 1 | 0 |
| integrations | postgres | small | burst | on | workflow.runs | ok | 3 | 111 | 7725.17 | 9068.08 | 9090.4 | 55.88 | 0 | 0 |
| documents-api | sqlite | medium | 200 | on | search | ok | 3 | 32 | 5927.93 | 9055.3 | 9259.46 | 16.1 | 0 | 0 |
| integrations | sqlite | medium | 10 | off | workflow.runs | ok | 3 | 3 | 9.48 | 9042.62 | 9042.62 | 1.5 | 0 | 0 |
| documents-api | sqlite | medium | 50 | off | document.detail | ok | 3 | 30 | 4741.92 | 9039.68 | 9050.07 | 15.04 | 0 | 0 |
| projects | sqlite | medium | burst | on | issue.groups | ok | 3 | 41 | 3686.11 | 9033.23 | 11734.19 | 20.64 | 0 | 0 |
| mixed | sqlite | medium | 200 | on | document.create | ok | 3 | 1 | 9030.46 | 9030.46 | 9030.46 | 0.5 | 1 | 0 |
| search | sqlite | medium | 50 | on | issue.list | ok | 3 | 11 | 4369.97 | 9022.88 | 9022.88 | 5.52 | 0 | 0 |
| integrations | sqlite | medium | 200 | off | issue.list | ok | 3 | 26 | 4167.51 | 9008.78 | 12884.33 | 13.39 | 0 | 0 |
| mixed | sqlite | medium | burst | on | issue.comment | ok | 3 | 11 | 5599.43 | 8988.31 | 8988.31 | 5.54 | 4 | 0 |
| mixed | postgres | medium | burst | on | issue.delete.create | ok | 3 | 1 | 8986.94 | 8986.94 | 8986.94 | 0.5 | 0 | 0 |
| documents-api | sqlite | small | burst | off | document.detail | ok | 3 | 87 | 7986.82 | 8976.61 | 9101.15 | 43.71 | 0 | 0 |
| mixed | sqlite | medium | 200 | off | notifications | ok | 3 | 9 | 2541.39 | 8925.4 | 8925.4 | 4.54 | 0 | 0 |
| documents-api | postgres | medium | burst | on | document.create | ok | 3 | 18 | 6093.27 | 8924.61 | 9578.9 | 9.11 | 14 | 0 |
| documents-api | sqlite | medium | 50 | off | document.create | ok | 3 | 4 | 7334.79 | 8913.45 | 8913.45 | 2 | 0 | 0 |
| mixed | postgres | medium | 10 | off | issue.comment | ok | 1 | 1 | 8859.98 | 8859.98 | 8859.98 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | 200 | off | view.create | ok | 1 | 2 | 8600.34 | 8845.42 | 8845.42 | 1.01 | 0 | 0 |
| documents-api | sqlite | small | burst | off | document.create | ok | 3 | 14 | 8037.11 | 8833.19 | 8833.19 | 7.04 | 0 | 0 |
| projects | postgres | medium | 200 | on | search | ok | 3 | 13 | 8277.65 | 8824.77 | 8824.77 | 6.56 | 0 | 0 |
| projects | sqlite | medium | 200 | on | issue.list | ok | 3 | 49 | 4487.49 | 8761.19 | 9430.81 | 24.63 | 0 | 0 |
| documents-api | sqlite | medium | burst | on | search | ok | 3 | 29 | 5623.55 | 8683.53 | 8974.28 | 14.58 | 0 | 0 |
| integrations | sqlite | medium | 50 | on | workflow.run | ok | 3 | 1 | 7981 | 8648.23 | 8648.23 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | 200 | off | account.settings | ok | 2 | 1 | 8600.98 | 8646.71 | 8646.71 | 0.5 | 0 | 0 |
| mixed | postgres | medium | 200 | on | project.update | ok | 2 | 2 | 5228.15 | 8612.36 | 8612.36 | 1.01 | 1 | 0 |
| integrations | sqlite | medium | 1 | off | workflow.run | ok | 1 | 1 | 8610.58 | 8610.58 | 8610.58 | 0.5 | 0 | 0 |
| documents-api | postgres | small | 50 | off | document.update | ok | 3 | 18 | 2210.34 | 8609.06 | 8609.06 | 9.09 | 17 | 0 |
| mixed | sqlite | medium | 200 | off | label.create | ok | 2 | 1 | 8584.11 | 8584.11 | 8584.11 | 0.5 | 0 | 0 |
| search | postgres | small | 200 | off | notifications | ok | 3 | 11 | 3425.92 | 8571.72 | 8571.72 | 5.58 | 0 | 0 |
| issues | postgres | medium | 1 | off | issue.update | ok | 3 | 2 | 322.88 | 8510.59 | 8510.59 | 1 | 0 | 0 |
| session | sqlite | medium | 200 | off | sync.changes | ok | 3 | 55 | 4839.86 | 8421.67 | 8499.45 | 27.65 | 0 | 0 |
| inbox | sqlite | medium | burst | on | issue.detail | ok | 3 | 91 | 2758.31 | 8377.65 | 8770.24 | 45.94 | 45 | 0 |
| realtime | postgres | small | 50 | off | document.update | ok | 3 | 9 | 6244.69 | 8370.84 | 8370.84 | 4.53 | 6 | 0 |
| integrations | sqlite | medium | 10 | on | search | ok | 2 | 1 | 8362.15 | 8362.15 | 8362.15 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 200 | off | admin.api-keys | ok | 1 | 4 | 8276.37 | 8336.85 | 8336.85 | 2.01 | 0 | 0 |
| projects | postgres | medium | burst | off | search | ok | 3 | 11 | 7881.22 | 8319.5 | 8319.5 | 5.57 | 1 | 0 |
| inbox | postgres | small | 10 | off | search | ok | 3 | 3 | 226.53 | 8311.89 | 8311.89 | 1.5 | 0 | 0 |
| documents-api | sqlite | medium | 200 | on | issue.detail | ok | 3 | 21 | 507.5 | 8297.68 | 8336.48 | 10.56 | 21 | 0 |
| mixed | postgres | small | burst | off | loop.settings.update | ok | 2 | 1 | 3568.07 | 8288.22 | 8288.22 | 0.51 | 0 | 0 |
| projects | postgres | medium | 200 | off | search | ok | 3 | 14 | 7613.65 | 8288.07 | 8288.07 | 7.06 | 0 | 0 |
| issues | sqlite | medium | burst | off | sync.changes | ok | 3 | 17 | 4917.47 | 8231.95 | 8231.95 | 8.55 | 0 | 0 |
| documents-api | postgres | small | 10 | off | search | ok | 3 | 4 | 271.82 | 8146.69 | 8146.69 | 2.01 | 0 | 0 |
| mixed | postgres | medium | 50 | on | label.create | ok | 1 | 1 | 8124.69 | 8124.69 | 8124.69 | 0.51 | 0 | 0 |
| mixed | sqlite | medium | 200 | off | issue.detail | ok | 3 | 63 | 3070.5 | 8106.57 | 14269.66 | 31.77 | 31 | 0 |
| mixed | postgres | small | 200 | on | admin.webhooks | ok | 3 | 3 | 4522.22 | 8072.49 | 8072.49 | 1.51 | 0 | 0 |
| mixed | postgres | medium | burst | on | label.create | ok | 2 | 1 | 8051.35 | 8051.35 | 8051.35 | 0.5 | 0 | 0 |
| comments | sqlite | medium | 200 | off | sync.changes | ok | 3 | 31 | 2434.31 | 8009.98 | 8134.46 | 15.59 | 0 | 0 |
| mixed | postgres | medium | 50 | on | admin.webhooks | ok | 2 | 1 | 6998.21 | 7995.61 | 7995.61 | 0.51 | 0 | 0 |
| mixed | postgres | medium | burst | on | issue.groups | ok | 3 | 4 | 4415.59 | 7990.12 | 7990.12 | 2.02 | 0 | 0 |
| mixed | sqlite | small | burst | on | workflow.runs | ok | 3 | 4 | 3922.9 | 7953.19 | 7953.19 | 2.01 | 0 | 0 |
| inbox | sqlite | medium | burst | on | issue.list | ok | 3 | 96 | 2839.28 | 7914.41 | 8566.04 | 48.52 | 0 | 0 |
| issues | sqlite | medium | 200 | off | issue.detail | ok | 3 | 53 | 2042.74 | 7893.13 | 8755.45 | 26.77 | 33 | 0 |
| mixed | sqlite | medium | 50 | on | apikey.create | ok | 1 | 1 | 7887.55 | 7887.55 | 7887.55 | 0.5 | 0 | 0 |
| mixed | postgres | medium | 200 | off | view.create | ok | 1 | 2 | 5510.91 | 7843.17 | 7843.17 | 1.02 | 2 | 0 |
| api-sdk-mcp | sqlite | medium | burst | off | notifications | ok | 3 | 17 | 2354.83 | 7796.98 | 7796.98 | 8.74 | 0 | 0 |
| session | sqlite | medium | burst | off | document.detail | ok | 3 | 23 | 6996.86 | 7791.56 | 7791.56 | 11.57 | 0 | 0 |
| mixed | postgres | small | 200 | on | project.update | ok | 3 | 4 | 6812.14 | 7786.27 | 7786.27 | 2.01 | 1 | 0 |
| documents-api | postgres | small | 50 | off | document.create | ok | 3 | 7 | 3780.63 | 7773.66 | 7773.66 | 3.51 | 0 | 0 |
| documents-api | sqlite | medium | burst | on | issue.list | ok | 3 | 31 | 401.96 | 7733.4 | 7752.3 | 15.59 | 0 | 0 |
| documents-api | postgres | small | burst | off | document.delete | ok | 2 | 1 | 7732.96 | 7732.96 | 7732.96 | 0.5 | 0 | 0 |
| integrations | sqlite | medium | 50 | on | search | ok | 3 | 3 | 5893.32 | 7718.74 | 7718.74 | 1.5 | 0 | 0 |
| realtime | postgres | small | 50 | off | project.update | ok | 3 | 7 | 4785.3 | 7715.75 | 7715.75 | 3.55 | 0 | 0 |
| documents-api | sqlite | medium | 50 | off | search | ok | 3 | 7 | 1209.91 | 7706.97 | 7706.97 | 3.52 | 0 | 0 |
| mixed | sqlite | medium | 200 | on | search | ok | 3 | 12 | 5357.89 | 7703.36 | 7703.36 | 6.05 | 0 | 0 |
| session | sqlite | medium | burst | off | project.list | ok | 3 | 22 | 7200.19 | 7701.77 | 7701.77 | 11.06 | 0 | 0 |
| session | sqlite | medium | burst | off | search | ok | 3 | 8 | 3791.17 | 7681.49 | 7681.49 | 4.02 | 0 | 0 |
| integrations | postgres | small | 200 | on | admin.webhooks | ok | 3 | 99 | 4015.28 | 7680.02 | 7846.62 | 49.74 | 0 | 0 |
| issues | postgres | medium | burst | off | issue.create | ok | 3 | 2 | 5596.36 | 7677.42 | 7677.42 | 1.03 | 0 | 0 |
| mixed | sqlite | medium | 200 | on | label.create | ok | 3 | 2 | 5296.39 | 7598.92 | 7598.92 | 1.01 | 1 | 0 |
| projects | sqlite | medium | 200 | on | issue.groups | ok | 3 | 40 | 4163.24 | 7597.08 | 8506.74 | 20.1 | 0 | 0 |
| inbox | sqlite | medium | 50 | off | search | ok | 3 | 8 | 478.72 | 7550.77 | 7550.77 | 4.01 | 0 | 0 |
| mixed | sqlite | small | burst | on | loop.list | ok | 3 | 7 | 902.32 | 7541.45 | 7541.45 | 3.52 | 0 | 0 |
| integrations | postgres | small | burst | on | admin.webhooks | ok | 3 | 96 | 4416.49 | 7512.09 | 7855.04 | 48.35 | 0 | 0 |
| issues | postgres | medium | burst | off | issue.comment | ok | 3 | 14 | 5602.19 | 7501.75 | 7501.75 | 7.18 | 4 | 0 |
| documents-api | sqlite | medium | burst | on | document.delete | ok | 2 | 1 | 7499.27 | 7499.27 | 7499.27 | 0.5 | 0 | 0 |
| projects | postgres | medium | burst | on | issue.groups | ok | 3 | 31 | 5999.67 | 7475.03 | 7566.33 | 16.16 | 0 | 0 |
| issues | postgres | medium | burst | off | issue.update | ok | 3 | 34 | 5274.84 | 7469.04 | 7469.04 | 17.44 | 15 | 0 |
| issues | postgres | medium | 200 | on | issue.update | ok | 3 | 25 | 5163.97 | 7455.69 | 7492.66 | 13.23 | 11 | 0 |
| comments | sqlite | medium | burst | on | issue.update | ok | 3 | 73 | 117.53 | 7430.95 | 8345.77 | 36.74 | 55 | 0 |
| mixed | postgres | medium | 50 | on | apikey.create | ok | 1 | 1 | 7422.49 | 7422.49 | 7422.49 | 0.51 | 1 | 0 |
| documents-api | sqlite | medium | burst | off | sync.changes | ok | 3 | 24 | 1958.17 | 7412.45 | 8043.01 | 12.08 | 0 | 0 |
| mixed | sqlite | medium | 200 | on | issue.list | ok | 3 | 57 | 4420.52 | 7410.04 | 7476.57 | 28.7 | 0 | 0 |
| mixed | postgres | medium | 200 | on | view.create | ok | 3 | 2 | 2563.9 | 7390.43 | 7390.43 | 1.01 | 1 | 0 |
| mixed | sqlite | medium | 200 | on | admin.webhooks | ok | 3 | 2 | 4995.13 | 7388.43 | 7388.43 | 1.01 | 0 | 0 |
| mixed | sqlite | medium | burst | on | issue.update | ok | 3 | 22 | 1760.97 | 7337.46 | 7337.46 | 11.06 | 13 | 0 |
| mixed | postgres | small | 200 | on | loop.list | ok | 3 | 7 | 895.4 | 7278.31 | 7278.31 | 3.56 | 0 | 0 |
| integrations | postgres | medium | burst | on | search | ok | 3 | 14 | 5056.15 | 7273.02 | 7273.02 | 7.06 | 0 | 0 |
| mixed | sqlite | medium | burst | on | issue.create | ok | 3 | 3 | 5554.61 | 7268.28 | 7268.28 | 1.51 | 1 | 0 |
| mixed | postgres | small | burst | on | project.update | ok | 3 | 7 | 407.24 | 7258.26 | 7258.26 | 3.52 | 6 | 0 |
| issues | sqlite | medium | burst | off | search | ok | 3 | 18 | 4343.82 | 7241.55 | 7241.55 | 9.05 | 0 | 0 |
| documents-api | sqlite | medium | burst | off | issue.list | ok | 3 | 24 | 2409.27 | 7193.3 | 7448.54 | 12.08 | 0 | 0 |
| issues | postgres | medium | 200 | on | issue.comment | ok | 3 | 9 | 5627.01 | 7140.93 | 7140.93 | 4.53 | 3 | 0 |
| issues | postgres | medium | 200 | on | issue.create | ok | 3 | 8 | 6080.17 | 7137.59 | 7137.59 | 4.23 | 0 | 0 |
| search | sqlite | medium | 50 | off | sync.changes | ok | 3 | 6 | 1730.44 | 7112.73 | 7112.73 | 3.01 | 1 | 0 |
| mixed | postgres | medium | burst | on | issue.list | ok | 3 | 48 | 3265.9 | 7077.33 | 7656.8 | 24.19 | 0 | 0 |
| api-sdk-mcp | postgres | medium | burst | off | sync.changes | ok | 3 | 15 | 4622.9 | 7072.19 | 7072.19 | 7.58 | 0 | 0 |
| mixed | postgres | medium | 200 | on | loop.settings.update | ok | 1 | 1 | 7071.12 | 7071.12 | 7071.12 | 0.5 | 1 | 0 |
| issues | postgres | medium | burst | off | issue.delete.create | ok | 3 | 7 | 6452.49 | 7065.71 | 7065.71 | 3.59 | 0 | 0 |
| inbox | postgres | medium | 200 | off | search | ok | 3 | 21 | 6339.27 | 7060.9 | 7110.76 | 10.74 | 3 | 0 |
| mixed | postgres | small | 200 | on | workflow.runs | ok | 3 | 3 | 1129.76 | 7055.43 | 7055.43 | 1.53 | 0 | 0 |
| comments | postgres | medium | burst | on | issue.update | ok | 3 | 48 | 3680.34 | 7039.26 | 7062.02 | 24.24 | 20 | 0 |
| mixed | postgres | medium | burst | on | document.create | ok | 2 | 1 | 5411.12 | 6988.13 | 6988.13 | 0.5 | 0 | 0 |
| issues | sqlite | medium | 200 | off | issue.history | ok | 3 | 10 | 2396.96 | 6945.57 | 6945.57 | 5.06 | 7 | 0 |
| search | postgres | medium | 200 | off | notifications | ok | 3 | 12 | 1836.12 | 6944.74 | 6944.74 | 6.17 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | burst | on | sync.changes | ok | 3 | 30 | 6021.55 | 6937.5 | 6969.44 | 15.1 | 0 | 0 |
| integrations | sqlite | medium | burst | off | issue.list | ok | 3 | 22 | 3958.02 | 6921.75 | 7855.42 | 11.19 | 0 | 0 |
| mixed | postgres | medium | 50 | off | document.detail | ok | 2 | 1 | 6546.69 | 6921.53 | 6921.53 | 0.5 | 0 | 0 |
| inbox | sqlite | medium | burst | off | issue.list | ok | 3 | 34 | 2655.9 | 6913.87 | 7834.6 | 17.11 | 0 | 0 |
| documents-api | sqlite | small | burst | off | search | ok | 3 | 25 | 4937.51 | 6911.11 | 6928.03 | 12.56 | 0 | 0 |
| projects | sqlite | small | 200 | off | project.update | ok | 3 | 21 | 5949.45 | 6898.37 | 6898.37 | 10.54 | 0 | 0 |
| mixed | postgres | medium | 50 | off | admin.oauth-apps | ok | 3 | 1 | 6889.44 | 6889.44 | 6889.44 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | 200 | off | issue.groups | ok | 3 | 6 | 2654.81 | 6886.85 | 6886.85 | 3.03 | 0 | 0 |
| projects | postgres | medium | burst | on | issue.list | ok | 3 | 39 | 5696.33 | 6867.13 | 7407.72 | 19.7 | 0 | 0 |
| session | postgres | medium | 200 | off | page.bootstrap | ok | 3 | 88 | 4945.5 | 6857.81 | 7519.18 | 44.32 | 0 | 0 |
| mixed | postgres | medium | 50 | off | admin.webhooks | ok | 2 | 1 | 3019.45 | 6857 | 6857 | 0.51 | 0 | 0 |
| mixed | postgres | medium | 200 | on | issue.update | ok | 3 | 15 | 4623.11 | 6832.31 | 6832.31 | 7.6 | 5 | 0 |
| projects | postgres | medium | burst | on | project.list | ok | 3 | 51 | 5300.24 | 6820.68 | 7054.08 | 26.59 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 200 | off | notifications | ok | 3 | 27 | 1995.56 | 6795.88 | 7164.98 | 13.72 | 0 | 0 |
| integrations | sqlite | medium | 10 | on | issue.detail | ok | 1 | 1 | 6775 | 6775 | 6775 | 0.5 | 1 | 0 |
| mixed | sqlite | medium | burst | on | project.update | ok | 3 | 2 | 6770.7 | 6770.7 | 6770.7 | 1.01 | 0 | 0 |
| mixed | postgres | medium | 200 | on | search | ok | 3 | 8 | 6008.72 | 6770.26 | 6770.26 | 4.05 | 0 | 0 |
| api-sdk-mcp | sqlite | small | burst | off | project.list | ok | 3 | 35 | 6549.5 | 6732.36 | 6830.55 | 17.59 | 0 | 0 |
| inbox | sqlite | medium | burst | off | issue.detail | ok | 3 | 39 | 1704.72 | 6728.12 | 7115.01 | 19.62 | 16 | 0 |
| issues | postgres | medium | 200 | on | issue.delete.create | ok | 3 | 4 | 5380.99 | 6721.42 | 6721.42 | 2.01 | 0 | 0 |
| api-sdk-mcp | sqlite | small | burst | off | document.detail | ok | 3 | 23 | 6554.46 | 6720.63 | 6741.49 | 11.56 | 0 | 0 |
| comments | sqlite | medium | burst | on | issue.comment | ok | 3 | 183 | 219.7 | 6686.94 | 6741.88 | 91.99 | 95 | 0 |
| projects | sqlite | small | 200 | off | project.list | ok | 3 | 56 | 5924.9 | 6672.79 | 6882.29 | 28.2 | 0 | 0 |
| integrations | sqlite | medium | burst | off | notifications | ok | 3 | 27 | 3361.67 | 6654.16 | 6816.08 | 13.73 | 0 | 0 |
| issues | sqlite | medium | 1 | off | issue.comment | ok | 1 | 1 | 6652.79 | 6652.79 | 6652.79 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | 10 | off | search | ok | 3 | 2 | 5884.17 | 6626.89 | 6626.89 | 1 | 0 | 0 |
| documents-api | postgres | small | 50 | off | document.detail | ok | 3 | 40 | 1545.54 | 6626.36 | 7386.79 | 20.06 | 0 | 0 |
| integrations | sqlite | medium | 200 | off | notifications | ok | 3 | 27 | 1608.07 | 6626.29 | 7811.41 | 13.83 | 0 | 0 |
| mixed | postgres | medium | 200 | on | issue.create | ok | 3 | 2 | 4681.24 | 6617.13 | 6617.13 | 1.01 | 0 | 0 |
| mixed | postgres | medium | 200 | off | issue.delete.create | ok | 2 | 3 | 6435.56 | 6610.56 | 6610.56 | 1.55 | 0 | 0 |
| integrations | sqlite | medium | 50 | on | issue.list | ok | 3 | 9 | 4279.57 | 6590.11 | 6590.11 | 4.51 | 0 | 0 |
| search | postgres | medium | 50 | off | issue.list | ok | 3 | 7 | 2919.43 | 6587.38 | 6587.38 | 3.57 | 0 | 0 |
| documents-api | postgres | medium | 200 | off | search | ok | 3 | 21 | 5907.2 | 6575.33 | 15032.4 | 10.59 | 6 | 0 |
| mixed | postgres | medium | 50 | off | workflow.runs | ok | 2 | 1 | 3013.58 | 6566.81 | 6566.81 | 0.5 | 0 | 0 |
| mixed | postgres | medium | 50 | off | loop.settings | ok | 1 | 1 | 6543.57 | 6543.57 | 6543.57 | 0.5 | 0 | 0 |
| mixed | mysql | small | 50 | off | account.settings | ok | 1 | 2 | 14.09 | 6531.32 | 6531.32 | 1.01 | 0 | 0 |
| issues | sqlite | medium | 200 | off | sync.changes | ok | 3 | 12 | 2630.5 | 6517.04 | 6517.04 | 6.07 | 1 | 0 |
| integrations | sqlite | medium | burst | on | issue.detail | ok | 2 | 3 | 821.26 | 6512.74 | 6512.74 | 1.51 | 3 | 0 |
| mixed | sqlite | medium | burst | on | issue.delete.create | ok | 2 | 3 | 6355.76 | 6511.28 | 6511.28 | 1.51 | 1 | 0 |
| realtime | postgres | small | 200 | on | document.update | ok | 3 | 35 | 108.02 | 6505.68 | 7135.93 | 17.59 | 32 | 0 |
| mixed | postgres | small | 200 | off | issue.update | ok | 3 | 28 | 2818.24 | 6502.17 | 6703.45 | 14.08 | 1 | 0 |
| integrations | postgres | small | burst | on | workflow.run | ok | 3 | 17 | 5067.14 | 6492.2 | 6492.2 | 8.56 | 13 | 0 |
| mixed | postgres | medium | burst | on | issue.create | ok | 3 | 2 | 6437.76 | 6476.95 | 6476.95 | 1.01 | 0 | 0 |
| mixed | postgres | small | burst | on | label.create | ok | 2 | 2 | 5931.61 | 6450.28 | 6450.28 | 1.01 | 0 | 0 |
| comments | postgres | medium | burst | on | issue.comment | ok | 3 | 94 | 3403.06 | 6407.62 | 6483.22 | 47.51 | 37 | 0 |
| inbox | postgres | medium | 50 | on | search | ok | 3 | 13 | 1500.31 | 6405.05 | 6405.05 | 6.52 | 0 | 0 |
| mixed | postgres | small | 200 | off | page.bootstrap | ok | 3 | 1 | 6390.89 | 6390.89 | 6390.89 | 0.51 | 0 | 0 |
| mixed | postgres | medium | 50 | off | page.bootstrap | ok | 2 | 1 | 6387 | 6387 | 6387 | 0.5 | 0 | 0 |
| mixed | postgres | medium | 50 | off | account.settings | ok | 3 | 1 | 6380.15 | 6380.15 | 6380.15 | 0.5 | 1 | 0 |
| mixed | postgres | small | burst | on | view.create | ok | 3 | 2 | 5193.81 | 6370.9 | 6370.9 | 1.01 | 1 | 0 |
| mixed | sqlite | small | 200 | on | label.create | ok | 1 | 7 | 5186.17 | 6363.78 | 6363.78 | 3.51 | 4 | 0 |
| mixed | postgres | medium | burst | off | loop.settings | ok | 3 | 1 | 6358.59 | 6358.59 | 6358.59 | 0.52 | 1 | 0 |
| projects | sqlite | small | burst | off | project.update | ok | 3 | 27 | 5905.27 | 6358.11 | 6373.97 | 13.57 | 0 | 0 |
| mixed | sqlite | medium | 50 | off | project.update | ok | 3 | 1 | 2877.66 | 6356.94 | 6356.94 | 0.5 | 0 | 0 |
| integrations | postgres | medium | 50 | on | workflow.run | ok | 3 | 2 | 5221.27 | 6354.47 | 6354.47 | 1.01 | 1 | 0 |
| mixed | sqlite | medium | 200 | on | apikey.create | ok | 2 | 1 | 6351.84 | 6351.84 | 6351.84 | 0.5 | 0 | 0 |
| mixed | postgres | small | 200 | on | label.create | ok | 3 | 1 | 5236.38 | 6329.15 | 6329.15 | 0.51 | 1 | 0 |
| mixed | postgres | medium | burst | on | view.create | ok | 2 | 1 | 6324.88 | 6324.88 | 6324.88 | 0.5 | 1 | 0 |
| documents-api | sqlite | medium | 200 | on | issue.list | ok | 3 | 29 | 544 | 6297.87 | 7346.72 | 14.58 | 0 | 0 |
| mixed | sqlite | medium | burst | off | apikey.issue.list | ok | 3 | 6 | 2391.79 | 6291.54 | 6291.54 | 3.02 | 0 | 0 |
| inbox | sqlite | small | burst | off | search | ok | 3 | 26 | 2858.19 | 6288.2 | 6888.55 | 13.06 | 0 | 0 |
| projects | postgres | small | burst | on | project.update | ok | 3 | 50 | 5311.78 | 6279.34 | 6688.59 | 25.18 | 35 | 0 |
| projects | sqlite | small | burst | off | project.list | ok | 3 | 87 | 5666.78 | 6240.21 | 6483.29 | 43.73 | 0 | 0 |
| documents-api | postgres | small | 200 | on | document.update | ok | 3 | 77 | 393.97 | 6227.25 | 6985.08 | 38.71 | 74 | 0 |
| mixed | mysql | small | 50 | off | label.create | ok | 1 | 1 | 6193.24 | 6193.24 | 6193.24 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 200 | off | document.detail | ok | 3 | 5 | 5834.57 | 6175.15 | 6175.15 | 2.51 | 0 | 0 |
| realtime | postgres | medium | 200 | on | project.update | ok | 3 | 32 | 1192.88 | 6149.55 | 6358.76 | 16.65 | 26 | 0 |
| mixed | sqlite | medium | burst | off | loop.list | ok | 3 | 3 | 3480.82 | 6140.82 | 6140.82 | 1.51 | 0 | 0 |
| search | sqlite | small | 50 | off | document.detail | ok | 3 | 5 | 5802.21 | 6130.56 | 6130.56 | 2.5 | 0 | 0 |
| mixed | sqlite | small | 200 | off | project.list | ok | 3 | 8 | 5475.73 | 6107.83 | 6107.83 | 4.03 | 0 | 0 |
| documents-api | sqlite | small | 200 | off | document.update | ok | 3 | 40 | 5072.46 | 6105.45 | 6132.57 | 20.12 | 34 | 0 |
| comments | sqlite | medium | burst | on | search | ok | 3 | 32 | 3505 | 6095.73 | 6582.08 | 16.1 | 0 | 0 |
| projects | postgres | medium | burst | on | notifications | ok | 3 | 16 | 4230.85 | 6094.13 | 6094.13 | 8.06 | 0 | 0 |
| search | postgres | medium | 10 | on | search | ok | 3 | 12 | 974.46 | 6088.47 | 6088.47 | 6.01 | 0 | 0 |
| mixed | sqlite | medium | 50 | off | admin.webhooks | ok | 2 | 1 | 6084.18 | 6084.18 | 6084.18 | 0.5 | 0 | 0 |
| integrations | postgres | medium | 50 | off | search | ok | 3 | 3 | 6022.11 | 6066.43 | 6066.43 | 1.54 | 0 | 0 |
| documents-api | postgres | small | 200 | on | document.create | ok | 3 | 31 | 5143.71 | 6053.76 | 6349.92 | 15.61 | 21 | 0 |
| inbox | sqlite | medium | 200 | on | search | ok | 3 | 31 | 2782.42 | 6031.44 | 7305.04 | 15.59 | 0 | 0 |
| mixed | sqlite | small | 200 | off | project.update | ok | 3 | 4 | 5780.66 | 6016.98 | 6016.98 | 2.01 | 0 | 0 |
| mixed | sqlite | small | 200 | off | admin.webhooks | ok | 2 | 1 | 5879.31 | 6012.31 | 6012.31 | 0.5 | 0 | 0 |
| search | sqlite | small | 50 | off | search | ok | 3 | 41 | 5448.91 | 5999.26 | 6181.69 | 20.52 | 0 | 0 |
| mixed | sqlite | small | 200 | off | account.settings | ok | 3 | 3 | 5760.63 | 5981.02 | 5981.02 | 1.51 | 0 | 0 |
| documents-api | sqlite | medium | burst | on | sync.changes | ok | 3 | 29 | 5595.97 | 5976.16 | 6781.61 | 14.61 | 0 | 0 |
| documents-api | sqlite | small | 200 | off | document.create | ok | 3 | 16 | 4740.62 | 5975.05 | 6067.13 | 8.03 | 0 | 0 |
| projects | sqlite | medium | 50 | on | project.update | ok | 3 | 10 | 4478.14 | 5947.79 | 5947.79 | 5.02 | 0 | 0 |
| projects | postgres | small | 200 | on | project.update | ok | 3 | 36 | 5076.42 | 5944.97 | 6322.44 | 18.1 | 15 | 0 |
| mixed | sqlite | medium | 200 | on | view.create | ok | 1 | 1 | 5940.48 | 5940.48 | 5940.48 | 0.5 | 0 | 0 |
| mixed | postgres | small | burst | on | document.create | ok | 3 | 3 | 1626.51 | 5938.92 | 5938.92 | 1.52 | 2 | 0 |
| issues | postgres | medium | burst | off | page.bootstrap | ok | 3 | 9 | 5532.06 | 5936.16 | 5936.16 | 4.59 | 0 | 0 |
| documents-api | postgres | small | burst | on | document.update | ok | 3 | 92 | 510.11 | 5929.16 | 7292.45 | 46.37 | 88 | 0 |
| mixed | sqlite | small | 200 | off | admin.oauth-apps | ok | 3 | 2 | 4945.46 | 5929.08 | 5929.08 | 1 | 0 | 0 |
| mixed | sqlite | medium | burst | off | issue.detail | ok | 3 | 55 | 2467.16 | 5909.21 | 9476.62 | 27.66 | 34 | 0 |
| projects | sqlite | small | 200 | off | search | ok | 3 | 13 | 5415.65 | 5909.09 | 5909.09 | 6.55 | 0 | 0 |
| session | postgres | medium | burst | off | page.bootstrap | ok | 3 | 111 | 4022.93 | 5879.97 | 6670.04 | 55.95 | 0 | 0 |
| mixed | sqlite | small | 200 | off | label.create | ok | 3 | 2 | 5388.36 | 5879.31 | 5879.31 | 1 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 10 | on | search | ok | 3 | 7 | 1103.79 | 5877.07 | 5877.07 | 3.51 | 0 | 0 |
| projects | postgres | medium | burst | on | project.detail | ok | 3 | 55 | 4303.05 | 5872.18 | 6470.6 | 28.68 | 0 | 0 |
| documents-api | sqlite | small | 200 | off | document.detail | ok | 3 | 96 | 4966.17 | 5866.16 | 5997.44 | 48.17 | 8 | 0 |
| mixed | postgres | medium | 200 | on | issue.comment | ok | 3 | 6 | 4289 | 5839.24 | 5839.24 | 3.04 | 2 | 0 |
| mixed | sqlite | small | burst | off | project.update | ok | 3 | 6 | 5284.44 | 5826.76 | 5826.76 | 3.01 | 0 | 0 |
| projects | postgres | medium | 200 | on | project.list | ok | 3 | 62 | 4448.2 | 5819.83 | 6221.16 | 31.2 | 0 | 0 |
| inbox | sqlite | medium | 200 | off | issue.list | ok | 3 | 39 | 1030.5 | 5809.62 | 6193.01 | 19.59 | 0 | 0 |
| issues | postgres | medium | burst | on | sync.changes | ok | 3 | 18 | 5003.42 | 5789.41 | 5911.13 | 9.34 | 0 | 0 |
| projects | sqlite | medium | burst | off | issue.list | ok | 3 | 48 | 1534.09 | 5787.29 | 7056.59 | 24.15 | 0 | 0 |
| mixed | sqlite | small | burst | off | project.list | ok | 3 | 11 | 5322.9 | 5784.12 | 5784.12 | 5.53 | 0 | 0 |
| mixed | postgres | small | 200 | off | issue.comment | ok | 3 | 6 | 3282.8 | 5772.39 | 5772.39 | 3.02 | 0 | 0 |
| mixed | sqlite | small | 200 | off | document.update | ok | 3 | 3 | 5328.52 | 5771.77 | 5771.77 | 1.51 | 3 | 0 |
| mixed | sqlite | small | 200 | off | view.create | ok | 3 | 1 | 5753.14 | 5770.67 | 5770.67 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 200 | off | loop.settings | ok | 3 | 1 | 5765.42 | 5765.42 | 5765.42 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | 200 | on | issue.detail | ok | 3 | 66 | 2891.82 | 5739.63 | 7539.09 | 33.26 | 43 | 0 |
| documents-api | postgres | small | burst | on | document.create | ok | 3 | 45 | 5183.34 | 5735.87 | 6381.07 | 22.68 | 35 | 0 |
| projects | postgres | medium | 50 | on | project.update | ok | 3 | 10 | 5193.22 | 5733.19 | 5733.19 | 5.02 | 4 | 0 |
| mixed | sqlite | small | 200 | off | workflow.runs | ok | 3 | 4 | 4832.51 | 5731.06 | 5731.06 | 2.01 | 0 | 0 |
| mixed | postgres | medium | burst | on | loop.list | ok | 3 | 1 | 5721.27 | 5721.27 | 5721.27 | 0.51 | 0 | 0 |
| mixed | sqlite | medium | 50 | on | page.bootstrap | ok | 1 | 1 | 5716.43 | 5716.43 | 5716.43 | 0.5 | 0 | 0 |
| projects | sqlite | medium | burst | on | project.list | ok | 3 | 83 | 4131.31 | 5704.13 | 6298.87 | 41.78 | 15 | 0 |
| issues | postgres | medium | burst | on | issue.groups | ok | 3 | 17 | 5132.83 | 5703.52 | 5703.52 | 9.08 | 0 | 0 |
| comments | postgres | medium | 200 | off | issue.update | ok | 3 | 52 | 2351.99 | 5699.33 | 5782.53 | 26.23 | 24 | 0 |
| mixed | sqlite | small | burst | off | team.settings | ok | 3 | 5 | 5212.25 | 5699.08 | 5699.08 | 2.51 | 0 | 0 |
| integrations | sqlite | medium | 10 | on | project.list | ok | 3 | 2 | 3822.41 | 5696.5 | 5696.5 | 1 | 0 | 0 |
| documents-api | sqlite | medium | 200 | on | sync.changes | ok | 3 | 25 | 5199.84 | 5693.86 | 5789.28 | 12.56 | 0 | 0 |
| inbox | sqlite | medium | 200 | off | issue.detail | ok | 3 | 45 | 759.22 | 5691.25 | 6550.99 | 22.61 | 20 | 0 |
| mixed | sqlite | small | burst | off | loop.settings | ok | 3 | 1 | 5688.29 | 5688.29 | 5688.29 | 0.5 | 0 | 0 |
| mixed | sqlite | small | burst | off | label.create | ok | 3 | 1 | 5674.29 | 5674.29 | 5674.29 | 0.5 | 0 | 0 |
| projects | postgres | medium | 200 | on | issue.groups | ok | 3 | 34 | 4769.91 | 5671.11 | 6716.91 | 17.14 | 0 | 0 |
| issues | sqlite | medium | 200 | on | issue.delete.create | ok | 3 | 8 | 4588.88 | 5660.67 | 5660.67 | 4.02 | 3 | 0 |
| mixed | sqlite | small | burst | off | admin.webhooks | ok | 2 | 3 | 5203.95 | 5656.43 | 5656.43 | 1.51 | 0 | 0 |
| realtime | postgres | small | 200 | on | project.update | ok | 3 | 28 | 5038.35 | 5653.28 | 6065.16 | 14.09 | 15 | 0 |
| documents-api | postgres | small | burst | on | document.delete | ok | 3 | 1 | 5640.45 | 5640.45 | 5640.45 | 0.5 | 1 | 0 |
| mixed | sqlite | small | burst | off | workflow.runs | ok | 3 | 3 | 5633.67 | 5633.67 | 5633.67 | 1.51 | 0 | 0 |
| integrations | postgres | small | 200 | on | workflow.run | ok | 3 | 19 | 5048.21 | 5617.4 | 5617.4 | 9.55 | 15 | 0 |
| comments | postgres | medium | 200 | off | issue.comment | ok | 3 | 117 | 2949.88 | 5614.32 | 5697.65 | 59.01 | 59 | 0 |
| issues | sqlite | medium | 200 | on | issue.create | ok | 3 | 8 | 4510.48 | 5613.68 | 5613.68 | 4.02 | 1 | 0 |
| mixed | sqlite | small | burst | off | admin.api-keys | ok | 3 | 4 | 5222.02 | 5613.1 | 5613.1 | 2.01 | 0 | 0 |
| session | postgres | medium | 200 | on | search | ok | 3 | 6 | 3791.17 | 5591.03 | 5591.03 | 3.09 | 0 | 0 |
| issues | postgres | medium | burst | on | issue.list | ok | 3 | 41 | 4373 | 5586.9 | 5864.41 | 21.36 | 0 | 0 |
| api-sdk-mcp | postgres | medium | burst | on | sync.changes | ok | 3 | 14 | 4511.25 | 5571.72 | 5571.72 | 7.07 | 0 | 0 |
| projects | postgres | medium | 200 | on | issue.list | ok | 3 | 38 | 4419.06 | 5567.62 | 5732.1 | 19.15 | 0 | 0 |
| search | postgres | small | burst | on | search | ok | 3 | 261 | 2054.35 | 5561.23 | 8002.76 | 131.34 | 0 | 0 |
| projects | sqlite | small | burst | on | project.update | ok | 3 | 32 | 4210.21 | 5559.22 | 6202.29 | 16.09 | 7 | 0 |
| mixed | sqlite | small | 200 | off | team.settings | ok | 3 | 5 | 5548.63 | 5548.63 | 5548.63 | 2.51 | 0 | 0 |
| mixed | sqlite | small | burst | off | admin.oauth-apps | ok | 3 | 3 | 5285.68 | 5548.31 | 5548.31 | 1.51 | 0 | 0 |
| mixed | postgres | medium | 50 | off | view.create | ok | 1 | 1 | 5533.1 | 5533.1 | 5533.1 | 0.5 | 1 | 0 |
| session | postgres | medium | burst | on | search | ok | 3 | 5 | 5155.43 | 5517.91 | 5517.91 | 2.57 | 0 | 0 |
| mixed | postgres | small | 200 | on | page.bootstrap | ok | 3 | 4 | 2464.55 | 5508.4 | 5508.4 | 2.04 | 1 | 0 |
| mixed | sqlite | small | burst | off | document.update | ok | 3 | 4 | 5180.23 | 5505.58 | 5505.58 | 2.01 | 4 | 0 |
| mixed | sqlite | small | 200 | off | page.bootstrap | ok | 3 | 2 | 5425.09 | 5502.25 | 5502.25 | 1.01 | 0 | 0 |
| integrations | postgres | small | 50 | on | workflow.run | ok | 3 | 6 | 4253.36 | 5498.33 | 5498.33 | 3.01 | 2 | 0 |
| integrations | sqlite | medium | 50 | on | project.list | ok | 3 | 7 | 4085.45 | 5491.76 | 5491.76 | 3.51 | 0 | 0 |
| issues | postgres | medium | 200 | off | page.bootstrap | ok | 3 | 9 | 4498.15 | 5487.48 | 5487.48 | 4.55 | 0 | 0 |
| mixed | sqlite | small | 200 | off | apikey.create | ok | 2 | 1 | 5267.32 | 5486.65 | 5486.65 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | burst | on | label.create | ok | 2 | 1 | 5264.52 | 5485.97 | 5485.97 | 0.5 | 0 | 0 |
| session | sqlite | small | burst | on | page.bootstrap | ok | 3 | 181 | 1215.3 | 5472.67 | 5905.82 | 90.95 | 89 | 0 |
| mixed | sqlite | small | burst | off | document.detail | ok | 3 | 11 | 5180.75 | 5468.19 | 5468.19 | 5.53 | 0 | 0 |
| documents-api | sqlite | medium | burst | on | document.detail | ok | 3 | 126 | 2689.36 | 5466.95 | 5901.97 | 63.47 | 0 | 0 |
| issues | sqlite | medium | burst | off | issue.groups | ok | 3 | 32 | 1079.95 | 5465.26 | 5510.61 | 16.11 | 0 | 0 |
| issues | sqlite | medium | burst | on | issue.create | ok | 3 | 8 | 4469.64 | 5462.1 | 5462.1 | 4.02 | 1 | 0 |
| mixed | sqlite | medium | 50 | on | view.create | ok | 3 | 1 | 5461.63 | 5461.63 | 5461.63 | 0.5 | 0 | 0 |
| realtime | postgres | medium | burst | on | project.update | ok | 3 | 66 | 89.56 | 5452.2 | 5824.81 | 33.34 | 61 | 0 |
| documents-api | postgres | small | 200 | on | document.delete | ok | 3 | 1 | 5445.03 | 5445.03 | 5445.03 | 0.5 | 1 | 0 |
| api-sdk-mcp | sqlite | small | 200 | off | document.detail | ok | 3 | 31 | 5199.11 | 5443.17 | 5559.49 | 15.56 | 0 | 0 |
| projects | sqlite | medium | 200 | off | issue.list | ok | 3 | 44 | 1563.53 | 5411.62 | 7135.39 | 22.12 | 0 | 0 |
| issues | sqlite | medium | burst | on | issue.delete.create | ok | 3 | 6 | 4499.6 | 5410.7 | 5410.7 | 3.02 | 0 | 0 |
| api-sdk-mcp | postgres | medium | burst | off | issue.list | ok | 3 | 45 | 4404 | 5409.26 | 7933.18 | 22.74 | 0 | 0 |
| inbox | sqlite | medium | 200 | on | issue.detail | ok | 3 | 61 | 1035.74 | 5403.01 | 6339.01 | 30.7 | 33 | 0 |
| comments | sqlite | small | 200 | off | issue.comment | ok | 3 | 84 | 5083.76 | 5386.55 | 5440.99 | 42.29 | 0 | 0 |
| documents-api | sqlite | small | burst | off | document.delete | ok | 1 | 1 | 5385.02 | 5385.02 | 5385.02 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | burst | off | issue.list | ok | 3 | 61 | 2814.22 | 5380.21 | 8878.01 | 30.68 | 0 | 0 |
| mixed | sqlite | small | 200 | off | document.create | ok | 2 | 2 | 5206.57 | 5376.63 | 5376.63 | 1 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 200 | off | project.list | ok | 3 | 36 | 5112.64 | 5370.03 | 5516.62 | 18.08 | 0 | 0 |
| search | sqlite | medium | 50 | off | notifications | ok | 3 | 3 | 1150.2 | 5368.51 | 5368.51 | 1.5 | 0 | 0 |
| api-sdk-mcp | postgres | medium | burst | on | document.detail | ok | 3 | 22 | 4806.33 | 5365.73 | 5425.1 | 11.09 | 1 | 0 |
| realtime | sqlite | small | 50 | on | project.update | ok | 3 | 14 | 3757.59 | 5357.18 | 5357.18 | 7.01 | 0 | 0 |
| mixed | postgres | small | burst | on | issue.delete | ok | 1 | 1 | 5352.4 | 5352.4 | 5352.4 | 0.5 | 1 | 0 |
| mixed | postgres | medium | 50 | off | admin.api-keys | ok | 2 | 1 | 5349.94 | 5349.94 | 5349.94 | 0.5 | 0 | 0 |
| api-sdk-mcp | sqlite | small | burst | off | search | ok | 3 | 32 | 4787.61 | 5343.21 | 5468.01 | 16.08 | 0 | 0 |
| comments | sqlite | small | 200 | off | issue.update | ok | 3 | 35 | 5100.06 | 5341.48 | 5433.49 | 17.65 | 0 | 0 |
| integrations | sqlite | small | burst | on | search | ok | 3 | 21 | 4573.39 | 5336.69 | 5482.2 | 10.59 | 0 | 0 |
| mixed | postgres | medium | 10 | on | project.update | ok | 1 | 1 | 5322.21 | 5322.21 | 5322.21 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | burst | off | issue.history | ok | 3 | 14 | 2156.59 | 5319.78 | 5319.78 | 7.04 | 5 | 0 |
| mixed | sqlite | small | burst | off | apikey.create | ok | 3 | 1 | 5311.78 | 5311.78 | 5311.78 | 0.5 | 0 | 0 |
| mixed | sqlite | small | burst | off | document.create | ok | 3 | 1 | 5192.79 | 5311.09 | 5311.09 | 0.5 | 0 | 0 |
| integrations | sqlite | medium | 10 | on | notifications | ok | 3 | 2 | 3475.32 | 5307.06 | 5307.06 | 1 | 0 | 0 |
| documents-api | postgres | medium | 200 | on | issue.list | ok | 3 | 29 | 4179.89 | 5303.6 | 5420.38 | 14.6 | 0 | 0 |
| issues | sqlite | small | burst | off | page.bootstrap | ok | 3 | 11 | 4550.58 | 5296.37 | 5296.37 | 5.53 | 0 | 0 |
| realtime | sqlite | medium | burst | off | project.update | ok | 3 | 32 | 4470.89 | 5289.02 | 5345.14 | 16.17 | 0 | 0 |
| mixed | postgres | small | 200 | on | apikey.revoke | ok | 1 | 1 | 5280.94 | 5280.94 | 5280.94 | 0.51 | 0 | 0 |
| inbox | sqlite | medium | 200 | off | notifications | ok | 3 | 191 | 1233.17 | 5278.34 | 6211.5 | 95.96 | 0 | 0 |
| mixed | sqlite | medium | burst | on | issue.list | ok | 3 | 71 | 1965.64 | 5274.76 | 5794.39 | 35.71 | 0 | 0 |
| mixed | sqlite | medium | burst | on | search | ok | 3 | 17 | 3603.84 | 5269.93 | 5269.93 | 8.55 | 0 | 0 |
| mixed | sqlite | medium | burst | on | issue.history | ok | 3 | 16 | 1559.24 | 5266.26 | 5272.83 | 8.05 | 8 | 0 |
| mixed | sqlite | medium | burst | on | apikey.create | ok | 2 | 1 | 5264.45 | 5264.45 | 5264.45 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | burst | on | issue.detail | ok | 3 | 80 | 1450.09 | 5258.19 | 5297.61 | 40.23 | 48 | 0 |
| mixed | postgres | medium | 10 | off | document.create | ok | 1 | 1 | 5248.99 | 5248.99 | 5248.99 | 0.5 | 0 | 0 |
| realtime | postgres | small | burst | on | project.update | ok | 3 | 38 | 40.49 | 5247.26 | 5353.31 | 19.12 | 26 | 0 |
| mixed | postgres | small | 200 | on | view.create | ok | 2 | 2 | 5190.11 | 5236.64 | 5236.64 | 1.02 | 1 | 0 |
| inbox | sqlite | medium | 200 | on | issue.list | ok | 3 | 59 | 1321.88 | 5230.92 | 7244.8 | 29.69 | 0 | 0 |
| mixed | postgres | medium | burst | on | team.settings | ok | 3 | 3 | 4816.78 | 5229.02 | 5229.02 | 1.52 | 0 | 0 |
| documents-api | sqlite | medium | 200 | off | issue.detail | ok | 3 | 13 | 1801.5 | 5220.8 | 5220.8 | 6.53 | 13 | 0 |
| projects | postgres | small | 50 | on | project.update | ok | 3 | 15 | 2085.15 | 5206.98 | 5206.98 | 7.53 | 0 | 0 |
| issues | sqlite | medium | burst | on | issue.update | ok | 3 | 40 | 1550.47 | 5202.54 | 5388.14 | 20.11 | 27 | 0 |
| documents-api | sqlite | small | burst | off | sync.changes | ok | 3 | 34 | 2502.82 | 5196.88 | 5890.84 | 17.08 | 1 | 0 |
| documents-api | sqlite | medium | 200 | off | issue.list | ok | 3 | 23 | 3091.63 | 5182.66 | 8130.33 | 11.56 | 0 | 0 |
| integrations | sqlite | small | burst | on | issue.list | ok | 3 | 35 | 1767.09 | 5179.85 | 5331.01 | 17.72 | 0 | 0 |
| documents-api | sqlite | small | burst | off | issue.detail | ok | 3 | 17 | 3078.39 | 5163.8 | 5163.8 | 8.54 | 0 | 0 |
| mixed | sqlite | small | burst | off | account.settings | ok | 3 | 4 | 5004.6 | 5157.28 | 5157.28 | 2.01 | 0 | 0 |
| realtime | sqlite | medium | burst | off | document.update | ok | 3 | 36 | 4246 | 5156.85 | 5296.23 | 18.23 | 35 | 0 |
| mixed | sqlite | medium | 200 | on | loop.settings.update | ok | 1 | 1 | 5154.61 | 5154.61 | 5154.61 | 0.5 | 1 | 0 |
| projects | sqlite | small | 200 | off | issue.list | ok | 3 | 44 | 1349.5 | 5147.62 | 5612.11 | 22.16 | 0 | 0 |
| projects | sqlite | small | 200 | on | project.update | ok | 3 | 26 | 3913.55 | 5127.13 | 5307.07 | 13.05 | 6 | 0 |
| issues | sqlite | medium | 200 | on | issue.update | ok | 3 | 45 | 962.87 | 5102.24 | 5626.81 | 22.64 | 33 | 0 |
| documents-api | sqlite | small | burst | off | issue.list | ok | 3 | 24 | 2774.94 | 5100.2 | 5310.73 | 12.06 | 0 | 0 |
| documents-api | postgres | small | 50 | on | document.create | ok | 3 | 11 | 5015.62 | 5098.88 | 5098.88 | 5.54 | 6 | 0 |
| mixed | postgres | medium | 10 | off | project.update | ok | 1 | 1 | 5098.31 | 5098.31 | 5098.31 | 0.5 | 1 | 0 |
| mixed | postgres | medium | burst | on | sync.changes | ok | 3 | 14 | 4021.81 | 5091.45 | 5091.45 | 7.06 | 0 | 0 |
| comments | postgres | medium | 200 | on | issue.update | ok | 3 | 48 | 1270.63 | 5089.54 | 5177.74 | 24.37 | 23 | 0 |
| documents-api | postgres | small | 50 | on | document.update | ok | 3 | 30 | 101.35 | 5078.55 | 5256.14 | 15.13 | 29 | 0 |
| documents-api | postgres | medium | 200 | on | sync.changes | ok | 3 | 30 | 3407.08 | 5071.53 | 5098.82 | 15.1 | 2 | 0 |
| mixed | sqlite | small | 200 | off | view.delete | ok | 1 | 1 | 5069.73 | 5069.73 | 5069.73 | 0.5 | 0 | 0 |
| realtime | postgres | medium | 50 | on | project.update | ok | 3 | 7 | 2227.67 | 5063.73 | 5063.73 | 3.58 | 1 | 0 |
| mixed | postgres | medium | burst | on | apikey.create | ok | 3 | 1 | 5059.94 | 5059.94 | 5059.94 | 0.51 | 0 | 0 |
| mixed | postgres | small | burst | on | apikey.create | ok | 2 | 1 | 5041.97 | 5059.04 | 5059.04 | 0.5 | 1 | 0 |
| issues | sqlite | medium | burst | off | issue.delete | ok | 1 | 2 | 2160.1 | 5053.15 | 5053.15 | 1.01 | 0 | 0 |
| session | sqlite | medium | burst | off | sync.changes | ok | 3 | 62 | 1678.37 | 5052.32 | 5483.67 | 31.18 | 0 | 0 |
| documents-api | sqlite | small | 50 | on | document.update | ok | 3 | 24 | 140.21 | 5048.28 | 6043.98 | 12.03 | 21 | 0 |
| mixed | postgres | medium | 10 | off | view.create | ok | 1 | 1 | 5043.3 | 5043.3 | 5043.3 | 0.5 | 1 | 0 |
| projects | postgres | medium | 200 | on | notifications | ok | 3 | 17 | 4177.07 | 5038.45 | 5038.45 | 8.57 | 0 | 0 |
| mixed | sqlite | medium | 200 | on | issue.history | ok | 3 | 10 | 3879.15 | 5035.44 | 5035.44 | 5.03 | 6 | 0 |
| documents-api | postgres | medium | 50 | on | document.create | ok | 3 | 6 | 2473.36 | 5033.34 | 5033.34 | 3.01 | 1 | 0 |
| mixed | postgres | medium | 200 | on | label.create | ok | 2 | 1 | 5028.03 | 5028.03 | 5028.03 | 0.5 | 0 | 0 |
| projects | postgres | medium | 10 | off | project.update | ok | 3 | 1 | 129.59 | 5022.19 | 5022.19 | 0.5 | 1 | 0 |
| api-sdk-mcp | sqlite | medium | 50 | on | search | ok | 3 | 16 | 2432.8 | 5014.87 | 5014.87 | 8.01 | 0 | 0 |
| mixed | sqlite | small | 200 | off | issue.comment | ok | 3 | 8 | 4571.57 | 5004.97 | 5004.97 | 4.02 | 0 | 0 |
| mixed | postgres | small | burst | off | issue.comment | ok | 3 | 8 | 3035.2 | 4978.71 | 4978.71 | 4.02 | 0 | 0 |
| documents-api | postgres | medium | 200 | on | document.update | ok | 3 | 41 | 3077.98 | 4959.32 | 6549.11 | 20.62 | 40 | 0 |
| comments | sqlite | small | 200 | off | sync.changes | ok | 3 | 32 | 4511.12 | 4952.55 | 4989.79 | 16.11 | 0 | 0 |
| comments | sqlite | small | 200 | off | search | ok | 3 | 12 | 4421.45 | 4948.52 | 4948.52 | 6.03 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 200 | off | search | ok | 3 | 29 | 4518.96 | 4936.56 | 5339.28 | 14.56 | 0 | 0 |
| api-sdk-mcp | postgres | medium | burst | off | apikey.issue.list | ok | 3 | 64 | 2847.28 | 4936.47 | 6568.22 | 32.34 | 0 | 0 |
| search | postgres | small | 200 | on | search | ok | 3 | 238 | 1525.32 | 4933.1 | 7054.64 | 119.71 | 0 | 0 |
| mixed | postgres | small | 200 | off | issue.create | ok | 3 | 3 | 2997.73 | 4928.17 | 4928.17 | 1.53 | 0 | 0 |
| comments | sqlite | medium | burst | on | issue.detail | ok | 3 | 178 | 680.21 | 4921.76 | 6055.3 | 89.58 | 151 | 0 |
| mixed | sqlite | small | 200 | off | issue.update | ok | 3 | 25 | 4514.33 | 4917.92 | 4921.87 | 12.55 | 0 | 0 |
| integrations | sqlite | medium | burst | on | project.list | ok | 3 | 24 | 1939.92 | 4917.3 | 5108.93 | 12.07 | 0 | 0 |
| issues | sqlite | medium | burst | off | issue.detail | ok | 3 | 87 | 1970.98 | 4916.15 | 5370.86 | 43.76 | 60 | 0 |
| issues | postgres | medium | 200 | off | issue.groups | ok | 3 | 28 | 3271.25 | 4913.88 | 5040.29 | 14.35 | 0 | 0 |
| comments | postgres | medium | 200 | on | issue.comment | ok | 3 | 134 | 2267.05 | 4906.36 | 5048.1 | 67.63 | 58 | 0 |
| mixed | sqlite | medium | burst | on | admin.webhooks | ok | 2 | 1 | 4905.36 | 4905.36 | 4905.36 | 0.5 | 0 | 0 |
| issues | postgres | medium | burst | on | page.bootstrap | ok | 3 | 4 | 4094.36 | 4897 | 4897 | 2.14 | 2 | 0 |
| mixed | sqlite | medium | 200 | on | document.update | ok | 3 | 3 | 3588.55 | 4896.48 | 4896.48 | 1.51 | 3 | 0 |
| issues | postgres | medium | 200 | on | issue.groups | ok | 3 | 22 | 4312.07 | 4893.81 | 5013.64 | 11.64 | 0 | 0 |
| projects | sqlite | medium | 200 | off | issue.groups | ok | 3 | 34 | 1175.2 | 4893.31 | 6087.93 | 17.09 | 0 | 0 |
| api-sdk-mcp | sqlite | small | burst | on | search | ok | 3 | 66 | 4379.76 | 4891.02 | 4998.17 | 33.52 | 0 | 0 |
| projects | postgres | medium | 200 | on | project.detail | ok | 3 | 57 | 3576.93 | 4887.81 | 5572.44 | 28.73 | 0 | 0 |
| documents-api | sqlite | medium | 50 | on | document.create | ok | 3 | 7 | 2918.4 | 4884.69 | 4884.69 | 3.51 | 0 | 0 |
| projects | postgres | medium | 10 | off | project.list | ok | 3 | 9 | 51.71 | 4883.89 | 4883.89 | 4.51 | 0 | 0 |
| inbox | sqlite | medium | burst | off | notifications | ok | 3 | 198 | 1237.86 | 4883.53 | 6987.05 | 99.62 | 0 | 0 |
| integrations | sqlite | medium | burst | on | notifications | ok | 3 | 26 | 4360.59 | 4879.91 | 5067.2 | 13.09 | 0 | 0 |
| integrations | sqlite | small | 50 | on | workflow.runs | ok | 3 | 22 | 4138.31 | 4877.85 | 4885.97 | 11.03 | 0 | 0 |
| mixed | sqlite | small | 200 | off | issue.delete.create | ok | 2 | 1 | 4875.77 | 4875.77 | 4875.77 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | 10 | off | issue.list | ok | 3 | 3 | 4618.26 | 4870.89 | 4870.89 | 1.5 | 0 | 0 |
| issues | sqlite | medium | burst | on | issue.comment | ok | 3 | 15 | 4036.67 | 4850.93 | 4850.93 | 7.54 | 5 | 0 |
| documents-api | sqlite | medium | 200 | on | document.detail | ok | 3 | 115 | 1408.64 | 4847.96 | 5334.65 | 57.77 | 0 | 0 |
| api-sdk-mcp | postgres | medium | burst | off | issue.detail | ok | 3 | 22 | 2008.37 | 4847.19 | 4869.18 | 11.12 | 13 | 0 |
| mixed | sqlite | medium | 200 | on | issue.groups | ok | 3 | 10 | 1644.4 | 4845.03 | 4845.03 | 5.04 | 0 | 0 |
| issues | sqlite | medium | burst | off | issue.history | ok | 3 | 22 | 1080.38 | 4833.68 | 4833.68 | 11.07 | 13 | 0 |
| mixed | sqlite | medium | 50 | on | issue.update | ok | 3 | 5 | 4209.06 | 4825.98 | 4825.98 | 2.51 | 3 | 0 |
| api-sdk-mcp | sqlite | small | burst | off | apikey.issue.list | ok | 3 | 54 | 1563.31 | 4809.91 | 5032.43 | 27.14 | 0 | 0 |
| issues | postgres | small | 200 | on | issue.delete | ok | 3 | 2 | 4075.92 | 4806.36 | 4806.36 | 1.01 | 0 | 0 |
| comments | sqlite | medium | 200 | on | issue.update | ok | 3 | 46 | 30.12 | 4805.64 | 5118.24 | 23.12 | 25 | 0 |
| documents-api | postgres | small | 50 | on | document.delete | ok | 2 | 2 | 1177.55 | 4797.63 | 4797.63 | 1.01 | 0 | 0 |
| documents-api | postgres | medium | burst | on | issue.list | ok | 3 | 30 | 3459.73 | 4789.94 | 5834.86 | 15.24 | 0 | 0 |
| projects | sqlite | medium | burst | off | project.detail | ok | 3 | 76 | 717.38 | 4782.54 | 7092.6 | 38.24 | 0 | 0 |
| issues | postgres | medium | 200 | on | sync.changes | ok | 3 | 10 | 4361.4 | 4780.62 | 4780.62 | 5.04 | 0 | 0 |
| comments | sqlite | medium | 200 | off | issue.detail | ok | 3 | 84 | 1556.63 | 4776.23 | 6401.84 | 42.26 | 61 | 0 |
| issues | sqlite | medium | 50 | off | page.bootstrap | ok | 3 | 5 | 1353.85 | 4771.34 | 4771.34 | 2.51 | 0 | 0 |
| documents-api | sqlite | medium | 200 | on | document.update | ok | 3 | 55 | 1489.09 | 4761.79 | 12951.18 | 27.64 | 54 | 0 |
| mixed | postgres | medium | 50 | on | search | ok | 3 | 5 | 2991.25 | 4753.61 | 4753.61 | 2.55 | 0 | 0 |
| mixed | sqlite | small | 200 | off | issue.create | ok | 3 | 4 | 4386.55 | 4753.14 | 4753.14 | 2.02 | 0 | 0 |
| mixed | sqlite | medium | 200 | on | workflow.runs | ok | 3 | 3 | 3995.65 | 4746.82 | 4746.82 | 1.51 | 0 | 0 |
| documents-api | postgres | medium | 200 | on | document.detail | ok | 3 | 103 | 3037.39 | 4742.64 | 5696.67 | 51.88 | 39 | 0 |
| api-sdk-mcp | sqlite | small | burst | on | issue.list | ok | 3 | 102 | 3575.76 | 4742.02 | 4948.64 | 51.81 | 0 | 0 |
| issues | sqlite | medium | 200 | on | issue.comment | ok | 3 | 22 | 3201.95 | 4732.92 | 4818.76 | 11.06 | 9 | 0 |
| mixed | sqlite | small | burst | off | sync.changes | ok | 3 | 22 | 3197.58 | 4715.92 | 4846.83 | 11.05 | 0 | 0 |
| issues | postgres | medium | 200 | off | issue.list | ok | 3 | 57 | 3211.67 | 4713.38 | 4823.17 | 28.79 | 0 | 0 |
| mixed | postgres | small | burst | off | issue.update | ok | 3 | 27 | 2690.53 | 4706.39 | 4850.02 | 13.68 | 0 | 0 |
| integrations | sqlite | medium | 200 | off | issue.detail | ok | 3 | 2 | 1396.38 | 4677.74 | 4677.74 | 1.06 | 2 | 0 |
| issues | postgres | medium | 200 | on | issue.list | ok | 3 | 49 | 4035.06 | 4674.15 | 4997.59 | 24.67 | 0 | 0 |
| inbox | sqlite | small | 200 | off | search | ok | 3 | 25 | 2703.89 | 4646.7 | 4666.44 | 12.54 | 0 | 0 |
| mixed | sqlite | small | 200 | off | search | ok | 3 | 16 | 4340.07 | 4643.57 | 4643.57 | 8.03 | 0 | 0 |
| mixed | sqlite | small | 200 | off | sync.changes | ok | 3 | 25 | 2295.33 | 4640.41 | 4640.41 | 12.55 | 0 | 0 |
| mixed | sqlite | medium | 200 | on | sync.changes | ok | 3 | 19 | 361.2 | 4620.79 | 4620.79 | 9.57 | 0 | 0 |
| documents-api | postgres | medium | burst | on | document.update | ok | 3 | 47 | 1709.13 | 4618.62 | 6579.25 | 24.31 | 46 | 0 |
| mixed | sqlite | medium | 10 | off | issue.history | ok | 3 | 1 | 4608.13 | 4608.13 | 4608.13 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | small | burst | off | project.list | ok | 3 | 58 | 4038.11 | 4607.51 | 4840.24 | 29.4 | 0 | 0 |
| mixed | sqlite | small | burst | off | issue.delete.create | ok | 3 | 2 | 4607.14 | 4607.14 | 4607.14 | 1 | 0 | 0 |
| mixed | sqlite | medium | 10 | off | issue.detail | ok | 3 | 2 | 4596.28 | 4605.55 | 4605.55 | 1 | 1 | 0 |
| mixed | sqlite | small | burst | off | page.bootstrap | ok | 2 | 1 | 4174.46 | 4596.05 | 4596.05 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | burst | off | issue.groups | ok | 3 | 8 | 2282.69 | 4590.25 | 4590.25 | 4.02 | 0 | 0 |
| api-sdk-mcp | postgres | medium | burst | on | project.list | ok | 3 | 29 | 3640.23 | 4589.38 | 4627.67 | 14.65 | 0 | 0 |
| api-sdk-mcp | sqlite | small | burst | off | sync.changes | ok | 3 | 17 | 2159.08 | 4585.07 | 4585.07 | 8.54 | 0 | 0 |
| projects | sqlite | small | 200 | off | issue.groups | ok | 3 | 38 | 1020.49 | 4578.39 | 4611.77 | 19.14 | 0 | 0 |
| comments | sqlite | medium | 200 | on | search | ok | 3 | 23 | 1942.2 | 4574.52 | 4725.48 | 11.6 | 0 | 0 |
| mixed | postgres | small | 200 | on | document.create | ok | 3 | 1 | 1722.04 | 4571.76 | 4571.76 | 0.51 | 0 | 0 |
| api-sdk-mcp | postgres | small | burst | off | document.detail | ok | 3 | 48 | 3845.43 | 4567.92 | 4606.43 | 24.33 | 0 | 0 |
| documents-api | sqlite | medium | 50 | on | document.delete | ok | 3 | 2 | 3830.98 | 4562.41 | 4562.41 | 1 | 0 | 0 |
| mixed | postgres | small | burst | off | issue.create | ok | 3 | 4 | 3034.39 | 4546.54 | 4546.54 | 2.03 | 0 | 0 |
| mixed | sqlite | medium | 50 | on | issue.comment | ok | 3 | 2 | 4346.96 | 4542.73 | 4542.73 | 1 | 0 | 0 |
| mixed | postgres | medium | 200 | off | issue.groups | ok | 3 | 5 | 4249.38 | 4537.46 | 4537.46 | 2.58 | 0 | 0 |
| documents-api | postgres | medium | burst | on | sync.changes | ok | 3 | 28 | 2917.07 | 4526.1 | 4938.72 | 14.17 | 4 | 0 |
| issues | sqlite | medium | burst | off | issue.list | ok | 3 | 74 | 1194.63 | 4523.39 | 6067.12 | 37.19 | 0 | 0 |
| mixed | postgres | medium | burst | on | document.update | ok | 3 | 2 | 2986.84 | 4517.85 | 4517.85 | 1.01 | 2 | 0 |
| projects | sqlite | medium | 200 | off | project.detail | ok | 3 | 61 | 1122.61 | 4514.54 | 7264.52 | 30.86 | 0 | 0 |
| issues | postgres | medium | 200 | off | sync.changes | ok | 3 | 9 | 4136.43 | 4499.67 | 4499.67 | 4.61 | 0 | 0 |
| mixed | sqlite | medium | 50 | on | issue.delete.create | ok | 2 | 1 | 4490.36 | 4490.36 | 4490.36 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 200 | off | issue.history | ok | 3 | 15 | 641.43 | 4488.7 | 4488.7 | 7.53 | 0 | 0 |
| projects | postgres | medium | 200 | off | issue.groups | ok | 3 | 34 | 3154.92 | 4469.63 | 5129.02 | 17.14 | 0 | 0 |
| issues | sqlite | medium | burst | on | search | ok | 3 | 19 | 1988.21 | 4469.63 | 4469.63 | 9.56 | 0 | 0 |
| search | sqlite | small | burst | on | search | ok | 3 | 235 | 2376.33 | 4469.57 | 4688.25 | 118.06 | 0 | 0 |
| mixed | sqlite | small | burst | off | issue.comment | ok | 3 | 9 | 3319.73 | 4466.12 | 4466.12 | 4.52 | 0 | 0 |
| mixed | sqlite | small | burst | off | loop.settings.update | ok | 2 | 1 | 4464.53 | 4464.53 | 4464.53 | 0.5 | 0 | 0 |
| projects | sqlite | small | 200 | off | project.detail | ok | 3 | 74 | 1271.94 | 4463.39 | 4879.45 | 37.27 | 0 | 0 |
| api-sdk-mcp | sqlite | small | burst | on | issue.detail | ok | 3 | 57 | 1483.91 | 4455.38 | 4844.31 | 29.03 | 0 | 0 |
| mixed | sqlite | medium | 200 | on | notifications | ok | 3 | 11 | 392.52 | 4450.63 | 4476.27 | 5.53 | 0 | 0 |
| mixed | postgres | small | 50 | on | project.update | ok | 3 | 2 | 3006.11 | 4436.38 | 4436.38 | 1 | 0 | 0 |
| api-sdk-mcp | sqlite | small | burst | off | issue.list | ok | 3 | 45 | 2737.04 | 4435.69 | 5439.28 | 22.61 | 0 | 0 |
| mixed | sqlite | medium | burst | on | document.detail | ok | 3 | 9 | 533.26 | 4431.92 | 4431.92 | 4.52 | 6 | 0 |
| mixed | sqlite | medium | 50 | on | admin.webhooks | ok | 2 | 1 | 4431.43 | 4431.43 | 4431.43 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | 200 | on | project.list | ok | 3 | 7 | 135.51 | 4430.72 | 4430.72 | 3.53 | 0 | 0 |
| integrations | postgres | medium | 10 | on | workflow.run | ok | 3 | 1 | 4429.84 | 4429.84 | 4429.84 | 0.5 | 0 | 0 |
| mixed | sqlite | small | burst | off | issue.update | ok | 3 | 23 | 3694.94 | 4427.18 | 4466.19 | 11.56 | 0 | 0 |
| projects | sqlite | medium | burst | off | notifications | ok | 3 | 21 | 1751.54 | 4418.81 | 6203.71 | 10.57 | 0 | 0 |
| mixed | sqlite | small | burst | off | view.create | ok | 2 | 1 | 4362.69 | 4410.22 | 4410.22 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | 50 | on | issue.create | ok | 2 | 1 | 4165.25 | 4407.99 | 4407.99 | 0.5 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 200 | off | apikey.issue.list | ok | 3 | 60 | 1341.33 | 4407.8 | 4819.76 | 30.12 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 50 | off | apikey.issue.list | ok | 3 | 27 | 930.63 | 4407.49 | 4843.16 | 13.59 | 0 | 0 |
| mixed | postgres | medium | 200 | on | sync.changes | ok | 3 | 14 | 3585.34 | 4406.84 | 4406.84 | 7.06 | 0 | 0 |
| mixed | postgres | medium | 200 | off | sync.changes | ok | 3 | 12 | 3055.26 | 4406.23 | 4406.23 | 6.18 | 2 | 0 |
| mixed | sqlite | small | burst | on | loop.settings.update | ok | 1 | 1 | 4402.42 | 4402.42 | 4402.42 | 0.5 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 200 | off | issue.detail | ok | 3 | 31 | 2311.32 | 4398.34 | 4507.42 | 15.56 | 0 | 0 |
| issues | postgres | medium | burst | on | issue.history | ok | 3 | 15 | 2636.88 | 4394.38 | 4394.38 | 7.78 | 9 | 0 |
| api-sdk-mcp | postgres | medium | burst | off | notifications | ok | 3 | 26 | 1143.82 | 4387.49 | 4387.49 | 13.26 | 0 | 0 |
| integrations | sqlite | medium | 200 | on | notifications | ok | 3 | 28 | 192.79 | 4386.14 | 4601.5 | 14.18 | 0 | 0 |
| projects | sqlite | medium | 200 | on | issue.detail | ok | 3 | 6 | 2933.03 | 4364.07 | 4364.07 | 3.01 | 6 | 0 |
| documents-api | sqlite | small | 200 | on | sync.changes | ok | 3 | 34 | 2453.17 | 4360.21 | 4542.29 | 17.07 | 2 | 0 |
| mixed | postgres | medium | 10 | on | admin.webhooks | ok | 2 | 1 | 4359.23 | 4359.23 | 4359.23 | 0.5 | 0 | 0 |
| search | sqlite | small | burst | on | document.detail | ok | 3 | 42 | 2174.81 | 4351.16 | 4443.01 | 21.1 | 0 | 0 |
| api-sdk-mcp | postgres | medium | burst | on | issue.list | ok | 3 | 43 | 3736.27 | 4346.77 | 4500.09 | 21.73 | 0 | 0 |
| issues | sqlite | small | burst | off | issue.update | ok | 3 | 36 | 3714.73 | 4345.8 | 4425.22 | 18.09 | 0 | 0 |
| mixed | sqlite | small | burst | on | view.create | ok | 2 | 2 | 2495.42 | 4335.51 | 4335.51 | 1.01 | 0 | 0 |
| mixed | sqlite | medium | burst | on | issue.groups | ok | 3 | 8 | 660.02 | 4322.74 | 4322.74 | 4.03 | 0 | 0 |
| integrations | sqlite | medium | 50 | on | notifications | ok | 3 | 9 | 3669.83 | 4321.55 | 4321.55 | 4.51 | 0 | 0 |
| issues | sqlite | small | burst | off | issue.create | ok | 3 | 7 | 3765.52 | 4309.69 | 4309.69 | 3.52 | 0 | 0 |
| mixed | sqlite | medium | 50 | on | sync.changes | ok | 3 | 4 | 4.98 | 4307.64 | 4307.64 | 2.01 | 0 | 0 |
| integrations | sqlite | medium | 200 | on | project.list | ok | 3 | 30 | 824.96 | 4305.74 | 4537.28 | 15.07 | 0 | 0 |
| mixed | sqlite | medium | burst | on | project.list | ok | 3 | 9 | 328.33 | 4300.95 | 4300.95 | 4.52 | 1 | 0 |
| integrations | sqlite | medium | 200 | on | issue.detail | ok | 3 | 4 | 2610.67 | 4294.92 | 4294.92 | 2.03 | 4 | 0 |
| mixed | postgres | small | 200 | off | issue.delete.create | ok | 3 | 2 | 932.88 | 4293.54 | 4293.54 | 1.01 | 0 | 0 |
| mixed | sqlite | medium | 200 | on | page.bootstrap | ok | 2 | 2 | 231.5 | 4293.51 | 4293.51 | 1.01 | 2 | 0 |
| mixed | sqlite | small | burst | on | label.create | ok | 3 | 2 | 3804.8 | 4282.93 | 4282.93 | 1.01 | 0 | 0 |
| issues | postgres | medium | burst | on | issue.detail | ok | 3 | 57 | 2454.16 | 4272.26 | 4898.78 | 30.43 | 38 | 0 |
| integrations | postgres | medium | burst | on | issue.list | ok | 3 | 28 | 2220.02 | 4268.98 | 4390.25 | 14.12 | 0 | 0 |
| mixed | sqlite | medium | 200 | on | team.settings | ok | 3 | 2 | 196.46 | 4262.5 | 4262.5 | 1.01 | 1 | 0 |
| api-sdk-mcp | sqlite | small | 200 | off | notifications | ok | 3 | 23 | 923.31 | 4259.62 | 4385.68 | 11.54 | 0 | 0 |
| mixed | postgres | medium | 200 | on | issue.groups | ok | 3 | 7 | 3740.5 | 4255.36 | 4255.36 | 3.53 | 0 | 0 |
| mixed | postgres | medium | 50 | off | search | ok | 3 | 3 | 4250.97 | 4250.97 | 4250.97 | 1.51 | 0 | 0 |
| mixed | sqlite | medium | burst | on | team.settings | ok | 3 | 4 | 333.41 | 4250.65 | 4250.65 | 2.01 | 1 | 0 |
| mixed | sqlite | medium | 200 | on | document.detail | ok | 3 | 7 | 157.59 | 4249.77 | 4249.77 | 3.53 | 2 | 0 |
| mixed | postgres | medium | burst | on | document.detail | ok | 3 | 8 | 2780.73 | 4249.32 | 4249.32 | 4.04 | 0 | 0 |
| documents-api | sqlite | small | 200 | on | search | ok | 3 | 30 | 2226.6 | 4247.55 | 4614.39 | 15.05 | 0 | 0 |
| mixed | sqlite | small | burst | off | search | ok | 3 | 18 | 950.9 | 4246.59 | 4698.1 | 9.04 | 0 | 0 |
| mixed | sqlite | medium | 200 | on | project.detail | ok | 3 | 8 | 285.82 | 4244.47 | 4244.47 | 4.03 | 1 | 0 |
| mixed | sqlite | medium | 50 | on | issue.detail | ok | 3 | 18 | 3914.72 | 4244.1 | 4244.1 | 9.04 | 10 | 0 |
| comments | sqlite | small | 200 | off | issue.detail | ok | 3 | 98 | 1365.41 | 4230.49 | 4349.47 | 49.42 | 0 | 0 |
| realtime | sqlite | small | burst | off | project.update | ok | 3 | 42 | 3550.5 | 4226.71 | 4254.32 | 21.1 | 0 | 0 |
| mixed | sqlite | medium | burst | on | sync.changes | ok | 3 | 23 | 223.05 | 4224.73 | 4757.07 | 11.56 | 0 | 0 |
| mixed | sqlite | medium | 50 | on | issue.list | ok | 3 | 11 | 2090.81 | 4223.45 | 4223.45 | 5.52 | 0 | 0 |
| mixed | sqlite | medium | burst | on | project.detail | ok | 3 | 11 | 149.76 | 4222.41 | 4222.41 | 5.53 | 0 | 0 |
| mixed | postgres | medium | 200 | off | issue.list | ok | 3 | 46 | 3138.13 | 4221.85 | 4679.72 | 23.71 | 0 | 0 |
| integrations | sqlite | small | 50 | on | workflow.run | ok | 3 | 4 | 821.37 | 4220.26 | 4220.26 | 2 | 0 | 0 |
| issues | sqlite | small | burst | off | issue.delete.create | ok | 3 | 12 | 3968.15 | 4212.92 | 4212.92 | 6.03 | 0 | 0 |
| mixed | postgres | medium | 200 | on | document.detail | ok | 3 | 9 | 3723.48 | 4212.31 | 4212.31 | 4.54 | 3 | 0 |
| realtime | sqlite | small | burst | off | document.update | ok | 3 | 61 | 3723.83 | 4212.15 | 4292.33 | 30.68 | 47 | 0 |
| api-sdk-mcp | sqlite | medium | burst | on | document.detail | ok | 3 | 30 | 1468.82 | 4209.73 | 6727.89 | 15.12 | 0 | 0 |
| integrations | sqlite | small | 200 | on | issue.list | ok | 3 | 34 | 2979.69 | 4209.01 | 4297.74 | 17.07 | 0 | 0 |
| issues | postgres | medium | 200 | on | issue.detail | ok | 3 | 51 | 2388.27 | 4203.92 | 4424.45 | 26.46 | 32 | 0 |
| documents-api | postgres | medium | burst | on | document.detail | ok | 3 | 124 | 1535.15 | 4201.55 | 5405.34 | 64.13 | 48 | 0 |
| api-sdk-mcp | sqlite | small | 200 | off | issue.list | ok | 3 | 51 | 2268.45 | 4200.99 | 4543.77 | 25.61 | 0 | 0 |
| search | sqlite | small | burst | on | sync.changes | ok | 3 | 24 | 3878.87 | 4197.15 | 4405.04 | 12.06 | 0 | 0 |
| projects | postgres | medium | 200 | off | issue.list | ok | 3 | 41 | 2919.11 | 4190.74 | 4275.16 | 20.66 | 0 | 0 |
| mixed | sqlite | medium | 50 | on | account.settings | ok | 3 | 2 | 34.17 | 4187.72 | 4187.72 | 1 | 0 | 0 |
| integrations | sqlite | small | 200 | on | search | ok | 3 | 22 | 3175.45 | 4185.44 | 4203.47 | 11.04 | 0 | 0 |
| mixed | sqlite | medium | burst | off | notifications | ok | 3 | 15 | 2395.63 | 4185.4 | 4185.4 | 7.54 | 0 | 0 |
| issues | sqlite | small | burst | off | issue.comment | ok | 3 | 11 | 3883.48 | 4181.93 | 4181.93 | 5.53 | 0 | 0 |
| mixed | postgres | medium | burst | on | issue.history | ok | 3 | 15 | 1400.99 | 4181.47 | 4181.47 | 7.56 | 7 | 0 |
| documents-api | sqlite | small | burst | on | search | ok | 3 | 40 | 2574.99 | 4178.78 | 4192.58 | 20.11 | 0 | 0 |
| mixed | sqlite | medium | 50 | on | project.update | ok | 1 | 1 | 4168.98 | 4168.98 | 4168.98 | 0.5 | 0 | 0 |
| comments | sqlite | medium | 200 | on | issue.comment | ok | 3 | 132 | 64.32 | 4158.16 | 4199.59 | 66.35 | 60 | 0 |
| mixed | sqlite | medium | 200 | on | apikey.issue.list | ok | 3 | 10 | 211.93 | 4146.24 | 4146.24 | 5.04 | 0 | 0 |
| issues | sqlite | small | 200 | off | page.bootstrap | ok | 3 | 11 | 2903.12 | 4145.86 | 4145.86 | 5.54 | 0 | 0 |
| mixed | postgres | medium | burst | on | page.bootstrap | ok | 3 | 1 | 4040.38 | 4144.52 | 4144.52 | 0.51 | 1 | 0 |
| issues | sqlite | small | burst | off | search | ok | 3 | 19 | 3123.48 | 4141.46 | 4141.46 | 9.55 | 0 | 0 |
| comments | postgres | small | burst | on | issue.update | ok | 3 | 56 | 2342.56 | 4137.7 | 4242.63 | 28.21 | 0 | 0 |
| comments | sqlite | medium | burst | off | issue.detail | ok | 3 | 95 | 1746.19 | 4136.45 | 5362.29 | 47.77 | 71 | 0 |
| mixed | sqlite | small | burst | off | issue.create | ok | 3 | 2 | 4132.11 | 4132.11 | 4132.11 | 1 | 0 | 0 |
| issues | sqlite | medium | burst | on | issue.detail | ok | 3 | 110 | 1221.31 | 4126.78 | 4679.22 | 55.31 | 72 | 0 |
| projects | postgres | small | 200 | off | search | ok | 3 | 21 | 2118.46 | 4126.25 | 15046.03 | 10.66 | 2 | 0 |
| projects | postgres | medium | burst | on | issue.detail | ok | 3 | 4 | 1650.26 | 4124.29 | 4124.29 | 2.02 | 4 | 0 |
| search | postgres | medium | 10 | off | search | ok | 3 | 10 | 2262.24 | 4123.23 | 4123.23 | 5.01 | 0 | 0 |
| mixed | sqlite | small | 200 | off | issue.detail | ok | 3 | 78 | 689.3 | 4120.45 | 4367.46 | 39.34 | 0 | 0 |
| issues | postgres | medium | 200 | on | page.bootstrap | ok | 3 | 8 | 3323.1 | 4117.65 | 4117.65 | 4.23 | 4 | 0 |
| comments | postgres | small | burst | on | issue.comment | ok | 3 | 128 | 2520.05 | 4114.25 | 4182.74 | 64.48 | 0 | 0 |
| documents-api | sqlite | small | 200 | off | document.delete | ok | 1 | 1 | 4112.05 | 4112.05 | 4112.05 | 0.5 | 0 | 0 |
| mixed | postgres | medium | 200 | on | project.detail | ok | 3 | 4 | 1891.72 | 4111.7 | 4111.7 | 2.03 | 1 | 0 |
| api-sdk-mcp | postgres | medium | burst | on | apikey.issue.list | ok | 3 | 50 | 3521.51 | 4100.26 | 4157.19 | 25.24 | 0 | 0 |
| mixed | postgres | medium | 200 | on | project.list | ok | 3 | 5 | 3490.19 | 4098.51 | 4098.51 | 2.52 | 1 | 0 |
| mixed | sqlite | small | burst | off | issue.history | ok | 3 | 15 | 1462.46 | 4098.37 | 4135.58 | 7.54 | 0 | 0 |
| mixed | sqlite | medium | 50 | on | loop.settings | ok | 1 | 1 | 4095.43 | 4095.43 | 4095.43 | 0.5 | 0 | 0 |
| issues | postgres | medium | 200 | on | issue.history | ok | 3 | 15 | 2327.88 | 4081.47 | 4081.47 | 7.94 | 8 | 0 |
| issues | sqlite | medium | 200 | on | search | ok | 3 | 21 | 2411 | 4078.36 | 4326.4 | 10.55 | 0 | 0 |
| issues | sqlite | medium | 200 | on | issue.detail | ok | 3 | 92 | 1060.19 | 4067.82 | 4828.55 | 46.28 | 62 | 0 |
| search | postgres | medium | 50 | off | document.detail | ok | 3 | 7 | 355.99 | 4067.01 | 4067.01 | 3.52 | 0 | 0 |
| search | sqlite | small | 200 | on | document.detail | ok | 3 | 35 | 899.13 | 4064.61 | 4460.41 | 17.57 | 0 | 0 |
| mixed | postgres | medium | 200 | on | issue.list | ok | 3 | 52 | 3516.92 | 4063.65 | 4212.16 | 26.24 | 0 | 0 |
| mixed | postgres | medium | 50 | on | issue.update | ok | 3 | 9 | 915.31 | 4051.47 | 4051.47 | 4.63 | 3 | 0 |
| mixed | sqlite | small | 200 | off | apikey.issue.list | ok | 3 | 15 | 670.41 | 4046.28 | 4046.28 | 7.53 | 0 | 0 |
| comments | sqlite | small | 200 | off | notifications | ok | 3 | 28 | 1083.06 | 4046.11 | 4233.76 | 14.12 | 0 | 0 |
| mixed | sqlite | medium | 200 | on | loop.list | ok | 3 | 4 | 577.7 | 4043.63 | 4043.63 | 2.01 | 0 | 0 |
| issues | postgres | medium | 200 | off | issue.history | ok | 3 | 14 | 1400.72 | 4034.1 | 4034.1 | 7.07 | 5 | 0 |
| mixed | postgres | medium | burst | off | issue.list | ok | 3 | 43 | 3021.22 | 4025.43 | 4273.52 | 22.08 | 0 | 0 |
| mixed | sqlite | small | burst | off | apikey.issue.list | ok | 3 | 12 | 403.26 | 4012.21 | 4012.21 | 6.03 | 0 | 0 |
| mixed | sqlite | medium | burst | on | document.create | ok | 2 | 3 | 104.24 | 4008.99 | 4008.99 | 1.51 | 0 | 0 |
| mixed | sqlite | medium | burst | on | notifications | ok | 3 | 16 | 207.2 | 4005.82 | 4005.82 | 8.05 | 0 | 0 |
| mixed | postgres | medium | 200 | on | team.settings | ok | 3 | 2 | 2776.99 | 4005.81 | 4005.81 | 1.01 | 1 | 0 |
| api-sdk-mcp | sqlite | small | burst | off | issue.detail | ok | 3 | 27 | 2473.88 | 4005.16 | 4729.15 | 13.57 | 0 | 0 |
| mixed | sqlite | medium | 50 | on | apikey.issue.list | ok | 3 | 2 | 60.13 | 4003.94 | 4003.94 | 1 | 0 | 0 |
| mixed | postgres | medium | burst | off | sync.changes | ok | 3 | 12 | 3870.38 | 4001.43 | 4001.43 | 6.16 | 1 | 0 |
| api-sdk-mcp | postgres | medium | burst | on | notifications | ok | 3 | 20 | 3017.9 | 3998.26 | 4105.47 | 10.11 | 0 | 0 |
| issues | postgres | medium | burst | off | issue.groups | ok | 3 | 23 | 2714.85 | 3982.04 | 4048.01 | 11.73 | 0 | 0 |
| documents-api | sqlite | small | burst | on | issue.list | ok | 3 | 35 | 1887.1 | 3974.27 | 4123.86 | 17.59 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 200 | off | sync.changes | ok | 3 | 18 | 1888.23 | 3968.74 | 3968.74 | 9.03 | 0 | 0 |
| realtime | postgres | medium | 200 | off | issue.comment | ok | 3 | 56 | 1532.85 | 3966.36 | 3987.99 | 28.56 | 21 | 0 |
| search | sqlite | small | 200 | on | search | ok | 3 | 249 | 1869.25 | 3954.24 | 4379.04 | 124.82 | 0 | 0 |
| mixed | sqlite | medium | 50 | on | notifications | ok | 3 | 3 | 55 | 3948.5 | 3948.5 | 1.51 | 0 | 0 |
| mixed | postgres | medium | 200 | off | issue.history | ok | 3 | 9 | 3172.06 | 3941.5 | 3941.5 | 4.56 | 5 | 0 |
| mixed | sqlite | medium | burst | on | account.settings | ok | 3 | 7 | 158.99 | 3938.75 | 3938.75 | 3.52 | 0 | 0 |
| integrations | postgres | medium | 50 | on | search | ok | 3 | 4 | 3147.21 | 3937.08 | 3937.08 | 2.02 | 0 | 0 |
| realtime | postgres | medium | 200 | off | issue.update | ok | 3 | 91 | 325.86 | 3932.12 | 4068.43 | 46.41 | 46 | 0 |
| api-sdk-mcp | sqlite | medium | 200 | on | issue.detail | ok | 3 | 38 | 454.8 | 3931.14 | 9286.31 | 19.1 | 15 | 0 |
| documents-api | sqlite | medium | 50 | on | search | ok | 3 | 9 | 2181.13 | 3910.16 | 3910.16 | 4.51 | 0 | 0 |
| inbox | sqlite | small | burst | off | issue.list | ok | 3 | 53 | 1399.92 | 3895.59 | 4104.79 | 26.62 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 50 | off | sync.changes | ok | 3 | 6 | 633.35 | 3882.48 | 3882.48 | 3.02 | 0 | 0 |
| mixed | sqlite | small | burst | on | issue.comment | ok | 3 | 16 | 2836.74 | 3876.31 | 3946.74 | 8.05 | 0 | 0 |
| mixed | mysql | medium | 10 | off | search | ok | 2 | 2 | 3842.66 | 3871.74 | 3871.74 | 1 | 0 | 0 |
| mixed | postgres | medium | burst | on | project.detail | ok | 3 | 2 | 3664.46 | 3869.41 | 3869.41 | 1.01 | 0 | 0 |
| search | sqlite | medium | 10 | off | document.detail | ok | 2 | 1 | 3865.93 | 3865.93 | 3865.93 | 0.5 | 0 | 0 |
| integrations | postgres | small | 50 | on | workflow.runs | ok | 3 | 32 | 1196.98 | 3864.28 | 3885.2 | 16.05 | 0 | 0 |
| projects | sqlite | medium | 50 | on | search | ok | 3 | 3 | 2353.04 | 3863.43 | 3863.43 | 1.51 | 0 | 0 |
| integrations | sqlite | small | 50 | on | admin.webhooks | ok | 3 | 28 | 2719.05 | 3862.08 | 3868.62 | 14.02 | 0 | 0 |
| integrations | postgres | small | 50 | off | project.list | ok | 3 | 10 | 1313.16 | 3858.89 | 3858.89 | 5.02 | 0 | 0 |
| mixed | postgres | medium | burst | on | account.settings | ok | 3 | 5 | 2546.47 | 3858.34 | 3858.34 | 2.53 | 0 | 0 |
| mixed | postgres | medium | burst | off | issue.groups | ok | 3 | 5 | 3054.23 | 3855.73 | 3855.73 | 2.59 | 0 | 0 |
| mixed | sqlite | small | burst | on | issue.update | ok | 3 | 33 | 1928.27 | 3852.56 | 3853.75 | 16.61 | 6 | 0 |
| mixed | postgres | small | 200 | on | issue.delete | ok | 1 | 1 | 3847.92 | 3847.92 | 3847.92 | 0.5 | 0 | 0 |
| integrations | sqlite | medium | burst | off | issue.detail | ok | 3 | 2 | 693.33 | 3844.13 | 3844.13 | 1.01 | 2 | 0 |
| mixed | sqlite | small | 200 | on | issue.comment | ok | 3 | 12 | 2395.06 | 3839.98 | 3839.98 | 6.03 | 0 | 0 |
| projects | sqlite | medium | 50 | on | issue.groups | ok | 3 | 17 | 1471.14 | 3836.51 | 3836.51 | 8.53 | 0 | 0 |
| documents-api | sqlite | small | burst | on | issue.detail | ok | 3 | 16 | 1868.43 | 3823.36 | 3823.36 | 8.05 | 0 | 0 |
| mixed | sqlite | small | 200 | off | notifications | ok | 3 | 13 | 313.92 | 3822.65 | 3822.65 | 6.53 | 0 | 0 |
| api-sdk-mcp | postgres | medium | burst | on | issue.detail | ok | 3 | 22 | 1713.67 | 3820.96 | 3904.82 | 11.12 | 10 | 0 |
| mixed | postgres | medium | 200 | on | workflow.runs | ok | 3 | 1 | 3478.24 | 3815.08 | 3815.08 | 0.51 | 0 | 0 |
| realtime | postgres | small | 50 | on | document.update | ok | 3 | 14 | 87.03 | 3811.61 | 3811.61 | 7.02 | 11 | 0 |
| mixed | sqlite | medium | 50 | on | project.detail | ok | 3 | 2 | 13.62 | 3811.21 | 3811.21 | 1 | 0 | 0 |
| mixed | postgres | medium | burst | on | notifications | ok | 3 | 11 | 2590.85 | 3809.52 | 3809.52 | 5.56 | 0 | 0 |
| mixed | postgres | medium | burst | on | apikey.issue.list | ok | 3 | 11 | 3268.45 | 3806.89 | 3806.89 | 5.55 | 0 | 0 |
| projects | postgres | medium | 50 | on | search | ok | 3 | 5 | 3582.91 | 3805.72 | 3805.72 | 2.58 | 0 | 0 |
| integrations | sqlite | medium | 10 | off | issue.detail | ok | 1 | 1 | 3801.39 | 3801.39 | 3801.39 | 0.5 | 1 | 0 |
| realtime | sqlite | small | 50 | on | document.update | ok | 3 | 18 | 18.76 | 3796.62 | 3796.62 | 9.02 | 15 | 0 |
| realtime | postgres | small | 50 | on | project.update | ok | 3 | 7 | 3199.83 | 3786.25 | 3786.25 | 3.51 | 0 | 0 |
| issues | postgres | small | burst | off | issue.update | ok | 3 | 61 | 2862.48 | 3783.55 | 4018.01 | 30.63 | 0 | 0 |
| comments | sqlite | small | burst | off | issue.update | ok | 3 | 39 | 3448.01 | 3783.43 | 3821.14 | 19.6 | 0 | 0 |
| mixed | sqlite | medium | 50 | on | issue.history | ok | 3 | 3 | 3780.43 | 3780.43 | 3780.43 | 1.5 | 1 | 0 |
| mixed | sqlite | small | 200 | off | issue.list | ok | 3 | 75 | 694.23 | 3775.71 | 4436.55 | 37.67 | 0 | 0 |
| mixed | sqlite | small | 200 | on | project.update | ok | 3 | 4 | 2701.61 | 3772.56 | 3772.56 | 2.01 | 0 | 0 |
| realtime | sqlite | medium | 200 | off | project.update | ok | 3 | 32 | 3152.42 | 3767.15 | 3778.93 | 16.13 | 0 | 0 |
| issues | postgres | small | burst | off | issue.delete.create | ok | 3 | 13 | 2748.43 | 3764.41 | 3764.41 | 6.54 | 0 | 0 |
| search | sqlite | small | 50 | off | sync.changes | ok | 3 | 1 | 3181.12 | 3762.95 | 3762.95 | 0.5 | 0 | 0 |
| search | sqlite | small | 200 | on | sync.changes | ok | 3 | 20 | 2054.02 | 3758.76 | 4000.17 | 10.04 | 0 | 0 |
| documents-api | sqlite | medium | 50 | on | issue.list | ok | 3 | 13 | 916.05 | 3748.3 | 3768.91 | 6.51 | 0 | 0 |
| realtime | postgres | medium | 10 | off | project.update | ok | 3 | 4 | 199.49 | 3743.01 | 3743.01 | 2 | 0 | 0 |
| mixed | sqlite | small | 200 | on | issue.create | ok | 3 | 4 | 1668.17 | 3740.24 | 3740.24 | 2.01 | 0 | 0 |
| mixed | sqlite | medium | 200 | on | admin.api-keys | ok | 3 | 4 | 86.94 | 3738.55 | 3738.55 | 2.01 | 0 | 0 |
| inbox | sqlite | small | 200 | off | issue.detail | ok | 3 | 42 | 1871.03 | 3738.39 | 3833.14 | 21.07 | 0 | 0 |
| issues | postgres | small | burst | off | issue.create | ok | 3 | 14 | 2904.06 | 3722.24 | 3722.24 | 7.03 | 0 | 0 |
| documents-api | sqlite | medium | burst | off | issue.detail | ok | 3 | 16 | 728.07 | 3720.47 | 4177.03 | 8.06 | 16 | 0 |
| mixed | postgres | medium | 200 | on | document.update | ok | 3 | 1 | 3713.51 | 3713.51 | 3713.51 | 0.5 | 1 | 0 |
| mixed | sqlite | medium | burst | off | project.detail | ok | 3 | 5 | 451.17 | 3703.52 | 3703.52 | 2.52 | 0 | 0 |
| documents-api | sqlite | small | burst | on | sync.changes | ok | 3 | 28 | 2588.63 | 3698.86 | 3780.63 | 14.08 | 1 | 0 |
| integrations | postgres | medium | 10 | off | search | ok | 2 | 1 | 3698.81 | 3698.81 | 3698.81 | 0.5 | 0 | 0 |
| issues | postgres | medium | 200 | off | issue.detail | ok | 3 | 63 | 1661.52 | 3698.8 | 4189.38 | 32.22 | 46 | 0 |
| api-sdk-mcp | postgres | medium | 200 | on | sync.changes | ok | 3 | 10 | 572.31 | 3691.57 | 3691.57 | 5.03 | 0 | 0 |
| integrations | postgres | small | 50 | off | workflow.runs | ok | 3 | 27 | 1299.94 | 3690.21 | 3728.23 | 13.53 | 0 | 0 |
| comments | postgres | small | burst | on | search | ok | 3 | 36 | 202 | 3685.46 | 4249.12 | 18.13 | 0 | 0 |
| comments | sqlite | small | burst | off | issue.comment | ok | 3 | 99 | 3353.85 | 3681.82 | 3811.62 | 49.81 | 0 | 0 |
| mixed | sqlite | medium | 200 | on | account.settings | ok | 3 | 4 | 18.09 | 3680.64 | 3680.64 | 2.01 | 0 | 0 |
| issues | sqlite | medium | burst | on | issue.list | ok | 3 | 95 | 1228.82 | 3679.91 | 4247.74 | 47.79 | 0 | 0 |
| session | sqlite | medium | 200 | off | issue.list | ok | 3 | 48 | 1410.96 | 3670.8 | 4266.91 | 24.13 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 200 | off | issue.list | ok | 3 | 47 | 2331.84 | 3670.72 | 4041.95 | 23.72 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 200 | on | sync.changes | ok | 3 | 23 | 3049.6 | 3667.12 | 3667.12 | 11.56 | 0 | 0 |
| mixed | sqlite | medium | 50 | on | admin.oauth-apps | ok | 3 | 1 | 3662 | 3662 | 3662 | 0.5 | 0 | 0 |
| mixed | postgres | medium | 50 | on | project.update | ok | 1 | 1 | 3657.5 | 3657.5 | 3657.5 | 0.51 | 0 | 0 |
| comments | sqlite | medium | burst | off | notifications | ok | 3 | 34 | 1569.04 | 3653.71 | 4159.84 | 17.1 | 0 | 0 |
| issues | postgres | small | 200 | off | issue.update | ok | 3 | 46 | 3314.82 | 3650.7 | 3751.92 | 23.14 | 0 | 0 |
| issues | postgres | small | 200 | off | issue.create | ok | 3 | 11 | 3174.55 | 3649.28 | 3649.28 | 5.53 | 0 | 0 |
| mixed | postgres | medium | 50 | on | view.create | ok | 1 | 1 | 3648.07 | 3648.07 | 3648.07 | 0.5 | 0 | 0 |
| issues | postgres | small | 200 | off | issue.comment | ok | 3 | 23 | 3400.6 | 3641.85 | 3700.8 | 11.56 | 0 | 0 |
| projects | sqlite | medium | 50 | on | issue.list | ok | 3 | 16 | 1599.62 | 3641.12 | 3641.12 | 8.03 | 0 | 0 |
| mixed | postgres | medium | 200 | on | page.bootstrap | ok | 3 | 2 | 3383.36 | 3638.87 | 3638.87 | 1.01 | 0 | 0 |
| session | sqlite | small | 50 | off | page.bootstrap | ok | 3 | 51 | 1291.04 | 3637.63 | 4113.36 | 25.53 | 0 | 0 |
| issues | postgres | small | 200 | off | issue.delete.create | ok | 3 | 9 | 3250.84 | 3637.57 | 3637.57 | 4.52 | 0 | 0 |
| mixed | postgres | medium | 200 | on | notifications | ok | 3 | 13 | 2900.59 | 3636.1 | 3636.1 | 6.55 | 0 | 0 |
| mixed | postgres | medium | burst | on | issue.detail | ok | 3 | 60 | 1527.73 | 3625.64 | 4031.5 | 30.29 | 33 | 0 |
| realtime | sqlite | medium | 200 | off | document.update | ok | 3 | 31 | 3065.87 | 3623.76 | 3735.17 | 15.61 | 30 | 0 |
| mixed | postgres | small | 50 | on | admin.webhooks | ok | 1 | 2 | 3006.08 | 3614.97 | 3614.97 | 1.01 | 1 | 0 |
| api-sdk-mcp | postgres | small | 200 | off | document.detail | ok | 3 | 45 | 2586.55 | 3608.8 | 3769.65 | 22.6 | 0 | 0 |
| mixed | postgres | medium | 200 | on | admin.oauth-apps | ok | 1 | 4 | 54.35 | 3606.42 | 3606.42 | 2.03 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 50 | on | issue.list | ok | 3 | 23 | 1628.45 | 3598.51 | 4748.53 | 11.51 | 0 | 0 |
| comments | sqlite | small | burst | off | sync.changes | ok | 3 | 48 | 3206.46 | 3594.59 | 3648.63 | 24.13 | 0 | 0 |
| mixed | sqlite | medium | burst | on | loop.settings | ok | 3 | 2 | 129.05 | 3594.09 | 3594.09 | 1.01 | 0 | 0 |
| projects | sqlite | medium | burst | off | issue.groups | ok | 3 | 39 | 755.38 | 3589.8 | 8487.75 | 19.62 | 0 | 0 |
| session | postgres | medium | burst | on | sync.changes | ok | 3 | 53 | 2316.82 | 3586.22 | 3633.56 | 27.28 | 0 | 0 |
| integrations | postgres | small | 50 | off | admin.webhooks | ok | 3 | 28 | 1482.95 | 3577.5 | 3833.05 | 14.03 | 0 | 0 |
| api-sdk-mcp | postgres | small | 200 | off | project.list | ok | 3 | 49 | 2668.79 | 3577.15 | 3594.69 | 24.61 | 0 | 0 |
| mixed | sqlite | small | burst | on | issue.create | ok | 3 | 3 | 2331.63 | 3569.37 | 3569.37 | 1.51 | 0 | 0 |
| search | postgres | small | burst | on | sync.changes | ok | 3 | 22 | 916.23 | 3537.18 | 4194.46 | 11.08 | 0 | 0 |
| mixed | postgres | medium | 200 | on | issue.history | ok | 3 | 11 | 1888.82 | 3520.81 | 3520.81 | 5.57 | 6 | 0 |
| integrations | sqlite | small | burst | on | issue.detail | ok | 3 | 5 | 3519.4 | 3519.4 | 3519.4 | 2.52 | 0 | 0 |
| mixed | postgres | medium | 200 | on | issue.detail | ok | 3 | 63 | 1478.75 | 3515.19 | 3645.48 | 31.92 | 39 | 0 |
| mixed | sqlite | small | 200 | on | document.update | ok | 3 | 3 | 366.19 | 3513.84 | 3513.84 | 1.51 | 2 | 0 |
| issues | postgres | small | burst | off | issue.comment | ok | 3 | 20 | 2865.02 | 3508.75 | 3511.94 | 10.07 | 0 | 0 |
| issues | sqlite | medium | 200 | on | issue.history | ok | 3 | 19 | 909.36 | 3503.03 | 3503.03 | 9.56 | 8 | 0 |
| search | postgres | medium | 50 | on | issue.list | ok | 3 | 7 | 1945.27 | 3500.66 | 3500.66 | 3.6 | 0 | 0 |
| comments | sqlite | small | burst | off | search | ok | 3 | 14 | 1180.85 | 3495.8 | 3495.8 | 7.04 | 0 | 0 |
| mixed | postgres | medium | 200 | off | apikey.issue.list | ok | 3 | 8 | 1636.08 | 3489.49 | 3489.49 | 4.12 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 200 | off | sync.changes | ok | 3 | 16 | 2446.59 | 3489.06 | 3804.48 | 8.1 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 200 | on | issue.list | ok | 3 | 72 | 750.82 | 3486.41 | 10610.88 | 36.17 | 0 | 0 |
| issues | postgres | small | burst | on | issue.delete | ok | 3 | 1 | 3455.33 | 3455.33 | 3455.33 | 0.5 | 0 | 0 |
| projects | postgres | medium | burst | off | issue.groups | ok | 3 | 35 | 2574.55 | 3455.11 | 3584.09 | 17.97 | 0 | 0 |
| integrations | sqlite | medium | 50 | off | issue.list | ok | 3 | 8 | 177.83 | 3434.56 | 3434.56 | 4.04 | 0 | 0 |
| integrations | sqlite | medium | 50 | off | notifications | ok | 3 | 5 | 188.85 | 3426.91 | 3426.91 | 2.55 | 0 | 0 |
| projects | sqlite | small | burst | off | search | ok | 3 | 30 | 1315.57 | 3424.39 | 3852.81 | 15.07 | 0 | 0 |
| issues | postgres | small | burst | on | issue.update | ok | 3 | 76 | 2435.14 | 3424.06 | 3516.49 | 38.22 | 3 | 0 |
| integrations | sqlite | medium | 10 | off | notifications | ok | 3 | 1 | 3415.08 | 3415.08 | 3415.08 | 0.5 | 0 | 0 |
| documents-api | sqlite | small | 50 | on | document.create | ok | 3 | 10 | 1675.02 | 3410.52 | 3410.52 | 5.02 | 0 | 0 |
| issues | sqlite | medium | burst | on | issue.groups | ok | 3 | 35 | 785.7 | 3406.69 | 3991.29 | 17.6 | 0 | 0 |
| mixed | sqlite | medium | 50 | on | search | ok | 2 | 4 | 2756.99 | 3405.73 | 3405.73 | 2.01 | 0 | 0 |
| mixed | postgres | medium | burst | off | issue.detail | ok | 3 | 67 | 1572.5 | 3396.16 | 3577.87 | 34.41 | 38 | 0 |
| mixed | postgres | medium | 200 | off | issue.detail | ok | 3 | 48 | 3106.94 | 3395.14 | 3715.63 | 24.53 | 29 | 0 |
| mixed | postgres | medium | 50 | on | issue.create | ok | 3 | 1 | 3136.72 | 3394.9 | 3394.9 | 0.51 | 0 | 0 |
| mixed | postgres | small | 50 | on | document.create | ok | 1 | 2 | 349.12 | 3374.07 | 3374.07 | 1 | 0 | 0 |
| session | postgres | medium | burst | on | document.detail | ok | 3 | 18 | 1908.09 | 3360.98 | 3619.3 | 9.08 | 5 | 0 |
| api-sdk-mcp | sqlite | medium | 50 | on | issue.detail | ok | 3 | 12 | 546.77 | 3359.85 | 3359.85 | 6.04 | 6 | 0 |
| issues | sqlite | medium | 1 | off | issue.update | ok | 1 | 1 | 3359.84 | 3359.84 | 3359.84 | 0.5 | 0 | 0 |
| mixed | postgres | medium | 200 | on | document.create | ok | 2 | 1 | 3354.03 | 3354.03 | 3354.03 | 0.5 | 0 | 0 |
| realtime | sqlite | small | 200 | off | document.update | ok | 3 | 52 | 2775.57 | 3349.9 | 3363.96 | 26.11 | 46 | 0 |
| realtime | sqlite | small | 200 | off | project.update | ok | 3 | 36 | 2460.47 | 3345.54 | 3347.41 | 18.08 | 0 | 0 |
| projects | sqlite | small | 200 | off | notifications | ok | 3 | 28 | 1052.14 | 3339.05 | 3939.37 | 14.1 | 0 | 0 |
| inbox | sqlite | small | 200 | off | issue.list | ok | 3 | 35 | 1357.61 | 3337.64 | 3760.86 | 17.56 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 200 | on | document.detail | ok | 3 | 39 | 1913.95 | 3336.14 | 3456.35 | 19.59 | 0 | 0 |
| issues | sqlite | small | burst | off | sync.changes | ok | 3 | 22 | 1764.61 | 3324 | 3324 | 11.05 | 0 | 0 |
| mixed | postgres | small | burst | on | loop.settings.update | ok | 2 | 1 | 3321.97 | 3321.97 | 3321.97 | 0.5 | 0 | 0 |
| search | sqlite | medium | 10 | off | sync.changes | ok | 1 | 1 | 3320.43 | 3320.43 | 3320.43 | 0.5 | 0 | 0 |
| issues | sqlite | medium | 50 | off | sync.changes | ok | 3 | 7 | 1056.26 | 3319.48 | 3319.48 | 3.51 | 0 | 0 |
| mixed | postgres | small | burst | on | issue.comment | ok | 3 | 20 | 2421.93 | 3313.16 | 3400 | 10.06 | 1 | 0 |
| mixed | postgres | medium | burst | off | project.detail | ok | 3 | 5 | 1754.14 | 3308.04 | 3308.04 | 2.59 | 0 | 0 |
| projects | sqlite | medium | 200 | off | issue.detail | ok | 3 | 5 | 1028.39 | 3307.49 | 3307.49 | 2.51 | 5 | 0 |
| documents-api | sqlite | small | 200 | off | search | ok | 3 | 19 | 3007.21 | 3306.68 | 3306.68 | 9.51 | 0 | 0 |
| inbox | sqlite | medium | burst | on | sync.changes | ok | 3 | 157 | 4.08 | 3303.53 | 3771.05 | 79.26 | 0 | 0 |
| documents-api | postgres | small | burst | on | search | ok | 3 | 58 | 877.19 | 3301.09 | 4739.72 | 29.23 | 0 | 0 |
| issues | sqlite | medium | 200 | on | issue.list | ok | 3 | 90 | 873.79 | 3294.88 | 4694.95 | 45.23 | 0 | 0 |
| integrations | sqlite | medium | 50 | off | issue.detail | ok | 3 | 1 | 3293.21 | 3293.21 | 3293.21 | 0.51 | 1 | 0 |
| mixed | postgres | medium | 200 | off | notifications | ok | 3 | 15 | 1007.37 | 3291.83 | 3291.83 | 7.66 | 0 | 0 |
| inbox | sqlite | small | burst | off | issue.detail | ok | 3 | 56 | 1067.08 | 3290.69 | 4721.18 | 28.16 | 0 | 0 |
| projects | postgres | medium | 200 | off | project.detail | ok | 3 | 61 | 1295.11 | 3289.04 | 3768.24 | 30.75 | 0 | 0 |
| mixed | postgres | small | burst | on | issue.update | ok | 3 | 55 | 1778.05 | 3284.77 | 3504.27 | 27.66 | 13 | 0 |
| mixed | postgres | medium | 200 | on | apikey.issue.list | ok | 3 | 7 | 2719.71 | 3281.24 | 3281.24 | 3.53 | 0 | 0 |
| comments | postgres | small | burst | off | issue.update | ok | 3 | 41 | 2655.11 | 3281.12 | 3315.29 | 20.63 | 0 | 0 |
| mixed | sqlite | small | 200 | on | issue.update | ok | 3 | 27 | 2771.65 | 3280.7 | 4493.54 | 13.56 | 0 | 0 |
| projects | postgres | medium | 10 | off | search | ok | 2 | 1 | 3261.63 | 3280.5 | 3280.5 | 0.5 | 0 | 0 |
| realtime | postgres | medium | 50 | off | issue.update | ok | 3 | 26 | 341.83 | 3276.68 | 3380.77 | 13.1 | 12 | 0 |
| integrations | postgres | medium | burst | off | issue.list | ok | 3 | 22 | 2171.7 | 3268.56 | 3278.86 | 11.31 | 0 | 0 |
| mixed | postgres | medium | 200 | off | loop.list | ok | 3 | 2 | 3267.81 | 3267.81 | 3267.81 | 1.01 | 0 | 0 |
| issues | postgres | small | burst | on | issue.comment | ok | 3 | 28 | 2822.85 | 3248.78 | 3420.44 | 14.08 | 0 | 0 |
| mixed | postgres | medium | burst | off | issue.history | ok | 3 | 14 | 2502.1 | 3247.96 | 3247.96 | 7.24 | 10 | 0 |
| issues | postgres | small | burst | on | issue.delete.create | ok | 3 | 25 | 2364.43 | 3245.58 | 3292.76 | 12.57 | 0 | 0 |
| search | sqlite | small | 50 | off | issue.list | ok | 3 | 7 | 1437.99 | 3244.19 | 3244.19 | 3.5 | 0 | 0 |
| realtime | postgres | medium | 50 | off | issue.comment | ok | 3 | 15 | 424.07 | 3241.46 | 3241.46 | 7.56 | 3 | 0 |
| integrations | postgres | small | 50 | off | workflow.run | ok | 3 | 2 | 1808.53 | 3238.16 | 3238.16 | 1 | 0 | 0 |
| issues | postgres | small | burst | off | page.bootstrap | ok | 3 | 24 | 1736.76 | 3235.55 | 4133.15 | 12.07 | 0 | 0 |
| projects | postgres | medium | burst | off | issue.list | ok | 3 | 31 | 2134.57 | 3233.28 | 3423.79 | 15.69 | 0 | 0 |
| comments | postgres | small | burst | off | issue.comment | ok | 3 | 117 | 2538.71 | 3231.36 | 3314.04 | 58.87 | 0 | 0 |
| documents-api | sqlite | medium | burst | on | issue.detail | ok | 3 | 21 | 290.28 | 3215.81 | 4919.8 | 10.58 | 21 | 0 |
| mixed | postgres | small | 50 | off | document.detail | ok | 3 | 3 | 102.54 | 3214.61 | 3214.61 | 1.5 | 0 | 0 |
| mixed | postgres | medium | burst | on | project.list | ok | 3 | 3 | 2673.55 | 3204.45 | 3204.45 | 1.51 | 0 | 0 |
| issues | sqlite | medium | 50 | on | issue.update | ok | 3 | 14 | 34.94 | 3204.08 | 3204.08 | 7.02 | 6 | 0 |
| issues | postgres | small | burst | on | issue.create | ok | 3 | 23 | 2534.08 | 3201.92 | 3438.65 | 11.57 | 0 | 0 |
| integrations | sqlite | small | 200 | off | search | ok | 3 | 15 | 1493.61 | 3196.52 | 3196.52 | 7.53 | 0 | 0 |
| issues | sqlite | medium | 50 | off | issue.delete.create | ok | 3 | 2 | 1153.76 | 3195.87 | 3195.87 | 1 | 0 | 0 |
| mixed | postgres | medium | 200 | off | project.detail | ok | 3 | 5 | 3152.53 | 3189.45 | 3189.45 | 2.58 | 0 | 0 |
| search | postgres | small | 50 | off | document.detail | ok | 3 | 8 | 190.13 | 3186.56 | 3186.56 | 4.02 | 0 | 0 |
| mixed | postgres | medium | 200 | on | loop.list | ok | 3 | 3 | 3113.99 | 3184.06 | 3184.06 | 1.51 | 0 | 0 |
| mixed | sqlite | small | burst | on | document.create | ok | 3 | 1 | 2633.13 | 3183.26 | 3183.26 | 0.5 | 0 | 0 |
| session | sqlite | medium | 200 | off | notifications | ok | 3 | 28 | 1117.39 | 3171.65 | 3226.82 | 14.08 | 0 | 0 |
| mixed | sqlite | medium | 50 | off | admin.oauth-apps | ok | 1 | 1 | 3163.4 | 3163.4 | 3163.4 | 0.5 | 0 | 0 |
| mixed | postgres | medium | burst | off | apikey.issue.list | ok | 3 | 7 | 1297.19 | 3161.1 | 3161.1 | 3.6 | 0 | 0 |
| issues | sqlite | small | burst | off | issue.history | ok | 3 | 22 | 707.19 | 3152.94 | 3445.26 | 11.05 | 0 | 0 |
| session | postgres | medium | burst | off | search | ok | 3 | 7 | 2923.51 | 3152.57 | 3152.57 | 3.6 | 0 | 0 |
| mixed | sqlite | medium | 50 | on | label.create | ok | 1 | 1 | 3149.97 | 3149.97 | 3149.97 | 0.5 | 0 | 0 |
| realtime | postgres | medium | 10 | off | issue.update | ok | 3 | 6 | 81.07 | 3149.42 | 3149.42 | 3.02 | 2 | 0 |
| realtime | postgres | small | burst | on | issue.comment | ok | 3 | 78 | 1789.85 | 3148.52 | 3475.48 | 39.34 | 16 | 0 |
| search | postgres | small | burst | on | notifications | ok | 3 | 19 | 674.57 | 3130.9 | 3130.9 | 9.56 | 0 | 0 |
| mixed | sqlite | medium | 50 | off | admin.api-keys | ok | 1 | 1 | 3128.98 | 3128.98 | 3128.98 | 0.5 | 0 | 0 |
| mixed | postgres | small | 50 | on | view.create | ok | 2 | 1 | 3127.19 | 3127.19 | 3127.19 | 0.5 | 0 | 0 |
| mixed | postgres | small | 50 | on | issue.create | ok | 3 | 2 | 2540.74 | 3118.17 | 3118.17 | 1 | 0 | 0 |
| mixed | postgres | medium | 1 | off | search | ok | 1 | 1 | 3115.26 | 3115.26 | 3115.26 | 0.5 | 0 | 0 |
| mixed | postgres | small | burst | on | search | ok | 3 | 41 | 625.95 | 3112.61 | 4457.99 | 20.62 | 0 | 0 |
| documents-api | postgres | medium | 50 | off | issue.list | ok | 3 | 6 | 641.85 | 3111.29 | 3111.29 | 3.04 | 2 | 0 |
| projects | postgres | medium | 50 | on | issue.groups | ok | 3 | 16 | 2358.05 | 3104.48 | 3104.48 | 8.27 | 1 | 0 |
| documents-api | postgres | small | burst | off | issue.list | ok | 3 | 24 | 100.53 | 3104.2 | 3115.98 | 12.09 | 2 | 0 |
| issues | sqlite | medium | burst | on | issue.history | ok | 3 | 32 | 889.88 | 3104.14 | 3513.49 | 16.09 | 15 | 0 |
| documents-api | postgres | small | burst | off | sync.changes | ok | 3 | 34 | 176.28 | 3100.67 | 3187.42 | 17.13 | 3 | 0 |
| projects | postgres | medium | 50 | off | issue.groups | ok | 3 | 12 | 442.5 | 3100 | 3100 | 6.02 | 3 | 0 |
| issues | postgres | medium | burst | off | issue.list | ok | 3 | 62 | 2021.8 | 3098.93 | 3692.14 | 31.61 | 0 | 0 |
| mixed | postgres | medium | burst | off | admin.api-keys | ok | 2 | 2 | 2511.11 | 3098.65 | 3098.65 | 1.02 | 1 | 0 |
| issues | sqlite | small | burst | off | issue.list | ok | 3 | 85 | 1409.53 | 3098.35 | 3192 | 42.7 | 0 | 0 |
| mixed | postgres | medium | burst | off | document.create | ok | 2 | 1 | 3098.23 | 3098.23 | 3098.23 | 0.51 | 0 | 0 |
| realtime | postgres | medium | burst | off | issue.comment | ok | 3 | 58 | 2082.45 | 3096.67 | 3142.55 | 29.95 | 24 | 0 |
| issues | sqlite | small | burst | off | issue.detail | ok | 3 | 76 | 2024.85 | 3095.03 | 3225.6 | 38.19 | 0 | 0 |
| issues | postgres | medium | burst | off | sync.changes | ok | 3 | 14 | 3012.02 | 3094.96 | 3094.96 | 7.11 | 0 | 0 |
| mixed | postgres | medium | burst | off | apikey.create | ok | 2 | 1 | 3093.02 | 3093.02 | 3093.02 | 0.51 | 1 | 0 |
| projects | postgres | medium | 50 | off | project.update | ok | 3 | 7 | 1142.72 | 3085.36 | 3085.36 | 3.51 | 1 | 0 |
| comments | postgres | medium | 200 | off | issue.detail | ok | 3 | 104 | 163.22 | 3084.57 | 3117.85 | 52.47 | 84 | 0 |
| projects | postgres | medium | 50 | off | issue.list | ok | 3 | 13 | 338.61 | 3084.52 | 3084.52 | 6.53 | 4 | 0 |
| projects | postgres | medium | 50 | off | project.list | ok | 3 | 26 | 1079.7 | 3084.17 | 3092.68 | 13.05 | 8 | 0 |
| projects | postgres | medium | 200 | on | issue.detail | ok | 2 | 3 | 1067.62 | 3084.13 | 3084.13 | 1.51 | 3 | 0 |
| documents-api | sqlite | small | 200 | on | document.detail | ok | 3 | 121 | 1140.34 | 3084.11 | 3910.58 | 60.72 | 0 | 0 |
| documents-api | sqlite | small | 50 | on | document.delete | ok | 3 | 3 | 2182.67 | 3077.76 | 3077.76 | 1.51 | 0 | 0 |
| integrations | sqlite | small | 200 | on | issue.detail | ok | 2 | 2 | 2891.44 | 3072.73 | 3072.73 | 1 | 0 | 0 |
| documents-api | postgres | medium | 200 | off | issue.list | ok | 3 | 28 | 1089.12 | 3066.85 | 3069.88 | 14.1 | 7 | 0 |
| realtime | postgres | medium | 200 | on | issue.update | ok | 3 | 107 | 325.46 | 3066.35 | 3469.78 | 54.91 | 70 | 0 |
| issues | postgres | medium | burst | off | issue.detail | ok | 3 | 56 | 1449.96 | 3065.87 | 3124.85 | 28.55 | 33 | 0 |
| mixed | postgres | medium | burst | off | project.update | ok | 2 | 3 | 3036.1 | 3065.81 | 3065.81 | 1.53 | 3 | 0 |
| comments | postgres | medium | 200 | off | notifications | ok | 3 | 41 | 67.03 | 3065.64 | 3103.4 | 20.65 | 6 | 0 |
| api-sdk-mcp | postgres | medium | 200 | on | document.detail | ok | 3 | 29 | 1831.11 | 3063.48 | 3699.3 | 14.59 | 0 | 0 |
| mixed | postgres | medium | 50 | off | issue.detail | ok | 3 | 18 | 397.55 | 3062.58 | 3062.58 | 9.08 | 9 | 0 |
| documents-api | postgres | medium | 10 | off | document.update | ok | 3 | 3 | 3012.98 | 3061.29 | 3061.29 | 1.51 | 3 | 0 |
| projects | sqlite | small | 50 | on | project.update | ok | 3 | 12 | 1867.01 | 3055.22 | 3055.22 | 6.01 | 0 | 0 |
| documents-api | postgres | medium | 10 | off | document.delete | ok | 3 | 2 | 2399.74 | 3053.84 | 3053.84 | 1 | 0 | 0 |
| comments | postgres | medium | 200 | off | sync.changes | ok | 3 | 41 | 157.26 | 3053.6 | 3116.61 | 20.68 | 8 | 0 |
| projects | postgres | medium | 50 | off | project.detail | ok | 3 | 20 | 31.98 | 3051.49 | 3112.12 | 10.09 | 5 | 0 |
| realtime | postgres | small | 200 | on | issue.update | ok | 3 | 79 | 1651.26 | 3049.67 | 3136.4 | 39.7 | 0 | 0 |
| session | sqlite | small | burst | off | document.detail | ok | 3 | 36 | 2701.1 | 3041.9 | 3184.07 | 18.1 | 0 | 0 |
| mixed | postgres | small | burst | off | document.delete | ok | 1 | 1 | 3040.56 | 3040.56 | 3040.56 | 0.51 | 1 | 0 |
| comments | postgres | small | 200 | off | issue.update | ok | 3 | 47 | 2467.15 | 3040.13 | 3067.74 | 23.65 | 0 | 0 |
| integrations | sqlite | medium | 1 | on | admin.webhooks | ok | 2 | 1 | 3035.23 | 3035.23 | 3035.23 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 200 | off | project.detail | ok | 3 | 8 | 620.75 | 3034.49 | 3034.49 | 4.03 | 0 | 0 |
| mixed | postgres | medium | 50 | off | issue.list | ok | 3 | 16 | 1001.54 | 3032.47 | 3032.47 | 8.15 | 6 | 0 |
| realtime | postgres | medium | 10 | off | document.update | ok | 3 | 2 | 67.63 | 3031.56 | 3031.56 | 1.01 | 2 | 0 |
| issues | sqlite | small | burst | off | issue.groups | ok | 3 | 35 | 975.49 | 3030.43 | 3113.38 | 17.58 | 0 | 0 |
| session | sqlite | small | burst | off | project.list | ok | 3 | 37 | 2692.8 | 3029.62 | 3052.68 | 18.6 | 0 | 0 |
| mixed | postgres | medium | 50 | off | apikey.create | ok | 1 | 1 | 3028.66 | 3028.66 | 3028.66 | 0.51 | 1 | 0 |
| inbox | sqlite | small | 200 | off | sync.changes | ok | 3 | 80 | 670.4 | 3025.52 | 3372.7 | 40.16 | 0 | 0 |
| documents-api | sqlite | small | 200 | off | sync.changes | ok | 3 | 19 | 1722.16 | 3025.31 | 3085.46 | 9.53 | 0 | 0 |
| mixed | postgres | medium | 50 | off | sync.changes | ok | 3 | 6 | 519.45 | 3025.22 | 3025.22 | 3.05 | 3 | 0 |
| documents-api | sqlite | small | 200 | off | issue.detail | ok | 3 | 20 | 1136.16 | 3024.88 | 3153.09 | 10.01 | 0 | 0 |
| mixed | postgres | small | 50 | off | project.update | ok | 2 | 2 | 306.15 | 3024.86 | 3024.86 | 1 | 0 | 0 |
| mixed | postgres | medium | 50 | off | document.create | ok | 1 | 1 | 3024.68 | 3024.68 | 3024.68 | 0.51 | 1 | 0 |
| comments | postgres | small | 200 | off | issue.comment | ok | 3 | 111 | 2597.04 | 3024.36 | 3066.54 | 55.85 | 0 | 0 |
| mixed | postgres | medium | burst | off | admin.webhooks | ok | 2 | 1 | 3020.86 | 3022.77 | 3022.77 | 0.51 | 0 | 0 |
| documents-api | postgres | medium | 200 | off | document.delete | ok | 1 | 1 | 3022.65 | 3022.65 | 3022.65 | 0.51 | 1 | 0 |
| documents-api | postgres | medium | 200 | off | sync.changes | ok | 3 | 24 | 124.26 | 3021.73 | 3044.51 | 12.15 | 4 | 0 |
| issues | postgres | medium | burst | off | issue.history | ok | 3 | 18 | 1457.92 | 3020.91 | 3020.91 | 9.14 | 9 | 0 |
| mixed | postgres | small | 50 | on | issue.comment | ok | 3 | 4 | 2293.72 | 3020.75 | 3020.75 | 2.02 | 0 | 0 |
| documents-api | postgres | medium | burst | off | issue.list | ok | 3 | 25 | 1487.89 | 3019.63 | 3023.81 | 12.64 | 0 | 0 |
| mixed | postgres | medium | 50 | off | team.settings | ok | 2 | 1 | 3017.39 | 3017.39 | 3017.39 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | 50 | off | issue.update | ok | 3 | 4 | 2393.42 | 3017.39 | 3017.39 | 2 | 1 | 0 |
| mixed | postgres | medium | 50 | off | issue.delete.create | ok | 2 | 1 | 3015.75 | 3015.75 | 3015.75 | 0.5 | 0 | 0 |
| documents-api | postgres | medium | 50 | off | issue.detail | ok | 3 | 4 | 3012.61 | 3015.34 | 3015.34 | 2.03 | 4 | 0 |
| mixed | postgres | medium | 50 | off | issue.history | ok | 3 | 3 | 168.63 | 3012.62 | 3012.62 | 1.51 | 2 | 0 |
| documents-api | postgres | medium | 50 | off | sync.changes | ok | 3 | 7 | 72.27 | 3011.82 | 3011.82 | 3.54 | 2 | 0 |
| documents-api | postgres | medium | 10 | off | search | ok | 2 | 2 | 1496.12 | 3011.36 | 3011.36 | 1.01 | 0 | 0 |
| realtime | postgres | medium | burst | off | issue.update | ok | 3 | 98 | 1315.83 | 3010.77 | 3192.55 | 50.61 | 51 | 0 |
| comments | sqlite | medium | 200 | on | issue.detail | ok | 3 | 159 | 694.65 | 3009.18 | 3492.3 | 79.92 | 123 | 0 |
| projects | postgres | medium | 50 | off | notifications | ok | 3 | 5 | 41.27 | 3008.95 | 3008.95 | 2.51 | 1 | 0 |
| documents-api | postgres | medium | 10 | off | document.detail | ok | 3 | 8 | 37.49 | 3008.72 | 3008.72 | 4.02 | 0 | 0 |
| mixed | mysql | medium | 10 | off | issue.update | ok | 2 | 2 | 80.6 | 3006.32 | 3006.32 | 1 | 1 | 0 |
| projects | sqlite | medium | burst | off | issue.detail | ok | 3 | 5 | 438.4 | 3001.41 | 3001.41 | 2.52 | 5 | 0 |
| api-sdk-mcp | sqlite | small | burst | off | notifications | ok | 3 | 29 | 1045.59 | 2996.42 | 3460.11 | 14.57 | 0 | 0 |
| issues | sqlite | medium | 50 | off | issue.comment | ok | 3 | 5 | 998.12 | 2996.38 | 2996.38 | 2.51 | 2 | 0 |
| realtime | postgres | small | 200 | off | issue.update | ok | 3 | 85 | 1363.4 | 2992.19 | 3163.25 | 42.74 | 0 | 0 |
| session | postgres | medium | burst | on | project.list | ok | 3 | 17 | 1858.35 | 2985.98 | 3134.23 | 8.58 | 0 | 0 |
| mixed | postgres | small | 200 | on | issue.comment | ok | 3 | 16 | 1872.49 | 2982.42 | 2982.42 | 8.13 | 0 | 0 |
| mixed | postgres | medium | burst | off | notifications | ok | 3 | 7 | 1237.38 | 2970.52 | 2970.52 | 3.62 | 0 | 0 |
| documents-api | sqlite | small | 200 | off | issue.list | ok | 3 | 23 | 1137.21 | 2970.41 | 3108.73 | 11.57 | 0 | 0 |
| session | postgres | medium | burst | on | issue.list | ok | 3 | 51 | 2240.76 | 2961.37 | 3631.4 | 25.92 | 0 | 0 |
| mixed | postgres | small | 50 | on | issue.update | ok | 3 | 9 | 207.99 | 2950.05 | 2950.05 | 4.55 | 0 | 0 |
| comments | sqlite | small | burst | off | issue.detail | ok | 3 | 116 | 557.33 | 2944.78 | 3224.52 | 58.36 | 0 | 0 |
| mixed | sqlite | small | burst | off | project.detail | ok | 3 | 9 | 356.61 | 2943.19 | 2943.19 | 4.52 | 0 | 0 |
| search | sqlite | small | 50 | off | notifications | ok | 3 | 2 | 497.64 | 2935.66 | 2935.66 | 1 | 0 | 0 |
| mixed | postgres | small | 200 | on | issue.update | ok | 3 | 37 | 2057.74 | 2931.05 | 2972.31 | 18.83 | 0 | 0 |
| session | sqlite | medium | burst | on | issue.list | ok | 3 | 84 | 1173.19 | 2928.63 | 3331.55 | 42.26 | 0 | 0 |
| mixed | sqlite | small | burst | off | issue.detail | ok | 3 | 101 | 906.36 | 2927.62 | 3622.91 | 50.74 | 0 | 0 |
| mixed | sqlite | medium | 50 | off | loop.settings | ok | 1 | 1 | 2925.63 | 2925.63 | 2925.63 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 200 | on | issue.list | ok | 3 | 51 | 2095.23 | 2922.97 | 3098.19 | 25.68 | 0 | 0 |
| issues | postgres | small | 200 | on | issue.comment | ok | 3 | 20 | 1986.82 | 2921.71 | 2921.71 | 10.06 | 0 | 0 |
| session | sqlite | small | burst | off | search | ok | 3 | 11 | 69.95 | 2918.49 | 2918.49 | 5.52 | 0 | 0 |
| mixed | sqlite | medium | 50 | off | apikey.create | ok | 1 | 1 | 2906.15 | 2906.15 | 2906.15 | 0.5 | 0 | 0 |
| mixed | postgres | small | 200 | on | issue.create | ok | 3 | 3 | 1597.09 | 2904.3 | 2904.3 | 1.53 | 0 | 0 |
| mixed | postgres | medium | burst | off | loop.list | ok | 2 | 2 | 1310.96 | 2901.44 | 2901.44 | 1.03 | 0 | 0 |
| projects | postgres | small | burst | off | notifications | ok | 3 | 33 | 141.23 | 2895.52 | 2907.03 | 16.84 | 0 | 0 |
| realtime | postgres | medium | 200 | on | issue.comment | ok | 3 | 62 | 1401.91 | 2892.54 | 3918.2 | 31.24 | 30 | 0 |
| session | sqlite | medium | burst | on | search | ok | 3 | 10 | 1863.97 | 2886.22 | 2886.22 | 5.03 | 0 | 0 |
| integrations | sqlite | small | burst | off | search | ok | 3 | 23 | 1616.39 | 2879.64 | 2879.64 | 11.55 | 0 | 0 |
| documents-api | postgres | small | 200 | on | search | ok | 3 | 48 | 458.56 | 2877.98 | 4115.57 | 24.17 | 0 | 0 |
| issues | postgres | medium | 50 | off | issue.delete.create | ok | 3 | 2 | 1962.24 | 2873.29 | 2873.29 | 1.02 | 0 | 0 |
| mixed | sqlite | small | burst | on | apikey.revoke | ok | 1 | 1 | 2858.85 | 2858.85 | 2858.85 | 0.5 | 0 | 0 |
| issues | sqlite | medium | 50 | on | issue.delete.create | ok | 3 | 5 | 410.03 | 2851.26 | 2851.26 | 2.51 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 50 | off | notifications | ok | 3 | 11 | 287.72 | 2843.56 | 2843.56 | 5.54 | 0 | 0 |
| mixed | sqlite | small | 200 | off | loop.list | ok | 3 | 4 | 774.33 | 2843.4 | 2843.4 | 2.01 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 200 | on | project.list | ok | 3 | 32 | 1528.91 | 2841.71 | 3165.73 | 16.1 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 10 | off | search | ok | 3 | 5 | 2415.94 | 2834.61 | 2834.61 | 2.51 | 0 | 0 |
| realtime | sqlite | medium | 50 | on | project.update | ok | 3 | 10 | 1711.32 | 2826.68 | 2826.68 | 5.02 | 0 | 0 |
| realtime | postgres | small | burst | off | issue.update | ok | 3 | 82 | 2013.21 | 2823.47 | 2844.31 | 41.68 | 0 | 0 |
| mixed | postgres | medium | burst | on | admin.oauth-apps | ok | 3 | 2 | 2529 | 2821.87 | 2821.87 | 1.01 | 0 | 0 |
| session | postgres | medium | 200 | off | document.detail | ok | 3 | 24 | 2080.38 | 2819.03 | 2926.66 | 12.09 | 0 | 0 |
| issues | sqlite | small | 200 | off | issue.create | ok | 3 | 14 | 2350.99 | 2817.25 | 2817.25 | 7.05 | 0 | 0 |
| comments | postgres | medium | 50 | off | issue.comment | ok | 3 | 47 | 238.33 | 2813.45 | 2813.45 | 23.59 | 15 | 0 |
| projects | postgres | small | 50 | off | project.update | ok | 3 | 9 | 601.92 | 2810.48 | 2810.48 | 4.53 | 0 | 0 |
| mixed | postgres | small | 200 | on | search | ok | 3 | 26 | 396.51 | 2806.63 | 3805.9 | 13.23 | 0 | 0 |
| issues | postgres | small | 200 | on | issue.update | ok | 3 | 57 | 2023.16 | 2797.85 | 2936.55 | 28.64 | 0 | 0 |
| inbox | postgres | medium | 200 | on | issue.list | ok | 3 | 39 | 2274.82 | 2796.46 | 2912.44 | 20.24 | 0 | 0 |
| mixed | mysql | small | 50 | off | document.update | ok | 3 | 1 | 1532.8 | 2796.04 | 2796.04 | 0.5 | 1 | 0 |
| mixed | sqlite | small | burst | off | issue.list | ok | 3 | 74 | 474.9 | 2795.86 | 3944.39 | 37.18 | 0 | 0 |
| issues | postgres | medium | 50 | on | issue.update | ok | 3 | 13 | 392.6 | 2793.15 | 2793.15 | 6.53 | 6 | 0 |
| issues | sqlite | medium | 200 | on | issue.groups | ok | 3 | 36 | 750.59 | 2791.03 | 4651.56 | 18.09 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 200 | off | issue.detail | ok | 3 | 20 | 1417.89 | 2787.84 | 2787.84 | 10.08 | 5 | 0 |
| search | sqlite | medium | burst | on | issue.list | ok | 3 | 27 | 1334.19 | 2784.39 | 15444.81 | 13.58 | 0 | 0 |
| issues | postgres | medium | 50 | on | issue.delete.create | ok | 3 | 3 | 2066.69 | 2782.84 | 2782.84 | 1.51 | 0 | 0 |
| session | sqlite | medium | burst | off | issue.list | ok | 3 | 50 | 515.36 | 2779.41 | 4196.15 | 25.18 | 0 | 0 |
| realtime | postgres | small | burst | off | issue.comment | ok | 3 | 45 | 1936.48 | 2776.13 | 2795.15 | 22.76 | 0 | 0 |
| mixed | sqlite | small | burst | on | view.delete | ok | 1 | 1 | 2769.1 | 2769.1 | 2769.1 | 0.5 | 0 | 0 |
| projects | postgres | small | burst | off | issue.detail | ok | 3 | 11 | 469.69 | 2766.85 | 2766.85 | 5.61 | 0 | 0 |
| inbox | sqlite | small | 200 | off | notifications | ok | 3 | 189 | 991.92 | 2764.52 | 3247.51 | 94.87 | 0 | 0 |
| mixed | postgres | small | 200 | on | apikey.create | ok | 2 | 1 | 2732.2 | 2764.06 | 2764.06 | 0.51 | 0 | 0 |
| issues | sqlite | small | 200 | off | issue.delete.create | ok | 3 | 11 | 2424.55 | 2763.44 | 2763.44 | 5.55 | 0 | 0 |
| session | postgres | medium | 200 | off | project.list | ok | 3 | 28 | 1835.38 | 2759.33 | 2777.4 | 14.1 | 0 | 0 |
| mixed | postgres | small | burst | on | document.update | ok | 3 | 7 | 294.33 | 2750.94 | 2750.94 | 3.52 | 7 | 0 |
| inbox | postgres | small | burst | on | search | ok | 3 | 65 | 817.67 | 2750.77 | 4195.88 | 32.7 | 0 | 0 |
| mixed | sqlite | medium | 200 | on | loop.settings | ok | 3 | 2 | 229.07 | 2747.83 | 2747.83 | 1.01 | 0 | 0 |
| documents-api | sqlite | small | 200 | on | issue.list | ok | 3 | 35 | 1581.42 | 2741 | 3453.28 | 17.58 | 0 | 0 |
| issues | postgres | small | 200 | on | issue.delete.create | ok | 3 | 15 | 1987.58 | 2739.39 | 2739.39 | 7.54 | 0 | 0 |
| projects | postgres | small | burst | off | issue.list | ok | 3 | 62 | 234.83 | 2735.84 | 2795.63 | 31.65 | 0 | 0 |
| mixed | sqlite | medium | 50 | off | search | ok | 3 | 2 | 2734.39 | 2734.39 | 2734.39 | 1 | 0 | 0 |
| integrations | sqlite | small | 200 | off | issue.list | ok | 3 | 36 | 668.24 | 2733.93 | 2836.59 | 18.06 | 0 | 0 |
| mixed | sqlite | medium | 50 | off | document.detail | ok | 3 | 2 | 2500.72 | 2732.62 | 2732.62 | 1 | 0 | 0 |
| comments | sqlite | medium | 50 | off | issue.update | ok | 3 | 13 | 266.73 | 2727.71 | 2727.71 | 6.52 | 5 | 0 |
| search | postgres | small | 50 | on | search | ok | 3 | 79 | 853.58 | 2726.17 | 5383.6 | 39.63 | 0 | 0 |
| issues | postgres | medium | 50 | off | issue.update | ok | 3 | 13 | 1909.51 | 2725.57 | 2725.57 | 6.53 | 4 | 0 |
| integrations | postgres | small | 50 | on | admin.webhooks | ok | 3 | 34 | 723.22 | 2715.89 | 2880.47 | 17.05 | 0 | 0 |
| search | postgres | small | burst | on | issue.list | ok | 3 | 38 | 465.69 | 2709.01 | 3346.12 | 19.15 | 0 | 0 |
| mixed | sqlite | medium | 50 | off | issue.list | ok | 3 | 13 | 2162.23 | 2708.67 | 2708.67 | 6.51 | 0 | 0 |
| mixed | sqlite | medium | 50 | off | team.settings | ok | 1 | 2 | 2627.75 | 2708.62 | 2708.62 | 1 | 0 | 0 |
| mixed | sqlite | medium | 50 | off | issue.detail | ok | 3 | 14 | 2378.18 | 2707.35 | 2707.35 | 7.02 | 7 | 0 |
| session | sqlite | medium | 200 | on | search | ok | 3 | 9 | 2115.05 | 2706.77 | 2706.77 | 4.53 | 0 | 0 |
| issues | sqlite | medium | 50 | off | issue.update | ok | 3 | 11 | 723.36 | 2703.14 | 2703.14 | 5.51 | 3 | 0 |
| issues | postgres | small | burst | off | issue.delete | ok | 3 | 1 | 2694 | 2694 | 2694 | 0.5 | 0 | 0 |
| search | postgres | small | burst | on | document.detail | ok | 3 | 38 | 747.15 | 2690.78 | 3673.77 | 19.15 | 0 | 0 |
| projects | postgres | small | burst | on | project.list | ok | 3 | 194 | 556.02 | 2684.61 | 2955.06 | 97.68 | 26 | 0 |
| issues | postgres | medium | 50 | on | issue.create | ok | 3 | 4 | 2246.06 | 2683.21 | 2683.21 | 2.01 | 0 | 0 |
| mixed | postgres | small | 50 | off | account.settings | ok | 3 | 3 | 1247.15 | 2681.85 | 2681.85 | 1.5 | 0 | 0 |
| projects | postgres | small | burst | off | issue.groups | ok | 3 | 77 | 110.09 | 2680.3 | 2965.05 | 39.3 | 0 | 0 |
| mixed | postgres | small | 200 | on | issue.delete.create | ok | 3 | 3 | 1732.2 | 2679.61 | 2679.61 | 1.53 | 0 | 0 |
| issues | sqlite | small | burst | off | issue.delete | ok | 3 | 1 | 2679.37 | 2679.37 | 2679.37 | 0.5 | 0 | 0 |
| issues | sqlite | small | burst | on | issue.create | ok | 3 | 10 | 2178.55 | 2673.74 | 2673.74 | 5.02 | 0 | 0 |
| mixed | postgres | small | burst | off | sync.changes | ok | 3 | 25 | 1063.42 | 2672.61 | 2672.61 | 12.58 | 1 | 0 |
| api-sdk-mcp | postgres | medium | 200 | off | apikey.issue.list | ok | 3 | 59 | 1238.89 | 2671 | 3352.88 | 29.86 | 0 | 0 |
| realtime | postgres | small | 200 | off | issue.comment | ok | 3 | 45 | 1718.96 | 2670.77 | 2748.07 | 22.89 | 0 | 0 |
| projects | sqlite | medium | 200 | off | notifications | ok | 3 | 19 | 783.09 | 2667.08 | 2944.99 | 9.57 | 0 | 0 |
| issues | sqlite | small | burst | on | issue.update | ok | 3 | 58 | 2075.75 | 2666.17 | 2779.71 | 29.14 | 1 | 0 |
| realtime | postgres | medium | burst | on | issue.comment | ok | 3 | 136 | 233.23 | 2665.78 | 3527.7 | 68.7 | 84 | 0 |
| documents-api | postgres | medium | 200 | on | issue.detail | ok | 3 | 15 | 412.53 | 2665.18 | 2665.18 | 7.55 | 15 | 0 |
| issues | postgres | medium | 50 | on | issue.comment | ok | 3 | 6 | 276.46 | 2664.59 | 2664.59 | 3.01 | 3 | 0 |
| mixed | sqlite | medium | 50 | off | sync.changes | ok | 3 | 5 | 2644.81 | 2649.52 | 2649.52 | 2.51 | 0 | 0 |
| projects | sqlite | small | burst | on | search | ok | 3 | 27 | 1312.64 | 2647.32 | 2724.09 | 13.57 | 0 | 0 |
| mixed | sqlite | medium | 50 | on | issue.groups | ok | 2 | 3 | 13.91 | 2645.97 | 2645.97 | 1.51 | 0 | 0 |
| comments | postgres | small | 200 | off | search | ok | 3 | 21 | 2092.55 | 2644.7 | 15056.98 | 10.57 | 1 | 0 |
| mixed | postgres | small | 50 | on | project.list | ok | 3 | 7 | 30.71 | 2641.76 | 2641.76 | 3.51 | 0 | 0 |
| issues | postgres | medium | 50 | off | issue.create | ok | 3 | 2 | 2204.58 | 2634.74 | 2634.74 | 1.02 | 0 | 0 |
| mixed | postgres | small | burst | off | issue.delete.create | ok | 1 | 2 | 2267.34 | 2628.65 | 2628.65 | 1.01 | 0 | 0 |
| mixed | postgres | small | 50 | on | search | ok | 3 | 10 | 73.63 | 2628.13 | 2628.13 | 5.04 | 0 | 0 |
| issues | postgres | small | 200 | on | issue.create | ok | 3 | 14 | 2343.6 | 2628.01 | 2628.01 | 7.04 | 0 | 0 |
| documents-api | sqlite | medium | 50 | off | document.delete | ok | 2 | 1 | 2623.32 | 2623.32 | 2623.32 | 0.5 | 0 | 0 |
| search | sqlite | medium | 10 | on | search | ok | 3 | 14 | 987.91 | 2617.81 | 2617.81 | 7.01 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 200 | on | notifications | ok | 3 | 34 | 1219.52 | 2616.71 | 2702.62 | 17.12 | 0 | 0 |
| inbox | postgres | small | 50 | on | search | ok | 3 | 16 | 185.89 | 2611.08 | 2611.08 | 8.04 | 0 | 0 |
| mixed | postgres | small | burst | on | issue.create | ok | 3 | 7 | 2181.63 | 2610.39 | 2610.39 | 3.52 | 0 | 0 |
| projects | postgres | small | burst | off | project.detail | ok | 3 | 118 | 127.23 | 2607.22 | 3009.67 | 60.23 | 0 | 0 |
| issues | sqlite | small | 200 | off | issue.update | ok | 3 | 32 | 2013.21 | 2606.77 | 2749.65 | 16.11 | 0 | 0 |
| mixed | postgres | small | 50 | on | sync.changes | ok | 3 | 8 | 44.16 | 2604.11 | 2604.11 | 4.01 | 0 | 0 |
| mixed | postgres | small | 50 | off | search | ok | 3 | 5 | 754.47 | 2595.67 | 2595.67 | 2.51 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 200 | on | apikey.issue.list | ok | 3 | 79 | 1375.06 | 2594.81 | 2867.38 | 39.76 | 0 | 0 |
| mixed | postgres | small | burst | on | loop.list | ok | 3 | 11 | 825.66 | 2590.89 | 2590.89 | 5.53 | 0 | 0 |
| comments | postgres | small | 200 | on | issue.update | ok | 3 | 51 | 1745.48 | 2590.55 | 2609.87 | 25.63 | 0 | 0 |
| projects | postgres | medium | 200 | off | issue.detail | ok | 3 | 3 | 1552.73 | 2585.42 | 2585.42 | 1.51 | 3 | 0 |
| integrations | postgres | medium | 200 | off | issue.list | ok | 3 | 27 | 1868.11 | 2574.23 | 2673.7 | 13.9 | 0 | 0 |
| mixed | postgres | small | burst | on | workflow.runs | ok | 3 | 5 | 1504.83 | 2565.11 | 2565.11 | 2.51 | 0 | 0 |
| search | sqlite | medium | 1 | off | search | ok | 3 | 2 | 534.51 | 2563.97 | 2563.97 | 1 | 0 | 0 |
| inbox | sqlite | small | burst | off | sync.changes | ok | 3 | 97 | 1051.98 | 2563.67 | 2669.23 | 48.77 | 0 | 0 |
| documents-api | postgres | small | 50 | off | search | ok | 3 | 10 | 506.36 | 2562.6 | 2562.6 | 5.01 | 0 | 0 |
| issues | sqlite | small | 200 | off | issue.comment | ok | 3 | 14 | 2162.42 | 2552.69 | 2552.69 | 7.06 | 0 | 0 |
| inbox | postgres | medium | burst | on | issue.list | ok | 3 | 42 | 1999.08 | 2552.08 | 2606.55 | 21.21 | 0 | 0 |
| mixed | postgres | small | 50 | on | document.detail | ok | 3 | 4 | 109.42 | 2551.89 | 2551.89 | 2.02 | 0 | 0 |
| comments | sqlite | small | burst | off | notifications | ok | 3 | 33 | 167.17 | 2551.56 | 2850.5 | 16.6 | 0 | 0 |
| mixed | postgres | medium | 200 | on | account.settings | ok | 3 | 4 | 2276.5 | 2548.59 | 2548.59 | 2.03 | 0 | 0 |
| mixed | postgres | small | 50 | on | notifications | ok | 3 | 6 | 17.17 | 2546.72 | 2546.72 | 3.03 | 0 | 0 |
| projects | postgres | medium | 50 | on | issue.list | ok | 3 | 13 | 773.27 | 2546.5 | 2546.5 | 6.72 | 3 | 0 |
| mixed | postgres | small | 50 | on | loop.list | ok | 2 | 3 | 7.55 | 2542.99 | 2542.99 | 1.5 | 0 | 0 |
| mixed | postgres | small | burst | on | sync.changes | ok | 3 | 48 | 483.17 | 2542.48 | 2619.82 | 24.14 | 12 | 0 |
| mixed | sqlite | small | 200 | on | issue.delete.create | ok | 3 | 2 | 2541.42 | 2541.42 | 2541.42 | 1 | 0 | 0 |
| mixed | postgres | medium | burst | on | loop.settings | ok | 1 | 2 | 1759.59 | 2541.19 | 2541.19 | 1.01 | 0 | 0 |
| inbox | postgres | medium | 10 | off | search | ok | 3 | 3 | 2292.86 | 2540.47 | 2540.47 | 1.51 | 0 | 0 |
| issues | sqlite | small | burst | on | issue.comment | ok | 3 | 26 | 2153.71 | 2536.09 | 2645.54 | 13.06 | 0 | 0 |
| integrations | postgres | medium | 1 | off | admin.webhooks | ok | 2 | 1 | 2528.47 | 2528.47 | 2528.47 | 0.5 | 0 | 0 |
| inbox | sqlite | small | burst | off | notifications | ok | 3 | 263 | 690.22 | 2527.27 | 2842.64 | 132.08 | 0 | 0 |
| issues | sqlite | medium | 50 | on | search | ok | 3 | 7 | 1157.86 | 2527.18 | 2527.18 | 3.52 | 0 | 0 |
| projects | sqlite | small | 200 | on | search | ok | 3 | 21 | 1692.39 | 2520 | 2566.74 | 10.54 | 0 | 0 |
| integrations | sqlite | medium | 10 | off | issue.list | ok | 2 | 1 | 2518.16 | 2518.16 | 2518.16 | 0.5 | 0 | 0 |
| inbox | postgres | medium | 200 | on | sync.changes | ok | 3 | 72 | 1962.55 | 2515.99 | 2632.3 | 37.38 | 0 | 0 |
| documents-api | postgres | medium | 50 | on | document.delete | ok | 2 | 1 | 2513.25 | 2513.25 | 2513.25 | 0.5 | 0 | 0 |
| mixed | postgres | small | burst | on | document.detail | ok | 3 | 21 | 314.63 | 2512.23 | 2512.23 | 10.56 | 7 | 0 |
| integrations | sqlite | small | burst | off | issue.list | ok | 3 | 39 | 124.74 | 2510.94 | 2663.62 | 19.58 | 0 | 0 |
| projects | postgres | small | 200 | off | issue.list | ok | 3 | 56 | 118.97 | 2509.25 | 2612.54 | 28.15 | 0 | 0 |
| mixed | mysql | small | 50 | off | project.list | ok | 3 | 5 | 1537.37 | 2506.35 | 2506.35 | 2.51 | 0 | 0 |
| comments | postgres | small | 200 | on | issue.comment | ok | 3 | 128 | 1738.87 | 2506.05 | 2537.03 | 64.31 | 0 | 0 |
| inbox | postgres | medium | burst | off | issue.list | ok | 3 | 51 | 1780.57 | 2502.86 | 2841.38 | 25.71 | 0 | 0 |
| issues | postgres | small | 200 | off | page.bootstrap | ok | 3 | 14 | 1433.96 | 2497.83 | 2497.83 | 7.03 | 0 | 0 |
| session | mysql | small | 50 | off | page.bootstrap | ok | 3 | 53 | 691.22 | 2495.53 | 3014.26 | 26.59 | 0 | 0 |
| projects | postgres | small | 200 | off | issue.detail | ok | 3 | 7 | 2289.56 | 2489.62 | 2489.62 | 3.55 | 0 | 0 |
| realtime | sqlite | medium | 50 | on | issue.update | ok | 3 | 35 | 211.73 | 2488.02 | 2528.6 | 17.55 | 14 | 0 |
| integrations | postgres | medium | 1 | on | admin.webhooks | ok | 3 | 1 | 2481.03 | 2481.03 | 2481.03 | 0.5 | 0 | 0 |
| projects | postgres | small | 50 | off | project.list | ok | 3 | 38 | 462.02 | 2478.76 | 2617.64 | 19.31 | 0 | 0 |
| session | sqlite | medium | 50 | off | page.bootstrap | ok | 3 | 47 | 1332.15 | 2476.43 | 2721.4 | 23.57 | 0 | 0 |
| search | postgres | small | 200 | on | sync.changes | ok | 3 | 17 | 1001.11 | 2475.91 | 2475.91 | 8.55 | 0 | 0 |
| realtime | postgres | medium | 50 | off | notifications | ok | 3 | 9 | 15.85 | 2475.74 | 2475.74 | 4.52 | 0 | 0 |
| projects | sqlite | medium | 200 | on | project.list | ok | 3 | 83 | 1678.53 | 2469.7 | 2708.17 | 41.73 | 37 | 0 |
| realtime | postgres | medium | burst | off | sync.changes | ok | 3 | 69 | 177.46 | 2466.64 | 2474.05 | 34.87 | 0 | 0 |
| projects | postgres | medium | burst | off | project.detail | ok | 3 | 69 | 707.73 | 2462.67 | 3284.69 | 35.43 | 0 | 0 |
| search | postgres | medium | 50 | on | document.detail | ok | 3 | 5 | 1007.08 | 2445.54 | 2445.54 | 2.51 | 0 | 0 |
| comments | sqlite | medium | 200 | off | notifications | ok | 3 | 24 | 1171.92 | 2440.12 | 2835.18 | 12.07 | 0 | 0 |
| mixed | sqlite | small | 200 | on | issue.delete | ok | 1 | 1 | 2435.77 | 2435.77 | 2435.77 | 0.5 | 0 | 0 |
| session | postgres | medium | burst | off | project.list | ok | 3 | 28 | 2137.25 | 2420.4 | 2420.4 | 14.11 | 0 | 0 |
| mixed | sqlite | medium | 50 | off | issue.history | ok | 3 | 3 | 2370.41 | 2420.15 | 2420.15 | 1.5 | 0 | 0 |
| session | postgres | medium | 50 | off | page.bootstrap | ok | 3 | 45 | 704.77 | 2419.7 | 2869.04 | 22.61 | 0 | 0 |
| session | postgres | medium | 50 | off | search | ok | 3 | 2 | 1931.1 | 2419.54 | 2419.54 | 1.01 | 0 | 0 |
| session | postgres | medium | 200 | on | issue.list | ok | 3 | 51 | 1902.41 | 2419.51 | 2500.71 | 25.72 | 0 | 0 |
| session | postgres | small | 50 | off | page.bootstrap | ok | 3 | 51 | 797.27 | 2419.33 | 2973.76 | 25.58 | 0 | 0 |
| mixed | postgres | medium | 50 | on | issue.delete.create | ok | 2 | 1 | 2415.05 | 2415.05 | 2415.05 | 0.5 | 0 | 0 |
| mixed | postgres | small | 50 | on | account.settings | ok | 3 | 3 | 12.74 | 2413.98 | 2413.98 | 1.51 | 0 | 0 |
| documents-api | sqlite | small | burst | on | document.detail | ok | 3 | 106 | 1552.09 | 2409.58 | 2913.36 | 53.29 | 0 | 0 |
| mixed | postgres | medium | 50 | on | issue.groups | ok | 3 | 3 | 1401.91 | 2403.89 | 2403.89 | 1.53 | 0 | 0 |
| mixed | mysql | small | 50 | off | search | ok | 3 | 6 | 1003.43 | 2401.01 | 2401.01 | 3.02 | 0 | 0 |
| projects | sqlite | small | burst | on | project.list | ok | 3 | 132 | 1106.05 | 2399.78 | 2722.26 | 66.34 | 51 | 0 |
| projects | postgres | small | 200 | off | project.detail | ok | 3 | 90 | 72.2 | 2395.96 | 2470.29 | 45.69 | 0 | 0 |
| mixed | mysql | small | 50 | off | apikey.create | ok | 1 | 1 | 2392.76 | 2392.76 | 2392.76 | 0.5 | 0 | 0 |
| projects | postgres | small | 200 | off | notifications | ok | 3 | 31 | 62.01 | 2391.34 | 2462.39 | 15.74 | 0 | 0 |
| mixed | postgres | medium | burst | on | admin.api-keys | ok | 3 | 1 | 2390.13 | 2390.13 | 2390.13 | 0.5 | 0 | 0 |
| issues | sqlite | medium | 50 | off | issue.create | ok | 3 | 5 | 997.72 | 2383.42 | 2383.42 | 2.51 | 0 | 0 |
| integrations | sqlite | small | burst | off | notifications | ok | 3 | 35 | 86.57 | 2376.66 | 2474.08 | 17.58 | 0 | 0 |
| session | postgres | medium | burst | off | document.detail | ok | 3 | 24 | 2032.02 | 2376.33 | 2409.62 | 12.33 | 0 | 0 |
| mixed | postgres | small | burst | on | notifications | ok | 3 | 47 | 249.73 | 2360.07 | 2664.81 | 23.63 | 0 | 0 |
| session | postgres | medium | burst | on | page.bootstrap | ok | 3 | 81 | 1697.67 | 2357.26 | 2828.56 | 40.87 | 75 | 0 |
| projects | sqlite | small | burst | on | issue.detail | ok | 3 | 11 | 1286.9 | 2357.1 | 2357.1 | 5.53 | 0 | 0 |
| comments | postgres | medium | 50 | off | search | ok | 3 | 3 | 2027.09 | 2354.8 | 2354.8 | 1.51 | 0 | 0 |
| projects | sqlite | small | burst | on | issue.list | ok | 3 | 78 | 1157.95 | 2354.37 | 3113.27 | 39.21 | 0 | 0 |
| session | sqlite | small | 200 | on | page.bootstrap | ok | 3 | 105 | 1777.71 | 2353.72 | 2678.1 | 52.73 | 72 | 0 |
| projects | postgres | small | 200 | off | issue.groups | ok | 3 | 48 | 54.24 | 2348.53 | 2478.32 | 24.11 | 0 | 0 |
| integrations | postgres | medium | 200 | on | issue.list | ok | 3 | 27 | 1589.78 | 2341.53 | 2409.52 | 13.61 | 0 | 0 |
| mixed | sqlite | small | 200 | on | document.create | ok | 2 | 2 | 939.71 | 2333.57 | 2333.57 | 1.01 | 0 | 0 |
| inbox | postgres | medium | 200 | off | issue.list | ok | 3 | 54 | 1350.2 | 2330.67 | 2542.8 | 27.21 | 0 | 0 |
| mixed | sqlite | small | burst | on | page.bootstrap | ok | 3 | 6 | 2326.69 | 2326.69 | 2326.69 | 3.01 | 1 | 0 |
| mixed | sqlite | small | 50 | on | page.bootstrap | ok | 2 | 1 | 2324.81 | 2324.81 | 2324.81 | 0.5 | 0 | 0 |
| mixed | postgres | medium | 200 | on | loop.settings | ok | 3 | 1 | 44.33 | 2318.46 | 2318.46 | 0.5 | 0 | 0 |
| issues | postgres | medium | 50 | on | issue.groups | ok | 3 | 9 | 1688.13 | 2316.99 | 2316.99 | 4.52 | 0 | 0 |
| realtime | postgres | small | burst | on | issue.update | ok | 3 | 145 | 1309.94 | 2316.19 | 3275.09 | 73.12 | 38 | 0 |
| mixed | sqlite | medium | 50 | off | apikey.issue.list | ok | 3 | 3 | 2031.83 | 2309.74 | 2309.74 | 1.5 | 0 | 0 |
| issues | postgres | medium | 50 | off | issue.comment | ok | 3 | 3 | 2163.23 | 2307.21 | 2307.21 | 1.53 | 1 | 0 |
| projects | sqlite | small | 200 | on | issue.list | ok | 3 | 74 | 1456.94 | 2304.38 | 3146.73 | 37.15 | 0 | 0 |
| documents-api | sqlite | small | 200 | on | issue.detail | ok | 3 | 25 | 1641.02 | 2302.82 | 3109.96 | 12.55 | 0 | 0 |
| projects | sqlite | small | 200 | on | issue.groups | ok | 3 | 59 | 1144 | 2300.02 | 2516.05 | 29.62 | 0 | 0 |
| session | sqlite | medium | 200 | on | issue.list | ok | 3 | 85 | 787.39 | 2299.6 | 2734.3 | 42.77 | 0 | 0 |
| mixed | postgres | small | burst | on | issue.delete.create | ok | 2 | 3 | 1750.12 | 2294.91 | 2294.91 | 1.51 | 1 | 0 |
| issues | postgres | small | 200 | on | search | ok | 3 | 34 | 272.92 | 2292.66 | 3932.77 | 17.1 | 0 | 0 |
| realtime | postgres | small | 200 | on | issue.comment | ok | 3 | 50 | 1722.37 | 2287.44 | 2910.43 | 25.13 | 1 | 0 |
| realtime | sqlite | medium | 50 | on | issue.comment | ok | 3 | 20 | 254.31 | 2286.96 | 2312.92 | 10.03 | 7 | 0 |
| mixed | sqlite | medium | 50 | off | issue.create | ok | 1 | 2 | 2040.68 | 2284.16 | 2284.16 | 1 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 50 | off | issue.detail | ok | 3 | 7 | 808.58 | 2283.83 | 2283.83 | 3.52 | 3 | 0 |
| realtime | postgres | medium | burst | on | issue.update | ok | 3 | 200 | 157.19 | 2283.64 | 2933.81 | 101.03 | 174 | 0 |
| session | postgres | medium | burst | on | notifications | ok | 3 | 36 | 1699.37 | 2278.76 | 2698.05 | 18.53 | 0 | 0 |
| projects | postgres | medium | burst | off | notifications | ok | 3 | 23 | 853.18 | 2272.81 | 2383.58 | 11.81 | 0 | 0 |
| mixed | postgres | small | 50 | off | document.update | ok | 3 | 1 | 2271.46 | 2271.46 | 2271.46 | 0.5 | 1 | 0 |
| api-sdk-mcp | sqlite | medium | 50 | off | issue.list | ok | 3 | 11 | 1556.45 | 2269.73 | 3016.35 | 5.54 | 0 | 0 |
| projects | postgres | medium | 200 | off | notifications | ok | 3 | 18 | 1340.26 | 2261.52 | 2685.59 | 9.09 | 0 | 0 |
| realtime | postgres | medium | burst | off | issue.detail | ok | 3 | 404 | 89.32 | 2255.93 | 2333.89 | 204.16 | 392 | 0 |
| comments | postgres | small | 200 | on | search | ok | 3 | 24 | 122.14 | 2255.2 | 2255.2 | 12.06 | 0 | 0 |
| documents-api | sqlite | small | 50 | off | document.update | ok | 3 | 19 | 2085.78 | 2254.71 | 2254.71 | 9.52 | 16 | 0 |
| mixed | sqlite | medium | burst | on | loop.list | ok | 3 | 5 | 464.14 | 2251.13 | 2251.13 | 2.51 | 0 | 0 |
| comments | sqlite | medium | 50 | off | issue.comment | ok | 3 | 34 | 653.89 | 2247.83 | 2433.4 | 17.04 | 10 | 0 |
| realtime | postgres | small | 50 | off | issue.comment | ok | 3 | 13 | 586.34 | 2243.5 | 2243.5 | 6.59 | 0 | 0 |
| issues | sqlite | small | burst | on | issue.delete | ok | 3 | 2 | 1998.55 | 2234.98 | 2234.98 | 1.01 | 0 | 0 |
| session | sqlite | medium | burst | off | notifications | ok | 3 | 37 | 481.7 | 2234.59 | 2641.63 | 18.61 | 0 | 0 |
| issues | sqlite | small | 200 | on | issue.update | ok | 3 | 51 | 1243.6 | 2232.69 | 2420.72 | 25.64 | 0 | 0 |
| mixed | sqlite | small | burst | on | issue.delete.create | ok | 2 | 1 | 158.7 | 2230.58 | 2230.58 | 0.5 | 0 | 0 |
| integrations | mysql | medium | 1 | on | admin.webhooks | ok | 2 | 1 | 2227.67 | 2227.67 | 2227.67 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | small | 200 | off | apikey.issue.list | ok | 3 | 98 | 275.76 | 2220.4 | 2422.06 | 49.22 | 0 | 0 |
| issues | sqlite | small | burst | on | issue.delete.create | ok | 3 | 9 | 1974.38 | 2218.87 | 2218.87 | 4.52 | 0 | 0 |
| mixed | sqlite | medium | 10 | off | notifications | ok | 2 | 1 | 2217.12 | 2217.12 | 2217.12 | 0.5 | 0 | 0 |
| mixed | postgres | small | 200 | off | issue.delete | ok | 2 | 1 | 2214.9 | 2214.9 | 2214.9 | 0.51 | 0 | 0 |
| mixed | sqlite | small | 200 | on | apikey.create | ok | 2 | 1 | 2213.99 | 2213.99 | 2213.99 | 0.5 | 0 | 0 |
| realtime | sqlite | medium | burst | off | issue.comment | ok | 3 | 49 | 1470.87 | 2212.18 | 2286.59 | 24.93 | 18 | 0 |
| inbox | postgres | medium | burst | off | issue.detail | ok | 3 | 45 | 980.99 | 2207.08 | 2290.08 | 22.9 | 26 | 0 |
| documents-api | sqlite | small | 50 | off | document.create | ok | 3 | 7 | 1122.09 | 2205.89 | 2205.89 | 3.51 | 0 | 0 |
| documents-api | sqlite | small | 50 | off | document.delete | ok | 3 | 2 | 661.81 | 2203.68 | 2203.68 | 1 | 0 | 0 |
| documents-api | sqlite | small | 50 | off | document.detail | ok | 3 | 42 | 1089.09 | 2199.86 | 2212.68 | 21.05 | 0 | 0 |
| mixed | sqlite | medium | 50 | off | loop.list | ok | 2 | 1 | 2195.52 | 2195.52 | 2195.52 | 0.5 | 0 | 0 |
| mixed | sqlite | small | burst | on | apikey.create | ok | 3 | 1 | 2190.1 | 2190.1 | 2190.1 | 0.5 | 1 | 0 |
| api-sdk-mcp | postgres | medium | 200 | off | notifications | ok | 3 | 26 | 565.79 | 2188.23 | 2887 | 13.1 | 0 | 0 |
| session | postgres | medium | 200 | on | document.detail | ok | 3 | 30 | 1550.37 | 2188.13 | 2408.3 | 15.43 | 4 | 0 |
| inbox | postgres | medium | burst | on | sync.changes | ok | 3 | 90 | 1246.6 | 2179.91 | 2224.81 | 45.48 | 0 | 0 |
| integrations | postgres | medium | burst | on | project.list | ok | 3 | 33 | 1319.55 | 2179.18 | 2351.16 | 16.64 | 0 | 0 |
| session | sqlite | small | 200 | off | document.detail | ok | 3 | 35 | 943.94 | 2178.69 | 2181.29 | 17.57 | 0 | 0 |
| integrations | mysql | medium | 1 | off | admin.webhooks | ok | 3 | 1 | 2177.9 | 2177.9 | 2177.9 | 0.5 | 0 | 0 |
| mixed | postgres | medium | 50 | on | issue.list | ok | 3 | 27 | 1387.83 | 2177.16 | 2195.46 | 13.54 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 200 | on | issue.detail | ok | 3 | 29 | 482.91 | 2177.13 | 2371.29 | 14.6 | 11 | 0 |
| session | postgres | small | burst | on | search | ok | 3 | 16 | 520.18 | 2174.33 | 2174.33 | 8.05 | 0 | 0 |
| mixed | sqlite | medium | 10 | off | issue.groups | ok | 2 | 1 | 88.24 | 2173.03 | 2173.03 | 0.5 | 0 | 0 |
| comments | sqlite | small | burst | on | issue.comment | ok | 3 | 142 | 1735.38 | 2169.79 | 2218.88 | 71.35 | 0 | 0 |
| api-sdk-mcp | postgres | small | 200 | off | issue.list | ok | 3 | 82 | 178.15 | 2168.82 | 2442.88 | 41.36 | 0 | 0 |
| issues | sqlite | small | 200 | off | sync.changes | ok | 3 | 25 | 1615.46 | 2158.94 | 2158.94 | 12.59 | 0 | 0 |
| realtime | sqlite | medium | burst | on | issue.comment | ok | 3 | 111 | 489.18 | 2151.88 | 2289.66 | 55.83 | 60 | 0 |
| mixed | sqlite | medium | 50 | on | document.detail | ok | 2 | 2 | 152.57 | 2151.51 | 2151.51 | 1 | 0 | 0 |
| integrations | sqlite | small | 50 | on | issue.list | ok | 3 | 15 | 143.52 | 2144.72 | 2144.72 | 7.52 | 0 | 0 |
| issues | postgres | small | burst | on | search | ok | 3 | 55 | 465.96 | 2144.11 | 4095.51 | 27.66 | 0 | 0 |
| mixed | sqlite | medium | 50 | off | issue.groups | ok | 2 | 1 | 1977.04 | 2137.91 | 2137.91 | 0.5 | 0 | 0 |
| integrations | sqlite | small | 50 | off | admin.webhooks | ok | 3 | 32 | 1394.58 | 2134.34 | 2203.83 | 16.03 | 0 | 0 |
| session | sqlite | small | 200 | off | project.list | ok | 3 | 39 | 1024.89 | 2133.96 | 2146.33 | 19.59 | 0 | 0 |
| integrations | sqlite | small | 50 | off | project.list | ok | 3 | 14 | 1654.11 | 2132.36 | 2132.36 | 7.03 | 0 | 0 |
| issues | sqlite | small | 200 | on | issue.comment | ok | 3 | 15 | 1723.6 | 2129.03 | 2129.03 | 7.53 | 0 | 0 |
| comments | sqlite | small | burst | on | issue.update | ok | 3 | 66 | 1548.87 | 2127.47 | 2259.63 | 33.18 | 0 | 0 |
| issues | sqlite | small | 200 | on | issue.delete | ok | 3 | 3 | 1825.99 | 2123.45 | 2123.45 | 1.51 | 0 | 0 |
| inbox | sqlite | medium | 200 | on | sync.changes | ok | 3 | 140 | 0.78 | 2123.09 | 2607.84 | 70.45 | 0 | 0 |
| comments | postgres | medium | burst | on | sync.changes | ok | 3 | 55 | 1060.67 | 2122.83 | 2268.61 | 27.8 | 0 | 0 |
| session | postgres | medium | 200 | on | sync.changes | ok | 3 | 62 | 1615.97 | 2122.12 | 2263.53 | 31.89 | 0 | 0 |
| issues | sqlite | small | 200 | off | issue.delete | ok | 3 | 1 | 2121.91 | 2121.91 | 2121.91 | 0.5 | 0 | 0 |
| mixed | sqlite | small | burst | on | issue.history | ok | 3 | 31 | 1043.36 | 2117.53 | 2232.33 | 15.6 | 0 | 0 |
| integrations | sqlite | small | 50 | off | workflow.run | ok | 3 | 4 | 1293.17 | 2115.38 | 2115.38 | 2 | 0 | 0 |
| realtime | postgres | small | 200 | off | sync.changes | ok | 3 | 39 | 72.08 | 2106.07 | 2125.12 | 19.84 | 2 | 0 |
| mixed | postgres | small | 10 | on | project.update | ok | 1 | 1 | 2104.36 | 2104.36 | 2104.36 | 0.5 | 0 | 0 |
| integrations | sqlite | small | 50 | off | workflow.runs | ok | 3 | 27 | 1693.82 | 2103.65 | 2107.5 | 13.52 | 0 | 0 |
| realtime | postgres | medium | burst | off | notifications | ok | 3 | 75 | 71.31 | 2101.65 | 2350.38 | 37.9 | 0 | 0 |
| realtime | sqlite | medium | burst | off | issue.update | ok | 3 | 91 | 768.31 | 2097.78 | 2312.7 | 46.08 | 39 | 0 |
| projects | postgres | small | 50 | on | search | ok | 3 | 9 | 195.74 | 2093.29 | 2093.29 | 4.52 | 0 | 0 |
| issues | sqlite | small | 200 | on | issue.delete.create | ok | 3 | 9 | 1255.04 | 2089.43 | 2089.43 | 4.52 | 0 | 0 |
| issues | postgres | medium | 50 | off | issue.groups | ok | 3 | 9 | 1613.28 | 2087.19 | 2087.19 | 4.58 | 0 | 0 |
| mixed | sqlite | medium | 10 | off | apikey.issue.list | ok | 2 | 1 | 2081.64 | 2081.64 | 2081.64 | 0.5 | 0 | 0 |
| mixed | postgres | small | burst | off | apikey.issue.list | ok | 3 | 16 | 527.19 | 2077.94 | 2077.94 | 8.1 | 0 | 0 |
| realtime | postgres | medium | 50 | on | issue.update | ok | 3 | 35 | 225.93 | 2068.82 | 2070.12 | 17.57 | 15 | 0 |
| issues | sqlite | small | 200 | on | issue.create | ok | 3 | 8 | 1589.68 | 2060.69 | 2060.69 | 4.01 | 0 | 0 |
| issues | sqlite | medium | 50 | on | issue.create | ok | 3 | 3 | 256.67 | 2047.67 | 2047.67 | 1.5 | 0 | 0 |
| inbox | postgres | medium | 200 | on | notifications | ok | 3 | 186 | 657.38 | 2047.5 | 2149.61 | 93.66 | 0 | 0 |
| mixed | postgres | medium | 200 | on | admin.api-keys | ok | 1 | 3 | 1773.1 | 2045.25 | 2045.25 | 1.51 | 0 | 0 |
| api-sdk-mcp | postgres | small | 50 | on | search | ok | 3 | 35 | 40.98 | 2037.94 | 3157.28 | 17.56 | 0 | 0 |
| mixed | sqlite | medium | 50 | off | account.settings | ok | 2 | 1 | 2035.63 | 2035.63 | 2035.63 | 0.5 | 0 | 0 |
| mixed | sqlite | small | burst | on | issue.list | ok | 3 | 107 | 570.74 | 2023.34 | 2170.89 | 53.85 | 0 | 0 |
| inbox | postgres | medium | 200 | on | issue.detail | ok | 3 | 33 | 465.98 | 2022.05 | 2427.18 | 17.13 | 19 | 0 |
| session | mysql | medium | 1 | off | search | ok | 1 | 1 | 2020.41 | 2020.41 | 2020.41 | 0.51 | 0 | 0 |
| mixed | sqlite | small | burst | on | issue.detail | ok | 3 | 111 | 934.98 | 2020.41 | 2212.44 | 55.86 | 0 | 0 |
| projects | sqlite | small | 200 | on | issue.detail | ok | 3 | 7 | 1192.18 | 2015.82 | 2015.82 | 3.51 | 0 | 0 |
| comments | sqlite | medium | 50 | on | issue.update | ok | 3 | 18 | 97.67 | 2008.15 | 2010.07 | 9.02 | 8 | 0 |
| session | postgres | medium | 200 | on | project.list | ok | 3 | 28 | 857.97 | 2002.51 | 2216.04 | 14.4 | 1 | 0 |
| realtime | sqlite | small | 200 | on | issue.comment | ok | 3 | 53 | 1174.34 | 1999.12 | 2444.01 | 26.6 | 8 | 0 |
| search | postgres | small | 200 | on | document.detail | ok | 3 | 29 | 795.62 | 1996.59 | 2315.05 | 14.57 | 0 | 0 |
| documents-api | sqlite | medium | 50 | on | sync.changes | ok | 3 | 8 | 1084.49 | 1995.03 | 1995.03 | 4.01 | 0 | 0 |
| search | sqlite | small | 10 | off | search | ok | 3 | 8 | 1580.25 | 1993.46 | 1993.46 | 4.01 | 0 | 0 |
| documents-api | postgres | small | 10 | off | document.update | ok | 3 | 6 | 65.22 | 1992.88 | 1992.88 | 3.01 | 6 | 0 |
| session | postgres | medium | 50 | on | search | ok | 3 | 5 | 1738.51 | 1980.2 | 1980.2 | 2.51 | 0 | 0 |
| mixed | sqlite | medium | 50 | off | project.list | ok | 2 | 1 | 1965.28 | 1965.28 | 1965.28 | 0.5 | 0 | 0 |
| mixed | mysql | small | 50 | off | view.create | ok | 1 | 1 | 1961.27 | 1961.27 | 1961.27 | 0.5 | 0 | 0 |
| realtime | sqlite | small | burst | on | issue.comment | ok | 3 | 112 | 368.54 | 1960.03 | 2156.87 | 56.29 | 56 | 0 |
| session | sqlite | medium | 10 | off | page.bootstrap | ok | 3 | 8 | 473.26 | 1956.74 | 1956.74 | 4.03 | 0 | 0 |
| mixed | postgres | small | burst | off | loop.list | ok | 3 | 6 | 357.93 | 1954.79 | 1954.79 | 3.02 | 0 | 0 |
| projects | postgres | small | 50 | off | search | ok | 3 | 5 | 852.28 | 1951.78 | 1951.78 | 2.51 | 0 | 0 |
| mixed | sqlite | small | burst | off | notifications | ok | 3 | 15 | 279.98 | 1950.45 | 1950.45 | 7.54 | 0 | 0 |
| session | postgres | small | burst | on | page.bootstrap | ok | 3 | 285 | 804.11 | 1940.77 | 2231.11 | 143.47 | 186 | 0 |
| api-sdk-mcp | sqlite | medium | burst | on | project.list | ok | 3 | 44 | 1005.63 | 1937.44 | 3718.08 | 22.13 | 0 | 0 |
| documents-api | sqlite | medium | 50 | on | document.detail | ok | 3 | 39 | 293.01 | 1936.89 | 2217.6 | 19.54 | 0 | 0 |
| issues | postgres | medium | 50 | on | issue.delete | ok | 1 | 1 | 1933.42 | 1933.42 | 1933.42 | 0.5 | 0 | 0 |
| inbox | postgres | medium | burst | off | sync.changes | ok | 3 | 85 | 1106.38 | 1932.83 | 2023.28 | 42.85 | 0 | 0 |
| mixed | postgres | small | burst | on | admin.webhooks | ok | 3 | 7 | 1466.26 | 1932.03 | 1932.03 | 3.52 | 0 | 0 |
| issues | sqlite | medium | 50 | on | issue.delete | ok | 2 | 1 | 1316.02 | 1930.06 | 1930.06 | 0.5 | 0 | 0 |
| mixed | postgres | small | 50 | on | loop.settings.update | ok | 1 | 1 | 1922.2 | 1922.2 | 1922.2 | 0.5 | 0 | 0 |
| issues | mysql | small | 50 | off | issue.comment | ok | 3 | 10 | 352.7 | 1910.87 | 1910.87 | 5.02 | 0 | 0 |
| realtime | postgres | small | burst | on | document.update | ok | 3 | 55 | 85.23 | 1910.17 | 6023.95 | 27.74 | 53 | 0 |
| projects | postgres | medium | 10 | on | project.update | ok | 3 | 2 | 504.92 | 1908.6 | 1908.6 | 1 | 0 | 0 |
| mixed | postgres | medium | 50 | on | document.create | ok | 1 | 1 | 1907.72 | 1907.72 | 1907.72 | 0.51 | 0 | 0 |
| issues | postgres | small | 50 | off | issue.create | ok | 3 | 1 | 1900.18 | 1900.18 | 1900.18 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | 50 | off | issue.comment | ok | 2 | 1 | 1900.02 | 1900.02 | 1900.02 | 0.5 | 0 | 0 |
| realtime | postgres | small | 200 | off | notifications | ok | 3 | 48 | 17.71 | 1899.13 | 2030.11 | 24.13 | 0 | 0 |
| inbox | sqlite | medium | 50 | on | search | ok | 3 | 11 | 1468.01 | 1897.93 | 1897.93 | 5.52 | 0 | 0 |
| session | postgres | medium | 200 | on | page.bootstrap | ok | 3 | 104 | 1162.29 | 1890.63 | 2154.65 | 53.5 | 97 | 0 |
| mixed | postgres | small | burst | on | page.bootstrap | ok | 3 | 4 | 456.69 | 1883.79 | 1883.79 | 2.01 | 0 | 0 |
| projects | postgres | medium | 10 | off | issue.groups | ok | 3 | 5 | 230.21 | 1873.11 | 1873.11 | 2.52 | 0 | 0 |
| mixed | postgres | small | 50 | on | document.update | ok | 2 | 2 | 62.05 | 1864.2 | 1864.2 | 1 | 2 | 0 |
| issues | postgres | small | 50 | on | search | ok | 3 | 11 | 91.94 | 1859.93 | 1859.93 | 5.53 | 0 | 0 |
| mixed | postgres | small | 50 | on | document.delete | ok | 1 | 1 | 1858.57 | 1858.57 | 1858.57 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | 50 | off | project.detail | ok | 2 | 2 | 1680.08 | 1858.56 | 1858.56 | 1 | 0 | 0 |
| search | postgres | medium | 50 | off | notifications | ok | 3 | 3 | 114.55 | 1853.64 | 1853.64 | 1.51 | 0 | 0 |
| session | postgres | medium | burst | off | issue.list | ok | 3 | 53 | 1208.22 | 1851.79 | 1917.63 | 26.71 | 0 | 0 |
| projects | sqlite | medium | 50 | off | issue.groups | ok | 3 | 16 | 668.72 | 1848.97 | 1848.97 | 8.02 | 0 | 0 |
| search | sqlite | small | 10 | off | document.detail | ok | 3 | 1 | 1505.96 | 1848.04 | 1848.04 | 0.5 | 0 | 0 |
| projects | postgres | small | burst | on | search | ok | 3 | 38 | 528.29 | 1845.86 | 2698.2 | 19.13 | 0 | 0 |
| inbox | postgres | small | burst | off | issue.detail | ok | 3 | 100 | 296.72 | 1839.75 | 2524.6 | 50.33 | 0 | 0 |
| integrations | mysql | medium | 1 | on | workflow.run | ok | 1 | 1 | 1837.88 | 1837.88 | 1837.88 | 0.5 | 0 | 0 |
| documents-api | postgres | small | 200 | off | sync.changes | ok | 3 | 23 | 160.96 | 1833.8 | 1970.35 | 11.55 | 0 | 0 |
| search | mysql | medium | 1 | off | search | ok | 3 | 1 | 1830.47 | 1830.47 | 1830.47 | 0.5 | 0 | 0 |
| realtime | postgres | small | 200 | on | sync.changes | ok | 3 | 49 | 62.07 | 1830.28 | 1862.59 | 24.63 | 1 | 0 |
| issues | sqlite | medium | 50 | on | issue.list | ok | 3 | 28 | 521.3 | 1822.55 | 2148.42 | 14.04 | 0 | 0 |
| api-sdk-mcp | postgres | small | burst | off | issue.list | ok | 3 | 76 | 346.54 | 1802.81 | 1990.82 | 38.29 | 0 | 0 |
| session | postgres | medium | 200 | on | notifications | ok | 3 | 42 | 1129.89 | 1799.19 | 1967.17 | 21.61 | 0 | 0 |
| comments | sqlite | medium | 50 | off | search | ok | 3 | 6 | 1362.23 | 1792.81 | 1792.81 | 3.02 | 0 | 0 |
| mixed | postgres | medium | 50 | off | issue.create | ok | 2 | 1 | 1791.8 | 1791.8 | 1791.8 | 0.5 | 0 | 0 |
| realtime | sqlite | medium | burst | off | sync.changes | ok | 3 | 51 | 1250.7 | 1791.38 | 1979.18 | 25.83 | 0 | 0 |
| integrations | postgres | medium | burst | on | notifications | ok | 3 | 32 | 760.86 | 1790.68 | 1840.49 | 16.14 | 0 | 0 |
| mixed | postgres | small | burst | off | issue.list | ok | 3 | 95 | 576.31 | 1787.53 | 2126.1 | 47.8 | 0 | 0 |
| mixed | sqlite | small | 50 | on | view.delete | ok | 2 | 1 | 1785.17 | 1785.17 | 1785.17 | 0.5 | 0 | 0 |
| issues | mysql | small | 50 | off | issue.delete.create | ok | 3 | 4 | 654.82 | 1784.68 | 1784.68 | 2.01 | 0 | 0 |
| issues | sqlite | medium | 50 | off | issue.groups | ok | 3 | 13 | 349.15 | 1782.86 | 1782.86 | 6.52 | 0 | 0 |
| issues | mysql | small | 50 | off | issue.update | ok | 3 | 21 | 226.28 | 1777.69 | 1907.79 | 10.58 | 0 | 0 |
| session | postgres | medium | 200 | off | issue.list | ok | 3 | 51 | 1332.47 | 1775.99 | 1853.66 | 25.68 | 0 | 0 |
| inbox | sqlite | medium | 50 | off | issue.list | ok | 3 | 19 | 110.45 | 1773.2 | 1773.2 | 9.53 | 0 | 0 |
| mixed | sqlite | small | 50 | on | workflow.runs | ok | 3 | 1 | 1647.17 | 1773.1 | 1773.1 | 0.5 | 0 | 0 |
| mixed | postgres | small | 50 | off | issue.update | ok | 3 | 10 | 461.01 | 1768.54 | 1768.54 | 5.02 | 0 | 0 |
| projects | sqlite | medium | burst | on | project.detail | ok | 3 | 87 | 597.05 | 1768.48 | 1973.44 | 43.89 | 0 | 0 |
| documents-api | postgres | medium | 50 | on | document.update | ok | 3 | 18 | 676.3 | 1766.87 | 4282.76 | 9.03 | 17 | 0 |
| inbox | postgres | medium | burst | on | issue.detail | ok | 3 | 39 | 533.67 | 1764.2 | 1917.46 | 19.7 | 19 | 0 |
| realtime | sqlite | medium | 200 | off | sync.changes | ok | 3 | 46 | 1190.86 | 1762.59 | 1816.81 | 23.15 | 0 | 0 |
| mixed | postgres | small | 50 | off | label.create | ok | 2 | 1 | 356.46 | 1757.62 | 1757.62 | 0.5 | 0 | 0 |
| issues | postgres | medium | 50 | on | issue.list | ok | 3 | 28 | 1116.77 | 1754.54 | 1819.98 | 14.08 | 0 | 0 |
| issues | postgres | medium | 10 | off | issue.delete.create | ok | 1 | 2 | 150.32 | 1752.15 | 1752.15 | 1.01 | 0 | 0 |
| issues | mysql | medium | 1 | off | search | ok | 2 | 1 | 1750.71 | 1750.71 | 1750.71 | 0.5 | 0 | 0 |
| realtime | postgres | medium | 10 | off | sync.changes | ok | 3 | 3 | 42.94 | 1750.63 | 1750.63 | 1.51 | 0 | 0 |
| inbox | postgres | medium | burst | on | notifications | ok | 3 | 189 | 681.48 | 1747.8 | 1998.67 | 95.77 | 0 | 0 |
| projects | sqlite | small | burst | on | issue.groups | ok | 3 | 65 | 406.96 | 1746.49 | 2620.28 | 32.67 | 0 | 0 |
| api-sdk-mcp | postgres | small | burst | on | search | ok | 3 | 91 | 831.68 | 1744.2 | 3521.91 | 46.08 | 0 | 0 |
| issues | sqlite | medium | 50 | on | issue.detail | ok | 3 | 24 | 172.19 | 1740.88 | 1994.24 | 12.05 | 15 | 0 |
| realtime | postgres | small | 50 | off | issue.update | ok | 3 | 27 | 528.67 | 1739.2 | 2344.2 | 13.68 | 0 | 0 |
| inbox | postgres | small | 50 | off | search | ok | 3 | 9 | 832.1 | 1731.72 | 1731.72 | 4.52 | 0 | 0 |
| projects | sqlite | medium | 50 | on | issue.detail | ok | 3 | 3 | 3.97 | 1730 | 1730 | 1.5 | 3 | 0 |
| mixed | postgres | small | burst | off | issue.detail | ok | 3 | 133 | 432.89 | 1726.07 | 2060.35 | 66.92 | 0 | 0 |
| comments | postgres | medium | 50 | off | issue.update | ok | 3 | 14 | 155.34 | 1724.85 | 1724.85 | 7.03 | 5 | 0 |
| mixed | postgres | small | 50 | on | admin.oauth-apps | ok | 3 | 1 | 13 | 1721.2 | 1721.2 | 0.51 | 0 | 0 |
| projects | sqlite | small | burst | off | issue.list | ok | 3 | 64 | 744.1 | 1714.43 | 1921.86 | 32.14 | 0 | 0 |
| integrations | mysql | small | 10 | off | search | ok | 3 | 3 | 702.87 | 1711.34 | 1711.34 | 1.5 | 0 | 0 |
| mixed | sqlite | small | burst | on | search | ok | 3 | 31 | 844.19 | 1708.67 | 2202.72 | 15.6 | 0 | 0 |
| issues | postgres | small | burst | off | sync.changes | ok | 3 | 37 | 350.84 | 1702.88 | 1881.73 | 18.6 | 0 | 0 |
| api-sdk-mcp | postgres | small | 200 | on | search | ok | 3 | 70 | 457.88 | 1694.63 | 2929.61 | 35.16 | 0 | 0 |
| mixed | postgres | medium | 50 | on | issue.comment | ok | 3 | 3 | 481.04 | 1694.01 | 1694.01 | 1.53 | 1 | 0 |
| realtime | postgres | small | 50 | on | issue.comment | ok | 3 | 17 | 771.56 | 1692.56 | 1692.56 | 8.52 | 0 | 0 |
| mixed | postgres | small | 50 | off | issue.detail | ok | 3 | 35 | 55.37 | 1690.62 | 1732.11 | 17.55 | 0 | 0 |
| comments | postgres | small | 50 | on | search | ok | 3 | 7 | 109.1 | 1689.21 | 1689.21 | 3.51 | 0 | 0 |
| issues | postgres | medium | 50 | off | issue.list | ok | 3 | 24 | 549.71 | 1683.79 | 1716.87 | 12.06 | 0 | 0 |
| documents-api | sqlite | small | 50 | on | search | ok | 3 | 13 | 889.79 | 1680.44 | 1680.44 | 6.53 | 0 | 0 |
| mixed | postgres | small | 200 | off | apikey.issue.list | ok | 3 | 21 | 193.06 | 1679.84 | 2571.99 | 10.65 | 0 | 0 |
| issues | postgres | small | 50 | off | issue.comment | ok | 3 | 6 | 822.85 | 1675.99 | 1675.99 | 3.01 | 0 | 0 |
| search | sqlite | medium | 10 | off | issue.list | ok | 2 | 1 | 1322.49 | 1661.2 | 1661.2 | 0.5 | 0 | 0 |
| integrations | sqlite | small | 200 | off | issue.detail | ok | 3 | 6 | 774.21 | 1659.24 | 1659.24 | 3.01 | 0 | 0 |
| projects | sqlite | medium | burst | on | notifications | ok | 3 | 28 | 373.03 | 1656.83 | 2369.51 | 14.13 | 0 | 0 |
| mixed | mysql | small | 50 | off | project.update | ok | 3 | 2 | 1040.83 | 1651.88 | 1651.88 | 1.01 | 0 | 0 |
| projects | sqlite | small | 200 | off | issue.detail | ok | 2 | 4 | 147.28 | 1649.55 | 1649.55 | 2.01 | 0 | 0 |
| search | postgres | small | 200 | on | notifications | ok | 3 | 16 | 453.97 | 1647.01 | 1647.01 | 8.05 | 0 | 0 |
| mixed | postgres | small | 200 | off | issue.history | ok | 3 | 23 | 117.24 | 1643.24 | 1651.09 | 11.56 | 0 | 0 |
| mixed | postgres | small | burst | off | project.detail | ok | 3 | 11 | 419.48 | 1641.57 | 1641.57 | 5.53 | 0 | 0 |
| projects | sqlite | small | burst | off | issue.groups | ok | 3 | 63 | 143.57 | 1620.83 | 2094.79 | 31.67 | 0 | 0 |
| projects | postgres | small | 200 | on | project.list | ok | 3 | 134 | 333.5 | 1618.66 | 1819.18 | 67.72 | 1 | 0 |
| documents-api | postgres | small | 200 | off | issue.list | ok | 3 | 26 | 115.94 | 1616.59 | 1783.6 | 13.06 | 0 | 0 |
| realtime | postgres | medium | 50 | on | issue.comment | ok | 3 | 20 | 756.84 | 1615.48 | 2106.36 | 10.04 | 8 | 0 |
| search | postgres | small | 200 | on | issue.list | ok | 3 | 41 | 673.93 | 1614.29 | 2271.85 | 20.63 | 0 | 0 |
| inbox | postgres | medium | burst | off | notifications | ok | 3 | 264 | 451.4 | 1611.1 | 1904.39 | 134.36 | 0 | 0 |
| mixed | sqlite | small | burst | on | team.settings | ok | 3 | 5 | 1211.45 | 1610.04 | 1610.04 | 2.51 | 0 | 0 |
| integrations | sqlite | small | burst | off | issue.detail | ok | 3 | 5 | 46.29 | 1607.97 | 1607.97 | 2.51 | 0 | 0 |
| session | sqlite | small | 50 | on | page.bootstrap | ok | 3 | 43 | 556.21 | 1606.51 | 1721.74 | 21.52 | 14 | 0 |
| mixed | postgres | small | 200 | on | sync.changes | ok | 3 | 30 | 461.76 | 1605.37 | 1621.37 | 15.25 | 0 | 0 |
| api-sdk-mcp | postgres | small | burst | off | apikey.issue.list | ok | 3 | 105 | 291.08 | 1603.56 | 2768.8 | 53.22 | 0 | 0 |
| mixed | postgres | small | 200 | off | sync.changes | ok | 3 | 23 | 295.24 | 1597.9 | 2730.42 | 11.56 | 3 | 0 |
| documents-api | postgres | small | 10 | off | document.detail | ok | 3 | 7 | 26.96 | 1597.42 | 1597.42 | 3.51 | 0 | 0 |
| mixed | postgres | small | 200 | off | apikey.create | ok | 2 | 1 | 1593.31 | 1593.31 | 1593.31 | 0.5 | 0 | 0 |
| integrations | postgres | small | 50 | off | notifications | ok | 3 | 11 | 9.79 | 1592.72 | 1592.72 | 5.51 | 0 | 0 |
| mixed | postgres | small | 200 | off | issue.list | ok | 3 | 91 | 148.53 | 1591.6 | 2750.5 | 45.75 | 0 | 0 |
| issues | sqlite | small | 200 | off | search | ok | 3 | 15 | 1098.48 | 1590.49 | 1590.49 | 7.57 | 0 | 0 |
| projects | postgres | small | 50 | off | project.detail | ok | 3 | 41 | 12.98 | 1589.83 | 1608.04 | 20.56 | 0 | 0 |
| comments | postgres | medium | 50 | on | search | ok | 3 | 3 | 1495.1 | 1589.8 | 1589.8 | 1.51 | 0 | 0 |
| mixed | mysql | small | 50 | off | issue.update | ok | 3 | 11 | 180.24 | 1584.06 | 1584.06 | 5.54 | 0 | 0 |
| session | sqlite | medium | burst | on | page.bootstrap | ok | 3 | 144 | 763.32 | 1583.92 | 1882.47 | 72.44 | 137 | 0 |
| comments | mysql | small | 50 | off | issue.update | ok | 2 | 6 | 1040.62 | 1579.58 | 1579.58 | 3.03 | 0 | 0 |
| projects | postgres | small | 50 | off | issue.list | ok | 3 | 22 | 26.04 | 1576.22 | 1576.22 | 11.18 | 0 | 0 |
| comments | postgres | medium | burst | off | sync.changes | ok | 3 | 56 | 620.38 | 1575.1 | 1816.42 | 28.32 | 0 | 0 |
| mixed | sqlite | small | 50 | on | view.create | ok | 3 | 1 | 870.22 | 1569 | 1569 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 200 | on | search | ok | 3 | 24 | 800.52 | 1567.67 | 1790.52 | 12.06 | 0 | 0 |
| realtime | sqlite | medium | 200 | on | issue.comment | ok | 3 | 92 | 537.56 | 1565.2 | 1866.27 | 46.28 | 43 | 0 |
| projects | postgres | small | 50 | off | issue.groups | ok | 3 | 14 | 20.82 | 1563.88 | 1563.88 | 7.12 | 0 | 0 |
| projects | postgres | medium | burst | off | issue.detail | ok | 3 | 4 | 1231.5 | 1562.68 | 1562.68 | 2.05 | 4 | 0 |
| mixed | postgres | medium | 10 | off | sync.changes | ok | 3 | 2 | 32.49 | 1559.63 | 1559.63 | 1 | 0 | 0 |
| mixed | mysql | small | 50 | off | apikey.issue.list | ok | 3 | 5 | 39.93 | 1559.52 | 1559.52 | 2.51 | 0 | 0 |
| mixed | postgres | small | 50 | off | issue.list | ok | 3 | 31 | 55.34 | 1558.33 | 1717.47 | 15.55 | 0 | 0 |
| documents-api | sqlite | small | 50 | on | issue.list | ok | 3 | 11 | 832.77 | 1555.02 | 1555.02 | 5.52 | 0 | 0 |
| documents-api | postgres | small | 50 | on | search | ok | 3 | 20 | 69.46 | 1549.98 | 1624.49 | 10.07 | 0 | 0 |
| mixed | postgres | small | 50 | off | issue.comment | ok | 3 | 3 | 391.31 | 1548.19 | 1548.19 | 1.5 | 0 | 0 |
| session | sqlite | medium | 200 | on | sync.changes | ok | 3 | 90 | 653.22 | 1547.51 | 2035.77 | 45.28 | 0 | 0 |
| mixed | mysql | small | 50 | off | document.detail | ok | 3 | 2 | 1545.79 | 1545.79 | 1545.79 | 1.01 | 0 | 0 |
| session | postgres | small | 200 | on | search | ok | 3 | 13 | 313.59 | 1540.64 | 1540.64 | 6.53 | 0 | 0 |
| documents-api | postgres | medium | 50 | on | sync.changes | ok | 3 | 11 | 193.66 | 1538.26 | 1538.26 | 5.52 | 0 | 0 |
| mixed | postgres | small | 50 | off | issue.history | ok | 3 | 8 | 48.79 | 1537.14 | 1537.14 | 4.01 | 0 | 0 |
| realtime | postgres | medium | 200 | on | sync.changes | ok | 3 | 53 | 568.57 | 1535.8 | 2120.59 | 26.7 | 3 | 0 |
| inbox | sqlite | medium | 50 | on | issue.detail | ok | 3 | 18 | 96.63 | 1531.24 | 1587.54 | 9.03 | 11 | 0 |
| integrations | sqlite | small | 200 | off | notifications | ok | 3 | 28 | 431.49 | 1530.63 | 1539.04 | 14.05 | 0 | 0 |
| comments | mysql | small | 50 | off | issue.comment | ok | 2 | 15 | 772.85 | 1530.09 | 1577.42 | 7.58 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 50 | off | document.detail | ok | 3 | 21 | 497.91 | 1527.31 | 1527.31 | 10.54 | 0 | 0 |
| mixed | sqlite | small | 50 | on | project.update | ok | 2 | 1 | 1524.84 | 1524.84 | 1524.84 | 0.5 | 0 | 0 |
| inbox | postgres | small | 200 | off | sync.changes | ok | 3 | 151 | 155.51 | 1523.54 | 1819.41 | 76.31 | 0 | 0 |
| session | sqlite | small | 200 | off | search | ok | 3 | 9 | 233.09 | 1522.56 | 1522.56 | 4.52 | 0 | 0 |
| mixed | postgres | small | 50 | on | issue.delete.create | ok | 2 | 1 | 1520.56 | 1520.56 | 1520.56 | 0.5 | 0 | 0 |
| mixed | postgres | small | 200 | off | issue.detail | ok | 3 | 110 | 135.4 | 1512.44 | 2471.2 | 55.8 | 0 | 0 |
| mixed | postgres | medium | 50 | on | document.update | ok | 3 | 1 | 1507.48 | 1507.48 | 1507.48 | 0.51 | 1 | 0 |
| api-sdk-mcp | postgres | medium | 50 | off | project.list | ok | 3 | 15 | 277.14 | 1503.33 | 1516.91 | 7.53 | 0 | 0 |
| search | sqlite | medium | 10 | on | sync.changes | ok | 1 | 1 | 1499.74 | 1499.74 | 1499.74 | 0.5 | 0 | 0 |
| session | sqlite | medium | 50 | on | search | ok | 3 | 2 | 1241.34 | 1498.78 | 1498.78 | 1 | 0 | 0 |
| api-sdk-mcp | postgres | small | burst | off | sync.changes | ok | 3 | 31 | 383.89 | 1497.59 | 1869.26 | 15.61 | 0 | 0 |
| realtime | postgres | small | 50 | off | sync.changes | ok | 3 | 14 | 49.63 | 1491.49 | 1491.49 | 7.02 | 0 | 0 |
| issues | postgres | small | 50 | off | issue.delete.create | ok | 3 | 4 | 209.32 | 1491.17 | 1491.17 | 2 | 0 | 0 |
| mixed | postgres | small | 200 | on | document.detail | ok | 3 | 15 | 505.9 | 1490.65 | 1490.65 | 7.63 | 0 | 0 |
| documents-api | sqlite | small | 50 | off | search | ok | 3 | 15 | 185.31 | 1488.61 | 1488.61 | 7.51 | 0 | 0 |
| mixed | mysql | small | 50 | off | issue.list | ok | 3 | 24 | 29.53 | 1485.33 | 1501.49 | 12.06 | 0 | 0 |
| mixed | postgres | small | burst | off | issue.history | ok | 3 | 20 | 430.64 | 1481.32 | 2228.6 | 10.13 | 0 | 0 |
| comments | sqlite | medium | 50 | off | sync.changes | ok | 3 | 13 | 556.47 | 1478.67 | 1478.67 | 6.52 | 0 | 0 |
| issues | sqlite | small | 200 | on | search | ok | 3 | 31 | 643.54 | 1478.21 | 1487.91 | 15.56 | 0 | 0 |
| api-sdk-mcp | postgres | small | burst | off | issue.detail | ok | 3 | 42 | 397.22 | 1476.09 | 2660.43 | 21.16 | 0 | 0 |
| realtime | postgres | small | burst | on | sync.changes | ok | 3 | 136 | 81.76 | 1474.92 | 1570.16 | 68.58 | 5 | 0 |
| projects | postgres | small | 50 | off | notifications | ok | 3 | 14 | 14.59 | 1472.25 | 1472.25 | 7.12 | 0 | 0 |
| mixed | mysql | medium | 10 | off | issue.detail | ok | 3 | 5 | 43.14 | 1470.87 | 1470.87 | 2.51 | 2 | 0 |
| mixed | mysql | small | 50 | off | issue.detail | ok | 3 | 42 | 21.21 | 1470.52 | 1493.96 | 21.17 | 0 | 0 |
| mixed | mysql | small | 50 | off | issue.history | ok | 3 | 8 | 32.59 | 1469.7 | 1469.7 | 4.02 | 0 | 0 |
| mixed | sqlite | medium | burst | on | page.bootstrap | ok | 3 | 2 | 526.81 | 1468.24 | 1468.24 | 1.01 | 2 | 0 |
| mixed | mysql | small | 50 | off | admin.oauth-apps | ok | 2 | 1 | 1467.74 | 1467.74 | 1467.74 | 0.5 | 0 | 0 |
| mixed | postgres | small | 50 | on | workflow.runs | ok | 3 | 1 | 1464.78 | 1464.78 | 1464.78 | 0.5 | 0 | 0 |
| inbox | postgres | medium | 200 | off | issue.detail | ok | 3 | 48 | 507.94 | 1463.14 | 1621.08 | 24.2 | 26 | 0 |
| mixed | sqlite | small | 200 | on | issue.history | ok | 3 | 19 | 771.38 | 1461.47 | 1612.91 | 9.55 | 0 | 0 |
| integrations | postgres | medium | 200 | on | project.list | ok | 3 | 30 | 304.97 | 1459.9 | 1696.61 | 15.13 | 0 | 0 |
| mixed | postgres | small | burst | on | project.detail | ok | 3 | 24 | 197.34 | 1455.55 | 2520.11 | 12.07 | 8 | 0 |
| issues | postgres | small | 50 | off | issue.update | ok | 3 | 17 | 675.36 | 1454.47 | 1692.02 | 8.52 | 0 | 0 |
| realtime | postgres | medium | burst | on | sync.changes | ok | 3 | 123 | 584.6 | 1450.61 | 1597.44 | 62.03 | 2 | 0 |
| comments | mysql | medium | 1 | on | search | ok | 1 | 1 | 1449.05 | 1449.05 | 1449.05 | 0.5 | 0 | 0 |
| realtime | postgres | small | burst | off | sync.changes | ok | 3 | 53 | 117.13 | 1442.44 | 1625.23 | 27.23 | 0 | 0 |
| mixed | postgres | small | 200 | on | project.list | ok | 3 | 11 | 295.16 | 1441.6 | 1441.6 | 5.53 | 0 | 0 |
| mixed | sqlite | small | burst | on | issue.groups | ok | 3 | 13 | 469.21 | 1437.34 | 1437.34 | 6.54 | 0 | 0 |
| projects | mysql | small | 10 | off | search | ok | 2 | 1 | 665.55 | 1435.42 | 1435.42 | 0.5 | 0 | 0 |
| issues | postgres | small | 50 | off | page.bootstrap | ok | 3 | 8 | 232.07 | 1434.68 | 1434.68 | 4.01 | 0 | 0 |
| comments | postgres | medium | 50 | on | issue.update | ok | 3 | 19 | 238.29 | 1433.43 | 1452.96 | 9.55 | 7 | 0 |
| realtime | sqlite | small | 200 | on | issue.update | ok | 3 | 96 | 540.86 | 1432.83 | 2265.51 | 48.2 | 25 | 0 |
| mixed | sqlite | small | 200 | on | issue.detail | ok | 3 | 108 | 654.13 | 1431.87 | 1687.17 | 54.32 | 0 | 0 |
| mixed | mysql | small | 50 | off | sync.changes | ok | 3 | 8 | 52.04 | 1429.61 | 1429.61 | 4.02 | 0 | 0 |
| projects | sqlite | medium | 50 | off | project.detail | ok | 3 | 23 | 133.25 | 1429.41 | 1463.18 | 11.53 | 0 | 0 |
| mixed | sqlite | small | burst | on | notifications | ok | 3 | 12 | 749.94 | 1425.22 | 1425.22 | 6.04 | 0 | 0 |
| mixed | mysql | small | 50 | off | issue.groups | ok | 3 | 3 | 9.56 | 1425.2 | 1425.2 | 1.51 | 0 | 0 |
| realtime | postgres | small | burst | off | notifications | ok | 3 | 51 | 54.91 | 1425.18 | 1663.06 | 25.92 | 0 | 0 |
| projects | sqlite | small | burst | on | project.detail | ok | 3 | 126 | 501.3 | 1424.83 | 2064.32 | 63.33 | 24 | 0 |
| inbox | sqlite | medium | 50 | on | issue.list | ok | 3 | 19 | 172.22 | 1420.54 | 1420.54 | 9.53 | 0 | 0 |
| projects | postgres | small | 10 | on | project.update | ok | 3 | 3 | 564.34 | 1414.66 | 1414.66 | 1.5 | 0 | 0 |
| inbox | postgres | small | burst | off | sync.changes | ok | 3 | 189 | 280.1 | 1409.64 | 2405.68 | 95.65 | 0 | 0 |
| mixed | postgres | small | 10 | on | document.create | ok | 2 | 1 | 1409.09 | 1409.09 | 1409.09 | 0.5 | 0 | 0 |
| integrations | postgres | medium | 200 | on | notifications | ok | 3 | 37 | 230.87 | 1407.18 | 1435.4 | 18.65 | 0 | 0 |
| session | sqlite | medium | burst | on | document.detail | ok | 3 | 42 | 818.78 | 1406.8 | 1653.27 | 21.13 | 7 | 0 |
| realtime | postgres | small | burst | off | issue.detail | ok | 3 | 222 | 95.26 | 1406.21 | 1568.23 | 112.83 | 0 | 0 |
| inbox | postgres | small | 200 | off | issue.detail | ok | 3 | 74 | 238.03 | 1403.65 | 1524.93 | 37.4 | 0 | 0 |
| mixed | sqlite | small | 50 | on | issue.delete | ok | 1 | 2 | 243.26 | 1402.32 | 1402.32 | 1 | 0 | 0 |
| issues | postgres | small | 200 | off | sync.changes | ok | 3 | 23 | 379.73 | 1402.31 | 1611.11 | 11.55 | 0 | 0 |
| mixed | postgres | small | 10 | on | workflow.runs | ok | 3 | 1 | 641.89 | 1401.94 | 1401.94 | 0.5 | 0 | 0 |
| mixed | sqlite | small | burst | off | loop.list | ok | 3 | 8 | 297.76 | 1400.63 | 1400.63 | 4.02 | 0 | 0 |
| mixed | postgres | small | 50 | off | issue.delete | ok | 1 | 1 | 1398.18 | 1398.18 | 1398.18 | 0.5 | 0 | 0 |
| comments | sqlite | medium | 50 | on | search | ok | 3 | 9 | 388.34 | 1397.7 | 1397.7 | 4.51 | 0 | 0 |
| realtime | sqlite | small | burst | on | issue.update | ok | 3 | 240 | 255.12 | 1397.48 | 1990.67 | 120.63 | 148 | 0 |
| documents-api | postgres | small | 10 | off | document.delete | ok | 3 | 2 | 1120.43 | 1395.87 | 1395.87 | 1 | 0 | 0 |
| mixed | postgres | small | 200 | off | notifications | ok | 3 | 18 | 71 | 1395.1 | 1395.1 | 9.18 | 0 | 0 |
| comments | postgres | medium | 50 | on | issue.comment | ok | 3 | 50 | 137.74 | 1394.9 | 1430.13 | 25.12 | 22 | 0 |
| mixed | postgres | small | burst | on | project.list | ok | 3 | 18 | 190.74 | 1392.71 | 1710.44 | 9.05 | 2 | 0 |
| inbox | postgres | small | burst | off | issue.list | ok | 3 | 87 | 307.55 | 1392.19 | 2555.26 | 43.78 | 0 | 0 |
| projects | sqlite | small | 50 | on | search | ok | 3 | 7 | 611 | 1390.87 | 1390.87 | 3.51 | 0 | 0 |
| realtime | postgres | small | 50 | off | notifications | ok | 3 | 16 | 17.58 | 1388.16 | 1388.16 | 8.06 | 0 | 0 |
| session | sqlite | small | 200 | on | issue.list | ok | 3 | 60 | 876.45 | 1381.83 | 1766.45 | 30.13 | 0 | 0 |
| integrations | postgres | small | 200 | on | search | ok | 3 | 28 | 180.41 | 1376.57 | 1431.78 | 14.07 | 0 | 0 |
| session | postgres | small | 200 | off | document.detail | ok | 3 | 40 | 459.59 | 1375.83 | 1681.11 | 20.11 | 0 | 0 |
| realtime | postgres | small | burst | on | notifications | ok | 3 | 152 | 36.65 | 1374.95 | 1672 | 76.46 | 0 | 0 |
| comments | sqlite | small | 200 | on | issue.update | ok | 3 | 63 | 1090.94 | 1369.16 | 1718.3 | 31.64 | 0 | 0 |
| mixed | sqlite | small | 200 | on | issue.list | ok | 3 | 92 | 730.41 | 1369.12 | 1582.14 | 46.22 | 0 | 0 |
| documents-api | postgres | small | 200 | on | document.detail | ok | 3 | 194 | 311.52 | 1368.81 | 1542.17 | 97.53 | 2 | 0 |
| mixed | postgres | medium | 10 | off | issue.list | ok | 3 | 4 | 158.92 | 1363.47 | 1363.47 | 2.03 | 0 | 0 |
| mixed | sqlite | small | 50 | on | issue.delete.create | ok | 1 | 3 | 651.23 | 1359.82 | 1359.82 | 1.5 | 0 | 0 |
| inbox | sqlite | medium | 50 | off | issue.detail | ok | 3 | 17 | 77.93 | 1356.15 | 1356.15 | 8.52 | 6 | 0 |
| documents-api | postgres | small | 200 | on | sync.changes | ok | 3 | 46 | 255.43 | 1354.41 | 1468.51 | 23.12 | 4 | 0 |
| documents-api | postgres | medium | 50 | on | document.detail | ok | 3 | 30 | 624.22 | 1353.62 | 1751.6 | 15.05 | 0 | 0 |
| inbox | postgres | medium | 200 | off | sync.changes | ok | 3 | 91 | 613.46 | 1352.08 | 1807.83 | 45.88 | 0 | 0 |
| comments | sqlite | small | 200 | on | issue.comment | ok | 3 | 166 | 1116.13 | 1351.61 | 1394.69 | 83.39 | 0 | 0 |
| mixed | sqlite | small | burst | on | project.detail | ok | 3 | 8 | 487.4 | 1348.52 | 1348.52 | 4.03 | 1 | 0 |
| mixed | postgres | small | 50 | on | label.create | ok | 1 | 1 | 1347.68 | 1347.68 | 1347.68 | 0.5 | 0 | 0 |
| session | postgres | small | 200 | off | project.list | ok | 3 | 49 | 564.75 | 1346.36 | 1735.78 | 24.63 | 0 | 0 |
| mixed | mysql | small | 50 | off | document.create | ok | 1 | 1 | 1346.16 | 1346.16 | 1346.16 | 0.5 | 0 | 0 |
| issues | sqlite | medium | 50 | on | issue.comment | ok | 3 | 4 | 16.83 | 1345.17 | 1345.17 | 2.01 | 2 | 0 |
| session | sqlite | medium | burst | on | sync.changes | ok | 3 | 105 | 825.34 | 1344.93 | 1721.21 | 52.82 | 0 | 0 |
| issues | postgres | small | 50 | off | issue.history | ok | 3 | 9 | 31.8 | 1342.37 | 1342.37 | 4.51 | 0 | 0 |
| mixed | postgres | small | burst | on | loop.settings | ok | 3 | 5 | 176.9 | 1341.07 | 1341.07 | 2.51 | 0 | 0 |
| mixed | postgres | small | burst | on | account.settings | ok | 3 | 11 | 132.32 | 1339.69 | 1339.69 | 5.53 | 0 | 0 |
| documents-api | postgres | small | burst | on | sync.changes | ok | 3 | 53 | 478.98 | 1333.75 | 1528.61 | 26.68 | 5 | 0 |
| api-sdk-mcp | postgres | medium | 50 | off | issue.list | ok | 3 | 27 | 470.1 | 1325.77 | 1374.17 | 13.56 | 0 | 0 |
| projects | sqlite | small | burst | off | notifications | ok | 3 | 44 | 602.6 | 1322.87 | 1478.68 | 22.1 | 0 | 0 |
| issues | postgres | medium | 10 | off | search | ok | 3 | 4 | 1149.85 | 1320.7 | 1320.7 | 2.01 | 0 | 0 |
| inbox | postgres | small | 200 | on | search | ok | 3 | 48 | 373.92 | 1315.51 | 3048.24 | 24.17 | 0 | 0 |
| api-sdk-mcp | mysql | small | 10 | off | search | ok | 3 | 6 | 626.25 | 1312.35 | 1312.35 | 3.01 | 0 | 0 |
| comments | postgres | medium | burst | on | notifications | ok | 3 | 49 | 608.57 | 1308.93 | 1467.91 | 24.75 | 0 | 0 |
| comments | sqlite | medium | 50 | on | issue.comment | ok | 3 | 58 | 37.64 | 1307.59 | 1333 | 29.07 | 25 | 0 |
| realtime | sqlite | medium | 200 | off | issue.update | ok | 3 | 93 | 510.49 | 1305.45 | 1504.83 | 46.82 | 37 | 0 |
| mixed | postgres | small | 200 | on | project.detail | ok | 3 | 14 | 379.17 | 1301.04 | 1301.04 | 7.04 | 0 | 0 |
| comments | postgres | small | 50 | on | issue.comment | ok | 3 | 44 | 804.19 | 1300.42 | 1304.3 | 22.08 | 0 | 0 |
| mixed | sqlite | small | 50 | on | apikey.create | ok | 1 | 1 | 1298.93 | 1298.93 | 1298.93 | 0.5 | 0 | 0 |
| session | sqlite | small | burst | off | sync.changes | ok | 3 | 66 | 26.65 | 1296.44 | 1879.88 | 33.18 | 0 | 0 |
| documents-api | postgres | small | 10 | on | search | ok | 3 | 4 | 93.33 | 1295.03 | 1295.03 | 2.01 | 0 | 0 |
| issues | postgres | small | 50 | off | issue.detail | ok | 3 | 46 | 47.45 | 1284.44 | 1328.41 | 23.05 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 50 | off | project.list | ok | 3 | 14 | 988.46 | 1284.19 | 1284.19 | 7.01 | 0 | 0 |
| issues | sqlite | medium | 50 | off | issue.list | ok | 3 | 22 | 345.29 | 1283.57 | 1924.09 | 11.03 | 0 | 0 |
| mixed | sqlite | small | burst | on | document.detail | ok | 3 | 12 | 454.42 | 1282.41 | 1282.41 | 6.04 | 3 | 0 |
| realtime | sqlite | medium | 200 | off | issue.comment | ok | 3 | 55 | 695.01 | 1279.75 | 1321.22 | 27.69 | 22 | 0 |
| session | sqlite | small | burst | off | issue.list | ok | 3 | 58 | 20.04 | 1272.62 | 1988.43 | 29.16 | 0 | 0 |
| issues | postgres | small | 50 | off | issue.list | ok | 3 | 48 | 60.39 | 1272.38 | 1342.34 | 24.07 | 0 | 0 |
| session | sqlite | medium | 200 | on | document.detail | ok | 3 | 38 | 362.03 | 1269.7 | 1369.63 | 19.12 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 50 | off | document.detail | ok | 3 | 11 | 190.52 | 1268.77 | 1271.95 | 5.51 | 0 | 0 |
| mixed | sqlite | small | burst | on | sync.changes | ok | 3 | 28 | 508.72 | 1265.48 | 1265.48 | 14.09 | 0 | 0 |
| mixed | postgres | medium | 10 | on | search | ok | 3 | 2 | 1119.08 | 1265.37 | 1265.37 | 1.01 | 0 | 0 |
| projects | sqlite | medium | 50 | on | project.list | ok | 3 | 27 | 589.63 | 1263.76 | 1277.58 | 13.55 | 0 | 0 |
| issues | postgres | small | 50 | off | sync.changes | ok | 3 | 6 | 50.43 | 1257.6 | 1257.6 | 3.01 | 0 | 0 |
| mixed | sqlite | small | burst | off | issue.groups | ok | 3 | 6 | 190.31 | 1256.93 | 1256.93 | 3.01 | 0 | 0 |
| issues | sqlite | small | 50 | off | issue.update | ok | 3 | 21 | 44 | 1255.4 | 1255.4 | 10.52 | 0 | 0 |
| issues | sqlite | small | 50 | off | issue.delete.create | ok | 3 | 6 | 95.4 | 1252.6 | 1252.6 | 3 | 0 | 0 |
| documents-api | postgres | small | 10 | on | document.delete | ok | 3 | 1 | 1249.79 | 1249.79 | 1249.79 | 0.5 | 0 | 0 |
| integrations | postgres | small | burst | off | issue.list | ok | 3 | 35 | 97.45 | 1245.68 | 1318.67 | 17.75 | 0 | 0 |
| realtime | postgres | small | 50 | on | issue.update | ok | 3 | 27 | 589.24 | 1243.5 | 1256.5 | 13.54 | 0 | 0 |
| issues | sqlite | small | burst | on | sync.changes | ok | 3 | 44 | 441.15 | 1236.93 | 2061.85 | 22.12 | 0 | 0 |
| session | sqlite | small | 200 | on | project.list | ok | 3 | 33 | 740.82 | 1233.1 | 1317.98 | 16.57 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 10 | on | search | ok | 3 | 3 | 714.89 | 1231.75 | 1231.75 | 1.5 | 0 | 0 |
| api-sdk-mcp | postgres | small | burst | off | notifications | ok | 3 | 38 | 216.47 | 1228.82 | 1445.76 | 19.14 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 50 | on | sync.changes | ok | 3 | 9 | 95.53 | 1227.62 | 1227.62 | 4.52 | 0 | 0 |
| projects | postgres | small | 200 | on | search | ok | 3 | 28 | 461.47 | 1227.42 | 1522.99 | 14.26 | 0 | 0 |
| issues | sqlite | small | 50 | off | search | ok | 3 | 11 | 103.49 | 1226.64 | 1226.64 | 5.51 | 0 | 0 |
| session | sqlite | medium | 10 | off | search | ok | 1 | 1 | 1225.59 | 1225.59 | 1225.59 | 0.5 | 0 | 0 |
| inbox | postgres | medium | 200 | off | notifications | ok | 3 | 282 | 211.22 | 1224.95 | 1438.35 | 142.18 | 0 | 0 |
| mixed | sqlite | small | burst | on | apikey.issue.list | ok | 3 | 14 | 696.61 | 1216.65 | 1216.65 | 7.05 | 0 | 0 |
| session | sqlite | small | 200 | on | sync.changes | ok | 3 | 77 | 718.04 | 1215.48 | 1296.31 | 38.67 | 0 | 0 |
| session | sqlite | small | 200 | on | search | ok | 3 | 9 | 927.12 | 1213.78 | 1213.78 | 4.52 | 0 | 0 |
| mixed | sqlite | small | 50 | on | loop.settings.update | ok | 1 | 1 | 1213.58 | 1213.58 | 1213.58 | 0.5 | 0 | 0 |
| session | sqlite | small | burst | off | notifications | ok | 3 | 50 | 14.44 | 1212.35 | 1400.6 | 25.14 | 0 | 0 |
| projects | sqlite | small | burst | off | project.detail | ok | 3 | 109 | 690 | 1209.81 | 2074.43 | 54.79 | 0 | 0 |
| issues | sqlite | small | 50 | off | issue.create | ok | 3 | 4 | 66.17 | 1208.35 | 1208.35 | 2 | 0 | 0 |
| issues | sqlite | small | 50 | off | issue.comment | ok | 3 | 12 | 43.07 | 1206.85 | 1206.85 | 6.01 | 0 | 0 |
| documents-api | postgres | medium | 10 | on | document.delete | ok | 3 | 1 | 913.78 | 1203.94 | 1203.94 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 200 | off | issue.groups | ok | 3 | 7 | 251.8 | 1200.85 | 1200.85 | 3.53 | 0 | 0 |
| mixed | postgres | small | burst | off | issue.groups | ok | 3 | 10 | 353.54 | 1199.42 | 1199.42 | 5.04 | 0 | 0 |
| mixed | postgres | small | 50 | off | loop.list | ok | 3 | 1 | 182.9 | 1198.66 | 1198.66 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | small | 200 | off | issue.detail | ok | 3 | 43 | 236.36 | 1197.63 | 2465.64 | 21.6 | 0 | 0 |
| projects | sqlite | small | 50 | on | issue.list | ok | 3 | 33 | 182.88 | 1193.42 | 1323.46 | 16.53 | 0 | 0 |
| mixed | postgres | small | 10 | on | page.bootstrap | ok | 1 | 1 | 1192.77 | 1192.77 | 1192.77 | 0.5 | 0 | 0 |
| issues | postgres | small | 50 | off | issue.groups | ok | 3 | 18 | 25.32 | 1191.75 | 1191.75 | 9.03 | 0 | 0 |
| session | sqlite | small | burst | on | search | ok | 3 | 12 | 712.18 | 1190.7 | 1190.7 | 6.03 | 0 | 0 |
| issues | mysql | small | 50 | off | issue.create | ok | 3 | 4 | 145.26 | 1188.35 | 1188.35 | 2.01 | 0 | 0 |
| mixed | postgres | medium | 50 | off | issue.groups | ok | 3 | 2 | 1175.38 | 1187.86 | 1187.86 | 1.01 | 0 | 0 |
| api-sdk-mcp | mysql | medium | 1 | off | search | ok | 2 | 1 | 1186.64 | 1186.64 | 1186.64 | 0.5 | 0 | 0 |
| issues | postgres | medium | 50 | off | page.bootstrap | ok | 3 | 3 | 426.21 | 1186.35 | 1186.35 | 1.51 | 0 | 0 |
| mixed | sqlite | small | 50 | off | admin.oauth-apps | ok | 3 | 2 | 344.87 | 1183.61 | 1183.61 | 1 | 0 | 0 |
| mixed | postgres | medium | 50 | off | notifications | ok | 3 | 2 | 1182.03 | 1182.03 | 1182.03 | 1.01 | 0 | 0 |
| comments | sqlite | small | 50 | off | issue.update | ok | 3 | 16 | 36.84 | 1179.81 | 1179.81 | 8.01 | 0 | 0 |
| mixed | postgres | small | 50 | off | project.list | ok | 3 | 5 | 280.42 | 1179.05 | 1179.05 | 2.51 | 0 | 0 |
| mixed | postgres | small | burst | off | notifications | ok | 3 | 16 | 303.09 | 1175.13 | 1822.11 | 8.05 | 0 | 0 |
| comments | sqlite | small | 50 | off | issue.comment | ok | 3 | 54 | 13.58 | 1173.99 | 1176.58 | 27.05 | 0 | 0 |
| documents-api | mysql | medium | 1 | off | search | ok | 1 | 1 | 1173.29 | 1173.29 | 1173.29 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | 10 | on | project.update | ok | 1 | 1 | 1166.38 | 1166.38 | 1166.38 | 0.5 | 0 | 0 |
| session | sqlite | small | 200 | on | notifications | ok | 3 | 47 | 655.34 | 1165.14 | 1314.56 | 23.6 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 200 | on | search | ok | 3 | 72 | 462.49 | 1157.92 | 1337.34 | 36.23 | 0 | 0 |
| documents-api | postgres | medium | burst | off | issue.detail | ok | 3 | 17 | 120.15 | 1156.67 | 1532.64 | 8.58 | 17 | 0 |
| projects | sqlite | medium | 10 | on | project.update | ok | 2 | 2 | 460.88 | 1154.18 | 1154.18 | 1 | 0 | 0 |
| session | sqlite | medium | 50 | on | issue.list | ok | 3 | 29 | 272.7 | 1150.46 | 1184.1 | 14.57 | 0 | 0 |
| mixed | sqlite | small | burst | on | admin.oauth-apps | ok | 3 | 3 | 247.58 | 1150.25 | 1150.25 | 1.51 | 0 | 0 |
| projects | sqlite | medium | 50 | off | issue.list | ok | 3 | 15 | 834.94 | 1149.75 | 1149.75 | 7.52 | 0 | 0 |
| comments | sqlite | medium | 50 | off | issue.detail | ok | 3 | 34 | 231.86 | 1149.05 | 1267.19 | 17.04 | 26 | 0 |
| comments | sqlite | small | 50 | off | search | ok | 3 | 6 | 80.34 | 1149.04 | 1149.04 | 3 | 0 | 0 |
| mixed | mysql | small | 10 | off | issue.delete | ok | 1 | 1 | 1145.72 | 1145.72 | 1145.72 | 0.5 | 0 | 0 |
| mixed | mysql | small | 50 | off | issue.delete | ok | 3 | 1 | 873.28 | 1145.16 | 1145.16 | 0.5 | 0 | 0 |
| inbox | postgres | small | 200 | off | notifications | ok | 3 | 312 | 105.9 | 1143.44 | 1497.81 | 157.68 | 0 | 0 |
| issues | mysql | medium | 1 | on | search | ok | 1 | 1 | 1142.47 | 1142.47 | 1142.47 | 0.5 | 0 | 0 |
| search | sqlite | medium | 10 | on | issue.list | ok | 3 | 3 | 329.42 | 1142.28 | 1142.28 | 1.5 | 0 | 0 |
| issues | sqlite | small | burst | on | search | ok | 3 | 29 | 478.83 | 1140.19 | 1337.79 | 14.57 | 0 | 0 |
| api-sdk-mcp | postgres | small | burst | on | document.detail | ok | 3 | 67 | 576.9 | 1139.88 | 1330.99 | 33.71 | 0 | 0 |
| realtime | postgres | small | 10 | off | issue.update | ok | 3 | 12 | 43.27 | 1139.2 | 1139.2 | 6.02 | 0 | 0 |
| documents-api | postgres | medium | 10 | on | search | ok | 3 | 4 | 988.94 | 1137.69 | 1137.69 | 2.01 | 0 | 0 |
| inbox | sqlite | small | burst | on | search | ok | 3 | 88 | 420.21 | 1137.06 | 1445.7 | 44.24 | 0 | 0 |
| session | sqlite | medium | burst | on | notifications | ok | 3 | 50 | 536.41 | 1137.04 | 1332.8 | 25.15 | 0 | 0 |
| realtime | sqlite | medium | burst | on | issue.update | ok | 3 | 208 | 310.32 | 1135.54 | 1400.97 | 104.62 | 193 | 0 |
| mixed | sqlite | small | 50 | off | project.list | ok | 3 | 2 | 292.06 | 1133.06 | 1133.06 | 1 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 50 | off | search | ok | 3 | 16 | 99.26 | 1128.18 | 1205.27 | 8.02 | 0 | 0 |
| documents-api | postgres | small | 10 | on | document.create | ok | 3 | 2 | 325.93 | 1124.98 | 1124.98 | 1 | 0 | 0 |
| issues | sqlite | small | 200 | off | issue.detail | ok | 3 | 91 | 618.8 | 1123.62 | 1310.68 | 45.89 | 0 | 0 |
| api-sdk-mcp | postgres | small | 200 | off | sync.changes | ok | 3 | 22 | 212.24 | 1123.39 | 2222.56 | 11.1 | 0 | 0 |
| issues | sqlite | small | 50 | off | issue.list | ok | 3 | 47 | 25.87 | 1122.32 | 1122.32 | 23.53 | 0 | 0 |
| mixed | sqlite | medium | 10 | on | page.bootstrap | ok | 1 | 1 | 1120.62 | 1120.62 | 1120.62 | 0.5 | 0 | 0 |
| search | sqlite | medium | 10 | off | notifications | ok | 1 | 1 | 1118.45 | 1118.45 | 1118.45 | 0.5 | 0 | 0 |
| integrations | postgres | medium | 50 | on | issue.list | ok | 3 | 8 | 723.91 | 1116.7 | 1116.7 | 4.05 | 0 | 0 |
| integrations | postgres | small | 10 | off | workflow.run | ok | 3 | 2 | 897.29 | 1116.57 | 1116.57 | 1 | 0 | 0 |
| documents-api | postgres | medium | burst | on | issue.detail | ok | 3 | 14 | 334.85 | 1107.45 | 1107.45 | 7.11 | 14 | 0 |
| projects | sqlite | medium | 50 | off | notifications | ok | 3 | 10 | 73.29 | 1104.41 | 1104.41 | 5.01 | 0 | 0 |
| issues | sqlite | medium | burst | on | sync.changes | ok | 3 | 25 | 16.98 | 1102.91 | 1121.92 | 12.57 | 0 | 0 |
| integrations | postgres | medium | 200 | off | notifications | ok | 3 | 25 | 171.34 | 1102.26 | 1413.3 | 12.87 | 0 | 0 |
| inbox | postgres | small | burst | off | notifications | ok | 3 | 414 | 202.49 | 1100.55 | 1623.43 | 209.52 | 0 | 0 |
| issues | sqlite | small | 200 | on | issue.list | ok | 3 | 108 | 510.53 | 1097.19 | 1343.72 | 54.29 | 0 | 0 |
| inbox | sqlite | medium | 50 | off | sync.changes | ok | 3 | 41 | 161.33 | 1094.46 | 1695.76 | 20.56 | 0 | 0 |
| mixed | sqlite | small | 50 | off | workflow.runs | ok | 3 | 2 | 210.82 | 1094.2 | 1094.2 | 1 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 200 | on | sync.changes | ok | 3 | 32 | 486.18 | 1093.55 | 1321.3 | 16.06 | 0 | 0 |
| integrations | postgres | small | burst | off | notifications | ok | 3 | 40 | 56.89 | 1092.05 | 1144.24 | 20.29 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 50 | on | document.detail | ok | 3 | 18 | 635.69 | 1085.11 | 1085.11 | 9.08 | 0 | 0 |
| mixed | postgres | medium | 50 | on | document.detail | ok | 3 | 4 | 806.25 | 1084.48 | 1084.48 | 2.06 | 0 | 0 |
| session | postgres | small | 50 | on | page.bootstrap | ok | 3 | 51 | 457.33 | 1082.12 | 1094.06 | 25.66 | 10 | 0 |
| issues | postgres | small | 50 | on | issue.update | ok | 3 | 19 | 570.44 | 1081.26 | 1081.26 | 9.55 | 0 | 0 |
| issues | sqlite | medium | 50 | on | issue.groups | ok | 3 | 12 | 180.79 | 1077.82 | 1354.92 | 6.03 | 0 | 0 |
| realtime | sqlite | medium | 200 | on | issue.update | ok | 3 | 161 | 96.76 | 1077.76 | 1219.34 | 80.89 | 103 | 0 |
| documents-api | postgres | small | 1 | off | document.delete | ok | 1 | 1 | 1076.46 | 1076.46 | 1076.46 | 0.5 | 0 | 0 |
| documents-api | postgres | small | burst | on | issue.detail | ok | 3 | 34 | 350.86 | 1073.58 | 1246.02 | 17.13 | 0 | 0 |
| mixed | postgres | small | 10 | on | search | ok | 3 | 1 | 1068.02 | 1068.02 | 1068.02 | 0.5 | 0 | 0 |
| issues | sqlite | small | 200 | off | issue.history | ok | 3 | 24 | 727.52 | 1065 | 1093.8 | 12.09 | 0 | 0 |
| mixed | postgres | small | 200 | on | document.update | ok | 3 | 4 | 350.85 | 1062.23 | 1062.23 | 2.01 | 4 | 0 |
| issues | sqlite | small | 200 | on | sync.changes | ok | 3 | 23 | 444.05 | 1058.48 | 1292.11 | 11.55 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 200 | on | project.list | ok | 3 | 46 | 490.69 | 1056.82 | 1214.68 | 23.13 | 0 | 0 |
| mixed | sqlite | small | 50 | off | team.settings | ok | 3 | 2 | 328.79 | 1052.55 | 1052.55 | 1 | 0 | 0 |
| session | postgres | small | burst | off | project.list | ok | 3 | 59 | 531.68 | 1051.85 | 1061.64 | 29.72 | 0 | 0 |
| projects | postgres | small | 10 | off | search | ok | 3 | 2 | 231.25 | 1051.25 | 1051.25 | 1 | 0 | 0 |
| documents-api | mysql | medium | 1 | on | search | ok | 1 | 1 | 1049.42 | 1049.42 | 1049.42 | 0.5 | 0 | 0 |
| documents-api | postgres | medium | burst | off | sync.changes | ok | 3 | 30 | 277.74 | 1046.46 | 1121.46 | 15.17 | 0 | 0 |
| issues | sqlite | medium | 10 | off | issue.update | ok | 3 | 3 | 994.49 | 1046.17 | 1046.17 | 1.5 | 0 | 0 |
| documents-api | sqlite | medium | 50 | on | document.update | ok | 3 | 25 | 333.75 | 1043.6 | 1347.44 | 12.52 | 25 | 0 |
| issues | sqlite | small | 50 | off | issue.detail | ok | 3 | 52 | 15.37 | 1039.05 | 1082.89 | 26.05 | 0 | 0 |
| api-sdk-mcp | sqlite | small | burst | on | project.list | ok | 3 | 67 | 125.36 | 1038.58 | 1407.26 | 34.12 | 0 | 0 |
| session | sqlite | small | 200 | on | document.detail | ok | 3 | 28 | 595.63 | 1036.58 | 1196.78 | 14.06 | 1 | 0 |
| mixed | postgres | small | 200 | off | issue.groups | ok | 3 | 9 | 104.76 | 1033.8 | 1033.8 | 4.52 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 200 | on | apikey.issue.list | ok | 3 | 95 | 479.76 | 1033.38 | 1452.39 | 47.72 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 50 | on | document.detail | ok | 3 | 16 | 266.55 | 1030.96 | 1030.96 | 8.01 | 0 | 0 |
| projects | sqlite | small | burst | off | issue.detail | ok | 3 | 7 | 745.72 | 1028.97 | 1028.97 | 3.52 | 0 | 0 |
| inbox | sqlite | medium | 50 | off | notifications | ok | 3 | 105 | 95.19 | 1027.74 | 1223.98 | 52.64 | 0 | 0 |
| issues | sqlite | small | 200 | off | issue.list | ok | 3 | 86 | 621.37 | 1027.41 | 1345.83 | 43.37 | 0 | 0 |
| projects | sqlite | small | burst | on | notifications | ok | 3 | 43 | 346.03 | 1020.97 | 1128.36 | 21.66 | 0 | 0 |
| documents-api | postgres | small | burst | on | document.detail | ok | 3 | 229 | 489.81 | 1020.94 | 1475.66 | 115.35 | 4 | 0 |
| api-sdk-mcp | postgres | small | burst | on | apikey.issue.list | ok | 3 | 152 | 516.03 | 1020.37 | 1218.16 | 76.47 | 0 | 0 |
| mixed | sqlite | small | 200 | on | loop.list | ok | 3 | 6 | 415.48 | 1019.87 | 1019.87 | 3.02 | 0 | 0 |
| comments | postgres | small | 50 | on | issue.update | ok | 3 | 18 | 343.84 | 1019.63 | 1314.35 | 9.03 | 0 | 0 |
| documents-api | postgres | medium | 50 | on | issue.list | ok | 3 | 9 | 394.76 | 1019.03 | 1019.03 | 4.51 | 0 | 0 |
| mixed | postgres | small | 200 | off | project.detail | ok | 3 | 9 | 153.37 | 1018.65 | 1018.65 | 4.57 | 0 | 0 |
| documents-api | postgres | small | burst | on | issue.list | ok | 3 | 57 | 397.61 | 1017.54 | 1178.17 | 28.69 | 0 | 0 |
| mixed | postgres | medium | 10 | off | search | ok | 2 | 1 | 1017.03 | 1017.03 | 1017.03 | 0.5 | 0 | 0 |
| mixed | sqlite | small | burst | on | project.list | ok | 3 | 11 | 265.24 | 1015.58 | 1015.58 | 5.53 | 0 | 0 |
| projects | postgres | small | 200 | on | project.detail | ok | 3 | 127 | 195.11 | 1013.27 | 1589.68 | 63.86 | 8 | 0 |
| issues | sqlite | small | 200 | off | issue.groups | ok | 3 | 29 | 519.14 | 1011.82 | 1090.44 | 14.6 | 0 | 0 |
| api-sdk-mcp | sqlite | small | burst | on | notifications | ok | 3 | 49 | 5.86 | 1011.8 | 1215.57 | 24.95 | 0 | 0 |
| comments | sqlite | medium | 10 | off | issue.comment | ok | 3 | 15 | 14.3 | 1010.38 | 1010.38 | 7.51 | 4 | 0 |
| realtime | sqlite | medium | 200 | on | project.update | ok | 3 | 49 | 75.39 | 1007.33 | 1085.1 | 24.65 | 49 | 0 |
| api-sdk-mcp | sqlite | small | 50 | off | apikey.issue.list | ok | 3 | 36 | 92.42 | 1003.27 | 1115.68 | 18.04 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 50 | off | issue.list | ok | 3 | 29 | 128.16 | 1002.55 | 1017.25 | 14.53 | 0 | 0 |
| session | sqlite | medium | 200 | on | page.bootstrap | ok | 3 | 142 | 378.29 | 1001.43 | 1081.43 | 71.44 | 130 | 0 |
| inbox | postgres | small | 200 | off | issue.list | ok | 3 | 54 | 193.77 | 1000.42 | 1550.82 | 27.29 | 0 | 0 |
| realtime | postgres | medium | 200 | on | document.update | ok | 3 | 37 | 360.75 | 997.45 | 2967.64 | 18.64 | 37 | 0 |
| projects | sqlite | small | 50 | off | search | ok | 3 | 7 | 71.88 | 995.02 | 995.02 | 3.5 | 0 | 0 |
| mixed | sqlite | small | 50 | on | issue.update | ok | 3 | 12 | 290.81 | 993.03 | 993.03 | 6.01 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 50 | off | issue.detail | ok | 3 | 10 | 755.42 | 992.7 | 992.7 | 5.01 | 0 | 0 |
| mixed | sqlite | small | 50 | off | document.detail | ok | 3 | 4 | 301.56 | 992.47 | 992.47 | 2 | 0 | 0 |
| mixed | sqlite | small | 50 | off | issue.update | ok | 3 | 11 | 31.25 | 991.61 | 991.61 | 5.51 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 200 | on | document.detail | ok | 3 | 63 | 352.09 | 987.22 | 1213.21 | 31.62 | 0 | 0 |
| mixed | postgres | small | 200 | off | loop.list | ok | 3 | 7 | 136.04 | 983.38 | 983.38 | 3.52 | 0 | 0 |
| integrations | mysql | small | 10 | on | workflow.run | ok | 3 | 2 | 687.82 | 980.8 | 980.8 | 1 | 0 | 0 |
| inbox | postgres | medium | 50 | off | issue.list | ok | 3 | 20 | 276.63 | 979.2 | 986.08 | 10.08 | 0 | 0 |
| session | sqlite | medium | burst | on | project.list | ok | 3 | 47 | 637.49 | 979.15 | 1394.92 | 23.65 | 0 | 0 |
| issues | sqlite | small | burst | on | issue.list | ok | 3 | 134 | 547.35 | 979.12 | 1121.03 | 67.33 | 0 | 0 |
| mixed | sqlite | small | 50 | off | search | ok | 3 | 5 | 415.63 | 978.54 | 978.54 | 2.5 | 0 | 0 |
| mixed | postgres | medium | 10 | on | page.bootstrap | ok | 1 | 1 | 975.44 | 975.44 | 975.44 | 0.5 | 0 | 0 |
| mixed | postgres | small | 10 | off | search | ok | 2 | 1 | 884.4 | 972.86 | 972.86 | 0.5 | 0 | 0 |
| projects | sqlite | medium | 50 | off | project.update | ok | 2 | 5 | 417.21 | 972.8 | 972.8 | 2.51 | 0 | 0 |
| issues | sqlite | small | burst | on | page.bootstrap | ok | 3 | 26 | 581.4 | 970 | 1456.48 | 13.06 | 8 | 0 |
| realtime | mysql | small | 10 | off | issue.update | ok | 3 | 6 | 75.38 | 968.84 | 968.84 | 3.01 | 0 | 0 |
| api-sdk-mcp | postgres | small | burst | on | notifications | ok | 3 | 56 | 424.04 | 967.65 | 1192.82 | 28.17 | 0 | 0 |
| projects | sqlite | small | 50 | off | project.list | ok | 3 | 43 | 53.24 | 966.67 | 1007.63 | 21.53 | 0 | 0 |
| mixed | sqlite | small | 200 | on | workflow.runs | ok | 3 | 2 | 753.54 | 966.14 | 966.14 | 1.01 | 0 | 0 |
| issues | postgres | small | 50 | on | issue.create | ok | 3 | 5 | 482.22 | 965.24 | 965.24 | 2.51 | 0 | 0 |
| projects | sqlite | small | 50 | off | project.update | ok | 3 | 8 | 352.78 | 963.92 | 963.92 | 4.01 | 0 | 0 |
| comments | sqlite | small | 50 | off | sync.changes | ok | 3 | 11 | 389.25 | 963.56 | 963.56 | 5.51 | 0 | 0 |
| issues | sqlite | small | 200 | on | page.bootstrap | ok | 3 | 17 | 352.04 | 961.18 | 961.18 | 8.55 | 6 | 0 |
| issues | sqlite | small | 200 | on | issue.history | ok | 3 | 29 | 577.47 | 960.75 | 1170.21 | 14.55 | 0 | 0 |
| session | postgres | medium | 10 | off | search | ok | 2 | 1 | 913.3 | 960.43 | 960.43 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | small | burst | on | project.list | ok | 3 | 83 | 474 | 957.71 | 1273.53 | 42.03 | 0 | 0 |
| realtime | postgres | small | 200 | on | notifications | ok | 3 | 46 | 27.12 | 957.19 | 1691.96 | 23.12 | 0 | 0 |
| projects | postgres | medium | 50 | on | project.detail | ok | 3 | 31 | 212.64 | 955.69 | 2305.05 | 15.56 | 0 | 0 |
| projects | postgres | small | 10 | on | project.list | ok | 3 | 8 | 20.35 | 950.79 | 950.79 | 4.01 | 0 | 0 |
| mixed | postgres | small | 200 | on | admin.oauth-apps | ok | 3 | 5 | 253.38 | 948.71 | 948.71 | 2.54 | 0 | 0 |
| session | sqlite | small | 200 | off | sync.changes | ok | 3 | 113 | 24.68 | 948.03 | 1074.23 | 56.76 | 0 | 0 |
| session | sqlite | small | 200 | off | issue.list | ok | 3 | 79 | 34.78 | 946.75 | 1209.38 | 39.65 | 0 | 0 |
| issues | sqlite | small | burst | on | issue.detail | ok | 3 | 146 | 600.11 | 946.38 | 1112.89 | 73.36 | 0 | 0 |
| integrations | postgres | small | 10 | off | admin.webhooks | ok | 3 | 13 | 102 | 943.33 | 943.33 | 6.52 | 0 | 0 |
| session | sqlite | medium | 200 | on | project.list | ok | 3 | 42 | 354.16 | 941.15 | 1071.92 | 21.13 | 0 | 0 |
| issues | sqlite | small | 200 | on | issue.detail | ok | 3 | 80 | 414.77 | 937.44 | 1166.04 | 40.22 | 0 | 0 |
| session | sqlite | small | burst | on | project.list | ok | 3 | 37 | 524.34 | 935.07 | 1048.9 | 18.6 | 0 | 0 |
| issues | postgres | small | 50 | on | issue.comment | ok | 3 | 8 | 759.25 | 933.77 | 933.77 | 4.02 | 0 | 0 |
| issues | sqlite | small | burst | on | issue.history | ok | 3 | 31 | 650.41 | 933.29 | 1040.5 | 15.58 | 0 | 0 |
| mixed | mysql | small | 1 | off | search | ok | 1 | 1 | 932.88 | 932.88 | 932.88 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | small | burst | on | sync.changes | ok | 3 | 39 | 546.47 | 931.03 | 1214.7 | 19.65 | 0 | 0 |
| session | postgres | medium | burst | off | sync.changes | ok | 3 | 75 | 193.04 | 929.74 | 1064.47 | 38.52 | 0 | 0 |
| api-sdk-mcp | postgres | small | 200 | off | notifications | ok | 3 | 40 | 75.26 | 928.81 | 2234.19 | 20.17 | 0 | 0 |
| projects | postgres | small | 10 | off | project.detail | ok | 3 | 9 | 5.35 | 928.37 | 928.37 | 4.51 | 0 | 0 |
| issues | postgres | small | 50 | on | issue.delete.create | ok | 3 | 5 | 876.58 | 926.05 | 926.05 | 2.51 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 200 | on | notifications | ok | 3 | 43 | 113.61 | 926.02 | 1120.44 | 21.6 | 0 | 0 |
| inbox | sqlite | small | 50 | off | search | ok | 3 | 8 | 58.32 | 925.21 | 925.21 | 4.01 | 0 | 0 |
| issues | sqlite | medium | 10 | off | issue.create | ok | 3 | 1 | 920.16 | 920.16 | 920.16 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 200 | on | team.settings | ok | 3 | 5 | 716.07 | 919.65 | 919.65 | 2.51 | 1 | 0 |
| mixed | sqlite | small | 200 | on | issue.groups | ok | 3 | 13 | 609.98 | 919.62 | 919.62 | 6.54 | 0 | 0 |
| session | postgres | medium | 200 | off | sync.changes | ok | 3 | 68 | 179.24 | 916.28 | 960.1 | 34.24 | 0 | 0 |
| documents-api | postgres | small | 50 | off | document.delete | ok | 2 | 1 | 914.33 | 914.33 | 914.33 | 0.5 | 0 | 0 |
| session | postgres | small | burst | off | document.detail | ok | 3 | 50 | 456.28 | 912.34 | 1163.35 | 25.19 | 0 | 0 |
| mixed | mysql | small | 50 | off | loop.list | ok | 3 | 2 | 12.17 | 911.73 | 911.73 | 1.01 | 0 | 0 |
| projects | sqlite | small | 50 | off | issue.groups | ok | 3 | 22 | 19.31 | 907.79 | 909.05 | 11.02 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 50 | off | notifications | ok | 3 | 11 | 30.89 | 905.8 | 920.08 | 5.51 | 0 | 0 |
| realtime | sqlite | small | burst | off | issue.comment | ok | 3 | 87 | 586.03 | 902.29 | 947.06 | 43.71 | 0 | 0 |
| mixed | sqlite | small | 50 | on | loop.list | ok | 3 | 5 | 569.57 | 901.73 | 901.73 | 2.5 | 0 | 0 |
| comments | postgres | small | burst | off | sync.changes | ok | 3 | 67 | 160.27 | 896.68 | 2061.23 | 33.71 | 0 | 0 |
| projects | postgres | medium | 10 | on | search | ok | 3 | 2 | 786.51 | 893.12 | 893.12 | 1 | 0 | 0 |
| documents-api | postgres | small | 200 | on | issue.list | ok | 3 | 50 | 227.37 | 888.71 | 1173.49 | 25.14 | 0 | 0 |
| mixed | postgres | small | 50 | off | project.detail | ok | 3 | 2 | 41.03 | 888.31 | 888.31 | 1 | 0 | 0 |
| mixed | sqlite | small | 50 | off | issue.comment | ok | 3 | 5 | 58.76 | 887.48 | 887.48 | 2.5 | 0 | 0 |
| realtime | sqlite | medium | 50 | off | document.update | ok | 3 | 11 | 394.25 | 887.15 | 887.15 | 5.51 | 11 | 0 |
| realtime | postgres | medium | 200 | on | notifications | ok | 3 | 44 | 108.72 | 886.93 | 976.69 | 22.9 | 0 | 0 |
| mixed | sqlite | small | 50 | off | document.update | ok | 3 | 2 | 449.1 | 883.83 | 883.83 | 1 | 1 | 0 |
| session | sqlite | small | burst | on | sync.changes | ok | 3 | 139 | 482.55 | 879.66 | 1145.6 | 69.89 | 0 | 0 |
| realtime | mysql | small | 10 | off | issue.detail | ok | 3 | 13 | 11.46 | 878.46 | 878.46 | 6.51 | 0 | 0 |
| session | postgres | small | 50 | off | document.detail | ok | 3 | 15 | 63.63 | 876.84 | 876.84 | 7.53 | 0 | 0 |
| documents-api | sqlite | medium | 50 | off | sync.changes | ok | 3 | 12 | 225.87 | 874.3 | 874.3 | 6.01 | 0 | 0 |
| mixed | mysql | small | 1 | on | document.delete | ok | 1 | 1 | 872.77 | 872.77 | 872.77 | 0.5 | 0 | 0 |
| session | sqlite | small | burst | on | issue.list | ok | 3 | 99 | 527.56 | 872.48 | 1065.36 | 49.78 | 0 | 0 |
| issues | sqlite | small | 50 | off | issue.groups | ok | 3 | 22 | 12.23 | 872.43 | 872.43 | 11.02 | 0 | 0 |
| projects | sqlite | small | 50 | on | issue.detail | ok | 3 | 6 | 144.79 | 871.59 | 871.59 | 3.01 | 0 | 0 |
| realtime | mysql | small | 10 | off | notifications | ok | 3 | 4 | 8.77 | 869.31 | 869.31 | 2 | 0 | 0 |
| issues | sqlite | small | 50 | off | page.bootstrap | ok | 3 | 10 | 252.73 | 867.01 | 867.01 | 5.01 | 0 | 0 |
| projects | mysql | small | 10 | off | project.list | ok | 3 | 11 | 49.86 | 864.38 | 864.38 | 5.52 | 0 | 0 |
| mixed | sqlite | medium | 1 | on | project.update | ok | 1 | 1 | 863.98 | 863.98 | 863.98 | 0.5 | 0 | 0 |
| issues | sqlite | small | 200 | on | issue.groups | ok | 3 | 41 | 261.1 | 862.61 | 981.83 | 20.58 | 0 | 0 |
| issues | postgres | small | burst | on | sync.changes | ok | 3 | 49 | 336.72 | 859.02 | 1151.28 | 24.64 | 0 | 0 |
| comments | sqlite | medium | 10 | off | issue.update | ok | 3 | 2 | 148.3 | 858.2 | 858.2 | 1 | 0 | 0 |
| mixed | postgres | medium | 10 | off | issue.detail | ok | 3 | 10 | 23.23 | 855.81 | 855.81 | 5.02 | 3 | 0 |
| comments | postgres | small | 50 | off | issue.update | ok | 3 | 19 | 325.31 | 855.53 | 855.53 | 9.53 | 0 | 0 |
| inbox | sqlite | small | burst | on | sync.changes | ok | 3 | 350 | 243.5 | 854.52 | 1214.59 | 175.97 | 0 | 0 |
| mixed | postgres | small | 50 | off | loop.settings | ok | 3 | 1 | 854.48 | 854.48 | 854.48 | 0.5 | 0 | 0 |
| realtime | sqlite | small | burst | off | issue.update | ok | 3 | 138 | 469.18 | 853.87 | 938.16 | 69.33 | 0 | 0 |
| issues | sqlite | medium | 10 | off | page.bootstrap | ok | 1 | 3 | 386.06 | 853.59 | 853.59 | 1.5 | 0 | 0 |
| realtime | mysql | small | 10 | off | sync.changes | ok | 3 | 4 | 14.44 | 852.28 | 852.28 | 2 | 0 | 0 |
| mixed | sqlite | small | 200 | on | page.bootstrap | ok | 3 | 4 | 527.3 | 850.97 | 850.97 | 2.01 | 1 | 0 |
| integrations | postgres | small | 10 | on | workflow.run | ok | 2 | 1 | 765.49 | 849.85 | 849.85 | 0.5 | 0 | 0 |
| documents-api | sqlite | medium | 10 | on | search | ok | 3 | 4 | 352.05 | 849.27 | 849.27 | 2 | 0 | 0 |
| issues | sqlite | medium | 50 | on | issue.history | ok | 3 | 6 | 203.73 | 846.5 | 846.5 | 3.01 | 3 | 0 |
| api-sdk-mcp | sqlite | small | 50 | off | sync.changes | ok | 3 | 6 | 62.48 | 843.87 | 843.87 | 3.01 | 0 | 0 |
| session | postgres | small | 200 | on | page.bootstrap | ok | 3 | 179 | 326.84 | 842.64 | 925.45 | 89.94 | 134 | 0 |
| api-sdk-mcp | mysql | small | 1 | off | search | ok | 1 | 1 | 841.74 | 841.74 | 841.74 | 0.5 | 0 | 0 |
| search | mysql | small | 1 | off | search | ok | 2 | 1 | 837.56 | 837.56 | 837.56 | 0.5 | 0 | 0 |
| documents-api | sqlite | small | 50 | off | issue.list | ok | 3 | 12 | 58.39 | 837.35 | 837.35 | 6.01 | 0 | 0 |
| projects | sqlite | small | 200 | on | project.list | ok | 3 | 110 | 249.03 | 836.32 | 976.26 | 55.26 | 18 | 0 |
| mixed | sqlite | small | burst | on | account.settings | ok | 3 | 4 | 238.25 | 836.19 | 836.19 | 2.01 | 0 | 0 |
| projects | mysql | small | 1 | off | search | ok | 1 | 1 | 835.27 | 835.27 | 835.27 | 0.5 | 0 | 0 |
| mixed | mysql | small | 50 | off | admin.webhooks | ok | 1 | 2 | 164.43 | 833.55 | 833.55 | 1.01 | 0 | 0 |
| projects | mysql | small | 1 | on | project.update | ok | 1 | 2 | 227.73 | 833.46 | 833.46 | 1 | 0 | 0 |
| session | sqlite | medium | 10 | off | document.detail | ok | 3 | 3 | 216.22 | 832.1 | 832.1 | 1.51 | 0 | 0 |
| comments | postgres | medium | 10 | off | search | ok | 3 | 3 | 792.6 | 830.1 | 830.1 | 1.5 | 0 | 0 |
| integrations | sqlite | small | 10 | off | admin.webhooks | ok | 3 | 8 | 181.25 | 830.01 | 830.01 | 4 | 0 | 0 |
| issues | sqlite | small | 50 | off | issue.history | ok | 3 | 9 | 21.07 | 828.68 | 828.68 | 4.51 | 0 | 0 |
| inbox | mysql | small | 1 | off | search | ok | 1 | 1 | 827.48 | 827.48 | 827.48 | 0.5 | 0 | 0 |
| mixed | postgres | medium | 10 | on | issue.update | ok | 3 | 1 | 35.49 | 827.39 | 827.39 | 0.5 | 1 | 0 |
| documents-api | sqlite | medium | 50 | off | issue.list | ok | 3 | 12 | 232.72 | 827.07 | 827.07 | 6.01 | 0 | 0 |
| mixed | postgres | medium | 50 | off | apikey.issue.list | ok | 3 | 3 | 602.01 | 825.87 | 825.87 | 1.51 | 0 | 0 |
| issues | sqlite | medium | 50 | off | issue.detail | ok | 3 | 19 | 391.76 | 825.12 | 1154.57 | 9.53 | 14 | 0 |
| documents-api | sqlite | medium | 10 | on | document.create | ok | 3 | 3 | 299.8 | 824.08 | 824.08 | 1.5 | 0 | 0 |
| realtime | mysql | small | 10 | off | project.update | ok | 3 | 4 | 83.33 | 821.06 | 821.06 | 2 | 0 | 0 |
| session | sqlite | medium | 1 | on | search | ok | 2 | 1 | 818.1 | 818.1 | 818.1 | 0.5 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 200 | on | issue.detail | ok | 3 | 53 | 433.64 | 814.47 | 877.06 | 26.6 | 0 | 0 |
| search | postgres | small | 10 | on | search | ok | 3 | 29 | 91.43 | 814.42 | 1173.45 | 14.54 | 0 | 0 |
| issues | postgres | small | 200 | off | issue.history | ok | 3 | 23 | 229.52 | 813.11 | 866.56 | 11.57 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 200 | on | apikey.issue.list | ok | 3 | 133 | 356.93 | 812.32 | 958.82 | 66.76 | 0 | 0 |
| session | sqlite | medium | 10 | on | search | ok | 1 | 2 | 395.44 | 809.78 | 809.78 | 1 | 0 | 0 |
| session | sqlite | medium | 10 | off | sync.changes | ok | 3 | 5 | 28.6 | 808.1 | 808.1 | 2.51 | 0 | 0 |
| comments | sqlite | small | 50 | off | issue.detail | ok | 3 | 44 | 3.27 | 807.44 | 811.6 | 22.04 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 200 | on | issue.list | ok | 3 | 101 | 381.74 | 806.46 | 878.99 | 50.7 | 0 | 0 |
| integrations | sqlite | medium | 1 | on | workflow.run | ok | 1 | 1 | 806.17 | 806.17 | 806.17 | 0.5 | 0 | 0 |
| issues | sqlite | medium | 10 | off | search | ok | 3 | 2 | 805.66 | 805.66 | 805.66 | 1 | 0 | 0 |
| mixed | sqlite | small | 200 | on | sync.changes | ok | 3 | 26 | 332.22 | 804.6 | 855.71 | 13.06 | 3 | 0 |
| api-sdk-mcp | postgres | small | burst | on | issue.list | ok | 3 | 119 | 367.8 | 804.18 | 1003.94 | 59.95 | 0 | 0 |
| mixed | sqlite | small | 200 | on | admin.webhooks | ok | 3 | 3 | 523.11 | 804.17 | 804.17 | 1.51 | 0 | 0 |
| issues | sqlite | small | burst | on | issue.groups | ok | 3 | 62 | 445.4 | 804.01 | 1111.11 | 31.15 | 0 | 0 |
| integrations | sqlite | small | 10 | off | search | ok | 3 | 3 | 62.6 | 803.55 | 803.55 | 1.5 | 0 | 0 |
| comments | sqlite | small | burst | on | search | ok | 3 | 37 | 150.96 | 803.19 | 823.66 | 18.59 | 0 | 0 |
| realtime | sqlite | medium | 50 | off | project.update | ok | 3 | 12 | 217.7 | 802.21 | 807.87 | 6.02 | 0 | 0 |
| integrations | postgres | small | 50 | on | project.list | ok | 3 | 19 | 40.07 | 802.01 | 802.01 | 9.53 | 0 | 0 |
| comments | postgres | small | 50 | off | issue.comment | ok | 3 | 51 | 365.06 | 801.12 | 812.39 | 25.57 | 0 | 0 |
| mixed | mysql | small | 10 | on | apikey.create | ok | 1 | 1 | 800.79 | 800.79 | 800.79 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | 10 | on | issue.detail | ok | 3 | 8 | 2.04 | 799.03 | 799.03 | 4 | 2 | 0 |
| inbox | postgres | medium | 10 | on | search | ok | 3 | 3 | 645.32 | 798.62 | 798.62 | 1.5 | 0 | 0 |
| projects | mysql | medium | 1 | off | search | ok | 1 | 1 | 796.49 | 796.49 | 796.49 | 0.5 | 0 | 0 |
| documents-api | postgres | medium | 1 | off | search | ok | 2 | 1 | 795.63 | 795.63 | 795.63 | 0.5 | 0 | 0 |
| integrations | postgres | medium | 10 | on | search | ok | 3 | 1 | 794.84 | 794.84 | 794.84 | 0.5 | 0 | 0 |
| session | sqlite | small | burst | on | document.detail | ok | 3 | 50 | 377.46 | 794.21 | 1158.82 | 25.14 | 3 | 0 |
| mixed | postgres | medium | 50 | on | issue.history | ok | 3 | 6 | 29.11 | 793.94 | 793.94 | 3.07 | 5 | 0 |
| mixed | postgres | small | 50 | off | team.settings | ok | 3 | 1 | 792.94 | 792.94 | 792.94 | 0.5 | 0 | 0 |
| issues | postgres | small | burst | off | issue.list | ok | 3 | 120 | 238.99 | 790.26 | 988.47 | 60.33 | 0 | 0 |
| realtime | sqlite | medium | burst | on | sync.changes | ok | 3 | 92 | 354.24 | 790.14 | 971.24 | 46.27 | 13 | 0 |
| integrations | postgres | medium | 50 | off | issue.list | ok | 3 | 4 | 521.33 | 789.4 | 789.4 | 2.05 | 0 | 0 |
| api-sdk-mcp | postgres | small | burst | on | issue.detail | ok | 3 | 68 | 462.82 | 789.39 | 921.98 | 34.21 | 0 | 0 |
| mixed | postgres | small | 50 | on | page.bootstrap | ok | 2 | 1 | 788.94 | 788.94 | 788.94 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 50 | on | document.delete | ok | 2 | 1 | 788.66 | 788.66 | 788.66 | 0.5 | 0 | 0 |
| session | postgres | medium | 50 | on | issue.list | ok | 3 | 26 | 206.01 | 788.59 | 808.36 | 13.05 | 0 | 0 |
| issues | postgres | small | 200 | off | issue.detail | ok | 3 | 97 | 309.67 | 788.4 | 947.77 | 48.79 | 0 | 0 |
| mixed | postgres | small | 50 | off | sync.changes | ok | 3 | 9 | 96.42 | 787.82 | 787.82 | 4.51 | 0 | 0 |
| search | postgres | small | 50 | off | notifications | ok | 3 | 3 | 137.37 | 786.81 | 786.81 | 1.53 | 0 | 0 |
| issues | postgres | small | 50 | on | issue.delete | ok | 2 | 2 | 267.58 | 783.99 | 783.99 | 1.01 | 0 | 0 |
| integrations | mysql | small | 10 | off | admin.webhooks | ok | 3 | 11 | 91.83 | 783.76 | 783.76 | 5.51 | 0 | 0 |
| documents-api | sqlite | small | 50 | on | sync.changes | ok | 3 | 14 | 11.27 | 783.18 | 783.18 | 7.03 | 0 | 0 |
| inbox | postgres | small | 50 | off | issue.list | ok | 3 | 23 | 13.98 | 782.35 | 808.27 | 11.59 | 0 | 0 |
| documents-api | sqlite | small | 50 | off | issue.detail | ok | 3 | 8 | 26.5 | 780.67 | 780.67 | 4.01 | 0 | 0 |
| session | sqlite | small | burst | on | notifications | ok | 3 | 80 | 370.74 | 776.57 | 1029.26 | 40.2 | 0 | 0 |
| mixed | sqlite | small | 50 | on | issue.create | ok | 3 | 2 | 669.9 | 775.88 | 775.88 | 1 | 0 | 0 |
| search | postgres | small | 50 | off | issue.list | ok | 3 | 5 | 167.48 | 774.46 | 774.46 | 2.51 | 0 | 0 |
| session | sqlite | medium | 200 | on | notifications | ok | 3 | 69 | 280.47 | 771.31 | 898.9 | 34.71 | 0 | 0 |
| search | postgres | medium | 1 | off | search | ok | 3 | 2 | 745.35 | 769.36 | 769.36 | 1 | 0 | 0 |
| mixed | postgres | medium | 50 | on | sync.changes | ok | 3 | 3 | 186.21 | 767.32 | 767.32 | 1.53 | 0 | 0 |
| comments | sqlite | small | burst | on | sync.changes | ok | 3 | 106 | 144.64 | 760.52 | 1374.81 | 53.26 | 0 | 0 |
| projects | postgres | small | 200 | on | issue.list | ok | 3 | 88 | 117.87 | 759.84 | 857.18 | 44.22 | 0 | 0 |
| mixed | mysql | small | 1 | on | admin.webhooks | ok | 1 | 1 | 759.59 | 759.59 | 759.59 | 0.5 | 0 | 0 |
| documents-api | postgres | small | 10 | on | document.update | ok | 3 | 9 | 20.16 | 757.64 | 757.64 | 4.51 | 8 | 0 |
| mixed | sqlite | small | 50 | off | issue.detail | ok | 3 | 37 | 49.64 | 756.61 | 763.96 | 18.53 | 0 | 0 |
| mixed | sqlite | small | 50 | off | issue.list | ok | 3 | 20 | 27.09 | 751.77 | 761.55 | 10.02 | 0 | 0 |
| projects | sqlite | small | 50 | off | issue.detail | ok | 3 | 2 | 0.86 | 751.37 | 751.37 | 1 | 0 | 0 |
| integrations | postgres | small | 10 | on | search | ok | 3 | 2 | 98.63 | 751.09 | 751.09 | 1 | 0 | 0 |
| mixed | sqlite | small | burst | on | admin.webhooks | ok | 2 | 2 | 169.81 | 748.29 | 748.29 | 1.01 | 0 | 0 |
| mixed | mysql | small | 10 | off | search | ok | 3 | 1 | 744.13 | 744.13 | 744.13 | 0.5 | 0 | 0 |
| mixed | postgres | medium | 10 | off | issue.history | ok | 1 | 1 | 741.65 | 741.65 | 741.65 | 0.5 | 1 | 0 |
| projects | sqlite | small | 50 | on | issue.groups | ok | 3 | 25 | 257.84 | 740.75 | 740.75 | 12.52 | 0 | 0 |
| mixed | sqlite | small | burst | on | admin.api-keys | ok | 3 | 2 | 354.83 | 740.04 | 740.04 | 1.01 | 0 | 0 |
| issues | postgres | medium | 1 | on | issue.delete.create | ok | 1 | 1 | 739.87 | 739.87 | 739.87 | 0.5 | 0 | 0 |
| issues | postgres | small | 200 | off | issue.list | ok | 3 | 94 | 293.68 | 739.78 | 966.38 | 47.28 | 0 | 0 |
| mixed | sqlite | medium | 10 | on | label.delete | ok | 1 | 1 | 739.27 | 739.27 | 739.27 | 0.5 | 0 | 0 |
| issues | sqlite | small | 50 | off | sync.changes | ok | 3 | 16 | 14.62 | 738.39 | 738.39 | 8.01 | 0 | 0 |
| projects | sqlite | small | 50 | off | project.detail | ok | 3 | 50 | 15.16 | 738.34 | 805.51 | 25.04 | 0 | 0 |
| mixed | sqlite | medium | 10 | on | apikey.revoke | ok | 1 | 1 | 737.17 | 737.17 | 737.17 | 0.5 | 0 | 0 |
| issues | postgres | small | burst | off | issue.history | ok | 3 | 30 | 237.25 | 736.2 | 823.68 | 15.08 | 0 | 0 |
| session | postgres | medium | 1 | on | page.bootstrap | ok | 1 | 1 | 735.03 | 735.03 | 735.03 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 50 | off | apikey.issue.list | ok | 3 | 4 | 5.86 | 732.78 | 732.78 | 2 | 0 | 0 |
| mixed | postgres | small | 200 | on | account.settings | ok | 3 | 7 | 81.78 | 731.67 | 731.67 | 3.56 | 0 | 0 |
| session | sqlite | small | 50 | on | search | ok | 3 | 3 | 503.97 | 731.58 | 731.58 | 1.5 | 0 | 0 |
| comments | postgres | medium | burst | off | issue.detail | ok | 3 | 201 | 314.09 | 730.97 | 845 | 101.63 | 170 | 0 |
| mixed | sqlite | small | 200 | on | project.detail | ok | 3 | 14 | 296.37 | 729.76 | 729.76 | 7.04 | 0 | 0 |
| integrations | mysql | small | 1 | off | workflow.run | ok | 1 | 1 | 728.58 | 728.58 | 728.58 | 0.5 | 0 | 0 |
| search | mysql | medium | 1 | on | search | ok | 3 | 2 | 587.13 | 721.37 | 721.37 | 1 | 0 | 0 |
| comments | postgres | medium | burst | on | issue.detail | ok | 3 | 204 | 229.47 | 719.5 | 1070.19 | 103.02 | 174 | 0 |
| mixed | sqlite | small | 200 | on | apikey.issue.list | ok | 3 | 13 | 351.07 | 719.24 | 719.24 | 6.54 | 0 | 0 |
| documents-api | postgres | medium | 200 | off | issue.detail | ok | 3 | 18 | 252.7 | 718.36 | 745.28 | 9.11 | 18 | 0 |
| comments | sqlite | medium | 10 | off | search | ok | 2 | 2 | 666.31 | 718.27 | 718.27 | 1 | 0 | 0 |
| mixed | sqlite | small | 50 | on | admin.webhooks | ok | 2 | 1 | 717.74 | 717.74 | 717.74 | 0.5 | 0 | 0 |
| mixed | mysql | small | 50 | off | notifications | ok | 3 | 5 | 14.33 | 716.44 | 716.44 | 2.51 | 0 | 0 |
| comments | sqlite | small | 50 | off | notifications | ok | 3 | 19 | 10.23 | 715.42 | 715.42 | 9.52 | 0 | 0 |
| mixed | postgres | medium | 50 | on | project.detail | ok | 3 | 2 | 112.25 | 704.14 | 704.14 | 1 | 0 | 0 |
| issues | sqlite | medium | 10 | off | issue.list | ok | 3 | 7 | 150.18 | 699.31 | 699.31 | 3.51 | 0 | 0 |
| documents-api | sqlite | medium | 10 | on | document.delete | ok | 3 | 2 | 474.44 | 698.93 | 698.93 | 1 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 200 | on | project.list | ok | 3 | 69 | 215.57 | 698.46 | 888.97 | 34.64 | 0 | 0 |
| realtime | postgres | small | 10 | off | project.update | ok | 3 | 3 | 607.83 | 698.22 | 698.22 | 1.5 | 0 | 0 |
| projects | postgres | medium | 50 | on | project.list | ok | 3 | 33 | 228.4 | 695.68 | 2081.75 | 16.56 | 0 | 0 |
| issues | sqlite | medium | 200 | on | page.bootstrap | ok | 3 | 17 | 31.67 | 694.77 | 694.77 | 8.55 | 12 | 0 |
| integrations | postgres | small | 10 | off | workflow.runs | ok | 3 | 11 | 18.86 | 692.25 | 692.25 | 5.51 | 0 | 0 |
| comments | mysql | small | 10 | off | search | ok | 3 | 2 | 631.68 | 691.01 | 691.01 | 1 | 0 | 0 |
| projects | sqlite | small | 1 | on | project.update | ok | 1 | 1 | 690.26 | 690.26 | 690.26 | 0.5 | 0 | 0 |
| documents-api | sqlite | medium | 50 | on | issue.detail | ok | 3 | 5 | 248.21 | 690.26 | 690.26 | 2.51 | 5 | 0 |
| documents-api | postgres | medium | 1 | on | document.create | ok | 1 | 1 | 689.57 | 689.57 | 689.57 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 200 | on | admin.oauth-apps | ok | 3 | 5 | 171.64 | 689.41 | 689.41 | 2.51 | 0 | 0 |
| projects | sqlite | small | 50 | off | issue.list | ok | 3 | 30 | 11.12 | 689.12 | 727.88 | 15.02 | 0 | 0 |
| mixed | mysql | small | 10 | off | view.delete | ok | 1 | 1 | 687.4 | 687.4 | 687.4 | 0.5 | 0 | 0 |
| issues | sqlite | medium | 1 | on | search | ok | 3 | 1 | 686.25 | 686.25 | 686.25 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 50 | on | project.list | ok | 3 | 17 | 233.06 | 685.42 | 685.42 | 8.58 | 0 | 0 |
| search | sqlite | small | 50 | on | search | ok | 3 | 132 | 114.38 | 683 | 780.76 | 66.09 | 0 | 0 |
| issues | sqlite | medium | 10 | on | search | ok | 3 | 2 | 296.45 | 682.06 | 682.06 | 1 | 0 | 0 |
| issues | postgres | small | burst | off | issue.detail | ok | 3 | 139 | 222.96 | 681.9 | 780.1 | 69.88 | 0 | 0 |
| issues | mysql | small | 10 | off | search | ok | 3 | 3 | 613.64 | 680.85 | 680.85 | 1.5 | 0 | 0 |
| api-sdk-mcp | mysql | medium | 1 | on | search | ok | 2 | 1 | 569.09 | 679.15 | 679.15 | 0.5 | 0 | 0 |
| comments | postgres | medium | 200 | on | sync.changes | ok | 3 | 52 | 237.44 | 676.42 | 823.19 | 26.24 | 0 | 0 |
| mixed | sqlite | small | 200 | on | project.list | ok | 3 | 13 | 371.78 | 676.24 | 676.24 | 6.53 | 0 | 0 |
| inbox | sqlite | small | 50 | off | notifications | ok | 3 | 97 | 0.66 | 675.34 | 785.67 | 48.59 | 0 | 0 |
| inbox | sqlite | small | 50 | off | sync.changes | ok | 3 | 33 | 0.82 | 675.07 | 703.55 | 16.53 | 0 | 0 |
| issues | postgres | small | burst | on | page.bootstrap | ok | 3 | 29 | 329.87 | 673.55 | 854.7 | 14.65 | 11 | 0 |
| search | postgres | medium | 1 | on | search | ok | 3 | 1 | 670.66 | 670.66 | 670.66 | 0.5 | 0 | 0 |
| projects | sqlite | small | 50 | off | notifications | ok | 3 | 20 | 5.26 | 669.33 | 785.61 | 10.02 | 0 | 0 |
| session | postgres | small | 200 | on | document.detail | ok | 3 | 47 | 403.1 | 667.21 | 697.16 | 23.62 | 11 | 0 |
| mixed | sqlite | small | 50 | on | search | ok | 3 | 5 | 121 | 666.58 | 666.58 | 2.5 | 0 | 0 |
| projects | postgres | small | 200 | on | issue.groups | ok | 3 | 68 | 113.89 | 666.5 | 752.43 | 34.19 | 0 | 0 |
| mixed | sqlite | medium | 10 | on | workflow.runs | ok | 1 | 1 | 662.5 | 662.5 | 662.5 | 0.5 | 0 | 0 |
| mixed | mysql | medium | 1 | on | page.bootstrap | ok | 1 | 1 | 662.39 | 662.39 | 662.39 | 0.5 | 0 | 0 |
| issues | postgres | medium | 50 | on | page.bootstrap | ok | 3 | 5 | 193.23 | 659.76 | 659.76 | 2.51 | 2 | 0 |
| issues | postgres | medium | 10 | on | search | ok | 3 | 3 | 643.34 | 658.96 | 658.96 | 1.5 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 50 | on | notifications | ok | 3 | 15 | 90.76 | 658.8 | 658.8 | 7.56 | 0 | 0 |
| integrations | postgres | small | 10 | off | search | ok | 3 | 2 | 504.63 | 657.76 | 657.76 | 1 | 0 | 0 |
| mixed | mysql | small | 50 | off | project.detail | ok | 3 | 3 | 22.45 | 651.51 | 651.51 | 1.51 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 200 | on | notifications | ok | 3 | 59 | 222.68 | 650.72 | 721.23 | 29.62 | 0 | 0 |
| integrations | sqlite | small | 10 | off | workflow.runs | ok | 3 | 10 | 143.81 | 649.09 | 649.09 | 5 | 0 | 0 |
| session | postgres | medium | 10 | on | search | ok | 3 | 1 | 595.91 | 644.68 | 644.68 | 0.5 | 0 | 0 |
| mixed | postgres | small | 50 | off | admin.oauth-apps | ok | 3 | 1 | 200.63 | 644.39 | 644.39 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 50 | off | sync.changes | ok | 3 | 5 | 14.41 | 644.32 | 644.32 | 2.5 | 0 | 0 |
| realtime | sqlite | small | 50 | off | project.update | ok | 3 | 16 | 432.64 | 643.7 | 643.7 | 8.02 | 0 | 0 |
| comments | sqlite | medium | 50 | on | issue.detail | ok | 3 | 54 | 131.37 | 642.22 | 1005.56 | 27.06 | 39 | 0 |
| realtime | sqlite | small | 200 | on | sync.changes | ok | 3 | 57 | 232.5 | 642.09 | 667.98 | 28.62 | 4 | 0 |
| inbox | sqlite | small | 50 | off | issue.detail | ok | 3 | 21 | 0.89 | 641.92 | 695.29 | 10.52 | 0 | 0 |
| search | sqlite | small | 10 | off | issue.list | ok | 3 | 2 | 521.77 | 641.67 | 641.67 | 1 | 0 | 0 |
| inbox | mysql | small | 10 | off | search | ok | 3 | 3 | 551.09 | 640.82 | 640.82 | 1.5 | 0 | 0 |
| mixed | postgres | small | 200 | on | team.settings | ok | 3 | 5 | 324.76 | 639.94 | 639.94 | 2.51 | 0 | 0 |
| realtime | postgres | small | 50 | on | notifications | ok | 3 | 11 | 21.98 | 638.5 | 638.5 | 5.52 | 0 | 0 |
| issues | postgres | small | burst | off | issue.groups | ok | 3 | 58 | 210.5 | 637.06 | 694.03 | 29.19 | 0 | 0 |
| projects | postgres | small | 50 | on | project.list | ok | 3 | 40 | 42.56 | 636.46 | 719.21 | 20.07 | 0 | 0 |
| session | sqlite | medium | 50 | off | project.list | ok | 3 | 12 | 29.13 | 635.86 | 635.86 | 6.02 | 0 | 0 |
| api-sdk-mcp | postgres | small | 200 | on | document.detail | ok | 3 | 69 | 384 | 634.5 | 710.41 | 35 | 0 | 0 |
| issues | mysql | small | 50 | off | sync.changes | ok | 3 | 12 | 45.41 | 634.11 | 634.11 | 6.03 | 0 | 0 |
| session | postgres | small | 50 | off | search | ok | 3 | 3 | 561.08 | 633 | 633 | 1.5 | 0 | 0 |
| mixed | postgres | small | 10 | off | view.delete | ok | 1 | 1 | 632.14 | 632.14 | 632.14 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 50 | on | issue.list | ok | 3 | 28 | 126.97 | 631.52 | 681.44 | 14.04 | 0 | 0 |
| documents-api | sqlite | small | 50 | off | sync.changes | ok | 3 | 13 | 191.85 | 625.42 | 625.42 | 6.51 | 0 | 0 |
| projects | postgres | small | 200 | on | notifications | ok | 3 | 44 | 85.46 | 624.9 | 927.46 | 22.11 | 0 | 0 |
| comments | postgres | medium | 1 | on | search | ok | 1 | 1 | 623.76 | 623.76 | 623.76 | 0.5 | 0 | 0 |
| integrations | sqlite | small | 10 | on | workflow.run | ok | 2 | 2 | 507.32 | 623.5 | 623.5 | 1 | 0 | 0 |
| session | mysql | small | 1 | on | page.bootstrap | ok | 3 | 1 | 622.08 | 622.08 | 622.08 | 0.5 | 0 | 0 |
| session | sqlite | medium | 10 | on | page.bootstrap | ok | 3 | 16 | 71.22 | 621.15 | 621.15 | 8.02 | 5 | 0 |
| session | postgres | medium | 50 | off | issue.list | ok | 3 | 26 | 257.97 | 619.32 | 675.83 | 13.18 | 0 | 0 |
| realtime | sqlite | small | 50 | off | document.update | ok | 3 | 23 | 376.91 | 617.39 | 622.87 | 11.52 | 19 | 0 |
| realtime | sqlite | small | burst | on | sync.changes | ok | 3 | 101 | 220.69 | 616.25 | 1040.34 | 50.76 | 41 | 0 |
| mixed | postgres | small | burst | on | issue.detail | ok | 3 | 213 | 227.34 | 615.34 | 811.32 | 107.1 | 18 | 0 |
| mixed | sqlite | small | 50 | on | document.create | ok | 2 | 1 | 613.88 | 614.93 | 614.93 | 0.5 | 0 | 0 |
| session | mysql | small | 10 | off | search | ok | 3 | 2 | 536.04 | 611.96 | 611.96 | 1 | 0 | 0 |
| mixed | mysql | small | 50 | off | team.settings | ok | 3 | 1 | 278.53 | 611.65 | 611.65 | 0.5 | 0 | 0 |
| search | sqlite | medium | 1 | on | search | ok | 3 | 2 | 185.03 | 611.27 | 611.27 | 1 | 0 | 0 |
| mixed | postgres | medium | 1 | on | search | ok | 3 | 1 | 611.07 | 611.07 | 611.07 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 200 | on | notifications | ok | 3 | 25 | 200.81 | 610.41 | 658.46 | 12.55 | 0 | 0 |
| projects | postgres | small | burst | on | issue.detail | ok | 3 | 11 | 182.5 | 609.61 | 609.61 | 5.54 | 0 | 0 |
| mixed | postgres | small | 200 | on | admin.api-keys | ok | 3 | 5 | 74.62 | 607.54 | 607.54 | 2.54 | 0 | 0 |
| realtime | postgres | small | 10 | off | issue.comment | ok | 3 | 9 | 59.61 | 605.95 | 605.95 | 4.51 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 1 | on | search | ok | 2 | 1 | 604.96 | 604.96 | 604.96 | 0.5 | 0 | 0 |
| projects | postgres | small | 200 | on | issue.detail | ok | 3 | 12 | 155.77 | 603.94 | 603.94 | 6.03 | 0 | 0 |
| session | sqlite | medium | 50 | off | document.detail | ok | 3 | 14 | 41.79 | 603.92 | 603.92 | 7.02 | 0 | 0 |
| comments | sqlite | medium | 10 | off | sync.changes | ok | 3 | 7 | 1.12 | 602.84 | 602.84 | 3.51 | 0 | 0 |
| session | postgres | small | 50 | off | issue.list | ok | 3 | 33 | 14.46 | 601.19 | 689.44 | 16.55 | 0 | 0 |
| comments | postgres | medium | 10 | on | search | ok | 3 | 3 | 591.35 | 601.07 | 601.07 | 1.5 | 0 | 0 |
| session | postgres | small | 50 | on | document.detail | ok | 3 | 11 | 250.19 | 600.97 | 600.97 | 5.53 | 3 | 0 |
| integrations | sqlite | small | 50 | on | search | ok | 3 | 3 | 210.5 | 600.66 | 600.66 | 1.5 | 0 | 0 |
| inbox | sqlite | small | 50 | on | search | ok | 3 | 7 | 14.53 | 598.97 | 598.97 | 3.52 | 0 | 0 |
| comments | postgres | small | burst | off | issue.detail | ok | 3 | 304 | 111.74 | 598.96 | 2015.29 | 152.97 | 0 | 0 |
| session | postgres | small | burst | on | document.detail | ok | 3 | 74 | 375.5 | 598.25 | 687.42 | 37.24 | 22 | 0 |
| realtime | sqlite | small | 50 | on | issue.update | ok | 3 | 44 | 45.79 | 596.61 | 654.92 | 22.04 | 0 | 0 |
| issues | postgres | small | 200 | off | issue.groups | ok | 3 | 41 | 245.04 | 595.39 | 806.95 | 20.6 | 0 | 0 |
| documents-api | postgres | medium | 1 | on | search | ok | 1 | 1 | 594.89 | 594.89 | 594.89 | 0.5 | 0 | 0 |
| mixed | postgres | small | burst | on | team.settings | ok | 3 | 9 | 271.83 | 594.7 | 594.7 | 4.56 | 3 | 0 |
| documents-api | sqlite | medium | 50 | off | issue.detail | ok | 3 | 6 | 89.77 | 594.36 | 594.36 | 3.01 | 6 | 0 |
| mixed | postgres | small | burst | on | issue.list | ok | 3 | 162 | 228.01 | 593.53 | 866.94 | 81.48 | 14 | 0 |
| inbox | postgres | medium | 50 | on | issue.list | ok | 3 | 23 | 190.02 | 591.76 | 635.9 | 11.54 | 0 | 0 |
| api-sdk-mcp | postgres | small | 200 | on | sync.changes | ok | 3 | 44 | 258.48 | 590.39 | 687.89 | 22.1 | 0 | 0 |
| mixed | mysql | medium | 1 | on | workflow.runs | ok | 1 | 1 | 590.25 | 590.25 | 590.25 | 0.5 | 0 | 0 |
| mixed | postgres | small | 200 | on | apikey.issue.list | ok | 3 | 18 | 179.7 | 589.28 | 589.28 | 9.15 | 0 | 0 |
| mixed | postgres | small | burst | on | issue.history | ok | 3 | 43 | 187.86 | 588.91 | 623.34 | 21.62 | 2 | 0 |
| issues | sqlite | medium | 50 | off | issue.history | ok | 3 | 4 | 333.96 | 587.36 | 587.36 | 2.01 | 3 | 0 |
| mixed | postgres | medium | 50 | off | project.detail | ok | 2 | 1 | 386.32 | 586.57 | 586.57 | 0.5 | 0 | 0 |
| issues | sqlite | medium | 10 | off | issue.detail | ok | 3 | 4 | 55.38 | 585.47 | 585.47 | 2.01 | 3 | 0 |
| mixed | postgres | small | 10 | off | issue.list | ok | 3 | 7 | 11.21 | 585.39 | 585.39 | 3.51 | 0 | 0 |
| mixed | mysql | small | 10 | off | issue.detail | ok | 3 | 11 | 14.54 | 585.26 | 585.26 | 5.51 | 0 | 0 |
| mixed | postgres | medium | 50 | on | apikey.issue.list | ok | 3 | 4 | 75.31 | 584.38 | 584.38 | 2.01 | 0 | 0 |
| mixed | sqlite | medium | 10 | on | search | ok | 2 | 2 | 301.49 | 584.23 | 584.23 | 1 | 0 | 0 |
| projects | mysql | small | 10 | on | project.update | ok | 3 | 5 | 583.02 | 583.02 | 583.02 | 2.51 | 0 | 0 |
| realtime | postgres | medium | 10 | on | project.update | ok | 3 | 3 | 216.79 | 581.37 | 581.37 | 1.5 | 0 | 0 |
| mixed | sqlite | small | 10 | on | document.create | ok | 1 | 1 | 581.03 | 581.03 | 581.03 | 0.5 | 0 | 0 |
| issues | mysql | small | 50 | off | issue.list | ok | 3 | 48 | 30.44 | 578.68 | 684.46 | 24.1 | 0 | 0 |
| projects | mysql | small | 10 | off | project.detail | ok | 3 | 8 | 7.2 | 577.93 | 577.93 | 4.01 | 0 | 0 |
| mixed | postgres | small | burst | on | apikey.issue.list | ok | 3 | 29 | 212.96 | 577.59 | 723.19 | 14.58 | 3 | 0 |
| mixed | mysql | medium | 10 | off | document.detail | ok | 1 | 1 | 577.54 | 577.54 | 577.54 | 0.5 | 0 | 0 |
| projects | mysql | small | 10 | off | issue.groups | ok | 3 | 6 | 13.7 | 576.53 | 576.53 | 3.01 | 0 | 0 |
| mixed | mysql | small | 10 | off | workflow.runs | ok | 2 | 1 | 576.38 | 576.38 | 576.38 | 0.5 | 0 | 0 |
| session | sqlite | small | 1 | on | page.bootstrap | ok | 3 | 2 | 144.75 | 575.96 | 575.96 | 1 | 0 | 0 |
| mixed | sqlite | small | 50 | off | notifications | ok | 3 | 8 | 11.4 | 575.89 | 575.89 | 4.01 | 0 | 0 |
| session | sqlite | small | 50 | on | issue.list | ok | 3 | 27 | 104.34 | 574.98 | 574.98 | 13.57 | 0 | 0 |
| integrations | postgres | medium | burst | on | issue.detail | ok | 3 | 4 | 321.68 | 574.72 | 574.72 | 2.02 | 4 | 0 |
| documents-api | sqlite | medium | 10 | on | issue.list | ok | 3 | 5 | 218.19 | 573.58 | 573.58 | 2.5 | 0 | 0 |
| session | postgres | medium | burst | off | notifications | ok | 3 | 46 | 63.1 | 571.61 | 682.95 | 23.63 | 0 | 0 |
| mixed | sqlite | small | 50 | off | project.detail | ok | 3 | 4 | 557.95 | 571.23 | 571.23 | 2 | 0 | 0 |
| realtime | postgres | small | 10 | off | sync.changes | ok | 3 | 4 | 17.16 | 569.86 | 569.86 | 2.01 | 0 | 0 |
| projects | postgres | small | 50 | on | project.detail | ok | 3 | 36 | 32.62 | 569.42 | 633.08 | 18.06 | 0 | 0 |
| documents-api | postgres | medium | 1 | on | document.delete | ok | 1 | 1 | 568.95 | 568.95 | 568.95 | 0.5 | 0 | 0 |
| integrations | sqlite | small | 10 | on | workflow.runs | ok | 3 | 10 | 72.33 | 568.15 | 568.15 | 5.01 | 0 | 0 |
| inbox | postgres | small | burst | on | sync.changes | ok | 3 | 295 | 228.5 | 567.8 | 663.11 | 148.42 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 10 | off | search | ok | 3 | 3 | 444.35 | 567.35 | 567.35 | 1.5 | 0 | 0 |
| mixed | postgres | small | 200 | on | issue.list | ok | 3 | 104 | 204.08 | 567 | 600.8 | 52.87 | 0 | 0 |
| issues | mysql | small | 50 | off | issue.groups | ok | 3 | 21 | 27.5 | 566.56 | 631.08 | 10.54 | 0 | 0 |
| issues | postgres | small | 10 | off | search | ok | 3 | 2 | 463.92 | 565.99 | 565.99 | 1 | 0 | 0 |
| api-sdk-mcp | postgres | small | 200 | on | project.list | ok | 3 | 67 | 288.97 | 562.81 | 656.48 | 33.68 | 0 | 0 |
| mixed | postgres | small | 50 | off | issue.groups | ok | 3 | 3 | 273.92 | 560.94 | 560.94 | 1.5 | 0 | 0 |
| documents-api | postgres | small | 10 | off | issue.list | ok | 2 | 1 | 23.12 | 558.74 | 558.74 | 0.5 | 0 | 0 |
| mixed | mysql | small | 10 | on | workflow.runs | ok | 1 | 1 | 556.84 | 556.84 | 556.84 | 0.5 | 0 | 0 |
| mixed | postgres | small | 200 | on | notifications | ok | 3 | 21 | 172.81 | 556.84 | 672.45 | 10.68 | 0 | 0 |
| search | sqlite | small | 50 | on | sync.changes | ok | 3 | 9 | 5.82 | 555.6 | 555.6 | 4.51 | 0 | 0 |
| realtime | sqlite | small | 200 | on | document.update | ok | 3 | 45 | 144.31 | 555.38 | 24401.82 | 22.59 | 45 | 0 |
| realtime | postgres | small | 10 | off | issue.detail | ok | 3 | 5 | 8.49 | 555.13 | 555.13 | 2.51 | 0 | 0 |
| issues | postgres | small | 200 | on | sync.changes | ok | 3 | 45 | 149.25 | 553.1 | 891.04 | 22.61 | 0 | 0 |
| realtime | postgres | small | 50 | off | issue.detail | ok | 3 | 44 | 30.41 | 552.72 | 1313.29 | 22.07 | 0 | 0 |
| mixed | mysql | medium | 10 | off | sync.changes | ok | 3 | 1 | 25.14 | 552.22 | 552.22 | 0.5 | 0 | 0 |
| mixed | postgres | small | 10 | on | view.create | ok | 2 | 1 | 551.84 | 551.84 | 551.84 | 0.5 | 0 | 0 |
| issues | postgres | small | 10 | off | issue.list | ok | 3 | 11 | 20.66 | 550.91 | 550.91 | 5.51 | 0 | 0 |
| mixed | postgres | small | 10 | on | issue.create | ok | 1 | 1 | 550.68 | 550.68 | 550.68 | 0.5 | 0 | 0 |
| realtime | sqlite | small | 50 | on | issue.comment | ok | 3 | 21 | 149.2 | 549.24 | 574.57 | 10.53 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 50 | on | issue.list | ok | 3 | 25 | 347.98 | 548.4 | 617.5 | 12.61 | 0 | 0 |
| documents-api | postgres | small | 50 | off | sync.changes | ok | 3 | 8 | 37.13 | 547.64 | 547.64 | 4.01 | 0 | 0 |
| integrations | postgres | medium | 200 | off | issue.detail | ok | 3 | 5 | 378.54 | 546.91 | 546.91 | 2.52 | 5 | 0 |
| mixed | postgres | medium | 10 | on | issue.delete.create | ok | 1 | 1 | 546.42 | 546.42 | 546.42 | 0.5 | 0 | 0 |
| mixed | postgres | small | burst | on | issue.groups | ok | 3 | 23 | 181.85 | 544.97 | 692.91 | 11.57 | 0 | 0 |
| projects | mysql | small | 1 | off | project.update | ok | 1 | 1 | 543.98 | 543.98 | 543.98 | 0.5 | 0 | 0 |
| projects | postgres | small | burst | on | notifications | ok | 3 | 67 | 196.52 | 541.18 | 743.29 | 33.71 | 0 | 0 |
| mixed | postgres | small | 10 | off | issue.detail | ok | 3 | 7 | 11.29 | 540.39 | 540.39 | 3.51 | 0 | 0 |
| realtime | sqlite | medium | burst | on | notifications | ok | 3 | 90 | 225.17 | 537.23 | 631.6 | 45.29 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 50 | on | issue.detail | ok | 3 | 11 | 348.3 | 536.43 | 536.43 | 5.55 | 4 | 0 |
| issues | mysql | small | 50 | off | issue.history | ok | 3 | 16 | 18.18 | 535.53 | 535.53 | 8.04 | 0 | 0 |
| mixed | postgres | medium | 50 | on | project.list | ok | 3 | 5 | 125.23 | 534.53 | 534.53 | 2.51 | 0 | 0 |
| session | postgres | medium | 50 | on | document.detail | ok | 3 | 18 | 197.27 | 534.02 | 548.7 | 9.04 | 0 | 0 |
| issues | postgres | small | 10 | off | page.bootstrap | ok | 3 | 1 | 133.84 | 533.96 | 533.96 | 0.5 | 0 | 0 |
| projects | postgres | small | burst | on | project.detail | ok | 3 | 197 | 218.08 | 533.94 | 1972.15 | 99.19 | 37 | 0 |
| realtime | sqlite | small | 200 | on | issue.detail | ok | 3 | 167 | 195.02 | 532.19 | 729.1 | 83.82 | 0 | 0 |
| integrations | postgres | small | 10 | on | admin.webhooks | ok | 3 | 11 | 81.82 | 530.47 | 530.47 | 5.51 | 0 | 0 |
| mixed | postgres | small | 200 | on | loop.settings | ok | 3 | 3 | 173.1 | 530.17 | 530.17 | 1.53 | 0 | 0 |
| documents-api | postgres | small | 50 | on | document.detail | ok | 3 | 77 | 60.75 | 528.41 | 610.16 | 38.83 | 0 | 0 |
| mixed | postgres | medium | 50 | on | issue.detail | ok | 3 | 20 | 246.32 | 526.94 | 666.96 | 10.22 | 16 | 0 |
| api-sdk-mcp | postgres | medium | 50 | on | apikey.issue.list | ok | 3 | 26 | 241.1 | 526.94 | 532.79 | 13.12 | 0 | 0 |
| mixed | sqlite | small | 200 | on | account.settings | ok | 3 | 9 | 208.21 | 526.75 | 526.75 | 4.53 | 0 | 0 |
| integrations | postgres | medium | 10 | off | issue.list | ok | 3 | 2 | 358.98 | 524.65 | 524.65 | 1 | 0 | 0 |
| integrations | postgres | medium | 50 | on | project.list | ok | 3 | 6 | 276.02 | 523.72 | 523.72 | 3.04 | 0 | 0 |
| api-sdk-mcp | postgres | small | 200 | on | apikey.issue.list | ok | 3 | 151 | 257.8 | 523.52 | 630.87 | 75.92 | 0 | 0 |
| documents-api | sqlite | medium | 10 | off | document.detail | ok | 3 | 16 | 212.7 | 522.87 | 522.87 | 8.01 | 0 | 0 |
| session | postgres | small | 200 | on | sync.changes | ok | 3 | 137 | 275.11 | 522.23 | 581.38 | 68.91 | 0 | 0 |
| issues | postgres | small | 50 | off | issue.delete | ok | 3 | 2 | 356.61 | 520.46 | 520.46 | 1 | 0 | 0 |
| session | postgres | small | burst | on | sync.changes | ok | 3 | 184 | 297.52 | 519.9 | 685.85 | 92.59 | 0 | 0 |
| issues | sqlite | medium | 50 | off | issue.delete | ok | 2 | 1 | 517.33 | 517.33 | 517.33 | 0.5 | 0 | 0 |
| mixed | postgres | medium | 50 | on | loop.list | ok | 3 | 2 | 205.72 | 515.58 | 515.58 | 1 | 0 | 0 |
| session | postgres | small | burst | on | project.list | ok | 3 | 70 | 283.21 | 515.26 | 627.37 | 35.24 | 5 | 0 |
| mixed | postgres | small | 200 | on | issue.detail | ok | 3 | 125 | 169.41 | 514.71 | 567.8 | 63.6 | 0 | 0 |
| comments | sqlite | medium | 50 | off | notifications | ok | 3 | 8 | 191.63 | 512.98 | 512.98 | 4.03 | 0 | 0 |
| documents-api | postgres | small | 50 | off | issue.detail | ok | 3 | 10 | 24.08 | 511.78 | 511.78 | 5.01 | 0 | 0 |
| mixed | mysql | small | 10 | on | issue.create | ok | 1 | 1 | 511.16 | 511.16 | 511.16 | 0.5 | 0 | 0 |
| mixed | postgres | medium | 10 | off | notifications | ok | 3 | 3 | 15.33 | 511 | 511 | 1.52 | 0 | 0 |
| realtime | sqlite | medium | burst | off | notifications | ok | 3 | 54 | 209.9 | 510.89 | 545.31 | 27.29 | 0 | 0 |
| integrations | mysql | small | 10 | on | admin.webhooks | ok | 3 | 10 | 80.12 | 509.95 | 509.95 | 5.01 | 0 | 0 |
| mixed | sqlite | small | 50 | on | issue.detail | ok | 3 | 44 | 131.47 | 509.56 | 645.42 | 22.03 | 0 | 0 |
| realtime | postgres | small | 50 | on | sync.changes | ok | 3 | 16 | 58.62 | 509.35 | 509.35 | 8.02 | 0 | 0 |
| mixed | postgres | small | 10 | off | loop.list | ok | 1 | 1 | 509.3 | 509.3 | 509.3 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 50 | on | sync.changes | ok | 3 | 6 | 297.67 | 508.13 | 508.13 | 3.1 | 0 | 0 |
| session | postgres | medium | 200 | off | notifications | ok | 3 | 38 | 90.02 | 508.07 | 587.1 | 19.14 | 0 | 0 |
| comments | sqlite | small | 200 | on | search | ok | 3 | 24 | 85.89 | 507.53 | 768.43 | 12.05 | 0 | 0 |
| mixed | postgres | small | 50 | off | apikey.issue.list | ok | 3 | 3 | 41.34 | 507.35 | 507.35 | 1.5 | 0 | 0 |
| documents-api | sqlite | small | 50 | on | issue.detail | ok | 3 | 7 | 161.44 | 505.57 | 505.57 | 3.51 | 0 | 0 |
| issues | postgres | small | 200 | on | page.bootstrap | ok | 3 | 23 | 333.64 | 505.08 | 609.12 | 11.57 | 4 | 0 |
| mixed | postgres | small | 10 | on | view.delete | ok | 1 | 1 | 503.72 | 503.72 | 503.72 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 50 | on | issue.history | ok | 3 | 9 | 151.12 | 503.7 | 503.7 | 4.51 | 0 | 0 |
| integrations | mysql | medium | 1 | on | workflow.runs | ok | 1 | 1 | 501.66 | 501.66 | 501.66 | 0.5 | 0 | 0 |
| mixed | postgres | small | 10 | on | loop.list | ok | 1 | 2 | 4.15 | 498.54 | 498.54 | 1 | 0 | 0 |
| mixed | sqlite | small | 50 | on | issue.comment | ok | 3 | 4 | 59.31 | 498.39 | 498.39 | 2.01 | 0 | 0 |
| session | sqlite | small | 50 | on | notifications | ok | 3 | 17 | 37.83 | 497.81 | 497.81 | 8.52 | 0 | 0 |
| mixed | sqlite | small | 200 | on | document.delete | ok | 2 | 1 | 497.68 | 497.68 | 497.68 | 0.5 | 0 | 0 |
| inbox | postgres | small | 50 | off | notifications | ok | 3 | 110 | 6.02 | 496.27 | 763.35 | 55.23 | 0 | 0 |
| issues | mysql | small | 50 | off | issue.delete | ok | 3 | 2 | 439.38 | 495.53 | 495.53 | 1.01 | 0 | 0 |
| integrations | mysql | small | 10 | on | workflow.runs | ok | 3 | 10 | 19.07 | 494.67 | 494.67 | 5.01 | 0 | 0 |
| comments | sqlite | medium | 10 | off | issue.detail | ok | 3 | 9 | 6.05 | 494.35 | 494.35 | 4.51 | 9 | 0 |
| integrations | sqlite | small | 50 | on | issue.detail | ok | 3 | 1 | 392.42 | 492.78 | 492.78 | 0.5 | 0 | 0 |
| documents-api | mysql | medium | 1 | on | document.delete | ok | 1 | 1 | 491.78 | 491.78 | 491.78 | 0.5 | 0 | 0 |
| projects | mysql | small | 10 | off | project.update | ok | 3 | 3 | 189.69 | 491.45 | 491.45 | 1.5 | 0 | 0 |
| comments | postgres | small | 200 | off | sync.changes | ok | 3 | 55 | 133.82 | 491.09 | 518.62 | 27.67 | 0 | 0 |
| realtime | sqlite | medium | burst | off | issue.detail | ok | 3 | 241 | 250.81 | 489.9 | 607.83 | 122.64 | 234 | 0 |
| api-sdk-mcp | postgres | small | 10 | off | search | ok | 3 | 6 | 442.76 | 489.55 | 489.55 | 3.01 | 0 | 0 |
| mixed | sqlite | medium | 200 | on | admin.oauth-apps | ok | 3 | 1 | 437.19 | 488.03 | 488.03 | 0.5 | 0 | 0 |
| documents-api | sqlite | medium | 10 | off | document.update | ok | 3 | 8 | 87.69 | 487.28 | 487.28 | 4 | 8 | 0 |
| comments | postgres | small | burst | off | notifications | ok | 3 | 64 | 49.88 | 486.63 | 1943.42 | 32.2 | 0 | 0 |
| projects | postgres | small | burst | on | issue.list | ok | 3 | 123 | 210.37 | 486.38 | 604.05 | 61.93 | 8 | 0 |
| search | sqlite | small | 50 | on | document.detail | ok | 3 | 24 | 11.61 | 484.83 | 632.44 | 12.02 | 0 | 0 |
| issues | mysql | small | 10 | off | issue.detail | ok | 3 | 11 | 7.27 | 484.55 | 484.55 | 5.51 | 0 | 0 |
| issues | postgres | medium | 50 | off | issue.detail | ok | 3 | 26 | 107.83 | 482.64 | 541.33 | 13.06 | 18 | 0 |
| api-sdk-mcp | sqlite | small | burst | on | apikey.issue.list | ok | 3 | 122 | 15.42 | 482.36 | 1369.53 | 62.13 | 0 | 0 |
| mixed | sqlite | small | 10 | on | label.delete | ok | 1 | 1 | 482.25 | 482.25 | 482.25 | 0.5 | 0 | 0 |
| inbox | postgres | small | burst | on | issue.list | ok | 3 | 151 | 224.94 | 481.32 | 553.5 | 75.95 | 0 | 0 |
| mixed | sqlite | small | 10 | on | issue.update | ok | 3 | 4 | 18.24 | 477.24 | 477.24 | 2 | 0 | 0 |
| mixed | mysql | small | 10 | off | issue.list | ok | 3 | 7 | 25.09 | 476.12 | 476.12 | 3.51 | 0 | 0 |
| realtime | sqlite | small | burst | on | document.update | ok | 3 | 75 | 137.14 | 476.01 | 25090.87 | 37.7 | 74 | 0 |
| issues | postgres | small | 50 | on | page.bootstrap | ok | 3 | 8 | 208.94 | 474.93 | 474.93 | 4.02 | 0 | 0 |
| realtime | postgres | medium | burst | on | document.update | ok | 3 | 90 | 95.89 | 474.89 | 2586.93 | 45.46 | 90 | 0 |
| session | postgres | small | 10 | off | search | ok | 3 | 1 | 434.67 | 474.67 | 474.67 | 0.5 | 0 | 0 |
| inbox | sqlite | small | burst | on | issue.list | ok | 3 | 171 | 157.24 | 471.6 | 525.33 | 85.96 | 0 | 0 |
| projects | postgres | small | burst | on | issue.groups | ok | 3 | 108 | 180.15 | 470.52 | 611 | 54.38 | 2 | 0 |
| documents-api | sqlite | small | 50 | on | document.detail | ok | 3 | 63 | 106.34 | 468.49 | 563.58 | 31.62 | 0 | 0 |
| mixed | sqlite | small | 200 | on | document.detail | ok | 3 | 7 | 266.17 | 465.86 | 465.86 | 3.52 | 1 | 0 |
| integrations | postgres | small | 50 | on | search | ok | 3 | 9 | 214.61 | 465.33 | 465.33 | 4.51 | 0 | 0 |
| integrations | sqlite | small | 1 | on | workflow.runs | ok | 1 | 2 | 22.78 | 464.73 | 464.73 | 1 | 0 | 0 |
| session | postgres | small | 200 | on | project.list | ok | 3 | 50 | 257.24 | 463.58 | 610.03 | 25.12 | 3 | 0 |
| inbox | postgres | small | burst | on | issue.detail | ok | 3 | 151 | 156.66 | 463.16 | 618.55 | 75.97 | 0 | 0 |
| mixed | mysql | small | 10 | off | issue.update | ok | 3 | 4 | 37.5 | 461.2 | 461.2 | 2 | 0 | 0 |
| api-sdk-mcp | postgres | small | 200 | on | issue.detail | ok | 3 | 56 | 233.95 | 460.72 | 550.07 | 28.15 | 0 | 0 |
| api-sdk-mcp | postgres | small | 200 | on | issue.list | ok | 3 | 126 | 241.37 | 459.1 | 536.84 | 63.35 | 0 | 0 |
| session | sqlite | medium | 50 | off | search | ok | 3 | 3 | 285.89 | 458.94 | 458.94 | 1.5 | 0 | 0 |
| mixed | sqlite | medium | 10 | on | issue.list | ok | 3 | 9 | 4.19 | 457.58 | 457.58 | 4.5 | 0 | 0 |
| session | postgres | small | 50 | on | issue.list | ok | 3 | 28 | 186.24 | 454.97 | 536.62 | 14.04 | 1 | 0 |
| mixed | mysql | small | 10 | off | page.bootstrap | ok | 1 | 1 | 454.83 | 454.83 | 454.83 | 0.5 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 10 | off | project.list | ok | 3 | 5 | 44.83 | 454.08 | 454.08 | 2.5 | 0 | 0 |
| projects | postgres | small | 50 | on | notifications | ok | 3 | 16 | 7.31 | 453.74 | 453.74 | 8.03 | 0 | 0 |
| comments | postgres | small | 10 | off | search | ok | 3 | 3 | 452.61 | 452.7 | 452.7 | 1.5 | 0 | 0 |
| mixed | sqlite | medium | 10 | on | apikey.create | ok | 1 | 1 | 452.17 | 452.17 | 452.17 | 0.5 | 0 | 0 |
| realtime | sqlite | small | burst | on | issue.detail | ok | 3 | 331 | 202.47 | 450.51 | 553 | 166.37 | 0 | 0 |
| issues | sqlite | medium | 200 | on | sync.changes | ok | 3 | 29 | 25.09 | 449.09 | 540.2 | 14.57 | 0 | 0 |
| mixed | sqlite | medium | burst | on | apikey.issue.list | ok | 3 | 10 | 196.96 | 448.83 | 4171.18 | 5.03 | 0 | 0 |
| issues | sqlite | medium | 10 | off | issue.delete.create | ok | 2 | 1 | 448.8 | 448.8 | 448.8 | 0.5 | 0 | 0 |
| inbox | postgres | small | burst | on | notifications | ok | 3 | 768 | 159.25 | 448.57 | 559 | 386.27 | 0 | 0 |
| realtime | sqlite | medium | burst | on | issue.detail | ok | 3 | 325 | 234.79 | 448.12 | 631.36 | 163.47 | 293 | 0 |
| inbox | sqlite | small | burst | on | issue.detail | ok | 3 | 177 | 173.54 | 443.76 | 622.82 | 88.97 | 0 | 0 |
| session | sqlite | small | 50 | on | sync.changes | ok | 3 | 37 | 137.48 | 441.04 | 456.23 | 18.59 | 0 | 0 |
| issues | postgres | small | 10 | off | issue.detail | ok | 3 | 9 | 11.7 | 438.94 | 438.94 | 4.51 | 0 | 0 |
| search | postgres | medium | 50 | off | sync.changes | ok | 2 | 3 | 265.89 | 437.7 | 437.7 | 1.53 | 0 | 0 |
| documents-api | postgres | small | 50 | off | issue.list | ok | 3 | 9 | 29.57 | 435.5 | 435.5 | 4.51 | 0 | 0 |
| mixed | postgres | small | 200 | on | issue.history | ok | 3 | 20 | 149.92 | 434.93 | 434.93 | 10.18 | 0 | 0 |
| issues | postgres | medium | 1 | on | issue.delete | ok | 1 | 1 | 434.51 | 434.51 | 434.51 | 0.5 | 0 | 0 |
| issues | sqlite | medium | 10 | on | issue.update | ok | 3 | 5 | 138.16 | 434.13 | 434.13 | 2.5 | 1 | 0 |
| integrations | postgres | medium | burst | off | issue.detail | ok | 2 | 2 | 246.98 | 431.76 | 431.76 | 1.03 | 2 | 0 |
| api-sdk-mcp | sqlite | medium | 10 | on | issue.detail | ok | 3 | 3 | 7.69 | 431.43 | 431.43 | 1.5 | 2 | 0 |
| session | postgres | small | burst | on | issue.list | ok | 3 | 137 | 257.2 | 430.48 | 548.65 | 68.97 | 4 | 0 |
| issues | mysql | small | 50 | off | issue.detail | ok | 3 | 40 | 31.67 | 427.67 | 600.77 | 20.11 | 0 | 0 |
| session | postgres | small | 50 | on | sync.changes | ok | 3 | 32 | 133.52 | 426.56 | 453.6 | 16.1 | 0 | 0 |
| realtime | sqlite | small | 200 | off | issue.comment | ok | 3 | 81 | 260.68 | 426.14 | 471.52 | 40.68 | 0 | 0 |
| session | postgres | small | 10 | off | page.bootstrap | ok | 3 | 17 | 130.62 | 425.93 | 425.93 | 8.52 | 0 | 0 |
| session | postgres | small | burst | on | notifications | ok | 3 | 115 | 224.28 | 425.74 | 627.31 | 57.89 | 0 | 0 |
| session | sqlite | small | 50 | on | project.list | ok | 3 | 15 | 210.13 | 422.39 | 422.39 | 7.52 | 3 | 0 |
| integrations | mysql | small | 10 | off | workflow.run | ok | 3 | 1 | 307.27 | 421.42 | 421.42 | 0.5 | 0 | 0 |
| projects | postgres | medium | 1 | on | project.update | ok | 1 | 1 | 419.82 | 419.82 | 419.82 | 0.5 | 0 | 0 |
| issues | mysql | medium | 1 | on | issue.delete | ok | 1 | 1 | 419.58 | 419.58 | 419.58 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | small | 200 | on | notifications | ok | 3 | 56 | 140.86 | 417.89 | 507.73 | 28.15 | 0 | 0 |
| documents-api | sqlite | medium | 10 | off | search | ok | 3 | 3 | 414.86 | 415.78 | 415.78 | 1.5 | 0 | 0 |
| integrations | sqlite | small | 1 | on | workflow.run | ok | 1 | 1 | 414.34 | 414.34 | 414.34 | 0.5 | 0 | 0 |
| realtime | postgres | medium | 200 | off | sync.changes | ok | 3 | 58 | 108.47 | 412.5 | 417.55 | 29.28 | 0 | 0 |
| session | postgres | medium | 50 | on | sync.changes | ok | 3 | 47 | 42.14 | 412.2 | 493.03 | 23.6 | 0 | 0 |
| realtime | sqlite | small | 200 | on | notifications | ok | 3 | 48 | 192.97 | 411.65 | 560.06 | 24.09 | 0 | 0 |
| issues | postgres | medium | 50 | off | sync.changes | ok | 3 | 8 | 188 | 409.99 | 409.99 | 4.02 | 0 | 0 |
| realtime | sqlite | medium | burst | on | document.update | ok | 3 | 85 | 173.91 | 409.05 | 3060.75 | 42.75 | 85 | 0 |
| mixed | mysql | small | 50 | off | issue.comment | ok | 3 | 5 | 190.91 | 407.52 | 407.52 | 2.52 | 0 | 0 |
| issues | sqlite | small | 50 | on | issue.update | ok | 3 | 27 | 52.12 | 407.18 | 425.88 | 13.52 | 0 | 0 |
| documents-api | postgres | small | 200 | on | issue.detail | ok | 3 | 35 | 167.92 | 406.2 | 585.61 | 17.59 | 0 | 0 |
| integrations | sqlite | small | burst | on | project.list | ok | 3 | 41 | 155.23 | 405.97 | 702.43 | 20.68 | 0 | 0 |
| comments | postgres | medium | burst | off | notifications | ok | 3 | 47 | 233.82 | 405.1 | 835.45 | 23.77 | 0 | 0 |
| documents-api | postgres | small | 50 | on | sync.changes | ok | 3 | 15 | 24.2 | 404.85 | 416.61 | 7.52 | 1 | 0 |
| issues | postgres | small | burst | on | issue.detail | ok | 3 | 210 | 216.73 | 403.73 | 466 | 105.62 | 2 | 0 |
| issues | postgres | small | burst | on | issue.list | ok | 3 | 198 | 192.59 | 403.7 | 516.28 | 99.57 | 2 | 0 |
| projects | postgres | small | 10 | off | project.list | ok | 3 | 9 | 27 | 403.56 | 403.56 | 4.51 | 0 | 0 |
| session | postgres | small | 200 | on | issue.list | ok | 3 | 106 | 233.09 | 403.2 | 494.45 | 53.32 | 1 | 0 |
| mixed | mysql | small | 1 | off | issue.update | ok | 1 | 1 | 400.19 | 400.19 | 400.19 | 0.5 | 0 | 0 |
| realtime | sqlite | small | 200 | off | issue.update | ok | 3 | 119 | 184.03 | 399.73 | 441.87 | 59.77 | 0 | 0 |
| mixed | postgres | small | 10 | off | sync.changes | ok | 2 | 1 | 17.19 | 396.03 | 396.03 | 0.5 | 0 | 0 |
| session | postgres | small | 200 | on | notifications | ok | 3 | 76 | 173.88 | 395.01 | 500.2 | 38.19 | 0 | 0 |
| realtime | sqlite | small | burst | on | notifications | ok | 3 | 106 | 154.16 | 394.66 | 504.22 | 53.3 | 0 | 0 |
| issues | sqlite | medium | 10 | off | issue.groups | ok | 3 | 2 | 98.12 | 393.06 | 393.06 | 1 | 0 | 0 |
| inbox | sqlite | medium | 50 | on | sync.changes | ok | 3 | 41 | 1.23 | 391.75 | 486.42 | 20.57 | 0 | 0 |
| comments | postgres | small | 50 | off | search | ok | 3 | 5 | 355.89 | 389.86 | 389.86 | 2.51 | 0 | 0 |
| comments | postgres | small | burst | on | sync.changes | ok | 3 | 104 | 140.88 | 386.26 | 478.06 | 52.39 | 0 | 0 |
| mixed | sqlite | small | 50 | on | label.delete | ok | 2 | 1 | 384.41 | 384.41 | 384.41 | 0.5 | 0 | 0 |
| issues | sqlite | small | 50 | on | search | ok | 3 | 12 | 38.52 | 384.33 | 384.33 | 6.01 | 0 | 0 |
| session | postgres | medium | 50 | on | page.bootstrap | ok | 3 | 64 | 48.26 | 383.98 | 479.54 | 32.13 | 44 | 0 |
| projects | postgres | medium | 10 | on | issue.groups | ok | 3 | 7 | 214.01 | 383.56 | 383.56 | 3.51 | 0 | 0 |
| mixed | sqlite | medium | 10 | on | issue.update | ok | 3 | 3 | 30.53 | 382.52 | 382.52 | 1.5 | 1 | 0 |
| documents-api | sqlite | small | 10 | on | document.delete | ok | 3 | 2 | 294.66 | 382.36 | 382.36 | 1 | 0 | 0 |
| projects | postgres | small | 10 | off | issue.detail | ok | 2 | 1 | 11.76 | 381.8 | 381.8 | 0.5 | 0 | 0 |
| issues | postgres | small | burst | on | issue.history | ok | 3 | 52 | 208.2 | 378.4 | 433.8 | 26.27 | 0 | 0 |
| issues | postgres | small | burst | on | issue.groups | ok | 3 | 74 | 185.05 | 376.81 | 524.21 | 37.22 | 0 | 0 |
| issues | sqlite | small | 50 | on | issue.delete | ok | 3 | 3 | 236.42 | 375.11 | 375.11 | 1.5 | 0 | 0 |
| integrations | sqlite | medium | 50 | on | issue.detail | ok | 2 | 1 | 374.09 | 374.09 | 374.09 | 0.5 | 1 | 0 |
| inbox | sqlite | medium | 200 | on | notifications | ok | 3 | 383 | 0.47 | 373.89 | 422.16 | 192.74 | 0 | 0 |
| mixed | mysql | small | 10 | on | document.create | ok | 1 | 1 | 372.94 | 372.94 | 372.94 | 0.5 | 0 | 0 |
| realtime | postgres | medium | 10 | on | issue.update | ok | 3 | 17 | 55.02 | 369.98 | 369.98 | 8.52 | 5 | 0 |
| documents-api | sqlite | medium | 10 | off | document.create | ok | 3 | 4 | 218.98 | 368.94 | 368.94 | 2 | 0 | 0 |
| session | sqlite | small | 10 | off | page.bootstrap | ok | 3 | 14 | 111.88 | 368.86 | 368.86 | 7.01 | 0 | 0 |
| session | postgres | small | 50 | on | search | ok | 3 | 6 | 208.76 | 368.49 | 368.49 | 3.01 | 0 | 0 |
| mixed | sqlite | medium | burst | on | workflow.runs | ok | 2 | 3 | 347.21 | 367.36 | 367.36 | 1.51 | 0 | 0 |
| projects | mysql | medium | 1 | on | project.update | ok | 1 | 1 | 366.03 | 366.03 | 366.03 | 0.5 | 0 | 0 |
| mixed | postgres | small | 50 | off | issue.delete.create | ok | 2 | 1 | 364.41 | 364.41 | 364.41 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 50 | on | label.create | ok | 2 | 1 | 362.79 | 362.79 | 362.79 | 0.5 | 0 | 0 |
| realtime | sqlite | small | burst | off | sync.changes | ok | 3 | 144 | 156.91 | 361.48 | 610.74 | 72.44 | 0 | 0 |
| realtime | sqlite | medium | 10 | on | project.update | ok | 3 | 3 | 344.62 | 360.84 | 360.84 | 1.5 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 10 | off | apikey.issue.list | ok | 3 | 9 | 4.44 | 358.18 | 358.18 | 4.5 | 0 | 0 |
| mixed | sqlite | small | burst | on | loop.settings | ok | 2 | 6 | 53.46 | 358.07 | 358.07 | 3.01 | 0 | 0 |
| mixed | sqlite | small | 200 | on | admin.api-keys | ok | 3 | 2 | 121.73 | 357.79 | 357.79 | 1.01 | 0 | 0 |
| search | postgres | small | 50 | on | document.detail | ok | 3 | 12 | 123.1 | 356.78 | 356.78 | 6.01 | 0 | 0 |
| inbox | postgres | small | 50 | off | sync.changes | ok | 3 | 53 | 12.91 | 356 | 802.29 | 26.61 | 0 | 0 |
| mixed | postgres | small | 50 | off | label.delete | ok | 1 | 1 | 355.49 | 355.49 | 355.49 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | 10 | on | admin.api-keys | ok | 1 | 1 | 355.4 | 355.4 | 355.4 | 0.5 | 0 | 0 |
| integrations | sqlite | small | burst | on | notifications | ok | 3 | 47 | 77.15 | 355.02 | 801.59 | 23.8 | 0 | 0 |
| mixed | postgres | small | burst | on | admin.api-keys | ok | 3 | 4 | 179.35 | 354.25 | 354.25 | 2.01 | 0 | 0 |
| mixed | mysql | small | 1 | on | document.create | ok | 1 | 1 | 353.85 | 353.85 | 353.85 | 0.5 | 0 | 0 |
| realtime | sqlite | medium | 50 | on | issue.detail | ok | 3 | 47 | 156.04 | 350.79 | 633.29 | 23.6 | 37 | 0 |
| inbox | sqlite | small | burst | on | notifications | ok | 3 | 887 | 105.11 | 349.02 | 458.93 | 445.86 | 0 | 0 |
| mixed | mysql | small | 10 | on | project.update | ok | 2 | 1 | 348.13 | 348.13 | 348.13 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 10 | on | project.update | ok | 2 | 1 | 346.1 | 346.1 | 346.1 | 0.5 | 0 | 0 |
| search | sqlite | small | burst | on | issue.list | ok | 3 | 43 | 72.75 | 344.96 | 462.82 | 21.59 | 0 | 0 |
| comments | postgres | medium | 200 | on | notifications | ok | 3 | 50 | 114.95 | 343.38 | 353.9 | 25.17 | 0 | 0 |
| mixed | sqlite | small | 200 | on | loop.settings | ok | 3 | 2 | 231.74 | 343.21 | 343.21 | 1 | 0 | 0 |
| inbox | sqlite | medium | 1 | off | search | ok | 1 | 1 | 342.45 | 342.45 | 342.45 | 0.5 | 0 | 0 |
| issues | sqlite | medium | 10 | on | issue.groups | ok | 3 | 7 | 9.96 | 340.76 | 340.76 | 3.5 | 0 | 0 |
| mixed | mysql | small | 10 | off | issue.history | ok | 3 | 3 | 11.76 | 340.46 | 340.46 | 1.5 | 0 | 0 |
| session | postgres | medium | 50 | off | document.detail | ok | 3 | 10 | 142.15 | 340.02 | 340.02 | 5.02 | 0 | 0 |
| mixed | postgres | small | 50 | off | issue.create | ok | 1 | 1 | 337.98 | 337.98 | 337.98 | 0.5 | 0 | 0 |
| issues | mysql | small | 50 | off | page.bootstrap | ok | 3 | 6 | 156.94 | 335.8 | 335.8 | 3.02 | 0 | 0 |
| projects | sqlite | medium | 10 | off | search | ok | 3 | 4 | 259.87 | 335.52 | 335.52 | 2 | 0 | 0 |
| issues | mysql | small | 1 | on | issue.create | ok | 1 | 1 | 335.24 | 335.24 | 335.24 | 0.5 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | burst | on | notifications | ok | 3 | 55 | 74.47 | 333.07 | 343.87 | 27.68 | 0 | 0 |
| comments | sqlite | medium | 10 | on | issue.update | ok | 3 | 6 | 28.9 | 331.52 | 331.52 | 3 | 2 | 0 |
| projects | sqlite | medium | 10 | off | project.list | ok | 3 | 10 | 13.68 | 328.81 | 328.81 | 5.01 | 0 | 0 |
| issues | sqlite | small | 50 | on | issue.comment | ok | 3 | 12 | 120.78 | 326.98 | 326.98 | 6.01 | 0 | 0 |
| issues | postgres | small | 200 | on | issue.history | ok | 3 | 31 | 121.55 | 325.01 | 365.05 | 15.61 | 1 | 0 |
| issues | sqlite | medium | 10 | off | issue.comment | ok | 3 | 1 | 324.93 | 324.93 | 324.93 | 0.5 | 0 | 0 |
| comments | sqlite | medium | 1 | on | search | ok | 1 | 1 | 324.74 | 324.74 | 324.74 | 0.5 | 0 | 0 |
| realtime | postgres | small | 10 | on | project.update | ok | 3 | 4 | 143.09 | 321.86 | 321.86 | 2.01 | 0 | 0 |
| mixed | sqlite | small | burst | on | document.update | ok | 3 | 7 | 320.3 | 320.3 | 320.3 | 3.52 | 6 | 0 |
| issues | postgres | small | 200 | on | issue.list | ok | 3 | 144 | 133.17 | 315.54 | 377.9 | 72.37 | 1 | 0 |
| mixed | sqlite | small | 50 | off | account.settings | ok | 3 | 3 | 279.06 | 315.44 | 315.44 | 1.5 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | burst | on | apikey.issue.list | ok | 3 | 90 | 95.56 | 315.15 | 378.74 | 45.35 | 0 | 0 |
| realtime | sqlite | medium | 200 | off | issue.detail | ok | 3 | 160 | 152.04 | 314.38 | 417.77 | 80.52 | 145 | 0 |
| documents-api | sqlite | small | 10 | on | document.create | ok | 3 | 3 | 175.12 | 313.65 | 313.65 | 1.5 | 0 | 0 |
| issues | mysql | small | 10 | off | issue.list | ok | 3 | 12 | 14.38 | 313.18 | 313.18 | 6.01 | 0 | 0 |
| issues | postgres | medium | 50 | on | issue.detail | ok | 3 | 26 | 77.28 | 312.88 | 420.47 | 13.05 | 16 | 0 |
| documents-api | postgres | medium | 50 | on | issue.detail | ok | 3 | 6 | 70.21 | 310.67 | 310.67 | 3.01 | 6 | 0 |
| documents-api | sqlite | medium | 1 | off | search | ok | 2 | 1 | 307.99 | 307.99 | 307.99 | 0.5 | 0 | 0 |
| search | sqlite | small | 200 | on | issue.list | ok | 3 | 39 | 65.24 | 307.27 | 520.05 | 19.58 | 0 | 0 |
| integrations | postgres | medium | 10 | on | issue.list | ok | 3 | 3 | 229.24 | 306.02 | 306.02 | 1.5 | 0 | 0 |
| inbox | postgres | medium | 10 | off | issue.list | ok | 3 | 5 | 89.11 | 305.75 | 305.75 | 2.52 | 0 | 0 |
| mixed | postgres | small | 200 | on | issue.groups | ok | 3 | 11 | 79.58 | 305.61 | 305.61 | 5.6 | 0 | 0 |
| session | postgres | medium | 50 | off | project.list | ok | 3 | 12 | 112.33 | 303.79 | 303.79 | 6.08 | 0 | 0 |
| mixed | postgres | medium | 10 | off | issue.update | ok | 2 | 1 | 187.54 | 302.29 | 302.29 | 0.5 | 0 | 0 |
| comments | sqlite | medium | burst | on | sync.changes | ok | 3 | 68 | 21.33 | 302.08 | 397.86 | 34.19 | 0 | 0 |
| projects | sqlite | medium | 10 | on | issue.list | ok | 3 | 4 | 147.92 | 299.74 | 299.74 | 2 | 0 | 0 |
| integrations | postgres | medium | 50 | on | issue.detail | ok | 1 | 2 | 169.38 | 298.17 | 298.17 | 1.01 | 2 | 0 |
| inbox | sqlite | medium | 10 | on | search | ok | 3 | 4 | 174.53 | 296.9 | 296.9 | 2 | 0 | 0 |
| projects | postgres | medium | 50 | off | issue.detail | ok | 3 | 1 | 278.08 | 294.33 | 294.33 | 0.5 | 1 | 0 |
| issues | sqlite | small | 50 | on | page.bootstrap | ok | 3 | 6 | 154.73 | 294.14 | 294.14 | 3.01 | 0 | 0 |
| realtime | postgres | medium | 10 | on | issue.comment | ok | 3 | 4 | 55.41 | 291.69 | 291.69 | 2 | 2 | 0 |
| integrations | sqlite | small | 10 | off | issue.list | ok | 3 | 6 | 6.07 | 289.06 | 289.06 | 3 | 0 | 0 |
| session | sqlite | small | 10 | on | page.bootstrap | ok | 3 | 17 | 127.81 | 288.24 | 288.24 | 8.51 | 1 | 0 |
| issues | postgres | small | 200 | on | issue.detail | ok | 3 | 153 | 113.98 | 287.6 | 413.84 | 76.89 | 1 | 0 |
| session | mysql | small | 10 | off | page.bootstrap | ok | 3 | 10 | 111.72 | 287.54 | 287.54 | 5.03 | 0 | 0 |
| session | sqlite | medium | 50 | on | sync.changes | ok | 3 | 40 | 52.2 | 286.99 | 300.89 | 20.1 | 0 | 0 |
| session | sqlite | medium | 50 | on | document.detail | ok | 3 | 14 | 98.28 | 286.32 | 286.32 | 7.03 | 0 | 0 |
| mixed | postgres | small | 10 | off | issue.update | ok | 3 | 4 | 54.94 | 285.99 | 285.99 | 2 | 0 | 0 |
| session | postgres | small | 50 | on | project.list | ok | 3 | 13 | 168.18 | 285.21 | 332.53 | 6.54 | 3 | 0 |
| integrations | postgres | small | burst | on | search | ok | 3 | 26 | 165.32 | 284.97 | 1209.17 | 13.09 | 0 | 0 |
| projects | sqlite | medium | 10 | on | search | ok | 2 | 2 | 217.35 | 284.41 | 284.41 | 1 | 0 | 0 |
| session | sqlite | small | 50 | on | document.detail | ok | 3 | 15 | 143.14 | 283.01 | 350.3 | 7.51 | 5 | 0 |
| projects | sqlite | medium | 10 | off | project.update | ok | 3 | 4 | 54.96 | 282.04 | 282.04 | 2 | 0 | 0 |
| integrations | postgres | medium | 200 | on | issue.detail | ok | 2 | 2 | 261.34 | 281.89 | 281.89 | 1.01 | 2 | 0 |
| mixed | postgres | medium | 10 | on | issue.list | ok | 3 | 7 | 151.08 | 281.26 | 281.26 | 3.51 | 0 | 0 |
| documents-api | sqlite | medium | 10 | off | sync.changes | ok | 3 | 3 | 1.8 | 280.84 | 280.84 | 1.5 | 0 | 0 |
| comments | postgres | medium | 50 | off | sync.changes | ok | 3 | 20 | 53.13 | 279.93 | 316.87 | 10.04 | 0 | 0 |
| integrations | mysql | small | 10 | off | workflow.runs | ok | 3 | 13 | 25.85 | 279.19 | 279.19 | 6.51 | 0 | 0 |
| documents-api | mysql | medium | 1 | on | document.create | ok | 1 | 1 | 279.01 | 279.01 | 279.01 | 0.5 | 0 | 0 |
| mixed | postgres | small | burst | on | admin.oauth-apps | ok | 3 | 3 | 216.35 | 278.21 | 278.21 | 1.51 | 0 | 0 |
| session | sqlite | medium | 50 | on | project.list | ok | 3 | 15 | 91.92 | 277.79 | 277.79 | 7.54 | 0 | 0 |
| issues | postgres | small | 200 | on | issue.groups | ok | 3 | 53 | 93.2 | 277.3 | 345.44 | 26.63 | 0 | 0 |
| documents-api | postgres | medium | 10 | on | document.create | ok | 2 | 1 | 276.57 | 276.57 | 276.57 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 10 | off | issue.list | ok | 3 | 4 | 215.86 | 274.58 | 274.58 | 2.01 | 0 | 0 |
| mixed | postgres | small | 50 | off | workflow.runs | ok | 2 | 3 | 20.46 | 273.91 | 273.91 | 1.5 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 50 | off | issue.detail | ok | 3 | 9 | 68.84 | 273.28 | 273.28 | 4.52 | 4 | 0 |
| search | postgres | medium | 10 | off | document.detail | ok | 3 | 2 | 35.52 | 272.99 | 272.99 | 1.01 | 0 | 0 |
| realtime | postgres | medium | burst | on | notifications | ok | 3 | 122 | 103.9 | 272.34 | 353.78 | 61.63 | 0 | 0 |
| integrations | postgres | medium | burst | off | notifications | ok | 3 | 26 | 115.65 | 271.31 | 1259.83 | 13.29 | 0 | 0 |
| integrations | postgres | medium | 50 | on | notifications | ok | 3 | 11 | 140.4 | 271.02 | 271.02 | 5.53 | 0 | 0 |
| session | postgres | medium | 10 | off | issue.list | ok | 3 | 7 | 37.97 | 269.84 | 269.84 | 3.53 | 0 | 0 |
| issues | sqlite | small | 50 | on | issue.create | ok | 3 | 6 | 180.74 | 269.45 | 269.45 | 3.01 | 0 | 0 |
| mixed | sqlite | small | 50 | on | sync.changes | ok | 3 | 8 | 31.45 | 267.95 | 267.95 | 4.01 | 0 | 0 |
| issues | postgres | medium | 10 | off | issue.groups | ok | 3 | 5 | 210.31 | 266.26 | 266.26 | 2.51 | 0 | 0 |
| realtime | mysql | small | 10 | off | document.update | ok | 3 | 3 | 59.16 | 266.05 | 266.05 | 1.5 | 3 | 0 |
| realtime | sqlite | medium | 50 | off | sync.changes | ok | 3 | 18 | 41.23 | 264.43 | 264.43 | 9.02 | 0 | 0 |
| realtime | mysql | small | 10 | on | project.update | ok | 3 | 4 | 132.74 | 262.35 | 262.35 | 2 | 0 | 0 |
| projects | sqlite | medium | 10 | off | project.detail | ok | 3 | 11 | 2.78 | 261.25 | 261.25 | 5.51 | 0 | 0 |
| realtime | postgres | medium | 1 | on | project.update | ok | 1 | 1 | 260.15 | 260.15 | 260.15 | 0.5 | 0 | 0 |
| projects | sqlite | medium | 1 | off | search | ok | 1 | 1 | 259.93 | 259.93 | 259.93 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | 50 | on | document.update | ok | 1 | 3 | 107.65 | 259.35 | 259.35 | 1.51 | 3 | 0 |
| comments | postgres | small | 200 | off | issue.detail | ok | 3 | 164 | 71.64 | 259.34 | 386.36 | 82.51 | 0 | 0 |
| comments | postgres | medium | 50 | on | sync.changes | ok | 3 | 19 | 62.53 | 257.86 | 287.28 | 9.55 | 0 | 0 |
| realtime | mysql | medium | 1 | off | sync.changes | ok | 1 | 1 | 257.59 | 257.59 | 257.59 | 0.5 | 0 | 0 |
| mixed | postgres | medium | 10 | on | issue.groups | ok | 1 | 3 | 234.05 | 257.32 | 257.32 | 1.51 | 0 | 0 |
| mixed | sqlite | medium | burst | on | admin.oauth-apps | ok | 3 | 3 | 157.82 | 257.11 | 257.11 | 1.51 | 0 | 0 |
| documents-api | sqlite | small | 1 | on | document.delete | ok | 2 | 1 | 255.58 | 255.58 | 255.58 | 0.5 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 10 | off | sync.changes | ok | 3 | 5 | 114.74 | 255.42 | 255.42 | 2.5 | 0 | 0 |
| session | sqlite | medium | 50 | off | sync.changes | ok | 3 | 34 | 3.01 | 254.9 | 261.62 | 17.05 | 0 | 0 |
| issues | postgres | medium | 10 | off | issue.list | ok | 3 | 9 | 92.94 | 253.2 | 253.2 | 4.52 | 0 | 0 |
| realtime | sqlite | medium | 200 | off | notifications | ok | 3 | 46 | 115.25 | 253.13 | 292.97 | 23.16 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 50 | on | project.list | ok | 3 | 17 | 103.16 | 253.01 | 253.01 | 8.51 | 0 | 0 |
| mixed | mysql | medium | 10 | off | page.bootstrap | ok | 1 | 2 | 111.93 | 252.3 | 252.3 | 1 | 0 | 0 |
| comments | postgres | medium | 200 | on | issue.detail | ok | 3 | 192 | 99.94 | 251.77 | 379.34 | 96.64 | 160 | 0 |
| documents-api | postgres | small | burst | off | issue.detail | ok | 3 | 20 | 61.7 | 249.69 | 399.11 | 10.08 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 10 | off | issue.list | ok | 3 | 7 | 2.4 | 248.68 | 248.68 | 3.5 | 0 | 0 |
| realtime | sqlite | small | 10 | on | issue.update | ok | 3 | 13 | 11.13 | 248.28 | 248.28 | 6.51 | 0 | 0 |
| session | sqlite | medium | 50 | off | notifications | ok | 3 | 17 | 1.34 | 248.22 | 248.22 | 8.52 | 0 | 0 |
| inbox | postgres | small | 50 | off | issue.detail | ok | 3 | 29 | 11.32 | 248.1 | 756.38 | 14.55 | 0 | 0 |
| search | postgres | small | 50 | off | sync.changes | ok | 3 | 5 | 189.72 | 248.06 | 248.06 | 2.51 | 0 | 0 |
| issues | postgres | medium | 10 | off | issue.update | ok | 3 | 3 | 67.26 | 247.98 | 247.98 | 1.51 | 0 | 0 |
| issues | sqlite | medium | burst | on | page.bootstrap | ok | 3 | 13 | 30.32 | 247.49 | 247.49 | 6.54 | 7 | 0 |
| mixed | postgres | small | 1 | on | issue.create | ok | 1 | 1 | 247.12 | 247.12 | 247.12 | 0.5 | 0 | 0 |
| inbox | postgres | medium | 50 | off | issue.detail | ok | 3 | 23 | 40.77 | 245.67 | 260.86 | 11.59 | 13 | 0 |
| realtime | sqlite | medium | 200 | on | sync.changes | ok | 3 | 71 | 70.17 | 245.36 | 364.6 | 35.67 | 9 | 0 |
| issues | mysql | small | 10 | off | issue.groups | ok | 3 | 4 | 4.93 | 243.52 | 243.52 | 2 | 0 | 0 |
| session | postgres | medium | 10 | off | page.bootstrap | ok | 3 | 13 | 125.59 | 242.8 | 242.8 | 6.52 | 0 | 0 |
| integrations | postgres | medium | 1 | off | search | ok | 1 | 1 | 240.7 | 240.7 | 240.7 | 0.5 | 0 | 0 |
| issues | sqlite | small | 50 | on | issue.groups | ok | 3 | 16 | 20.42 | 240.15 | 247.32 | 8.02 | 0 | 0 |
| session | sqlite | medium | 50 | off | issue.list | ok | 3 | 25 | 3.44 | 238.28 | 238.28 | 12.53 | 0 | 0 |
| projects | sqlite | medium | 50 | on | project.detail | ok | 3 | 28 | 68.32 | 237.99 | 238.23 | 14.05 | 0 | 0 |
| mixed | mysql | medium | 1 | on | issue.update | ok | 1 | 2 | 111.56 | 236.7 | 236.7 | 1 | 0 | 0 |
| session | sqlite | medium | 50 | on | page.bootstrap | ok | 3 | 55 | 64.33 | 235.77 | 372.14 | 27.63 | 43 | 0 |
| inbox | sqlite | medium | 10 | on | issue.detail | ok | 3 | 3 | 1.06 | 235.76 | 235.76 | 1.5 | 2 | 0 |
| inbox | sqlite | small | 50 | off | issue.list | ok | 3 | 24 | 2.88 | 234.79 | 337.78 | 12.02 | 0 | 0 |
| integrations | postgres | small | 200 | off | issue.list | ok | 3 | 34 | 61.53 | 234.51 | 270.3 | 17.25 | 0 | 0 |
| issues | postgres | medium | 50 | off | issue.history | ok | 3 | 4 | 31.89 | 234.3 | 234.3 | 2.04 | 1 | 0 |
| integrations | postgres | small | 200 | on | project.list | ok | 3 | 49 | 77.68 | 234.11 | 330.24 | 24.62 | 0 | 0 |
| session | postgres | medium | 50 | on | project.list | ok | 3 | 19 | 84.12 | 232.99 | 296.93 | 9.54 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 1 | off | search | ok | 2 | 1 | 231.66 | 231.66 | 231.66 | 0.5 | 0 | 0 |
| documents-api | postgres | medium | 10 | on | document.detail | ok | 3 | 16 | 94.19 | 230.11 | 230.11 | 8.02 | 0 | 0 |
| issues | sqlite | medium | 10 | on | issue.comment | ok | 1 | 2 | 1.99 | 230.03 | 230.03 | 1 | 1 | 0 |
| mixed | postgres | medium | 50 | off | project.list | ok | 2 | 1 | 229.98 | 229.98 | 229.98 | 0.5 | 0 | 0 |
| issues | mysql | medium | 1 | on | issue.delete.create | ok | 1 | 1 | 229.91 | 229.91 | 229.91 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 50 | off | apikey.issue.list | ok | 3 | 29 | 89.57 | 229.42 | 362.11 | 14.56 | 0 | 0 |
| issues | postgres | medium | 50 | on | issue.history | ok | 3 | 9 | 55.92 | 228.4 | 228.4 | 4.52 | 4 | 0 |
| mixed | postgres | small | 50 | off | view.delete | ok | 1 | 1 | 226.74 | 226.74 | 226.74 | 0.5 | 0 | 0 |
| documents-api | sqlite | medium | 10 | off | issue.list | ok | 3 | 2 | 48.91 | 226.33 | 226.33 | 1 | 0 | 0 |
| projects | postgres | medium | 10 | on | issue.list | ok | 3 | 6 | 95.71 | 225.42 | 225.42 | 3.01 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 50 | off | sync.changes | ok | 3 | 8 | 66.44 | 225.35 | 225.35 | 4.03 | 0 | 0 |
| issues | sqlite | small | 50 | on | issue.detail | ok | 3 | 63 | 29.28 | 225.35 | 284.82 | 31.57 | 0 | 0 |
| integrations | postgres | small | 10 | off | project.list | ok | 3 | 4 | 32.27 | 224.95 | 224.95 | 2.01 | 0 | 0 |
| mixed | postgres | medium | 50 | on | notifications | ok | 3 | 4 | 60.23 | 224.51 | 224.51 | 2.04 | 0 | 0 |
| issues | sqlite | small | 50 | on | issue.history | ok | 3 | 12 | 66.75 | 224.04 | 224.04 | 6.01 | 0 | 0 |
| realtime | postgres | medium | 200 | on | issue.detail | ok | 3 | 157 | 92.79 | 223.89 | 301.74 | 80.57 | 146 | 0 |
| issues | sqlite | small | 50 | on | issue.list | ok | 3 | 46 | 54.91 | 220.98 | 287.75 | 23.05 | 0 | 0 |
| comments | sqlite | small | 200 | on | sync.changes | ok | 3 | 69 | 53.73 | 220.33 | 413.47 | 34.65 | 0 | 0 |
| mixed | sqlite | medium | 10 | on | label.create | ok | 1 | 1 | 219.69 | 219.69 | 219.69 | 0.5 | 0 | 0 |
| inbox | sqlite | medium | 10 | off | search | ok | 2 | 2 | 193.33 | 216.75 | 216.75 | 1 | 0 | 0 |
| issues | sqlite | small | 50 | on | issue.delete.create | ok | 3 | 3 | 19.88 | 216.67 | 216.67 | 1.5 | 0 | 0 |
| mixed | mysql | small | 10 | on | issue.comment | ok | 3 | 2 | 99.94 | 216.39 | 216.39 | 1 | 0 | 0 |
| issues | postgres | medium | 10 | on | issue.create | ok | 3 | 1 | 53.11 | 215.7 | 215.7 | 0.5 | 0 | 0 |
| integrations | sqlite | small | 200 | on | project.list | ok | 3 | 38 | 100.23 | 214.61 | 294.45 | 19.08 | 0 | 0 |
| integrations | postgres | small | 200 | on | issue.list | ok | 3 | 43 | 95.79 | 214.34 | 255.18 | 21.6 | 0 | 0 |
| realtime | postgres | small | 1 | on | project.update | ok | 1 | 1 | 214.33 | 214.33 | 214.33 | 0.5 | 0 | 0 |
| realtime | postgres | medium | 50 | on | document.update | ok | 3 | 16 | 110.24 | 214.13 | 214.13 | 8.03 | 16 | 0 |
| integrations | postgres | small | burst | on | project.list | ok | 3 | 43 | 95.82 | 213.91 | 296.88 | 21.66 | 0 | 0 |
| search | postgres | small | 1 | off | search | ok | 3 | 3 | 193.66 | 213.45 | 213.45 | 1.5 | 0 | 0 |
| mixed | mysql | small | 10 | on | view.create | ok | 2 | 1 | 213.43 | 213.43 | 213.43 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | small | 1 | off | search | ok | 2 | 1 | 195.55 | 211.77 | 211.77 | 0.5 | 0 | 0 |
| issues | postgres | medium | 1 | off | issue.list | ok | 1 | 1 | 211.57 | 211.57 | 211.57 | 0.5 | 0 | 0 |
| inbox | postgres | small | 200 | on | sync.changes | ok | 3 | 189 | 75.05 | 211.45 | 259.14 | 95.17 | 0 | 0 |
| comments | sqlite | medium | 10 | on | search | ok | 3 | 2 | 29.57 | 210.35 | 210.35 | 1 | 0 | 0 |
| issues | postgres | small | 10 | on | issue.delete | ok | 1 | 1 | 210.03 | 210.03 | 210.03 | 0.5 | 0 | 0 |
| realtime | postgres | medium | 50 | off | sync.changes | ok | 3 | 13 | 79.61 | 209.44 | 209.44 | 6.55 | 0 | 0 |
| issues | sqlite | medium | 10 | on | issue.detail | ok | 3 | 9 | 1.75 | 209.37 | 209.37 | 4.5 | 5 | 0 |
| mixed | mysql | small | 10 | on | issue.update | ok | 3 | 3 | 75.51 | 208.39 | 208.39 | 1.51 | 0 | 0 |
| mixed | sqlite | small | 10 | on | label.create | ok | 1 | 1 | 207.91 | 207.91 | 207.91 | 0.5 | 0 | 0 |
| issues | postgres | medium | 1 | on | issue.groups | ok | 2 | 1 | 207.28 | 207.28 | 207.28 | 0.5 | 0 | 0 |
| projects | sqlite | medium | 10 | off | notifications | ok | 3 | 3 | 0.67 | 207.14 | 207.14 | 1.5 | 0 | 0 |
| issues | sqlite | medium | 10 | on | issue.delete | ok | 1 | 1 | 207.06 | 207.06 | 207.06 | 0.5 | 0 | 0 |
| integrations | postgres | small | burst | on | issue.list | ok | 3 | 53 | 105.64 | 206.54 | 256.85 | 26.7 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 10 | off | document.detail | ok | 3 | 4 | 68.52 | 206.46 | 206.46 | 2.01 | 0 | 0 |
| comments | sqlite | medium | 10 | on | issue.comment | ok | 3 | 13 | 11.01 | 205.63 | 205.63 | 6.51 | 5 | 0 |
| issues | postgres | small | 1 | off | search | ok | 1 | 1 | 205.41 | 205.41 | 205.41 | 0.5 | 0 | 0 |
| search | sqlite | small | 10 | on | search | ok | 3 | 32 | 12.85 | 204.81 | 292.04 | 16.03 | 0 | 0 |
| documents-api | postgres | small | 1 | off | search | ok | 1 | 2 | 198.44 | 204.57 | 204.57 | 1 | 0 | 0 |
| comments | sqlite | small | burst | on | issue.detail | ok | 3 | 509 | 110.53 | 204.39 | 235.24 | 255.76 | 0 | 0 |
| mixed | mysql | small | 50 | off | issue.delete.create | ok | 3 | 1 | 147.52 | 203.66 | 203.66 | 0.5 | 0 | 0 |
| projects | mysql | small | 10 | on | project.detail | ok | 3 | 15 | 21.45 | 203.58 | 203.58 | 7.52 | 0 | 0 |
| search | mysql | small | 10 | on | search | ok | 3 | 33 | 36.14 | 203.5 | 210.7 | 16.54 | 0 | 0 |
| projects | mysql | small | 10 | on | search | ok | 3 | 4 | 33.43 | 203.35 | 203.35 | 2 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 10 | on | issue.list | ok | 3 | 6 | 66.75 | 203.02 | 203.02 | 3 | 0 | 0 |
| projects | sqlite | medium | 10 | off | issue.list | ok | 3 | 7 | 33.57 | 201.74 | 201.74 | 3.51 | 0 | 0 |
| mixed | sqlite | small | 10 | on | issue.create | ok | 1 | 3 | 19.75 | 200.26 | 200.26 | 1.5 | 0 | 0 |
| comments | postgres | small | 200 | off | notifications | ok | 3 | 52 | 51.54 | 200.18 | 259.24 | 26.16 | 0 | 0 |
| inbox | postgres | small | 200 | on | issue.list | ok | 3 | 101 | 78.03 | 200.1 | 223.39 | 50.86 | 0 | 0 |
| session | postgres | small | 50 | on | notifications | ok | 3 | 18 | 107.64 | 196.85 | 199.45 | 9.04 | 0 | 0 |
| mixed | mysql | small | 10 | on | view.delete | ok | 2 | 1 | 196.6 | 196.6 | 196.6 | 0.5 | 0 | 0 |
| issues | sqlite | medium | 10 | on | issue.create | ok | 1 | 2 | 157.59 | 196.33 | 196.33 | 1 | 0 | 0 |
| mixed | postgres | small | 10 | on | issue.update | ok | 2 | 2 | 57.68 | 196.26 | 196.26 | 1 | 0 | 0 |
| mixed | postgres | small | 50 | on | issue.groups | ok | 3 | 5 | 24.94 | 195.78 | 195.78 | 2.51 | 0 | 0 |
| search | postgres | small | 50 | on | issue.list | ok | 3 | 15 | 56.28 | 195.74 | 195.74 | 7.52 | 0 | 0 |
| realtime | sqlite | small | 200 | off | sync.changes | ok | 3 | 60 | 114.91 | 195.42 | 239.81 | 30.14 | 0 | 0 |
| projects | postgres | medium | 10 | on | project.detail | ok | 3 | 11 | 29.09 | 192.99 | 192.99 | 5.51 | 0 | 0 |
| integrations | postgres | small | 1 | off | search | ok | 1 | 1 | 192.32 | 192.32 | 192.32 | 0.5 | 0 | 0 |
| inbox | postgres | small | 1 | off | search | ok | 2 | 1 | 192.14 | 192.14 | 192.14 | 0.5 | 0 | 0 |
| realtime | sqlite | small | 50 | on | issue.detail | ok | 3 | 52 | 26.1 | 192.13 | 327.2 | 26.05 | 0 | 0 |
| projects | sqlite | medium | 10 | on | issue.groups | ok | 3 | 4 | 8.96 | 192.06 | 192.06 | 2 | 0 | 0 |
| search | sqlite | small | 50 | on | issue.list | ok | 3 | 16 | 29.23 | 190.51 | 217.62 | 8.01 | 0 | 0 |
| mixed | mysql | small | 50 | off | issue.create | ok | 2 | 1 | 190.05 | 190.05 | 190.05 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | 50 | on | project.list | ok | 3 | 2 | 61.32 | 189.75 | 189.75 | 1 | 0 | 0 |
| realtime | sqlite | small | 10 | on | issue.comment | ok | 3 | 9 | 23.56 | 189.66 | 189.66 | 4.51 | 0 | 0 |
| session | sqlite | medium | 50 | on | notifications | ok | 3 | 27 | 22.26 | 189.01 | 189.01 | 13.57 | 0 | 0 |
| search | postgres | small | 50 | on | sync.changes | ok | 3 | 5 | 69.95 | 189 | 189 | 2.51 | 0 | 0 |
| documents-api | sqlite | medium | 10 | off | issue.detail | ok | 3 | 1 | 0.68 | 187.62 | 187.62 | 0.5 | 1 | 0 |
| issues | mysql | small | 10 | on | issue.delete | ok | 2 | 1 | 179.5 | 187.51 | 187.51 | 0.5 | 0 | 0 |
| session | mysql | small | 10 | on | page.bootstrap | ok | 3 | 17 | 142.19 | 187.39 | 187.39 | 8.52 | 0 | 0 |
| issues | sqlite | small | 1 | on | issue.create | ok | 1 | 1 | 185.57 | 185.57 | 185.57 | 0.5 | 0 | 0 |
| projects | postgres | medium | 10 | off | issue.list | ok | 3 | 5 | 101.31 | 185.18 | 185.18 | 2.52 | 0 | 0 |
| mixed | sqlite | small | 1 | on | view.create | ok | 1 | 1 | 184.7 | 184.7 | 184.7 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 10 | on | issue.delete.create | ok | 1 | 1 | 184.35 | 184.35 | 184.35 | 0.5 | 0 | 0 |
| inbox | sqlite | medium | 1 | on | search | ok | 1 | 1 | 184.2 | 184.2 | 184.2 | 0.5 | 0 | 0 |
| integrations | sqlite | small | 10 | off | workflow.run | ok | 2 | 1 | 183.09 | 183.09 | 183.09 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 10 | on | issue.comment | ok | 3 | 1 | 133.21 | 182.64 | 182.64 | 0.5 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 50 | on | search | ok | 3 | 25 | 16.32 | 180.39 | 194.49 | 12.53 | 0 | 0 |
| realtime | sqlite | small | 10 | off | document.update | ok | 3 | 5 | 28.09 | 179.7 | 179.7 | 2.5 | 4 | 0 |
| session | postgres | small | 1 | on | page.bootstrap | ok | 3 | 1 | 169.21 | 179.61 | 179.61 | 0.5 | 0 | 0 |
| documents-api | sqlite | medium | 10 | on | issue.detail | ok | 2 | 1 | 179.4 | 179.4 | 179.4 | 0.5 | 1 | 0 |
| inbox | postgres | medium | 50 | on | sync.changes | ok | 3 | 49 | 25.96 | 178.9 | 228.27 | 24.61 | 0 | 0 |
| session | postgres | small | 10 | on | page.bootstrap | ok | 3 | 14 | 122.31 | 178.78 | 178.78 | 7.01 | 0 | 0 |
| issues | sqlite | medium | 1 | off | issue.groups | ok | 1 | 1 | 178.07 | 178.07 | 178.07 | 0.5 | 0 | 0 |
| integrations | sqlite | small | 1 | off | workflow.run | ok | 3 | 1 | 177.81 | 177.81 | 177.81 | 0.5 | 0 | 0 |
| documents-api | postgres | small | 50 | on | issue.detail | ok | 3 | 13 | 25.37 | 177.71 | 177.71 | 6.54 | 0 | 0 |
| issues | postgres | medium | 50 | on | sync.changes | ok | 3 | 4 | 86.99 | 177.19 | 177.19 | 2.01 | 0 | 0 |
| comments | postgres | small | 50 | on | sync.changes | ok | 3 | 18 | 56.46 | 176.79 | 204.31 | 9.03 | 0 | 0 |
| integrations | postgres | small | 200 | on | issue.detail | ok | 3 | 6 | 139.26 | 176.47 | 176.47 | 3.01 | 0 | 0 |
| issues | postgres | small | 1 | on | page.bootstrap | ok | 1 | 1 | 175.42 | 175.42 | 175.42 | 0.5 | 0 | 0 |
| issues | sqlite | medium | 10 | off | sync.changes | ok | 2 | 2 | 1.61 | 175.18 | 175.18 | 1 | 0 | 0 |
| realtime | sqlite | small | 1 | on | project.update | ok | 2 | 1 | 175.05 | 175.05 | 175.05 | 0.5 | 0 | 0 |
| comments | sqlite | small | burst | on | notifications | ok | 3 | 115 | 51.42 | 175.05 | 192.77 | 57.78 | 0 | 0 |
| documents-api | sqlite | medium | 1 | on | search | ok | 2 | 1 | 174.6 | 174.6 | 174.6 | 0.5 | 0 | 0 |
| realtime | sqlite | small | 50 | off | issue.comment | ok | 3 | 22 | 38.76 | 174.5 | 183.25 | 11.02 | 0 | 0 |
| inbox | sqlite | small | 200 | on | search | ok | 3 | 53 | 16.8 | 174.46 | 482.5 | 26.63 | 0 | 0 |
| projects | postgres | medium | 50 | on | notifications | ok | 3 | 6 | 66.7 | 174.43 | 174.43 | 3.01 | 0 | 0 |
| inbox | postgres | medium | 50 | off | sync.changes | ok | 3 | 44 | 63.97 | 174.42 | 211.87 | 22.17 | 0 | 0 |
| mixed | sqlite | small | 50 | on | issue.groups | ok | 3 | 3 | 52.38 | 173.63 | 173.63 | 1.5 | 0 | 0 |
| session | sqlite | medium | 10 | off | project.list | ok | 3 | 1 | 79.87 | 173.54 | 173.54 | 0.51 | 0 | 0 |
| session | postgres | small | 1 | off | page.bootstrap | ok | 2 | 2 | 165.83 | 173.16 | 173.16 | 1 | 0 | 0 |
| issues | postgres | small | 1 | off | page.bootstrap | ok | 1 | 1 | 173.1 | 173.1 | 173.1 | 0.5 | 0 | 0 |
| mixed | postgres | medium | 50 | on | workflow.runs | ok | 2 | 1 | 172.86 | 172.86 | 172.86 | 0.51 | 0 | 0 |
| realtime | sqlite | small | 50 | off | issue.update | ok | 3 | 57 | 39.04 | 172.56 | 217.98 | 28.56 | 0 | 0 |
| realtime | postgres | small | 10 | on | document.update | ok | 3 | 7 | 26.07 | 171.81 | 171.81 | 3.51 | 6 | 0 |
| inbox | postgres | small | 200 | on | issue.detail | ok | 3 | 92 | 70.32 | 171.54 | 204.83 | 46.24 | 0 | 0 |
| projects | sqlite | medium | 50 | off | issue.detail | ok | 3 | 2 | 169.72 | 170.92 | 170.92 | 1 | 2 | 0 |
| comments | postgres | small | burst | on | issue.detail | ok | 3 | 558 | 77.51 | 170.24 | 237.76 | 281.09 | 0 | 0 |
| realtime | sqlite | small | 10 | on | project.update | ok | 3 | 3 | 150.53 | 170.21 | 170.21 | 1.5 | 0 | 0 |
| projects | postgres | medium | 1 | on | issue.groups | ok | 2 | 1 | 169.81 | 169.81 | 169.81 | 0.5 | 0 | 0 |
| realtime | sqlite | medium | 50 | off | issue.comment | ok | 3 | 22 | 96.57 | 169.25 | 186.49 | 11.03 | 6 | 0 |
| issues | postgres | small | 50 | on | sync.changes | ok | 3 | 8 | 44.31 | 167.53 | 167.53 | 4.02 | 0 | 0 |
| session | postgres | small | 50 | off | project.list | ok | 3 | 17 | 89.21 | 167.4 | 167.4 | 8.54 | 0 | 0 |
| integrations | postgres | small | 200 | off | notifications | ok | 3 | 37 | 49.4 | 167.39 | 235.51 | 18.78 | 0 | 0 |
| realtime | postgres | small | burst | on | issue.detail | ok | 3 | 741 | 45.31 | 166.56 | 266.61 | 372.76 | 2 | 0 |
| search | postgres | medium | 50 | on | sync.changes | ok | 3 | 2 | 29.64 | 165.39 | 165.39 | 1 | 0 | 0 |
| mixed | postgres | medium | 1 | off | issue.list | ok | 1 | 3 | 96.96 | 165.37 | 165.37 | 1.51 | 0 | 0 |
| integrations | mysql | small | 10 | on | search | ok | 3 | 3 | 31.18 | 165.26 | 165.26 | 1.5 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 1 | on | search | ok | 2 | 1 | 165.1 | 165.1 | 165.1 | 0.5 | 0 | 0 |
| api-sdk-mcp | sqlite | small | burst | on | document.detail | ok | 3 | 57 | 37.03 | 163.65 | 1192.25 | 29.03 | 0 | 0 |
| mixed | postgres | small | 50 | on | issue.history | ok | 3 | 10 | 39.8 | 163.3 | 163.3 | 5.01 | 0 | 0 |
| session | sqlite | small | 200 | off | notifications | ok | 3 | 56 | 19.54 | 163.15 | 1042 | 28.11 | 0 | 0 |
| session | postgres | medium | 50 | off | sync.changes | ok | 3 | 32 | 32.67 | 162.8 | 163.75 | 16.07 | 0 | 0 |
| projects | postgres | medium | 1 | off | issue.groups | ok | 3 | 1 | 162.46 | 162.46 | 162.46 | 0.5 | 0 | 0 |
| mixed | postgres | medium | 1 | on | issue.groups | ok | 1 | 1 | 161.48 | 161.48 | 161.48 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | burst | on | document.update | ok | 1 | 1 | 161.46 | 161.46 | 161.46 | 0.5 | 1 | 0 |
| api-sdk-mcp | sqlite | small | 10 | off | search | ok | 3 | 5 | 55.81 | 161.34 | 161.34 | 2.5 | 0 | 0 |
| mixed | sqlite | small | burst | off | label.delete | ok | 1 | 1 | 160.02 | 160.02 | 160.02 | 0.5 | 0 | 0 |
| comments | sqlite | small | 200 | on | issue.detail | ok | 3 | 226 | 48.79 | 159.91 | 204.92 | 113.54 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 50 | on | apikey.issue.list | ok | 3 | 34 | 41.43 | 159.59 | 178.17 | 17.06 | 0 | 0 |
| session | mysql | small | 1 | off | page.bootstrap | ok | 3 | 1 | 159.57 | 159.57 | 159.57 | 0.5 | 0 | 0 |
| issues | sqlite | medium | 10 | off | issue.delete | ok | 1 | 1 | 159.45 | 159.45 | 159.45 | 0.5 | 0 | 0 |
| integrations | postgres | small | burst | off | issue.detail | ok | 3 | 3 | 95.98 | 158.91 | 158.91 | 1.52 | 0 | 0 |
| issues | postgres | medium | 10 | on | issue.groups | ok | 3 | 5 | 144.24 | 158.16 | 158.16 | 2.5 | 0 | 0 |
| issues | sqlite | small | 10 | on | issue.delete | ok | 2 | 2 | 148.35 | 157.65 | 157.65 | 1 | 0 | 0 |
| documents-api | sqlite | small | 10 | off | document.create | ok | 3 | 4 | 43.44 | 157.4 | 157.4 | 2 | 0 | 0 |
| mixed | mysql | medium | 1 | off | issue.create | ok | 1 | 1 | 157.11 | 157.11 | 157.11 | 0.5 | 0 | 0 |
| realtime | mysql | small | 1 | on | project.update | ok | 1 | 1 | 156.04 | 156.04 | 156.04 | 0.5 | 0 | 0 |
| comments | postgres | small | 200 | on | sync.changes | ok | 3 | 60 | 59.09 | 156 | 228.37 | 30.15 | 0 | 0 |
| realtime | sqlite | medium | 50 | off | issue.update | ok | 3 | 50 | 88.56 | 155.82 | 191.58 | 25.07 | 21 | 0 |
| issues | postgres | medium | 10 | off | issue.delete | ok | 1 | 1 | 154.88 | 154.88 | 154.88 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 10 | on | page.bootstrap | ok | 1 | 1 | 154.29 | 154.29 | 154.29 | 0.5 | 0 | 0 |
| documents-api | sqlite | small | 1 | on | document.create | ok | 2 | 1 | 153.79 | 153.79 | 153.79 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | small | 50 | off | project.list | ok | 3 | 27 | 53.03 | 153.54 | 191.12 | 13.54 | 0 | 0 |
| projects | sqlite | small | 10 | on | project.update | ok | 3 | 5 | 127.61 | 153.35 | 153.35 | 2.5 | 0 | 0 |
| realtime | mysql | medium | 1 | on | project.update | ok | 1 | 1 | 152.7 | 152.7 | 152.7 | 0.5 | 0 | 0 |
| integrations | sqlite | small | 10 | on | admin.webhooks | ok | 3 | 11 | 86.59 | 152.69 | 152.69 | 5.51 | 0 | 0 |
| search | postgres | small | 1 | on | search | ok | 3 | 2 | 150.04 | 152.62 | 152.62 | 1 | 0 | 0 |
| issues | postgres | small | 10 | on | page.bootstrap | ok | 3 | 1 | 150.38 | 152.48 | 152.48 | 0.5 | 0 | 0 |
| comments | postgres | small | burst | on | notifications | ok | 3 | 100 | 64.03 | 152.44 | 180.37 | 50.37 | 0 | 0 |
| mixed | sqlite | medium | 50 | on | team.settings | ok | 2 | 2 | 29.65 | 152.21 | 152.21 | 1 | 0 | 0 |
| mixed | sqlite | small | 50 | off | view.create | ok | 2 | 1 | 39.25 | 151.9 | 151.9 | 0.5 | 0 | 0 |
| inbox | postgres | medium | 50 | on | issue.detail | ok | 3 | 22 | 19.98 | 149.98 | 181.81 | 11.05 | 10 | 0 |
| mixed | postgres | small | 50 | on | issue.list | ok | 3 | 27 | 36.52 | 149.81 | 214.32 | 13.61 | 0 | 0 |
| documents-api | postgres | medium | 10 | off | issue.list | ok | 2 | 3 | 19.3 | 149.61 | 149.61 | 1.51 | 0 | 0 |
| session | sqlite | small | 1 | off | page.bootstrap | ok | 1 | 3 | 137.3 | 149.3 | 149.3 | 1.5 | 0 | 0 |
| integrations | sqlite | small | 10 | on | issue.list | ok | 3 | 4 | 31.08 | 148.99 | 148.99 | 2 | 0 | 0 |
| mixed | sqlite | small | 1 | on | view.delete | ok | 1 | 1 | 148.57 | 148.57 | 148.57 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 10 | on | issue.delete | ok | 1 | 1 | 147.84 | 147.84 | 147.84 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 200 | on | label.delete | ok | 1 | 1 | 147.2 | 147.2 | 147.2 | 0.5 | 0 | 0 |
| documents-api | postgres | small | 200 | off | issue.detail | ok | 3 | 19 | 71.48 | 146.87 | 146.87 | 9.55 | 0 | 0 |
| mixed | sqlite | small | 50 | off | page.bootstrap | ok | 2 | 1 | 146.6 | 146.6 | 146.6 | 0.5 | 0 | 0 |
| issues | postgres | small | 10 | on | search | ok | 3 | 3 | 98.13 | 146.39 | 146.39 | 1.5 | 0 | 0 |
| mixed | sqlite | medium | 10 | on | issue.history | ok | 3 | 2 | 1.34 | 145.85 | 145.85 | 1 | 1 | 0 |
| mixed | sqlite | small | 50 | on | apikey.issue.list | ok | 3 | 5 | 15.21 | 145.12 | 145.12 | 2.5 | 0 | 0 |
| realtime | postgres | medium | 50 | on | sync.changes | ok | 3 | 16 | 59.28 | 145.01 | 145.01 | 8.18 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 10 | off | project.list | ok | 3 | 6 | 65.36 | 144.88 | 144.88 | 3.01 | 0 | 0 |
| inbox | sqlite | medium | 10 | off | sync.changes | ok | 3 | 10 | 0.8 | 144.82 | 144.82 | 5.01 | 0 | 0 |
| realtime | postgres | medium | burst | on | issue.detail | ok | 3 | 574 | 59.45 | 144.19 | 209.74 | 289.49 | 541 | 0 |
| mixed | postgres | small | 50 | on | project.detail | ok | 3 | 4 | 32.31 | 142.86 | 142.86 | 2.02 | 0 | 0 |
| integrations | postgres | medium | 10 | on | issue.detail | ok | 1 | 1 | 142.38 | 142.38 | 142.38 | 0.5 | 1 | 0 |
| realtime | sqlite | small | 50 | off | sync.changes | ok | 3 | 18 | 10.49 | 142.17 | 148.66 | 9.02 | 0 | 0 |
| integrations | postgres | small | 50 | on | issue.list | ok | 3 | 19 | 51.63 | 142.13 | 145.93 | 9.53 | 0 | 0 |
| realtime | mysql | small | 10 | on | issue.comment | ok | 3 | 7 | 53.65 | 140.93 | 140.93 | 3.51 | 0 | 0 |
| inbox | sqlite | medium | 10 | off | issue.list | ok | 3 | 5 | 40.8 | 140.9 | 140.9 | 2.5 | 0 | 0 |
| inbox | sqlite | medium | 10 | off | notifications | ok | 3 | 22 | 0.61 | 140.8 | 172.79 | 11.01 | 0 | 0 |
| projects | postgres | medium | 50 | on | issue.detail | ok | 2 | 2 | 83.9 | 140.54 | 140.54 | 1 | 2 | 0 |
| realtime | sqlite | medium | 200 | on | issue.detail | ok | 3 | 223 | 59.54 | 140.19 | 170.89 | 112.19 | 194 | 0 |
| projects | sqlite | medium | 50 | on | notifications | ok | 3 | 9 | 16.34 | 139.67 | 139.67 | 4.52 | 0 | 0 |
| search | postgres | medium | 10 | on | issue.list | ok | 3 | 3 | 110.97 | 139.58 | 139.58 | 1.5 | 0 | 0 |
| mixed | postgres | medium | 10 | on | document.update | ok | 1 | 1 | 139.57 | 139.57 | 139.57 | 0.5 | 1 | 0 |
| integrations | postgres | small | burst | on | issue.detail | ok | 3 | 6 | 98.62 | 139.2 | 139.2 | 3.02 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 10 | on | issue.list | ok | 3 | 7 | 109.41 | 138.62 | 138.62 | 3.51 | 0 | 0 |
| realtime | postgres | medium | 10 | off | issue.comment | ok | 3 | 4 | 41.03 | 137.81 | 137.81 | 2.01 | 1 | 0 |
| integrations | postgres | small | 1 | off | admin.webhooks | ok | 3 | 2 | 106.76 | 137.1 | 137.1 | 1 | 0 | 0 |
| comments | sqlite | small | 1 | on | search | ok | 1 | 2 | 31.28 | 136.9 | 136.9 | 1 | 0 | 0 |
| search | sqlite | small | 1 | on | search | ok | 3 | 3 | 32.33 | 136.88 | 136.88 | 1.5 | 0 | 0 |
| documents-api | postgres | medium | 10 | on | issue.list | ok | 3 | 4 | 79.79 | 134.19 | 134.19 | 2.01 | 0 | 0 |
| issues | mysql | small | 10 | on | page.bootstrap | ok | 3 | 2 | 87.15 | 134.15 | 134.15 | 1 | 0 | 0 |
| inbox | postgres | small | 200 | on | notifications | ok | 3 | 453 | 36.2 | 133.73 | 198.19 | 227.61 | 0 | 0 |
| documents-api | postgres | small | 10 | off | document.create | ok | 3 | 3 | 76.59 | 132.9 | 132.9 | 1.5 | 0 | 0 |
| integrations | postgres | small | burst | on | notifications | ok | 3 | 57 | 50.23 | 132.03 | 142.29 | 28.72 | 0 | 0 |
| issues | sqlite | small | 10 | on | page.bootstrap | ok | 3 | 2 | 99.9 | 131.52 | 131.52 | 1 | 0 | 0 |
| projects | postgres | small | 10 | on | search | ok | 3 | 2 | 54.05 | 131.25 | 131.25 | 1 | 0 | 0 |
| realtime | sqlite | medium | 10 | on | issue.detail | ok | 3 | 11 | 6.03 | 131.22 | 131.22 | 5.51 | 8 | 0 |
| integrations | sqlite | small | 10 | on | search | ok | 3 | 4 | 36.75 | 130.16 | 130.16 | 2 | 0 | 0 |
| session | mysql | small | 50 | off | project.list | ok | 3 | 15 | 54.26 | 129.94 | 129.94 | 7.52 | 0 | 0 |
| mixed | postgres | medium | 50 | on | team.settings | ok | 2 | 1 | 48.4 | 129.73 | 129.73 | 0.51 | 0 | 0 |
| mixed | mysql | small | 10 | on | search | ok | 3 | 1 | 82.74 | 129.46 | 129.46 | 0.5 | 0 | 0 |
| issues | postgres | small | 50 | on | issue.list | ok | 3 | 51 | 35.83 | 129.2 | 149 | 25.63 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 50 | off | notifications | ok | 3 | 10 | 24.74 | 128.57 | 263.79 | 5.03 | 0 | 0 |
| integrations | sqlite | small | 200 | on | notifications | ok | 3 | 32 | 50.39 | 128.23 | 134.46 | 16.06 | 0 | 0 |
| issues | postgres | medium | 1 | off | issue.history | ok | 1 | 1 | 128.17 | 128.17 | 128.17 | 0.5 | 0 | 0 |
| mixed | mysql | medium | 10 | off | issue.list | ok | 3 | 4 | 32.24 | 128.16 | 128.16 | 2.01 | 0 | 0 |
| integrations | postgres | small | 200 | on | notifications | ok | 3 | 57 | 42.33 | 127.63 | 153.37 | 28.8 | 0 | 0 |
| projects | postgres | small | 10 | off | project.update | ok | 3 | 2 | 92.12 | 127.11 | 127.11 | 1 | 0 | 0 |
| search | postgres | medium | 50 | on | notifications | ok | 3 | 2 | 46.66 | 127.09 | 127.09 | 1 | 0 | 0 |
| session | mysql | small | 50 | off | document.detail | ok | 3 | 15 | 53.13 | 126.72 | 126.72 | 7.52 | 0 | 0 |
| mixed | postgres | small | 10 | off | admin.webhooks | ok | 1 | 2 | 116.09 | 126.36 | 126.36 | 1 | 0 | 0 |
| realtime | postgres | medium | 200 | off | notifications | ok | 3 | 46 | 33.27 | 126.14 | 153.27 | 23.46 | 0 | 0 |
| integrations | mysql | small | 10 | off | project.list | ok | 3 | 7 | 21.48 | 126.04 | 126.04 | 3.51 | 0 | 0 |
| documents-api | postgres | medium | 10 | on | document.update | ok | 3 | 4 | 105 | 125.84 | 125.84 | 2 | 4 | 0 |
| mixed | postgres | small | 50 | off | page.bootstrap | ok | 2 | 1 | 125.7 | 125.7 | 125.7 | 0.5 | 0 | 0 |
| integrations | sqlite | small | 50 | on | project.list | ok | 3 | 7 | 42.97 | 125.59 | 125.59 | 3.51 | 0 | 0 |
| comments | sqlite | small | 50 | on | issue.comment | ok | 3 | 78 | 54.2 | 125.26 | 149.93 | 39.11 | 0 | 0 |
| realtime | sqlite | medium | 10 | on | issue.update | ok | 3 | 14 | 29.4 | 124.81 | 124.81 | 7.01 | 4 | 0 |
| comments | sqlite | small | 50 | on | issue.update | ok | 3 | 26 | 59.12 | 124.65 | 163.02 | 13.03 | 0 | 0 |
| comments | mysql | small | 50 | off | sync.changes | ok | 2 | 5 | 36.81 | 124.54 | 124.54 | 2.53 | 0 | 0 |
| mixed | sqlite | small | 10 | on | issue.detail | ok | 3 | 8 | 1.2 | 123.94 | 123.94 | 4 | 0 | 0 |
| documents-api | sqlite | small | 10 | off | document.update | ok | 3 | 11 | 49.55 | 123.93 | 123.93 | 5.5 | 8 | 0 |
| mixed | sqlite | medium | burst | on | admin.api-keys | ok | 3 | 2 | 57.17 | 123.82 | 123.82 | 1.01 | 0 | 0 |
| realtime | postgres | small | 1 | off | project.update | ok | 1 | 1 | 123.51 | 123.51 | 123.51 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | small | 10 | on | search | ok | 3 | 7 | 91.05 | 123.22 | 123.22 | 3.51 | 0 | 0 |
| comments | postgres | medium | 1 | on | issue.update | ok | 1 | 1 | 123.08 | 123.08 | 123.08 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 10 | off | page.bootstrap | ok | 1 | 1 | 122.92 | 122.92 | 122.92 | 0.5 | 0 | 0 |
| mixed | mysql | medium | 10 | off | issue.groups | ok | 2 | 1 | 122.9 | 122.9 | 122.9 | 0.5 | 0 | 0 |
| comments | sqlite | small | 200 | on | notifications | ok | 3 | 63 | 21.49 | 122.83 | 161.18 | 31.64 | 0 | 0 |
| inbox | postgres | small | 10 | on | search | ok | 2 | 4 | 29.42 | 122.49 | 122.49 | 2.01 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 1 | off | issue.list | ok | 2 | 1 | 29.22 | 122.43 | 122.43 | 0.5 | 0 | 0 |
| documents-api | sqlite | small | 10 | off | search | ok | 3 | 3 | 52.99 | 121.49 | 121.49 | 1.5 | 0 | 0 |
| issues | mysql | small | 10 | off | issue.comment | ok | 3 | 4 | 43.02 | 121.14 | 121.14 | 2 | 0 | 0 |
| issues | sqlite | medium | 50 | on | page.bootstrap | ok | 3 | 5 | 88 | 120.07 | 120.07 | 2.51 | 1 | 0 |
| issues | mysql | small | 10 | off | page.bootstrap | ok | 2 | 2 | 69.37 | 119.91 | 119.91 | 1 | 0 | 0 |
| documents-api | sqlite | medium | 10 | off | document.delete | ok | 2 | 2 | 65.74 | 119.43 | 119.43 | 1 | 0 | 0 |
| integrations | postgres | small | 1 | on | admin.webhooks | ok | 1 | 1 | 119.24 | 119.24 | 119.24 | 0.5 | 0 | 0 |
| realtime | sqlite | small | burst | off | issue.detail | ok | 3 | 823 | 65.84 | 119.04 | 154.53 | 413.99 | 0 | 0 |
| issues | sqlite | small | 10 | off | page.bootstrap | ok | 3 | 2 | 76.02 | 118.92 | 118.92 | 1 | 0 | 0 |
| session | mysql | medium | 1 | on | page.bootstrap | ok | 3 | 2 | 108.53 | 118.23 | 118.23 | 1 | 0 | 0 |
| mixed | sqlite | small | 10 | off | search | ok | 3 | 2 | 63.6 | 117.95 | 117.95 | 1 | 0 | 0 |
| inbox | postgres | medium | 1 | off | issue.list | ok | 3 | 1 | 117.92 | 117.92 | 117.92 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 50 | on | team.settings | ok | 3 | 2 | 64.19 | 117.91 | 117.91 | 1 | 0 | 0 |
| documents-api | sqlite | small | 10 | on | issue.list | ok | 3 | 5 | 75.83 | 117.76 | 117.76 | 2.5 | 0 | 0 |
| issues | mysql | small | 1 | off | issue.update | ok | 1 | 1 | 117.4 | 117.4 | 117.4 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 50 | on | document.detail | ok | 3 | 5 | 40.55 | 117.07 | 117.07 | 2.51 | 0 | 0 |
| projects | postgres | medium | 1 | off | project.update | ok | 2 | 1 | 117.05 | 117.05 | 117.05 | 0.5 | 0 | 0 |
| projects | postgres | small | 1 | off | project.update | ok | 1 | 1 | 116.85 | 116.85 | 116.85 | 0.5 | 0 | 0 |
| issues | postgres | medium | 1 | on | issue.list | ok | 1 | 1 | 116.81 | 116.81 | 116.81 | 0.5 | 0 | 0 |
| documents-api | mysql | medium | 1 | on | document.detail | ok | 1 | 1 | 116.68 | 116.68 | 116.68 | 0.5 | 0 | 0 |
| inbox | sqlite | medium | burst | on | notifications | ok | 3 | 377 | 4.08 | 116.59 | 147.31 | 190.31 | 0 | 0 |
| session | postgres | medium | 10 | off | project.list | ok | 3 | 4 | 32.69 | 116.47 | 116.47 | 2.01 | 0 | 0 |
| documents-api | postgres | medium | 1 | off | issue.list | ok | 1 | 1 | 116.42 | 116.42 | 116.42 | 0.5 | 0 | 0 |
| documents-api | postgres | medium | 10 | off | document.create | ok | 3 | 2 | 92.11 | 116.41 | 116.41 | 1.01 | 0 | 0 |
| issues | postgres | medium | 10 | on | issue.update | ok | 3 | 4 | 63.59 | 116.02 | 116.02 | 2 | 0 | 0 |
| session | postgres | medium | 10 | on | page.bootstrap | ok | 3 | 14 | 67.14 | 115.88 | 115.88 | 7.02 | 3 | 0 |
| issues | mysql | medium | 1 | on | issue.update | ok | 1 | 2 | 81.39 | 115.65 | 115.65 | 1 | 0 | 0 |
| inbox | postgres | medium | 50 | off | notifications | ok | 3 | 95 | 25.53 | 115.53 | 165.74 | 47.7 | 0 | 0 |
| issues | sqlite | small | 50 | on | sync.changes | ok | 3 | 15 | 4.06 | 114.33 | 191.14 | 7.51 | 0 | 0 |
| mixed | sqlite | small | 50 | off | label.create | ok | 2 | 2 | 23.07 | 114.28 | 114.28 | 1 | 0 | 0 |
| inbox | postgres | medium | 50 | on | notifications | ok | 3 | 120 | 8.49 | 113.88 | 150.56 | 60.27 | 0 | 0 |
| realtime | postgres | medium | 200 | off | issue.detail | ok | 3 | 206 | 34.59 | 113.88 | 179.43 | 104 | 196 | 0 |
| mixed | postgres | medium | 50 | on | admin.api-keys | ok | 2 | 1 | 16.38 | 113.38 | 113.38 | 0.51 | 0 | 0 |
| realtime | sqlite | small | 50 | off | issue.detail | ok | 3 | 60 | 15.28 | 113.31 | 135.49 | 30.07 | 0 | 0 |
| realtime | postgres | medium | 1 | off | issue.update | ok | 3 | 1 | 76.84 | 112.85 | 112.85 | 0.5 | 0 | 0 |
| search | postgres | medium | 1 | on | issue.list | ok | 1 | 1 | 112.46 | 112.46 | 112.46 | 0.5 | 0 | 0 |
| inbox | sqlite | small | 10 | off | search | ok | 3 | 3 | 76.18 | 112.34 | 112.34 | 1.5 | 0 | 0 |
| issues | sqlite | small | 10 | on | issue.list | ok | 3 | 16 | 4.45 | 111.92 | 111.92 | 8.01 | 0 | 0 |
| integrations | sqlite | small | 50 | on | notifications | ok | 3 | 13 | 12.93 | 111.81 | 111.81 | 6.52 | 0 | 0 |
| mixed | postgres | small | 10 | off | issue.create | ok | 1 | 1 | 111.6 | 111.6 | 111.6 | 0.5 | 0 | 0 |
| documents-api | mysql | medium | 1 | on | document.update | ok | 1 | 4 | 106.82 | 111.45 | 111.45 | 2 | 4 | 0 |
| issues | postgres | small | 50 | on | issue.history | ok | 3 | 10 | 32.01 | 111.16 | 111.16 | 5.03 | 0 | 0 |
| search | postgres | medium | 10 | off | issue.list | ok | 2 | 1 | 109.29 | 109.29 | 109.29 | 0.5 | 0 | 0 |
| session | postgres | small | 200 | off | sync.changes | ok | 3 | 102 | 25.82 | 109.07 | 170.2 | 51.37 | 0 | 0 |
| api-sdk-mcp | sqlite | small | burst | on | sync.changes | ok | 3 | 33 | 32.25 | 108.36 | 1135.63 | 16.76 | 0 | 0 |
| comments | postgres | medium | 50 | off | issue.detail | ok | 3 | 49 | 41.21 | 108 | 113.56 | 24.59 | 37 | 0 |
| api-sdk-mcp | postgres | small | 50 | off | document.detail | ok | 3 | 19 | 26.97 | 107.61 | 194.15 | 9.53 | 0 | 0 |
| mixed | sqlite | medium | burst | on | view.create | ok | 1 | 1 | 106.64 | 106.64 | 106.64 | 0.5 | 1 | 0 |
| realtime | postgres | medium | 1 | on | issue.update | ok | 3 | 2 | 91.12 | 106.44 | 106.44 | 1 | 0 | 0 |
| projects | sqlite | small | 50 | on | project.list | ok | 3 | 45 | 27.22 | 106.11 | 120.19 | 22.55 | 0 | 0 |
| realtime | sqlite | medium | 200 | on | document.update | ok | 3 | 54 | 45.68 | 105.89 | 126.81 | 27.17 | 54 | 0 |
| issues | mysql | small | 10 | off | issue.update | ok | 3 | 3 | 47.08 | 105.84 | 105.84 | 1.5 | 0 | 0 |
| mixed | sqlite | small | 50 | on | project.list | ok | 3 | 5 | 51.01 | 105.15 | 105.15 | 2.5 | 0 | 0 |
| documents-api | sqlite | small | 10 | off | document.detail | ok | 3 | 21 | 12.22 | 104.4 | 122.9 | 10.51 | 0 | 0 |
| search | sqlite | medium | 50 | on | document.detail | ok | 3 | 9 | 21.24 | 103.97 | 103.97 | 4.51 | 0 | 0 |
| realtime | sqlite | small | 50 | off | notifications | ok | 3 | 23 | 8.96 | 103.24 | 103.24 | 11.53 | 0 | 0 |
| realtime | mysql | small | 1 | off | project.update | ok | 2 | 1 | 94.65 | 103.22 | 103.22 | 0.5 | 0 | 0 |
| mixed | postgres | medium | 10 | off | team.settings | ok | 2 | 1 | 103.07 | 103.07 | 103.07 | 0.5 | 0 | 0 |
| comments | mysql | medium | 1 | on | issue.update | ok | 1 | 2 | 102.31 | 102.97 | 102.97 | 1 | 0 | 0 |
| realtime | sqlite | small | 50 | on | sync.changes | ok | 3 | 21 | 18.95 | 102.56 | 220.25 | 10.53 | 0 | 0 |
| realtime | mysql | medium | 1 | off | document.update | ok | 2 | 1 | 102.51 | 102.51 | 102.51 | 0.5 | 1 | 0 |
| mixed | postgres | small | 1 | off | issue.update | ok | 1 | 1 | 102.09 | 102.09 | 102.09 | 0.5 | 0 | 0 |
| realtime | sqlite | medium | 50 | off | notifications | ok | 3 | 15 | 24.57 | 101.92 | 101.92 | 7.52 | 0 | 0 |
| comments | sqlite | medium | 10 | on | issue.detail | ok | 3 | 13 | 1.04 | 101.88 | 101.88 | 6.51 | 7 | 0 |
| session | postgres | small | 10 | on | search | ok | 3 | 2 | 101.79 | 101.79 | 101.79 | 1 | 0 | 0 |
| integrations | postgres | medium | 50 | off | notifications | ok | 3 | 8 | 48.04 | 101.4 | 101.4 | 4.1 | 0 | 0 |
| session | sqlite | medium | 10 | off | issue.list | ok | 3 | 2 | 29.56 | 101.25 | 101.25 | 1 | 0 | 0 |
| integrations | mysql | small | 1 | off | admin.webhooks | ok | 3 | 1 | 98.81 | 101.13 | 101.13 | 0.5 | 0 | 0 |
| issues | mysql | medium | 1 | off | issue.create | ok | 1 | 1 | 101.13 | 101.13 | 101.13 | 0.5 | 0 | 0 |
| issues | mysql | small | 1 | off | issue.comment | ok | 1 | 2 | 66.79 | 100.84 | 100.84 | 1 | 0 | 0 |
| realtime | sqlite | small | 200 | off | issue.detail | ok | 3 | 221 | 46.53 | 100.38 | 127.68 | 111.01 | 0 | 0 |
| issues | postgres | medium | 10 | on | issue.list | ok | 3 | 9 | 82.75 | 99.87 | 99.87 | 4.51 | 0 | 0 |
| mixed | mysql | small | 10 | on | project.list | ok | 2 | 1 | 17.52 | 99.73 | 99.73 | 0.5 | 0 | 0 |
| documents-api | postgres | medium | 1 | on | issue.list | ok | 1 | 3 | 90.01 | 99.5 | 99.5 | 1.5 | 0 | 0 |
| session | sqlite | medium | 10 | on | issue.list | ok | 3 | 7 | 2.5 | 99.48 | 99.48 | 3.51 | 0 | 0 |
| documents-api | postgres | small | 50 | on | issue.list | ok | 3 | 17 | 26.74 | 99.33 | 107.83 | 8.57 | 0 | 0 |
| session | postgres | medium | 1 | off | page.bootstrap | ok | 2 | 1 | 99.3 | 99.3 | 99.3 | 0.5 | 0 | 0 |
| mixed | postgres | small | 10 | on | notifications | ok | 3 | 2 | 4.52 | 99.16 | 99.16 | 1 | 0 | 0 |
| realtime | sqlite | small | 10 | on | issue.detail | ok | 3 | 15 | 1.43 | 99.04 | 99.04 | 7.51 | 0 | 0 |
| inbox | postgres | medium | 10 | on | issue.list | ok | 3 | 4 | 18.6 | 98.83 | 98.83 | 2 | 0 | 0 |
| documents-api | postgres | small | 1 | off | document.create | ok | 1 | 1 | 98.71 | 98.71 | 98.71 | 0.5 | 0 | 0 |
| issues | postgres | small | 10 | off | issue.update | ok | 3 | 4 | 48.62 | 98.58 | 98.58 | 2.01 | 0 | 0 |
| issues | mysql | medium | 1 | on | issue.create | ok | 1 | 1 | 98.48 | 98.48 | 98.48 | 0.5 | 0 | 0 |
| session | sqlite | medium | 1 | off | page.bootstrap | ok | 2 | 2 | 87.62 | 98.22 | 98.22 | 1 | 0 | 0 |
| search | postgres | medium | 1 | off | issue.list | ok | 1 | 1 | 97.84 | 97.84 | 97.84 | 0.5 | 0 | 0 |
| integrations | postgres | small | 50 | off | issue.list | ok | 3 | 13 | 26.49 | 97.53 | 97.53 | 6.52 | 0 | 0 |
| mixed | mysql | medium | 10 | off | issue.history | ok | 2 | 3 | 21.59 | 97.38 | 97.38 | 1.5 | 0 | 0 |
| realtime | postgres | medium | 1 | off | document.update | ok | 1 | 3 | 79.21 | 97.29 | 97.29 | 1.5 | 3 | 0 |
| projects | sqlite | medium | 10 | off | issue.groups | ok | 3 | 7 | 9.81 | 97.26 | 97.26 | 3.51 | 0 | 0 |
| realtime | sqlite | small | burst | off | notifications | ok | 3 | 131 | 49.14 | 97.09 | 134.64 | 65.81 | 0 | 0 |
| comments | postgres | small | 10 | on | search | ok | 2 | 1 | 87.83 | 95.98 | 95.98 | 0.5 | 0 | 0 |
| session | postgres | medium | 50 | on | notifications | ok | 3 | 24 | 20.61 | 95.64 | 97.95 | 12.05 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 10 | off | apikey.issue.list | ok | 3 | 8 | 17.79 | 95.18 | 95.18 | 4.03 | 0 | 0 |
| realtime | mysql | medium | 1 | on | issue.update | ok | 3 | 2 | 85.3 | 95.02 | 95.02 | 1 | 0 | 0 |
| mixed | postgres | small | 50 | on | issue.detail | ok | 3 | 45 | 26.66 | 94.75 | 199.76 | 22.56 | 0 | 0 |
| realtime | mysql | small | 10 | on | issue.update | ok | 3 | 10 | 46.62 | 94.36 | 94.36 | 5.01 | 0 | 0 |
| projects | sqlite | medium | 10 | on | project.list | ok | 3 | 12 | 39.68 | 93.81 | 93.81 | 6.01 | 0 | 0 |
| mixed | postgres | small | 10 | off | issue.comment | ok | 2 | 1 | 87.75 | 93.78 | 93.78 | 0.5 | 0 | 0 |
| documents-api | sqlite | small | 1 | off | search | ok | 1 | 1 | 93.11 | 93.11 | 93.11 | 0.5 | 0 | 0 |
| comments | postgres | small | 50 | off | sync.changes | ok | 3 | 21 | 39.36 | 92.86 | 242.48 | 10.53 | 0 | 0 |
| session | postgres | medium | 1 | off | project.list | ok | 3 | 1 | 31.9 | 92.76 | 92.76 | 0.5 | 0 | 0 |
| session | postgres | medium | 50 | off | notifications | ok | 3 | 13 | 15.36 | 92.54 | 92.54 | 6.59 | 0 | 0 |
| issues | postgres | medium | 1 | on | issue.create | ok | 1 | 1 | 92.2 | 92.2 | 92.2 | 0.5 | 0 | 0 |
| issues | mysql | small | 10 | off | issue.delete.create | ok | 3 | 1 | 92.07 | 92.07 | 92.07 | 0.5 | 0 | 0 |
| realtime | postgres | small | 10 | on | sync.changes | ok | 3 | 5 | 11.89 | 91.99 | 91.99 | 2.51 | 0 | 0 |
| comments | mysql | small | 50 | off | issue.detail | ok | 2 | 12 | 21.58 | 91.78 | 124.25 | 6.06 | 0 | 0 |
| comments | mysql | small | 1 | on | issue.update | ok | 3 | 1 | 88.41 | 91.74 | 91.74 | 0.5 | 0 | 0 |
| mixed | postgres | small | 10 | off | view.create | ok | 1 | 1 | 91.48 | 91.48 | 91.48 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 50 | on | account.settings | ok | 3 | 1 | 31.76 | 91.46 | 91.46 | 0.5 | 0 | 0 |
| comments | postgres | small | 50 | on | issue.detail | ok | 3 | 57 | 37.34 | 91.43 | 97.94 | 28.59 | 0 | 0 |
| documents-api | mysql | medium | 1 | off | document.update | ok | 3 | 2 | 89.49 | 91.4 | 91.4 | 1 | 2 | 0 |
| realtime | sqlite | medium | 10 | off | project.update | ok | 3 | 4 | 39.02 | 91.36 | 91.36 | 2 | 0 | 0 |
| issues | postgres | small | 10 | on | issue.update | ok | 3 | 6 | 51.8 | 91.22 | 91.22 | 3.01 | 0 | 0 |
| issues | postgres | medium | 1 | on | issue.comment | ok | 1 | 1 | 91.16 | 91.16 | 91.16 | 0.5 | 0 | 0 |
| mixed | postgres | medium | 1 | on | document.detail | ok | 1 | 1 | 90.86 | 90.86 | 90.86 | 0.5 | 0 | 0 |
| comments | postgres | small | 200 | on | issue.detail | ok | 3 | 244 | 35.41 | 90.77 | 114.07 | 122.62 | 0 | 0 |
| comments | mysql | small | 10 | on | issue.comment | ok | 3 | 16 | 42.37 | 90.72 | 90.72 | 8.02 | 0 | 0 |
| realtime | sqlite | small | 200 | off | notifications | ok | 3 | 52 | 34.11 | 90.58 | 118.32 | 26.12 | 0 | 0 |
| mixed | postgres | small | 50 | on | team.settings | ok | 3 | 2 | 42.54 | 89.88 | 89.88 | 1.01 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 10 | off | issue.detail | ok | 3 | 5 | 2.21 | 89.48 | 89.48 | 2.5 | 0 | 0 |
| api-sdk-mcp | postgres | small | 50 | on | document.detail | ok | 3 | 27 | 32.72 | 89.03 | 127.8 | 13.54 | 0 | 0 |
| session | sqlite | small | 50 | off | project.list | ok | 3 | 11 | 14.73 | 88.95 | 88.95 | 5.51 | 0 | 0 |
| session | postgres | medium | 10 | off | document.detail | ok | 3 | 2 | 48.76 | 88.89 | 88.89 | 1.01 | 0 | 0 |
| search | postgres | small | 50 | on | notifications | ok | 3 | 8 | 23.13 | 88.04 | 88.04 | 4.01 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 50 | on | sync.changes | ok | 3 | 11 | 1.58 | 88.02 | 88.02 | 5.51 | 0 | 0 |
| integrations | postgres | medium | 10 | on | notifications | ok | 2 | 3 | 17.89 | 87.71 | 87.71 | 1.51 | 0 | 0 |
| mixed | postgres | small | 1 | on | issue.comment | ok | 1 | 1 | 87.32 | 87.32 | 87.32 | 0.5 | 0 | 0 |
| session | sqlite | medium | 10 | on | project.list | ok | 3 | 3 | 27.39 | 87.16 | 87.16 | 1.5 | 0 | 0 |
| comments | postgres | small | 10 | on | issue.update | ok | 3 | 7 | 47.37 | 87.06 | 87.06 | 3.51 | 0 | 0 |
| integrations | sqlite | small | 10 | off | project.list | ok | 3 | 3 | 14.55 | 87.04 | 87.04 | 1.5 | 0 | 0 |
| comments | postgres | small | 1 | on | issue.update | ok | 2 | 1 | 86.95 | 86.95 | 86.95 | 0.5 | 0 | 0 |
| mixed | postgres | medium | 10 | off | project.list | ok | 1 | 1 | 86.77 | 86.77 | 86.77 | 0.5 | 0 | 0 |
| session | postgres | medium | 10 | on | project.list | ok | 3 | 4 | 38 | 86.69 | 86.69 | 2.01 | 0 | 0 |
| mixed | sqlite | small | 50 | off | apikey.revoke | ok | 1 | 2 | 30.11 | 86.26 | 86.26 | 1 | 0 | 0 |
| issues | postgres | medium | 1 | on | page.bootstrap | ok | 1 | 1 | 86.21 | 86.21 | 86.21 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 50 | off | issue.delete | ok | 2 | 1 | 23.4 | 86.1 | 86.1 | 0.5 | 0 | 0 |
| search | sqlite | medium | 50 | on | sync.changes | ok | 3 | 1 | 15.12 | 86.01 | 86.01 | 0.5 | 0 | 0 |
| comments | postgres | small | 50 | off | issue.detail | ok | 3 | 66 | 19.54 | 85.91 | 121.5 | 33.1 | 0 | 0 |
| realtime | mysql | small | 10 | off | issue.comment | ok | 3 | 6 | 75.61 | 85.88 | 85.88 | 3.01 | 0 | 0 |
| api-sdk-mcp | postgres | small | 50 | off | issue.detail | ok | 3 | 19 | 13.03 | 85.88 | 85.88 | 9.53 | 0 | 0 |
| documents-api | sqlite | medium | 10 | on | document.detail | ok | 3 | 12 | 39.25 | 85.81 | 125.06 | 6.01 | 0 | 0 |
| issues | mysql | small | 1 | on | issue.comment | ok | 1 | 1 | 85.73 | 85.73 | 85.73 | 0.5 | 0 | 0 |
| issues | mysql | medium | 1 | off | issue.update | ok | 1 | 1 | 85.58 | 85.58 | 85.58 | 0.5 | 0 | 0 |
| integrations | sqlite | small | 1 | on | admin.webhooks | ok | 2 | 2 | 67.02 | 85.25 | 85.25 | 1 | 0 | 0 |
| mixed | postgres | small | 1 | on | issue.update | ok | 3 | 1 | 82.15 | 84.99 | 84.99 | 0.5 | 0 | 0 |
| comments | mysql | small | 1 | on | issue.comment | ok | 3 | 2 | 75.33 | 84.72 | 84.72 | 1 | 0 | 0 |
| mixed | mysql | small | 10 | off | view.create | ok | 1 | 1 | 84.58 | 84.58 | 84.58 | 0.5 | 0 | 0 |
| session | sqlite | medium | 10 | on | document.detail | ok | 3 | 5 | 42.21 | 84.48 | 84.48 | 2.5 | 0 | 0 |
| issues | postgres | small | 10 | off | issue.comment | ok | 3 | 3 | 49.23 | 84.03 | 84.03 | 1.5 | 0 | 0 |
| comments | sqlite | small | 50 | on | search | ok | 3 | 12 | 40.27 | 83.83 | 83.83 | 6.02 | 0 | 0 |
| realtime | postgres | small | 200 | on | issue.detail | ok | 3 | 230 | 35.59 | 83.79 | 99.69 | 115.71 | 0 | 0 |
| realtime | sqlite | medium | 50 | on | document.update | ok | 3 | 11 | 26 | 83.76 | 83.76 | 5.52 | 11 | 0 |
| search | sqlite | small | 1 | off | search | ok | 3 | 2 | 77.9 | 83.69 | 83.69 | 1 | 0 | 0 |
| mixed | sqlite | small | 50 | on | loop.settings | ok | 3 | 1 | 14.13 | 83.41 | 83.41 | 0.5 | 0 | 0 |
| realtime | postgres | small | 10 | on | issue.comment | ok | 3 | 6 | 60.45 | 83.35 | 83.35 | 3.01 | 0 | 0 |
| mixed | postgres | small | 10 | off | project.update | ok | 1 | 1 | 83.18 | 83.18 | 83.18 | 0.5 | 0 | 0 |
| realtime | postgres | small | 10 | off | document.update | ok | 3 | 3 | 46.63 | 82.92 | 82.92 | 1.5 | 3 | 0 |
| issues | sqlite | small | 10 | off | search | ok | 3 | 3 | 56.55 | 82.8 | 82.8 | 1.5 | 0 | 0 |
| issues | postgres | small | 1 | on | issue.update | ok | 2 | 1 | 82.76 | 82.76 | 82.76 | 0.5 | 0 | 0 |
| mixed | mysql | small | 10 | off | issue.comment | ok | 3 | 1 | 82.57 | 82.57 | 82.57 | 0.5 | 0 | 0 |
| session | mysql | medium | 1 | off | page.bootstrap | ok | 2 | 1 | 82.29 | 82.29 | 82.29 | 0.5 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 50 | on | notifications | ok | 3 | 13 | 2.64 | 81.7 | 81.7 | 6.54 | 0 | 0 |
| mixed | sqlite | medium | 10 | on | issue.groups | ok | 3 | 1 | 81.67 | 81.67 | 81.67 | 0.5 | 0 | 0 |
| realtime | postgres | small | 50 | on | issue.detail | ok | 3 | 52 | 34.53 | 81.56 | 91.47 | 26.07 | 0 | 0 |
| issues | sqlite | small | 10 | on | search | ok | 3 | 2 | 11.53 | 81.4 | 81.4 | 1 | 0 | 0 |
| realtime | postgres | medium | 50 | off | issue.detail | ok | 3 | 52 | 24.99 | 81.3 | 2820.27 | 26.2 | 48 | 0 |
| issues | postgres | medium | 10 | on | page.bootstrap | ok | 2 | 1 | 65.7 | 81.19 | 81.19 | 0.5 | 0 | 0 |
| realtime | postgres | medium | 50 | on | issue.detail | ok | 3 | 54 | 27.15 | 81.07 | 116.44 | 27.11 | 48 | 0 |
| realtime | mysql | medium | 1 | off | issue.update | ok | 2 | 1 | 80.78 | 80.78 | 80.78 | 0.5 | 0 | 0 |
| realtime | sqlite | medium | 200 | on | notifications | ok | 3 | 65 | 32.24 | 80.65 | 91.79 | 32.66 | 0 | 0 |
| issues | postgres | small | 50 | on | issue.detail | ok | 3 | 42 | 30.2 | 80.35 | 116.59 | 21.07 | 0 | 0 |
| api-sdk-mcp | mysql | medium | 1 | off | project.list | ok | 1 | 2 | 47.53 | 80.15 | 80.15 | 1 | 0 | 0 |
| projects | sqlite | medium | 200 | on | project.detail | ok | 3 | 79 | 7.54 | 80.14 | 163.18 | 39.69 | 6 | 0 |
| mixed | mysql | medium | 1 | off | issue.update | ok | 1 | 1 | 79.88 | 79.88 | 79.88 | 0.5 | 0 | 0 |
| projects | sqlite | small | 10 | off | project.update | ok | 3 | 3 | 59.29 | 79.88 | 79.88 | 1.5 | 0 | 0 |
| documents-api | sqlite | small | 1 | off | document.create | ok | 1 | 1 | 79.86 | 79.86 | 79.86 | 0.5 | 0 | 0 |
| comments | mysql | small | 10 | off | issue.comment | ok | 3 | 15 | 35.7 | 79.45 | 79.45 | 7.52 | 0 | 0 |
| integrations | postgres | small | 200 | off | issue.detail | ok | 3 | 5 | 52.44 | 79.43 | 79.43 | 2.52 | 0 | 0 |
| comments | mysql | medium | 1 | on | issue.comment | ok | 3 | 2 | 78.54 | 79.41 | 79.41 | 1 | 0 | 0 |
| integrations | sqlite | small | 10 | on | project.list | ok | 3 | 5 | 18.8 | 79.23 | 79.23 | 2.5 | 0 | 0 |
| integrations | sqlite | small | 1 | off | admin.webhooks | ok | 2 | 1 | 78.88 | 78.88 | 78.88 | 0.5 | 0 | 0 |
| realtime | postgres | small | 10 | on | issue.update | ok | 3 | 10 | 41.92 | 78.47 | 78.47 | 5.01 | 0 | 0 |
| integrations | sqlite | small | 50 | off | search | ok | 3 | 4 | 64.09 | 78.45 | 78.45 | 2 | 0 | 0 |
| realtime | mysql | small | 1 | off | issue.update | ok | 3 | 2 | 74.37 | 78.41 | 78.41 | 1 | 0 | 0 |
| realtime | mysql | small | 1 | on | issue.update | ok | 3 | 2 | 75.66 | 78.37 | 78.37 | 1 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 1 | off | search | ok | 1 | 1 | 78.28 | 78.28 | 78.28 | 0.5 | 0 | 0 |
| integrations | sqlite | small | 50 | off | issue.list | ok | 3 | 11 | 20.15 | 77.98 | 77.98 | 5.52 | 0 | 0 |
| issues | mysql | small | 10 | on | issue.update | ok | 3 | 5 | 47.05 | 77.53 | 77.53 | 2.51 | 0 | 0 |
| projects | sqlite | small | 50 | on | project.detail | ok | 3 | 42 | 12.53 | 77.09 | 78.74 | 21.04 | 0 | 0 |
| projects | postgres | medium | 10 | off | project.detail | ok | 3 | 8 | 10.58 | 77.03 | 77.03 | 4.01 | 0 | 0 |
| issues | postgres | small | 50 | on | issue.groups | ok | 3 | 22 | 34.88 | 76.73 | 125.09 | 11.06 | 0 | 0 |
| realtime | postgres | small | 1 | on | issue.update | ok | 3 | 1 | 76.42 | 76.42 | 76.42 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 50 | off | issue.history | ok | 3 | 5 | 12.17 | 76.37 | 76.37 | 2.5 | 0 | 0 |
| mixed | postgres | small | 50 | off | view.create | ok | 2 | 1 | 76.23 | 76.23 | 76.23 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 50 | off | loop.settings | ok | 1 | 1 | 76.16 | 76.16 | 76.16 | 0.5 | 0 | 0 |
| session | postgres | medium | 10 | on | issue.list | ok | 2 | 11 | 18.4 | 76.14 | 76.14 | 5.51 | 0 | 0 |
| integrations | mysql | small | 1 | on | admin.webhooks | ok | 2 | 2 | 72.88 | 76.06 | 76.06 | 1 | 0 | 0 |
| session | sqlite | medium | 1 | on | page.bootstrap | ok | 1 | 3 | 53.33 | 75.38 | 75.38 | 1.5 | 0 | 0 |
| comments | postgres | small | 1 | on | issue.comment | ok | 3 | 2 | 67.1 | 75.27 | 75.27 | 1 | 0 | 0 |
| issues | mysql | small | 10 | off | issue.create | ok | 2 | 1 | 75.22 | 75.22 | 75.22 | 0.5 | 0 | 0 |
| comments | mysql | small | 1 | off | issue.update | ok | 2 | 1 | 69.21 | 75.09 | 75.09 | 0.5 | 0 | 0 |
| projects | postgres | small | 50 | on | issue.groups | ok | 3 | 30 | 13.23 | 75.04 | 85.29 | 15.05 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 1 | off | project.list | ok | 3 | 1 | 74.57 | 74.57 | 74.57 | 0.5 | 0 | 0 |
| issues | sqlite | medium | 10 | off | issue.history | ok | 2 | 1 | 74.14 | 74.14 | 74.14 | 0.5 | 1 | 0 |
| comments | postgres | medium | 50 | off | notifications | ok | 3 | 17 | 19 | 74.11 | 74.96 | 8.53 | 0 | 0 |
| mixed | sqlite | small | 50 | on | notifications | ok | 3 | 8 | 50.27 | 73.19 | 73.19 | 4.01 | 0 | 0 |
| realtime | postgres | small | 200 | off | issue.detail | ok | 3 | 217 | 26.81 | 73.12 | 88.12 | 109.28 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 10 | on | project.list | ok | 3 | 6 | 41.88 | 73.06 | 73.06 | 3.01 | 0 | 0 |
| comments | postgres | small | 1 | off | issue.comment | ok | 3 | 1 | 72.71 | 72.71 | 72.71 | 0.5 | 0 | 0 |
| realtime | postgres | small | 1 | off | document.update | ok | 1 | 2 | 62.82 | 72.71 | 72.71 | 1 | 2 | 0 |
| projects | mysql | medium | 1 | on | project.list | ok | 1 | 2 | 58.89 | 72.21 | 72.21 | 1 | 0 | 0 |
| realtime | mysql | small | 1 | on | issue.comment | ok | 2 | 2 | 69.17 | 72.17 | 72.17 | 1 | 0 | 0 |
| session | sqlite | small | 50 | off | search | ok | 3 | 4 | 50.75 | 72.14 | 72.14 | 2 | 0 | 0 |
| search | postgres | medium | 10 | on | document.detail | ok | 3 | 3 | 59.36 | 71.76 | 71.76 | 1.5 | 0 | 0 |
| comments | mysql | small | 10 | on | issue.update | ok | 3 | 9 | 46.05 | 71.75 | 71.75 | 4.51 | 0 | 0 |
| session | sqlite | small | 50 | off | document.detail | ok | 3 | 11 | 28.29 | 71.42 | 71.42 | 5.51 | 0 | 0 |
| projects | sqlite | small | 200 | on | project.detail | ok | 3 | 118 | 4.1 | 71.36 | 131.97 | 59.25 | 18 | 0 |
| session | sqlite | small | 10 | off | project.list | ok | 3 | 7 | 18.61 | 71.34 | 71.34 | 3.5 | 0 | 0 |
| projects | sqlite | small | 10 | off | search | ok | 3 | 3 | 59.27 | 71.3 | 71.3 | 1.5 | 0 | 0 |
| projects | mysql | small | 1 | on | search | ok | 1 | 1 | 70.99 | 70.99 | 70.99 | 0.5 | 0 | 0 |
| comments | postgres | small | 10 | on | issue.comment | ok | 3 | 15 | 44.92 | 70.93 | 95.33 | 7.52 | 0 | 0 |
| mixed | postgres | medium | 10 | on | issue.comment | ok | 2 | 1 | 70.8 | 70.8 | 70.8 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | small | 50 | off | issue.list | ok | 3 | 46 | 13.12 | 70.75 | 94.23 | 23.07 | 0 | 0 |
| session | mysql | small | 10 | off | document.detail | ok | 3 | 3 | 21.58 | 70.31 | 70.31 | 1.51 | 0 | 0 |
| realtime | mysql | medium | 1 | on | issue.comment | ok | 3 | 1 | 70.14 | 70.14 | 70.14 | 0.5 | 0 | 0 |
| documents-api | sqlite | small | 10 | off | document.delete | ok | 3 | 4 | 54.74 | 70.11 | 70.11 | 2 | 0 | 0 |
| realtime | sqlite | medium | 50 | off | issue.detail | ok | 3 | 60 | 29.86 | 69.74 | 98.48 | 30.08 | 50 | 0 |
| realtime | mysql | medium | 1 | on | document.update | ok | 1 | 1 | 69.57 | 69.57 | 69.57 | 0.5 | 1 | 0 |
| comments | mysql | small | 1 | off | issue.comment | ok | 3 | 2 | 57.44 | 69.53 | 69.53 | 1.01 | 0 | 0 |
| api-sdk-mcp | postgres | small | 50 | off | apikey.issue.list | ok | 3 | 54 | 14.84 | 69.39 | 115.69 | 27.08 | 0 | 0 |
| mixed | sqlite | small | 50 | on | project.detail | ok | 3 | 5 | 40.9 | 69.1 | 69.1 | 2.5 | 0 | 0 |
| documents-api | postgres | medium | 1 | on | document.detail | ok | 2 | 2 | 47.64 | 68.73 | 68.73 | 1 | 0 | 0 |
| projects | postgres | medium | 10 | on | project.list | ok | 3 | 7 | 37.7 | 68.37 | 68.37 | 3.51 | 0 | 0 |
| comments | postgres | medium | 1 | off | issue.comment | ok | 3 | 3 | 64.76 | 68.21 | 68.21 | 1.5 | 0 | 0 |
| realtime | mysql | small | 1 | off | document.update | ok | 1 | 1 | 67.98 | 67.98 | 67.98 | 0.5 | 1 | 0 |
| issues | mysql | small | 10 | on | issue.comment | ok | 3 | 3 | 43.61 | 67.82 | 67.82 | 1.5 | 0 | 0 |
| search | mysql | small | 1 | on | search | ok | 3 | 4 | 43.52 | 67.75 | 67.75 | 2 | 0 | 0 |
| session | postgres | medium | 10 | off | sync.changes | ok | 3 | 5 | 14.15 | 67.69 | 67.69 | 2.52 | 0 | 0 |
| realtime | sqlite | small | 50 | on | notifications | ok | 3 | 17 | 18.46 | 67.66 | 67.66 | 8.52 | 0 | 0 |
| integrations | postgres | small | 50 | on | notifications | ok | 3 | 21 | 28.04 | 67.42 | 131.77 | 10.53 | 0 | 0 |
| documents-api | postgres | small | 1 | off | document.update | ok | 2 | 1 | 43.57 | 67.36 | 67.36 | 0.5 | 1 | 0 |
| realtime | postgres | small | 1 | off | issue.update | ok | 3 | 2 | 46.27 | 67.34 | 67.34 | 1 | 0 | 0 |
| issues | sqlite | small | 1 | off | issue.delete.create | ok | 1 | 1 | 67.22 | 67.22 | 67.22 | 0.5 | 0 | 0 |
| realtime | postgres | small | 1 | on | issue.comment | ok | 2 | 1 | 67.02 | 67.02 | 67.02 | 0.5 | 0 | 0 |
| realtime | sqlite | medium | 10 | off | document.update | ok | 3 | 7 | 21.62 | 66.79 | 66.79 | 3.5 | 5 | 0 |
| comments | postgres | medium | 10 | on | issue.update | ok | 3 | 6 | 47.93 | 66.54 | 66.54 | 3.01 | 2 | 0 |
| realtime | mysql | small | 1 | off | issue.comment | ok | 3 | 1 | 66.41 | 66.41 | 66.41 | 0.5 | 0 | 0 |
| mixed | mysql | small | 10 | off | issue.delete.create | ok | 1 | 1 | 66.3 | 66.3 | 66.3 | 0.5 | 0 | 0 |
| mixed | postgres | medium | 10 | on | issue.detail | ok | 3 | 8 | 15.14 | 66.3 | 66.3 | 4.02 | 6 | 0 |
| issues | postgres | small | 10 | off | issue.delete.create | ok | 2 | 1 | 41.91 | 66.13 | 66.13 | 0.5 | 0 | 0 |
| session | postgres | small | burst | off | sync.changes | ok | 3 | 125 | 19.32 | 66.12 | 86.29 | 62.97 | 0 | 0 |
| issues | sqlite | medium | 10 | on | page.bootstrap | ok | 2 | 1 | 50.45 | 66.02 | 66.02 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 50 | off | admin.webhooks | ok | 2 | 1 | 65.78 | 65.78 | 65.78 | 0.5 | 0 | 0 |
| comments | sqlite | small | 10 | off | search | ok | 3 | 1 | 65.48 | 65.48 | 65.48 | 0.5 | 0 | 0 |
| comments | mysql | medium | 1 | off | issue.comment | ok | 3 | 1 | 64.72 | 65.1 | 65.1 | 0.5 | 0 | 0 |
| realtime | postgres | medium | 10 | on | notifications | ok | 3 | 2 | 4.31 | 64.74 | 64.74 | 1 | 0 | 0 |
| issues | postgres | small | 10 | off | issue.create | ok | 2 | 2 | 61.41 | 64.66 | 64.66 | 1 | 0 | 0 |
| comments | postgres | medium | 10 | off | issue.comment | ok | 3 | 12 | 36.55 | 64.4 | 66.06 | 6.02 | 2 | 0 |
| integrations | sqlite | small | 50 | off | notifications | ok | 3 | 15 | 22.29 | 64.26 | 64.26 | 7.51 | 0 | 0 |
| session | mysql | medium | 1 | off | project.list | ok | 1 | 1 | 64.23 | 64.23 | 64.23 | 0.5 | 0 | 0 |
| projects | mysql | medium | 1 | on | project.detail | ok | 2 | 1 | 59.43 | 64.08 | 64.08 | 0.5 | 0 | 0 |
| issues | postgres | small | 1 | off | issue.comment | ok | 1 | 1 | 63.66 | 63.66 | 63.66 | 0.5 | 0 | 0 |
| comments | postgres | medium | 10 | off | issue.update | ok | 3 | 7 | 42.38 | 63.6 | 63.6 | 3.51 | 2 | 0 |
| api-sdk-mcp | sqlite | medium | 10 | off | issue.detail | ok | 3 | 2 | 2.22 | 63.58 | 63.58 | 1 | 1 | 0 |
| documents-api | postgres | small | 1 | on | search | ok | 1 | 1 | 63.46 | 63.46 | 63.46 | 0.5 | 0 | 0 |
| realtime | postgres | medium | 1 | on | issue.comment | ok | 3 | 1 | 63.41 | 63.41 | 63.41 | 0.5 | 0 | 0 |
| comments | postgres | medium | 1 | on | issue.comment | ok | 2 | 2 | 42.1 | 63.3 | 63.3 | 1 | 0 | 0 |
| comments | postgres | medium | 50 | on | issue.detail | ok | 3 | 64 | 31.04 | 63.1 | 82.44 | 32.14 | 51 | 0 |
| mixed | postgres | small | 10 | on | issue.comment | ok | 3 | 2 | 62.92 | 62.92 | 62.92 | 1 | 0 | 0 |
| session | postgres | small | 200 | off | issue.list | ok | 3 | 71 | 23.63 | 62.62 | 122.85 | 35.69 | 0 | 0 |
| integrations | postgres | medium | 10 | on | project.list | ok | 3 | 2 | 41.48 | 62.55 | 62.55 | 1 | 0 | 0 |
| mixed | sqlite | small | 50 | off | apikey.create | ok | 2 | 1 | 30.71 | 62.32 | 62.32 | 0.5 | 0 | 0 |
| issues | postgres | small | 1 | off | issue.update | ok | 2 | 1 | 58.47 | 62.26 | 62.26 | 0.5 | 0 | 0 |
| issues | postgres | small | 1 | on | search | ok | 1 | 1 | 62.02 | 62.02 | 62.02 | 0.5 | 0 | 0 |
| session | mysql | medium | 1 | off | issue.list | ok | 1 | 2 | 7.11 | 61.94 | 61.94 | 1 | 0 | 0 |
| integrations | postgres | small | 50 | on | issue.detail | ok | 2 | 1 | 41.12 | 61.62 | 61.62 | 0.5 | 0 | 0 |
| issues | postgres | medium | 1 | off | sync.changes | ok | 2 | 1 | 61.32 | 61.32 | 61.32 | 0.5 | 0 | 0 |
| mixed | mysql | small | 10 | on | admin.webhooks | ok | 1 | 1 | 61.27 | 61.27 | 61.27 | 0.5 | 0 | 0 |
| issues | sqlite | small | 1 | off | issue.create | ok | 1 | 1 | 60.36 | 60.36 | 60.36 | 0.5 | 0 | 0 |
| mixed | postgres | medium | 10 | on | sync.changes | ok | 3 | 3 | 24.73 | 60.15 | 60.15 | 1.51 | 0 | 0 |
| comments | postgres | medium | 10 | on | issue.comment | ok | 3 | 15 | 40.25 | 60.15 | 60.15 | 7.51 | 3 | 0 |
| session | sqlite | small | 10 | off | document.detail | ok | 3 | 4 | 10.47 | 60.02 | 60.02 | 2 | 0 | 0 |
| api-sdk-mcp | postgres | small | 1 | on | search | ok | 2 | 1 | 59.04 | 60.01 | 60.01 | 0.5 | 0 | 0 |
| inbox | postgres | medium | 10 | off | sync.changes | ok | 3 | 11 | 17.64 | 59.99 | 59.99 | 5.53 | 0 | 0 |
| projects | sqlite | small | 10 | on | issue.groups | ok | 3 | 7 | 1.32 | 59.75 | 59.75 | 3.5 | 0 | 0 |
| integrations | postgres | medium | 1 | off | project.list | ok | 1 | 1 | 59.52 | 59.52 | 59.52 | 0.5 | 0 | 0 |
| documents-api | sqlite | medium | 10 | on | document.update | ok | 3 | 8 | 28.92 | 59.42 | 59.42 | 4 | 8 | 0 |
| session | postgres | small | 200 | off | notifications | ok | 3 | 60 | 10.62 | 59.28 | 96.27 | 30.26 | 0 | 0 |
| mixed | postgres | medium | 10 | on | document.detail | ok | 2 | 1 | 59.18 | 59.18 | 59.18 | 0.5 | 0 | 0 |
| comments | postgres | small | 50 | on | notifications | ok | 3 | 19 | 17.28 | 59.15 | 60.17 | 9.53 | 0 | 0 |
| issues | postgres | medium | 10 | on | issue.comment | ok | 2 | 2 | 13.68 | 59.14 | 59.14 | 1 | 1 | 0 |
| comments | mysql | medium | 1 | off | issue.update | ok | 3 | 1 | 59.1 | 59.1 | 59.1 | 0.5 | 0 | 0 |
| issues | postgres | small | 10 | off | issue.delete | ok | 2 | 1 | 59.07 | 59.07 | 59.07 | 0.5 | 0 | 0 |
| comments | postgres | small | 200 | on | notifications | ok | 3 | 66 | 21.8 | 58.91 | 75.1 | 33.17 | 0 | 0 |
| session | postgres | small | burst | off | issue.list | ok | 3 | 104 | 18.03 | 58.86 | 80.31 | 52.34 | 0 | 0 |
| projects | sqlite | small | 10 | off | project.list | ok | 3 | 13 | 10.6 | 58.86 | 58.86 | 6.51 | 0 | 0 |
| projects | sqlite | small | 10 | on | issue.list | ok | 3 | 6 | 3.93 | 58.8 | 58.8 | 3 | 0 | 0 |
| mixed | sqlite | small | 50 | off | document.create | ok | 2 | 1 | 58.65 | 58.65 | 58.65 | 0.5 | 0 | 0 |
| api-sdk-mcp | mysql | medium | 1 | off | issue.list | ok | 1 | 2 | 21.72 | 58.25 | 58.25 | 1 | 0 | 0 |
| issues | postgres | small | 10 | on | issue.comment | ok | 3 | 2 | 48.19 | 57.91 | 57.91 | 1 | 0 | 0 |
| integrations | postgres | small | 10 | on | workflow.runs | ok | 3 | 13 | 17.18 | 57.84 | 57.84 | 6.51 | 0 | 0 |
| api-sdk-mcp | mysql | small | 1 | on | search | ok | 2 | 1 | 57.76 | 57.76 | 57.76 | 0.5 | 0 | 0 |
| projects | postgres | small | 10 | on | project.detail | ok | 3 | 13 | 24.01 | 57.54 | 57.54 | 6.52 | 0 | 0 |
| integrations | postgres | medium | 1 | on | workflow.runs | ok | 1 | 2 | 51.47 | 57.21 | 57.21 | 1 | 0 | 0 |
| issues | sqlite | small | 1 | off | issue.update | ok | 1 | 1 | 56.94 | 56.94 | 56.94 | 0.5 | 0 | 0 |
| integrations | postgres | medium | 50 | off | issue.detail | ok | 3 | 2 | 29.75 | 56.87 | 56.87 | 1.02 | 2 | 0 |
| api-sdk-mcp | postgres | medium | 10 | off | issue.detail | ok | 3 | 3 | 21.02 | 56.76 | 56.76 | 1.51 | 1 | 0 |
| api-sdk-mcp | postgres | medium | 1 | off | document.detail | ok | 2 | 1 | 56.54 | 56.54 | 56.54 | 0.5 | 0 | 0 |
| integrations | sqlite | small | 50 | off | issue.detail | ok | 2 | 1 | 56.54 | 56.54 | 56.54 | 0.5 | 0 | 0 |
| documents-api | postgres | medium | 1 | off | document.update | ok | 2 | 1 | 56.46 | 56.46 | 56.46 | 0.5 | 1 | 0 |
| projects | postgres | medium | 1 | on | project.list | ok | 2 | 1 | 55.7 | 56.41 | 56.41 | 0.5 | 0 | 0 |
| inbox | mysql | small | 10 | on | search | ok | 3 | 3 | 47.65 | 56.13 | 56.13 | 1.5 | 0 | 0 |
| mixed | postgres | small | 10 | off | loop.settings | ok | 1 | 1 | 55.94 | 55.94 | 55.94 | 0.5 | 0 | 0 |
| issues | postgres | small | 10 | on | issue.create | ok | 2 | 1 | 55.88 | 55.88 | 55.88 | 0.5 | 0 | 0 |
| session | mysql | small | burst | off | page.bootstrap | auth-rejected | 3 | 21862 | 4 | 55.79 | 94.65 | 11014.05 | 21862 | 21862 |
| documents-api | sqlite | small | 10 | on | document.detail | ok | 3 | 24 | 6.64 | 55.77 | 58.11 | 12.02 | 0 | 0 |
| mixed | mysql | small | 10 | on | document.detail | ok | 2 | 2 | 23.32 | 55.74 | 55.74 | 1 | 0 | 0 |
| comments | postgres | small | 10 | off | issue.comment | ok | 3 | 16 | 29.6 | 55.65 | 60.71 | 8.02 | 0 | 0 |
| documents-api | postgres | small | 10 | on | document.detail | ok | 3 | 15 | 21.78 | 55.49 | 55.49 | 7.52 | 0 | 0 |
| session | postgres | medium | 1 | on | project.list | ok | 3 | 1 | 55.42 | 55.42 | 55.42 | 0.5 | 0 | 0 |
| realtime | sqlite | medium | 10 | on | sync.changes | ok | 3 | 6 | 1.88 | 55.4 | 55.4 | 3 | 0 | 0 |
| api-sdk-mcp | postgres | small | 50 | off | sync.changes | ok | 3 | 12 | 14.35 | 55.32 | 55.32 | 6.02 | 0 | 0 |
| mixed | sqlite | small | 50 | on | document.update | ok | 2 | 1 | 55.14 | 55.14 | 55.14 | 0.5 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 10 | off | apikey.issue.list | ok | 3 | 11 | 7.3 | 55.06 | 55.06 | 5.51 | 0 | 0 |
| inbox | sqlite | small | 10 | off | notifications | ok | 3 | 24 | 2.34 | 55.03 | 55.03 | 12.01 | 0 | 0 |
| issues | postgres | small | 10 | on | issue.delete.create | ok | 1 | 1 | 54.83 | 54.83 | 54.83 | 0.5 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 10 | on | project.list | ok | 3 | 6 | 25.37 | 54.74 | 54.74 | 3.01 | 0 | 0 |
| session | mysql | small | 10 | on | search | ok | 1 | 1 | 54.62 | 54.62 | 54.62 | 0.5 | 0 | 0 |
| search | postgres | medium | 1 | off | document.detail | ok | 1 | 1 | 54.5 | 54.5 | 54.5 | 0.5 | 0 | 0 |
| issues | mysql | small | 10 | on | issue.create | ok | 2 | 2 | 40.08 | 54.46 | 54.46 | 1 | 0 | 0 |
| mixed | sqlite | small | 50 | off | issue.create | ok | 3 | 2 | 39.08 | 54.28 | 54.28 | 1 | 0 | 0 |
| integrations | postgres | small | 1 | on | workflow.runs | ok | 3 | 2 | 45.72 | 54.14 | 54.14 | 1 | 0 | 0 |
| realtime | postgres | small | 1 | off | issue.comment | ok | 1 | 1 | 54.11 | 54.11 | 54.11 | 0.5 | 0 | 0 |
| issues | sqlite | small | 50 | off | issue.delete | ok | 3 | 5 | 48.76 | 53.55 | 53.55 | 2.5 | 0 | 0 |
| comments | postgres | medium | 50 | on | notifications | ok | 3 | 16 | 21.34 | 53.25 | 53.25 | 8.04 | 0 | 0 |
| session | mysql | medium | burst | off | page.bootstrap | auth-rejected | 3 | 22459 | 4.05 | 52.9 | 88.73 | 11328.82 | 22459 | 22459 |
| issues | mysql | small | 10 | off | issue.delete | ok | 3 | 1 | 52.36 | 52.58 | 52.58 | 0.5 | 0 | 0 |
| session | postgres | medium | 10 | on | document.detail | ok | 3 | 4 | 40.61 | 52.54 | 52.54 | 2 | 0 | 0 |
| realtime | sqlite | small | 10 | off | project.update | ok | 3 | 3 | 43.51 | 52.43 | 52.43 | 1.5 | 0 | 0 |
| mixed | postgres | small | 10 | on | issue.detail | ok | 3 | 9 | 11.49 | 52.36 | 52.36 | 4.51 | 0 | 0 |
| comments | postgres | small | 10 | off | issue.update | ok | 3 | 2 | 13.74 | 52.32 | 52.32 | 1 | 0 | 0 |
| inbox | postgres | small | 1 | on | search | ok | 1 | 1 | 52.28 | 52.28 | 52.28 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 1 | on | issue.update | ok | 1 | 2 | 11.42 | 52.25 | 52.25 | 1 | 0 | 0 |
| realtime | sqlite | medium | 10 | off | issue.update | ok | 3 | 13 | 20.52 | 52.03 | 52.03 | 6.51 | 4 | 0 |
| session | mysql | small | 1 | on | document.detail | ok | 1 | 1 | 51.73 | 51.73 | 51.73 | 0.5 | 0 | 0 |
| inbox | sqlite | medium | 10 | on | issue.list | ok | 3 | 4 | 2.28 | 51.43 | 51.43 | 2 | 0 | 0 |
| integrations | mysql | small | 10 | on | issue.detail | ok | 1 | 2 | 16.78 | 51.23 | 51.23 | 1 | 0 | 0 |
| realtime | postgres | medium | 10 | on | document.update | ok | 3 | 5 | 34.98 | 51.18 | 51.18 | 2.51 | 5 | 0 |
| documents-api | sqlite | small | 1 | off | document.update | ok | 2 | 1 | 50.79 | 50.79 | 50.79 | 0.5 | 1 | 0 |
| api-sdk-mcp | postgres | medium | 1 | on | project.list | ok | 1 | 1 | 50.46 | 50.46 | 50.46 | 0.5 | 0 | 0 |
| mixed | mysql | small | 1 | off | workflow.runs | ok | 1 | 1 | 49.78 | 49.78 | 49.78 | 0.5 | 0 | 0 |
| session | sqlite | small | 10 | off | search | ok | 2 | 1 | 49.46 | 49.46 | 49.46 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 10 | on | document.detail | ok | 2 | 3 | 39.56 | 49.43 | 49.43 | 1.5 | 0 | 0 |
| documents-api | mysql | medium | 1 | off | document.detail | ok | 2 | 1 | 38.01 | 49.11 | 49.11 | 0.5 | 0 | 0 |
| mixed | mysql | small | 1 | off | document.detail | ok | 1 | 1 | 49.09 | 49.09 | 49.09 | 0.5 | 0 | 0 |
| comments | mysql | small | 50 | off | notifications | ok | 2 | 5 | 16.42 | 48.96 | 48.96 | 2.53 | 0 | 0 |
| projects | sqlite | small | 1 | off | project.update | ok | 1 | 1 | 48.8 | 48.8 | 48.8 | 0.5 | 0 | 0 |
| comments | mysql | small | 10 | on | search | ok | 2 | 2 | 29 | 48.73 | 48.73 | 1 | 0 | 0 |
| comments | sqlite | medium | burst | on | notifications | ok | 3 | 68 | 5.02 | 48.69 | 72.23 | 34.18 | 0 | 0 |
| mixed | sqlite | small | 1 | on | search | ok | 2 | 1 | 48.62 | 48.62 | 48.62 | 0.5 | 0 | 0 |
| issues | mysql | small | 10 | on | search | ok | 3 | 4 | 32.25 | 48.2 | 48.2 | 2.01 | 0 | 0 |
| issues | postgres | medium | 10 | off | issue.comment | ok | 2 | 1 | 16.6 | 48.18 | 48.18 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 50 | off | document.delete | ok | 2 | 1 | 47.98 | 47.98 | 47.98 | 0.5 | 0 | 0 |
| realtime | mysql | small | 10 | on | sync.changes | ok | 3 | 5 | 9.49 | 47.91 | 47.91 | 2.51 | 0 | 0 |
| realtime | postgres | medium | 1 | off | issue.comment | ok | 2 | 1 | 47.82 | 47.82 | 47.82 | 0.5 | 0 | 0 |
| realtime | sqlite | medium | 50 | on | sync.changes | ok | 3 | 15 | 10.85 | 47.6 | 77.58 | 7.53 | 0 | 0 |
| session | sqlite | small | 10 | on | project.list | ok | 2 | 4 | 12.03 | 47.04 | 47.04 | 2 | 0 | 0 |
| mixed | sqlite | small | 10 | off | project.update | ok | 2 | 1 | 46.85 | 46.85 | 46.85 | 0.5 | 0 | 0 |
| realtime | mysql | small | 10 | on | document.update | ok | 3 | 2 | 20.85 | 46.72 | 46.72 | 1 | 2 | 0 |
| mixed | sqlite | small | 50 | off | project.update | ok | 2 | 1 | 46.44 | 46.44 | 46.44 | 0.5 | 0 | 0 |
| api-sdk-mcp | mysql | medium | 1 | on | apikey.issue.list | ok | 2 | 1 | 42.04 | 46.35 | 46.35 | 0.5 | 0 | 0 |
| mixed | postgres | small | 50 | on | apikey.issue.list | ok | 3 | 4 | 33.26 | 46.05 | 46.05 | 2.02 | 0 | 0 |
| mixed | postgres | medium | 10 | on | team.settings | ok | 2 | 1 | 45.98 | 45.98 | 45.98 | 0.5 | 0 | 0 |
| comments | sqlite | small | 50 | on | issue.detail | ok | 3 | 79 | 11.97 | 45.85 | 68.46 | 39.61 | 0 | 0 |
| realtime | sqlite | small | 1 | off | document.update | ok | 1 | 2 | 29.88 | 45.71 | 45.71 | 1 | 2 | 0 |
| issues | sqlite | small | 10 | off | issue.create | ok | 1 | 3 | 38.35 | 45.58 | 45.58 | 1.5 | 0 | 0 |
| documents-api | postgres | medium | 1 | off | document.detail | ok | 2 | 1 | 38.58 | 45.47 | 45.47 | 0.5 | 0 | 0 |
| comments | mysql | small | 10 | off | issue.update | ok | 3 | 8 | 33.71 | 45.34 | 45.34 | 4.01 | 0 | 0 |
| documents-api | postgres | medium | 1 | on | document.update | ok | 1 | 1 | 45.18 | 45.18 | 45.18 | 0.5 | 1 | 0 |
| session | postgres | small | 50 | off | sync.changes | ok | 3 | 37 | 12.52 | 45.07 | 492.53 | 18.56 | 0 | 0 |
| mixed | postgres | small | 10 | on | document.detail | ok | 2 | 1 | 19.32 | 44.86 | 44.86 | 0.5 | 0 | 0 |
| search | sqlite | small | burst | on | notifications | ok | 3 | 17 | 6.76 | 44.79 | 44.79 | 8.54 | 0 | 0 |
| realtime | postgres | small | 1 | on | document.update | ok | 2 | 1 | 41.6 | 44.75 | 44.75 | 0.5 | 1 | 0 |
| integrations | postgres | small | 1 | on | search | ok | 1 | 1 | 44.75 | 44.75 | 44.75 | 0.5 | 0 | 0 |
| issues | postgres | medium | 10 | off | issue.detail | ok | 3 | 5 | 21.07 | 44.71 | 44.71 | 2.51 | 2 | 0 |
| mixed | mysql | small | 1 | off | project.list | ok | 1 | 2 | 23.2 | 44.4 | 44.4 | 1 | 0 | 0 |
| projects | postgres | small | 1 | on | search | ok | 2 | 1 | 44.39 | 44.39 | 44.39 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 50 | off | label.delete | ok | 2 | 1 | 44.24 | 44.24 | 44.24 | 0.5 | 0 | 0 |
| mixed | mysql | medium | 1 | on | document.detail | ok | 1 | 1 | 43.97 | 43.97 | 43.97 | 0.5 | 0 | 0 |
| projects | sqlite | small | 10 | on | project.list | ok | 3 | 14 | 10.42 | 43.83 | 43.83 | 7.01 | 0 | 0 |
| session | postgres | medium | 1 | off | document.detail | ok | 1 | 1 | 43.76 | 43.76 | 43.76 | 0.5 | 0 | 0 |
| mixed | mysql | small | 10 | on | issue.list | ok | 3 | 7 | 12.4 | 43.52 | 43.52 | 3.51 | 0 | 0 |
| realtime | sqlite | medium | 10 | off | issue.comment | ok | 3 | 7 | 7.51 | 43.4 | 43.4 | 3.5 | 1 | 0 |
| mixed | sqlite | small | 10 | off | document.create | ok | 1 | 1 | 43.35 | 43.35 | 43.35 | 0.5 | 0 | 0 |
| projects | mysql | medium | 1 | off | project.list | ok | 2 | 1 | 43.23 | 43.29 | 43.29 | 0.5 | 0 | 0 |
| issues | mysql | small | 10 | on | issue.delete.create | ok | 2 | 1 | 36.93 | 43.16 | 43.16 | 0.5 | 0 | 0 |
| documents-api | sqlite | small | 10 | on | issue.detail | ok | 3 | 1 | 1.05 | 43.09 | 43.09 | 0.5 | 0 | 0 |
| integrations | mysql | small | 1 | off | workflow.runs | ok | 3 | 1 | 42.85 | 42.85 | 42.85 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | small | 50 | on | apikey.issue.list | ok | 3 | 60 | 14.7 | 42.84 | 96.37 | 30.11 | 0 | 0 |
| mixed | mysql | medium | 1 | on | issue.detail | ok | 1 | 1 | 42.83 | 42.83 | 42.83 | 0.5 | 0 | 0 |
| search | sqlite | medium | 10 | on | document.detail | ok | 3 | 2 | 10.98 | 42.76 | 42.76 | 1 | 0 | 0 |
| mixed | postgres | small | 50 | off | notifications | ok | 3 | 7 | 25.07 | 42.73 | 42.73 | 3.51 | 0 | 0 |
| documents-api | postgres | medium | 10 | off | sync.changes | ok | 3 | 2 | 9.34 | 42.67 | 42.67 | 1.01 | 0 | 0 |
| search | sqlite | medium | 200 | on | notifications | ok | 3 | 18 | 1.28 | 42.67 | 42.67 | 9.05 | 0 | 0 |
| mixed | postgres | small | 1 | off | project.list | ok | 1 | 1 | 42.61 | 42.61 | 42.61 | 0.5 | 0 | 0 |
| issues | postgres | medium | 1 | on | issue.detail | ok | 1 | 1 | 42.38 | 42.38 | 42.38 | 0.5 | 0 | 0 |
| integrations | mysql | small | 1 | on | workflow.runs | ok | 3 | 3 | 38.65 | 42.27 | 42.27 | 1.5 | 0 | 0 |
| documents-api | postgres | small | 1 | on | document.detail | ok | 3 | 2 | 41.01 | 42.18 | 42.18 | 1 | 0 | 0 |
| projects | postgres | medium | 1 | off | project.list | ok | 3 | 2 | 37.05 | 42.15 | 42.15 | 1 | 0 | 0 |
| mixed | sqlite | small | 50 | off | view.delete | ok | 2 | 1 | 35.45 | 42.11 | 42.11 | 0.5 | 0 | 0 |
| projects | postgres | small | 50 | on | issue.list | ok | 3 | 27 | 21.99 | 41.73 | 75.16 | 13.55 | 0 | 0 |
| session | postgres | medium | 10 | on | sync.changes | ok | 3 | 9 | 10.06 | 41.69 | 41.69 | 4.51 | 0 | 0 |
| inbox | postgres | medium | 10 | off | issue.detail | ok | 3 | 3 | 18.36 | 41.34 | 41.34 | 1.51 | 0 | 0 |
| integrations | mysql | medium | 1 | off | workflow.runs | ok | 1 | 2 | 28.72 | 41.26 | 41.26 | 1 | 0 | 0 |
| mixed | mysql | small | 10 | on | issue.detail | ok | 3 | 11 | 10.74 | 41.23 | 41.23 | 5.52 | 0 | 0 |
| search | mysql | small | 1 | on | document.detail | ok | 2 | 1 | 31.1 | 40.95 | 40.95 | 0.5 | 0 | 0 |
| api-sdk-mcp | mysql | small | 1 | on | issue.list | ok | 3 | 1 | 40.83 | 40.83 | 40.83 | 0.5 | 0 | 0 |
| mixed | postgres | medium | 10 | on | project.list | ok | 1 | 2 | 38.12 | 40.59 | 40.59 | 1.01 | 0 | 0 |
| mixed | mysql | medium | 10 | off | project.list | ok | 1 | 1 | 40.58 | 40.58 | 40.58 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 10 | off | view.create | ok | 1 | 1 | 40.41 | 40.41 | 40.41 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | 1 | on | document.update | ok | 1 | 1 | 40.31 | 40.31 | 40.31 | 0.5 | 1 | 0 |
| realtime | sqlite | small | 10 | off | issue.detail | ok | 3 | 10 | 0.84 | 40.3 | 40.3 | 5 | 0 | 0 |
| session | mysql | small | 10 | off | project.list | ok | 3 | 5 | 23.22 | 40.22 | 40.22 | 2.51 | 0 | 0 |
| realtime | sqlite | medium | 10 | off | issue.detail | ok | 3 | 12 | 0.95 | 40.14 | 40.14 | 6.01 | 10 | 0 |
| projects | sqlite | medium | 1 | off | project.update | ok | 2 | 1 | 40.07 | 40.07 | 40.07 | 0.5 | 0 | 0 |
| api-sdk-mcp | mysql | small | 1 | off | project.list | ok | 3 | 1 | 39.44 | 40.06 | 40.06 | 0.5 | 0 | 0 |
| api-sdk-mcp | mysql | medium | 1 | off | document.detail | ok | 1 | 1 | 39.98 | 39.98 | 39.98 | 0.5 | 0 | 0 |
| realtime | mysql | small | 1 | on | document.update | ok | 2 | 1 | 39.89 | 39.89 | 39.89 | 0.5 | 1 | 0 |
| api-sdk-mcp | sqlite | small | 50 | on | document.detail | ok | 3 | 32 | 6.13 | 39.53 | 95.67 | 16.03 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 1 | off | issue.detail | ok | 1 | 2 | 19.96 | 39.4 | 39.4 | 1 | 0 | 0 |
| projects | postgres | small | 1 | off | project.list | ok | 3 | 2 | 39.39 | 39.39 | 39.39 | 1 | 0 | 0 |
| api-sdk-mcp | postgres | small | 50 | on | issue.list | ok | 3 | 40 | 16.12 | 39.37 | 87.11 | 20.23 | 0 | 0 |
| api-sdk-mcp | mysql | small | 10 | on | search | ok | 3 | 7 | 33.27 | 39.33 | 39.33 | 3.51 | 0 | 0 |
| issues | sqlite | small | 10 | on | issue.detail | ok | 3 | 8 | 1.31 | 39.21 | 39.21 | 4.01 | 0 | 0 |
| session | postgres | medium | 10 | off | notifications | ok | 3 | 5 | 9.69 | 39.11 | 39.11 | 2.52 | 0 | 0 |
| session | sqlite | small | 1 | on | search | ok | 1 | 1 | 38.96 | 38.96 | 38.96 | 0.5 | 0 | 0 |
| realtime | sqlite | medium | 1 | on | project.update | ok | 2 | 1 | 38.92 | 38.92 | 38.92 | 0.5 | 0 | 0 |
| session | mysql | medium | 1 | on | issue.list | ok | 1 | 1 | 38.89 | 38.89 | 38.89 | 0.5 | 0 | 0 |
| projects | postgres | small | 10 | on | issue.list | ok | 3 | 5 | 15.29 | 38.77 | 38.77 | 2.51 | 0 | 0 |
| comments | sqlite | small | 50 | on | sync.changes | ok | 3 | 26 | 7.82 | 38.67 | 44.92 | 13.04 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 50 | on | project.list | ok | 3 | 27 | 12.6 | 38.59 | 40.6 | 13.52 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 10 | on | issue.detail | ok | 3 | 7 | 14.62 | 38.56 | 38.56 | 3.51 | 2 | 0 |
| inbox | sqlite | small | 10 | on | search | ok | 3 | 3 | 37.13 | 38.39 | 38.39 | 1.5 | 0 | 0 |
| search | postgres | small | 1 | on | document.detail | ok | 2 | 1 | 38.21 | 38.21 | 38.21 | 0.5 | 0 | 0 |
| api-sdk-mcp | mysql | medium | 1 | on | issue.detail | ok | 1 | 1 | 37.93 | 37.93 | 37.93 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 50 | off | issue.groups | ok | 3 | 6 | 14.08 | 37.9 | 37.9 | 3.01 | 0 | 0 |
| integrations | mysql | medium | 1 | off | project.list | ok | 1 | 1 | 37.79 | 37.79 | 37.79 | 0.5 | 0 | 0 |
| inbox | mysql | medium | 1 | on | issue.list | ok | 3 | 1 | 37.66 | 37.66 | 37.66 | 0.5 | 0 | 0 |
| comments | sqlite | medium | 200 | on | sync.changes | ok | 3 | 46 | 1.55 | 37.58 | 150.43 | 23.12 | 0 | 0 |
| inbox | mysql | small | 1 | off | issue.list | ok | 1 | 1 | 37.49 | 37.49 | 37.49 | 0.5 | 0 | 0 |
| mixed | mysql | medium | 1 | off | issue.comment | ok | 1 | 1 | 37.48 | 37.48 | 37.48 | 0.5 | 0 | 0 |
| issues | sqlite | medium | 10 | on | issue.delete.create | ok | 1 | 1 | 37.44 | 37.44 | 37.44 | 0.5 | 0 | 0 |
| projects | mysql | small | 1 | off | project.list | ok | 3 | 2 | 36.14 | 37.17 | 37.17 | 1 | 0 | 0 |
| api-sdk-mcp | postgres | small | 10 | on | document.detail | ok | 3 | 3 | 22.98 | 37.05 | 37.05 | 1.5 | 0 | 0 |
| integrations | mysql | small | 10 | off | issue.list | ok | 3 | 4 | 10.72 | 36.94 | 36.94 | 2.01 | 0 | 0 |
| session | sqlite | small | 50 | off | sync.changes | ok | 3 | 36 | 0.84 | 36.92 | 70.62 | 18.02 | 0 | 0 |
| api-sdk-mcp | mysql | small | 10 | on | document.detail | ok | 3 | 6 | 21.76 | 36.9 | 36.9 | 3.01 | 0 | 0 |
| documents-api | sqlite | small | 1 | off | document.detail | ok | 3 | 1 | 26.76 | 36.62 | 36.62 | 0.5 | 0 | 0 |
| issues | sqlite | small | 10 | on | issue.comment | ok | 3 | 3 | 19.52 | 36.6 | 36.6 | 1.5 | 0 | 0 |
| api-sdk-mcp | postgres | small | 10 | off | project.list | ok | 3 | 4 | 19.82 | 36.52 | 36.52 | 2.01 | 0 | 0 |
| issues | sqlite | small | 10 | off | issue.delete.create | ok | 2 | 2 | 26.65 | 36.5 | 36.5 | 1 | 0 | 0 |
| api-sdk-mcp | mysql | small | 1 | off | issue.list | ok | 2 | 1 | 36.36 | 36.36 | 36.36 | 0.5 | 0 | 0 |
| projects | postgres | medium | 1 | on | project.detail | ok | 2 | 1 | 25.77 | 36.36 | 36.36 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 50 | off | issue.delete.create | ok | 2 | 1 | 28.65 | 36.36 | 36.36 | 0.5 | 0 | 0 |
| realtime | sqlite | small | 10 | off | issue.comment | ok | 3 | 8 | 7.48 | 36.32 | 36.32 | 4 | 0 | 0 |
| realtime | postgres | medium | 50 | on | notifications | ok | 3 | 19 | 20.43 | 36.16 | 978.08 | 9.71 | 0 | 0 |
| mixed | mysql | small | 10 | off | project.list | ok | 1 | 3 | 21.66 | 36.06 | 36.06 | 1.5 | 0 | 0 |
| api-sdk-mcp | postgres | small | 50 | on | project.list | ok | 3 | 25 | 18.55 | 35.95 | 36.15 | 12.55 | 0 | 0 |
| mixed | postgres | small | 10 | off | project.list | ok | 2 | 1 | 34.7 | 35.91 | 35.91 | 0.5 | 0 | 0 |
| issues | mysql | small | 1 | on | issue.list | ok | 1 | 1 | 35.87 | 35.87 | 35.87 | 0.5 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 10 | off | document.detail | ok | 3 | 3 | 20.83 | 35.68 | 35.68 | 1.5 | 0 | 0 |
| mixed | sqlite | small | 10 | off | view.delete | ok | 1 | 1 | 35.67 | 35.67 | 35.67 | 0.5 | 0 | 0 |
| api-sdk-mcp | mysql | small | 1 | on | apikey.issue.list | ok | 3 | 2 | 24.13 | 35.66 | 35.66 | 1 | 0 | 0 |
| mixed | sqlite | small | 10 | off | issue.update | ok | 3 | 6 | 11.44 | 35.66 | 35.66 | 3 | 0 | 0 |
| comments | postgres | small | 50 | off | notifications | ok | 3 | 15 | 11.87 | 35.63 | 38.01 | 7.52 | 0 | 0 |
| comments | mysql | medium | 1 | off | sync.changes | ok | 1 | 1 | 35.56 | 35.56 | 35.56 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 10 | off | document.delete | ok | 1 | 1 | 35.55 | 35.55 | 35.55 | 0.5 | 0 | 0 |
| api-sdk-mcp | mysql | small | 10 | off | project.list | ok | 3 | 5 | 23.76 | 35.52 | 35.52 | 2.51 | 0 | 0 |
| api-sdk-mcp | postgres | small | 1 | off | project.list | ok | 1 | 1 | 35.5 | 35.5 | 35.5 | 0.5 | 0 | 0 |
| integrations | postgres | small | 1 | off | workflow.runs | ok | 1 | 2 | 34.69 | 35.42 | 35.42 | 1 | 0 | 0 |
| realtime | sqlite | medium | 1 | off | issue.update | ok | 3 | 2 | 21.4 | 35.37 | 35.37 | 1 | 0 | 0 |
| documents-api | sqlite | small | 10 | off | sync.changes | ok | 3 | 6 | 3.24 | 35.27 | 35.27 | 3 | 0 | 0 |
| realtime | sqlite | medium | 10 | on | issue.comment | ok | 3 | 8 | 16.08 | 35.24 | 35.24 | 4.01 | 2 | 0 |
| search | mysql | small | 1 | off | document.detail | ok | 2 | 1 | 30.23 | 35.1 | 35.1 | 0.5 | 0 | 0 |
| mixed | mysql | small | 1 | on | issue.list | ok | 1 | 1 | 35.09 | 35.09 | 35.09 | 0.5 | 0 | 0 |
| integrations | mysql | small | 10 | on | issue.list | ok | 3 | 4 | 14.2 | 34.89 | 34.89 | 2 | 0 | 0 |
| comments | sqlite | small | 10 | off | issue.comment | ok | 3 | 17 | 9.34 | 34.86 | 34.86 | 8.51 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 1 | on | apikey.issue.list | ok | 2 | 2 | 18.69 | 34.85 | 34.85 | 1 | 0 | 0 |
| mixed | postgres | medium | 10 | on | issue.history | ok | 3 | 1 | 14.27 | 34.72 | 34.72 | 0.5 | 1 | 0 |
| inbox | postgres | medium | 10 | off | notifications | ok | 3 | 21 | 9.12 | 34.65 | 50.32 | 10.59 | 0 | 0 |
| documents-api | sqlite | small | 1 | off | document.delete | ok | 1 | 1 | 34.62 | 34.62 | 34.62 | 0.5 | 0 | 0 |
| integrations | mysql | small | 1 | off | issue.list | ok | 1 | 2 | 33.82 | 34.38 | 34.38 | 1 | 0 | 0 |
| integrations | postgres | small | 1 | off | project.list | ok | 2 | 1 | 34.27 | 34.27 | 34.27 | 0.5 | 0 | 0 |
| integrations | sqlite | small | 10 | on | notifications | ok | 3 | 4 | 1.03 | 34.18 | 34.18 | 2 | 0 | 0 |
| mixed | postgres | medium | 1 | off | sync.changes | ok | 1 | 1 | 33.96 | 33.96 | 33.96 | 0.5 | 0 | 0 |
| projects | sqlite | small | 10 | off | issue.groups | ok | 3 | 7 | 3.23 | 33.96 | 33.96 | 3.5 | 0 | 0 |
| comments | postgres | small | 1 | off | issue.update | ok | 1 | 1 | 33.92 | 33.92 | 33.92 | 0.5 | 0 | 0 |
| session | sqlite | small | 10 | on | sync.changes | ok | 3 | 6 | 1.49 | 33.84 | 33.84 | 3 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 10 | on | apikey.issue.list | ok | 3 | 13 | 16.61 | 33.71 | 33.71 | 6.51 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 10 | off | sync.changes | ok | 3 | 3 | 3.48 | 33.64 | 33.64 | 1.5 | 0 | 0 |
| projects | mysql | small | 10 | off | issue.list | ok | 3 | 4 | 16.69 | 33.63 | 33.63 | 2.01 | 0 | 0 |
| mixed | postgres | small | 1 | on | issue.list | ok | 1 | 1 | 33.59 | 33.59 | 33.59 | 0.5 | 0 | 0 |
| integrations | postgres | small | 10 | on | project.list | ok | 3 | 6 | 16.63 | 33.43 | 33.43 | 3.01 | 0 | 0 |
| projects | sqlite | small | 10 | on | project.detail | ok | 3 | 12 | 15.02 | 33.33 | 33.33 | 6.01 | 0 | 0 |
| mixed | postgres | small | 50 | on | loop.settings | ok | 2 | 1 | 4.33 | 33.26 | 33.26 | 0.51 | 0 | 0 |
| session | postgres | small | 1 | on | project.list | ok | 1 | 1 | 33.11 | 33.11 | 33.11 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 10 | off | document.detail | ok | 1 | 1 | 33.09 | 33.09 | 33.09 | 0.5 | 0 | 0 |
| issues | mysql | small | 10 | off | sync.changes | ok | 3 | 2 | 8.35 | 32.97 | 32.97 | 1 | 0 | 0 |
| inbox | mysql | medium | 1 | off | issue.list | ok | 1 | 1 | 32.92 | 32.92 | 32.92 | 0.5 | 0 | 0 |
| session | mysql | small | 1 | on | issue.list | ok | 1 | 1 | 32.88 | 32.88 | 32.88 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 10 | on | sync.changes | ok | 1 | 2 | 23.55 | 32.86 | 32.86 | 1 | 0 | 0 |
| projects | mysql | small | 1 | on | issue.list | ok | 2 | 1 | 28.24 | 32.85 | 32.85 | 0.5 | 0 | 0 |
| projects | sqlite | medium | 10 | on | project.detail | ok | 3 | 13 | 12.75 | 32.84 | 32.84 | 6.51 | 0 | 0 |
| session | mysql | small | 10 | on | sync.changes | ok | 3 | 8 | 8.14 | 32.71 | 32.71 | 4.01 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 1 | on | search | ok | 1 | 1 | 32.69 | 32.69 | 32.69 | 0.5 | 0 | 0 |
| inbox | sqlite | small | 10 | off | issue.detail | ok | 3 | 8 | 3.16 | 32.67 | 32.67 | 4 | 0 | 0 |
| projects | sqlite | medium | 200 | on | notifications | ok | 3 | 28 | 2.4 | 32.34 | 34.3 | 14.07 | 0 | 0 |
| inbox | mysql | small | 1 | on | issue.list | ok | 1 | 1 | 32.33 | 32.33 | 32.33 | 0.5 | 0 | 0 |
| session | postgres | small | 10 | off | project.list | ok | 3 | 2 | 26.12 | 32.27 | 32.27 | 1 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 1 | on | document.detail | ok | 1 | 2 | 30.59 | 32.17 | 32.17 | 1 | 0 | 0 |
| projects | mysql | small | 1 | on | project.list | ok | 2 | 1 | 32.11 | 32.11 | 32.11 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 1 | off | team.settings | ok | 1 | 1 | 32.04 | 32.04 | 32.04 | 0.5 | 0 | 0 |
| integrations | mysql | small | 1 | on | issue.list | ok | 1 | 1 | 32.01 | 32.01 | 32.01 | 0.5 | 0 | 0 |
| search | postgres | small | 1 | on | issue.list | ok | 2 | 1 | 31.99 | 31.99 | 31.99 | 0.5 | 0 | 0 |
| projects | postgres | small | 1 | on | project.list | ok | 3 | 1 | 31.89 | 31.89 | 31.89 | 0.5 | 0 | 0 |
| issues | sqlite | small | 10 | on | issue.update | ok | 3 | 4 | 16.82 | 31.86 | 31.86 | 2 | 0 | 0 |
| mixed | mysql | small | 10 | on | document.update | ok | 1 | 1 | 31.78 | 31.78 | 31.78 | 0.5 | 1 | 0 |
| api-sdk-mcp | postgres | small | 1 | on | apikey.issue.list | ok | 2 | 2 | 29.43 | 31.76 | 31.76 | 1 | 0 | 0 |
| mixed | postgres | medium | 10 | on | project.detail | ok | 2 | 1 | 31.7 | 31.7 | 31.7 | 0.5 | 0 | 0 |
| mixed | mysql | small | 1 | off | issue.history | ok | 1 | 1 | 31.67 | 31.67 | 31.67 | 0.5 | 0 | 0 |
| integrations | postgres | small | 1 | on | project.list | ok | 1 | 1 | 31.66 | 31.66 | 31.66 | 0.5 | 0 | 0 |
| issues | postgres | small | 1 | on | issue.list | ok | 3 | 2 | 28.75 | 31.65 | 31.65 | 1 | 0 | 0 |
| comments | sqlite | medium | 50 | on | sync.changes | ok | 3 | 21 | 2.82 | 31.49 | 84.87 | 10.52 | 0 | 0 |
| issues | sqlite | small | 10 | off | issue.list | ok | 3 | 15 | 6.07 | 31.39 | 31.39 | 7.51 | 0 | 0 |
| integrations | mysql | small | 10 | on | project.list | ok | 3 | 6 | 15.49 | 31.34 | 31.34 | 3 | 0 | 0 |
| session | postgres | small | burst | off | notifications | ok | 3 | 83 | 8.9 | 31.13 | 79.58 | 41.75 | 0 | 0 |
| projects | postgres | small | 50 | on | issue.detail | ok | 3 | 5 | 14.01 | 31.12 | 31.12 | 2.51 | 0 | 0 |
| mixed | sqlite | small | 10 | off | admin.api-keys | ok | 1 | 1 | 30.96 | 30.96 | 30.96 | 0.5 | 0 | 0 |
| realtime | sqlite | medium | 1 | on | issue.update | ok | 2 | 2 | 26.19 | 30.9 | 30.9 | 1 | 0 | 0 |
| projects | mysql | small | 10 | on | issue.groups | ok | 3 | 5 | 8.96 | 30.89 | 30.89 | 2.51 | 0 | 0 |
| projects | postgres | small | 10 | off | issue.list | ok | 3 | 6 | 12.33 | 30.86 | 30.86 | 3.01 | 0 | 0 |
| comments | sqlite | small | 10 | on | issue.comment | ok | 3 | 15 | 17.42 | 30.85 | 32.03 | 7.51 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 10 | off | notifications | ok | 2 | 2 | 10.42 | 30.82 | 30.82 | 1 | 0 | 0 |
| mixed | mysql | small | 10 | on | project.detail | ok | 3 | 1 | 21.15 | 30.8 | 30.8 | 0.5 | 0 | 0 |
| projects | mysql | small | 10 | on | issue.list | ok | 3 | 6 | 15.23 | 30.53 | 30.53 | 3.01 | 0 | 0 |
| realtime | sqlite | small | 1 | on | issue.update | ok | 1 | 4 | 24.69 | 30.51 | 30.51 | 2 | 0 | 0 |
| api-sdk-mcp | postgres | small | 1 | on | project.list | ok | 1 | 1 | 30.36 | 30.36 | 30.36 | 0.5 | 0 | 0 |
| projects | postgres | small | 10 | on | issue.groups | ok | 3 | 7 | 13.14 | 30.35 | 30.35 | 3.51 | 0 | 0 |
| session | postgres | small | 1 | on | document.detail | ok | 2 | 1 | 30.33 | 30.33 | 30.33 | 0.5 | 0 | 0 |
| documents-api | mysql | medium | 1 | on | issue.list | ok | 2 | 1 | 30.32 | 30.32 | 30.32 | 0.5 | 0 | 0 |
| session | postgres | medium | 1 | off | issue.list | ok | 1 | 1 | 30.29 | 30.29 | 30.29 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | small | 50 | on | sync.changes | ok | 3 | 13 | 12.84 | 30.24 | 30.24 | 6.52 | 0 | 0 |
| issues | sqlite | medium | 1 | on | issue.update | ok | 2 | 1 | 30.23 | 30.23 | 30.23 | 0.5 | 0 | 0 |
| issues | mysql | small | 1 | off | issue.list | ok | 2 | 1 | 27.7 | 30.21 | 30.21 | 0.5 | 0 | 0 |
| realtime | postgres | medium | 10 | on | sync.changes | ok | 3 | 4 | 6.58 | 30.21 | 30.21 | 2 | 0 | 0 |
| inbox | postgres | small | 50 | on | issue.list | ok | 3 | 27 | 14.24 | 30.15 | 32.85 | 13.57 | 0 | 0 |
| mixed | sqlite | small | 10 | on | search | ok | 3 | 3 | 17.34 | 29.92 | 29.92 | 1.5 | 0 | 0 |
| session | mysql | small | 10 | on | document.detail | ok | 2 | 3 | 21.15 | 29.91 | 29.91 | 1.5 | 0 | 0 |
| search | mysql | medium | 1 | off | issue.list | ok | 1 | 1 | 29.87 | 29.87 | 29.87 | 0.5 | 0 | 0 |
| issues | mysql | medium | 1 | on | issue.list | ok | 2 | 1 | 29.85 | 29.85 | 29.85 | 0.5 | 0 | 0 |
| search | mysql | small | 1 | off | issue.list | ok | 1 | 1 | 29.71 | 29.71 | 29.71 | 0.5 | 0 | 0 |
| session | mysql | small | 10 | off | issue.list | ok | 3 | 10 | 12.47 | 29.6 | 29.6 | 5.01 | 0 | 0 |
| issues | sqlite | medium | 10 | on | issue.list | ok | 3 | 10 | 2.74 | 29.58 | 29.58 | 5.01 | 0 | 0 |
| api-sdk-mcp | mysql | small | 1 | on | project.list | ok | 1 | 1 | 29.41 | 29.41 | 29.41 | 0.5 | 0 | 0 |
| documents-api | postgres | small | 1 | on | issue.list | ok | 3 | 1 | 29.34 | 29.34 | 29.34 | 0.5 | 0 | 0 |
| session | mysql | small | 50 | off | notifications | ok | 3 | 25 | 6.39 | 29.32 | 29.32 | 12.53 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 10 | off | sync.changes | ok | 2 | 1 | 29.31 | 29.31 | 29.31 | 0.5 | 0 | 0 |
| inbox | mysql | small | 10 | on | issue.list | ok | 3 | 4 | 20.57 | 29.26 | 29.26 | 2 | 0 | 0 |
| comments | postgres | medium | 1 | on | sync.changes | ok | 1 | 2 | 11.93 | 29.22 | 29.22 | 1 | 0 | 0 |
| issues | sqlite | small | 1 | off | issue.delete | ok | 1 | 1 | 29.17 | 29.17 | 29.17 | 0.5 | 0 | 0 |
| realtime | postgres | small | 1 | off | sync.changes | ok | 1 | 3 | 17.05 | 29.16 | 29.16 | 1.5 | 0 | 0 |
| mixed | sqlite | small | 50 | on | admin.api-keys | ok | 2 | 1 | 2.29 | 29.14 | 29.14 | 0.5 | 0 | 0 |
| mixed | postgres | medium | 10 | off | account.settings | ok | 1 | 1 | 29.11 | 29.11 | 29.11 | 0.51 | 0 | 0 |
| session | mysql | small | 50 | off | issue.list | ok | 3 | 25 | 15.77 | 28.8 | 31.11 | 12.53 | 0 | 0 |
| api-sdk-mcp | postgres | small | 1 | on | issue.list | ok | 2 | 2 | 26.88 | 28.8 | 28.8 | 1 | 0 | 0 |
| documents-api | sqlite | small | 10 | off | issue.list | ok | 3 | 4 | 4.34 | 28.72 | 28.72 | 2 | 0 | 0 |
| session | sqlite | small | 10 | on | search | ok | 3 | 1 | 23.74 | 28.57 | 28.57 | 0.5 | 0 | 0 |
| session | mysql | small | 1 | off | document.detail | ok | 2 | 1 | 28.53 | 28.53 | 28.53 | 0.5 | 0 | 0 |
| integrations | mysql | medium | 1 | on | issue.list | ok | 2 | 1 | 28.35 | 28.35 | 28.35 | 0.5 | 0 | 0 |
| mixed | mysql | medium | 10 | off | project.detail | ok | 2 | 1 | 28.35 | 28.35 | 28.35 | 0.5 | 0 | 0 |
| projects | sqlite | small | 1 | off | project.list | ok | 1 | 1 | 28.29 | 28.29 | 28.29 | 0.5 | 0 | 0 |
| comments | sqlite | small | 10 | on | search | ok | 2 | 4 | 14.39 | 28.13 | 28.13 | 2 | 0 | 0 |
| realtime | postgres | medium | 10 | off | issue.detail | ok | 3 | 7 | 10.07 | 28.12 | 28.12 | 3.52 | 6 | 0 |
| session | postgres | small | 10 | on | project.list | ok | 3 | 5 | 14.34 | 28.1 | 28.1 | 2.51 | 0 | 0 |
| mixed | sqlite | small | 10 | off | issue.list | ok | 3 | 8 | 5.83 | 28.05 | 28.05 | 4.01 | 0 | 0 |
| projects | postgres | small | 1 | on | issue.list | ok | 2 | 1 | 28.01 | 28.01 | 28.01 | 0.5 | 0 | 0 |
| integrations | postgres | small | 10 | on | issue.list | ok | 3 | 5 | 14.93 | 27.99 | 27.99 | 2.51 | 0 | 0 |
| documents-api | sqlite | medium | 1 | off | document.update | ok | 1 | 3 | 20.17 | 27.93 | 27.93 | 1.5 | 3 | 0 |
| search | mysql | small | 10 | on | document.detail | ok | 3 | 6 | 20.01 | 27.92 | 27.92 | 3.01 | 0 | 0 |
| mixed | mysql | small | 1 | off | issue.list | ok | 1 | 1 | 27.82 | 27.82 | 27.82 | 0.5 | 0 | 0 |
| issues | sqlite | medium | 50 | on | sync.changes | ok | 3 | 6 | 1.56 | 27.79 | 27.79 | 3.01 | 0 | 0 |
| inbox | postgres | small | 50 | on | issue.detail | ok | 3 | 30 | 9.65 | 27.72 | 35.97 | 15.04 | 0 | 0 |
| inbox | sqlite | small | 10 | off | sync.changes | ok | 3 | 14 | 2.9 | 27.7 | 27.7 | 7.01 | 0 | 0 |
| mixed | mysql | small | 10 | on | apikey.issue.list | ok | 3 | 2 | 17.78 | 27.63 | 27.63 | 1 | 0 | 0 |
| projects | mysql | small | 10 | on | project.list | ok | 3 | 7 | 18.33 | 27.55 | 27.55 | 3.51 | 0 | 0 |
| session | mysql | small | 50 | off | sync.changes | ok | 3 | 31 | 14.23 | 27.47 | 30.45 | 15.53 | 0 | 0 |
| comments | sqlite | small | 10 | on | issue.update | ok | 3 | 9 | 13.39 | 27.45 | 27.45 | 4.5 | 0 | 0 |
| comments | sqlite | medium | 1 | on | issue.update | ok | 2 | 1 | 27.42 | 27.42 | 27.42 | 0.5 | 0 | 0 |
| session | postgres | medium | 1 | on | sync.changes | ok | 1 | 2 | 15.67 | 27.33 | 27.33 | 1 | 0 | 0 |
| documents-api | sqlite | small | 10 | on | search | ok | 3 | 2 | 18.8 | 27.18 | 27.18 | 1 | 0 | 0 |
| mixed | sqlite | medium | 1 | off | workflow.runs | ok | 1 | 1 | 27.18 | 27.18 | 27.18 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 1 | off | issue.update | ok | 2 | 1 | 27.1 | 27.1 | 27.1 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 1 | off | issue.comment | ok | 1 | 1 | 27.1 | 27.1 | 27.1 | 0.5 | 0 | 0 |
| issues | mysql | small | 1 | on | sync.changes | ok | 1 | 1 | 26.9 | 26.9 | 26.9 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 50 | on | admin.oauth-apps | ok | 2 | 1 | 3.8 | 26.89 | 26.89 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | small | 10 | on | apikey.issue.list | ok | 3 | 12 | 15.33 | 26.85 | 26.85 | 6.01 | 0 | 0 |
| comments | postgres | small | 1 | off | sync.changes | ok | 1 | 2 | 14.85 | 26.8 | 26.8 | 1 | 0 | 0 |
| documents-api | sqlite | small | 10 | on | document.update | ok | 3 | 11 | 6.52 | 26.77 | 26.77 | 5.51 | 9 | 0 |
| api-sdk-mcp | postgres | small | 10 | off | document.detail | ok | 3 | 5 | 21.16 | 26.71 | 26.71 | 2.5 | 0 | 0 |
| mixed | postgres | medium | 10 | on | apikey.issue.list | ok | 2 | 2 | 18.87 | 26.67 | 26.67 | 1.01 | 0 | 0 |
| mixed | postgres | medium | 1 | off | issue.detail | ok | 1 | 1 | 26.62 | 26.62 | 26.62 | 0.5 | 0 | 0 |
| integrations | postgres | small | 1 | on | issue.list | ok | 1 | 1 | 26.58 | 26.58 | 26.58 | 0.5 | 0 | 0 |
| session | sqlite | small | 10 | on | notifications | ok | 3 | 3 | 12.36 | 26.55 | 26.55 | 1.5 | 0 | 0 |
| session | postgres | small | 10 | off | issue.list | ok | 3 | 7 | 12.42 | 26.37 | 26.37 | 3.51 | 0 | 0 |
| search | sqlite | medium | 50 | on | notifications | ok | 3 | 4 | 7.22 | 26.36 | 26.36 | 2.01 | 0 | 0 |
| inbox | mysql | medium | 1 | on | issue.detail | ok | 1 | 1 | 26.29 | 26.29 | 26.29 | 0.5 | 0 | 0 |
| session | mysql | small | 10 | on | issue.list | ok | 3 | 9 | 12.47 | 26.25 | 26.25 | 4.51 | 0 | 0 |
| realtime | sqlite | medium | 50 | on | notifications | ok | 3 | 17 | 1.65 | 26.25 | 26.25 | 8.54 | 0 | 0 |
| integrations | mysql | small | 1 | off | project.list | ok | 1 | 1 | 26.22 | 26.22 | 26.22 | 0.5 | 0 | 0 |
| mixed | mysql | small | 10 | off | apikey.issue.list | ok | 1 | 3 | 14.22 | 26.11 | 26.11 | 1.5 | 0 | 0 |
| comments | sqlite | small | 1 | on | issue.comment | ok | 3 | 2 | 21.31 | 26.11 | 26.11 | 1 | 0 | 0 |
| projects | mysql | medium | 1 | on | issue.list | ok | 1 | 1 | 25.97 | 25.97 | 25.97 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | small | 10 | on | issue.list | ok | 3 | 8 | 16.12 | 25.89 | 25.89 | 4.01 | 0 | 0 |
| session | sqlite | small | 1 | off | project.list | ok | 1 | 1 | 25.83 | 25.83 | 25.83 | 0.5 | 0 | 0 |
| issues | sqlite | small | 10 | on | issue.create | ok | 3 | 1 | 24.27 | 25.83 | 25.83 | 0.5 | 0 | 0 |
| search | postgres | small | 10 | on | document.detail | ok | 3 | 4 | 20.63 | 25.68 | 25.68 | 2.01 | 0 | 0 |
| mixed | sqlite | small | 50 | off | loop.list | ok | 3 | 2 | 10.6 | 25.65 | 25.65 | 1 | 0 | 0 |
| session | mysql | small | 1 | off | issue.list | ok | 2 | 1 | 25.64 | 25.64 | 25.64 | 0.5 | 0 | 0 |
| issues | mysql | medium | 1 | on | issue.detail | ok | 2 | 1 | 24.44 | 25.64 | 25.64 | 0.5 | 0 | 0 |
| projects | mysql | small | 1 | on | project.detail | ok | 1 | 1 | 25.63 | 25.63 | 25.63 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | small | 10 | off | sync.changes | ok | 3 | 4 | 14.2 | 25.62 | 25.62 | 2 | 0 | 0 |
| mixed | postgres | small | 10 | off | account.settings | ok | 3 | 1 | 18.4 | 25.6 | 25.6 | 0.5 | 0 | 0 |
| realtime | mysql | small | 10 | on | issue.detail | ok | 3 | 12 | 7.82 | 25.41 | 25.41 | 6.01 | 0 | 0 |
| comments | postgres | medium | 1 | on | issue.detail | ok | 2 | 1 | 25.36 | 25.36 | 25.36 | 0.5 | 0 | 0 |
| search | postgres | small | 10 | off | document.detail | ok | 3 | 2 | 22.68 | 25.31 | 25.31 | 1 | 0 | 0 |
| integrations | postgres | medium | 1 | on | issue.list | ok | 1 | 1 | 25.25 | 25.25 | 25.25 | 0.5 | 0 | 0 |
| api-sdk-mcp | mysql | small | 1 | off | apikey.issue.list | ok | 2 | 1 | 25.22 | 25.22 | 25.22 | 0.5 | 0 | 0 |
| documents-api | postgres | small | 10 | off | sync.changes | ok | 1 | 1 | 25.08 | 25.08 | 25.08 | 0.5 | 0 | 0 |
| realtime | sqlite | small | 10 | on | document.update | ok | 3 | 8 | 5.29 | 25.05 | 25.05 | 4.01 | 6 | 0 |
| api-sdk-mcp | sqlite | small | 10 | off | project.list | ok | 3 | 9 | 11.12 | 24.98 | 24.98 | 4.51 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 1 | on | project.list | ok | 1 | 2 | 19.7 | 24.86 | 24.86 | 1 | 0 | 0 |
| api-sdk-mcp | mysql | small | 1 | off | issue.detail | ok | 1 | 2 | 18.33 | 24.8 | 24.8 | 1 | 0 | 0 |
| search | postgres | small | 1 | off | issue.list | ok | 1 | 1 | 24.75 | 24.75 | 24.75 | 0.5 | 0 | 0 |
| api-sdk-mcp | mysql | small | 10 | on | issue.list | ok | 3 | 11 | 14.42 | 24.56 | 24.56 | 5.53 | 0 | 0 |
| api-sdk-mcp | mysql | small | 10 | on | apikey.issue.list | ok | 3 | 13 | 15.28 | 24.55 | 24.55 | 6.53 | 0 | 0 |
| inbox | postgres | medium | 1 | on | sync.changes | ok | 3 | 1 | 24.55 | 24.55 | 24.55 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | small | 10 | on | project.list | ok | 3 | 7 | 20 | 24.51 | 24.51 | 3.51 | 0 | 0 |
| mixed | postgres | small | 1 | on | sync.changes | ok | 1 | 1 | 24.25 | 24.25 | 24.25 | 0.5 | 0 | 0 |
| projects | sqlite | small | 10 | on | search | ok | 2 | 3 | 14.54 | 24.24 | 24.24 | 1.5 | 0 | 0 |
| search | mysql | small | 10 | off | document.detail | ok | 2 | 2 | 21.17 | 24.2 | 24.2 | 1 | 0 | 0 |
| mixed | mysql | small | 10 | off | team.settings | ok | 1 | 1 | 24.12 | 24.12 | 24.12 | 0.5 | 0 | 0 |
| issues | sqlite | small | 10 | off | issue.delete | ok | 2 | 2 | 23.08 | 24.08 | 24.08 | 1 | 0 | 0 |
| realtime | sqlite | medium | 1 | off | document.update | ok | 1 | 1 | 24.06 | 24.06 | 24.06 | 0.5 | 1 | 0 |
| issues | sqlite | small | 10 | off | issue.update | ok | 3 | 8 | 7.7 | 24.03 | 24.03 | 4.01 | 0 | 0 |
| session | postgres | small | 10 | on | issue.list | ok | 3 | 10 | 12.49 | 23.94 | 23.94 | 5.01 | 0 | 0 |
| mixed | sqlite | medium | 10 | on | project.list | ok | 2 | 1 | 23.93 | 23.93 | 23.93 | 0.5 | 0 | 0 |
| api-sdk-mcp | mysql | medium | 1 | off | sync.changes | ok | 1 | 1 | 23.92 | 23.92 | 23.92 | 0.5 | 0 | 0 |
| realtime | postgres | small | 1 | on | issue.detail | ok | 2 | 1 | 23.8 | 23.8 | 23.8 | 0.5 | 0 | 0 |
| projects | sqlite | small | 50 | on | notifications | ok | 3 | 19 | 1.2 | 23.74 | 23.74 | 9.52 | 0 | 0 |
| api-sdk-mcp | postgres | small | 1 | off | apikey.issue.list | ok | 1 | 2 | 18.91 | 23.71 | 23.71 | 1 | 0 | 0 |
| inbox | postgres | small | 50 | on | sync.changes | ok | 3 | 51 | 9.3 | 23.71 | 27.36 | 25.64 | 0 | 0 |
| inbox | sqlite | small | 10 | off | issue.list | ok | 3 | 6 | 6.94 | 23.69 | 23.69 | 3 | 0 | 0 |
| inbox | postgres | medium | 1 | off | issue.detail | ok | 1 | 2 | 23.01 | 23.57 | 23.57 | 1 | 0 | 0 |
| mixed | postgres | medium | 1 | off | issue.history | ok | 1 | 1 | 23.54 | 23.54 | 23.54 | 0.5 | 0 | 0 |
| session | postgres | small | 10 | on | document.detail | ok | 3 | 3 | 20.33 | 23.52 | 23.52 | 1.5 | 0 | 0 |
| comments | sqlite | medium | 50 | on | notifications | ok | 3 | 16 | 1.12 | 23.52 | 23.52 | 8.02 | 0 | 0 |
| session | postgres | medium | 1 | off | notifications | ok | 1 | 2 | 6.18 | 23.45 | 23.45 | 1 | 0 | 0 |
| search | sqlite | small | 200 | on | notifications | ok | 3 | 21 | 6.68 | 23.43 | 40.51 | 10.53 | 0 | 0 |
| comments | sqlite | medium | 200 | on | notifications | ok | 3 | 47 | 0.92 | 23.39 | 29.9 | 23.62 | 0 | 0 |
| mixed | mysql | medium | 10 | off | issue.comment | ok | 1 | 1 | 23.16 | 23.16 | 23.16 | 0.5 | 1 | 0 |
| mixed | sqlite | medium | 50 | off | document.update | ok | 1 | 1 | 23.07 | 23.07 | 23.07 | 0.5 | 1 | 0 |
| documents-api | postgres | small | 1 | off | document.detail | ok | 2 | 2 | 19.11 | 23 | 23 | 1 | 0 | 0 |
| search | postgres | medium | 10 | off | sync.changes | ok | 2 | 1 | 12.11 | 22.99 | 22.99 | 0.5 | 0 | 0 |
| projects | postgres | small | 1 | on | project.detail | ok | 2 | 1 | 22.9 | 22.9 | 22.9 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | small | 50 | on | issue.detail | ok | 3 | 25 | 14.11 | 22.9 | 24.67 | 12.54 | 0 | 0 |
| comments | mysql | medium | 1 | on | issue.detail | ok | 1 | 1 | 22.88 | 22.88 | 22.88 | 0.5 | 0 | 0 |
| inbox | mysql | small | 1 | off | issue.detail | ok | 1 | 1 | 22.87 | 22.87 | 22.87 | 0.5 | 0 | 0 |
| comments | sqlite | medium | 1 | off | issue.update | ok | 1 | 1 | 22.86 | 22.86 | 22.86 | 0.5 | 0 | 0 |
| projects | mysql | small | 1 | off | issue.list | ok | 1 | 1 | 22.84 | 22.84 | 22.84 | 0.5 | 0 | 0 |
| issues | postgres | medium | 10 | off | issue.history | ok | 3 | 2 | 12.73 | 22.76 | 22.76 | 1.01 | 0 | 0 |
| realtime | mysql | small | 1 | off | issue.detail | ok | 1 | 1 | 22.75 | 22.75 | 22.75 | 0.5 | 0 | 0 |
| realtime | sqlite | small | 1 | on | issue.comment | ok | 3 | 1 | 22.75 | 22.75 | 22.75 | 0.5 | 0 | 0 |
| realtime | postgres | medium | 10 | on | issue.detail | ok | 3 | 11 | 7.71 | 22.66 | 22.66 | 5.51 | 11 | 0 |
| mixed | postgres | small | 1 | on | issue.detail | ok | 3 | 2 | 18.69 | 22.65 | 22.65 | 1 | 0 | 0 |
| inbox | sqlite | small | 200 | on | issue.detail | ok | 3 | 112 | 1.33 | 22.64 | 26.81 | 56.25 | 0 | 0 |
| issues | postgres | small | 10 | on | issue.list | ok | 3 | 14 | 13.66 | 22.58 | 22.58 | 7.01 | 0 | 0 |
| api-sdk-mcp | mysql | medium | 1 | on | sync.changes | ok | 1 | 1 | 22.56 | 22.56 | 22.56 | 0.5 | 0 | 0 |
| projects | postgres | medium | 1 | off | issue.list | ok | 1 | 1 | 22.54 | 22.54 | 22.54 | 0.5 | 0 | 0 |
| inbox | sqlite | small | 200 | on | issue.list | ok | 3 | 112 | 4.96 | 22.53 | 31.46 | 56.25 | 0 | 0 |
| mixed | postgres | small | 10 | on | project.detail | ok | 2 | 1 | 22.52 | 22.52 | 22.52 | 0.5 | 0 | 0 |
| mixed | postgres | small | 10 | on | issue.list | ok | 3 | 4 | 16.1 | 22.5 | 22.5 | 2.01 | 0 | 0 |
| session | sqlite | small | 10 | on | issue.list | ok | 3 | 9 | 3.52 | 22.33 | 22.33 | 4.51 | 0 | 0 |
| mixed | postgres | small | 1 | off | issue.list | ok | 2 | 1 | 22.31 | 22.31 | 22.31 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | 10 | off | admin.api-keys | ok | 1 | 1 | 22.3 | 22.3 | 22.3 | 0.5 | 0 | 0 |
| session | sqlite | medium | 10 | off | notifications | ok | 2 | 5 | 8.27 | 22.21 | 22.21 | 2.51 | 0 | 0 |
| documents-api | postgres | small | 1 | off | issue.list | ok | 1 | 1 | 22.2 | 22.2 | 22.2 | 0.5 | 0 | 0 |
| inbox | postgres | small | 10 | on | issue.list | ok | 3 | 3 | 18.95 | 22.12 | 22.12 | 1.5 | 0 | 0 |
| realtime | sqlite | small | 10 | off | issue.update | ok | 3 | 16 | 8.62 | 22.12 | 22.12 | 8.01 | 0 | 0 |
| projects | postgres | small | 1 | off | issue.list | ok | 2 | 1 | 22.04 | 22.11 | 22.11 | 0.5 | 0 | 0 |
| session | postgres | medium | 1 | off | sync.changes | ok | 3 | 1 | 9.7 | 22.06 | 22.06 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 10 | on | issue.list | ok | 3 | 7 | 7.83 | 22.06 | 22.06 | 3.5 | 0 | 0 |
| mixed | mysql | medium | 1 | off | issue.list | ok | 2 | 1 | 22.05 | 22.05 | 22.05 | 0.5 | 0 | 0 |
| issues | postgres | medium | 1 | on | issue.history | ok | 1 | 1 | 22.04 | 22.04 | 22.04 | 0.5 | 0 | 0 |
| comments | sqlite | small | 10 | off | issue.update | ok | 3 | 9 | 13.47 | 22.01 | 22.01 | 4.5 | 0 | 0 |
| mixed | mysql | small | 1 | on | sync.changes | ok | 1 | 3 | 15.4 | 21.91 | 21.91 | 1.5 | 0 | 0 |
| api-sdk-mcp | mysql | medium | 1 | off | issue.detail | ok | 2 | 1 | 21.83 | 21.83 | 21.83 | 0.5 | 0 | 0 |
| issues | sqlite | medium | 1 | off | issue.detail | ok | 1 | 1 | 21.83 | 21.83 | 21.83 | 0.5 | 0 | 0 |
| mixed | postgres | medium | 1 | on | issue.detail | ok | 2 | 1 | 21.79 | 21.79 | 21.79 | 0.5 | 0 | 0 |
| mixed | mysql | small | 10 | off | issue.groups | ok | 1 | 1 | 21.7 | 21.7 | 21.7 | 0.5 | 0 | 0 |
| documents-api | postgres | small | 1 | on | document.update | ok | 1 | 1 | 21.59 | 21.59 | 21.59 | 0.5 | 1 | 0 |
| mixed | postgres | small | 1 | off | issue.detail | ok | 2 | 1 | 21.56 | 21.56 | 21.56 | 0.5 | 0 | 0 |
| api-sdk-mcp | mysql | small | 10 | off | document.detail | ok | 3 | 1 | 20.06 | 21.45 | 21.45 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 1 | on | issue.list | ok | 2 | 1 | 21.44 | 21.44 | 21.44 | 0.5 | 0 | 0 |
| search | mysql | medium | 1 | on | sync.changes | ok | 1 | 1 | 21.36 | 21.36 | 21.36 | 0.5 | 0 | 0 |
| session | postgres | medium | 1 | on | issue.list | ok | 2 | 1 | 21.34 | 21.34 | 21.34 | 0.5 | 0 | 0 |
| session | postgres | small | 1 | off | issue.list | ok | 2 | 1 | 21.3 | 21.3 | 21.3 | 0.5 | 0 | 0 |
| projects | mysql | medium | 1 | off | issue.list | ok | 2 | 1 | 15.78 | 21.23 | 21.23 | 0.5 | 0 | 0 |
| documents-api | mysql | medium | 1 | on | sync.changes | ok | 2 | 1 | 21.19 | 21.19 | 21.19 | 0.5 | 0 | 0 |
| integrations | sqlite | small | 1 | on | project.list | ok | 1 | 1 | 21.13 | 21.13 | 21.13 | 0.5 | 0 | 0 |
| projects | sqlite | medium | 1 | on | project.update | ok | 2 | 1 | 21.1 | 21.1 | 21.1 | 0.5 | 0 | 0 |
| api-sdk-mcp | mysql | small | 10 | off | issue.list | ok | 3 | 6 | 10.43 | 21.08 | 21.08 | 3.01 | 0 | 0 |
| mixed | mysql | small | 1 | on | issue.groups | ok | 1 | 1 | 21.06 | 21.06 | 21.06 | 0.5 | 0 | 0 |
| api-sdk-mcp | mysql | small | 1 | off | sync.changes | ok | 1 | 1 | 21.06 | 21.06 | 21.06 | 0.5 | 0 | 0 |
| projects | postgres | small | 10 | off | issue.groups | ok | 3 | 5 | 12.4 | 21.02 | 21.02 | 2.51 | 0 | 0 |
| api-sdk-mcp | mysql | small | 10 | on | project.list | ok | 3 | 8 | 13.58 | 20.99 | 20.99 | 4.01 | 0 | 0 |
| mixed | postgres | small | 1 | off | issue.history | ok | 1 | 1 | 20.99 | 20.99 | 20.99 | 0.5 | 0 | 0 |
| integrations | sqlite | small | 1 | off | project.list | ok | 1 | 3 | 20.54 | 20.99 | 20.99 | 1.5 | 0 | 0 |
| mixed | postgres | medium | 10 | off | apikey.issue.list | ok | 2 | 1 | 20.96 | 20.96 | 20.96 | 0.5 | 0 | 0 |
| mixed | mysql | small | 1 | on | issue.detail | ok | 1 | 1 | 20.95 | 20.95 | 20.95 | 0.5 | 0 | 0 |
| inbox | postgres | small | 1 | off | issue.list | ok | 2 | 1 | 20.9 | 20.9 | 20.9 | 0.5 | 0 | 0 |
| mixed | mysql | medium | 1 | off | issue.detail | ok | 3 | 1 | 20.69 | 20.89 | 20.89 | 0.5 | 0 | 0 |
| inbox | postgres | medium | 1 | on | issue.detail | ok | 2 | 1 | 20.88 | 20.88 | 20.88 | 0.5 | 0 | 0 |
| issues | sqlite | small | 10 | off | issue.comment | ok | 3 | 3 | 7.02 | 20.88 | 20.88 | 1.5 | 0 | 0 |
| integrations | postgres | small | 1 | off | issue.list | ok | 1 | 1 | 20.86 | 20.86 | 20.86 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | small | 1 | off | issue.list | ok | 3 | 2 | 20.63 | 20.85 | 20.85 | 1 | 0 | 0 |
| search | mysql | small | 10 | on | issue.list | ok | 3 | 6 | 13.59 | 20.82 | 20.82 | 3.01 | 0 | 0 |
| comments | mysql | small | 10 | on | sync.changes | ok | 3 | 6 | 6.49 | 20.81 | 20.81 | 3.01 | 0 | 0 |
| mixed | sqlite | medium | 1 | off | apikey.issue.list | ok | 1 | 2 | 18.19 | 20.8 | 20.8 | 1 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 1 | off | apikey.issue.list | ok | 2 | 1 | 20.79 | 20.79 | 20.79 | 0.5 | 0 | 0 |
| integrations | mysql | small | 10 | off | issue.detail | ok | 1 | 3 | 19.87 | 20.78 | 20.78 | 1.5 | 0 | 0 |
| documents-api | postgres | small | 10 | on | issue.list | ok | 3 | 6 | 13.25 | 20.77 | 20.77 | 3.01 | 0 | 0 |
| comments | postgres | medium | 1 | off | issue.detail | ok | 1 | 1 | 20.76 | 20.76 | 20.76 | 0.5 | 0 | 0 |
| search | sqlite | medium | burst | on | notifications | ok | 3 | 18 | 8.58 | 20.73 | 52.99 | 9.05 | 0 | 0 |
| session | mysql | small | 10 | on | project.list | ok | 3 | 2 | 14.31 | 20.69 | 20.69 | 1 | 0 | 0 |
| mixed | sqlite | medium | 50 | on | loop.list | ok | 2 | 1 | 20.67 | 20.67 | 20.67 | 0.5 | 0 | 0 |
| search | mysql | small | 1 | off | sync.changes | ok | 1 | 1 | 20.63 | 20.63 | 20.63 | 0.5 | 0 | 0 |
| session | sqlite | small | 10 | on | document.detail | ok | 3 | 2 | 4.68 | 20.54 | 20.54 | 1 | 0 | 0 |
| issues | postgres | medium | 10 | off | sync.changes | ok | 3 | 3 | 20.5 | 20.5 | 20.5 | 1.5 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 50 | on | issue.list | ok | 3 | 41 | 4.27 | 20.5 | 39.69 | 20.53 | 0 | 0 |
| api-sdk-mcp | mysql | small | 10 | off | apikey.issue.list | ok | 3 | 11 | 11.36 | 20.49 | 21.9 | 5.51 | 0 | 0 |
| inbox | postgres | small | 1 | on | issue.detail | ok | 2 | 1 | 6.91 | 20.48 | 20.48 | 0.5 | 0 | 0 |
| issues | postgres | small | 10 | off | issue.history | ok | 3 | 2 | 7.87 | 20.48 | 20.48 | 1 | 0 | 0 |
| inbox | mysql | medium | 1 | off | sync.changes | ok | 3 | 3 | 13.43 | 20.41 | 20.41 | 1.5 | 0 | 0 |
| mixed | mysql | small | 10 | off | document.detail | ok | 1 | 1 | 20.36 | 20.36 | 20.36 | 0.5 | 0 | 0 |
| session | sqlite | medium | 1 | on | project.list | ok | 1 | 1 | 20.32 | 20.32 | 20.32 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | small | 50 | off | notifications | ok | 3 | 21 | 6.55 | 20.3 | 27.32 | 10.53 | 0 | 0 |
| mixed | sqlite | small | 10 | on | apikey.issue.list | ok | 1 | 3 | 9.73 | 20.28 | 20.28 | 1.5 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 1 | off | document.detail | ok | 1 | 1 | 20.24 | 20.24 | 20.24 | 0.5 | 0 | 0 |
| projects | sqlite | small | 1 | on | project.list | ok | 3 | 2 | 17.53 | 20.01 | 20.01 | 1 | 0 | 0 |
| mixed | postgres | medium | 50 | on | admin.oauth-apps | ok | 2 | 1 | 6.19 | 19.95 | 19.95 | 0.5 | 0 | 0 |
| integrations | sqlite | small | 1 | off | workflow.runs | ok | 2 | 1 | 15.97 | 19.93 | 19.93 | 0.5 | 0 | 0 |
| mixed | mysql | small | 10 | on | sync.changes | ok | 2 | 4 | 6.31 | 19.86 | 19.86 | 2.01 | 0 | 0 |
| mixed | sqlite | small | 10 | off | issue.detail | ok | 3 | 13 | 3.21 | 19.83 | 19.83 | 6.51 | 0 | 0 |
| api-sdk-mcp | mysql | small | 10 | off | sync.changes | ok | 3 | 2 | 9.25 | 19.77 | 19.77 | 1 | 0 | 0 |
| projects | mysql | medium | 1 | on | issue.groups | ok | 2 | 1 | 19.48 | 19.77 | 19.77 | 0.5 | 0 | 0 |
| documents-api | postgres | medium | 10 | on | issue.detail | ok | 2 | 1 | 4.46 | 19.69 | 19.69 | 0.5 | 1 | 0 |
| api-sdk-mcp | postgres | small | 10 | off | issue.list | ok | 3 | 13 | 9.44 | 19.62 | 19.62 | 6.51 | 0 | 0 |
| comments | mysql | medium | 1 | off | issue.detail | ok | 3 | 1 | 18.18 | 19.6 | 19.6 | 0.5 | 0 | 0 |
| realtime | sqlite | small | 1 | off | issue.update | ok | 3 | 2 | 5.27 | 19.6 | 19.6 | 1 | 0 | 0 |
| issues | postgres | small | 1 | off | issue.detail | ok | 1 | 1 | 19.59 | 19.59 | 19.59 | 0.5 | 0 | 0 |
| issues | mysql | small | 1 | on | issue.groups | ok | 2 | 2 | 15.79 | 19.55 | 19.55 | 1 | 0 | 0 |
| issues | postgres | medium | 1 | off | issue.detail | ok | 1 | 1 | 19.51 | 19.51 | 19.51 | 0.5 | 0 | 0 |
| inbox | postgres | small | 10 | off | issue.list | ok | 3 | 5 | 11.45 | 19.5 | 19.5 | 2.51 | 0 | 0 |
| issues | sqlite | small | 1 | off | issue.comment | ok | 1 | 1 | 19.46 | 19.46 | 19.46 | 0.5 | 0 | 0 |
| mixed | postgres | medium | 10 | off | workflow.runs | ok | 1 | 1 | 19.44 | 19.44 | 19.44 | 0.51 | 0 | 0 |
| integrations | postgres | small | 10 | off | issue.list | ok | 3 | 4 | 12.67 | 19.43 | 19.43 | 2.01 | 0 | 0 |
| mixed | postgres | small | 10 | on | apikey.issue.list | ok | 3 | 1 | 19.31 | 19.31 | 19.31 | 0.5 | 0 | 0 |
| issues | mysql | medium | 1 | on | sync.changes | ok | 2 | 1 | 19.26 | 19.26 | 19.26 | 0.5 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 10 | on | search | ok | 3 | 6 | 13.76 | 19.18 | 19.18 | 3 | 0 | 0 |
| session | postgres | small | 50 | off | notifications | ok | 3 | 24 | 6.06 | 19.14 | 714.64 | 12.04 | 0 | 0 |
| comments | sqlite | small | 1 | off | issue.comment | ok | 3 | 2 | 17.75 | 19.14 | 19.14 | 1 | 0 | 0 |
| session | postgres | small | 10 | off | document.detail | ok | 3 | 2 | 15.8 | 19.13 | 19.13 | 1 | 0 | 0 |
| comments | postgres | medium | 1 | off | sync.changes | ok | 1 | 1 | 18.98 | 18.98 | 18.98 | 0.5 | 0 | 0 |
| issues | mysql | small | 1 | off | issue.groups | ok | 2 | 1 | 18.96 | 18.96 | 18.96 | 0.5 | 0 | 0 |
| issues | mysql | small | 1 | on | issue.history | ok | 1 | 1 | 18.94 | 18.94 | 18.94 | 0.5 | 0 | 0 |
| issues | mysql | small | 1 | on | issue.detail | ok | 2 | 1 | 15.42 | 18.86 | 18.86 | 0.5 | 0 | 0 |
| realtime | sqlite | medium | 10 | on | document.update | ok | 3 | 4 | 10.64 | 18.84 | 18.84 | 2 | 4 | 0 |
| comments | mysql | small | 1 | on | issue.detail | ok | 2 | 1 | 18.82 | 18.82 | 18.82 | 0.5 | 0 | 0 |
| inbox | mysql | medium | 1 | off | issue.detail | ok | 1 | 1 | 18.74 | 18.74 | 18.74 | 0.5 | 0 | 0 |
| mixed | postgres | medium | 50 | on | account.settings | ok | 2 | 1 | 4.83 | 18.72 | 18.72 | 0.51 | 0 | 0 |
| issues | mysql | medium | 1 | off | sync.changes | ok | 1 | 1 | 18.69 | 18.69 | 18.69 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 10 | off | document.update | ok | 2 | 1 | 18.69 | 18.69 | 18.69 | 0.5 | 1 | 0 |
| api-sdk-mcp | sqlite | small | 1 | off | project.list | ok | 3 | 1 | 18.62 | 18.62 | 18.62 | 0.5 | 0 | 0 |
| projects | sqlite | medium | 1 | on | project.list | ok | 2 | 1 | 18.58 | 18.58 | 18.58 | 0.5 | 0 | 0 |
| documents-api | sqlite | small | 10 | off | issue.detail | ok | 3 | 4 | 1.08 | 18.56 | 18.56 | 2 | 0 | 0 |
| issues | postgres | medium | 1 | on | sync.changes | ok | 1 | 1 | 18.51 | 18.51 | 18.51 | 0.5 | 0 | 0 |
| comments | postgres | small | 1 | on | issue.detail | ok | 2 | 1 | 18.32 | 18.32 | 18.32 | 0.5 | 0 | 0 |
| mixed | postgres | small | 10 | off | issue.history | ok | 3 | 2 | 7.42 | 18.3 | 18.3 | 1 | 0 | 0 |
| api-sdk-mcp | postgres | small | 1 | on | sync.changes | ok | 1 | 1 | 18.18 | 18.18 | 18.18 | 0.5 | 0 | 0 |
| search | postgres | small | 10 | off | issue.list | ok | 3 | 5 | 13.81 | 18.12 | 18.12 | 2.51 | 0 | 0 |
| mixed | postgres | small | 10 | off | issue.groups | ok | 2 | 1 | 5.47 | 18.09 | 18.09 | 0.5 | 0 | 0 |
| session | mysql | small | 1 | off | sync.changes | ok | 3 | 1 | 18.05 | 18.05 | 18.05 | 0.5 | 0 | 0 |
| realtime | mysql | medium | 1 | on | issue.detail | ok | 1 | 1 | 18.05 | 18.05 | 18.05 | 0.5 | 0 | 0 |
| integrations | sqlite | medium | 1 | on | project.list | ok | 1 | 1 | 18 | 18 | 18 | 0.5 | 0 | 0 |
| realtime | postgres | small | 1 | off | issue.detail | ok | 1 | 1 | 17.99 | 17.99 | 17.99 | 0.5 | 0 | 0 |
| comments | mysql | medium | 1 | on | sync.changes | ok | 1 | 1 | 17.94 | 17.94 | 17.94 | 0.5 | 0 | 0 |
| search | postgres | small | 10 | on | sync.changes | ok | 2 | 1 | 5.76 | 17.91 | 17.91 | 0.5 | 0 | 0 |
| realtime | postgres | small | 1 | on | sync.changes | ok | 2 | 1 | 17.89 | 17.89 | 17.89 | 0.5 | 0 | 0 |
| inbox | mysql | small | 10 | on | sync.changes | ok | 3 | 14 | 11.15 | 17.81 | 18.79 | 7.02 | 0 | 0 |
| mixed | sqlite | medium | 1 | off | account.settings | ok | 1 | 1 | 17.81 | 17.81 | 17.81 | 0.5 | 0 | 0 |
| inbox | postgres | medium | 1 | off | notifications | ok | 3 | 3 | 11.61 | 17.77 | 17.77 | 1.5 | 0 | 0 |
| realtime | mysql | small | 1 | on | issue.detail | ok | 1 | 1 | 17.7 | 17.7 | 17.7 | 0.5 | 0 | 0 |
| inbox | mysql | small | 1 | off | sync.changes | ok | 1 | 1 | 17.65 | 17.65 | 17.65 | 0.5 | 0 | 0 |
| issues | postgres | small | 1 | on | issue.groups | ok | 1 | 1 | 17.6 | 17.6 | 17.6 | 0.5 | 0 | 0 |
| mixed | mysql | small | 50 | off | loop.settings | ok | 2 | 1 | 17.46 | 17.46 | 17.46 | 0.5 | 0 | 0 |
| mixed | postgres | small | 10 | on | document.update | ok | 1 | 1 | 17.46 | 17.46 | 17.46 | 0.5 | 1 | 0 |
| comments | postgres | medium | 10 | off | sync.changes | ok | 3 | 6 | 8.19 | 17.38 | 17.38 | 3.01 | 0 | 0 |
| inbox | postgres | small | 1 | off | issue.detail | ok | 1 | 2 | 12.28 | 17.35 | 17.35 | 1 | 0 | 0 |
| comments | mysql | small | 1 | off | issue.detail | ok | 2 | 1 | 17.34 | 17.34 | 17.34 | 0.5 | 0 | 0 |
| realtime | sqlite | medium | 10 | off | sync.changes | ok | 3 | 4 | 1.4 | 17.34 | 17.34 | 2 | 0 | 0 |
| projects | postgres | small | 10 | on | notifications | ok | 3 | 4 | 7.12 | 17.3 | 17.3 | 2.01 | 0 | 0 |
| inbox | mysql | small | 1 | on | issue.detail | ok | 2 | 1 | 13.33 | 17.22 | 17.22 | 0.5 | 0 | 0 |
| inbox | postgres | small | 1 | on | sync.changes | ok | 1 | 1 | 17.19 | 17.19 | 17.19 | 0.5 | 0 | 0 |
| session | postgres | small | 1 | on | sync.changes | ok | 3 | 2 | 15.64 | 17.18 | 17.18 | 1 | 0 | 0 |
| documents-api | sqlite | small | 1 | on | document.detail | ok | 3 | 2 | 14.91 | 17.08 | 17.08 | 1 | 0 | 0 |
| mixed | sqlite | small | 10 | off | workflow.runs | ok | 2 | 1 | 6.17 | 17.07 | 17.07 | 0.5 | 0 | 0 |
| api-sdk-mcp | mysql | small | 1 | on | issue.detail | ok | 1 | 1 | 16.99 | 16.99 | 16.99 | 0.5 | 0 | 0 |
| search | postgres | small | 1 | off | sync.changes | ok | 1 | 1 | 16.85 | 16.85 | 16.85 | 0.5 | 0 | 0 |
| realtime | postgres | medium | 10 | off | notifications | ok | 3 | 3 | 13.25 | 16.84 | 16.84 | 1.5 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 50 | on | apikey.issue.list | ok | 3 | 67 | 3.68 | 16.82 | 42.43 | 33.57 | 0 | 0 |
| documents-api | postgres | medium | 1 | off | sync.changes | ok | 1 | 3 | 10.93 | 16.8 | 16.8 | 1.5 | 0 | 0 |
| api-sdk-mcp | postgres | small | 1 | on | issue.detail | ok | 1 | 3 | 15.63 | 16.72 | 16.72 | 1.5 | 0 | 0 |
| issues | postgres | small | 1 | on | sync.changes | ok | 1 | 1 | 16.7 | 16.7 | 16.7 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 1 | on | sync.changes | ok | 1 | 1 | 16.69 | 16.69 | 16.69 | 0.5 | 0 | 0 |
| session | mysql | small | 1 | on | sync.changes | ok | 2 | 3 | 13.94 | 16.56 | 16.56 | 1.5 | 0 | 0 |
| issues | postgres | small | 10 | off | issue.groups | ok | 3 | 4 | 6.62 | 16.39 | 16.39 | 2.01 | 0 | 0 |
| realtime | mysql | small | 1 | on | sync.changes | ok | 1 | 1 | 16.3 | 16.3 | 16.3 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | small | 10 | off | apikey.issue.list | ok | 3 | 12 | 10.84 | 16.28 | 16.28 | 6.01 | 0 | 0 |
| mixed | sqlite | small | 10 | off | project.list | ok | 3 | 2 | 8.73 | 16.23 | 16.23 | 1 | 0 | 0 |
| projects | mysql | small | 1 | off | issue.groups | ok | 1 | 1 | 16.22 | 16.22 | 16.22 | 0.5 | 0 | 0 |
| inbox | mysql | small | 1 | on | sync.changes | ok | 3 | 1 | 16.22 | 16.22 | 16.22 | 0.5 | 0 | 0 |
| projects | sqlite | small | 10 | off | project.detail | ok | 3 | 12 | 1.88 | 16.2 | 16.2 | 6.01 | 0 | 0 |
| issues | postgres | small | 1 | on | issue.detail | ok | 2 | 1 | 16.14 | 16.14 | 16.14 | 0.5 | 0 | 0 |
| mixed | mysql | small | 10 | off | account.settings | ok | 2 | 1 | 16.07 | 16.07 | 16.07 | 0.5 | 0 | 0 |
| search | postgres | small | 10 | on | issue.list | ok | 3 | 6 | 11.65 | 16.06 | 16.06 | 3.01 | 0 | 0 |
| comments | mysql | small | 10 | on | issue.detail | ok | 3 | 13 | 6.95 | 16.03 | 16.03 | 6.52 | 0 | 0 |
| comments | sqlite | small | 50 | on | notifications | ok | 3 | 29 | 3.57 | 16.01 | 21.45 | 14.54 | 0 | 0 |
| search | sqlite | medium | 10 | on | notifications | ok | 2 | 2 | 1.1 | 15.99 | 15.99 | 1 | 0 | 0 |
| inbox | mysql | medium | 1 | on | sync.changes | ok | 2 | 3 | 8.33 | 15.98 | 15.98 | 1.5 | 0 | 0 |
| mixed | sqlite | small | 10 | off | issue.comment | ok | 3 | 2 | 7.25 | 15.96 | 15.96 | 1 | 0 | 0 |
| mixed | mysql | small | 10 | off | sync.changes | ok | 3 | 4 | 7.78 | 15.95 | 15.95 | 2.01 | 0 | 0 |
| inbox | postgres | small | 1 | off | sync.changes | ok | 3 | 1 | 15.94 | 15.94 | 15.94 | 0.5 | 0 | 0 |
| issues | mysql | small | 10 | on | issue.list | ok | 3 | 13 | 12.29 | 15.93 | 15.93 | 6.52 | 0 | 0 |
| projects | postgres | medium | 10 | off | notifications | ok | 2 | 2 | 4.44 | 15.92 | 15.92 | 1.01 | 0 | 0 |
| session | sqlite | small | 1 | on | project.list | ok | 1 | 1 | 15.92 | 15.92 | 15.92 | 0.5 | 0 | 0 |
| api-sdk-mcp | mysql | small | 10 | on | issue.detail | ok | 3 | 2 | 10.62 | 15.8 | 15.8 | 1 | 0 | 0 |
| integrations | sqlite | small | 10 | off | notifications | ok | 3 | 5 | 0.6 | 15.65 | 15.65 | 2.5 | 0 | 0 |
| realtime | postgres | medium | 1 | on | sync.changes | ok | 2 | 1 | 15.64 | 15.64 | 15.64 | 0.5 | 0 | 0 |
| inbox | postgres | medium | 10 | on | issue.detail | ok | 3 | 6 | 9.78 | 15.56 | 15.56 | 3.01 | 2 | 0 |
| issues | postgres | small | 10 | off | sync.changes | ok | 3 | 1 | 8.39 | 15.52 | 15.52 | 0.5 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 50 | on | issue.detail | ok | 3 | 25 | 1.78 | 15.52 | 47.69 | 12.53 | 0 | 0 |
| comments | postgres | small | 1 | off | issue.detail | ok | 1 | 1 | 15.48 | 15.48 | 15.48 | 0.5 | 0 | 0 |
| inbox | postgres | small | 10 | on | issue.detail | ok | 3 | 5 | 8.86 | 15.42 | 15.42 | 2.51 | 0 | 0 |
| mixed | postgres | medium | 1 | on | project.detail | ok | 1 | 1 | 15.38 | 15.38 | 15.38 | 0.5 | 0 | 0 |
| inbox | mysql | small | 10 | off | sync.changes | ok | 3 | 13 | 6 | 15.33 | 15.33 | 6.51 | 0 | 0 |
| mixed | postgres | medium | 1 | off | notifications | ok | 1 | 2 | 11.3 | 15.32 | 15.32 | 1 | 0 | 0 |
| issues | postgres | medium | 10 | on | issue.detail | ok | 3 | 15 | 8.66 | 15.29 | 15.29 | 7.52 | 7 | 0 |
| projects | sqlite | medium | 1 | on | project.detail | ok | 2 | 1 | 11.88 | 15.28 | 15.28 | 0.5 | 0 | 0 |
| inbox | mysql | small | 10 | on | issue.detail | ok | 3 | 5 | 10.35 | 15.22 | 15.22 | 2.5 | 0 | 0 |
| issues | sqlite | small | 1 | on | search | ok | 1 | 1 | 15.17 | 15.17 | 15.17 | 0.5 | 0 | 0 |
| inbox | mysql | small | 10 | off | issue.list | ok | 2 | 5 | 9.66 | 15.15 | 15.15 | 2.51 | 0 | 0 |
| comments | mysql | small | 1 | off | sync.changes | ok | 1 | 1 | 15.13 | 15.13 | 15.13 | 0.5 | 0 | 0 |
| issues | mysql | medium | 1 | off | issue.groups | ok | 2 | 2 | 3.52 | 15.13 | 15.13 | 1 | 0 | 0 |
| documents-api | postgres | small | 10 | off | issue.detail | ok | 3 | 2 | 5.18 | 15.11 | 15.11 | 1 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 1 | on | issue.detail | ok | 1 | 1 | 15.05 | 15.05 | 15.05 | 0.5 | 0 | 0 |
| mixed | postgres | small | 10 | on | sync.changes | ok | 2 | 1 | 15.01 | 15.01 | 15.01 | 0.5 | 0 | 0 |
| session | sqlite | medium | 1 | off | project.list | ok | 2 | 1 | 14.96 | 14.96 | 14.96 | 0.5 | 0 | 0 |
| inbox | mysql | small | 10 | off | issue.detail | ok | 3 | 6 | 5.57 | 14.95 | 14.95 | 3.01 | 0 | 0 |
| mixed | postgres | small | 10 | off | apikey.issue.list | ok | 2 | 1 | 11.36 | 14.87 | 14.87 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 10 | on | project.detail | ok | 1 | 1 | 14.83 | 14.83 | 14.83 | 0.5 | 0 | 0 |
| issues | postgres | small | 10 | on | issue.detail | ok | 3 | 10 | 7.59 | 14.76 | 14.76 | 5.01 | 0 | 0 |
| documents-api | postgres | medium | 10 | on | sync.changes | ok | 3 | 2 | 12.73 | 14.74 | 14.74 | 1 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 1 | on | document.detail | ok | 1 | 1 | 14.66 | 14.66 | 14.66 | 0.5 | 0 | 0 |
| session | mysql | medium | 1 | off | notifications | ok | 1 | 1 | 14.59 | 14.59 | 14.59 | 0.5 | 0 | 0 |
| issues | postgres | small | 1 | off | issue.groups | ok | 1 | 1 | 14.53 | 14.53 | 14.53 | 0.5 | 0 | 0 |
| issues | mysql | small | 1 | off | issue.detail | ok | 2 | 1 | 14.24 | 14.49 | 14.49 | 0.5 | 0 | 0 |
| comments | postgres | small | 10 | off | sync.changes | ok | 3 | 4 | 6.79 | 14.45 | 14.45 | 2.01 | 0 | 0 |
| issues | postgres | small | 1 | off | sync.changes | ok | 2 | 1 | 14.42 | 14.42 | 14.42 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | small | 10 | on | issue.detail | ok | 3 | 3 | 10.89 | 14.41 | 14.41 | 1.5 | 0 | 0 |
| projects | sqlite | small | 1 | on | project.detail | ok | 2 | 1 | 14.4 | 14.4 | 14.4 | 0.5 | 0 | 0 |
| documents-api | sqlite | small | 1 | on | document.update | ok | 1 | 1 | 14.36 | 14.36 | 14.36 | 0.5 | 1 | 0 |
| inbox | postgres | small | 10 | on | sync.changes | ok | 3 | 12 | 6.89 | 14.34 | 14.34 | 6.02 | 0 | 0 |
| session | sqlite | small | 50 | off | issue.list | ok | 3 | 36 | 2.58 | 14.21 | 39.25 | 18.03 | 0 | 0 |
| session | postgres | small | 10 | on | sync.changes | ok | 3 | 8 | 10.25 | 14.2 | 14.2 | 4.01 | 0 | 0 |
| inbox | sqlite | small | 200 | on | sync.changes | ok | 3 | 242 | 1.25 | 14.2 | 24.23 | 121.5 | 0 | 0 |
| mixed | sqlite | small | 1 | off | issue.list | ok | 3 | 1 | 14.04 | 14.18 | 14.18 | 0.5 | 0 | 0 |
| search | mysql | small | 10 | off | issue.list | ok | 3 | 1 | 14.01 | 14.01 | 14.01 | 0.5 | 0 | 0 |
| issues | sqlite | small | 1 | off | issue.list | ok | 3 | 3 | 12.56 | 13.95 | 13.95 | 1.5 | 0 | 0 |
| issues | mysql | medium | 1 | off | issue.detail | ok | 3 | 1 | 13.89 | 13.89 | 13.89 | 0.5 | 0 | 0 |
| session | mysql | medium | 1 | off | sync.changes | ok | 2 | 1 | 13.81 | 13.81 | 13.81 | 0.5 | 0 | 0 |
| api-sdk-mcp | mysql | small | burst | on | apikey.issue.list | auth-rejected | 3 | 19225 | 5.69 | 13.75 | 18.77 | 9679.1 | 19225 | 4 |
| inbox | sqlite | small | 200 | on | notifications | ok | 3 | 570 | 0.66 | 13.75 | 28.82 | 286.17 | 0 | 0 |
| api-sdk-mcp | mysql | medium | burst | on | apikey.issue.list | auth-rejected | 3 | 19893 | 5.44 | 13.68 | 19.01 | 10022.94 | 19893 | 14 |
| realtime | sqlite | small | 10 | off | sync.changes | ok | 3 | 8 | 1.62 | 13.68 | 13.68 | 4 | 0 | 0 |
| issues | sqlite | small | 10 | on | issue.delete.create | ok | 2 | 2 | 12.68 | 13.68 | 13.68 | 1 | 0 | 0 |
| session | mysql | small | burst | on | page.bootstrap | auth-rejected | 3 | 21544 | 5.21 | 13.63 | 18.13 | 10847.78 | 21544 | 21544 |
| session | sqlite | small | 1 | off | issue.list | ok | 2 | 1 | 8.05 | 13.61 | 13.61 | 0.5 | 0 | 0 |
| mixed | mysql | small | 1 | off | issue.detail | ok | 2 | 1 | 13.59 | 13.59 | 13.59 | 0.5 | 0 | 0 |
| session | mysql | small | burst | on | search | auth-rejected | 3 | 1444 | 4.78 | 13.51 | 17.28 | 726.64 | 1444 | 1444 |
| mixed | sqlite | medium | 1 | on | issue.list | ok | 3 | 2 | 2.4 | 13.51 | 13.51 | 1 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 10 | on | project.list | ok | 3 | 6 | 7.66 | 13.44 | 13.44 | 3.01 | 0 | 0 |
| integrations | postgres | small | 10 | off | issue.detail | ok | 1 | 1 | 13.39 | 13.39 | 13.39 | 0.5 | 0 | 0 |
| session | sqlite | small | 50 | off | notifications | ok | 3 | 22 | 0.54 | 13.39 | 38.91 | 11.01 | 0 | 0 |
| inbox | postgres | small | 10 | off | issue.detail | ok | 3 | 7 | 5.67 | 13.38 | 13.38 | 3.51 | 0 | 0 |
| mixed | postgres | small | 1 | off | notifications | ok | 1 | 1 | 13.35 | 13.35 | 13.35 | 0.5 | 0 | 0 |
| comments | postgres | small | 10 | off | issue.detail | ok | 3 | 16 | 5.21 | 13.19 | 13.19 | 8.02 | 0 | 0 |
| api-sdk-mcp | postgres | small | 50 | on | notifications | ok | 3 | 20 | 5.92 | 13.18 | 13.46 | 10.04 | 0 | 0 |
| search | postgres | medium | 10 | on | sync.changes | ok | 2 | 2 | 9.75 | 13.17 | 13.17 | 1 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 10 | on | document.detail | ok | 3 | 2 | 12.15 | 13.15 | 13.15 | 1 | 0 | 0 |
| session | mysql | small | burst | on | document.detail | auth-rejected | 3 | 5711 | 4.82 | 13.12 | 17.41 | 2875.59 | 5711 | 5711 |
| search | sqlite | small | 10 | on | issue.list | ok | 3 | 5 | 3.4 | 13.07 | 13.07 | 2.5 | 0 | 0 |
| mixed | mysql | small | burst | on | apikey.issue.list | auth-rejected | 3 | 3204 | 5.6 | 13.03 | 17.05 | 1615.1 | 3204 | 3 |
| api-sdk-mcp | sqlite | medium | 10 | off | document.detail | ok | 3 | 3 | 8.93 | 13.03 | 13.03 | 1.5 | 0 | 0 |
| comments | postgres | small | 10 | on | issue.detail | ok | 3 | 18 | 7.3 | 13.01 | 13.01 | 9.02 | 0 | 0 |
| issues | mysql | small | 10 | on | issue.groups | ok | 3 | 4 | 5.65 | 12.99 | 12.99 | 2.01 | 0 | 0 |
| session | mysql | small | burst | on | issue.list | auth-rejected | 3 | 10861 | 4.84 | 12.99 | 16.96 | 5465.43 | 10861 | 10861 |
| comments | sqlite | medium | 1 | on | issue.comment | ok | 3 | 1 | 11.46 | 12.95 | 12.95 | 0.5 | 0 | 0 |
| mixed | mysql | medium | 10 | off | notifications | ok | 2 | 1 | 12.94 | 12.94 | 12.94 | 0.5 | 0 | 0 |
| api-sdk-mcp | mysql | medium | burst | off | apikey.issue.list | auth-rejected | 3 | 20271 | 5.21 | 12.92 | 17.26 | 10223.73 | 20271 | 17 |
| mixed | postgres | small | 10 | off | team.settings | ok | 2 | 1 | 12.92 | 12.92 | 12.92 | 0.5 | 0 | 0 |
| projects | postgres | medium | 1 | off | project.detail | ok | 1 | 3 | 6.31 | 12.91 | 12.91 | 1.5 | 0 | 0 |
| session | mysql | small | burst | on | project.list | auth-rejected | 3 | 5702 | 4.95 | 12.9 | 17.4 | 2871.06 | 5702 | 5702 |
| session | mysql | small | burst | on | notifications | auth-rejected | 3 | 8593 | 4.95 | 12.89 | 17.19 | 4326.73 | 8593 | 8593 |
| session | mysql | medium | burst | on | page.bootstrap | auth-rejected | 3 | 21921 | 5.24 | 12.89 | 16.96 | 11062.5 | 21921 | 21921 |
| mixed | sqlite | small | 1 | off | apikey.issue.list | ok | 1 | 1 | 12.86 | 12.86 | 12.86 | 0.5 | 0 | 0 |
| projects | mysql | small | 1 | off | project.detail | ok | 1 | 2 | 12.63 | 12.82 | 12.82 | 1 | 0 | 0 |
| mixed | sqlite | small | 10 | on | document.detail | ok | 3 | 1 | 12.81 | 12.81 | 12.81 | 0.5 | 0 | 0 |
| session | postgres | small | 1 | on | notifications | ok | 1 | 1 | 12.79 | 12.79 | 12.79 | 0.5 | 0 | 0 |
| mixed | mysql | small | 10 | on | loop.list | ok | 2 | 1 | 5.95 | 12.78 | 12.78 | 0.5 | 0 | 0 |
| comments | postgres | small | 1 | on | notifications | ok | 3 | 1 | 12.78 | 12.78 | 12.78 | 0.5 | 0 | 0 |
| session | postgres | medium | 1 | on | notifications | ok | 3 | 1 | 11.79 | 12.77 | 12.77 | 0.5 | 0 | 0 |
| inbox | mysql | medium | 1 | on | notifications | ok | 3 | 2 | 10.2 | 12.74 | 12.74 | 1 | 0 | 0 |
| session | mysql | medium | burst | on | sync.changes | auth-rejected | 3 | 200 | 3.22 | 12.69 | 19.43 | 100.93 | 200 | 200 |
| inbox | sqlite | small | 50 | on | issue.list | ok | 3 | 24 | 3.46 | 12.69 | 30.79 | 12.02 | 0 | 0 |
| realtime | postgres | small | 10 | on | issue.detail | ok | 3 | 9 | 7.62 | 12.63 | 12.63 | 4.51 | 0 | 0 |
| issues | postgres | medium | 10 | on | issue.history | ok | 3 | 3 | 5.8 | 12.63 | 12.63 | 1.5 | 2 | 0 |
| realtime | sqlite | medium | 1 | on | issue.comment | ok | 2 | 1 | 11.5 | 12.6 | 12.6 | 0.5 | 0 | 0 |
| projects | mysql | small | 10 | on | issue.detail | ok | 3 | 2 | 6.82 | 12.57 | 12.57 | 1 | 0 | 0 |
| mixed | sqlite | medium | 10 | on | issue.comment | ok | 2 | 1 | 12.47 | 12.47 | 12.47 | 0.5 | 0 | 0 |
| mixed | postgres | small | 1 | off | sync.changes | ok | 1 | 1 | 12.45 | 12.45 | 12.45 | 0.5 | 0 | 0 |
| issues | postgres | small | 1 | off | issue.list | ok | 2 | 1 | 12.45 | 12.45 | 12.45 | 0.5 | 0 | 0 |
| integrations | postgres | medium | 1 | off | notifications | ok | 1 | 1 | 12.45 | 12.45 | 12.45 | 0.5 | 0 | 0 |
| documents-api | mysql | medium | 1 | off | sync.changes | ok | 2 | 1 | 12.44 | 12.44 | 12.44 | 0.5 | 0 | 0 |
| comments | mysql | medium | 1 | on | notifications | ok | 1 | 1 | 12.41 | 12.41 | 12.41 | 0.5 | 0 | 0 |
| mixed | mysql | small | 50 | off | workflow.runs | ok | 2 | 1 | 11.04 | 12.32 | 12.32 | 0.5 | 0 | 0 |
| api-sdk-mcp | mysql | small | burst | off | apikey.issue.list | auth-rejected | 3 | 20591 | 5.31 | 12.3 | 15.34 | 10368.05 | 20591 | 46 |
| session | mysql | medium | burst | on | document.detail | auth-rejected | 3 | 5832 | 4.89 | 12.28 | 16.13 | 2943.14 | 5832 | 5832 |
| session | postgres | small | 1 | off | notifications | ok | 2 | 1 | 12.27 | 12.27 | 12.27 | 0.5 | 0 | 0 |
| session | sqlite | small | 1 | on | issue.list | ok | 1 | 1 | 12.27 | 12.27 | 12.27 | 0.5 | 0 | 0 |
| mixed | mysql | medium | burst | on | apikey.issue.list | auth-rejected | 3 | 3587 | 4.75 | 12.26 | 15.61 | 1807.34 | 3587 | 1 |
| session | mysql | medium | burst | on | project.list | auth-rejected | 3 | 5812 | 4.83 | 12.26 | 15.96 | 2933.22 | 5812 | 5812 |
| comments | sqlite | small | 10 | off | issue.detail | ok | 3 | 13 | 2.79 | 12.26 | 12.26 | 6.51 | 0 | 0 |
| session | mysql | medium | burst | on | issue.list | auth-rejected | 3 | 10752 | 4.95 | 12.25 | 15.99 | 5426.03 | 10752 | 10752 |
| mixed | sqlite | medium | 10 | off | document.detail | ok | 2 | 1 | 12.19 | 12.19 | 12.19 | 0.5 | 0 | 0 |
| comments | postgres | small | 1 | on | sync.changes | ok | 1 | 1 | 12.09 | 12.09 | 12.09 | 0.5 | 0 | 0 |
| session | mysql | medium | burst | on | notifications | auth-rejected | 3 | 8677 | 4.86 | 12.06 | 15.99 | 4378.88 | 8677 | 8677 |
| mixed | postgres | small | 10 | on | issue.history | ok | 2 | 1 | 12 | 12 | 12 | 0.5 | 0 | 0 |
| mixed | mysql | small | burst | off | apikey.issue.list | auth-rejected | 3 | 3649 | 5.07 | 11.98 | 15.12 | 1837.76 | 3649 | 11 |
| mixed | postgres | medium | 10 | off | loop.list | ok | 1 | 1 | 11.97 | 11.97 | 11.97 | 0.5 | 0 | 0 |
| session | mysql | medium | burst | on | search | auth-rejected | 3 | 1433 | 4.84 | 11.96 | 15.71 | 722.44 | 1433 | 1433 |
| search | postgres | small | 10 | off | sync.changes | ok | 3 | 2 | 8.95 | 11.95 | 11.95 | 1 | 0 | 0 |
| inbox | mysql | medium | 1 | off | notifications | ok | 3 | 2 | 8.55 | 11.94 | 11.94 | 1 | 0 | 0 |
| integrations | postgres | small | 1 | off | notifications | ok | 1 | 4 | 9.54 | 11.93 | 11.93 | 2 | 0 | 0 |
| realtime | postgres | small | 10 | off | notifications | ok | 3 | 4 | 2.95 | 11.93 | 11.93 | 2 | 0 | 0 |
| inbox | postgres | small | 1 | on | notifications | ok | 3 | 3 | 10.55 | 11.92 | 11.92 | 1.5 | 0 | 0 |
| documents-api | sqlite | small | 1 | off | issue.list | ok | 2 | 1 | 8.82 | 11.84 | 11.84 | 0.5 | 0 | 0 |
| issues | sqlite | medium | 1 | on | issue.comment | ok | 1 | 1 | 11.82 | 11.82 | 11.82 | 0.5 | 0 | 0 |
| inbox | postgres | medium | 1 | off | sync.changes | ok | 2 | 1 | 7.86 | 11.75 | 11.75 | 0.5 | 0 | 0 |
| documents-api | postgres | small | 1 | off | sync.changes | ok | 1 | 1 | 11.73 | 11.73 | 11.73 | 0.5 | 0 | 0 |
| issues | mysql | small | 1 | off | issue.history | ok | 1 | 1 | 11.7 | 11.7 | 11.7 | 0.5 | 0 | 0 |
| realtime | sqlite | small | 1 | off | issue.comment | ok | 2 | 1 | 11.69 | 11.69 | 11.69 | 0.5 | 0 | 0 |
| mixed | postgres | small | 10 | on | project.list | ok | 2 | 1 | 11.65 | 11.65 | 11.65 | 0.5 | 0 | 0 |
| mixed | postgres | small | 10 | off | notifications | ok | 3 | 2 | 3.86 | 11.64 | 11.64 | 1 | 0 | 0 |
| search | postgres | medium | 1 | off | notifications | ok | 2 | 1 | 11.64 | 11.64 | 11.64 | 0.5 | 0 | 0 |
| mixed | mysql | medium | 1 | on | notifications | ok | 2 | 1 | 11.58 | 11.58 | 11.58 | 0.5 | 0 | 0 |
| integrations | postgres | medium | 10 | off | notifications | ok | 2 | 2 | 6.44 | 11.57 | 11.57 | 1 | 0 | 0 |
| api-sdk-mcp | postgres | small | 10 | off | issue.detail | ok | 3 | 4 | 6.36 | 11.55 | 11.55 | 2 | 0 | 0 |
| mixed | sqlite | small | 10 | on | project.list | ok | 2 | 1 | 8.08 | 11.54 | 11.54 | 0.5 | 0 | 0 |
| projects | sqlite | medium | 1 | on | issue.groups | ok | 1 | 2 | 8.41 | 11.54 | 11.54 | 1 | 0 | 0 |
| session | postgres | small | 10 | off | sync.changes | ok | 3 | 10 | 8.46 | 11.53 | 11.53 | 5.02 | 0 | 0 |
| search | mysql | small | 1 | on | notifications | ok | 1 | 1 | 11.49 | 11.49 | 11.49 | 0.5 | 0 | 0 |
| comments | postgres | medium | 1 | on | notifications | ok | 2 | 1 | 11.48 | 11.48 | 11.48 | 0.5 | 0 | 0 |
| projects | postgres | small | 1 | off | project.detail | ok | 2 | 1 | 5.07 | 11.43 | 11.43 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 10 | on | document.update | ok | 1 | 1 | 11.37 | 11.37 | 11.37 | 0.5 | 1 | 0 |
| api-sdk-mcp | postgres | medium | 1 | on | notifications | ok | 1 | 1 | 11.34 | 11.34 | 11.34 | 0.5 | 0 | 0 |
| session | mysql | small | burst | on | sync.changes | auth-rejected | 3 | 200 | 3.42 | 11.31 | 17.19 | 100.64 | 200 | 200 |
| mixed | mysql | medium | burst | off | apikey.issue.list | auth-rejected | 3 | 3829 | 4.54 | 11.29 | 14.18 | 1932.61 | 3829 | 1 |
| comments | postgres | medium | 10 | off | issue.detail | ok | 3 | 12 | 6.44 | 11.23 | 11.23 | 6.02 | 9 | 0 |
| integrations | postgres | small | 10 | off | notifications | ok | 3 | 5 | 5.4 | 11.19 | 11.19 | 2.51 | 0 | 0 |
| issues | postgres | small | 10 | on | issue.history | ok | 3 | 4 | 8.99 | 11.17 | 11.17 | 2 | 0 | 0 |
| api-sdk-mcp | postgres | small | 10 | on | sync.changes | ok | 3 | 2 | 6.84 | 11.15 | 11.15 | 1 | 0 | 0 |
| projects | sqlite | small | 200 | on | notifications | ok | 3 | 33 | 0.76 | 11.15 | 123.91 | 16.57 | 0 | 0 |
| mixed | sqlite | small | 1 | on | project.detail | ok | 1 | 1 | 11.04 | 11.04 | 11.04 | 0.5 | 0 | 0 |
| comments | sqlite | small | 1 | on | issue.update | ok | 2 | 1 | 8.54 | 11.04 | 11.04 | 0.5 | 0 | 0 |
| inbox | sqlite | small | 50 | on | issue.detail | ok | 3 | 29 | 1.18 | 11.04 | 18.31 | 14.53 | 0 | 0 |
| issues | mysql | small | 10 | off | issue.history | ok | 2 | 2 | 5.01 | 10.96 | 10.96 | 1 | 0 | 0 |
| api-sdk-mcp | mysql | medium | 1 | off | notifications | ok | 1 | 1 | 10.96 | 10.96 | 10.96 | 0.5 | 0 | 0 |
| documents-api | postgres | small | 1 | on | sync.changes | ok | 2 | 1 | 10.95 | 10.95 | 10.95 | 0.5 | 0 | 0 |
| comments | postgres | medium | 10 | on | sync.changes | ok | 3 | 6 | 6.72 | 10.92 | 10.92 | 3.01 | 0 | 0 |
| search | mysql | small | 10 | off | sync.changes | ok | 2 | 2 | 10.6 | 10.89 | 10.89 | 1 | 0 | 0 |
| issues | postgres | small | 10 | on | sync.changes | ok | 3 | 1 | 10.87 | 10.87 | 10.87 | 0.5 | 0 | 0 |
| issues | sqlite | small | 10 | off | issue.groups | ok | 3 | 7 | 2.1 | 10.85 | 10.85 | 3.51 | 0 | 0 |
| mixed | sqlite | small | 1 | on | issue.list | ok | 2 | 1 | 10.83 | 10.83 | 10.83 | 0.5 | 0 | 0 |
| comments | sqlite | medium | 10 | off | notifications | ok | 3 | 5 | 1.08 | 10.73 | 10.73 | 2.5 | 0 | 0 |
| inbox | mysql | small | 1 | on | notifications | ok | 3 | 4 | 9.27 | 10.71 | 10.71 | 2 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 1 | off | document.detail | ok | 1 | 1 | 10.69 | 10.69 | 10.69 | 0.5 | 0 | 0 |
| api-sdk-mcp | mysql | small | 10 | on | sync.changes | ok | 3 | 4 | 8.43 | 10.68 | 10.68 | 2.01 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 1 | on | issue.list | ok | 2 | 2 | 8.57 | 10.68 | 10.68 | 1 | 0 | 0 |
| issues | mysql | small | 10 | on | sync.changes | ok | 3 | 4 | 6.53 | 10.67 | 10.67 | 2.01 | 0 | 0 |
| search | postgres | medium | 10 | off | notifications | ok | 2 | 1 | 10.66 | 10.66 | 10.66 | 0.5 | 0 | 0 |
| projects | mysql | small | 10 | off | issue.detail | ok | 1 | 1 | 10.65 | 10.65 | 10.65 | 0.5 | 0 | 0 |
| integrations | mysql | small | 10 | on | notifications | ok | 3 | 6 | 3.94 | 10.63 | 10.63 | 3 | 0 | 0 |
| integrations | mysql | small | 1 | on | notifications | ok | 1 | 1 | 10.55 | 10.55 | 10.55 | 0.5 | 0 | 0 |
| projects | postgres | small | 10 | on | issue.detail | ok | 3 | 2 | 7.11 | 10.51 | 10.51 | 1 | 0 | 0 |
| session | mysql | small | 10 | off | notifications | ok | 3 | 5 | 4.8 | 10.49 | 10.49 | 2.51 | 0 | 0 |
| projects | sqlite | small | 1 | off | issue.list | ok | 1 | 2 | 7.06 | 10.46 | 10.46 | 1 | 0 | 0 |
| inbox | mysql | small | 1 | off | notifications | ok | 3 | 3 | 9.78 | 10.45 | 10.45 | 1.5 | 0 | 0 |
| inbox | sqlite | small | 10 | on | issue.list | ok | 3 | 5 | 9.2 | 10.45 | 10.45 | 2.5 | 0 | 0 |
| projects | postgres | small | 1 | on | notifications | ok | 2 | 1 | 8.99 | 10.44 | 10.44 | 0.5 | 0 | 0 |
| issues | mysql | small | 10 | on | issue.detail | ok | 3 | 11 | 6.34 | 10.4 | 10.4 | 5.51 | 0 | 0 |
| issues | mysql | small | 1 | off | sync.changes | ok | 2 | 1 | 10.37 | 10.37 | 10.37 | 0.5 | 0 | 0 |
| documents-api | sqlite | medium | 1 | on | document.update | ok | 1 | 2 | 8.94 | 10.37 | 10.37 | 1 | 2 | 0 |
| mixed | postgres | medium | 10 | on | loop.list | ok | 2 | 2 | 3.96 | 10.36 | 10.36 | 1 | 0 | 0 |
| realtime | postgres | medium | 1 | on | notifications | ok | 1 | 1 | 10.32 | 10.32 | 10.32 | 0.5 | 0 | 0 |
| inbox | postgres | small | 10 | on | notifications | ok | 3 | 29 | 4.16 | 10.29 | 11.06 | 14.54 | 0 | 0 |
| mixed | mysql | small | 10 | on | notifications | ok | 2 | 2 | 3.39 | 10.27 | 10.27 | 1 | 0 | 0 |
| integrations | postgres | small | 1 | on | notifications | ok | 2 | 1 | 10.27 | 10.27 | 10.27 | 0.5 | 0 | 0 |
| inbox | postgres | medium | 10 | on | sync.changes | ok | 3 | 6 | 6.41 | 10.26 | 10.26 | 3.01 | 0 | 0 |
| comments | mysql | small | 10 | off | sync.changes | ok | 3 | 5 | 5.65 | 10.25 | 10.25 | 2.51 | 0 | 0 |
| session | postgres | small | 1 | off | sync.changes | ok | 2 | 1 | 10.23 | 10.23 | 10.23 | 0.5 | 0 | 0 |
| search | sqlite | small | 1 | on | issue.list | ok | 3 | 1 | 9.85 | 10.23 | 10.23 | 0.5 | 0 | 0 |
| realtime | postgres | small | 1 | on | notifications | ok | 1 | 1 | 10.21 | 10.21 | 10.21 | 0.5 | 0 | 0 |
| inbox | postgres | medium | 1 | on | notifications | ok | 3 | 3 | 8.39 | 10.21 | 10.21 | 1.5 | 0 | 0 |
| comments | postgres | medium | 10 | on | issue.detail | ok | 3 | 11 | 6.32 | 10.15 | 10.15 | 5.51 | 8 | 0 |
| projects | sqlite | medium | 1 | off | project.list | ok | 1 | 1 | 10.15 | 10.15 | 10.15 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 10 | off | account.settings | ok | 2 | 1 | 10.1 | 10.1 | 10.1 | 0.5 | 0 | 0 |
| projects | mysql | small | 1 | on | notifications | ok | 1 | 2 | 9.98 | 10.07 | 10.07 | 1 | 0 | 0 |
| projects | mysql | small | 1 | off | notifications | ok | 2 | 1 | 10.06 | 10.06 | 10.06 | 0.5 | 0 | 0 |
| realtime | postgres | small | 10 | on | notifications | ok | 3 | 3 | 3.62 | 10.06 | 10.06 | 1.5 | 0 | 0 |
| projects | mysql | medium | 1 | off | project.detail | ok | 2 | 1 | 7.29 | 10.05 | 10.05 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | small | 1 | off | issue.detail | ok | 2 | 1 | 10.04 | 10.04 | 10.04 | 0.5 | 0 | 0 |
| integrations | sqlite | small | 1 | off | issue.list | ok | 2 | 1 | 10.03 | 10.03 | 10.03 | 0.5 | 0 | 0 |
| search | sqlite | small | 50 | on | notifications | ok | 3 | 12 | 2.22 | 10.02 | 10.02 | 6.01 | 0 | 0 |
| inbox | postgres | medium | 10 | on | notifications | ok | 3 | 26 | 3.83 | 10.01 | 12.25 | 13.02 | 0 | 0 |
| inbox | mysql | small | 10 | on | notifications | ok | 3 | 32 | 5.41 | 9.97 | 11.28 | 16.04 | 0 | 0 |
| projects | postgres | small | 1 | off | notifications | ok | 1 | 1 | 9.96 | 9.96 | 9.96 | 0.5 | 0 | 0 |
| comments | postgres | small | 1 | off | notifications | ok | 2 | 1 | 9.93 | 9.93 | 9.93 | 0.5 | 0 | 0 |
| integrations | mysql | small | 1 | off | notifications | ok | 1 | 2 | 6.82 | 9.89 | 9.89 | 1 | 0 | 0 |
| api-sdk-mcp | postgres | medium | 1 | off | notifications | ok | 2 | 1 | 9.88 | 9.88 | 9.88 | 0.5 | 0 | 0 |
| inbox | sqlite | small | 1 | on | issue.list | ok | 1 | 2 | 3.42 | 9.88 | 9.88 | 1 | 0 | 0 |
| inbox | postgres | small | 50 | on | notifications | ok | 3 | 120 | 4.82 | 9.86 | 45.03 | 60.32 | 0 | 0 |
| inbox | postgres | small | 1 | off | notifications | ok | 2 | 3 | 9.61 | 9.82 | 9.82 | 1.5 | 0 | 0 |
| projects | sqlite | small | 10 | off | issue.list | ok | 3 | 7 | 6.89 | 9.81 | 9.81 | 3.5 | 0 | 0 |
| mixed | mysql | small | 1 | off | sync.changes | ok | 1 | 1 | 9.8 | 9.8 | 9.8 | 0.5 | 0 | 0 |
| issues | mysql | small | 10 | on | issue.history | ok | 3 | 4 | 6 | 9.8 | 9.8 | 2.01 | 0 | 0 |
| session | mysql | medium | 1 | on | notifications | ok | 1 | 2 | 3.98 | 9.77 | 9.77 | 1 | 0 | 0 |
| mixed | postgres | medium | 10 | off | project.detail | ok | 2 | 1 | 9.75 | 9.75 | 9.75 | 0.5 | 0 | 0 |
| projects | sqlite | small | 1 | on | issue.list | ok | 2 | 1 | 9.75 | 9.75 | 9.75 | 0.5 | 0 | 0 |
| integrations | sqlite | medium | 10 | on | issue.list | ok | 2 | 1 | 9.74 | 9.74 | 9.74 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | 1 | off | issue.list | ok | 2 | 2 | 3.3 | 9.71 | 9.71 | 1 | 0 | 0 |
| projects | mysql | small | 10 | on | notifications | ok | 2 | 4 | 3.27 | 9.7 | 9.7 | 2.01 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 1 | off | project.list | ok | 1 | 1 | 9.7 | 9.7 | 9.7 | 0.5 | 0 | 0 |
| documents-api | postgres | small | 10 | on | sync.changes | ok | 3 | 3 | 7.38 | 9.68 | 9.68 | 1.51 | 0 | 0 |
| integrations | sqlite | medium | 1 | off | workflow.runs | ok | 2 | 1 | 9.68 | 9.68 | 9.68 | 0.5 | 0 | 0 |
| search | mysql | small | 1 | off | notifications | ok | 1 | 1 | 9.66 | 9.66 | 9.66 | 0.5 | 0 | 0 |
| mixed | mysql | medium | 10 | off | apikey.issue.list | ok | 2 | 1 | 9.65 | 9.65 | 9.65 | 0.5 | 0 | 0 |
| api-sdk-mcp | postgres | small | 1 | off | notifications | ok | 1 | 2 | 9.28 | 9.63 | 9.63 | 1 | 0 | 0 |
| session | mysql | small | 10 | off | sync.changes | ok | 3 | 6 | 8.14 | 9.62 | 9.62 | 3.02 | 0 | 0 |
| integrations | postgres | small | 10 | on | notifications | ok | 3 | 8 | 3.9 | 9.59 | 9.59 | 4.01 | 0 | 0 |
| comments | mysql | small | 1 | on | notifications | ok | 2 | 1 | 9.53 | 9.53 | 9.53 | 0.5 | 0 | 0 |
| inbox | postgres | small | 10 | off | sync.changes | ok | 3 | 11 | 6.75 | 9.52 | 9.52 | 5.51 | 0 | 0 |
| comments | sqlite | small | 10 | off | notifications | ok | 3 | 7 | 2.37 | 9.5 | 9.5 | 3.5 | 0 | 0 |
| api-sdk-mcp | mysql | small | 1 | off | notifications | ok | 1 | 1 | 9.45 | 9.45 | 9.45 | 0.5 | 0 | 0 |
| issues | sqlite | small | 1 | on | issue.list | ok | 2 | 1 | 9.03 | 9.41 | 9.41 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 1 | on | team.settings | ok | 1 | 1 | 9.36 | 9.36 | 9.36 | 0.5 | 0 | 0 |
| realtime | sqlite | medium | 1 | on | document.update | ok | 2 | 1 | 9.31 | 9.31 | 9.31 | 0.5 | 1 | 0 |
| mixed | mysql | small | burst | on | admin.oauth-apps | auth-rejected | 3 | 546 | 3.11 | 9.24 | 12.16 | 275.23 | 546 | 546 |
| mixed | mysql | small | burst | on | apikey.create | auth-rejected | 3 | 216 | 3.02 | 9.23 | 11.23 | 108.75 | 216 | 216 |
| integrations | sqlite | medium | 1 | off | project.list | ok | 2 | 1 | 9.23 | 9.23 | 9.23 | 0.5 | 0 | 0 |
| integrations | mysql | medium | 1 | off | notifications | ok | 1 | 1 | 9.2 | 9.2 | 9.2 | 0.5 | 0 | 0 |
| mixed | mysql | small | burst | on | label.create | auth-rejected | 3 | 333 | 3.2 | 9.17 | 12.07 | 167.86 | 333 | 333 |
| api-sdk-mcp | sqlite | small | 1 | on | apikey.issue.list | ok | 2 | 2 | 8.93 | 9.16 | 9.16 | 1 | 0 | 0 |
| projects | sqlite | medium | 1 | off | issue.groups | ok | 1 | 1 | 9.16 | 9.16 | 9.16 | 0.5 | 0 | 0 |
| projects | mysql | medium | 1 | off | issue.groups | ok | 2 | 1 | 9.11 | 9.11 | 9.11 | 0.5 | 0 | 0 |
| search | sqlite | small | 1 | off | issue.list | ok | 1 | 1 | 9.11 | 9.11 | 9.11 | 0.5 | 0 | 0 |
| search | mysql | small | 10 | on | sync.changes | ok | 3 | 1 | 7.76 | 9.05 | 9.05 | 0.5 | 0 | 0 |
| mixed | mysql | small | burst | on | admin.api-keys | auth-rejected | 3 | 581 | 3.14 | 9.03 | 12.16 | 292.51 | 581 | 581 |
| mixed | mysql | small | burst | on | loop.settings.update | auth-rejected | 3 | 115 | 3.05 | 9.03 | 11.73 | 57.97 | 115 | 115 |
| api-sdk-mcp | sqlite | small | 1 | off | apikey.issue.list | ok | 2 | 1 | 9.01 | 9.01 | 9.01 | 0.5 | 0 | 0 |
| documents-api | sqlite | medium | 1 | off | document.detail | ok | 2 | 1 | 8.86 | 8.99 | 8.99 | 0.5 | 0 | 0 |
| inbox | postgres | small | 10 | off | notifications | ok | 3 | 25 | 3.22 | 8.97 | 13.91 | 12.53 | 0 | 0 |
| mixed | mysql | medium | 1 | on | loop.list | ok | 1 | 1 | 8.94 | 8.94 | 8.94 | 0.5 | 0 | 0 |
| mixed | mysql | small | 10 | on | issue.history | ok | 3 | 2 | 8.88 | 8.88 | 8.88 | 1 | 0 | 0 |
| mixed | mysql | small | burst | on | workflow.runs | auth-rejected | 3 | 548 | 3.09 | 8.81 | 11.92 | 276.24 | 548 | 548 |
| documents-api | sqlite | medium | 1 | on | document.detail | ok | 3 | 2 | 8.59 | 8.81 | 8.81 | 1 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 10 | off | issue.list | ok | 3 | 5 | 6.6 | 8.78 | 8.78 | 2.5 | 0 | 0 |
| issues | mysql | medium | burst | on | issue.delete.create | auth-rejected | 3 | 2322 | 2.84 | 8.74 | 11.76 | 1171.2 | 2322 | 2322 |
| api-sdk-mcp | sqlite | small | 1 | off | issue.list | ok | 3 | 1 | 3.32 | 8.74 | 8.74 | 0.5 | 0 | 0 |
| session | mysql | small | 1 | on | notifications | ok | 2 | 1 | 8.67 | 8.67 | 8.67 | 0.5 | 0 | 0 |
| mixed | mysql | small | burst | on | issue.groups | auth-rejected | 3 | 2116 | 2.99 | 8.65 | 10.97 | 1065.3 | 2116 | 2116 |
| issues | postgres | medium | 10 | on | sync.changes | ok | 3 | 3 | 7.04 | 8.65 | 8.65 | 1.5 | 0 | 0 |
| mixed | mysql | small | burst | on | issue.delete.create | auth-rejected | 3 | 323 | 3.11 | 8.64 | 12.05 | 162.82 | 323 | 323 |
| mixed | mysql | small | burst | on | view.create | auth-rejected | 3 | 329 | 3.03 | 8.64 | 11.73 | 165.85 | 329 | 329 |
| realtime | sqlite | small | 1 | on | document.update | ok | 1 | 1 | 8.61 | 8.61 | 8.61 | 0.5 | 1 | 0 |
| issues | mysql | medium | burst | on | page.bootstrap | auth-rejected | 3 | 3498 | 2.91 | 8.6 | 11.52 | 1764.37 | 3498 | 3498 |
| mixed | mysql | small | burst | on | page.bootstrap | auth-rejected | 3 | 536 | 3.2 | 8.59 | 11.15 | 270.19 | 536 | 536 |
| issues | mysql | medium | burst | on | issue.comment | auth-rejected | 3 | 4426 | 2.77 | 8.59 | 11.81 | 2230.5 | 4426 | 4426 |
| mixed | mysql | small | burst | on | document.update | auth-rejected | 3 | 780 | 3.11 | 8.57 | 10.42 | 392.69 | 780 | 780 |
| mixed | mysql | small | burst | on | issue.comment | auth-rejected | 3 | 2503 | 3.08 | 8.57 | 11.19 | 1260.14 | 2503 | 2503 |
| mixed | mysql | small | burst | on | issue.create | auth-rejected | 3 | 808 | 3.07 | 8.57 | 11.59 | 406.79 | 808 | 808 |
| issues | mysql | medium | burst | on | issue.create | auth-rejected | 3 | 2607 | 2.74 | 8.57 | 11.61 | 1314.96 | 2607 | 2607 |
| documents-api | mysql | small | burst | on | document.create | auth-rejected | 3 | 6371 | 2.77 | 8.55 | 11.58 | 3204.56 | 6371 | 6371 |
| mixed | mysql | small | burst | on | project.update | auth-rejected | 3 | 788 | 3 | 8.54 | 11.34 | 396.51 | 788 | 788 |
| issues | mysql | medium | burst | on | search | auth-rejected | 3 | 5912 | 2.74 | 8.54 | 11.65 | 2985.6 | 5912 | 5912 |
| session | postgres | small | 10 | on | notifications | ok | 3 | 6 | 4.21 | 8.54 | 8.54 | 3 | 0 | 0 |
| realtime | sqlite | medium | 1 | off | issue.comment | ok | 3 | 1 | 8.53 | 8.53 | 8.53 | 0.5 | 0 | 0 |
| issues | mysql | medium | burst | on | issue.list | auth-rejected | 3 | 23164 | 2.76 | 8.52 | 11.36 | 11683.78 | 23164 | 23164 |
| mixed | mysql | small | burst | on | account.settings | auth-rejected | 3 | 1137 | 2.96 | 8.51 | 11.35 | 572.13 | 1137 | 1137 |
| issues | mysql | medium | burst | off | issue.delete.create | auth-rejected | 3 | 2531 | 2.65 | 8.5 | 11.23 | 1275.87 | 2531 | 2531 |
| mixed | mysql | small | burst | on | notifications | auth-rejected | 3 | 4320 | 2.99 | 8.49 | 11.21 | 2174.91 | 4320 | 4320 |
| mixed | mysql | small | burst | on | project.detail | auth-rejected | 3 | 2200 | 3.03 | 8.48 | 11.31 | 1107.59 | 2200 | 2200 |
| mixed | mysql | small | burst | on | issue.detail | auth-rejected | 3 | 21040 | 3.04 | 8.46 | 11.22 | 10592.63 | 21040 | 21040 |
| issues | mysql | medium | burst | off | page.bootstrap | auth-rejected | 3 | 3801 | 2.69 | 8.46 | 11.9 | 1916.08 | 3801 | 3801 |
| mixed | mysql | small | burst | on | search | auth-rejected | 3 | 4404 | 3.06 | 8.45 | 10.98 | 2217.2 | 4404 | 4404 |
| issues | mysql | medium | burst | on | issue.update | auth-rejected | 3 | 10401 | 2.73 | 8.45 | 11.33 | 5246.2 | 10401 | 10401 |
| mixed | mysql | small | burst | on | document.detail | auth-rejected | 3 | 2168 | 2.95 | 8.44 | 11.18 | 1091.48 | 2168 | 2168 |
| issues | mysql | small | burst | on | issue.delete.create | auth-rejected | 3 | 2330 | 2.81 | 8.44 | 11.55 | 1171.5 | 2330 | 2330 |
| mixed | mysql | small | burst | on | issue.list | auth-rejected | 3 | 17397 | 3.07 | 8.43 | 10.97 | 8758.55 | 17397 | 17397 |
| mixed | mysql | small | burst | on | loop.list | auth-rejected | 3 | 1145 | 3 | 8.42 | 11.52 | 576.45 | 1145 | 1145 |
| comments | sqlite | medium | 10 | on | sync.changes | ok | 3 | 7 | 0.81 | 8.42 | 8.42 | 3.5 | 0 | 0 |
| realtime | mysql | small | burst | on | issue.detail | auth-rejected | 3 | 24659 | 2.92 | 8.41 | 11.65 | 12457.01 | 24659 | 24659 |
| mixed | mysql | medium | burst | on | workflow.runs | auth-rejected | 3 | 626 | 2.75 | 8.41 | 10.54 | 315.78 | 626 | 626 |
| issues | mysql | medium | burst | on | issue.detail | auth-rejected | 3 | 23346 | 2.76 | 8.41 | 11.52 | 11775.58 | 23346 | 23346 |
| mixed | mysql | small | burst | on | document.create | auth-rejected | 3 | 339 | 2.99 | 8.4 | 11.16 | 170.67 | 339 | 339 |
| mixed | mysql | small | burst | on | admin.webhooks | auth-rejected | 3 | 529 | 3.12 | 8.38 | 10.56 | 266.33 | 529 | 529 |
| realtime | mysql | small | burst | on | notifications | auth-rejected | 3 | 9361 | 2.94 | 8.36 | 11.9 | 4728.9 | 9361 | 9361 |
| mixed | mysql | small | burst | on | loop.settings | auth-rejected | 3 | 546 | 3.03 | 8.35 | 11.85 | 274.88 | 546 | 546 |
| inbox | mysql | small | burst | on | sync.changes | auth-rejected | 3 | 200 | 1.72 | 8.35 | 11 | 100.65 | 200 | 200 |
| mixed | mysql | medium | burst | on | issue.delete.create | auth-rejected | 3 | 362 | 2.79 | 8.35 | 11.09 | 182.61 | 362 | 362 |
| issues | mysql | medium | burst | on | issue.groups | auth-rejected | 3 | 9298 | 2.72 | 8.35 | 11.59 | 4689.86 | 9298 | 9298 |
| documents-api | postgres | medium | 10 | off | issue.detail | ok | 2 | 2 | 6.41 | 8.35 | 8.35 | 1.01 | 2 | 0 |
| realtime | mysql | small | burst | on | project.update | auth-rejected | 3 | 7191 | 2.85 | 8.33 | 11.96 | 3619.21 | 7191 | 7191 |
| mixed | mysql | small | burst | on | issue.update | auth-rejected | 3 | 6448 | 3.01 | 8.32 | 10.96 | 3246.26 | 6448 | 6448 |
| issues | mysql | medium | burst | on | issue.history | auth-rejected | 3 | 5772 | 2.74 | 8.32 | 11.17 | 2911.36 | 5772 | 5772 |
| documents-api | mysql | small | burst | on | document.detail | auth-rejected | 3 | 38919 | 2.73 | 8.31 | 11.12 | 19575.91 | 38919 | 38919 |
| realtime | mysql | small | burst | on | issue.comment | auth-rejected | 3 | 13222 | 2.83 | 8.31 | 11.69 | 6679.37 | 13222 | 13222 |
| mixed | mysql | small | burst | on | team.settings | auth-rejected | 3 | 1080 | 3.15 | 8.29 | 11.85 | 543.73 | 1080 | 1080 |
| documents-api | mysql | small | burst | on | document.update | auth-rejected | 3 | 17485 | 2.71 | 8.28 | 11.16 | 8794.8 | 17485 | 17485 |
| integrations | mysql | medium | burst | on | workflow.run | auth-rejected | 3 | 3896 | 2.44 | 8.28 | 11.28 | 1963.24 | 3896 | 3896 |
| documents-api | mysql | small | burst | off | document.create | auth-rejected | 3 | 6864 | 2.74 | 8.27 | 11.33 | 3456.95 | 6864 | 6864 |
| mixed | mysql | small | burst | on | issue.history | auth-rejected | 3 | 4199 | 2.98 | 8.27 | 11.18 | 2113.99 | 4199 | 4199 |
| documents-api | mysql | small | burst | on | issue.detail | auth-rejected | 3 | 5998 | 2.73 | 8.27 | 11.62 | 3020.39 | 5998 | 5998 |
| integrations | mysql | medium | burst | on | admin.webhooks | auth-rejected | 3 | 26022 | 2.43 | 8.27 | 10.9 | 13112.81 | 26022 | 26022 |
| mixed | mysql | small | burst | on | project.list | auth-rejected | 3 | 2144 | 2.95 | 8.26 | 11.17 | 1079.4 | 2144 | 2144 |
| issues | mysql | small | burst | on | page.bootstrap | auth-rejected | 3 | 3489 | 2.8 | 8.26 | 11.41 | 1756.78 | 3489 | 3489 |
| documents-api | mysql | small | burst | on | search | auth-rejected | 3 | 10406 | 2.73 | 8.25 | 11.15 | 5240.12 | 10406 | 10406 |
| issues | mysql | small | burst | on | issue.history | auth-rejected | 3 | 5863 | 2.75 | 8.24 | 11.58 | 2947.86 | 5863 | 5863 |
| issues | mysql | small | burst | on | issue.create | auth-rejected | 3 | 2577 | 2.71 | 8.23 | 12.14 | 1297.57 | 2577 | 2577 |
| integrations | mysql | small | burst | on | workflow.run | auth-rejected | 3 | 3803 | 2.37 | 8.23 | 10.85 | 1914.54 | 3803 | 3803 |
| realtime | mysql | small | burst | on | issue.update | auth-rejected | 3 | 22507 | 2.83 | 8.22 | 11.95 | 11369.88 | 22507 | 22507 |
| api-sdk-mcp | sqlite | small | 10 | on | document.detail | ok | 3 | 3 | 5.2 | 8.21 | 8.21 | 1.5 | 0 | 0 |
| mixed | postgres | small | 10 | off | project.detail | ok | 2 | 1 | 8.2 | 8.2 | 8.2 | 0.5 | 0 | 0 |
| issues | mysql | small | burst | on | issue.detail | auth-rejected | 3 | 23233 | 2.65 | 8.19 | 11.47 | 11698.26 | 23233 | 23233 |
| integrations | mysql | small | burst | on | admin.webhooks | auth-rejected | 3 | 25351 | 2.41 | 8.19 | 10.86 | 12742.32 | 25351 | 25351 |
| issues | mysql | small | burst | on | issue.list | auth-rejected | 3 | 23274 | 2.72 | 8.17 | 11.51 | 11718.9 | 23274 | 23274 |
| documents-api | mysql | small | burst | on | issue.list | auth-rejected | 3 | 10590 | 2.75 | 8.16 | 11.14 | 5326.67 | 10590 | 10590 |
| integrations | mysql | medium | burst | on | workflow.runs | auth-rejected | 3 | 26006 | 2.44 | 8.16 | 10.84 | 13108.34 | 26006 | 26006 |
| integrations | mysql | small | burst | on | workflow.runs | auth-rejected | 3 | 25345 | 2.41 | 8.15 | 10.95 | 12739.31 | 25345 | 25345 |
| mixed | mysql | medium | burst | on | admin.webhooks | auth-rejected | 3 | 581 | 2.76 | 8.15 | 11.02 | 292.74 | 581 | 581 |
| inbox | mysql | medium | burst | on | sync.changes | auth-rejected | 3 | 200 | 1.81 | 8.15 | 12.08 | 100.82 | 200 | 200 |
| api-sdk-mcp | mysql | small | 10 | on | notifications | ok | 3 | 6 | 3.66 | 8.14 | 8.14 | 3 | 0 | 0 |
| mixed | mysql | medium | 1 | on | sync.changes | ok | 2 | 1 | 8.14 | 8.14 | 8.14 | 0.5 | 0 | 0 |
| projects | postgres | small | 50 | off | issue.detail | ok | 3 | 1 | 8.14 | 8.14 | 8.14 | 0.51 | 0 | 0 |
| documents-api | mysql | medium | burst | on | document.create | auth-rejected | 3 | 6697 | 2.8 | 8.13 | 11.03 | 3377.98 | 6697 | 6697 |
| api-sdk-mcp | mysql | small | burst | on | issue.list | auth-rejected | 3 | 14439 | 2.67 | 8.12 | 11.91 | 7269.52 | 14439 | 14439 |
| realtime | mysql | small | burst | on | document.update | auth-rejected | 3 | 9003 | 2.82 | 8.11 | 11.68 | 4548.05 | 9003 | 9003 |
| api-sdk-mcp | mysql | small | burst | on | issue.detail | auth-rejected | 3 | 7771 | 2.67 | 8.11 | 11.91 | 3912.42 | 7771 | 7771 |
| mixed | mysql | small | burst | off | apikey.create | auth-rejected | 3 | 241 | 2.62 | 8.1 | 10.34 | 121.31 | 241 | 241 |
| issues | mysql | medium | burst | off | issue.history | auth-rejected | 3 | 6265 | 2.52 | 8.1 | 10.92 | 3158.17 | 6265 | 6265 |
| api-sdk-mcp | mysql | small | burst | on | search | auth-rejected | 3 | 9566 | 2.65 | 8.09 | 11.87 | 4818.59 | 9566 | 9566 |
| mixed | mysql | medium | burst | on | team.settings | auth-rejected | 3 | 1218 | 2.63 | 8.09 | 10.97 | 614.41 | 1218 | 1218 |
| issues | mysql | small | burst | on | search | auth-rejected | 3 | 5838 | 2.72 | 8.08 | 11.4 | 2939.54 | 5838 | 5838 |
| projects | postgres | medium | 1 | on | notifications | ok | 2 | 1 | 8.08 | 8.08 | 8.08 | 0.5 | 0 | 0 |
| mixed | mysql | small | burst | off | view.create | auth-rejected | 3 | 342 | 2.84 | 8.07 | 10.21 | 172.13 | 342 | 342 |
| issues | mysql | medium | burst | off | issue.update | auth-rejected | 3 | 11397 | 2.52 | 8.07 | 11.11 | 5745.21 | 11397 | 11397 |
| mixed | sqlite | small | 10 | on | team.settings | ok | 1 | 3 | 6.72 | 8.05 | 8.05 | 1.5 | 0 | 0 |
| api-sdk-mcp | mysql | small | burst | on | document.detail | auth-rejected | 3 | 7640 | 2.7 | 8.04 | 11.56 | 3846.47 | 7640 | 7640 |
| mixed | mysql | small | burst | off | admin.api-keys | auth-rejected | 3 | 634 | 2.72 | 8.03 | 9.97 | 319.3 | 634 | 634 |
| issues | mysql | medium | burst | off | issue.detail | auth-rejected | 3 | 24810 | 2.56 | 8.03 | 10.82 | 12506.67 | 24810 | 24810 |
| issues | mysql | small | burst | on | issue.update | auth-rejected | 3 | 10389 | 2.69 | 8.02 | 11.42 | 5231.06 | 10389 | 10389 |
| issues | mysql | small | burst | on | issue.comment | auth-rejected | 3 | 4347 | 2.68 | 8.01 | 11.4 | 2185.63 | 4347 | 4347 |
| issues | mysql | small | burst | on | issue.groups | auth-rejected | 3 | 9243 | 2.69 | 8.01 | 11.42 | 4654.03 | 9243 | 9243 |
| issues | mysql | medium | burst | off | issue.groups | auth-rejected | 3 | 9844 | 2.53 | 8.01 | 10.92 | 4962.34 | 9844 | 9844 |
| mixed | mysql | medium | burst | on | admin.api-keys | auth-rejected | 3 | 603 | 2.85 | 8.01 | 10.84 | 304.18 | 603 | 603 |
| mixed | postgres | medium | 10 | on | account.settings | ok | 1 | 1 | 8.01 | 8.01 | 8.01 | 0.5 | 0 | 0 |
| mixed | mysql | medium | burst | off | view.create | auth-rejected | 3 | 393 | 2.71 | 8 | 11.11 | 198.29 | 393 | 393 |
| mixed | mysql | medium | burst | on | label.create | auth-rejected | 3 | 367 | 2.78 | 8 | 11.41 | 184.92 | 367 | 367 |
| api-sdk-mcp | mysql | small | burst | on | notifications | auth-rejected | 3 | 7804 | 2.66 | 7.99 | 11.35 | 3929.03 | 7804 | 7804 |
| mixed | mysql | medium | burst | on | page.bootstrap | auth-rejected | 3 | 599 | 2.98 | 7.98 | 11.86 | 302.16 | 599 | 599 |
| documents-api | mysql | medium | burst | on | search | auth-rejected | 3 | 10818 | 2.64 | 7.98 | 11.07 | 5452.48 | 10818 | 10818 |
| projects | mysql | medium | burst | on | issue.list | auth-rejected | 3 | 15837 | 2.57 | 7.98 | 11.33 | 7997.24 | 15837 | 15837 |
| projects | postgres | medium | 10 | off | issue.detail | ok | 3 | 2 | 7.81 | 7.98 | 7.98 | 1 | 2 | 0 |
| inbox | mysql | small | 10 | off | notifications | ok | 3 | 23 | 3.34 | 7.97 | 8.44 | 11.53 | 0 | 0 |
| mixed | mysql | small | burst | off | issue.delete.create | auth-rejected | 3 | 381 | 2.6 | 7.96 | 11.47 | 191.77 | 381 | 381 |
| api-sdk-mcp | mysql | small | burst | on | project.list | auth-rejected | 3 | 9623 | 2.66 | 7.96 | 11.99 | 4844.84 | 9623 | 9623 |
| issues | postgres | small | 10 | on | issue.groups | ok | 3 | 4 | 6.08 | 7.96 | 7.96 | 2 | 0 | 0 |
| mixed | mysql | medium | burst | off | workflow.runs | auth-rejected | 3 | 650 | 2.82 | 7.95 | 9.81 | 327.96 | 650 | 650 |
| mixed | mysql | medium | burst | on | document.update | auth-rejected | 3 | 854 | 2.62 | 7.94 | 10.54 | 430.79 | 854 | 854 |
| realtime | sqlite | medium | 10 | off | notifications | ok | 3 | 6 | 0.66 | 7.94 | 7.94 | 3 | 0 | 0 |
| integrations | mysql | small | burst | off | workflow.run | auth-rejected | 3 | 3936 | 2.32 | 7.93 | 10.53 | 1980.8 | 3936 | 3936 |
| mixed | mysql | medium | burst | on | document.create | auth-rejected | 3 | 371 | 2.8 | 7.93 | 11.02 | 187.15 | 371 | 371 |
| documents-api | mysql | medium | burst | on | document.detail | auth-rejected | 3 | 40117 | 2.69 | 7.93 | 11.26 | 20219.73 | 40117 | 40117 |
| documents-api | mysql | medium | burst | on | document.update | auth-rejected | 3 | 18399 | 2.7 | 7.93 | 10.75 | 9275.89 | 18399 | 18399 |
| documents-api | mysql | medium | burst | on | issue.list | auth-rejected | 3 | 10680 | 2.7 | 7.93 | 10.84 | 5383.43 | 10680 | 10680 |
| realtime | mysql | medium | burst | on | issue.comment | auth-rejected | 3 | 14380 | 2.57 | 7.93 | 10.72 | 7258.81 | 14380 | 14380 |
| mixed | mysql | medium | burst | on | issue.comment | auth-rejected | 3 | 2739 | 2.64 | 7.92 | 10.95 | 1385.67 | 2739 | 2739 |
| realtime | mysql | medium | burst | on | project.update | auth-rejected | 3 | 7612 | 2.61 | 7.92 | 11 | 3877.15 | 7612 | 7612 |
| mixed | mysql | medium | burst | on | loop.settings | auth-rejected | 3 | 614 | 2.78 | 7.91 | 10.49 | 309.73 | 614 | 614 |
| documents-api | mysql | medium | burst | on | issue.detail | auth-rejected | 3 | 5894 | 2.7 | 7.91 | 11.12 | 2970.69 | 5894 | 5894 |
| mixed | mysql | medium | burst | on | notifications | auth-rejected | 3 | 4883 | 2.73 | 7.9 | 10.69 | 2460.34 | 4883 | 4883 |
| realtime | mysql | small | 10 | on | notifications | ok | 3 | 4 | 3.51 | 7.89 | 7.89 | 2 | 0 | 0 |
| documents-api | mysql | small | burst | off | issue.detail | auth-rejected | 3 | 5806 | 2.67 | 7.88 | 11.12 | 2928.01 | 5806 | 5806 |
| mixed | mysql | medium | burst | on | account.settings | auth-rejected | 3 | 1191 | 2.71 | 7.88 | 11.54 | 602.53 | 1191 | 1191 |
| projects | mysql | medium | burst | on | project.detail | auth-rejected | 3 | 23587 | 2.6 | 7.88 | 11.5 | 11910.78 | 23587 | 23587 |
| mixed | mysql | small | burst | off | loop.settings.update | auth-rejected | 3 | 132 | 2.92 | 7.87 | 11.75 | 66.44 | 132 | 132 |
| documents-api | mysql | small | burst | off | issue.list | auth-rejected | 3 | 11016 | 2.6 | 7.87 | 10.76 | 5548.03 | 11016 | 11016 |
| mixed | mysql | medium | burst | off | issue.delete.create | auth-rejected | 3 | 371 | 2.71 | 7.87 | 9.49 | 187.25 | 371 | 371 |
| issues | mysql | medium | burst | off | issue.comment | auth-rejected | 3 | 4684 | 2.43 | 7.87 | 10.53 | 2361.2 | 4684 | 4684 |
| issues | mysql | medium | burst | off | issue.list | auth-rejected | 3 | 25194 | 2.51 | 7.87 | 10.65 | 12700.25 | 25194 | 25194 |
| mixed | mysql | medium | burst | on | issue.groups | auth-rejected | 3 | 2495 | 2.66 | 7.87 | 10.38 | 1258.58 | 2495 | 2495 |
| mixed | mysql | medium | burst | on | issue.update | auth-rejected | 3 | 7198 | 2.68 | 7.87 | 10.8 | 3641.49 | 7198 | 7198 |
| realtime | mysql | medium | burst | on | notifications | auth-rejected | 3 | 10465 | 2.59 | 7.87 | 10.58 | 5282.58 | 10465 | 10465 |
| mixed | mysql | medium | burst | on | document.detail | auth-rejected | 3 | 2427 | 2.69 | 7.86 | 10.46 | 1227.83 | 2427 | 2427 |
| projects | mysql | medium | burst | on | project.list | auth-rejected | 3 | 23920 | 2.58 | 7.86 | 11.56 | 12078.93 | 23920 | 23920 |
| realtime | mysql | medium | burst | on | document.update | auth-rejected | 3 | 9643 | 2.58 | 7.86 | 10.67 | 4887.19 | 9643 | 9643 |
| realtime | mysql | medium | burst | on | issue.update | auth-rejected | 3 | 24062 | 2.63 | 7.86 | 10.67 | 12166.28 | 24062 | 24062 |
| mixed | mysql | small | burst | off | loop.settings | auth-rejected | 3 | 630 | 2.81 | 7.85 | 10.08 | 317.29 | 630 | 630 |
| mixed | mysql | small | burst | off | workflow.runs | auth-rejected | 3 | 630 | 2.61 | 7.85 | 10.81 | 317.08 | 630 | 630 |
| documents-api | mysql | small | burst | off | search | auth-rejected | 3 | 11077 | 2.63 | 7.85 | 11.05 | 5578.76 | 11077 | 11077 |
| mixed | mysql | medium | burst | off | project.update | auth-rejected | 3 | 973 | 2.66 | 7.85 | 9.91 | 491.1 | 973 | 973 |
| issues | mysql | medium | burst | off | search | auth-rejected | 3 | 6194 | 2.49 | 7.85 | 10.97 | 3122.38 | 6194 | 6194 |
| integrations | mysql | medium | burst | off | workflow.run | auth-rejected | 3 | 3882 | 2.44 | 7.85 | 11.01 | 1960.8 | 3882 | 3882 |
| documents-api | mysql | small | burst | off | document.detail | auth-rejected | 3 | 40867 | 2.62 | 7.84 | 10.81 | 20582.02 | 40867 | 40867 |
| comments | mysql | small | burst | on | issue.comment | auth-rejected | 3 | 31706 | 2.71 | 7.84 | 11.11 | 15966.61 | 31706 | 31706 |
| comments | mysql | small | burst | on | notifications | auth-rejected | 3 | 11454 | 2.71 | 7.84 | 11 | 5791.79 | 11454 | 11454 |
| projects | mysql | medium | burst | on | issue.groups | auth-rejected | 3 | 13109 | 2.58 | 7.84 | 11.97 | 6619.68 | 13109 | 13109 |
| projects | mysql | medium | burst | on | notifications | auth-rejected | 3 | 8067 | 2.55 | 7.84 | 11.35 | 4070.17 | 8067 | 8067 |
| mixed | sqlite | small | 10 | off | team.settings | ok | 2 | 1 | 7.84 | 7.84 | 7.84 | 0.5 | 0 | 0 |
| integrations | mysql | small | burst | off | workflow.runs | auth-rejected | 3 | 26819 | 2.28 | 7.83 | 10.46 | 13496.74 | 26819 | 26819 |
| mixed | mysql | medium | burst | on | issue.detail | auth-rejected | 3 | 23492 | 2.68 | 7.83 | 10.69 | 11836.65 | 23492 | 23492 |
| mixed | sqlite | small | 1 | off | sync.changes | ok | 1 | 1 | 7.83 | 7.83 | 7.83 | 0.5 | 0 | 0 |
| mixed | mysql | small | burst | off | admin.oauth-apps | auth-rejected | 3 | 622 | 2.68 | 7.82 | 10.43 | 313.26 | 622 | 622 |
| comments | mysql | small | burst | on | search | auth-rejected | 3 | 4283 | 2.7 | 7.82 | 11.26 | 2165.73 | 4283 | 4283 |
| mixed | mysql | medium | burst | off | admin.api-keys | auth-rejected | 3 | 612 | 2.75 | 7.82 | 9.81 | 308.89 | 612 | 612 |
| integrations | mysql | medium | burst | off | workflow.runs | auth-rejected | 3 | 25915 | 2.47 | 7.82 | 10.45 | 13089.67 | 25915 | 25915 |
| mixed | mysql | medium | burst | on | view.create | auth-rejected | 3 | 361 | 2.69 | 7.82 | 11.02 | 181.89 | 361 | 361 |
| projects | mysql | medium | burst | on | search | auth-rejected | 3 | 5264 | 2.54 | 7.82 | 11.95 | 2658.17 | 5264 | 5264 |
| integrations | mysql | medium | burst | on | issue.detail | auth-rejected | 3 | 1247 | 2.35 | 7.82 | 11.03 | 628.38 | 1247 | 1247 |
| integrations | postgres | small | 50 | off | issue.detail | ok | 3 | 1 | 7.82 | 7.82 | 7.82 | 0.5 | 0 | 0 |
| projects | sqlite | small | 10 | off | notifications | ok | 3 | 4 | 1.45 | 7.82 | 7.82 | 2 | 0 | 0 |
| integrations | mysql | small | burst | on | notifications | auth-rejected | 3 | 12680 | 2.27 | 7.81 | 10.55 | 6373.42 | 12680 | 12680 |
| mixed | mysql | medium | burst | off | label.create | auth-rejected | 3 | 370 | 2.58 | 7.81 | 10.02 | 186.68 | 370 | 370 |
| mixed | mysql | medium | burst | on | project.update | auth-rejected | 3 | 857 | 2.68 | 7.81 | 10.96 | 433.56 | 857 | 857 |
| integrations | mysql | medium | burst | on | project.list | auth-rejected | 3 | 13024 | 2.31 | 7.81 | 10.55 | 6564.75 | 13024 | 13024 |
| integrations | mysql | small | burst | off | admin.webhooks | auth-rejected | 3 | 26464 | 2.29 | 7.8 | 10.25 | 13318.08 | 26464 | 26464 |
| mixed | mysql | medium | burst | on | apikey.create | auth-rejected | 3 | 237 | 2.78 | 7.8 | 11.9 | 119.41 | 237 | 237 |
| mixed | mysql | medium | burst | on | issue.list | auth-rejected | 3 | 19265 | 2.69 | 7.8 | 10.75 | 9706.84 | 19265 | 19265 |
| mixed | mysql | medium | burst | on | admin.oauth-apps | auth-rejected | 3 | 588 | 2.64 | 7.79 | 10.39 | 296.61 | 588 | 588 |
| search | mysql | small | 10 | off | notifications | ok | 3 | 1 | 7.78 | 7.78 | 7.78 | 0.5 | 0 | 0 |
| integrations | mysql | small | burst | on | project.list | auth-rejected | 3 | 12581 | 2.28 | 7.78 | 10.38 | 6323.66 | 12581 | 12581 |
| mixed | mysql | medium | burst | on | issue.history | auth-rejected | 3 | 4814 | 2.68 | 7.78 | 10.76 | 2428.38 | 4814 | 4814 |
| projects | mysql | medium | burst | on | project.update | auth-rejected | 3 | 6061 | 2.61 | 7.78 | 10.76 | 3058.05 | 6061 | 6061 |
| realtime | mysql | medium | burst | on | issue.detail | auth-rejected | 3 | 26966 | 2.55 | 7.78 | 10.55 | 13735.07 | 26966 | 26966 |
| documents-api | mysql | small | burst | off | sync.changes | auth-rejected | 3 | 200 | 1.74 | 7.77 | 10.31 | 100.86 | 200 | 200 |
| integrations | mysql | medium | burst | off | admin.webhooks | auth-rejected | 3 | 26280 | 2.44 | 7.77 | 10.51 | 13274.03 | 26280 | 26280 |
| comments | mysql | small | burst | on | issue.detail | auth-rejected | 3 | 33042 | 2.7 | 7.76 | 11 | 16707.9 | 33042 | 33042 |
| mixed | mysql | medium | burst | on | search | auth-rejected | 3 | 4838 | 2.64 | 7.76 | 10.57 | 2437.67 | 4838 | 4838 |
| comments | mysql | small | burst | on | issue.update | auth-rejected | 3 | 12797 | 2.74 | 7.75 | 10.76 | 6441.59 | 12797 | 12797 |
| session | mysql | medium | 1 | on | sync.changes | ok | 3 | 1 | 7.75 | 7.75 | 7.75 | 0.5 | 0 | 0 |
| mixed | mysql | medium | burst | off | loop.settings | auth-rejected | 3 | 649 | 2.59 | 7.75 | 9.77 | 327.45 | 649 | 649 |
| api-sdk-mcp | mysql | medium | burst | on | document.detail | auth-rejected | 3 | 7994 | 2.57 | 7.75 | 10.91 | 4032.92 | 7994 | 7994 |
| api-sdk-mcp | mysql | medium | burst | on | search | auth-rejected | 3 | 9993 | 2.6 | 7.75 | 10.87 | 5050.24 | 9993 | 9993 |
| integrations | mysql | small | burst | on | issue.list | auth-rejected | 3 | 12682 | 2.26 | 7.74 | 10.46 | 6374.43 | 12682 | 12682 |
| integrations | mysql | small | burst | on | search | auth-rejected | 3 | 6295 | 2.27 | 7.74 | 10.82 | 3164.09 | 6295 | 6295 |
| issues | mysql | medium | burst | off | issue.create | auth-rejected | 3 | 2891 | 2.51 | 7.74 | 11.12 | 1457.35 | 2891 | 2891 |
| mixed | mysql | medium | burst | on | issue.create | auth-rejected | 3 | 920 | 2.68 | 7.74 | 10.09 | 465.43 | 920 | 920 |
| api-sdk-mcp | mysql | medium | burst | on | issue.detail | auth-rejected | 3 | 8005 | 2.58 | 7.74 | 10.79 | 4045.55 | 8005 | 8005 |
| api-sdk-mcp | mysql | medium | burst | on | project.list | auth-rejected | 3 | 9876 | 2.6 | 7.74 | 10.92 | 4991.11 | 9876 | 9876 |
| integrations | mysql | medium | burst | on | issue.list | auth-rejected | 3 | 12941 | 2.31 | 7.73 | 10.35 | 6522.92 | 12941 | 12941 |
| api-sdk-mcp | mysql | medium | burst | on | sync.changes | auth-rejected | 3 | 200 | 1.67 | 7.73 | 9.94 | 100.77 | 200 | 200 |
| api-sdk-mcp | mysql | medium | burst | off | notifications | auth-rejected | 3 | 8055 | 2.44 | 7.72 | 10.4 | 4062.56 | 8055 | 8055 |
| mixed | mysql | small | burst | off | issue.create | auth-rejected | 3 | 958 | 2.61 | 7.71 | 11.08 | 482.17 | 958 | 958 |
| api-sdk-mcp | mysql | medium | burst | off | issue.detail | auth-rejected | 3 | 8030 | 2.45 | 7.71 | 10.32 | 4044.96 | 8030 | 8030 |
| api-sdk-mcp | mysql | medium | burst | on | issue.list | auth-rejected | 3 | 14978 | 2.58 | 7.71 | 10.99 | 7546.55 | 14978 | 14978 |
| mixed | mysql | small | burst | off | account.settings | auth-rejected | 3 | 1301 | 2.61 | 7.7 | 10.79 | 655.23 | 1301 | 1301 |
| mixed | mysql | small | burst | off | team.settings | auth-rejected | 3 | 1230 | 2.62 | 7.7 | 10.14 | 619.07 | 1230 | 1230 |
| documents-api | mysql | small | burst | off | document.update | auth-rejected | 3 | 18409 | 2.61 | 7.7 | 10.7 | 9271.4 | 18409 | 18409 |
| mixed | mysql | small | burst | off | project.update | auth-rejected | 3 | 968 | 2.67 | 7.69 | 9.86 | 487.52 | 968 | 968 |
| integrations | mysql | small | burst | on | issue.detail | auth-rejected | 3 | 1185 | 2.36 | 7.69 | 10.13 | 595.62 | 1185 | 1185 |
| api-sdk-mcp | mysql | medium | burst | off | search | auth-rejected | 3 | 10132 | 2.41 | 7.69 | 10.52 | 5110.1 | 10132 | 10132 |
| mixed | mysql | medium | burst | on | loop.list | auth-rejected | 3 | 1204 | 2.6 | 7.69 | 10.96 | 609.11 | 1204 | 1204 |
| projects | mysql | medium | burst | on | issue.detail | auth-rejected | 3 | 1892 | 2.64 | 7.69 | 11.73 | 955.41 | 1892 | 1892 |
| api-sdk-mcp | mysql | medium | burst | on | notifications | auth-rejected | 3 | 7925 | 2.61 | 7.69 | 10.81 | 4005.12 | 7925 | 7925 |
| mixed | mysql | medium | burst | off | document.create | auth-rejected | 3 | 393 | 2.75 | 7.68 | 10.03 | 198.36 | 393 | 393 |
| mixed | mysql | medium | burst | off | project.list | auth-rejected | 3 | 2529 | 2.62 | 7.68 | 9.78 | 1276.46 | 2529 | 2529 |
| documents-api | mysql | medium | burst | off | document.create | auth-rejected | 3 | 6973 | 2.64 | 7.68 | 10.37 | 3518.28 | 6973 | 6973 |
| api-sdk-mcp | mysql | small | burst | off | issue.list | auth-rejected | 3 | 15581 | 2.49 | 7.67 | 10.07 | 7845.4 | 15581 | 15581 |
| mixed | mysql | medium | burst | off | issue.history | auth-rejected | 3 | 5041 | 2.61 | 7.67 | 9.95 | 2544.34 | 5041 | 5041 |
| integrations | mysql | medium | burst | off | issue.detail | auth-rejected | 3 | 1346 | 2.32 | 7.67 | 10.97 | 679.86 | 1346 | 1346 |
| mixed | mysql | medium | burst | on | project.list | auth-rejected | 3 | 2389 | 2.66 | 7.67 | 10.44 | 1208.6 | 2389 | 2389 |
| comments | mysql | medium | burst | on | notifications | auth-rejected | 3 | 11941 | 2.6 | 7.66 | 10.77 | 6020.16 | 11941 | 11941 |
| mixed | mysql | small | 10 | on | issue.groups | ok | 2 | 1 | 7.65 | 7.65 | 7.65 | 0.5 | 0 | 0 |
| mixed | mysql | small | burst | off | document.update | auth-rejected | 3 | 930 | 2.65 | 7.65 | 10.43 | 468.38 | 930 | 930 |
| api-sdk-mcp | mysql | small | burst | off | notifications | auth-rejected | 3 | 8282 | 2.49 | 7.65 | 10.09 | 4170.18 | 8282 | 8282 |
| mixed | mysql | medium | burst | off | loop.list | auth-rejected | 3 | 1260 | 2.63 | 7.65 | 9.69 | 635.73 | 1260 | 1260 |
| mixed | mysql | medium | burst | off | page.bootstrap | auth-rejected | 3 | 629 | 2.83 | 7.65 | 10.04 | 317.36 | 629 | 629 |
| mixed | mysql | small | burst | off | admin.webhooks | auth-rejected | 3 | 589 | 2.61 | 7.64 | 10.24 | 296.64 | 589 | 589 |
| issues | mysql | small | burst | off | issue.delete.create | auth-rejected | 3 | 2608 | 2.7 | 7.64 | 10.32 | 1312.54 | 2608 | 2608 |
| mixed | mysql | medium | burst | on | project.detail | auth-rejected | 3 | 2408 | 2.64 | 7.64 | 10.59 | 1213.66 | 2408 | 2408 |
| integrations | mysql | medium | burst | on | notifications | auth-rejected | 3 | 12930 | 2.29 | 7.64 | 10.6 | 6517.37 | 12930 | 12930 |
| integrations | mysql | medium | burst | on | search | auth-rejected | 3 | 6440 | 2.28 | 7.64 | 10.38 | 3247.88 | 6440 | 6440 |
| comments | mysql | medium | burst | on | issue.update | auth-rejected | 3 | 13126 | 2.63 | 7.63 | 10.54 | 6620.35 | 13126 | 13126 |
| projects | mysql | small | burst | on | issue.groups | auth-rejected | 3 | 13313 | 2.54 | 7.62 | 10.32 | 6699.68 | 13313 | 13313 |
| realtime | mysql | medium | burst | off | issue.update | auth-rejected | 3 | 25710 | 2.53 | 7.62 | 10.26 | 12979.22 | 25710 | 25710 |
| integrations | mysql | small | burst | off | issue.detail | auth-rejected | 3 | 1330 | 2.04 | 7.61 | 10.13 | 671.63 | 1330 | 1330 |
| mixed | mysql | small | burst | off | page.bootstrap | auth-rejected | 3 | 623 | 2.81 | 7.6 | 10.1 | 313.58 | 623 | 623 |
| mixed | mysql | small | burst | off | project.list | auth-rejected | 3 | 2524 | 2.59 | 7.6 | 10.33 | 1271.17 | 2524 | 2524 |
| api-sdk-mcp | mysql | small | burst | off | document.detail | auth-rejected | 3 | 8308 | 2.49 | 7.6 | 10.15 | 4183.27 | 8308 | 8308 |
| api-sdk-mcp | mysql | small | burst | off | issue.detail | auth-rejected | 3 | 8256 | 2.53 | 7.6 | 10.2 | 4157.09 | 8256 | 8256 |
| mixed | mysql | small | burst | on | sync.changes | auth-rejected | 3 | 200 | 1.91 | 7.6 | 10.45 | 100.64 | 200 | 200 |
| comments | mysql | medium | burst | on | issue.comment | auth-rejected | 3 | 33188 | 2.66 | 7.6 | 10.64 | 16739 | 33188 | 33188 |
| mixed | mysql | small | burst | off | document.create | auth-rejected | 3 | 338 | 2.65 | 7.59 | 10.76 | 170.23 | 338 | 338 |
| mixed | mysql | small | burst | off | issue.update | auth-rejected | 3 | 7515 | 2.58 | 7.59 | 10.37 | 3784.82 | 7515 | 7515 |
| api-sdk-mcp | mysql | small | burst | off | project.list | auth-rejected | 3 | 10250 | 2.5 | 7.59 | 10.38 | 5161.12 | 10250 | 10250 |
| api-sdk-mcp | mysql | small | burst | off | search | auth-rejected | 3 | 10308 | 2.53 | 7.59 | 10.24 | 5190.32 | 10308 | 10308 |
| mixed | mysql | medium | burst | off | issue.groups | auth-rejected | 3 | 2492 | 2.61 | 7.59 | 9.58 | 1257.78 | 2492 | 2492 |
| comments | mysql | medium | burst | on | issue.detail | auth-rejected | 3 | 33321 | 2.6 | 7.59 | 10.33 | 16799.08 | 33321 | 33321 |
| mixed | mysql | small | burst | off | issue.detail | auth-rejected | 3 | 24300 | 2.61 | 7.58 | 10.24 | 12230.41 | 24300 | 24300 |
| mixed | mysql | medium | burst | off | admin.oauth-apps | auth-rejected | 3 | 633 | 2.64 | 7.58 | 9.82 | 319.49 | 633 | 633 |
| mixed | mysql | small | burst | off | issue.comment | auth-rejected | 3 | 2803 | 2.56 | 7.57 | 10.15 | 1411.69 | 2803 | 2803 |
| mixed | mysql | small | burst | off | loop.list | auth-rejected | 3 | 1266 | 2.56 | 7.57 | 10.34 | 637.19 | 1266 | 1266 |
| projects | mysql | small | burst | on | project.update | auth-rejected | 3 | 6094 | 2.53 | 7.57 | 10.79 | 3066.76 | 6094 | 6094 |
| mixed | mysql | medium | burst | off | issue.comment | auth-rejected | 3 | 2766 | 2.62 | 7.57 | 9.78 | 1396.08 | 2766 | 2766 |
| realtime | mysql | medium | burst | off | project.update | auth-rejected | 3 | 8332 | 2.53 | 7.57 | 10.11 | 4206.26 | 8332 | 8332 |
| mixed | mysql | small | burst | off | issue.groups | auth-rejected | 3 | 2461 | 2.65 | 7.56 | 10.17 | 1238.73 | 2461 | 2461 |
| mixed | mysql | small | burst | off | notifications | auth-rejected | 3 | 5007 | 2.6 | 7.56 | 10.6 | 2520.07 | 5007 | 5007 |
| projects | mysql | small | burst | on | search | auth-rejected | 3 | 5418 | 2.53 | 7.56 | 10.69 | 2726.57 | 5418 | 5418 |
| inbox | mysql | small | burst | on | issue.detail | auth-rejected | 3 | 13121 | 2.52 | 7.56 | 10.68 | 6603.08 | 13121 | 13121 |
| integrations | mysql | medium | burst | off | project.list | auth-rejected | 3 | 12968 | 2.39 | 7.56 | 10.44 | 6550.14 | 12968 | 12968 |
| api-sdk-mcp | mysql | medium | burst | off | issue.list | auth-rejected | 3 | 15082 | 2.43 | 7.56 | 10.18 | 7606.65 | 15082 | 15082 |
| mixed | mysql | small | burst | off | issue.history | auth-rejected | 3 | 4995 | 2.6 | 7.55 | 10.49 | 2515.66 | 4995 | 4995 |
| mixed | mysql | medium | burst | off | account.settings | auth-rejected | 3 | 1306 | 2.56 | 7.55 | 9.18 | 658.94 | 1306 | 1306 |
| api-sdk-mcp | mysql | medium | burst | off | project.list | auth-rejected | 3 | 10236 | 2.45 | 7.55 | 10.17 | 5156.19 | 10236 | 10236 |
| search | mysql | medium | burst | on | document.detail | auth-rejected | 3 | 11547 | 2.42 | 7.55 | 10.5 | 5813.63 | 11547 | 11547 |
| issues | mysql | small | burst | off | issue.create | auth-rejected | 3 | 2928 | 2.52 | 7.54 | 10.41 | 1473.59 | 2928 | 2928 |
| mixed | mysql | medium | burst | off | notifications | auth-rejected | 3 | 5009 | 2.55 | 7.54 | 10.01 | 2527.28 | 5009 | 5009 |
| realtime | mysql | medium | burst | off | document.update | auth-rejected | 3 | 10264 | 2.49 | 7.54 | 10.29 | 5181.59 | 10264 | 10264 |
| search | mysql | medium | burst | on | issue.list | auth-rejected | 3 | 11449 | 2.43 | 7.54 | 10.84 | 5770.73 | 11449 | 11449 |
| mixed | mysql | small | burst | off | issue.list | auth-rejected | 3 | 19841 | 2.57 | 7.53 | 10.32 | 9986.15 | 19841 | 19841 |
| mixed | mysql | medium | burst | off | issue.update | auth-rejected | 3 | 7597 | 2.61 | 7.53 | 9.85 | 3833.04 | 7597 | 7597 |
| realtime | mysql | medium | burst | off | issue.comment | auth-rejected | 3 | 15784 | 2.52 | 7.53 | 10 | 7968.26 | 15784 | 15784 |
| api-sdk-mcp | mysql | medium | burst | off | document.detail | auth-rejected | 3 | 8050 | 2.42 | 7.53 | 10.24 | 4060.04 | 8050 | 8050 |
| inbox | mysql | small | burst | on | search | auth-rejected | 3 | 6502 | 2.52 | 7.52 | 10.95 | 3272.1 | 6502 | 6502 |
| mixed | mysql | medium | burst | off | admin.webhooks | auth-rejected | 3 | 619 | 2.65 | 7.52 | 9.87 | 311.55 | 619 | 619 |
| integrations | mysql | medium | burst | off | search | auth-rejected | 3 | 6490 | 2.4 | 7.52 | 10.31 | 3278.1 | 6490 | 6490 |
| mixed | mysql | small | burst | off | project.detail | auth-rejected | 3 | 2496 | 2.61 | 7.51 | 9.78 | 1256.26 | 2496 | 2496 |
| inbox | mysql | small | burst | on | notifications | auth-rejected | 3 | 65847 | 2.53 | 7.51 | 10.66 | 33137.2 | 65847 | 65847 |
| comments | mysql | medium | burst | on | search | auth-rejected | 3 | 4513 | 2.56 | 7.51 | 10.14 | 2275.95 | 4513 | 4513 |
| projects | mysql | small | burst | on | issue.detail | auth-rejected | 3 | 2021 | 2.58 | 7.5 | 10.34 | 1017.43 | 2021 | 2021 |
| integrations | mysql | medium | burst | off | issue.list | auth-rejected | 3 | 13058 | 2.41 | 7.5 | 10.43 | 6595.6 | 13058 | 13058 |
| search | mysql | medium | burst | on | search | auth-rejected | 3 | 73707 | 2.41 | 7.5 | 10.6 | 37141.16 | 73707 | 73707 |
| comments | postgres | small | 10 | on | notifications | ok | 3 | 5 | 4.31 | 7.5 | 7.5 | 2.5 | 0 | 0 |
| integrations | mysql | small | burst | off | issue.list | auth-rejected | 3 | 13247 | 2.15 | 7.49 | 9.96 | 6690.87 | 13247 | 13247 |
| inbox | mysql | small | burst | on | issue.list | auth-rejected | 3 | 13021 | 2.5 | 7.49 | 10.55 | 6552.76 | 13021 | 13021 |
| issues | mysql | small | burst | off | page.bootstrap | auth-rejected | 3 | 3781 | 2.76 | 7.48 | 10.45 | 1902.06 | 3781 | 3781 |
| integrations | mysql | small | burst | off | project.list | auth-rejected | 3 | 13361 | 2.11 | 7.48 | 10.07 | 6740.37 | 13361 | 13361 |
| projects | mysql | small | burst | on | project.list | auth-rejected | 3 | 24552 | 2.48 | 7.48 | 10.43 | 12360.23 | 24552 | 24552 |
| mixed | mysql | medium | burst | off | loop.settings.update | auth-rejected | 3 | 130 | 2.67 | 7.48 | 8.84 | 65.59 | 130 | 130 |
| documents-api | mysql | medium | burst | off | issue.list | auth-rejected | 3 | 11277 | 2.52 | 7.48 | 10.19 | 5705.82 | 11277 | 11277 |
| realtime | mysql | medium | burst | off | notifications | auth-rejected | 3 | 11132 | 2.52 | 7.48 | 10.13 | 5619.79 | 11132 | 11132 |
| api-sdk-mcp | mysql | small | 10 | off | notifications | ok | 3 | 6 | 3.93 | 7.47 | 7.47 | 3.01 | 0 | 0 |
| mixed | mysql | small | burst | off | search | auth-rejected | 3 | 5046 | 2.6 | 7.47 | 10.21 | 2539.7 | 5046 | 5046 |
| integrations | mysql | small | burst | off | notifications | auth-rejected | 3 | 13197 | 2.11 | 7.47 | 9.95 | 6665.62 | 13197 | 13197 |
| mixed | mysql | medium | burst | off | issue.create | auth-rejected | 3 | 927 | 2.59 | 7.47 | 9.94 | 466.58 | 927 | 927 |
| documents-api | mysql | medium | burst | off | issue.detail | auth-rejected | 3 | 6208 | 2.58 | 7.47 | 9.88 | 3141.06 | 6208 | 6208 |
| mixed | sqlite | medium | 10 | on | project.detail | ok | 2 | 1 | 7.47 | 7.47 | 7.47 | 0.5 | 0 | 0 |
| mixed | mysql | small | burst | off | label.create | auth-rejected | 3 | 361 | 2.79 | 7.46 | 9.65 | 181.81 | 361 | 361 |
| projects | mysql | small | burst | on | project.detail | auth-rejected | 3 | 24225 | 2.52 | 7.46 | 10.32 | 12191.07 | 24225 | 24225 |
| mixed | mysql | medium | burst | off | search | auth-rejected | 3 | 5076 | 2.58 | 7.45 | 9.93 | 2561.08 | 5076 | 5076 |
| issues | mysql | medium | burst | on | sync.changes | auth-rejected | 3 | 200 | 2 | 7.44 | 9.71 | 100.79 | 200 | 200 |
| mixed | mysql | medium | 50 | on | apikey.issue.list | auth-rejected | 3 | 8 | 4.92 | 7.43 | 7.43 | 4.02 | 8 | 8 |
| documents-api | mysql | medium | burst | off | document.detail | auth-rejected | 3 | 42140 | 2.55 | 7.43 | 10.21 | 21262.05 | 42140 | 42140 |
| comments | sqlite | small | 10 | on | issue.detail | ok | 3 | 14 | 1.31 | 7.43 | 7.43 | 7.01 | 0 | 0 |
| mixed | mysql | medium | burst | off | issue.list | auth-rejected | 3 | 20317 | 2.59 | 7.42 | 9.79 | 10254.57 | 20317 | 20317 |
| integrations | mysql | medium | burst | off | notifications | auth-rejected | 3 | 13273 | 2.41 | 7.41 | 10.32 | 6704.19 | 13273 | 13273 |
| search | mysql | medium | burst | on | notifications | auth-rejected | 3 | 5808 | 2.39 | 7.41 | 10.83 | 2924.18 | 5808 | 5808 |
| mixed | mysql | small | burst | off | document.detail | auth-rejected | 3 | 2546 | 2.55 | 7.4 | 10 | 1282.25 | 2546 | 2546 |
| realtime | mysql | small | burst | off | issue.comment | auth-rejected | 3 | 15781 | 2.55 | 7.4 | 10.19 | 7936.2 | 15781 | 15781 |
| mixed | mysql | medium | burst | off | issue.detail | auth-rejected | 3 | 24828 | 2.59 | 7.4 | 9.64 | 12531.4 | 24828 | 24828 |
| realtime | mysql | medium | burst | on | sync.changes | auth-rejected | 3 | 200 | 1.63 | 7.39 | 9.64 | 100.96 | 200 | 200 |
| realtime | mysql | small | burst | off | issue.detail | auth-rejected | 3 | 27854 | 2.52 | 7.38 | 10.64 | 14023.17 | 27854 | 27854 |
| search | mysql | small | burst | on | document.detail | auth-rejected | 3 | 11161 | 2.5 | 7.38 | 10.54 | 5614.36 | 11161 | 11161 |
| mixed | mysql | medium | burst | off | apikey.create | auth-rejected | 3 | 250 | 2.79 | 7.38 | 10.16 | 126.14 | 250 | 250 |
| inbox | mysql | medium | burst | on | issue.detail | auth-rejected | 3 | 13592 | 2.51 | 7.38 | 10.35 | 6852 | 13592 | 13592 |
| integrations | mysql | small | burst | off | search | auth-rejected | 3 | 6730 | 2.13 | 7.37 | 10.22 | 3386.89 | 6730 | 6730 |
| documents-api | mysql | medium | burst | off | document.update | auth-rejected | 3 | 18950 | 2.56 | 7.37 | 10.16 | 9588.12 | 18950 | 18950 |
| mixed | mysql | medium | burst | off | team.settings | auth-rejected | 3 | 1294 | 2.58 | 7.36 | 10.28 | 653.12 | 1294 | 1294 |
| realtime | mysql | medium | burst | off | issue.detail | auth-rejected | 3 | 28671 | 2.54 | 7.36 | 9.72 | 14455.99 | 28671 | 28671 |
| inbox | mysql | medium | burst | on | notifications | auth-rejected | 3 | 68251 | 2.52 | 7.36 | 10.17 | 34406.68 | 68251 | 68251 |
| inbox | mysql | medium | burst | on | issue.list | auth-rejected | 3 | 13462 | 2.54 | 7.35 | 10.2 | 6786.46 | 13462 | 13462 |
| realtime | mysql | small | burst | off | document.update | auth-rejected | 3 | 10453 | 2.53 | 7.34 | 10 | 5256.77 | 10453 | 10453 |
| projects | mysql | small | burst | on | issue.list | auth-rejected | 3 | 16356 | 2.5 | 7.34 | 10.49 | 8231.05 | 16356 | 16356 |
| search | mysql | small | burst | on | issue.list | auth-rejected | 3 | 11104 | 2.53 | 7.34 | 10.6 | 5585.69 | 11104 | 11104 |
| issues | mysql | small | burst | off | issue.groups | auth-rejected | 3 | 10282 | 2.47 | 7.33 | 10.15 | 5174.67 | 10282 | 10282 |
| realtime | mysql | small | burst | off | project.update | auth-rejected | 3 | 8264 | 2.53 | 7.33 | 10.36 | 4155.93 | 8264 | 8264 |
| projects | mysql | small | burst | on | notifications | auth-rejected | 3 | 8199 | 2.55 | 7.33 | 10.11 | 4127.63 | 8199 | 8199 |
| mixed | mysql | medium | burst | off | project.detail | auth-rejected | 3 | 2526 | 2.64 | 7.33 | 10.06 | 1274.49 | 2526 | 2526 |
| documents-api | mysql | medium | burst | off | search | auth-rejected | 3 | 11159 | 2.54 | 7.33 | 9.98 | 5646.11 | 11159 | 11159 |
| issues | mysql | small | burst | off | issue.comment | auth-rejected | 3 | 4777 | 2.55 | 7.32 | 10.06 | 2404.15 | 4777 | 4777 |
| realtime | mysql | small | burst | off | issue.update | auth-rejected | 3 | 26284 | 2.5 | 7.32 | 10.15 | 13218.11 | 26284 | 26284 |
| mixed | mysql | medium | burst | off | document.detail | auth-rejected | 3 | 2516 | 2.56 | 7.32 | 10.08 | 1269.9 | 2516 | 2516 |
| inbox | mysql | medium | burst | on | search | auth-rejected | 3 | 6697 | 2.52 | 7.32 | 10.38 | 3382.86 | 6697 | 6697 |
| issues | mysql | small | burst | on | sync.changes | auth-rejected | 3 | 200 | 1.9 | 7.31 | 10.01 | 100.65 | 200 | 200 |
| search | mysql | small | burst | on | search | auth-rejected | 3 | 72826 | 2.53 | 7.3 | 10.31 | 36633.97 | 72826 | 72826 |
| realtime | mysql | small | burst | off | notifications | auth-rejected | 3 | 11105 | 2.53 | 7.28 | 10.18 | 5590.84 | 11105 | 11105 |
| search | mysql | small | burst | on | notifications | auth-rejected | 3 | 5596 | 2.53 | 7.27 | 10.53 | 2814.98 | 5596 | 5596 |
| issues | mysql | small | burst | off | issue.update | auth-rejected | 3 | 11553 | 2.5 | 7.26 | 9.75 | 5814.34 | 11553 | 11553 |
| issues | mysql | small | burst | off | issue.detail | auth-rejected | 3 | 25586 | 2.48 | 7.25 | 9.9 | 12876.8 | 25586 | 25586 |
| issues | mysql | small | burst | off | issue.list | auth-rejected | 3 | 25677 | 2.52 | 7.24 | 9.87 | 12922.59 | 25677 | 25677 |
| mixed | mysql | medium | burst | off | document.update | auth-rejected | 3 | 955 | 2.56 | 7.24 | 9.89 | 480.67 | 955 | 955 |
| comments | mysql | small | burst | off | search | auth-rejected | 3 | 4787 | 2.41 | 7.23 | 10.22 | 2411.6 | 4787 | 4787 |
| comments | mysql | small | burst | off | issue.comment | auth-rejected | 3 | 34974 | 2.41 | 7.19 | 9.83 | 17598.08 | 34974 | 34974 |
| issues | mysql | small | burst | off | issue.history | auth-rejected | 3 | 6350 | 2.52 | 7.18 | 10.13 | 3194.79 | 6350 | 6350 |
| search | mysql | small | burst | off | search | auth-rejected | 3 | 75591 | 2.37 | 7.18 | 10.04 | 38047.44 | 75591 | 75591 |
| comments | mysql | medium | burst | off | notifications | auth-rejected | 3 | 12823 | 2.34 | 7.16 | 9.87 | 6468.87 | 12823 | 12823 |
| comments | mysql | medium | burst | off | issue.comment | auth-rejected | 3 | 36632 | 2.37 | 7.15 | 9.72 | 18479.89 | 36632 | 36632 |
| projects | mysql | small | burst | off | issue.detail | auth-rejected | 3 | 2131 | 2.41 | 7.14 | 10.2 | 1070.78 | 2131 | 2131 |
| search | postgres | medium | 1 | on | notifications | ok | 1 | 1 | 7.14 | 7.14 | 7.14 | 0.5 | 0 | 0 |
| projects | postgres | medium | 10 | on | notifications | ok | 3 | 2 | 5.62 | 7.13 | 7.13 | 1 | 0 | 0 |
| mixed | postgres | small | 10 | on | issue.groups | ok | 2 | 1 | 5.72 | 7.12 | 7.12 | 0.5 | 0 | 0 |
| search | mysql | small | burst | off | issue.list | auth-rejected | 3 | 11787 | 2.43 | 7.11 | 9.85 | 5939.38 | 11787 | 11787 |
| search | mysql | small | burst | off | document.detail | auth-rejected | 3 | 11768 | 2.35 | 7.1 | 9.86 | 5917.55 | 11768 | 11768 |
| search | mysql | small | burst | off | notifications | auth-rejected | 3 | 5846 | 2.38 | 7.1 | 9.88 | 2945.76 | 5846 | 5846 |
| session | postgres | small | 10 | off | notifications | ok | 3 | 2 | 4.63 | 7.1 | 7.1 | 1 | 0 | 0 |
| realtime | sqlite | small | 10 | off | notifications | ok | 3 | 6 | 0.83 | 7.1 | 7.1 | 3 | 0 | 0 |
| comments | mysql | small | burst | off | issue.update | auth-rejected | 3 | 13982 | 2.39 | 7.09 | 9.59 | 7035.41 | 13982 | 13982 |
| comments | mysql | medium | burst | off | issue.update | auth-rejected | 3 | 14852 | 2.36 | 7.09 | 9.75 | 7492.45 | 14852 | 14852 |
| comments | mysql | small | burst | off | notifications | auth-rejected | 3 | 12799 | 2.36 | 7.08 | 9.79 | 6447.9 | 12799 | 12799 |
| projects | mysql | small | burst | off | project.detail | auth-rejected | 3 | 25492 | 2.36 | 7.07 | 9.75 | 12834.06 | 25492 | 25492 |
| comments | mysql | medium | burst | off | issue.detail | auth-rejected | 3 | 35887 | 2.4 | 7.07 | 9.78 | 18115.74 | 35887 | 35887 |
| comments | mysql | small | burst | off | issue.detail | auth-rejected | 3 | 36456 | 2.36 | 7.05 | 9.7 | 18343.78 | 36456 | 36456 |
| mixed | mysql | medium | 50 | off | apikey.issue.list | auth-rejected | 3 | 10 | 4.34 | 7.05 | 7.05 | 5.02 | 10 | 10 |
| issues | mysql | small | burst | off | search | auth-rejected | 3 | 6413 | 2.51 | 7.04 | 9.77 | 3227.5 | 6413 | 6413 |
| projects | mysql | small | burst | off | issue.list | auth-rejected | 3 | 17030 | 2.34 | 7.04 | 9.69 | 8573.83 | 17030 | 17030 |
| projects | mysql | small | burst | off | notifications | auth-rejected | 3 | 8445 | 2.32 | 7.04 | 9.76 | 4243.43 | 8445 | 8445 |
| realtime | mysql | small | burst | off | sync.changes | auth-rejected | 3 | 200 | 1.52 | 7.04 | 9.87 | 100.69 | 200 | 200 |
| projects | mysql | small | burst | off | issue.groups | auth-rejected | 3 | 14227 | 2.34 | 7.03 | 9.76 | 7162.64 | 14227 | 14227 |
| comments | mysql | small | burst | on | sync.changes | auth-rejected | 3 | 200 | 1.79 | 7.02 | 10.32 | 100.56 | 200 | 200 |
| projects | postgres | small | 10 | off | notifications | ok | 2 | 7 | 3.38 | 7.02 | 7.02 | 3.51 | 0 | 0 |
| mixed | mysql | medium | 10 | on | apikey.issue.list | auth-rejected | 3 | 3 | 4.92 | 7.01 | 7.01 | 1.5 | 3 | 3 |
| comments | mysql | medium | burst | off | search | auth-rejected | 3 | 4891 | 2.35 | 7.01 | 9.98 | 2468.97 | 4891 | 4891 |
| inbox | mysql | small | burst | off | sync.changes | auth-rejected | 3 | 200 | 1.73 | 7 | 8.83 | 100.73 | 200 | 200 |
| comments | sqlite | medium | 1 | off | issue.comment | ok | 3 | 2 | 6.56 | 7 | 7 | 1 | 0 | 0 |
| projects | mysql | small | burst | off | project.list | auth-rejected | 3 | 25532 | 2.34 | 6.99 | 9.48 | 12854.2 | 25532 | 25532 |
| mixed | mysql | medium | burst | off | sync.changes | auth-rejected | 3 | 200 | 1.79 | 6.99 | 9.73 | 100.91 | 200 | 200 |
| comments | mysql | small | 10 | off | issue.detail | ok | 3 | 12 | 4.79 | 6.98 | 6.98 | 6.02 | 0 | 0 |
| comments | postgres | small | 10 | on | sync.changes | ok | 3 | 4 | 6 | 6.98 | 6.98 | 2 | 0 | 0 |
| inbox | mysql | small | burst | off | notifications | auth-rejected | 3 | 71384 | 2.33 | 6.97 | 9.76 | 35964 | 71384 | 71384 |
| api-sdk-mcp | postgres | small | 10 | off | notifications | ok | 3 | 3 | 5.92 | 6.97 | 6.97 | 1.5 | 0 | 0 |
| inbox | mysql | medium | burst | off | search | auth-rejected | 3 | 7259 | 2.3 | 6.95 | 9.9 | 3657.11 | 7259 | 7259 |
| inbox | mysql | small | burst | off | issue.detail | auth-rejected | 3 | 14370 | 2.34 | 6.94 | 10.01 | 7237.81 | 14370 | 14370 |
| inbox | mysql | small | burst | off | search | auth-rejected | 3 | 7144 | 2.32 | 6.93 | 9.64 | 3598.25 | 7144 | 7144 |
| projects | mysql | medium | burst | off | search | auth-rejected | 3 | 5938 | 2.3 | 6.92 | 9.4 | 2995.04 | 5938 | 5938 |
| inbox | mysql | small | burst | off | issue.list | auth-rejected | 3 | 14182 | 2.33 | 6.9 | 9.56 | 7145.04 | 14182 | 14182 |
| projects | mysql | medium | burst | off | issue.detail | auth-rejected | 3 | 2235 | 2.3 | 6.89 | 9.14 | 1127.3 | 2235 | 2235 |
| projects | mysql | medium | burst | off | issue.list | auth-rejected | 3 | 17616 | 2.29 | 6.89 | 9.43 | 8875.14 | 17616 | 17616 |
| projects | mysql | small | burst | off | search | auth-rejected | 3 | 5629 | 2.3 | 6.88 | 9.42 | 2833.94 | 5629 | 5629 |
| projects | mysql | small | burst | off | project.update | auth-rejected | 3 | 6465 | 2.36 | 6.87 | 9.46 | 3248.53 | 6465 | 6465 |
| projects | mysql | medium | burst | off | notifications | auth-rejected | 3 | 8807 | 2.29 | 6.87 | 9.67 | 4437.07 | 8807 | 8807 |
| projects | mysql | medium | burst | off | project.detail | auth-rejected | 3 | 26764 | 2.28 | 6.86 | 9.28 | 13506.58 | 26764 | 26764 |
| projects | mysql | medium | burst | off | project.update | auth-rejected | 3 | 6511 | 2.22 | 6.85 | 9.3 | 3280.32 | 6511 | 6511 |
| inbox | mysql | medium | burst | off | notifications | auth-rejected | 3 | 72204 | 2.26 | 6.85 | 9.57 | 36376.63 | 72204 | 72204 |
| projects | mysql | medium | burst | off | project.list | auth-rejected | 3 | 26506 | 2.27 | 6.84 | 9.47 | 13354.03 | 26506 | 26506 |
| search | mysql | medium | burst | off | document.detail | auth-rejected | 3 | 12117 | 2.29 | 6.84 | 9.44 | 6106.96 | 12117 | 12117 |
| inbox | sqlite | small | 1 | off | issue.list | ok | 1 | 1 | 6.84 | 6.84 | 6.84 | 0.5 | 0 | 0 |
| inbox | mysql | medium | burst | off | issue.list | auth-rejected | 3 | 14408 | 2.28 | 6.83 | 9.55 | 7258.8 | 14408 | 14408 |
| issues | sqlite | small | 1 | on | issue.update | ok | 2 | 1 | 6.82 | 6.82 | 6.82 | 0.5 | 0 | 0 |
| inbox | mysql | medium | burst | off | issue.detail | auth-rejected | 3 | 14384 | 2.28 | 6.81 | 9.83 | 7253.22 | 14384 | 14384 |
| realtime | mysql | small | burst | on | sync.changes | auth-rejected | 3 | 199 | 2.12 | 6.79 | 9.51 | 100.16 | 199 | 199 |
| search | mysql | medium | burst | off | search | auth-rejected | 3 | 79728 | 2.27 | 6.78 | 9.48 | 40176.45 | 79728 | 79728 |
| api-sdk-mcp | mysql | small | burst | on | sync.changes | auth-rejected | 3 | 200 | 1.69 | 6.77 | 13.11 | 100.69 | 200 | 200 |
| search | mysql | medium | burst | off | issue.list | auth-rejected | 3 | 12138 | 2.27 | 6.77 | 9.35 | 6127.46 | 12138 | 12138 |
| projects | mysql | medium | burst | off | issue.groups | auth-rejected | 3 | 14566 | 2.28 | 6.75 | 9.32 | 7338.52 | 14566 | 14566 |
| search | mysql | medium | burst | off | notifications | auth-rejected | 3 | 6126 | 2.26 | 6.75 | 9.21 | 3092.5 | 6126 | 6126 |
| mixed | mysql | medium | burst | on | loop.settings.update | auth-rejected | 3 | 113 | 2.68 | 6.73 | 10.15 | 56.94 | 113 | 113 |
| session | postgres | medium | 10 | on | notifications | ok | 3 | 6 | 3.78 | 6.73 | 6.73 | 3.01 | 0 | 0 |
| api-sdk-mcp | mysql | medium | burst | off | sync.changes | auth-rejected | 3 | 200 | 1.73 | 6.71 | 10.42 | 100.82 | 200 | 200 |
| comments | mysql | medium | burst | on | sync.changes | auth-rejected | 3 | 199 | 1.78 | 6.7 | 9.89 | 100.37 | 199 | 199 |
| documents-api | mysql | small | burst | on | sync.changes | auth-rejected | 3 | 199 | 1.71 | 6.57 | 10.22 | 100.21 | 199 | 199 |
| comments | mysql | medium | burst | off | sync.changes | auth-rejected | 3 | 200 | 1.71 | 6.57 | 10.63 | 100.89 | 200 | 200 |
| mixed | mysql | small | burst | off | sync.changes | auth-rejected | 3 | 200 | 1.7 | 6.51 | 9.14 | 100.67 | 200 | 200 |
| issues | mysql | small | burst | off | sync.changes | auth-rejected | 3 | 200 | 1.47 | 6.5 | 10.13 | 100.62 | 200 | 200 |
| mixed | sqlite | small | 1 | on | sync.changes | ok | 1 | 1 | 6.47 | 6.47 | 6.47 | 0.5 | 0 | 0 |
| documents-api | mysql | medium | burst | off | sync.changes | auth-rejected | 3 | 200 | 1.79 | 6.46 | 11.26 | 100.84 | 200 | 200 |
| comments | mysql | small | 1 | on | sync.changes | ok | 3 | 1 | 6.44 | 6.44 | 6.44 | 0.5 | 0 | 0 |
| inbox | mysql | medium | burst | off | sync.changes | auth-rejected | 3 | 200 | 1.42 | 6.43 | 9.42 | 100.79 | 200 | 200 |
| realtime | mysql | medium | burst | off | sync.changes | auth-rejected | 3 | 200 | 1.49 | 6.43 | 8.84 | 100.84 | 200 | 200 |
| mixed | mysql | medium | burst | on | sync.changes | auth-rejected | 3 | 200 | 1.79 | 6.43 | 8.79 | 100.77 | 200 | 200 |
| documents-api | mysql | medium | burst | on | sync.changes | auth-rejected | 3 | 199 | 1.72 | 6.4 | 8.32 | 100.38 | 199 | 199 |
| search | mysql | medium | burst | on | sync.changes | auth-rejected | 3 | 200 | 1.52 | 6.4 | 9.42 | 100.81 | 200 | 200 |
| api-sdk-mcp | postgres | medium | 10 | on | notifications | ok | 3 | 3 | 5.46 | 6.33 | 6.33 | 1.51 | 0 | 0 |
| realtime | mysql | small | 1 | off | notifications | ok | 1 | 1 | 6.32 | 6.32 | 6.32 | 0.5 | 0 | 0 |
| issues | sqlite | small | 10 | on | issue.groups | ok | 3 | 7 | 2.59 | 6.32 | 6.32 | 3.5 | 0 | 0 |
| search | mysql | small | burst | on | sync.changes | auth-rejected | 3 | 200 | 1.73 | 6.27 | 8.77 | 100.61 | 200 | 200 |
| api-sdk-mcp | mysql | small | 10 | off | issue.detail | ok | 3 | 3 | 6.03 | 6.23 | 6.23 | 1.5 | 0 | 0 |
| documents-api | postgres | small | 10 | on | issue.detail | ok | 2 | 1 | 6.19 | 6.19 | 6.19 | 0.5 | 0 | 0 |
| session | mysql | small | 10 | on | notifications | ok | 3 | 3 | 3.9 | 6.15 | 6.15 | 1.5 | 0 | 0 |
| documents-api | sqlite | medium | 10 | on | sync.changes | ok | 3 | 5 | 1.13 | 6.15 | 6.15 | 2.5 | 0 | 0 |
| mixed | sqlite | medium | 50 | off | notifications | ok | 2 | 1 | 6.14 | 6.14 | 6.14 | 0.5 | 0 | 0 |
| comments | mysql | small | burst | off | sync.changes | auth-rejected | 3 | 200 | 1.5 | 6.13 | 10.04 | 100.66 | 200 | 200 |
| mixed | postgres | medium | 10 | on | loop.settings | ok | 2 | 1 | 6.06 | 6.06 | 6.06 | 0.5 | 0 | 0 |
| api-sdk-mcp | mysql | small | 1 | on | notifications | ok | 1 | 1 | 6.05 | 6.05 | 6.05 | 0.5 | 0 | 0 |
| mixed | postgres | medium | 10 | on | notifications | ok | 2 | 1 | 6.05 | 6.05 | 6.05 | 0.5 | 0 | 0 |
| comments | postgres | medium | 10 | on | notifications | ok | 3 | 7 | 4.07 | 5.96 | 5.96 | 3.51 | 0 | 0 |
| issues | mysql | medium | burst | off | sync.changes | auth-rejected | 3 | 200 | 1.67 | 5.95 | 10.06 | 100.83 | 200 | 200 |
| search | mysql | small | burst | off | sync.changes | auth-rejected | 3 | 200 | 1.45 | 5.89 | 9.3 | 100.62 | 200 | 200 |
| api-sdk-mcp | mysql | small | burst | off | sync.changes | auth-rejected | 3 | 200 | 1.62 | 5.87 | 9.15 | 100.63 | 200 | 200 |
| mixed | sqlite | small | 10 | on | sync.changes | ok | 2 | 5 | 0.95 | 5.86 | 5.86 | 2.5 | 0 | 0 |
| search | postgres | small | 10 | off | notifications | ok | 3 | 2 | 4.89 | 5.84 | 5.84 | 1 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 10 | on | apikey.issue.list | ok | 3 | 10 | 3.4 | 5.84 | 5.84 | 5.01 | 0 | 0 |
| projects | postgres | medium | 1 | off | notifications | ok | 2 | 1 | 5.81 | 5.81 | 5.81 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | 1 | on | apikey.issue.list | ok | 1 | 1 | 5.74 | 5.74 | 5.74 | 0.5 | 0 | 0 |
| mixed | mysql | small | 10 | off | project.detail | ok | 2 | 1 | 3.54 | 5.71 | 5.71 | 0.5 | 0 | 0 |
| comments | postgres | medium | 10 | off | notifications | ok | 3 | 7 | 3.72 | 5.69 | 5.69 | 3.51 | 0 | 0 |
| search | postgres | medium | 10 | on | notifications | ok | 1 | 2 | 4.19 | 5.61 | 5.61 | 1 | 0 | 0 |
| mixed | mysql | small | 50 | on | apikey.issue.list | auth-rejected | 3 | 11 | 4.21 | 5.56 | 5.56 | 5.49 | 11 | 11 |
| search | mysql | medium | burst | off | sync.changes | auth-rejected | 3 | 200 | 1.62 | 5.51 | 7.82 | 100.77 | 200 | 200 |
| mixed | sqlite | small | 10 | on | issue.history | ok | 3 | 3 | 4.98 | 5.48 | 5.48 | 1.5 | 0 | 0 |
| inbox | sqlite | small | 10 | on | sync.changes | ok | 3 | 12 | 3.03 | 5.48 | 5.48 | 6.01 | 0 | 0 |
| issues | sqlite | small | 10 | on | issue.history | ok | 3 | 4 | 2.02 | 5.42 | 5.42 | 2 | 0 | 0 |
| session | mysql | medium | 10 | off | page.bootstrap | ok | 3 | 18 | 4.1 | 5.4 | 5.4 | 9.02 | 18 | 0 |
| comments | postgres | small | 10 | off | notifications | ok | 3 | 4 | 2.99 | 5.37 | 5.37 | 2.01 | 0 | 0 |
| documents-api | sqlite | medium | 1 | off | issue.list | ok | 1 | 1 | 5.36 | 5.36 | 5.36 | 0.5 | 0 | 0 |
| session | sqlite | small | 10 | off | issue.list | ok | 3 | 6 | 2.33 | 5.35 | 5.35 | 3 | 0 | 0 |
| search | sqlite | small | 1 | on | sync.changes | ok | 2 | 1 | 5.31 | 5.31 | 5.31 | 0.5 | 0 | 0 |
| issues | sqlite | small | 1 | off | sync.changes | ok | 1 | 1 | 5.3 | 5.3 | 5.3 | 0.5 | 0 | 0 |
| api-sdk-mcp | mysql | medium | 10 | on | apikey.issue.list | auth-rejected | 3 | 14 | 3.94 | 5.27 | 5.27 | 7.01 | 14 | 14 |
| mixed | sqlite | small | 10 | off | apikey.issue.list | ok | 2 | 2 | 4.16 | 5.27 | 5.27 | 1 | 0 | 0 |
| issues | sqlite | small | 1 | on | sync.changes | ok | 1 | 2 | 3.42 | 5.26 | 5.26 | 1 | 0 | 0 |
| integrations | mysql | small | 10 | off | notifications | ok | 3 | 2 | 5.25 | 5.25 | 5.25 | 1 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 1 | on | issue.list | ok | 1 | 1 | 5.25 | 5.25 | 5.25 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 10 | off | project.detail | ok | 2 | 2 | 0.99 | 5.21 | 5.21 | 1 | 0 | 0 |
| api-sdk-mcp | mysql | medium | 50 | off | apikey.issue.list | auth-rejected | 3 | 69 | 3.62 | 5.16 | 5.63 | 34.63 | 69 | 69 |
| realtime | sqlite | small | 1 | off | sync.changes | ok | 1 | 2 | 2.5 | 5.15 | 5.15 | 1 | 0 | 0 |
| search | sqlite | small | 1 | off | sync.changes | ok | 1 | 1 | 5.12 | 5.12 | 5.12 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 1 | on | issue.detail | ok | 1 | 1 | 5.09 | 5.09 | 5.09 | 0.5 | 0 | 0 |
| comments | sqlite | small | 1 | on | sync.changes | ok | 1 | 2 | 2.79 | 5.03 | 5.03 | 1 | 0 | 0 |
| session | sqlite | medium | 10 | on | sync.changes | ok | 3 | 8 | 1.18 | 5.03 | 5.03 | 4.01 | 0 | 0 |
| mixed | mysql | medium | 200 | off | apikey.issue.list | auth-rejected | 3 | 47 | 2.32 | 5 | 12.3 | 23.64 | 47 | 38 |
| search | postgres | small | 10 | on | notifications | ok | 3 | 3 | 4.15 | 5 | 5 | 1.5 | 0 | 0 |
| issues | sqlite | small | 10 | off | issue.detail | ok | 3 | 13 | 1.97 | 4.97 | 4.97 | 6.51 | 0 | 0 |
| api-sdk-mcp | mysql | medium | 50 | on | apikey.issue.list | auth-rejected | 3 | 71 | 3.17 | 4.94 | 6.27 | 35.63 | 71 | 71 |
| api-sdk-mcp | postgres | small | 10 | on | notifications | ok | 3 | 3 | 3.62 | 4.93 | 4.93 | 1.5 | 0 | 0 |
| mixed | sqlite | small | 10 | on | issue.groups | ok | 1 | 1 | 4.93 | 4.93 | 4.93 | 0.5 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 10 | on | apikey.issue.list | ok | 3 | 15 | 2.85 | 4.87 | 4.87 | 7.51 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 10 | on | issue.list | ok | 3 | 10 | 3.19 | 4.85 | 4.85 | 5.01 | 0 | 0 |
| mixed | sqlite | small | 1 | off | issue.detail | ok | 3 | 1 | 4.84 | 4.84 | 4.84 | 0.5 | 0 | 0 |
| projects | sqlite | small | 1 | off | project.detail | ok | 2 | 2 | 3.91 | 4.77 | 4.77 | 1 | 0 | 0 |
| mixed | sqlite | small | 10 | off | sync.changes | ok | 3 | 3 | 2.49 | 4.76 | 4.76 | 1.5 | 0 | 0 |
| mixed | postgres | small | 10 | on | loop.settings | ok | 1 | 2 | 2.96 | 4.71 | 4.71 | 1 | 0 | 0 |
| comments | sqlite | small | 10 | off | sync.changes | ok | 3 | 5 | 3.46 | 4.68 | 4.68 | 2.5 | 0 | 0 |
| mixed | postgres | small | 50 | on | admin.api-keys | ok | 2 | 1 | 4.66 | 4.66 | 4.66 | 0.5 | 0 | 0 |
| api-sdk-mcp | mysql | small | 50 | off | apikey.issue.list | auth-rejected | 3 | 70 | 2.58 | 4.65 | 6.53 | 35.06 | 70 | 70 |
| comments | mysql | medium | 1 | off | notifications | ok | 2 | 1 | 4.61 | 4.61 | 4.61 | 0.5 | 0 | 0 |
| documents-api | mysql | small | 1 | off | document.create | auth-rejected | 1 | 1 | 4.57 | 4.57 | 4.57 | 0.5 | 1 | 1 |
| api-sdk-mcp | mysql | medium | 10 | off | apikey.issue.list | ok | 3 | 14 | 2.5 | 4.57 | 4.57 | 7.02 | 14 | 0 |
| documents-api | sqlite | small | 1 | off | sync.changes | ok | 1 | 1 | 4.52 | 4.52 | 4.52 | 0.5 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 1 | on | sync.changes | ok | 1 | 1 | 4.52 | 4.52 | 4.52 | 0.5 | 0 | 0 |
| issues | mysql | medium | 10 | off | page.bootstrap | ok | 3 | 2 | 4.26 | 4.5 | 4.5 | 1 | 2 | 0 |
| inbox | sqlite | medium | 50 | on | notifications | ok | 3 | 108 | 0.79 | 4.49 | 145.93 | 54.19 | 0 | 0 |
| mixed | sqlite | small | 10 | off | issue.history | ok | 3 | 4 | 2.21 | 4.48 | 4.48 | 2 | 0 | 0 |
| session | sqlite | small | 1 | on | sync.changes | ok | 1 | 1 | 4.44 | 4.44 | 4.44 | 0.5 | 0 | 0 |
| comments | sqlite | small | 1 | off | sync.changes | ok | 2 | 1 | 1.36 | 4.42 | 4.42 | 0.5 | 0 | 0 |
| mixed | mysql | small | 10 | off | notifications | ok | 2 | 1 | 3.92 | 4.4 | 4.4 | 0.5 | 0 | 0 |
| issues | mysql | medium | 50 | off | page.bootstrap | auth-rejected | 3 | 12 | 1.8 | 4.38 | 4.38 | 6.02 | 12 | 12 |
| mixed | sqlite | medium | 1 | on | project.detail | ok | 1 | 1 | 4.38 | 4.38 | 4.38 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | 10 | on | apikey.issue.list | ok | 3 | 2 | 2.79 | 4.33 | 4.33 | 1 | 0 | 0 |
| mixed | mysql | small | 200 | off | apikey.issue.list | auth-rejected | 3 | 44 | 2.34 | 4.3 | 4.77 | 22.18 | 44 | 44 |
| inbox | sqlite | small | 1 | off | issue.detail | ok | 1 | 1 | 4.28 | 4.28 | 4.28 | 0.5 | 0 | 0 |
| realtime | sqlite | small | 10 | on | sync.changes | ok | 3 | 7 | 2 | 4.25 | 4.25 | 3.5 | 0 | 0 |
| mixed | mysql | small | 10 | on | loop.settings | ok | 1 | 1 | 4.21 | 4.21 | 4.21 | 0.5 | 0 | 0 |
| search | sqlite | small | 10 | on | document.detail | ok | 3 | 2 | 3.52 | 4.21 | 4.21 | 1 | 0 | 0 |
| inbox | sqlite | small | 1 | off | sync.changes | ok | 3 | 2 | 3.12 | 4.2 | 4.2 | 1 | 0 | 0 |
| projects | mysql | small | 10 | off | notifications | ok | 2 | 1 | 3.58 | 4.18 | 4.18 | 0.5 | 0 | 0 |
| session | sqlite | small | 1 | off | sync.changes | ok | 2 | 1 | 3.86 | 4.15 | 4.15 | 0.5 | 0 | 0 |
| session | sqlite | small | 1 | off | notifications | ok | 2 | 1 | 2.44 | 4.14 | 4.14 | 0.5 | 0 | 0 |
| api-sdk-mcp | mysql | small | 50 | on | apikey.issue.list | auth-rejected | 3 | 66 | 2.42 | 4.13 | 5.04 | 33.09 | 66 | 66 |
| comments | mysql | small | 10 | on | notifications | ok | 3 | 3 | 3.89 | 4.07 | 4.07 | 1.5 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 50 | on | notifications | ok | 3 | 25 | 0.8 | 4.07 | 8.9 | 12.53 | 0 | 0 |
| issues | sqlite | small | 1 | off | issue.groups | ok | 1 | 1 | 4.01 | 4.01 | 4.01 | 0.5 | 0 | 0 |
| session | sqlite | medium | 1 | on | sync.changes | ok | 1 | 2 | 0.94 | 4 | 4 | 1 | 0 | 0 |
| mixed | mysql | small | 1 | off | project.detail | ok | 1 | 1 | 3.96 | 3.96 | 3.96 | 0.5 | 0 | 0 |
| documents-api | sqlite | small | 10 | on | sync.changes | ok | 3 | 5 | 1.36 | 3.96 | 3.96 | 2.5 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 1 | on | apikey.issue.list | ok | 1 | 1 | 3.92 | 3.92 | 3.92 | 0.5 | 0 | 0 |
| realtime | sqlite | small | 1 | on | issue.detail | ok | 1 | 1 | 3.91 | 3.91 | 3.91 | 0.5 | 0 | 0 |
| session | sqlite | medium | 10 | on | notifications | ok | 3 | 5 | 0.7 | 3.87 | 3.87 | 2.51 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 1 | off | apikey.issue.list | ok | 2 | 1 | 3.86 | 3.86 | 3.86 | 0.5 | 0 | 0 |
| session | mysql | medium | 50 | off | page.bootstrap | auth-rejected | 3 | 87 | 1.48 | 3.85 | 4.44 | 43.63 | 87 | 87 |
| realtime | sqlite | medium | 10 | on | notifications | ok | 3 | 6 | 0.74 | 3.84 | 3.84 | 3 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 1 | off | issue.list | ok | 1 | 1 | 3.82 | 3.82 | 3.82 | 0.5 | 0 | 0 |
| comments | sqlite | small | 10 | on | sync.changes | ok | 3 | 6 | 2.25 | 3.81 | 3.81 | 3 | 0 | 0 |
| mixed | mysql | small | 10 | on | admin.api-keys | ok | 3 | 1 | 3.8 | 3.8 | 3.8 | 0.5 | 0 | 0 |
| mixed | sqlite | small | 10 | on | loop.list | ok | 3 | 2 | 0.86 | 3.72 | 3.72 | 1 | 0 | 0 |
| session | mysql | medium | 10 | on | page.bootstrap | auth-rejected | 3 | 21 | 2.04 | 3.7 | 4.64 | 10.52 | 21 | 21 |
| inbox | sqlite | small | 50 | on | sync.changes | ok | 3 | 47 | 1.07 | 3.63 | 6.56 | 23.55 | 0 | 0 |
| mixed | sqlite | medium | 10 | off | issue.update | ok | 2 | 1 | 3.62 | 3.62 | 3.62 | 0.5 | 0 | 0 |
| mixed | mysql | medium | 10 | on | issue.detail | auth-rejected | 3 | 13 | 1.09 | 3.59 | 3.59 | 6.53 | 13 | 13 |
| mixed | sqlite | medium | 1 | off | sync.changes | ok | 1 | 1 | 3.59 | 3.59 | 3.59 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | 1 | on | sync.changes | ok | 1 | 1 | 3.59 | 3.59 | 3.59 | 0.5 | 0 | 0 |
| search | sqlite | small | 10 | on | sync.changes | ok | 3 | 3 | 1.13 | 3.57 | 3.57 | 1.5 | 0 | 0 |
| issues | mysql | medium | 50 | on | page.bootstrap | auth-rejected | 3 | 11 | 1.85 | 3.53 | 3.53 | 5.52 | 11 | 11 |
| issues | sqlite | small | 1 | off | issue.detail | ok | 1 | 1 | 3.53 | 3.53 | 3.53 | 0.5 | 0 | 0 |
| inbox | sqlite | small | 10 | on | notifications | ok | 3 | 32 | 2.28 | 3.53 | 3.64 | 16.02 | 0 | 0 |
| mixed | sqlite | medium | 1 | off | project.detail | ok | 1 | 1 | 3.52 | 3.52 | 3.52 | 0.5 | 0 | 0 |
| comments | sqlite | medium | 1 | on | sync.changes | ok | 2 | 1 | 3.52 | 3.52 | 3.52 | 0.5 | 0 | 0 |
| search | mysql | small | 10 | on | notifications | ok | 3 | 2 | 3.29 | 3.47 | 3.47 | 1 | 0 | 0 |
| issues | mysql | medium | 10 | on | issue.list | auth-rejected | 3 | 13 | 1.06 | 3.47 | 3.47 | 6.52 | 13 | 13 |
| issues | sqlite | medium | 1 | off | issue.list | ok | 1 | 1 | 3.47 | 3.47 | 3.47 | 0.5 | 0 | 0 |
| comments | mysql | medium | 10 | on | sync.changes | auth-rejected | 3 | 6 | 1.08 | 3.46 | 3.46 | 3 | 6 | 6 |
| documents-api | mysql | medium | 10 | on | search | auth-rejected | 3 | 7 | 1.25 | 3.42 | 3.42 | 3.51 | 7 | 7 |
| issues | sqlite | small | 1 | on | issue.groups | ok | 3 | 2 | 2.46 | 3.42 | 3.42 | 1 | 0 | 0 |
| inbox | mysql | medium | 10 | on | search | auth-rejected | 3 | 6 | 1.09 | 3.41 | 3.41 | 3.01 | 6 | 6 |
| projects | sqlite | small | 1 | off | issue.groups | ok | 1 | 1 | 3.39 | 3.39 | 3.39 | 0.5 | 0 | 0 |
| inbox | sqlite | small | 1 | on | issue.detail | ok | 2 | 1 | 2.16 | 3.37 | 3.37 | 0.5 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 1 | on | issue.detail | ok | 2 | 1 | 1.17 | 3.37 | 3.37 | 0.5 | 0 | 0 |
| integrations | mysql | medium | 10 | on | issue.list | auth-rejected | 3 | 8 | 0.78 | 3.34 | 3.34 | 4.01 | 8 | 8 |
| realtime | mysql | medium | 10 | on | issue.update | auth-rejected | 3 | 13 | 0.84 | 3.33 | 3.33 | 6.51 | 13 | 13 |
| mixed | mysql | small | 1 | off | notifications | ok | 1 | 1 | 3.32 | 3.32 | 3.32 | 0.5 | 0 | 0 |
| session | sqlite | medium | 1 | off | issue.list | ok | 1 | 1 | 3.32 | 3.32 | 3.32 | 0.5 | 0 | 0 |
| issues | mysql | medium | 10 | on | issue.history | auth-rejected | 3 | 3 | 0.96 | 3.3 | 3.3 | 1.5 | 3 | 3 |
| projects | mysql | medium | 10 | on | project.list | auth-rejected | 3 | 11 | 0.99 | 3.28 | 3.28 | 5.51 | 11 | 11 |
| mixed | sqlite | medium | 1 | off | issue.detail | ok | 2 | 1 | 3.13 | 3.26 | 3.26 | 0.5 | 0 | 0 |
| realtime | mysql | medium | 10 | on | document.update | auth-rejected | 3 | 4 | 1.03 | 3.24 | 3.24 | 2 | 4 | 4 |
| search | mysql | medium | 10 | on | search | auth-rejected | 3 | 34 | 0.98 | 3.23 | 3.63 | 17.03 | 34 | 34 |
| inbox | mysql | medium | 10 | on | notifications | auth-rejected | 3 | 24 | 0.99 | 3.22 | 3.47 | 12.02 | 24 | 24 |
| api-sdk-mcp | mysql | medium | 50 | on | search | auth-rejected | 3 | 29 | 0.61 | 3.2 | 3.43 | 14.55 | 29 | 29 |
| mixed | mysql | medium | 50 | off | issue.update | auth-rejected | 3 | 16 | 0.87 | 3.18 | 3.18 | 8.02 | 16 | 16 |
| issues | mysql | medium | 10 | on | issue.detail | auth-rejected | 3 | 11 | 0.98 | 3.17 | 3.17 | 5.51 | 11 | 11 |
| integrations | mysql | medium | 10 | on | project.list | auth-rejected | 3 | 9 | 0.9 | 3.17 | 3.17 | 4.51 | 9 | 9 |
| projects | mysql | medium | 10 | on | issue.list | auth-rejected | 3 | 8 | 0.97 | 3.16 | 3.16 | 4.01 | 8 | 8 |
| inbox | sqlite | small | 1 | off | notifications | ok | 3 | 3 | 2.42 | 3.16 | 3.16 | 1.5 | 0 | 0 |
| comments | mysql | small | 10 | off | notifications | ok | 3 | 5 | 2.92 | 3.15 | 3.15 | 2.51 | 0 | 0 |
| comments | mysql | medium | 10 | on | issue.detail | auth-rejected | 3 | 15 | 1.13 | 3.15 | 3.15 | 7.51 | 15 | 15 |
| integrations | mysql | medium | 50 | off | search | auth-rejected | 3 | 16 | 0.63 | 3.14 | 3.14 | 8.03 | 16 | 16 |
| issues | mysql | medium | 50 | off | search | auth-rejected | 3 | 17 | 0.61 | 3.13 | 3.13 | 8.52 | 17 | 17 |
| mixed | sqlite | small | 10 | off | loop.list | ok | 2 | 1 | 3.13 | 3.13 | 3.13 | 0.5 | 0 | 0 |
| projects | mysql | medium | 10 | on | project.detail | auth-rejected | 3 | 13 | 1.14 | 3.12 | 3.12 | 6.51 | 13 | 13 |
| realtime | mysql | medium | 10 | on | project.update | auth-rejected | 3 | 6 | 0.95 | 3.12 | 3.12 | 3 | 6 | 6 |
| session | mysql | medium | 50 | on | page.bootstrap | auth-rejected | 3 | 84 | 1.51 | 3.12 | 4.62 | 42.15 | 84 | 84 |
| integrations | mysql | medium | 50 | on | project.list | auth-rejected | 3 | 32 | 0.81 | 3.12 | 3.25 | 16.06 | 32 | 32 |
| documents-api | mysql | medium | 50 | off | issue.detail | auth-rejected | 3 | 19 | 0.6 | 3.11 | 3.11 | 9.52 | 19 | 19 |
| documents-api | mysql | small | 10 | off | sync.changes | auth-rejected | 3 | 6 | 0.65 | 3.09 | 3.09 | 3.01 | 6 | 6 |
| inbox | mysql | medium | 10 | on | issue.detail | auth-rejected | 3 | 3 | 1.03 | 3.09 | 3.09 | 1.5 | 3 | 3 |
| search | mysql | medium | 50 | on | notifications | auth-rejected | 3 | 13 | 0.61 | 3.09 | 3.09 | 6.52 | 13 | 13 |
| realtime | mysql | medium | 10 | on | issue.detail | auth-rejected | 3 | 12 | 0.97 | 3.07 | 3.07 | 6.01 | 12 | 12 |
| mixed | mysql | medium | 50 | on | project.detail | auth-rejected | 3 | 6 | 0.53 | 3.07 | 3.07 | 3.01 | 6 | 6 |
| mixed | mysql | medium | 10 | on | document.detail | auth-rejected | 1 | 5 | 0.98 | 3.05 | 3.05 | 2.51 | 5 | 5 |
| issues | mysql | medium | 10 | on | sync.changes | auth-rejected | 3 | 4 | 1 | 3.05 | 3.05 | 2 | 4 | 4 |
| comments | mysql | medium | 50 | off | notifications | auth-rejected | 3 | 31 | 0.62 | 3.05 | 3.12 | 15.54 | 31 | 31 |
| api-sdk-mcp | mysql | medium | 50 | on | sync.changes | auth-rejected | 3 | 15 | 0.85 | 3.04 | 3.04 | 7.53 | 15 | 15 |
| mixed | postgres | small | 10 | on | account.settings | ok | 1 | 1 | 3.04 | 3.04 | 3.04 | 0.5 | 0 | 0 |
| mixed | mysql | medium | 10 | on | issue.list | auth-rejected | 3 | 9 | 1.06 | 3 | 3 | 4.52 | 9 | 9 |
| comments | sqlite | small | 1 | off | issue.detail | ok | 1 | 1 | 3 | 3 | 3 | 0.5 | 0 | 0 |
| inbox | sqlite | small | 10 | on | issue.detail | ok | 3 | 2 | 2.68 | 3 | 3 | 1 | 0 | 0 |
| issues | mysql | medium | 50 | off | issue.update | auth-rejected | 3 | 32 | 0.65 | 2.97 | 3.35 | 16.05 | 32 | 32 |
| integrations | mysql | medium | 50 | on | notifications | auth-rejected | 3 | 36 | 0.67 | 2.97 | 3 | 18.06 | 36 | 36 |
| integrations | sqlite | small | 1 | on | notifications | ok | 2 | 1 | 2.34 | 2.97 | 2.97 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | 10 | off | sync.changes | ok | 2 | 1 | 2.97 | 2.97 | 2.97 | 0.5 | 0 | 0 |
| mixed | mysql | medium | 50 | on | notifications | auth-rejected | 3 | 14 | 0.66 | 2.96 | 2.96 | 7.03 | 14 | 14 |
| api-sdk-mcp | sqlite | small | 1 | off | issue.detail | ok | 1 | 1 | 2.96 | 2.96 | 2.96 | 0.5 | 0 | 0 |
| projects | sqlite | small | 1 | on | issue.groups | ok | 1 | 1 | 2.96 | 2.96 | 2.96 | 0.5 | 0 | 0 |
| documents-api | mysql | small | 1 | on | document.create | auth-rejected | 2 | 1 | 2.95 | 2.95 | 2.95 | 0.5 | 1 | 1 |
| documents-api | sqlite | small | 1 | on | sync.changes | ok | 2 | 1 | 2.94 | 2.94 | 2.94 | 0.5 | 0 | 0 |
| mixed | mysql | medium | 50 | off | search | auth-rejected | 3 | 14 | 0.62 | 2.93 | 2.93 | 7.03 | 14 | 14 |
| session | mysql | medium | 50 | on | sync.changes | auth-rejected | 3 | 39 | 0.67 | 2.93 | 3.17 | 19.55 | 39 | 39 |
| inbox | sqlite | small | 1 | on | notifications | ok | 3 | 4 | 2.27 | 2.93 | 2.93 | 2 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 10 | off | notifications | ok | 3 | 3 | 1.65 | 2.93 | 2.93 | 1.5 | 0 | 0 |
| documents-api | mysql | medium | 50 | off | document.update | auth-rejected | 3 | 49 | 0.73 | 2.92 | 3.32 | 24.56 | 49 | 49 |
| realtime | mysql | medium | 50 | on | project.update | auth-rejected | 3 | 16 | 0.67 | 2.92 | 3.39 | 8.03 | 16 | 16 |
| mixed | mysql | medium | 50 | on | issue.detail | auth-rejected | 3 | 62 | 0.72 | 2.91 | 3.02 | 31.1 | 62 | 62 |
| realtime | mysql | medium | 10 | off | issue.detail | ok | 3 | 12 | 1.15 | 2.9 | 2.9 | 6.01 | 12 | 0 |
| search | mysql | medium | 50 | off | issue.list | auth-rejected | 3 | 28 | 0.69 | 2.9 | 2.98 | 14.04 | 28 | 28 |
| mixed | mysql | medium | 10 | on | loop.settings | auth-rejected | 1 | 1 | 2.89 | 2.89 | 2.89 | 0.5 | 1 | 1 |
| inbox | mysql | medium | 50 | off | sync.changes | auth-rejected | 3 | 35 | 0.72 | 2.89 | 3.12 | 17.56 | 35 | 35 |
| integrations | mysql | medium | 50 | off | issue.list | auth-rejected | 3 | 36 | 0.77 | 2.89 | 3.23 | 18.07 | 36 | 36 |
| inbox | mysql | medium | 50 | on | sync.changes | auth-rejected | 3 | 36 | 0.68 | 2.89 | 2.99 | 18.07 | 36 | 36 |
| integrations | mysql | medium | 50 | on | issue.list | auth-rejected | 3 | 31 | 0.71 | 2.88 | 3.03 | 15.55 | 31 | 31 |
| integrations | sqlite | medium | 1 | on | issue.list | ok | 1 | 1 | 2.88 | 2.88 | 2.88 | 0.5 | 0 | 0 |
| realtime | mysql | medium | 10 | on | issue.comment | auth-rejected | 3 | 8 | 0.96 | 2.85 | 2.85 | 4.01 | 8 | 8 |
| comments | sqlite | medium | 1 | off | sync.changes | ok | 1 | 2 | 1.53 | 2.85 | 2.85 | 1 | 0 | 0 |
| session | mysql | medium | 50 | on | project.list | auth-rejected | 3 | 17 | 0.64 | 2.84 | 3.07 | 8.54 | 17 | 17 |
| projects | mysql | small | 50 | off | search | auth-rejected | 3 | 11 | 0.57 | 2.83 | 2.83 | 5.51 | 11 | 11 |
| search | mysql | medium | 50 | on | document.detail | auth-rejected | 3 | 26 | 0.63 | 2.82 | 3.02 | 13.05 | 26 | 26 |
| mixed | mysql | medium | 10 | on | sync.changes | auth-rejected | 3 | 2 | 1.01 | 2.81 | 2.81 | 1 | 2 | 2 |
| comments | mysql | medium | 50 | off | search | auth-rejected | 3 | 10 | 0.63 | 2.81 | 2.81 | 5.02 | 10 | 10 |
| documents-api | mysql | small | 10 | off | document.create | auth-rejected | 3 | 4 | 0.86 | 2.8 | 2.8 | 2 | 4 | 4 |
| session | mysql | medium | 10 | off | issue.list | ok | 3 | 6 | 1.53 | 2.8 | 2.8 | 3.01 | 6 | 0 |
| realtime | mysql | medium | 50 | off | notifications | auth-rejected | 3 | 30 | 0.62 | 2.8 | 3.32 | 15.05 | 30 | 30 |
| inbox | mysql | medium | 50 | on | issue.list | auth-rejected | 3 | 27 | 0.68 | 2.8 | 3.14 | 13.55 | 27 | 27 |
| documents-api | mysql | small | 10 | on | document.detail | auth-rejected | 3 | 18 | 0.8 | 2.79 | 2.79 | 9.02 | 18 | 18 |
| comments | mysql | medium | 50 | off | issue.comment | auth-rejected | 3 | 85 | 0.7 | 2.79 | 3.17 | 42.61 | 85 | 85 |
| projects | mysql | medium | 50 | off | issue.detail | auth-rejected | 3 | 4 | 0.74 | 2.79 | 2.79 | 2.01 | 4 | 4 |
| documents-api | mysql | medium | 10 | on | document.detail | auth-rejected | 3 | 21 | 0.83 | 2.78 | 3.18 | 10.52 | 21 | 21 |
| search | mysql | medium | 10 | on | document.detail | auth-rejected | 3 | 10 | 1.13 | 2.78 | 2.78 | 5.01 | 10 | 10 |
| issues | mysql | medium | 50 | on | issue.create | auth-rejected | 3 | 5 | 0.67 | 2.78 | 2.78 | 2.51 | 5 | 5 |
| documents-api | mysql | small | 1 | off | document.detail | auth-rejected | 3 | 2 | 1.17 | 2.77 | 2.77 | 1 | 2 | 2 |
| mixed | mysql | medium | 50 | off | issue.list | auth-rejected | 3 | 57 | 0.7 | 2.77 | 3.22 | 28.6 | 57 | 57 |
| session | mysql | medium | 50 | off | sync.changes | auth-rejected | 3 | 34 | 0.67 | 2.77 | 2.99 | 17.05 | 34 | 34 |
| integrations | mysql | medium | 50 | off | notifications | auth-rejected | 3 | 37 | 0.81 | 2.77 | 3.02 | 18.56 | 37 | 37 |
| documents-api | mysql | medium | 50 | on | issue.detail | auth-rejected | 3 | 17 | 0.78 | 2.77 | 3.07 | 8.53 | 17 | 17 |
| integrations | mysql | medium | 50 | on | search | auth-rejected | 3 | 16 | 0.83 | 2.77 | 2.77 | 8.03 | 16 | 16 |
| projects | sqlite | small | 1 | on | notifications | ok | 1 | 1 | 2.77 | 2.77 | 2.77 | 0.5 | 0 | 0 |
| session | sqlite | small | 10 | off | sync.changes | ok | 3 | 12 | 0.89 | 2.77 | 2.77 | 6.01 | 0 | 0 |
| api-sdk-mcp | mysql | medium | 10 | on | issue.list | auth-rejected | 3 | 8 | 1.03 | 2.76 | 2.76 | 4.01 | 8 | 8 |
| issues | mysql | medium | 50 | off | issue.create | auth-rejected | 3 | 7 | 0.69 | 2.76 | 2.76 | 3.51 | 7 | 7 |
| integrations | mysql | medium | 50 | off | project.list | auth-rejected | 3 | 34 | 0.62 | 2.76 | 3.07 | 17.07 | 34 | 34 |
| documents-api | mysql | medium | 50 | on | document.detail | auth-rejected | 3 | 103 | 0.65 | 2.76 | 3.22 | 51.87 | 103 | 103 |
| session | mysql | medium | 10 | on | sync.changes | auth-rejected | 3 | 6 | 1.33 | 2.75 | 2.75 | 3.01 | 6 | 6 |
| api-sdk-mcp | sqlite | medium | 10 | on | notifications | ok | 3 | 4 | 1.08 | 2.75 | 2.75 | 2 | 0 | 0 |
| comments | mysql | medium | 50 | on | issue.comment | auth-rejected | 3 | 86 | 0.71 | 2.74 | 3.62 | 43.21 | 86 | 86 |
| documents-api | mysql | small | 10 | on | search | auth-rejected | 3 | 6 | 0.64 | 2.73 | 2.73 | 3.01 | 6 | 6 |
| projects | mysql | medium | 50 | on | notifications | auth-rejected | 3 | 25 | 0.65 | 2.73 | 3.36 | 12.54 | 25 | 25 |
| session | mysql | small | 50 | on | page.bootstrap | auth-rejected | 3 | 82 | 1.23 | 2.72 | 4.65 | 41.14 | 82 | 82 |
| realtime | mysql | medium | 50 | off | issue.comment | auth-rejected | 3 | 36 | 0.71 | 2.72 | 3.36 | 18.05 | 36 | 36 |
| documents-api | mysql | medium | 50 | on | sync.changes | auth-rejected | 3 | 24 | 0.72 | 2.72 | 2.91 | 12.04 | 24 | 24 |
| issues | mysql | medium | 50 | on | issue.update | auth-rejected | 3 | 33 | 0.71 | 2.71 | 3.13 | 16.56 | 33 | 33 |
| mixed | sqlite | small | 10 | off | notifications | ok | 3 | 4 | 1.62 | 2.71 | 2.71 | 2 | 0 | 0 |
| issues | sqlite | medium | 1 | on | issue.list | ok | 2 | 2 | 2.69 | 2.71 | 2.71 | 1 | 0 | 0 |
| api-sdk-mcp | mysql | medium | 50 | on | issue.list | auth-rejected | 3 | 44 | 0.6 | 2.7 | 2.99 | 22.08 | 44 | 44 |
| api-sdk-mcp | mysql | medium | 10 | on | search | auth-rejected | 3 | 8 | 0.79 | 2.68 | 2.68 | 4.01 | 8 | 8 |
| api-sdk-mcp | mysql | medium | 50 | off | sync.changes | auth-rejected | 3 | 14 | 0.64 | 2.68 | 2.68 | 7.02 | 14 | 14 |
| api-sdk-mcp | mysql | medium | 50 | off | project.list | auth-rejected | 3 | 38 | 0.67 | 2.67 | 3.14 | 19.07 | 38 | 38 |
| issues | mysql | medium | 50 | on | issue.detail | auth-rejected | 3 | 72 | 0.67 | 2.67 | 3.51 | 36.16 | 72 | 72 |
| comments | mysql | medium | 50 | on | issue.update | auth-rejected | 3 | 32 | 0.69 | 2.67 | 3.16 | 16.05 | 32 | 32 |
| projects | mysql | medium | 50 | on | search | auth-rejected | 3 | 17 | 0.58 | 2.67 | 2.67 | 8.53 | 17 | 17 |
| documents-api | mysql | medium | 50 | off | search | auth-rejected | 3 | 31 | 0.67 | 2.66 | 3.03 | 15.54 | 31 | 31 |
| documents-api | mysql | medium | 50 | off | sync.changes | auth-rejected | 3 | 23 | 0.69 | 2.65 | 2.7 | 11.54 | 23 | 23 |
| search | mysql | medium | 50 | off | notifications | auth-rejected | 3 | 14 | 0.66 | 2.65 | 2.65 | 7.02 | 14 | 14 |
| realtime | mysql | medium | 50 | on | sync.changes | auth-rejected | 3 | 26 | 0.66 | 2.65 | 2.89 | 13.05 | 26 | 26 |
| mixed | mysql | medium | 50 | off | issue.groups | auth-rejected | 3 | 6 | 0.71 | 2.64 | 2.64 | 3.01 | 6 | 6 |
| issues | mysql | medium | 50 | on | issue.list | auth-rejected | 3 | 64 | 0.65 | 2.64 | 3.32 | 32.11 | 64 | 64 |
| issues | mysql | medium | 50 | on | sync.changes | auth-rejected | 3 | 15 | 0.77 | 2.64 | 2.64 | 7.53 | 15 | 15 |
| projects | mysql | medium | 50 | on | project.update | auth-rejected | 3 | 18 | 0.68 | 2.62 | 2.62 | 9.03 | 18 | 18 |
| mixed | mysql | medium | 200 | on | apikey.issue.list | auth-rejected | 3 | 46 | 1.17 | 2.62 | 4.81 | 23.15 | 46 | 0 |
| issues | mysql | medium | 50 | off | issue.detail | auth-rejected | 3 | 67 | 0.6 | 2.61 | 3.45 | 33.6 | 67 | 67 |
| realtime | mysql | medium | 50 | off | sync.changes | auth-rejected | 3 | 27 | 0.63 | 2.6 | 2.8 | 13.53 | 27 | 27 |
| api-sdk-mcp | mysql | medium | 50 | off | issue.detail | auth-rejected | 3 | 26 | 0.6 | 2.6 | 3 | 13.05 | 26 | 26 |
| mixed | mysql | medium | 50 | on | issue.list | auth-rejected | 3 | 54 | 0.69 | 2.6 | 3.2 | 27.1 | 54 | 54 |
| search | mysql | medium | 50 | on | sync.changes | auth-rejected | 3 | 11 | 0.53 | 2.6 | 2.6 | 5.52 | 11 | 11 |
| mixed | mysql | medium | 50 | off | issue.comment | auth-rejected | 3 | 8 | 0.72 | 2.59 | 2.59 | 4.01 | 8 | 8 |
| realtime | sqlite | small | 1 | off | issue.detail | ok | 1 | 1 | 2.59 | 2.59 | 2.59 | 0.5 | 0 | 0 |
| comments | mysql | small | 50 | on | search | auth-rejected | 3 | 11 | 0.5 | 2.58 | 2.58 | 5.51 | 11 | 11 |
| projects | mysql | medium | 50 | on | issue.list | auth-rejected | 3 | 46 | 0.69 | 2.58 | 3.21 | 23.07 | 46 | 46 |
| mixed | mysql | medium | 10 | on | team.settings | auth-rejected | 1 | 1 | 2.57 | 2.57 | 2.57 | 0.5 | 1 | 1 |
| projects | mysql | medium | 50 | off | project.update | auth-rejected | 3 | 19 | 0.7 | 2.57 | 2.71 | 9.54 | 19 | 19 |
| issues | mysql | small | 50 | on | page.bootstrap | auth-rejected | 3 | 11 | 1.68 | 2.56 | 2.56 | 5.51 | 11 | 11 |
| session | mysql | medium | 50 | on | search | auth-rejected | 3 | 6 | 0.69 | 2.56 | 2.56 | 3.01 | 6 | 6 |
| inbox | mysql | medium | 50 | on | notifications | auth-rejected | 3 | 135 | 0.65 | 2.56 | 3.11 | 67.76 | 135 | 135 |
| realtime | mysql | medium | 50 | on | issue.detail | auth-rejected | 3 | 60 | 0.65 | 2.56 | 3.47 | 30.11 | 60 | 60 |
| api-sdk-mcp | mysql | medium | 50 | on | issue.detail | auth-rejected | 3 | 26 | 0.63 | 2.56 | 3.32 | 13.05 | 26 | 26 |
| comments | sqlite | small | 1 | off | notifications | ok | 1 | 1 | 2.56 | 2.56 | 2.56 | 0.5 | 0 | 0 |
| documents-api | mysql | small | 10 | on | document.update | auth-rejected | 3 | 15 | 0.78 | 2.55 | 2.55 | 7.52 | 15 | 15 |
| mixed | mysql | medium | 200 | on | page.bootstrap | auth-rejected | 3 | 10 | 1.45 | 2.55 | 2.55 | 5.03 | 10 | 10 |
| documents-api | mysql | small | 10 | off | search | auth-rejected | 3 | 8 | 0.66 | 2.54 | 2.54 | 4.01 | 8 | 8 |
| search | mysql | medium | 50 | off | document.detail | auth-rejected | 3 | 26 | 0.65 | 2.54 | 2.91 | 13.03 | 26 | 26 |
| projects | mysql | medium | 50 | on | project.detail | auth-rejected | 3 | 68 | 0.64 | 2.54 | 2.96 | 34.11 | 68 | 68 |
| issues | sqlite | small | 10 | off | sync.changes | ok | 3 | 2 | 2.51 | 2.54 | 2.54 | 1 | 0 | 0 |
| mixed | mysql | small | 10 | off | loop.list | ok | 1 | 1 | 2.53 | 2.53 | 2.53 | 0.5 | 0 | 0 |
| mixed | mysql | small | 200 | on | apikey.issue.list | auth-rejected | 3 | 36 | 1.3 | 2.52 | 3.65 | 18.09 | 36 | 1 |
| projects | sqlite | medium | 1 | on | issue.list | ok | 1 | 2 | 2.4 | 2.52 | 2.52 | 1 | 0 | 0 |
| comments | mysql | medium | 10 | on | issue.comment | auth-rejected | 3 | 16 | 0.97 | 2.51 | 2.51 | 8.01 | 16 | 16 |
| mixed | mysql | medium | 50 | on | sync.changes | auth-rejected | 3 | 15 | 0.64 | 2.51 | 2.51 | 7.53 | 15 | 15 |
| comments | mysql | medium | 50 | on | issue.detail | auth-rejected | 3 | 91 | 0.68 | 2.51 | 3.49 | 45.63 | 91 | 91 |
| realtime | mysql | medium | 50 | on | issue.comment | auth-rejected | 3 | 42 | 0.68 | 2.51 | 3.44 | 21.07 | 42 | 42 |
| session | mysql | medium | 50 | off | notifications | auth-rejected | 3 | 35 | 0.69 | 2.5 | 2.77 | 17.55 | 35 | 35 |
| comments | mysql | medium | 50 | on | notifications | auth-rejected | 3 | 35 | 0.67 | 2.5 | 2.97 | 17.58 | 35 | 35 |
| integrations | mysql | small | 50 | on | project.list | auth-rejected | 3 | 33 | 0.63 | 2.49 | 2.86 | 16.53 | 33 | 33 |
| realtime | mysql | medium | 50 | on | issue.update | auth-rejected | 3 | 55 | 0.63 | 2.49 | 2.84 | 27.6 | 55 | 55 |
| mixed | mysql | medium | 200 | off | page.bootstrap | auth-rejected | 3 | 8 | 1.47 | 2.49 | 2.49 | 4.02 | 8 | 8 |
| realtime | mysql | medium | 10 | on | notifications | auth-rejected | 3 | 6 | 0.68 | 2.48 | 2.48 | 3.01 | 6 | 6 |
| issues | mysql | medium | 50 | off | issue.list | auth-rejected | 3 | 64 | 0.59 | 2.48 | 3.51 | 32.09 | 64 | 64 |
| search | mysql | medium | 50 | off | search | auth-rejected | 3 | 185 | 0.64 | 2.48 | 3.18 | 92.74 | 185 | 185 |
| session | sqlite | medium | 1 | off | notifications | ok | 1 | 2 | 1.02 | 2.47 | 2.47 | 1 | 0 | 0 |
| documents-api | sqlite | medium | 1 | on | issue.list | ok | 1 | 2 | 2.45 | 2.47 | 2.47 | 1 | 0 | 0 |
| mixed | mysql | small | 10 | on | account.settings | ok | 1 | 1 | 2.46 | 2.46 | 2.46 | 0.5 | 0 | 0 |
| issues | mysql | medium | 10 | on | page.bootstrap | auth-rejected | 3 | 2 | 1.71 | 2.46 | 2.46 | 1 | 2 | 2 |
| api-sdk-mcp | mysql | medium | 50 | off | notifications | auth-rejected | 3 | 25 | 0.64 | 2.46 | 2.99 | 12.55 | 25 | 25 |
| inbox | mysql | medium | 10 | on | issue.list | auth-rejected | 3 | 7 | 1.01 | 2.45 | 2.45 | 3.51 | 7 | 7 |
| mixed | mysql | medium | 50 | on | document.detail | auth-rejected | 3 | 8 | 0.59 | 2.45 | 2.45 | 4.01 | 8 | 8 |
| mixed | mysql | medium | 50 | off | issue.detail | auth-rejected | 3 | 72 | 0.72 | 2.44 | 3.22 | 36.1 | 72 | 72 |
| inbox | mysql | medium | 50 | off | notifications | auth-rejected | 3 | 142 | 0.65 | 2.44 | 2.97 | 71.23 | 142 | 142 |
| realtime | mysql | medium | 50 | off | document.update | auth-rejected | 3 | 32 | 0.77 | 2.44 | 3.29 | 16.05 | 32 | 32 |
| issues | mysql | medium | 50 | on | issue.groups | auth-rejected | 3 | 21 | 0.66 | 2.44 | 3.03 | 10.54 | 21 | 21 |
| api-sdk-mcp | mysql | medium | 10 | on | document.detail | auth-rejected | 3 | 6 | 0.87 | 2.43 | 2.43 | 3 | 6 | 6 |
| documents-api | mysql | medium | 50 | on | document.update | auth-rejected | 3 | 47 | 0.72 | 2.43 | 2.98 | 23.67 | 47 | 47 |
| integrations | mysql | medium | 200 | on | notifications | auth-rejected | 3 | 132 | 0.49 | 2.43 | 2.82 | 66.51 | 132 | 132 |
| api-sdk-mcp | sqlite | medium | 10 | on | sync.changes | ok | 2 | 3 | 1.07 | 2.43 | 2.43 | 1.5 | 0 | 0 |
| documents-api | mysql | small | 10 | on | sync.changes | auth-rejected | 3 | 4 | 0.6 | 2.42 | 2.42 | 2 | 4 | 4 |
| session | mysql | medium | 50 | off | project.list | auth-rejected | 3 | 23 | 0.77 | 2.42 | 2.56 | 11.53 | 23 | 23 |
| realtime | mysql | medium | 50 | off | issue.detail | auth-rejected | 3 | 56 | 0.68 | 2.41 | 3.55 | 28.08 | 56 | 56 |
| issues | mysql | medium | 50 | off | issue.history | auth-rejected | 3 | 18 | 0.68 | 2.4 | 2.4 | 9.03 | 18 | 18 |
| comments | mysql | medium | 50 | on | sync.changes | auth-rejected | 3 | 19 | 0.59 | 2.4 | 2.8 | 9.55 | 19 | 19 |
| api-sdk-mcp | mysql | medium | 50 | on | document.detail | auth-rejected | 3 | 26 | 0.59 | 2.4 | 3.18 | 13.05 | 26 | 26 |
| integrations | mysql | medium | 200 | on | project.list | auth-rejected | 3 | 140 | 0.53 | 2.4 | 2.78 | 70.47 | 140 | 140 |
| projects | mysql | medium | 50 | off | issue.groups | auth-rejected | 3 | 40 | 0.62 | 2.39 | 3.41 | 20.08 | 40 | 40 |
| api-sdk-mcp | mysql | medium | 50 | off | issue.list | auth-rejected | 3 | 55 | 0.63 | 2.39 | 2.86 | 27.59 | 55 | 55 |
| comments | mysql | medium | 50 | on | search | auth-rejected | 3 | 15 | 0.6 | 2.39 | 2.39 | 7.52 | 15 | 15 |
| comments | mysql | medium | 50 | off | sync.changes | auth-rejected | 3 | 20 | 0.63 | 2.38 | 2.84 | 10.04 | 20 | 20 |
| mixed | mysql | medium | 50 | on | search | auth-rejected | 3 | 17 | 0.59 | 2.38 | 2.38 | 8.53 | 17 | 17 |
| issues | mysql | medium | 200 | off | page.bootstrap | auth-rejected | 3 | 40 | 1.36 | 2.38 | 3.07 | 20.14 | 40 | 40 |
| comments | mysql | medium | 50 | off | issue.detail | auth-rejected | 3 | 87 | 0.68 | 2.37 | 3.35 | 43.61 | 87 | 87 |
| mixed | mysql | medium | 50 | off | page.bootstrap | auth-rejected | 3 | 1 | 2.36 | 2.36 | 2.36 | 0.5 | 1 | 1 |
| documents-api | mysql | medium | 50 | off | document.detail | auth-rejected | 3 | 111 | 0.64 | 2.36 | 3.29 | 55.64 | 111 | 111 |
| documents-api | mysql | small | 10 | on | document.create | auth-rejected | 3 | 4 | 0.69 | 2.35 | 2.35 | 2 | 4 | 4 |
| issues | sqlite | small | 10 | off | issue.history | ok | 2 | 3 | 0.8 | 2.35 | 2.35 | 1.5 | 0 | 0 |
| integrations | mysql | small | 50 | on | search | auth-rejected | 3 | 20 | 0.58 | 2.34 | 2.49 | 10.02 | 20 | 20 |
| session | mysql | medium | 10 | on | notifications | auth-rejected | 3 | 6 | 0.83 | 2.34 | 2.34 | 3.01 | 6 | 6 |
| integrations | mysql | medium | 10 | on | notifications | auth-rejected | 3 | 7 | 0.9 | 2.34 | 2.34 | 3.51 | 7 | 7 |
| inbox | mysql | medium | 50 | off | issue.detail | auth-rejected | 3 | 29 | 0.76 | 2.34 | 2.87 | 14.54 | 29 | 29 |
| integrations | mysql | small | 50 | on | issue.list | auth-rejected | 3 | 36 | 0.61 | 2.33 | 2.61 | 18.04 | 36 | 36 |
| projects | mysql | medium | 50 | off | issue.list | auth-rejected | 3 | 40 | 0.68 | 2.33 | 3.26 | 20.08 | 40 | 40 |
| mixed | mysql | medium | 200 | off | loop.list | auth-rejected | 3 | 10 | 0.44 | 2.33 | 2.33 | 5.04 | 10 | 10 |
| inbox | mysql | medium | 10 | off | issue.detail | ok | 3 | 6 | 1.45 | 2.32 | 2.32 | 3 | 6 | 0 |
| api-sdk-mcp | mysql | medium | 10 | on | issue.detail | auth-rejected | 3 | 6 | 0.91 | 2.32 | 2.32 | 3 | 6 | 6 |
| api-sdk-mcp | mysql | medium | 50 | on | project.list | auth-rejected | 3 | 30 | 0.63 | 2.32 | 2.95 | 15.05 | 30 | 30 |
| issues | mysql | medium | 200 | on | page.bootstrap | auth-rejected | 3 | 45 | 1.46 | 2.32 | 2.67 | 22.65 | 45 | 45 |
| projects | sqlite | medium | 10 | on | notifications | ok | 3 | 6 | 0.77 | 2.32 | 2.32 | 3 | 0 | 0 |
| comments | mysql | small | 50 | off | sync.changes | auth-rejected | 1 | 23 | 0.53 | 2.31 | 2.43 | 11.53 | 23 | 23 |
| issues | mysql | medium | 50 | on | issue.history | auth-rejected | 3 | 15 | 0.67 | 2.31 | 2.31 | 7.53 | 15 | 15 |
| integrations | mysql | medium | 200 | off | issue.list | auth-rejected | 3 | 148 | 0.49 | 2.31 | 2.7 | 74.55 | 148 | 148 |
| documents-api | mysql | small | 10 | off | document.update | auth-rejected | 3 | 9 | 0.87 | 2.29 | 2.29 | 4.51 | 9 | 9 |
| realtime | mysql | medium | 50 | off | issue.update | auth-rejected | 3 | 62 | 0.73 | 2.29 | 3.07 | 31.11 | 62 | 62 |
| session | mysql | medium | 200 | off | page.bootstrap | auth-rejected | 3 | 344 | 1.15 | 2.29 | 4.38 | 173.72 | 344 | 344 |
| integrations | mysql | medium | 200 | on | issue.detail | auth-rejected | 3 | 14 | 0.59 | 2.29 | 2.29 | 7.05 | 14 | 14 |
| search | sqlite | medium | 1 | on | issue.list | ok | 2 | 1 | 2.29 | 2.29 | 2.29 | 0.5 | 0 | 0 |
| integrations | mysql | small | 50 | on | notifications | auth-rejected | 3 | 28 | 0.54 | 2.27 | 2.58 | 14.03 | 28 | 28 |
| issues | mysql | medium | 50 | on | search | auth-rejected | 3 | 15 | 0.61 | 2.26 | 2.99 | 7.53 | 15 | 15 |
| integrations | mysql | medium | 200 | on | search | auth-rejected | 3 | 76 | 0.51 | 2.25 | 3.13 | 38.29 | 76 | 76 |
| projects | sqlite | medium | 1 | off | issue.list | ok | 1 | 1 | 2.25 | 2.25 | 2.25 | 0.5 | 0 | 0 |
| integrations | sqlite | medium | 1 | off | issue.list | ok | 2 | 1 | 2.25 | 2.25 | 2.25 | 0.5 | 0 | 0 |
| comments | mysql | medium | 50 | off | issue.update | auth-rejected | 3 | 33 | 0.72 | 2.24 | 2.97 | 16.54 | 33 | 33 |
| realtime | mysql | medium | 50 | off | project.update | auth-rejected | 3 | 18 | 0.6 | 2.24 | 2.76 | 9.03 | 18 | 18 |
| comments | mysql | small | 50 | off | issue.comment | auth-rejected | 1 | 88 | 0.59 | 2.23 | 2.85 | 44.12 | 88 | 88 |
| mixed | mysql | small | 200 | off | issue.create | auth-rejected | 3 | 13 | 0.46 | 2.23 | 2.23 | 6.53 | 13 | 13 |
| realtime | mysql | medium | 10 | on | sync.changes | auth-rejected | 3 | 4 | 0.98 | 2.23 | 2.23 | 2 | 4 | 4 |
| mixed | mysql | medium | 10 | on | issue.comment | auth-rejected | 3 | 1 | 1.08 | 2.22 | 2.22 | 0.5 | 1 | 1 |
| integrations | mysql | medium | 200 | on | issue.list | auth-rejected | 3 | 137 | 0.48 | 2.21 | 2.68 | 69.03 | 137 | 137 |
| inbox | sqlite | medium | 1 | off | issue.list | ok | 2 | 1 | 2.21 | 2.21 | 2.21 | 0.5 | 0 | 0 |
| api-sdk-mcp | sqlite | medium | 1 | off | sync.changes | ok | 1 | 1 | 2.21 | 2.21 | 2.21 | 0.5 | 0 | 0 |
| issues | mysql | medium | 10 | off | issue.detail | ok | 3 | 12 | 1.22 | 2.2 | 2.2 | 6.01 | 12 | 0 |
| projects | mysql | medium | 50 | off | project.detail | auth-rejected | 3 | 65 | 0.61 | 2.2 | 2.87 | 32.62 | 65 | 65 |
| session | mysql | medium | 50 | on | notifications | auth-rejected | 3 | 34 | 0.65 | 2.2 | 2.75 | 17.04 | 34 | 34 |
| inbox | mysql | small | 50 | off | issue.list | auth-rejected | 3 | 26 | 0.56 | 2.19 | 2.64 | 13.03 | 26 | 26 |
| mixed | mysql | medium | 50 | off | notifications | auth-rejected | 3 | 14 | 0.61 | 2.19 | 2.19 | 7.02 | 14 | 14 |
| session | mysql | medium | 50 | on | document.detail | auth-rejected | 3 | 19 | 0.67 | 2.19 | 2.34 | 9.52 | 19 | 19 |
| mixed | mysql | medium | 200 | on | team.settings | auth-rejected | 3 | 17 | 0.47 | 2.19 | 4.3 | 8.57 | 17 | 17 |
| documents-api | mysql | medium | 10 | on | issue.list | auth-rejected | 3 | 5 | 0.98 | 2.18 | 2.18 | 2.51 | 5 | 5 |
| session | mysql | medium | 50 | off | document.detail | auth-rejected | 3 | 19 | 0.7 | 2.18 | 2.27 | 9.53 | 19 | 19 |
| integrations | mysql | medium | 200 | off | search | auth-rejected | 3 | 71 | 0.49 | 2.18 | 2.61 | 35.77 | 71 | 71 |
| integrations | sqlite | small | 1 | off | notifications | ok | 2 | 1 | 2.18 | 2.18 | 2.18 | 0.5 | 0 | 0 |
| api-sdk-mcp | mysql | medium | 50 | off | search | auth-rejected | 3 | 29 | 0.69 | 2.17 | 2.42 | 14.55 | 29 | 29 |
| issues | mysql | medium | 50 | on | issue.comment | auth-rejected | 3 | 9 | 0.72 | 2.17 | 2.17 | 4.52 | 9 | 9 |
| integrations | mysql | small | 50 | off | project.list | auth-rejected | 3 | 35 | 0.56 | 2.16 | 2.27 | 17.54 | 35 | 35 |
| issues | mysql | small | 50 | on | issue.create | auth-rejected | 3 | 9 | 0.57 | 2.16 | 2.16 | 4.51 | 9 | 9 |
| projects | mysql | medium | 10 | off | issue.list | ok | 3 | 11 | 1.46 | 2.16 | 2.16 | 5.51 | 11 | 0 |
| documents-api | mysql | medium | 50 | off | issue.list | auth-rejected | 3 | 26 | 0.6 | 2.16 | 2.23 | 13.03 | 26 | 26 |
| issues | mysql | medium | 200 | off | issue.create | auth-rejected | 3 | 35 | 0.51 | 2.15 | 4.74 | 17.62 | 35 | 35 |
| documents-api | mysql | small | 10 | off | document.detail | auth-rejected | 3 | 18 | 0.65 | 2.13 | 2.39 | 9.01 | 18 | 18 |
| documents-api | mysql | small | 10 | off | issue.list | auth-rejected | 3 | 7 | 0.84 | 2.13 | 2.13 | 3.5 | 7 | 7 |
| mixed | mysql | medium | 50 | off | account.settings | auth-rejected | 3 | 3 | 0.72 | 2.13 | 2.13 | 1.5 | 3 | 3 |
| projects | mysql | medium | 50 | off | notifications | auth-rejected | 3 | 26 | 0.67 | 2.13 | 2.17 | 13.05 | 26 | 26 |
| inbox | mysql | medium | 50 | on | issue.detail | auth-rejected | 3 | 26 | 0.78 | 2.13 | 3.05 | 13.05 | 26 | 26 |
| search | mysql | medium | 50 | on | search | auth-rejected | 3 | 197 | 0.61 | 2.11 | 2.96 | 98.85 | 197 | 197 |
| documents-api | mysql | medium | 10 | on | document.create | auth-rejected | 3 | 2 | 1.08 | 2.1 | 2.1 | 1 | 2 | 2 |
| inbox | mysql | small | 50 | off | issue.detail | auth-rejected | 3 | 34 | 0.54 | 2.08 | 2.11 | 17.04 | 34 | 34 |
| session | mysql | small | 50 | on | sync.changes | auth-rejected | 3 | 39 | 0.56 | 2.08 | 2.21 | 19.55 | 39 | 39 |
| api-sdk-mcp | mysql | small | 50 | on | project.list | auth-rejected | 3 | 34 | 0.5 | 2.08 | 2.24 | 17.04 | 34 | 34 |
| issues | mysql | small | 200 | on | page.bootstrap | auth-rejected | 3 | 42 | 1.08 | 2.08 | 3.05 | 21.1 | 42 | 42 |
| projects | mysql | medium | 10 | on | issue.groups | auth-rejected | 3 | 7 | 1.1 | 2.08 | 2.08 | 3.51 | 7 | 7 |
| integrations | mysql | small | 50 | off | issue.list | auth-rejected | 3 | 32 | 0.55 | 2.07 | 2.58 | 16.03 | 32 | 32 |
| mixed | mysql | medium | 50 | off | project.detail | auth-rejected | 3 | 6 | 0.66 | 2.07 | 2.07 | 3.01 | 6 | 6 |
| session | mysql | medium | 50 | off | issue.list | auth-rejected | 3 | 45 | 0.63 | 2.07 | 2.86 | 22.57 | 45 | 45 |
| issues | mysql | medium | 50 | off | sync.changes | auth-rejected | 3 | 16 | 0.57 | 2.07 | 2.19 | 8.02 | 16 | 16 |
| inbox | mysql | medium | 50 | off | issue.list | auth-rejected | 3 | 26 | 0.6 | 2.07 | 2.62 | 13.04 | 26 | 26 |
| integrations | mysql | medium | 200 | off | notifications | auth-rejected | 3 | 141 | 0.48 | 2.07 | 2.58 | 70.97 | 141 | 141 |
| comments | mysql | small | 50 | off | issue.detail | auth-rejected | 1 | 87 | 0.52 | 2.06 | 3.27 | 43.62 | 87 | 87 |
| realtime | mysql | small | 50 | off | issue.update | auth-rejected | 3 | 64 | 0.55 | 2.06 | 2.26 | 32.09 | 64 | 64 |
| session | mysql | medium | 10 | off | notifications | ok | 3 | 4 | 1.52 | 2.06 | 2.06 | 2.01 | 4 | 0 |
| issues | mysql | medium | 50 | off | issue.delete.create | auth-rejected | 3 | 3 | 0.76 | 2.06 | 2.06 | 1.5 | 3 | 3 |
| documents-api | mysql | medium | 50 | on | document.create | auth-rejected | 3 | 17 | 0.67 | 2.06 | 2.06 | 8.56 | 17 | 17 |
| session | mysql | medium | 50 | on | issue.list | auth-rejected | 3 | 38 | 0.65 | 2.05 | 2.49 | 19.07 | 38 | 38 |
| documents-api | mysql | small | 50 | on | document.detail | auth-rejected | 3 | 109 | 0.52 | 2.04 | 2.17 | 54.65 | 109 | 109 |
| documents-api | mysql | medium | 50 | on | issue.list | auth-rejected | 3 | 32 | 0.62 | 2.04 | 2.58 | 16.05 | 32 | 32 |
| projects | mysql | medium | 50 | on | issue.groups | auth-rejected | 3 | 36 | 0.62 | 2.03 | 2.5 | 18.06 | 36 | 36 |
| session | mysql | small | 50 | on | project.list | auth-rejected | 3 | 23 | 0.54 | 2.01 | 2.56 | 11.53 | 23 | 23 |
| mixed | mysql | small | 200 | off | page.bootstrap | auth-rejected | 3 | 6 | 1.4 | 1.99 | 1.99 | 3.02 | 6 | 6 |
| projects | mysql | medium | 50 | off | project.list | auth-rejected | 3 | 73 | 0.62 | 1.99 | 3.16 | 36.64 | 73 | 73 |
| mixed | mysql | medium | 200 | off | account.settings | auth-rejected | 3 | 11 | 0.47 | 1.99 | 1.99 | 5.54 | 11 | 11 |
| issues | mysql | small | 50 | on | issue.delete.create | auth-rejected | 3 | 5 | 0.57 | 1.98 | 1.98 | 2.51 | 5 | 5 |
| documents-api | mysql | small | 50 | on | document.create | auth-rejected | 3 | 18 | 0.52 | 1.98 | 1.98 | 9.02 | 18 | 18 |
| search | mysql | medium | 50 | off | sync.changes | auth-rejected | 3 | 13 | 0.64 | 1.97 | 1.97 | 6.52 | 13 | 13 |
| issues | mysql | small | 50 | on | issue.update | auth-rejected | 3 | 31 | 0.57 | 1.96 | 2.09 | 15.54 | 31 | 31 |
| session | mysql | medium | 200 | on | page.bootstrap | auth-rejected | 3 | 341 | 1.09 | 1.96 | 2.82 | 172.27 | 341 | 341 |
| mixed | sqlite | small | 10 | on | notifications | ok | 3 | 1 | 1.1 | 1.96 | 1.96 | 0.5 | 0 | 0 |
| projects | mysql | small | 50 | off | issue.groups | auth-rejected | 3 | 40 | 0.53 | 1.95 | 2.08 | 20.06 | 40 | 40 |
| session | mysql | small | 200 | off | page.bootstrap | auth-rejected | 3 | 332 | 1.03 | 1.95 | 3.27 | 167.04 | 332 | 332 |
| inbox | mysql | medium | 50 | on | search | auth-rejected | 3 | 13 | 0.68 | 1.95 | 1.95 | 6.52 | 13 | 13 |
| mixed | mysql | medium | 50 | on | page.bootstrap | auth-rejected | 3 | 1 | 1.82 | 1.94 | 1.94 | 0.5 | 1 | 1 |
| integrations | mysql | medium | 200 | off | project.list | auth-rejected | 3 | 148 | 0.47 | 1.94 | 2.7 | 74.55 | 148 | 148 |
| api-sdk-mcp | sqlite | small | 10 | on | issue.detail | ok | 3 | 5 | 1.03 | 1.94 | 1.94 | 2.5 | 0 | 0 |
| inbox | mysql | small | 50 | off | search | auth-rejected | 3 | 18 | 0.52 | 1.93 | 1.95 | 9.02 | 18 | 18 |
| mixed | mysql | small | 50 | on | sync.changes | auth-rejected | 3 | 16 | 0.58 | 1.93 | 1.93 | 8.02 | 16 | 16 |
| issues | mysql | small | 50 | on | issue.history | auth-rejected | 3 | 19 | 0.56 | 1.93 | 2.07 | 9.52 | 19 | 19 |
| mixed | mysql | medium | 10 | on | issue.update | auth-rejected | 3 | 4 | 1.12 | 1.93 | 1.93 | 2 | 4 | 4 |
| issues | sqlite | medium | 10 | on | issue.history | ok | 3 | 2 | 1.81 | 1.93 | 1.93 | 1 | 1 | 0 |
| integrations | mysql | small | 50 | off | notifications | auth-rejected | 3 | 36 | 0.54 | 1.92 | 2.22 | 18.05 | 36 | 36 |
| mixed | mysql | small | 50 | on | search | auth-rejected | 3 | 16 | 0.53 | 1.92 | 1.92 | 7.99 | 16 | 16 |
| issues | mysql | small | 50 | on | issue.comment | auth-rejected | 3 | 14 | 0.58 | 1.92 | 1.92 | 7.03 | 14 | 14 |
| issues | mysql | small | 50 | on | search | auth-rejected | 3 | 21 | 0.58 | 1.92 | 2.24 | 10.52 | 21 | 21 |
| api-sdk-mcp | mysql | medium | 50 | off | document.detail | auth-rejected | 3 | 27 | 0.58 | 1.92 | 2.07 | 13.54 | 27 | 27 |
| documents-api | mysql | small | 1 | on | document.detail | auth-rejected | 2 | 2 | 0.64 | 1.91 | 1.91 | 1 | 2 | 2 |
| issues | mysql | medium | 10 | off | issue.list | ok | 3 | 13 | 1.28 | 1.91 | 1.91 | 6.53 | 13 | 0 |
| realtime | mysql | medium | 10 | off | document.update | ok | 3 | 5 | 1.24 | 1.91 | 1.91 | 2.5 | 5 | 0 |
| projects | mysql | medium | 10 | off | project.update | ok | 3 | 3 | 1.61 | 1.9 | 1.9 | 1.5 | 3 | 0 |
| documents-api | mysql | medium | 10 | on | document.update | auth-rejected | 3 | 8 | 0.81 | 1.9 | 1.9 | 4.01 | 8 | 8 |
| mixed | mysql | medium | 50 | on | issue.history | auth-rejected | 3 | 12 | 0.67 | 1.9 | 1.9 | 6.02 | 12 | 12 |
| integrations | mysql | medium | 200 | off | issue.detail | auth-rejected | 3 | 17 | 0.6 | 1.9 | 1.9 | 8.56 | 17 | 17 |
| integrations | mysql | small | 200 | off | issue.detail | auth-rejected | 3 | 12 | 0.45 | 1.89 | 1.89 | 6.04 | 12 | 12 |
| integrations | mysql | small | 200 | on | project.list | auth-rejected | 3 | 135 | 0.47 | 1.89 | 4.5 | 67.83 | 135 | 135 |
| issues | mysql | medium | 200 | off | issue.groups | auth-rejected | 3 | 102 | 0.47 | 1.89 | 2.63 | 51.37 | 102 | 102 |
| mixed | mysql | medium | 50 | on | document.update | auth-rejected | 3 | 4 | 0.64 | 1.88 | 1.88 | 2.01 | 4 | 4 |
| inbox | sqlite | small | 50 | on | notifications | ok | 3 | 142 | 0.81 | 1.88 | 5.79 | 71.16 | 0 | 0 |
| mixed | mysql | small | 50 | on | page.bootstrap | auth-rejected | 1 | 2 | 1.81 | 1.87 | 1.87 | 1 | 2 | 2 |
| api-sdk-mcp | mysql | small | 50 | on | issue.list | auth-rejected | 3 | 49 | 0.57 | 1.87 | 2.11 | 24.57 | 49 | 49 |
| integrations | mysql | medium | 10 | off | admin.webhooks | ok | 3 | 11 | 1.37 | 1.87 | 1.92 | 5.51 | 11 | 0 |
| mixed | sqlite | small | 10 | off | issue.groups | ok | 1 | 1 | 1.87 | 1.87 | 1.87 | 0.5 | 0 | 0 |
| comments | mysql | small | 50 | off | notifications | auth-rejected | 1 | 23 | 0.59 | 1.86 | 1.99 | 11.53 | 23 | 23 |
| documents-api | mysql | small | 50 | off | document.detail | auth-rejected | 3 | 99 | 0.51 | 1.86 | 2.62 | 49.63 | 99 | 99 |
| realtime | mysql | medium | 200 | on | document.update | auth-rejected | 3 | 108 | 0.5 | 1.86 | 2.07 | 54.37 | 108 | 108 |
| api-sdk-mcp | mysql | medium | 200 | on | apikey.issue.list | auth-rejected | 3 | 242 | 1.02 | 1.86 | 4.2 | 121.81 | 242 | 1 |
| api-sdk-mcp | sqlite | small | 10 | on | sync.changes | ok | 2 | 1 | 1.79 | 1.86 | 1.86 | 0.5 | 0 | 0 |
| projects | sqlite | medium | 1 | off | project.detail | ok | 3 | 2 | 1.86 | 1.86 | 1.86 | 1 | 0 | 0 |
| inbox | mysql | small | 50 | off | notifications | auth-rejected | 3 | 138 | 0.52 | 1.85 | 2.39 | 69.18 | 138 | 138 |
| realtime | mysql | small | 50 | off | issue.detail | auth-rejected | 3 | 74 | 0.54 | 1.85 | 2.33 | 37.1 | 74 | 74 |
| session | mysql | small | 50 | on | issue.list | auth-rejected | 3 | 47 | 0.55 | 1.85 | 1.96 | 23.56 | 47 | 47 |
| realtime | mysql | small | 50 | on | issue.comment | auth-rejected | 3 | 38 | 0.58 | 1.85 | 2.05 | 19.04 | 38 | 38 |
| projects | mysql | medium | 10 | off | issue.groups | ok | 3 | 8 | 1.48 | 1.85 | 1.85 | 4.01 | 8 | 0 |
| realtime | mysql | medium | 10 | off | notifications | ok | 3 | 4 | 1.62 | 1.85 | 1.85 | 2 | 4 | 0 |
| realtime | mysql | small | 50 | off | project.update | auth-rejected | 3 | 21 | 0.56 | 1.84 | 2.35 | 10.54 | 21 | 21 |
| mixed | mysql | small | 50 | on | issue.update | auth-rejected | 3 | 23 | 0.58 | 1.84 | 1.91 | 11.52 | 23 | 23 |
| projects | mysql | small | 50 | on | project.update | auth-rejected | 3 | 16 | 0.56 | 1.84 | 1.84 | 8.02 | 16 | 16 |
| documents-api | mysql | medium | 50 | on | search | auth-rejected | 3 | 26 | 0.69 | 1.84 | 2.47 | 13.09 | 26 | 26 |
| integrations | mysql | small | 50 | off | search | auth-rejected | 3 | 16 | 0.62 | 1.83 | 2.06 | 8.02 | 16 | 16 |
| inbox | mysql | medium | 50 | off | search | auth-rejected | 3 | 12 | 0.7 | 1.83 | 1.83 | 6.02 | 12 | 12 |
| documents-api | mysql | small | 50 | off | document.update | auth-rejected | 3 | 51 | 0.56 | 1.82 | 1.89 | 25.55 | 51 | 51 |
| mixed | mysql | small | 50 | on | issue.history | auth-rejected | 3 | 9 | 0.62 | 1.82 | 1.82 | 4.51 | 9 | 9 |
| session | mysql | small | 50 | on | search | auth-rejected | 3 | 5 | 0.61 | 1.82 | 1.82 | 2.51 | 5 | 5 |
| comments | mysql | small | 50 | on | issue.comment | auth-rejected | 3 | 87 | 0.56 | 1.82 | 2.25 | 43.58 | 87 | 87 |
| session | mysql | small | 200 | on | sync.changes | auth-rejected | 3 | 143 | 0.46 | 1.82 | 3.11 | 71.83 | 143 | 143 |
| comments | mysql | medium | 10 | off | issue.comment | ok | 3 | 16 | 1.26 | 1.82 | 1.82 | 8.02 | 16 | 0 |
| realtime | mysql | medium | 10 | off | issue.update | ok | 3 | 7 | 1.33 | 1.82 | 1.82 | 3.51 | 7 | 0 |
| search | mysql | medium | 10 | on | issue.list | auth-rejected | 3 | 4 | 0.98 | 1.82 | 1.82 | 2 | 4 | 4 |
| documents-api | sqlite | medium | 1 | off | sync.changes | ok | 2 | 2 | 0.82 | 1.82 | 1.82 | 1 | 0 | 0 |
| comments | mysql | small | 50 | off | issue.update | auth-rejected | 1 | 30 | 0.55 | 1.81 | 1.94 | 15.04 | 30 | 30 |
| mixed | mysql | small | 50 | on | document.detail | auth-rejected | 3 | 9 | 0.55 | 1.81 | 1.81 | 4.51 | 9 | 9 |
| projects | mysql | small | 50 | on | project.list | auth-rejected | 3 | 62 | 0.51 | 1.81 | 2.23 | 31.08 | 62 | 62 |
| inbox | mysql | small | 50 | on | sync.changes | auth-rejected | 3 | 37 | 0.58 | 1.81 | 2.6 | 18.55 | 37 | 37 |
| issues | mysql | small | 200 | off | page.bootstrap | auth-rejected | 3 | 40 | 1.2 | 1.81 | 2.9 | 20.09 | 40 | 40 |
| session | mysql | medium | 10 | off | sync.changes | ok | 3 | 6 | 1.56 | 1.81 | 1.81 | 3.01 | 6 | 0 |
| search | mysql | medium | 10 | off | search | ok | 3 | 41 | 1.41 | 1.81 | 2.21 | 20.53 | 41 | 0 |
| session | sqlite | medium | 1 | on | notifications | ok | 1 | 1 | 1.81 | 1.81 | 1.81 | 0.5 | 0 | 0 |
| api-sdk-mcp | mysql | small | 200 | off | apikey.issue.list | auth-rejected | 3 | 257 | 0.93 | 1.8 | 3.27 | 129.2 | 257 | 1 |
| session | mysql | small | 200 | on | page.bootstrap | auth-rejected | 3 | 335 | 1 | 1.8 | 2.92 | 168.29 | 335 | 335 |
| realtime | mysql | small | 50 | off | issue.comment | auth-rejected | 3 | 35 | 0.56 | 1.79 | 2.08 | 17.57 | 35 | 35 |
| projects | mysql | small | 50 | on | project.detail | auth-rejected | 3 | 67 | 0.51 | 1.79 | 1.99 | 33.58 | 67 | 67 |
| api-sdk-mcp | mysql | small | 50 | on | notifications | auth-rejected | 3 | 29 | 0.51 | 1.79 | 1.91 | 14.54 | 29 | 29 |
| search | mysql | small | 50 | off | issue.list | auth-rejected | 3 | 33 | 0.53 | 1.78 | 2.09 | 16.54 | 33 | 33 |
| mixed | mysql | small | 50 | on | project.detail | auth-rejected | 3 | 9 | 0.58 | 1.78 | 1.78 | 4.51 | 9 | 9 |
| documents-api | mysql | small | 50 | on | document.update | auth-rejected | 3 | 47 | 0.56 | 1.78 | 2.3 | 23.56 | 47 | 47 |
| inbox | mysql | small | 50 | on | issue.list | auth-rejected | 3 | 35 | 0.55 | 1.78 | 1.96 | 17.55 | 35 | 35 |
| realtime | mysql | small | 50 | on | sync.changes | auth-rejected | 3 | 22 | 0.53 | 1.78 | 1.81 | 11.04 | 22 | 22 |
| search | mysql | small | 50 | on | search | auth-rejected | 3 | 196 | 0.49 | 1.78 | 2.04 | 98.23 | 196 | 196 |
| api-sdk-mcp | mysql | medium | 10 | off | sync.changes | ok | 3 | 4 | 1.01 | 1.78 | 1.78 | 2.01 | 4 | 0 |
| documents-api | mysql | small | 50 | off | sync.changes | auth-rejected | 3 | 20 | 0.55 | 1.77 | 1.86 | 10.02 | 20 | 20 |
| search | mysql | small | 50 | off | search | auth-rejected | 3 | 187 | 0.52 | 1.77 | 2.6 | 93.64 | 187 | 187 |
| inbox | mysql | small | 50 | on | notifications | auth-rejected | 3 | 141 | 0.52 | 1.77 | 1.94 | 70.69 | 141 | 141 |
| mixed | mysql | medium | 10 | on | view.create | auth-rejected | 1 | 1 | 1.77 | 1.77 | 1.77 | 0.5 | 1 | 1 |
| mixed | mysql | medium | 200 | off | team.settings | auth-rejected | 3 | 14 | 0.47 | 1.77 | 1.77 | 7.04 | 14 | 14 |
| comments | mysql | medium | 200 | off | notifications | auth-rejected | 3 | 118 | 0.46 | 1.77 | 2.01 | 59.34 | 118 | 118 |
| projects | mysql | small | 50 | off | project.detail | auth-rejected | 3 | 61 | 0.53 | 1.76 | 2.21 | 30.58 | 61 | 61 |
| mixed | mysql | small | 50 | on | issue.list | auth-rejected | 3 | 54 | 0.54 | 1.76 | 1.95 | 26.97 | 54 | 54 |
| documents-api | mysql | small | 50 | on | issue.detail | auth-rejected | 3 | 17 | 0.56 | 1.76 | 1.76 | 8.52 | 17 | 17 |
| inbox | mysql | small | 50 | on | issue.detail | auth-rejected | 3 | 26 | 0.55 | 1.76 | 1.99 | 13.03 | 26 | 26 |
| documents-api | mysql | medium | 10 | off | document.update | ok | 3 | 12 | 1.23 | 1.76 | 1.76 | 6.02 | 12 | 0 |
| realtime | mysql | medium | 10 | off | issue.comment | ok | 3 | 12 | 1.29 | 1.76 | 1.76 | 6.01 | 12 | 0 |
| issues | mysql | medium | 10 | on | issue.delete.create | auth-rejected | 3 | 3 | 1.17 | 1.76 | 1.76 | 1.5 | 3 | 3 |
| integrations | mysql | medium | 10 | on | workflow.runs | auth-rejected | 3 | 16 | 0.82 | 1.76 | 1.76 | 8.01 | 16 | 16 |
| documents-api | mysql | small | 50 | off | issue.list | auth-rejected | 3 | 24 | 0.52 | 1.75 | 1.78 | 12.03 | 24 | 24 |
| api-sdk-mcp | mysql | small | 50 | off | issue.list | auth-rejected | 3 | 53 | 0.5 | 1.75 | 1.9 | 26.57 | 53 | 53 |
| realtime | mysql | small | 50 | on | document.update | auth-rejected | 3 | 22 | 0.54 | 1.75 | 1.99 | 11.04 | 22 | 22 |
| integrations | mysql | small | 200 | on | search | auth-rejected | 3 | 80 | 0.5 | 1.75 | 2.56 | 40.19 | 80 | 80 |
| integrations | mysql | medium | 10 | off | workflow.runs | ok | 3 | 15 | 1.35 | 1.75 | 1.75 | 7.52 | 15 | 0 |
| projects | mysql | small | 50 | off | project.update | auth-rejected | 3 | 20 | 0.56 | 1.74 | 1.83 | 10.02 | 20 | 20 |
| comments | mysql | medium | 10 | off | issue.detail | ok | 3 | 17 | 1.28 | 1.74 | 1.75 | 8.52 | 17 | 0 |
| api-sdk-mcp | mysql | medium | 10 | off | issue.list | ok | 3 | 7 | 1.03 | 1.74 | 1.74 | 3.51 | 7 | 0 |
| mixed | mysql | medium | 200 | on | issue.create | auth-rejected | 3 | 9 | 0.5 | 1.74 | 1.74 | 4.54 | 9 | 9 |
| realtime | sqlite | medium | 1 | off | sync.changes | ok | 3 | 1 | 1.74 | 1.74 | 1.74 | 0.5 | 0 | 0 |
| projects | mysql | small | 50 | off | issue.list | auth-rejected | 3 | 45 | 0.55 | 1.73 | 1.9 | 22.56 | 45 | 45 |
| documents-api | mysql | small | 50 | on | sync.changes | auth-rejected | 3 | 22 | 0.51 | 1.73 | 1.78 | 11.03 | 22 | 22 |
| realtime | mysql | small | 50 | on | issue.detail | auth-rejected | 3 | 71 | 0.56 | 1.73 | 1.86 | 35.61 | 71 | 71 |
| realtime | mysql | small | 50 | on | project.update | auth-rejected | 3 | 19 | 0.57 | 1.73 | 1.73 | 9.52 | 19 | 19 |
| integrations | mysql | small | 200 | off | issue.list | auth-rejected | 3 | 141 | 0.5 | 1.73 | 2.04 | 70.85 | 141 | 141 |
| integrations | mysql | small | 200 | off | notifications | auth-rejected | 3 | 141 | 0.48 | 1.73 | 3 | 70.85 | 141 | 141 |
| issues | mysql | medium | 10 | off | issue.create | ok | 3 | 2 | 1.07 | 1.73 | 1.73 | 1 | 2 | 0 |
| issues | mysql | medium | 10 | off | issue.history | ok | 3 | 2 | 1.63 | 1.73 | 1.73 | 1 | 2 | 0 |
| inbox | mysql | medium | 10 | off | notifications | ok | 3 | 27 | 1.35 | 1.73 | 1.85 | 13.54 | 27 | 0 |
| projects | mysql | small | 50 | off | project.list | auth-rejected | 3 | 67 | 0.49 | 1.72 | 2.35 | 33.58 | 67 | 67 |
| issues | mysql | small | 50 | on | issue.groups | auth-rejected | 3 | 29 | 0.53 | 1.72 | 1.83 | 14.53 | 29 | 29 |
| comments | mysql | small | 50 | on | notifications | auth-rejected | 3 | 33 | 0.5 | 1.72 | 1.78 | 16.54 | 33 | 33 |
| comments | mysql | small | 50 | on | sync.changes | auth-rejected | 3 | 24 | 0.53 | 1.72 | 1.83 | 12.02 | 24 | 24 |
| mixed | mysql | medium | 50 | off | document.detail | auth-rejected | 3 | 9 | 0.64 | 1.72 | 1.72 | 4.52 | 9 | 9 |
| realtime | mysql | medium | 50 | on | document.update | auth-rejected | 3 | 26 | 0.64 | 1.72 | 3.3 | 13.05 | 26 | 26 |
| search | mysql | small | 50 | off | document.detail | auth-rejected | 3 | 25 | 0.52 | 1.71 | 1.76 | 12.52 | 25 | 25 |
| mixed | mysql | small | 50 | on | issue.detail | auth-rejected | 3 | 65 | 0.56 | 1.71 | 1.91 | 32.46 | 65 | 65 |
| realtime | mysql | small | 50 | on | notifications | auth-rejected | 3 | 31 | 0.5 | 1.71 | 2.42 | 15.53 | 31 | 31 |
| integrations | mysql | small | 200 | on | issue.list | auth-rejected | 3 | 140 | 0.49 | 1.71 | 3.35 | 70.34 | 140 | 140 |
| integrations | mysql | medium | 10 | off | project.list | ok | 3 | 6 | 1.31 | 1.71 | 1.71 | 3.01 | 6 | 0 |
| integrations | mysql | medium | 10 | off | search | ok | 3 | 2 | 1.61 | 1.71 | 1.71 | 1 | 2 | 0 |
| api-sdk-mcp | mysql | medium | 10 | off | project.list | ok | 3 | 7 | 1.23 | 1.71 | 1.71 | 3.51 | 7 | 0 |
| search | mysql | medium | 50 | on | issue.list | auth-rejected | 3 | 30 | 0.6 | 1.71 | 2.56 | 15.05 | 30 | 30 |
| projects | sqlite | small | 10 | on | notifications | ok | 3 | 5 | 1.06 | 1.71 | 1.71 | 2.5 | 0 | 0 |
| documents-api | mysql | small | 50 | off | search | auth-rejected | 3 | 29 | 0.54 | 1.7 | 2.23 | 14.53 | 29 | 29 |
| inbox | mysql | small | 50 | off | sync.changes | auth-rejected | 3 | 37 | 0.54 | 1.7 | 2.28 | 18.55 | 37 | 37 |
| search | mysql | small | 50 | on | sync.changes | auth-rejected | 3 | 15 | 0.5 | 1.7 | 1.7 | 7.51 | 15 | 15 |
| api-sdk-mcp | mysql | small | 50 | on | sync.changes | auth-rejected | 3 | 14 | 0.48 | 1.7 | 1.7 | 7.02 | 14 | 14 |
| integrations | mysql | small | 200 | off | project.list | auth-rejected | 3 | 134 | 0.48 | 1.7 | 2.21 | 67.47 | 134 | 134 |
| documents-api | mysql | medium | 10 | off | issue.list | ok | 3 | 4 | 1.07 | 1.7 | 1.7 | 2 | 4 | 0 |
| integrations | mysql | medium | 10 | off | issue.list | ok | 3 | 7 | 1.29 | 1.7 | 1.7 | 3.51 | 7 | 0 |
| comments | mysql | medium | 200 | off | sync.changes | auth-rejected | 3 | 96 | 0.47 | 1.7 | 4.55 | 48.37 | 96 | 96 |
| api-sdk-mcp | mysql | medium | 200 | off | apikey.issue.list | auth-rejected | 3 | 267 | 0.92 | 1.7 | 3.01 | 134.47 | 267 | 1 |
| comments | sqlite | small | 1 | off | issue.update | ok | 1 | 1 | 1.7 | 1.7 | 1.7 | 0.5 | 0 | 0 |
| api-sdk-mcp | mysql | small | 50 | off | project.list | auth-rejected | 3 | 26 | 0.56 | 1.69 | 2.01 | 13.04 | 26 | 26 |
| mixed | mysql | small | 50 | on | loop.list | auth-rejected | 3 | 3 | 0.52 | 1.69 | 1.69 | 1.5 | 3 | 3 |
| projects | mysql | small | 50 | on | issue.groups | auth-rejected | 3 | 45 | 0.54 | 1.69 | 1.82 | 22.55 | 45 | 45 |
| projects | mysql | small | 50 | on | search | auth-rejected | 3 | 15 | 0.51 | 1.69 | 1.69 | 7.52 | 15 | 15 |
| session | mysql | small | burst | off | sync.changes | auth-rejected | 3 | 199 | 0.25 | 1.69 | 2.88 | 100.26 | 199 | 199 |
| issues | mysql | medium | 10 | off | issue.groups | ok | 3 | 7 | 1.19 | 1.69 | 1.69 | 3.51 | 7 | 0 |
| documents-api | mysql | medium | 10 | off | document.detail | ok | 3 | 21 | 1.1 | 1.69 | 1.95 | 10.52 | 21 | 0 |
| projects | mysql | medium | 10 | off | project.detail | ok | 3 | 11 | 1.48 | 1.69 | 1.69 | 5.51 | 11 | 0 |
| projects | mysql | medium | 10 | off | project.list | ok | 3 | 11 | 1.33 | 1.69 | 1.69 | 5.51 | 11 | 0 |
| projects | mysql | medium | 10 | off | issue.detail | ok | 1 | 1 | 1.69 | 1.69 | 1.69 | 0.5 | 1 | 0 |
| inbox | mysql | medium | 10 | off | sync.changes | ok | 3 | 8 | 1.33 | 1.69 | 1.69 | 4.02 | 8 | 0 |
| issues | mysql | medium | 200 | off | issue.history | auth-rejected | 3 | 60 | 0.49 | 1.69 | 2.33 | 30.21 | 60 | 60 |
| mixed | mysql | small | 200 | on | page.bootstrap | auth-rejected | 3 | 8 | 1.32 | 1.68 | 1.68 | 4.02 | 8 | 8 |
| api-sdk-mcp | mysql | small | 200 | on | apikey.issue.list | auth-rejected | 3 | 249 | 0.89 | 1.68 | 2.37 | 125.07 | 249 | 0 |
| session | mysql | medium | 10 | off | document.detail | ok | 2 | 2 | 1.17 | 1.68 | 1.68 | 1 | 2 | 0 |
| issues | mysql | medium | 10 | off | issue.update | ok | 3 | 6 | 1.17 | 1.68 | 1.68 | 3.01 | 6 | 0 |
| documents-api | mysql | medium | 10 | off | issue.detail | ok | 2 | 1 | 0.4 | 1.68 | 1.68 | 0.5 | 1 | 0 |
| mixed | mysql | small | 200 | on | issue.create | auth-rejected | 3 | 9 | 0.45 | 1.67 | 1.67 | 4.52 | 9 | 9 |
| session | mysql | small | 200 | on | search | auth-rejected | 3 | 23 | 0.48 | 1.67 | 2.94 | 11.55 | 23 | 23 |
| comments | mysql | medium | 10 | off | issue.update | ok | 3 | 2 | 1.24 | 1.67 | 1.67 | 1 | 2 | 0 |
| projects | mysql | medium | 10 | off | search | ok | 3 | 4 | 1.35 | 1.67 | 1.67 | 2 | 4 | 0 |
| integrations | mysql | medium | 10 | on | admin.webhooks | auth-rejected | 3 | 13 | 0.83 | 1.67 | 1.67 | 6.51 | 13 | 13 |
| projects | mysql | medium | 50 | on | project.list | auth-rejected | 3 | 67 | 0.6 | 1.67 | 2.59 | 33.6 | 67 | 67 |
| issues | mysql | medium | 200 | off | search | auth-rejected | 3 | 73 | 0.44 | 1.67 | 2.7 | 36.75 | 73 | 73 |
| documents-api | mysql | medium | 200 | off | search | auth-rejected | 3 | 108 | 0.45 | 1.67 | 2.48 | 54.38 | 108 | 108 |
| realtime | mysql | small | 50 | off | notifications | auth-rejected | 3 | 25 | 0.5 | 1.66 | 2.55 | 12.54 | 25 | 25 |
| api-sdk-mcp | mysql | small | 50 | off | issue.detail | auth-rejected | 3 | 25 | 0.57 | 1.66 | 1.84 | 12.52 | 25 | 25 |
| issues | mysql | small | 50 | on | issue.detail | auth-rejected | 3 | 62 | 0.55 | 1.66 | 2.38 | 31.06 | 62 | 62 |
| mixed | mysql | small | 200 | on | notifications | auth-rejected | 3 | 50 | 0.47 | 1.66 | 3.5 | 25.11 | 50 | 50 |
| issues | mysql | medium | 10 | off | issue.delete.create | ok | 3 | 2 | 0.89 | 1.66 | 1.66 | 1 | 2 | 0 |
| realtime | mysql | medium | 10 | off | sync.changes | ok | 3 | 5 | 1.11 | 1.66 | 1.66 | 2.5 | 5 | 0 |
| search | mysql | medium | 10 | off | document.detail | ok | 3 | 7 | 1.23 | 1.66 | 1.66 | 3.51 | 7 | 0 |
| issues | mysql | small | 50 | on | issue.list | auth-rejected | 3 | 61 | 0.55 | 1.65 | 2.79 | 30.61 | 61 | 61 |
| api-sdk-mcp | mysql | small | 50 | on | document.detail | auth-rejected | 3 | 26 | 0.55 | 1.65 | 1.78 | 13.04 | 26 | 26 |
| issues | mysql | medium | 10 | off | search | ok | 3 | 3 | 1.56 | 1.65 | 1.65 | 1.51 | 3 | 0 |
| inbox | mysql | medium | 10 | off | issue.list | ok | 3 | 3 | 1.28 | 1.65 | 1.65 | 1.5 | 3 | 0 |
| api-sdk-mcp | mysql | medium | 10 | off | document.detail | ok | 3 | 9 | 1.05 | 1.65 | 1.65 | 4.51 | 9 | 0 |
| session | mysql | medium | 10 | on | issue.list | auth-rejected | 3 | 9 | 0.87 | 1.65 | 1.65 | 4.51 | 9 | 9 |
| projects | mysql | small | 50 | on | notifications | auth-rejected | 3 | 19 | 0.52 | 1.64 | 1.78 | 9.52 | 19 | 19 |
| search | mysql | small | 50 | on | issue.list | auth-rejected | 3 | 28 | 0.51 | 1.64 | 1.78 | 14.04 | 28 | 28 |
| comments | mysql | small | 200 | off | sync.changes | auth-rejected | 3 | 85 | 0.46 | 1.64 | 3.88 | 42.68 | 85 | 85 |
| projects | mysql | small | 50 | on | issue.list | auth-rejected | 3 | 46 | 0.52 | 1.63 | 1.86 | 23.06 | 46 | 46 |
| session | mysql | medium | 10 | off | project.list | ok | 3 | 5 | 1.46 | 1.63 | 1.63 | 2.51 | 5 | 0 |
| comments | mysql | medium | 10 | off | sync.changes | ok | 3 | 5 | 1.17 | 1.63 | 1.63 | 2.51 | 5 | 0 |
| integrations | mysql | medium | 10 | off | notifications | ok | 2 | 2 | 1.1 | 1.63 | 1.63 | 1 | 2 | 0 |
| api-sdk-mcp | mysql | medium | 10 | off | notifications | ok | 3 | 5 | 0.98 | 1.63 | 1.63 | 2.51 | 5 | 0 |
| api-sdk-mcp | mysql | medium | 10 | on | project.list | auth-rejected | 3 | 5 | 0.88 | 1.63 | 1.63 | 2.5 | 5 | 5 |
| session | sqlite | medium | 1 | off | sync.changes | ok | 2 | 1 | 1.18 | 1.63 | 1.63 | 0.5 | 0 | 0 |
| api-sdk-mcp | mysql | small | 50 | off | document.detail | auth-rejected | 3 | 30 | 0.52 | 1.61 | 2.52 | 15.03 | 30 | 30 |
| api-sdk-mcp | mysql | small | 50 | off | notifications | auth-rejected | 3 | 24 | 0.53 | 1.61 | 1.82 | 12.03 | 24 | 24 |
| mixed | mysql | small | 50 | on | issue.groups | auth-rejected | 3 | 7 | 0.54 | 1.61 | 1.61 | 3.5 | 7 | 7 |
| search | mysql | medium | 10 | off | issue.list | ok | 3 | 4 | 1.11 | 1.61 | 1.61 | 2 | 4 | 0 |
| documents-api | mysql | small | 50 | on | search | auth-rejected | 3 | 26 | 0.53 | 1.6 | 1.72 | 13.04 | 26 | 26 |
| integrations | mysql | small | 200 | on | notifications | auth-rejected | 3 | 141 | 0.48 | 1.6 | 2.68 | 70.84 | 141 | 141 |
| api-sdk-mcp | mysql | medium | 10 | off | search | ok | 3 | 7 | 0.76 | 1.6 | 1.6 | 3.51 | 7 | 0 |
| mixed | mysql | medium | 50 | on | issue.update | auth-rejected | 3 | 20 | 0.66 | 1.6 | 2.23 | 10.04 | 20 | 20 |
| comments | mysql | medium | 200 | off | issue.update | auth-rejected | 3 | 131 | 0.49 | 1.6 | 2.63 | 66 | 131 | 131 |
| integrations | mysql | small | 200 | off | search | auth-rejected | 3 | 73 | 0.49 | 1.59 | 2.05 | 36.68 | 73 | 73 |
| documents-api | mysql | medium | 10 | off | search | ok | 3 | 7 | 1.11 | 1.59 | 1.59 | 3.51 | 7 | 0 |
| projects | mysql | small | 50 | off | issue.detail | auth-rejected | 3 | 7 | 0.57 | 1.58 | 1.58 | 3.51 | 7 | 7 |
| search | mysql | small | 50 | on | document.detail | auth-rejected | 3 | 29 | 0.52 | 1.58 | 1.69 | 14.52 | 29 | 29 |
| session | mysql | small | 200 | on | notifications | auth-rejected | 3 | 132 | 0.46 | 1.58 | 2.49 | 66.3 | 132 | 132 |
| comments | mysql | medium | 10 | off | notifications | ok | 3 | 8 | 1.08 | 1.58 | 1.58 | 4.01 | 8 | 0 |
| projects | mysql | medium | 50 | off | search | auth-rejected | 3 | 14 | 0.62 | 1.58 | 1.58 | 7.02 | 14 | 14 |
| comments | mysql | medium | 200 | off | issue.comment | auth-rejected | 3 | 342 | 0.52 | 1.58 | 2.21 | 172 | 342 | 342 |
| api-sdk-mcp | mysql | small | 50 | off | search | auth-rejected | 3 | 32 | 0.52 | 1.57 | 1.75 | 16.03 | 32 | 32 |
| documents-api | mysql | medium | 10 | off | sync.changes | ok | 3 | 4 | 1.5 | 1.57 | 1.57 | 2 | 4 | 0 |
| realtime | mysql | medium | 10 | off | project.update | ok | 3 | 5 | 1.08 | 1.57 | 1.57 | 2.5 | 5 | 0 |
| mixed | mysql | medium | 50 | off | issue.create | auth-rejected | 3 | 3 | 0.54 | 1.57 | 1.57 | 1.51 | 3 | 3 |
| session | mysql | medium | 200 | off | sync.changes | auth-rejected | 3 | 147 | 0.49 | 1.57 | 1.95 | 73.98 | 147 | 147 |
| realtime | mysql | small | 50 | on | issue.update | auth-rejected | 3 | 72 | 0.55 | 1.56 | 1.78 | 36.07 | 72 | 72 |
| search | mysql | medium | 10 | on | notifications | auth-rejected | 3 | 2 | 0.91 | 1.56 | 1.56 | 1 | 2 | 2 |
| search | sqlite | medium | 1 | on | sync.changes | ok | 1 | 1 | 1.56 | 1.56 | 1.56 | 0.5 | 0 | 0 |
| inbox | sqlite | medium | 10 | on | sync.changes | ok | 3 | 12 | 0.86 | 1.56 | 1.56 | 6.01 | 0 | 0 |
| mixed | mysql | small | 200 | on | issue.update | auth-rejected | 3 | 87 | 0.49 | 1.55 | 12.33 | 43.7 | 87 | 87 |
| realtime | mysql | small | 200 | on | issue.detail | auth-rejected | 3 | 275 | 0.47 | 1.55 | 2.58 | 138.57 | 275 | 275 |
| search | mysql | medium | 10 | off | sync.changes | ok | 3 | 2 | 1.55 | 1.55 | 1.55 | 1 | 2 | 0 |
| mixed | mysql | medium | 50 | on | issue.groups | auth-rejected | 3 | 7 | 0.7 | 1.55 | 1.55 | 3.52 | 7 | 7 |
| session | sqlite | small | 1 | on | notifications | ok | 1 | 1 | 1.55 | 1.55 | 1.55 | 0.5 | 0 | 0 |
| issues | mysql | small | 50 | on | sync.changes | auth-rejected | 3 | 12 | 0.55 | 1.54 | 1.54 | 6.02 | 12 | 12 |
| issues | sqlite | small | 10 | on | sync.changes | ok | 3 | 5 | 0.92 | 1.54 | 1.54 | 2.5 | 0 | 0 |
| documents-api | mysql | small | 1 | off | document.update | auth-rejected | 3 | 2 | 0.98 | 1.53 | 1.53 | 1 | 2 | 2 |
| comments | mysql | small | 50 | on | issue.detail | auth-rejected | 3 | 82 | 0.53 | 1.53 | 2.37 | 41.1 | 82 | 82 |
| session | mysql | medium | 200 | on | sync.changes | auth-rejected | 3 | 138 | 0.49 | 1.53 | 1.93 | 69.51 | 138 | 138 |
| comments | mysql | small | 50 | off | search | auth-rejected | 1 | 14 | 0.54 | 1.52 | 1.52 | 7.02 | 14 | 14 |
| integrations | mysql | medium | 10 | off | issue.detail | ok | 3 | 1 | 1.52 | 1.52 | 1.52 | 0.5 | 1 | 0 |
| integrations | mysql | medium | 10 | on | search | auth-rejected | 3 | 3 | 0.69 | 1.52 | 1.52 | 1.5 | 3 | 3 |
| inbox | mysql | medium | 200 | off | issue.list | auth-rejected | 3 | 112 | 0.46 | 1.52 | 1.95 | 56.41 | 112 | 112 |
| inbox | mysql | medium | 200 | off | sync.changes | auth-rejected | 3 | 143 | 0.47 | 1.52 | 2 | 72.02 | 143 | 143 |
| realtime | mysql | medium | 200 | off | sync.changes | auth-rejected | 3 | 83 | 0.47 | 1.52 | 2.25 | 41.78 | 83 | 83 |
| documents-api | mysql | medium | 200 | on | issue.detail | auth-rejected | 3 | 61 | 0.49 | 1.52 | 5.54 | 30.73 | 61 | 61 |
| realtime | sqlite | medium | 1 | on | sync.changes | ok | 1 | 1 | 1.52 | 1.52 | 1.52 | 0.5 | 0 | 0 |
| documents-api | mysql | small | 200 | off | issue.list | auth-rejected | 3 | 115 | 0.45 | 1.51 | 2.65 | 57.79 | 115 | 115 |
| documents-api | mysql | medium | 10 | on | sync.changes | auth-rejected | 3 | 5 | 1.04 | 1.51 | 1.51 | 2.5 | 5 | 5 |
| documents-api | mysql | medium | 200 | off | issue.list | auth-rejected | 3 | 116 | 0.46 | 1.51 | 2.91 | 58.37 | 116 | 116 |
| issues | mysql | medium | 50 | on | issue.delete.create | auth-rejected | 3 | 7 | 0.7 | 1.5 | 1.5 | 3.51 | 7 | 7 |
| documents-api | mysql | small | 50 | on | issue.list | auth-rejected | 3 | 31 | 0.52 | 1.49 | 2.07 | 15.54 | 31 | 31 |
| projects | mysql | small | 200 | on | search | auth-rejected | 3 | 53 | 0.44 | 1.49 | 1.75 | 26.67 | 53 | 53 |
| mixed | mysql | medium | 10 | on | issue.delete.create | auth-rejected | 2 | 1 | 1.49 | 1.49 | 1.49 | 0.5 | 1 | 1 |
| issues | mysql | medium | 50 | off | issue.groups | auth-rejected | 3 | 20 | 0.6 | 1.49 | 2.35 | 10.03 | 20 | 20 |
| issues | mysql | medium | 200 | off | sync.changes | auth-rejected | 3 | 55 | 0.47 | 1.49 | 2.35 | 27.7 | 55 | 55 |
| search | sqlite | small | 1 | on | notifications | ok | 1 | 1 | 1.49 | 1.49 | 1.49 | 0.5 | 0 | 0 |
| integrations | mysql | small | 50 | off | issue.detail | auth-rejected | 3 | 5 | 0.58 | 1.48 | 1.48 | 2.51 | 5 | 5 |
| comments | mysql | medium | 10 | on | issue.update | auth-rejected | 3 | 6 | 0.98 | 1.48 | 1.48 | 3 | 6 | 6 |
| session | mysql | medium | 200 | off | issue.list | auth-rejected | 3 | 169 | 0.47 | 1.47 | 2.71 | 85.06 | 169 | 169 |
| issues | mysql | medium | 200 | off | issue.update | auth-rejected | 3 | 120 | 0.49 | 1.47 | 2.87 | 60.44 | 120 | 120 |
| search | mysql | medium | 200 | off | issue.list | auth-rejected | 3 | 119 | 0.46 | 1.47 | 1.82 | 59.91 | 119 | 119 |
| api-sdk-mcp | mysql | small | 50 | off | sync.changes | auth-rejected | 3 | 13 | 0.57 | 1.46 | 1.46 | 6.52 | 13 | 13 |
| comments | mysql | small | 50 | on | issue.update | auth-rejected | 3 | 33 | 0.58 | 1.46 | 2.03 | 16.54 | 33 | 33 |
| mixed | mysql | small | 200 | off | loop.list | auth-rejected | 3 | 10 | 0.46 | 1.46 | 1.46 | 5.04 | 10 | 10 |
| projects | mysql | medium | 10 | off | notifications | ok | 3 | 5 | 1.09 | 1.46 | 1.46 | 2.51 | 5 | 0 |
| realtime | mysql | medium | 50 | on | notifications | auth-rejected | 3 | 26 | 0.63 | 1.46 | 2.02 | 13.04 | 26 | 26 |
| issues | mysql | medium | 200 | off | issue.detail | auth-rejected | 3 | 270 | 0.46 | 1.46 | 2.02 | 135.98 | 270 | 270 |
| realtime | sqlite | small | 10 | on | notifications | ok | 3 | 5 | 0.86 | 1.46 | 1.46 | 2.5 | 0 | 0 |
| mixed | mysql | small | 200 | on | issue.history | auth-rejected | 3 | 55 | 0.49 | 1.45 | 7.02 | 27.63 | 55 | 55 |
| inbox | mysql | medium | 10 | off | search | ok | 3 | 3 | 1.18 | 1.45 | 1.45 | 1.51 | 3 | 0 |
| inbox | mysql | medium | 10 | on | sync.changes | auth-rejected | 3 | 5 | 0.82 | 1.45 | 1.45 | 2.5 | 5 | 5 |
| mixed | mysql | medium | 200 | off | issue.update | auth-rejected | 3 | 79 | 0.52 | 1.45 | 8.2 | 39.81 | 79 | 79 |
| mixed | mysql | medium | 50 | off | sync.changes | auth-rejected | 3 | 12 | 0.61 | 1.44 | 1.44 | 6.02 | 12 | 12 |
| projects | sqlite | small | 1 | off | notifications | ok | 1 | 1 | 1.44 | 1.44 | 1.44 | 0.5 | 0 | 0 |
| mixed | mysql | small | 200 | off | issue.groups | auth-rejected | 3 | 28 | 0.49 | 1.43 | 1.96 | 14.07 | 28 | 28 |
| integrations | mysql | medium | 10 | off | workflow.run | ok | 2 | 2 | 1.3 | 1.43 | 1.43 | 1 | 2 | 0 |
| comments | mysql | medium | 10 | on | search | auth-rejected | 3 | 2 | 0.95 | 1.43 | 1.43 | 1 | 2 | 2 |
| projects | mysql | medium | 200 | off | issue.detail | auth-rejected | 3 | 30 | 0.46 | 1.43 | 2.03 | 15.12 | 30 | 30 |
| api-sdk-mcp | mysql | small | 200 | off | issue.detail | auth-rejected | 3 | 121 | 0.45 | 1.42 | 2.46 | 60.83 | 121 | 121 |
| mixed | mysql | medium | 50 | on | admin.api-keys | auth-rejected | 1 | 2 | 0.46 | 1.42 | 1.42 | 1 | 2 | 2 |
| search | mysql | small | 200 | on | notifications | auth-rejected | 3 | 59 | 0.45 | 1.41 | 2.25 | 29.64 | 59 | 59 |
| search | mysql | medium | 10 | off | notifications | ok | 3 | 3 | 1.2 | 1.41 | 1.41 | 1.5 | 3 | 0 |
| comments | mysql | medium | 10 | on | notifications | auth-rejected | 3 | 9 | 0.95 | 1.41 | 1.41 | 4.51 | 9 | 9 |
| mixed | mysql | medium | 50 | off | issue.history | auth-rejected | 3 | 11 | 0.68 | 1.41 | 1.41 | 5.52 | 11 | 11 |
| comments | mysql | medium | 200 | off | issue.detail | auth-rejected | 3 | 342 | 0.48 | 1.41 | 2.1 | 172.28 | 342 | 342 |
| inbox | mysql | small | 200 | off | issue.detail | auth-rejected | 3 | 112 | 0.48 | 1.4 | 3.71 | 56.27 | 112 | 112 |
| issues | mysql | medium | 200 | off | issue.list | auth-rejected | 3 | 270 | 0.47 | 1.4 | 2.53 | 135.98 | 270 | 270 |
| documents-api | mysql | medium | 200 | off | sync.changes | auth-rejected | 3 | 90 | 0.48 | 1.4 | 2.62 | 45.29 | 90 | 90 |
| session | mysql | medium | 200 | on | project.list | auth-rejected | 3 | 95 | 0.49 | 1.4 | 1.89 | 47.85 | 95 | 95 |
| issues | mysql | medium | 200 | on | search | auth-rejected | 3 | 60 | 0.47 | 1.4 | 2.1 | 30.22 | 60 | 60 |
| session | mysql | medium | burst | off | sync.changes | auth-rejected | 3 | 199 | 0.24 | 1.4 | 3.14 | 100.4 | 199 | 199 |
| integrations | mysql | small | 200 | on | issue.detail | auth-rejected | 3 | 11 | 0.54 | 1.39 | 1.39 | 5.53 | 11 | 11 |
| api-sdk-mcp | mysql | medium | 10 | on | notifications | auth-rejected | 3 | 5 | 0.98 | 1.39 | 1.39 | 2.5 | 5 | 5 |
| issues | mysql | medium | 50 | off | issue.comment | auth-rejected | 3 | 14 | 0.6 | 1.39 | 1.39 | 7.02 | 14 | 14 |
| api-sdk-mcp | mysql | medium | 50 | on | notifications | auth-rejected | 3 | 23 | 0.59 | 1.39 | 2.7 | 11.54 | 23 | 23 |
| mixed | mysql | medium | 200 | on | issue.history | auth-rejected | 3 | 55 | 0.53 | 1.39 | 4.8 | 27.72 | 55 | 55 |
| issues | mysql | medium | 200 | on | issue.update | auth-rejected | 3 | 121 | 0.52 | 1.39 | 2.73 | 60.98 | 121 | 121 |
| realtime | mysql | medium | 200 | on | issue.comment | auth-rejected | 3 | 134 | 0.51 | 1.39 | 2.5 | 67.53 | 134 | 134 |
| documents-api | mysql | small | 50 | off | issue.detail | auth-rejected | 3 | 17 | 0.55 | 1.38 | 1.41 | 8.52 | 17 | 17 |
| session | mysql | small | 200 | off | search | auth-rejected | 3 | 24 | 0.49 | 1.38 | 9.39 | 12.08 | 24 | 24 |
| session | mysql | small | 200 | on | issue.list | auth-rejected | 3 | 183 | 0.46 | 1.38 | 2.05 | 91.92 | 183 | 183 |
| realtime | mysql | small | 200 | on | sync.changes | auth-rejected | 3 | 85 | 0.46 | 1.38 | 3.56 | 42.7 | 85 | 85 |
| session | mysql | medium | 10 | on | document.detail | auth-rejected | 3 | 4 | 1.07 | 1.38 | 1.38 | 2 | 4 | 4 |
| integrations | mysql | medium | 50 | on | issue.detail | auth-rejected | 3 | 3 | 0.77 | 1.38 | 1.38 | 1.51 | 3 | 3 |
| documents-api | mysql | medium | 200 | off | document.update | auth-rejected | 3 | 199 | 0.49 | 1.38 | 2.65 | 100.14 | 199 | 199 |
| issues | mysql | medium | 200 | on | issue.detail | auth-rejected | 3 | 275 | 0.48 | 1.38 | 1.97 | 138.51 | 275 | 275 |
| issues | mysql | medium | 200 | on | issue.list | auth-rejected | 3 | 260 | 0.47 | 1.38 | 2.56 | 130.88 | 260 | 260 |
| issues | mysql | medium | 10 | off | sync.changes | ok | 3 | 3 | 1.2 | 1.37 | 1.37 | 1.5 | 3 | 0 |
| projects | mysql | medium | 10 | on | project.update | auth-rejected | 3 | 6 | 1.1 | 1.37 | 1.37 | 3 | 6 | 6 |
| session | mysql | medium | 200 | off | project.list | auth-rejected | 3 | 91 | 0.46 | 1.37 | 2.13 | 45.74 | 91 | 91 |
| inbox | mysql | medium | 200 | off | notifications | auth-rejected | 3 | 568 | 0.46 | 1.37 | 2.22 | 286.08 | 568 | 568 |
| realtime | mysql | medium | 200 | on | issue.update | auth-rejected | 3 | 264 | 0.51 | 1.37 | 2.96 | 132.91 | 264 | 264 |
| mixed | mysql | medium | 200 | on | loop.list | auth-rejected | 3 | 15 | 0.47 | 1.36 | 1.6 | 7.56 | 15 | 15 |
| documents-api | mysql | medium | 200 | on | document.update | auth-rejected | 3 | 204 | 0.52 | 1.36 | 3.07 | 102.72 | 204 | 204 |
| inbox | mysql | medium | 200 | on | sync.changes | auth-rejected | 3 | 143 | 0.5 | 1.36 | 1.74 | 71.99 | 143 | 143 |
| api-sdk-mcp | mysql | small | 50 | on | issue.detail | auth-rejected | 3 | 20 | 0.57 | 1.35 | 1.79 | 10.03 | 20 | 20 |
| mixed | mysql | small | 200 | off | issue.update | auth-rejected | 3 | 89 | 0.49 | 1.35 | 8.65 | 44.86 | 89 | 89 |
| realtime | mysql | small | 200 | off | issue.comment | auth-rejected | 3 | 152 | 0.51 | 1.35 | 2.93 | 76.34 | 152 | 152 |
| search | mysql | small | 200 | off | issue.list | auth-rejected | 3 | 113 | 0.46 | 1.35 | 1.86 | 56.75 | 113 | 113 |
| projects | mysql | small | 200 | on | notifications | auth-rejected | 3 | 88 | 0.45 | 1.35 | 3.29 | 44.28 | 88 | 88 |
| api-sdk-mcp | mysql | medium | 10 | off | issue.detail | ok | 3 | 4 | 0.85 | 1.35 | 1.35 | 2 | 4 | 0 |
| mixed | mysql | medium | 200 | off | project.update | auth-rejected | 3 | 12 | 0.52 | 1.35 | 1.35 | 6.04 | 12 | 12 |
| issues | mysql | medium | 200 | off | issue.comment | auth-rejected | 3 | 44 | 0.52 | 1.35 | 2.57 | 22.15 | 44 | 44 |
| inbox | sqlite | small | 1 | on | sync.changes | ok | 2 | 1 | 1.35 | 1.35 | 1.35 | 0.5 | 0 | 0 |
| search | mysql | small | 50 | off | notifications | auth-rejected | 3 | 13 | 0.51 | 1.34 | 1.57 | 6.52 | 13 | 13 |
| mixed | mysql | small | 200 | on | issue.detail | auth-rejected | 3 | 276 | 0.47 | 1.34 | 2.46 | 138.71 | 276 | 276 |
| integrations | mysql | medium | 50 | on | workflow.run | auth-rejected | 3 | 14 | 0.75 | 1.34 | 1.34 | 7.02 | 14 | 14 |
| session | mysql | medium | 200 | off | search | auth-rejected | 3 | 26 | 0.5 | 1.34 | 1.77 | 13.07 | 26 | 26 |
| documents-api | mysql | medium | 200 | on | search | auth-rejected | 3 | 112 | 0.49 | 1.34 | 2 | 56.4 | 112 | 112 |
| realtime | mysql | medium | 200 | on | sync.changes | auth-rejected | 3 | 85 | 0.48 | 1.34 | 2.91 | 42.79 | 85 | 85 |
| projects | mysql | small | 50 | off | notifications | auth-rejected | 3 | 21 | 0.51 | 1.33 | 1.69 | 10.53 | 21 | 21 |
| session | mysql | small | 50 | on | notifications | auth-rejected | 3 | 29 | 0.52 | 1.33 | 1.82 | 14.54 | 29 | 29 |
| realtime | mysql | medium | 200 | off | issue.comment | auth-rejected | 3 | 149 | 0.49 | 1.33 | 2.31 | 75.04 | 149 | 149 |
| realtime | mysql | medium | 200 | off | issue.detail | auth-rejected | 3 | 295 | 0.46 | 1.33 | 2.27 | 148.49 | 295 | 295 |
| comments | mysql | medium | 200 | on | sync.changes | auth-rejected | 3 | 95 | 0.5 | 1.33 | 2.01 | 47.86 | 95 | 95 |
| search | mysql | small | 50 | on | notifications | auth-rejected | 3 | 16 | 0.51 | 1.32 | 1.64 | 8.02 | 16 | 16 |
| comments | mysql | small | 200 | off | issue.comment | auth-rejected | 3 | 340 | 0.51 | 1.32 | 2.08 | 170.71 | 340 | 340 |
| search | mysql | small | 200 | off | sync.changes | auth-rejected | 3 | 52 | 0.46 | 1.32 | 1.74 | 26.12 | 52 | 52 |
| issues | mysql | medium | 10 | off | issue.comment | ok | 3 | 3 | 1.09 | 1.32 | 1.32 | 1.5 | 3 | 0 |
| documents-api | mysql | medium | 200 | off | issue.detail | auth-rejected | 3 | 57 | 0.49 | 1.32 | 1.74 | 28.69 | 57 | 57 |
| search | mysql | medium | 200 | off | document.detail | auth-rejected | 3 | 126 | 0.48 | 1.32 | 1.93 | 63.48 | 126 | 126 |
| documents-api | mysql | medium | 200 | on | issue.list | auth-rejected | 3 | 121 | 0.47 | 1.32 | 2.41 | 60.93 | 121 | 121 |
| inbox | mysql | medium | 200 | on | issue.list | auth-rejected | 3 | 104 | 0.5 | 1.32 | 1.96 | 52.26 | 104 | 104 |
| inbox | mysql | medium | 200 | on | search | auth-rejected | 3 | 56 | 0.48 | 1.32 | 1.48 | 28.14 | 56 | 56 |
| api-sdk-mcp | mysql | small | 200 | off | search | auth-rejected | 3 | 134 | 0.44 | 1.31 | 2.97 | 67.4 | 134 | 134 |
| mixed | mysql | medium | 200 | off | issue.history | auth-rejected | 3 | 60 | 0.48 | 1.31 | 2.65 | 30.24 | 60 | 60 |
| mixed | mysql | medium | 200 | off | notifications | auth-rejected | 3 | 57 | 0.46 | 1.31 | 1.91 | 28.73 | 57 | 57 |
| documents-api | mysql | small | 200 | off | issue.detail | auth-rejected | 3 | 60 | 0.48 | 1.3 | 1.97 | 30.2 | 60 | 60 |
| documents-api | mysql | small | 200 | off | search | auth-rejected | 3 | 106 | 0.44 | 1.3 | 2.03 | 53.27 | 106 | 106 |
| realtime | mysql | small | 200 | on | notifications | auth-rejected | 3 | 102 | 0.45 | 1.3 | 1.8 | 51.24 | 102 | 102 |
| api-sdk-mcp | mysql | medium | 200 | off | sync.changes | auth-rejected | 3 | 59 | 0.48 | 1.3 | 3.2 | 29.7 | 59 | 59 |
| documents-api | mysql | medium | 200 | on | sync.changes | auth-rejected | 3 | 86 | 0.46 | 1.3 | 2.11 | 43.33 | 86 | 86 |
| comments | sqlite | small | 10 | on | notifications | ok | 3 | 4 | 0.68 | 1.3 | 1.3 | 2 | 0 | 0 |
| mixed | sqlite | medium | 10 | on | sync.changes | ok | 3 | 3 | 1.08 | 1.3 | 1.3 | 1.5 | 0 | 0 |
| issues | mysql | medium | 10 | on | issue.update | auth-rejected | 3 | 10 | 0.96 | 1.29 | 1.29 | 5.01 | 10 | 10 |
| mixed | mysql | medium | 200 | off | issue.detail | auth-rejected | 3 | 260 | 0.47 | 1.29 | 2.59 | 130.8 | 260 | 260 |
| realtime | mysql | small | 50 | off | sync.changes | auth-rejected | 3 | 23 | 0.49 | 1.28 | 1.82 | 11.52 | 23 | 23 |
| api-sdk-mcp | mysql | small | 50 | on | search | auth-rejected | 3 | 30 | 0.51 | 1.28 | 1.7 | 15.04 | 30 | 30 |
| session | mysql | small | 200 | off | notifications | auth-rejected | 3 | 141 | 0.47 | 1.28 | 1.63 | 70.87 | 141 | 141 |
| documents-api | mysql | small | 200 | off | document.detail | auth-rejected | 3 | 431 | 0.46 | 1.28 | 8.85 | 216.6 | 431 | 431 |
| mixed | mysql | medium | 200 | off | sync.changes | auth-rejected | 3 | 62 | 0.46 | 1.28 | 1.92 | 31.25 | 62 | 62 |
| documents-api | mysql | medium | 200 | on | document.detail | auth-rejected | 3 | 419 | 0.47 | 1.28 | 2.66 | 211.1 | 419 | 419 |
| search | mysql | medium | 200 | on | document.detail | auth-rejected | 3 | 129 | 0.46 | 1.28 | 1.6 | 64.93 | 129 | 129 |
| issues | sqlite | medium | 1 | on | issue.detail | ok | 1 | 1 | 1.28 | 1.28 | 1.28 | 0.5 | 0 | 0 |
| comments | mysql | small | 200 | off | notifications | auth-rejected | 3 | 118 | 0.45 | 1.27 | 3.6 | 59.25 | 118 | 118 |
| documents-api | mysql | small | 200 | off | sync.changes | auth-rejected | 3 | 89 | 0.46 | 1.27 | 3.66 | 44.71 | 89 | 89 |
| api-sdk-mcp | mysql | small | 200 | off | sync.changes | auth-rejected | 3 | 56 | 0.36 | 1.27 | 2.1 | 28.17 | 56 | 56 |
| mixed | mysql | small | 200 | on | project.list | auth-rejected | 3 | 29 | 0.45 | 1.27 | 1.27 | 14.57 | 29 | 29 |
| documents-api | mysql | medium | 10 | off | document.create | ok | 3 | 2 | 1.04 | 1.27 | 1.27 | 1 | 2 | 0 |
| api-sdk-mcp | mysql | medium | 10 | on | sync.changes | auth-rejected | 3 | 2 | 0.63 | 1.27 | 1.27 | 1 | 2 | 2 |
| mixed | mysql | medium | 50 | on | workflow.runs | auth-rejected | 1 | 3 | 0.9 | 1.27 | 1.27 | 1.51 | 3 | 3 |
| search | mysql | medium | 200 | off | sync.changes | auth-rejected | 3 | 56 | 0.46 | 1.27 | 2.36 | 28.19 | 56 | 56 |
| mixed | mysql | medium | 200 | on | sync.changes | auth-rejected | 3 | 58 | 0.47 | 1.27 | 10.2 | 29.19 | 58 | 58 |
| session | mysql | medium | 200 | on | notifications | auth-rejected | 3 | 144 | 0.49 | 1.27 | 2.1 | 72.49 | 144 | 144 |
| issues | mysql | medium | 200 | on | issue.groups | auth-rejected | 3 | 101 | 0.49 | 1.27 | 2.24 | 50.9 | 101 | 101 |
| realtime | mysql | medium | 200 | on | issue.detail | auth-rejected | 3 | 286 | 0.49 | 1.27 | 2.22 | 143.89 | 286 | 286 |
| mixed | mysql | small | 200 | off | account.settings | auth-rejected | 3 | 14 | 0.44 | 1.26 | 1.26 | 7.06 | 14 | 14 |
| comments | mysql | small | 200 | off | issue.detail | auth-rejected | 3 | 344 | 0.47 | 1.26 | 2.28 | 172.73 | 344 | 344 |
| realtime | mysql | small | 200 | on | document.update | auth-rejected | 3 | 110 | 0.5 | 1.26 | 2.96 | 55.26 | 110 | 110 |
| realtime | mysql | small | 200 | on | issue.update | auth-rejected | 3 | 243 | 0.48 | 1.26 | 2.07 | 122.07 | 243 | 243 |
| mixed | mysql | medium | 200 | off | issue.groups | auth-rejected | 3 | 29 | 0.46 | 1.26 | 1.42 | 14.61 | 29 | 29 |
| search | mysql | medium | 200 | off | search | auth-rejected | 3 | 767 | 0.44 | 1.26 | 2.28 | 385.83 | 767 | 767 |
| inbox | mysql | medium | 200 | on | issue.detail | auth-rejected | 3 | 126 | 0.52 | 1.26 | 3.81 | 63.31 | 126 | 126 |
| session | mysql | small | 200 | off | sync.changes | auth-rejected | 3 | 144 | 0.49 | 1.25 | 2.78 | 72.37 | 144 | 144 |
| documents-api | mysql | small | 200 | on | sync.changes | auth-rejected | 3 | 85 | 0.45 | 1.25 | 5.72 | 42.71 | 85 | 85 |
| projects | mysql | small | 200 | on | issue.groups | auth-rejected | 3 | 149 | 0.46 | 1.25 | 1.92 | 74.97 | 149 | 149 |
| search | mysql | small | 200 | on | issue.list | auth-rejected | 3 | 123 | 0.44 | 1.25 | 1.78 | 61.82 | 123 | 123 |
| realtime | mysql | medium | 200 | off | document.update | auth-rejected | 3 | 104 | 0.49 | 1.25 | 1.4 | 52.38 | 104 | 104 |
| realtime | mysql | medium | 200 | off | issue.update | auth-rejected | 3 | 257 | 0.47 | 1.25 | 2.21 | 129.44 | 257 | 257 |
| session | mysql | medium | 200 | on | document.detail | auth-rejected | 3 | 92 | 0.47 | 1.25 | 1.95 | 46.34 | 92 | 92 |
| realtime | mysql | medium | 200 | on | project.update | auth-rejected | 3 | 71 | 0.47 | 1.25 | 2.03 | 35.74 | 71 | 71 |
| projects | mysql | small | 200 | off | project.detail | auth-rejected | 3 | 264 | 0.46 | 1.24 | 3.39 | 132.63 | 264 | 264 |
| mixed | mysql | small | 200 | on | project.detail | auth-rejected | 3 | 25 | 0.47 | 1.24 | 2.66 | 12.56 | 25 | 25 |
| documents-api | mysql | small | 200 | on | issue.list | auth-rejected | 3 | 120 | 0.46 | 1.24 | 3.97 | 60.25 | 120 | 120 |
| mixed | mysql | medium | 10 | on | issue.groups | auth-rejected | 3 | 1 | 1.17 | 1.24 | 1.24 | 0.5 | 1 | 1 |
| session | mysql | medium | 200 | off | notifications | auth-rejected | 3 | 147 | 0.46 | 1.24 | 2.26 | 73.89 | 147 | 147 |
| search | mysql | medium | 200 | off | notifications | auth-rejected | 3 | 55 | 0.48 | 1.24 | 2.18 | 27.71 | 55 | 55 |
| session | mysql | medium | 200 | on | issue.list | auth-rejected | 3 | 177 | 0.49 | 1.24 | 2.9 | 89.16 | 177 | 177 |
| comments | mysql | medium | 200 | on | issue.comment | auth-rejected | 3 | 349 | 0.52 | 1.24 | 2.49 | 175.53 | 349 | 349 |
| inbox | sqlite | medium | 1 | on | sync.changes | ok | 3 | 2 | 0.92 | 1.24 | 1.24 | 1 | 0 | 0 |
| search | mysql | small | 50 | off | sync.changes | auth-rejected | 3 | 14 | 0.52 | 1.23 | 1.23 | 7.02 | 14 | 14 |
| mixed | mysql | small | 200 | off | issue.list | auth-rejected | 3 | 217 | 0.45 | 1.23 | 1.94 | 109.08 | 217 | 217 |
| projects | mysql | small | 200 | off | issue.groups | auth-rejected | 3 | 161 | 0.47 | 1.23 | 2.34 | 80.92 | 161 | 161 |
| projects | mysql | medium | 10 | on | search | auth-rejected | 3 | 4 | 0.87 | 1.23 | 1.23 | 2 | 4 | 4 |
| session | mysql | medium | 200 | off | document.detail | auth-rejected | 3 | 92 | 0.49 | 1.23 | 2.63 | 46.46 | 92 | 92 |
| documents-api | mysql | medium | 200 | off | document.detail | auth-rejected | 3 | 440 | 0.47 | 1.23 | 2.3 | 221.53 | 440 | 440 |
| realtime | mysql | medium | 200 | off | notifications | auth-rejected | 3 | 113 | 0.45 | 1.23 | 2.51 | 56.91 | 113 | 113 |
| comments | mysql | medium | 200 | on | issue.detail | auth-rejected | 3 | 346 | 0.48 | 1.23 | 1.96 | 174.02 | 346 | 346 |
| mixed | mysql | small | 50 | on | notifications | auth-rejected | 3 | 13 | 0.51 | 1.22 | 1.22 | 6.49 | 13 | 13 |
| search | mysql | small | 200 | off | search | auth-rejected | 3 | 752 | 0.44 | 1.22 | 1.9 | 377.78 | 752 | 752 |
| issues | mysql | small | 200 | on | issue.history | auth-rejected | 3 | 64 | 0.48 | 1.22 | 6.91 | 32.15 | 64 | 64 |
| projects | mysql | small | 200 | on | project.detail | auth-rejected | 3 | 292 | 0.46 | 1.22 | 4.07 | 146.92 | 292 | 292 |
| mixed | mysql | medium | 200 | off | project.detail | auth-rejected | 3 | 22 | 0.48 | 1.22 | 1.36 | 11.08 | 22 | 22 |
| session | mysql | medium | 200 | on | search | auth-rejected | 3 | 20 | 0.53 | 1.22 | 1.7 | 10.07 | 20 | 20 |
| projects | mysql | medium | 200 | on | issue.detail | auth-rejected | 3 | 23 | 0.51 | 1.22 | 1.45 | 11.58 | 23 | 23 |
| mixed | mysql | small | 50 | on | account.settings | auth-rejected | 2 | 2 | 0.49 | 1.21 | 1.21 | 1 | 2 | 2 |
| inbox | mysql | small | 50 | on | search | auth-rejected | 3 | 9 | 0.53 | 1.21 | 1.21 | 4.51 | 9 | 9 |
| search | mysql | small | 200 | off | notifications | auth-rejected | 3 | 56 | 0.44 | 1.21 | 3.3 | 28.13 | 56 | 56 |
| api-sdk-mcp | mysql | small | 200 | off | issue.list | auth-rejected | 3 | 194 | 0.44 | 1.21 | 3.57 | 97.58 | 194 | 194 |
| mixed | mysql | medium | 50 | off | project.list | auth-rejected | 3 | 9 | 0.61 | 1.21 | 1.21 | 4.51 | 9 | 9 |
| projects | mysql | medium | 200 | off | project.update | auth-rejected | 3 | 66 | 0.48 | 1.21 | 3.13 | 33.26 | 66 | 66 |
| mixed | mysql | medium | 200 | on | issue.groups | auth-rejected | 3 | 29 | 0.49 | 1.21 | 1.8 | 14.59 | 29 | 29 |
| comments | mysql | small | 200 | on | issue.update | auth-rejected | 3 | 144 | 0.5 | 1.2 | 1.59 | 72.3 | 144 | 144 |
| documents-api | mysql | small | 200 | on | document.detail | auth-rejected | 3 | 434 | 0.45 | 1.2 | 2.58 | 218.05 | 434 | 434 |
| realtime | mysql | small | 200 | on | issue.comment | auth-rejected | 3 | 151 | 0.51 | 1.2 | 2.08 | 76.09 | 151 | 151 |
| mixed | mysql | medium | 50 | on | loop.settings | auth-rejected | 3 | 1 | 0.68 | 1.2 | 1.2 | 0.5 | 1 | 1 |
| mixed | mysql | medium | 200 | off | document.detail | auth-rejected | 3 | 28 | 0.48 | 1.2 | 2.12 | 14.1 | 28 | 28 |
| inbox | mysql | medium | 200 | on | notifications | auth-rejected | 3 | 587 | 0.5 | 1.2 | 1.8 | 295.5 | 587 | 587 |
| api-sdk-mcp | mysql | medium | 200 | on | document.detail | auth-rejected | 3 | 104 | 0.45 | 1.2 | 1.84 | 52.4 | 104 | 104 |
| comments | sqlite | medium | 1 | off | issue.detail | ok | 2 | 1 | 1.11 | 1.2 | 1.2 | 0.5 | 0 | 0 |
| comments | sqlite | medium | 1 | on | issue.detail | ok | 1 | 1 | 1.2 | 1.2 | 1.2 | 0.5 | 0 | 0 |
| documents-api | sqlite | medium | 1 | on | sync.changes | ok | 2 | 1 | 0.84 | 1.2 | 1.2 | 0.5 | 0 | 0 |
| mixed | mysql | small | 200 | off | document.detail | auth-rejected | 3 | 20 | 0.48 | 1.19 | 1.46 | 10.05 | 20 | 20 |
| mixed | mysql | small | 200 | off | sync.changes | auth-rejected | 3 | 63 | 0.46 | 1.19 | 2.13 | 31.75 | 63 | 63 |
| issues | mysql | small | 200 | off | issue.create | auth-rejected | 3 | 29 | 0.49 | 1.19 | 2.39 | 14.57 | 29 | 29 |
| comments | mysql | small | 200 | off | issue.update | auth-rejected | 3 | 141 | 0.49 | 1.19 | 2.17 | 70.8 | 141 | 141 |
| projects | mysql | small | 200 | off | project.update | auth-rejected | 3 | 63 | 0.51 | 1.19 | 1.87 | 31.64 | 63 | 63 |
| inbox | mysql | small | 200 | off | search | auth-rejected | 3 | 60 | 0.48 | 1.19 | 4.47 | 30.16 | 60 | 60 |
| api-sdk-mcp | mysql | small | 200 | off | project.list | auth-rejected | 3 | 139 | 0.44 | 1.19 | 3.06 | 69.92 | 139 | 139 |
| mixed | mysql | small | 200 | on | issue.comment | auth-rejected | 3 | 31 | 0.52 | 1.19 | 1.6 | 15.57 | 31 | 31 |
| realtime | mysql | small | 200 | on | project.update | auth-rejected | 3 | 83 | 0.49 | 1.19 | 7.17 | 41.82 | 83 | 83 |
| search | mysql | small | 200 | on | search | auth-rejected | 3 | 755 | 0.43 | 1.19 | 1.78 | 379.28 | 755 | 755 |
| session | mysql | medium | 10 | on | project.list | auth-rejected | 3 | 4 | 1.08 | 1.19 | 1.19 | 2 | 4 | 4 |
| mixed | mysql | medium | 200 | on | account.settings | auth-rejected | 3 | 11 | 0.46 | 1.19 | 1.19 | 5.54 | 11 | 11 |
| projects | mysql | medium | 200 | on | project.detail | auth-rejected | 3 | 259 | 0.46 | 1.19 | 2.68 | 130.5 | 259 | 259 |
| projects | mysql | small | 200 | off | issue.list | auth-rejected | 3 | 179 | 0.45 | 1.18 | 2.95 | 89.91 | 179 | 179 |
| mixed | mysql | small | 200 | on | team.settings | auth-rejected | 3 | 14 | 0.49 | 1.18 | 1.18 | 7.03 | 14 | 14 |
| session | mysql | small | 200 | on | document.detail | auth-rejected | 3 | 95 | 0.44 | 1.18 | 2.04 | 47.72 | 95 | 95 |
| comments | mysql | small | 200 | on | issue.comment | auth-rejected | 3 | 345 | 0.51 | 1.18 | 1.94 | 173.85 | 345 | 345 |
| comments | mysql | small | 200 | on | search | auth-rejected | 3 | 41 | 0.46 | 1.18 | 6.08 | 20.66 | 41 | 41 |
| documents-api | mysql | small | 200 | on | document.update | auth-rejected | 3 | 190 | 0.48 | 1.18 | 3.85 | 95.5 | 190 | 190 |
| projects | mysql | small | 200 | on | project.update | auth-rejected | 3 | 64 | 0.49 | 1.18 | 5.03 | 32.16 | 64 | 64 |
| documents-api | mysql | medium | 50 | off | document.create | auth-rejected | 3 | 20 | 0.63 | 1.18 | 2.64 | 10.03 | 20 | 20 |
| mixed | mysql | medium | 200 | on | document.detail | auth-rejected | 3 | 24 | 0.5 | 1.18 | 4.11 | 12.1 | 24 | 24 |
| documents-api | mysql | small | 10 | on | issue.list | auth-rejected | 3 | 5 | 0.64 | 1.17 | 1.17 | 2.51 | 5 | 5 |
| mixed | mysql | small | 200 | off | notifications | auth-rejected | 3 | 52 | 0.45 | 1.17 | 1.49 | 26.13 | 52 | 52 |
| mixed | mysql | small | 200 | on | search | auth-rejected | 3 | 63 | 0.44 | 1.17 | 2.28 | 31.66 | 63 | 63 |
| session | mysql | small | 200 | on | project.list | auth-rejected | 3 | 89 | 0.45 | 1.17 | 2.42 | 44.81 | 89 | 89 |
| inbox | mysql | small | 200 | on | sync.changes | auth-rejected | 3 | 135 | 0.46 | 1.17 | 2.09 | 67.77 | 135 | 135 |
| issues | mysql | medium | 10 | on | issue.groups | auth-rejected | 3 | 7 | 0.92 | 1.17 | 1.17 | 3.51 | 7 | 7 |
| mixed | mysql | medium | 200 | on | project.update | auth-rejected | 3 | 7 | 0.5 | 1.17 | 1.17 | 3.53 | 7 | 7 |
| issues | mysql | medium | 200 | on | issue.create | auth-rejected | 3 | 29 | 0.51 | 1.17 | 2.31 | 14.61 | 29 | 29 |
| issues | mysql | small | 200 | off | issue.detail | auth-rejected | 3 | 284 | 0.47 | 1.16 | 1.9 | 142.63 | 284 | 284 |
| issues | mysql | small | 200 | off | search | auth-rejected | 3 | 65 | 0.45 | 1.16 | 1.43 | 32.64 | 65 | 65 |
| inbox | mysql | small | 200 | off | sync.changes | auth-rejected | 3 | 143 | 0.48 | 1.16 | 4.4 | 71.84 | 143 | 143 |
| realtime | mysql | small | 200 | off | document.update | auth-rejected | 3 | 112 | 0.49 | 1.16 | 1.65 | 56.25 | 112 | 112 |
| issues | mysql | small | 200 | on | issue.update | auth-rejected | 3 | 120 | 0.5 | 1.16 | 1.41 | 60.32 | 120 | 120 |
| comments | mysql | medium | 10 | off | search | ok | 3 | 2 | 0.97 | 1.16 | 1.16 | 1 | 2 | 0 |
| search | mysql | medium | 200 | on | sync.changes | auth-rejected | 3 | 51 | 0.47 | 1.16 | 2.08 | 25.67 | 51 | 51 |
| inbox | sqlite | medium | 1 | on | issue.detail | ok | 1 | 2 | 1.11 | 1.16 | 1.16 | 1 | 0 | 0 |
| inbox | mysql | small | 200 | off | issue.list | auth-rejected | 3 | 124 | 0.47 | 1.15 | 1.54 | 62.34 | 124 | 124 |
| issues | mysql | small | 200 | on | issue.detail | auth-rejected | 3 | 269 | 0.48 | 1.15 | 3.01 | 135.13 | 269 | 269 |
| comments | mysql | small | 200 | on | notifications | auth-rejected | 3 | 112 | 0.46 | 1.15 | 1.56 | 56.27 | 112 | 112 |
| comments | mysql | medium | 200 | off | search | auth-rejected | 3 | 44 | 0.44 | 1.15 | 1.6 | 22.16 | 44 | 44 |
| inbox | mysql | medium | 200 | off | issue.detail | auth-rejected | 3 | 105 | 0.49 | 1.15 | 1.75 | 52.88 | 105 | 105 |
| realtime | mysql | medium | 200 | on | notifications | auth-rejected | 3 | 100 | 0.48 | 1.15 | 1.72 | 50.39 | 100 | 100 |
| api-sdk-mcp | sqlite | medium | 10 | off | notifications | ok | 3 | 4 | 0.56 | 1.15 | 1.15 | 2 | 0 | 0 |
| documents-api | mysql | small | 1 | on | search | auth-rejected | 2 | 1 | 0.92 | 1.14 | 1.14 | 0.5 | 1 | 1 |
| mixed | mysql | small | 200 | off | search | auth-rejected | 3 | 52 | 0.47 | 1.14 | 2.39 | 26.13 | 52 | 52 |
| realtime | mysql | small | 200 | off | project.update | auth-rejected | 3 | 88 | 0.48 | 1.14 | 6.21 | 44.2 | 88 | 88 |
| api-sdk-mcp | mysql | small | 200 | off | document.detail | auth-rejected | 3 | 100 | 0.41 | 1.14 | 1.88 | 50.27 | 100 | 100 |
| mixed | mysql | small | 200 | on | sync.changes | auth-rejected | 3 | 60 | 0.47 | 1.14 | 2.21 | 30.15 | 60 | 60 |
| comments | mysql | small | 200 | on | issue.detail | auth-rejected | 3 | 337 | 0.47 | 1.14 | 2 | 169.31 | 337 | 337 |
| api-sdk-mcp | mysql | small | 200 | on | sync.changes | auth-rejected | 3 | 55 | 0.45 | 1.14 | 7.27 | 27.65 | 55 | 55 |
| api-sdk-mcp | mysql | medium | 200 | off | search | auth-rejected | 3 | 126 | 0.47 | 1.14 | 2.89 | 63.47 | 126 | 126 |
| mixed | mysql | medium | 200 | on | issue.list | auth-rejected | 3 | 213 | 0.48 | 1.14 | 1.62 | 107.37 | 213 | 213 |
| mixed | mysql | medium | 200 | on | issue.update | auth-rejected | 3 | 71 | 0.53 | 1.14 | 2.02 | 35.73 | 71 | 71 |
| mixed | mysql | medium | 200 | on | search | auth-rejected | 3 | 51 | 0.47 | 1.14 | 1.43 | 25.7 | 51 | 51 |
| api-sdk-mcp | mysql | medium | 200 | on | issue.detail | auth-rejected | 3 | 109 | 0.47 | 1.14 | 1.91 | 54.92 | 109 | 109 |
| api-sdk-mcp | mysql | medium | 200 | on | issue.list | auth-rejected | 3 | 208 | 0.46 | 1.14 | 1.83 | 104.75 | 208 | 208 |
| projects | sqlite | small | 10 | off | issue.detail | ok | 3 | 1 | 1.05 | 1.14 | 1.14 | 0.5 | 0 | 0 |
| api-sdk-mcp | sqlite | small | 10 | on | notifications | ok | 3 | 3 | 0.79 | 1.14 | 1.14 | 1.5 | 0 | 0 |
| integrations | sqlite | medium | 1 | off | notifications | ok | 1 | 2 | 0.62 | 1.14 | 1.14 | 1 | 0 | 0 |
| realtime | mysql | small | 50 | off | document.update | auth-rejected | 3 | 26 | 0.54 | 1.13 | 1.22 | 13.04 | 26 | 26 |
| mixed | mysql | small | 200 | off | project.list | auth-rejected | 3 | 25 | 0.42 | 1.13 | 1.49 | 12.56 | 25 | 25 |
| issues | mysql | small | 200 | off | issue.comment | auth-rejected | 3 | 49 | 0.51 | 1.13 | 1.98 | 24.61 | 49 | 49 |
| issues | mysql | small | 200 | off | sync.changes | auth-rejected | 3 | 57 | 0.47 | 1.13 | 1.91 | 28.63 | 57 | 57 |
| comments | mysql | small | 200 | off | search | auth-rejected | 3 | 49 | 0.46 | 1.13 | 1.51 | 24.6 | 49 | 49 |
| mixed | mysql | medium | 50 | off | loop.settings | auth-rejected | 3 | 3 | 0.72 | 1.13 | 1.13 | 1.5 | 3 | 3 |
| mixed | mysql | medium | 200 | off | project.list | auth-rejected | 3 | 26 | 0.45 | 1.13 | 1.16 | 13.1 | 26 | 26 |
| api-sdk-mcp | mysql | medium | 200 | off | notifications | auth-rejected | 3 | 108 | 0.45 | 1.13 | 1.65 | 54.4 | 108 | 108 |
| api-sdk-mcp | mysql | medium | 200 | off | project.list | auth-rejected | 3 | 142 | 0.45 | 1.13 | 2.04 | 71.52 | 142 | 142 |
| projects | mysql | medium | 200 | on | issue.list | auth-rejected | 3 | 181 | 0.48 | 1.13 | 5.07 | 91.12 | 181 | 181 |
| search | mysql | medium | 200 | on | notifications | auth-rejected | 3 | 61 | 0.45 | 1.13 | 4.04 | 30.7 | 61 | 61 |
| api-sdk-mcp | mysql | medium | 200 | on | notifications | auth-rejected | 3 | 98 | 0.46 | 1.13 | 2.4 | 49.35 | 98 | 98 |
| api-sdk-mcp | sqlite | medium | 1 | on | notifications | ok | 2 | 1 | 1.13 | 1.13 | 1.13 | 0.5 | 0 | 0 |
| session | mysql | small | 200 | off | issue.list | auth-rejected | 3 | 181 | 0.46 | 1.12 | 1.86 | 90.97 | 181 | 181 |
| inbox | mysql | small | 200 | off | notifications | auth-rejected | 3 | 592 | 0.46 | 1.12 | 1.73 | 297.41 | 592 | 592 |
| realtime | mysql | small | 200 | off | issue.update | auth-rejected | 3 | 255 | 0.49 | 1.12 | 1.52 | 128.07 | 255 | 255 |
| mixed | mysql | small | 200 | on | account.settings | auth-rejected | 3 | 11 | 0.39 | 1.12 | 1.12 | 5.53 | 11 | 11 |
| search | mysql | small | 200 | on | document.detail | auth-rejected | 3 | 112 | 0.45 | 1.12 | 1.94 | 56.27 | 112 | 112 |
| projects | mysql | medium | 200 | off | notifications | auth-rejected | 3 | 76 | 0.45 | 1.12 | 2.2 | 38.64 | 76 | 76 |
| projects | mysql | medium | 200 | off | project.detail | auth-rejected | 3 | 269 | 0.47 | 1.12 | 2.04 | 136.77 | 269 | 269 |
| comments | mysql | medium | 200 | on | notifications | auth-rejected | 3 | 119 | 0.47 | 1.12 | 1.81 | 59.96 | 119 | 119 |
| documents-api | mysql | small | 10 | on | issue.detail | auth-rejected | 3 | 3 | 0.62 | 1.11 | 1.11 | 1.5 | 3 | 3 |
| realtime | mysql | small | 200 | off | issue.detail | auth-rejected | 3 | 275 | 0.47 | 1.11 | 1.76 | 138.12 | 275 | 275 |
| issues | mysql | small | 200 | on | sync.changes | auth-rejected | 3 | 62 | 0.45 | 1.11 | 6.31 | 31.14 | 62 | 62 |
| projects | mysql | small | 200 | on | issue.list | auth-rejected | 3 | 169 | 0.46 | 1.11 | 1.89 | 84.93 | 169 | 169 |
| issues | mysql | medium | 10 | on | search | auth-rejected | 3 | 3 | 0.82 | 1.11 | 1.11 | 1.5 | 3 | 3 |
| projects | mysql | medium | 200 | off | search | auth-rejected | 3 | 64 | 0.45 | 1.11 | 2.28 | 32.2 | 64 | 64 |
| api-sdk-mcp | mysql | medium | 200 | off | issue.list | auth-rejected | 3 | 196 | 0.45 | 1.11 | 2.36 | 98.72 | 196 | 196 |
| mixed | mysql | medium | 200 | on | issue.detail | auth-rejected | 3 | 271 | 0.48 | 1.11 | 2.28 | 136.58 | 271 | 271 |
| issues | mysql | medium | 200 | on | issue.history | auth-rejected | 3 | 75 | 0.48 | 1.11 | 1.91 | 37.8 | 75 | 75 |
| issues | mysql | medium | 200 | on | sync.changes | auth-rejected | 3 | 49 | 0.5 | 1.11 | 2.72 | 24.67 | 49 | 49 |
| comments | mysql | medium | 200 | on | search | auth-rejected | 3 | 48 | 0.47 | 1.11 | 1.28 | 24.18 | 48 | 48 |
| api-sdk-mcp | mysql | medium | 200 | on | search | auth-rejected | 3 | 137 | 0.46 | 1.11 | 2.76 | 68.96 | 137 | 137 |
| mixed | sqlite | medium | 10 | on | loop.settings | ok | 1 | 1 | 1.11 | 1.11 | 1.11 | 0.5 | 0 | 0 |
| session | mysql | small | 50 | on | document.detail | auth-rejected | 3 | 20 | 0.56 | 1.1 | 1.18 | 10.03 | 20 | 20 |
| issues | mysql | small | 200 | off | issue.list | auth-rejected | 3 | 267 | 0.47 | 1.1 | 2.3 | 134.18 | 267 | 267 |
| projects | mysql | small | 200 | off | search | auth-rejected | 3 | 61 | 0.47 | 1.1 | 1.46 | 30.66 | 61 | 61 |
| issues | mysql | small | 200 | on | issue.list | auth-rejected | 3 | 262 | 0.44 | 1.1 | 2.56 | 131.61 | 262 | 262 |
| documents-api | mysql | small | 200 | on | search | auth-rejected | 3 | 98 | 0.46 | 1.1 | 5.77 | 49.24 | 98 | 98 |
| mixed | mysql | medium | 200 | off | issue.list | auth-rejected | 3 | 229 | 0.46 | 1.1 | 1.93 | 115.21 | 229 | 229 |
| realtime | mysql | medium | 200 | off | project.update | auth-rejected | 3 | 81 | 0.48 | 1.1 | 1.94 | 40.77 | 81 | 81 |
| api-sdk-mcp | mysql | medium | 200 | off | issue.detail | auth-rejected | 3 | 99 | 0.49 | 1.1 | 1.55 | 49.83 | 99 | 99 |
| projects | mysql | medium | 200 | on | project.update | auth-rejected | 3 | 66 | 0.53 | 1.1 | 1.66 | 33.22 | 66 | 66 |
| documents-api | mysql | small | 200 | off | document.update | auth-rejected | 3 | 207 | 0.48 | 1.09 | 2.02 | 104.03 | 207 | 207 |
| mixed | mysql | medium | 10 | on | admin.oauth-apps | auth-rejected | 1 | 1 | 1.09 | 1.09 | 1.09 | 0.5 | 1 | 1 |
| integrations | mysql | medium | 10 | on | workflow.run | auth-rejected | 3 | 2 | 0.77 | 1.09 | 1.09 | 1 | 2 | 2 |
| projects | mysql | medium | 200 | off | issue.groups | auth-rejected | 3 | 145 | 0.49 | 1.09 | 1.49 | 72.96 | 145 | 145 |
| api-sdk-mcp | mysql | medium | 200 | on | sync.changes | auth-rejected | 3 | 60 | 0.49 | 1.09 | 2.2 | 30.23 | 60 | 60 |
| realtime | sqlite | medium | 1 | on | issue.detail | ok | 1 | 1 | 1.09 | 1.09 | 1.09 | 0.5 | 0 | 0 |
| issues | sqlite | medium | 10 | on | sync.changes | ok | 3 | 3 | 0.9 | 1.09 | 1.09 | 1.5 | 0 | 0 |
| documents-api | mysql | small | 1 | off | issue.list | auth-rejected | 1 | 1 | 1.08 | 1.08 | 1.08 | 0.5 | 1 | 1 |
| mixed | mysql | small | 200 | off | issue.detail | auth-rejected | 3 | 275 | 0.47 | 1.08 | 1.71 | 138.2 | 275 | 275 |
| projects | mysql | small | 200 | on | project.list | auth-rejected | 3 | 261 | 0.44 | 1.08 | 3.26 | 131.17 | 261 | 261 |
| inbox | mysql | small | 200 | on | notifications | auth-rejected | 3 | 586 | 0.45 | 1.08 | 1.78 | 294.48 | 586 | 586 |
| search | mysql | small | 200 | on | sync.changes | auth-rejected | 3 | 48 | 0.47 | 1.08 | 1.28 | 24.12 | 48 | 48 |
| mixed | mysql | medium | 10 | on | notifications | auth-rejected | 3 | 3 | 1.07 | 1.08 | 1.08 | 1.5 | 3 | 3 |
| mixed | mysql | medium | 10 | on | issue.history | auth-rejected | 2 | 2 | 0.72 | 1.08 | 1.08 | 1 | 2 | 2 |
| api-sdk-mcp | mysql | medium | 200 | off | document.detail | auth-rejected | 3 | 105 | 0.48 | 1.08 | 1.46 | 52.88 | 105 | 105 |
| mixed | mysql | medium | 200 | on | issue.comment | auth-rejected | 3 | 26 | 0.53 | 1.08 | 2.28 | 13.1 | 26 | 26 |
| comments | mysql | medium | 200 | on | issue.update | auth-rejected | 3 | 123 | 0.51 | 1.08 | 2.18 | 61.94 | 123 | 123 |
| api-sdk-mcp | sqlite | medium | 1 | on | issue.detail | ok | 1 | 1 | 1.08 | 1.08 | 1.08 | 0.5 | 0 | 0 |
| mixed | mysql | small | 200 | off | issue.comment | auth-rejected | 3 | 24 | 0.53 | 1.07 | 1.48 | 12.06 | 24 | 24 |
| search | mysql | small | 200 | off | document.detail | auth-rejected | 3 | 122 | 0.46 | 1.07 | 1.7 | 61.26 | 122 | 122 |
| issues | mysql | small | 200 | on | issue.groups | auth-rejected | 3 | 95 | 0.47 | 1.07 | 1.8 | 47.76 | 95 | 95 |
| issues | mysql | medium | 10 | on | issue.comment | auth-rejected | 3 | 3 | 0.91 | 1.07 | 1.07 | 1.5 | 3 | 3 |
| mixed | mysql | medium | 200 | off | search | auth-rejected | 3 | 50 | 0.45 | 1.07 | 2.63 | 25.18 | 50 | 50 |
| api-sdk-mcp | sqlite | medium | 1 | off | notifications | ok | 1 | 1 | 1.07 | 1.07 | 1.07 | 0.5 | 0 | 0 |
| inbox | sqlite | medium | 1 | on | notifications | ok | 3 | 2 | 0.92 | 1.07 | 1.07 | 1 | 0 | 0 |
| documents-api | mysql | small | 50 | off | document.create | auth-rejected | 3 | 18 | 0.54 | 1.06 | 1.18 | 9.02 | 18 | 18 |
| mixed | mysql | small | 50 | on | project.list | auth-rejected | 3 | 7 | 0.53 | 1.06 | 1.06 | 3.5 | 7 | 7 |
| projects | mysql | small | 200 | off | notifications | auth-rejected | 3 | 86 | 0.45 | 1.06 | 2.88 | 43.2 | 86 | 86 |
| projects | mysql | small | 200 | off | project.list | auth-rejected | 3 | 268 | 0.44 | 1.06 | 1.89 | 134.64 | 268 | 268 |
| mixed | mysql | small | 200 | on | loop.list | auth-rejected | 3 | 20 | 0.44 | 1.06 | 1.06 | 10.05 | 20 | 20 |
| comments | mysql | small | 200 | on | sync.changes | auth-rejected | 3 | 92 | 0.47 | 1.06 | 2.7 | 46.19 | 92 | 92 |
| documents-api | mysql | small | 200 | on | issue.detail | auth-rejected | 3 | 61 | 0.47 | 1.06 | 2.08 | 30.63 | 61 | 61 |
| inbox | mysql | small | 200 | on | issue.detail | auth-rejected | 3 | 124 | 0.48 | 1.06 | 1.84 | 62.31 | 124 | 124 |
| projects | mysql | medium | 10 | on | issue.detail | auth-rejected | 1 | 3 | 0.83 | 1.06 | 1.06 | 1.5 | 3 | 3 |
| mixed | mysql | medium | 50 | on | issue.create | auth-rejected | 3 | 2 | 1.01 | 1.06 | 1.06 | 1 | 2 | 2 |
| mixed | mysql | medium | 200 | off | issue.create | auth-rejected | 3 | 11 | 0.51 | 1.06 | 1.06 | 5.54 | 11 | 11 |
| search | mysql | medium | 200 | on | search | auth-rejected | 3 | 731 | 0.45 | 1.06 | 1.75 | 367.93 | 731 | 731 |
| api-sdk-mcp | mysql | medium | 200 | on | project.list | auth-rejected | 3 | 107 | 0.42 | 1.06 | 1.24 | 53.92 | 107 | 107 |
| documents-api | mysql | small | 1 | off | search | auth-rejected | 1 | 1 | 1.05 | 1.05 | 1.05 | 0.5 | 1 | 1 |
| session | mysql | small | 200 | off | document.detail | auth-rejected | 3 | 84 | 0.48 | 1.05 | 1.83 | 42.22 | 84 | 84 |
| realtime | mysql | small | 200 | off | notifications | auth-rejected | 3 | 111 | 0.45 | 1.05 | 1.22 | 55.76 | 111 | 111 |
| api-sdk-mcp | mysql | small | 200 | off | notifications | auth-rejected | 3 | 100 | 0.43 | 1.05 | 1.66 | 50.27 | 100 | 100 |
| mixed | mysql | small | 200 | on | document.update | auth-rejected | 3 | 12 | 0.51 | 1.05 | 1.05 | 6.03 | 12 | 12 |
| api-sdk-mcp | mysql | small | 200 | on | issue.detail | auth-rejected | 3 | 107 | 0.43 | 1.05 | 2.93 | 53.78 | 107 | 107 |
| api-sdk-mcp | mysql | small | 200 | on | search | auth-rejected | 3 | 137 | 0.45 | 1.05 | 1.81 | 68.86 | 137 | 137 |
| session | mysql | medium | 50 | off | search | auth-rejected | 3 | 6 | 0.55 | 1.05 | 1.05 | 3.01 | 6 | 6 |
| mixed | mysql | medium | 50 | on | issue.comment | auth-rejected | 3 | 10 | 0.66 | 1.05 | 1.05 | 5.02 | 10 | 10 |
| projects | mysql | medium | 200 | off | project.list | auth-rejected | 3 | 279 | 0.45 | 1.05 | 1.93 | 140.59 | 279 | 279 |
| issues | mysql | medium | 200 | on | issue.comment | auth-rejected | 3 | 39 | 0.56 | 1.05 | 1.13 | 19.64 | 39 | 39 |
| issues | mysql | small | 200 | off | issue.groups | auth-rejected | 3 | 107 | 0.47 | 1.04 | 1.55 | 53.75 | 107 | 107 |
| issues | mysql | small | 200 | off | issue.update | auth-rejected | 3 | 106 | 0.48 | 1.04 | 1.33 | 53.25 | 106 | 106 |
| mixed | mysql | medium | 50 | off | team.settings | auth-rejected | 3 | 3 | 0.68 | 1.04 | 1.04 | 1.5 | 3 | 3 |
| integrations | mysql | medium | 50 | off | workflow.runs | auth-rejected | 3 | 66 | 0.56 | 1.04 | 1.43 | 33.13 | 66 | 66 |
| projects | mysql | medium | 200 | off | issue.list | auth-rejected | 3 | 172 | 0.46 | 1.04 | 1.6 | 86.67 | 172 | 172 |
| inbox | mysql | medium | 200 | off | search | auth-rejected | 3 | 53 | 0.47 | 1.04 | 1.43 | 26.69 | 53 | 53 |
| projects | mysql | medium | 200 | on | issue.groups | auth-rejected | 3 | 149 | 0.5 | 1.04 | 2.44 | 75 | 149 | 149 |
| projects | mysql | medium | 200 | on | search | auth-rejected | 3 | 65 | 0.46 | 1.04 | 3.43 | 32.72 | 65 | 65 |
| mixed | mysql | small | 200 | on | issue.list | auth-rejected | 3 | 198 | 0.45 | 1.03 | 1.82 | 99.45 | 198 | 198 |
| projects | mysql | small | 200 | on | issue.detail | auth-rejected | 3 | 21 | 0.47 | 1.03 | 1.18 | 10.55 | 21 | 21 |
| projects | mysql | medium | 10 | on | notifications | auth-rejected | 2 | 3 | 0.96 | 1.03 | 1.03 | 1.5 | 3 | 3 |
| projects | mysql | medium | 200 | on | notifications | auth-rejected | 3 | 93 | 0.48 | 1.03 | 2.33 | 46.81 | 93 | 93 |
| inbox | sqlite | medium | 1 | off | issue.detail | ok | 2 | 2 | 1.02 | 1.03 | 1.03 | 1 | 0 | 0 |
| inbox | sqlite | medium | 1 | off | notifications | ok | 3 | 2 | 0.77 | 1.03 | 1.03 | 1 | 0 | 0 |
| session | mysql | small | 200 | off | project.list | auth-rejected | 3 | 99 | 0.45 | 1.02 | 2.25 | 49.81 | 99 | 99 |
| realtime | mysql | small | 200 | off | sync.changes | auth-rejected | 3 | 86 | 0.46 | 1.02 | 1.22 | 43.19 | 86 | 86 |
| inbox | mysql | small | 200 | on | issue.list | auth-rejected | 3 | 120 | 0.45 | 1.02 | 1.66 | 60.24 | 120 | 120 |
| api-sdk-mcp | mysql | small | 200 | on | notifications | auth-rejected | 3 | 122 | 0.44 | 1.02 | 1.72 | 61.28 | 122 | 122 |
| projects | mysql | medium | 200 | on | project.list | auth-rejected | 3 | 270 | 0.46 | 1.02 | 1.73 | 136.04 | 270 | 270 |
| search | sqlite | small | 10 | on | notifications | ok | 3 | 3 | 0.67 | 1.02 | 1.02 | 1.5 | 0 | 0 |
| inbox | sqlite | medium | 1 | off | sync.changes | ok | 3 | 2 | 0.97 | 1.02 | 1.02 | 1 | 0 | 0 |
| mixed | mysql | small | 200 | on | project.update | auth-rejected | 3 | 8 | 0.49 | 1.01 | 1.01 | 4.02 | 8 | 8 |
| inbox | mysql | small | 200 | on | search | auth-rejected | 3 | 63 | 0.45 | 1.01 | 1.95 | 31.66 | 63 | 63 |
| search | mysql | medium | 200 | on | issue.list | auth-rejected | 3 | 110 | 0.45 | 1.01 | 1.27 | 55.37 | 110 | 110 |
| session | sqlite | small | 10 | off | notifications | ok | 3 | 7 | 0.7 | 1.01 | 1.01 | 3.5 | 0 | 0 |
| api-sdk-mcp | mysql | small | 200 | on | issue.list | auth-rejected | 3 | 192 | 0.36 | 1 | 1.98 | 96.44 | 192 | 192 |
| integrations | mysql | medium | 50 | on | workflow.runs | auth-rejected | 3 | 75 | 0.61 | 1 | 1.36 | 37.63 | 75 | 75 |
| mixed | mysql | medium | 200 | off | loop.settings | auth-rejected | 3 | 8 | 0.35 | 1 | 1 | 4.02 | 8 | 8 |
| mixed | mysql | small | 200 | off | issue.history | auth-rejected | 3 | 48 | 0.5 | 0.99 | 1.23 | 24.12 | 48 | 48 |
| issues | mysql | small | 200 | off | issue.history | auth-rejected | 3 | 63 | 0.5 | 0.99 | 1.97 | 31.65 | 63 | 63 |
| projects | mysql | small | 200 | off | issue.detail | auth-rejected | 3 | 20 | 0.49 | 0.99 | 0.99 | 10.05 | 20 | 20 |
| issues | mysql | small | 200 | on | search | auth-rejected | 3 | 62 | 0.45 | 0.99 | 2.91 | 31.14 | 62 | 62 |
| api-sdk-mcp | mysql | small | 200 | on | project.list | auth-rejected | 3 | 125 | 0.44 | 0.99 | 1.29 | 62.79 | 125 | 125 |
| mixed | mysql | medium | 50 | off | loop.settings.update | auth-rejected | 2 | 1 | 0.99 | 0.99 | 0.99 | 0.5 | 1 | 1 |
| issues | mysql | small | 200 | on | issue.comment | auth-rejected | 3 | 60 | 0.51 | 0.98 | 1.92 | 30.16 | 60 | 60 |
| integrations | mysql | medium | 50 | off | workflow.run | auth-rejected | 3 | 8 | 0.66 | 0.98 | 0.98 | 4.02 | 8 | 8 |
| api-sdk-mcp | mysql | small | 200 | on | document.detail | auth-rejected | 3 | 100 | 0.45 | 0.97 | 3.38 | 50.23 | 100 | 100 |
| session | mysql | medium | 10 | on | search | auth-rejected | 3 | 1 | 0.83 | 0.97 | 0.97 | 0.5 | 1 | 1 |
| integrations | mysql | medium | 50 | off | admin.webhooks | auth-rejected | 3 | 72 | 0.56 | 0.97 | 1.12 | 36.14 | 72 | 72 |
| mixed | mysql | medium | 200 | on | notifications | auth-rejected | 3 | 52 | 0.46 | 0.97 | 2.06 | 26.21 | 52 | 52 |
| mixed | mysql | small | 50 | on | issue.create | auth-rejected | 3 | 2 | 0.58 | 0.96 | 0.96 | 1 | 2 | 2 |
| mixed | mysql | small | 200 | off | document.update | auth-rejected | 3 | 11 | 0.51 | 0.96 | 0.96 | 5.54 | 11 | 11 |
| mixed | mysql | small | 200 | off | team.settings | auth-rejected | 3 | 14 | 0.47 | 0.96 | 0.96 | 7.04 | 14 | 14 |
| mixed | mysql | medium | 10 | on | admin.webhooks | auth-rejected | 1 | 2 | 0.79 | 0.96 | 0.96 | 1.01 | 2 | 2 |
| integrations | mysql | medium | 50 | on | admin.webhooks | auth-rejected | 3 | 69 | 0.58 | 0.96 | 1.24 | 34.62 | 69 | 69 |
| inbox | sqlite | medium | 10 | off | issue.detail | ok | 3 | 4 | 0.77 | 0.96 | 0.96 | 2 | 1 | 0 |
| mixed | mysql | small | 200 | off | project.update | auth-rejected | 3 | 13 | 0.51 | 0.95 | 0.95 | 6.53 | 13 | 13 |
| mixed | mysql | medium | 200 | off | issue.comment | auth-rejected | 3 | 32 | 0.49 | 0.95 | 1.11 | 16.1 | 32 | 32 |
| mixed | mysql | medium | 200 | on | project.list | auth-rejected | 3 | 30 | 0.46 | 0.95 | 1.17 | 15.12 | 30 | 30 |
| inbox | sqlite | medium | 10 | on | notifications | ok | 3 | 26 | 0.68 | 0.95 | 0.95 | 13.01 | 0 | 0 |
| integrations | mysql | medium | 50 | off | issue.detail | auth-rejected | 3 | 3 | 0.67 | 0.94 | 0.94 | 1.51 | 3 | 3 |
| mixed | mysql | medium | 50 | on | project.list | auth-rejected | 3 | 10 | 0.57 | 0.94 | 0.94 | 5.02 | 10 | 10 |
| mixed | mysql | medium | 50 | on | project.update | auth-rejected | 3 | 2 | 0.5 | 0.94 | 0.94 | 1 | 2 | 2 |
| realtime | sqlite | medium | 1 | on | notifications | ok | 1 | 1 | 0.94 | 0.94 | 0.94 | 0.5 | 0 | 0 |
| session | mysql | small | burst | off | search | auth-rejected | 3 | 1466 | 0.19 | 0.93 | 2.17 | 738.04 | 1466 | 1466 |
| api-sdk-mcp | sqlite | medium | 1 | off | issue.detail | ok | 2 | 1 | 0.93 | 0.93 | 0.93 | 0.5 | 0 | 0 |
| mixed | mysql | small | 200 | off | project.detail | auth-rejected | 3 | 21 | 0.45 | 0.92 | 1.82 | 10.55 | 21 | 21 |
| mixed | mysql | small | 200 | on | issue.groups | auth-rejected | 3 | 30 | 0.47 | 0.92 | 1.69 | 15.07 | 30 | 30 |
| session | mysql | small | burst | off | issue.list | auth-rejected | 3 | 11038 | 0.19 | 0.92 | 2.24 | 5560.93 | 11038 | 11038 |
| session | mysql | small | burst | off | notifications | auth-rejected | 3 | 8618 | 0.19 | 0.92 | 2.11 | 4341.74 | 8618 | 8618 |
| session | mysql | small | burst | off | project.list | auth-rejected | 3 | 5706 | 0.18 | 0.92 | 2.18 | 2874.68 | 5706 | 5706 |
| session | mysql | small | burst | off | document.detail | auth-rejected | 3 | 5814 | 0.19 | 0.91 | 2.16 | 2929.09 | 5814 | 5814 |
| mixed | mysql | medium | 200 | on | project.detail | auth-rejected | 3 | 24 | 0.45 | 0.91 | 1.35 | 12.08 | 24 | 24 |
| search | sqlite | small | 10 | off | sync.changes | ok | 2 | 1 | 0.91 | 0.91 | 0.91 | 0.5 | 0 | 0 |
| mixed | mysql | medium | 50 | off | view.create | auth-rejected | 2 | 1 | 0.79 | 0.9 | 0.9 | 0.5 | 1 | 1 |
| documents-api | mysql | medium | 200 | off | document.create | auth-rejected | 3 | 74 | 0.45 | 0.9 | 2.69 | 37.24 | 74 | 74 |
| mixed | sqlite | medium | 50 | on | admin.api-keys | ok | 1 | 1 | 0.88 | 0.88 | 0.88 | 0.5 | 0 | 0 |
| documents-api | mysql | small | 10 | off | issue.detail | auth-rejected | 3 | 3 | 0.65 | 0.87 | 0.87 | 1.5 | 3 | 3 |
| comments | sqlite | medium | 1 | on | notifications | ok | 1 | 1 | 0.87 | 0.87 | 0.87 | 0.5 | 0 | 0 |
| integrations | sqlite | medium | 1 | on | notifications | ok | 1 | 1 | 0.87 | 0.87 | 0.87 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | 10 | on | account.settings | ok | 1 | 1 | 0.87 | 0.87 | 0.87 | 0.5 | 0 | 0 |
| mixed | mysql | small | 200 | on | document.detail | auth-rejected | 3 | 25 | 0.45 | 0.85 | 1.17 | 12.56 | 25 | 25 |
| mixed | mysql | medium | 10 | on | loop.list | auth-rejected | 1 | 1 | 0.85 | 0.85 | 0.85 | 0.5 | 1 | 1 |
| mixed | mysql | medium | 10 | on | account.settings | auth-rejected | 2 | 1 | 0.7 | 0.84 | 0.84 | 0.5 | 1 | 1 |
| mixed | mysql | medium | 200 | on | document.update | auth-rejected | 3 | 9 | 0.46 | 0.84 | 0.84 | 4.54 | 9 | 9 |
| mixed | mysql | medium | 10 | on | search | auth-rejected | 2 | 1 | 0.78 | 0.83 | 0.83 | 0.5 | 1 | 1 |
| mixed | sqlite | medium | 10 | on | loop.list | ok | 2 | 1 | 0.83 | 0.83 | 0.83 | 0.5 | 0 | 0 |
| integrations | mysql | small | 50 | off | workflow.run | auth-rejected | 3 | 13 | 0.56 | 0.82 | 0.82 | 6.52 | 13 | 13 |
| projects | mysql | medium | 50 | on | issue.detail | auth-rejected | 3 | 4 | 0.67 | 0.82 | 0.82 | 2.01 | 4 | 4 |
| session | mysql | medium | burst | off | search | auth-rejected | 3 | 1411 | 0.17 | 0.82 | 1.97 | 711.93 | 1411 | 1411 |
| api-sdk-mcp | sqlite | small | 1 | off | notifications | ok | 1 | 1 | 0.82 | 0.82 | 0.82 | 0.5 | 0 | 0 |
| mixed | sqlite | medium | 10 | off | loop.list | ok | 1 | 1 | 0.82 | 0.82 | 0.82 | 0.5 | 0 | 0 |
| mixed | mysql | medium | 10 | on | document.create | auth-rejected | 1 | 1 | 0.81 | 0.81 | 0.81 | 0.5 | 1 | 1 |
| documents-api | mysql | medium | 10 | on | issue.detail | auth-rejected | 3 | 2 | 0.77 | 0.81 | 0.81 | 1 | 2 | 2 |
| documents-api | mysql | small | 1 | on | sync.changes | auth-rejected | 2 | 1 | 0.8 | 0.8 | 0.8 | 0.5 | 1 | 1 |
| session | mysql | medium | burst | off | notifications | auth-rejected | 3 | 8920 | 0.18 | 0.8 | 1.83 | 4500.14 | 8920 | 8920 |
| session | mysql | medium | burst | off | project.list | auth-rejected | 3 | 5947 | 0.17 | 0.8 | 1.89 | 3000.26 | 5947 | 5947 |
| mixed | mysql | medium | 10 | on | project.detail | auth-rejected | 3 | 3 | 0.73 | 0.78 | 0.78 | 1.5 | 3 | 3 |
| issues | mysql | medium | 10 | on | issue.create | auth-rejected | 3 | 1 | 0.7 | 0.78 | 0.78 | 0.5 | 1 | 1 |
| mixed | mysql | medium | 200 | on | admin.api-keys | auth-rejected | 3 | 7 | 0.49 | 0.78 | 0.78 | 3.53 | 7 | 7 |
| documents-api | mysql | small | 1 | on | document.update | auth-rejected | 2 | 1 | 0.77 | 0.77 | 0.77 | 0.5 | 1 | 1 |
| integrations | mysql | small | 50 | on | admin.webhooks | auth-rejected | 3 | 73 | 0.51 | 0.77 | 2.05 | 36.57 | 73 | 73 |
| mixed | mysql | small | 200 | on | admin.oauth-apps | auth-rejected | 3 | 9 | 0.45 | 0.77 | 0.77 | 4.52 | 9 | 9 |
| documents-api | mysql | small | 200 | on | document.create | auth-rejected | 3 | 73 | 0.45 | 0.77 | 1.21 | 36.68 | 73 | 73 |
| search | mysql | medium | 10 | on | sync.changes | auth-rejected | 3 | 2 | 0.62 | 0.77 | 0.77 | 1 | 2 | 2 |
| mixed | mysql | medium | 200 | on | admin.oauth-apps | auth-rejected | 3 | 8 | 0.47 | 0.77 | 0.77 | 4.03 | 8 | 8 |
| session | mysql | medium | burst | off | document.detail | auth-rejected | 3 | 6004 | 0.18 | 0.77 | 1.87 | 3029.02 | 6004 | 6004 |
| session | mysql | medium | burst | off | issue.list | auth-rejected | 3 | 11139 | 0.17 | 0.77 | 1.97 | 5618.76 | 11139 | 11139 |
| mixed | mysql | medium | 50 | on | view.create | auth-rejected | 3 | 1 | 0.73 | 0.76 | 0.76 | 0.5 | 1 | 1 |
| integrations | mysql | small | 50 | on | issue.detail | auth-rejected | 3 | 4 | 0.66 | 0.75 | 0.75 | 2 | 4 | 4 |
| mixed | sqlite | small | 10 | on | admin.api-keys | ok | 1 | 1 | 0.75 | 0.75 | 0.75 | 0.5 | 0 | 0 |
| realtime | sqlite | medium | 1 | off | notifications | ok | 1 | 1 | 0.75 | 0.75 | 0.75 | 0.5 | 0 | 0 |
| mixed | mysql | medium | 50 | off | loop.list | auth-rejected | 2 | 4 | 0.47 | 0.74 | 0.74 | 2.01 | 4 | 4 |
| mixed | mysql | medium | 50 | on | issue.delete.create | auth-rejected | 3 | 1 | 0.72 | 0.74 | 0.74 | 0.5 | 1 | 1 |
| integrations | mysql | medium | 200 | on | workflow.run | auth-rejected | 3 | 42 | 0.43 | 0.74 | 1.3 | 21.16 | 42 | 42 |
| projects | sqlite | medium | 1 | on | notifications | ok | 2 | 1 | 0.74 | 0.74 | 0.74 | 0.5 | 0 | 0 |
| integrations | mysql | small | 50 | on | workflow.runs | auth-rejected | 3 | 70 | 0.52 | 0.73 | 2.54 | 35.09 | 70 | 70 |
| issues | mysql | small | 200 | on | issue.create | auth-rejected | 3 | 31 | 0.44 | 0.73 | 1.15 | 15.57 | 31 | 31 |
| comments | sqlite | medium | 10 | on | notifications | ok | 3 | 4 | 0.61 | 0.73 | 0.73 | 2 | 0 | 0 |
| mixed | mysql | small | 50 | on | apikey.create | auth-rejected | 3 | 1 | 0.64 | 0.72 | 0.72 | 0.5 | 1 | 1 |
| mixed | mysql | medium | 200 | off | admin.oauth-apps | auth-rejected | 3 | 6 | 0.34 | 0.72 | 0.72 | 3.02 | 6 | 6 |
| comments | sqlite | medium | 1 | off | notifications | ok | 1 | 1 | 0.72 | 0.72 | 0.72 | 0.5 | 0 | 0 |
| mixed | mysql | small | 50 | on | loop.settings.update | auth-rejected | 1 | 2 | 0.69 | 0.71 | 0.71 | 1 | 2 | 2 |
| integrations | mysql | small | 50 | on | workflow.run | auth-rejected | 3 | 9 | 0.57 | 0.71 | 0.71 | 4.51 | 9 | 9 |
| mixed | mysql | small | 50 | on | loop.settings | auth-rejected | 2 | 3 | 0.63 | 0.7 | 0.7 | 1.5 | 3 | 3 |
| mixed | mysql | medium | 50 | off | document.update | auth-rejected | 3 | 3 | 0.57 | 0.7 | 0.7 | 1.51 | 3 | 3 |
| mixed | mysql | medium | 50 | on | account.settings | auth-rejected | 3 | 3 | 0.58 | 0.7 | 0.7 | 1.51 | 3 | 3 |
| mixed | mysql | medium | 200 | off | document.update | auth-rejected | 3 | 6 | 0.34 | 0.7 | 0.7 | 3.02 | 6 | 6 |
| mixed | mysql | medium | 200 | on | loop.settings | auth-rejected | 3 | 9 | 0.46 | 0.7 | 0.7 | 4.54 | 9 | 9 |
| projects | sqlite | medium | 10 | on | issue.detail | ok | 1 | 1 | 0.7 | 0.7 | 0.7 | 0.5 | 1 | 0 |
| mixed | mysql | small | 50 | on | project.update | auth-rejected | 3 | 2 | 0.57 | 0.69 | 0.69 | 1 | 2 | 2 |
| mixed | mysql | small | 50 | on | team.settings | auth-rejected | 3 | 1 | 0.51 | 0.69 | 0.69 | 0.5 | 1 | 1 |
| mixed | mysql | medium | 50 | on | label.create | auth-rejected | 1 | 1 | 0.69 | 0.69 | 0.69 | 0.5 | 1 | 1 |
| issues | mysql | medium | 200 | off | issue.delete.create | auth-rejected | 3 | 30 | 0.48 | 0.69 | 0.84 | 15.1 | 30 | 30 |
| integrations | mysql | medium | 200 | off | workflow.run | auth-rejected | 3 | 34 | 0.44 | 0.69 | 2.38 | 17.11 | 34 | 34 |
| projects | sqlite | medium | 1 | off | notifications | ok | 2 | 1 | 0.69 | 0.69 | 0.69 | 0.5 | 0 | 0 |
| mixed | mysql | small | 50 | on | admin.oauth-apps | auth-rejected | 1 | 5 | 0.57 | 0.68 | 0.68 | 2.5 | 5 | 5 |
| mixed | mysql | medium | 200 | on | apikey.create | auth-rejected | 3 | 6 | 0.5 | 0.68 | 0.68 | 3.02 | 6 | 6 |
| projects | mysql | small | 50 | on | issue.detail | auth-rejected | 3 | 6 | 0.54 | 0.67 | 0.67 | 3.01 | 6 | 6 |
| integrations | mysql | small | 200 | off | workflow.run | auth-rejected | 3 | 39 | 0.47 | 0.67 | 1.2 | 19.6 | 39 | 39 |
| mixed | mysql | small | 200 | on | issue.delete.create | auth-rejected | 3 | 4 | 0.45 | 0.67 | 0.67 | 2.01 | 4 | 4 |
| issues | mysql | small | 200 | on | issue.delete.create | auth-rejected | 3 | 27 | 0.48 | 0.67 | 0.97 | 13.56 | 27 | 27 |
| integrations | mysql | small | 200 | on | workflow.run | auth-rejected | 3 | 38 | 0.44 | 0.67 | 1.44 | 19.09 | 38 | 38 |
| mixed | mysql | medium | 50 | on | loop.list | auth-rejected | 3 | 3 | 0.57 | 0.67 | 0.67 | 1.51 | 3 | 3 |
| mixed | mysql | medium | 200 | off | document.create | auth-rejected | 3 | 4 | 0.51 | 0.67 | 0.67 | 2.01 | 4 | 4 |
| mixed | mysql | medium | 200 | off | label.create | auth-rejected | 3 | 3 | 0.44 | 0.67 | 0.67 | 1.51 | 3 | 3 |
| mixed | mysql | small | 50 | on | document.update | auth-rejected | 3 | 3 | 0.55 | 0.66 | 0.66 | 1.5 | 3 | 3 |
| mixed | mysql | small | 50 | on | issue.comment | auth-rejected | 3 | 5 | 0.48 | 0.66 | 0.66 | 2.5 | 5 | 5 |
| mixed | mysql | medium | 200 | off | admin.webhooks | auth-rejected | 3 | 8 | 0.42 | 0.66 | 0.66 | 4.03 | 8 | 8 |
| issues | mysql | medium | 200 | on | issue.delete.create | auth-rejected | 3 | 32 | 0.48 | 0.66 | 0.92 | 16.13 | 32 | 32 |
| documents-api | mysql | medium | 200 | on | document.create | auth-rejected | 3 | 70 | 0.49 | 0.66 | 1.02 | 35.25 | 70 | 70 |
| integrations | mysql | medium | 200 | on | workflow.runs | auth-rejected | 3 | 277 | 0.35 | 0.66 | 1.15 | 139.69 | 277 | 277 |
| mixed | sqlite | small | 10 | on | account.settings | ok | 2 | 1 | 0.66 | 0.66 | 0.66 | 0.5 | 0 | 0 |
| mixed | mysql | small | 200 | off | workflow.runs | auth-rejected | 3 | 8 | 0.41 | 0.65 | 0.65 | 4.02 | 8 | 8 |
| mixed | mysql | small | 50 | on | view.create | auth-rejected | 3 | 2 | 0.55 | 0.64 | 0.64 | 1 | 2 | 2 |
| mixed | mysql | medium | 10 | on | document.update | auth-rejected | 1 | 1 | 0.64 | 0.64 | 0.64 | 0.5 | 1 | 1 |
| mixed | mysql | medium | 200 | off | issue.delete.create | auth-rejected | 3 | 5 | 0.49 | 0.64 | 0.64 | 2.52 | 5 | 5 |
| integrations | mysql | small | 50 | off | admin.webhooks | auth-rejected | 3 | 71 | 0.47 | 0.63 | 1.31 | 35.59 | 71 | 71 |
| integrations | mysql | small | 50 | off | workflow.runs | auth-rejected | 3 | 69 | 0.49 | 0.63 | 1.06 | 34.59 | 69 | 69 |
| issues | mysql | small | 200 | off | issue.delete.create | auth-rejected | 3 | 32 | 0.45 | 0.63 | 0.72 | 16.07 | 32 | 32 |
| integrations | mysql | small | 200 | on | admin.webhooks | auth-rejected | 3 | 278 | 0.38 | 0.63 | 1.99 | 139.68 | 278 | 278 |
| mixed | mysql | medium | 50 | on | admin.webhooks | auth-rejected | 2 | 1 | 0.63 | 0.63 | 0.63 | 0.5 | 1 | 1 |
| integrations | mysql | medium | 200 | on | admin.webhooks | auth-rejected | 3 | 282 | 0.39 | 0.63 | 1.86 | 142.21 | 282 | 282 |
| integrations | mysql | small | 200 | off | workflow.runs | auth-rejected | 3 | 267 | 0.42 | 0.62 | 1.65 | 134.43 | 267 | 267 |
| mixed | mysql | small | 200 | on | loop.settings.update | auth-rejected | 3 | 1 | 0.62 | 0.62 | 0.62 | 0.5 | 1 | 1 |
| session | mysql | medium | 10 | off | search | ok | 1 | 1 | 0.62 | 0.62 | 0.62 | 0.5 | 1 | 0 |
| mixed | mysql | medium | 10 | on | project.list | auth-rejected | 2 | 1 | 0.62 | 0.62 | 0.62 | 0.5 | 1 | 1 |
| mixed | mysql | medium | 50 | on | team.settings | auth-rejected | 3 | 2 | 0.33 | 0.62 | 0.62 | 1 | 2 | 2 |
| integrations | mysql | medium | 200 | off | workflow.runs | auth-rejected | 3 | 281 | 0.36 | 0.62 | 0.97 | 141.55 | 281 | 281 |
| mixed | mysql | medium | 200 | on | label.create | auth-rejected | 3 | 5 | 0.39 | 0.62 | 0.62 | 2.52 | 5 | 5 |
| integrations | mysql | small | 200 | off | admin.webhooks | auth-rejected | 3 | 273 | 0.41 | 0.61 | 3.67 | 137.45 | 273 | 273 |
| mixed | mysql | medium | 50 | off | project.update | auth-rejected | 2 | 1 | 0.61 | 0.61 | 0.61 | 0.5 | 1 | 1 |
| mixed | mysql | medium | 50 | on | apikey.create | auth-rejected | 2 | 1 | 0.61 | 0.61 | 0.61 | 0.5 | 1 | 1 |
| mixed | mysql | medium | 200 | off | workflow.runs | auth-rejected | 3 | 4 | 0.34 | 0.61 | 0.61 | 2.01 | 4 | 4 |
| mixed | mysql | small | 50 | on | workflow.runs | auth-rejected | 2 | 3 | 0.58 | 0.6 | 0.6 | 1.5 | 3 | 3 |
| mixed | mysql | small | 200 | on | loop.settings | auth-rejected | 3 | 6 | 0.46 | 0.6 | 0.6 | 3.02 | 6 | 6 |
| mixed | mysql | medium | 50 | off | admin.webhooks | auth-rejected | 2 | 1 | 0.6 | 0.6 | 0.6 | 0.5 | 1 | 1 |
| mixed | mysql | medium | 200 | off | admin.api-keys | auth-rejected | 3 | 6 | 0.42 | 0.6 | 0.6 | 3.02 | 6 | 6 |
| documents-api | mysql | small | 200 | off | document.create | auth-rejected | 3 | 78 | 0.43 | 0.59 | 1.1 | 39.18 | 78 | 78 |
| mixed | mysql | small | 200 | on | workflow.runs | auth-rejected | 3 | 3 | 0.47 | 0.59 | 0.59 | 1.51 | 3 | 3 |
| mixed | mysql | medium | 200 | on | admin.webhooks | auth-rejected | 3 | 8 | 0.37 | 0.59 | 0.59 | 4.03 | 8 | 8 |
| integrations | mysql | small | 200 | on | workflow.runs | auth-rejected | 3 | 278 | 0.42 | 0.58 | 3.3 | 139.68 | 278 | 278 |
| mixed | mysql | medium | 200 | off | view.create | auth-rejected | 3 | 4 | 0.32 | 0.58 | 0.58 | 2.01 | 4 | 4 |
| integrations | mysql | medium | 200 | off | admin.webhooks | auth-rejected | 3 | 282 | 0.37 | 0.58 | 1.15 | 141.94 | 282 | 282 |
| mixed | mysql | small | 200 | off | admin.oauth-apps | auth-rejected | 3 | 6 | 0.34 | 0.57 | 0.57 | 3.02 | 6 | 6 |
| mixed | mysql | small | 200 | off | admin.webhooks | auth-rejected | 3 | 7 | 0.33 | 0.57 | 0.57 | 3.53 | 7 | 7 |
| mixed | mysql | small | 200 | off | view.create | auth-rejected | 3 | 2 | 0.32 | 0.57 | 0.57 | 1.01 | 2 | 2 |
| mixed | mysql | small | 200 | on | admin.api-keys | auth-rejected | 3 | 7 | 0.45 | 0.57 | 0.57 | 3.52 | 7 | 7 |
| mixed | mysql | medium | 50 | on | admin.oauth-apps | auth-rejected | 3 | 1 | 0.57 | 0.57 | 0.57 | 0.5 | 1 | 1 |
| mixed | mysql | medium | 200 | on | loop.settings.update | auth-rejected | 1 | 1 | 0.57 | 0.57 | 0.57 | 0.5 | 1 | 1 |
| mixed | mysql | small | 200 | off | document.create | auth-rejected | 3 | 2 | 0.3 | 0.56 | 0.56 | 1.01 | 2 | 2 |
| mixed | mysql | small | 200 | off | loop.settings | auth-rejected | 3 | 7 | 0.32 | 0.56 | 0.56 | 3.52 | 7 | 7 |
| mixed | mysql | small | 200 | on | apikey.create | auth-rejected | 3 | 4 | 0.34 | 0.56 | 0.56 | 2.01 | 4 | 4 |
| mixed | mysql | medium | 50 | off | issue.delete.create | auth-rejected | 2 | 2 | 0.49 | 0.56 | 0.56 | 1 | 2 | 2 |
| mixed | mysql | medium | 50 | off | apikey.create | auth-rejected | 1 | 1 | 0.56 | 0.56 | 0.56 | 0.5 | 1 | 1 |
| mixed | mysql | medium | 10 | on | label.create | auth-rejected | 2 | 1 | 0.55 | 0.55 | 0.55 | 0.5 | 1 | 1 |
| mixed | mysql | medium | 50 | off | admin.api-keys | auth-rejected | 3 | 2 | 0.38 | 0.55 | 0.55 | 1 | 2 | 2 |
| mixed | mysql | medium | 50 | off | admin.oauth-apps | auth-rejected | 3 | 1 | 0.55 | 0.55 | 0.55 | 0.5 | 1 | 1 |
| mixed | mysql | small | 200 | on | admin.webhooks | auth-rejected | 3 | 5 | 0.42 | 0.54 | 0.54 | 2.51 | 5 | 5 |
| mixed | mysql | medium | 200 | on | issue.delete.create | auth-rejected | 3 | 3 | 0.41 | 0.54 | 0.54 | 1.51 | 3 | 3 |
| mixed | mysql | medium | 200 | on | workflow.runs | auth-rejected | 3 | 5 | 0.47 | 0.54 | 0.54 | 2.52 | 5 | 5 |
| mixed | mysql | small | 200 | on | document.create | auth-rejected | 3 | 5 | 0.49 | 0.53 | 0.53 | 2.51 | 5 | 5 |
| mixed | mysql | small | 200 | on | view.create | auth-rejected | 3 | 5 | 0.36 | 0.53 | 0.53 | 2.51 | 5 | 5 |
| mixed | mysql | small | 50 | on | admin.api-keys | auth-rejected | 3 | 2 | 0.44 | 0.52 | 0.52 | 1 | 2 | 2 |
| mixed | mysql | medium | 50 | off | workflow.runs | auth-rejected | 2 | 1 | 0.36 | 0.52 | 0.52 | 0.5 | 1 | 1 |
| mixed | mysql | medium | 200 | off | loop.settings.update | auth-rejected | 3 | 1 | 0.52 | 0.52 | 0.52 | 0.5 | 1 | 1 |
| mixed | mysql | medium | 200 | on | document.create | auth-rejected | 3 | 3 | 0.35 | 0.52 | 0.52 | 1.51 | 3 | 3 |
| mixed | mysql | small | 50 | on | document.create | auth-rejected | 2 | 1 | 0.51 | 0.51 | 0.51 | 0.5 | 1 | 1 |
| mixed | mysql | small | 200 | off | admin.api-keys | auth-rejected | 3 | 5 | 0.32 | 0.5 | 0.5 | 2.52 | 5 | 5 |
| mixed | mysql | small | 200 | off | apikey.create | auth-rejected | 3 | 2 | 0.37 | 0.5 | 0.5 | 1.01 | 2 | 2 |
| mixed | mysql | small | 200 | off | issue.delete.create | auth-rejected | 3 | 2 | 0.4 | 0.5 | 0.5 | 1.01 | 2 | 2 |
| mixed | mysql | medium | 50 | off | label.create | auth-rejected | 2 | 1 | 0.47 | 0.47 | 0.47 | 0.5 | 1 | 1 |
| mixed | mysql | medium | 200 | on | view.create | auth-rejected | 3 | 2 | 0.46 | 0.47 | 0.47 | 1.01 | 2 | 2 |
| mixed | mysql | medium | 50 | off | document.create | auth-rejected | 2 | 1 | 0.45 | 0.45 | 0.45 | 0.5 | 1 | 1 |
| mixed | mysql | medium | 200 | off | apikey.create | auth-rejected | 3 | 2 | 0.37 | 0.45 | 0.45 | 1.01 | 2 | 2 |
| mixed | mysql | medium | 10 | on | issue.create | auth-rejected | 1 | 1 | 0.43 | 0.43 | 0.43 | 0.5 | 1 | 1 |
| integrations | mysql | medium | 10 | on | issue.detail | auth-rejected | 2 | 1 | 0.41 | 0.41 | 0.41 | 0.5 | 1 | 1 |
| mixed | mysql | medium | 50 | on | document.create | auth-rejected | 2 | 1 | 0.4 | 0.4 | 0.4 | 0.5 | 1 | 1 |
| mixed | mysql | medium | 50 | on | loop.settings.update | auth-rejected | 1 | 1 | 0.4 | 0.4 | 0.4 | 0.5 | 1 | 1 |
| mixed | mysql | small | 50 | on | issue.delete.create | auth-rejected | 1 | 1 | 0.35 | 0.35 | 0.35 | 0.5 | 1 | 1 |
| mixed | mysql | small | 200 | off | loop.settings.update | auth-rejected | 1 | 1 | 0.33 | 0.33 | 0.33 | 0.5 | 1 | 1 |
| mixed | mysql | small | 50 | on | admin.webhooks | auth-rejected | 2 | 1 | 0.32 | 0.32 | 0.32 | 0.5 | 1 | 1 |
| mixed | mysql | small | 200 | off | label.create | auth-rejected | 3 | 3 | 0.29 | 0.31 | 0.31 | 1.51 | 3 | 3 |
| mixed | mysql | small | 200 | on | label.create | auth-rejected | 2 | 1 | 0.26 | 0.26 | 0.26 | 0.5 | 1 | 1 |

## Document results

| size | run | mode | flag | bytes | edits saved | save p50 ms | save p95 ms | save CPU ms/edit | first open ms | open p95 ms | peak RSS MiB | save RSS MiB | fold CPU ms | save WAL bytes/edit | fold WAL bytes | refusals | status | diagnostic |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| small | 1 | after-off | off | 50000 | 5 | 49.7 | 51.6 | 52 | 2.8 | 2.4 | 120.9 | 114.4 | 0 | 366712 | 0 | 0 | ok | not measured |
| small | 1 | after-on | on | 50000 | 5 | 50.4 | 51.4 | 52 | 2.7 | 1.8 | 120.4 | 116 | 10 | 367536 | 0 | 0 | ok | not measured |
| small | 2 | after-off | off | 50000 | 5 | 56.6 | 58.6 | 58 | 2.7 | 3.2 | 119.8 | 114.7 | 0 | 399672 | 0 | 0 | ok | not measured |
| small | 2 | after-on | on | 50000 | 5 | 57.8 | 59.4 | 60 | 3.3 | 2.1 | 122.4 | 114.8 | 10 | 367536 | 0 | 0 | ok | not measured |
| small | 3 | after-off | off | 50000 | 5 | 60.7 | 62.2 | 64 | 2.7 | 3.6 | 121.3 | 112.9 | 10 | 431808 | 0 | 0 | ok | not measured |
| small | 3 | after-on | on | 50000 | 5 | 64.8 | 73 | 68 | 3.5 | 4.2 | 120.5 | 115.4 | 0 | 430984 | 0 | 0 | ok | not measured |
| medium | 1 | after-off | off | 3000000 | 5 | 3489.1 | 3680.8 | 3072 | 33.4 | 34.3 | 847.3 | 823.9 | 30 | 16278976 | 0 | 0 | ok | not measured |
| medium | 1 | after-on | on | 3000000 | 5 | 16.3 | 20.7 | 16 | 159.9 | 34.5 | 411.1 | 221 | 150 | 23104 | 646872 | 0 | ok | not measured |
| medium | 2 | after-off | off | 3000000 | 5 | 2831.7 | 3097.7 | 2592 | 32.2 | 33 | 874.7 | 831.3 | 30 | 16280624 | 0 | 0 | ok | not measured |
| medium | 2 | after-on | on | 3000000 | 5 | 7.5 | 11.1 | 8 | 91.3 | 21.6 | 456.6 | 216.8 | 90 | 23104 | 655112 | 0 | ok | not measured |
| medium | 3 | after-off | off | 3000000 | 5 | 2064.3 | 2109.4 | 1908 | 23.2 | 26 | 849.7 | 807.3 | 20 | 12255384 | 0 | 0 | ok | not measured |
| medium | 3 | after-on | on | 3000000 | 5 | 6 | 10.8 | 8 | 75.1 | 19.1 | 458.1 | 217.1 | 80 | 23104 | 646872 | 0 | ok | not measured |
| large | 1 | after-off | off | 24000000 | 1 | 13223.8 | 13223.8 | 12650 | 252.8 | 234.7 | 3787.6 | 3787.6 | 220 | 161504032 | 0 | 1 | failed | issue fixture HTTP 413 |
| large | 1 | after-on | on | 24000000 | 5 | 36.6 | 54.9 | 40 | 608.1 | 124.8 | 2904.5 | 1154.2 | 470 | 23104 | 877592 | 0 | ok | issue fixture HTTP 413 |
| large | 2 | after-off | off | 24000000 | 1 | 12283.4 | 12283.4 | 12010 | 235.6 | 269.1 | 4421.6 | 4421.6 | 210 | 161504032 | 0 | 1 | failed | issue fixture HTTP 413 |
| large | 2 | after-on | on | 24000000 | 5 | 36.3 | 56 | 42 | 574.3 | 125.2 | 2797.9 | 1152.9 | 470 | 23104 | 869352 | 0 | ok | issue fixture HTTP 413 |
| large | 3 | after-off | off | 24000000 | 1 | 12372.1 | 12372.1 | 11860 | 233.6 | 229.8 | 4116.5 | 4116.5 | 200 | 161504032 | 0 | 1 | failed | issue fixture HTTP 413 |
| large | 3 | after-on | on | 24000000 | 5 | 35.5 | 53.4 | 40 | 520.6 | 125.5 | 2788.6 | 1153.2 | 470 | 23104 | 869352 | 0 | ok | issue fixture HTTP 413 |

## Frontend route results

| size | run | viewport | route | mode | navigation ms | LCP ms | INP ms | CLS | long task ms | long tasks | heap MiB | error |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| small | 1 | desktop | issues | cold | 459 | 356 | not measured | 0 | 126 | 1 | 27.09 | not measured |
| small | 1 | desktop | issues | transition | 368.8 | not measured | 144 | 0 | 59 | 1 | 27.71 | not measured |
| small | 1 | desktop | board | cold | 316 | 264 | not measured | 0 | 50 | 1 | 17.6 | not measured |
| small | 1 | desktop | board | transition | 90.4 | not measured | 24 | 0 | 0 | 0 | 19.58 | not measured |
| small | 1 | desktop | issue-detail | cold | 462.3 | 384 | not measured | 0.0018180168999565975 | 101 | 1 | 18.12 | not measured |
| small | 1 | desktop | issue-detail | transition | 181.8 | not measured | 48 | 0 | 56 | 1 | 20.53 | not measured |
| small | 1 | desktop | documents | cold | 437.2 | 344 | not measured | 0 | 0 | 0 | 16.24 | not measured |
| small | 1 | desktop | documents | transition | 133.3 | not measured | 16 | 0 | 0 | 0 | 16.23 | not measured |
| small | 1 | desktop | document-detail | cold | 495.1 | 376 | not measured | 0 | 0 | 0 | 16.64 | not measured |
| small | 1 | desktop | document-detail | transition | 124.5 | not measured | 32 | 0 | 0 | 0 | 18.06 | not measured |
| small | 1 | desktop | inbox | cold | 487.6 | 428 | not measured | 0 | 0 | 0 | 14.98 | not measured |
| small | 1 | desktop | inbox | transition | 131.1 | not measured | 40 | 0 | 0 | 0 | 16.98 | not measured |
| small | 1 | desktop | projects | cold | 462.4 | 392 | not measured | 0 | 0 | 0 | 15.98 | not measured |
| small | 1 | desktop | projects | transition | 236.4 | not measured | 56 | 0 | 0 | 0 | 18.47 | not measured |
| small | 1 | phone | issues | cold | 336.8 | 288 | not measured | 0 | 99 | 1 | 23.9 | not measured |
| small | 1 | phone | issues | transition | 190.1 | not measured | 48 | 0 | 0 | 0 | 22.85 | not measured |
| small | 1 | phone | board | cold | 259.8 | 240 | not measured | 0 | 0 | 0 | 17.26 | not measured |
| small | 1 | phone | board | transition | 92.1 | not measured | 32 | 0 | 0 | 0 | 19.18 | not measured |
| small | 1 | phone | issue-detail | cold | 404.4 | 320 | not measured | 0 | 91 | 1 | 18.62 | not measured |
| small | 1 | phone | issue-detail | transition | 194.6 | not measured | 32 | 0 | 0 | 0 | 21.35 | not measured |
| small | 1 | phone | documents | cold | 297.8 | 280 | not measured | 0 | 0 | 0 | 15.78 | not measured |
| small | 1 | phone | documents | transition | 106.6 | not measured | 32 | 0 | 0 | 0 | 15.79 | not measured |
| small | 1 | phone | document-detail | cold | 444.4 | 328 | not measured | 0 | 0 | 0 | 16.61 | not measured |
| small | 1 | phone | document-detail | transition | 126.4 | not measured | 32 | 0 | 0 | 0 | 17.77 | not measured |
| small | 1 | phone | inbox | cold | 369.9 | 296 | not measured | 0 | 0 | 0 | 14.96 | not measured |
| small | 1 | phone | inbox | transition | 160.7 | not measured | 48 | 0 | 0 | 0 | 18.07 | not measured |
| small | 1 | phone | projects | cold | 402.4 | 376 | not measured | 0 | 0 | 0 | 15.52 | not measured |
| small | 1 | phone | projects | transition | 161.4 | not measured | 32 | 0 | 0 | 0 | 19.36 | not measured |
| small | 2 | desktop | issues | cold | 384.3 | 300 | not measured | 0 | 116 | 1 | 26.42 | not measured |
| small | 2 | desktop | issues | transition | 218.5 | not measured | 136 | 0 | 54 | 1 | 27.36 | not measured |
| small | 2 | desktop | board | cold | 292.2 | 236 | not measured | 0 | 0 | 0 | 17.85 | not measured |
| small | 2 | desktop | board | transition | 115.5 | not measured | 32 | 0 | 0 | 0 | 19.6 | not measured |
| small | 2 | desktop | issue-detail | cold | 488.6 | 420 | not measured | 0.0018180168999565975 | 99 | 1 | 18.12 | not measured |
| small | 2 | desktop | issue-detail | transition | 205.9 | not measured | 104 | 0 | 54 | 1 | 20.54 | not measured |
| small | 2 | desktop | documents | cold | 477.6 | 360 | not measured | 0 | 0 | 0 | 16.26 | not measured |
| small | 2 | desktop | documents | transition | 171.3 | not measured | 16 | 0 | 0 | 0 | 17.86 | not measured |
| small | 2 | desktop | document-detail | cold | 475.4 | 348 | not measured | 0 | 0 | 0 | 16.64 | not measured |
| small | 2 | desktop | document-detail | transition | 111.6 | not measured | 32 | 0 | 0 | 0 | 18.04 | not measured |
| small | 2 | desktop | inbox | cold | 385.8 | 324 | not measured | 0 | 0 | 0 | 14.87 | not measured |
| small | 2 | desktop | inbox | transition | 150.8 | not measured | 16 | 0 | 0 | 0 | 17.09 | not measured |
| small | 2 | desktop | projects | cold | 367.3 | 340 | not measured | 0 | 0 | 0 | 15.98 | not measured |
| small | 2 | desktop | projects | transition | 112.8 | not measured | 24 | 0 | 0 | 0 | 18.47 | not measured |
| small | 2 | phone | issues | cold | 300.3 | 248 | not measured | 0 | 89 | 1 | 23.89 | not measured |
| small | 2 | phone | issues | transition | 174.1 | not measured | 48 | 0 | 0 | 0 | 22.87 | not measured |
| small | 2 | phone | board | cold | 244.4 | 200 | not measured | 0 | 0 | 0 | 19.35 | not measured |
| small | 2 | phone | board | transition | 92.6 | not measured | 32 | 0 | 0 | 0 | 19.18 | not measured |
| small | 2 | phone | issue-detail | cold | 342.8 | 268 | not measured | 0 | 74 | 1 | 18.8 | not measured |
| small | 2 | phone | issue-detail | transition | 187.9 | not measured | 32 | 0 | 0 | 0 | 21.36 | not measured |
| small | 2 | phone | documents | cold | 331.5 | 256 | not measured | 0 | 0 | 0 | 15.7 | not measured |
| small | 2 | phone | documents | transition | 126.8 | not measured | 32 | 0 | 0 | 0 | 15.9 | not measured |
| small | 2 | phone | document-detail | cold | 398 | 316 | not measured | 0 | 0 | 0 | 16.51 | not measured |
| small | 2 | phone | document-detail | transition | 125 | not measured | 32 | 0 | 0 | 0 | 17.67 | not measured |
| small | 2 | phone | inbox | cold | 333.1 | 260 | not measured | 0 | 0 | 0 | 14.9 | not measured |
| small | 2 | phone | inbox | transition | 192.1 | not measured | 40 | 0 | 0 | 0 | 18.24 | not measured |
| small | 2 | phone | projects | cold | 482.2 | 424 | not measured | 0 | 0 | 0 | 15.88 | not measured |
| small | 2 | phone | projects | transition | 142.4 | not measured | 48 | 0 | 0 | 0 | 19.32 | not measured |
| small | 3 | desktop | issues | cold | 347.6 | 272 | not measured | 0 | 104 | 1 | 27.11 | not measured |
| small | 3 | desktop | issues | transition | 249.3 | not measured | 144 | 0 | 62 | 1 | 27.38 | not measured |
| small | 3 | desktop | board | cold | 301.5 | 248 | not measured | 0 | 51 | 1 | 17.84 | not measured |
| small | 3 | desktop | board | transition | 121.7 | not measured | 24 | 0 | 0 | 0 | 19.58 | not measured |
| small | 3 | desktop | issue-detail | cold | 345.7 | 284 | not measured | 0.0018180168999565975 | 79 | 1 | 18.16 | not measured |
| small | 3 | desktop | issue-detail | transition | 188.3 | not measured | 48 | 0 | 50 | 1 | 20.56 | not measured |
| small | 3 | desktop | documents | cold | 452.8 | 328 | not measured | 0 | 0 | 0 | 16.24 | not measured |
| small | 3 | desktop | documents | transition | 113.2 | not measured | 16 | 0 | 0 | 0 | 16.27 | not measured |
| small | 3 | desktop | document-detail | cold | 315.2 | 272 | not measured | 0 | 0 | 0 | 16.55 | not measured |
| small | 3 | desktop | document-detail | transition | 149.2 | not measured | 32 | 0 | 0 | 0 | 18.12 | not measured |
| small | 3 | desktop | inbox | cold | 973.7 | 480 | not measured | 0 | 51 | 1 | 14.98 | not measured |
| small | 3 | desktop | inbox | transition | 113.9 | not measured | 24 | 0 | 0 | 0 | 18.01 | not measured |
| small | 3 | desktop | projects | cold | 347.4 | 292 | not measured | 0 | 0 | 0 | 15.93 | not measured |
| small | 3 | desktop | projects | transition | 150.8 | not measured | 72 | 0 | 0 | 0 | 18.39 | not measured |
| small | 3 | phone | issues | cold | 431.1 | 368 | not measured | 0 | 131 | 1 | 23.91 | not measured |
| small | 3 | phone | issues | transition | 173.2 | not measured | 32 | 0 | 0 | 0 | 24.51 | not measured |
| small | 3 | phone | board | cold | 273.2 | 256 | not measured | 0 | 0 | 0 | 17.24 | not measured |
| small | 3 | phone | board | transition | 87.9 | not measured | 40 | 0 | 0 | 0 | 19.18 | not measured |
| small | 3 | phone | issue-detail | cold | 343.7 | 280 | not measured | 0 | 58 | 1 | 18.86 | not measured |
| small | 3 | phone | issue-detail | transition | 205.5 | not measured | 32 | 0 | 0 | 0 | 21.38 | not measured |
| small | 3 | phone | documents | cold | 369.5 | 324 | not measured | 0 | 0 | 0 | 15.71 | not measured |
| small | 3 | phone | documents | transition | 115.4 | not measured | 32 | 0 | 0 | 0 | 15.79 | not measured |
| small | 3 | phone | document-detail | cold | 399.7 | 288 | not measured | 0 | 0 | 0 | 16.57 | not measured |
| small | 3 | phone | document-detail | transition | 167.2 | not measured | 32 | 0 | 0 | 0 | 18.17 | not measured |
| small | 3 | phone | inbox | cold | 541.4 | 496 | not measured | 0 | 65 | 2 | 14.83 | not measured |
| small | 3 | phone | inbox | transition | 239.9 | not measured | 48 | 0 | 50 | 1 | 18.09 | not measured |
| small | 3 | phone | projects | cold | 607 | 484 | not measured | 0 | 57 | 1 | 15.47 | not measured |
| small | 3 | phone | projects | transition | 189.5 | not measured | 48 | 0 | 0 | 0 | 19.37 | not measured |
| medium | 1 | desktop | issues | cold | 1130.9 | 652 | not measured | 0 | 101 | 4 | 22.52 | not measured |
| medium | 1 | desktop | issues | transition | 359.4 | not measured | 72 | 0 | 60 | 2 | 23.73 | not measured |
| medium | 1 | desktop | board | cold | 568.2 | 500 | not measured | 0 | 84 | 2 | 18.23 | not measured |
| medium | 1 | desktop | board | transition | 118.4 | not measured | 32 | 0 | 0 | 0 | 20.31 | not measured |
| medium | 1 | desktop | issue-detail | cold | 708.4 | 620 | not measured | 0.0018180168999565975 | 164 | 2 | 18.7 | not measured |
| medium | 1 | desktop | issue-detail | transition | 230.4 | not measured | 48 | 0 | 71 | 1 | 21.42 | not measured |
| medium | 1 | desktop | documents | cold | 463.3 | 424 | not measured | 0 | 0 | 0 | 19.43 | not measured |
| medium | 1 | desktop | documents | transition | 142.1 | not measured | 16 | 0 | 0 | 0 | 19.82 | not measured |
| medium | 1 | desktop | document-detail | cold | 619.1 | 528 | not measured | 0 | 0 | 0 | 17.09 | not measured |
| medium | 1 | desktop | document-detail | transition | 183.1 | not measured | 32 | 0 | 57 | 1 | 18.72 | not measured |
| medium | 1 | desktop | inbox | cold | 1124.8 | 828 | not measured | 0 | 68 | 2 | 15.37 | not measured |
| medium | 1 | desktop | inbox | transition | 168.7 | not measured | 32 | 0 | 0 | 0 | 17.98 | not measured |
| medium | 1 | desktop | projects | cold | 979.2 | 608 | not measured | 0 | 58 | 2 | 18.11 | not measured |
| medium | 1 | desktop | projects | transition | 217.8 | not measured | 16 | 0 | 0 | 0 | 22.49 | not measured |
| medium | 1 | phone | issues | cold | 636.4 | 460 | not measured | 0 | 64 | 3 | 20.14 | not measured |
| medium | 1 | phone | issues | transition | 225.1 | not measured | 48 | 0 | 0 | 0 | 22.64 | not measured |
| medium | 1 | phone | board | cold | 344.6 | 300 | not measured | 0 | 0 | 0 | 17.91 | not measured |
| medium | 1 | phone | board | transition | 93.9 | not measured | 32 | 0 | 0 | 0 | 19.94 | not measured |
| medium | 1 | phone | issue-detail | cold | 451.4 | 368 | not measured | 0 | 104 | 1 | 18.56 | not measured |
| medium | 1 | phone | issue-detail | transition | 192.6 | not measured | 32 | 0 | 0 | 0 | 21.83 | not measured |
| medium | 1 | phone | documents | cold | 364.5 | 328 | not measured | 0 | 0 | 0 | 17.38 | not measured |
| medium | 1 | phone | documents | transition | 113.2 | not measured | 32 | 0 | 0 | 0 | 17.34 | not measured |
| medium | 1 | phone | document-detail | cold | 550.6 | 460 | not measured | 0 | 0 | 0 | 17.16 | not measured |
| medium | 1 | phone | document-detail | transition | 161.3 | not measured | 32 | 0 | 0 | 0 | 18.77 | not measured |
| medium | 1 | phone | inbox | cold | 454.6 | 380 | not measured | 0 | 0 | 0 | 15.37 | not measured |
| medium | 1 | phone | inbox | transition | 193.9 | not measured | 48 | 0 | 0 | 0 | 19.08 | not measured |
| medium | 1 | phone | projects | cold | 468 | 396 | not measured | 0 | 0 | 0 | 19.06 | not measured |
| medium | 1 | phone | projects | transition | 176.9 | not measured | 48 | 0 | 0 | 0 | 22.87 | not measured |
| medium | 2 | desktop | issues | cold | 617.7 | 408 | not measured | 0 | 63 | 1 | 22.52 | not measured |
| medium | 2 | desktop | issues | transition | 219.4 | not measured | 64 | 0 | 0 | 0 | 23.67 | not measured |
| medium | 2 | desktop | board | cold | 331.4 | 320 | not measured | 0 | 50 | 1 | 18.37 | not measured |
| medium | 2 | desktop | board | transition | 91.6 | not measured | 24 | 0 | 0 | 0 | 20.53 | not measured |
| medium | 2 | desktop | issue-detail | cold | 467 | 412 | not measured | 0.0018180168999565975 | 110 | 1 | 18.16 | not measured |
| medium | 2 | desktop | issue-detail | transition | 171.7 | not measured | 16 | 0 | 50 | 1 | 21.27 | not measured |
| medium | 2 | desktop | documents | cold | 909 | 424 | not measured | 0 | 0 | 0 | 19.42 | not measured |
| medium | 2 | desktop | documents | transition | 143 | not measured | 32 | 0 | 0 | 0 | 19.39 | not measured |
| medium | 2 | desktop | document-detail | cold | 509.8 | 388 | not measured | 0 | 0 | 0 | 17.1 | not measured |
| medium | 2 | desktop | document-detail | transition | 164.9 | not measured | 32 | 0 | 0 | 0 | 18.25 | not measured |
| medium | 2 | desktop | inbox | cold | 1008 | 500 | not measured | 0 | 0 | 0 | 15.36 | not measured |
| medium | 2 | desktop | inbox | transition | 109 | not measured | 32 | 0 | 0 | 0 | 19.12 | not measured |
| medium | 2 | desktop | projects | cold | 470.4 | 376 | not measured | 0 | 0 | 0 | 19.42 | not measured |
| medium | 2 | desktop | projects | transition | 180.4 | not measured | 16 | 0 | 0 | 0 | 22.25 | not measured |
| medium | 2 | phone | issues | cold | 370.9 | 300 | not measured | 0 | 0 | 0 | 21.47 | not measured |
| medium | 2 | phone | issues | transition | 177.1 | not measured | 40 | 0 | 0 | 0 | 22.64 | not measured |
| medium | 2 | phone | board | cold | 345.9 | 304 | not measured | 0 | 0 | 0 | 18.11 | not measured |
| medium | 2 | phone | board | transition | 85.9 | not measured | 32 | 0 | 0 | 0 | 19.9 | not measured |
| medium | 2 | phone | issue-detail | cold | 377.7 | 328 | not measured | 0 | 55 | 1 | 18.45 | not measured |
| medium | 2 | phone | issue-detail | transition | 195.2 | not measured | 32 | 0 | 0 | 0 | 21.87 | not measured |
| medium | 2 | phone | documents | cold | 332 | 300 | not measured | 0 | 0 | 0 | 17.37 | not measured |
| medium | 2 | phone | documents | transition | 125 | not measured | 32 | 0 | 0 | 0 | 17.41 | not measured |
| medium | 2 | phone | document-detail | cold | 429.5 | 324 | not measured | 0 | 0 | 0 | 17.03 | not measured |
| medium | 2 | phone | document-detail | transition | 122.3 | not measured | 32 | 0 | 0 | 0 | 18.75 | not measured |
| medium | 2 | phone | inbox | cold | 455.3 | 384 | not measured | 0 | 0 | 0 | 15.27 | not measured |
| medium | 2 | phone | inbox | transition | 150.4 | not measured | 48 | 0 | 0 | 0 | 18.82 | not measured |
| medium | 2 | phone | projects | cold | 421 | 364 | not measured | 0 | 0 | 0 | 17.77 | not measured |
| medium | 2 | phone | projects | transition | 166.2 | not measured | 48 | 0 | 0 | 0 | 22.98 | not measured |
| medium | 3 | desktop | issues | cold | 413.4 | 324 | not measured | 0 | 0 | 0 | 21.86 | not measured |
| medium | 3 | desktop | issues | transition | 228.4 | not measured | 32 | 0 | 0 | 0 | 23.32 | not measured |
| medium | 3 | desktop | board | cold | 345.3 | 332 | not measured | 0 | 0 | 0 | 18.37 | not measured |
| medium | 3 | desktop | board | transition | 85.6 | not measured | 16 | 0 | 0 | 0 | 20.37 | not measured |
| medium | 3 | desktop | issue-detail | cold | 395.6 | 328 | not measured | 0.0018180168999565975 | 78 | 1 | 18.21 | not measured |
| medium | 3 | desktop | issue-detail | transition | 179.4 | not measured | 96 | 0 | 52 | 1 | 21.29 | not measured |
| medium | 3 | desktop | documents | cold | 460.1 | 336 | not measured | 0 | 0 | 0 | 19.43 | not measured |
| medium | 3 | desktop | documents | transition | 129.8 | not measured | 16 | 0 | 0 | 0 | 19.35 | not measured |
| medium | 3 | desktop | document-detail | cold | 459.2 | 356 | not measured | 0 | 0 | 0 | 17.1 | not measured |
| medium | 3 | desktop | document-detail | transition | 132.3 | not measured | 48 | 0 | 0 | 0 | 18.71 | not measured |
| medium | 3 | desktop | inbox | cold | 934.9 | 416 | not measured | 0 | 0 | 0 | 15.31 | not measured |
| medium | 3 | desktop | inbox | transition | 116.7 | not measured | not measured | 0 | 0 | 0 | 18.86 | not measured |
| medium | 3 | desktop | projects | cold | 432.9 | 352 | not measured | 0 | 0 | 0 | 19.35 | not measured |
| medium | 3 | desktop | projects | transition | 201.4 | not measured | 32 | 0 | 0 | 0 | 22.31 | not measured |
| medium | 3 | phone | issues | cold | 367.1 | 296 | not measured | 0 | 0 | 0 | 21.43 | not measured |
| medium | 3 | phone | issues | transition | 193.1 | not measured | 48 | 0 | 0 | 0 | 21.34 | not measured |
| medium | 3 | phone | board | cold | 389.7 | 356 | not measured | 0 | 54 | 1 | 18.13 | not measured |
| medium | 3 | phone | board | transition | 92.4 | not measured | 32 | 0 | 0 | 0 | 20.12 | not measured |
| medium | 3 | phone | issue-detail | cold | 358.7 | 280 | not measured | 0 | 78 | 1 | 18.82 | not measured |
| medium | 3 | phone | issue-detail | transition | 179.7 | not measured | 32 | 0 | 0 | 0 | 21.97 | not measured |
| medium | 3 | phone | documents | cold | 466.5 | 320 | not measured | 0 | 0 | 0 | 17.28 | not measured |
| medium | 3 | phone | documents | transition | 148.6 | not measured | 32 | 0 | 0 | 0 | 17.34 | not measured |
| medium | 3 | phone | document-detail | cold | 445.1 | 332 | not measured | 0 | 0 | 0 | 17.08 | not measured |
| medium | 3 | phone | document-detail | transition | 123.4 | not measured | 32 | 0 | 0 | 0 | 18.76 | not measured |
| medium | 3 | phone | inbox | cold | 488.5 | 376 | not measured | 0 | 0 | 0 | 15.32 | not measured |
| medium | 3 | phone | inbox | transition | 160.6 | not measured | 40 | 0 | 0 | 0 | 18.71 | not measured |
| medium | 3 | phone | projects | cold | 455 | 380 | not measured | 0 | 0 | 0 | 17.76 | not measured |
| medium | 3 | phone | projects | transition | 177.2 | not measured | 48 | 0 | 0 | 0 | 22.73 | not measured |

## AI relay

Checked `http://127.0.0.1:53518/v1/models` at 2026-11-29T13:42:03.258Z for `gpt-6.1-terra`. Verification stopped at `relay-unreachable` (`ECONNREFUSED`).

| scenario | status | calls | finished | median completion ms | median first output ms |
| --- | --- | --- | --- | --- | --- |
| agents | blocked | 0 | 0 | not measured | not measured |
| triage-intelligence | blocked | 0 | 0 | not measured | not measured |
| comment-actions | blocked | 0 | 0 | not measured | not measured |
| chat | blocked | 0 | 0 | not measured | not measured |

Total upstream inference calls 0. Recorded tokens 0 (0 input and 0 output) across 0 calls with usage.

## Resumed attempts

| point | run | before | after | cause |
| --- | --- | --- | --- | --- |
| postgres/medium/api-sdk-mcp/50/on | 2 | failed | ok | [loadrig 23:05:15] ERROR: load average 20.78 is above 20; not starting |
| postgres/medium/api-sdk-mcp/50/on | 3 | failed | ok | [loadrig 23:05:15] ERROR: load average 20.78 is above 20; not starting |
| sqlite/small/frontend/1/on | 1 | failed | ok | Pilot emitted no cold LCP entries. Init script accessed a function-local web-vitals export on window. |


## CI candidates

Start with deterministic SQLite single-user issue list and detail, search, 50 KB document save, 10-client realtime delivery, and an error-count check. Collect longer samples on a stable runner before setting percentile thresholds. A nightly lane can track MySQL and PostgreSQL medium at 10 users, browser cold LCP and route readiness on both viewports, and memory peak and recovery. Schedule 200-user, burst and large fixture recovery as dedicated capacity jobs.

## Reproduction

```sh
node scripts/perf/benchmark.mjs list
node scripts/perf/benchmark.mjs run --scenario search --size medium --database sqlite --concurrency 50 --flag off --runs 3 --duration 2s --warmup 0s
node scripts/perf/benchmark.mjs run --scenario documents --size large --runs 3
node scripts/perf/benchmark.mjs run --scenario frontend --size small,medium --runs 3
node scripts/perf/benchmark.mjs run --scenario memory --size small,medium --concurrency 1,10,50,200,burst --runs 3 --duration 10s
```

Use `--flag off` or `--flag on` for one path. `--flag pair` is the default. Add `--resume` with the same raw output path after interruption. The default scratch directory is `/tmp/codex-perf-benchmark`. Use `baseline --input <raw matrix>` to export the comparison JSON and Markdown. The separate `ai --resume --out <raw matrix>` command uses `FLOW_AGENT_UPSTREAM_KEY` from the owner relay environment and verifies the model before starting an isolated server.

## Limits and findings

The API series collected OTLP metrics with request trace sampling disabled. SQL exports are cumulative across mixes in a replica session. Replicas that export the same metric and attributes can replace each other in the collector. The memory CPU and heap profiles cover the test process, including fixture setup. Set `FLOW_PERF_PPROF=1` on a diagnostic run to collect API CPU, heap and goroutine profiles.
