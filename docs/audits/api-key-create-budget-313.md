# #313 Personal API key creation at the metadata page limit

## Root cause

`createAPIKeyWithStore` declared `teams` as a complete field in its append scope. The scoped writer decoded that field from the transaction's stored preimage. In the reproduction, `loadScopedMetadataRecordRows` reached the 51st team row and returned `ErrMetadataPageBudget` before the callback could validate the one requested ID. The generic mutation responder returned HTTP `500` with an empty `Retry-After` header. The server log recorded `metadata page budget too small`. [Scoped writer](../../api/internal/store/scoped_access.go#L528) · [Row limit](../../api/internal/store/metadata_record_scope.go#L449)

## Fix and behavior

The append scope reads the API key permission and the normalized, distinct team IDs supplied by the caller. The callback checks the selected rows for existence and archival and applies the existing content-visibility rules using the actor's live team grants and the selected teams' ancestor policy. Unknown, archived, and out-of-scope IDs receive `400`. [Create handler](../../api/cmd/server/cold_dispatch_api_keys.go#L75) · [Team policy](../../api/internal/store/authorization_policy.go#L49)

The regression uses a workspace with 55 team records and requests `read` and `write` scopes for one team. Before the fix it received `500`. The fixed endpoint returns `201` with the requested restriction and scopes. Selecting 48 teams exceeds the 50-record limit once the append also accounts for the permission, actor, and new key records. That request returns `503` with `Retry-After: 2` and releases its idempotency claim. The test checks the canonical API key records and the creation event count after each refusal and retries with the same idempotency key. [Regression test](../../api/cmd/server/api_key_create_budget_test.go)

## Verification

Go commands ran from `api/` through `~/.flow-local/heavy.sh` with `GOFLAGS=-p=2` and `GOMAXPROCS=2`.

| Check | Command | Exit |
| --- | --- | ---: |
| Read the issue | `gh issue view 313` | 0 |
| SQLite reproduction on the original handler | `go test ./cmd/server -run '^TestScaleAPIKeyCreateTeamBudget$' -count=1 -timeout 5m` | 1 |
| SQLite route and receipt tests | `go test ./cmd/server -run "$sqlite_routes" -count=1 -timeout 15m` | 0 |
| MySQL 8.4 and PostgreSQL 17, one Docker container at a time | `go test ./cmd/server -run '^(TestScaleAPIKeyCreateTeamBudget\|TestAPIKeyAndMCPSettingsRoutes)$' -count=1 -timeout 15m` | 0 each |
| SQLite server guards | `go test -p 1 ./cmd/server -run "$guards" -count=1 -timeout 24m` | 0 |
| SQLite store guards | `go test -p 1 ./internal/store -run "$guards" -count=1 -timeout 24m` | 0 |
| SQLite server scale tests | `go test -p 1 -json ./cmd/server -run '^TestScale' -count=1 -timeout 24m` | 1 |
| SQLite store scale tests | `go test -p 1 -json ./internal/store -run '^TestScale' -count=1 -timeout 24m` | 0 |
| SQLite server plain shard 6 | `go test -p 1 -json ./cmd/server -run "$sqlite_plain_shard" -count=1 -timeout 24m` | 1 |
| SQLite server race shard 22, first run | `timeout 28m go test -p 1 -race -json ./cmd/server -run "$sqlite_race_shard" -count=1 -timeout 24m` | 124 |
| SQLite server race shard 22, remaining tests | `timeout 28m go test -p 1 -race -json ./cmd/server -run "$sqlite_race_remaining" -count=1 -timeout 24m` | 0 |
| Go vet | `go vet -p 1 ./...` | 0 |
| MySQL and PostgreSQL dialect shard 10 | `go test -p 1 -json ./cmd/server -run "$dialect_shard" -count=1 -timeout 20m` | 1 each |
| SQLite, MySQL, and PostgreSQL queued credential baseline | `go test -p 1 -overlay="$baseline_overlay" -json ./cmd/server -run '^TestScaleQueuedKeyRechecksCurrentScope$' -count=1 -timeout 10m` | 1 each |
| SQLite integration worker baseline | `go test -p 1 -overlay="$baseline_overlay" -json ./cmd/server -run '^TestIntegrationWorkerNearLimit$' -count=1 -timeout 10m` | 1 |

```sh
sqlite_routes='^(TestScaleAPIKeyCreateTeamBudget|TestAPIKeyAndMCPSettingsRoutes|TestAPIKeyScopesAndTeamProjection|TestAPIKeyScopeAuthorization|TestAPIKeyGranularScopesAndRotation|TestAPIKeyFullAccessAndMetadataUpdate|TestScaleActivationMutationScratchBudget|TestHTTPCreate.*)$'
guards='Guard|Inventory|Reviewed|Invariant|Boundar|Callers|ColdContext|ResidentImageReaders|BorrowedSourceOrigin|WriterCoverage|Sweep'
```

The first combined guard build exited `1` after the compiler processes were killed under memory pressure. Both package-by-package guard checks in the table completed the full selector.

`../scripts/ci/go-test-shard.sh check ./cmd/server <count>` exited `0` with `CHECK_PATTERNS=1` for SQLite plain (`8`), SQLite race (`36`), MySQL (`12`), and PostgreSQL (`12`). The script's `run` command generated each selector using the same `SHARD_SCOPE` as its partition check.

```sh
sqlite_plain_shard=$(SHARD_SCOPE=plain ../scripts/ci/go-test-shard.sh run ./cmd/server 6 8)
sqlite_race_shard=$(SHARD_SCOPE=race ../scripts/ci/go-test-shard.sh run ./cmd/server 22 36)
sqlite_race_remaining='^(TestAttachmentUploadFormErrors|TestBuiltinFlowAgentIsInstalledAtStartupWhenEnabled|TestFetchGitLabReviewSnapshotPagingKeepsOlderGitLabChangesFallback|TestForwardingThroughServerHandler|TestGitLabReviewDecisionsPassTheHostRefusalThrough|TestHeuristicNoLongerSuggestsCreatorAsAssignee|TestMissingAssetNeverAnswersHTML|TestPagedMetadataHandoffIsPerViewerAndSingleUse|TestPeerRequestsAnswerFromDiskOnly|TestRankSimilarIssuesFoldsSynonymsAndSkipsLinked|TestReferenceAuthorizationDifferential|TestReleaseCIAutomationsAndOutputsIsolatePrivateIssues|TestReleaseWithoutManifestIsListed|TestResidualProducerUploadAuthorization|TestSCIMExistingAccountIsInvitedNotEnrolled|TestSCIMNativeDirectoryDifferential|TestScaleBSignedStringSourceDifferential|TestScaleDetachedPagedBootstrapReleasesProducer|TestScaleSyncV2JSONSizes|TestScaleTombstonesUseRecordedGrantsAndStringVersions|TestScaleTransferMeasurement|TestSecurityHeadersDefaultsOnAPIHealthAndErrors|TestTriageCandidateIndexMatchesScan|TestTriageTeamMoveMembershipRemovedConcurrently|TestWorkspaceAgentAndFeaturePolicies|TestWorkspaceDeletionCannotBeCanceledOncePurging)$'
dialect_shard=$(GO_TEST_SHARD_SELECTION=dialect GO_TEST_TIMINGS=../scripts/ci/go-test-timings-dialect.json SHARD_SCOPE="$dialect" ../scripts/ci/go-test-shard.sh run ./cmd/server 10 12)
```

The SQLite server scale run completed 393 tests (375 passed and 17 skipped). Each dialect shard completed 70 tests. The only failure in these runs was `TestScaleQueuedKeyRechecksCurrentScope`. It received `credential access was revoked` from the queued MCP call, which expected an empty successful result. The baseline runs used a Go source overlay of base commit `088e1bbef` and reproduced the failure on all three databases. All test containers and their volumes were removed after their checks. [Queued credential test](../../api/cmd/server/grants_test.go#L55)

The SQLite plain shard completed 356 tests (350 passed and five skipped). `TestIntegrationWorkerNearLimit` exceeded its CPU margin in the warm inline case. It measured 2.58 seconds against a 2.49-second limit. The base commit reproduced that assertion at 2.51 seconds against a 2.39-second limit. [Integration worker test](../../api/cmd/server/integration_ownership_test.go#L112)

The first race run hit the 28-minute command limit after 70 tests passed. The follow-up ran the 26 tests without completion events. Together the runs covered all 96 tests in the shard, with 95 passes and one skip. The API key regression passed in the first run.
