# Issue comment creation load (#311)

`TestScaleIssueCommentCreationLoad` starts with a single root comment and one issue subscriber. It repeats the request after seeding 1,200 unrelated issues, 4,800 unrelated comments with roughly 2 KiB bodies, and 4,800 unrelated thread subscriptions. The record route uses session authentication and the issue record alias. The compatibility case invokes the handler with an admitted actor and sees the earlier reply in the target thread. A third case exercises the scoped writer with bounded metadata disabled.

The SQLite baseline uses `088e1bbef` with the timing probes and fixture. The reported request time covers the in-process HTTP handler. The mutation trace reports load, callback, persistence, and publication separately. Stage totals are rounded down to milliseconds in the trace. The test gates SQL statement counts between the small and large fixtures. `TestScaleIssueCommentSubscriptionLookup` seeds 2,048 subscriptions and checks that the database seeks to the target thread. `TestDiscussionRows` runs the same plan check in the MySQL and PostgreSQL suites.

## Seeded SQLite baseline

| Route | Request | Mutation | Load | Callback | Persist | Publish | SQL statements, small → large |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Authenticated record route | 16.216 ms | 12 ms | 7 ms | <1 ms | 5 ms | — | 55 → 55 |
| Compatibility handler | 3,954.132 ms | 3,953 ms | 1,641 ms | <1 ms | 2,310 ms | 1 ms | 98 → 218 |

The record route already entered the scoped discussion writer on the baseline. Its large-fixture load included 6.608 ms of metadata selection and 0.304 ms of discussion lookup. The compatibility handler loaded workspace records in 613.603 ms, materialized the workspace in 999.560 ms, and selected discussion inputs in 28.002 ms. These are local request measurements for the fixture. The production report measured an 11.74 s load in a 12.65 s request.

## Seeded SQLite after the change

| Route | Request | Mutation | Load | Callback | Persist | Publish | SQL statements, small → large |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Authenticated record route | 9.111 ms | 6 ms | 1 ms | <1 ms | 4 ms | <1 ms | 53 → 53 |
| Compatibility handler | 6.260 ms | 6 ms | 1 ms | <1 ms | 4 ms | <1 ms | 37 → 37 |
| Compatibility handler with bounded metadata disabled | 152.645 ms | 3 ms | <1 ms | <1 ms | 2 ms | <1 ms | 34 → 34 |

| Load stage | Authenticated record route | Compatibility handler | Compatibility handler with bounded metadata disabled |
| --- | ---: | ---: | ---: |
| Author | 0.127 ms | 0.204 ms | 0.077 ms |
| Issue record | 0.237 ms | 0.224 ms | 0.068 ms |
| Discussion headers | 0.178 ms | 0.165 ms | 0.183 ms |
| Thread subscriptions | 0.120 ms | 0.111 ms | 0.107 ms |
| Metadata and recipient selection | 0.132 ms | 0.171 ms | 0.007 ms |
| Notification and delivery records | 0.189 ms | 0.450 ms | 0.126 ms |
| Display references | 0.060 ms | 0.035 ms | 0.036 ms |
| Callback materialization | 0.101 ms | 0.094 ms | — |

The compatibility case with bounded metadata disabled measures the scoped mutation and the handler's existing post-response comment action check. That check can use a workspace read when the handler has no authorization projection. The regression checks SQL statements observed on the request context and uses query plans to check the subscription seek. Plain-text mentions can inspect user headers to preserve name and email matching. Historically inline subscriptions use a filtered fallback.

## Verification commands

The commands ran from `api/` on Go 1.26.11. In the commands below, `heavy` is `$HOME/.flow-local/heavy.sh`, and `scratch` is `/tmp/codex-comment-load-311`. The environment used `GOFLAGS=-p=2`, `GOMAXPROCS=2`, and `TMPDIR=$scratch`.

The baseline test exited 0 with the growth assertion disabled. The final seeded SQLite timing command also exited 0.

```bash
"$heavy" env FLOW_SLOW_MUTATION_MS=1 go test -p 1 ./cmd/server -run '^TestScaleIssueCommentCreationLoad$' -count=1 -timeout=8m -v
```

The full SQLite static-guard selector exited 0 in both packages.

```bash
"$heavy" go test -p 1 ./cmd/server ./internal/store -run 'Guard|Inventory|Reviewed|Invariant|Boundar|Callers|ColdContext|ResidentImageReaders|BorrowedSourceOrigin|WriterCoverage|Sweep' -count=1 -timeout=15m
```

The focused SQLite store coverage command exited 0 with 17.6% package coverage.

```bash
"$heavy" go test -p 1 ./internal/store -run '^Test(DiscussionRows|DiscussionWriterGolden|DiscussionWriterRollbackAndOwnership|DiscussionInlinePostimage|DiscussionMetadataAtomicPublication|DiscussionMetadataFailureLeavesCallerTransaction|DiscussionOrdinalScopeGolden|OrdinaryDiscussionWriterGolden|ChatMutationReceiptSurvivesLaterEditsAndRestart|ScaleCommentsNeverReturnAPartialReplacement|ScaleCommitBeforeNotificationRecovery|ScaleHotIssueInputsEmptyAndLiteralMentionSemantics|SchemaMigrationsAreVersionedAndIdempotent|SlowMutationTraceLogsStages|SlowMutationRequestTraceNestsWrites)$' -count=1 -timeout=18m -covermode=atomic -coverprofile="$scratch/store.out"
```

The focused domain coverage command exited 0 with 20.0% package coverage.

```bash
"$heavy" go test -p 1 ./internal/domain -run '^Test(ResourceSlugs|AgentTaskTimedState|ActivityMetadataWireCompatibility)$' -count=1 -covermode=atomic -coverprofile="$scratch/domain.out"
```

The focused SQLite server coverage command exited 0 with 7.6% package coverage. It includes authorization, thread muting, notifications, webhook and realtime publication, and committed HTTP receipt replay.

```bash
"$heavy" go test -p 1 ./cmd/server -run '^Test(ScaleIssueCommentCreationLoad|NativeDiscussionWriteGolden|DiscussionRoutesGolden|ThreadSubscriptionRoutesDifferential|ThreadSubscriptionEndpoints|PublicCommentsHTTPDifferential|ContentStateRouteDifferential|HTTPCreateRetryAfterCommit|HTTPCreateRetryAfter503|ScaleCommentActionGenerationDifferential|ScaleRecipientPermissionDifferential|ScaleRealtimeUsesJournalCursor)$' -count=1 -timeout=18m -covermode=atomic -coverprofile="$scratch/server.out"
```

The additional SQLite notification and receipt check exited 0 with 6.6% server package coverage.

```bash
"$heavy" go test -p 1 ./cmd/server -run '^Test(FormerMembersAreNotNewlyMentioned|FormerMembersAreNotNewlyAssignedOrNotified|NotificationRoutingMentionsAggregationAndPreferences|NotificationMentionCollectorsIgnoreResourceMentions|ThreadReplyFanOut|MCPWriteReceiptsAfterCommit)$' -count=1 -timeout=10m -covermode=atomic
```

The SQLite thread subscription query-plan test exited 0. The recheck with the seeded plan test also exited 0, with 3.4% server coverage and 9.3% store coverage.

```bash
"$heavy" go test -p 1 ./internal/store -run '^TestScaleIssueCommentSubscriptionLookup$' -count=1 -timeout=5m -v
"$heavy" env -u FLOW_TEST_DATABASE_DRIVER -u FLOW_TEST_DATABASE_URL go test -p 1 ./cmd/server ./internal/store -run '^Test(ScaleIssueCommentCreationLoad|ScaleIssueCommentSubscriptionLookup|DiscussionRows|SchemaMigrationsAreVersionedAndIdempotent|NativeDiscussionWriteGolden|DiscussionRoutesGolden|SlowMutationTraceLogsStages|SlowMutationRequestTraceNestsWrites)$' -count=1 -timeout=12m -covermode=atomic -coverprofile="$scratch/sqlite-plan-recheck.out"
```

The comment, discussion, and related `TestScale*` cases exited 0 in server and store. Domain has no `TestScale*` cases.

```bash
"$heavy" go test -p 1 ./cmd/server ./internal/store ./internal/domain -run '^TestScale.*(Comment|Discussion|Thread|Receipt|RecipientPermission|CommitBeforeNotificationRecovery|RealtimeUsesJournalCursor|HotIssueInputs|ActivationRealtimeDifferential|ActivationIssueWrite.*|NotificationPreferences)$|^TestScale.*(Comment|Discussion|Thread|Receipt)' -count=1 -timeout=22m
```

The dialect shard partition check exited 0. The new server regression belongs to shard 4 of 12.

```bash
"$heavy" env GO_TEST_SHARD_SELECTION=dialect GO_TEST_TIMINGS=../scripts/ci/go-test-timings-dialect.json SHARD_SCOPE=mysql ../scripts/ci/go-test-shard.sh check ./cmd/server 12
```

`go vet` exited 0 after the implementation and tests were in place.

```bash
"$heavy" go vet ./...
```

## Docker verification

An initial MySQL launch returned exit 75 while another task held the shared database slot. The next launch and the focused server test command exited 0. Another task started a second container during that run. The runner stopped after the server tests and removed its MySQL container with exit 0. The remaining checks hold the shared lock from startup through cleanup.

That first MySQL run used an expression index. On the authenticated route the thread subscription stage took 0.660 ms in the small fixture and 15.213 ms in the large fixture. Both requests executed 82 SQL statements. The plan regression exited 1 against that implementation. MySQL chose `PRIMARY`, used `workspace_key` and `field` as key parts, and estimated examining 1,052 rows. Migration 48 uses a generated `BINARY(32)` column on MySQL so the lookup can seek on its computed comment key.

The focused MySQL store command on the updated migration exited 0. Its seeded `TestDiscussionRows/subscription-lookup` check verified the result and the three-part `issue_comment_subscription_idx` seek. Container cleanup exited 0. A PostgreSQL launch attempt returned exit 75 while the shared database slot was occupied.

| Database | Focused store | Focused server | Server dialect shard 4/12 | Store dialect shard 4/4 |
| --- | ---: | ---: | ---: | ---: |
| MySQL | 0 | Queued | Queued | Queued |
| PostgreSQL | Queued | Queued | Queued | Queued |

The dialect checks use MySQL 8.4 and PostgreSQL 17 containers with loopback-only ports and a 1,500 MiB memory limit. Run the commands from `api/` with `FLOW_TEST_DATABASE_DRIVER` set to `mysql` or `postgres` and `FLOW_TEST_DATABASE_URL` set to the corresponding disposable database. The MySQL overlay substitutes the writer file from `43c023e39` while keeping the plan assertion.

```bash
"$heavy" go test -overlay="$scratch/mysql-plan-before.overlay.json" -p 1 ./internal/store -run '^TestScaleIssueCommentSubscriptionLookup$' -count=1 -timeout=5m -v
"$heavy" env FLOW_SLOW_MUTATION_MS=1 go test -p 1 ./cmd/server -run '^Test(ScaleIssueCommentCreationLoad|NativeDiscussionWriteGolden|DiscussionRoutesGolden|PublicCommentsHTTPDifferential|ThreadSubscriptionRoutesDifferential|ContentStateRouteDifferential|HTTPCreateRetryAfterCommit|ScaleRecipientPermissionDifferential)$' -count=1 -timeout=18m -v
"$heavy" go test -p 1 ./internal/store -run '^Test(DiscussionRows|DiscussionWriterGolden|DiscussionOrdinalScopeGolden|DiscussionMetadataAtomicPublication|OrdinaryDiscussionWriterGolden|ScaleCommitBeforeNotificationRecovery)$' -count=1 -timeout=12m
pattern=$("$heavy" env GO_TEST_SHARD_SELECTION=dialect GO_TEST_TIMINGS=../scripts/ci/go-test-timings-dialect.json SHARD_SCOPE="$FLOW_TEST_DATABASE_DRIVER" ../scripts/ci/go-test-shard.sh run ./cmd/server 4 12)
"$heavy" env -u FLOW_SLOW_MUTATION_MS timeout --kill-after=10s 26m go test -json -p 1 ./cmd/server -run "$pattern" -count=1 -timeout=25m -covermode=atomic -coverprofile="$scratch/$FLOW_TEST_DATABASE_DRIVER-shard.out"
pattern=$("$heavy" env GO_TEST_SHARD_SELECTION=dialect GO_TEST_TIMINGS=../scripts/ci/go-test-timings-dialect.json SHARD_SCOPE="$FLOW_TEST_DATABASE_DRIVER" ../scripts/ci/go-test-shard.sh run ./internal/store 4 4)
"$heavy" env -u FLOW_SLOW_MUTATION_MS timeout --kill-after=10s 26m go test -json -p 1 ./internal/store -run "$pattern" -count=1 -timeout=25m -covermode=atomic -coverprofile="$scratch/$FLOW_TEST_DATABASE_DRIVER-store-shard.out"
```
