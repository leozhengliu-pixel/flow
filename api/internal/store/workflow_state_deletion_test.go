package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func workflowDeletionFixture(t testing.TB, affected int) (*SQLiteStore, domain.WorkflowState, domain.WorkflowState) {
	t.Helper()
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "state-delete.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	data := repo.Bootstrap()
	old := domain.WorkflowState{ID: "state-delete", Name: "Remove", TeamID: data.Teams[0].ID, Type: "started"}
	next := domain.WorkflowState{ID: "state-replace", Name: "Replacement", TeamID: old.TeamID, Type: "unstarted"}
	if err := repo.MutateWorkspace(WithColdWork(context.Background(), "workflow fixture"), data.Workspace.URLKey, "workflow_state.created", old.ID, nil, func(metadata *domain.Bootstrap) error {
		metadata.States = append(metadata.States, old, next)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	items := []domain.Issue{}
	for i := 0; i < affected; i++ {
		issue := data.Issues[0]
		issue.ID = fmt.Sprintf("replace-%04d", i)
		issue.Identifier = fmt.Sprintf("REPLACE-%d", i)
		issue.State = old
		issue.SortOrder = float64(i / 3)
		items = append(items, issue)
	}
	if len(items) > 0 {
		if err := repo.ImportIssues(context.Background(), data.Workspace.URLKey, items); err != nil {
			t.Fatal(err)
		}
	}
	return repo, old, next
}

func workflowDeletionPlan(old, next domain.WorkflowState) func(*domain.Bootstrap, bool) (domain.WorkflowState, *domain.WorkflowState, error) {
	return func(data *domain.Bootstrap, inUse bool) (domain.WorkflowState, *domain.WorkflowState, error) {
		if len(data.Issues)+len(data.Projects)+len(data.Users)+len(data.Comments)+len(data.Activities) > 0 {
			return old, nil, errors.New("unbounded workflow projection")
		}
		if !slices.ContainsFunc(data.States, func(state domain.WorkflowState) bool { return state.ID == old.ID }) {
			return old, nil, errors.New("state not found")
		}
		return old, &next, nil
	}
}

func TestWorkflowDeletionUpdatesOnlyAffectedIssuesAcrossBatches(t *testing.T) {
	repo, old, next := workflowDeletionFixture(t, 225)
	if _, err := repo.db.ExecContext(t.Context(), `UPDATE issue_records SET data='corrupt unrelated issue' WHERE state_id<>?`, old.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.db.ExecContext(t.Context(), `UPDATE workspace_content_records SET data='corrupt unrelated history' WHERE kind<>? OR resource_id NOT IN (SELECT id FROM issue_records WHERE state_id=?)`, issueFieldHistoryKind, old.ID); err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 225)
	for i := range ids {
		ids[i] = fmt.Sprintf("replace-%04d", i)
	}
	allowOnlyIssueHistoryWrites(t, repo, ids)
	writes := auditWrites(t, repo)
	if err := repo.DeleteWorkflowStateRecords(t.Context(), "test-workspace", old.TeamID, workflowDeletionPlan(old, next)); err != nil {
		t.Fatal(err)
	}
	changes := writes()
	if changes["issue_records"] != 225 || changes["workspace_metadata_records"] != 1 || changes["workspace_states"] != 0 || changes["workspace_content_records"] != 225 {
		t.Fatalf("unrelated workflow write amplification: %v", changes)
	}
	var count int
	if err := repo.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM issue_records WHERE workspace_key='test-workspace' AND team_id=? AND state_id=?`, old.TeamID, old.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("old state retained: count=%d err=%v", count, err)
	}
	for _, id := range []string{"replace-0000", "replace-0100", "replace-0224"} {
		issue, err := repo.IssueRecord(t.Context(), "test-workspace", id)
		if err != nil || issue.State.ID != next.ID || issue.Version != 2 {
			t.Fatalf("batch record %s not migrated: state=%s version=%d err=%v", id, issue.State.ID, issue.Version, err)
		}
	}
	metadata, _ := repo.WorkspaceMetadata("test-workspace")
	if slices.ContainsFunc(metadata.States, func(state domain.WorkflowState) bool { return state.ID == old.ID }) {
		t.Fatal("deleted state remained in cache")
	}
}

func TestWorkflowDeletionRollsBackPriorBatches(t *testing.T) {
	repo, old, next := workflowDeletionFixture(t, 125)
	if _, err := repo.db.ExecContext(t.Context(), `CREATE TRIGGER fail_second_batch BEFORE UPDATE ON issue_records WHEN OLD.id='replace-0120' BEGIN SELECT RAISE(ABORT,'injected second batch failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := repo.DeleteWorkflowStateRecords(t.Context(), "test-workspace", old.TeamID, workflowDeletionPlan(old, next)); err == nil {
		t.Fatal("injected failure ignored")
	}
	var count int
	if err := repo.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM issue_records WHERE workspace_key='test-workspace' AND team_id=? AND state_id=?`, old.TeamID, old.ID).Scan(&count); err != nil || count != 125 {
		t.Fatalf("partial migration: count=%d err=%v", count, err)
	}
	metadata, _ := repo.WorkspaceMetadata("test-workspace")
	if !slices.ContainsFunc(metadata.States, func(state domain.WorkflowState) bool { return state.ID == old.ID }) {
		t.Fatal("failed deletion changed cached state")
	}
}

func TestWorkflowDeletionDoesNotTouchAnotherTeamUsingSameStateID(t *testing.T) {
	repo, old, next := workflowDeletionFixture(t, 1)
	if _, err := repo.db.ExecContext(t.Context(), `UPDATE issue_records SET team_id='other-team',data='invalid other-team JSON' WHERE state_id<>?`, old.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.db.ExecContext(t.Context(), `UPDATE issue_records SET state_id=? WHERE team_id='other-team'`, old.ID); err != nil {
		t.Fatal(err)
	}
	writes := auditWrites(t, repo)
	if err := repo.DeleteWorkflowStateRecords(t.Context(), "test-workspace", old.TeamID, workflowDeletionPlan(old, next)); err != nil {
		t.Fatal(err)
	}
	if got := writes()["issue_records"]; got != 1 {
		t.Fatalf("other team rewritten: %d writes", got)
	}
}

func inheritedDeletionFixture(t *testing.T, cfg DatabaseConfig, inline bool) (scaleFixture, domain.Issue, domain.WorkflowState) {
	t.Helper()
	f := openJournalScaleDatabase(t, cfg)
	workspace, parent := f.data.Workspace.URLKey, f.data.Teams[0].ID
	old := domain.WorkflowState{ID: "moving", TeamID: parent, Name: "Moving", Type: "started"}
	next := domain.WorkflowState{ID: "next", TeamID: parent, Name: "Next", Type: "started"}
	leaf := domain.Team{ID: "leaf", Key: "LEF", Name: "Leaf"}
	now := time.Now().UTC()
	issue := domain.Issue{ID: "leaf-issue", Team: leaf, Identifier: "LEF-1", Number: 1, Version: 1,
		Title: "Leaf", State: old, Creator: f.data.Viewer, CreatedAt: now, UpdatedAt: now}
	metadataEdit(t, f.SQLiteStore, workspace, "test.workflow", parent, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, leaf, domain.Team{ID: "middle", Key: "MID"}, domain.Team{ID: "local", Key: "LOC"})
		data.TeamSettings["local"] = domain.TeamSettings{TeamID: "local", ParentTeamID: parent}
		data.TeamSettings["middle"] = domain.TeamSettings{TeamID: "middle", ParentTeamID: parent, InheritWorkflowStatuses: true}
		data.TeamSettings[leaf.ID] = domain.TeamSettings{TeamID: leaf.ID, ParentTeamID: "middle", InheritWorkflowStatuses: true}
		if inline {
			key := strings.Repeat("x", 192)
			data.TeamSettings[key] = domain.TeamSettings{TeamID: key}
		}
		data.States = append(data.States, old, next)
		data.Issues = append(data.Issues, issue)
		return nil
	})
	return f, issue, next
}

func TestWorkflowDeletionInlineTeamSettings(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprintf("replacement=%t", replace), func(t *testing.T) {
			f, issue, next := inheritedDeletionFixture(t, journalScaleDatabaseConfig(t), true)
			workspace, old := f.data.Workspace.URLKey, issue.State
			if inline, err := metadataFieldStoredInline(t.Context(), f.db, f.dialect, workspace, "teamSettings"); err != nil || !inline {
				t.Fatalf("inline team settings=%t, err=%v", inline, err)
			}
			before := scaleHead(t, f)
			plan := workflowDeletionPlan(old, next)
			err := f.DeleteWorkflowStateRecords(t.Context(), workspace, old.TeamID, func(data *domain.Bootstrap, inUse bool) (domain.WorkflowState, *domain.WorkflowState, error) {
				if !replace {
					if inUse {
						return old, nil, errors.New("replacement required")
					}
					return old, nil, nil
				}
				return plan(data, inUse)
			})
			if !errors.Is(err, ErrMetadataFieldInline) {
				t.Errorf("expected inline settings refusal, got %v", err)
			}
			storedRecord(t, f.SQLiteStore, workspace, "states", old.ID)
			got, err := f.IssueRecord(t.Context(), workspace, issue.ID)
			if err != nil || got.State.ID != old.ID || got.Version != issue.Version || scaleHead(t, f) != before {
				t.Fatalf("after refusal: state=%s version=%d err=%v", got.State.ID, got.Version, err)
			}
		})
	}
}

func TestWorkflowDeletionCountsMigratedIssues(t *testing.T) {
	f, issue, next := inheritedDeletionFixture(t, journalScaleDatabaseConfig(t), false)
	workspace, old := f.data.Workspace.URLKey, issue.State
	remove := func() {
		if _, err := f.db.ExecContext(t.Context(), "DELETE FROM issue_records WHERE workspace_key=? AND id=?", workspace, issue.ID); err != nil {
			t.Fatal(err)
		}
	}
	// SQLite serializes writers. Other databases can commit the removal
	// between the in-use check and the first issue lock.
	if f.dialect == "sqlite" {
		remove()
	}
	plan := workflowDeletionPlan(old, next)
	checked := false
	err := f.DeleteWorkflowStateRecords(t.Context(), workspace, old.TeamID, func(data *domain.Bootstrap, inUse bool) (domain.WorkflowState, *domain.WorkflowState, error) {
		if inUse && !checked && f.dialect != "sqlite" {
			checked = true
			remove()
		}
		return plan(data, inUse)
	})
	if err != nil || checked != (f.dialect != "sqlite") {
		t.Fatalf("in use=%t, err=%v", checked, err)
	}
	var raw []byte
	if err := f.db.QueryRowContext(t.Context(), "SELECT payload FROM domain_events WHERE workspace_id=? AND event_type='workflow_state.deleted' AND aggregate_id=?", f.data.Workspace.ID, old.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var payload struct{ AffectedIssueCount *int }
	if err := json.Unmarshal(raw, &payload); err != nil || payload.AffectedIssueCount == nil || *payload.AffectedIssueCount != 0 {
		t.Fatalf("expected zero migrations, got %s, err=%v", raw, err)
	}
}

func TestWorkflowDeletionRechecksParentChain(t *testing.T) {
	cfg := journalScaleDatabaseConfig(t)
	f, issue, next := inheritedDeletionFixture(t, cfg, false)
	workspace, parent, old := f.data.Workspace.URLKey, issue.State.TeamID, issue.State
	peer, err := OpenDatabaseContext(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	// Change only the intermediate parent. Its new parent owns a separate workflow.
	reparent := func() {
		var settings domain.TeamSettings
		if err := json.Unmarshal(storedRecord(t, peer, workspace, "teamSettings", "middle"), &settings); err != nil {
			t.Fatal(err)
		}
		settings.ParentTeamID = "local"
		raw, err := json.Marshal(settings)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := peer.db.ExecContext(t.Context(), `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='teamSettings' AND record_key='middle'`, raw, workspace); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{parent, parent, "local", "local"}
	if f.dialect == "sqlite" {
		// SQLite serializes writers. Commit before the deletion starts.
		reparent()
		want = want[2:]
	}
	var owners []string
	plan := workflowDeletionPlan(old, next)
	attempts := 0
	f.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, key string, run func() error) error {
		if key != workspace {
			t.Errorf("coordinated workspace %q, want %q", key, workspace)
		}
		attempts++
		return run()
	}))
	defer f.SetWorkspaceCoordinator(nil)
	err = f.DeleteWorkflowStateRecords(t.Context(), workspace, parent, func(data *domain.Bootstrap, inUse bool) (domain.WorkflowState, *domain.WorkflowState, error) {
		owner, _ := domain.WorkflowOwner(data.TeamSettings, issue.Team.ID)
		owners = append(owners, owner)
		if owner == "local" && inUse {
			t.Error("count included an issue using the independent workflow")
		}
		if len(owners) == 2 && f.dialect != "sqlite" {
			if !inUse {
				t.Fatal("first count missed the inheriting issue")
			}
			reparent()
		}
		return plan(data, inUse)
	})
	if err != nil {
		t.Fatal(err)
	}
	if attempts != len(want)/2 {
		t.Errorf("coordinated attempts %d, want %d", attempts, len(want)/2)
	}
	if !slices.Equal(owners, want) {
		t.Errorf("workflow owners during validation %v, want %v", owners, want)
	}
	var state string
	var version int64
	if err := peer.db.QueryRowContext(t.Context(), "SELECT state_id,version FROM issue_records WHERE workspace_key=? AND id=?", workspace, issue.ID).Scan(&state, &version); err != nil || state != old.ID || version != issue.Version {
		t.Fatalf("independent issue: state %s version %d, err %v", state, version, err)
	}
}

func TestWorkflowDeletionUsesTeamStateIndex(t *testing.T) {
	repo, old, next := workflowDeletionFixture(t, 1)
	args := []any{"test-workspace", old.ID, old.TeamID}
	var count, firstPage string
	ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(query string, values []any) {
		switch {
		case strings.HasPrefix(query, "SELECT COUNT(*) FROM issue_records ") && slices.Equal(values, args):
			count = query
		case strings.HasPrefix(query, "SELECT data,sort_order,id,typeof(id)='text' FROM issue_records ") && slices.Equal(values, args):
			firstPage = query
		}
	})
	if err := repo.DeleteWorkflowStateRecords(ctx, "test-workspace", old.TeamID, workflowDeletionPlan(old, next)); err != nil {
		t.Fatal(err)
	}
	if count == "" || !strings.HasSuffix(firstPage, " ORDER BY sort_order,id LIMIT 100") {
		t.Fatalf("expected scoped workflow count and first page, got %q and %q", count, firstPage)
	}
	for _, query := range []string{count, firstPage} {
		rows, err := repo.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatal(err)
		}
		plan := ""
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			plan += detail + "\n"
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(plan, "issue_records_team_state_order_idx") || !strings.Contains(plan, "workspace_key=? AND team_id=? AND state_id=?") || strings.Contains(plan, "TEMP B-TREE") {
			t.Fatalf("unbounded workflow SQL plan: %s", plan)
		}
	}
}

func TestWorkflowDeletionMaintainsLifecycleDates(t *testing.T) {
	for _, targetType := range []string{"started", "completed", "canceled", "unstarted", "backlog"} {
		t.Run(targetType, func(t *testing.T) {
			repo, old, replacement := workflowDeletionFixture(t, 2)
			replacement.Type = targetType
			if err := repo.MutateWorkspace(WithColdWork(t.Context(), "workflow fixture"), "test-workspace", "workflow_state.updated", replacement.ID, nil, func(data *domain.Bootstrap) error {
				for i := range data.States {
					if data.States[i].ID == replacement.ID {
						data.States[i] = replacement
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			before := time.Now().UTC().Add(-24 * time.Hour)
			for _, id := range []string{"replace-0000", "replace-0001"} {
				issue, err := repo.IssueRecord(t.Context(), "test-workspace", id)
				if err != nil {
					t.Fatal(err)
				}
				issue.CompletedAt, issue.CanceledAt, issue.StatusChangedAt = &before, &before, &before
				issue.StartedAt = nil
				if id == "replace-0001" {
					issue.StartedAt = &before
				}
				if err := repo.ImportIssues(t.Context(), "test-workspace", []domain.Issue{issue}); err != nil {
					t.Fatal(err)
				}
			}
			allowOnlyIssueHistoryWrites(t, repo, []string{"replace-0000", "replace-0001"})
			writes := auditWrites(t, repo)
			if err := repo.DeleteWorkflowStateRecords(t.Context(), "test-workspace", old.TeamID, workflowDeletionPlan(old, replacement)); err != nil {
				t.Fatal(err)
			}
			if changed := writes(); changed["issue_records"] != 2 || changed["workspace_metadata_records"] != 1 || changed["workspace_states"] != 0 || changed["workspace_content_records"] != 2 {
				t.Fatalf("lifecycle fix broadened writes: %v", changed)
			}
			for _, id := range []string{"replace-0000", "replace-0001"} {
				issue, err := repo.IssueRecord(t.Context(), "test-workspace", id)
				if err != nil {
					t.Fatal(err)
				}
				if issue.State.ID != replacement.ID || issue.State.Type != targetType {
					t.Fatal("replacement state does not match its lifecycle dates")
				}
				if issue.StatusChangedAt == nil || !issue.StatusChangedAt.Equal(issue.UpdatedAt) {
					t.Fatal("missing consistent status transition time")
				}
				if id == "replace-0001" {
					if issue.StartedAt == nil || !issue.StartedAt.Equal(before) {
						t.Fatal("replacement discarded original start date")
					}
				} else if targetType == "started" {
					if issue.StartedAt == nil || !issue.StartedAt.Equal(issue.UpdatedAt) {
						t.Fatal("entering started did not set start date")
					}
				} else if issue.StartedAt != nil {
					t.Fatal("replacement fabricated start date")
				}
				if targetType == "completed" {
					if issue.CompletedAt == nil || !issue.CompletedAt.Equal(issue.UpdatedAt) || issue.CanceledAt != nil {
						t.Fatal("completion dates inconsistent")
					}
				} else if targetType == "canceled" {
					if issue.CanceledAt == nil || !issue.CanceledAt.Equal(issue.UpdatedAt) || issue.CompletedAt != nil {
						t.Fatal("cancellation dates inconsistent")
					}
				} else if issue.CompletedAt != nil || issue.CanceledAt != nil {
					t.Fatal("reopened issue kept terminal dates")
				}
			}
		})
	}
}

func BenchmarkUnusedWorkflowStateDeletion(b *testing.B) {
	for _, count := range []int{0, 75000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			repo, old, next := workflowDeletionFixture(b, 0)
			if _, err := repo.db.ExecContext(context.Background(), `WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x<?) INSERT INTO issue_records(workspace_key,id,identifier,team_id,state_id,state_type,priority,assignee_id,project_id,creator_id,cycle_id,parent_id,sort_order,title,archived,version,created_at,updated_at,collection_order,data) SELECT 'test-workspace','scale-'||x,'S-'||x,'team_test','unrelated','',0,'','','','','',0,'',0,0,'','',x,'{}' FROM n WHERE x<=?`, count, count); err != nil {
				b.Fatal(err)
			}
			plan := workflowDeletionPlan(old, next)
			raw, _ := json.Marshal(old)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				if _, err := repo.db.ExecContext(context.Background(), `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES('test-workspace','states',?,0,?) ON CONFLICT(workspace_key,field,record_key) DO UPDATE SET data=excluded.data`, old.ID, raw); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				if err := repo.DeleteWorkflowStateRecords(context.Background(), "test-workspace", old.TeamID, plan); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestWorkflowDeletionRefreshesProjectProgress(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
	workspace := f.data.Workspace.URLKey
	settleProjectProgress(t, f.SQLiteStore, workspace)
	view := scaleIssuePersistenceView(t, f, true, false)
	replacement := domain.WorkflowState{ID: "p21-completed", Name: "Completed", Type: "completed", TeamID: issue.Team.ID}
	if err := view.DeleteWorkflowStateRecords(t.Context(), workspace, issue.Team.ID, workflowDeletionPlan(issue.State, replacement)); err != nil {
		t.Fatal(err)
	}
	moved, err := view.IssueRecord(t.Context(), workspace, issue.ID)
	if err != nil || moved.State.ID != replacement.ID {
		t.Fatalf("replacement state %q: %v", moved.State.ID, err)
	}
	settleProjectProgress(t, view, workspace)
	points := storedProgress(t, view, workspace, issue.Project.ID)
	if len(points) == 0 || points[len(points)-1].CompletedIssueCount != 1 || points[len(points)-1].StartedIssueCount != 0 {
		t.Fatalf("want one completed issue after replacement, got %+v", points)
	}
}

func TestDeletionIssuePageSQLiteStorageClass(t *testing.T) {
	for _, route := range []string{"workflow", "project"} {
		t.Run(route, func(t *testing.T) {
			repo, old, next := workflowDeletionFixture(t, 0)
			const workspace = "test-workspace"
			now := time.Now().UTC()
			var issues []domain.Issue
			for i := 1; i <= 2; i++ {
				id := fmt.Sprintf("mixed-%d", i)
				issues = append(issues, domain.Issue{
					ID: id, Identifier: fmt.Sprintf("MIX-%d", i), Title: id, Version: 1, Number: i,
					Team: domain.Team{ID: old.TeamID, Key: "MIX"}, State: old, SortOrder: float64(i),
					Project: &domain.ProjectSummary{ID: "mixed"}, CreatedAt: now, UpdatedAt: now,
				})
			}
			if err := repo.ImportIssues(t.Context(), workspace, issues); err != nil {
				t.Fatal(err)
			}
			// Simulate legacy storage directly. Keep the JSON IDs and the
			// page cursor unchanged, with a TEXT neighbor after the BLOB.
			for i, issue := range issues {
				query := "UPDATE issue_records SET collection_order=?"
				if i == 0 {
					query += ",id=CAST(id AS BLOB),identifier=CAST(identifier AS BLOB)"
				}
				if _, err := repo.db.DB.ExecContext(t.Context(), query+" WHERE workspace_key=? AND id=?", i+1, workspace, issue.ID); err != nil {
					t.Fatal(err)
				}
			}
			var reads []string
			ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
				if q == "SELECT data FROM issue_records WHERE workspace_key=? AND id=?" {
					reads = append(reads, args[1].(string))
				}
			})
			if route == "workflow" {
				if err := repo.DeleteWorkflowStateRecords(ctx, workspace, old.TeamID, workflowDeletionPlan(old, next)); err != nil {
					t.Fatal(err)
				}
			} else {
				tx, err := repo.db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				plan := ProjectRecordCascade{Field: "issues", ProjectID: "mixed", Apply: func(_, page *domain.Bootstrap) error {
					for i := range page.Issues {
						page.Issues[i].Project = nil
						page.Issues[i].ArchivedAt = &now
					}
					return nil
				}}
				if err := repo.scaleCascadeIssues(ctx, tx, workspace, &domain.Bootstrap{}, plan); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			// The TEXT upsert creates a row alongside the BLOB. Both count.
			var rows, blobs, total int
			if err := repo.db.QueryRowContext(t.Context(), `SELECT COUNT(*),SUM(typeof(id)='blob') FROM issue_records WHERE workspace_key=? AND state_id IN (?,?)`, workspace, old.ID, next.ID).Scan(&rows, &blobs); err != nil {
				t.Fatal(err)
			}
			if err := repo.db.QueryRowContext(t.Context(), `SELECT SUM(total) FROM issue_scope_counts WHERE workspace_key=? AND scope_type='workspace' AND state_id IN (?,?)`, workspace, old.ID, next.ID).Scan(&total); err != nil {
				t.Fatal(err)
			}
			if rows != 3 || blobs != 1 || total != rows || !slices.Equal(reads, []string{"mixed-1", "mixed-2"}) {
				t.Fatalf("rows=%d blobs=%d counted=%d point reads=%v", rows, blobs, total, reads)
			}
		})
	}
}

// Charge just the tuples, excluding statement headers, updates and separators.
// The one-byte budget stops ExecContext at admission, before any driver call.
func TestDeletionWriteMinimum(t *testing.T) {
	bill := func(tuple string, args []any) int {
		t.Helper()
		var cost int
		ctx := withSQLWriteBytesObserver(t.Context(), func(n int) { cost += n })
		tx := &sqlTx{maxTransactionBytes: 1}
		if _, err := tx.ExecContext(ctx, tuple, args...); !errors.Is(err, ErrTransactionWriteBudget) {
			t.Fatalf("expected admission to stop the write, got %v", err)
		}
		return cost
	}
	for _, key := range []string{"", "tiny", "界"} {
		// True is the shortest JSON boolean. Zero dates omit fractional seconds.
		issue := domain.Issue{ID: key, Identifier: key, Title: key, Team: domain.Team{ID: key},
			Creator: domain.User{ID: key, Active: true, EmailVerified: true}}
		for _, workflow := range []bool{false, true} {
			if workflow {
				issue.ArchivedAt, issue.StatusChangedAt = nil, &time.Time{}
			} else {
				issue.ArchivedAt = &time.Time{}
			}
			values, err := issueRecordValues(key, issue)
			if err != nil {
				t.Fatal(err)
			}
			row, err := contentRecordRowFor(key, issueFieldHistoryKind, key, nextIssueFieldHistory(key, time.Time{}, 1, 1, nil))
			if err != nil {
				t.Fatal(err)
			}
			got := bill(issueRecordValuesSQL, values) + bill(contentRecordTuple, row.args())
			if minimum := deletionIssueMinBytes + (2+3*6)*len(key); got < minimum {
				t.Errorf("workflow=%t key=%q: tuple charge %d below minimum %d", workflow, key, got, minimum)
			}
		}
	}
}
