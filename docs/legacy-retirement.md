# Legacy Path Retirement

Inventory at `faf3a9731` on 2026-12-02. The plan covers the retirement of
optimization rollback paths in the current binary. Upgrade readers, database
formats, public routes and wire negotiation also appear where they constrain a
deletion. Trace those callers before deleting any code shared with bounded
production traffic.

## Settings

SQLite, MySQL and PostgreSQL all default to the new residency, hydration, journal
and server Sync V2 settings. Several optional adapters and browser capabilities
still default off in the source. Readiness, authorization, protocol negotiation
and supported data shapes also determine which path runs.

| Setting | Default | Selection and read sites at the baseline |
| --- | --- | --- |
| `FLOW_BOUNDED_METADATA` | On on all three databases | `off` keeps a full resident workspace image, legacy freshness and direct mutation dispatch. The implicit default also depends on hydration, journal mode and compatible shadow modes. Startup can still fall back for runtime layout, preparation or admission failures or explicit MySQL trigger capture without permission. `api/internal/store/database_features.go:20`, `api/internal/store/metadata_residency.go:142`, `api/internal/store/database.go:389`, `api/internal/store/bounded_metadata_prepare.go:27`. |
| `FLOW_RECORD_HYDRATION` | On on all three | Disables selected-input hydration, metadata record scopes and some scoped mutations when off. The original inputs and full mutation adapter take over. `api/internal/store/database_features.go:63`, `api/internal/store/metadata_record_scope.go:50`, `api/internal/store/scoped_record_mutation.go:26`, `api/internal/store/record_selection.go:51`, `api/cmd/server/general_bootstrap.go:105`. |
| `FLOW_RECORD_JOURNAL` | `on` on all three | `shadow` captures without serving from journal authority. `off` disables capture and tears down triggers. Journal readiness and per-workspace coverage still gate reads. `api/internal/store/record_journal.go:132`, `api/internal/store/journal_schema.go:25`, `api/cmd/server/sync_v2.go:33`. |
| `FLOW_METADATA_CATALOG` | Automatic with bounded metadata | `on` explicitly prepares, `off` skips startup preparation, and `shadow` enables the revisit/backfill worker with bounded metadata off. `api/internal/store/bounded_metadata_prepare.go:16`, `api/internal/store/metadata_catalog_backfill.go:432`, `api/internal/store/metadata_residency.go:153`. |
| YAML `server.database.recordJournalCapture`, Helm `database.recordJournalCapture` | YAML `auto`, Helm empty inherits `auto` | MySQL `auto` chooses trigger or application capture based on authority and persisted mode. `application` uses registered app writers without trigger DDL. Explicit `triggers` can fall back to legacy metadata on permission denial. SQLite and PostgreSQL use triggers. `api/internal/config/file.go:448`, `api/internal/config/config.go:314`, `deploy/helm/flow/templates/_config-file.tpl:69`, `deploy/helm/flow/templates/_helpers.tpl:282`, `api/internal/store/journal_schema.go:25`, `api/internal/store/database.go:542`. The `record-journal-capture` CLI provides the inverse capture-mode operation in `api/cmd/server/record_journal_capture.go:34`. |
| `FLOW_SYNC_V2` | On on all three | Off preserves classic change responses and realtime envelopes. The unset server default needs journal/epoch readiness for realtime, and journal endpoints check workspace coverage. `api/internal/store/database_features.go:75`, `api/cmd/server/sync_v2.go:24`, `api/cmd/server/sync_v2.go:33`, `api/cmd/server/realtime_budget.go:462`. |
| `FLOW_SYNC_MANIFEST` | Off | Enables capability manifests and participates in indexed surfaces and local-store authority. `api/cmd/server/sync_manifest.go:38`, `api/cmd/server/sync_manifest.go:91`, `api/cmd/server/resource_reads.go:84`, `api/cmd/server/local_store_shadow.go:35`. |
| `FLOW_INDEXED_READS` | Off | Opts into permission-bound records, resource windows and sync capabilities. Off keeps the old directory and response paths. `api/cmd/server/sync_manifest.go:156`, `api/cmd/server/record_reads.go:20`, `api/cmd/server/resource_reads.go:232`, `api/cmd/server/project_directory_api.go:144`, `api/internal/store/record_reads.go:449`. |
| `FLOW_RECORD_PEER_SYNC` | Off | Default Redis event envelopes. `on` uses compact journal hints when ready. `shadow` observes journal differences and requires bounded metadata off. `api/cmd/server/peer_change_consumer.go:22`, `api/cmd/server/peer_change_consumer.go:35`, `api/internal/store/metadata_residency.go:153`. |
| `FLOW_LOCAL_STORE` | On when the server prerequisites are ready | `off` withdraws local-store authority. Browser reads fall back to the API and stored data including the outbox is erased. `api/cmd/server/local_store_shadow.go:26`, `api/cmd/server/local_store_shadow.go:47`, `web/src/local-store-startup.ts:18`. |
| `FLOW_RECORD_ACCESS` | `on` | Project/initiative GET and HEAD use record authorization. `off` selects the full projection, `shadow` serves that projection while comparing authorization and JSON. `api/cmd/server/resource_access.go:17`, `api/cmd/server/resource_access.go:102`, `api/cmd/server/resource_access.go:114`, `api/cmd/server/auth.go:1299`. |
| `FLOW_NARROW_MUTATION_INPUTS` | On | Off expands callback inputs. In bounded writers, some families switch to another bounded implementation. `api/internal/store/mutation_inputs.go:12`, `api/internal/store/scoped_mutation.go:164`, `api/internal/store/sqlite.go:1707`. |
| `FLOW_NARROW_MUTATION_VERIFY` | Off | Adds a full callback oracle for narrow inputs and selected metadata mutations. Can bypass the narrow writer to run verification. `api/internal/store/mutation_verify.go:43`, `api/internal/store/record_verify.go:29`, `api/internal/store/scoped_record_mutation.go:26`. |
| `FLOW_DOCUMENT_RECORDS`, `FLOW_TRASH_RECORDS` | Off in the older adapters | `on` opts into selected document/trash records with hydration. `shadow` supports verification where selection is installed. Bounded document and trash handlers also have independently reached paths. `api/cmd/server/document_record_scopes.go:17`, `api/cmd/server/document_record_scopes.go:33`, `api/cmd/server/document_record_scopes.go:125`, `api/cmd/server/trash_record_scopes.go:44`, `api/cmd/server/document_list.go:21`. |
| `FLOW_DOCUMENT_RECORD_VERIFY` | Off outside shadow mode | Replays the document selector against canonical inputs. `api/internal/store/record_selection.go:38`, `api/internal/store/record_selection.go:51`. |
| `FLOW_PROJECT_RECORD_MUTATIONS`, `FLOW_INITIATIVE_RECORD_MUTATIONS` | Off in the older adapters | `on` with hydration installs selected portfolio inputs. Bounded point writers may be reached independently of these switches. `api/cmd/server/project_record_scopes.go:14`, `api/internal/store/verify_comparison.go:14`. |
| `FLOW_INTERNAL_CONVERSATION_RECORDS`, `FLOW_INTERNAL_CHAT_RECORDS` | Off | Selected internal conversation reads/writes and chat access instead of canonical adapters. Some legal inputs fall back if selection goes over budget. `api/cmd/server/internal_record_requirements.go:53`, `api/cmd/server/internal_record_requirements.go:131`, `api/cmd/server/chat_authorization.go:163`, `api/cmd/server/agent_runtime_session_tools.go:131`, `api/cmd/server/agent_worker_chat.go:323`. |
| `FLOW_MCP_PROJECT_RECORDS`, `FLOW_MCP_ISSUE_RECORDS`, `FLOW_MCP_AGENT_RECORDS`, `FLOW_MCP_WRITE_RECORDS` | Off | Opt-in MCP project/milestone reads, issue reads, agent session operations and write adapters, respectively. The default uses established tools and complete inputs where required. `api/cmd/server/internal_record_requirements.go:131`, `api/cmd/server/internal_record_requirements.go:142`, `api/cmd/server/mcp_tools.go:490`. |
| `FLOW_PRESENCE_MINIMAL` | On when the request asks for `X-Flow-Presence: minimal` | `off` overrides the header and returns the roster. The roster contract still applies to requests without the header. `api/cmd/server/presence_v2.go:14`, `api/cmd/server/realtime.go:1085`, `api/cmd/server/realtime.go:1129`. |
| `FLOW_SQLITE_SNAPSHOT_POOL` | On for file-backed single-writer SQLite in WAL mode | `off` sends reads through the existing pool. Retain unsupported database shapes and `FLOW_SQLITE_SNAPSHOT_CONNS` capacity tuning. `api/internal/store/sqlite_snapshot_pool.go:16`, `api/internal/store/database.go:817`. |
| YAML `server.documents.checkpoints`, Helm `documents.checkpoints` | MySQL/PostgreSQL on, SQLite off, Helm `null` inherits | Gates receipt acceptance after writer rollout confirmation. Off accepts full saves and drains acknowledged receipts when necessary. `api/internal/config/file.go:477`, `api/internal/config/config.go:300`, `deploy/helm/flow/templates/_config-file.tpl:87`, `deploy/helm/flow/templates/_helpers.tpl:290`, `api/internal/store/document_checkpoint_rollout.go:11`, `api/internal/store/document_checkpoints.go:245`. `documents confirm-rollout` records writer readiness. `documents unpack` is an offline downgrade operation. |
| `VITE_PAGED_ISSUES` | On unless exactly `false` | Off selects full issue bootstrap, legacy issue paths, planning bootstrap projections, unpaged realtime negotiation and the old local seed/resume policy. `web/src/lib/paged-issues.ts:2`; consumers below. Exposed via `Dockerfile:17`, `docker-compose.yml:6`, and Vite env. Helm selects the compiled image. |
| `VITE_SYNC_V2` | Off unless exactly `true` | Chooses client Sync V2, subject to server manifest capability, otherwise uses the directory bootstrap. `web/src/lib/sync-client.ts:14`, `web/src/lib/sync-client.ts:440`, `web/src/local-store-startup.ts:18`. |
| `VITE_APPLIED_REALTIME_CURSOR`, `VITE_BOUNDED_BROWSER_CACHE` | Both off unless exactly `true` | Switch to the last applied cursor and to bounded browser record caches, respectively. `web/src/lib/realtime-cache-limits.ts:6`, `web/src/lib/realtime-cache-limits.ts:10`, `web/src/hooks/use-workspace-realtime.ts:52`, `web/src/hooks/use-workspace-realtime.ts:55`. |
| `VITE_PROJECT_QUERY_WINDOWS`, `VITE_INITIATIVE_QUERY_WINDOWS` | Both off unless exactly `true` | With browser Sync V2 and server capabilities, selects query windows instead of the bootstrap/catalog path. `web/src/lib/query-window-surfaces.ts:9`, `web/src/lib/sync-client.ts:442`, `web/src/components/projects-page/projects-page.tsx:228`. |
| `VITE_DOCUMENT_WINDOWS`, `VITE_TRASH_WINDOWS`, `VITE_PEOPLE_WINDOWS`, `VITE_PICKER_WINDOWS` | All off unless exactly `true` | With sync capability, selects the corresponding resource adapters. Endpoint/authority fallbacks still apply. `web/src/lib/resource-window-adapters.ts:22`, `web/src/lib/api.ts:1914`. |
| `VITE_DISABLE_SW`, browser `flow:disable-sw` | Unset. The shell worker is on for production builds in supporting browsers. | `1` opts out of the app-shell worker and uses network navigation. This switch controls shell delivery independently of issue paging. `web/src/lib/service-worker.ts:13`. |

Environment-backed server settings can enter through process env, Compose,
`server.env` in the YAML file, Helm `config.env`, `config.file.server.env`, or
an external configuration ConfigMap and `extraEnv`. They have no individual
typed chart keys except for the two typed YAML settings listed above. The chart
and server apply process overrides before file settings. `api/internal/config/file.go:592`,
`api/internal/config/file.go:938`, `deploy/helm/flow/templates/_config-file.tpl:10`,
`deploy/helm/flow/templates/_configmap-env.tpl:72`, `.env.example:28`,
`docker-compose.yml:21`. Audit documentation, examples, fixture env and the
operator runbook when deleting each reader. Workspace `featureFlags` control
product capabilities such as initiatives and agent features. Write admission
and most point writers and point authorization have no separate deployment
flag. Their route/shape checks and bounded/hydration dispatch appear in the
source index. `api/cmd/server/write_admission.go:44`, `api/cmd/server/auth.go:1413`,
`api/internal/store/sqlite.go:1707`, `api/internal/store/cold_write.go:244`.

### Test and Request Selectors

| Selector | Default and effect | Read site |
| --- | --- | --- |
| `ForceFullMutationsForTesting` | False. Forces full inputs/writes by bypassing metadata-only, scoped, record and several point paths. Some tests use it to insert fixtures. | `api/internal/store/scoped_mutation.go:139`, `api/internal/store/scoped_mutation.go:155`, `api/internal/store/sqlite.go:1880`, `api/internal/store/metadata_mutation.go:16`, `api/internal/store/auth.go:1765`. |
| `SetResidentWritesForTesting`, `SetResidentWriteVerifyForTesting` | Resident writer on. Full callback oracle on in test binaries. | `api/internal/store/resident_document_write.go:78`, `api/internal/store/resident_document_write.go:123`, `api/internal/store/resident_document_write.go:130`, `api/internal/store/resident_document_write.go:217`. |
| `SetColdIncrementalPublicationForTesting`, `legacyMetadataPointRefusedForTesting` | Incremental publication and point-row attempts on. Force conservative publication or point refusal for tests. | `api/internal/store/cold_incremental.go:173`, `api/internal/store/legacy_metadata_point_rows.go:60`, `api/internal/store/legacy_metadata_point_rows.go:225`. |
| `BoundedMetadataViewForTesting`, `BoundedMetadataViewForWorkspacesForTesting` | By caller. Construct a bounded view over a fixture's canonical database and skip the normal coverage gate. | `api/internal/store/scoped_access.go:29`, `api/internal/store/selected_test_view.go:21`. |
| `RefuseDocumentCanonicalHydrationForTesting` | False. Injects coverage refusal for canonical document hydration. Keep refusal tests for the remaining reader. | `api/internal/store/document_read.go:111`. |
| `FLOW_TEST_BOUNDED_ACTIVATION` | Unset. Completes incomplete catalog collections between seeded phases of the scripted mixed-writer activation differential. | `api/internal/store/metadata_catalog_backfill.go:538`, `scripts/ci/go-test-bounded-activation.sh:7`. |
| `FLOW_LOADRIG_SEED_WRITER`, load rig `start` / `pair` | Bounded seed by default. `legacy` seeds through the original writer. `pair` drives the same scenario off then on. | `api/cmd/server/loadrig_seed_test.go:65`, `scripts/loadrig/loadrig.sh:13`, `scripts/loadrig/loadrig.sh:400`. |
| `FLOW_LOAD_LEGACY`, `FLOW_LOAD_PRESENCE_MINIMAL` | Both unset. `FLOW_LOAD_LEGACY=1` selects the old five-account workload and success-only freshness metric. `FLOW_LOAD_PRESENCE_MINIMAL=1` adds the minimal-presence header in that workload. | `api/cmd/server/memory_load_test.go:519`, `api/cmd/server/memory_load_test.go:532`. |
| `FLOW_P16_MEASURE_MODE` | Both `off` and `on` when unset. A value selects one portfolio record-writer arm of the allocation probe. | `api/cmd/server/alloc_test.go:39`. |
| `FLOW_P21_RECOVERY_DATABASE`, `FLOW_P21_RECOVERY_MODE` | Unset. A SQLite fixture path enables the loader probe and requires `legacy` or `resident`. | `api/internal/store/cold_start_test.go:117`, `api/internal/store/cold_start_test.go:132`. |
| `FLOW_SW530_FULL`, `FLOW_SW530_ROUTES` | Unset. CI rotates principals and credentials. The first setting expands the comparison to every pair and the second filters routes. | `api/cmd/server/route_sweep_test.go:242`, `api/cmd/server/route_sweep_test.go:51`. |
| `FLOW_LOCAL_STORE_EXPECT_PAGED`, acceptance `--paged`, `VITE_PAGED_ISSUES` Vitest stubs | Smoke test default is legacy when its expectation var is absent. Acceptance runs both unset and explicitly true builds, equivalent since the build default changed. Vitest stubs compare `false` with unset. | `web/e2e/local-store/shell.spec.ts:69`, `scripts/acceptance/run.sh:18`, `web/src/lib/api.test.ts:68`, `.github/workflows/ci.yml:392`. |
| Test `flags`, `bounded`, `legacy`/`literal`, `narrow-off`, `full`, `reload` modes | Each fixture declares its arms. Flags-off arms enable the old path with the same seed. Warm versus reload tests also exercise installed sources versus SQL, which remains a production invariant. | See the per-test index. For examples see `api/internal/store/discussion_inputs_test.go:133`, `api/cmd/server/team_mutation_fast_path_test.go:23`, `api/internal/store/mutation_inputs_test.go:30`. |
| HTTP `issues=paged`, `sync=2`, `X-Flow-Sync: summary`, `X-Flow-Presence: minimal`, `X-Flow-Projection` | Requests without a selector keep the existing public response and access policy. These are client contracts. | `api/cmd/server/sync_v2.go:39`, `api/cmd/server/presence_v2.go:14`, `api/cmd/server/realtime.go:1105`, `api/cmd/server/metadata_reads.go:9`. |

Budget and safety settings still control work, query size, diagnostics and
resource use on the surviving path. Keep `FLOW_METADATA_*` budget/queue
variables, `FLOW_COLD_*` capacity settings, `FLOW_RECORD_SPOOL_MAX_BYTES`,
`FLOW_BOUNDED_METADATA_STATS_INTERVAL` and the optional Redis result-cache
settings. `FLOW_SW550_WRITE` regenerates the route table in a guard test.

## Production Paths

Sizes are approximate physical lines in the relevant functions or file groups.
The direct Go index below covers 675 enclosing functions in 377 files (about
46,500 lines, including shared logic). The ranges here estimate the smaller
portions controlled by rollback. Confirm reachability before using those values
to estimate a deletion. Code using the same callback on a bounded cold request
or decoding historical inline rows can still be required in production.

| Path | Code and approximate size |
| --- | --- |
| Web issue rollback | About 70 production lines of dispatch and old-mode work. `web/src/lib/api.ts:439` (`fetchBootstrap` and issue writes/presence), `web/src/lib/api-client.ts:98` (`request`), `web/src/lib/bootstrap-navigation.ts:7` and `web/src/App.tsx:840` (planning projection), `web/src/lib/local-store-resume.ts:147` and `:255` (seed/resume bypass), `web/src/hooks/use-workspace-realtime.ts:203` and `:235` (stream/beacon), `web/src/lib/issue-collaboration.ts:217` (issue socket). Check the consumers of `issueCollectionPaged` independently because the local issue workspace itself holds a complete small collection. |
| Full resident image, boot fallback and reload/write coordination | Roughly 800-1,800 branch lines in the first shared core pass, plus the route sites in the index. `loadOrSeed`, `dispatchMutation`, `mutateFull`, `persistWorkspaceTx` in `sqlite.go`, `OpenDatabase`/`loadStartupMetadata`, and server `withColdMetadataRequest`, freshness and realtime fallbacks. `default_cold.go` (about 880 lines) and the `legacy_*` logical record helpers also handle bounded cold work. Delete only sections with proven flag-off-only callers. |
| Hydration bypass and broad callback inputs | Roughly 300-800 lines across `metadata_record_scope.go`, `scoped_record_mutation.go`, `scoped_mutation.go`, `metadata_mutation.go`, `mutation_inputs.go` and `sqlite.go`. Verify before removing `fullCallbackInput`, `compareMutationCallback`, `verifiedMetadataRecordMutationAdapter` and document verification in `record_selection.go` (roughly 600 lines of oracle plumbing across the verification files). Bounded overflow, canonical oversized inputs and transaction rebase have separate call sites. |
| Journal/catalog non-serving paths | Roughly 200-450 branch lines across `journal_schema.go` (`ensureRecordJournal`, `dropRecordJournalTriggers`), `record_journal.go` (mode and readiness), `database.go`, `bounded_metadata_prepare.go` and `metadata_catalog_{backfill,pass}.go`. Keep journal repair, versioned schema upgrades, capture reconciliation and per-workspace coverage. |
| Server and browser sync fallback | Roughly 150-350 dispatch/oracle lines across server `sync_v2.go`, `sync_manifest.go`, `realtime.go`, `peer_change_consumer.go`, `record_reads.go`, `local_store_shadow.go` and browser `sync-client.ts`, `query-window-surfaces.ts`, `realtime-cache-limits.ts`, `resource-window-adapters.ts`, `local-store-startup.ts`. Classic envelopes and legacy response bodies can be requested on a current fleet. Preserve explicit compatibility and fallback on unavailable capabilities. |
| Route selection and point authorization | Roughly 160-350 branch/oracle lines for project/initiative `requestResourceRead`, `serveResourceRead`, `shadowResourceAuthorization` in `resource_access.go`, `resourceAllowedLegacy` in server `auth.go`, and document/trash request mode checks in `document_record_scopes.go`, `document_list.go` and `trash_record_scopes.go`. `resource_authorization.go`, label authorization and `store/auth.go` also use bounded handoffs with separate bulk and COLD paths. Minimal presence adds a small configured override in `presence_v2.go`. |
| Point writes and internal record adapters | Roughly 150-400 mode/oracle lines across `project_record_scopes.go`, `internal_record_requirements.go`, `agent_runtime_session_tools.go`, `agent_worker_chat.go`, `chat_authorization.go` and `mcp_tools.go`. The resident document writer, `document_point_write.go`, related write files and `sqlite.go` share production overflow, lock and retry paths. Retire test switches separately after pinning their results. |
| Lock and publication | Roughly 100-300 legacy-only dispatch/publication lines to establish by caller review in `cold_write.go`, `metadata_residency.go`, `default_cold.go` and `cold_incremental.go`. `markInteractiveWrites`, `WithInteractiveWrite`, work admission, lock scheduling, `work_retry.go`, `snapshot_work.go` and SQLite read-pool concurrency are live. The pool override itself is about 4 production lines in `sqlite_snapshot_pool.go`. |
| Checkpoint/full-save compatibility | Request gate and operator downgrade plumbing in `document_checkpoint_rollout.go`, `document_checkpoints.go`, `document_body_packing.go`, `document_full_save.go` and server `document_checkpoints.go` (roughly 100-250 lines of mode-specific plumbing). Full saves are also normal for small documents, missing bases and unsupported splice shapes. Preserve acknowledged receipt recovery. |

## CI and Regression Coverage

Go index columns give the actual shard index under the baseline CI packing
inputs, then historical top-level seconds for SQLite and external databases.
SQLite plain uses 8 server and 3 store shards, race uses 28 and 14. PostgreSQL
and MySQL each use 12 server and 4 store shards and the `dialect` selection.
See `.github/workflows/ci.yml:727`, `.github/workflows/ci.yml:810`,
`.github/workflows/ci.yml:1183`, `scripts/ci/go-test-shards.json`,
`scripts/ci/go-test-selections.tsv` and `scripts/ci/go-test-shard.sh:146`.
The index applies the workflow's known-failure exclusions and reuses the exact
greedy weights and name hash. `tracked` runs in the separate Known Failing job,
and `-` means no assignment or recorded timing in that column. A shard can
change when any test name or weight changes. Weights in
`go-test-timings{,-dialect}.json` aggregate each parent's subtests.

The 609 comparison/matrix/rollout candidates account for about 902 SQLite race
runner-minutes and 628 combined external runner-minutes with recorded weights.
Twelve SQLite race candidates use hash assignment without a measurement. These
totals include candidate and oracle work and some protocol/compatibility tests
that keep their original coverage. Estimates below budget roughly one quarter
to one half of those weights for removing the redundant arms, with grouped
estimates rounded and the SQLite plain PR run measured separately later. CI
elapsed time depends on shard packing and the slowest job. Repack the matrix
after editing timings and verify all selected/known tests still exist.

| Web/other coverage | Job and weight at the baseline |
| --- | --- |
| `api.test.ts`, `issue-mutation-queue.test.ts`, `bootstrap-navigation.test.ts`, `use-workspace-realtime.test.ts` | `web-tests` static coverage profiles `critical`/`workflows`/`all` per the Vitest configs (`.github/workflows/ci.yml:104`). Vitest does not record comparable historical per-test weights in the repo. |
| `local-store/shell.spec.ts` | `e2e-shard` 4/4 runs one shared-bundle smoke, one rollback Vite build and the second smoke. Estimated 1-3 runner-minutes for the latter two steps. |
| `desktop-acceptance-project-activity.spec.ts` | Regular Chromium Browser E2E matrix split by Playwright. CI runs the paged build. The fixed fixture covers stale-read ordering. |
| `local-store/{authority,heap,kill-switch,shadow}.spec.ts` | Standalone Playwright profiles. The dev config forced the rollback build. The 50,000-issue heap comparator also accepts a per-engine `FLOW_LOCAL_STORE_HEAP_REFERENCE` override at `web/e2e/local-store/heap.spec.ts:202`. |
| `realtime-sync-negotiation.test.tsx`, `sync-record-state.test.ts`, `resource-windows.test.ts` and query-window/handoff component suites | Web coverage profiles. Retain request negotiation and explicit older-server fixtures during browser Sync V2 work. |
| Upgrade and MySQL write baseline | Infrastructure steps at `.github/workflows/ci.yml:1067` and `:1098`, and MySQL dialect shard 1 capture checks at `:1245`. Keep versioned migrations, journal permission behavior and a fixed binlog/write-amplification threshold. |
| Pinned acceptance seed/gateway and load rig | `.github/workflows/browser-acceptance.yml:40` runs one MySQL build in CI. The full acceptance command runs two equivalent web builds on each DB. Keep the pinned historical seed for upgrade testing. `scripts/ci/go-test-bounded-activation.sh` and `scripts/loadrig/loadrig.sh:13` are explicit/operator-run profiles. |
| Load and loader comparisons | `TestLoadUsers` selects the roughly 370-line `scaleLegacyUsers` fixture. It and `TestScaleWriteAllocations` require `loadtest` and have no CI shard or timing. `TestScaleRecoveryPrimitiveMeasurement` skips without a fixture path and maps to store shards `1/10/2/2` (SQLite unmeasured, dialect weight 0). The weight totals count the main index below. |

## Landing Order

Each package adds the replacement assertions with the original fixtures and
removes only the branches it can prove redundant. A package that depends on
an earlier deletion lands after that deletion. Keep warm and SQL-reopened
checks, relevant cancellation, authorization matrices and SQL/work budgets
where the old test exercised them. Record actual elapsed work by profile after
conversion. Rename or delete entries in both Go timing maps and update
`go-test-selections.tsv`, `known-failing-tests.txt` and any benchmark/guard
selector using an old test name. Every setting removal gets an Unreleased note
with operator action. Refresh the metadata and route inventories, reviewed
callers and borrowed-source pins only when the corresponding source changes.

1. **Paged web issues.** Delete the Vite override, client bootstrap/route/stream
   mode checks, old local-store size bypass, project-activity E2E rollback arm,
   duplicate shell build/run. Keep the API contracts and runtime response-based
   behavior used by the local store. Convert the Vitest and browser tests above.
   Pin endpoint and projection, two ordered versioned edits with final rows,
   own/remote event and cursor behavior, 512-issue startup selection, and the
   authorized store's bootstrap, checkpoint and offline shell. Keep the
   50,000-issue seed and check paged requests, storage and heap directly.
   Run the original 40 issue edits against the retained issue store. Exercise
   shadow checksum and count failures and quota refusal using directory records.
   The Activity fixture holds the empty GET, posts an update, then releases
   the old response and edits the acknowledged item. Remove `VITE_PAGED_ISSUES`
   from Vite, Docker, Compose, CI and configuration docs. Operators can drop the
   build argument or env. Estimate **1-3 CI runner-minutes**.
   The document collaboration client uses a constant until its socket work
   lands. Consolidate the acceptance runner and its guide after the document
   save work lands. That follow-up removes one image build and one run per
   backend in full acceptance.
2. **SQLite read pool and diagnostics.** Delete the pool kill switch and
   targeted catalog/callback comparison branches whose coverage is fully
   represented by fixtures. Remove `FLOW_SQLITE_SNAPSHOT_POOL` and
   `FLOW_NARROW_MUTATION_VERIFY` when their oracle callers are converted.
   Remove the `shadow` catalog mode after the journal repair golden covers a
   gap the old worker located. Retain automatic startup preparation and the
   explicit preparation tool. Convert `TestSQLiteSnapshotPool`,
   `TestScaleMetadataFieldsDifferential`, and catalog tests such as
   `TestScaleCatalogCursorMatchesLegacyOrder` to assert pool ownership, callback
   inputs, row order, events and checkpoint resume. Retain mixed-source
   verification while it is still reached on bounded traffic. Operators can
   drop the pool and verifier overrides and use preparation/health checks.
   Estimate **0-1 SQLite / <0.2 external runner-minutes**.
3. **Sync and peer rollout.** Remove the server `FLOW_SYNC_V2` override after
   converting the off arms of the sync/peer fixtures. Remove peer `shadow`
   diagnostics with journal/epoch goldens for duplicate, stale, pruned and
   unauthorized frames. Keep both active fleet protocols until deployment can
   move Redis peers together. Move browser `VITE_SYNC_V2`,
   `VITE_APPLIED_REALTIME_CURSOR`, `VITE_BOUNDED_BROWSER_CACHE`, query and
   people/picker windows in small commits only after enabling each on the
   remaining client/server path with capability and permissions tests. Apply
   the same criterion to `FLOW_SYNC_MANIFEST` and `FLOW_INDEXED_READS`. Convert
   `TestScaleManifestAndUnreadyRoutes`, `TestScaleLegacyConnectionsAndTokens`,
   `TestScaleOldWriterAndTombstoneFallback` and client sync/window tests to
   assert exact upserts/removals, visibility after revocation, event order,
   cursor replay and resync responses. Keep `FLOW_LOCAL_STORE` until removal
   has an explicit equivalent for authority withdrawal and outbox disposal.
   Announce dropped overrides and capability requirements. Estimate **1-2
   SQLite / 0.5-1 external runner-minutes**.
4. **Issue, workflow and notification mutation oracles.** Convert isolated
   families first and drop their broad callback branches where the always-on
   writer covers the same legal input. Keep the shared bounded/full fixture
   entry points until their remaining callers migrate. Pin the SQL rows,
   audit and realtime/webhook/outbox sequence, canceled/no-op behavior, and
   permission outcomes for `TestMutationFastPathsMatchFullPath`,
   `TestAdvancedScheduleTickerDifferential`, `TestAuditedMetadataEventsMatchFullPath`,
   discussion/reaction and triage batch comparisons. Include same-seed
   coalescing, fan-out, badge counts and replay. Defer label deletion, shared
   admission, cold lock and auth routing edits. Drop
   `FLOW_NARROW_MUTATION_INPUTS` and `ForceFullMutationsForTesting` only in the
   final shared callback cleanup. No operator change for test-only commits.
   Estimate **97-194 SQLite / 66-131 external runner-minutes** across the group.
5. **Internal and portfolio records.** After the current point-write work lands,
   retire the parallel conversation/chat/MCP adapters and the portfolio
   full-input arm per family. Convert internal chat, project/initiative,
   agent-session lifecycle and MCP comparisons using their requester and app
   principals. Assert row fields, allowed and refused actions, attribution,
   webhook delivery, reciprocal links and version after a SQL reopen. Protect
   large legal requests with an explicit bounded fallback where needed. Remove
   both `FLOW_INTERNAL_*_RECORDS`, all four `FLOW_MCP_*_RECORDS` and the two
   portfolio mutation overrides as each family ships. Document which prior
   settings become ignored. Estimate **3-7 SQLite / 5-10 external runner-minutes**
   for the internal-record group. Portfolio authorization is in the next group.
6. **Point authorization and documents.** Land after point-auth, document saves,
   collaboration, parity and the remaining point-write work. Remove the
   project/initiative access off/shadow route, deletion/auth legacy fixture
   branches, document/trash flags and resident-write test comparator. Convert
   `TestScalePermissionDifferentialResourceAccess`, document detail/share/auth
   tests, `TestScaleResidentDocumentWrite` and presence checks. Pin role and
   credential outcomes, revoked reads, private team filters, project links,
   trash/restore, authors, version and commit receipts, minimal presence
   request/response and delivery. Remove `FLOW_RECORD_ACCESS`,
   `FLOW_PRESENCE_MINIMAL`, `FLOW_DOCUMENT_RECORDS`, `FLOW_TRASH_RECORDS`,
   `FLOW_DOCUMENT_RECORD_VERIFY` and document-window build overrides when the
   corresponding contracts are verified. Remove the checkpoint acceptance
   override only once SQLite support and safe fleet rollout/downgrade are
   established. Retain full-save, historical readers and receipt recovery.
   Document the settings to drop from YAML/Helm and env. Estimate **35-71
   SQLite / 43-85 external runner-minutes** across the group.
7. **Required bounded startup and shared runtime.** After the in-flight lock
   files and the previous packages, fold residency, hydration, journal and
   startup catalog into the only normal open path. Separate migration and
   inspection entry points from the server's resident image. Replace silent
   startup fallback with explicit readiness/failure and tested journal repair,
   including MySQL application capture when trigger privileges are absent.
   Preserve the typed capture choice on MySQL while both supported capture
   methods are needed. Convert `TestBoundedStartupMatchesLegacy`,
   `TestScaleRollbackRoundTrip`, metadata upgrade, and residual bounded/full
   matrices to seeded upgrade, warm/reloaded outcome and failure goldens.
   Use the existing recovery probe seed with fixed startup expectations. Keep
   the current workload in `TestLoadUsers` and retain prior measurement reports.
   Assert persisted rows and order, event cursors/epochs, revocation and writer
   fairness/retry deadlines. Move load/activation fixtures off flags and
   replace CI MySQL import comparisons with fixed work limits. Delete the
   off-only resident image and reload/write branches only after accounting for
   bounded COLD facades and historical data readers. Remove
   `FLOW_BOUNDED_METADATA`, `FLOW_RECORD_HYDRATION`, `FLOW_RECORD_JOURNAL`,
   `FLOW_METADATA_CATALOG` and remaining test full-writer overrides. Document
   required journal/catalog readiness, environment key removal, and backup and
   recovery procedures. Estimate **88-177 SQLite / 43-87 external runner-minutes**.

Run the static guards and relevant plain/race and dialect selectors for each
Go package that changes. SQLite tests still exercise the active writer;
run one external database at a time during local checks. For web builds run
full lint and typecheck, converted Vitest files and changed browser specs.

## Source Index

Direct Go dispatch and selector references. Line and function sizes count the entire enclosing function, including shared code and comments. This is a call-site index for review. Follow the package plan to identify deletable branches inside mixed functions.

<details>
<summary>HTTP and server selector sites</summary>

```text
File (total LOC) | line:function/enclosing LOC [selectors]
account_collection_settings.go (43) | 10:requestAccountSettings/15 [residency]; 29:accountCollections/15 [residency]
advanced_features.go (4448) | 554:documentEditRefused/11 [residency]; 609:applyDocumentUpdate/260 [residency]; 2016:listProjectTemplates/12 [residency]; 4190:maintainAdvancedSchedulesAt/164 [residency]
agent.go (1122) | 389:getAgentSession/18 [internal]
agent_live_answer.go (90) | 75:agentRunOwnedBy/16 [residency]
agent_reply_notifications.go (337) | 27:notifyAgentReply/76 [residency]
agent_runtime_api.go (808) | 518:ensureWorkerRunCoding/36 [residency]
agent_runtime_connectors.go (502) | 125:discoverAgentRunConnectors/52 [residency]
agent_runtime_session_tools.go (242) | 119:workerChatAsksLoopQuestions/32 [residency,internal]; 190:workerChatSession/23 [internal]
agent_session_api.go (587) | 244:agentSessionTarget/39 [residency]
agent_session_lifecycle.go (86) | 13:sweepAgentLiveWorkspace/74 [residency]
agent_task_detail_authorization.go (78) | 34:legacyAgentTaskDetailAuthorization/27 [residency]
agent_task_list.go (180) | 11:listApplicationAgentTasks/121 [residency]
agent_worker_chat.go (2278) | 322:workerChatStoredReply/32 [residency,internal]; 373:workerChatStoredReplyStreaming/9 [residency,internal]; 577:update/38 [residency,internal]; 673:save/65 [residency]; 1657:resumeWorkerChat/41 [residency,internal]; 1699:workerChatStoredReplyOf/10 [residency,internal]; 2019:sweepWorkerChatWorkspace/77 [residency]
analytics_imports.go (335) | 155:listExports/54 [residency]; 210:getExport/42 [residency]
application_access.go (57) | 41:applicationAccessRead/11 [residency]
application_agents.go (1394) | 170:applicationConsentTeams/28 [residency]; 199:authorizedAgentTask/30 [residency]; 237:applicationTaskContext/116 [residency]; 527:deliverApplicationTask/116 [residency]; 661:executeBuiltinApplication/403 [residency]
application_webhooks.go (805) | 275:applicationWebhookClients/30 [residency]; 349:reconcileApplicationWebhooksWith/213 [residency]; 617:sweepAppUserNotifications/46 [residency]; 692:dispatchAppAssignmentNotifications/69 [residency]
auth.go (3361) | 87:authenticate/94 [residency]; 681:authorizeWorkspaceRequest/245 [residency]; 1298:resourceAllowed/13 [access]; 1312:resourceAllowedLegacy/958 [residency]; 2379:authSession/37 [residency]
auth_settings.go (230) | 112:workspaceAuthenticationFailure/44 [residency]
automation_intake.go (1146) | 561:runWorkflow/70 [residency]; 857:startWorkflowScheduler/27 [residency]; 1121:deletePushSubscription/26 [residency]
background.go (258) | 147:coldWorkerContext/11 [residency]
bootstrap_heap_budget.go (153) | 66:boundHydratedLegacyDownloads/39 [hydration]; 110:hydratedLegacySnapshotReservation/15 [residency]
bootstrap_stream.go (662) | 22:serializeLegacyBootstrap/28 [hydration]; 58:writeBootstrapWithFields/70 [hydration]; 548:encodeBootstrapValue/9 [hydration]
bounded_issue_lifecycle.go (119) | 14:deleteIssue/99 [residency]
bounded_portfolio_documents.go (91) | 11:updatePortfolioProject/29 [residency]; 41:createPortfolioDocument/35 [residency]; 77:deletePortfolioDocument/15 [residency]
bounded_views_personal.go (125) | 19:mutateSavedView/8 [residency]; 28:mutateSavedViewWithAggregate/48 [residency]; 115:sharedViewInputs/11 [residency]
bounded_workspace_isolation.go (63) | 29:skipUncoveredWorkspace/20 [residency]
chat_authorization.go (281) | 116:chatAuthorizedMutation/156 [residency,internal]
chat_bootstrap_headers.go (104) | 23:chatAuthorizedBootstrapHeaders/6 [residency]; 30:chatAuthorizedWorkflowHeaders/6 [residency]
chat_card_actions.go (402) | 293:chatRunQuickAction/93 [residency]
chat_card_metadata.go (28) | 10:chatCardMetadata/19 [residency]
chat_cards.go (330) | 210:chatSendUpdateForm/51 [residency]
chat_dm_agent.go (1304) | 683:chatDMAgentCall/84 [residency]; 1226:stopForUnlink/38 [residency]; 1268:chatDMMarkSessionRead/37 [residency]
chat_dm_commands.go (322) | 23:chatDMComment/23 [residency]; 169:chatDMInbox/89 [residency]; 277:chatDMLinkPreview/46 [residency]
chat_dm_jobs.go (444) | 96:startChatDMReplyJobs/83 [residency]
chat_group_agent.go (728) | 250:chatGroupBindings/54 [residency]
chat_group_requests.go (206) | 77:executeChatGroupRequest/86 [residency]
chat_initiative_bindings.go (542) | 376:queueChatInitiativeBindingEvent/65 [residency]; 444:chatSendInitiativeBindingUpdate/99 [residency]
chat_integrations.go (1057) | 285:chatSettingsMetadata/16 [residency]; 483:chatBindableTeamIDs/30 [residency]; 514:chatBindableTeamIDsRead/33 [residency]
chat_issue_threads.go (566) | 184:chatSyncIssueComments/111 [residency]
chat_message_actions.go (809) | 746:processChatMessageResult/64 [residency]
chat_message_intake.go (84) | 35:chatMessageIntakeExists/32 [residency]
chat_notifications.go (713) | 107:queueChatDomainEvent/219 [residency]; 327:processChatNotification/109 [residency]; 536:chatSendInitiativeUpdate/88 [residency]; 644:chatSendIssueCardFrom/30 [residency]; 675:chatRefreshIssueCards/39 [residency]
chat_personal_notifications.go (323) | 57:dispatchChatNotifications/38 [residency]; 164:processChatPersonalNotification/60 [residency]; 238:chatPersonalNotificationItem/86 [residency]
chat_point_read.go (81) | 16:chatAuthorizedPointRead/14 [residency]
chat_requests.go (648) | 493:chatRecordRequestAsk/32 [residency]; 528:chatSendRequestResult/27 [residency]; 577:chatSendRequestStatus/72 [residency]
chat_team_bindings.go (801) | 147:chatBindingViews/66 [residency]; 283:chatBindingPermitted/61 [residency]
chat_unfurl.go (697) | 396:chatLinkPreviewFor/191 [residency]
chat_update_cards.go (551) | 393:chatSendProjectUpdate/131 [residency]
chat_workflows.go (823) | 472:processChatClaimedJob/49 [residency]; 522:processChatJob/34 [residency]
code_host_accounts.go (1301) | 601:codeHostWorkspaceURLKey/20 [residency]
code_webhooks.go (837) | 529:webhookConnection/20 [residency]
coding_actor_access.go (136) | 63:codingIssueReadable/38 [residency]
coding_environments_api.go (1265) | 158:codingEnvironmentAccess/30 [residency]; 190:codingWorkspaceKey/15 [residency]
coding_webhook_dispatch.go (641) | 178:dispatchCodingWebhook/55 [residency]
cold_authorization.go (133) | 25:withColdMetadataRouteMux/27 [residency]; 98:legacyColdAuthorizationRepository/36 [residency]
cold_dispatch.go (56) | 38:withColdMetadataRequest/19 [residency]
cold_dispatch_api_keys.go (483) | 28:coldWorkspaceData/44 [residency]; 75:createAPIKeyWithStore/98 [residency]; 175:updateAPIKeyWithStore/94 [residency]; 296:revokeAPIKeyWithStore/36 [residency]; 338:revokeMCPAuthorizationsWithStore/41 [residency]
cold_dispatch_oauth.go (122) | 19:listAuthorizedApplicationsWithStore/66 [residency]
collection_authorization.go (45) | 24:boundedHotCollectionAuthorization/22 [residency]
comment_actions.go (475) | 35:startCommentActions/40 [residency]; 90:generateCommentActions/154 [residency]; 320:listCommentActions/38 [residency]; 359:resolveCommentAction/88 [residency]
connector_oauth.go (486) | 112:connectorForRequest/39 [residency]
cycle_capacity.go (290) | 206:decorateCycleCapacity/37 [residency]
dashboards_content_search.go (1603) | 1528:filterSuggestions/57 [residency]
delivery_scheduler.go (252) | 200:prepareDueNotificationDeliveries/39 [residency]
document_checkpoints.go (748) | 160:stageDocumentSnapshot/116 [checkpoint]
document_detail_output.go (113) | 15:streamDocumentDetail/4 [checkpoint]
document_list.go (249) | 16:serveDocumentRecordList/86 [residency,record]
document_notifications.go (511) | 127:workspaceMemberDirectory/65 [residency]
document_permissions.go (260) | 46:replaceDocumentPermissions/89 [residency]
document_read_authority.go (250) | 153:documentHistoryAuthorization/31 [residency]; 202:serveAuthorizedDocumentHistory/49 [residency]
document_record_scopes.go (302) | 17:documentRecordMode/12 [hydration,record]; 33:documentRecordScope/21 [record]; 125:documentAuthorizationMetadata/133 [residency,record]; 279:readDocumentWorkspaceData/24 [residency,record]
draft_records.go (58) | 19:draftRecordValidator/40 [residency]
enterprise_identity_integrations.go (1055) | 194:verifyIdentityProvider/86 [residency]; 872:processIntegrationDelivery/144 [residency]
erasure_read.go (22) | 10:eraseMemberWorkspaceID/13 [residency]
event_source.go (1005) | 129:BuildEventSource/202 [residency]; 731:sharedEventFrame/27 [sync]
fallback_authorization.go (233) | 158:boundedFallbackAuthorization/57 [residency]
file_signing_authority.go (196) | 103:readable/28 [residency]
files_api.go (860) | 640:signedFileSignerReadable/40 [residency]; 705:signedFileURLs/44 [hydration]
former_member_collaboration.go (168) | 106:refuseFormerMemberCollaborationUpdate/63 [residency]
general_bootstrap.go (447) | 90:writeGeneralBootstrapBounded/358 [hydration]
github_app.go (735) | 356:checkGitHubAppMember/21 [residency]; 683:classicGitHubSync/13 [residency]
gitlab_integration.go (708) | 669:rotateDueGitLabTokens/40 [residency]
internal_record_requirements.go (280) | 51:mutateInternalConversation/14 [hydration,internal]; 131:internalRecordsEnabled/7 [internal]; 141:internalToolRecordFamily/16 [internal]; 215:internalProjectTool/51 [internal]; 267:internalIssueToolFields/14 [internal]
issue_attachment_context.go (21) | 9:issueAttachmentContext/6 [residency]; 16:issueAttachmentUpsertContext/6 [residency]
issue_child_authorization.go (150) | 91:boundedIssueWriteAuthorizationMetadata/60 [residency]
issue_label_authorization.go (37) | 18:boundedIssueLabelPointAuthorization/20 [residency]
issue_permissions.go (350) | 87:findIssueForPermissions/21 [residency]; 109:listIssuePermissions/15 [residency]
issue_read_freshness.go (152) | 23:issueReadUsesSQL/18 [residency]
issue_record_aliases.go (477) | 82:buildIssueRecordAuthorizationData/61 [residency]; 391:resolveIssuePathReference/25 [residency]
issue_records_api.go (1141) | 59:issueRecordsQuery/58 [residency]; 218:issueRecordsBootstrap/16 [residency]; 297:createIssueRecord/83 [residency]; 491:updateIssueRecord/259 [residency]
issue_request_access.go (85) | 28:requestIssueQueryAccess/30 [residency]
issue_share.go (115) | 76:getSharedIssue/40 [residency]
issues_query.go (1000) | 42:listIssues/146 [residency]
json_stream.go (200) | 32:writeStreamedJSONFields/40 [hydration]; 152:encodeStreamedStruct/49 [hydration]
legacy_issue_denial.go (33) | 25:boundedEmptyLegacyIssueDenial/9 [residency]
local_store_shadow.go (166) | 26:localStoreDisabled/8 [sync]; 35:localStoreAllowed/4 [sync]; 67:stampLocalStoreResponse/22 [sync]
loop_output_contract_extraction.go (785) | 398:loopRunContract/3 [residency]
loop_runtime.go (1766) | 115:listLoopRuns/34 [residency]; 351:startLoopRun/153 [residency]; 1329:teamKeyAllowed/15 [residency]; 1563:runDueLoops/54 [residency]; 1618:setLoopNextRun/31 [residency]
loop_settings.go (185) | 81:getLoopConfig/9 [residency]; 137:updateLoopSettings/9 [residency]
loop_triggers.go (793) | 587:dispatchLoopTriggers/109 [residency]
main.go (7715) | 168:main/245 [residency]; 433:newHandler/785 [residency]; 1288:accountBootstrap/26 [residency]; 1325:bootstrap/78 [residency]; 1942:uploadWorkspaceLogo/85 [residency]; 2116:deleteWorkspaceLogo/29 [residency]; 2146:createTeam/163 [residency]; 2734:workspaceDataWithError/43 [residency]; 2811:listNotifications/70 [residency]; 3448:createIssue/72 [residency]; 3686:updateProject/28 [residency,record]; 3789:updateInitiative/36 [residency]; 4872:createProjectUpdate/91 [residency]; 5151:updateIssue/108 [residency]; 5260:batchUpdate/185 [residency]; 5653:createRelation/44 [residency]; 6004:attachmentVisible/81 [residency]
manifest.go (102) | 12:manifestScaleManifest/91 [sync]
mcp_tools.go (1965) | 54:runFlowTool/424 [residency,internal]; 483:mcpWorkspaceDataForTool/130 [internal]
membership_authorization.go (101) | 71:boundedMembershipAuthorization/31 [residency]
metadata_prepare.go (92) | 32:metadataPrepare/61 [residency,journal,catalog]
metadata_source.go (532) | 86:buildPulseEventSource/188 [residency]
notification_settings.go (163) | 55:dispatchNotificationDigests/83 [residency]
notification_state.go (184) | 101:scopedNotificationState/79 [residency]
notifications_workflow.go (2487) | 49:getNotificationPreferences/56 [residency]; 106:updateNotificationPreferences/48 [residency]; 243:acknowledgeDesktopNotifications/31 [residency]; 317:dispatchNotificationEmails/97 [residency]; 1264:listTeamLabels/15 [residency]; 1330:updateTeamLabel/94 [residency]; 2144:maintainCycleSchedule/59 [residency]
oauth_app_manifest.go (625) | 510:exportOAuthApplicationManifest/49 [residency]
oauth_mcp_auth.go (477) | 289:oauthRequestUser/9 [residency]
oauth_platform.go (381) | 243:githubAppUsers/25 [residency]
owned_images.go (214) | 55:ownedImageAccess/24 [residency]; 112:resolveWorkspaceLogo/18 [residency]
paged_realtime.go (581) | 35:pagedPresenceFor/54 [residency]; 126:legacyPagedRealtimeEvent/199 [residency]; 340:writePresenceResponse/16 [residency]
parity_core.go (1130) | 51:listProjectRelations/41 [residency]; 182:resourceHistory/14 [residency]; 197:listInitiativeRelations/43 [residency]; 349:listDocumentDrafts/38 [residency]; 555:documentContentHistory/58 [residency]; 640:createReleaseNote/30 [residency]; 1101:createAIPromptProgress/30 [residency]
peer_change_consumer.go (405) | 22:recordPeerSyncMode/12 [peer]; 35:recordPeerSyncMode/26 [peer]; 80:syncPeerWorkspace/219 [peer]; 367:pollPeerChanges/19 [peer]
personal_data.go (886) | 608:refuseSoleAdmin/29 [residency]; 767:eraseMember/120 [residency]
preference_records.go (248) | 60:preferenceReviewVisible/25 [residency]; 107:preferenceMetadata/25 [residency]
presence_v2.go (64) | 14:minimalPresenceRequest/4 [presence]
project_directory_api.go (230) | 20:listProjectRecords/188 [residency,sync]
project_record_scopes.go (249) | 14:projectRecordMutationsEnabled/11 [hydration,record]; 161:projectRecordScope/77 [record]; 241:projectRecordHandler/9 [record]
public_api_records.go (431) | 28:getTeamRecord/62 [residency]; 130:getIssueLabelRecord/105 [residency]; 263:getProjectRecord/76 [residency,access]; 341:getInitiativeRecord/76 [residency,access]
public_api_resources.go (1719) | 308:listTeamsConnection/16 [residency]; 347:listUsersConnection/16 [residency]; 392:listWorkflowStatesConnection/16 [residency]; 431:listIssueLabelsConnection/42 [residency]; 525:listProjectsConnection/50 [residency]; 586:listProjectMilestonesConnection/38 [residency]; 627:listInitiativesConnection/35 [residency]; 665:listDocumentsConnection/74 [residency]; 1436:listCommentsConnection/277 [residency]
pulse_diff.go (612) | 252:pulseSourceRead/12 [residency]; 313:listProjectUpdates/76 [residency]; 501:listInitiativeUpdates/70 [residency]
pulse_feed.go (879) | 456:pulseRequestContext/51 [residency]; 539:getPulseFeed/93 [residency]; 646:postPulseSeen/67 [residency]
pulse_settings.go (298) | 109:preparePulseSummaries/176 [residency]
pulse_summary.go (728) | 80:pulseSummaryRequestContext/29 [residency]; 232:pulseSummaryUpdates/82 [residency]; 469:pulseSummaryWorkspaceKey/13 [residency]; 483:pulseSummaryNotification/24 [residency]; 525:loadPulseSummary/54 [residency]
realtime.go (1217) | 833:presenceDocumentPermission/21 [residency]; 1068:updatePresence/77 [residency,presence]; 1146:listPresence/41 [residency]
realtime_budget.go (682) | 461:replayBudgetedPage/26 [sync]
realtime_collaboration.go (1016) | 431:handleCollaborationCommand/208 [residency,checkpoint]; 772:socketDocumentRole/37 [residency]; 836:socketIssue/39 [residency]
realtime_entity_payloads.go (488) | 136:pagedPulseSourceEvent/113 [residency]
realtime_event_policy.go (535) | 316:projectVisible/14 [residency]
record_authorization.go (141) | 18:projectRecordAuthorizationMetadata/124 [residency,record]
record_journal_capture.go (94) | 34:recordJournalCaptureCommand/61 [residency,journal,catalog]
record_reads.go (99) | 12:syncRecords/40 [sync]; 64:syncBatch/36 [sync]
record_suggestions.go (56) | 20:pruneProjectRecordSuggestions/37 [residency,record]
recurring_issues.go (587) | 105:createRecurringOccurrence/38 [residency]; 206:normalizeLegacyRecurringIssues/56 [residency]
recurring_issues_api.go (266) | 123:createTeamRecurringIssue/144 [residency]
recurring_occurrence_tick.go (19) | 11:generateRecurringWorkspaceTick/9 [residency]
redis_coordination.go (429) | 20:publishRealtime/30 [peer]; 68:startCoordination/63 [peer]; 134:receiveRemoteEvent/30 [peer]; 308:applyRemoteEvents/42 [peer]; 351:applyLegacyRemoteEvents/64 [residency]
release_ci_api.go (997) | 73:pipelineForAccessKey/41 [residency]
releases_api.go (381) | 29:setIssueReleases/85 [residency]
resource_access.go (170) | 17:recordAccessMode/10 [access]; 39:requestResourceRead/56 [residency]; 102:shadowResourceAuthorization/8 [access]; 113:serveResourceRead/34 [access]; 148:shadowResourceRecord/23 [access]
resource_authorization.go (144) | 34:boundedPointResourceAuthorization/19 [residency]
resource_reads.go (760) | 80:resourceReadsScaleManifest/46 [hydration,sync]; 228:scaleRecords/11 [sync]; 252:scaleDocumentMetadata/57 [residency]; 549:scaleHistory/76 [residency]; 729:resourceReadsScaleChanges/32 [sync]
reviews_api.go (560) | 29:listReviews/11 [residency]
scim.go (1124) | 628:unlinkedSCIMTeams/32 [residency]; 717:listSCIMGroupResources/43 [residency]; 1034:scimWorkspaceSettings/8 [residency]; 1046:scimTeamForGroup/26 [residency]; 1073:scimTeamForGroupContext/11 [residency]; 1104:scimRole/21 [residency]
scoped_access.go (49) | 13:workspaceDataScoped/37 [residency]
settings_features.go (2637) | 439:listWorkspaceLabels/16 [residency]; 981:createProjectStatus/44 [residency]; 1026:updateProjectStatus/53 [residency]; 1080:deleteProjectStatus/38 [residency]; 1119:reorderProjectStatuses/44 [residency]; 1197:createWorkspaceIssueTemplate/28 [residency]; 1226:updateWorkspaceIssueTemplate/39 [residency]; 1266:deleteWorkspaceIssueTemplate/29 [residency]; 1460:createAPIKey/25 [residency]; 1490:updateAPIKey/68 [residency]; 1562:rotateAPIKeySecret/15 [residency]; 1578:revokeAPIKey/9 [residency]; 1590:listOAuthApplications/14 [residency]; 1607:getOAuthApplication/18 [residency]; 2468:createDocumentTemplate/28 [residency]; 2497:updateDocumentTemplate/42 [residency]; 2540:deleteDocumentTemplate/31 [residency]
storage_maintenance.go (252) | 186:purgeExpiredTrash/67 [residency]
sync_manifest.go (227) | 38:syncFlagEnabled/8 [sync]; 47:syncV2CapabilityAdvertised/3 [sync]; 91:syncManifest/81 [sync]; 173:marshalSyncJSON/20 [residency]
sync_v2.go (868) | 24:syncV2RealtimeEnabled/9 [journal,sync]; 34:syncV2Journal/4 [journal,sync]; 637:projectCommittedChange/138 [journal]
team_archive.go (170) | 137:purgeExpiredTeams/25 [residency]
team_create.go (48) | 25:recordCreatedTeamMemberAudit/24 [residency]
team_member_api.go (868) | 143:teamMemberNames/33 [residency]; 386:teamForMemberRequest/106 [residency]; 501:listTeamMemberships/33 [residency]; 537:putTeamMembership/53 [residency]; 597:deleteTeamMembership/54 [residency]; 666:syncTeamMemberships/133 [residency]
team_membership_authorization.go (91) | 32:boundedTeamMembershipAuthorization/14 [residency]
team_resource_authorization.go (97) | 31:boundedTeamResourceAuthorization/16 [residency]
team_resource_reads.go (71) | 35:listTeamResources/37 [residency]
team_settings_scheduler.go (169) | 13:maintainTeamSettings/157 [residency]
team_slack_notifications.go (337) | 46:dispatchTeamSlackEvent/127 [residency]
trash_record_scopes.go (68) | 44:documentTrashAuthorizationHeaders/14 [residency,record]; 59:trashRecordRestoreScope/10 [record]
trash_uploads.go (79) | 32:releaseTrashedUploads/48 [residency]
triage_intelligence.go (1461) | 147:pruneIssueSuggestionTargets/40 [residency]; 200:generateTriageIntelligenceForIssues/72 [residency]; 1170:previewIssueSuggestions/27 [residency]; 1219:listIssueSuggestions/76 [residency]; 1298:refreshIssueSuggestions/29 [residency]; 1336:updateIssueSuggestionState/73 [residency]
triage_intelligence_ai.go (1045) | 238:runTriageIntelligence/23 [residency]; 418:requestTriageAIPlan/56 [residency]
webhook_children.go (230) | 82:webhookChildEntity/91 [residency]
webhook_delivery.go (1478) | 427:dispatchWebhookEvent/74 [residency]; 504:enqueueWebhookEvent/77 [residency]; 684:describeWebhookEvent/256 [residency]; 1328:disableFailingWebhook/50 [residency]; 1380:recordWebhookFailure/39 [residency]
workspace_deletion.go (255) | 66:purgeWorkspace/104 [residency]
workspace_freshness.go (367) | 107:ensureCurrentWorkspace/55 [peer]; 256:reloadWorkspaceTo/104 [residency]
```

</details>

<details>
<summary>Store selector sites</summary>

```text
File (total LOC) | line:function/enclosing LOC [selectors]
account_collection_read.go (112) | 42:BeginAccountCollectionRead/71 [residency]
account_read.go (200) | 45:BeginAccountRead/69 [residency]
advanced_schedule_inputs.go (229) | 38:BeginAdvancedScheduleRead/22 [residency]
agent_reply_write.go (459) | 133:loadAgentReplyIssueInputs/63 [narrow]
agent_session_stream.go (642) | 191:legacySessionCanonicalOwnerOpen/14 [residency]
agent_session_write.go (563) | 301:MutateAgentSessionLifecycle/263 [residency]
agent_task_resources.go (203) | 14:ReadAgentTaskResource/22 [residency]
agent_web_access_migration.go (152) | 59:agentWebSearchFirstEnabled/29 [residency]; 116:migrateWorkspaceAgentWebAccess/37 [residency]
appending.go (159) | 27:MutateWorkspaceAppending/8 [residency]; 36:MutateWorkspaceAppendingWithAggregate/22 [residency]
application_access.go (539) | 52:BeginApplicationAccessRead/72 [residency]; 463:BeginApplicationListRead/7 [residency]
application_agents.go (495) | 62:ApplicationByUser/23 [residency]; 86:ListApplications/18 [residency]; 332:decorateAppUser/23 [residency]
application_hooks.go (60) | 14:ApplicationWebhookWorkspaceCount/47 [residency]
application_identity.go (123) | 40:SyncAllApplicationIdentities/24 [residency]
application_task_context_read.go (838) | 63:BeginApplicationTaskContextRead/101 [residency]
application_webhook_reconcile_read.go (306) | 156:BeginApplicationWebhookInstallationsRead/22 [residency]; 251:BeginApplicationWebhookClientsRead/56 [residency]
application_webhook_sweep_read.go (296) | 16:BeginApplicationWebhookSweepRead/96 [residency]; 156:BeginApplicationSLAEventRead/68 [residency]
ask_status_read.go (125) | 38:BeginAskStatusRead/88 [residency]
attachment_index.go (148) | 48:migrateAttachmentIndex/68 [residency]
attachment_visibility_read.go (133) | 44:BeginAttachmentVisibilityRead/45 [residency]
auth.go (2717) | 72:ensureAuthTestFixture/68 [residency]; 1065:projectBootstrapForUser/187 [residency]; 1751:cleanupTeamMemberData/33 [full]; 2674:ViewerVisibilityKeys/44 [residency]
bootstrap_body_projection.go (1193) | 713:beginBootstrapBodyProjectionWithOptions/97 [residency]
bootstrap_content_walk.go (306) | 41:walkBoundedBootstrapContentRecords/88 [residency]
bootstrap_issue_walk.go (357) | 29:walkBoundedBootstrapIssueRows/124 [residency]
bootstrap_projection_read.go (509) | 191:beginIssueBootstrapRead/155 [residency]
bounded_discussion_write.go (523) | 117:mutateBoundedIssueDiscussion/323 [residency]
bounded_metadata_prepare.go (290) | 16:metadataCatalogAutoEnabled/10 [catalog]; 27:loadStartupMetadata/57 [residency]
bounded_portfolio_documents.go (745) | 14:UpdatePortfolioProject/10 [residency]; 365:CreatePortfolioDocument/8 [residency]
bounded_record_mutation.go (305) | 34:residentRecordWriterReady/8 [narrow]; 43:mutateResidentRecords/158 [narrow]; 236:residentWebhookNeeded/45 [residency]
bounded_recovery.go (1171) | 215:validateResidentBackfill/24 [journal]
bounded_views_personal.go (482) | 62:MutateSavedViewRecords/41 [residency]
chat_display_read.go (231) | 55:BeginChatDisplayRead/134 [residency]
chat_event_policy_read.go (148) | 50:BeginChatEventPolicyRead/99 [residency]
chat_request_ask_write.go (330) | 24:CreateChatRequestAsk/293 [residency]
coding_environments.go (1236) | 1143:migrateWorkspaceCodingEnvironments/61 [residency]
coding_pull_requests.go (332) | 280:IntegrationConnections/19 [residency]
cold_dispatch.go (90) | 26:WithColdMetadataRead/15 [residency]; 46:WithColdMetadataMutation/30 [residency]; 77:validateColdMetadataMutation/14 [narrow,full]
cold_incremental.go (1980) | 177:SetColdIncrementalPublicationForTesting/51 [point]; 232:captureColdPublishBase/65 [point]; 301:coldPublishReloadState/15 [point]; 331:reloadKnownPublication/21 [point]; 427:reloadResidentWorkspaceFromKnown/36 [point]; 501:coldPublicationKnown/14 [point]
cold_metrics.go (344) | 324:LogMetadataCatalogCompleteness/21 [residency]
cold_read_owner.go (188) | 92:RefreshColdMetadataRead/9 [residency]; 105:BeginColdMetadataRead/16 [residency]
cold_write.go (553) | 262:withColdMutation/14 [narrow,full]
collaboration_document_read.go (706) | 101:beginCollaborationDocumentRead/211 [residency]
comment_action_generation.go (58) | 10:InstalledViewerRole/23 [residency]; 37:AdmitMetadataOutputValue/22 [residency]
comment_action_write.go (671) | 310:mutateBoundedCommentActionProposal/362 [residency]
content_offload.go (1818) | 1194:canPackDocumentRecord/6 [checkpoint]
cycle_schedule_inputs.go (469) | 45:BeginCycleScheduleRead/29 [residency]
cycle_schedule_native.go (214) | 170:reserveCycleScheduleClone/45 [narrow]
cycle_schedule_write.go (1225) | 304:mutateBoundedScopedImage/538 [residency]
database.go (1092) | 385:boundedMetadataRuntimeFallback/3 [residency]; 389:OpenDatabase/272 [residency,journal,catalog,checkpoint,pool]; 772:ExecContext/26 [journal]
database_features.go (77) | 63:recordHydrationEnabled/3 [hydration]; 69:RecordHydrationEnabled/4 [hydration]; 75:SyncV2Enabled/3 [sync]
default_cold.go (885) | 608:coldLegacyMutation/20 [full]
delivery_context.go (271) | 51:BeginNotificationDeliveryContextRead/105 [residency]; 225:DueIntegrationDeliveryIDs/47 [residency]
desktop_ack_write.go (508) | 313:mutateBoundedDesktopAck/196 [residency]
discussion_inputs.go (270) | 87:loadIssueDiscussionInputs/184 [narrow]
discussion_metadata_write.go (339) | 18:persistDiscussionMetadata/228 [residency]
document_auxiliary_read.go (353) | 66:BeginDocumentAuxiliaryRead/179 [residency]
document_body_packing.go (1493) | 60:detectPackedDocuments/18 [checkpoint]
document_budget_fixture.go (211) | 19:SeedDocumentBudgetProjectsForTesting/75 [residency]
document_checkpoint_rollout.go (92) | 11:documentCheckpointsRequested/11 [checkpoint]; 41:RefreshDocumentCheckpointRollout/16 [checkpoint]
document_checkpoints.go (690) | 245:DocumentCheckpointsAvailable/3 [checkpoint]; 249:configureDocumentCheckpointRecovery/24 [residency,checkpoint]; 288:StopDocumentCheckpointRecoveryIfDrained/11 [checkpoint]; 345:StageDocumentCheckpoint/111 [checkpoint]
document_detail_read.go (425) | 65:refreshDocumentDetailCopy/36 [residency]; 102:beginDocumentDetailRead/24 [residency]
document_directory.go (92) | 34:DocumentDirectoryMetadata/59 [residency]
document_directory_read.go (695) | 63:BeginDocumentDirectoryRead/95 [residency]
document_full_save.go (151) | 17:canPackFullDocument/4 [checkpoint]
document_read.go (1170) | 190:BeginDocumentRead/270 [residency]
document_unpack.go (743) | 72:UnpackDocuments/69 [checkpoint]; 144:configureDocumentUnpackJournal/34 [journal]
document_update_write.go (481) | 467:mutateBoundedDocumentUpdate/15 [residency]
event_access.go (723) | 114:ReadEventPolicySource/21 [residency]
former_members.go (380) | 44:BeginFormerMembersRead/85 [residency]
general_bootstrap_read.go (257) | 105:BeginGeneralBootstrapRead/153 [residency]
hot_pulse_read.go (1136) | 111:beginPulseRead/60 [residency]; 267:legacyPulseSchedule/38 [residency]
installed_resource_point_read.go (298) | 14:BeginProjectedInstalledResourcePointRead/76 [residency]
installed_teams_wire.go (109) | 38:BeginInstalledTeamsWireRead/72 [residency]
integration_delivery_pages.go (69) | 18:integrationDeliveryPageContext/12 [residency]
integration_delivery_profile.go (297) | 43:prepareIntegrationDeliveryProfile/68 [residency]; 280:MutateIntegrationDelivery/18 [residency]
integration_delivery_read.go (177) | 54:BeginIntegrationDeliveryRead/122 [residency]
issue_attributes.go (567) | 131:migrateIssueAttributes/77 [residency]; 338:migrateRecurrenceInstances/70 [residency]
issue_authorization_read.go (166) | 100:BeginIssueWriteAuthorizationRead/67 [residency]
issue_batch_write.go (1175) | 397:mutateBoundedIssueBatch/482 [residency]
issue_query.go (1686) | 938:releaseAssociatedIssueIDs/38 [residency]
issue_reaction_write.go (925) | 48:mutateBoundedScopedIssuePoint/557 [residency]
issue_read_snapshot.go (109) | 26:BeginIssueReadSnapshot/48 [residency]
issue_record_create.go (281) | 42:createIssueRecords/240 [residency]
issue_record_mutation.go (687) | 37:UpdateIssueRecord/588 [residency,narrow]
issue_results.go (45) | 12:KeepIssueResults/34 [residency]
issue_scan.go (79) | 13:RetainIssueScanResult/11 [residency]; 27:WalkIssueRecords/13 [residency]
issue_scope_mutation.go (603) | 39:mutateIssueScope/512 [narrow]
issue_search_index.go (597) | 52:migrateIssueSearchIndex/68 [residency]
journal_repair.go (264) | 17:RepairRecordJournal/166 [journal]
journal_retention.go (64) | 12:startRecordJournalMaintenance/26 [journal]
journal_schema.go (704) | 25:ensureRecordJournal/264 [journal]
json_output_read.go (260) | 29:BeginMetadataJSONRead/13 [residency]
json_string_source.go (758) | 151:newMetadataJSONStringSource/86 [residency]
label_directory_projection.go (101) | 49:projectLabelDirectoryForUser/37 [residency]
legacy_actor_directory.go (107) | 11:boundedLegacyActorDirectory/97 [residency]
legacy_actor_image.go (180) | 38:prepareLegacyActorImage/87 [residency]
legacy_actor_write.go (362) | 15:persistLegacyActorImage/155 [residency]
legacy_comment_action_read.go (183) | 45:commentActionPolicySnapshot/18 [residency]; 99:CommentActionReadMetadata/85 [residency]
legacy_content_image.go (413) | 15:prepareLegacyContentImage/118 [residency]
legacy_count_write.go (653) | 29:persistLegacyResourceCounts/156 [residency]
legacy_delta_read_budget.go (334) | 47:check/12 [residency]
legacy_discussion_inputs.go (935) | 73:loadLegacyDiscussionInputs/155 [residency]
legacy_discussion_write.go (585) | 159:prepareLegacyDiscussionAttempt/149 [residency]; 313:mutateBoundedLegacyDiscussion/273 [residency]
legacy_display_image.go (57) | 18:refreshLegacyDisplayImage/40 [residency]
legacy_event_policy_read.go (86) | 13:readLegacyEventPolicyRecords/74 [residency]
legacy_image_counts.go (70) | 10:refreshLegacyResourceCountsFromImage/10 [residency]
legacy_import_inputs.go (496) | 16:prepareLegacyImportImage/30 [residency]; 205:persistLegacyImportInputs/62 [residency]; 341:readLegacyContentBefore/58 [residency]
legacy_issue_frame_scan.go (234) | 78:scanLegacyIssueFrames/74 [residency]
legacy_issue_image.go (83) | 13:prepareLegacyIssueImage/50 [residency]
legacy_issue_write_authorization.go (86) | 26:LegacyIssueWriteAuthorization/36 [residency]
legacy_metadata_point_rows.go (286) | 224:pointFastReady/16 [point]
legacy_metadata_slow.go (177) | 16:writeLegacyMetadataSlowFields/162 [residency]
legacy_metadata_write.go (1925) | 84:persistLegacyMetadataImagePlan/406 [residency]
legacy_progress_image.go (726) | 34:prepareLegacyProgressImage/57 [residency]
legacy_publication.go (125) | 18:prepareLegacyResidentPublication/65 [residency]
legacy_record_base.go (1169) | 40:newLegacyRecordBase/42 [residency]
legacy_resource_counts.go (288) | 22:refreshLegacyResourceCountsSource/177 [residency]
legacy_webhook_needed.go (50) | 8:boundedLegacyWebhookNeeded/43 [residency]
loadtest_seed.go (170) | 50:SeedSyntheticMetadata/67 [residency]; 156:WorkspaceStateBytes/15 [residency]
logical_large_retry.go (417) | 25:newMetadataLogicalLargeRetry/10 [residency]
logical_recovery.go (1106) | 528:streamCheckpointDocuments/4 [checkpoint]
loop_run_start.go (689) | 132:BeginLoopRunStartRead/47 [residency]; 453:MutateLoopRunStart/9 [residency]; 470:MutateLoopNextRun/23 [residency]
loop_schedule.go (396) | 44:BeginLoopScheduleRead/106 [residency]
member_directory.go (261) | 186:FormerMembers/10 [residency]
metadata_catalog.go (587) | 364:readMetadataCatalogPage/144 [journal]
metadata_catalog_backfill.go (591) | 432:metadataCatalogShadowEnabled/13 [catalog]
metadata_catalog_pass.go (273) | 151:normalizeMetadataRecordStorage/47 [residency]; 262:startMetadataCatalog/12 [catalog]
metadata_delta.go (799) | 470:persistMetadataTx/12 [full]
metadata_mutation.go (293) | 16:metadataOnlyMutation/193 [full]; 251:metadataFieldsFromContext/7 [full]; 261:metadataFieldSnapshot/22 [narrow]
metadata_ordinal_profile.go (230) | 23:mutateMetadataOrdinalProfile/26 [residency]
metadata_record_scope.go (466) | 50:metadataRecordScopeFromContext/7 [hydration,full]; 138:metadataRecordFieldSnapshot/10 [narrow]; 215:restoreMetadataRecordFields/95 [narrow]
metadata_residency.go (600) | 142:boundedMetadataRequested/10 [residency,hydration,journal]; 153:boundedMetadataShadowIncompatible/3 [catalog,peer]; 157:validateBoundedMetadataCoverage/70 [residency,hydration,journal]
mutation_inputs.go (109) | 12:narrowMutationInputs/26 [narrow,full]; 39:issueRecordCallbackFields/19 [narrow]; 65:issueScopeCallbackInput/10 [narrow]; 76:mutationInputActor/12 [narrow]
mutation_verify.go (317) | 28:ContextWithMutationResults/6 [narrow]; 43:verifyNarrowMutationInputs/23 [narrow]
notification_delivery_records.go (227) | 52:notificationDeliverySnapshot/75 [residency]; 128:MutateNotificationDelivery/66 [residency]
notification_read.go (144) | 37:BeginDueNotificationDeliveryRead/108 [residency]
notification_record_mutation.go (153) | 60:UpdateNotificationRecord/94 [residency]
notification_visibility.go (618) | 46:BeginNotificationVisibilityRead/62 [residency]
oauth.go (557) | 170:OAuthApplicationClient/25 [residency]; 439:FindAPIKey/16 [residency]; 458:LookupAPIKey/80 [residency]
oauth_application_secret.go (52) | 35:OAuthApplicationByClientID/18 [residency]
oauth_applications_read.go (75) | 40:BeginOAuthApplicationsRead/36 [residency]
oauth_authorization_records.go (515) | 52:oauthMetadataTransaction/41 [residency]
oauth_logo_read.go (268) | 152:VisitOAuthApplicationLogos/117 [residency]
oauth_workspace_reads.go (262) | 205:AccountSettings/12 [residency]
owned_metadata_read.go (392) | 45:BeginInstalledMetadataRead/96 [residency]
personal_data.go (864) | 587:ScrubPersonCopies/64 [residency]
presence_document_read.go (128) | 43:BeginPresenceDocumentRead/86 [residency]
project_directory_query.go (673) | 55:BeginProjectDirectoryQuery/63 [residency]
project_progress_records.go (891) | 485:persistIssueMetadata/34 [residency]; 827:backfillAllProjectProgress/13 [residency]; 841:backfillWorkspaceProjectProgress/44 [residency]
project_query.go (537) | 261:QueryProjectDirectory/14 [residency]
project_visibility.go (76) | 14:BeginProjectVisibilityRead/63 [residency]
pulse_summary_write.go (746) | 89:CommitPulseSummaries/315 [residency,hydration]
query_window_metadata.go (160) | 22:ReadScaleSnapshot/70 [residency]
read_leaf_rows.go (57) | 26:readLeafBegin/25 [residency]
record_authorization_read.go (458) | 134:BeginRecordAuthorizationRead/57 [residency]; 261:BeginSettingAuthorizationRead/65 [residency]
record_capture_mode.go (233) | 84:detectRecordJournalCapture/17 [journal]; 129:RecordJournalCapture/25 [journal]; 155:RecordJournalCaptureStatus/20 [journal]
record_journal.go (1151) | 132:recordJournalMode/8 [journal]; 146:RecordJournalEnabled/3 [journal]; 152:RecordJournalReady/3 [journal]; 197:beginRecordJournal/37 [journal]; 922:committedMetadataRecordVersion/25 [journal]; 951:ReadCommittedChanges/112 [journal]; 1132:pruneRecordJournalRetention/20 [journal]
record_journal_repair_pass.go (238) | 40:recordJournalRepairable/3 [journal]
record_reads.go (457) | 448:indexedReadsMode/10 [sync]
record_selection.go (228) | 38:verifyDocumentRecords/12 [record]; 51:prepareDocumentRecordMutation/57 [hydration,full,record]; 145:SelectedDocumentMetadata/62 [residency]
record_verify.go (198) | 29:metadataRecordVerificationEnabled/13 [narrow]
recurrence_normalization_read.go (250) | 52:BeginRecurringNormalizationRead/71 [residency]
recurring_occurrence_write.go (50) | 37:mutateBoundedRecurringOccurrence/14 [residency]
release_progress.go (120) | 12:PopulateReleaseProgress/22 [residency]
resident_document_write.go (1069) | 123:SetResidentWriteVerifyForTesting/4 [point]; 130:SetResidentWritesForTesting/5 [point]
resolved_access.go (51) | 20:MutateWorkspaceResolved/8 [residency]; 29:MutateWorkspaceResolvedWithAggregate/8 [residency]
resource_access.go (552) | 345:ResourceReadMetadata/66 [residency]
resource_authorization_read.go (543) | 38:BeginResourceAuthorizationRead/96 [residency]
resource_directory_read.go (891) | 90:BeginResourceDirectoryRead/149 [residency]
resource_policy_memo.go (154) | 29:withResourcePolicyMemo/19 [residency]
resource_read.go (1104) | 74:BeginResourceRead/115 [residency]
resource_reads.go (371) | 27:ResourceWindowMetadata/72 [residency]
resource_window_read.go (689) | 53:BeginResourceWindowRead/53 [residency]
retained_upload_read.go (177) | 37:BeginRetainedUploadRead/86 [residency]
scoped_access.go (1250) | 47:WorkspaceMetadataScoped/11 [residency]; 60:WorkspaceMetadataFieldsScoped/7 [residency]; 78:readScopedMetadataResult/56 [hydration]; 177:MutateWorkspaceScoped/8 [residency]; 186:MutateWorkspaceScopedWithAggregate/6 [residency]; 193:mutateWorkspaceScopedWithAggregate/782 [hydration]
scoped_mutation.go (966) | 144:ForceFullMutationsForTesting/4 [full]; 154:mutationScopeFromContext/7 [full]; 164:mutateScoped/378 [hydration,narrow]
scoped_record_mutation.go (525) | 26:projectRecordSelectionEnabled/4 [hydration,narrow,full]
search_metadata.go (882) | 147:searchMetadataCollection/206 [residency]; 397:searchMetadataPageSQL/47 [residency]; 450:beginMetadataSearch/56 [residency,journal]
search_metadata_index.go (513) | 422:migrateMetadataSearchIndex/81 [residency]
settings_reads.go (271) | 14:BeginAPIKeySettingsRead/56 [residency]; 73:BeginWebhookSettingsRead/54 [residency]; 129:BeginApplicationWebhookSettingsRead/26 [residency]
slack_notification_read.go (273) | 46:BeginSlackNotificationRead/74 [residency]
snapshot_buffers.go (158) | 84:BeginHydratedSnapshotReuse/18 [hydration]; 105:CloneHydratedReadSnapshot/54 [hydration]
snapshot_clone.go (217) | 187:issueUpdateMetadata/31 [narrow]
snapshot_read.go (377) | 64:BeginSnapshotRead/26 [residency]
source_records.go (233) | 219:RealtimeMetadataVersion/15 [journal]
sqlite.go (2933) | 1657:MutateWorkspaceWithAggregate/49 [narrow]; 1707:dispatchMutation/107 [full]; 1817:mutateFull/266 [full]; 2299:persistWorkspaceOnto/39 [full]
sqlite_snapshot_pool.go (74) | 16:openSQLiteSnapshotPool/44 [pool]
team_create_write.go (375) | 39:CreateTeamRecords/193 [residency]
team_maintenance.go (168) | 34:BeginTeamMaintenanceRead/135 [residency]
team_member_request.go (518) | 121:BeginTeamMemberRequestRead/135 [residency]
team_membership_origin.go (436) | 103:ChangeTeamMembership/27 [residency]
team_resource_read.go (202) | 19:BeginTeamResourceAuthorizationRead/125 [residency]
team_settings_read.go (312) | 37:BeginTeamSettingsRead/81 [residency]
triage_candidates.go (413) | 47:BeginIssueSuggestionCandidates/19 [residency]
triage_suggestion_write.go (1152) | 433:mutateBoundedIssueSuggestions/519 [residency]
user_settings_mutation.go (238) | 21:userSettingsRecordMutation/12 [full]
user_settings_write.go (347) | 38:MutateUserSettings/10 [residency]
verify_comparison.go (43) | 14:scaleBoundVerificationComparison/30 [hydration,record]
visibility_keys.go (276) | 47:BeginViewerVisibilityKeysRead/21 [residency]
webhook_delivery_read.go (218) | 41:BeginWebhookDeliveryRead/69 [residency]
webhook_disable_write.go (820) | 303:webhookDisableInputs/127 [full]; 483:MutateFailingWebhookDisable/315 [residency,hydration,full]
webhook_failure_write.go (492) | 273:RecordWebhookDeliveryFailure/220 [residency,hydration]
workflow_run_legacy.go (52) | 18:MutateLegacyWorkflowRun/9 [residency]; 31:legacyWorkflowRunMetadataOnly/22 [full]
workflow_run_read.go (127) | 29:BeginWorkflowRunPage/90 [residency]
workflow_run_write.go (483) | 76:MutateWorkflowRun/85 [residency]
workflow_schedule_read.go (118) | 20:DueWorkflowScheduleItems/30 [residency]; 60:BeginWorkflowScheduleRead/10 [residency]
workspace_member_directory.go (554) | 67:BeginMemberDirectoryRead/97 [residency]
workspace_purge.go (1330) | 406:BeginWorkspacePurge/47 [residency]; 957:RemoveWorkspaceFromCatalog/33 [residency]; 1077:PurgeWorkspaceRows/158 [residency]
workspace_rename_migration.go (297) | 62:seedWorkspaceKeyRenames/97 [residency]
```

</details>

## Go Test Index

The index has 1,908 top-level tests, including 609 with a comparison, mode matrix or rollout name. Entries with only `selector` or `fixture` identify callers and seeds to rehome. A `reload` entry identifies persistence coverage to keep for the surviving writer or reader. Read shared fixture callers at the listed lines before cutting a mode.

<details>
<summary>Server tests</summary>

```text
Source:line | test | selector families | reason | plain/race/PG/MySQL | SQLite/dialect seconds
access_former_members_test.go:19 | TestFormerMemberRequestMatrix | residency,hydration,journal | selector | 1/27/4/4 | 17.18/2.88
access_former_members_test.go:65 | TestFormerMemberCollaborationLease | residency,hydration | selector | 1/7/1/1 | 29.84/5.8
access_identity_test.go:13 | TestScaleIdentityProviderDifferential | residency,hydration,journal | comparison,fixture | 4/17/1/1 | 52.27/18.59
access_oauth_test.go:113 | TestSecretRotationDifferential | residency,hydration,journal | comparison,selector | 1/13/10/10 | 24.48/8.35
access_oauth_test.go:212 | TestLogoInputDifferential | residency,hydration | comparison,selector | 6/11/11/11 | 28.16/4.94
access_oauth_test.go:286 | TestIconUploadDifferential | residency,hydration | comparison,selector | 7/27/3/3 | 16.62/2.6
access_oauth_test.go:379 | TestOAuthAuthorityAndWorkspaceIsolation | residency,hydration | selector | 5/18/6/6 | 13.43/1.66
access_permission_test.go:18 | TestScalePermissionDifferentialAndQueuedRevocation | journal,peer | comparison,selector | 1/2/4/4 | 63.06/12.23 | bounded-activation
access_permissions_test.go:18 | TestScalePermissionDifferentialAccessPermissions | hydration,record | comparison,selector | 4/10/9/9 | 50.04/3.02
account_policy_scope_test.go:136 | TestAttachmentVisibilitySkipsWorkspacesOutsideThePolicy | residency,hydration,journal,full | selector | 2/14/-/- | 17.95/-
account_policy_scope_test.go:177 | TestSessionPolicyAnswersMatchOnBoundedMetadata | residency,hydration,journal | selector | 7/26/-/- | 12.65/-
account_policy_scope_test.go:292 | TestEnforcedSSOCrossWorkspaceHeaderSpoofingAndPolicyChanges | residency,hydration,journal | modes,selector | 7/27/-/- | -/-
account_routes_test.go:206 | TestAccountRoutesDifferential | residency,hydration | comparison,selector | 5/14/7/7 | 6.55/1.49
account_routes_test.go:290 | TestAccountNativeIconProducerWitness | residency,hydration | selector | 7/16/10/10 | 7.16/0.95
account_settings_test.go:18 | TestAccountSettingsAdapter | residency,hydration,journal | selector | 8/11/2/2 | 4.28/0.7
activation_issue_writes_test.go:124 | TestScaleActivationIssueWritesDifferential | residency,hydration,journal,catalog,sync,peer | comparison,fixture | 2/6/8/8 | 17.02/- | bounded-activation
activation_issue_writes_test.go:195 | TestScaleActivationIssueWriteBudget | residency,hydration,journal,catalog,sync,peer,full | fixture | 4/7/7/7 | 18.19/- | bounded-activation
activation_pulse_test.go:13 | TestScaleActivationPulseDifferential | residency,hydration,journal,catalog,sync,peer | comparison,fixture | 8/26/8/8 | 19.06/- | bounded-activation
activation_realtime_test.go:13 | TestScaleActivationRealtimeDifferential | residency,hydration,journal,catalog,sync,peer | comparison,fixture | 3/18/12/12 | 19.05/- | bounded-activation
activity_test.go:37 | TestAgentActivityDifferential | residency,hydration,journal,full | comparison,selector | 8/28/12/12 | 35.13/14.23
actor_test.go:13 | TestRequestActorDifferential | residency,hydration | comparison,selector | 5/24/9/9 | 16.2/1.66
admission_test.go:105 | TestScaleRecordReadsBypassSaturatedProjectionGate | residency,access | selector | 4/3/9/9 | 4.86/0.88
advanced_schedule_test.go:254 | TestAdvancedScheduleTickerDifferential | residency,hydration,journal,narrow,full | comparison,fixture | 8/8/11/11 | 348.64/15.16
advanced_schedule_test.go:258 | TestAdvancedScheduleTickerDueDifferential | residency,hydration,journal,narrow,full | comparison,fixture | 1/26/8/8 | 182.99/15.25
advanced_schedule_test.go:262 | TestAdvancedScheduleTickerSLADifferential | residency,hydration,journal,narrow,full | comparison,fixture | 7/12/6/6 | 233.79/11.61
advanced_schedule_test.go:267 | TestAdvancedScheduleTickerLargeMapDifferential | residency,hydration,journal,narrow,full | comparison,fixture | 8/18/10/10 | 415.46/17.27
advanced_schedule_test.go:271 | TestAdvancedScheduleTickerLargeInlineWarmDifferential | residency,hydration,journal,narrow,full | comparison,fixture | 8/18/tracked/tracked | 123.57/4.07
advanced_schedule_test.go:275 | TestAdvancedScheduleTickerLargeInlineReloadedDifferential | residency,hydration,journal,narrow,full | comparison,reload,fixture | 8/5/tracked/tracked | 151.85/4.41
agent_document_link_test.go:103 | TestAgentWriteCallReplayReturnsTheSameDocument | full | fixture | 6/12/-/- | 4.93/-
agent_reply_write_test.go:22 | TestScaleAgentReplyNotificationsDifferential | residency,hydration,journal,narrow,full | comparison,selector | 3/20/10/10 | 300.21/113.35
agent_session_lifecycle_test.go:369 | TestAgentSessionLifecycleDifferentialMarker | residency,hydration,journal | comparison,fixture | 6/27/6/6 | 79.73/41.04
agent_session_lifecycle_test.go:373 | TestAgentSessionLifecycleDifferentialWorker | residency,hydration,journal | comparison,fixture | 1/23/9/9 | 75.8/41.1
agent_session_lifecycle_test.go:377 | TestAgentSessionLifecycleDifferentialTerminal | residency,hydration,journal | comparison,fixture | 6/12/5/5 | 65.49/32.92
agent_session_lifecycle_test.go:381 | TestAgentSessionLifecycleDifferentialSweep | residency,hydration,journal | comparison,fixture | 1/10/4/4 | 95.76/39.43
agent_session_lifecycle_test.go:397 | TestAgentSessionLifecycleMatrixMarker | residency,hydration,journal | fixture | 2/22/9/9 | 128.63/65.59
agent_session_lifecycle_test.go:401 | TestAgentSessionLifecycleMatrixWorker | residency,hydration,journal | fixture | 8/27/6/6 | 87.26/63.41
agent_session_lifecycle_test.go:405 | TestAgentSessionLifecycleMatrixTerminal | residency,hydration,journal | fixture | 3/21/3/3 | 89.91/44.29
agent_session_lifecycle_test.go:409 | TestAgentSessionLifecycleMatrixSweep | residency,hydration,journal | fixture | 2/19/5/5 | 101.31/43.32
agent_session_lifecycle_test.go:415 | TestLargeSessionLifecycleDifferential | residency,hydration,journal | comparison,selector | 3/22/4/4 | 430.11/408.3
agent_session_lifecycle_test.go:429 | TestSessionLifecycleConcurrentCAS | residency,hydration,journal | selector | 4/1/5/5 | 22.34/5.08
agent_session_lifecycle_test.go:553 | TestSessionLifecycleRevokedMembership | residency,hydration,journal | selector | 4/26/9/9 | 29.34/12.67
agent_task_activity_scope_test.go:72 | TestAgentTaskActivityPostSavesWithoutWorkspaceProjection | residency,hydration,journal,access | fixture | 2/27/-/- | 11.47/-
agent_task_activity_scope_test.go:224 | TestAgentTaskActivityScopedAuthorizationDifferential | residency,hydration,journal,access | comparison,modes,fixture | 7/18/-/- | 152.13/-
agent_task_detail_scope_test.go:215 | TestAgentTaskDetailReadsWithoutWorkspaceProjection | residency,hydration,journal,access | fixture | 7/23/-/- | 12.89/-
agent_task_detail_scope_test.go:341 | TestAgentTaskDetailScopedAuthorizationDifferential | residency,hydration,journal,access | comparison,modes,fixture | 7/4/-/- | 35.96/-
agent_task_list_test.go:65 | TestAgentTaskListAuthorization | residency,hydration,journal | modes,selector | 4/1/-/- | 4.99/-
agent_task_list_test.go:269 | TestAgentTaskEmptyPollAllocation | residency | selector | 4/17/-/- | 34.19/-
aggregate_test.go:13 | TestAggregateCollisionEvidence | residency,hydration,journal | selector | 2/3/4/4 | 15.6/1.59
ai_policy_test.go:295 | TestAIEntryPointsHonourWorkspaceAIPolicy | full | fixture | 2/25/-/- | 316.99/-
alloc_test.go:21 | TestScaleWriteAllocations | hydration,narrow,record | selector | -/-/-/- | -/- | build tag loadtest
allocations_test.go:10 | TestScaleRequestAllocations | access | fixture | 3/7/4/4 | -/0
api_key_projection_test.go:166 | TestScaleAPIKeyTeamScopeReferencesAndCounts | access | selector | 5/8/8/8 | 48.26/6.27
api_keys_cold_test.go:153 | TestAPIKeyAndMCPSettingsRoutes | residency,hydration,journal,full | selector | 8/17/8/8 | 612.6/194.51
application_access_test.go:14 | TestScaleApplicationAccessServerLifetimeDifferential | residency,hydration,journal | comparison,reload,selector | 7/19/8/8 | 12.47/7.42
application_source_audit_test.go:19 | TestApplicationConsentSourceDifferential | residency,hydration,journal | comparison,selector | 4/14/10/10 | 4.72/0.86
application_source_audit_test.go:81 | TestApplicationDefaultSourceDifferential | residency,hydration,journal | comparison,selector | 5/24/4/4 | 4.38/0.87
application_source_audit_test.go:141 | TestWorkerDefinitionSourceHold | residency,hydration,journal | selector | 1/19/7/7 | 4.24/0.63
application_source_audit_test.go:207 | TestExportNamespaceSourceDifferential | residency,hydration,journal | comparison,selector | 3/7/5/5 | 4.31/0.79
application_task_context_test.go:18 | TestScaleApplicationTaskContextDifferential | residency,hydration,journal | comparison,selector | 8/19/5/5 | 61.37/18.49
application_task_context_test.go:173 | TestScaleApplicationTaskContextOutputOwner | residency | selector | 3/26/10/10 | 13.25/1.43
application_webhook_reconcile_test.go:99 | TestApplicationWebhookReconcileDifferential | residency,hydration,journal | comparison,selector | 1/7/7/7 | 201.52/58.66
application_webhook_reconcile_test.go:283 | TestApplicationWebhookClients | residency,hydration,journal,full | selector | 5/5/4/4 | 19.73/3.6
application_webhook_sweep_test.go:17 | TestScaleApplicationWebhookSweepQueueDifferential | residency,hydration | comparison,modes,reload,selector | 3/1/4/4 | 9.09/1.67
attachment_visibility_test.go:234 | TestAttachmentVisibilityDifferential | residency,hydration,journal,full | comparison,reload,selector | 6/13/11/11 | 87.04/33.95
attachments_test.go:48 | TestAttachmentCreationDifferential | residency,hydration,journal | comparison,selector | 7/7/11/11 | 27.84/6.68
audit_test.go:12 | TestScaleAuditDifferential | residency,hydration,journal | comparison,fixture | 5/19/2/2 | 17.15/6.18
audits_test.go:16 | TestDeferredAuditsDifferential | residency,hydration,journal,full | comparison,selector | 7/9/12/12 | 75.91/37.79
auth_database_outage_integration_test.go:22 | TestExternalDatabaseAuthOutage | residency,hydration,journal,catalog,peer | fixture | -/-/-/- | -/- | build tag integration
auth_database_outage_test.go:328 | TestAuthDatabaseOutageSQLite | residency,hydration,journal,catalog,peer | modes,fixture | 1/22/-/- | 16.14/-
auth_database_outage_test.go:341 | TestAuthDatabaseOutageDeadlineAndExpiredSession | residency,hydration,journal,catalog,peer | fixture | 8/6/-/- | 4.05/-
auth_fallback_closure_test.go:75 | TestAuthorizationFallbackClosure | residency,hydration,journal | selector | 1/13/1/1 | 171.65/61.98
auth_policy_test.go:14 | TestAuthenticationPolicyDifferential | residency,hydration,journal | comparison,selector | 2/8/3/3 | 42.73/22.52
authorization_request_body_test.go:18 | TestAuthorizationBodyRouteFamilies | residency,hydration,journal,catalog | selector | 3/22/-/- | 87.08/-
automation_cycle_schedule_test.go:1022 | TestCycleScheduleTickerDifferential | residency,hydration,journal | comparison,reload,selector | 2/24/10/10 | 87.16/21.45
automation_cycle_schedule_test.go:1052 | TestCycleScheduleFullScopeFallback | residency,hydration,journal | reload,selector | 3/14/5/5 | 393.02/304.64
automation_cycle_schedule_test.go:1077 | TestCycleScheduleAdmissionShape | residency,hydration,journal | selector | 3/14/2/2 | 153.49/119.52
automation_cycle_schedule_test.go:1116 | TestCycleScheduleRefusalRollbackAndRelease | residency,hydration,journal,full | selector | 1/17/10/10 | 13.28/2.23
background_output_test.go:53 | TestWebhookChildOutputFailure | residency,hydration,journal | selector | 4/17/3/3 | 4.67/0.77
background_test.go:85 | TestBackgroundWorkersStopAfterCleanup | journal,peer | selector | 2/22/-/- | 4.51/-
background_test.go:144 | TestStoreCloseJoinsServerWork | residency,hydration | selector | 2/17/-/- | 2.74/-
body_authorization_test.go:114 | TestBodyAuthorizationDifferential | inspect fixture | comparison | 3/19/10/10 | 178.37/390.92
body_authorization_test.go:116 | TestBodyAuthorizationDifferentialPart2 | inspect fixture | comparison | 7/16/11/11 | 132.24/390.92
body_authorization_test.go:118 | TestBodyAuthorizationDifferentialPart3 | inspect fixture | comparison | 4/24/12/12 | 141.28/390.92
bootstrap_heap_budget_test.go:31 | TestScaleHeapConcurrent10x | hydration | selector | 8/16/9/9 | -/0
bootstrap_heap_budget_test.go:208 | TestScaleHeapDownloadsShareAdmission | hydration | selector | 2/2/2/2 | 1.71/0.22
bootstrap_heap_budget_test.go:289 | TestScaleHeapAdmissionOffKeepsConcurrentProducers | hydration | selector | 6/11/6/6 | 0/0
bootstrap_heap_budget_test.go:316 | TestScaleHeapAdmissionReleasesAfterPanic | hydration | selector | 7/14/8/8 | 0/0
bootstrap_heap_budget_test.go:370 | TestScaleHeapDetachedStreamReleasesSnapshotBuffers | hydration | selector | 3/10/7/7 | 0.25/0.01
bootstrap_heap_budget_test.go:399 | TestScaleHeapScalarJSONDifferential | hydration | comparison,selector | 2/25/3/3 | 0/0
bootstrap_heap_budget_test.go:439 | TestScaleParallelProjectEncodingDifferential | hydration | comparison,selector | 6/6/1/1 | 2/0.08
bootstrap_literal_markers_test.go:15 | TestBootstrapDerivedLiteralMarker | residency,hydration,journal,full | selector | 8/23/8/8 | 15.63/2.77
bootstrap_loop_projection_test.go:143 | TestPresentLoopDifferential | inspect fixture | comparison | 8/25/9/9 | 7.64/0.42
bootstrap_loop_projection_test.go:224 | TestSanitizeBootstrapDifferential | inspect fixture | comparison | 5/22/6/6 | 0.15/0.02
bootstrap_loop_projection_test.go:334 | TestBootstrapLoopTextScratchBound | inspect fixture | comparison | 7/18/7/7 | 87.19/1.83
bootstrap_project_history_test.go:108 | TestScaleIssueBootstrapLargeProjectHistory | residency,hydration,journal,full | selector | 1/3/12/12 | 43.89/- | bounded-activation
bootstrap_project_history_test.go:199 | TestScaleIssueBootstrapAccessChangedDuringRead | residency,hydration,journal,full | selector | 1/15/2/2 | 18.48/- | bounded-activation
bootstrap_refusal_test.go:70 | TestIssueBootstrapBoundedRefusals | residency,hydration,journal,full | reload,selector | 8/28/9/9 | 22.95/4.56 | bounded-activation
bounded_catalog_mutations_test.go:19 | TestScaleActivationConcurrentCatalogMutations | residency,hydration,journal,catalog,sync,peer | fixture | 2/1/4/4 | 8.14/- | bounded-activation
bounded_catalog_mutations_test.go:105 | TestScaleActivationIssueDeleteStaleAuthorization | residency,hydration,journal,catalog,sync,peer | fixture | 3/21/12/12 | 8.96/- | bounded-activation
bounded_child_payload_test.go:14 | TestBoundedChildMutationPayloads | residency,hydration,journal,narrow,record | selector | 6/27/-/- | 0.29/-
bounded_issue_lifecycle_test.go:230 | TestBoundedIssueLifecycleDifferential | residency,hydration,journal,full | comparison,selector | 4/17/-/- | 161.91/-
bounded_peer_activation_test.go:13 | TestScaleBoundedPeerActivation | residency,hydration,journal,catalog,sync,peer | selector | 2/28/12/12 | 6.8/- | bounded-activation
bounded_portfolio_documents_test.go:15 | TestBoundedPortfolioDocumentsDifferential | residency,hydration,journal,access,full | comparison,selector | 6/28/-/- | 68.5/-
bounded_views_personal_test.go:29 | TestBoundedSavedViewDifferential | residency,hydration,journal,access,full | comparison,selector | 6/12/-/- | 132.51/-
business_test.go:15 | TestScaleDocumentBusinessDifferential | hydration,record | comparison,selector | 5/9/3/3 | 119.56/13.59
card_point_test.go:19 | TestChatUpdateFormPointDifferential | residency,hydration,journal | comparison,selector | 8/26/1/1 | 14.49/-
chat_dm_reply_owner_test.go:18 | TestChatDMReplyIndependentOutputLifetime | residency,hydration,journal | selector | 6/28/6/6 | 39.6/6.58
chat_event_policy_test.go:19 | TestScaleChatEventAdaptersDifferential | residency,hydration,journal | comparison,selector | 4/6/1/1 | 20.92/6.42
chat_group_bindings_test.go:16 | TestChatGroupBindingsDifferential | residency,hydration | comparison,selector | 1/23/6/6 | 4.82/0.93
chat_headers_test.go:95 | TestChatBootstrapHeadersDifferential | residency,hydration,journal,internal | comparison,reload,selector | 5/28/2/2 | 184.24/163.96
chat_health_test.go:16 | TestChatHealthMutationDifferential | residency,hydration,journal,full | comparison,selector | 2/3/11/11 | 8.11/2.17
chat_inbound_headers_test.go:23 | TestChatInboundWorkflowHeaderDifferential | residency,hydration,journal | comparison,selector | 1/10/9/9 | 15.12/6.47
chat_job_scope_test.go:269 | TestChatClaimedJobScopeLifecycle | residency,hydration | selector | 5/17/11/11 | 138.04/10.12
chat_link_headers_test.go:20 | TestLinkedChatPreviewHeadersDifferential | residency,hydration,journal | comparison,selector | 8/24/10/10 | 23.43/10.61
chat_mutations_test.go:60 | TestChatMutationAdaptersDifferential | residency,hydration,journal,narrow,full | comparison,selector | 5/8/2/2 | 21.17/6.08
chat_point_read_test.go:52 | TestScaleChatPointReadPermissionDifferential | residency,hydration | comparison,reload,selector | 1/28/12/12 | 14.22/1.82
chat_point_read_test.go:136 | TestScaleChatPointReadErrorsMergeAndCap | residency,hydration | selector | 7/25/6/6 | 6.61/0.77
chat_point_read_test.go:387 | TestScaleChatPointReadLifetimeAndRecorder | residency,hydration | selector | 1/17/10/10 | 5.47/0.71
chat_policy_test.go:22 | TestChatPolicyBaseline | residency,hydration | selector | 8/11/10/10 | 6.02/0.6
chat_policy_test.go:71 | TestChatBindablePolicyDifferential | residency,hydration | comparison,selector | 7/22/6/6 | 39.74/15.73
chat_policy_test.go:242 | TestChatPolicyHTTPAdmission | residency,hydration | selector | 3/27/7/7 | 5.23/0.53
chat_policy_test.go:329 | TestChatPolicyTimestampDecisionDifferential | residency,hydration | comparison,selector | 6/6/4/4 | 4.34/0.94
chat_request_result_test.go:19 | TestScaleChatRequestResultDifferential | residency,hydration,journal | comparison,selector | 4/17/6/6 | 20.52/9.34
chat_request_status_test.go:21 | TestScaleChatRequestStatusDifferential | residency,hydration,journal | comparison,selector | 3/21/5/5 | 33.05/12.43
chat_requests_test.go:291 | TestChatRequestRefusalsFlagOffAndPermission | inspect fixture | rollout | 5/18/-/- | 5.13/-
chat_sync_comments_test.go:21 | TestChatSyncCommentsDifferential | residency,hydration | comparison,selector | 3/4/5/5 | 20.92/17.9
chat_team_scope_test.go:144 | TestChatBindingSkipReasonsBoundedAndLegacy | residency,hydration,journal | selector | 4/16/-/- | 11.51/-
chat_thread_reply_test.go:15 | TestChatThreadReplyDifferential | residency,hydration,journal,narrow,full | comparison,selector | 8/8/12/12 | 15.35/5.51
chat_unlink_test.go:20 | TestScaleChatUnlinkDifferential | residency,hydration | comparison,selector | 6/6/6/6 | 9.08/1.89
chat_workflow_test.go:17 | TestChatWorkflowCardsDifferential | residency,hydration,journal | comparison,selector | 5/5/1/1 | 6.18/2.25
coding_actor_access_test.go:120 | TestCodingStartRefusesUnreadableIssue | hydration,journal | fixture | 5/7/-/- | 8.46/-
coding_actor_access_test.go:152 | TestCodingStartHonorsAPIKeyTeamScope | hydration,journal | fixture | 6/24/-/- | 13.55/-
coding_actor_access_test.go:166 | TestCodingStartValidatesEnvironment | hydration,journal | fixture | 1/21/-/- | 13.6/-
coding_actor_access_test.go:192 | TestCodingStartValidatesSourceID | hydration,journal | fixture | 2/13/-/- | 14.05/-
coding_actor_access_test.go:212 | TestCodingStartRechecksActorAtRunTime | hydration,journal | fixture | 2/11/-/- | 9.87/-
coding_actor_access_test.go:259 | TestCodingPromptAndModelRequestsRecheckCreator | hydration,journal | fixture | 3/22/-/- | 8.21/-
coding_actor_access_test.go:296 | TestCodingEnvironmentPermissionEnforcedAtCredentialInjection | hydration,journal | fixture | 4/28/-/- | -/-
coding_actor_access_test.go:397 | TestCodingSessionContextEnforcesSourceIssueVisibility | hydration,journal | fixture | 2/10/-/- | -/-
coding_test.go:12 | TestScaleCodingSettingsDifferential | residency,hydration,journal | comparison,fixture | 6/17/2/2 | 30.75/9.28
cold_authorization_test.go:82 | TestUnregisteredColdPagedAuthorizationReusesRequestView | residency,hydration,journal,access | selector | 1/14/10/10 | 3.89/-
cold_authorization_test.go:152 | TestUnregisteredColdPagedAuthorizationViewRace | residency,hydration,journal | selector | 3/3/1/1 | 5.16/-
cold_authorization_test.go:215 | TestColdAuthorizationFullHTTPHandoff | residency,hydration,journal,access | reload,selector | 1/23/10/10 | 4.39/0.82
cold_authorization_test.go:306 | TestColdAuthorizationEarlyRefusalIsLazy | residency,hydration | selector | 7/20/7/7 | 3.97/0.45
cold_authorization_test.go:339 | TestColdAuthorizationHandoffThenFreshAccessor | residency,hydration,journal,access | modes,selector | 8/25/1/1 | 3.86/0.83
cold_authorization_test.go:419 | TestColdQueryCacheAndDraftFreshAccessors | residency,hydration,journal | selector | 3/24/8/8 | 4.23/0.68
cold_authorization_test.go:824 | TestColdAuthenticationPermissionMatrix | residency,hydration,journal,access,full | reload,selector | 5/11/4/4 | 34.47/5.94
cold_drafts_test.go:89 | TestColdDraftValidatorDifferential | residency,hydration,journal,full | comparison,reload,selector | 5/20/9/9 | 15.6/4.92
cold_drafts_test.go:193 | TestColdDraftRoutesAndCaptureTiming | residency,hydration,journal,full | reload,selector | 3/15/10/10 | 24.22/5.36
cold_limit_test.go:23 | TestColdLimitAndHotIsolation | residency,hydration | fixture | 7/23/9/9 | 7.74/-
cold_read_point_test.go:16 | TestPointDeletesDifferential | residency,hydration,journal | comparison,fixture | 3/20/1/1 | 40.24/15.11
cold_read_point_test.go:79 | TestForeignDraftAndPointBudgets | residency,hydration,journal | selector | 4/18/5/5 | 15.72/2.54
cold_read_thread_subscriptions_test.go:63 | TestThreadSubscriptionRoutesDifferential | residency,hydration,journal,narrow,full | comparison,selector | 4/2/8/8 | 94.58/18.81
cold_routes_test.go:103 | TestColdLoopRoutesDifferential | residency,hydration,journal,full | comparison,modes,reload,selector | 2/4/10/10 | 16.5/3.54
cold_settings_test.go:172 | TestColdSettingsRoutesDifferential | residency,hydration,journal,access,narrow,full | comparison,selector | 5/13/12/12 | 68.51/11.65
cold_template_large_test.go:17 | TestColdTemplateLargeDifferential | residency,hydration,journal,access,narrow,full | comparison,selector | 1/15/5/5 | 21.86/2.75
cold_writers_test.go:150 | TestScaleColdWritersPulseSchedulerWithApplicationMembers | residency,hydration,journal | selector | 6/12/2/2 | 31.08/-
cold_writers_test.go:246 | TestScaleColdWritersLoopContractStore | residency,hydration,journal | selector | 6/25/11/11 | 46.94/-
cold_writers_test.go:257 | TestScaleColdWritersLoopContractStoreOffsetTimes | residency,hydration,journal | selector | 2/16/9/9 | 170.53/-
collaboration_access_immediate_test.go:53 | TestCollaborationSubIssueFollowsReparenting | full | fixture | 6/23/-/- | 19.06/-
collaboration_document_read_test.go:217 | TestCollaborationDocumentSelectionMatrix | residency,hydration,journal | reload,fixture | 1/22/10/10 | 62.22/12.13
collaboration_document_read_test.go:280 | TestCollaborationDocumentGrowthAndSource | residency,hydration,journal | reload,fixture | 1/18/4/4 | 54.26/9.84
collaboration_document_read_test.go:369 | TestCollaborationDocumentHiddenMatchSQL | residency,hydration,journal | fixture | 7/12/10/10 | 15.57/2.59
collaboration_document_read_test.go:437 | TestCollaborationDocumentAuthorityAndLifetime | residency,hydration,journal | fixture | 1/15/9/9 | 15.57/2.69
collaboration_document_test.go:153 | TestCollaborationDocumentDifferential | residency,hydration,journal,full | comparison,selector | 3/17/1/1 | 27.65/3.56
collaboration_edit_access_test.go:212 | TestCollaborationIssueDescriptionFollowsPermissionChanges | full | fixture | 3/13/-/- | 18.24/-
collection_authorization_test.go:20 | TestHotCollectionAuthorization | residency,hydration,access | selector | 5/10/7/7 | 30.1/4.42
comment_action_read_scope_test.go:106 | TestLegacyCommentActionReadAllocations | residency,hydration,journal | selector | 4/8/5/5 | 11.53/-
comment_action_read_scope_test.go:217 | TestCommentActionReadDifferential | residency,hydration,journal | comparison,selector | 5/25/3/3 | 17.52/-
comment_action_reads_test.go:59 | TestCommentActionReadRoutesDifferential | residency,hydration,journal,narrow,full | comparison,selector | 1/26/3/3 | 49.63/7.61
comment_action_setting_start_test.go:20 | TestScaleCommentActionSettingStartDifferential | residency,hydration,journal | comparison,selector | 6/14/11/11 | 14.88/-
comment_action_write_test.go:169 | TestScaleCommentActionGenerationDifferential | residency,hydration,journal,narrow,full | comparison,selector | 5/2/8/8 | 143.33/49.96
comment_action_write_test.go:307 | TestScaleCommentActionClaimRaceDifferential | residency,hydration,journal,narrow | comparison,selector | 1/1/1/1 | 70.47/18.41
comment_action_write_test.go:401 | TestScaleCommentActionResolutionDifferential | residency,hydration,journal,narrow | comparison,selector | 5/6/8/8 | 196.59/64.68
compat_wrapper_boundary_test.go:812 | TestGuardRejectsFlagOnReachCompatWrapperBoundary | residency | rollout | 4/3/6/6 | 0/0
compat_wrapper_routes_test.go:108 | TestIssuePermissionListHeadAndGetDifferential | residency,hydration | comparison,selector | 7/27/8/8 | 52.01/11.39
compat_wrapper_routes_test.go:250 | TestSnapshotReservationDifferential | residency,hydration | comparison,selector | 2/22/6/6 | 11.76/1.32
compatibility_test.go:67 | TestScaleChatAuthorizationOnlyPreservesPolicy | internal | selector | 7/2/11/11 | 4.1/0.32
compatibility_test.go:97 | TestScaleDelegationAndCrossWorkspace | internal | selector | 7/23/3/3 | 10.07/0.92
concurrent_bootstrap_measurement_test.go:26 | TestScaleBMeasureConcurrent10xBootstrap | hydration | selector | 5/9/5/5 | -/0
connectors_test.go:16 | TestScaleConnectorDiscoveryDifferential | residency,hydration | comparison,selector | 7/7/6/6 | 14.46/1.82
consent_wire_test.go:67 | TestConsentWireMatrix | residency,hydration,journal | selector | 1/22/1/1 | 14.57/2.65
consent_wire_test.go:134 | TestConsentWireTimestampErrors | residency,hydration,journal | selector | 8/7/12/12 | 4.13/0.8
consent_wire_test.go:218 | TestConsentWireShapes | residency,hydration,journal | selector | 3/16/11/11 | 4.69/0.68
content_records_webhooks_test.go:14 | TestContentRecordWebhookListDifferential | residency,hydration,journal | comparison,selector | 7/14/-/- | 5.94/-
conversation_test.go:14 | TestScaleLargeAIContextKeepsCompatibility | residency,hydration,internal | selector | 4/18/2/2 | 9.31/0.83
conversation_test.go:40 | TestScaleConversationSlugAndWorkerIDCompatibility | residency,internal | selector | 3/6/5/5 | 3.44/0.4
core_test.go:18 | TestScaleCoreReadsDifferential | residency,hydration | comparison,selector | 2/3/4/4 | 18.99/2.1
coverage_enable_test.go:40 | TestScaleEnableWindowsAndCursorContract | journal,sync | fixture | 5/2/12/12 | 12.85/1.88
coverage_enable_test.go:224 | TestScaleEnableUpdateTransferAndLegacyBytes | journal,sync | fixture | 1/4/5/5 | 8.14/1.2
coverage_enable_test.go:327 | TestScaleEnablePermissionDifferential | journal,sync | comparison,fixture | 8/16/11/11 | 20.29/2.57
coverage_loops_test.go:18 | TestLoopReadsDifferential | residency,hydration,journal | comparison,selector | 6/2/11/11 | 24.2/11.46
coverage_scim_test.go:19 | TestSCIMGroupOrTeamDifferential | residency,hydration,journal | comparison,selector | 1/16/3/3 | 26.66/8.72
creators_test.go:75 | TestCreatorDifferential | residency,hydration,journal,full | comparison,selector | 1/1/10/10 | 85.69/27.15
credential_scope_test.go:14 | TestScaleSyncAPIKeyTeamScopeRoutes | sync | selector | 1/7/5/5 | 11.56/0.94
credentials_test.go:10 | TestScaleCredentialRevocationDifferential | residency,hydration,journal | comparison,fixture | 3/19/1/1 | 30.91/11.14
credentials_test.go:35 | TestScaleNotificationPreferencesDifferential | residency,hydration,journal | comparison,fixture | 2/26/10/10 | 21.76/7.43
credentials_test.go:55 | TestScalePushSubscriptionDifferential | residency,hydration,journal | comparison,fixture | 5/25/9/9 | 31.93/9.33
customer_merge_test.go:90 | TestCustomerWriteAuthorizationConsistentAcrossMergeDeleteAndInAppAgent | full | fixture | 7/7/-/- | -/-
customer_taxonomy_test.go:21 | TestCustomerTaxonomySourceHold | residency,hydration,journal | selector | 4/17/7/7 | 8.07/1.26
customer_taxonomy_test.go:124 | TestCustomerTaxonomyAtomicScopeHold | residency,hydration,journal | selector | 3/24/12/12 | 9.19/2.46
cycle_authorization_test.go:16 | TestCycleAuthorizationDifferential | residency,hydration,journal,full | comparison,fixture | 2/6/10/10 | 151.39/40.65
cycle_settings_persist_test.go:84 | TestCycleSettingsPersistAutoCreateOff | residency,hydration,journal | modes,fixture | 7/7/-/- | 11.82/-
cycle_settings_persist_test.go:93 | TestCycleSettingsPersistEveryField | residency,hydration,journal | modes,fixture | 3/15/-/- | 7.5/-
cycle_settings_persist_test.go:105 | TestCycleSettingsAutoCreateOnCreatesCycles | residency,hydration,journal | modes,fixture | 4/27/-/- | 7.54/-
cycle_settings_persist_test.go:118 | TestCycleSettingsLegacyRowsUpgradeOnce | residency,hydration,journal | modes,fixture | 1/12/-/- | 6.9/-
cycle_settings_persist_test.go:181 | TestCycleSettingsExplicitZeroCapacityRowIsKept | residency,hydration,journal | modes,fixture | 6/22/-/- | 4.16/-
default_viewer_auth_test.go:123 | TestDefaultViewerAuthenticationDifferential | residency,hydration | comparison,selector | 3/23/6/6 | 3.88/0.54
default_viewer_auth_test.go:167 | TestOAuthRequestUserLiteralDifferential | residency,hydration | comparison,selector | 4/6/8/8 | 4.54/0.49
delivery_audit_test.go:15 | TestDeliveryAuditDifferential | residency,hydration,journal | comparison,selector | 8/6/3/3 | 16.6/5.19
delivery_outcomes_test.go:227 | TestDeliveryOutcomesDifferential | residency,hydration,journal | comparison,modes,reload,selector | 7/14/4/4 | 35.17/-
delivery_outcomes_test.go:395 | TestConcurrentWorkers | residency,hydration,journal,full | modes,selector | 6/24/12/12 | 5.41/-
delivery_scheduler_test.go:17 | TestDeliverySchedulerIdleWorkspaceWork | residency,hydration,journal | selector | 2/2/-/- | -/-
delivery_scheduler_test.go:129 | TestDeliverySchedulerIdleClonesAndEmailDigests | residency,hydration,journal | selector | 4/12/4/4 | -/-
delivery_worker_test.go:27 | TestIntegrationEnvelopeDifferential | residency | comparison,selector | 4/13/4/4 | 4.84/-
delivery_worker_test.go:249 | TestDeliveryWorkerNetworkAndCAS | residency,hydration,journal | fixture | 8/24/6/6 | 56.22/-
desktop_ack_routes_test.go:18 | TestDesktopAcknowledgementRoutesDifferential | residency,hydration,journal,full | comparison,selector | 2/25/11/11 | 93.27/17.78 | bounded-activation
direct_comment_baseline_test.go:20 | TestDirectCommentBaseline | residency,hydration,journal,full | selector | 8/5/12/12 | 25.73/3.48
discussion_routes_test.go:20 | TestDiscussionRoutesDifferential | residency,hydration,journal,full | comparison,selector | 3/22/4/4 | 28.29/5.47
discussion_write_test.go:279 | TestNativeDiscussionWriteDifferential | residency,hydration,journal,full | comparison,reload,selector | 7/28/6/6 | 63.73/12.19
dm_inbox_test.go:17 | TestDMInboxDifferential | residency,hydration | comparison,selector | 7/6/6/6 | 6.88/3.88
dm_point_test.go:21 | TestDMPointOutputDifferential | residency,hydration,journal | comparison,selector | 7/27/1/1 | 30.46/10.7
doc_routes_test.go:91 | TestScaleDocRoutesDifferential | residency,hydration,journal,record | comparison,selector | 6/9/9/9 | 48.81/- | bounded-activation
document_auth_boundary_test.go:327 | TestGuardRejectsFlagOnReachDocumentAuthBoundary | residency | rollout | 1/6/8/8 | 0/0
document_auth_routes_test.go:198 | TestProjectRecordAuthorizationDifferential | residency,hydration,journal,access,record | comparison,selector | 3/9/11/11 | 153.32/39.9
document_auth_routes_test.go:296 | TestTrashRestoreHeaderDifferential | residency,hydration,journal,access,record | comparison,selector | 7/21/1/1 | 20.95/3.88
document_auxiliary_routes_test.go:55 | TestDocumentAuxiliaryRoutesDifferential | residency,hydration,journal | comparison,selector | 4/23/5/5 | 58.8/15.54
document_checkpoint_rollout_test.go:17 | TestScaleDocumentCheckpointMixedVersionRollout | residency,hydration,journal,record | fixture | 3/3/-/- | -/-
document_checkpoints_test.go:31 | TestDocumentCheckpointFoldWritesOnlyChangedPages | residency,hydration,journal | fixture | 5/1/-/- | -/-
document_checkpoints_test.go:35 | TestScaleDocumentCheckpointConvertsInlineBody | residency,hydration,journal | fixture | 4/8/-/- | -/-
document_checkpoints_test.go:39 | TestScaleDocumentPackedCheckpointWebhook | residency,hydration,journal | fixture | 8/24/-/- | -/-
document_checkpoints_test.go:347 | TestScaleDocumentCheckpointHTTP | residency,hydration,journal,full,record,checkpoint | selector | 3/3/11/11 | -/-
document_checkpoints_test.go:736 | TestScaleDocumentCheckpointFoldBudget | residency,hydration,journal,checkpoint,point | selector | 6/6/2/2 | -/-
document_checkpoints_test.go:834 | TestDocumentDetailAdmitsRevisionBeforeHeaders | residency | selector | 6/22/-/- | -/-
document_delivery_access_test.go:17 | TestDocumentNotificationDeliveryRechecksAccess | residency,hydration,journal | selector | 4/23/-/- | 18.96/-
document_detail_read_test.go:16 | TestDocumentDetailAcrossAuthorizationChanges | residency,hydration,journal | selector | 8/28/-/- | -/-
document_directory_test.go:17 | TestScaleDocumentDirectoryHTTPTable | residency,hydration,journal,record | selector | 4/1/7/7 | 139.96/38.85
document_directory_test.go:109 | TestScaleDocumentDirectoryEncodingLifetime | residency,hydration,journal | selector | 7/14/4/4 | 14.68/2.08
document_directory_test.go:177 | TestScaleDocumentDirectoryUnknownDevelopmentWorkspace | residency,hydration,journal,record | selector | 6/13/8/8 | 15.52/1.71
document_event_source_test.go:243 | TestDocumentEventSourceDifferential | residency,hydration,journal,sync | comparison,selector | 1/14/5/5 | 23.4/5.34
document_full_save_test.go:23 | TestLargeDocumentFullSaveWithoutCheckpoints | residency,hydration,journal,catalog,sync,checkpoint | selector | 5/9/-/- | -/-
document_patch_budget_test.go:79 | TestScaleDocumentPatchHTTPBudget | residency,hydration,journal,catalog,sync,point | selector | 4/26/6/6 | 66.69/-
document_read_authority_test.go:117 | TestDocumentHistoryAuthorizationRefusal | residency,hydration,journal | fixture | 3/27/-/- | -/-
document_read_authority_test.go:182 | TestDocumentHistoryPageBounds | residency,hydration,journal | fixture | 8/12/-/- | -/-
document_read_authority_test.go:367 | TestScaleDocumentReadAuthorityDifferential | residency,hydration,journal | comparison,fixture | 3/23/3/3 | -/-
document_read_authority_test.go:437 | TestScaleDocumentReadAuthorityWorkBudget | residency,hydration,journal | fixture | 7/3/11/11 | -/-
document_read_authority_test.go:522 | TestScaleDocumentReadAuthorityChangedDuringResponse | residency,hydration,journal,full | fixture | 5/5/1/1 | -/-
document_read_authority_test.go:653 | TestScaleDocumentReadAuthorityStaleInstalledSource | residency,hydration,journal | fixture | 4/16/8/8 | -/-
document_signing_test.go:14 | TestDocumentDirectorySigningFallback | residency,hydration,journal,record | selector | 6/3/5/5 | 16.67/1.95
document_team_sql_budget_test.go:16 | TestDocumentDetailAndTeamSettingsSQLBudget | residency,hydration,journal | selector | 4/20/12/12 | -/-
document_unpack_test.go:32 | TestScaleDocumentUnpackPreviousBinary | residency,hydration,journal,record | fixture | 5/9/-/- | -/-
document_update_test.go:262 | TestDocumentUpdateDifferential | residency,hydration,journal,full,record | comparison,fixture | 5/5/3/3 | 802.73/120 | bounded-activation
document_update_test.go:266 | TestDocumentUpdateCollaborationDifferential | residency,hydration,journal,full,record | comparison,fixture | 2/28/2/2 | 462.89/50 | bounded-activation
document_update_test.go:270 | TestDocumentUpdateHistoryDifferential | residency,hydration,journal,full,record | comparison,fixture | 8/8/12/12 | 732.34/130 | bounded-activation
document_update_test.go:274 | TestDocumentUpdatePeerDifferential | residency,hydration,journal,full,record | comparison,fixture | 6/13/6/6 | 212.2/30 | bounded-activation
document_update_test.go:278 | TestDocumentUpdateLargePeerMergeDifferential | residency,hydration,journal,full,record | comparison,fixture | 4/20/7/7 | 417.94/75 | bounded-activation
document_update_test.go:282 | TestDocumentUpdateLargePeerMergeLimitedDifferential | residency,hydration,journal,full,record | comparison,fixture | 1/21/4/4 | 304.4/50 | bounded-activation
document_update_test.go:286 | TestDocumentUpdatePermissionDifferential | residency,hydration,journal,full,record | comparison,fixture | 3/14/4/4 | 628.4/150 | bounded-activation
document_work_budget_test.go:20 | TestScaleDocumentUpdateWorkBudget | residency,hydration,journal,record | selector | 6/28/6/6 | 12.7/-
email_intake_test.go:25 | TestEmailIntakeLegacySourceMatrix | residency,hydration,journal | selector | 8/23/8/8 | 14.78/2.1
email_intake_test.go:103 | TestEmailIntakeLegacyAggregateClosure | residency,hydration,journal | selector | 3/10/10/10 | 12.21/1.96
enable_alloc_test.go:23 | TestScaleEnableEditMemory | hydration,narrow,record | selector | -/-/-/- | -/- | build tag loadtest
enable_measure_test.go:18 | TestScaleEnableTransferMeasurement | journal,sync | fixture | 4/16/6/6 | -/0
enable_test.go:23 | TestScaleEnabledPermissionsAndSideEffects | narrow | selector | 7/20/9/9 | 120.36/16.97
enable_test.go:144 | TestScalePaginatedCascadesDifferential | hydration,narrow,record | comparison,selector | 5/3/4/4 | 65.97/4.6
enable_test.go:180 | TestScaleCascadeCrashResume | hydration,narrow,record | selector | 1/6/6/6 | 44.89/2.84
enable_test.go:285 | TestScaleUpdateNotificationsDifferential | hydration,narrow,record | comparison,selector | 8/3/12/12 | 25.53/2.09
enable_test.go:337 | TestScaleMixedReplicaWrites | hydration,narrow,record | selector | 3/16/7/7 | 13.06/0.99
enable_test.go:392 | TestScaleTeamMoveWithEarlierValidationRecord | hydration,narrow,record | selector | 5/10/5/5 | 14.48/0.87
epoch_budget_test.go:16 | TestScaleRealtimeBurstWaitsForProjectionBudget | journal,sync | selector | 2/21/10/10 | 12.36/-
epoch_cache_test.go:20 | TestScaleEpochContextsReuseAcrossEvents | journal,sync | selector | 1/10/3/3 | 11.2/1.73
epoch_cache_test.go:68 | TestScaleEpochAuthorityMatchesSeparateReads | journal | selector | 5/5/12/12 | 11.24/-
epoch_cache_test.go:101 | TestScaleStaleSourceBuildSkipsProjection | residency,hydration,journal,sync | selector | 6/28/8/8 | 8.94/-
epoch_cache_test.go:140 | TestScaleEpochReadSealsBeforeReadingAuthority | journal | selector | 8/20/11/11 | 11.84/1.74
epoch_cache_test.go:199 | TestScaleEpochCacheStillRejectsQueuedTeamMoves | journal,sync | selector | 2/19/8/8 | 13.49/1.89
epoch_cache_test.go:220 | TestScaleEpochCacheRetainsKeyExpiry | journal,sync | selector | 3/21/5/5 | 16.97/6.82
epoch_cache_test.go:265 | TestScaleEpochLiveCohortDoesNotReadAuthorityPerViewer | journal,sync | selector | 7/17/3/3 | 15.04/1.83
epoch_cache_test.go:319 | TestScaleEpochCacheRejectsPeerRevocationWithoutAnInvalidation | journal,sync | selector | 3/25/11/11 | 16.23/1.95
epoch_cache_test.go:356 | TestScaleEpochCacheRejectsCredentialScopeEdits | journal,sync | selector | 5/4/1/1 | 12.06/1.43
epoch_cache_test.go:394 | TestScaleEpochDeliveryIgnoresAnOlderPageSnapshot | journal,sync | selector | 8/24/10/10 | 12.42/1.72
epoch_measure_test.go:20 | TestScaleEpochFanoutMeasurements | journal,sync | selector | 8/12/9/9 | -/0
epoch_measure_test.go:65 | TestScaleLiveFanoutMeasurements | journal,sync,full | selector | 4/4/12/12 | -/0
epoch_unique_test.go:17 | TestScaleEpochTwoThousandCredentialContextsRemainReusable | journal,sync | selector | 2/15/9/9 | 70.47/22.71
erasure_test.go:18 | TestErasureIdentityDifferential | residency,hydration,journal | comparison,selector | 1/3/3/3 | 14.74/3.4
erasure_test.go:126 | TestErasureLegacySuccessAndRemainingWriter | residency,hydration,journal | selector | 6/2/1/1 | 12.98/1.96
erasure_test.go:173 | TestErasureIdentityBaseline | residency,hydration,journal,full | selector | 3/28/2/2 | 15.46/1.94
escaped_label_authorization_test.go:16 | TestEscapedLabelAuthorization | residency,hydration,journal,access | comparison,selector | 6/3/10/10 | 106.21/123.34
escaped_legacy_issue_authorization_test.go:16 | TestEscapedLegacyIssueAuthorization | residency,hydration,journal,access | selector | 5/5/10/10 | 25.16/4.66
escaped_membership_authorization_test.go:23 | TestEscapedMembershipAuthorization | residency,hydration,journal,access | comparison,selector | 5/9/7/7 | 92.13/132.46
escaped_resource_authorization_test.go:16 | TestEscapedResourceAuthorization | residency,hydration,journal,access | selector | 5/9/8/8 | 58.06/23.51
escaped_team_authorization_test.go:19 | TestEscapedTeamAuthorizationDifferential | residency,hydration,journal,access,full | comparison,selector | 6/18/2/2 | 39.46/8.99
event_source_test.go:136 | TestScalePermissionDifferentialEventSource | sync | comparison,selector | 3/1/2/2 | 13.55/2.01
event_source_test.go:183 | TestScaleSourceFramesAreImmutableAndRevocationIsFresh | sync | selector | 7/4/8/8 | 13.6/1.46
event_source_test.go:341 | TestScaleFlagsAndFallback | sync | selector | 8/23/1/1 | 0/0
failure_test.go:21 | TestScaleCommitBeforePublishKill | journal,peer | selector | 6/7/4/4 | 5.28/1.21 | bounded-activation
failure_test.go:72 | TestScaleAtomicPageAndStaleVersionFallback | journal,peer | selector | 4/20/9/9 | 6.87/1.09 | bounded-activation
failure_test.go:104 | TestScaleConcurrentFreshnessUsesOneConsumer | journal,peer | selector | 2/4/12/12 | 7.07/0.9 | bounded-activation
failure_test.go:133 | TestScaleCommitChild | journal | selector | 3/27/7/7 | -/0 | bounded-activation
failure_test.go:158 | TestScaleFailedApplyKeepsCursorAndPublishesNothing | journal,peer | selector | 1/3/4/4 | 6.5/1.1 | bounded-activation
failure_test.go:193 | TestScaleAuthorizationStopsOnFreshnessError | journal,peer | selector | 3/3/3/3 | 4.6/0.77 | bounded-activation
fallback_authorization_test.go:13 | TestFallbackAuthorizationDifferential | residency,hydration,journal,full | comparison,fixture | 4/1/10/10 | 186.03/53.18
file_preview_test.go:241 | TestFilePreviewPublicGitHubFileWithRange | full | fixture | 6/3/-/- | 5.23/-
file_preview_test.go:276 | TestFilePreviewPrivateRepoUsesIntegrationTokenWithoutLeakingIt | full | fixture | 7/22/-/- | 3.48/-
file_preview_test.go:322 | TestFilePreviewRejectsLargeBinaryAndRateLimitedFiles | full | fixture | 1/7/-/- | 5.45/-
file_preview_test.go:349 | TestFilePreviewGitLabUsesConnectedInstanceToken | full | fixture | 3/28/-/- | 3.65/-
file_signing_authorization_test.go:23 | TestSignedFileLinksFollowReadAuthorization | hydration,journal | selector | 7/22/-/- | 29.22/-
filter_auth_test.go:19 | TestFilterSuggestionAuthorizationDifferential | residency,hydration,access | comparison,selector | 2/3/1/1 | 22.47/2.28
flags_test.go:10 | TestScaleFamilyRollbackAndHydrationGate | hydration,record | selector | 3/10/12/12 | 0/0
former_member_document_test.go:44 | TestFormerMemberDocumentDifferential | residency,hydration,journal,full | comparison,selector | 6/6/11/11 | 24.94/-
general_bootstrap_test.go:299 | TestGeneralBootstrapHTTP | residency,hydration,journal,full | selector | 5/27/7/7 | 312.41/35.75
github_test.go:108 | TestGitHubIdentityDifferential | residency,hydration,journal,full | comparison,selector | 8/18/3/3 | 24.44/10
gitlab_rotation_test.go:14 | TestGitLabRotationSnapshotCancellation | residency,hydration,journal | selector | 5/25/5/5 | 4.11/0.73
gitlab_source_test.go:17 | TestGitLabInstalledSourceHold | residency,hydration,journal | selector | 6/12/3/3 | 3.91/0.89
gitlab_source_test.go:97 | TestGitLabAggregateSourceHold | residency,hydration,journal,full | modes,selector | 4/22/8/8 | 5.33/0.84
grants_test.go:13 | TestScaleGuestGrantAndRevocation | internal | selector | 6/1/7/7 | 7.69/0.96
grants_test.go:53 | TestScaleQueuedKeyRechecksCurrentScope | internal | selector | 1/20/3/3 | 5.22/0.48
group_tool_request_test.go:20 | TestGroupToolRequestDifferential | residency,hydration,journal,narrow,full | comparison,selector | 4/6/3/3 | 13.12/2.24
guidance_test.go:15 | TestGuidanceProperties | residency,hydration,journal,full | selector | 2/12/12/12 | 27.1/6.36
history_authorization_test.go:18 | TestHistoryAuthorizationDifferential | residency,hydration,journal,access | comparison,selector | 6/20/12/12 | 18.39/4.1
hot_auth_closure_test.go:21 | TestHotAuthorizationClosure | residency,hydration,journal,access | selector | 6/21/2/2 | 43.13/12.26
hot_chat_sources_test.go:22 | TestScaleHotChatSourcesQueueDifferential | residency,hydration,journal | comparison,selector | 1/25/6/6 | 12.57/2.24
hot_chat_sources_test.go:130 | TestScaleHotChatSourcesRenderingDifferential | residency,hydration,journal | comparison,selector | 3/27/11/11 | 14.52/4.52
hot_delivery_email_test.go:17 | TestScaleHotDeliveryEmailDifferential | residency,hydration | comparison,modes,selector | 8/25/12/12 | 19.92/2.08
hot_document_read_test.go:16 | TestScaleHotDocumentReadHTTPMatrix | residency,hydration,journal,sync,record | selector | 2/15/1/1 | 621.21/208.72
hot_document_read_test.go:152 | TestScaleHotDocumentReadEncodingLifetime | residency,hydration,journal,sync,record | selector | 7/19/7/7 | 20.19/2.54
hot_document_read_test.go:252 | TestScaleHotDocumentReadBatch50 | residency,hydration,journal,sync | selector | 5/2/3/3 | 27.2/4.31
hot_loop_tick_test.go:17 | TestScaleHotLoopTickScheduleStamps | residency,hydration,journal | modes,reload,selector | 2/6/12/12 | 7.24/1.7
hot_loop_tick_test.go:151 | TestScaleHotLoopTickTriggerSelection | residency,hydration | reload,selector | 3/28/11/11 | 10.98/1.3
hot_member_directory_test.go:25 | TestScaleHotMemberDirectoryNamesDifferential | residency,hydration | comparison,selector | 3/17/3/3 | 11.53/1.51
hot_member_directory_test.go:89 | TestScaleHotMemberDirectoryResponseLifetime | residency,hydration | selector | 7/20/1/1 | 4.01/0.49
hot_notification_handler_test.go:27 | TestScaleHotNotificationHandler | residency,hydration,journal | selector | 2/14/8/8 | 4.97/0.96
hot_notifications_test.go:18 | TestScaleHotNotificationsDifferential | residency,hydration,journal | comparison,selector | 4/8/1/1 | 206.14/41.69
hot_oauth_logo_test.go:14 | TestScaleHotOAuthLogoAccessDifferential | residency,hydration | comparison,selector | 5/10/9/9 | 22.19/3.47
hot_oauth_logo_test.go:82 | TestScaleHotOAuthLogoOwnedImageBoundary | residency,hydration | selector | 5/11/2/2 | 13.45/1.68
hot_preference_review_test.go:14 | TestScaleHotPreferenceReviewVisible | residency,hydration,journal | selector | 2/22/5/5 | 18.03/3.16
hot_pulse_events_test.go:16 | TestScaleHotPulseEventsDifferential | residency,hydration,journal | comparison,reload,selector | 6/14/5/5 | 22.06/4.48 | bounded-activation
hot_pulse_group_test.go:18 | TestScaleHotPulseGroupHandlerDifferential | residency,hydration,journal | comparison,selector | 6/25/9/9 | 33.15/4.11 | bounded-activation
hot_pulse_test.go:17 | TestScaleHotPulseSeenDifferential | residency,hydration,journal,full | comparison,selector | 8/1/9/9 | 30.9/11.69 | bounded-activation
hot_team_maintenance_test.go:15 | TestScaleHotTeamMaintenanceIdleAndAutomation | residency,hydration,journal | modes,reload,selector | 1/15/6/6 | 13.95/2.4
hot_team_member_request_test.go:35 | TestScaleHotTeamMemberRequestVisibilityAndCallers | residency,hydration,journal,full | selector | 8/15/2/2 | 157.3/54.12
hot_team_member_request_test.go:208 | TestScaleHotTeamMemberRequestDevelopmentAndErrors | residency,hydration | selector | 7/6/5/5 | 4.14/0.65
hot_webhook_delivery_test.go:19 | TestScaleHotWebhookDeliveryRoutingAndActors | residency,hydration | comparison,modes,reload,selector | 4/22/2/2 | 7.83/1.06
hot_webhook_delivery_test.go:154 | TestScaleHotWebhookDeliveryHealthAggregateCollision | residency,hydration | modes,reload,selector | 4/7/12/12 | 6.94/1.53
hot_webhook_disable_test.go:16 | TestScaleHotWebhookDisableCallbackDifferential | residency,hydration,full | comparison,modes,reload,selector | 8/20/12/12 | 49.07/7.1
hot_webhook_failure_test.go:17 | TestScaleHotWebhookFailureAdapter | residency,hydration | modes,selector | 8/23/11/11 | 7.41/0.91
http_alloc_test.go:17 | TestScaleHTTPAllocations | narrow | selector | -/-/-/- | -/- | build tag loadtest
identity_test.go:15 | TestScaleIdentityDifferential | residency,hydration,journal | comparison,selector | 8/24/7/7 | 14.31/2.73
import_source_hold_test.go:18 | TestImportMultipartSourceHold | residency,hydration,journal | selector | 7/19/4/4 | 3.84/2.8
import_source_hold_test.go:98 | TestImportHandoffSource | residency,hydration | selector | 7/23/2/2 | 4.16/0.5
installed_identity_remigration_test.go:32 | TestInstalledDefaultTaskSourceDifferential | residency,hydration,journal | comparison,selector | 4/19/11/11 | 6.53/0.99
installed_identity_remigration_test.go:109 | TestInstalledExportNamespaceDifferential | residency,hydration,journal | comparison,selector | 5/12/12/12 | 6.05/1.36
installed_identity_remigration_test.go:166 | TestInstalledExportIdentityLifetime | residency,hydration,journal | selector | 1/27/6/6 | 3.71/0.76
installed_identity_remigration_test.go:197 | TestExportCompletionSourceHold | residency,hydration,journal | selector | 5/10/12/12 | 5.95/0.6
integration_application_identity_test.go:21 | TestApplicationIdentityDifferential | residency,hydration,journal | comparison,selector | 2/28/6/6 | 22.23/8.07
integration_application_identity_test.go:157 | TestApplicationTaskIdentityDifferential | residency,hydration,journal | comparison,selector | 7/18/9/9 | 18.72/5.51
integration_gitlab_rotation_test.go:31 | TestGitLabRotationDifferential | residency,hydration,journal,full | comparison,selector | 1/8/12/12 | 6.83/-
integration_hotspot_sql_test.go:20 | TestIntegrationHotspotSQL | residency,hydration,journal | selector | 2/22/-/- | -/-
integration_oauth_test.go:44 | TestIntegrationOAuthDifferential | residency,hydration,journal,full | comparison,selector | 4/24/2/2 | 77.16/23.04
integration_ownership_test.go:24 | TestIntegrationEnvelopeFallbacksAndOwnership | residency | selector | 4/20/8/8 | 4.21/-
integration_ownership_test.go:112 | TestIntegrationWorkerNearLimit | residency,hydration,journal | reload,fixture | 6/11/3/3 | 692/-
integration_ownership_test.go:158 | TestResultAdmissionFailureBeforeRetryCommit | residency,hydration,journal | selector | 1/11/11/11 | 52.04/-
integration_probe_test.go:14 | TestIntegrationProbeWithoutConnectionDifferential | residency,hydration,journal | comparison,selector | 3/5/8/8 | 17.91/3.26
integration_raw_utf8_test.go:211 | TestIntegrationHTTPRawUTF8 | residency,hydration,journal | fixture | 7/21/12/12 | 11.27/-
integration_team_slack_notifications_test.go:37 | TestScaleTeamSlackNotificationsDifferential | residency,hydration,journal | comparison,selector | 1/18/3/3 | 26.95/4.3
integration_test.go:11 | TestScaleIntegrationErrorDifferential | residency,hydration,journal | comparison,fixture | 7/11/8/8 | 23.32/5.23
integration_test.go:29 | TestScaleJiraLinkDifferential | residency,hydration,journal | comparison,fixture | 6/19/4/4 | 36.95/11.71
integrations_test.go:21 | TestScaleIntegrationDifferential | residency,hydration,journal | comparison,selector | 7/6/9/9 | 53.58/13.3
integrations_test.go:100 | TestScaleConnectorDifferential | residency,hydration,journal,full | comparison,selector | 4/20/1/1 | 13.77/2.55
integrations_test.go:172 | TestScaleAgentWebhookScanDifferential | residency,hydration,journal | comparison,selector | 8/4/5/5 | 17.06/2.31
invite_link_permission_test.go:16 | TestWorkspaceInviteLinkNeedsInvitePermission | hydration,journal | selector | 1/11/-/- | 16.31/-
issue_activity_test.go:30 | TestIssueActivityPATCHBurstAndGrace | hydration,journal,narrow,record | fixture | 8/23/-/- | 21.64/-
issue_activity_test.go:145 | TestIssueActivityRelationsAndLinks | hydration,journal,narrow,record | fixture | 2/25/-/- | 25.36/-
issue_activity_test.go:225 | TestIssueActivityPrivateRelationDelivery | hydration,journal,narrow,record | fixture | 3/16/-/- | 51.02/-
issue_attachment_routes_test.go:106 | TestIssueAttachmentRoutesDifferential | residency,hydration,journal,narrow,full | comparison,selector | 2/28/7/7 | 29.59/7.75
issue_batch_admission_test.go:16 | TestThousandIssueBatchDifferential | residency,hydration,journal | comparison,selector | 5/24/3/3 | 442.8/78.9
issue_batch_admission_test.go:29 | TestIssueBatchCancelledSQL | residency,hydration,journal | selector | 2/2/11/11 | 16.06/3.43
issue_batch_test.go:120 | TestScaleIssueBatchDifferential | residency,hydration,journal | comparison,selector | 7/2/5/5 | 188.17/78.92
issue_batch_test.go:232 | TestScaleIssueBatchContentStateDifferential | residency,hydration,journal | comparison,selector | 5/4/1/1 | 20.33/4.76
issue_batch_test.go:245 | TestScaleIssueBatchConcurrent | residency,hydration,journal,full | selector | 4/13/7/7 | 43.47/10.19
issue_batch_test.go:311 | TestScaleIssueBatchInlineCollections | residency,hydration,journal,full | selector | 1/22/5/5 | 35.32/8.17
issue_batch_test.go:402 | TestScaleIssueBatchLarge | residency,hydration,journal | selector | 4/22/4/4 | 173.44/34.08
issue_batch_test.go:415 | TestScaleIssueBatchThousandAtomic | residency,hydration,journal | selector | 7/5/2/2 | 340.39/72.84
issue_bootstrap_deadline_test.go:25 | TestIssueBootstrapFirstByteBound | residency,hydration,journal | selector | 7/19/11/11 | -/- | bounded-activation
issue_bootstrap_deadline_test.go:174 | TestDetachedBootstrapSendsStatusBeforeBody | hydration | selector | 2/10/10/10 | -/-
issue_bootstrap_routes_test.go:280 | TestIssueBootstrapRegisteredRoutes | residency,hydration,journal,full | reload,selector | 5/9/12/12 | 32.25/7.55 | bounded-activation
issue_bootstrap_team_policy_scale_test.go:15 | TestIssueRecordsBootstrapUsesCanonicalTeamPolicyPages | residency,hydration,journal | selector | 7/7/-/- | 10.55/-
issue_cascade_scope_test.go:32 | TestIssueCascadeScopesMatchFullPath | residency,full | comparison,fixture | 3/16/-/- | 16.58/-
issue_child_authorization_test.go:176 | TestIssueChildAuthorization | residency,hydration | reload,selector | 5/15/12/12 | 101.23/52.44
issue_collaboration_join_test.go:105 | TestScaleIssueCollaborationJoinDifferential | residency,hydration,journal,full | comparison,reload,selector | 6/12/11/11 | 13.94/-
issue_creation_test.go:135 | TestCreationProjectionScope | residency,hydration,journal,full | selector | 5/16/2/2 | 14.92/2.67
issue_creation_test.go:233 | TestIssueCreationAutomationDifferential | residency,hydration,journal,full | comparison,selector | 1/18/9/9 | 267.15/47.46
issue_creation_test.go:350 | TestConcurrentCreationDifferential | residency,hydration,journal,full | comparison,selector | 5/16/12/12 | 24.92/4.92
issue_creation_test.go:407 | TestIssueCreationDifferential | residency,hydration,journal | comparison,selector | 2/25/9/9 | 183.73/86.27
issue_label_connection_test.go:158 | TestScaleIssueLabelConnectionWorkBudget | residency,hydration,journal | fixture | 5/13/9/9 | -/-
issue_label_connection_test.go:240 | TestScaleIssueLabelConnectionDifferential | residency,hydration,journal | comparison,fixture | 8/4/8/8 | -/-
issue_permission_read_test.go:172 | TestIssuePermissionGETMiddlewareDifferential | residency,hydration | comparison,selector | 2/22/7/7 | 49.58/19.24
issue_query_errors_test.go:60 | TestIssueQueryConnectionFailureRetryClassification | inspect fixture | reload | 7/14/-/- | 0/-
issue_reaction_routes_test.go:22 | TestIssueReactionRoutesDifferential | residency,hydration,journal,narrow,full | comparison,selector | 5/20/3/3 | 27.72/7.27
issue_read_authorization_test.go:21 | TestLegacyIssueReadAndLabelAuthorization | residency,hydration,journal,access | selector | 2/5/6/6 | 32.33/4.69
issue_read_freshness_test.go:19 | TestIssueReadFreshnessDifferential | residency,hydration,journal,catalog,peer | comparison,selector | 6/20/-/- | 9.37/-
issue_record_authorization_race_test.go:16 | TestBoundedSQLiteIssueAuthorizationPolicyRace | residency,hydration,journal | selector | 6/2/-/- | 5.77/-
issue_record_authorization_test.go:17 | TestIssueRecordAuthorizationDifferential | residency,hydration,full | comparison,reload,selector | 5/21/12/12 | 176.55/106.17
issue_relation_routes_test.go:114 | TestIssueRelationRoutesDifferential | residency,hydration,journal,narrow | comparison,selector | 7/11/6/6 | 218.39/47.41
issue_releases_test.go:21 | TestIssueReleasesRetry | residency,hydration,journal | selector | 1/13/-/- | -/-
issue_releases_test.go:246 | TestIssueReleasesDifferential | residency,hydration,journal,narrow | comparison,selector | 5/20/11/11 | 542.74/123.22
issue_releases_test.go:438 | TestIssueReleasesConcurrent | residency,hydration,journal | selector | 5/12/8/8 | 18.38/4.38
issue_update_snapshot_move_test.go:135 | TestIssueUpdateStoredMoveAudienceDifferential | residency,hydration,journal | comparison,reload,fixture | 1/4/3/3 | 83.3/24.53
issue_update_snapshot_move_test.go:251 | TestIssueUpdateStalePeerRouteDifferential | residency,hydration,journal | comparison,reload,fixture | 4/13/4/4 | 65.17/14.1
issue_update_test.go:397 | TestScaleIssueUpdateFieldsDifferential | residency,hydration,journal | comparison,selector | 6/2/6/6 | 324.02/80.62
issue_update_test.go:478 | TestScaleIssueUpdateTeamMoveDifferential | residency,hydration,journal | comparison,selector | 2/10/3/3 | 201.68/34.91
issue_update_test.go:579 | TestScaleIssueUpdateStoreBoundaries | residency,hydration,journal,full | selector | 3/12/7/7 | 21.8/3.22
issue_update_test.go:616 | TestScaleIssueUpdateSchedulerDifferential | residency,hydration,journal | comparison,selector | 8/23/4/4 | 27.44/7.6
issue_update_test.go:685 | TestScaleIssueUpdateConcurrentSameIssue | residency,hydration,journal,full | comparison,selector | 8/19/9/9 | 51.86/8.97
issue_update_test.go:762 | TestScaleIssueUpdateInlineCollections | residency,hydration,journal,full | selector | 3/16/7/7 | 33.76/6.99
issue_update_test.go:803 | TestScaleIssueUpdateWithoutAuthDifferential | residency,hydration,journal | comparison,selector | 5/5/4/4 | 83.47/22.86
issue_write_differential_test.go:67 | TestIssueWriteDifferential | residency,hydration,journal | comparison,selector | 2/2/8/8 | 903.53/-
issue_write_scope_budget_test.go:78 | TestIssueWriteAllocations | residency,hydration,journal,narrow | selector | 1/2/9/9 | 70.51/-
jira_source_test.go:18 | TestJiraRemoteInstalledSourceHold | residency,hydration,journal | selector | 3/26/8/8 | 15.07/3.1
jira_source_test.go:90 | TestJiraLinksInstalledSourceHold | residency,hydration,journal | selector | 7/27/10/10 | 13.22/3.06
journal_fallback_test.go:14 | TestScaleJournalFallbackKeepsDeliveryAndFreshPermissions | journal,sync | selector | 7/23/1/1 | 34.25/5.62
journal_peers_test.go:16 | TestScaleCanonicalWriterAndBoundedReplica | hydration,record | selector | 2/28/8/8 | 5.85/0.9
journal_peers_test.go:52 | TestScaleQueuedVersionRevocation | hydration | selector | 1/10/10/10 | 7.81/1.06
key_team_scope_realtime_test.go:26 | TestKeyTeamScopeRealtimeDocuments | residency,hydration,journal | modes,selector | 8/14/-/- | 8.32/-
key_team_scope_test.go:101 | TestKeyTeamScopeDocuments | residency,hydration,journal,full,record | comparison,selector | 7/21/-/- | 74.53/-
key_team_scope_test.go:221 | TestKeyTeamScopeIssues | residency,hydration,journal,full | selector | 4/12/-/- | 86.79/-
key_team_scope_test.go:323 | TestKeyTeamScopeDocumentSubRoutesParity | residency,hydration,journal,record | comparison,selector | 7/27/-/- | 55.13/-
key_team_scope_test.go:424 | TestKeyTeamScopeViews | residency,hydration,journal,full,record | selector | 5/7/-/- | 158.25/-
key_team_scope_test.go:521 | TestKeyTeamScopeLegacyGrantlessDocuments | residency,hydration,journal,record | selector | 6/3/-/- | 147.53/-
label_closure_test.go:18 | TestTeamLabelAggregateClosure | residency,hydration,journal,full | selector | 7/19/2/2 | 22.88/5.32
label_closure_test.go:183 | TestTeamLabelProjectReferences | residency,hydration,journal | selector | 8/23/3/3 | 45.22/16.66
label_merge_test.go:13 | TestMergeLabelsRepointsResourcesAndDeletesSources | residency,full | modes,selector | 5/19/-/- | 8.75/-
label_routes_test.go:378 | TestLabelRoutes | residency,hydration,journal,full | selector | 8/23/5/5 | 181.22/-
label_workflow_refs_test.go:155 | TestLabelWorkflowReferencesMerge | residency,hydration,journal,full | modes,selector | 6/8/-/- | 9.68/-
label_workflow_refs_test.go:225 | TestLabelWorkflowReferencesDelete | residency,hydration,journal | fixture | 4/18/-/- | 5.26/-
label_workflow_refs_test.go:300 | TestLabelWorkflowReferencesMove | residency,hydration,journal | fixture | 6/4/-/- | 7.84/-
label_workflow_refs_test.go:410 | TestLabelWorkflowReferencesLoopVersionRestore | residency,hydration,journal | fixture | 5/20/-/- | 2.85/-
label_workflow_refs_test.go:433 | TestExternalLabelWorkflowReferences | residency,hydration,journal | selector | 1/25/-/- | -/-
labels_test.go:100 | TestLabelCreationMeasurement | residency,hydration,journal,full | selector | 2/9/7/7 | 14.57/3.14
labels_test.go:132 | TestTeamLabelCreationDifferential | residency,hydration,journal,full | comparison,selector | 1/8/4/4 | 111.39/57.88
labels_test.go:263 | TestTeamLabelCreationBoundaries | residency,hydration,journal,full | selector | 2/14/11/11 | 19.71/4.16
large_document_bounded_test.go:47 | TestBoundedLargeDocumentRoutes | residency,hydration,journal,catalog,sync | selector | 8/26/-/- | 115.86/-
large_issue_releases_test.go:207 | TestLargeIssueReleasesDifferential | residency,hydration,journal,narrow | comparison,fixture | 4/19/10/10 | 577.05/363.25
large_issue_releases_test.go:211 | TestLargeIssueReleasesRemoveDifferential | residency,hydration,journal,narrow | comparison,fixture | 2/21/12/12 | 422.46/363.25
large_issue_releases_test.go:215 | TestLargeIssueReleasesDescriptionDifferential | residency,hydration,journal,narrow | comparison,fixture | 2/15/7/7 | 267.7/50
large_issue_releases_test.go:219 | TestLargeIssueReleasesDescriptionAtMaxDifferential | residency,hydration,journal,narrow | comparison,fixture | 7/19/6/6 | 417.59/95
large_issue_releases_test.go:223 | TestLargeIssueReleasesRemoveDescriptionAtMaxDifferential | residency,hydration,journal,narrow | comparison,fixture | 3/3/1/1 | 326.3/100
large_issue_releases_test.go:227 | TestLargeIssueReleasesPlainDescriptionDifferential | residency,hydration,journal,narrow | comparison,fixture | 6/16/10/10 | 236.94/75
large_issue_releases_test.go:231 | TestLargeIssueReleasesOverLimitDescriptionDifferential | residency,hydration,journal,narrow | comparison,fixture | 6/27/1/1 | 484.7/80
large_issue_releases_test.go:235 | TestLargeIssueReleasesPeerDifferential | residency,hydration,journal,narrow | comparison,fixture | 1/24/11/11 | 524.12/363.25
legacy_issue_denial_test.go:21 | TestEmptyLegacyIssueAuthorization | residency,hydration,journal,access | selector | 4/18/11/11 | 31.07/5.48
legacy_issue_memory_test.go:24 | TestLegacyWritesAndRealtimeDoNotReadUnrelatedIssues | residency,sync | selector | 3/15/-/- | 4.22/-
legacy_issue_memory_test.go:105 | TestLegacyIssueMemoryAt75675Rows | residency | selector | 1/9/-/- | -/-
legacy_projection_budget_test.go:27 | TestLegacyBootstrapAndResourceShareProjectionBudget | residency,hydration,access | selector | 8/24/-/- | 4.16/-
legacy_view_lane_test.go:31 | TestLegacyViewLaneBoundedWait | residency,hydration | modes,fixture | 5/26/8/8 | 7.76/-
link_preview_test.go:127 | TestLinkPreviewEndpointFetchesCachesAndRejects | full | fixture | 8/13/-/- | 3.95/-
link_preview_test.go:176 | TestLinkPreviewReadsXPostsThroughOEmbedAndFallsBackToThePage | full | fixture | 7/3/-/- | 3.47/-
load_errors_test.go:42 | TestScaleActivationViewCreateAuthorizationBudget | residency,hydration,journal,catalog,sync,peer | fixture | 4/22/10/10 | 6.38/- | bounded-activation
load_errors_test.go:125 | TestScaleActivationMetadataMutationBudget | residency,hydration,journal,catalog,sync,peer,full | fixture | 1/7/11/11 | 6.19/- | bounded-activation
load_errors_test.go:181 | TestScaleActivationMutationScratchBudget | residency,hydration,journal,catalog,sync,peer | fixture | 8/26/9/9 | 6.65/- | bounded-activation
load_test.go:15 | TestScaleSlowConnectionsLoad | presence | selector | 1/5/6/6 | -/0
loadrig_drive_test.go:599 | TestLoadRigDrive | full | fixture | -/-/-/- | -/- | build tag loadtest
loadrig_metrics_test.go:18 | TestLoadRigMetricsDuringStartup | journal,peer | selector | -/-/-/- | -/- | build tag loadtest
loadrig_seed_test.go:55 | TestLoadRigSeed | residency,hydration,journal,catalog,sync,full | selector | -/-/-/- | -/- | build tag loadtest
loadrig_snapshot_auth_test.go:29 | TestLoadRigRestoredFixtureAuthenticatesAcrossReplicas | residency | selector | -/-/-/- | -/- | build tag loadtest
local_store_issue_reads_test.go:19 | TestLocalStoreIssueReadSeparatesSourceRaceFromRevocation | residency,hydration,journal,sync | selector | 1/27/-/- | 12.65/-
local_store_issue_reads_test.go:75 | TestLocalStoreIssueReadsDifferential | residency,journal,sync | comparison,fixture | 3/14/-/- | 11.47/-
local_store_issue_reads_test.go:229 | TestLocalStoreIssueChangesIgnorePulseCursor | residency,hydration,journal,sync | selector | 4/16/-/- | 3.72/-
local_store_issue_reads_test.go:299 | TestLocalStoreIssueChangesIgnoreNotificationSideEffects | residency,hydration,journal,sync | selector | 3/6/-/- | 5.78/-
local_store_issue_writes_test.go:15 | TestLocalStoreIssueWriteReplay | residency,journal,sync | fixture | 3/13/-/- | 5.86/-
local_store_shadow_test.go:25 | TestLocalStoreShadowAuthority | residency,journal,sync | selector | 8/5/-/- | 13.05/-
local_store_shadow_test.go:105 | TestLocalStoreShadowChangesDifferential | residency,journal,sync | comparison,fixture | 2/5/-/- | 10.88/-
loop_attachment_visibility_test.go:29 | TestLoopAttachmentVisibility | residency,hydration,journal,full | reload,selector | 4/23/7/7 | 24.07/6.4
loop_authorization_test.go:26 | TestLoopAuthorizationFollowsTeamAccess | hydration | selector | 2/24/-/- | 30.02/-
loop_cold_work_test.go:26 | TestLoopRunColdToolWrite | residency,hydration,full | selector | 4/21/5/5 | 3.2/-
loop_completion_contract_test.go:60 | TestLoopRunCompletionContract | full | fixture | 2/8/-/- | 8.64/-
loop_connector_selection_test.go:113 | TestLoopRunDiscoversOnlySelectedConnectors | full | selector | 8/5/-/- | 12.18/-
loop_contract_busy_test.go:20 | TestScaleLoopContractStoreWaitsOutBusyColdSlot | residency,hydration | fixture | 2/7/10/10 | 4.62/-
loop_document_occurrence_test.go:144 | TestLoopOccurrenceClaimsAcrossRuns | full | fixture | 6/2/-/- | 3.64/-
loop_finish_test.go:15 | TestScaleLoopFinishDifferential | residency,hydration | comparison,selector | 3/27/5/5 | 5.42/0.52
loop_key_test.go:13 | TestLoopTeamKeyDispatchDifferential | residency,hydration | comparison,selector | 2/25/5/5 | 15.47/1.5
loop_next_run_test.go:61 | TestLoopNextRunDifferential | residency,hydration,journal | comparison,fixture | 6/23/12/12 | 435.93/55
loop_next_run_test.go:65 | TestLoopNextRunReloadedDifferential | residency,hydration,journal | comparison,reload,fixture | 3/25/11/11 | 497.73/55
loop_no_output_test.go:13 | TestLoopNoOutputIsMissingOutputNotAnEmptyReply | full | fixture | 1/28/-/- | 5.67/-
loop_run_scale_test.go:39 | TestLoopRunAtScale | full | selector | 4/4/-/- | -/-
loop_run_start_test.go:88 | TestLoopRunStartDifferential | residency,hydration,journal | comparison,reload,selector | 3/18/7/7 | 79.54/15.45
loop_runs_read_test.go:23 | TestLoopRunReads | hydration,full | selector | 8/5/2/2 | 14.81/-
loop_source_test.go:18 | TestLoopSettingsSourceHold | residency,hydration,journal | selector | 4/25/4/4 | 3.83/0.8
loop_source_test.go:112 | TestLoopVersionsSourceHold | residency,hydration,journal | selector | 4/9/11/11 | 4.08/0.66
loop_text_test.go:47 | TestLoopTextDifferential | inspect fixture | comparison | 8/3/12/12 | 1.65/0.05
loop_turn_outcome_test.go:253 | TestLoopEmptyTurnsAfterToolsEndWithAnAccurateReason | full | fixture | 4/4/-/- | 4.81/-
loop_turn_outcome_test.go:314 | TestLoopTruncatedTurnsPerProtocol | full | fixture | 8/23/-/- | 43.52/-
loop_turn_outcome_test.go:428 | TestLoopDocumentChainNeverRepeatsTheWrite | full | fixture | 8/24/-/- | 15.24/-
manifest_test.go:17 | TestManifestExportDifferential | residency,hydration,journal,full | comparison,selector | 4/20/10/10 | 30.49/7.35
mcp_cold_test.go:32 | TestMCPToolsColdPerOperation | residency,hydration,journal | selector | 4/27/2/2 | 4.31/-
mcp_http_visibility_test.go:18 | TestScaleMCPHTTPVisibility | internal | selector | 3/3/4/4 | 20.64/2.51
mcp_runtime_fixes_test.go:440 | TestMCPCountIssuesCounterArchiveAndTrashParity | inspect fixture | comparison | 7/25/-/- | 6.4/-
measure_test.go:16 | TestScaleMeasurementsMeasure | presence | selector | 5/9/4/4 | 5.43/0.24
member_directory_test.go:21 | TestMemberDirectoryDifferential | residency,hydration,journal | comparison,selector | 7/10/3/3 | 13.12/2.26
member_directory_test.go:155 | TestMemberDirectoryAllocationSample | residency,hydration | selector | 2/19/6/6 | 5.25/0.5
member_transport_test.go:18 | TestScaleThousandMemberTransport | hydration | selector | 5/14/4/4 | 29.78/3.97
membership_authorization_test.go:22 | TestMembershipAuthorization | residency,hydration,access | selector | 5/7/1/1 | 37.92/7.53
mentions_test.go:41 | TestMentionDifferential | inspect fixture | comparison | 1/23/3/3 | 0.01/0
mentions_test.go:102 | TestContentStatePermissions | residency,hydration,journal | selector | 8/28/4/4 | 312.72/77.42
mentions_test.go:150 | TestContentStateRouteDifferential | residency,hydration,journal | comparison,selector | 4/8/2/2 | 59.01/17.21
message_point_test.go:21 | TestMessagePointDifferential | residency,hydration,journal | comparison,selector | 7/4/12/12 | 32.52/21
metadata_event_paths_test.go:21 | TestMetadataEventHandlerFullPathParity | residency,full | comparison,modes,selector | 4/10/-/- | 116.19/-
metadata_prepare_test.go:89 | TestMetadataPrepareCommandReadiesBoundedStart | residency,hydration,journal,catalog | selector | 8/2/-/- | 18.3/-
metadata_upgrade_mysql_integration_test.go:29 | TestDefaultMetadataUpgradeWithRestrictedMySQL | inspect fixture | rollout | -/-/-/- | -/- | build tag integration
metadata_upgrade_test.go:34 | TestDefaultMetadataUpgrade | inspect fixture | rollout | 7/28/-/- | 12.15/-
mode_test.go:17 | TestScaleOffPreservesLegacyCoordination | residency,journal,peer | selector | 3/2/8/8 | 46.46/8.44 | bounded-activation
mode_test.go:108 | TestScaleLegacyFreshnessChecksSQLBeforeReload | residency,journal,peer | selector | 6/15/9/9 | 8.56/- | bounded-activation
mode_test.go:170 | TestScaleOffKeepsLegacyQueue | peer | selector | 8/6/5/5 | 0/0 | bounded-activation
mode_test.go:188 | TestScaleOffFreshnessDuringRedisOutage | journal,peer | selector | 5/16/9/9 | 2.6/0.74 | bounded-activation
mode_test.go:205 | TestScaleUnavailableJournalLogsOnce | peer | selector | 6/1/9/9 | 0/0 | bounded-activation
mutation_database_outage_test.go:22 | TestDatabaseOutageMutationRoutes | residency,hydration,journal,catalog,peer | fixture | 5/13/-/- | 5.51/-
mutation_fast_path_test.go:25 | TestMutationFastPathsMatchFullPath | residency,full | comparison,fixture | 1/1/-/- | 17.43/-
mutation_inputs_test.go:22 | TestScaleMutationSideEffectsDifferentialMutationInputs | residency,narrow,full | comparison,selector | 7/7/4/4 | 101.79/4.91
mutation_inputs_test.go:242 | TestScalePermissionMatrixMutationInputs | narrow | selector | 2/23/11/11 | 297.94/19.5
mutation_inputs_test.go:268 | TestScaleRequestAttribution | narrow | selector | 3/12/4/4 | 66.86/2.34
mutations_test.go:21 | TestScaleMutationSideEffectsDifferentialMutations | hydration,journal,record | comparison,selector | 7/20/2/2 | 91.33/11.81
mutations_test.go:268 | TestScaleInvalidRecordKeysKeepBusinessErrors | hydration,record | selector | 4/26/4/4 | 9.69/0.66
native_readers_test.go:22 | TestClassicHTTPConfiguration | residency,hydration,journal | selector | 7/12/5/5 | 12.29/1.78
native_readers_test.go:87 | TestOwnedExportsDifferential | residency,hydration,journal | comparison,selector | 6/14/2/2 | 79/28.54
new_workspace_test.go:240 | TestCreatedWorkspaceMatchesLegacy | inspect fixture | comparison | 7/21/7/7 | 46.92/-
notification_card_test.go:18 | TestPersonalNotificationCardDifferential | residency,hydration,journal | comparison,selector | 3/19/10/10 | 14.24/2.26
notification_point_test.go:20 | TestNotificationPointDifferential | residency,hydration,journal | comparison,selector | 7/15/1/1 | 19.13/7.02
notification_read_test.go:12 | TestNotificationReadCallerEffects | residency,hydration | selector | 7/9/7/7 | 5.52/0.7
notification_state_test.go:26 | TestScaleRecipientPermissionDifferential | inspect fixture | comparison | 3/26/1/1 | 15.66/1.74
notifications_test.go:176 | TestPreferencesDifferential | residency,hydration,journal,full | comparison,selector | 2/8/8/8 | 32.14/5.13
notifications_test.go:373 | TestTeamLabelDifferential | residency,hydration,journal,full | comparison,selector | 3/24/3/3 | 35.01/12.74
notifications_test.go:493 | TestIssueTemplateDeletionDifferential | residency,hydration,journal,full | comparison,selector | 8/9/9/9 | 208.73/81.17
oauth_authorization_performance_test.go:300 | TestOAuthAuthorizationHTTPDoesNotHydrateOrRewriteUnrelatedRecords | residency | fixture | 2/21/-/- | 31.51/-
oauth_authorization_performance_test.go:337 | TestOAuthAuthorizationHTTPPreservesWorkspaceAndSessionPolicies | residency | fixture | 4/24/-/- | 17.6/-
oauth_authorization_performance_test.go:378 | TestOAuthAuthorizationHTTP20ConcurrentFlows | residency | fixture | 7/1/-/- | 27.6/-
oauth_authorization_performance_test.go:427 | TestOAuthAuthorizationHTTPConcurrentWorkspaceTraffic | residency | fixture | 2/24/-/- | 38.41/-
oauth_authorization_performance_test.go:509 | TestOAuthAuthorizationHTTPAllocationsDoNotScaleWithProjectDirectory | residency | fixture | 2/17/-/- | 79.11/-
oauth_client_lookup_test.go:227 | TestOAuthApplicationByClientIDRoutes | residency,hydration,journal | selector | 1/6/7/7 | 343.97/109.53
oauth_cold_test.go:217 | TestOAuthColdRoutes | residency,hydration,journal,full | selector | 6/15/11/11 | 397.94/119.43
oauth_metadata_test.go:320 | TestOAuthMetadataDifferential | residency,hydration,journal | comparison,selector | 5/14/11/11 | 265.83/67.51
oauth_metadata_test.go:562 | TestOAuthMetadataConcurrent | residency,hydration,journal,full | selector | 2/9/3/3 | 26.22/6.16
oauth_metadata_test.go:619 | TestOAuthMetadataBudget | residency,hydration,journal,full | selector | 8/3/3/3 | 190.73/62.22
oauth_test.go:15 | TestScaleOAuthDifferential | residency,hydration,journal | comparison,selector | 5/26/12/12 | 18.8/4.56
oidc_provider_verification_test.go:196 | TestEnterpriseOIDCClientDifferential | residency,hydration,journal | comparison,selector | 7/10/11/11 | 39.56/8.61
oidc_provider_verification_test.go:325 | TestProviderVerificationDifferential | residency,hydration,journal | comparison,selector | 8/6/1/1 | 66.65/27.11
oidc_provider_verification_test.go:422 | TestProviderVerificationRacesAndBoundaries | residency,hydration,journal | selector | 4/9/9/9 | 16.62/8.27
outage_full_chain_integration_test.go:21 | TestFullChainDatabaseOutageExternal | residency,hydration,journal,catalog,peer | modes,fixture | -/-/-/- | -/- | build tag integration
outage_full_chain_test.go:51 | TestFullChainDatabaseOutageSQLite | residency,hydration,journal,catalog,peer | modes,fixture | 5/13/-/- | 31.3/-
outage_full_chain_test.go:328 | TestLegacyDatabaseOutageDuringWriteAuthorization | residency,hydration,journal,catalog,peer,narrow,record | selector | 4/21/-/- | 16.41/-
output_boundary_test.go:23 | TestScaleRequestStoreOutputOwnership | residency,hydration,journal | selector | 3/28/11/11 | 3.94/0.84
owner_test.go:15 | TestAgentRunOwnerDifferential | residency,hydration,journal | comparison,selector | 4/28/2/2 | 17.14/4.97
parity_core_test.go:17 | TestParityCoreEntityLifecycles | inspect fixture | comparison | 8/28/-/- | 8.13/-
peer_test.go:105 | TestScalePeerAllocation | residency,journal,peer | selector | 2/22/4/4 | 71.1/8.88 | bounded-activation
peer_test.go:146 | TestScalePeerSyncReusesCurrentInstalledGeneration | journal,peer | selector | 3/4/8/8 | 31.81/- | bounded-activation
peer_test.go:191 | TestScaleQueueBoundsAndCoalescesHeads | peer | selector | 5/7/6/6 | 0.03/0 | bounded-activation
peer_test.go:215 | TestScaleRedisLossDuplicationAndReordering | journal,peer | selector | 6/17/8/8 | 6.64/0.99 | bounded-activation
peer_test.go:258 | TestScaleFreshnessWithoutRedisAndFailureClosed | journal,peer | selector | 3/11/2/2 | 3.78/0.85 | bounded-activation
peer_test.go:293 | TestScaleOldWriterAndTombstoneFallback | residency,journal,peer | selector | 7/13/7/7 | 4.4/0.91 | bounded-activation
peer_test.go:326 | TestScaleFlagDefaultsToOff | peer | selector | 1/17/11/11 | 0/0 | bounded-activation
peer_test.go:342 | TestScaleLargeCollectionKeepsExactFallback | residency,journal,peer | selector | 7/24/10/10 | 21.98/6.15 | bounded-activation
peer_test.go:369 | TestScaleClientHintsAreBounded | peer | selector | 5/13/2/2 | 0.04/0 | bounded-activation
peer_test.go:383 | TestScaleRoutineCredentialEventsStaySilent | journal,peer | selector | 6/18/2/2 | 4.41/0.96 | bounded-activation
peers_test.go:12 | TestScaleCanonicalAndSelectedWritersInterleave | hydration,record | selector | 2/13/10/10 | 9.5/1.3
permission_effects_test.go:11 | TestScalePermissionSideEffectsDifferential | hydration,narrow,full,record | comparison,selector | 6/16/11/11 | 56.81/7.94
permission_test.go:7 | TestScalePermissionDifferentialPermission | journal | comparison,selector | 4/1/1/1 | 275.8/45.9
permission_test.go:24 | TestScaleSharedEpochKeepsPrincipalScopes | journal | selector | 5/11/2/2 | 87.19/13.94
permissions_test.go:18 | TestScalePermissionDifferentialPermissions | hydration,full,record | comparison,fixture | 3/17/3/3 | 22.45/3.09
permissions_test.go:152 | TestScaleQueuedAndReplayRevocationPermissions | record | selector | 4/28/9/9 | 28.1/2.1
point_authorization_budget_test.go:19 | TestScalePointAuthorizationBudget | residency,hydration,journal | fixture | 2/26/6/6 | -/-
point_test.go:257 | TestScaleAdvancedPointDifferential | residency,hydration,journal | comparison,fixture | 3/2/8/8 | 43.21/18.28
policy_test.go:231 | TestScalePolicyDifferential | residency,hydration,journal,full | comparison,selector | 1/1/6/6 | 41.22/14.93
policy_test.go:355 | TestScaleSCIMProfileAndAudit | residency,hydration,journal | selector | 5/11/10/10 | 14.23/1.77
policy_test.go:429 | TestScaleCredentialsAndUploadDifferential | residency,hydration,journal | comparison,selector | 5/11/11/11 | 11.65/2.28
presence_test.go:62 | TestScaleQueuedAndReplayPermissionDifferential | inspect fixture | comparison | 1/27/3/3 | 10.46/0.58
presence_test.go:104 | TestScaleMinimalPresenceCompatibilityAndNoRosterScan | presence | selector | 2/18/3/3 | 5.06/0.16
presence_test.go:137 | TestScaleMinimalPresenceDefaultsOn | presence | selector | 4/3/11/11 | 0/0
presence_test.go:153 | TestScalePresencePermissionDifferential | presence | comparison,selector | 3/20/7/7 | 14.01/0.83
producer_upload_authorization_test.go:21 | TestProducerUploadBasenameAuthorization | residency,hydration,journal,access | comparison,selector | 8/17/8/8 | 83.6/121.69
project_directory_api_test.go:45 | TestPlanningBootstrapScopesIssueDetails | residency | selector | 3/4/-/- | 3.5/-
project_directory_api_test.go:152 | TestProjectListBootstrapStreamsFavoriteIssueHistory | residency | selector | 6/5/-/- | 4.14/-
project_document_link_budget_test.go:27 | TestScaleProjectLinkedDocumentHTTPBudget | residency,hydration,journal,catalog,sync | selector | 7/15/3/3 | -/-
project_edit_budget_test.go:115 | TestScaleProjectSummaryWithLargeUserDirectory | residency,hydration,journal,access | fixture | 6/18/-/- | -/-
project_edit_budget_test.go:141 | TestScaleProjectEditBudget | residency,hydration,journal,access | fixture | 7/23/-/- | -/-
project_history_issue_create_test.go:24 | TestIssueCreateInProjectWithDecadesOfProgressHistory | residency,hydration,journal,sync | selector | 5/2/-/- | 8.24/-
project_list_test.go:31 | TestProjectListDifferential | residency,hydration,journal,sync | comparison,selector | 4/8/6/6 | 99.71/22.94
project_point_read_budget_test.go:69 | TestScaleProjectPointReadBudget | residency,hydration,journal,access | selector | 4/20/12/12 | -/-
project_point_reads_test.go:37 | TestScaleProjectPointReadsDifferential | residency,hydration,journal,access | comparison,selector | 6/2/10/10 | -/-
project_progress_read_test.go:15 | TestProjectProgressHistoryAuthorization | residency,hydration,journal,full | selector | 6/22/2/2 | -/- | bounded-activation
project_template_issues_test.go:265 | TestCreateProjectFromTemplateCreatesIssuesOnFullMutationPath | residency,full | selector | 4/1/-/- | 3.64/-
project_template_writes_test.go:17 | TestProjectTemplateWriteAggregateHold | residency,hydration,journal | selector | 1/9/5/5 | 11.75/2.01
project_templates_test.go:21 | TestProjectTemplateListDifferential | residency,hydration | comparison,selector | 6/11/2/2 | 17.44/2.16
project_templates_test.go:152 | TestProjectTemplateLegacyLargeBaseline | residency,hydration | selector | 3/11/11/11 | 79.13/3.07
project_update_test.go:244 | TestScaleProjectUpdateDifferential | residency,hydration,journal,full,record | comparison,selector | 5/7/2/2 | 347.91/- | bounded-activation
project_visibility_test.go:155 | TestProjectVisibilityDifferential | residency,hydration,journal,sync | comparison,selector | 6/15/12/12 | 15.74/2.72
projection_gate_test.go:20 | TestResourceReadsAreBoundedByTheProjectionGate | residency,access | selector | 6/27/-/- | 3.98/-
projection_proof_test.go:50 | TestScaleAPIDocumentProjectionMatchesLegacy | sync | comparison,selector | 7/12/11/11 | 15.81/1.41
public_comments_test.go:17 | TestPublicCommentsHTTPDifferential | residency,hydration,journal,full | comparison,selector | 6/4/1/1 | 108.13/32.06
public_directory_test.go:93 | TestScalePublicDirectoryDifferential | residency,hydration,journal | comparison,selector | 3/15/11/11 | -/-
public_directory_test.go:217 | TestScalePublicDirectoryDevelopmentBeyondRecordBatch | residency,hydration,journal | selector | 7/27/11/11 | -/-
public_directory_test.go:287 | TestScalePublicDirectoriesIgnoreLegacyViewLane | residency,hydration,journal | selector | 8/8/8/8 | -/-
public_label_record_test.go:16 | TestScalePublicLabelRecordDifferential | residency,hydration,journal | comparison,selector | 1/16/7/7 | 31.32/8.56
public_resource_records_test.go:31 | TestScalePublicResourceRecordHandlerDifferential | residency,hydration,journal,access | comparison,selector | 8/27/9/9 | 123.15/30.33
public_resource_records_test.go:232 | TestScalePublicResourceRecordNULIdentityDifferential | residency,hydration,journal,access | comparison,selector | 7/3/1/1 | 13.93/1.75
pulse_history_test.go:20 | TestScalePulseHistoryDifferential | residency,hydration,journal | comparison,selector | 8/7/1/1 | 35.53/8.39
pulse_remaining_test.go:19 | TestScalePulseRemainingChildDifferential | residency,hydration,journal | comparison,selector | 6/9/9/9 | 17.23/2.07
pulse_remaining_test.go:109 | TestScalePulseRemainingRequestDifferential | residency,hydration,journal | comparison,selector | 6/7/12/12 | 13.43/2.4
pulse_summary_read_test.go:32 | TestScalePulseSummaryReadDifferential | residency,hydration,journal | comparison,modes,selector | 5/26/9/9 | 39.72/5.83
pulse_summary_write_test.go:72 | TestScalePulseSummaryWriterServerPolicyDifferential | residency,hydration,journal | comparison,modes,selector | 8/11/12/12 | 22.09/5.85
pulse_summary_write_test.go:224 | TestScalePulseSummaryWriterSchedulerDifferential | residency,hydration,journal | comparison,modes,selector | 3/2/12/12 | 4.25/0.73
query_window_routes_test.go:78 | TestRoutesDifferential | residency,hydration,journal,sync | comparison,selector | 8/9/7/7 | 42.33/11.52
read_leaf_routes_test.go:91 | TestReadLeafRoutesDifferential | residency,hydration,journal,full | comparison,reload,selector | 3/5/3/3 | 193.33/42.43
readers_test.go:30 | TestWebhookSelectionDifferential | residency,hydration,journal | comparison,selector | 6/4/5/5 | 52.6/12.01
readers_test.go:164 | TestTeamResourcesDifferential | residency,hydration,journal | comparison,selector | 2/21/4/4 | 122.66/24.85
reads_test.go:22 | TestLoopRunReadsDifferential | residency,hydration,journal | comparison,selector | 7/8/12/12 | 25.53/9.91
reads_test.go:159 | TestInternalConversationIdentityDifferential | residency,hydration,journal | comparison,selector | 1/11/1/1 | 19.86/4.76
reads_test.go:270 | TestCodingSettingsDifferential | residency,hydration,journal,full | comparison,selector | 2/26/6/6 | 23.93/5.68
realtime_database_outage_test.go:125 | TestRealtimeDatabaseOutageIdleSSE | residency,hydration,journal,catalog,peer | fixture | 6/13/-/- | 21.58/-
realtime_integration_test.go:13 | TestScaleRealtimeUsesJournalCursor | journal,sync | selector | 5/4/12/12 | 5.78/0.96 | bounded-activation
realtime_presence_test.go:51 | TestPresenceDifferential | residency,hydration,journal,presence | comparison,reload,selector | 2/8/6/6 | 19.99/4.76
realtime_rules_cache_test.go:18 | TestPulseRulesAreSharedPerWorkspaceCopy | residency | selector | 4/3/-/- | 3.77/-
record_hydration_permissions_test.go:19 | TestScalePermissionDifferentialRecordHydrationPermissions | hydration | comparison,selector | 8/23/11/11 | 30.8/1.75
record_hydration_permissions_test.go:166 | TestScaleReadSnapshotReleasedBeforeSocket | residency,hydration | selector | 5/26/4/4 | 3.77/0.46
record_journal_capture_test.go:12 | TestRecordJournalCaptureCommand | residency,journal,catalog | selector | 6/15/-/- | 3.31/-
record_kind_authorization_test.go:201 | TestRecordKindAuthorizationDifferential | inspect fixture | comparison | 2/11/1/1 | 159.7/417
record_kind_authorization_test.go:203 | TestRecordKindAuthorizationDifferentialPart2 | residency,hydration,journal,access | comparison,fixture | 7/8/2/2 | 154.81/417
record_kind_authorization_test.go:207 | TestRecordKindAuthorizationDifferentialPart3 | residency,hydration,journal,access | comparison,fixture | 1/12/3/3 | 159.37/417
record_selection_measurement_test.go:21 | TestScaleMeasurementsRecordSelectionMeasurement | journal,full,record | fixture | 7/7/10/10 | -/0
records_test.go:16 | TestScaleRecordWritesDifferential | residency,hydration,journal,full | comparison,selector | 1/25/5/5 | 118.63/43.96
records_test.go:123 | TestScaleWebhookDeliveryDifferential | residency,hydration,journal | comparison,selector | 4/1/6/6 | 12.07/1.97
records_test.go:183 | TestScaleLoopFeedbackDifferential | residency,hydration,journal | comparison,selector | 6/28/8/8 | 16.41/2.34
recurrence_normalization_test.go:40 | TestRecurringNormalizationTickerDifferential | residency,hydration,journal,narrow,full | comparison,selector | 1/14/10/10 | 6.61/1.41
recurring_large_test.go:13 | TestRecurringFourMiBDescriptionRequiredSuccess | residency,hydration,journal,full | modes,reload,selector | 6/10/3/3 | 158.35/11.57
recurring_occurrence_test.go:379 | TestRecurringOccurrenceDifferential | residency,hydration,journal,full | comparison,modes,reload,selector | 6/14/7/7 | 88.71/17.86
recurring_occurrence_test.go:672 | TestRecurringOccurrenceFullFallback | residency,hydration,journal,full | selector | 3/3/2/2 | 849.62/242.45
redis_test.go:21 | TestRealtimeReceiptDoesNotWaitForRedisPublish | peer | selector | 1/17/-/- | -/-
redis_test.go:73 | TestScaleCompactHeadAndMixedReaderEnvelope | journal,peer | selector | 3/24/1/1 | 5.09/0.95 | bounded-activation
reference_authorization_test.go:15 | TestReferenceAuthorizationDifferential | residency,hydration,journal,access | comparison,fixture | 7/26/10/10 | 311.32/175
reference_authorization_test.go:19 | TestReferenceAuthorizationDifferentialPart2 | residency,hydration,journal,access | comparison,fixture | 8/10/11/11 | 356.13/175
release_ci_scope_test.go:15 | TestReleaseCIOutOfScopeIssuesAreUnknown | residency,hydration,journal | selector | 3/27/-/- | 12/-
release_ci_scope_test.go:73 | TestReleaseCIAutomationsAndOutputsIsolatePrivateIssues | residency,hydration,journal | selector | 3/27/-/- | -/-
release_source_test.go:19 | TestReleaseKeySourceCompatibilityHold | residency,hydration,journal | selector | 4/19/7/7 | 15.37/1.83
release_test.go:19 | TestReleaseKeyDifferential | residency,hydration,journal,full | comparison,selector | 2/11/1/1 | 54.18/13.14
request_cost_test.go:112 | TestScaleRequestSQLBudget | access | selector | 5/7/7/7 | 51.62/5.59
resident_bootstrap_test.go:25 | TestResidentBootstrapConcurrentProjectionBudget | residency,hydration,journal,full | selector | 8/24/-/- | -/-
resident_bootstrap_test.go:112 | TestScaleResidentBootstrapImage | residency,hydration,journal,full | selector | 7/27/3/3 | 181.48/-
resident_document_write_test.go:81 | TestScaleResidentDocumentWrite | residency,hydration,journal,record | selector | 5/10/9/9 | 23.28/-
resident_document_write_test.go:150 | TestScaleResidentDocumentWriteStale | residency,hydration,journal,record | selector | 2/27/12/12 | 27.81/-
resident_document_write_test.go:223 | TestScaleResidentDocumentWriteConcurrent | residency,hydration,journal,record | selector | 8/2/9/9 | 33.59/-
resident_image_callers_test.go:50 | TestFlagOffAccessorCallers | inspect fixture | rollout | 7/15/3/3 | 4.72/-
resident_image_oversize_test.go:26 | TestIssueBootstrapOversizeResidentImage | residency,hydration,journal | selector | 2/10/10/10 | -/- | bounded-activation
residual_producer_upload_test.go:27 | TestResidualProducerUploadAuthorization | residency,hydration,journal,access | comparison,selector | 1/27/4/4 | 23.05/7.11
resource_access_test.go:64 | TestScalePermissionDifferentialResourceAccess | access | comparison,selector | 3/24/10/10 | 187.14/14.84
resource_access_test.go:236 | TestScaleFlagAndNarrowRoutes | access | selector | 4/13/10/10 | 0/0
resource_access_test.go:258 | TestScaleRequestAuthorizationMatchesLegacyDuringRevocation | residency,access | comparison,selector | 2/18/12/12 | 10.23/2.99
resource_access_test.go:306 | TestScalePeerCompatibilityResourceAccess | access | selector | 2/26/10/10 | 7.77/2.64
resource_auth_sql_test.go:19 | TestResourceAuthorizationSQL | residency,hydration,journal,access | comparison,selector | 5/21/9/9 | 14.08/1.88
resource_authorization_budget_test.go:37 | TestBoundedSavedViewMutationAuthorizationBudget | residency,hydration,journal,catalog,sync,peer,full | fixture | 5/9/-/- | 6.86/-
resource_authorization_budget_test.go:114 | TestScaleActivationPointResourceAuthorizationBudget | residency,hydration,journal,access | selector | 2/25/3/3 | 21.17/- | bounded-activation
resource_authorization_test.go:21 | TestPointResourceAuthorization | residency,hydration,journal,access | selector | 5/7/4/4 | 71.09/16.44
resource_connections_test.go:34 | TestScaleProjectConnectionDuringAPIKeyUse | residency,hydration,journal | selector | 8/5/8/8 | 5.67/-
resource_connections_test.go:137 | TestScaleResourceConnectionsHTTPTable | residency,hydration,journal | selector | 1/9/5/5 | 352.46/94.29
resource_connections_test.go:306 | TestScaleResourceConnectionsEncodingLifetime | residency,hydration,journal | selector | 2/25/11/11 | 14.2/2
resource_connections_test.go:369 | TestScaleResourceConnectionsSigningFallback | residency,hydration,journal | selector | 3/20/7/7 | 23.92/2.14
resource_connections_test.go:420 | TestScaleResourceConnectionsSQLAndDevelopmentContext | residency,hydration,journal | selector | 8/24/9/9 | 11.4/1.83
resource_relation_list_test.go:18 | TestScaleResourceRelationListDifferential | residency,hydration,journal | comparison,reload,selector | 6/20/10/10 | 180.09/51.07
resource_relation_list_test.go:184 | TestScaleResourceRelationListBorrowedSQLPoolOne | residency,hydration,journal | selector | 2/6/9/9 | 4.74/0.92
resource_request_test.go:82 | TestScaleResourceRequestLifetime | residency,hydration,journal,access | selector | 8/10/7/7 | 17.77/2.31
resource_request_test.go:316 | TestScaleResourceRequestOffContextAndHTTPParity | residency,hydration,journal,access | comparison,selector | 6/4/7/7 | 12.36/2.06
resource_window_permissions_test.go:18 | TestScalePermissionDifferentialResourceWindowPermissions | hydration,sync | comparison,selector | 5/3/9/9 | 52.46/6.73
resource_window_routes_test.go:135 | TestResourceWindowRoutesDifferential | residency,hydration,journal,sync | comparison,selector | 6/28/10/10 | 122.16/31.4
restore_test.go:19 | TestRestoreTeamDifferential | residency,hydration,journal,full | comparison,selector | 3/10/2/2 | 72.54/28.46
retained_upload_release_test.go:51 | TestRetainedUploadReleaseDifferential | residency,hydration,journal | comparison,selector | 6/2/6/6 | 5.05/1.65
review_import_test.go:305 | TestReviewImportCreatesOpenPullRequestsAndSkipsUnchangedOnes | full | fixture | 1/4/-/- | 8.93/-
revocation_test.go:15 | TestScaleQueuedAndReplayedDocumentRevocation | hydration,record | selector | 7/9/12/12 | 6.35/1.28
rollback_roundtrip_test.go:992 | TestScaleRollbackRoundTrip | residency,hydration,journal,catalog | rollout,fixture | 4/28/6/6 | 50.15/-
rollback_roundtrip_test.go:1012 | TestScaleRollbackReopenWithoutCatalogCompletion | residency,hydration,journal,catalog | selector | 5/16/4/4 | 39.42/-
rotation_test.go:16 | TestScaleCredentialRotationDifferential | residency,hydration,journal | comparison,selector | 7/21/4/4 | 20.48/6.31
route_sweep_test.go:238 | TestAllRoutesFlagOnDifferential | residency,hydration,journal,access | comparison,rollout,selector | 4/4/4/4 | 805.89/212.09 | bounded-activation
route_temperature_guard_test.go:260 | TestColdRoutingFollowsTheTable | residency,hydration | modes,fixture | 1/24/5/5 | 12.02/-
runtime_source_hold_test.go:14 | TestRuntimeTypedSourceHold | residency,hydration,journal,internal | selector | 6/15/7/7 | 11.81/1.74
runtime_test.go:15 | TestWorkerDraftLoopDifferential | residency,hydration,journal,internal | comparison,selector | 2/10/2/2 | 34.53/6.96
scale_activate_a_flags_test.go:23 | TestScaleActivateAFlagDefaults | sync | selector | 4/12/-/- | 0/-
scale_activate_a_flags_test.go:44 | TestScaleActivateASyncV2CapabilityGate | sync | selector | 1/15/-/- | 0/-
scale_activate_a_integration_test.go:51 | TestScaleActivateALegacyReadRollback | hydration,sync | selector | 5/10/-/- | 7.41/-
scale_activate_a_integration_test.go:119 | TestScaleActivateAManifestKeepsIncompleteProtocolDisabled | journal,sync | selector | 6/28/-/- | 3.76/-
scale_activate_a_replicas_test.go:22 | TestScaleActivateAOldAndNewBinariesShareCanonicalRecords | hydration,sync | selector | 3/19/-/- | -/-
scale_activate_b1_realtime_test.go:5 | TestScaleActivateB1CredentialTelemetryWithUnreadyJournal | journal,sync | rollout,selector | 8/19/10/10 | 0/0
scale_activate_b1_replicas_test.go:22 | TestScaleActivateB1MixedBinaryRollback | residency,hydration,journal,sync,peer | fixture | 8/12/1/1 | -/0
scale_activate_b1_replicas_test.go:26 | TestScaleActivateB1JournalMixedBinaryRollback | residency,hydration,journal,sync,peer | fixture | 3/11/11/11 | -/0
scale_permission_matrix_point_test.go:15 | TestScalePermissionMatrixPointAuthorization | residency,hydration,journal,access | fixture | 8/24/8/8 | -/-
scale_permission_matrix_test.go:334 | TestScaleDifferentialPreservesEmptyAndNull | inspect fixture | comparison | 3/26/10/10 | 0/0
scim_native_test.go:21 | TestSCIMNativeDirectoryDifferential | residency,hydration,journal | comparison,selector | 3/25/9/9 | 59.89/27.67
scope_boundary_test.go:19 | TestScaleDevelopmentReadUsesTheDefaultWorkspace | hydration,record | selector | 1/2/2/2 | 11.4/0.66
scoped_access_test.go:22 | TestScaleScopedAccessorWorkedExamples | residency,hydration,journal,full | selector | 4/20/10/10 | 21.73/5.9
search_concurrency_test.go:19 | TestConcurrentWorkspaceSearch | residency,hydration,journal,pool | selector | 7/3/-/- | -/-
search_query_test.go:30 | TestMetadataSearchHTTPDifferential | residency,hydration,journal | comparison,selector | 4/1/-/- | 14.33/-
security_batch_d_test.go:180 | TestSecurityBatchDIssueTemplateAuthorization | residency,sync | fixture | 7/15/-/- | -/-
security_batch_d_test.go:284 | TestSecurityBatchDDocumentTemplateAuthorization | residency,sync | fixture | 8/12/-/- | -/-
security_batch_d_test.go:358 | TestSecurityBatchDSyncV2DocumentCredentialScope | residency,sync | fixture | 7/7/-/- | -/-
security_batch_d_test.go:502 | TestSecurityBatchDBootstrapPrivateTeamFiltering | residency,sync | fixture | 3/23/-/- | -/-
security_batch_d_test.go:615 | TestSecurityBatchDPrivateDocumentMentionNotifications | residency,sync | fixture | 5/9/-/- | -/-
session_touch_test.go:79 | TestScaleSessionTouchPermissionDifferential | inspect fixture | comparison | 5/1/6/6 | 33.46/5.74
settings_budget_test.go:73 | TestSettingsPropertyBudgetDifferential | residency,hydration,journal,full | comparison,selector | 4/14/8/8 | 38.79/13
settings_reads_test.go:19 | TestSettingsReadsSQLBudget | residency,hydration,journal | selector | 4/4/-/- | -/-
settings_settings_test.go:19 | TestSettingsPointDifferential | residency,hydration,journal | comparison,fixture | 3/19/8/8 | 269.06/86.67
settings_settings_test.go:152 | TestSettingsPointFailures | residency,hydration,full | selector | 7/8/5/5 | 17.31/4.25
settings_test.go:53 | TestScaleGuidanceMeasurement | residency,hydration,journal,full | selector | 7/21/6/6 | 6.72/1.1
settings_test.go:170 | TestScaleGuidanceDifferential | residency,hydration,journal,full | comparison,selector | 8/5/5/5 | 21.39/6.43
shared_cache_search_test.go:26 | TestSharedCacheDifferential | residency,sync | comparison,fixture | 7/7/-/- | 108.63/-
shared_cache_search_test.go:353 | TestSharedCacheSearchWithoutRedis | residency,sync | fixture | 3/21/-/- | 6.43/-
side_effects_test.go:16 | TestScaleMutationSideEffectsDifferentialSideEffects | hydration,record | comparison,selector | 7/21/2/2 | 24.71/1.79
snapshot_buffers_test.go:14 | TestScaleReusedBootstrapPermissionDifferential | hydration | comparison,selector | 3/6/6/6 | 106.24/3.61
source_charge_test.go:36 | TestCreatedWorkspacesHoldOneSourceCharge | residency,hydration,journal,catalog | selector | 1/14/1/1 | 54.01/-
spool_test.go:28 | TestScaleBHTTPSpoolCleanup | hydration | selector | 4/8/1/1 | 0.41/0.03
spool_test.go:108 | TestScaleBConcurrentLargeResponsesShareStoreBudget | hydration | selector | 6/19/11/11 | 4.47/0.03
spool_test.go:176 | TestScaleBUnavailableTemporaryDirectory | hydration | selector | 6/16/8/8 | 0/0
spool_test.go:193 | TestScaleBSigningKeepsNonJSONHeaders | hydration | selector | 5/4/6/6 | 0/0
spool_test.go:213 | TestScaleBSigningSurvivesSpoolFallback | hydration | selector | 5/17/6/6 | 22.58/0.59
spool_test.go:261 | TestScaleBProductionMiddlewareSignsWithoutSpool | hydration | selector | 7/2/11/11 | 19.23/0.96
spool_test.go:331 | TestScaleBSignedStringSourceDifferential | inspect fixture | comparison | 5/9/9/9 | 20.01/0.26
spool_test.go:365 | TestScaleBPermissionDifferentialWithNoSpooling | inspect fixture | comparison | 4/22/5/5 | 24.06/1.71
spool_test.go:370 | TestScaleBSignedLargeHistoryEncodingIsBounded | hydration | selector | 3/20/6/6 | 57.97/6.68
store_wrapper_boundary_test.go:1553 | TestWrapperGuardDetectsFlagOnReach | inspect fixture | rollout | 3/27/12/12 | 0/0
stream_test.go:22 | TestScaleJSONByteDifferential | hydration | comparison,selector | 5/9/4/4 | 0.02/0
stream_test.go:94 | TestScaleHugeHistoryEncodingIsBounded | hydration | selector | 8/22/2/2 | 2.03/1.24
stream_test.go:112 | TestScaleSignedURLFileDifferential | inspect fixture | comparison | 3/14/3/3 | 12/0.55
stream_test.go:156 | TestScaleDetachedDownloadReleasesProducer | hydration | selector | 5/23/2/2 | 0.25/0.01
stream_test.go:186 | TestScaleDetachedPagedBootstrapReleasesProducer | hydration | selector | 2/22/12/12 | 0/0
stream_test.go:206 | TestScaleDownloadCancellationAndPanicRelease | hydration | selector | 4/2/11/11 | 0.15/0
stream_test.go:237 | TestScaleSigningKeepsNonJSONStreaming | hydration | selector | 5/26/5/5 | 0/0
stream_test.go:263 | TestScaleSigningBeyondLegacyBufferLimit | hydration | selector | 1/3/8/8 | 35.8/2.5
stream_test.go:306 | TestScaleCancelledJSONStopsWithinChunk | hydration | selector | 8/8/3/3 | 0.02/0
sync_access_race_test.go:141 | TestSyncChangesAccessRaceWithAPIKeyUse | residency,hydration,journal,sync | fixture | 1/2/-/- | 11.99/-
sync_access_race_test.go:205 | TestSyncChangesAccessRaceExhaustedIsRetryable | residency,hydration,journal,sync | fixture | 3/18/-/- | 12.62/-
sync_access_race_test.go:233 | TestSyncChangesAccessRaceKeepsGenuineDenials | residency,hydration,journal,sync | fixture | 8/22/-/- | 10.13/-
sync_pulse_page_test.go:26 | TestSyncChangesPulsePagesDifferential | residency,hydration,journal,sync | comparison,selector | 2/12/-/- | 24.13/- | bounded-activation
sync_pulse_page_test.go:264 | TestSyncChangesReprojectsAPageRacedByAWrite | residency,hydration,journal,sync | modes,selector | 6/7/-/- | 15.13/- | bounded-activation
sync_read_access_retry_test.go:26 | TestSyncReadRetriesChangedAccessMetadata | journal,sync | fixture | 4/27/10/10 | 20.06/-
sync_test.go:19 | TestScaleManifestAndUnreadyRoutes | sync | selector | 5/25/5/5 | 4.26/1.11
sync_test.go:127 | TestScaleBatchReadScopeAndBounds | sync | selector | 6/8/8/8 | 4.61/0.67
sync_test.go:167 | TestScaleLegacyConnectionsAndTokens | sync | selector | 7/14/1/1 | 8.68/1.07
sync_test.go:242 | TestScaleSyncResponseEncodingAdmission | residency,hydration,journal,catalog,sync,peer | fixture | 6/18/-/- | -/-
sync_test.go:267 | TestScaleManifestAllocationWithBodyGrowth | sync | selector | 7/4/12/12 | 66.39/8.87
sync_v2_test.go:427 | TestScaleRevokeWhileDeltaReadAndDurableReplay | sync | selector | 8/13/5/5 | 13.61/1.4
sync_v2_test.go:466 | TestScaleOldServerAndRollbackWireFallback | residency,hydration,journal,sync | selector | 8/1/1/1 | 8.92/1.29
sync_v2_test.go:487 | TestScaleSyncRaceProofAndCoverageReset | residency,hydration,journal,sync | selector | 8/10/11/11 | 12.66/-
sync_v2_test.go:564 | TestSyncV2LargeOrgDirectoryAndPolicyBudgetResponse | residency,hydration,journal,sync | selector | 4/24/-/- | -/-
team_access_revision_race_test.go:28 | TestTeamAccessSurvivesConcurrentRevisionChange | hydration | selector | 4/11/-/- | 11.73/-
team_collision_test.go:17 | TestImportedTeamAggregateCollision | residency,hydration,journal | selector | 8/14/5/5 | 16.08/2.15
team_collision_test.go:89 | TestRestoreTeamTypedPrefixes | residency,hydration,journal | selector | 4/6/12/12 | 80.78/36.88
team_create_membership_race_test.go:148 | TestTeamCreateMembershipRace | residency,hydration,journal | fixture | 6/20/9/9 | 34.49/1.6
team_create_membership_race_test.go:158 | TestTeamCreateSubTeamMembershipRace | residency,hydration,journal | fixture | 6/28/3/3 | 20.24/1.98
team_create_test.go:476 | TestScaleTeamCreateDifferential | residency,hydration,journal | comparison,selector | 6/22/6/6 | 304.01/146.2
team_create_test.go:678 | TestScaleTeamCreateConcurrentDifferential | residency,hydration,journal,full | comparison,selector | 4/6/5/5 | 32.59/8.95
team_create_test.go:772 | TestScaleTeamCreatePeerDifferential | residency,hydration,journal,full | comparison,modes,selector | 1/24/11/11 | 27.7/6.67
team_handler_test.go:21 | TestTeamHandlerDifferential | residency,hydration,journal | comparison,selector | 1/11/2/2 | 134.26/41.32
team_handler_test.go:223 | TestTeamLargeBodyAndCurrentKey | residency,hydration,journal | selector | 5/12/10/10 | 11.83/1.93
team_membership_authorization_test.go:23 | TestTeamMembershipAuthorization | residency,hydration,journal,access | selector | 1/12/10/10 | 32.91/5.01
team_move_test.go:405 | TestScaleTeamMoveAcceptDifferential | residency,hydration,journal | comparison,selector | 7/16/8/8 | 84.31/36.47
team_move_test.go:508 | TestScaleTeamMoveConcurrentSameTeam | residency,hydration,journal,full | selector | 1/11/6/6 | 30.07/9.2
team_move_test.go:572 | TestScaleTeamMoveAutoApplyDifferential | residency,hydration,journal | comparison,selector | 7/1/7/7 | 49.08/24.12
team_move_test.go:642 | TestScaleTeamMoveKernelRefusals | residency,hydration,journal,full | selector | 1/12/7/7 | 19.19/4.26
team_mutation_fast_path_test.go:24 | TestTeamAdministrationFastPathsMatchFullPath | residency,full | comparison,selector | 5/4/-/- | 26.17/-
team_purge_test.go:17 | TestPurgeExpiredTeamInputs | residency,hydration,journal | selector | 2/25/3/3 | 13.43/2.6
team_resource_authorization_test.go:19 | TestTeamResourceRouteDifferential | residency,hydration,journal,access,full | comparison,reload,selector | 8/25/12/12 | 74.07/17.71
team_resource_authorization_test.go:225 | TestAuthorizationCancellationAndBoundaries | residency,hydration,journal | selector | 2/13/8/8 | 12.14/1.81
team_scoped_collections_test.go:233 | TestTeamScopedCollectionsBootstrap | residency,hydration,full | selector | 5/21/-/- | 59.44/-
team_scoped_collections_test.go:290 | TestKeyTeamScopeWorkspaceDocuments | residency,hydration,journal,full,record | selector | 1/5/-/- | 31.82/-
team_settings_cascade_persist_test.go:311 | TestTeamSettingsCascadesPersist | residency | selector | 7/25/-/- | 42.95/-
team_settings_read_test.go:30 | TestTeamSettingsRead | residency,hydration,journal,full | selector | 2/1/3/3 | 62.49/-
template_reach_followups_test.go:76 | TestTeamDefaultTemplatesFollowTemplateVisibility | residency,hydration,full | selector | 5/18/-/- | 21.68/-
template_reach_followups_test.go:162 | TestTeamTemplatePermissionDefault | residency,hydration | modes,selector | 6/13/-/- | 33.75/-
template_team_reach_test.go:78 | TestTemplateTeamReach | residency,hydration,full | modes,selector | 1/11/-/- | 38.98/-
tenfold_transfer_test.go:34 | TestScaleProgrammeTenfoldTransfer | hydration,sync | selector | -/-/-/- | -/- | build tag loadtest
time_input_http_test.go:14 | TestTimeInputTeamLabelHTTP | residency,hydration,journal | modes,selector | 5/7/1/1 | 12.52/1.93
transport_test.go:327 | TestScaleWorkReservationsReleaseOnPanic | full | fixture | 2/18/2/2 | 0/0
trash_authorization_test.go:20 | TestTrashAuthorizationDifferential | residency,hydration,journal,access,full,record | comparison,selector | 3/18/5/5 | 52.31/9.24
trash_round_trip_test.go:19 | TestTrashRoundTripRestoresLinks | residency,full | modes,selector | 6/26/-/- | 28.19/-
triage_admission_test.go:18 | TestTriageAccumulatedCandidateOrder | residency,hydration,journal | modes,selector | 3/9/8/8 | 15.02/2.09
triage_admission_test.go:90 | TestTriageScoringProjection | residency,hydration,journal | selector | 5/22/4/4 | 13/1.9
triage_admission_test.go:149 | TestTriageLargeGenerationDifferential | residency,hydration,journal | comparison,fixture | 8/26/9/9 | 98.62/144.49
triage_admission_test.go:157 | TestTriageThousandGenerationDifferential | residency,hydration,journal | comparison,fixture | 4/24/7/7 | 270/400.11
triage_batch_test.go:175 | TestThousandIssueBatchTriageDifferential | residency,hydration,journal | comparison,fixture | 8/9/6/6 | 726.65/219.79
triage_batch_test.go:179 | TestThousandIssueBatchTriageAutoDifferential | residency,hydration,journal | comparison,fixture | 6/22/3/3 | 530.03/225
triage_batch_test.go:183 | TestThousandIssueBatchTriageAutoReloadedDifferential | residency,hydration,journal | comparison,reload,fixture | 1/17/3/3 | 413.24/225
triage_batch_test.go:187 | TestThousandIssueBatchTriageMoveDifferential | residency,hydration,journal | comparison,fixture | 7/18/9/9 | 605.34/320
triage_batch_test.go:191 | TestThousandIssueBatchTriageMoveReloadedDifferential | residency,hydration,journal | comparison,reload,fixture | 4/28/7/7 | 481.03/320
triage_batch_test.go:195 | TestThousandIssueBatchTriageMoveIntoTriageDifferential | residency,hydration,journal | comparison,fixture | 8/26/8/8 | 461.45/400
triage_batch_test.go:199 | TestThousandIssueBatchTriageMoveIntoTriageReloadedDifferential | residency,hydration,journal | comparison,reload,fixture | 5/26/9/9 | 485.58/400
triage_batch_test.go:311 | TestThousandIssueBatchWithHistoryDifferential | residency,hydration,journal | comparison,selector | 5/11/12/12 | 360.29/78.14
triage_identity_test.go:14 | TestTriageRefreshIdentityDifferential | residency,hydration,journal | comparison,selector | 1/2/9/9 | 14.84/2.49
triage_identity_test.go:70 | TestTriageInstalledViewerFullWrite | residency,hydration,journal | selector | 6/17/4/4 | 14.51/1.81
triage_leftovers_test.go:141 | TestTriageUntouchedPeerWriteMatchesLegacyServer | residency,hydration,journal | comparison,selector | 8/26/12/12 | 64.06/23.86
triage_leftovers_test.go:356 | TestTriageSuggestionListReorderDifferential | residency,hydration,journal | comparison,fixture | 1/16/12/12 | 616.86/170
triage_leftovers_test.go:360 | TestTriageSuggestionListReorderReloadedDifferential | residency,hydration,journal | comparison,reload,fixture | 7/27/3/3 | 461.63/170
triage_leftovers_test.go:364 | TestTriageSuggestionListReorderBulkDifferential | residency,hydration,journal | comparison,fixture | 7/10/6/6 | 725.14/285
triage_leftovers_test.go:368 | TestTriageSuggestionListReorderBulkReloadedDifferential | residency,hydration,journal | comparison,reload,fixture | 6/6/4/4 | 797.73/285
triage_leftovers_test.go:466 | TestTriageSuggestionReorderOverPeerRows | residency,hydration,journal | selector | 8/16/6/6 | 76.68/27.88
triage_leftovers_test.go:542 | TestTriageRerunReturnsOneResultPerIssue | residency,hydration,journal | selector | 3/5/5/5 | 106.61/26.7
triage_member_snapshots_test.go:79 | TestTriageTeamMoveMemberSnapshots | residency,hydration,journal,full | selector | 1/23/8/8 | 98.78/37.11
triage_member_snapshots_test.go:221 | TestTriageTeamMoveMembershipRemovedConcurrently | residency,hydration,journal,full | selector | 8/27/7/7 | 38.71/12.76
triage_members_test.go:51 | TestTriageTeamMoveKeepsStaleMemberSnapshots | residency,hydration,journal,full | selector | 4/10/2/2 | 19.69/3.86
triage_scan_test.go:217 | TestLowScoreTriageGenerationDifferential | residency,hydration,journal,full | comparison,selector | 5/12/8/8 | 671.33/82.85
triage_suggestions_test.go:178 | TestScaleTriageListSuggestionsDifferential | residency,hydration,journal | comparison,selector | 2/17/12/12 | 53.82/12.34
triage_suggestions_test.go:271 | TestScaleTriageSuggestionPrimitivesDifferential | residency,hydration,journal | comparison,selector | 6/8/11/11 | 14.3/2.64
triage_suggestions_test.go:376 | TestScaleTriageProjectedWorkspaceDifferential | residency,hydration,journal | comparison,selector | 4/21/8/8 | 26.6/4.27
triage_writer_budget_test.go:207 | TestThousandIssueTriageGenerationDifferential | residency,hydration,journal | comparison,fixture | 1/25/9/9 | 442.81/200
triage_writer_budget_test.go:211 | TestThousandIssueTriageAutoActionsDifferential | residency,hydration,journal | comparison,fixture | 3/21/5/5 | 537.18/205
triage_writer_budget_test.go:218 | TestThousandIssueTriageTeamAutoMoveDifferential | residency,hydration,journal | comparison,fixture | 7/7/2/2 | 735.23/225
triage_writer_budget_test.go:290 | TestThousandIssueTriageConflictingWrite | residency,hydration,journal | selector | 1/1/8/8 | 966.21/347.11
triage_writer_budget_test.go:333 | TestThousandIssueTriageBudgetCeiling | residency,hydration,journal | fixture | 4/13/1/1 | 661.34/150
triage_writer_budget_test.go:337 | TestThousandIssueTriageReloadedBudgetCeiling | residency,hydration,journal | reload,fixture | 2/23/7/7 | 526.5/200
triage_writer_budget_test.go:341 | TestThousandIssueTriageBudgetRefusal | residency,hydration,journal | fixture | 4/13/4/4 | 391.72/105
triage_writer_budget_test.go:345 | TestThousandIssueTriageReloadedBudgetRefusal | residency,hydration,journal | reload,fixture | 7/12/5/5 | 370.86/145
triage_writer_test.go:269 | TestScaleTriageSuggestionStateWriterDifferential | residency,hydration,journal | comparison,selector | 2/19/11/11 | 35.72/12.95
triage_writer_test.go:327 | TestScaleTriagePruneWriterDifferential | residency,hydration,journal | comparison,selector | 2/6/2/2 | 20.33/4.75
triage_writer_test.go:363 | TestScaleTriageWriterConcurrentSameIssue | residency,hydration,journal,full | selector | 1/20/3/3 | 19.18/5.19
triage_writer_test.go:413 | TestScaleTriageRegenerationWriterDifferential | residency,hydration,journal | comparison,selector | 1/4/5/5 | 24.97/5.92
triage_writer_test.go:508 | TestScaleTriageGenerateWriterDifferential | residency,hydration,journal | comparison,selector | 3/5/8/8 | 36.37/7.15
triage_writer_test.go:604 | TestScaleTriageRunWriterDifferential | residency,hydration,journal | comparison,selector | 8/14/11/11 | 27.84/5.7
upload_test.go:12 | TestUploadSettingsBudgetDifferential | residency,hydration | comparison,selector | 2/11/12/12 | 5.2/0.57
view_dashboard_authorization_test.go:133 | TestViewDashboardAuthorizationDifferential | residency,hydration,journal,access | comparison,fixture | 1/4/5/5 | 147.89/407.64
view_dashboard_authorization_test.go:137 | TestViewDashboardAuthorizationDifferentialPart2 | residency,hydration,journal,access | comparison,fixture | 3/13/6/6 | 129.84/407.64
webhook_json_routing_test.go:17 | TestScaleWebhookJSONRoutingDifferential | residency,hydration | comparison,modes,selector | 6/27/12/12 | 6.37/0.99
webhooks_test.go:30 | TestApplicationWebhookDifferential | residency,hydration,journal,full | comparison,selector | 1/7/2/2 | 21.86/8.17
webhooks_test.go:234 | TestCodingArtifactWorkspaceDifferential | residency,hydration | comparison,selector | 4/12/2/2 | 13.84/2.31
wip_test.go:25 | TestSelectedConnectorFailuresDifferential | residency,hydration | comparison,selector | 2/10/4/4 | 7.06/0.72
wip_test.go:154 | TestLoopReplyAndTimeoutDifferential | residency,hydration | comparison,selector | 2/2/4/4 | 4.7/0.5
worker_chat_sweep_test.go:17 | TestScaleWorkerChatSweepDifferential | residency,hydration,internal | comparison,selector | 8/15/11/11 | 33.29/-
worker_point_test.go:18 | TestWorkerDefinitionDifferential | residency,hydration,journal | comparison,selector | 7/19/10/10 | 16.43/3.94
worker_point_test.go:176 | TestWorkerContextPreconditions | residency,hydration,journal | selector | 8/23/6/6 | 6.38/1.18
worker_reply_test.go:59 | TestWorkerReplyDifferential | residency,hydration,journal,internal | comparison,selector | 6/16/1/1 | 9.16/3.05
workflow_close_test.go:959 | TestWorkflowActionTriggerDifferential | residency,hydration,journal,narrow,full | comparison,fixture | 4/4/11/11 | 339.86/51
workflow_headers_test.go:148 | TestWorkflowHeadersDifferential | residency,hydration,journal,internal | comparison,reload,selector | 4/13/8/8 | 45.61/6.04
workflow_matrix_test.go:22 | TestWorkflowPermissionAndOutputMatrix | residency,hydration,journal,narrow,full | selector | 6/4/5/5 | 193.21/62.79
workflow_point_test.go:123 | TestWorkflowPointWriterBounded | residency,hydration,journal,narrow,full | fixture | 7/7/6/6 | 61.64/-
workflow_tick_close_test.go:31 | TestWorkflowDueSchedulerWeekdayAndSunday | residency,hydration,journal,narrow,full | fixture | 3/6/1/1 | 26.32/-
workflow_tick_close_test.go:156 | TestWorkflowRunCancellationAtomicity | residency,hydration,journal,narrow,full | comparison,fixture | 4/9/5/5 | 25.16/-
workflow_tick_test.go:15 | TestWorkflowScheduleTickDifferential | residency,hydration,journal,narrow,full | comparison,selector | 4/23/3/3 | 14.73/6.06
workflow_write_test.go:161 | TestWorkflowRunDifferential | residency,hydration,journal,narrow,full | comparison,selector | 2/16/1/1 | 411.72/280.3
workspace_account_settings_test.go:230 | TestAccountSettings | residency,hydration,journal,full | selector | 4/8/9/9 | 74.94/-
workspace_freshness_test.go:27 | TestBoundedWorkspaceReloadWaitsForTarget | residency,hydration | fixture | 8/24/-/- | 4.48/-
workspace_freshness_test.go:69 | TestWorkspaceReloadPanicBecomesRequestError | residency,hydration | fixture | 2/27/-/- | 4.18/-
workspace_freshness_test.go:97 | TestWorkspaceFreshnessDeadlineProbeAcceptsOnlyCurrentState | residency,hydration | fixture | 5/11/-/- | 3.92/-
workspace_freshness_test.go:137 | TestWorkspaceFreshnessDeadlineProbeHandlesCompletedRefreshRace | residency,hydration | fixture | 8/12/-/- | 10.3/-
workspace_freshness_test.go:178 | TestLegacyWorkspaceFreshnessDeadlineProbeAcceptsOnlyCurrentState | residency,hydration | fixture | 5/13/-/- | 8.02/-
workspace_purge_test.go:14 | TestWorkspacePurgeIdentityDifferential | residency,hydration,journal | comparison,selector | 1/4/3/3 | 10.85/1.4
workspace_rename_test.go:18 | TestWorkspaceRenameColdDifferential | residency,hydration | comparison,fixture | 4/11/5/5 | 8.57/-
write_admission_test.go:74 | TestWriteAdmissionReadsSaturatingWorkBudget | residency,hydration,journal,catalog,sync,peer | fixture | 6/14/10/10 | -/- | bounded-activation
write_admission_test.go:127 | TestWriteAdmissionLockWaitIsBounded | residency,hydration,journal,catalog,sync,peer | fixture | 8/4/4/4 | -/- | bounded-activation
write_admission_test.go:155 | TestWriteAdmissionInterleavesWithLongBackgroundWrite | residency,hydration,journal,catalog,sync,peer | fixture | 2/6/6/6 | -/- | bounded-activation
write_admission_test.go:198 | TestWriteAdmissionSessionReadsStayFastUnderMetadataLoad | residency,hydration,journal,catalog,sync,peer | fixture | 7/19/7/7 | -/- | bounded-activation
write_amplification_mysql_test.go:21 | TestMySQLImportWriteAmplification | full | fixture | 7/7/-/- | -/-
write_chain_boundary_test.go:1427 | TestWriteChainHotBoundaries | residency | fixture | 4/8/10/10 | 32.05/11.28
write_chain_boundary_test.go:1514 | TestGuardDetectsFlagOnReach | inspect fixture | rollout | 3/25/5/5 | 0/0
```

</details>

<details>
<summary>Store tests</summary>

```text
Source:line | test | selector families | reason | plain/race/PG/MySQL | SQLite/dialect seconds
access_permission_test.go:16 | TestScaleResidentPolicyPermissionDifferential | residency,journal | comparison,selector | 2/6/2/2 | 22.22/3.66
account_collection_read_test.go:227 | TestAccountCollectionWarmReloadBodyBound | residency,hydration,journal | reload,selector | 3/5/2/2 | 5.15/1.08
account_read_test.go:201 | TestAccountInstalledReloadAndEmptyCatalog | residency,hydration | reload,selector | 3/12/3/3 | 4.06/0.65
account_read_test.go:274 | TestAccountGuardedLargeKeysAndRows | residency | selector | 2/12/4/4 | 3.32/0.48
account_read_test.go:435 | TestAccountCountsPrecedeInstalledLock | residency | selector | 1/12/2/2 | 3.34/0.24
activation_guard_test.go:11 | TestScaleActivationGuardAcceptsColdConsumers | hydration,journal,peer | selector | 3/13/2/2 | 0.09/-
activation_test.go:17 | TestScaleSmallCommitUsesOneStatement | journal | selector | 2/13/1/1 | 7.28/1.86 | mysql-capture
activation_test.go:57 | TestScaleOffHasNoRowTriggers | journal | selector | 1/13/4/4 | 2.34/0.25 | mysql-capture
activation_test.go:89 | TestScaleSmallCommitFaultRollsBackEverySidecar | journal | selector | 1/1/2/2 | 2.95/0.35 | mysql-capture
activation_test.go:123 | TestScaleUnchangedSummaryKeepsRelations | journal | selector | 2/13/2/2 | 4.21/0.36 | mysql-capture
activation_test.go:147 | TestScaleContentKeysMatchGoEncoding | journal | selector | 1/9/2/2 | 3.46/0.91 | mysql-capture
activation_test.go:166 | TestScaleTimezoneKeepsEpochAndAccessChangesRevoke | journal | selector | 1/14/2/2 | 3.79/0.71 | mysql-capture
activation_test.go:204 | TestScaleSQLiteBodyEditsKeepAuthorization | journal | selector | 2/7/1/1 | 5.28/- | mysql-capture
activation_test.go:276 | TestScaleSQLitePolicyEpochKeepsSessionAcrossCredentialWrites | journal | selector | 2/4/4/4 | 4.07/- | mysql-capture
activation_test.go:333 | TestScaleSQLitePolicyEpochChecksExistingCollectionRows | journal | selector | 3/8/2/2 | 4.5/- | mysql-capture
activation_test.go:375 | TestScaleSQLiteTextRowsUseByteOffsets | journal | selector | 2/2/1/1 | 2.78/0.73 | mysql-capture
activation_test.go:396 | TestScaleContentKeyFitsCanonicalIDLimits | journal | selector | 3/2/1/1 | 3.76/0.34 | mysql-capture
activation_test.go:411 | TestScaleInlineKeysAreBoundedAndSpillIsAtomic | journal | selector | 3/11/3/3 | 4.2/0.69 | mysql-capture
activation_test.go:446 | TestScaleInlineProtocolBypassFailsCoverageAndRepairs | journal | selector | 3/1/3/3 | 3/0.34 | mysql-capture
activation_test.go:475 | TestScaleLockedOrderIsReusedAndInvalidatedByWrites | journal | selector | 3/2/4/4 | 4.29/0.7 | mysql-capture
activation_test.go:518 | TestScaleAccountNoopPreservesTimestampAndWriteBudget | journal | selector | 2/9/4/4 | 3.01/0.34 | mysql-capture
activation_test.go:560 | TestScaleEnableRequiresBoundedRepair | journal | selector | 2/14/4/4 | 8.22/1.02 | mysql-capture
activation_test.go:643 | TestScaleSmallSummaryMatchesStreaming | journal | selector | 2/11/1/1 | 3.8/0.69 | mysql-capture
activation_test.go:691 | TestScaleActivationRepairMakesProgressWithinWriteBudget | journal | selector | 3/4/2/2 | 6.15/1.95 | mysql-capture
actor_test.go:19 | TestImplicitActorDifferential | residency,hydration,journal | comparison,modes,selector | 3/5/4/4 | 8/2.11
actor_test.go:263 | TestActorRetryIsolation | residency,hydration,narrow | selector | 3/2/1/1 | 3.65/0.51
agent_owner_test.go:16 | TestAgentSessionOwnedBy | residency,hydration,journal | selector | 2/8/2/2 | 5.39/1.07
agent_session_draft_loop_lookup_test.go:15 | TestAgentSessionDraftLoop | residency,hydration,journal | selector | 1/9/2/2 | 4.86/1.44
agent_session_read_test.go:226 | TestScaleAgentSessionWarmReloadAndPin | residency,hydration | reload,selector | 1/8/1/1 | 4.73/0.38
agent_session_stream_test.go:181 | TestSessionFullFieldSmallRowRebase | residency,hydration | selector | 2/1/4/4 | 3.55/0.24
agent_web_access_test.go:85 | TestAgentWebAccessMigrationDifferential | residency,hydration,journal | comparison,modes,selector | 3/5/1/1 | 11.75/2.13
agent_web_access_test.go:226 | TestAgentWebAccessFreshPolicyAndCapacity | residency,hydration,journal | selector | 3/4/2/2 | 3.3/0.88
agent_web_access_test.go:290 | TestAgentWebAccessMigrationRollback | residency,hydration,journal | selector | 1/12/3/3 | 3.54/0.8
aggregate_lookup_test.go:69 | TestFindAggregateValueMatchesFullWalk | inspect fixture | comparison | 2/1/-/- | 4.23/-
aggregate_publication_test.go:20 | TestAggregatePublicationDifferential | inspect fixture | comparison | 3/3/3/3 | 714.44/73.18
aggregate_test.go:236 | TestAggregateOverlayDifferential | inspect fixture | comparison | 2/3/4/4 | 0.08/0.02
aggregate_test.go:439 | TestAggregateScopedProducerDifferential | residency,hydration,journal | comparison,modes,selector | 3/3/1/1 | 11.6/2.59
aggregate_test.go:547 | TestAggregateCanceledProducer | residency,hydration,journal | selector | 3/9/2/2 | 3.15/0.85
alloc_test.go:60 | TestScaleCallbackAllocationBudget | narrow | selector | -/-/-/- | -/- | build tag loadtest
appending_test.go:47 | TestAppendingDifferential | residency,hydration,journal | comparison,modes,selector | 2/7/4/4 | 4.73/1.19
appending_test.go:146 | TestAppendingRejectsAndRollsBack | residency,hydration | selector | 2/7/2/2 | 3.41/0.51
appending_test.go:234 | TestAppendingFirstShapeAndConcurrent | residency,hydration | selector | 1/10/4/4 | 3.69/0.58
appending_test.go:296 | TestAppendingLegacyDispatch | residency,hydration | selector | 2/10/3/3 | 3.7/0.45
application_access_test.go:77 | TestScaleApplicationAccessNativeAndOutputOwnership | residency,hydration | reload,selector | 1/7/1/1 | 3.72/0.66
application_access_test.go:190 | TestScaleApplicationAccessSnapshotBudgetAndIgnoredBodies | residency,hydration | selector | 2/11/4/4 | 9.34/1
application_access_test.go:322 | TestScaleApplicationWebhookInstallationsReadUsesOnlyHomePolicy | residency | selector | 1/2/2/2 | -/-
application_hooks_test.go:20 | TestApplicationWebhookCount | residency,hydration | selector | 2/11/1/1 | 8.34/0.47
application_hooks_test.go:109 | TestImportIssuesIdentityDifferential | residency,hydration | comparison,selector | 2/13/1/1 | 6.28/0.94
application_hooks_test.go:211 | TestIssueSequenceMigrationDifferential | residency,hydration | comparison,selector | 1/13/4/4 | 4.64/0.68
application_identity_ids_test.go:30 | TestApplicationIdentityIDsSource | residency | modes,selector | 2/8/1/1 | 3.41/0.81
application_identity_ids_test.go:213 | TestApplicationIdentityIDsProducer | residency,hydration,journal | modes,selector | 1/12/4/4 | 3.91/1
application_task_context_read_sql_test.go:18 | TestScaleApplicationTaskContextReadContentProducerDifferential | residency,hydration | comparison,selector | 2/10/-/- | -/-
application_task_context_read_sql_test.go:107 | TestScaleApplicationTaskContextReadRawBatches | residency,hydration,journal | selector | 3/14/1/1 | 6.22/1.78
application_task_context_read_sql_test.go:185 | TestScaleApplicationTaskContextReadPhysicalBatch | residency,hydration,journal | selector | 2/2/1/1 | 3.54/0.71
application_task_context_read_sql_test.go:266 | TestScaleApplicationTaskContextReadSQLDifferential | residency,hydration,journal | comparison,selector | 3/6/3/3 | 3.86/1.7
application_task_context_read_test.go:163 | TestScaleApplicationTaskContextReadDatabase | residency,hydration,journal | comparison,selector | 2/2/2/2 | 10.79/1.23
application_webhook_sweep_read_test.go:174 | TestScaleApplicationWebhookSweepWarmReloadBodyBound | residency,hydration | reload,selector | 2/1/3/3 | 9.88/1.11
ask_status_read_test.go:142 | TestScaleAskStatusWarmReloadAndPin | residency,hydration | reload,selector | 1/9/1/1 | 16.38/1.9
attachment_migration_test.go:20 | TestAttachmentMigrationDifferential | residency,hydration,journal | comparison,selector | 1/12/3/3 | 24.91/2.17
attachment_source_hold_test.go:14 | TestAttachmentImportedIdentitySourceHold | residency,hydration,journal | selector | 3/1/3/3 | 3.37/0.69
attachment_typed_test.go:151 | TestTypedAttachmentDifferential | residency,hydration,journal | comparison,modes,fixture | 1/4/2/2 | 16.54/2.1
attachment_typed_test.go:209 | TestTypedAttachmentCheckpointIdentity | residency,hydration,journal | modes,fixture | 1/1/3/3 | 6.63/1.03
attachment_typed_test.go:278 | TestTypedAttachmentJSONSemantics | residency,hydration,journal | modes,fixture | 3/7/2/2 | 6.32/1.67
attachment_typed_test.go:342 | TestTypedAttachmentAtomicity | residency,hydration,journal | modes,fixture | 1/6/3/3 | 7.85/1.53
attachment_typed_test.go:433 | TestTypedAttachmentAdmission | residency,hydration,journal | fixture | 1/8/2/2 | 4.1/0.77
attachment_typed_test.go:492 | TestTypedAttachmentImportedIdentity | residency,hydration,journal | modes,fixture | 1/13/1/1 | 3.39/0.47
audit_test.go:13 | TestAuditNativeAggregateID | residency,hydration,journal | modes,selector | 2/6/1/1 | 3.47/0.4
audit_test.go:71 | TestAuditSynchronousSinkMutation | residency,hydration,journal | modes,selector | 2/8/2/2 | 7.71/1.6
auth_policy_test.go:14 | TestAuthenticationProviderPolicy | residency | selector | 1/4/2/2 | 4.84/0.66
auth_registry_test.go:83 | TestWorkspaceByIDAuthorizationCallers | residency,hydration | selector | 3/10/4/4 | 6.09/0.8
auth_test_fixture_test.go:74 | TestAuthTestFixtureDifferential | residency,hydration,journal | comparison,modes,selector | 3/14/4/4 | 7.19/0.27
bootstrap_content_walk_test.go:70 | TestBootstrapContentSQLOrder | residency,hydration,journal | selector | 1/10/3/3 | 2.63/0.59
bootstrap_content_walk_test.go:142 | TestBootstrapContentKinds | residency,hydration | fixture | 1/1/3/3 | 2.69/0.24
bootstrap_content_walk_test.go:160 | TestBootstrapContentMalformedVisitor | residency,hydration | fixture | 1/8/1/1 | 3.77/0.23
bootstrap_content_walk_test.go:198 | TestBootstrapContentBorrowedSnapshot | residency,hydration | fixture | 3/13/4/4 | 3.27/0.52
bootstrap_content_walk_test.go:237 | TestBootstrapContentOwnedSnapshot | residency,hydration | fixture | 2/11/3/3 | 5.06/0.53
bootstrap_content_walk_test.go:283 | TestBootstrapContentLargeDenseAndPageBounds | residency,hydration | fixture | 1/6/3/3 | 10.16/0.75
bootstrap_content_walk_test.go:369 | TestBootstrapContentCancellationQuotaAndRelease | residency,hydration | fixture | 2/7/4/4 | 3.1/0.54
bootstrap_encoding_identity_test.go:9 | TestBootstrapEncodingGenerationsTrackFields | residency,hydration,journal | fixture | 1/13/-/- | 5.32/-
bootstrap_issue_walk_test.go:93 | TestBootstrapIssueWalkSQLOrderAndReferences | residency,hydration,journal | reload,fixture | 2/10/4/4 | 4.55/1.02
bootstrap_issue_walk_test.go:144 | TestBootstrapIssueWalkAccessMatrix | residency,hydration,journal | fixture | 1/4/2/2 | 3.83/0.88
bootstrap_issue_walk_test.go:201 | TestBootstrapIssueOutlinesLiteral | residency,hydration,journal | fixture | 3/14/4/4 | 3.27/0.82
bootstrap_issue_walk_test.go:264 | TestBootstrapIssueWalkLargeDenseAndRelease | residency,hydration,journal | fixture | 3/7/2/2 | 11.22/1.21
bootstrap_projection_read_test.go:89 | TestBootstrapProjectedHeaderJSONWarmReloadGrowth | residency,hydration,journal | reload,fixture | 2/8/3/3 | 46.15/8.96
bootstrap_projection_read_test.go:156 | TestBootstrapExplicitHandoffAndDefaults | residency,hydration,journal | fixture | 1/4/2/2 | 4.69/0.74
bootstrap_projection_read_test.go:308 | TestBootstrapPermissionProjectedHeaderJSON | residency,hydration,journal | reload,fixture | 2/3/2/2 | 13.03/5.1
bootstrap_projection_read_test.go:494 | TestBootstrapCancellationQuotaAndLifetime | residency,hydration,journal | fixture | 3/8/2/2 | 37.17/5.46
bootstrap_projection_read_test.go:624 | TestResidentBootstrapRetriesAfterWorkRelease | residency,hydration,journal | fixture | 2/10/-/- | -/-
bootstrap_session_bodies_test.go:72 | TestBootstrapSessionBodyCodecs | inspect fixture | reload | 3/8/1/1 | 7.84/1
bootstrap_session_bodies_test.go:137 | TestBootstrapSessionDatabaseBodies | residency,hydration,journal | reload,fixture | 1/5/4/4 | 86.24/11.85
bootstrap_test.go:316 | TestLogicalJSONWarmReloadAndLargeBodies | residency,hydration | reload,selector | 2/11/2/2 | 57.85/4.37
bootstrap_update_maps_test.go:50 | TestBootstrapUpdateMapDifferential | inspect fixture | comparison | 1/4/3/3 | 0.49/0.08
bounded_issue_lifecycle_test.go:15 | TestBoundedIssueLifecycleTransaction | residency,hydration,journal | selector | 3/9/-/- | 3.46/-
bounded_metadata_budget_test.go:15 | TestBoundedRolloutStartupBudgets | residency,hydration,journal,catalog | selector | 2/11/-/- | 15.9/-
bounded_metadata_prepare_order_test.go:155 | TestBoundedMetadataRolloutPrepareMixedCaseCollections | residency,hydration,journal,catalog | selector | 1/8/-/- | 21.34/-
bounded_metadata_prepare_order_test.go:237 | TestCatalogCollectionWalkVisitsEachOnce | residency,hydration,journal,catalog | selector | 1/3/-/- | 1.9/-
bounded_metadata_prepare_order_test.go:304 | TestBoundedMetadataRolloutPrepareOrphanJournalScopes | residency,hydration,journal,catalog | fixture | 1/9/-/- | 4.95/-
bounded_metadata_rollout_test.go:82 | TestBoundedRolloutCatalogTextRowsAndSkips | residency,hydration,journal,catalog | selector | 3/5/-/- | 10.3/-
bounded_metadata_rollout_test.go:226 | TestBoundedRolloutJournalRepairPass | residency,hydration,journal,catalog | selector | 2/10/-/- | 8.02/-
bounded_metadata_rollout_test.go:291 | TestBoundedRolloutFastCatalogEqualsStepwise | residency,hydration,journal,catalog | fixture | 3/12/-/- | 88.74/-
bounded_portfolio_documents_test.go:71 | TestBoundedPortfolioDocumentRollbackAndReplay | residency,hydration,journal | selector | 2/11/-/- | 5.19/-
bounded_startup_history_test.go:107 | TestBoundedMetadataStartupHistoryHeavy | residency,hydration,journal,catalog,sync | fixture | 1/2/-/- | 118.01/-
bounded_startup_history_test.go:143 | TestBoundedMetadataStartupHistoryHeavyMySQL | residency,hydration,journal,catalog,sync | fixture | 2/10/-/- | -/-
bounded_startup_test.go:33 | TestBoundedStartupMatchesLegacy | residency,hydration,journal | comparison,modes,selector | 2/6/2/2 | 8.57/-
bounded_views_personal_test.go:13 | TestBoundedSavedViewScopedCascade | residency,hydration,journal | selector | 2/11/-/- | 37.22/-
bounded_views_personal_test.go:161 | TestBoundedSavedViewRejectsStaleAuthorization | residency,hydration,journal | selector | 3/7/-/- | 4.93/-
bounded_views_personal_test.go:219 | TestBoundedSavedViewSQLiteCredentialChurn | residency,hydration,journal | selector | 3/5/-/- | 3.88/-
bounded_views_personal_test.go:284 | TestBoundedSavedViewReauthorizesUnderTheWriteLock | residency,hydration,journal | selector | 2/3/3/3 | -/-
bounded_views_personal_test.go:344 | TestBoundedSavedViewTypedShareHeaders | residency,hydration,journal | selector | 2/2/-/- | 2.93/-
canonical_read_page_test.go:13 | TestCanonicalReadPages | residency,journal | selector | 1/10/4/4 | 2.48/0.54
catalog_first_record_test.go:54 | TestRecordJournalMySQLCheckpointUsesCurrentOmissions | residency,hydration,journal,catalog | selector | 1/14/-/- | -/-
catalog_first_record_test.go:90 | TestRecordJournalMySQLBackfillLockOrder | residency,hydration,journal,catalog | selector | 2/5/-/- | 0/-
catalog_first_record_test.go:189 | TestScaleCatalogFirstRecordThenColdWrite | residency,hydration,journal | comparison,selector | 2/11/4/4 | 7.22/-
catalog_first_record_test.go:317 | TestScaleCatalogNewCollectionCheckpointBounds | residency,hydration,journal | selector | 1/4/2/2 | 3.59/-
catalog_plans_test.go:14 | TestScaleCatalogExplainIndexesCatalogPlans | journal | fixture | 2/11/3/3 | 409.16/45.74
catalog_scalar_test.go:36 | TestCatalogScalarEOF | residency,journal,catalog | selector | 2/7/2/2 | 2.54/0.25
catalog_scalar_test.go:64 | TestCatalogScalarInvalidEOF | residency,journal,catalog | selector | 1/7/3/3 | 2.57/0.53
catalog_scalar_test.go:81 | TestCatalogScalarOtherBranches | residency,journal,catalog | selector | 3/12/4/4 | 2.34/0.24
catalog_scalar_test.go:115 | TestCatalogWorkspaceSettingsLifecycle | residency,hydration,journal,catalog | selector | 3/2/1/1 | 5/1.53
catalog_test.go:173 | TestScaleCatalogDifferentialFiltersOrdersAndSlugs | journal | comparison,fixture | 3/13/4/4 | 6.52/3.84
catalog_test.go:241 | TestScaleResumeDeleteAndHalfBackfill | journal | fixture | 3/13/2/2 | 8.01/7.3
catalog_test.go:304 | TestScaleCustomerFilterDifferential | journal | comparison,fixture | 3/5/1/1 | 0.23/0.11
catalog_test.go:335 | TestScaleFailedBatchRollsBackCheckpointAndRelations | journal | fixture | 3/9/4/4 | 0.28/0.14
chat_ask_test.go:82 | TestChatAskDifferential | residency,hydration,journal,full | comparison,selector | 3/6/3/3 | 104.29/116.37
chat_ask_test.go:268 | TestChatAskCancellationAndBudget | residency,hydration,journal | selector | 1/6/1/1 | 3.27/0.99
chat_display_read_test.go:171 | TestScaleChatDisplayComposedGeneration | residency,hydration | selector | 3/8/4/4 | 3.39/0.27
chat_display_read_test.go:271 | TestScaleChatDisplayPinnedReview | residency,hydration | selector | 3/11/1/1 | 3.78/0.53
chat_display_read_test.go:308 | TestScaleChatDisplayWarmReloadBodyBound | residency,hydration | reload,selector | 2/13/4/4 | 6.06/1.47
chat_domain_events_test.go:166 | TestChatSnapshotFlagFollowsIntegrationWritesWithoutPerMutationQueries | residency | selector | 1/7/-/- | 3.67/-
chat_event_policy_read_test.go:124 | TestScaleChatEventPolicyWarmReloadAndPin | residency,hydration | reload,selector | 2/6/1/1 | 8.8/0.87
chat_policy_test.go:19 | TestChatTeamPolicySnapshot | residency,hydration | selector | 1/10/1/1 | 4.86/0.62
chat_policy_test.go:138 | TestChatTeamPolicyAdmissionRecheck | residency,hydration | selector | 3/9/1/1 | 3.74/0.23
chat_policy_test.go:195 | TestChatTeamPolicyEncodedIDs | residency,hydration | selector | 3/4/4/4 | 4.18/0.59
chat_policy_test.go:256 | TestChatTeamPolicyParentLease | residency,hydration | selector | 2/7/3/3 | 2.98/0.45
chat_workflow_read_test.go:77 | TestWorkflowLegacyWarmReload | residency,hydration | reload,selector | 2/13/3/3 | 4.26/0.28
chat_workflow_read_test.go:213 | TestWorkflowIgnoredBodiesWarmReload | residency,hydration | reload,selector | 3/9/1/1 | 11.2/1.61
chat_workflow_read_test.go:332 | TestWorkflowPinnedGeneration | residency,hydration | selector | 3/6/2/2 | 3.68/0.73
coding_anchor_terminal_test.go:119 | TestCreateCodingSessionOnEndedDelegationAnchor | inspect fixture | reload | 1/14/-/- | 21.73/-
coding_migration_test.go:100 | TestCodingMigrationDifferential | residency,hydration | comparison,selector | 1/4/2/2 | 5.23/0.7
coding_migration_test.go:192 | TestCodingMigrationZeroCreatedAt | residency,hydration | selector | 1/13/4/4 | 3.28/0.53
coding_migration_test.go:232 | TestCodingMigrationFailures | residency,hydration | selector | 2/9/2/2 | 4.05/0.81
coding_migration_test.go:324 | TestCodingMigrationConcurrentMetadata | residency,hydration | selector | 2/2/4/4 | 7.38/0.95
coding_migration_test.go:415 | TestCodingMigrationMeasurement | residency,hydration | selector | 3/3/3/3 | 10.27/1.01
cold_decode_cache_test.go:113 | TestColdDecodeCacheDifferential | residency,hydration,journal | comparison,fixture | 1/9/-/- | 32.78/-
cold_decode_cache_test.go:236 | TestColdDecodeCacheStaleGeneration | residency,hydration,journal | fixture | 1/4/-/- | 11.21/-
cold_decode_cache_test.go:280 | TestColdDecodeCacheConcurrentReaders | residency,hydration,journal | fixture | 2/8/-/- | 9.99/-
cold_decode_cache_test.go:323 | TestColdProjectionSharedImage | residency,hydration,journal | fixture | 1/6/-/- | 14.57/-
cold_decode_cache_test.go:432 | TestColdDecodeCacheBudgetAndIdle | residency,hydration,journal | fixture | 2/2/-/- | 11.34/-
cold_dispatch_test.go:19 | TestColdDispatchOffAndRegistration | residency,hydration,journal | fixture | 2/9/3/3 | 4.23/0.59
cold_dispatch_test.go:55 | TestColdDispatchNestedAndPublication | residency,hydration,journal | fixture | 2/5/3/3 | 5.54/1.17
cold_dispatch_test.go:148 | TestColdDispatchCancellationAndLifetime | residency,hydration,journal | fixture | 3/8/3/3 | 5.39/1.08
cold_facade_revision_test.go:19 | TestColdFacadeCopyRevisionSkipsCurrentReload | residency,hydration,journal | fixture | 2/3/-/- | 9.56/-
cold_generic_test.go:100 | TestColdGenericIndependentOfHotQuota | residency | fixture | 1/1/2/2 | 0.18/0.1
cold_generic_test.go:178 | TestColdGenericCancellationReleasesOwnership | residency | fixture | 1/4/3/3 | 0.11/0.07
cold_incremental_test.go:458 | TestColdIncrementalPublicationDifferential | residency,hydration,journal | comparison,fixture | 3/7/-/- | 198.33/-
cold_incremental_test.go:563 | TestColdIncrementalPublicationFallbacks | residency,hydration,journal,point | selector | 2/5/-/- | 21.48/-
cold_incremental_test.go:708 | TestColdIncrementalPublicationLabelCounts | residency,hydration,journal | fixture | 3/1/-/- | 12.94/-
cold_incremental_test.go:764 | TestColdIncrementalPublicationRebuildUsersPatchProjects | residency,hydration,journal | fixture | 3/2/-/- | 8.82/-
cold_incremental_test.go:796 | TestColdIncrementalPublicationAfterHotWriters | residency,hydration,journal | fixture | 3/12/-/- | 16.11/-
cold_incremental_test.go:837 | TestColdIncrementalStaleFacadeRefreshesOutsideTheLock | residency,hydration,journal | fixture | 1/3/-/- | 6.66/-
cold_incremental_test.go:885 | TestColdIncrementalWorkflowStateDeletionPublishes | residency,hydration,journal | fixture | 1/3/-/- | 7.45/-
cold_incremental_test.go:923 | TestColdIncrementalReloadDerivesFromKnown | residency,hydration,journal,point | selector | 3/10/-/- | 13.4/-
cold_incremental_test.go:989 | TestColdIncrementalReloadPreservesConcurrentLocalWrite | residency,hydration,journal | fixture | 2/9/-/- | 6.6/-
cold_incremental_test.go:1041 | TestOptimisticResidentReloadPreservesConcurrentLocalWrite | residency,hydration,journal | fixture | 3/7/-/- | 8.27/-
cold_incremental_test.go:1093 | TestOptimisticResidentReloadRetriesJournalHeadRace | residency,hydration,journal | fixture | 1/12/-/- | 10.45/-
cold_incremental_test.go:1141 | TestColdIncrementalReloadChecksJournalHead | residency,hydration,journal | fixture | 3/4/-/- | 12.61/-
cold_incremental_test.go:1194 | TestColdIncrementalStartupKeepsKnownPublication | residency,hydration,journal | fixture | 1/12/-/- | 6.93/-
cold_incremental_test.go:1227 | TestColdFullWriteKeepsCurrentFacadeDecode | residency,hydration,journal | fixture | 2/11/-/- | 7.91/-
cold_incremental_test.go:1274 | TestColdMetadataMutationPublishesIncrementally | residency,hydration,journal | fixture | 1/2/-/- | 7.74/-
cold_loop_contract_test.go:56 | TestScaleColdLoopContractDecodesOnlyUsedFields | residency,hydration,journal | fixture | 3/9/2/2 | 3.81/-
cold_loop_contract_test.go:79 | TestScaleColdLoopContractDispatchDifferential | residency,hydration,journal | comparison,fixture | 3/10/4/4 | 7.95/1.04
cold_loop_contract_test.go:207 | TestScaleColdLoopContractRollbackAndNoopAudit | residency,hydration,journal,full | fixture | 3/3/2/2 | 4.01/0.98
cold_loop_contract_test.go:332 | TestScaleColdLoopContractLatestParentAndDefaultBinding | residency,hydration,journal | fixture | 1/9/4/4 | 3.84/1.19
cold_metrics_test.go:117 | TestColdMetricsCatalogReport | journal | fixture | 1/5/-/- | 0.05/-
cold_next_issue_test.go:11 | TestColdPreferencesPreserveNextIssueNumber | residency,hydration,journal | fixture | 2/11/3/3 | 11.18/2.11
cold_preferences_test.go:148 | TestScaleColdPreferencesDispatchDifferential | residency,hydration,journal | comparison,fixture | 3/3/2/2 | 16.82/4.08
cold_preferences_test.go:256 | TestScaleColdPreferencesFailuresAndNoop | residency,hydration,journal | fixture | 2/2/3/3 | 14.83/3.68
cold_preferences_test.go:344 | TestScaleColdPreferencesLatestParentAndDefaultBinding | residency,hydration,journal | fixture | 2/1/2/2 | 16.56/4.44
cold_preferences_test.go:405 | TestScaleColdPreferencesUserSettingsConflictRetry | residency,hydration,journal | fixture | 2/3/3/3 | 3.43/0.87
cold_read_native_reads_test.go:16 | TestClassicGitHubPredicate | residency,hydration,journal | selector | 3/2/4/4 | 17.45/3.26
cold_read_native_reads_test.go:83 | TestExportNativePage | residency,hydration,journal | selector | 2/7/4/4 | 4.61/0.59
cold_read_owner_test.go:33 | TestColdReadOwnerRefreshesAtFreshAccessor | residency,hydration,journal | fixture | 2/6/1/1 | 4.67/1.09
cold_read_owner_test.go:105 | TestColdReadOwnerBorrowsUntilOuterOutput | residency,hydration,journal | fixture | 2/6/4/4 | 6.06/1.21
cold_read_owner_test.go:154 | TestColdReadOwnerWaitCancellationAndConcurrentClose | residency,hydration,journal | fixture | 3/4/2/2 | 5.72/1.06
cold_read_owner_test.go:187 | TestColdReadOwnerCaptureFailureReleasesSlot | residency,hydration,journal | fixture | 1/4/1/1 | 5.9/1.05
cold_read_test.go:66 | TestScaleColdReadInstalledSourceAndReload | residency,hydration,journal | fixture | 2/14/2/2 | 5.52/1.14
cold_read_test.go:173 | TestScaleColdReadGateEncodingLifetimeAndCancellation | residency,hydration,journal | fixture | 1/8/3/3 | 6.76/1.49
cold_read_test.go:265 | TestScaleColdReadErrorPanicAndMissingSource | residency,hydration,journal | fixture | 2/3/4/4 | 5.84/1.09
cold_read_test.go:337 | TestScaleColdReadRefreshLatestInstalledGeneration | residency,hydration,journal | fixture | 1/10/4/4 | 5.17/1.1
cold_read_test.go:426 | TestScaleColdReadRefreshBoundariesAndInheritedSnapshot | residency,hydration,journal | fixture | 1/6/4/4 | 6.03/1.42
cold_team_test.go:54 | TestScaleColdTeamDispatchDifferential | residency,hydration,journal | comparison,fixture | 1/14/4/4 | 44.59/8.57
cold_team_test.go:178 | TestScaleColdTeamMergedAndSkippedPostimage | residency,hydration,journal | fixture | 2/8/1/1 | 6.97/2.07
cold_team_test.go:249 | TestScaleColdTeamFailurePublication | residency,hydration,journal | fixture | 3/11/2/2 | 4.57/0.85
cold_team_test.go:317 | TestScaleColdTeamLatestParentAndDefaultBinding | residency,hydration,journal | fixture | 1/10/3/3 | 3.81/1.17
cold_write_cancel_test.go:11 | TestColdLegacyWriteCancelledRefreshKeepsContextError | residency,hydration,journal | fixture | 1/10/-/- | 3.74/-
cold_write_cancel_test.go:41 | TestColdLegacyWriteKeepsFacadeRefreshFailure | residency,hydration,journal | fixture | 3/6/-/- | 4.57/-
cold_write_panic_test.go:18 | TestPanickingColdWriteReleasesItsLocks | residency,hydration,journal | fixture | 1/12/3/3 | 7.1/-
cold_write_test.go:53 | TestScaleColdFullWriteNativePublication | residency,hydration,journal | fixture | 2/14/1/1 | 3.62/0.4
cold_write_test.go:144 | TestScaleColdFullWriteRollbackAndRejectedDispatch | residency,hydration,journal | fixture | 1/2/1/1 | 3.43/0.39
cold_write_test.go:232 | TestScaleColdFullWriteRefreshAndStamps | residency,hydration,journal | fixture | 2/11/4/4 | 3.6/1.01
cold_write_test.go:301 | TestScaleColdFullWriteOffAndMutex | residency,hydration,journal | fixture | 1/3/3/3 | 3.7/0.36
cold_write_test.go:324 | TestScaleColdFullWriteConflictRefresh | residency,hydration,journal | fixture | 3/4/2/2 | 3.52/0.78
cold_write_test.go:361 | TestScaleColdFullWriteDefaultCoordinatorBinding | residency,hydration,journal | fixture | 3/9/3/3 | 3.94/0.52
cold_write_test.go:400 | TestScaleColdLegacyWriteRetriesBusyWorkspaceLock | residency,hydration,journal | fixture | 2/8/1/1 | 4.45/-
collaboration_transient_test.go:72 | TestCollaborationBorrowedSnapshotDropsTransientTeams | residency,hydration,journal | selector | 3/9/1/1 | 4.42/0.9
collection_properties_test.go:13 | TestCollectionStampAndProperties | residency,hydration | selector | 3/4/3/3 | 3.58/0.26
collection_read_test.go:52 | (see source) | residency,hydration | comparison,selector | 1/5/4/4 | 4.18/0.45
collection_read_test.go:183 | TestCollectionSplitSnapshotAndMapOccurrences | residency,hydration | selector | 3/3/1/1 | 3.82/0.45
collection_read_test.go:301 | TestCollectionSpoolFailureMissingAndCancellation | residency,hydration | selector | 2/5/1/1 | 3.21/0.48
collection_read_test.go:345 | TestCollectionRejectsOversizedCanonicalIndexKey | residency | selector | 2/10/4/4 | 3.03/0.65
collection_read_test.go:392 | TestCollectionRejectsEarlierWrongRootShape | residency | selector | 1/1/3/3 | 3.31/0.43
collection_read_test.go:474 | TestCollectionAdaptiveAdmission | residency,hydration | selector | 3/11/1/1 | 3.71/0.24
collection_snapshot_test.go:55 | TestSnapshotPoolOneReplayAndOwnership | residency,hydration,journal | fixture | 1/3/4/4 | 3.74/0.94
collection_snapshot_test.go:208 | TestSnapshotRootOnly | residency,hydration,journal | fixture | 3/14/2/2 | 4.52/0.42
collection_snapshot_test.go:244 | TestSnapshotPhysicalNULWorkspace | residency,hydration,journal | fixture | 1/5/4/4 | 3.65/0.78
collection_snapshot_test.go:309 | TestSnapshotMissingCancellationAndAdmission | residency,hydration,journal | fixture | 3/7/1/1 | 3.59/0.86
collection_snapshot_test.go:382 | TestSnapshotInvalidSourceKeepsCallerOwnership | residency,hydration,journal | fixture | 2/6/1/1 | 3.75/0.81
collection_snapshot_test.go:417 | TestSnapshotRepeatableRead | residency,hydration,journal | fixture | 2/12/4/4 | 3.78/0.91
color_test.go:13 | TestScaleWorkspaceColorDifferential | residency,hydration,journal | comparison,modes,selector | 1/13/2/2 | 5.09/1.19
comment_action_issue_headers_test.go:93 | TestCommentActionIssueHeaderMatrix | residency,hydration | reload,selector | 2/14/3/3 | 25.76/2.73
comment_action_issue_headers_test.go:162 | TestCommentActionIssueHeaderCodecAndBounds | residency,hydration | reload,selector | 3/7/2/2 | 19.86/1.89
comment_action_issue_headers_test.go:235 | TestCommentActionIssueHeaderOwnership | residency,hydration | selector | 3/4/3/3 | 5.28/0.84
comment_action_read_test.go:92 | TestCommentActionsWarmReload | residency,hydration,journal,full | comparison,selector | 2/9/2/2 | 4.67/0.4
commit_plan_test.go:8 | TestScaleCommitPlan | journal | selector | 3/12/1/1 | 18.56/0.77 | mysql-capture
commit_revision_test.go:11 | TestScaleFinalFlushPreservesCopyRevision | journal | selector | 1/13/2/2 | 7.97/0.7 | mysql-capture
commit_revision_test.go:44 | TestScaleFinalFlushFailureRollsBackRevisions | journal | selector | 2/1/2/2 | 3.12/0.34 | mysql-capture
commit_stamp_test.go:15 | TestMetadataCommitStampPublication | residency,hydration,journal | selector | 2/10/2/2 | 3.41/1.05
commit_stamp_test.go:94 | TestMetadataCommitStampGuard | residency,hydration,journal | selector | 1/12/1/1 | 3.72/0.88
commit_stamp_test.go:154 | TestMetadataCommitStampFailures | residency,hydration,journal | selector | 2/10/2/2 | 3.35/0.38
conflict_signal_test.go:70 | TestScaleConflictSignalNormalisationOnlyIsNotBehind | residency,hydration,journal | fixture | 2/13/3/3 | 3.09/-
conflict_signal_test.go:95 | TestScaleConflictSignalPeerWriteIsBehind | residency,hydration,journal | fixture | 2/1/1/1 | 4.16/-
content_records_order_test.go:11 | TestContentRecordGroupedOrderDifferential | residency,hydration | comparison,selector | 1/9/-/- | 3.41/-
content_row_ownership_test.go:18 | TestContentRowOwnership | residency,hydration,journal | selector | 2/11/4/4 | 7.47/1.18
content_universe_test.go:11 | TestAggregateHydratedIssueUniverse | residency,hydration,journal | modes,selector | 2/5/3/3 | 3.24/0.89
contract_test.go:15 | TestScaleDeferredAuditSharedPrerequisite | residency,hydration | selector | 2/3/2/2 | 3.2/0.49
contract_test.go:54 | TestScaleActorDirectorySharedPrerequisite | residency,hydration | selector | 2/5/1/1 | 3.68/0.5
conversation_test.go:14 | TestScaleConversationTargetsAndRecovery | residency | selector | 2/2/1/1 | 4/0.35
conversation_test.go:67 | TestScaleConversationScopePreservesUnloadedContexts | hydration | selector | 3/9/1/1 | 6.44/0.6
core_manifest_guard_test.go:13 | TestCoreManifestGuardCanonicalRows | residency,hydration,journal | fixture | 3/10/4/4 | 16.99/1.55
core_manifest_guard_test.go:73 | TestCoreManifestGuardInlineParity | residency,hydration,journal | comparison,fixture | 3/11/3/3 | 2.16/0.66
core_test.go:15 | TestScaleCoreMetadataDifferential | residency,hydration | comparison,selector | 2/11/4/4 | 5.11/0.32
core_test.go:114 | TestScaleCoreSeedOwnerDifferential | residency | comparison,selector | 1/9/2/2 | 3.71/0.46
coverage_normalize_test.go:21 | TestLogicalReloadLifecycle | residency,hydration,journal | selector | 3/1/3/3 | 4.25/0.92
coverage_normalize_test.go:73 | TestLogicalNormalizerErrorCleansUp | residency,hydration,journal | selector | 2/12/2/2 | 3.28/-
coverage_normalize_test.go:109 | TestLogicalWriterDefaultWorkspace | residency,hydration,journal | selector | 2/7/2/2 | 7.89/1.5
coverage_normalize_test.go:161 | TestLogicalNormalizationDifferential | inspect fixture | comparison | 2/8/2/2 | 0.22/0.06
created_workspace_test.go:16 | TestCreatedWorkspaceIsInstalled | residency,hydration,journal | selector | 2/13/1/1 | 11.21/-
credential_records_test.go:29 | TestCredentialTypedDifferential | inspect fixture | comparison | 2/12/4/4 | 0.66/0.03
credential_records_test.go:104 | TestCredentialInline | residency,hydration,journal | selector | 3/6/1/1 | 3.75/0.78
credential_records_test.go:186 | TestCredentialCanonicalVisitor | residency,hydration,journal | selector | 3/2/1/1 | 25.96/4.32
cycle_native_test.go:14 | TestCycleCloneNativeOwnership | narrow | selector | 2/2/1/1 | 0/0
database_features_test.go:8 | TestMetadataFeatureDefaultsByDatabaseDriver | residency,hydration,journal,catalog,sync,peer | selector | 3/14/-/- | 0/-
database_features_test.go:62 | TestImplicitBoundedMetadataRespectsDisabledDependencies | residency,hydration,journal,catalog,peer | selector | 3/7/-/- | 0/-
default_viewer_test.go:58 | TestDefaultViewerLiteralOracle | residency,hydration | selector | 2/10/3/3 | 2.71/0.5
default_viewer_test.go:103 | TestDefaultViewerWarmReloadAndRevocation | residency,hydration | selector | 3/11/2/2 | 4.71/1.25
default_viewer_test.go:154 | TestDefaultViewerShallowOwnership | residency | selector | 1/14/3/3 | 2.95/0.56
default_viewer_test.go:209 | TestDefaultViewerConcurrentReplacement | residency | selector | 2/10/3/3 | 3.46/0.24
delivery_ownership_test.go:285 | TestIntegrationProfileNearLimitSourceModes | residency,hydration,full | reload,selector | 2/8/1/1 | 109.51/44.45
desktop_ack_write_test.go:97 | TestDesktopAcknowledgementDifferential | residency,hydration,journal | comparison,modes,reload,selector | 2/13/1/1 | 169.26/39.34
desktop_ack_write_test.go:361 | TestDesktopAcknowledgementRequiresOptIn | residency,hydration | selector | 3/1/1/1 | 4.6/0.28
directory_test.go:24 | TestScaleDirectoryDifferential | journal | comparison,fixture | 2/2/2/2 | 65.24/6.74
directory_test.go:81 | TestScaleDirectoryUnreadyFallback | journal,sync | selector | 1/13/1/1 | 0.22/0.15
discussion_inputs_test.go:49 | TestDiscussionInputsLiteralReferences | residency,hydration,narrow | modes,reload,selector | 3/1/4/4 | 4.7/0.56
discussion_inputs_test.go:234 | TestDiscussionInputsDirectoryBound | narrow | selector | 1/5/1/1 | 3.02/0.54
discussion_inputs_test.go:281 | TestDiscussionInputsOwnership | narrow | selector | 1/10/1/1 | 0.02/0
discussion_metadata_write_test.go:124 | TestDiscussionMetadataAtomicPublication | residency,hydration,journal | fixture | 2/11/2/2 | 34.75/3.98
discussion_metadata_write_test.go:301 | TestDiscussionMetadataFailureLeavesCallerTransaction | residency,hydration,journal | fixture | 1/11/4/4 | 10.28/1.15
discussion_rows_test.go:18 | TestDiscussionRows | residency,hydration,journal | selector | 3/6/4/4 | 15.3/1.24
discussion_scope_test.go:15 | TestDiscussionOrdinalScopeDifferential | residency,hydration,journal,narrow,full | comparison,modes,reload,selector | 2/10/1/1 | 75.91/21.69
discussion_writer_test.go:159 | TestDiscussionWriterDifferential | residency,hydration,journal,full | comparison,modes,reload,selector | 1/9/1/1 | 38.59/3.65
discussion_writer_test.go:352 | TestDiscussionWriterRollbackAndOwnership | residency,hydration,journal | selector | 2/4/4/4 | 15.5/1.65
document_access_migration_test.go:244 | TestDocumentDefaultAccessMigrationDropsSharedMetadataCache | residency | selector | 2/2/-/- | 4.38/-
document_alias_header_test.go:25 | TestDocumentAliasHeaderDifferential | residency,hydration,journal | comparison,selector | 2/1/4/4 | 10.12/1.9
document_alias_header_test.go:144 | TestDocumentAliasHeaderAdmissionAndRelease | residency,hydration,journal | selector | 2/5/3/3 | 3.85/0.83
document_auxiliary_failure_test.go:14 | TestDocumentAuxiliaryFailureAfterCapture | residency,hydration,journal | selector | 1/11/3/3 | 3.69/0.46
document_auxiliary_read_test.go:90 | TestDocumentAuxiliaryLiteralAndOwnership | residency,hydration,journal | selector | 3/1/2/2 | 23.54/4.18
document_auxiliary_read_test.go:252 | TestDocumentAuxiliaryTypedTrashAdmission | residency,hydration,journal | selector | 3/13/2/2 | 16.26/0.54
document_auxiliary_read_test.go:380 | TestDocumentAuxiliaryCallerAndOutputOwner | residency,hydration,journal | selector | 2/6/4/4 | 3.57/0.73
document_body_packing_test.go:16 | TestScalePackedDocumentCompatibility | residency,hydration,journal,checkpoint | selector | 3/12/-/- | -/-
document_checkpoints_test.go:15 | TestScaleDocumentCheckpointTransactions | residency,hydration,journal,checkpoint | selector | 1/4/4/4 | -/-
document_detail_read_test.go:14 | TestDocumentDetailReadDuringAPIKeyUse | residency,hydration,journal,point | selector | 1/14/-/- | -/-
document_directory_read_test.go:26 | TestScaleDocumentDirectorySourcesOrdinalsAndSearch | residency,hydration,journal | comparison,selector | 2/8/3/3 | 5.56/0.98
document_directory_read_test.go:128 | TestScaleDocumentDirectoryBodyGrowthAndFailure | residency,hydration,journal | selector | 3/4/4/4 | 4.34/0.47
document_directory_read_test.go:192 | TestScaleDocumentDirectoryRevisionBodies | residency,hydration,journal | selector | 3/14/3/3 | 21.45/4.94
document_directory_read_test.go:278 | TestScaleDocumentDirectoryBorrowedSnapshotAndRevocation | residency,hydration,journal | selector | 3/5/1/1 | 3.45/0.47
document_point_write_test.go:177 | TestScaleDocumentPointWriteBudget | residency,hydration,journal,point | selector | 2/12/4/4 | 41.95/-
document_point_write_test.go:296 | TestDocumentPointWriteDifferential | residency,hydration,journal,point | comparison,selector | 3/13/3/3 | -/-
document_unpack_test.go:18 | TestScaleDocumentUnpackResumesAndPreservesHistory | residency,hydration,journal,checkpoint | selector | 2/7/-/- | -/-
document_update_profile_test.go:124 | TestDocumentCapturedConflictOwnership | residency,hydration,journal | selector | 1/11/4/4 | 3.12/0.95
editor_work_test.go:12 | TestEditorWorkLifetime | residency,hydration | selector | 3/11/2/2 | 3.1/0.55
editor_work_test.go:67 | TestEditorWorkBudget | residency,hydration | selector | 2/6/2/2 | 3.83/0.47
epoch_context_test.go:8 | TestScaleLiveEventContextRejectsTheSoleHeldConnection | residency,journal | selector | 1/9/4/4 | 3.67/0.9
epoch_context_test.go:31 | TestScaleLiveEventContextWithoutJournalKeepsLegacySnapshot | journal | selector | 2/8/1/1 | 2.33/0.24
event_policy_source_test.go:17 | TestEventPolicySourceDifferential | residency,hydration,journal | comparison,selector | 1/10/4/4 | 5.07/0.64
event_policy_source_test.go:405 | TestEventPolicySourceSupportsLargeOrganizationDirectory | residency,hydration,journal | selector | 2/9/-/- | -/-
facade_services_test.go:15 | TestFacadeSharesWakersAndAPIKeyUses | residency,hydration,journal | fixture | 1/7/3/3 | 5.9/-
fingerprint_test.go:18 | TestFingerprintDecision | residency | selector | 1/13/4/4 | 28.56/3.19
fingerprint_test.go:113 | TestFingerprintCancellationAndRelease | residency | selector | 2/6/3/3 | 4.82/0.31
fingerprint_test.go:157 | TestCallbackRecipientAdmission | residency | selector | 2/8/2/2 | 3.72/0.46
fingerprint_test.go:226 | TestCallbackRuleMultiplicityAdmission | residency | selector | 1/4/1/1 | 3.49/0.45
former_member_logical_test.go:15 | TestFormerMembersInstalledLogicalDifferential | residency,hydration,journal | comparison,reload,selector | 3/8/1/1 | 10.88/1.56
former_member_logical_test.go:123 | TestFormerMembersPinsBeforeMembershipQuery | residency | selector | 2/7/4/4 | 3.81/0.67
former_members_test.go:60 | TestFormerMembersDifferential | residency,hydration,journal | comparison,selector | 1/13/1/1 | 67.53/20.62
former_members_test.go:284 | TestFormerMembersRepeatedRoot | residency,hydration | selector | 2/13/1/1 | 4.72/0.57
former_members_test.go:336 | TestFormerMembersHandleLifetime | residency,hydration | selector | 1/8/4/4 | 3.47/0.24
fulltext_restore_test.go:21 | TestStartupRestoresLostFullTextEntries | residency,hydration,journal | selector | 3/1/3/3 | -/-
general_bootstrap_read_test.go:67 | TestGeneralBootstrapSnapshotChoice | residency,hydration,journal | fixture | 1/3/4/4 | 8.82/1.8
general_bootstrap_read_test.go:151 | TestGeneralBootstrapWalkersRetainSnapshot | residency,hydration,journal | fixture | 3/2/3/3 | 3.31/0.94
general_bootstrap_read_test.go:247 | TestGeneralBootstrapRejectsNestedCallerSnapshot | residency,hydration,journal | fixture | 1/1/3/3 | 3.5/0.88
general_bootstrap_read_test.go:292 | TestGeneralBootstrapCancellationQuotaRelease | residency,hydration,journal | fixture | 2/8/3/3 | 4.1/1.01
general_bootstrap_read_test.go:358 | TestGeneralBootstrapRetainedNativeMaps | residency,hydration,journal | fixture | 2/7/2/2 | 4.14/1.11
general_bootstrap_read_test.go:407 | TestGeneralBootstrapOutputTransfer | residency,hydration,journal | fixture | 1/9/3/3 | 3.76/0.7
generic_json_cost_test.go:125 | TestScaleGenericJSONCostSinglePass | residency | fixture | 3/7/4/4 | 8.91/-
generic_json_test.go:196 | TestGenericJSONStdlibTypesAndChildren | residency | fixture | 3/1/3/3 | 50.95/29.8
generic_json_test.go:237 | TestGenericJSONSupportedLargeDeepSuccess | residency | fixture | 2/13/1/1 | 3.12/11.81
generic_json_test.go:302 | TestGenericJSONEquality | residency | fixture | 1/4/3/3 | 175.67/54.1
generic_json_test.go:385 | TestGenericJSONCopyImportInstall | residency | fixture | 1/11/1/1 | 0.21/0.03
generic_json_test.go:481 | TestGenericJSONNestedLookupAndOverlay | residency | fixture | 1/5/4/4 | 275.04/174.2
generic_json_test.go:583 | TestGenericJSONCancellationAndDenial | residency | fixture | 2/10/4/4 | 0.16/0.02
generic_owned_test.go:16 | TestGenericJSONOwnedDifferential | inspect fixture | comparison | 2/11/3/3 | 0.02/0.01
gitlab_configs_test.go:28 | TestGitLabConfigsInstalledDifferential | residency,hydration,journal | comparison,selector | 3/13/4/4 | 4.45/1.48
hot_cache_commit_window_test.go:19 | TestHotCacheNeverServesDataOlderThanACommittedWrite | residency | selector | 1/11/-/- | 4.41/-
hot_cache_remaining_window_test.go:49 | TestHotCacheRevisionForWritesWithoutIssueChanges | residency | selector | 3/1/-/- | 4.1/-
hot_cache_remaining_window_test.go:122 | TestHotCacheMetadataRevisionForUsageAndMigration | residency | selector | 1/6/-/- | 4.2/-
hot_cache_test.go:13 | TestHotCacheIssueRecordHitAndInvalidation | residency | fixture | 2/8/-/- | 3.04/-
hot_cache_test.go:50 | TestHotCacheIssueQueryInvalidation | residency | fixture | 2/4/-/- | 2.83/-
hot_cache_test.go:84 | TestHotCacheProjectDirectoryUsesSnapshot | residency | selector | 3/8/-/- | 2.81/-
hot_cache_test.go:132 | TestHotCacheMetadataReloadUsesRedis | residency | fixture | 1/11/-/- | 2.75/-
hot_cache_test.go:159 | TestHotCacheIssueIdentifierInvalidation | residency | fixture | 3/11/-/- | 2.52/-
hot_cache_test.go:191 | TestHotCacheCreateIssueBumpsQueryGeneration | residency | fixture | 2/9/-/- | 2.48/-
hot_cache_test.go:236 | TestHotCacheMetadataHashReplaceDropsDeletedFields | residency | fixture | 1/1/-/- | 2.76/-
hot_cache_test.go:263 | TestHotCacheTeamCreatePreservesCollectionOrder | residency | fixture | 3/9/-/- | 3.06/-
hot_cache_test.go:287 | TestHotCacheQueryGenerationBumpsOnWrite | residency | fixture | 2/9/-/- | 2.91/-
hot_cache_test.go:311 | TestHotCacheIgnoresStaleIssueCopy | residency | fixture | 1/7/-/- | 3.21/-
hot_delivery_boundary_test.go:539 | TestScaleHotDeliveryLegacyRejectsAndColdFacade | residency,hydration | modes,selector | 2/6/2/2 | 5.34/0.58
hot_delivery_context_test.go:18 | TestScaleHotDeliveryContextSourceAndCountBound | residency,hydration | selector | 2/7/2/2 | 53.32/3.2
hot_delivery_context_test.go:174 | TestScaleHotDeliveryMutationAdmissionAndRollback | residency,hydration | selector | 3/14/1/1 | 6.47/0.27
hot_document_read_test.go:17 | TestScaleHotDocumentReadOwnershipAndFallback | residency,hydration,journal | selector | 1/13/1/1 | 18.02/3.03
hot_document_read_test.go:127 | TestScaleHotDocumentReadUnrelatedCount | residency,hydration,journal | selector | 2/3/1/1 | 53.42/14.5
hot_document_read_test.go:165 | TestScaleHotDocumentReadCallerSnapshotPoolOne | residency,hydration,journal | selector | 1/9/3/3 | 5.65/0.54
hot_document_read_test.go:231 | TestScaleHotDocumentReadInstalledApplication | residency,hydration,journal | selector | 1/1/2/2 | 3.25/0.88
hot_document_read_test.go:314 | TestScaleHotDocumentReadLiveProjectionAdmission | residency,hydration,journal | selector | 2/11/1/1 | 25.83/5.59
hot_document_read_test.go:423 | TestScaleHotDocumentReadQueuedRevocation | residency,hydration,journal | selector | 3/8/1/1 | 8.07/1.67
hot_document_read_test.go:480 | TestScaleDocumentReadSkipProjects | residency,hydration,journal | selector | 3/14/4/4 | 8.96/-
hot_document_write_test.go:140 | TestScaleHotDocumentWriteDifferential | residency,hydration,journal | comparison,selector | 3/10/3/3 | 107.6/-
hot_document_write_test.go:266 | TestScaleHotDocumentWriteBoundedReads | residency,hydration,journal | selector | 3/9/4/4 | 51.64/-
hot_issue_inputs_test.go:200 | TestScaleHotIssueInputsUpdateDifferential | residency,hydration,narrow | comparison,selector | 1/10/2/2 | 4.62/0.55
hot_loop_schedule_test.go:168 | TestScaleHotLoopScheduleWarmReloadBodyBound | residency,hydration | reload,selector | 2/6/1/1 | 5.61/0.89
hot_member_directory_test.go:134 | TestScaleHotMemberDirectoryMembershipOverlay | residency,hydration | selector | 1/12/4/4 | 22.87/6.69
hot_notifications_test.go:16 | TestScaleHotNotificationsPagingAndAuthority | residency,hydration,journal | selector | 1/10/4/4 | 15.98/2.51
hot_notifications_test.go:153 | TestScaleHotNotificationsSourceChoiceAndBudgets | residency,hydration,journal | selector | 1/13/1/1 | 40.83/5.51
hot_notifications_test.go:243 | TestScaleHotNotificationsUnrelatedCountBound | residency,hydration,journal | selector | 3/2/1/1 | 21.6/6.52
hot_pulse_group_test.go:231 | TestScaleHotPulseGroupWarmReload | residency,hydration | reload,selector | 1/5/1/1 | 14.8/1.15
hot_pulse_group_test.go:374 | TestScaleHotPulseGroupWireTimestamps | residency,hydration | reload,selector | 1/8/2/2 | 3.16/0.28
hot_team_maintenance_test.go:98 | TestScaleHotTeamMaintenanceWarmReloadAndBodyBound | residency,hydration | reload,selector | 3/4/1/1 | 4.56/0.32
hot_team_member_request_test.go:119 | TestScaleHotTeamMemberRequestSourceAndAuthority | residency,hydration,journal | selector | 1/1/3/3 | 7.98/1.92
hot_webhook_delivery_read_test.go:109 | TestScaleHotWebhookDeliveryWarmReloadBodyBound | residency,hydration | reload,selector | 3/2/2/2 | 4.8/0.68
hot_webhook_test.go:14 | TestScaleHotWebhookInstalledDifferential | residency,hydration | comparison,selector | 1/8/1/1 | 7.01/1.03
hot_webhook_test.go:281 | TestScaleHotWebhookPointWriterWarmPreviousValues | residency,hydration,journal,narrow | selector | 2/14/2/2 | 4.95/0.77
hot_webhook_test.go:362 | TestScaleHotWebhookMissingApplicationFallback | residency | selector | 1/7/3/3 | 3.44/0.23
hydration_test.go:19 | TestScaleUnloadedMutationKeepsStoredValues | residency,hydration | selector | 3/6/2/2 | 3.7/0.59
hydration_test.go:106 | TestScaleRecordScopeNilEmptyAndIsolation | hydration | selector | 3/6/1/1 | 0/0
hydration_test.go:129 | TestScaleHydratesOnlyDeclaredRecords | hydration | selector | 2/3/4/4 | 21.12/2.44
hydration_test.go:172 | TestScaleFlagOffRestoresFullCallback | hydration | rollout,selector | 3/1/3/3 | 4.45/0.31
hydration_test.go:256 | TestScaleScopePreservesRecordOrder | hydration | selector | 2/8/4/4 | 0/0
hydration_test.go:272 | TestScaleOldAndScopedWritersKeepBothChanges | hydration | selector | 3/1/1/1 | 5.09/1.51
hydration_test.go:309 | TestScaleCanonicalLargeRecordStream | hydration | selector | 3/7/2/2 | 14.27/1.75
hydration_test.go:341 | TestScaleRecordMutationPreservesUnloadedRevisionBodies | hydration | selector | 1/11/3/3 | 4.37/0.74
hydration_test.go:381 | TestScaleHydrationDefaultAndOptOut | hydration | selector | 2/1/2/2 | 0/-
hydration_test.go:394 | TestScaleScopeFailureIsAtomic | hydration | selector | 1/4/3/3 | 7.64/0.55
hydration_test.go:418 | TestScalePointCallbacksRejectUnavailableRequirements | hydration | selector | 3/3/2/2 | 0/0
hydration_test.go:434 | TestScaleDecodedContainersAreBudgeted | hydration | selector | 2/2/2/2 | 5.66/0.65
import_inputs_test.go:38 | TestScopedImportInputMembership | residency,hydration,journal | modes,selector | 2/12/3/3 | 28.12/2.91
initiative_project_links_test.go:14 | TestInitiativeProjectLinksBatch | residency,hydration,journal | fixture | 2/13/-/- | 10.57/-
inline_append_test.go:16 | TestAppendToInlineCollection | residency,hydration,journal | modes,selector | 1/9/4/4 | 22.49/-
inline_fields_test.go:122 | TestInlineFieldsLiteralDifferential | residency,hydration,journal | comparison,fixture | 3/1/1/1 | 133.68/269.1
inline_fields_test.go:224 | TestInlineEligibilityAndTransitions | residency,hydration,journal | fixture | 1/7/3/3 | 43.1/7.06
inline_fields_test.go:277 | TestInlineUpdateEligibilityAndTransitions | residency,hydration,journal | fixture | 3/10/3/3 | 56.63/11.96
inline_fields_test.go:368 | TestInlineUpdateCancellationAndRelease | residency,hydration,journal | fixture | 3/1/4/4 | 10.74/1.6
inline_fields_test.go:411 | TestInlineCancellationAndRelease | residency,hydration,journal | fixture | 1/3/3/3 | 17.9/2.63
inline_refresh_test.go:17 | TestInlineMembersRefreshDifferential | residency,hydration,journal | comparison,modes,selector | 2/7/3/3 | 13.12/1.59
inline_refresh_test.go:151 | TestInlineMembersBudgetAndCancellation | residency,hydration,journal | selector | 1/12/4/4 | 3.71/0.36
inline_resident_test.go:63 | TestInlineResidentDifferential | residency,hydration,journal | comparison,fixture | 3/5/1/1 | 4.62/0.52
inline_resident_test.go:128 | TestInlineResidentCancellation | residency,hydration,journal | fixture | 2/5/3/3 | 4.26/0.81
inline_resident_test.go:154 | TestInlineResidentSkippedValidation | residency,hydration,journal | fixture | 3/10/2/2 | 4.14/0.42
inline_resident_test.go:184 | TestInlineResidentSelectedCoreBound | residency,hydration,journal | fixture | 3/7/2/2 | 3.24/0.79
inline_root_pages_test.go:30 | TestInlineRootScopedPages | residency,hydration,journal | fixture | 1/3/2/2 | 3.65/0.82
inline_root_pages_test.go:119 | TestSnapshotReaderPageBoundaries | residency,hydration,journal | fixture | 2/4/4/4 | 3.76/0.38
inline_root_spool_test.go:59 | TestInlineRootCopiesOnceAndBorrows | residency,hydration,journal | fixture | 2/2/3/3 | 8.53/2.27
inline_root_spool_test.go:129 | TestInlineRootMatchesExistingScanner | residency,hydration,journal | fixture | 3/3/2/2 | 25.61/4.57
inline_root_spool_test.go:188 | TestInlineRootCancellationAndFailures | residency,hydration,journal | fixture | 2/1/4/4 | 3.7/0.39
inline_root_spool_test.go:258 | TestInlineRootCaptureBindingAndLifetime | residency,hydration,journal | fixture | 1/10/4/4 | 3.05/0.75
inline_root_writer_test.go:12 | TestInlineRootWriterTwoCapturesDifferential | residency,hydration,journal | comparison,fixture | 2/4/2/2 | 3.86/0.49
inline_unicode_test.go:13 | TestScaleInlinePostimageUnicodeBytes | residency,hydration | modes,selector | 1/1/2/2 | 8.71/1.03
inline_write_test.go:45 | TestLargeInlineWriteDifferential | residency,hydration,journal | comparison,reload,fixture | 1/8/3/3 | 13.62/0.87
inline_write_test.go:135 | TestLargeInlineWriteCancellation | residency,hydration,journal | fixture | 2/1/3/3 | 3.79/0.44
inline_write_test.go:200 | TestScopedInlineDifferential | residency,hydration,journal | comparison,modes,reload,fixture | 3/12/1/1 | 10.58/1.08
inline_write_test.go:331 | TestScopedInlineCancellation | residency,hydration,journal | fixture | 3/5/2/2 | 4.62/0.95
inline_write_test.go:363 | TestScopedInlineReadOnlyOccurrence | residency,hydration,journal | fixture | 2/7/4/4 | 4.55/0.41
inline_write_test.go:391 | TestInlineRootSQLBound | residency,hydration,journal | fixture | 3/10/1/1 | 4.05/0.4
inline_writer_test.go:62 | TestPulseInlineSettings | residency,hydration,journal | selector | 1/12/2/2 | 57.76/9.41
inline_writer_test.go:180 | TestPulseInlineCancellationAndBudget | residency,hydration,journal | selector | 3/5/3/3 | 23.47/3.61
inline_writer_test.go:238 | TestDiscussionInlinePostimage | residency,hydration,journal | comparison,selector | 2/3/1/1 | 92.41/17.99
installed_accessors_test.go:23 | TestInstalledAccessorsDifferential | residency,hydration,journal | comparison,selector | 2/11/3/3 | 3.2/-
installed_accessors_test.go:131 | TestLegacyAuditLogMigrationDifferential | residency,hydration,journal | comparison,modes,selector | 2/4/3/3 | 4.99/-
installed_policy_memo_test.go:103 | TestInstalledPolicyMemoPermissionMatrix | residency,hydration,journal | selector | 1/12/1/1 | 7.81/1.09
installed_policy_memo_test.go:307 | TestInstalledPolicyMemoSourcesAndSnapshots | residency,hydration,journal | selector | 2/13/4/4 | 4.21/0.83
installed_resource_point_read_test.go:172 | TestScaleInstalledResourcePointReadWarmReloadBodyBound | residency,hydration | selector | 1/13/1/1 | 25.78/1.92
installed_resource_point_read_test.go:242 | TestScaleInstalledResourcePointReadProjectedComposition | residency,hydration,journal | selector | 2/4/1/1 | 5.09/1.17
installed_resource_point_read_test.go:383 | TestScaleInstalledResourcePointReadSQLIdentityDifferential | residency,hydration,journal | comparison,selector | 3/1/3/3 | 3.62/0.7
installed_teams_wire_test.go:76 | TestInstalledTeamsWireDifferential | inspect fixture | comparison | 2/9/4/4 | 0.2/0.06
installed_teams_wire_test.go:278 | TestInstalledTeamsWireWarmReload | residency,hydration | selector | 1/14/3/3 | 3.79/0.68
installed_viewer_test.go:75 | TestInstalledViewerSourceLifecycle | residency,hydration | selector | 2/13/1/1 | 2.99/0.24
installed_viewer_wire_test.go:92 | TestInstalledViewerWireTimeDifferential | inspect fixture | comparison | 2/5/2/2 | 0.09/0.01
installed_viewer_wire_test.go:233 | TestInstalledViewerWirePersistent | residency,hydration | selector | 1/7/2/2 | 3.97/0.42
installed_workspace_test.go:241 | TestInstalledWorkspaceProducer | residency,hydration,journal | selector | 1/8/3/3 | 4.16/0.49
integration_catalog_pages_test.go:16 | TestIntegrationCatalogPages | residency,journal,catalog | selector | 2/12/3/3 | 8.93/1.74
integration_delivery_test.go:62 | TestDeliveryProfileOrdinalPostimages | residency,hydration | reload,selector | 3/14/2/2 | 4.23/0.29
integration_delivery_test.go:130 | TestDeliveryProfileRejectsUndeclaredEdits | residency,hydration | selector | 2/7/4/4 | 3.47/0.71
integration_delivery_test.go:183 | TestDeliveryProfileLargeRawPayload | residency,hydration | selector | 3/2/1/1 | 4.17/0.55
integration_delivery_test.go:222 | TestActualDeliveryWriterDifferential | residency,hydration,journal | comparison,modes,reload,selector | 2/4/4/4 | 20.49/2.41
integration_delivery_test.go:326 | TestDeliveryEntrySourceAndPrecedence | residency,hydration | selector | 1/10/2/2 | 6.45/0.66
integration_delivery_test.go:382 | TestDeliveryClaimUsesCurrentConnection | residency,hydration | selector | 1/1/2/2 | 4.38/0.44
integration_root_copy_test.go:262 | TestIntegrationCanonicalReceiptConstructor | residency | selector | 1/14/2/2 | 3.08/0.24
integration_root_reuse_test.go:95 | TestIntegrationRootFieldMapMatchesOriginal | residency,hydration,journal | fixture | 2/12/1/1 | 8.11/1.98
integration_root_reuse_test.go:163 | TestIntegrationRootFieldMapGuards | residency,hydration,journal | fixture | 3/3/1/1 | 3.68/0.43
integration_root_reuse_test.go:214 | TestIntegrationRootBorrowAndRootShapesReuse | residency,hydration,journal | fixture | 1/13/3/3 | 3.61/0.42
integration_root_reuse_test.go:261 | TestIntegrationRootCaptureRefusals | residency,hydration,journal | fixture | 1/7/2/2 | 3.11/1.89
integration_shapes_test.go:16 | TestIntegrationPeerShapeTransitions | residency,hydration,journal | selector | 3/1/1/1 | 41.94/8.97
integration_spool_transfer_test.go:17 | TestIntegrationSpoolTransfer | residency,journal | selector | 3/1/2/2 | 3.2/0.62
integration_sql_chunks_test.go:26 | TestIntegrationSQLChunks | residency,journal | selector | 1/4/3/3 | 2.81/0.65
integration_stage_pages_test.go:20 | TestIntegrationStagePages | residency,journal,catalog | selector | 2/3/1/1 | 5.61/0.75
integration_stream_test.go:956 | TestIntegrationRowStreamDifferential | residency,hydration,journal | comparison,selector | 1/2/3/3 | 185.71/32.02
integration_test.go:15 | TestScaleResidentPointWriterMatchesLegacyRowsAndHooks | residency,hydration,journal,narrow | comparison,selector | 3/1/2/2 | 7.53/0.57
integration_test.go:112 | TestScaleConversationReadsAndBackgroundWritesShareAdmission | residency,hydration,journal,narrow | selector | 3/12/3/3 | 4.03/0.41
issue_activity_test.go:107 | TestIssueActivityRulesPersistAcrossStores | hydration,journal,narrow,record | selector | 2/2/-/- | 47.51/-
issue_attachment_write_test.go:191 | TestIssueAttachmentWriterDifferential | residency,hydration,journal,narrow | comparison,modes,reload,fixture | 1/14/1/1 | 326.17/84.04
issue_attachment_write_test.go:452 | TestIssueAttachmentQuotaAndProfile | residency,hydration,journal,narrow | fixture | 3/13/3/3 | 102.21/19.28
issue_attribute_checkpoint_test.go:16 | TestAttributeMigrationLongUTF8Checkpoint | residency,hydration,journal | fixture | 3/7/1/1 | 41.25/5.28
issue_attribute_migration_test.go:90 | TestAttributeMigrationDifferential | residency,hydration,journal | comparison,fixture | 1/7/4/4 | 103.4/6.15
issue_attribute_migration_test.go:167 | TestAttributeMigrationRollback | residency,hydration,journal | fixture | 3/9/2/2 | 44.99/5.77
issue_attribute_migration_test.go:221 | TestAttributeMigrationTypedRows | residency,hydration,journal | fixture | 2/5/3/3 | 65.02/3.89
issue_attribute_migration_test.go:319 | TestAttributeMigrationAdmission | residency,hydration,journal | fixture | 3/2/4/4 | 35.64/4.65
issue_attribute_migration_test.go:435 | TestAttributeMigrationMeasurement | residency,hydration,journal | fixture | 3/8/3/3 | 67.63/5.67
issue_attribute_migration_test.go:534 | TestAttributeMigrationBaseline | residency,hydration,journal | fixture | 1/10/1/1 | 34.94/4.41
issue_authorization_policy_test.go:35 | TestIssueAuthorizationCommentPolicy | residency,hydration | reload,selector | 3/10/1/1 | 5.95/1.03
issue_authorization_policy_test.go:127 | TestCurrentCommentActionSettings | residency,hydration | selector | 1/12/4/4 | 5.88/0.43
issue_authorization_read_test.go:298 | TestScaleIssueAuthorizationLegacyHeaders | residency,hydration | reload,selector | 1/10/1/1 | 6.42/1.31
issue_authorization_read_test.go:379 | TestScaleIssueAuthorizationLargeIgnoredAndCodec | residency,hydration | selector | 3/5/3/3 | 12.44/1.12
issue_authorization_read_test.go:430 | TestScaleIssueAuthorizationDecodedPaging | residency,hydration | reload,selector | 3/8/1/1 | 11.89/1.57
issue_authorization_read_test.go:472 | TestScaleIssueAuthorizationOwnershipAndFailures | residency,hydration | selector | 3/8/3/3 | 6.46/0.44
issue_authorization_read_test.go:549 | TestScaleIssueAuthorizationTransferLifetime | residency,hydration | selector | 3/12/4/4 | 4.73/0.75
issue_batch_admission_test.go:74 | TestIssueBatchEncodingFlush | residency | modes,selector | 3/11/3/3 | 3.85/0.47
issue_candidate_rows_test.go:17 | TestCandidateRowsDifferential | residency,hydration,journal | comparison,modes,selector | 3/13/1/1 | 14.05/2.41
issue_canonical_test.go:75 | TestIssueCanonicalDifferential | inspect fixture | comparison | 3/2/1/1 | 0.43/0.28
issue_child_content_rows_test.go:18 | TestIssueChildContentRows | residency,hydration,journal | selector | 2/5/1/1 | 29.51/3.18
issue_editor_lookups_test.go:88 | TestScaleIssueEditorFormerSQL | residency,hydration | reload,selector | 2/10/2/2 | 11.84/1.53
issue_editor_lookups_test.go:132 | TestScaleIssueEditorFormerNative | residency,hydration | reload,selector | 2/10/2/2 | 17.76/1.15
issue_editor_lookups_test.go:187 | TestScaleIssueEditorNativeBodyFraming | residency,hydration | selector | 2/9/4/4 | 3.88/0.54
issue_editor_lookups_test.go:223 | TestScaleIssueEditorNativeDynamicAdmission | residency,hydration | selector | 1/8/2/2 | 3.53/0.53
issue_editor_lookups_test.go:255 | TestScaleIssueEditorCollaboration | residency,hydration | selector | 1/4/3/3 | 7.2/1.04
issue_editor_lookups_test.go:312 | TestScaleIssueEditorDefaultsAndFailure | residency,hydration | selector | 1/4/2/2 | 28.36/2.07
issue_editor_lookups_test.go:381 | TestScaleIssueEditorVerifierOwnedLookups | residency,hydration | selector | 3/2/3/3 | 3.74/0.53
issue_frame_compare_test.go:91 | TestIssueFrameCompareDifferential | inspect fixture | comparison | 2/13/4/4 | 1.05/0.82
issue_frame_scan_test.go:83 | TestIssueFrameScanOracleAndPhysicalOrder | residency | selector | 3/3/3/3 | 136.09/0.56
issue_frame_scan_test.go:189 | TestIssueImageUsesStreamedRawReceipts | residency,journal | selector | 3/12/2/2 | 2.34/0.52
issue_frame_scan_test.go:268 | TestHybridBatchBytesAndThreshold | residency | selector | 2/13/3/3 | 3.91/0.29
issue_frame_scan_test.go:333 | TestIssueFrameScanSupportedEditorRow | residency | selector | 3/11/4/4 | 74.47/19.19
issue_frame_scan_test.go:419 | TestIssueFrameScanCancellationIOAndChangedSize | residency | selector | 3/6/4/4 | 5.15/0.39
issue_frame_values_test.go:98 | TestIssueFrameValuesDifferential | inspect fixture | comparison | 2/3/2/2 | 0.56/0.31
issue_metadata_callset_test.go:203 | TestBoundedIssueMetadataRefusal | residency,hydration,journal | selector | 2/3/1/1 | 3.07/0.82
issue_metadata_large_retry_test.go:23 | TestIssueMetadataLargeConflictRetryDifferential | residency,hydration,journal,narrow | comparison,modes,selector | 3/9/2/2 | 10.51/3.15
issue_metadata_retry_test.go:115 | TestIssueMetadataConflictRetryDifferential | residency,hydration,journal,narrow | comparison,modes,selector | 1/7/4/4 | 10.09/4.24
issue_mutation_rows_test.go:20 | TestIssueMutationRows | residency,hydration,journal | comparison,selector | 2/10/1/1 | 9.29/3.37
issue_permission_value_test.go:120 | TestIssuePermissionValueMatrix | residency,hydration | modes,reload,selector | 1/7/3/3 | 76.82/9.71
issue_permission_value_test.go:216 | TestIssuePermissionBodyAndListBounds | residency,hydration | selector | 1/6/3/3 | 17.16/2.15
issue_permission_value_test.go:276 | TestIssuePermissionOwnershipAndScope | residency,hydration | selector | 3/2/1/1 | 6.07/0.84
issue_persistence_test.go:209 | TestScaleIssuePersistenceSplitBusiness | residency,hydration | modes,reload,selector | 1/13/3/3 | 21.86/1.66
issue_persistence_test.go:300 | TestScaleIssuePersistenceInlineProjectShapes | residency,hydration | modes,selector | 3/11/2/2 | 12.72/2.44
issue_persistence_test.go:342 | TestScaleIssuePersistenceDocumentChaining | residency,hydration | modes,selector | 3/9/4/4 | 28.51/4.85
issue_persistence_test.go:438 | TestScaleIssuePersistenceRollbackAndAdmission | residency,hydration | selector | 3/6/4/4 | 17.85/2.94
issue_persistence_test.go:530 | TestScaleIssuePersistenceInlineDynamicWork | residency,hydration | modes,selector | 2/5/2/2 | 7.96/1.31
issue_persistence_test.go:569 | TestScaleIssuePersistenceInlineNativeNoop | residency,hydration | modes,selector | 3/9/1/1 | 7.1/1.19
issue_persistence_test.go:611 | TestScaleIssuePersistenceUnknownStamp | residency,hydration | selector | 1/9/1/1 | 4.56/0.6
issue_persistence_test.go:656 | TestScaleIssuePersistenceCanonicalPeerRebase | residency,hydration | modes,selector | 2/12/2/2 | 34.99/2.68
issue_persistence_test.go:721 | TestScaleIssuePersistenceMixedShapeBoundary | residency,hydration | selector | 2/10/2/2 | 3.84/0.61
issue_persistence_test.go:752 | TestScaleIssuePersistenceCanonicalIdentityBoundary | residency,hydration | selector | 2/11/4/4 | 2.96/0.3
issue_progress_work_test.go:15 | TestScaleIssueProjectProgressSQLAdmission | residency,hydration | selector | 3/5/4/4 | 9.27/0.85
issue_project_inputs_test.go:142 | TestScaleIssueProjectInputsWarmReload | residency,hydration | reload,selector | 1/7/2/2 | 4.01/0.6
issue_query_test.go:17 | TestBoundedIssueScanIgnoresUnrelatedProjectBodies | residency,hydration,journal | selector | 2/14/-/- | 17.25/-
issue_reaction_write_test.go:161 | TestIssueReactionWriterDifferential | residency,hydration,journal,narrow,full | comparison,modes,reload,selector | 2/14/4/4 | 328.53/80.56
issue_record_comparison_work_test.go:31 | TestIssueRecordRewriteWorkCoversAllocation | residency | selector | 1/11/-/- | 42.32/-
issue_recurrence_timing_test.go:40 | TestIssueRecurrenceTimingDifferential | residency,hydration,journal,narrow | comparison,modes,reload,fixture | 1/8/2/2 | 153.12/40.83
issue_recurrence_timing_test.go:328 | TestIssueRecurrenceTimingQuotaAndProfile | residency,hydration,journal,narrow | fixture | 1/3/3/3 | 5.97/1.48
issue_relation_validation_test.go:56 | TestRelationAdmissionRollbackAndRelease | residency,hydration,journal | selector | 2/9/1/1 | 19.88/4.1
issue_row_ownership_test.go:18 | TestIssueRowOwnership | residency,hydration,journal | selector | 2/12/1/1 | 6.4/0.55
issue_search_index_test.go:15 | TestIssueSearchCandidateProjectionDifferential | residency | comparison,selector | 1/9/-/- | 4.59/-
issue_search_index_test.go:122 | TestIssueSearchCandidateProjectionTiming | residency | selector | 1/12/-/- | -/-
issue_transfer_test.go:240 | TestIssuePayloadOneSnapshotPer64Targets | residency,hydration,journal | modes,fixture | 3/5/1/1 | 35.15/6.27
issue_update_content_rows_test.go:18 | TestIssueUpdateContentRows | residency,hydration,journal | selector | 2/9/2/2 | 25.43/1.36
issue_workflow_states_test.go:145 | TestScaleIssueWorkflowStatesUpdateCommitAndRollback | residency,hydration,narrow | selector | 3/4/3/3 | 3.65/0.61
journal_test.go:106 | TestScaleTransactionalJournal | journal | selector | 2/4/2/2 | 6.4/1.44 | mysql-capture
journal_test.go:164 | TestScaleRollbackIsAtomic | journal | selector | 2/3/2/2 | 4.12/0.72 | mysql-capture
journal_test.go:204 | TestScaleDirectSQLVersionsAndTombstones | journal | selector | 2/3/3/3 | 3.31/0.76 | mysql-capture
journal_test.go:233 | TestScaleOldWritersFailCoverageAndRevokeAccess | journal | selector | 1/13/4/4 | 2.67/0.36 | mysql-capture
journal_test.go:273 | TestScaleAuthorizationWriters | journal | selector | 2/1/2/2 | 3.74/0.93 | mysql-capture
journal_test.go:334 | TestScalePulseCursorKeepsAuthorization | journal | selector | 2/1/4/4 | 4.09/- | mysql-capture
journal_test.go:362 | TestScaleBoundedTransactions | journal | selector | 2/9/3/3 | 19.38/4.13 | mysql-capture
journal_test.go:397 | TestScaleOffRestoresLegacyWrites | journal | selector | 1/2/2/2 | 3/0.56 | mysql-capture
journal_test.go:418 | TestScaleCommitBeforeNotificationRecovery | journal | selector | 2/11/2/2 | 3.25/0.74 | mysql-capture
journal_test.go:446 | TestScaleLegacySequencesRemainGapFree | journal | selector | 2/2/4/4 | 3.25/0.72 | mysql-capture
journal_test.go:482 | TestScaleOrderedPagesAndRetention | journal | selector | 3/1/2/2 | 3.88/0.38 | mysql-capture
journal_test.go:527 | TestScaleUsageTelemetryDoesNotRevoke | journal | selector | 3/10/4/4 | 3.53/1.63 | mysql-capture
journal_test.go:559 | TestScaleRepairStrandedJournal | journal | selector | 2/1/3/3 | 3.69/0.79 | mysql-capture
journal_test.go:583 | TestScaleContentKeysRetainParentScope | journal | selector | 2/6/1/1 | 2.61/0.7 | mysql-capture
journal_test.go:617 | TestScaleMySQLStaleSessionToken | journal | selector | 2/7/1/1 | -/0.3 | mysql-capture
journal_test.go:664 | TestScaleRetentionWorkerStops | journal | selector | 3/8/4/4 | 3.66/0.69 | mysql-capture
journal_test.go:683 | TestScaleJournalPreservesLegacyWriteBudget | journal | selector | 3/5/2/2 | 7.21/1.75 | mysql-capture
json_encoding_work_test.go:117 | TestMetadataJSONEncodingParity | inspect fixture | comparison | 1/12/-/- | -/-
json_encoding_work_test.go:348 | TestMetadataJSONEncodingNotificationUpdateBudget | residency | selector | 1/4/-/- | -/-
json_encoding_work_test.go:388 | TestMetadataJSONEncodingResidentRecordPublication | residency,hydration,journal | fixture | 3/4/-/- | -/-
json_output_read_test.go:471 | TestScaleJSONOutputActualPointLifetime | residency,hydration | reload,selector | 1/7/1/1 | 6.48/0.54
json_string_chunks_test.go:52 | TestJSONStringDifferential | inspect fixture | comparison | 1/13/4/4 | 0.04/0.01
json_string_chunks_test.go:139 | TestJSONStringRandomDifferential | inspect fixture | comparison | 3/7/2/2 | 0.32/0.02
large_loop_run_stamp_test.go:102 | TestLargeLoopRunStampDifferential | residency,hydration,journal | comparison,fixture | 3/7/1/1 | 452.7/80
large_loop_run_stamp_test.go:106 | TestLargeLoopRunStampDifferentialPart2 | residency,hydration,journal | comparison,fixture | 2/9/1/1 | 305.09/45
large_loop_run_stamp_test.go:110 | TestLargeLoopRunStampDifferentialPart2Reloaded | residency,hydration,journal | comparison,reload,fixture | 3/13/3/3 | 261.56/45
large_loop_run_stamp_test.go:114 | TestLargeLoopRunStampDifferentialPart3 | residency,hydration,journal | comparison,fixture | 1/6/2/2 | 459.38/60
large_loop_run_stamp_test.go:118 | TestLargeLoopRunStampDifferentialPart4 | residency,hydration,journal | comparison,fixture | 3/10/4/4 | 414.62/60
large_root_test.go:50 | TestLargeInlineRootColdDifferential | residency,hydration,journal | comparison,fixture | 2/6/1/1 | 9.09/4.13
large_root_test.go:107 | TestLargeInlineRootPeerReload | residency,hydration,journal | fixture | 1/3/3/3 | 10.67/4.53
large_root_test.go:159 | TestLargeInlineRootCancellation | residency,hydration,journal | fixture | 3/14/2/2 | 4.31/0.84
large_root_test.go:195 | TestLargeInlineRootRepeatedRecognizedProperties | residency,hydration,journal | fixture | 1/10/1/1 | 10.61/4
large_row_refresh_test.go:63 | TestLargeRetryRecordDecode | residency,hydration,journal | fixture | 1/8/3/3 | 13.76/0.72
large_row_refresh_test.go:125 | TestLargeRowConflictRefreshAndRetry | residency,hydration,journal | fixture | 2/5/3/3 | 127.98/16.53
large_row_write_test.go:620 | TestLargeRowWriteDifferential | residency,hydration,journal | comparison,fixture | 1/8/4/4 | 294.87/45
large_row_write_test.go:624 | TestLargeRowWriteDifferentialPart1Reloaded | residency,hydration,journal | comparison,reload,fixture | 1/11/1/1 | 320.19/50
large_row_write_test.go:628 | TestLargeRowWriteDifferentialPart2 | residency,hydration,journal | comparison,fixture | 2/8/2/2 | 423.24/125
large_row_write_test.go:632 | TestLargeRowWriteDifferentialPart3 | residency,hydration,journal | comparison,fixture | 3/11/4/4 | 206.27/35
large_row_write_test.go:636 | TestLargeRowWriteDifferentialPart3Reloaded | residency,hydration,journal | comparison,reload,fixture | 1/3/3/3 | 251.2/40
large_row_write_test.go:640 | TestLargeRowWriteDifferentialPart4 | residency,hydration,journal | comparison,fixture | 3/12/2/2 | 251.58/50
large_row_write_test.go:644 | TestLargeRowWriteDifferentialPart4Reloaded | residency,hydration,journal | comparison,reload,fixture | 2/12/3/3 | 320.49/60
large_row_write_test.go:648 | TestLargeRowWriteDifferentialPart5 | residency,hydration,journal | comparison,fixture | 3/4/2/2 | 637.45/110
large_row_write_test.go:652 | TestLargeRowWriteDifferentialReleaseAdd | residency,hydration,journal | comparison,fixture | 1/9/4/4 | 417.71/100
large_row_write_test.go:656 | TestLargeRowWriteDifferentialReleaseRemove | residency,hydration,journal | comparison,fixture | 2/5/3/3 | 565.8/100
large_row_write_test.go:660 | TestLargeRowWriteDifferentialDocumentTitle | residency,hydration,journal | comparison,fixture | 2/7/2/2 | 291.27/40
legacy_actor_directory_test.go:51 | TestLegacyActorDirectoryDatabase | residency,hydration,journal | selector | 1/13/2/2 | 3.43/0.37
legacy_actor_image_test.go:220 | TestLegacyActorImageWarmReloadBodyBound | residency,hydration,journal | reload,selector | 3/6/3/3 | 7.65/1.39
legacy_actor_write_test.go:242 | TestLegacyActorWriteLiteral | residency,hydration,journal | selector | 3/9/1/1 | 5.21/1.44
legacy_actor_write_test.go:329 | TestLegacyActorWriteWarmReloadBodyBound | residency,hydration,journal | reload,selector | 2/4/3/3 | 5.96/1.31
legacy_actor_write_test.go:413 | TestLegacyActorWriteFailureRelease | residency,hydration,journal | selector | 2/8/3/3 | 3.97/1.16
legacy_content_image_test.go:17 | TestLegacyContentImage | residency,hydration,journal | comparison,reload,selector | 1/10/1/1 | 12.51/1.85
legacy_count_write_test.go:272 | TestLegacyCountWriteLiteral | residency,hydration,journal | fixture | 1/8/4/4 | 23.44/4.38
legacy_count_write_test.go:333 | TestLegacyCountWriteWarmReloadBodyBound | residency,hydration,journal,full | reload,selector | 2/10/4/4 | 24.21/1.72
legacy_count_write_test.go:456 | TestLegacyCountWriteFailureRelease | residency,hydration,journal | fixture | 3/2/3/3 | 4.23/1.28
legacy_delta_budget_test.go:109 | TestLegacyDeltaParity | residency,hydration,journal | comparison,fixture | 3/13/4/4 | 4.47/0.89
legacy_delta_budget_test.go:199 | TestLegacyDeltaSelectedLocks | residency,hydration,journal | fixture | 3/14/2/2 | 3/1
legacy_delta_budget_test.go:241 | TestLegacyDeltaActualReadChanges | residency,hydration,journal | fixture | 1/11/2/2 | 4.57/0.57
legacy_delta_budget_test.go:347 | TestLegacyDeltaBudgetCancellation | residency,hydration,journal | fixture | 2/6/1/1 | 3.64/1.05
legacy_discussion_inputs_test.go:297 | TestLegacyDiscussionInputsLiteral | narrow | selector | 2/1/2/2 | 1.19/0.4
legacy_discussion_inputs_test.go:540 | TestLegacyDiscussionInputsWarmReloadBodyBound | residency,hydration,journal,full | reload,selector | 3/2/3/3 | 9.68/1.26
legacy_discussion_write_test.go:194 | TestOrdinaryLegacyDiscussionDifferential | residency,hydration,journal,full | comparison,modes,reload,selector | 2/11/2/2 | 158.61/20.93
legacy_display_keep_test.go:12 | TestLegacyDisplayRefreshKeepsUnchangedRecordsExactly | residency,hydration,journal | fixture | 3/5/-/- | 14.86/-
legacy_editor_lookups_test.go:32 | TestLegacyEditorFreshAnyDocument | residency | reload,selector | 2/14/3/3 | 3.43/0.61
legacy_editor_lookups_test.go:88 | TestLegacyEditorFormerSQLAndNative | residency | selector | 3/12/4/4 | 3.03/0.56
legacy_editor_lookups_test.go:141 | TestLegacyEditorIgnoredErrorsAndCancellation | residency | selector | 1/9/4/4 | 3.35/0.52
legacy_editor_lookups_test.go:252 | TestLegacyEditorPartialEOFAndTransferGuard | residency | selector | 3/14/3/3 | 3.54/0.51
legacy_editor_lookups_test.go:290 | TestLegacyFormerPartialEOFAndTransferGuard | residency | selector | 3/2/4/4 | 3.37/0.27
legacy_image_counts_test.go:141 | TestLegacyImageCountsFrozenSource | residency,hydration,journal | reload,fixture | 2/3/2/2 | 3.03/1.03
legacy_import_inputs_test.go:172 | TestLegacyImportInputsLiteral | residency,hydration,journal | fixture | 2/6/2/2 | 12.25/1.82
legacy_import_inputs_test.go:201 | TestLegacyImportInputsWarmReloadHeaderBound | residency,hydration,journal,full | reload,selector | 3/13/3/3 | 44.36/4.78
legacy_import_inputs_test.go:267 | TestLegacyContentBeforeGuard | residency,hydration,journal | fixture | 3/10/3/3 | 9.21/0.94
legacy_import_inputs_test.go:307 | TestLegacyImportInputsActualReadChanges | residency,hydration,journal | fixture | 1/10/2/2 | 4.03/0.92
legacy_import_inputs_test.go:464 | TestLegacyImportImageLiteral | residency,hydration,journal | fixture | 3/3/2/2 | 6.4/1.25
legacy_import_inputs_test.go:584 | TestLegacyImportImageIndependentKinds | residency,hydration,journal | fixture | 1/11/4/4 | 4.14/0.88
legacy_import_inputs_test.go:647 | TestLegacyImportImageFailures | residency,hydration,journal | fixture | 1/2/1/1 | 3.88/0.82
legacy_issue_image_test.go:57 | TestLegacyIssueImageNative | residency,hydration,journal | fixture | 1/7/1/1 | 3.87/0.52
legacy_issue_image_test.go:144 | TestLegacyIssueImageWarmReloadBodyBound | residency,hydration,journal | reload,fixture | 2/14/2/2 | 6.78/1.55
legacy_issue_image_test.go:210 | TestLegacyIssueImageFailureRelease | residency,hydration,journal | fixture | 1/10/2/2 | 2.87/0.45
legacy_issue_scan_test.go:163 | TestLegacyIssueScanLiteral | residency,hydration,journal | fixture | 2/7/3/3 | 4.5/1.22
legacy_issue_scan_test.go:232 | TestLegacyIssueScanConstantWork | residency,hydration,journal | fixture | 2/12/1/1 | 12.81/1.23
legacy_issue_scan_test.go:288 | TestLegacyIssueScanOutputLifetime | residency,hydration,journal | fixture | 3/9/4/4 | 3.27/0.48
legacy_issue_scan_test.go:431 | TestLegacyIssueScanFailureRelease | residency,hydration,journal | fixture | 2/7/3/3 | 3.53/1.07
legacy_issue_work_test.go:48 | TestLegacyIssueWorkDifferential | residency,hydration,journal | comparison,modes,fixture | 2/14/2/2 | 268.95/20.14
legacy_issue_work_test.go:247 | TestLegacyIssueWorkHistoryDenialIsAtomic | residency,hydration,journal | fixture | 1/6/1/1 | 3.44/0.67
legacy_issue_work_test.go:290 | TestLegacyIssueWorkCancellation | residency,hydration,journal | modes,fixture | 1/11/1/1 | 6.2/0.53
legacy_metadata_write_test.go:400 | TestLegacyMetadataUnionLiteral | residency,hydration,journal | fixture | 1/6/4/4 | 32.79/7.72
legacy_metadata_write_test.go:506 | TestLegacyMetadataUnionFailureRelease | residency,hydration,journal | fixture | 2/14/4/4 | 4.56/1.36
legacy_metadata_write_test.go:555 | TestLegacyMetadataUnionWarmReloadBodyBound | residency,hydration,journal,full | reload,selector | 3/8/4/4 | 33.57/4.06
legacy_metadata_write_test.go:651 | TestLegacyMetadataUnionRejectsOtherEdits | residency,hydration,journal | fixture | 2/7/1/1 | 5.09/1.22
legacy_metadata_write_test.go:685 | TestLegacyMetadataUnionSelectedGrowth | residency,hydration,journal | fixture | 1/14/1/1 | 4.43/0.93
legacy_metadata_write_test.go:797 | TestLegacyMetadataUnionMapOrderEquality | residency,hydration,journal | fixture | 1/13/4/4 | 9/1.11
legacy_progress_image_test.go:89 | TestLegacyProgressImageDifferential | residency,hydration | comparison,reload,selector | 3/1/1/1 | 3.08/0.27
legacy_progress_image_test.go:144 | TestLegacyProgressSQLRebuildDifferential | residency,hydration,journal | comparison,reload,selector | 1/3/1/1 | 9.18/1.8
legacy_progress_image_test.go:255 | TestLegacyProgressBoundsCancellationRelease | residency,hydration | selector | 1/1/1/1 | 3.96/1.24
legacy_progress_image_test.go:321 | TestLegacyProgressIndexScale | residency,hydration | selector | 1/14/1/1 | 8.37/2.08
legacy_publication_test.go:121 | TestLegacyResidentPublication | residency,hydration,journal | fixture | 1/14/2/2 | 15.45/4.74
legacy_publication_test.go:294 | TestLegacyResidentPublicationFailures | residency,hydration,journal | fixture | 1/2/4/4 | 4.37/1.26
legacy_read_boundaries_test.go:15 | TestLegacyReadReservationBoundary | inspect fixture | comparison | 1/14/4/4 | 0.16/0.01
legacy_record_base_test.go:225 | TestLegacyRecordBaseDifferential | residency,hydration,journal | comparison,modes,fixture | 1/10/1/1 | 36.17/8.41
legacy_record_base_test.go:481 | TestLegacyRecordNotificationSignalWork | residency,hydration,journal | fixture | 3/4/4/4 | 3.07/0.8
legacy_record_base_test.go:531 | TestLegacyRecordTenfoldPopulationWork | residency,hydration,journal | modes,fixture | 1/6/1/1 | 60.13/31.92
legacy_record_base_test.go:652 | TestLegacyRecordPreparedLockOrder | residency,hydration,journal | fixture | 2/12/4/4 | 3.51/0.41
legacy_record_base_test.go:728 | TestLegacyRecordBaseReadsBorrowedIssueFrames | residency,hydration,journal | fixture | 1/14/-/- | 3.28/-
legacy_record_base_test.go:773 | TestLegacyRecordBaseCancellation | residency,hydration,journal | fixture | 2/6/3/3 | 3.6/1.25
legacy_references_test.go:155 | TestLegacyReferencesWarmReload | residency,hydration,journal | reload,selector | 3/14/1/1 | 11.24/0.73
legacy_resource_counts_test.go:15 | TestLegacyResourceCounts | residency,hydration,journal | reload,selector | 3/10/3/3 | 11.4/2.34
legacy_webhook_needed_test.go:40 | TestLegacyWebhookPredicateDifferential | inspect fixture | comparison | 3/12/1/1 | 2.87/0.19
legacy_webhook_needed_test.go:158 | TestLegacyWebhookAuthoritativeChatFallback | residency | selector | 3/13/3/3 | 3.69/0.24
legacy_webhook_needed_test.go:244 | TestLegacyWebhookWarmAndReloaded | residency,hydration,journal | reload,selector | 1/14/4/4 | 3.71/1.16
loadtest_seed_scale_test.go:19 | TestBoundedSeedScale | residency,hydration,journal | selector | -/-/-/- | -/- | build tag loadtest
loadtest_seed_test.go:120 | TestSyntheticSeedDifferential | residency,hydration,journal | comparison,modes,selector | -/-/-/- | -/- | build tag loadtest
logical_authority_test.go:11 | TestOwnedAuthorityRecreatedKey | residency,hydration,journal | fixture | 3/6/3/3 | 3.99/0.52
logical_authority_test.go:76 | TestOwnedAuthorityPostgresNativeIdentity | residency,hydration,journal | selector | 3/9/3/3 | -/0.37
logical_clone_test.go:381 | TestLogicalCloneWarmReload | residency,hydration | reload,selector | 3/14/2/2 | 3.4/0.52
logical_external_test.go:15 | TestLogicalExternalHydrationDifferential | residency | comparison,selector | 1/11/3/3 | 20.11/1.58
logical_external_test.go:123 | TestLogicalExternalUnrelatedInputError | residency | selector | 2/13/1/1 | 2.75/0.56
logical_file_capacity_test.go:289 | TestBoundedMetadataStartupLogicalFileCapacity | residency,hydration,journal,catalog,sync | fixture | 1/12/-/- | 36.27/-
logical_file_capacity_test.go:315 | TestBoundedMetadataStartupLogicalFileCapacityMySQL | residency,hydration,journal,catalog,sync | fixture | 1/6/-/- | -/-
logical_file_capacity_test.go:350 | TestBoundedMetadataStartupHistoryHeapProfile | residency,hydration,journal,catalog,sync | fixture | 2/2/-/- | -/-
logical_frame_memo_test.go:287 | TestMetadataLogicalDropFrameMemoMatchesFullScan | inspect fixture | comparison | 2/8/-/- | 0.78/-
logical_publication_test.go:10 | TestScaleLogicalPublication | residency,hydration,journal | fixture | 3/7/3/3 | 7.63/1.56
logical_publication_test.go:113 | TestScaleLogicalPublicationFailures | residency,hydration,journal | fixture | 3/11/2/2 | 3.32/0.45
logical_record_work_test.go:183 | TestBoundedMetadataStartupLargeRecordWork | residency,hydration,journal,catalog,sync | fixture | 2/1/-/- | 36.01/-
logical_record_work_test.go:212 | TestBoundedMetadataStartupLargeRecordWorkMySQL | residency,hydration,journal,catalog,sync | fixture | 1/13/-/- | -/-
logical_recovery_spool_test.go:16 | TestRawLogicalRecoveryTightSpool | residency,hydration | selector | 3/13/-/- | -/-
logical_recovery_spool_test.go:154 | TestRawLogicalRecoveryCanceledPageReleasesScratch | residency,hydration,journal | fixture | 1/10/-/- | -/-
logical_reload_test.go:47 | TestLogicalReloadWarmPeerAndRetainedHandoff | residency,hydration,journal | fixture | 3/12/4/4 | 5.06/0.44
logical_reload_test.go:151 | TestLogicalReloadFailureLeavesPublishedPair | residency,hydration,journal | fixture | 2/7/1/1 | 4.05/0.47
logical_reload_test.go:255 | TestLogicalReloadPrivateScratchDirectory | residency,hydration,journal | fixture | 3/12/3/3 | 3.55/1.13
logical_reload_test.go:299 | TestLogicalReloadWorkspaceKeyRecreation | residency,hydration,journal | fixture | 2/1/1/1 | 4.19/1.28
logical_source_test.go:97 | TestLiteralLogicalLifecycleBaseline | residency,hydration,journal | fixture | 1/4/4/4 | 3.98/0.38
logical_source_test.go:198 | TestCapturedLogicalSourceWarmAndReloaded | residency,hydration,journal | reload,fixture | 1/11/3/3 | 4.29/0.36
logical_source_test.go:244 | TestCapturedLogicalSourceRetainedGeneration | residency,hydration,journal | fixture | 2/9/2/2 | 3.32/0.96
logical_source_test.go:291 | TestCapturedLogicalSourceLargeAndCancelled | residency,hydration,journal | fixture | 3/5/1/1 | 3.75/0.79
logical_source_test.go:325 | TestLogicalSourceIntegratedWarmHandoff | residency,hydration,journal | selector | 3/4/1/1 | 3.03/0.38
logical_source_test.go:425 | TestLogicalSourceForkPreservesUnselectedGraph | residency,hydration,journal | fixture | 3/7/1/1 | 3.83/0.97
logical_source_test.go:479 | TestLogicalSourceAcceptedOpaqueTimestampHold | residency,hydration,journal | fixture | 3/9/4/4 | 4.36/0.87
logical_source_test.go:571 | TestRawLogicalRecoveryMatchesLegacyRows | residency,hydration,journal | comparison,fixture | 3/5/1/1 | 4.81/0.98
logical_source_test.go:576 | TestRawLogicalRecoveryRepeatedInlineAndUpdates | residency,hydration | selector | 2/14/4/4 | 4.86/0.28
logical_source_test.go:605 | TestRawLogicalRecoveryCancellationAndQuotas | residency,hydration,journal | fixture | 1/14/1/1 | 3.12/0.41
logical_source_test.go:660 | TestRawLogicalRecoveryLegalLargeRecord | residency,hydration | selector | 1/14/3/3 | 52.32/7.93
logical_source_test.go:714 | TestRawLogicalRecoveryPhysicalOrder | residency,hydration,journal | selector | 2/2/2/2 | 2.65/0.52
logical_source_test.go:751 | TestRawLogicalRecoveryOrphanOffloadValidation | residency,hydration | selector | 3/6/4/4 | 2.93/0.24
logical_source_test.go:793 | TestRawLogicalRecoveryJSONFixedZones | residency,hydration | selector | 1/1/2/2 | 3.4/0.64
logical_source_test.go:816 | TestLogicalSourceNativeMonotonicTime | residency,hydration,journal | fixture | 1/4/3/3 | 3.39/0.89
logical_source_test.go:917 | TestLogicalSourceUnknownOwnerDoesNotClaimPeerStamp | residency,hydration,journal | fixture | 2/12/2/2 | 4.41/0.77
logical_source_test.go:965 | TestLogicalSourceStaleUncoordinatedWriterDifferential | residency,hydration,journal | comparison,modes,fixture | 3/10/3/3 | 3.14/0.4
logical_webhook_test.go:13 | TestLogicalWebhookPredicates | residency | selector | 3/5/1/1 | 4.69/0.64
logical_webhook_test.go:56 | TestLogicalWebhookWarmLoopProducer | residency,hydration,journal | selector | 1/2/4/4 | 3.84/0.4
logical_written_index_test.go:15 | TestLogicalWrittenChildIndexesMatchTheSpool | residency,hydration,journal | fixture | 1/1/-/- | 19.98/-
loop_exists_test.go:15 | TestLoopRecordExists | residency,hydration,journal | selector | 2/9/1/1 | 4.24/1.39
loop_run_start_test.go:102 | TestLoopRunStampDifferential | residency,hydration,journal | comparison,reload,selector | 3/6/4/4 | 29.1/6.92
loop_run_start_test.go:321 | TestLoopRunStampReadsCurrentVersions | residency,hydration | selector | 2/10/3/3 | 3.64/0.77
loop_team_key_test.go:25 | TestLoopTeamKeyInstalledDifferential | inspect fixture | comparison | 3/9/3/3 | 0.4/0.03
metadata_copy_revision_test.go:98 | TestWorkspaceReloadBuildsBeforeWriteLock | residency | fixture | 2/11/-/- | -/-
metadata_copy_revision_test.go:146 | TestUnchangedMetadataRevisionSkipsTheDecode | residency | fixture | 3/4/-/- | 3.2/-
metadata_copy_revision_test.go:184 | TestMetadataChangeOnAnotherServerIsReloaded | residency | reload,fixture | 3/1/-/- | 3.62/-
metadata_copy_revision_test.go:251 | TestInterleavedCommitLeavesNoStaleRevision | residency | fixture | 2/2/-/- | 6.29/-
metadata_copy_revision_test.go:322 | TestOtherCopyChangesForgetTheRevision | residency | fixture | 3/5/-/- | 4.05/-
metadata_delta_test.go:100 | TestWorkspaceMetadataDeltaMatchesFullWrite | inspect fixture | comparison | 2/14/-/- | 99.42/-
metadata_event_paths_test.go:124 | TestAuditedMetadataEventsAvoidIssueHydration | residency | selector | 2/3/-/- | 80.23/-
metadata_event_paths_test.go:156 | TestAuditedMetadataEventsMatchFullPath | residency,full | comparison,modes,selector | 1/4/-/- | 116.97/-
metadata_event_paths_test.go:247 | TestIssueCountCallbacksKeepLoadedIssues | residency | selector | 1/11/-/- | 7.2/-
metadata_headers_test.go:33 | TestMetadataHeaderByteOrder | residency,hydration,journal | selector | 3/12/2/2 | 2.8/0.27
metadata_headers_test.go:107 | TestMetadataHeaderSQLiteTextBytes | residency,hydration,journal | selector | 1/3/2/2 | 2.87/0.47
metadata_headers_test.go:188 | TestMetadataHeaderCancellation | residency,hydration,journal | selector | 1/2/1/1 | 2.26/0.58
metadata_inline_rebase_test.go:68 | TestInlineMetadataFieldEditsSurviveReload | residency | selector | 2/12/-/- | 3.69/-
metadata_inline_record_writers_test.go:66 | TestInlineMetadataRecordWritersPersist | residency,hydration | selector | 3/3/-/- | 5.59/-
metadata_inline_record_writers_test.go:181 | TestProjectUpdatesWithDuplicateIDsPersist | residency,hydration | selector | 2/14/-/- | 4.02/-
metadata_inline_report_test.go:13 | TestInlineMetadataFieldsReport | residency | selector | 2/8/-/- | 2.68/-
metadata_record_nul_key_test.go:13 | TestMetadataRecordNULKeyIsReplaced | residency,hydration,journal | selector | 2/10/-/- | 2.81/-
metadata_record_races_test.go:181 | TestIssueTeamMoveKeepsADocumentEditFromAnotherServer | residency | selector | 3/2/-/- | 2.69/-
metadata_search_canonical_test.go:19 | TestMetadataSearchRepairKeepsApplicationText | residency,hydration | selector | 1/8/2/2 | -/-
metadata_search_rewrite_test.go:27 | TestLegacyMetadataSearchRepairKeepsDocumentsFindable | residency,hydration | fixture | 3/14/1/1 | 4.06/-
metadata_search_rewrite_test.go:33 | TestBoundedMetadataSearchRepairKeepsDocumentsFindable | residency,hydration | fixture | 1/14/1/1 | 3.86/-
metadata_upgrade_test.go:16 | TestDefaultMetadataUpgradeUsesLegacyWhenAdmissionFails | residency,hydration,journal,catalog,peer | rollout,selector | 3/10/-/- | 4.38/-
metadata_upgrade_test.go:72 | TestDefaultMetadataUpgradeReplacesSQLiteContentTriggers | residency,hydration,journal,catalog | rollout,selector | 3/10/-/- | 5.55/-
metadata_upgrade_test.go:138 | TestDefaultMetadataUpgradeResumesLegacyWrites | residency,hydration,journal,catalog | rollout,selector | 2/4/-/- | 12.06/-
metadata_write_appending_test.go:13 | TestAppendingAggregateUsesCreatedRecords | residency,hydration,journal | modes,selector | 3/11/2/2 | 3.89/0.49
metadata_writer_races_test.go:66 | TestProjectUpdateCommentsAndReactionsFromTwoServersAreKept | residency | selector | 1/10/-/- | 3.32/-
metadata_writer_races_test.go:129 | TestImportJobProgressFromAnotherServerIsKept | residency | selector | 2/9/-/- | 4.14/-
metadata_writer_races_test.go:176 | TestStaleWriteOfAFieldAnotherServerChangedConflicts | residency | selector | 3/6/-/- | 4.31/-
metadata_writer_races_test.go:207 | TestNestedMapKeysAddedOnTwoServersAreBothKept | residency | selector | 1/10/-/- | 3.25/-
metadata_writer_races_test.go:242 | TestTeamRenameKeepsAColorChangedMeanwhile | residency | selector | 3/9/-/- | 3.17/-
metadata_writer_races_test.go:315 | TestIssueRecordWriteRerunsOnAMetadataConflict | residency | selector | 2/8/-/- | 3.27/-
migrate_oauth_test.go:12 | TestScaleMigrateOAuthIdentityDifferential | residency | comparison,selector | 2/7/3/3 | 10.82/2.04
migrate_policy_test.go:14 | TestScaleMigrateResidentPolicyReaders | residency | selector | 1/4/1/1 | 4.8/0.57
migrate_policy_test.go:81 | TestScaleMigratePolicyPermissionDifferential | residency,journal | comparison,selector | 1/4/4/4 | 8.94/1.04
modes_test.go:13 | TestScaleUnreadyJournalPreservesLegacyRecords | journal | rollout,selector | 1/14/2/2 | 9.25/1.17 | mysql-capture
modes_test.go:84 | TestScaleCatalogExplainIndexesModes | journal | selector | 1/12/4/4 | 384.39/47.33 | mysql-capture
modes_test.go:97 | TestScaleCatalogCursorMatchesLegacyOrder | journal | comparison,selector | 3/7/1/1 | 3.71/0.95 | mysql-capture
mutate_workspace_test.go:16 | TestMutateWorkspaceForwarding | residency,hydration,journal,narrow | modes,selector | 3/12/2/2 | 16.59/1.94
mutation_inputs_test.go:30 | TestScaleMetadataFieldsDifferential | narrow | comparison,selector | 2/8/1/1 | 5.99/0.56
mutation_inputs_test.go:52 | TestScaleActorAttributionIsOwned | narrow | selector | 1/2/2/2 | 0/0
mutation_inputs_test.go:65 | TestScaleTeamsRetainLegacyInputs | narrow | selector | 1/2/4/4 | 0/0
mutation_inputs_test.go:78 | TestScaleCallbacksOwnSnapshots | residency,narrow | selector | 3/12/4/4 | 5.57/0.61
mutation_inputs_test.go:143 | TestScaleMixedReplicaWrites | narrow | selector | 3/10/3/3 | 8.57/0.45
mutation_inputs_test.go:170 | TestScaleFlagDefaultsOnWithLegacyRollback | narrow,full | selector | 1/11/4/4 | 0/0
mutation_inputs_test.go:198 | TestScaleCommittedWritesKeepSnapshots | narrow | selector | 3/14/2/2 | 7.94/0.62
mutation_verify_test.go:14 | TestScaleVerificationDetectsOmittedReadsAndWrites | narrow | selector | 1/12/1/1 | 13.03/1.12
mutation_verify_test.go:46 | TestScaleVerificationProductionFallback | narrow | selector | 3/10/4/4 | 7.6/0.31
mutation_verify_test.go:69 | TestScaleVerificationDetectsResponseOnlyDifferences | narrow | selector | 3/4/1/1 | 7.24/0.62
native_issue_stats_test.go:16 | TestNativeIssueStatsMigration | residency,hydration | modes,selector | 3/4/2/2 | 6.78/0.32
notification_read_test.go:32 | TestBrowserNotificationSelections | residency | selector | 2/14/-/- | -/-
notification_read_test.go:94 | TestNotificationReadDueDifferential | residency,hydration | comparison,fixture | 2/8/3/3 | 3.57/0.54
notification_read_test.go:149 | TestNotificationReadDueOwnershipErrorsAndBounds | residency,hydration | fixture | 1/3/2/2 | 3.59/0.53
notification_read_test.go:230 | TestNotificationReadDueLimitAndOffConnections | residency,hydration | fixture | 3/11/4/4 | 16.43/0.65
notification_read_test.go:321 | TestNotificationReadDefaultSwitch | residency,hydration | fixture | 1/1/2/2 | 3.54/0.28
notification_state_test.go:117 | TestScaleStateMatchesLegacyLifecycle | inspect fixture | comparison | 1/13/2/2 | 4.75/0.3
oauth_client_lookup_test.go:38 | TestOAuthApplicationByClientIDDifferential | residency | comparison,selector | 3/13/4/4 | 8.63/0.89
oauth_exchange_test.go:71 | TestOAuthExchangeSweepDifferential | residency | comparison,selector | 1/3/4/4 | 4.55/1.83
oauth_inline_test.go:17 | TestOAuthRecordWriterInlineSettings | residency,hydration,journal | modes,selector | 2/1/1/1 | 7.5/-
oauth_logo_read_test.go:124 | TestScaleHotOAuthLogoInstallationsDetached | residency | selector | 1/13/1/1 | 4.03/0.28
oauth_logo_read_test.go:182 | TestScaleHotOAuthLogoWarmAndReloaded | residency,hydration | reload,selector | 3/2/2/2 | 3.12/0.51
oauth_test.go:18 | TestOAuthClientSkipsUnloadedWorkspace | residency,hydration | selector | 3/14/3/3 | 6.82/1.06
oauth_test.go:101 | TestNativeOAuthDifferential | residency,hydration | comparison,selector | 1/3/1/1 | 13.96/2.23
off_revision_test.go:5 | TestScaleOffPreservesNoopCacheRevision | journal | selector | 1/8/1/1 | 2.36/0.23 | mysql-capture
operational_telemetry_test.go:19 | TestTelemetryStaleScopedWriteReportsFailureAndRetry | residency,hydration,journal | fixture | 1/1/-/- | -/-
ordinal_kernel_test.go:52 | TestOrdinalKernelCapturesErrorsAndRestoresServices | residency,hydration,journal | selector | 2/10/4/4 | 23.43/4.84
ordinal_kernel_test.go:166 | TestOrdinalKernelDisplayBeforeActorAndCompleteFactory | residency,hydration,journal | reload,selector | 1/5/2/2 | 8.59/8.04
ordinal_kernel_test.go:235 | TestOrdinalKernelRetriesWithCapturedLargeOutput | residency,hydration,journal | modes,selector | 3/5/1/1 | 10.62/114.54
owned_child_read_test.go:13 | TestScaleOwnedChildReadGeneration | residency,hydration,journal | fixture | 1/5/3/3 | 4.34/0.91
owned_child_read_test.go:72 | TestScaleOwnedChildReadCloseAndBindings | residency,hydration,journal | fixture | 2/5/1/1 | 3.07/0.72
owned_read_test.go:13 | TestOwnedReadRetainsGenerationAndWork | residency,hydration,journal | fixture | 2/6/2/2 | 3.98/0.95
owned_read_test.go:70 | TestOwnedSelectionCloseAndBindings | residency,hydration,journal | fixture | 2/4/2/2 | 3.71/0.75
owned_read_test.go:117 | TestOwnedProjectionRejectsRecreatedWorkspaceAuthority | residency,hydration,journal | fixture | 2/10/4/4 | 3.76/0.52
owned_read_test.go:149 | TestWritesAndRecoveryIgnoreReadPins | residency,hydration,journal | fixture | 2/7/2/2 | 4.14/1.21
owned_read_test.go:233 | TestOwnedSelectionBudgetErrors | residency,hydration,journal | fixture | 3/8/3/3 | 3.17/0.38
pages_test.go:18 | TestScaleCanonicalBatchesAndLargeRecords | journal | fixture | 2/11/2/2 | 10.47/18.07
pages_test.go:90 | TestScaleBatchReservesEveryKeyAndOwnsItsResults | journal | fixture | 2/13/2/2 | 1.82/2.37
pages_test.go:112 | TestScalePagesRespectEncodedBudgetAndCanonicalShapes | journal | fixture | 1/7/3/3 | 2.98/2.5
pages_test.go:165 | TestScaleOversizedSummaryAndEmptyMapKey | journal | fixture | 3/1/1/1 | 0.71/0.9
pages_test.go:193 | TestScaleCatalogCursorBindingAndRevision | journal | fixture | 3/10/4/4 | 0.2/0.16
pages_test.go:225 | TestScaleCatalogReadsFetchNoCanonicalBodies | journal | fixture | 2/12/3/3 | 0.27/0.02
pages_test.go:246 | TestScaleShadowFlagWorkerStopAndRestart | residency,catalog | selector | 1/14/3/3 | 3.55/0.56
pages_test.go:314 | TestScaleWorkspaceRenamePurgeAndOldReplicaDeletion | catalog | selector | 2/8/3/3 | 6.17/0.15
payload_work_test.go:70 | TestPayloadWorkProducerDifferential | residency,hydration,journal | comparison,modes,selector | 3/2/2/2 | 0.32/0.32
payload_work_test.go:196 | TestPayloadWorkPreflight | residency,hydration,journal | selector | 1/5/3/3 | 0.14/0.14
peer_recovery_test.go:18 | TestScaleRedisRecoveryRechecksPolicyWithoutFullDecode | residency,journal | selector | 1/13/2/2 | 4.32/0.37
peer_recovery_test.go:102 | TestScalePeerStateAcceptsExactLogicalSourceWithoutPolicyRebuild | residency,journal | selector | 2/8/2/2 | 3.44/-
peer_recovery_test.go:148 | TestScaleCommittedPeerPageKeepsBodiesEvictable | residency,journal | selector | 1/3/3/3 | 3.37/0.78
peer_test.go:72 | TestScaleStoreInstallsCommittedPageWithoutFullDecode | residency,journal | fixture | 3/4/3/3 | 3.44/0.99
peer_test.go:124 | TestScaleStoreRejectsPartialOrUnknownPage | residency,journal | fixture | 1/12/4/4 | 3.41/0.46
peer_test.go:143 | TestScaleAuthorityRejectsPinnedRead | residency,journal | fixture | 1/13/4/4 | 3.9/0.46
peer_test.go:161 | TestScaleProjectReplacementKeepsCurrentStatusReference | residency,journal | fixture | 2/12/1/1 | 3.85/1.73
personal_identity_test.go:89 | TestPersonalErasureUsesResidentIdentity | residency,hydration,journal | selector | 1/1/2/2 | 6.55/2.66
personal_identity_test.go:234 | TestPersonalLeakCheckUsesResidentIdentity | residency,hydration,journal | selector | 2/3/2/2 | 7.15/0.67
personal_scrub_test.go:204 | TestPersonalScrubBaseline | residency,hydration,journal | fixture | 3/8/4/4 | 12.38/4.44
personal_scrub_test.go:223 | TestPersonalScrubDifferential | residency,hydration,journal | comparison,fixture | 2/6/2/2 | 199.56/65.56
personal_scrub_test.go:284 | TestPersonalScrubAtomicAdmission | residency,hydration,journal | fixture | 3/13/4/4 | 60.05/15.77
personal_scrub_test.go:409 | TestPersonalScrubNestedLease | residency,hydration,journal | selector | 2/1/4/4 | 5.02/0.45
policy_headers_test.go:16 | TestPolicyHeaders | residency,hydration | selector | 2/1/1/1 | 6.44/0.9
portfolio_mutation_records_test.go:13 | TestLegacyPortfolioMutationsSelectRecords | residency,hydration | selector | 3/8/-/- | -/-
portfolio_mutation_records_test.go:128 | TestLegacyPortfolioMutationWithoutRecordHydration | residency,hydration | selector | 3/3/-/- | -/-
presence_document_read_test.go:193 | TestPresenceDocumentWarmReloadBodyBoundPresenceDocumentRead | residency,hydration,journal | reload,selector | 2/1/3/3 | 19.13/3.3
presence_document_value_test.go:163 | TestPresenceDocumentWarmReloadBodyBoundPresenceDocumentValue | residency,hydration,journal | reload,selector | 2/5/1/1 | 4.35/0.44
probe_test.go:12 | TestScaleJournalSurvivesLoadProbePoolReplacement | residency,journal | selector | -/-/-/- | -/- | build tag loadtest
project_directory_query_test.go:102 | TestProjectDirectoryLiteral | sync | selector | 2/14/2/2 | 4.76/0.9
project_directory_query_test.go:166 | TestProjectDirectoryCurrentAndProjected | sync | selector | 1/2/3/3 | 4.1/0.28
project_directory_query_test.go:233 | TestProjectDirectoryCanonicalAndCatalog | journal,sync | selector | 2/7/4/4 | 16.41/3.58
project_directory_query_test.go:334 | TestProjectDirectoryWarmReloadAndRelease | residency,hydration,journal,sync,full | reload,selector | 2/6/2/2 | 13.62/1.59
project_directory_query_test.go:446 | TestProjectDirectoryCanonicalBodyBound | journal,sync | selector | 3/9/2/2 | 9.13/2.3
project_display_stream_test.go:96 | TestProjectDisplayLegacyDifferential | residency,hydration,journal | comparison,reload,selector | 2/2/2/2 | 840.51/59.57
project_document_link_write_test.go:109 | TestScaleProjectLinkedDocumentCreateBudget | residency,hydration,journal | selector | 1/6/2/2 | -/-
project_document_link_write_test.go:184 | TestProjectLinkedDocumentPointWriteDifferential | residency,hydration,journal,point | comparison,selector | 2/3/3/3 | -/-
project_progress_backfill_bounded_test.go:21 | TestProjectProgressStartupBackfillBoundedMatchesLegacy | residency,hydration,journal | comparison,fixture | 3/7/-/- | 31.69/-
project_progress_compact_test.go:19 | TestProjectProgressCompactDifferential | inspect fixture | comparison | 1/8/2/2 | -/-
project_progress_compact_test.go:83 | TestProjectProgressMixedStorage | residency,hydration,journal | fixture | 3/2/4/4 | -/-
project_progress_compact_test.go:183 | TestProjectProgressCompactWriter | residency,hydration,journal | fixture | 2/3/1/1 | -/-
project_progress_compact_test.go:253 | TestProjectProgressCompactionMaintenance | residency,hydration,journal | fixture | 3/6/4/4 | -/- | mysql-capture
project_progress_compact_test.go:309 | TestProjectProgressInlineHistoryRebase | residency,hydration,journal | fixture | 2/7/1/1 | -/-
project_progress_compact_test.go:353 | TestProjectProgressStoreAuthorization | residency,hydration,journal | fixture | 2/14/2/2 | -/-
project_progress_full_write_test.go:13 | TestProjectProgressFullIssueWriteReadBudget | residency,hydration,journal | selector | 2/7/-/- | -/-
project_progress_full_write_test.go:127 | TestProjectProgressFullWriteRechecksUnrelatedHistory | residency,hydration,journal | selector | 3/6/-/- | -/-
project_progress_label_activity_test.go:13 | TestProjectProgressRebuildReadsLabelDeltaActivity | residency,hydration | selector | 3/12/-/- | 3.42/-
project_progress_stream_test.go:370 | TestProjectProgressLegacyDifferential | residency,hydration,journal | comparison,reload,selector | 2/11/4/4 | 6.75/5.76
project_progress_stream_test.go:418 | TestProjectProgressBodyWorkBound | residency,hydration,journal | selector | 2/12/3/3 | 82.74/5.5
project_query_cache_test.go:56 | TestProjectQueryCacheDifferential | residency,hydration | comparison,fixture | 2/7/2/2 | 3.66/0.82
project_query_cache_test.go:168 | TestProjectQueryCacheReadGuards | residency,hydration | fixture | 2/12/3/3 | 4.14/0.53
project_templates_test.go:18 | TestProjectTemplateInstalledWireRead | residency | selector | 1/3/3/3 | 7.25/0.9
project_templates_test.go:124 | TestProjectTemplateAdmission | residency | selector | 1/6/4/4 | 3.01/0.49
project_templates_test.go:169 | TestProjectTemplateBootstrapErrorBoundary | residency | selector | 2/7/1/1 | 3.3/0.49
project_templates_test.go:199 | TestProjectTemplateContentValidation | residency | selector | 2/4/4/4 | 14.54/0.92
project_templates_test.go:238 | TestProjectTemplateLogicalWorkspace | residency | selector | 1/12/3/3 | 3.05/0.26
project_templates_test.go:281 | TestProjectTemplateLifecycleOracle | residency | selector | 1/2/3/3 | 3.08/0.5
project_visibility_test.go:210 | TestProjectVisibilityWarmReloadBound | residency,hydration,journal,full | reload,selector | 1/2/4/4 | 23.47/1.24
projection_scalar_test.go:10 | TestProjectionScalarAdmission | residency,hydration,journal | selector | 1/12/1/1 | 4.21/1.16
projection_test.go:13 | TestInstalledProjectionPermissionMatrix | residency,hydration,journal | selector | 2/11/4/4 | 7.6/1.93
publication_admission_test.go:55 | TestPublicationActualAdmission | residency,hydration,journal | reload,fixture | 3/4/4/4 | 7.83/2.24
publication_admission_test.go:161 | TestPublicationAdmissionFailureOwnership | residency,hydration,journal | fixture | 3/6/2/2 | 25.81/2.78
publication_admission_test.go:289 | TestPublicationPredecodeAdmission | residency,hydration,journal | fixture | 2/8/2/2 | 3.81/1.16
publication_admission_test.go:355 | TestPublicationInvalidUTF8DirectoryAdmission | residency,hydration,journal | fixture | 1/8/1/1 | 4.61/1.14
publication_admission_test.go:418 | TestPublicationLegacyInlineTeams | residency,hydration,journal | fixture | 2/7/2/2 | 12.7/3.33
publication_test.go:13 | TestAggregateLateCancellationRetainsPublicationWork | residency,hydration,journal | selector | 2/7/2/2 | 4.33/0.44
pulse_feed_test.go:13 | TestPulseFeedIndexOrdersRecentAndPopularAndRebuildsAfterWrites | residency | selector | 1/3/-/- | 3.82/-
pulse_index_test.go:16 | TestPulseIndexCacheRebuildsOnlyOnUpdateChanges | residency | selector | 2/4/-/- | 4.1/-
pulse_prune_test.go:12 | TestPulsePruneRegistryDifferential | inspect fixture | comparison | 2/12/3/3 | 0.02/0
pulse_summary_write_test.go:236 | TestScalePulseSummaryWriterDifferential | residency,hydration,journal | comparison,selector | 1/8/2/2 | 28.8/2.16
pulse_summary_write_test.go:352 | TestScalePulseSummaryWriterRollbackRetryAndPublication | residency,hydration,journal | selector | 1/13/4/4 | 7.55/0.62
pulse_summary_write_test.go:426 | TestScalePulseSummaryWriterLargeCursorAndPeerNoop | residency,hydration,journal | selector | 1/4/3/3 | 25.47/6.61
pulse_summary_write_test.go:498 | TestScalePulseSummaryWriterInputAndCancellationBounds | residency,hydration,journal | selector | 3/13/3/3 | 7.13/0.62
purge_test.go:28 | TestPurgeMeasurement | residency,hydration | selector | 2/11/3/3 | 6.47/0.43
purge_test.go:61 | TestPurgeLifecycleDifferential | residency,hydration | comparison,modes,selector | 1/1/2/2 | 30.44/3.46
purge_test.go:252 | TestPurgeMissingAndCancellation | residency,hydration | selector | 2/10/1/1 | 4.2/0.52
read_leaves_test.go:46 | TestSharedIssueSourcesAndLargeOwnership | residency,hydration,journal | reload,selector | 1/14/3/3 | 77.87/6.21
read_leaves_test.go:163 | TestFacetVisitorCancellationAndRelease | residency,hydration | selector | 3/10/1/1 | 3.2/0.65
read_leaves_test.go:199 | TestSharedIssueCancellationStages | residency,hydration | selector | 1/2/1/1 | 4.64/0.31
read_leaves_test.go:267 | TestFacetNativeFirstParentPermissions | residency,hydration | selector | 2/11/1/1 | 5.57/0.77
read_leaves_test.go:312 | TestFacetNativeAuthorityLargePopulation | residency,hydration | selector | 1/3/2/2 | 7.65/1.26
read_leaves_test.go:397 | TestFacetDeleteFuncOrderOrphansAndLabelNames | residency,hydration | selector | 3/13/4/4 | 12.18/1.88
read_snapshot_test.go:11 | TestWorkspaceReadKeepsOutlineAndBodiesConsistent | residency | selector | 3/13/-/- | 2.96/-
read_window_test.go:17 | TestScopedReadWindows | residency,hydration,journal | fixture | 1/4/4/4 | 31.15/-
read_window_test.go:112 | TestCollectionReadReleasesWindows | residency,hydration,journal | fixture | 1/13/1/1 | 4.06/-
readers_test.go:45 | TestWebhookCredentials | residency,hydration,journal | selector | 1/6/1/1 | 5.83/0.67
readers_test.go:150 | TestTeamResourceVisitors | residency,hydration,journal | selector | 1/14/3/3 | 12.55/2.96
readers_test.go:338 | TestTeamResourceTypedDefaults | residency,hydration,journal | selector | 1/3/3/3 | 2.8/0.77
realtime_record_header_test.go:238 | TestRealtimeRecordWarmReloadBoundedBodies | residency,hydration | reload,selector | 3/5/1/1 | 9.32/1.19
record_capture_mysql_test.go:56 | TestRecordCaptureConcurrentWritersInCursorOrder | residency,hydration,journal | selector | 1/11/-/- | -/- | mysql-capture
record_capture_mysql_test.go:216 | TestRecordCaptureRollbackLeavesNoJournal | journal | selector | 3/11/-/- | -/- | mysql-capture
record_capture_mysql_test.go:419 | TestRecordCaptureRestrictedStartup | journal | selector | 1/4/-/- | 0/- | mysql-capture
record_capture_mysql_test.go:470 | TestRecordCaptureTriggerMigrationAndRollback | residency,journal | selector | 1/10/-/- | -/- | mysql-capture
record_reads_test.go:24 | TestScaleRecordPermissionDifferential | residency,catalog | comparison,selector | 3/1/3/3 | 8.99/1.32
record_selection_test.go:14 | TestScaleSelectedWritesPreserveOmittedRecordsAndOrder | residency,hydration,record | selector | 2/14/4/4 | 4.31/0.61
record_selection_test.go:74 | TestScaleDirectoryBodyGrowthDoesNotIncreaseAllocations | residency,hydration | selector | 3/5/3/3 | 6.86/0.75
record_selection_test.go:128 | TestScaleDifferentialOracleChecksSideEffects | inspect fixture | comparison | 3/2/1/1 | 0.02/0
record_selection_test.go:150 | TestScaleStaleReferencesAndAmbiguousRecordsKeepCanonicalInput | hydration | selector | 2/14/2/2 | 0/0
record_selection_test.go:169 | TestScaleCanonicalReadDoesNotDecodeOtherPayloads | residency,hydration | selector | 2/3/3/3 | 4.62/0.63
record_selection_test.go:192 | TestScaleOracleKeepsCanonicalActorRefreshOrdering | hydration,record | selector | 1/13/2/2 | 0.01/0
record_verify_test.go:16 | TestScaleOracleResetsCapturesAndKeepsPayloadAliases | hydration,narrow | selector | 2/14/1/1 | 0.01/0
record_verify_test.go:45 | TestScaleOracleDetectsMissingInputsAndPreviousValues | hydration | selector | 1/9/1/1 | 0.02/0
record_verify_test.go:95 | TestScaleRecordInputsPreserveOwnedAttribution | narrow | selector | 2/5/4/4 | 0/0
record_verify_test.go:138 | TestScaleRecordReloadScopeIsolation | hydration | selector | 3/9/1/1 | 7.48/0.36
recurrence_normalization_read_test.go:95 | TestRecurringNormalizationWarmReload | residency,hydration | selector | 2/8/1/1 | 3.67/0.68
recurrence_normalization_read_test.go:175 | TestRecurringNormalizationFirstPage | residency,hydration | selector | 3/1/1/1 | 6.03/0.54
recurrence_normalization_read_test.go:216 | TestRecurringNormalizationTimezoneSources | residency,hydration | selector | 2/10/3/3 | 3.92/0.55
recurrence_normalization_read_test.go:273 | TestRecurringNormalizationCancellationAdmission | residency,hydration | selector | 1/14/4/4 | 4.58/0.69
recurrence_normalization_read_test.go:375 | TestRecurringNormalizationBodyIndependent | residency,hydration | selector | 3/1/4/4 | 4.62/0.54
recurrence_normalization_read_test.go:424 | TestRecurringNormalizationIDSnapshot | residency,hydration | selector | 3/5/2/2 | 2.88/0.54
recurrence_normalization_read_test.go:459 | TestRecurringNormalizationStaleCallerSnapshot | residency,hydration | selector | 2/12/2/2 | 4.52/0.55
recurrence_normalization_read_test.go:500 | TestRecurringNormalizationIndexLimit | residency,hydration | selector | 3/3/3/3 | 38.74/0.47
reference_refresh_test.go:14 | TestAggregateUnselectedReferenceRefresh | residency,hydration,journal | modes,selector | 2/1/1/1 | 7.18/0.84
release_keys_test.go:15 | TestReleaseKeyScalars | residency,hydration,journal | selector | 1/8/2/2 | 5.18/1.17
reload_admission_test.go:71 | TestReloadActualPolicyWarmStaleCancellation | residency,hydration,journal | fixture | 1/3/3/3 | 4.06/0.95
reload_admission_test.go:172 | TestReloadLargePolicyRefusesBeforeDecode | residency,hydration,journal | selector | 3/9/1/1 | 15.79/1.62
reload_admission_test.go:260 | TestReloadLargeNormalizationBase | residency,hydration,journal | fixture | 3/13/2/2 | 4.14/1.11
reload_admission_test.go:292 | TestReloadPolicyOnlyProbeKeepsLiteralAdmission | residency | selector | 3/14/3/3 | 3.72/0.63
residency_test.go:19 | TestScaleBoundedActivationFailsBeforeOpeningDatabase | residency,hydration | selector | 3/7/2/2 | 0/0.02
residency_test.go:44 | TestScaleResidentRecoveryKeepsPolicyAndEvictsRecords | residency,hydration | selector | 1/7/4/4 | 11.97/1.06
residency_test.go:132 | TestScaleResidentRecoveryRejectsUnknownFieldsAndPreservesInstalledCopy | residency | selector | 2/5/2/2 | 3.7/0.48
residency_test.go:163 | TestScalePolicyBudgetIsSharedAcrossWorkspaces | residency | selector | 1/2/3/3 | 4.45/0.58
residency_test.go:195 | TestScaleRecoveryRejectsCanonicalFieldsOutsideManifest | residency,journal | selector | 2/13/2/2 | 2.35/0.47
residency_test.go:222 | TestScaleRecoveryRejectsUnknownPolicySetting | residency,journal | selector | 3/3/4/4 | 2.42/0.44
residency_test.go:241 | TestScalePolicyCopiesDoNotReplaceCanonicalDetails | residency | selector | 3/5/3/3 | 4.28/0.51
residency_test.go:305 | TestScaleResidentBackfillCoverageRejectsOldWriterGaps | residency,journal | selector | 3/14/1/1 | 3.97/0.42
resident_bounds_test.go:37 | TestResidentBoundsOversizedKeyNoTransfer | residency,hydration,journal | fixture | 1/1/3/3 | 2.38/0.27
resident_bounds_test.go:86 | TestResidentBoundsAcceptedKeysAndPoolOne | residency,hydration,journal | fixture | 3/1/2/2 | 2.28/0.56
resident_bounds_test.go:134 | TestResidentBoundsPhysicalKeyAliasesFailClosed | residency,hydration,journal | fixture | 3/11/4/4 | 2.08/0.55
resident_bounds_test.go:167 | TestResidentBoundsRootTextBytes | residency,hydration,journal | fixture | 2/4/3/3 | 2.37/0.56
resident_bounds_test.go:227 | TestResidentBoundsCancelledNoSQL | hydration | selector | 3/9/3/3 | 0/0
resident_detail_read_test.go:15 | TestResidentDetailReaders | residency,hydration,journal | fixture | 3/3/-/- | 6.13/-
resident_image_verdict_test.go:100 | TestResidentImageOversizeVerdict | residency,hydration,journal | fixture | 3/3/3/3 | -/-
resident_image_verdict_test.go:187 | TestResidentImageSharedBuild | residency,hydration,journal | fixture | 3/2/4/4 | -/-
resident_image_verdict_test.go:261 | TestResidentImageProjectHistoryOversize | residency,hydration,journal | fixture | 1/8/2/2 | -/-
resident_order_test.go:12 | TestResidentPolicyOrderCanonical | residency,hydration | selector | 2/5/4/4 | 4.23/0.56
resident_prefix_order_test.go:13 | TestResidentPolicyOrderInlinePrefix | residency,hydration | selector | 1/3/4/4 | 4.28/0.25
resident_project_write_test.go:10 | TestResidentScopedProjectPreparation | residency,hydration,journal | fixture | 2/12/-/- | 6.58/-
resident_scanner_test.go:53 | TestResidentScannerMixedStorageOracle | residency,hydration,journal | fixture | 2/4/4/4 | 3.82/0.33
resident_scanner_test.go:154 | TestResidentScannerUnicodeBudgetAndCancellation | residency,hydration,journal | fixture | 2/1/4/4 | 2.07/0.53
resolved_test.go:15 | TestResolvedReferenceDifferential | residency,hydration,journal | comparison,modes,selector | 2/11/3/3 | 8.98/1.77
resolved_test.go:118 | TestResolvedRejectsAndDispatch | residency,hydration | selector | 3/2/1/1 | 3.7/0.55
resource_adapter_test.go:22 | TestScaleResourceReadMetadataAdapter | residency,hydration,journal | selector | 2/2/3/3 | 4.58/0.47
resource_authorization_test.go:17 | TestResourceAuthorizationDifferential | residency,hydration,journal | comparison,selector | 3/10/2/2 | 42.81/11.17
resource_authorization_test.go:176 | TestResourceAuthorizationNativeDuplicates | residency,hydration,journal | selector | 1/2/1/1 | 2.43/0.51
resource_authorization_test.go:220 | TestCanonicalHeadersAndLargeOwnership | residency,hydration,journal | selector | 3/2/3/3 | 3.68/0.72
resource_authorization_test.go:300 | TestResourceAuthorizationReleaseAndAuthority | residency,hydration,journal | selector | 1/8/4/4 | 11.27/1.58
resource_authorization_test.go:370 | TestResourceAuthorizationBorrowedSnapshot | residency,hydration,journal | selector | 2/7/4/4 | 5.69/1.29
resource_directory_read_test.go:68 | TestScaleResourceDirectorySourcesAndOwnership | residency,hydration,journal | comparison,selector | 1/6/3/3 | 5.03/1.19
resource_directory_read_test.go:173 | TestScaleResourceDirectoryBodyGrowthAndFailure | residency,hydration,journal | selector | 1/5/4/4 | 3.31/0.45
resource_directory_read_test.go:240 | TestScaleResourceDirectorySnapshotAuthorityAndAdmission | residency,hydration,journal | selector | 2/1/2/2 | 3.83/1.01
resource_directory_read_test.go:324 | TestScaleResourceDirectoryFilterActorAndSearchOwnership | residency,hydration,journal | selector | 1/13/4/4 | 3.19/0.79
resource_directory_read_test.go:383 | TestScaleResourceDirectoryProjectedHandoff | residency,hydration,journal | selector | 3/14/3/3 | 3.84/0.82
resource_directory_read_test.go:424 | TestScaleResourceDirectoryTrustedSource | residency,hydration,journal | selector | 3/5/1/1 | 3.54/0.79
resource_directory_read_test.go:464 | TestScaleResourceDirectoryMemoSourcePrecedence | residency,hydration,journal | selector | 1/10/1/1 | 3.57/0.75
resource_directory_read_test.go:555 | TestScaleResourceDirectoryMemoAuthorityBoundaries | residency,hydration,journal | selector | 1/1/4/4 | 15.83/1.55
resource_inline_test.go:17 | TestResourceReadInlineCollections | residency,hydration,journal | selector | 3/2/2/2 | 86.51/-
resource_read_test.go:17 | TestScaleResourceReadDifferential | residency,hydration,journal | comparison,selector | 2/12/4/4 | 145.52/31.71
resource_read_test.go:143 | TestScaleResourceReadLargeOwnershipAndErrors | residency,hydration,journal | selector | 3/12/3/3 | 20.49/1.84
resource_read_test.go:219 | TestScaleResourceReadInheritedSnapshotPoolOne | residency,hydration,journal | fixture | 2/5/4/4 | 5.14/0.63
resource_read_test.go:281 | TestScaleResourceReadNativeWireTarget | residency,hydration | selector | 1/6/2/2 | 4.31/0.27
resource_read_test.go:324 | TestScaleResourceReadRevokedAuthority | residency,hydration,journal | selector | 3/13/4/4 | 3.55/0.76
resource_read_test.go:367 | TestScaleResourceReadUnrelatedCountBound | residency,hydration,journal | selector | 2/5/4/4 | 17.23/2.68
resource_read_test.go:471 | TestScaleResourceReadNativeDuplicateReferences | residency,hydration,journal | selector | 1/5/4/4 | 3.75/0.73
resource_reads_test.go:14 | TestScaleCanonicalDirectoryAndCursorBindings | hydration | selector | 2/12/4/4 | 14.09/0.77
resource_relation_read_test.go:176 | TestScaleResourceRelationWarmReloadBodyBound | residency,hydration,journal | reload,selector | 1/5/4/4 | 26.32/2.18
resource_relation_read_test.go:254 | TestScaleResourceRelationBorrowedSQLPoolOne | residency,hydration,journal | selector | 2/11/2/2 | 4.33/0.5
resource_slug_test.go:15 | TestResourceSlugWarmColdBeforeImage | residency,hydration | selector | 3/11/1/1 | 3.41/0.25
resource_window_read_test.go:191 | TestWindowNativeSourceAndPayload | residency,hydration,journal | selector | 3/4/2/2 | 4.51/1.02
resource_window_read_test.go:311 | TestWindowBodyBoundAndCanonical | residency,hydration,journal | selector | 1/12/4/4 | 11.75/2.74
resource_window_read_test.go:384 | TestWindowPermissionDifferential | residency,hydration,journal | comparison,selector | 1/2/3/3 | 19.56/2.54
resource_window_read_test.go:571 | TestWindowCancellationBudgetAndRevision | residency,hydration,journal | selector | 3/3/2/2 | 4.27/0.7
resource_window_read_test.go:651 | TestWindowCanonicalKeyTransferGuard | residency,hydration,journal | selector | 3/11/4/4 | 4.13/0.71
retained_upload_read_test.go:46 | TestRetainedUploadNativeDifferential | inspect fixture | comparison | 1/2/1/1 | 0.04/0.01
retained_upload_read_test.go:120 | TestRetainedUploadWarmReloadBound | residency,hydration,journal | reload,selector | 2/10/1/1 | 14.12/2.73
retry_adversaries_test.go:183 | TestSharedRetryFramingAdversaries | residency,hydration,journal,narrow | modes,reload,selector | 3/10/2/2 | 315.11/84.99
retry_test.go:21 | TestRetryAndMergedInstallDifferential | residency,hydration,journal | comparison,modes,selector | 2/14/4/4 | 31.71/9.45
review_reference_test.go:14 | TestScaleHotReviewReferenceInstalled | residency,hydration,journal | selector | 1/12/2/2 | 5.62/0.99
review_sources_test.go:10 | TestReviewSourceTrustedMutationHold | residency,hydration | selector | 2/6/4/4 | 3.18/0.66
scale_activate_a_flags_test.go:8 | TestScaleActivateAIndexedReadsDefault | sync | selector | 1/13/-/- | 0/-
scale_activate_b1_journal_test.go:12 | TestScaleActivateB1PointCommitMatchesGeneric | journal | selector | 1/6/4/4 | 3.42/1.99 | mysql-capture
scale_activate_b1_journal_test.go:120 | TestScaleActivateB1PointCommitUsesIndexes | journal | selector | 1/2/4/4 | 6.51/0.35 | mysql-capture
scale_activate_b1_readiness_test.go:8 | TestScaleActivateB1UnreadyEpochsFallBack | journal | selector | 2/14/1/1 | 0/0
scale_key_leak_test.go:10 | TestScaleCredentialReadDetectsMetadataDrift | residency,journal | selector | 1/8/1/1 | 3.04/2.56
scim_teams_test.go:19 | TestNativeSCIMTeamRead | residency,hydration | selector | 2/2/2/2 | 9.1/1.37
scoped_access_test.go:18 | TestScaleScopedMetadataLegacyBranch | residency,hydration | selector | 1/4/3/3 | 3.25/0.24
scoped_access_test.go:46 | TestScaleScopedMetadataWritesMatchCanonicalHooks | residency,hydration,journal | selector | 2/9/3/3 | 4.8/0.46
scoped_access_test.go:142 | TestScaleScopedMetadataCompleteFieldAndPolicy | residency,hydration,journal | selector | 3/3/4/4 | 3.25/0.86
scoped_access_test.go:206 | TestScaleScopedMetadataScanBoundsAndCancellation | residency,hydration | selector | 2/12/2/2 | 4.61/0.39
scoped_identity_test.go:16 | TestScopedIdentityMissingInstalledKeyAvoidsSQL | residency,hydration | selector | 2/8/4/4 | 3.72/0.5
scoped_identity_test.go:74 | TestScopedIdentityExactDefaultAndOffBranch | residency,hydration | selector | 3/6/3/3 | 2.71/0.5
scoped_identity_test.go:112 | TestScopedIdentityNULPhysicalWorkspace | residency,hydration | selector | 3/6/3/3 | 4.1/0.48
scoped_identity_test.go:152 | TestScopedIdentityRejectsAliasesWithoutDatabase | hydration | selector | 2/6/1/1 | 0/0
search_document_upsert_test.go:22 | TestSearchDocumentsStayFindableAfterRewrites | residency,hydration,journal | selector | 1/14/3/3 | 3.19/1.01
search_key_budget_test.go:78 | TestSearchKeyBoundDifferential | residency,hydration,journal | comparison,fixture | 3/1/1/1 | 14.35/4.7
search_key_budget_test.go:185 | TestSearchKeyBoundBudget | residency,hydration,journal | fixture | 1/12/3/3 | 6.6/0.68
search_metadata_cache_test.go:15 | TestMetadataSearchCacheRetiresOnIndexOnlyRepair | residency,journal | selector | 3/5/-/- | 2.4/-
search_metadata_integration_test.go:99 | TestExternalMetadataSearchCacheDifferential | residency,hydration,journal | comparison,selector | -/-/-/- | -/- | build tag integration
search_metadata_test.go:316 | TestMetadataSearchProjectionDifferential | residency,hydration,journal | comparison,selector | 2/4/-/- | 43.03/-
search_search_test.go:17 | TestIssueSearchMigrationDifferential | residency,hydration,journal | comparison,selector | 3/14/3/3 | 39.97/4.13
search_test.go:16 | TestNativeSearchRepairDifferential | residency,hydration | comparison,selector | 2/4/4/4 | 18.74/2.91
selected_test_view_test.go:33 | TestSelectedTestViewIsolatesMalformedWorkspace | residency,hydration | selector | 3/11/4/4 | 3.64/0.3
selected_test_view_test.go:106 | TestSelectedTestViewDefaultsViewerAndExactKeys | residency,hydration | selector | 3/8/3/3 | 4.55/0.3
selected_test_view_test.go:173 | TestSelectedTestViewPhysicalNULAndPoolOne | residency,hydration | selector | 3/8/4/4 | 4.39/0.51
session_touch_test.go:175 | TestScaleSQLCounterPreservesPoolCapacity | journal | fixture | 1/9/2/2 | 1.39/1.62
session_touch_test.go:196 | TestScaleSessionTouchMeasurement | journal | fixture | 3/13/4/4 | 3.79/1.15
session_touch_test.go:297 | TestScaleSessionTouchWritesAndFailures | journal | fixture | 1/4/1/1 | 2.04/0.18
session_touch_test.go:344 | TestScaleSessionAuthenticationStaysLive | journal | fixture | 2/1/4/4 | 8.63/0.64
session_touch_test.go:449 | TestScaleSessionTouchReplicaCAS | journal | fixture | 3/9/2/2 | 2.17/0.19
session_touch_test.go:487 | TestScaleSessionTouchLegacyReplicaAndDeletion | journal | fixture | 3/10/4/4 | 2.04/0.22
session_touch_test.go:516 | TestScaleSessionTouchSustainedWriteRate | journal | fixture | 1/1/4/4 | 87.92/58.04
settings_test.go:12 | TestSettingsPropertiesDifferential | residency,hydration | comparison,selector | 2/7/2/2 | 4.88/0.64
settings_test.go:91 | TestSettingsPropertiesSelection | hydration | selector | 3/10/2/2 | 0/0
skeletal_read_test.go:17 | TestLegacyReadsAnswerTheInstalledImage | residency,hydration,journal | fixture | 3/7/4/4 | 4.62/-
slack_notification_read_test.go:251 | TestScaleSlackNotificationWarmReloadAndGenerations | residency,hydration | reload,selector | 1/3/3/3 | 16.36/1.64
snapshot_access_retry_test.go:20 | TestSnapshotRetriesChangedAccessMetadata | residency,hydration,journal | comparison,selector | 2/14/2/2 | 17.49/-
snapshot_buffers_test.go:13 | TestScaleSnapshotBuffersPreserveIsolation | hydration | selector | 1/4/3/3 | 0.15/0.01
snapshot_buffers_test.go:73 | TestScaleSnapshotBuffersConcurrentLifetimes | hydration | selector | 2/2/2/2 | 0.1/0.01
snapshot_buffers_test.go:91 | TestScaleSnapshotReuseExplicitOff | hydration | selector | 1/13/2/2 | 0/-
snapshot_buffers_test.go:100 | TestScaleSnapshotScopedReadsRemainOwned | hydration | selector | 2/1/1/1 | 0.06/0.01
snapshot_read_test.go:108 | TestSnapshotNativeWarmReloadBodyGrowth | residency,hydration,journal | reload,selector | 2/4/1/1 | 22.38/4.57
snapshot_read_test.go:207 | TestSnapshotPrincipalDifferential | residency,hydration,journal | comparison,reload,selector | 2/4/2/2 | 9.24/2.15
snapshot_read_test.go:374 | TestSnapshotStampPinAndOwnership | residency,hydration,journal | selector | 2/3/1/1 | 4.45/1.32
snapshot_read_test.go:488 | TestSnapshotBudgetCancellationAndVersionPreflight | residency,hydration,journal | selector | 2/13/3/3 | 21.05/4.62
spool_directory_test.go:60 | TestMetadataSpoolShutdownRemovesInstalledFiles | residency,hydration,journal | fixture | 2/1/-/- | 4.34/- | build tag unix
sql_stage_accounting_test.go:114 | TestSQLStageLegacyBudgetBoundaries | residency,journal | selector | 2/7/4/4 | 3.39/0.29
sql_stage_accounting_test.go:150 | TestSQLStageRejectsAccountingForgery | residency,journal | selector | 1/11/1/1 | 2.62/0.23
sql_stage_accounting_test.go:233 | TestSQLStageLargeDeclaredBytesUseTransactionBudget | residency,journal | selector | 2/4/4/4 | 2.3/0.23
sql_stage_accounting_test.go:256 | TestSQLStageCanonicalChargeMatchesLiteral | residency,journal | comparison,selector | 1/9/4/4 | 2.13/0.43
sql_stage_accounting_test.go:337 | TestSQLStageRootBudgetBoundaries | residency,journal | selector | 1/5/4/4 | 2.28/0.5
sql_stage_test.go:11 | TestSQLStageMigration | residency | selector | 3/11/2/2 | 2.98/0.44
sql_stage_test.go:125 | TestSQLStageScopedWritesAndCommit | residency | selector | 3/5/2/2 | 3.46/2.53
sql_stage_test.go:199 | TestSQLStageCancellationAndRollback | residency | selector | 1/4/3/3 | 3.39/0.23
sql_stage_test.go:244 | TestSQLStageOpenCommitRefused | residency | selector | 3/3/1/1 | 2.65/0.65
sqlite_snapshot_pool_test.go:23 | TestSQLiteSnapshotPool | residency,hydration,journal,pool | selector | 2/3/1/1 | 4.34/-
sqlite_snapshot_pool_test.go:169 | TestSQLiteSearchReadsUseWAL | residency,pool | selector | 1/4/-/- | -/-
staged_write_measure_test.go:14 | TestScaleStagedWriteLargeRow | residency | selector | 1/13/4/4 | 4.57/-
startup_source_test.go:13 | TestStartupMigrationInstalledSource | residency,hydration | selector | 1/3/1/1 | 3.86/0.5
stored_time_order_test.go:19 | TestStoredTimestampMigrationAndOrder | residency,journal | selector | 3/14/-/- | 4.36/-
stored_workspace_test.go:12 | TestStoredWorkspaceResidentBoundary | residency,hydration,journal | selector | 2/13/3/3 | 12.74/0.79
string_encoding_test.go:36 | TestStringEncodingDifferential | inspect fixture | comparison | 2/10/3/3 | 1.13/0.04
sync_requests_test.go:15 | TestTypedSyncRequestVisitor | residency,hydration,journal | comparison,selector | 1/9/3/3 | 12.23/4.34
sync_requests_test.go:139 | TestSyncRequestSnapshot | residency,hydration | selector | 1/5/3/3 | 4.53/1.8
team_membership_origin_test.go:149 | TestTeamMemberCleanupWithBoundedMetadata | residency,hydration,journal | selector | 2/2/-/- | 5.12/-
team_mutation_copy_on_write_test.go:46 | TestTeamMutationLeavesHeldSnapshotUntouched | residency | selector | 3/7/-/- | 24.92/-
team_mutation_copy_on_write_test.go:140 | TestTeamCreateRollbackRacesMembershipReaders | residency | selector | 1/12/-/- | 3.15/-
team_mutation_test.go:175 | TestScopedTeamSettingsPatchRollbackPreservesCycleSettings | residency | selector | 2/13/-/- | -/-
team_mutation_test.go:435 | TestTeamCreateAllocsDoNotScaleWithTeamCount | residency | selector | 3/6/-/- | 152.7/-
team_mutation_test.go:551 | TestOrgTeamImportStaysFastWithLargeCatalog | residency | selector | 1/13/-/- | 8.71/-
team_policy_native_test.go:17 | TestTeamPolicyNativeTypedFallback | residency,hydration | selector | 1/3/1/1 | 12.89/2.87
team_policy_native_test.go:73 | TestTeamPolicyNativeOwnedEncoding | residency,hydration | selector | 3/12/2/2 | 3.8/0.51
team_policy_native_test.go:122 | TestTeamPolicyNativePreservesInstalledRecovery | residency,hydration | selector | 3/3/4/4 | 3.5/0.52
team_policy_native_test.go:178 | TestTeamPolicyNativeSingleConnectionSnapshot | residency,hydration | selector | 1/3/4/4 | 3.12/0.56
team_policy_native_test.go:227 | TestTeamPolicyNativePagesUsePerPageBudget | residency,hydration | selector | 1/5/-/- | 41.55/-
team_policy_order_test.go:16 | TestTeamPolicyPhysicalKeyOrderDifferential | residency,hydration,journal | comparison,selector | 1/9/4/4 | 2.79/0.47
team_policy_order_test.go:160 | TestTeamPolicyNamespacePredicateDifferential | residency,hydration | comparison,selector | 1/8/1/1 | -/0.51
team_policy_physical_keys_test.go:11 | TestScaleTeamPolicyPhysicalKeys | residency,hydration | selector | 2/9/1/1 | 3.53/0.25
team_policy_transport_test.go:119 | TestTeamPolicySmallRowTransport | residency,hydration | selector | 1/4/1/1 | 6.82/0.33
team_projection_test.go:209 | TestTeamProjectionCanonicalReader | residency,hydration | selector | 1/13/3/3 | 7.48/0.96
team_projection_test.go:265 | TestTeamProjectionOrdinaryTyped | residency,hydration | selector | 1/10/2/2 | 4.35/0.66
team_read_test.go:44 | TestTeamNativeReads | residency,hydration,journal | selector | 1/4/3/3 | 9.38/1.86
team_resource_read_test.go:41 | TestOwnedNativeInlineResources | residency,hydration,journal,full | selector | 1/9/2/2 | 12.93/6.11
team_visibility_index_test.go:133 | TestTeamVisibilityIndexDifferential | inspect fixture | comparison | 3/12/4/4 | -/-
telemetry_test.go:12 | TestScaleAPIKeyTelemetryDifferential | residency | comparison,selector | 3/6/3/3 | 3.05/0.3
thread_writer_test.go:56 | TestThreadWriterDifferential | residency,hydration,journal,narrow | comparison,modes,reload,selector | 2/5/4/4 | 175.73/35.85
thread_writer_test.go:209 | TestThreadWriterRejectsOtherEdits | residency,hydration,journal,narrow | selector | 2/6/2/2 | 68.6/15.01
timestamp_inputs_test.go:65 | TestTimestampInputsProducerAndNativeIdentity | residency,hydration,journal | fixture | 2/6/3/3 | 3.15/0.39
timestamp_inputs_test.go:121 | TestTimestampInputsKeepColdRegistryOrder | residency,hydration,journal | fixture | 3/5/1/1 | 3.91/0.45
timestamp_inputs_test.go:188 | TestTimestampInputsRetryLimitAndFailureCleanup | residency,hydration,journal | fixture | 3/11/1/1 | 3.35/0.38
timestamp_inputs_test.go:232 | TestTimestampInputsForeignConcurrentAndCancellation | residency,hydration,journal | fixture | 3/7/2/2 | 3.78/0.9
timestamp_inputs_test.go:284 | TestTimestampInputsOpaqueNativeRejectedBeforeCommit | residency,hydration,journal | fixture | 2/12/4/4 | 3.17/0.77
transform_timestamp_inputs_test.go:24 | TestTransformTimestampInputsNativeIdentity | residency,hydration,journal | fixture | 2/4/3/3 | 3.12/0.49
transform_timestamp_inputs_test.go:117 | TestTransformTimestampInputsScopeAndOpaqueGuards | residency,hydration,journal | fixture | 2/5/4/4 | 3.37/0.48
transform_timestamp_inputs_test.go:190 | TestTransformTimestampInputsClearedRegistries | residency,hydration,journal | fixture | 1/8/1/1 | 3.59/0.77
triage_materialization_test.go:111 | TestIssueSuggestionTransitionBatchesRowsAndJournal | residency,hydration,journal | selector | 1/2/-/- | 4.51/-
triage_materialization_test.go:324 | TestIssueSuggestionBatchedWritesMoveTheMetadataRevision | journal | selector | 1/9/-/- | 8.05/-
unavailable_write_test.go:13 | TestLogicalWriteRejectsNewUnavailableBeforeCommit | residency,hydration,journal | selector | 2/11/3/3 | 12.26/3.16
update_parent_dialect_test.go:15 | TestParentNativeNULDifferential | residency,hydration,journal | comparison,fixture | 3/9/2/2 | 79.74/267.53
update_parent_test.go:151 | TestProjectUpdateParentMapDifferential | residency,hydration,journal | comparison,fixture | 3/13/4/4 | 344.94/184.9
update_parent_test.go:155 | TestProjectUpdateParentMapCanonicalDifferential | residency,hydration,journal | comparison,fixture | 3/13/3/3 | 322.3/152.36
update_parent_test.go:268 | TestParentMapCancellationAndRelease | residency,hydration,journal | fixture | 1/8/4/4 | 3.99/1.78
update_parent_test.go:324 | TestParentHashArrayErrorDifferential | residency,hydration,journal | comparison,modes,fixture | 3/5/1/1 | 19.48/3.44
update_parent_test.go:381 | TestParentMapClosedEligibility | residency,hydration,journal | fixture | 3/11/3/3 | 3.42/0.83
update_stream_test.go:135 | TestProjectUpdateStreamDifferential | residency,hydration,journal | comparison,reload,selector | 1/10/4/4 | 160.12/116.53
verify_comparison_test.go:9 | TestScaleEqualCollectionsKeepGeneratedReferenceBindings | hydration,record | selector | 3/4/4/4 | 0.04/0.01
visibility_keys_test.go:17 | TestVisibilityKeysDifferential | residency,hydration,journal | comparison,selector | 2/1/3/3 | 22.85/1.92
visibility_keys_test.go:344 | TestVisibilityKeysBoundsAndRecovery | residency,hydration,journal | selector | 1/9/3/3 | 4.48/0.72
web_history_test.go:17 | TestHistoryPayloadDifferential | inspect fixture | comparison | 3/8/3/3 | 1.88/0.06
web_history_test.go:124 | TestHistoryDatabaseDifferential | residency,hydration,journal | comparison,selector | 1/9/1/1 | 6.05/1.7
webhook_disable_write_test.go:60 | TestScaleWebhookDisableWriteDifferential | residency,hydration | comparison,modes,reload,selector | 1/14/2/2 | 5.67/0.79
webhook_disable_write_test.go:212 | TestScaleWebhookDisableWriteRollbackAndExactlyOnce | residency,hydration | selector | 2/10/3/3 | 3.46/0.65
webhook_disable_write_test.go:296 | TestScaleWebhookDisableWriteInlineNative | residency,hydration,full | modes,reload,selector | 3/11/1/1 | 4.84/1.02
webhook_disable_write_test.go:402 | TestScaleWebhookDisableWriteBodyBound | residency,hydration | reload,selector | 1/11/4/4 | 14.24/0.82
webhook_failure_write_test.go:82 | TestScaleWebhookFailureWriteDifferential | residency,hydration | comparison,modes,reload,selector | 2/4/1/1 | 10.66/1.18
webhook_failure_write_test.go:200 | TestScaleWebhookFailureWriteInlineDuplicates | residency,hydration | modes,reload,selector | 1/11/1/1 | 6.34/0.93
webhook_failure_write_test.go:313 | TestScaleWebhookFailureWriteInlineBoundaryAndCancel | residency,hydration | selector | 3/5/2/2 | 4.12/0.69
webhook_failure_write_test.go:414 | TestScaleWebhookFailureWriteBodyBound | residency,hydration | reload,selector | 1/1/4/4 | 27.13/2.15
webhook_failure_write_test.go:477 | TestScaleWebhookFailureWriteRollbackAndConcurrentRetention | residency,hydration | selector | 1/1/1/1 | 5.52/0.44
webhook_json_read_test.go:89 | TestScaleWebhookJSONDifferential | inspect fixture | comparison | 1/5/1/1 | 0.61/0.1
webhook_json_read_test.go:271 | TestScaleWebhookJSONWarmReloadAndBodyBound | residency,hydration | reload,selector | 2/3/1/1 | 6.9/0.46
worker_source_test.go:13 | TestWorkerTrustedSourceHold | residency,hydration,journal | selector | 2/2/3/3 | 3.4/0.4
workflow_inputs_test.go:377 | TestWorkflowRunFailureBoundaries | residency,hydration,journal | selector | 3/3/2/2 | 3.4/0.46
workflow_inputs_test.go:459 | TestWorkflowCallbackNativeOwnership | residency,hydration,journal | selector | 2/7/3/3 | 15.85/218.65
workflow_stream_test.go:226 | TestWorkflowRetryStreamDifferential | residency,hydration,journal | comparison,fixture | 1/4/2/2 | 274.37/35
workflow_stream_test.go:230 | TestWorkflowRetryStreamPeerDifferential | residency,hydration,journal | comparison,fixture | 3/6/1/1 | 282.54/60
workflow_stream_test.go:340 | TestWorkflowLargeConflictRefresh | residency,hydration,journal | selector | 1/4/1/1 | 13.23/7.25
workflow_stream_test.go:404 | TestWorkflowLargeConflictRetrySuccess | residency,hydration,journal | selector | 1/1/1/1 | 65.82/119.08
workflow_stream_test.go:503 | TestWorkflowInlineRootLifecycleFieldDifferential | residency,hydration,journal | comparison,fixture | 1/12/4/4 | 11.47/1.07
workspace_keys_test.go:39 | TestRenameEventProjectionDifferential | residency | comparison,selector | 1/5/4/4 | 4.44/0.38
workspace_keys_test.go:89 | TestRenameStageAggregationAndResume | residency | selector | 2/8/1/1 | 3.87/0.36
workspace_keys_test.go:206 | TestRenameEventPagesBounded | residency | selector | 2/8/4/4 | 6.1/1.37
workspace_reload_cancel_test.go:14 | TestWorkspaceMutationReloadCanceledAtCommit | residency | selector | 3/5/-/- | 3.12/-
workspace_reload_test.go:9 | TestWorkspaceReloadKeepsDeltaAfterInstallRaces | residency,hydration,journal | fixture | 1/11/-/- | 5.82/-
workspace_rename_integration_test.go:22 | TestExternalDatabaseWorkspaceRename | residency,journal | selector | -/-/-/- | -/- | build tag integration
workspace_rename_test.go:93 | TestWorkspaceRenameMovesEveryKeyedRowAndObject | residency,hydration,journal,sync | selector | 3/14/-/- | 2.77/-
workspace_settings_alias_test.go:26 | TestWorkspaceSettingsAliasOrder | residency,hydration,journal | fixture | 2/14/4/4 | 2.23/0.79
write_amplification_test.go:260 | TestLegacyPrependDoesNotRenumberExistingIssueRows | residency | selector | 1/11/-/- | 4.05/-
write_amplification_test.go:545 | TestDiscussionWritesPreserveUnrelatedMetadataWithoutRewritingIt | residency | selector | 2/14/-/- | 9.95/-
write_chain_test.go:79 | TestAPIKeyUseDifferential | residency,hydration | comparison,selector | 1/2/3/3 | 4.69/1.04
write_chain_test.go:263 | TestConflictRefreshDifferential | residency,hydration | comparison,selector | 3/8/2/2 | 3.29/0.61
write_chain_test.go:374 | TestIssueUpdateConflictRetry | residency,hydration,narrow | selector | 1/9/1/1 | 4.03/0.62
write_consistency_followups_test.go:12 | TestMetadataOperationsDoNotExhaustTheRetryBudget | residency | selector | 1/2/-/- | 3.2/-
write_consistency_followups_test.go:45 | TestMetadataMembershipOperationsMergeADeletedMapKey | residency | selector | 1/14/-/- | 2.69/-
write_consistency_followups_test.go:110 | TestMetadataCounterOperationsUnderSustainedContention | residency | selector | 2/2/-/- | 4.56/-
write_lock_test.go:15 | TestCopyOnWriteMutationDoesNotBlockReaders | residency | selector | 3/11/-/- | 3.72/-
```

</details>

<details>
<summary>Pinned acceptance fixture tests</summary>

```text
Source:line | test | selector families | reason | plain/race/PG/MySQL | SQLite/dialect seconds
legacy_seed_test.go:21 | TestAcceptanceSeed | residency,hydration,journal,catalog,sync | selector | -/-/-/- | -/- | build tag loadtest
```

</details>
