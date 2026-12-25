package store

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
)

// Every acquisition of a store's write lock goes through coldWriteMutex,
// whose queue serves reload installs ahead of waiting writers
// (write_admission.go). That order is only safe because each writer checks
// the installed generation again once it holds the lock. The sites below
// were audited for that (reload-first, 2026-12-16): they take the lock
// before reading installed state, or compare what they prepared outside it
// with the installed or SQL stamp under it (stillInstalled, readMetadataStamp,
// readResidentPublicationStamp, retained-source and copy-revision checks,
// ErrConcurrentWrite / errMutationCopyStale retries). A new site must be
// audited the same way before it is added here; only reload installs may use
// LockInstall.
var auditedWriteLockSites = map[string]int{
	"agent_conversation_point.go writeAgentConversation LockContext":           1,
	"agent_session_retry.go refreshMetadataLifecycleConflict LockContext":      1,
	"agent_session_write.go MutateAgentSessionLifecycle LockContext":           1,
	"agent_web_access.go migrateWorkspaceAgentWebAccessBounded Lock":           1,
	"agent_web_access_migration.go migrateWorkspaceAgentWebAccess Lock":        1,
	"audit_events.go migrateWorkspaceAuditLog Lock":                            1,
	"bounded_discussion_write.go mutateBoundedIssueDiscussion LockContext":     1,
	"bounded_metadata_peer_apply.go applyResidentCommittedPage Lock":           1,
	"bounded_record_mutation.go mutateResidentRecords LockContext":             1,
	"chat_request_ask_write.go CreateChatRequestAsk LockContext":               1,
	"coding_environments.go migrateWorkspaceCodingEnvironments Lock":           1,
	"coding_migration.go migrateCodingEnvironmentsBounded Lock":                1,
	"cold_incremental.go tryRefreshKnownMetadataSourceNow TryLock":             1,
	"cold_incremental.go installFromPublication TryLock":                       1,
	"comment_action_write.go mutateBoundedCommentActionProposal LockContext":   1,
	"coverage_loadtest_seed.go seedSyntheticBatchBounded Lock":                 1,
	"cycle_capacity_migration.go migrateWorkspaceCycleCapacity Lock":           1,
	"cycle_schedule_write.go mutateBoundedScopedImage LockContext":             1,
	"cycle_schedule_write.go mutateBoundedScopedImageFull LockContext":         1,
	"desktop_ack_write.go mutateBoundedDesktopAck LockContext":                 1,
	"document_access_migration.go migrateDocumentAccessBatch Lock":             1,
	"document_budget_fixture.go SeedDocumentBudgetProjectsForTesting Lock":     1,
	"document_edit_metadata_migration.go migrateDocumentEditorBatch Lock":      1,
	"document_inherited_scope_migration.go migrateDocumentScopeBatch Lock":     1,
	"document_owner_grant_migration.go migrateDocumentOwnerGrantBatch Lock":    1,
	"document_save_record_fence.go installSave TryLock":                        1,
	"favorite_mutation.go mutateStandaloneFavorite LockContext":                1,
	"feature_flags_mutation.go mutateFeatureFlags LockContext":                 1,
	"integration_delivery_bindings.go refreshIntegrationDeliveryConflict Lock": 1,
	"issue_batch_write.go mutateBoundedIssueBatch LockContext":                 1,
	"issue_create_write.go createBoundedIssueRecords LockContext":              1,
	"issue_reaction_write.go mutateBoundedScopedIssuePoint LockContext":        1,
	"issue_record_create.go createIssueRecords LockContext":                    1,
	"issue_record_mutation.go UpdateIssueRecord LockContext":                   1,
	"issue_scope_mutation.go mutateIssueScope LockContext":                     1,
	"label_issue_cascade.go RunIssueLabelCascadeBatch LockContext":             1,
	"legacy_discussion_write.go mutateBoundedLegacyDiscussion LockContext":     1,
	"logical_install.go RefreshInstalledMetadataViewForTesting LockContext":    1,
	"logical_retry.go refreshConflictedLogicalMetadata LockContext":            1,
	"loop_contract_mutation.go mutateLoopContract LockContext":                 1,
	"loop_run_start.go mutateLoopStamp LockContext":                            1,
	"metadata_record_merge.go refreshMetadataRecords LockContext":              1,
	"oauth_metadata_write.go boundedOAuthMetadataTransaction LockContext":      1,
	"personal_data.go ScrubPersonCopies LockContext":                           1,
	"project_progress_backfill.go backfillInstalledProjectProgress Lock":       1,
	"project_progress_records.go backfillWorkspaceProjectProgress Lock":        1,
	"logical_publication.go Install Lock":                                      1,
	"project_summary_write.go writeProjectSummary LockContext":                 1,
	"pulse_summary_write.go CommitPulseSummaries LockContext":                  1,
	"pulse_summary_write.go refreshPulseSummaryCursor LockContext":             1,
	"record_peer_apply.go ApplyCommittedPage Lock":                             1,
	"resident_document_write.go commit LockContext":                            1,
	"resource_slug_migration.go migrateWorkspaceResourceSlugs Lock":            1,
	"scoped_access.go mutateWorkspaceScopedWithAggregate LockContext":          1,
	"scoped_mutation.go mutateScoped LockContext":                              1,
	"sqlite.go ReloadAllWorkspaces LockContext":                                1,
	"sqlite.go ReloadWorkspace LockContext":                                    1,
	"sqlite.go lockWorkspaceWrites Lock":                                       1,
	"sqlite.go lockWorkspaceWritesContext LockContext":                         1,
	"sqlite.go lockWorkspaceWritesTx LockContext":                              1,
	"sqlite.go mutateFull LockContext":                                         1,
	"sqlite.go updateWorkspace LockContext":                                    1,
	"team_create_write.go CreateTeamRecords LockContext":                       1,
	"team_mutation.go mutateTeamMetadata LockContext":                          1,
	"triage_suggestion_write.go mutateBoundedIssueSuggestions LockContext":     1,
	"unpublished_write.go dropMissingWorkspace LockContext":                    1,
	"unpublished_write.go dropMissingWorkspace TryLock":                        1,
	"user_settings_mutation.go mutateUserSettingsRecord LockContext":           1,
	"user_settings_write.go mutateBoundedUserSettingsRecord LockContext":       1,
	"webhook_disable_write.go MutateFailingWebhookDisable Lock":                1,
	"webhook_failure_write.go RecordWebhookDeliveryFailure Lock":               1,
	"workflow_run_write.go MutateWorkflowRun LockContext":                      1,
	"workflow_state_deletion.go DeleteWorkflowStateRecords LockContext":        1,
	"workspace_rename.go adoptWorkspaceKey LockContext":                        1,
	"workspace_rename.go adoptWorkspaceRows LockContext":                       1,
	"write_admission.go HoldWriteLockForTesting Lock":                          1,
	"write_admission.go RunBackgroundWriteForTesting LockContext":              1,
	"write_chain.go publishBoundedAPIKeyUse TryLock":                           1,
}

// writeLockInstallSites are the reload installs that may jump the queue.
var writeLockInstallSites = []string{
	"bounded_recovery.go recoverResidentWorkspace",
	"cold_incremental.go installFromPublication",
	"sqlite.go ReloadWorkspace",
}

// writeLockPlumbingFiles implement the lock; nothing else touches its queue.
var writeLockPlumbingFiles = []string{"cold_write.go", "write_admission.go"}

func TestWriteLockSitesInventory(t *testing.T) {
	if typ, ok := reflect.TypeFor[SQLiteStore]().FieldByName("writeMu"); !ok || typ.Type != reflect.TypeFor[coldWriteMutex]() {
		t.Fatalf("SQLiteStore.writeMu must be a coldWriteMutex, got %v", typ.Type)
	}
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	sites := map[string]int{}
	var installs, raw []string
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		plumbing := slices.Contains(writeLockPlumbingFiles, name)
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			where := name + " " + fn.Name.Name
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				sel, ok := node.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				// x.local.lock / tryLock / unlock: the queue itself.
				if inner, ok := sel.X.(*ast.SelectorExpr); ok && inner.Sel.Name == "local" && !plumbing &&
					slices.Contains([]string{"lock", "tryLock", "unlock"}, sel.Sel.Name) {
					raw = append(raw, fmt.Sprintf("%s (%s)", where, fset.Position(sel.Pos())))
				}
				owner, ok := sel.X.(*ast.SelectorExpr)
				if !ok || owner.Sel.Name != "writeMu" {
					return true
				}
				switch sel.Sel.Name {
				case "Lock", "LockContext", "TryLock":
					sites[where+" "+sel.Sel.Name]++
				case "LockInstall":
					installs = append(installs, where)
				}
				return true
			})
		}
	}
	if len(raw) > 0 {
		t.Errorf("write lock queue used outside %v: %v", writeLockPlumbingFiles, raw)
	}
	slices.Sort(installs)
	installs = slices.Compact(installs)
	if !slices.Equal(installs, writeLockInstallSites) {
		t.Errorf("LockInstall sites %q, want only the reload installs %q", installs, writeLockInstallSites)
	}
	if !reflect.DeepEqual(sites, auditedWriteLockSites) {
		var lines []string
		for site, count := range sites {
			if auditedWriteLockSites[site] != count {
				lines = append(lines, fmt.Sprintf("%q: %d, (audited %d)", site, count, auditedWriteLockSites[site]))
			}
		}
		for site, count := range auditedWriteLockSites {
			if _, ok := sites[site]; !ok {
				lines = append(lines, fmt.Sprintf("%q gone (audited %d)", site, count))
			}
		}
		sort.Strings(lines)
		var all []string
		for site, count := range sites {
			all = append(all, fmt.Sprintf("\t%q: %d,", site, count))
		}
		sort.Strings(all)
		t.Errorf("write lock sites changed; audit each new site for reload installs served ahead of it (see auditedWriteLockSites):\n%s\nfull inventory:\n%s",
			strings.Join(lines, "\n"), strings.Join(all, "\n"))
	}
}
