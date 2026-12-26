package store

import (
	"bytes"
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestPinnedReadGuardSourceBinding(t *testing.T) {
	const workspace = "workspace"
	data := domain.Bootstrap{Workspace: domain.Workspace{ID: "identity", URLKey: workspace}}
	view := scaleHotLogoStore(t, map[string]domain.Bootstrap{workspace: data, "other": {Workspace: domain.Workspace{ID: "other"}}})
	view.db = &sqlDatabase{}
	stamp := copyStamp{workspaceID: data.Workspace.ID, revision: 7}
	installed, err := captureMetadataLogicalSource(t.Context(), data, stamp)
	if err != nil {
		t.Fatal(err)
	}
	view.installMetadataLogicalSource(workspace, installed)
	held := workspaceRead{database: view.db, workspace: workspace, reader: &sqlTx{database: view.db}, metadata: data}
	ctx := context.WithValue(t.Context(), workspaceReadKey{}, held)
	// Internal SQL readers keep their existing source contracts.
	source, err := view.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	source.Release()
	bind := func(expected copyStamp) context.Context {
		return context.WithValue(ctx, issueRecordSQLSnapshotKey{}, issueReadBinding{reader: held.reader, workspace: workspace, stamp: expected})
	}
	pinned := bind(stamp)
	view.mu.RLock()
	_, found, err := view.storedWorkspaceForReadLocked(pinned, workspace)
	view.mu.RUnlock()
	if found || !errors.Is(err, ErrPeerSnapshotRequired) {
		t.Errorf("unchecked installed policy: found=%t err=%v", found, err)
	}
	if _, ok := view.IssueAccessMetadata(pinned, "other"); ok {
		t.Error("borrowed policy crossed workspace")
	}
	if _, ok := (&SQLiteStore{db: &sqlDatabase{}}).IssueAccessMetadata(pinned, workspace); ok {
		t.Error("borrowed policy crossed database")
	}
	if _, err := view.retainInstalledSourceAt(pinned, "other", stamp); !errors.Is(err, ErrPeerSnapshotRequired) {
		t.Errorf("borrowed source crossed workspace: %v", err)
	}
	newer := copyStamp{workspaceID: "identity", revision: 8}
	if _, err := view.retainInstalledSourceAt(pinned, workspace, newer); !errors.Is(err, ErrPeerSnapshotRequired) {
		t.Errorf("caller substituted a newer stamp for the same workspace: %v", err)
	}
	replaced := held
	replaced.reader = &sqlTx{database: view.db}
	rebound := context.WithValue(pinned, workspaceReadKey{}, replaced)
	if _, err := view.retainInstalledSourceAt(rebound, workspace, stamp); !errors.Is(err, ErrPeerSnapshotRequired) {
		t.Errorf("caller substituted a different transaction: %v", err)
	}
	check := func(stamp copyStamp, want bool) {
		t.Helper()
		source, err := view.retainInstalledSourceAt(bind(stamp), workspace, stamp)
		if source != nil {
			defer source.Release()
		}
		if err != nil || (source != nil) != want || source != nil && source != installed {
			t.Errorf("stamp %+v: found=%t want=%t err=%v", stamp, source != nil, want, err)
		}
	}
	check(stamp, true)
	if _, err := view.retainInstalledSourceAt(pinned, workspace, copyStamp{workspaceID: "other", revision: 7}); !errors.Is(err, ErrPeerSnapshotRequired) {
		t.Errorf("caller substituted a different identity: %v", err)
	}
	check(copyStamp{workspaceID: "identity", revision: 6}, false)
	check(copyStamp{workspaceID: "identity", revision: 8}, false)
	check(copyStamp{workspaceID: "identity", revision: -1}, false)
	installed.behind.Store(true)
	check(stamp, false)
}

// storedWorkspace has no context. Keep existing writer, maintenance and
// off-mode uses from spreading to new readers, including method values.
// Deletions need no allowance, new sites must use the checked read entry.
func TestPinnedReadGuardStoredWorkspaceCallers(t *testing.T) {
	allowed := map[string]int{
		"agent_conversation_point.go:writeAgentConversation":                    1,
		"agent_session_write.go:MutateAgentSessionLifecycle":                    1,
		"agent_web_access.go:migrateWorkspaceAgentWebAccessBounded":             1,
		"agent_web_access_migration.go:migrateWorkspaceAgentWebAccess":          1,
		"application_hooks.go:ApplicationWebhookWorkspaceCount":                 1,
		"audit_events.go:legacyAuditLogPending":                                 1,
		"audit_events.go:migrateWorkspaceAuditLog":                              1,
		"bounded_discussion_write.go:mutateBoundedIssueDiscussion":              1,
		"chat_request_ask_write.go:CreateChatRequestAsk":                        1,
		"coding_environments.go:migrateWorkspaceCodingEnvironments":             1,
		"comment_action_write.go:mutateBoundedCommentActionProposal":            1,
		"content_offload.go:SweepOffloadedContent":                              1,
		"coverage_loadtest_seed.go:seedSyntheticBatchBounded":                   1,
		"coverage_loadtest_seed.go:workspaceStateBytesBounded":                  1,
		"cycle_capacity_migration.go:migrateWorkspaceCycleCapacity":             1,
		"cycle_schedule_write.go:mutateBoundedScopedImage":                      1,
		"cycle_schedule_write.go:mutateBoundedScopedImageFull":                  1,
		"desktop_ack_write.go:mutateBoundedDesktopAck":                          1,
		"discussion_inputs.go:loadIssueDiscussionInputs":                        1,
		"document_access_migration.go:migrateDocumentAccessBatch":               1,
		"document_access_migration.go:migrateWorkspaceDocumentAccess":           1,
		"document_edit_metadata_migration.go:migrateDocumentEditMetadata":       1,
		"document_edit_metadata_migration.go:migrateDocumentEditorBatch":        1,
		"document_inherited_scope_migration.go:migrateDocumentScopeBatch":       1,
		"document_inherited_scope_migration.go:migrateWorkspaceDocumentScope":   1,
		"document_owner_grant_migration.go:migrateDocumentOwnerGrantBatch":      1,
		"document_owner_grant_migration.go:migrateWorkspaceDocumentOwnerGrants": 1,
		"hot_issue_inputs.go:loadIssueSelectedInputs":                           1,
		"integration_oauth_tokens.go:migrateIntegrationOAuthTokens":             1,
		"issue_batch_write.go:mutateBoundedIssueBatch":                          2,
		"issue_create_write.go:createBoundedIssueRecords":                       2,
		"issue_reaction_write.go:mutateBoundedScopedIssuePoint":                 1,
		"issue_record_create.go:createIssueRecords":                             1,
		"issue_record_mutation.go:UpdateIssueRecord":                            1,
		"issue_scope_mutation.go:mutateIssueScope":                              1,
		"legacy_discussion_write.go:mutateBoundedLegacyDiscussion":              1,
		"loop_contract_mutation.go:mutateLoopContract":                          1,
		"loop_run_start.go:mutateLoopStamp":                                     1,
		"member_directory.go:memberDirectorySource":                             1,
		"metadata_record_merge.go:refreshMetadataRecords":                       1,
		"oauth_metadata_write.go:boundedOAuthMetadataTransaction":               1,
		"personal_data.go:ErasePersonFromWorkspace":                             1,
		// Only compares the ID of the copy with the row just read from SQL.
		"personal_data.go:accountWorkspaceKeys":                        2,
		"personal_data.go:PersonalDataLeaks":                           1,
		"personal_data.go:ScrubPersonCopies":                           1,
		"project_progress_records.go:backfillWorkspaceProjectProgress": 1,
		"resource_slug_migration.go:migrateWorkspaceResourceSlugs":     1,
		"scoped_mutation.go:mutateScoped":                              1,
		"settings_reads.go:BeginAPIKeySettingsRead":                    1,
		"settings_reads.go:BeginApplicationWebhookSettingsRead":        1,
		"settings_reads.go:BeginWebhookSettingsRead":                   1,
		"sqlite.go:mutateFull":                                         1,
		"sqlite.go:updateWorkspace":                                    3,
		"team_create_write.go:CreateTeamRecords":                       1,
		// Only compares the ID of the copy to find the current address.
		"member_directory.go:memberWorkspaceKey": 2,
		// Reads the copy just reloaded from SQL and compares its ID.
		"peer_freshness.go:currentWorkspaceByID": 1,
		// Under writeMu the directory only plans the subtree's account and
		// membership locks. syncTeamAncestorMembers rereads eligible members
		// in SQL and retries if any are outside that set. Authorization uses
		// the transaction and current workspace, never this planning copy.
		"team_mutation.go:mutateTeamMetadata":                      1,
		"triage_suggestion_write.go:mutateBoundedIssueSuggestions": 2,
		"workflow_run_write.go:MutateWorkflowRun":                  1,
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(src, []byte("storedWorkspace")) {
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			caller := path + ":"
			if fn, ok := decl.(*ast.FuncDecl); ok {
				caller += fn.Name.Name
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "storedWorkspace" {
					allowed[caller]--
					if allowed[caller] < 0 {
						t.Errorf("%s: %s bypasses the request snapshot guard", fset.Position(sel.Pos()), caller)
					}
				}
				return true
			})
		}
	}
}

// Each reported delta race needs a corresponding refusal in the builder.
func TestWorkspaceReloadRaceInventory(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "cold_incremental.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	counted := map[string]bool{}
	ast.Inspect(file, func(node ast.Node) bool {
		if stmt, ok := node.(*ast.IncDecStmt); ok && stmt.Tok == token.INC {
			if field, ok := stmt.X.(*ast.SelectorExpr); ok {
				counted[field.Sel.Name] = true
			}
		}
		return true
	})
	for _, field := range reflect.VisibleFields(reflect.TypeFor[WorkspaceReloadTrace]()) {
		if strings.HasPrefix(field.Name, "Race") && !counted[field.Name] {
			t.Errorf("reload trace has no increment for %s", field.Name)
		}
	}
}
