# #294 Part 2 label deletion replay

Part 1 tip `842194513` is the baseline. The default-buffer comparison measures `8ee148cbb` against that tip. Both replays used MySQL 8.4, a 2 GiB container, 40,000 issues, 80 seeded labels, 24 readers, three writers, and ten realtime streams. The fixture generator and gateway were pinned to `068f7577a653`. The three single-delete controls removed 542, 1,041, and 542 applied references. The burst included 22 unused and 23 referenced labels with 17,958 applied references. Percentiles use nearest rank and request stages can overlap. [Replay runner](/tmp/codex-294-p2/acceptance.sh) · [Stage calculations](/tmp/codex-294-p2/stages.mjs)

The MySQL cascade decodes label and triage fields in Go for list projections up to 8 KiB. `JSON_TABLE` extracts those fields inside MySQL for wider projections and legacy rows. Applied-only batches use `JSON_SET` for the label array, version, and timestamp. Issue projections, reference indexes, history, journal records, and the deletion event commit in one transaction.

## Request stages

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

## Readbacks

Each replay returned 45 `204`s. Each deleted label was absent from both label directories, had zero remaining applied references, and had one committed deletion event. Admin-only refusals returned `403`, retained 1,041 and 1,042 references in the two probes, and emitted zero events. The Part 2 replay recorded 414 successful direct legacy reads and 820 successful direct paged reads. The combined direct and background label probes recorded 1,459 `200`s and one background `503` from the metadata work budget. Three workflow-state reads also hit that budget. Background issue writes returned `200` or `201`. One background document write returned `503` after the editor save queue timed out. [Readback details](/tmp/codex-294-p2/measure-direct/mysql-default-diagnostic/observations.json)

## Other experiments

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

## Verification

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
