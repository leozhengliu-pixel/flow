# Package 7 rebase and verification

Replayed 25 commits from `0e7fba7c6` onto `origin/main` at `eca0fe6ab`. The rebase ended at `123361fca44b51e2e7784886aaa59a1aebba78fa`. The original 53-job repair report is available with `git show 0e7fba7c6:result.md`.

## Rebase conflicts

| Original commit | File | Resolution |
| --- | --- | --- |
| `46b85f794`, `5ea894305` | `CHANGELOG.md` | Kept the main and fix-forward Unreleased entries. |
| `46b85f794`, `34b6675e9`, `606edfac2` | `api/internal/store/borrowed_source_origin_guard_test.go` | Recomputed SHA-256 pins against the merged source, preserving main’s label tombstone changes and the fix-forward bootstrap, schedule and discussion updates. |
| `04d536e6d` | `api/cmd/server/issue_point_write_race_test.go` | Kept main’s authenticated team PATCH for epoch revocation. The route admits the mutation and checks that the privacy change took effect. |
| `12dcbb207` | `api/cmd/server/cold_read_thread_subscriptions_test.go` | Kept main’s reload before resetting the owner’s fixture after the probe commits. Both branches made the same reload. |
| `f68ca2ff5` | `api/internal/store/label_burst_test.go` | Kept main’s `label directory fixture` cold context, which admits the same directory write and retains the migration 51 assertions. |
| `2599c873b` | `api/cmd/server/public_directory_test.go` | Kept main’s owned member read and admitted handoff fixture. |
| `aec05719e` | `api/cmd/server/large_issue_releases_test.go` | Kept main’s peer serving-store write and persistence assertions. Retained the fix-forward release writer’s stale-generation retry. |
| `606edfac2` | `api/internal/store/bootstrap_issue_walk.go`, `api/internal/store/issue_query.go` | Passed main’s dialect through the query builder and kept tombstone filtering. The scoped SQLite bootstrap binds both TEXT and BLOB issue keys. |

The project-list handoff and project-point budget changes matched main. The read-leaf fixture uses main’s installed view built after all three workspaces exist. Main’s worker-chat transcript fixture applied without a conflict.

## Planning bootstrap order

The writer depended on restricted SQL walks arriving in outline order. It could move the outline cursor backward, emit an issue twice, or emit an outline for an issue whose body was still to come. The hardening streams the matching prefix of each 400-ID selection and retains out-of-order bodies under the issue scan work budget. It writes retained bodies at their outline positions and uses the outline when a body is absent.

`TestPlanningBootstrapPreservesOutlineOrderAcrossBatches` interleaves 505 favorite issues with outline-only issues. It reverses the retained outlines while keeping the real SQL walk in storage order and checks the order both within and across batches. The pre-fix SQLite run exited `1` with 1,541 entries for 523 outlines. The test compares every output ID to its outline position and checks the description and summary flag.

## Failures and baseline comparisons

- `TestTemplateTeamReach` exited `1` on PostgreSQL at both `0e7fba7c6` and the rebased code. Two workspaces reused an intake token in the same database, and the second request picked up the first workspace's address. `17a51361f` gives each workspace its own fixture token.
- The opt-in `TestIssueSearchCandidateProjectionTiming` exited `1` on all three engines at both `0e7fba7c6` and the rebased code. The assertion expected one projection column where the query supplies two. `7ba736115` checks both columns and compares the projections with the observed query bindings.
- `TestProjectProgressFullIssueWriteReadBudget` failed on the original SQLite branch at size 1. The fixture expects project headers in the policy-only installed image. A diagnostic using persisted rows and explicit cold admission reached the SQL assertion and counted 401 project reads at size 400 and 2,001 at size 2,000 on SQLite and PostgreSQL. The original test checks a budget of one read per mutation. Early size-2,000 attempts filled the host's temporary filesystem. Retries with disk-backed scratch space reached the fixture assertion at all three sizes on every engine.
- MySQL's first container exhausted its memory limit during the large release cases. The database went offline and returned connection errors. The replacement kept the 1,500 MiB cap and used smaller buffers. The affected tests were retried.
- The restricted MySQL upgrade fixture requires binary logging and disabled trigger creator trust. It initially rejected the matrix container's settings. A fresh container with those settings let the upgrade and denied-view-DROP fixtures both exit `0`.

## Verification

The Go test selection is the union of top-level tests changed in the original 25 commits and main’s four commits, callers of changed helpers in the same test files, tests recorded in the original repair report, and the new ordering regression. The tests ran individually from their package directories. Go commands used `~/.flow-local/heavy.sh`, `GOFLAGS=-p=2`, and `GOMAXPROCS=2`.

```bash
go build -o "$scratch/flow-server" ./cmd/server
go vet ./...
go test -c -tags integration -o "$scratch/server.test" ./cmd/server
go test -c -tags integration -o "$scratch/store.test" ./internal/store
"$binary" -test.run 'Guard|Inventory|Reviewed|Invariant|Boundar|Callers|ColdContext|ResidentImageReaders|BorrowedSourceOrigin|WriterCoverage|Sweep' -test.count=1 -test.parallel=1
"$binary" -test.run "^$test$" -test.count=1 -test.timeout=14m -test.parallel=1 -test.v
```

| Check | Exit |
| --- | --- |
| `git fetch origin` | 0 |
| `go build` | 0 |
| `go vet ./...` | 0 |
| `go test -c -tags integration ./cmd/server` | 0 |
| `go test -c -tags integration ./internal/store` | 0 |
| SQLite guards in `./cmd/server` | 0 |
| SQLite guards in `./internal/store` | 0 |
| MySQL 8.4 container startup, CI grants and removal | 0 / 0 / 0 |
| PostgreSQL 17 container startup, scratch database setup and removal | 0 / 0 / 0 |

External Go tests used the existing `FLOW_TEST_DATABASE_DRIVER` and `FLOW_TEST_DATABASE_URL` fixture settings. Each column records the exit in that database environment. A fixture that opens SQLite explicitly still runs on SQLite. The opt-in search timing test ran with `FLOW_BENCH_ISSUE_PROJECTION=1`. The table marks tests and subtests skipped by their fixtures.

## Go test exits

| test | sqlite | mysql | postgres exit |
| --- | --- | --- | --- |
| `TestAccountSettings` | `0` | `0` | `0` |
| `TestAgentTaskActivityPostSavesWithoutWorkspaceProjection` | `0` | `0` | `0` |
| `TestAgentTaskActivityScopedAuthorizationDifferential` | `0` | `0` | `0` |
| `TestAgentTaskDetailReadsWithoutWorkspaceProjection` | `0` | `0` | `0` |
| `TestAgentTaskDetailScopedAuthorizationDifferential` | `0` | `0` | `0` |
| `TestAgentTaskListAuthorization` | `0` | `0` | `0` |
| `TestAllRouteOutcomes` | `0` | `0` | `0` |
| `TestBoundedSQLiteIssueAuthorizationPolicyRace` | `0` | `0` | `0` |
| `TestChatBindablePolicyDifferential` | `0` | `0` | `0` |
| `TestChatGroupBindingsDifferential` | `0` | `0` | `0` |
| `TestChatUpdateFormPointDifferential` | `0` | `0` | `0` |
| `TestColdAuthenticationPermissionMatrix` | `0` | `0` | `0` |
| `TestCollaborationDocumentAuthorityAndLifetime` | `0` | `0` | `0` |
| `TestCollaborationDocumentGrowthAndSource` | `0` | `0` | `0` |
| `TestCollaborationDocumentHiddenMatchSQL` | `0` | `0` | `0` |
| `TestCollaborationDocumentSelectionMatrix` | `0` | `0` | `0` |
| `TestConsentWireMatrix` | `0` | `0` | `0` |
| `TestConsentWireShapes` | `0` | `0` | `0` |
| `TestConsentWireTimestampErrors` | `0` | `0` | `0` |
| `TestContentRecordWebhookListDifferential` | `0` | `0` | `0` |
| `TestContentStatePermissions` | `0` | `0` | `0` |
| `TestCustomerTaxonomyAtomicScopeHold` | `0` | `0` | `0` |
| `TestCustomerTaxonomySourceHold` | `0` | `0` | `0` |
| `TestCycleScheduleTickerOutcomes` | `0` | `0` | `0` |
| `TestDeferredAuditsDifferential` | `0` | `0` | `0` |
| `TestDocumentRevisionDeliveryRechecksPolicy` | `0` | `0` | `0` |
| `TestEmailIntakeLegacyAggregateClosure` | `0` | `0` | `0` |
| `TestEscapedLabelAuthorization` | `0` | `0` | `0` |
| `TestEscapedLegacyIssueAuthorization` | `0` | `0` | `0` |
| `TestEscapedResourceAuthorization` | `0` | `0` | `0` |
| `TestIssueBatchCancelledSQL` | `0` | `0` | `0` |
| `TestIssueBootstrapRegisteredRoutes` | `0` | `0` | `0` |
| `TestIssueCreationDifferential` | `0` | `0` | `0` |
| `TestIssueLifecycleOutcomes` | `0` | `0` | `0` |
| `TestIssueRecordAuthorizationDifferential` | `0` | `0` | `0` |
| `TestIssueReleasesRetry` | `0` | `0` | `0` |
| `TestIssueWriteAllocations` | `0` | `0` | `0` |
| `TestKeyTeamScopeDocumentSubRoutesParity` | `0` | `0` | `0` |
| `TestKeyTeamScopeDocuments` | `0` | `0` | `0` |
| `TestKeyTeamScopeIssues` | `0` | `0` | `0` |
| `TestKeyTeamScopeLegacyGrantlessDocuments` | `0` | `0` | `0` |
| `TestKeyTeamScopeViews` | `0` | `0` | `0` |
| `TestLabelDeletionPreservesScopeAndMissingResourceResponses` | `0` | `0` | `0` |
| `TestLabelDeletionRacesUnarchive` | `0` | `0` | `0` |
| `TestLabelRoutes` | `0` | `0` | `0` |
| `TestLargeIssueReleasesDescriptionAtMaxDifferential` | `0` | `0` | `0` |
| `TestLargeIssueReleasesDescriptionDifferential` | `0` | `0` | `0` |
| `TestLargeIssueReleasesDifferential` | `0` | `0` | `0` |
| `TestLargeIssueReleasesOverLimitDescriptionDifferential` | `0` | `0` | `0` |
| `TestLargeIssueReleasesPeerDifferential` | `0` | `0` | `0` |
| `TestLargeIssueReleasesPlainDescriptionDifferential` | `0` | `0` | `0` |
| `TestLargeIssueReleasesRemoveDescriptionAtMaxDifferential` | `0` | `0` | `0` |
| `TestLargeIssueReleasesRemoveDifferential` | `0` | `0` | `0` |
| `TestLegacyBootstrapAndResourceShareProjectionBudget` | `0` | `0` | `0` |
| `TestLegacyWorkspaceFreshnessDeadlineProbeAcceptsOnlyCurrentState` | `0` | `0` | `0` |
| `TestLegacyWritesAndRealtimeDoNotReadUnrelatedIssues` | `0` | `0` | `0` |
| `TestLoopVersionsSourceHold` | `0` | `0` | `0` |
| `TestMCPSaveAndDeleteLabels` | `0` | `0` | `0` |
| `TestOAuthColdRoutes` | `0` | `0` | `0` |
| `TestOwnedExportsDifferential` | `0` | `0` | `0` |
| `TestPagedBatchEventCapsProjection` | `0` | `0` | `0` |
| `TestPlanningBootstrapPreservesOutlineOrderAcrossBatches` | `0` | `0` | `0` |
| `TestPlanningBootstrapScopesIssueDetails` | `0` | `0` | `0` |
| `TestPointResourceAuthorization` | `0` | `0` | `0` |
| `TestProducerUploadBasenameAuthorization` | `0` | `0` | `0` |
| `TestProjectListDifferential` | `0` | `0` | `0` |
| `TestProjectTemplateWriteAggregateHold` | `0` | `0` | `0` |
| `TestPulseRulesAreSharedPerWorkspaceCopy` | `0` | `0` | `0` |
| `TestReadLeafRoutesDifferential` | `0` | `0` | `0` |
| `TestResidualProducerUploadAuthorization` | `0` | `0` | `0` |
| `TestResourceReadsAreBoundedByTheProjectionGate` | `0` | `0` | `0` |
| `TestRuntimeTypedSourceHold` | `0` | `0` | `0` |
| `TestScaleAgentTaskPollingCredentialMatrix` | `0` | `0` | `0` |
| `TestScaleAuthorizationEpochRevocations` | `0` | `0` | `0` |
| `TestScaleChatPointReadErrorsMergeAndCap` | `0` | `0` | `0` |
| `TestScaleChatRequestResultDifferential` | `0` | `0` | `0` |
| `TestScaleChatUnlinkDifferential` | `0` | `0` | `0` |
| `TestScaleDocRoutesGolden` | `0` | `0` | `0` |
| `TestScaleExtendedPointRoutesDifferential` | `0` | `0` | `0` |
| `TestScaleHotMemberDirectoryResponseLifetime` | `0` | `0` | `0` |
| `TestScaleHotNotificationsDifferential` | `0` | `0` | `0` |
| `TestScaleHotTeamMaintenanceIdleAndAutomation` | `0` | `0` | `0` |
| `TestScaleIssueUpdateInlineCollections` | `0` | `0` | `0` |
| `TestScaleIssueUpdateStoreBoundaries` | `0` | `0` | `0` |
| `TestScaleIssueUpdateTeamMoveOutcomes` | `0` | `0` | `0` |
| `TestScaleIssueUpdateWithoutAuthOutcomes` | `0` | `0` | `0` |
| `TestScalePointAuthorizationBudget` | `0` | `0` | `0` |
| `TestScaleProjectDetailRequestWork` | `0` | `0` | `0` |
| `TestScaleProjectPointReadBudget` | `0` | `0` | `0` |
| `TestScalePublicDirectoryDifferential` | `0` | `0` | `0` |
| `TestScalePublicDirectoryPageWalk` | `0` | `0` | `0` |
| `TestScalePublicResourceRecordNULIdentityDifferential` | `0` | `0` | `0` (skipped) |
| `TestScalePulseSummaryReadDifferential` | `0` | `0` | `0` |
| `TestScaleResourceConnectionsHTTPTable` | `0` | `0` | `0` |
| `TestScaleResourceConnectionsSQLAndDevelopmentContext` | `0` | `0` | `0` |
| `TestScaleTriageGenerateWriterOutcomes` | `0` | `0` | `0` |
| `TestScaleTriagePruneWriterOutcomes` | `0` | `0` | `0` |
| `TestScaleTriageRefreshUsesProviderForRestrictedMember` | `0` | `0` | `0` |
| `TestScaleTriageRegenerationWriterOutcomes` | `0` | `0` | `0` |
| `TestScaleTriageRunWriterOutcomes` | `0` | `0` | `0` |
| `TestScaleTriageSuggestionPrimitivesDifferential` | `0` | `0` | `0` |
| `TestScaleTriageSuggestionStateWriterOutcomes` | `0` | `0` | `0` |
| `TestScaleTriageWriterConcurrentSameIssue` | `0` | `0` | `0` |
| `TestScaleWorkerChatSweepOutcomes` | `0` | `0` | `0` |
| `TestSecurityBatchDDocumentTemplateAuthorization` | `0` | `0` | `0` |
| `TestSecurityBatchDIssueTemplateAuthorization` | `0` | `0` | `0` |
| `TestStartupUpgradePreservesWorkspaceOutcomes` | `0` | `0` | `0` |
| `TestStartupUpgradeWithRestrictedMySQL` | `0` (skipped) | `0` | `0` (skipped) |
| `TestSyncChangesPulsePagesDifferential` | `0` | `0` | `0` |
| `TestSyncChangesReprojectsAPageRacedByAWrite` | `0` | `0` | `0` |
| `TestSyncV2LargeOrgDirectoryAndPolicyBudgetResponse` | `0` | `0` | `0` |
| `TestTeamScopedCollectionsBootstrap` | `0` | `0` | `0` |
| `TestTeamTemplatePermissionDefault` | `0` | `0` | `0` |
| `TestTemplateTeamReach` | `0` | `0` | `0` |
| `TestThreadSubscriptionRoutesDifferential` | `0` | `0` | `0` |
| `TestTriageInstalledViewerFullWrite` | `0` | `0` | `0` |
| `TestWebhookDeliveryHidesTombstonedIssueLabels` | `0` | `0` | `0` |
| `TestWebhookSelectionDifferential` | `0` | `0` | `0` |
| `TestWorkerDefinitionDifferential` | `0` | `0` | `0` |
| `TestWorkerReplyGolden` | `0` | `0` | `0` |
| `TestWorkflowPointWriterBounded` | `0` | `0` | `0` |
| `TestWorkspaceFreshnessDeadlineProbeAcceptsOnlyCurrentState` | `0` | `0` | `0` |
| `TestWorkspaceFreshnessDeadlineProbeHandlesCompletedRefreshRace` | `0` | `0` | `0` |
| `TestApplicationIdentityIDsProducer` | `0` | `0` | `0` |
| `TestAuditedMetadataEventsAvoidIssueHydration` | `0` | `0` | `0` |
| `TestAuditedMetadataEventsGolden` | `0` | `0` | `0` |
| `TestAuthorizedIssuePointReadUsesIDAndIdentifierIndexes` | `0` | `0` | `0` |
| `TestBootstrapContentLargeDenseAndPageBounds` | `0` | `0` | `0` |
| `TestBootstrapContentSQLOrder` | `0` | `0` | `0` |
| `TestBootstrapIssueWalkSQLOrderAndReferences` | `0` | `0` | `0` |
| `TestBorrowedSourceOriginGuard` | `0` | `0` | `0` |
| `TestBoundedRolloutCatalogTextRowsAndSkips` | `0` | `0` | `0` |
| `TestBoundedSavedViewRejectsStaleAuthorization` | `0` | `0` | `0` |
| `TestBoundedSavedViewScopedCascade` | `0` | `0` | `0` |
| `TestBoundedSavedViewTypedShareHeaders` | `0` | `0` | `0` |
| `TestCatalogCollectionWalkVisitsEachOnce` | `0` | `0` | `0` |
| `TestColdDecodeCacheDifferential` | `0` | `0` | `0` |
| `TestDiscussionWritesPreserveUnrelatedMetadataWithoutRewritingIt` | `0` | `0` | `0` |
| `TestDocumentAuxiliaryFailureAfterCapture` | `0` | `0` | `0` |
| `TestDocumentDefaultAccessMigrationDropsSharedMetadataCache` | `0` | `0` | `0` |
| `TestDocumentPointFallbackReasons` | `0` (1 subtest skipped) | `0` (1 subtest skipped) | `0` (1 subtest skipped) |
| `TestEveryMetadataWriteStatementMovesTheMetadataRevision` | `0` | `0` | `0` |
| `TestExternalDatabaseWorkspacePurge` | `0` (skipped) | `0` | `0` |
| `TestFacetNativeAuthorityLargePopulation` | `0` | `0` | `0` |
| `TestGitLabConfigsInstalledDifferential` | `0` | `0` | `0` |
| `TestHotCacheCreateIssueBumpsQueryGeneration` | `0` | `0` | `0` |
| `TestHotCacheIgnoresStaleIssueCopy` | `0` | `0` | `0` |
| `TestHotCacheIssueIdentifierInvalidation` | `0` | `0` | `0` |
| `TestHotCacheIssueQueryInvalidation` | `0` | `0` | `0` |
| `TestHotCacheIssueRecordHitAndInvalidation` | `0` | `0` | `0` |
| `TestHotCacheMetadataRevisionForUsageAndMigration` | `0` | `0` | `0` |
| `TestHotCacheNeverServesDataOlderThanACommittedWrite` | `0` | `0` | `0` |
| `TestHotCacheProjectDirectoryUsesSnapshot` | `0` | `0` | `0` |
| `TestHotCacheQueryGenerationBumpsOnWrite` | `0` | `0` | `0` |
| `TestHotCacheRevisionForWritesWithoutIssueChanges` | `0` | `0` | `0` |
| `TestHotCacheTeamCreatePreservesCollectionOrder` | `0` | `0` | `0` |
| `TestInlineMetadataFieldEditsSurviveReload` | `0` | `0` | `0` |
| `TestIssueAttributeFieldWidthMigration` | `0` | `0` (1 subtest skipped) | `0` |
| `TestIssueCountCallbacksKeepLoadedIssues` | `0` | `0` | `0` |
| `TestIssueFirstLiveLabelGrouping` | `0` | `0` | `0` |
| `TestIssueImageUsesStreamedRawReceipts` | `0` | `0` | `0` |
| `TestIssueLabelTombstoneLegacyViewDropDeniedMySQL` | `0` (skipped) | `0` | `0` (skipped) |
| `TestIssueLabelTombstoneMigrationUpgradeFrom50` | `0` | `0` | `0` |
| `TestIssueSearchCandidateProjectionTiming` | `0` | `0` | `0` |
| `TestLabelDeletionBatchesReferencedIssues` | `0` | `0` | `0` |
| `TestLabelDeletionBurstAndCancelledCommit` | `0` | `0` | `0` |
| `TestLabelDeletionCascadeResumesAfterRestart` | `0` | `0` | `0` |
| `TestLabelDeletionCountCacheScopeAndRevision` | `0` | `0` | `0` |
| `TestLabelDeletionFencesStaleIssueAssignments` | `0` | `0` | `0` |
| `TestLabelDeletionUpdatesOnlyAssociatedEntitiesAndPersists` | `0` | `0` | `0` |
| `TestLegacyPrependDoesNotRenumberExistingIssueRows` | `0` | `0` | `0` |
| `TestLogicalWrittenChildIndexesMatchTheSpool` | `0` | `0` | `0` |
| `TestMetadataMigrationRestoresLegacyJSONWithoutMutatingIt` | `0` | `0` | `0` |
| `TestMetadataRecordNULKeyIsReplaced` | `0` | `0` | `0` |
| `TestMetadataSpoolShutdownRemovesInstalledFiles` | `0` | `0` | `0` |
| `TestNestedIssueMovesFromIndexMatchWalk` | `0` | `0` | `0` |
| `TestOAuthApplicationByClientIDDifferential` | `0` | `0` | `0` |
| `TestOAuthExchangeSweepDifferential` | `0` | `0` | `0` |
| `TestPolicyHeaders` | `0` | `0` | `0` |
| `TestProjectLinkedDocumentPointWriteDifferential` | `0` | `0` | `0` |
| `TestProjectProgressFullIssueWriteReadBudget` | `1` | `1` | `1` |
| `TestProjectProgressFullWriteRechecksUnrelatedHistory` | `0` | `0` | `0` |
| `TestProjectTemplateLifecycleOracle` | `0` | `0` | `0` |
| `TestProjectUpdatesWithDuplicateIDsPersist` | `0` | `0` | `0` |
| `TestPulseFeedIndexOrdersRecentAndPopularAndRebuildsAfterWrites` | `0` | `0` | `0` |
| `TestPulseIndexCacheRebuildsOnlyOnUpdateChanges` | `0` | `0` | `0` |
| `TestRawLogicalRecoveryOrphanOffloadValidation` | `0` | `0` | `0` |
| `TestRecordMutationPreservesInputsAndPublication` | `0` | `0` | `0` |
| `TestResidentDetailReaders` | `0` | `0` | `0` |
| `TestResolvedReferenceDifferential` | `0` | `0` | `0` |
| `TestResourceAuthorizationDifferential` | `0` | `0` | `0` |
| `TestRetainedUploadWarmReloadBound` | `0` | `0` | `0` |
| `TestSchemaMigrationsAreVersionedAndIdempotent` | `0` | `0` | `0` |
| `TestScopedIdentityExactDefaultAndOffBranch` | `0` | `0` | `0` |
| `TestScopedTeamSettingsPatchRollbackPreservesCycleSettings` | `0` | `0` | `0` |
| `TestSmallProjectResourcesKeepProgressHistory` | `0` | `0` | `0` |
| `TestSnapshotNativeWarmReloadBodyGrowth` | `0` | `0` | `0` |
| `TestSnapshotPrincipalDifferential` | `0` | `0` | `0` |
| `TestStoredTimestampMigrationAndOrder` | `0` | `0` | `0` |
| `TestTeamMemberCleanupWithBoundedMetadata` | `0` | `0` | `0` |
| `TestTelemetryStaleScopedWriteReportsFailureAndRetry` | `0` | `0` | `0` |
| `TestThreadWriterDifferential` | `0` | `0` | `0` |
| `TestVisibilityKeysBoundsAndRecovery` | `0` | `0` | `0` |
| `TestVisibilityKeysDifferential` | `0` | `0` | `0` |
| `TestWorkspaceKeyRepairMigration` | `0` | `0` | `0` |

## Inherited web tests

`npx vitest run --maxWorkers=2` exited 0 for the five test files touched in `cd99fa5c3`. It passed 103 tests. These tests use in-memory fixtures.

`npx playwright test --project=chromium --workers=1 e2e/label-deletion.spec.ts` used bundled Chromium, disposable API and Vite servers, and a separate scratch database for each engine. The host needed Chromium runtime libraries and font configuration supplied from the task’s scratch directory. The first two SQLite attempts exited `1` during browser setup.

| test | sqlite | mysql | postgres exit |
| --- | --- | --- | --- |
| Label deletion across tabs (1440-light-en-US) | `0` | `0` | `0` |
| Label deletion across tabs (1440-dark-zh-CN) | `0` | `0` | `0` |
| Label deletion across tabs (375-light-zh-CN) | `0` | `0` | `0` |
| Label deletion across tabs (390-dark-en-US) | `0` | `0` | `0` |
| Playwright invocation | `0` | `0` | `0` |

## Final verified code HEAD

`7ba73611599c1634418263b2eb8760a59005f3af` on `rt/p7-mysql-rebase`. The branch tip adds this verification report.
