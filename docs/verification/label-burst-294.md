# Issue #294 label deletion

## Part 1: Batch the synchronous cascade

Part 1 replaced per-issue reads, writes, and journal flushes with bounded SQL batches. It moved delete admission ahead of SQL connection acquisition and reused the label directory recovery budget. Commits `6337f574c`, `18ee6d1f3`, `24a07b68b`, `04b6dff85`, and `842194513` contain the implementation and regression tests.

| MySQL replay | Before (`db44a87e4`) | Part 1 (`842194513`) |
|---|---:|---:|
| Single referenced delete, server p50 / p95 | 6,358 / 11,728 ms | 1,190 / 3,141 ms |
| 45-delete burst, client p50 / p95 | 30.01 / 30.02 s | 1.99 / 15.04 s |
| Burst statuses | 12×204, 33×504 | 45×204 |

The Part 1 replay verified one event per delete, both directories, zero remaining references, and an admins-only refusal that kept its references. Focused SQLite, MySQL, and PostgreSQL tests, static guards, vet, and the large replay exited `0`. A repeat replay exited `75` while the shared database slot was occupied. [Archived Part 1 commands and readbacks](/Users/liuzheng/.flow-local/live/evidence/label-burst-294/label-burst-294.result.md)

## Part 2: Reduce projection parsing

Part 1 tip `842194513` is the baseline. The default-buffer comparison measures `8ee148cbb` against that tip. Both replays used MySQL 8.4, a 2 GiB container, 40,000 issues, 80 seeded labels, 24 readers, three writers, and ten realtime streams. The fixture generator and gateway were pinned to `068f7577a653`. The three single-delete controls removed 542, 1,041, and 542 applied references. The burst included 22 unused and 23 referenced labels with 17,958 applied references. Percentiles use nearest rank and request stages can overlap. [Replay runner](/tmp/codex-294-p2/acceptance.sh) · [Stage calculations](/tmp/codex-294-p2/stages.mjs)

The MySQL cascade decodes label and triage fields in Go for list projections up to 8 KiB. `JSON_TABLE` extracts those fields inside MySQL for wider projections and legacy rows. Applied-only batches use `JSON_SET` for the label array, version, and timestamp. Issue projections, reference indexes, history, journal records, and the deletion event commit in one transaction.

### Request stages

| Stage (ms) | Fresh Part 1 p50 / p95 | Part 2 p50 / p95 |
|---|---:|---:|
| Single referenced delete, client | 2,500.80 / 3,004.84 | 986.78 / 2,380.78 |
| Single referenced delete, server | 2,499.11 / 3,002.52 | 985.48 / 2,379.37 |
| Authentication | 0.32 / 0.33 | 0.32 / 3.20 |
| Authorization | 0.94 / 1.31 | 1.37 / 1.95 |
| Metadata work admission | 0.30 / 0.59 | 0.54 / 8.82 |
| SQL begin | 0.43 / 0.70 | 0.27 / 0.38 |
| SQL lock acquire | 0.13 / 0.16 | 0.11 / 0.18 |
| SQL lock hold | 2,482.57 / 2,979.36 | 974.80 / 2,319.69 |
| SQL statements | 1,999.26 / 2,259.63 | 724.07 / 1,539.77 |
| Commit total | 81.05 / 272.25 | 37.49 / 316.78 |
| Journal flush | 39.79 / 220.94 | 15.01 / 232.66 |
| Event sequencing | 13.92 / 15.28 | 6.50 / 37.72 |
| SQL commit | 25.70 / 37.01 | 17.22 / 45.68 |
| Metadata install | <0.01 / <0.01 | <0.01 / <0.01 |
| Burst, client | 2,494.12 / 20,953.55 | 2,177.51 / 19,730.80 |
| Burst, server | 2,443.42 / 20,950.38 | 2,171.49 / 19,682.87 |
| Burst SQL lock hold | 642.55 / 2,991.15 | 550.33 / 2,819.22 |
| Burst SQL statements | 613.43 / 2,457.70 | 474.30 / 2,125.80 |
| Referenced burst deletes, client | 11,183.25 / 23,259.97 | 13,015.28 / 19,976.77 |
| Unused burst deletes, client | 411.49 / 876.27 | 751.12 / 1,174.17 |

The single-delete server p95 exceeds 300 ms and the burst client p95 exceeds 2 s. The archived Part 1 replay recorded 3.14 s and 15.04 s, respectively. [Archived Part 1 report](/Users/liuzheng/.flow-local/live/evidence/label-burst-294/label-burst-294.result.md) · [Fresh baseline](/tmp/codex-294-p2/measure-before/mysql-default-diagnostic/timings.json) · [Part 2 replay](/tmp/codex-294-p2/measure-direct/mysql-default-diagnostic/timings.json)

| MySQL statement digest (cumulative ms) | Largest single control, Part 1 / Part 2 | Burst, Part 1 / Part 2 |
|---|---:|---:|
| Locking projection reads | 1,368.91 / 837.50 | 18,047.21 / 11,451.15 |
| Projection JSON updates | 451.13 / 355.53 | 10,589.11 / 10,208.76 |
| Field history upserts | 658.90 / 522.96 | 10,323.99 / 8,633.20 |

MySQL digest timings include work in rolled-back attempts and overlap across connections. They do not sum to request duration. [Baseline SQL observations](/tmp/codex-294-p2/measure-before/mysql-default-diagnostic/observations.json) · [Part 2 SQL observations](/tmp/codex-294-p2/measure-direct/mysql-default-diagnostic/observations.json)

### Readbacks

Each replay returned 45 `204`s. Each deleted label was absent from both label directories, had zero remaining applied references, and had one committed deletion event. Admin-only refusals returned `403`, retained 1,041 and 1,042 references in the two probes, and emitted zero events. The Part 2 replay recorded 414 successful direct legacy reads and 820 successful direct paged reads. The combined direct and background label probes recorded 1,459 `200`s and one background `503` from the metadata work budget. Three workflow-state reads also hit that budget. Background issue writes returned `200` or `201`. One background document write returned `503` after the editor save queue timed out. [Readback details](/tmp/codex-294-p2/measure-direct/mysql-default-diagnostic/observations.json)

### Other experiments

A candidate that used `JSON_TABLE` for every locking read and grouped history updates by version recorded 2.17 s single server p95 and 19.99 s burst client p95. Its grouped history writes consumed 16.51 s of cumulative SQL time during the burst against 10.32 s for Part 1's history upserts. The patch keeps the upsert. [Grouped history replay](/tmp/codex-294-p2/measure-after/mysql-default-diagnostic/timings.json) · [SQL observations](/tmp/codex-294-p2/measure-after/mysql-default-diagnostic/observations.json)

A joined `JSON_TABLE` update attempted to replace the per-batch `CASE` expressions. The first native MySQL check hit a collation mismatch (exit 1). With byte-exact ID comparison, the focused checks passed (exit 0). A 3,201-reference test reported 5.00 s lock hold for the joined update and 3.40 s for `8ee148cbb` on the same native MySQL 8.4.6 fixture. Both used 227 statements and 17 projection updates. The large replay exited 75 before startup because the shared database slot was occupied. The joined update was dropped. [Native baseline](/tmp/codex-294-p2/mysql-local-baseline/focused.log) · [Joined update test](/tmp/codex-294-p2/mysql-local/focused.log) · [Replay exit log](/tmp/codex-294-p2/measure-join/commands.tsv)

The 1,280 MiB buffer pool replay used the same build and container limit. The single referenced delete server p95 was 1,442 ms, with 1,433 ms of lock hold and 1,325 ms of SQL statements. The burst client p95 reached 30.01 s. The harness exited 1 with 37 `204`s and eight `504`s. All eight timed-out deletes kept their references and directory entries and recorded zero events. Label reads returned 1,695 `200`s. Five background issue writes returned `503`. [Buffer pool timings](/tmp/codex-294-p2/measure-direct-1280m/mysql-default-diagnostic/timings.json) · [Readbacks](/tmp/codex-294-p2/measure-direct-1280m/mysql-default-diagnostic/observations.json)

The rollback probes each used 1,042 references. The projection comparison used copies of the same rows and verified exact surviving arrays and versions. The reference table probe assembled labels in their original order. The table records individual SQL operations across three samples after the timed replay.

| SQL probe | Samples (ms) |
|---|---:|
| Queue insert and reference removal, default buffer | 26.52, 13.90, 13.27 |
| Queue insert and reference removal, 1,280 MiB | 136.80, 21.16, 40.74 |
| Issue version and timestamp update alone, 1,280 MiB | 1,870.15, 249.08, 199.31 |
| Journal version and dirty-key input, 1,280 MiB | 53.87, 14.50, 49.73 |
| `JSON_SET` on blob projections | 436.08, 130.11, 167.72 |
| `JSON_REMOVE` and `JSON_SET` on blob projections | 93.89, 81.49, 101.78 |
| `JSON_REMOVE` and `JSON_SET` on native JSON projections | 42.36, 61.32, 107.40 |
| Reference table delete by label | 5.97, 34.73, 6.76 |
| Stored projection read, 50 rows | 0.34, 0.62, 0.31 |
| Projection read with ordered reference overlay, 50 rows | 2.63, 4.54, 2.84 |

Both rollback probes passed. `JSON_STORAGE_FREE` reported zero reclaimed bytes for the combined native JSON updates. The queue numbers cover only key insertion and reference removal. A deferred cascade still needs immediately visible filters, grouping, issue versions, timestamps, field CAS, and journal changes. Even the version and timestamp update on the wide issue table took 199 ms warm and 1.87 s in the first sample. The ordered reference table reduced delete work and added 2.3 to 3.9 ms for the 50-row SQL read. It would need to own the deleted-label state and effective issue version so readers and writers agree before deferred work runs. [Default buffer observations](/tmp/codex-294-p2/measure-direct/mysql-default-diagnostic/observations.json) · [Probe source](/tmp/codex-294-p2/labels.mjs)

### Verification

All heavy commands ran through `~/.flow-local/heavy.sh`.

| Command | Exit |
|---|---:|
| SQLite `go test -p 1 -count=1 -timeout 12m ./cmd/server ./internal/store -run 'Guard\|Inventory\|Reviewed\|Invariant\|Boundar\|Callers\|ColdContext\|ResidentImageReaders\|BorrowedSourceOrigin\|WriterCoverage\|Sweep'` | 0 |
| SQLite `go test -p 1 -count=1 -timeout 8m ./internal/store -run '^(TestLabelDeletion\|TestIssueFieldCAS\|TestUnusedProjectLabelDeletion)'` | 0 |
| SQLite focused `./cmd/server` label routes and directory connection tests | 0 |
| SQLite store CI dialect shards 2 and 3 | 0, 0 |
| SQLite store CI plain shards 1 and 2 | 0, 0 |
| MySQL 8.4 focused store cascade, field CAS, and journal capture tests | 0 |
| MySQL 8.4 restricted-role cascade and journal capture tests | 0 |
| MySQL 8.4 `go test -p 1 -count=1 -timeout 55m -v ./internal/store -run TestScale` | 0 |
| PostgreSQL 17 focused store cascade, field CAS, and journal capture tests | 0 |
| PostgreSQL 17 `go test -p 1 -count=1 -timeout 55m -v ./internal/store -run TestScale` | 0 |
| `go vet ./...` in `api/` | 0 |
| Linux arm64 API builds for baseline and Part 2 | 0, 0 |
| Baseline and Part 2 `--profile full --db mysql --paged default --memory 2g` acceptance replays | 0, 0 |

Regression tests check wide and legacy projections, surviving array order, existing and missing history checkpoints, field CAS, overlapping deletes, and cancellation before commit. [SQLite runner](/tmp/codex-294-p2/verify-sqlite.sh) · [SQLite exits](/tmp/codex-294-p2/sqlite-final/commands.tsv) · [Plain shard exits](/tmp/codex-294-p2/sqlite-plain/commands.tsv) · [Native runner](/tmp/codex-294-p2/verify-dialect.sh) · [MySQL exits](/tmp/codex-294-p2/mysql/commands.tsv) · [PostgreSQL exits](/tmp/codex-294-p2/postgres/commands.tsv) · [Acceptance exits](/tmp/codex-294-p2/measure-direct/commands.tsv)

## Part 3: Commit the tombstone before the cascade

Migration `51` adds the workspace-scoped `issue_label_tombstones` table on SQLite, MySQL, and PostgreSQL. First-label queries use a derived table. Migration `48` belongs to the journal trigger, `49` to comment subscriptions, and `50` to the MySQL OAuth client index. A delete commits the directory change, tombstone, domain event, and durable job together. The request also cleans up related metadata records. The SQL observer regression checks that the request never reads or writes the issue rows or their applied and suggested label indexes.

Issue readers project live labels from the tombstones. Indexed label predicates exclude deleted IDs. Grouping by the first label uses the original array order when the first entry is deleted. Bootstrap, sync, write receipts, search, triage, shared issues, and webhook delivery apply the same visibility rule. REST checks cover both label directories and the legacy and point issue responses with the cascade still pending. The MCP contract checks that issue detail omits the deleted label and preserves a surviving label. The web client removes deleted IDs from issue details and paged lists and guards those views against stale responses. Journal invalidation signals the visibility change at deletion. The worker later publishes issue deltas with the updated versions and timestamps.

The existing post-commit queue leases one bounded page of up to 32 issues at a time. A batch commits its reference removal, projections, field history, journal, and lease progress together. Remaining reference keys serve as the checkpoint. The first batch becomes eligible after two seconds, and the worker uses background write admission and pauses 75 ms between cascade jobs. The final page hands off suggestion pruning in the same job row. Realtime updates identify visible issues for refetch, and the journal records their new versions. The restart test interrupts a transaction, abandons its lease, and checks that a replacement worker completes the job without repeating version bumps.

Issue projections and realtime revisions advance on each tombstone and cleanup batch. Label-directory reads reuse their physical counts across both operations and filter the returned count keys through the tombstones. Ordinary issue writes still retire physical counts. Single deletes release the serialized metadata slot after commit and directory installation so the next delete can overlap event numbering. Point issue PATCH requests retry stale authorization reads with bounded backoff while retaining the existing policy checks.

Permanent deletion has no restore route. An unarchive that commits first can still be followed by a permanent delete. An unarchive that runs after deletion returns `404`. A refused or cancelled delete leaves the label, references, and journal unchanged. Golden assertions check issue versions, timestamps, applied and suggested label order, field CAS history, and sync record versions against the synchronous cascade's expected output.

### MySQL Replay

The pinned fixture and gateway (`068f7577a653`) seeded 40,000 issues and 80 labels. MySQL ran from `mysql:8.4` with its default buffer pool in a 1,500 MiB container. The replay used the same 24 readers, three writers, ten realtime streams, three referenced-delete controls (542, 1,041, and 542 references), and 45 simultaneous deletes (23 referenced and 22 unused) as Part 2. Eight extra clients read the two label directories around the burst. The replay continued issuing background writes while polling for cleanup. [Replay inputs](/tmp/codex-294-p3/mysql-replay-priority/run.tsv)

| Metric | Part 2 p50 / p95 | Part 3 p50 / p95 | p95 target |
|---|---:|---:|---:|
| Single referenced delete, server | 985.48 / 2,379.37 ms | 17.92 / 29.90 ms | 300 ms |
| 45-delete burst, client | 2,177.51 / 19,730.80 ms | 283.01 / 543.56 ms | 2,000 ms |
| 45-delete burst, server | 2,171.49 / 19,682.87 ms | 276.15 / 536.50 ms | |

All 45 deletes returned `204` and recorded one deletion event each. The queue drained **65.34 s** after the final `204`. Both label directories omitted the deleted labels, all 17,958 applied references disappeared, and the suggested-label index had zero remaining references to the deleted IDs. The three individual cleanups took 4.73, 6.13, and 4.53 s after acknowledgement. The burst and drain overlapped 15 successful issue creates and 15 successful issue updates. All 58 issue writes and all 5,442 direct directory reads succeeded across the replay. Host free memory stayed at or above 42% and one-minute load peaked at 6.15. [Timings and status counts](/tmp/codex-294-p3/mysql-replay-priority/timings-summary.json)

An intermediate run that overlapped event sequencing recorded a burst p95 of 2,289.70 ms. Reusing physical counts across tombstones alone recorded 2,767.16 ms and two background issue write failures. Its burst and drain issued 254 count queries with 77.79 s of cumulative SQL time. The final replay issued 23 count queries with 3.86 s of cumulative SQL time over that window. Cleanup releases issue rows between batches and advances the projection revision without invalidating surviving label counts.

The runner exited `0`. The gateway exited `143` when the runner stopped its PID after the replay. Database, API container, and network removal each exited `0`. The timing summary checks the server and client sample counts and uses nearest-rank p95. The replay binaries and raw timing logs are compressed under `/tmp/codex-294-p3/`. [Replay runner](/tmp/codex-294-p3/acceptance-run.sh) · [Command exits](/tmp/codex-294-p3/mysql-replay-priority/commands.tsv)

```sh
# From the repository root, using the verified API and fixture binaries.
gzip -dk /tmp/codex-294-p3/flow-api-linux.gz /tmp/codex-294-p3/legacy-acceptance.gz
~/.flow-local/heavy.sh env ACCEPTANCE_SQL_PROFILE=1 \
  ACCEPTANCE_OUTPUT=/tmp/codex-294-p3/mysql-replay-priority \
  /tmp/codex-294-p3/acceptance-run.sh --profile full --journey directory-budget \
  --db mysql --paged default --revision HEAD --reuse-images --memory 1500m \
  --diagnostic-api /tmp/codex-294-p3/flow-api-linux
```

### Rollout Limits

Readers need migration `51` and the new projection code to hide references that are still stored. A replica running Part 2 can expose an old label until cleanup finishes. The MySQL replay used upgraded readers and a single cascade worker. Physical drain time depends on write load and the number of references. Issue versions and timestamps advance when each batch commits. Open clients apply the deletion when their realtime update arrives or they refresh.

### Original Part 3 Verification

All commands below ran through `~/.flow-local/heavy.sh`. The Go runners ran from `api/`. The web checks ran from `web/` with Node 24.7.0.

| Command | Exit |
|---|---:|
| MySQL focused `go test -p 1 -count=1 -timeout 6m -v ./internal/store` | 0 |
| MySQL `go test -p 1 -count=1 -timeout 18m -v ./internal/store -run '^TestScale'` | 0, 422 passed and 18 skipped |
| MySQL `bash /tmp/codex-294-p3/verify-dialect.sh mysql lifecycle` | 0 |
| PostgreSQL `bash /tmp/codex-294-p3/verify-dialect.sh postgres` | 0 |
| PostgreSQL focused `go test -p 1 -count=1 -timeout 6m -v ./internal/store` | 0 |
| PostgreSQL `go test -p 1 -count=1 -timeout 18m -v ./internal/store -run '^TestScale'` | 0, 421 passed and 19 skipped |
| PostgreSQL workspace purge, rename, and rename journal integration tests | 0 |
| `bash /tmp/codex-294-p3/verify-sqlite.sh` | 0 |
| SQLite `go test -p 1 -count=1 -timeout 12m ./cmd/server ./internal/store -run 'Guard\|Inventory\|Reviewed\|Invariant\|Boundar\|Callers\|ColdContext\|ResidentImageReaders\|BorrowedSourceOrigin\|WriterCoverage\|Sweep'` | 0 |
| SQLite focused `go test -p 1 -count=1 -timeout 6m` in `./internal/store` and `./cmd/server` | 0, 0 |
| `go vet ./...` | 0 |
| `env GOMAXPROCS=2 go build -p 1 -o /tmp/codex-294-p3/flow-api ./cmd/server` | 0 |
| `env CGO_ENABLED=0 GOOS=linux GOARCH=arm64 GOMAXPROCS=2 go build -p 1 -o /tmp/codex-294-p3/flow-api-linux ./cmd/server` | 0 |
| `npm ci` | 0 |
| `bash /tmp/codex-294-p3/verify-web.sh` | 0 |
| `npm run typecheck` | 0 |
| `npm run lint` | 0 |
| `npx --no-install vitest run --maxWorkers=2` on the affected tests | 0, 197 tests in 17 files |
| `bash /tmp/codex-294-p3/browser.sh` | 0, four Playwright cases with one Chromium worker |

The dialect runner used one disposable `mysql:8.4` or `postgres:17-alpine` database at a time with a 1,500 MiB limit. `bash /tmp/codex-294-p3/verify-dialect.sh mysql` exited `1` after the focused and scale tests both passed. The extra rename journal test expected native triggers and the database had switched to application capture during the scale tests. Purge, rename, and rename journal checks passed on a fresh MySQL container. All three container removal commands exited `0`.

[External database selectors](/tmp/codex-294-p3/verify-dialect.sh) · [SQLite selectors](/tmp/codex-294-p3/verify-sqlite.sh) · [Vitest files](/tmp/codex-294-p3/vitest-files.txt) · [Playwright result](/tmp/codex-294-p3/browser-corrected.log)

The Playwright spec creates its own workspace and opens the issue, team list, and label settings in separate tabs. It checks the label row at rest, on hover, with keyboard focus, selected, and with the menu open. It checks cancellation and the disabled confirm and cancel buttons during the request. On success, the detail and list keep the issue and its surviving label. The phone cases then close the picker and check that the applied-label count has dropped from two to one.

| Viewport, theme, locale | Reviewed crops |
|---|---|
| 1440 x 900, light, en-US | [Pending dialog](/tmp/codex-294-p3/shots/1440-light-en-US-pending.png) · [Surviving QA chip](/tmp/codex-294-p3/shots/1440-light-en-US-detail-after.png) · [Team list row](/tmp/codex-294-p3/shots/1440-light-en-US-list-after.png) |
| 1440 x 900, dark, zh-CN | [Pending dialog](/tmp/codex-294-p3/shots/1440-dark-zh-CN-pending.png) · [Surviving two-character chip](/tmp/codex-294-p3/shots/1440-dark-zh-CN-detail-after.png) · [Team list row](/tmp/codex-294-p3/shots/1440-dark-zh-CN-list-after.png) |
| 375 x 812, light, zh-CN | [Pending dialog with wrapped label name](/tmp/codex-294-p3/shots/375-light-zh-CN-pending.png) · [Picker with the surviving label selected](/tmp/codex-294-p3/shots/375-light-zh-CN-detail-after.png) |
| 390 x 844, dark, en-US | [Pending dialog with wrapped label name](/tmp/codex-294-p3/shots/390-dark-en-US-pending.png) · [Picker with QA selected](/tmp/codex-294-p3/shots/390-dark-en-US-detail-after.png) |

### Merge Train Verification

The six Part 3 commits were rebased onto `8a8fbd018` with rerere enabled. The original Part 2 tip `57fca0cd9` matched `685558454` in `rb/label-294` by `git range-diff`. The latency and drain measurements above come from the original Part 3 replay.

`TestIssueLabelTombstoneMigrationUpgradeFrom50` starts with a labeled issue and a database missing the migration 51 table and marker. MySQL keeps its real version 50 OAuth index and marker. SQLite and PostgreSQL use a version 50 marker to model the occupied migration number. The current test checks both migration records, both preexisting label references, and the first-live-label projection before and after inserting a tombstone. Reopening also verifies cleanup of a view left by an unreleased build.

These commands ran from `api/` through `~/.flow-local/heavy.sh`.

| Command | Exit |
|---|---:|
| `env GOMAXPROCS=2 go build -p 1 ./...` | 0 |
| `env GOMAXPROCS=2 go vet ./...` | 0 |
| SQLite static-guard command below | 0 |
| SQLite focused label command below | 0 |
| `bash /tmp/codex-294-p3/verify-upgrade-review.sh mysql` | 0 |
| `bash /tmp/codex-294-p3/verify-upgrade-review.sh postgres` | 0 after an initial exit 75 while the shared database slot was occupied |

```sh
~/.flow-local/heavy.sh env -u FLOW_TEST_DATABASE_DRIVER -u FLOW_TEST_DATABASE_URL \
  GOMAXPROCS=2 TMPDIR=/tmp/codex-294-p3 go test -p 1 -count=1 -timeout 12m \
  ./cmd/server ./internal/store \
  -run 'Guard|Inventory|Reviewed|Invariant|Boundar|Callers|ColdContext|ResidentImageReaders|BorrowedSourceOrigin|WriterCoverage|Sweep'

~/.flow-local/heavy.sh env -u FLOW_TEST_DATABASE_DRIVER -u FLOW_TEST_DATABASE_URL \
  GOMAXPROCS=2 TMPDIR=/tmp/codex-294-p3 go test -p 1 -count=1 -timeout 8m \
  ./internal/store ./cmd/server \
  -run '^Test(LabelDeletion|UnusedProjectLabelDeletion|IssueLabelTombstoneMigrationUpgradeFrom50|SchemaMigrationsAreVersionedAndIdempotent|IssueAttributeFieldWidthMigration|IssueFieldCAS|LabelGroupingIsMultiMembership|IssueGroupPagingAndNotLabelFilters|IssueQueryLabelsIncludeAllAndNestedTrees|LabelDrivenQuery|LabelRoutes|DeletingLabelGroup|DeleteTeamLabelGroup|MCPSaveAndDeleteLabels|LegacyIssueReadAndLabelAuthorization|IssueRecordLabelGroups|LabelWorkflowReferencesDelete|WebhookDeliveryHidesTombstonedIssueLabels|LabelAndStateUpdatedEventsCarryEntity|BoundedSQLiteIssueAuthorizationPolicyRace)'
```

The database runner executed `go test -p 1 -count=1 -timeout 5m -v ./internal/store -run '^TestIssueLabelTombstoneMigrationUpgradeFrom50$'` under the shared lock. It started `mysql:8.4` and `postgres:17-alpine` one at a time with `--memory 1500m`. Both `docker rm -f -v` commands exited `0`. [Database runner](/tmp/codex-294-p3/verify-upgrade-review.sh) · [MySQL log](/tmp/codex-294-p3/mysql-upgrade-review.log) · [PostgreSQL log](/tmp/codex-294-p3/postgres-upgrade-review.log)

### Train 2 Restack

Git replayed all eight commits cleanly from `7099066d2` onto `d198fb0dc` (`origin/train/1208-1044`, PR #322) with rerere enabled. In `label_issue_cascade.go`, both `UPDATE` literals include `SET data=` and the `DELETE` literals include their targets and `WHERE`. Cascades with issue patches use journal batching. Ordinary transactions scan dirty entries by token and read their versions by key. The changelog matches the previous restack, including the entries from both sides. Recomputing the 101 guard hashes from source matched every pin.

The train's migration inventory lists `mysqlOAuthClientIndexVersion = 50`. Version 51 is free for the tombstones migration and its 50-to-51 upgrade test. The first MySQL run passed the writer-literal audit and burst test and failed restricted startup with MySQL error 1142 on `CREATE VIEW`. The restack used a fixture grant for that run. The privilege follow-up below restores the original CI grants and verifies the upgrade with those accounts.

| Previous train | Rebuilt train | Change |
|---|---|---|
| `2212d838b` | `cfc6dafae` | Durable cleanup queue and MySQL fixture grants |
| `13378bf35` | `bf79b12b5` | Remove deleted labels from open views |
| `e72a7dbae` | `19b34f985` | Preserve directory counts during cleanup |
| `b9a6c73e7` | `ff4a14252` | Retry issue writes during concurrent deletion |
| `e979bfa85` | `3c5d65be3` | Cover pending deletion through REST and MCP |
| `35e76bd5a` | `1e7acc14a` | Consolidate burst verification |
| `37f8ac36b` | `ddc14b963` | Verify migration 50 to 51 |
| `05f578fc8` | `83233eb33` | Record merge train verification |

| Command | Exit |
|---|---:|
| `git fetch origin` | 0 |
| `git rebase --onto d198fb0dc 7099066d2` | 0 |
| `GIT_SEQUENCE_EDITOR=true git rebase -i --autosquash d198fb0dc` | 0 |
| SQLite focused tests and full static-guard selector, first separate runs | 0 each |
| SQLite combined check below | 1 with missing shared Go cache archives for `cmd/server`, then 0 with the task-local cache |
| `go vet -p 1 ./...` | 0 |
| `go build -p 1 ./...` | 0 |
| MySQL `go test` for capture and burst below | 1 on restricted startup, then 0 with the fixture grants |
| MySQL `go test` for restricted server upgrade below | 0 |
| MySQL `docker run`, readiness, and `flow_capture` setup | 0 on both runs |
| `docker rm -f -v flow-codex-label294p3-restack-mysql` | 0 on both runs |

The Go checks ran from `api/` through `~/.flow-local/heavy.sh` with `GOMAXPROCS=2` and `TMPDIR=/tmp/codex-label294p3-restack`. The final SQLite check, vet, and build used `GOCACHE=/tmp/codex-label294p3-restack/go-build`.

```sh
guards='Guard|Inventory|Reviewed|Invariant|Boundar|Callers|ColdContext|ResidentImageReaders|BorrowedSourceOrigin|WriterCoverage|Sweep'
focused='^Test(RecordCaptureAnalysesEveryWriterLiteral$|EveryMetadataWriteStatementMovesTheMetadataRevision$|LabelDeletion|UnusedProjectLabelDeletion|LabelRoutes|DeletingLabelGroup|DeleteTeamLabelGroup|MCPSaveAndDeleteLabels|IssueRecordLabelGroups|WebhookDeliveryHidesTombstonedIssueLabels|BoundedSQLiteIssueAuthorizationPolicyRace|IssueLabelTombstoneMigrationUpgradeFrom50$|SchemaMigrationsAreVersionedAndIdempotent$|DocumentDetailAndTeamSettingsSQLBudget$)'
~/.flow-local/heavy.sh env -u FLOW_TEST_DATABASE_DRIVER -u FLOW_TEST_DATABASE_URL \
  GOMAXPROCS=2 TMPDIR=/tmp/codex-label294p3-restack GOCACHE=/tmp/codex-label294p3-restack/go-build \
  go test -p 1 -count=1 -timeout 12m ./internal/store ./cmd/server -run "$guards|$focused"
```

The MySQL runner used one `mysql:8.4` container with `--memory 2g`, the CI `flow_capture` schema grant, and the admin URL for fixtures that create restricted users. It ran the following under the lock with the restricted service still active for both checks. [Runner](/tmp/codex-label294p3-restack/mysql-capture-check.sh) · [First capture run](/tmp/codex-label294p3-restack/mysql-capture-initial.log.gz) · [Capture rerun](/tmp/codex-label294p3-restack/mysql-capture.log.gz) · [Server upgrade](/tmp/codex-label294p3-restack/mysql-server-upgrade.log.gz)

```sh
go test -p 1 -count=1 -timeout 20m -v ./internal/store \
  -run '^TestRecordCapture|^TestLabelDeletionBurstAndCancelledCommit$'
go test -p 1 -count=1 -timeout 20m -v -tags integration ./cmd/server \
  -run '^TestDefaultMetadataUpgradeWithRestrictedMySQL$'
```

### Migration Privileges

Commit `6aebc4775` follows reviewed tip `83233eb33`. Migration 51 creates only `issue_label_tombstones`. Startup checks the application schema for `issue_first_live_label`, including on databases that already recorded migration 51. The upgrade test verifies removal when the account can drop it. A separate MySQL test verifies that an account without `DROP` can start and query groups with the legacy view still present.

SQLite, MySQL, and PostgreSQL use one derived SELECT for the first-live-label projection. It preserves the indexed first-label lookup, JSON array order when that label is tombstoned, and MySQL's binary ID comparison and `utf8mb4_bin` collation. Both MySQL CI fixtures use their original grants. The restricted server test reapplies migration 51 from a version 50 schema.

#### MySQL EXPLAIN

On MySQL 8.4.13, `EXPLAIN FORMAT=JSON` compared the view from `83233eb33` and the derived SELECT using identical bindings in the same database. The fixture had 40,000 issues, including 10,000 with a tombstoned first label. Both runs returned `keep-a` with 30,000 issues and `keep-b` with 10,000. MySQL materialized both projections. Index choices, row estimates, and sort operations matched. The forest-read plans matched exactly, and the other two plans differed only in schema qualification within an attached condition. [Plan comparison](/tmp/codex-label294p3-privilege/mysql-explain-compare.log) · [Reviewed view run](/tmp/codex-label294p3-privilege/mysql-explain-reviewed.log) · [Probe source](/tmp/codex-label294p3-privilege/label_plan_probe_local_test.go)

| Statement | View cost | Derived cost | Indexes used by either plan |
|---|---:|---:|---|
| Forest attribute read | 451.49 | 451.49 | Attribute `PRIMARY`, tombstone `workspace_key` |
| Forest group sort | 451.49 | 451.49 | Attribute `PRIMARY`, tombstone `workspace_key` |
| SQL group and sort | 4748.79 | 4748.79 | Issue `PRIMARY`, `issue_attributes_value_idx`, tombstone `workspace_key`, and `<auto_key0>` on the materialized projection |

The forest grouping and sort used three statements in each run. SQL grouping and sort used one statement in each run. `TestDocumentDetailAndTeamSettingsSQLBudget` passed in SQLite and in MySQL with CI's scale-test settings. The extra MySQL run with application capture exceeded the team-settings PATCH budgets, using 63 to 66 statements against 61 and 88 against 85. CI enables `log_bin_trust_function_creators=1` before the scale tests, and the rerun in that mode passed the existing thresholds. [Application capture budget log](/tmp/codex-label294p3-privilege/mysql-sql-budget.log.gz) · [CI-mode budget log](/tmp/codex-label294p3-privilege/mysql-sql-budget-trigger.log)

#### Check Results

The runner ran from `api/` with `GOMAXPROCS=2` and `TMPDIR=/tmp/codex-label294p3-privilege`. It invoked Go and Docker through `~/.flow-local/heavy.sh`. The MySQL capture and restricted-upgrade checks used `log_bin=1` and `log_bin_trust_function_creators=0`. The runner contains the full targeted selectors and disposable database setup. [Runner](/tmp/codex-label294p3-privilege/check.sh)

| Command or runner step | Exit |
|---|---:|
| SQLite `go test -p 1 -count=1 -timeout 12m -v ./internal/store` with capture, metadata revision, cascade, burst, grouping, and 50-to-51 selectors | 0 |
| SQLite `go test -p 1 -count=1 -timeout 12m -v ./cmd/server` with upgrade, grouping, labels, and SQL-budget selectors | 0 |
| SQLite `go test -p 1 -count=1 -timeout 12m ./internal/store ./cmd/server -run "$guards"` using the full static-guard selector above | 0 |
| `go vet -p 1 ./...` | 0 |
| MySQL `go test -p 1 -count=1 -timeout 20m -v -tags integration ./cmd/server -run '^TestDefaultMetadataUpgradeWithRestrictedMySQL$'` | 0 |
| MySQL `go test -p 1 -count=1 -timeout 20m -v ./internal/store` with `^TestRecordCapture`, burst, cascade, grouping, and migration selectors | 0 |
| MySQL reviewed test binary and derived-query test overlay with `-run '^TestFirstLiveLabelExplainLocal$'` | 0 each |
| MySQL `go test -p 1 -count=1 -timeout 6m -v ./cmd/server` with SQL-budget and grouping selectors in application capture mode | 1 |
| `~/.flow-local/heavy.sh bash /tmp/codex-label294p3-privilege/check.sh mysql-budget` with the same budget and grouping selectors in CI scale-test mode | 0 |
| PostgreSQL `go test -p 1 -count=1 -timeout 8m -v ./internal/store -run '^Test(IssueFirstLiveLabelGrouping\|IssueLabelTombstoneMigrationUpgradeFrom50)$'` | 0 |
| `docker run` and readiness for each `mysql:8.4` and `postgres:17-alpine` container with `--memory 2g` | 0 each |
| `docker rm -f -v flow-codex-label294p3-privilege-mysql` and `docker rm -f -v flow-codex-label294p3-privilege-postgres` | 0 each |
| `gofmt -l` on changed Go files and `git diff --check` | 0, no output |

The full static-guard suite checked the three source pins updated by this change. The 543.56 ms burst p95 comes from the Part 3 replay above. The privilege follow-up passed `TestLabelDeletionBurstAndCancelledCommit` on MySQL and SQLite. [MySQL restricted upgrade](/tmp/codex-label294p3-privilege/mysql-restricted-upgrade.log) · [MySQL capture and grouping](/tmp/codex-label294p3-privilege/mysql-capture-and-grouping.log) · [PostgreSQL log](/tmp/codex-label294p3-privilege/postgres-grouping-and-tombstones.log) · [SQLite store log](/tmp/codex-label294p3-privilege/sqlite-store.log) · [SQLite server log](/tmp/codex-label294p3-privilege/sqlite-server.log.gz)

### MySQL Application Capture Budget

The team-settings PATCH budget overage reproduces on train base `d198fb0dc`. Each PATCH trace on branch `5e9956cb3` matches the corresponding train trace in statement text and order in both capture modes. The existing `TestDocumentDetailAndTeamSettingsSQLBudget` assertions measured these counts.

| Fixture | Budget | Application, train | Application, branch | Triggers, train | Triggers, branch |
|---|---:|---:|---:|---:|---:|
| Small, legacy | 61 | 66 | 66 | 55 | 55 |
| Small, bounded | 85 | 88 | 88 | 79 | 79 |
| Enlarged, legacy | 61 | 63 | 63 | 54 | 54 |
| Enlarged, bounded | 85 | 88 | 88 | 79 | 79 |

Application capture reads metadata row keys and SHA-256 hashes of the row data and policy fields. It records versions, dirty rows, and an event pending marker in SQL from the application. The diff against trigger mode is identical on both trees.

| Observed statement | Application minus triggers in every case | Additional difference in small, legacy |
|---|---:|---:|
| Point `SELECT` of keys and hashes from `workspace_metadata_records` | +2 | 0 |
| Same `SELECT` with `FOR UPDATE` | +4 | 0 |
| `INSERT INTO record_versions ... ON DUPLICATE KEY UPDATE` | +2 | 0 |
| `INSERT INTO record_journal_dirty ... ON DUPLICATE KEY UPDATE` | +2 | 0 |
| `INSERT INTO record_journal_event_pending ... ON DUPLICATE KEY UPDATE` | +1 | 0 |
| `SELECT workspace_id FROM workspace_states WHERE workspace_key=?` | 0 | +1 |
| `INSERT INTO workspace_authz_epochs ... ON DUPLICATE KEY UPDATE epoch=epoch+1` | 0 | +1 |
| `DELETE FROM record_journal_active WHERE tx_id=?` | -1 | 0 |
| `SET @flow_record_tx=''` | -1 | 0 |
| Net | +9 | +2 |

The runner used a detached worktree at `/tmp/codex-label294p3-budget/train` and one `mysql:8.4` container with a 2 GiB limit. Each invocation began with a fresh `flow_capture` schema under the same schema-scoped MySQL account. MySQL 8.4.13 had `log_bin=1` throughout. The runner set `log_bin_trust_function_creators=0` for application capture and `1` for trigger capture. A test-only Go overlay recorded the effective capture mode and SQL from the budget test's existing statement observer. [Runner](/tmp/codex-label294p3-budget/run.sh) · [Statement diff](/tmp/codex-label294p3-budget/statement-diff.txt.gz)

From each tree's `api/` directory, `~/.flow-local/heavy.sh` ran the following with `GOMAXPROCS=2`.

```sh
go test -p 1 -count=1 -timeout 6m -v -vet=off -overlay "$overlay" \
  ./cmd/server -run '^TestDocumentDetailAndTeamSettingsSQLBudget$'
```

| Command or runner step | Train exit | Branch exit |
|---|---:|---:|
| Budget selector, application capture | 1 | 1 |
| Budget selector, triggers | 0 | 0 |

`git worktree add --detach`, `docker run`, readiness, and `SET GLOBAL log_bin_trust_function_creators=1` exited `0` on the completed run. `node /tmp/codex-label294p3-budget/compare.mjs`, `docker rm -f -v flow-codex-label294p3-budget-mysql`, and `git worktree remove /tmp/codex-label294p3-budget/train` also exited `0`.

Two preliminary wrapper runs exited `1`. The first captured the train's failing counts before the overlay path was corrected to use `/private/tmp`. The second hit a missing shared Go cache archive before the test started. The completed run began with a fresh cache. [Train application log](/tmp/codex-label294p3-budget/train-application.log.gz) · [Branch application log](/tmp/codex-label294p3-budget/branch-application.log.gz) · [Train triggers log](/tmp/codex-label294p3-budget/train-triggers.log.gz) · [Branch triggers log](/tmp/codex-label294p3-budget/branch-triggers.log.gz)
