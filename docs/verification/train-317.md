# Merge train #317 verification

Train tip `a56175b3b` on `037cbc1d5`. Changes under test at `f33a4c935`.

## Production image smoke

The MySQL service passed its health check. The API container exited `1`
because the scratch image had no `/tmp`. The train image reproduced exit `1`
with both databases. Its logs showed `startup metadata preparation ready=true`
followed by `check free space for metadata spool: no such file or directory`.
Restricted MySQL had already initialized application journal capture. The spool
check and the missing directory were present on `037cbc1d5`. The green Container
run for that commit skipped the production smoke job.
[PR smoke job](https://github.com/leozhengliu-pixel/flow/actions/runs/47887503880/job/146868463324),
[main smoke job](https://github.com/leozhengliu-pixel/flow/actions/runs/47846946757/job/146725132914)

`888eb9c36` adds a mode `1777` `/tmp` for the unprivileged API user.
`784aa668b` makes the smoke script print API logs before cleanup on early exit
or health timeout. The Linux amd64 API build and Docker overlay build exited
`0`. The overlay used that API binary, the production web assets, and the same
`/tmp` copy as the corrected Dockerfile. The CI smoke commands passed health,
registration, email verification, and sign-in.
[`Dockerfile`](../../Dockerfile), [`container-smoke.sh`](../../scripts/ci/container-smoke.sh)

| `scripts/ci/container-smoke.sh` service | Native database exit | CI amd64 digest exit |
| --- | --- | --- |
| MySQL 8.4 | 0 | 0 (`dda33f32f0a2`) |
| PostgreSQL 17 Alpine | 0 | 0 (`f9cf3e1f0066`) |

The full corrected `docker build` with the CI arguments `--platform linux/amd64`,
`VERSION=smoke`, `VCS_REF=f33a4c935`, and `PREVIOUS_RELEASE_IMAGE=no-previous-release`
exited `1` on each attempt. The failures occurred while fetching Go or Node
base-image metadata or waiting on the npm registry during `npm ci`.

## CodeQL reflected XSS

CodeQL followed request-derived data to the bootstrap spool's forwarding
`Write` and the raw create receipt body write. `ae47b58bf` uses `io.Copy` for
the first page after setting the JSON content type on the copy destination.
The create receipt sets `Content-Type: application/json; charset=utf-8` and
`X-Content-Type-Options: nosniff` after restoring saved headers and before
writing the status and body. `f33a4c935` applies the no-sniff header to both
bootstrap modes to preserve response parity. The first-page, bootstrap parity,
and create receipt selections exited `0` on SQLite, MySQL, and PostgreSQL.
[`legacy_stream.go`](../../api/cmd/server/legacy_stream.go),
[`issue_records_api.go`](../../api/cmd/server/issue_records_api.go),
[`create_receipts.go`](../../api/cmd/server/create_receipts.go)

The bootstrap change follows `writeResourceConnection`, which declares JSON on
the destination writer before `io.Copy`. CodeQL models that copy as a body write
and excludes writers with an explicit non-HTML content type from this query. The
CodeQL CLI was unavailable locally, so the PR scan must confirm both alerts clear.
[`public_api_resources.go`](../../api/cmd/server/public_api_resources.go#L1387),
[Response model](https://github.com/github/codeql/blob/main/go/ql/lib/semmle/go/frameworks/stdlib/NetHttp.qll),
[XSS sink model](https://github.com/github/codeql/blob/main/go/ql/lib/semmle/go/security/Xss.qll)

## Document authorization writer

`TestScaleAuthorizationWriters/document-acl` assumed that every document insert
advanced the epoch. Migration 48 preserves the epoch when a document is first
inserted into split storage with no inline documents. There is no existing access
to revoke. The insert advances the record version, source revision, and journal
head. The sync cache keys include the head and source revisions. Sync projects
the new version through the current record policy and rechecks the live access
stamp at delivery. The client applies same-epoch upserts and invalidates its
document directory from the affected records. Existing edit grants stay valid.
[`sync_v2.go`](../../api/cmd/server/sync_v2.go),
[`sync_shared_cache.go`](../../api/cmd/server/sync_shared_cache.go),
[`event_access.go`](../../api/internal/store/event_access.go),
[`sync-client.ts`](../../web/src/lib/sync-client.ts)

`2ee6fb8bc` pins no epoch advance for that first insert and requires an advance
for ACL updates, deletion, reinsertion, inline changes, and a split insert over
an inline document. The test also checks the atomic journal transaction. The new
`TestScaleSyncFirstDocumentInsertKeepsEpoch` exercises both bounded modes. A team
member receives the version-one summary. A workspace member outside the team
scans past the same change without receiving the document. The writer guard and
delivery test exited `0` in focused runs on all three databases.
[`journal_test.go`](../../api/internal/store/journal_test.go),
[`sync_access_race_test.go`](../../api/cmd/server/sync_access_race_test.go)

## Document body socket

`TestDocumentBodySocketRetriesStaleDenial` tried to invalidate a role check by
inserting a new document. With migration 48, the injected denial still matched
the live epoch and the socket correctly treated it as current. The production
epoch recheck is identical on `037cbc1d5` and `a56175b3b`. `2ee6fb8bc` changes
an unrelated document's ACL and asserts that the epoch advances. It verifies
retry of the stale denial and revocation on a confirmed denial. The test exited
`0` on all three databases, including SQLite server shard 7/8.
[`document_body_delta_test.go`](../../api/cmd/server/document_body_delta_test.go),
[server 7/8 job](https://github.com/leozhengliu-pixel/flow/actions/runs/47887503880/job/146879899404)

## Near-limit worker

The CI bounded inline retry took 2.854 s of process CPU for a 16,711,695-byte
payload, above the `1.25x + 250ms` ceiling against the 2.066 s literal split
case. On `037cbc1d5`, the non-race atomic-coverage test passed in 49.16 s
standalone and 49.93 s in the matching SQLite server 6/8 selection. The baseline
shard run was stopped after the worker passed. The train also passed a standalone
local run, so the timing was sensitive to the runner and surrounding tests.
[server 6/8 job](https://github.com/leozhengliu-pixel/flow/actions/runs/47887503880/job/146879899392)

Profiling the train showed repeated reads of the entire SQLite root BLOB for
`SUBSTR` queries during retry. `ec8a17863` coalesces these reads for admitted
integration claim and retry transactions into SQL pages up to 1 MiB, charges
the larger buffers to the metadata work budget, and keeps 16 KiB parser pages.
The page test checks query count, exact bytes, memory admission, and release.
The original CPU ceiling passed on SQLite in shard 6/8 (111.19 s wall time)
and on fresh MySQL (175.28 s wall time), both exit `0`. PostgreSQL exited `1`
on main and the fixed tip after a database backend was OOM-killed during fixture
setup, before the comparison completed.
[`inline_root_write.go`](../../api/internal/store/inline_root_write.go),
[`collection_snapshot.go`](../../api/internal/store/collection_snapshot.go),
[`inline_root_pages_test.go`](../../api/internal/store/inline_root_pages_test.go)

## Verification commands

Go commands ran from `api/` through `~/.flow-local/heavy.sh` with `GOMAXPROCS=2`.
The shard runs used `go-test-shard.sh list` and `go-test-binary.sh` with the
matching CI scope and non-race atomic-coverage binaries.

| Command or selection | Environment | Exit |
| --- | --- | --- |
| CI store shard 2/3, server shards 6/8 and 7/8 | SQLite | 0 each |
| `go test -p 1 ./internal/store -count=1 -run '^(TestInlineRootScopedPages\|TestScaleAuthorizationWriters\|TestSchemaMigrationsAreVersionedAndIdempotent\|TestWorkspaceAuthorizationEpochScope)$'` | SQLite | 0 |
| `./cmd/server` focused bootstrap, create receipt, document delivery, and socket retry tests | SQLite, MySQL, PostgreSQL | 0 each |
| `go test -p 1 ./cmd/server ./internal/store -count=1 -run 'Guard\|Inventory\|Reviewed\|Invariant\|Boundar\|Callers\|ColdContext\|ResidentImageReaders\|BorrowedSourceOrigin\|WriterCoverage\|Sweep'` | SQLite | 0 |
| `go vet ./...` | Go packages | 0 |
| `go-test-shard.sh check` | SQLite, MySQL, and PostgreSQL store and server partitions | 0 |
| `sh -n scripts/ci/container-smoke.sh` | Shell syntax | 0 |
| `mysql-capture` store selection and focused document authorization | MySQL with binlog trust disabled | 0 each |
| CI store shard 3/4 | MySQL, fresh service | 0 |

The final store Scale command was
`go test -p 1 -timeout=26m -v ./internal/store -run '^TestScale' -count=1`.
It used a fresh, capped service per database (`1500m`) and reduced database
caches. MySQL used the CI trigger permissions in the disposable service.

| Database | Test time (command wall time) | Go exit | Database state at cleanup |
| --- | --- | --- | --- |
| PostgreSQL 17 Alpine | 506.7 s (587 s) | 0 | Running, `OOMKilled=false` |
| MySQL 8.4 | 897.9 s (907 s) | 0 | Running, `OOMKilled=false` |

Both runs passed `TestScaleAuthorizationWriters`. An initial PostgreSQL
invocation exited `1` at build time because the shared Go cache was missing
artifacts. The two completed Scale runs used a task-local cache.

The lead stopped local full shard reruns. MySQL shard 1/4 exited `1` after the
database container was OOM-killed (container exit `137`). PostgreSQL shard 3/4
exited `1` after a backend OOM, and the writer guard passed after recovery.
Three heap-budget tests from an earlier PostgreSQL shard attempt exited `0`
when run separately on fresh services on both main and the fixed tip. GitHub
CI is authoritative for the full shard matrix, the clean production image
build, and the CodeQL scan.
