# Project detail latency (#310)

## Root cause

The three production samples in #310 took 1.28 to 1.54 s. Authentication
accounted for 444 to 491 ms and authorization for 839 to 1,076 ms. The SQL
statement duration of 293 to 541 ms overlaps those stages. The seeded tests
isolate repeated credential reads and workspace policy loads. Production
traces from the updated image are needed to identify the credential type,
policy path, and waits on requests with comparable latency.

- Cookie authentication read the session and account separately and could
  write a due activity update before authorization. Project detail now joins
  the session and account and queues activity at request completion. The
  delivery query checks the live session, expiry, and account together.
- Bearer admission and delivery each checked the live key, workspace, member,
  and account. Each OAuth check also decoded unrelated applications. The
  principal now comes from a joined read. MySQL migration 50 adds a client
  digest index for the live policy and application lookups. Ambiguous or
  malformed client identities stay in a NULL index range that the Go decoder
  checks for policy. PostgreSQL and SQLite keep their client filter for
  polling and decode the application collection for project detail.
- The middleware already handed the authorized project to the handler.
  Successful point reads previously checked the access epoch after preparing
  the result and again at delivery. The handler now validates the live
  credential and epoch once before sending the result. Middleware refusals
  still verify the epoch so that a policy change can trigger a retry. A retry
  releases the first read before resolving access again.
- Full access resolution loads workspace team policy on the compatibility
  path. When the point source is stale, SQL snapshot recovery reads and
  normalizes the project and reference collections. That preserves alias
  precedence, linked record visibility, and document restrictions. Both paths
  do more work than a read from the current installed source.

`authentication.session` and `authentication.bearer` identify credential
admission. `authorization.workspace_freshness`, `project.detail.point_policy`,
`project.detail.point_read`, and `project.detail.fallback_access` identify
where access work happens. `resource.credential_check` identifies the live
credential check and its kind. `project.detail.access_check` measures
delivery's live policy check. The regression tests count policy loads, epoch
reads, and SQL statements. They verify the MySQL index lookup and assert
refusal after session or key revocation, scope removal, reduced team access,
or member demotion.

## Local measurements

The MySQL fixture seeds 1,000 unrelated projects with descriptions, 400 teams,
and 400 OAuth applications. `TestScaleProjectDetailRequestWork` records nine
serial requests through the project detail GET handler and HTTP middleware
against a real database. Each request exercises credential admission and the
response's live checks. The paired run used MySQL 8.4.13 and the same fixture,
with the stage instrumentation applied to baseline `a4ee96ec4`.
The bearer fixture uses a user OAuth grant. Cells show before and after in
milliseconds, except the statement counts from the first sample of each path.
Statement time overlaps other stages.

| Path | HTTP p50 | HTTP max | Admission p50 | Authorization p50 | Live credential p50 | SQL p50 | Statements |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Current source, session | 3.289 / 3.066 | 6.249 / 3.761 | 0.494 / 0.301 | 2.026 / 2.116 | 0.479 / 0.282 | 3.143 / 2.905 | 12 / 9 |
| Current source, bearer | 20.594 / 4.353 | 22.400 / 10.271 | 7.918 / 1.414 | 1.565 / 1.066 | 8.470 / 1.424 | 6.389 / 4.074 | 17 / 12 |
| Forced fallback, bearer | 176.020 / 117.764 | 183.599 / 127.082 | 9.046 / 1.299 | 155.625 / 114.824 | 8.651 / 1.455 | 151.904 / 110.301 | 47 / 43 |
| Stale source, session | 395.342 / 334.547 | 412.383 / 395.515 | 0.834 / 0.425 | 382.789 / 331.209 | 0.781 / 0.505 | 72.766 / 64.217 | 102 / 99 |
| Stale source, bearer | 400.840 / 341.788 | 442.040 / 370.590 | 8.557 / 1.928 | 379.234 / 336.870 | 8.746 / 2.495 | 79.983 / 67.270 | 107 / 102 |

| Path | Point policy p50 | Point read p50 | Fallback access p50 | Access recheck p50 |
| --- | ---: | ---: | ---: | ---: |
| Current source, session | 0.580 / 0.722 | 0.928 / 0.822 | | 0.275 / 0.345 |
| Current source, bearer | 0.720 / 0.690 | 1.118 / 0.759 | | 0.487 / 0.341 |
| Forced fallback, bearer | | | 154.629 / 114.144 | 0.610 / 0.257 |
| Stale source, session | 380.278 / 329.943 | 380.895 / 330.026 | | 0.467 / 0.591 |
| Stale source, bearer | 375.806 / 336.392 | 376.342 / 336.483 | | 0.624 / 0.569 |

The point read span includes point policy. Workspace freshness rounded to
zero at the median because the fixture ran without a peer coordinator.
Full access resolution accounted for almost all authorization time on forced
fallback. SQL snapshot recovery accounted for about 330 to 336 ms per stale
read after the change. Those medians varied between runs. In an earlier pair,
stale HTTP medians rose from 299.14 to 308.28 ms for sessions and from 321.53 to
329.73 ms for bearer requests. The current-source bearer median also fell in
that pair, from 18.78 to 3.68 ms, with the same statement counts.

The delivery run on MySQL 8.4.13 with a 1,500 MiB container cap matched
the after-build statement counts. Its medians follow. The before/after
comparison above used paired runs.

| Path | HTTP p50 (ms) | Admission p50 (ms) | Authorization p50 (ms) | Live credential p50 (ms) | SQL p50 (ms) | Statements |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Current source, session | 7.462 | 0.669 | 5.423 | 0.620 | 6.678 | 9 |
| Current source, bearer | 13.528 | 4.872 | 3.132 | 4.413 | 12.659 | 12 |
| Forced fallback, bearer | 317.728 | 4.950 | 305.914 | 5.177 | 294.150 | 43 |
| Stale source, session | 1,422.896 | 1.899 | 1,413.876 | 2.908 | 372.716 | 99 |
| Stale source, bearer | 1,623.394 | 13.197 | 1,590.219 | 14.869 | 522.665 | 102 |

Full access resolution took 303.111 ms on forced fallback.

The MySQL test verifies that the digest lookup seeks to one application row
with 400 unrelated applications present, preserves application precedence,
and applies scope policy to legacy client identities. The request tests
verify reuse of the authorized read, one access stamp check at selection and
one at delivery, and release of the charged read before retry.

Migration 50 builds an index on metadata records at startup. Rows in the
NULL digest range continue to require decoding, including older encodings and
rows with Unicode escapes. MySQL rollout should measure index build time on
the production image.

### Open item

Stale point-policy recovery still took 1.40 to 1.58 s p50 in the capped MySQL
run (1,404.200 ms for sessions and 1,584.066 ms for bearer requests). This is
the likely remaining tail for #310. Stale-source recovery and compatibility
resolution still do work proportional to the collections they load.

## Verification

`gh issue view 310` exited 0. The code commits are `933c40ccc` (live bearer
admission), `e38a850ea` (project detail and tracing), and `cfc456f03`
(migration 50).

### Migration 50 checks

Startup checks for the exact OAuth index migration version after creating
the metadata records table. The MySQL regression seeds migration records for
the journal trigger (48) and comment subscription index (49) in a scratch
database. It checks both records and the new record for 50 on upgrade and
reopen, and exercises the index against an existing application's scopes.

Both commands below exited 0. They ran from `api/` with a 25-minute outer
deadline per `heavy.sh` invocation. The SQLite run covered the API server
and store. Telemetry had no matching tests.

```sh
heavy="$HOME/.flow-local/heavy.sh"
guard='Guard|Inventory|Reviewed|Invariant|Boundar|Callers|ColdContext|ResidentImageReaders|BorrowedSourceOrigin|WriterCoverage|Sweep'
schema='^Test(SchemaMigrationsAreVersionedAndIdempotent|SQLitePerformancePragmasAndIndexes|CodingSchemaIsIdempotentAndEnforcesOneActiveEnvironmentPerRepo|WorkspacePurgeCoversEverySchemaTable|WorkspaceRenameCoversEverySchemaTable)$'

"$heavy" env -u FLOW_TEST_DATABASE_DRIVER -u FLOW_TEST_DATABASE_URL GOMAXPROCS=2 TMPDIR=/tmp/codex-310 \
  go test -p 1 -vet=off ./cmd/server ./internal/store ./internal/telemetry -run "$guard|$schema" -count=1 -timeout=8m
"$heavy" env GOMAXPROCS=2 TMPDIR=/tmp/codex-310 go vet -p 1 ./...
```

The MySQL rerun is pending. An active MySQL test occupied the Docker database
slot during the verification window. The focused run uses `$mysql_dsn` from a
scratch MySQL container capped at 1,500 MiB.

```sh
"$heavy" env GOMAXPROCS=2 TMPDIR=/tmp/codex-310 \
  FLOW_TEST_DATABASE_DRIVER=mysql FLOW_TEST_DATABASE_URL="$mysql_dsn" \
  go test -p 1 -vet=off ./internal/store -run '^TestScaleMySQLOAuthCredentialIndex$' -count=1 -timeout=8m -v
```

### Delivery checks

The commands below ran from `api/` with a 25-minute outer deadline per
`heavy.sh` invocation, including time waiting for the lock. The SQLite
commands unset `FLOW_TEST_DATABASE_DRIVER` and `FLOW_TEST_DATABASE_URL`.

```sh
heavy="$HOME/.flow-local/heavy.sh"
guard='Guard|Inventory|Reviewed|Invariant|Boundar|Callers|ColdContext|ResidentImageReaders|BorrowedSourceOrigin|WriterCoverage|Sweep'
focused='^Test(PointReadDeliveryRechecksCredential|PointProjectUpdatesRecoverSQLSnapshot|PointAuthorizationRecoversSQLSnapshot|DocumentDetailAndTeamSettingsSQLBudget|DocumentPointAuthorizationRechecksAPIKey|MySQLIssuePatchConcurrentWorkspaceWrite|ScaleProjectDetailRequestWork|ScaleProjectPointReadBudget|ScaleProjectPointReadsDifferential|ScaleProjectLinkedDocumentHTTPBudget|ScalePointProjectDetailRecovery|ScaleAuthorizationEpochRevocations|ScaleResourceRequestLifetime|ScaleResourceRequestOffContextAndHTTPParity|ScaleAgentTaskPollingCredentialMatrix|OAuthRequiresAdminApprovalAndRevokesExistingToken|OAuthTokenRevocationRFC7009|SchemaMigrationsAreVersionedAndIdempotent|TelemetryLegacyHTTPMetricsRetainNamesAndPreferences|APIKeyAuthentication.*|ApplicationCredential.*)$'

"$heavy" env -u FLOW_TEST_DATABASE_DRIVER -u FLOW_TEST_DATABASE_URL GOMAXPROCS=2 TMPDIR=/tmp/codex-310 \
  go test -p 1 -vet=off ./cmd/server ./internal/store ./internal/telemetry -run "$guard" -count=1 -timeout=8m
"$heavy" env -u FLOW_TEST_DATABASE_DRIVER -u FLOW_TEST_DATABASE_URL GOMAXPROCS=2 TMPDIR=/tmp/codex-310 \
  go test -p 1 -vet=off ./cmd/server ./internal/store ./internal/telemetry -run "$focused" -count=1 -timeout=8m -v
"$heavy" env GOMAXPROCS=2 TMPDIR=/tmp/codex-310 go vet -p 1 ./...
```

The static guards, focused checks, and vet each exited 0. The telemetry
package has no tests matching the static selector. Its legacy HTTP metrics
test passed in the focused run, and the project detail test checked the new
spans in captured traces.

For the targeted database runs, `server_dsn` and `store_dsn` pointed to
separate scratch databases on the active loopback container. MySQL ran
first with `--memory 1500m --memory-swap 1500m` and a 256 MiB buffer pool.
PostgreSQL used the same memory cap and `jit=off`.

```sh
server='^Test(Scale(ProjectDetailRequestWork|ProjectPointReadBudget|ProjectPointReadsDifferential|PointAuthorizationBudget|PermissionMatrixPointAuthorization|AuthorizationEpochRevocations|ProjectLinkedDocumentHTTPBudget|ResourceRequestLifetime|ResourceRequestOffContextAndHTTPParity|AgentTaskPollingCredentialMatrix)|PointReadDeliveryRechecksCredential|PointProjectUpdatesRecoverSQLSnapshot|DocumentDetailAndTeamSettingsSQLBudget|DocumentPointAuthorizationRechecksAPIKey|MySQLIssuePatchConcurrentWorkspaceWrite|OAuthRequiresAdminApprovalAndRevokesExistingToken|OAuthTokenRevocationRFC7009|TelemetryLegacyHTTPMetricsRetainNamesAndPreferences)$'
store='^Test(Scale(MySQLOAuthCredentialIndex|PointProjectDetailRecovery|MigrateOAuthIdentityDifferential|ResourceReadDifferential)|PointAuthorizationRecoversSQLSnapshot|APIKeyAuthentication.*|ApplicationCredential.*|SchemaMigrationsAreVersionedAndIdempotent)$'

"$heavy" env GOMAXPROCS=2 TMPDIR=/tmp/codex-310 \
  FLOW_TEST_DATABASE_DRIVER="$dialect" FLOW_TEST_DATABASE_URL="$server_dsn" \
  go test -p 1 -vet=off ./cmd/server ./internal/telemetry -run "$server" -count=1 -timeout=10m -v
"$heavy" env GOMAXPROCS=2 TMPDIR=/tmp/codex-310 \
  FLOW_TEST_DATABASE_DRIVER="$dialect" FLOW_TEST_DATABASE_URL="$store_dsn" \
  go test -p 1 -vet=off ./internal/store -run "$store" -count=1 -timeout=10m -v
"$heavy" docker rm -f -v "flow-codex-310-$dialect"
```

| Database | Server and telemetry exit | Store exit | Container removal exit |
| --- | ---: | ---: | ---: |
| MySQL 8.4.13 | 0 (387 s) | 0 (189 s) | 0 |
| PostgreSQL 17.12 | 0 (139 s) | 0 (47 s) | 0 |

The index plan test passed on MySQL and skipped on PostgreSQL. Both
database runs passed the project detail, point recovery, and live OAuth
policy tests.

### Earlier checks

Go checks ran from `api/` through `~/.flow-local/heavy.sh` with `GOMAXPROCS=2`.
Test commands used `go test -p 1 -vet=off <package> -run <selector> -count=1 -v`
with a timeout of 12, 15, or 24 minutes. Baseline runs used the equivalent
`-test.*` flags on the instrumented baseline test binary. The databases ran
one at a time in loopback containers with `FLOW_TEST_DATABASE_DRIVER` and
`FLOW_TEST_DATABASE_URL` set to the scratch database.

The paired timing commands each exited 0. Both used a fresh schema.
The baseline test binary ran from `api/cmd/server` and the branch test ran
from `api/`.

```sh
"$heavy" env GOMAXPROCS=2 TMPDIR=/tmp/codex-310 \
  FLOW_TEST_DATABASE_DRIVER=mysql FLOW_TEST_DATABASE_URL="$baseline_dsn" \
  /tmp/codex-310/before.test -test.run '^TestScaleProjectDetailRequestWork$' -test.count=1 -test.timeout=12m -test.v
"$heavy" env GOMAXPROCS=2 TMPDIR=/tmp/codex-310 \
  FLOW_TEST_DATABASE_DRIVER=mysql FLOW_TEST_DATABASE_URL="$branch_dsn" \
  go test -p 1 -vet=off ./cmd/server -run '^TestScaleProjectDetailRequestWork$' -count=1 -timeout=12m -v
```

The MySQL and PostgreSQL server `TestScale` runs used `^TestScale[A-C]`,
`^TestScale[D-H]`, `^TestScale[I-L]`, `^TestScale[M-Q]`, `^TestScale[R-Z]`, and
`^TestScale([^A-Z]|$)`. CI shard selectors were generated with
`scripts/ci/go-test-shard.sh list` and the manifest in
`scripts/ci/go-test-selections.tsv`. The manifest passed
`scripts/ci/go-test-shard.sh check` for both packages on both dialects (0 each).
For the dialect shards, the
`TestScale` runs covered the scale portion of each shard and the generated
selectors covered the other tests.

#### MySQL 8.4.13

| Package and selector | Exit |
| --- | --- |
| `./cmd/server -tags integration -run '^TestDefaultMetadataUpgradeWithRestrictedMySQL$'` | 0 |
| `./internal/store -run '^Test(ScaleMySQLOAuthCredentialIndex\|APIKeyAuthenticationChecksCurrentOAuthPolicyAndAuthorization\|ScaleMigrateOAuthIdentityDifferential\|ApplicationCredential)'` | 0 |
| `./cmd/server -run '^Test(DocumentDetailAndTeamSettingsSQLBudget\|MySQLIssuePatchConcurrentWorkspaceWrite\|PointReadDeliveryRechecksCredential\|ScaleProjectPointReadsDifferential\|ScaleResourceRequestLifetime)$'` | 0 |
| `./cmd/server -run '^TestScaleProjectDetailRequestWork$'` | 0 on baseline and final branch |
| `./internal/store -run TestScale` | 0 on final branch |
| `./internal/telemetry -run TestScale` | 0, no matching tests |
| `./cmd/server -run` scale selectors in order listed above | 0, 1, 0, 0, 1, 0 |
| Server dialect shards 2, 7, 9, 12 (non-scale selectors) | 0, 0, 0, 0 |
| Store dialect shards 3, 4 (non-scale selectors) | 0, 1. The MySQL container stopped during `TestScopedReadWindows`. `TestBorrowedSourceOriginGuard` and `TestPointAuthorizationRecoversSQLSnapshot` had passed. |

`TestScaleDocumentCheckpointConvertsInlineBody` returned 503 on the branch
and baseline (1 each). `TestScaleRollbackRoundTrip` found transcript
differences on the branch and baseline (1 each). Four other failures in
the `R-Z` batch followed database recovery and passed on retry.

#### PostgreSQL 17.12

| Package and selector | Exit |
| --- | --- |
| `./cmd/server -run '^Test(DocumentDetailAndTeamSettingsSQLBudget\|PointReadDeliveryRechecksCredential\|ScaleProjectDetailRequestWork)$'` | 0 |
| `./cmd/server -run '^Test(ScaleAgentTaskPollingCredentialMatrix\|ScaleAuthorizationEpochRevocations\|PointReadDeliveryRechecksCredential\|PointProjectUpdatesRecoverSQLSnapshot\|ScaleProjectLinkedDocumentHTTPBudget\|ScaleProjectPointReadsDifferential\|ScaleResourceRequestLifetime\|ScaleResourceRequestOffContextAndHTTPParity)$'` | 0 |
| `./internal/store -run '^Test(ScalePointProjectDetailRecovery\|PointAuthorizationRecoversSQLSnapshot\|ScaleResourceReadDifferential\|APIKeyAuthentication)'` | 0 |
| `./internal/store -run TestScale` | 1 during database recovery. Failed tests reran at 0. The fresh database run exited 0. |
| `./internal/telemetry -run TestScale` | 0, no matching tests |
| `./cmd/server -run` scale selectors in order listed above | 1, 1, 1, 0, 0, 0 |
| Server dialect shards 2, 7, 9, 12 | 1, 0, 1, 1. Failed tests from 2, 9, and 12 passed on fresh-schema retries. |
| Store dialect shards 3, 4 | 1, 1. Fresh-schema retries passed except `TestChatAskDifferential` and `TestScopedReadWindows`, which hit database recovery after a database process was killed. |

All the server scale failures passed on retry except
`TestScaleDocumentCheckpointConvertsInlineBody`, which returned 503 on the
branch and baseline (1 each), and `TestScaleHotOAuthLogoAccessDifferential`,
which hit database recovery on the branch and baseline (1 each). PostgreSQL
retries after the long shards used a 4 GiB container limit. The final store
scale run and final recovery retries also used `jit=off` for the scratch
database server.

#### SQLite

The full static selector was
`Guard|Inventory|Reviewed|Invariant|Boundar|Callers|ColdContext|ResidentImageReaders|BorrowedSourceOrigin|WriterCoverage|Sweep`.

| Command or selector | Exit |
| --- | --- |
| `go test -p 1 -vet=off -run <static selector>` on `./cmd/server`, `./internal/store`, and `./internal/telemetry` | 0, 0, 0 (no telemetry matches) |
| `go vet -p 1 ./...` | 0 |
| `./cmd/server -run '^Test(MySQLIssuePatchConcurrentWorkspaceWrite\|PointReadDeliveryRechecksCredential\|PointProjectUpdatesRecoverSQLSnapshot\|ScaleAuthorizationEpochRevocations\|ScaleProjectPointReadsDifferential\|ScaleProjectLinkedDocumentHTTPBudget\|ScaleResourceRequestLifetime\|ScaleResourceRequestOffContextAndHTTPParity\|ScaleAgentTaskPollingCredentialMatrix)$'` | 0 |
| `./cmd/server -run '^TestScaleProjectDetailRequestWork$'` | 0 |
| `./internal/store -run '^Test(ScalePointProjectDetailRecovery\|PointAuthorizationRecoversSQLSnapshot\|ScaleResourceReadDifferential\|APIKeyAuthentication)'` | 0 |
| `./internal/store -run '^Test(APIKeyAuthentication\|APIKeyUsage\|APIKeyLookupMigration\|PersonalAPIKeyAuthenticates\|SchemaMigrationsAreVersionedAndIdempotent\|ApplicationCredential\|OAuth)'` | 0 |
| `./internal/telemetry -run '^Test(DownloadStageTelemetry\|BootstrapReadTelemetrySeparatesQueueAndService\|DirectoryTelemetrySeparatesWaitAndRows\|TelemetryLegacyHTTPMetricsRetainNamesAndPreferences)$'` | 0 |
| Server plain shards 1, 2, 3, 4, 8 of 8 | 0, 0, 0, 0, 0 |
| Store plain shard 1 of 3 | 143 during the interrupted run. Full rerun exited 0. |
| Store plain shard 3 of 3 | 0 |
| Server race shard 9 of 36 | 0 |
| Server race shard 19 of 36 | 1 after the 24-minute timeout. The five unfinished tests passed on retry (0). |
| Server race shard 24 of 36 | 0, 0 across two batches |
| Server race shard 28 of 36 | 0, 0 across two batches |
| Store race shard 2 of 36 | 143 when the lead stopped the run |

The SQLite shards used `SHARD_SCOPE=plain` or `SHARD_SCOPE=race` with the
selectors from `scripts/ci/go-test-shard.sh`. Race runs added `-race`.
The remaining broad shard and race coverage belongs to CI. No
`domain.Bootstrap` field changed, so the additional coverage gate did not apply.

## Follow-up on stale project policy recovery

`project.detail.point_policy` accounted for nearly all of stale-request
authorization. When the installed source did not match the SQL stamp,
`beginPointAuthorization` recovered workspace identity, viewer, workflow
states, teams, team settings, team parents, and workspace settings. Project
detail also supplied projects, initiatives, initiative relations, project
statuses, users, and labels. Recovery rebuilt and normalized those
collections and constructed lookup indexes before it selected the project.
On forced compatibility fallback, `project.detail.fallback_access` measured
`ResolveAccess` building the team policy for the workspace and loading
all team memberships for the principal.

Stale and compatibility project detail now share a repeatable SQL snapshot.
The reader selects the project in collection order with the existing
ID and slug precedence. It reads the viewer's workspace role, the named
teams and their ancestors, and the memberships for those teams. The same
policy filters selected-team credentials, references, and restricted document
links. The HTTP handler checks the live credential and access epoch before
delivery. When the journal is off, delivery rereads the scoped policy and
compares its digest and workspace stamp.

The existing catalog relation index resolves current and previous slugs,
stable suffixes, and IDs. Journal coverage allows it to serve completed
collections and journal-written rows in collections with no backfill
checkpoint. Canonical records supply ordering and verify the match.
Incomplete coverage uses canonical alias headers. Legacy inline collections
can use the ordered logical reader for duplicate project keys. Team policy
remains scoped on these paths, including legacy inline teams with duplicate
keys and different access flags.

### Capped MySQL timings

MySQL 8.4.13 ran with a 1,500 MiB container memory and swap limit and a
256 MiB InnoDB buffer pool. The fixture used 1,000 unrelated projects,
400 teams, and 400 OAuth applications. The baseline was `945374731` with
only the sample count and percentile reporting changed. Each run recorded
25 serial stale requests per credential and nine samples per warm path
and forced fallback. The bearer samples used a user OAuth grant.

Cells show p50 / p95 in milliseconds, baseline → follow-up.

| Span | Stale session | Stale bearer | Forced bearer fallback |
| --- | ---: | ---: | ---: |
| HTTP request | 393.309 / 402.202 → 29.939 / 32.964 | 395.367 / 401.828 → 31.885 / 32.728 | 139.280 / 142.777 → 31.446 / 37.717 |
| Credential admission | 0.257 / 0.302 → 0.222 / 0.246 | 1.366 / 1.465 → 1.229 / 1.319 | 1.219 / 1.354 → 1.229 / 1.283 |
| `authorization` | 391.669 / 400.781 → 29.122 / 32.095 | 391.448 / 398.064 → 28.928 / 29.548 | 136.432 / 139.710 → 28.469 / 34.786 |
| `authorization.workspace_freshness` | 0.000 / 0.000 → 0.000 / 0.000 | 0.000 / 0.001 → 0.000 / 0.000 | 0.000 / 0.007 → 0.000 / 0.000 |
| `project.detail.point_policy` | 390.640 / 399.759 → 28.302 / 31.033 | 391.048 / 397.683 → 28.692 / 29.324 |  |
| `project.detail.point_read` | 390.781 / 399.909 → 28.304 / 31.035 | 391.211 / 397.825 → 28.694 / 29.326 |  |
| `project.detail.fallback_access` |  |  | 135.769 / 139.052 → 28.220 / 34.546 |
| `resource.credential_check` | 0.269 / 0.302 → 0.198 / 0.218 | 1.550 / 1.671 → 1.318 / 1.440 | 1.362 / 1.413 → 1.271 / 1.329 |
| `project.detail.access_check` | 0.364 / 0.382 → 0.268 / 0.299 | 0.347 / 0.367 → 0.309 / 0.351 | 0.245 / 0.252 → 0.308 / 0.318 |
| `db.statement` | 47.433 / 50.980 → 28.874 / 31.745 | 48.551 / 52.433 → 30.604 / 31.418 | 123.732 / 126.234 → 30.226 / 36.542 |

Admission is `authentication.session` or `authentication.bearer`.
The recovery and fallback access spans now include scoped detail selection
and projection. The point-read span includes point policy. Statement
time overlaps the other spans.

Stale requests issued 32 session statements and 35 bearer statements,
down from 99 and 102. Forced fallback went from 43 to 34 statements. The
warm session and bearer p50s were 2.134 and 3.551 ms, with 9 and 12 SQL
statements. The paired baseline recovered faster than the earlier capped
run at the top of this file. The fixture and cap were the same.

### Follow-up verification

The code commits are `a9dae8a36` for the store and `6c24d513e` for the
HTTP fallback. Commands ran from `api/`. Each heavy invocation had a
25-minute deadline including the wait for the machine-wide slot. The
database DSNs were for scratch schemas on loopback. MySQL ran first.
PostgreSQL 17.12 used the same memory and swap limit and `jit=off`.

```sh
task_heavy="$HOME/.flow-local/heavy.sh"
task_tmp=/tmp/codex-point-policy-tail-310
task_guard='Guard|Inventory|Reviewed|Invariant|Boundar|Callers|ColdContext|ResidentImageReaders|BorrowedSourceOrigin|WriterCoverage|Sweep'
task_timing='^TestScaleProjectDetailRequestWork$'
task_server='^Test(Scale(ProjectDetailRequestWork|ProjectDetailStalePolicyChanges|ProjectPointReadBudget|ProjectPointReadsDifferential|ProjectLinkedDocumentHTTPBudget|PointAuthorizationBudget|PermissionMatrixPointAuthorization|AuthorizationEpochRevocations|ResourceAccessGolden|NarrowResourceRoutes|ResourceReadHandoffRevocation|ResourceAccessPeerRevocation|ResourceRequestLifetime|ResourceRequestOffContextAndHTTPParity)|PointReadDeliveryRechecksCredential|PointProjectUpdatesRecoverSQLSnapshot|ResourceReadDeliveryRechecksAdmittedAPIKey|DocumentDetailAndTeamSettingsSQLBudget|DocumentPointAuthorizationRechecksAPIKey)$'
task_store='^Test(Scale(PointProjectDetailRecovery|ProjectDetailJournalOff|ResourceRead.*|AuthorizationWriters|ProjectReplacementKeepsCurrentStatusReference)|PointAuthorizationRecoversSQLSnapshot|ResourceReadInlineCollections|SchemaMigrationsAreVersionedAndIdempotent)$'
task_mysql_store='^Test(Scale(PointProjectDetailRecovery|ProjectDetailJournalOff|ResourceReadMetadataAdapter|ResourceReadInheritedSnapshotPoolOne|ResourceReadNativeWireTarget|ResourceReadRevokedAuthority|ResourceReadNativeDuplicateReferences|AuthorizationWriters|ProjectReplacementKeepsCurrentStatusReference)|PointAuthorizationRecoversSQLSnapshot|ResourceReadInlineCollections|SchemaMigrationsAreVersionedAndIdempotent)$'
task_store_size='^TestScaleResourceRead(Differential|LargeOwnershipAndErrors|UnrelatedCountBound)$'
task_mysql_oauth='^TestScaleMySQLOAuthCredentialIndex$'

database_test() {
  timeout 25m "$task_heavy" env GOFLAGS=-p=2 GOMAXPROCS=2 TMPDIR="$task_tmp" \
    FLOW_TEST_DATABASE_DRIVER="$1" FLOW_TEST_DATABASE_URL="$2" \
    go test -p 1 -vet=off "$3" -run "$4" -count=1 -v -timeout="$5"
}
timeout 25m "$task_heavy" docker run -d --memory 1500m --memory-swap 1500m \
  --name flow-codex-point-policy-tail-310-mysql --publish 127.0.0.1::3306 \
  --env-file "$mysql_env" mysql:8.4 --innodb-buffer-pool-size=256M
database_test mysql "$baseline_dsn" ./cmd/server "$task_timing" 8m
database_test mysql "$followup_dsn" ./cmd/server "$task_timing" 8m
database_test mysql "$mysql_server_dsn" ./cmd/server "$task_server" 14m
database_test mysql "$mysql_store_dsn" ./internal/store "$task_mysql_store" 10m
database_test mysql "$mysql_store_dsn" ./internal/store "$task_store_size" 10m
database_test mysql "$mysql_store_dsn" ./internal/store "$task_mysql_oauth" 8m
timeout 25m "$task_heavy" docker rm -f -v flow-codex-point-policy-tail-310-mysql
timeout 25m "$task_heavy" docker run -d --memory 1500m --memory-swap 1500m \
  --name flow-codex-point-policy-tail-310-postgres --publish 127.0.0.1::5432 \
  --env-file "$postgres_env" postgres:17 -c jit=off
database_test postgres "$postgres_server_dsn" ./cmd/server "$task_server" 14m
database_test postgres "$postgres_store_dsn" ./internal/store "$task_store" 14m
timeout 25m "$task_heavy" docker rm -f -v flow-codex-point-policy-tail-310-postgres

sqlite_test() {
  timeout 25m "$task_heavy" env -u FLOW_TEST_DATABASE_DRIVER -u FLOW_TEST_DATABASE_URL \
    GOFLAGS=-p=2 GOMAXPROCS=2 TMPDIR="$task_tmp" \
    go test -p 1 -vet=off -run "$1" -count=1 -timeout=14m "${@:2}"
}
sqlite_test "$task_guard" ./cmd/server ./internal/store
sqlite_test "$task_server" ./cmd/server
sqlite_test "$task_store" ./internal/store
timeout 25m "$task_heavy" env GOFLAGS=-p=2 GOMAXPROCS=2 TMPDIR="$task_tmp" go vet ./...

check_selection() {
  timeout 25m "$task_heavy" env GOFLAGS=-p=2 GOMAXPROCS=2 TMPDIR="$task_tmp" \
    GO_TEST_SHARD_SELECTION=dialect GO_TEST_LIST_FLAGS='-p 1 -vet=off' \
    ../scripts/ci/go-test-shard.sh check "$1" "$2"
}
check_selection ./cmd/server 12
check_selection ./internal/store 4
```

| Check | Exit |
| --- | ---: |
| MySQL container start and scratch schema setup | 0 each |
| MySQL isolated baseline and follow-up timings | 0 each |
| MySQL server authorization and detail selection | 0 |
| MySQL focused store selection | 0 |
| MySQL store differential and size selection | 0 |
| MySQL OAuth index and migration 50 | 0 |
| MySQL container removal | 0 |
| PostgreSQL container start and scratch schema setup | 0 each |
| PostgreSQL server authorization and detail selection | 0 |
| PostgreSQL store selection | 0 |
| PostgreSQL container removal | 0 |
| SQLite static guards in server and store | 0 |
| SQLite focused server and store selections | 0 each |
| `go vet ./...` | 0 |
| CI dialect selection checks for server and store | 0 each |

The tests cover changes after admission and on the next request during a
stale window, then after the installed source reloads. They exercise session
and bearer revocation, workspace demotion, a private ancestor, guest team
membership and removal, archived detail, and restricted document links.
They also compare alias precedence against the installed reader and check
that a journal-off delivery rejects a removed membership.

Earlier MySQL attempts exited 1 for an oversized retained work charge,
a direct handoff that retried a denied request, and scratch database setup
errors. The retained charge now excludes temporary body allocations, and
direct handoffs return the denial. The database retries used a scratch
account with schema creation privileges and a URL for the OAuth upgrade
test. A store batch hit the MySQL memory cap and exited 1. The split store
runs passed at the same cap. An earlier SQLite store run exited 1 because
the fixture tried to install a bounded source with an inline team array.
The duplicate inline team case runs through the compatibility reader.

A diagnostic printed a disposable MySQL password. The password was rotated
and the scratch instances were removed. A cold Go compiler briefly reduced
available host memory below 25% during the MySQL store build.

### Open items

The alias lookup can still scan project keys when a catalog checkpoint is
missing. Journal-off, catalog repair, and legacy inline paths can scan
canonical aliases to preserve precedence. Team policy reads stay scoped to
the referenced teams and ancestors.

The PostgreSQL server run measured stale HTTP p50 / p95 of 155.838 / 194.700
ms for sessions and 174.817 / 185.764 ms for bearer requests. The 150 ms p95
target applies to the capped MySQL fixture. Production timing remains
unmeasured.

## PostgreSQL catalog coverage follow-up

The paired runs used the unchanged `TestScaleProjectDetailRequestWork`
benchmark at `eea979c95` and `d8eaa2e2d`. Each run
used a fresh scratch database with 1,000 unrelated projects, 400 teams,
and 400 OAuth applications. It recorded 25 serial stale requests per
credential and nine samples for each warm path and forced bearer fallback.
The remote host had two CPUs. PostgreSQL 17.12 ran in `postgres:17-alpine`
with `jit=off`. MySQL 8.4.13 ran in `mysql:8.4` with a 256 MiB InnoDB buffer
pool. Both containers had a 1,500 MiB memory and swap limit.

### Query diagnosis

The baseline SQL span was 171.6–172.8 ms at p50 across credentials. In a
separate diagnostic run, `pg_stat_statements` attributed 4,098.820 ms of
server execution across 25 stale session requests to two statements. The
size preflight and ordered alias-header read each ran the same candidate
lookup, averaging 82 ms each. The eight inline-field checks together
averaged 1.509 ms per request. A loopback `SELECT 1` averaged 0.061 ms and a
read-only repeatable-read begin plus rollback averaged 0.115 ms.

In `EXPLAIN (ANALYZE, BUFFERS)`, PostgreSQL estimated one canonical project
row and found 1,001. The catalog anti-join used the workspace and field
prefix of its index, examined an average of 501 catalog rows per project,
and removed 500,500 rows with the join filter. The lookups hit shared
buffers with zero physical reads. The existing catalog primary key covers
workspace, field, and record key. MySQL used that key for one catalog
lookup per project, with 16.0 ms for the preflight and 15.6 ms for the
header read in `EXPLAIN ANALYZE`. PostgreSQL repeated the same anti-join
under forced generic and custom prepared plans, with execution times of
104.0–105.4 ms and planning below 0.4 ms.

PostgreSQL now uses `EXCEPT` to subtract the keys of non-omitted catalog
rows from the canonical project keys when a checkpoint is missing or
reports omissions. It unions the uncovered keys with the catalog alias
matches. The snapshot still verifies the alias against canonical records
in collection order and reads the selected project's policy in the same
repeatable-read transaction. The handler still checks live credentials
and access before delivery. The query uses existing indexes and requires
no schema migration. `TestScaleProjectDetailCatalogGaps` verifies that a
missing or omitted catalog row preserves the earlier canonical slug match.

The new plan uses `HashSetOp Except` and visits each key set once per
statement. Generic and custom prepared plans took 2.7–2.9 ms. Execution
times below come from `EXPLAIN (ANALYZE, BUFFERS)` and exclude planning.
The means come from 25 stale session requests in `pg_stat_statements`.

| PostgreSQL snapshot query | Server mean, ms | Explain execution, ms | Shared buffer hits |
| --- | ---: | ---: | ---: |
| Candidate size preflight | 81.969 → 2.005 | 106.935 → 3.766 | 76,994 → 853 |
| Ordered alias headers | 81.984 → 1.897 | 104.985 → 2.719 | 77,000 → 859 |

### Paired benchmark timings

Cells show p50 / p95 in milliseconds, before → after.

| HTTP request | PostgreSQL | MySQL | SQLite |
| --- | ---: | ---: | ---: |
| Stale session | 172.840 / 177.370 → 11.282 / 12.337 | 30.821 / 47.468 → 30.740 / 32.201 | 7.600 / 9.379 → 7.577 / 8.014 |
| Stale bearer | 191.580 / 196.186 → 31.764 / 33.195 | 31.818 / 33.067 → 32.479 / 33.339 | 25.759 / 27.005 → 26.008 / 27.246 |
| Warm session | 1.816 / 3.306 → 1.720 / 3.170 | 2.002 / 2.673 → 2.022 / 2.541 | 0.465 / 0.817 → 0.421 / 0.817 |
| Warm bearer | 20.833 / 23.846 → 20.885 / 22.874 | 3.470 / 3.583 → 3.559 / 3.726 | 18.218 / 19.504 → 17.768 / 19.361 |
| Forced bearer fallback | 192.036 / 199.416 → 31.765 / 35.160 | 31.442 / 32.255 → 32.223 / 33.223 | 24.929 / 27.130 → 26.088 / 26.776 |

| PostgreSQL stale request span | Session | Bearer |
| --- | ---: | ---: |
| Session admission | 0.202 / 0.289 → 0.168 / 0.223 |   |
| Bearer admission |   | 8.675 / 12.995 → 8.074 / 12.584 |
| Authorization | 172.080 / 176.601 → 10.704 / 11.692 | 171.824 / 174.271 → 11.323 / 14.384 |
| Point policy | 171.442 / 175.966 → 10.177 / 11.021 | 171.335 / 173.925 → 11.041 / 11.679 |
| Point read | 171.443 / 175.968 → 10.177 / 11.022 | 171.341 / 173.926 → 11.042 / 11.680 |
| Live credential | 0.223 / 0.252 → 0.155 / 0.176 | 8.792 / 9.010 → 8.619 / 13.121 |
| Live access | 0.231 / 0.256 → 0.195 / 0.216 | 0.350 / 0.380 → 0.301 / 1.569 |
| SQL statements | 171.636 / 176.168 → 10.449 / 11.433 | 172.768 / 175.056 → 12.306 / 15.110 |

Stale requests issued 32 session statements and 35 bearer statements in both
PostgreSQL runs. Statement time overlaps the authorization spans. The repeat
on a second fresh PostgreSQL database measured p95 of 12.448 ms for sessions
and 34.122 ms for bearer requests.

### PostgreSQL follow-up verification

Commands ran from `api/`. The test selectors come from the preceding
verification block, with `TestScaleProjectDetailCatalogGaps` added to the
store selectors. Each DSN refers to a scratch database on loopback.
The timing runs used `eea979c95` for baseline and `d8eaa2e2d` for follow-up.
Each database container was removed before the next one started.

~~~sh
task_heavy="$HOME/.flow-local/heavy.sh"
task_tmp=/tmp/codex-pg-stale-310

# PostgreSQL start
timeout 25m "$task_heavy" docker run -d --memory 1500m --memory-swap 1500m \
  --name flow-codex-pg-stale-310-postgres --publish 127.0.0.1::5432 \
  --env-file "$task_tmp/postgres.env" postgres:17-alpine -c jit=off

# MySQL start
timeout 25m "$task_heavy" docker run -d --memory 1500m --memory-swap 1500m \
  --name flow-codex-pg-stale-310-mysql --publish 127.0.0.1::3306 \
  --env-file "$task_tmp/mysql.env" mysql:8.4 --innodb-buffer-pool-size=256M
~~~

~~~sh
task_store="${task_store/ProjectDetailJournalOff/ProjectDetailCatalogGaps|ProjectDetailJournalOff}"
task_mysql_store="${task_mysql_store/ProjectDetailJournalOff/ProjectDetailCatalogGaps|ProjectDetailJournalOff}"
task_race='^Test(BorrowedSourceOriginGuard|ScalePointProjectDetailRecovery|ScaleProjectDetail(CatalogGaps|JournalOff)|ScaleResourceRead(Differential|LargeOwnershipAndErrors|InheritedSnapshotPoolOne|NativeWireTarget|RevokedAuthority|UnrelatedCountBound|NativeDuplicateReferences))$'

database_test() {
  local driver=$1 dsn=$2 package=$3 selector=$4 deadline=$5
  shift 5
  timeout 25m "$task_heavy" env GOFLAGS=-p=2 GOMAXPROCS=2 TMPDIR="$task_tmp" \
    FLOW_TEST_DATABASE_DRIVER="$driver" FLOW_TEST_DATABASE_URL="$dsn" \
    go test -p 1 -vet=off "$package" -run "$selector" -count=1 -v -timeout="$deadline" "$@"
}
sqlite_test() {
  local package=$1 selector=$2 deadline=$3
  shift 3
  timeout 25m "$task_heavy" env -u FLOW_TEST_DATABASE_DRIVER -u FLOW_TEST_DATABASE_URL \
    GOFLAGS=-p=2 GOMAXPROCS=2 TMPDIR="$task_tmp" \
    go test -p 1 -vet=off "$package" -run "$selector" -count=1 -v -timeout="$deadline" "$@"
}

database_test postgres "$pg_before_dsn" ./cmd/server "$task_timing" 8m
database_test postgres "$pg_after_dsn" ./cmd/server "$task_timing" 8m
database_test postgres "$pg_repeat_dsn" ./cmd/server "$task_timing" 8m
database_test mysql "$mysql_before_dsn" ./cmd/server "$task_timing" 8m
database_test mysql "$mysql_after_dsn" ./cmd/server "$task_timing" 8m
sqlite_test ./cmd/server "$task_timing" 8m # At each revision.

database_test postgres "$pg_server_dsn" ./cmd/server "$task_server" 14m
database_test postgres "$pg_store_dsn" ./internal/store "$task_store" 14m
database_test mysql "$mysql_server_dsn" ./cmd/server "$task_server" 14m
database_test mysql "$mysql_store_dsn" ./internal/store '^TestScaleProjectDetailCatalogGaps$' 8m
database_test mysql "$mysql_store_dsn" ./internal/store "$task_mysql_store" 10m
database_test mysql "$mysql_store_dsn" ./internal/store "$task_store_size" 10m
database_test mysql "$mysql_store_dsn" ./internal/store "$task_mysql_oauth" 8m
database_test mysql "$mysql_differential_dsn" ./internal/store '^TestScaleResourceReadDifferential$' 10m
database_test mysql "$mysql_oauth_dsn" ./internal/store "$task_mysql_oauth" 8m
database_test mysql "$mysql_size_dsn" ./internal/store '^TestScaleResourceRead(LargeOwnershipAndErrors|UnrelatedCountBound)$' 10m
sqlite_test ./cmd/server "$task_server" 14m
sqlite_test ./internal/store "$task_store" 14m
GOGC=35 GOMEMLIMIT=4200MiB sqlite_test ./internal/store "$task_race" 14m -race

timeout 25m "$task_heavy" env -u FLOW_TEST_DATABASE_DRIVER -u FLOW_TEST_DATABASE_URL \
  GOFLAGS=-p=2 GOMAXPROCS=2 TMPDIR="$task_tmp" \
  go test -p 1 -vet=off -run "$task_guard" -count=1 -timeout=14m ./cmd/server ./internal/store
timeout 25m "$task_heavy" env -u FLOW_TEST_DATABASE_DRIVER -u FLOW_TEST_DATABASE_URL \
  GOFLAGS=-p=2 GOMAXPROCS=2 TMPDIR="$task_tmp" \
  go test -p 1 -vet=off -run "$task_guard" -count=1 -timeout=14m \
  ./internal/boundedcrdt ./internal/codehost ./internal/coding ./internal/llmproxy
timeout 25m "$task_heavy" env GOFLAGS=-p=2 GOMAXPROCS=2 TMPDIR="$task_tmp" go vet ./...
for task_target in './cmd/server 12' './internal/store 4'; do
  read -r task_package task_shards <<< "$task_target"
  timeout 25m "$task_heavy" env GOFLAGS=-p=2 GOMAXPROCS=2 TMPDIR="$task_tmp" \
    GO_TEST_SHARD_SELECTION=dialect GO_TEST_TIMINGS=../scripts/ci/go-test-timings-dialect.json \
    GO_TEST_LIST_FLAGS='-p 1 -vet=off' \
    ../scripts/ci/go-test-shard.sh check "$task_package" "$task_shards"
done
~~~

Plan diagnostics ran `database_test` with `task_timing`, an 8-minute timeout,
and `-overlay="$task_tmp/detail-diag-overlay.json"` in separate scratch
databases. The PostgreSQL diagnostic instance loaded `pg_stat_statements`
and reset its counters before the stale session samples. The overlay ran
`EXPLAIN (ANALYZE, BUFFERS, SETTINGS)`, `PREPARE`, and `EXPLAIN EXECUTE`
with forced custom and generic plans on PostgreSQL and `EXPLAIN ANALYZE`
on MySQL. Cleanup ran `docker rm -f -v` through `heavy.sh` on each task
container and removed the scratch files.

| Check | Exit |
| --- | ---: |
| PostgreSQL and MySQL container starts, scratch setup, and removals | 0 each |
| PostgreSQL, MySQL, and SQLite paired benchmarks | 0 each |
| PostgreSQL repeat benchmark and PostgreSQL and MySQL plan diagnostics | 0 each |
| Two exploratory overlays that failed to match the captured SQL text | 1 each |
| Server authorization and detail tests on PostgreSQL, MySQL, and SQLite | 0 each |
| Store recovery, authorization, and catalog gap tests on PostgreSQL, MySQL, and SQLite | 0 each |
| Initial grouped MySQL store-size run and subsequent OAuth test | 1 each |
| MySQL store differential, size, and OAuth index tests on separate retry databases | 0 each |
| SQLite static guards in server and store and the other API packages | 0 each |
| SQLite race run for the store detail and source-origin tests | 0 |
| `go vet ./...` | 0 |
| CI dialect selection checks for server and store | 0 each |

The grouped MySQL store run hit the container memory cap and the subsequent
OAuth test could not connect. The isolated retries passed at the same cap.
A Go compile briefly took available host memory below 25%. The measurements
apply to the capped local benchmark fixture.
