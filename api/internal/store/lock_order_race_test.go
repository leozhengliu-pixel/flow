package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestPointFencesLockEpochLast(t *testing.T) {
	const project, document = "ci-project-05", "lock-order-document"
	root := func(workspace string) rowLock {
		return rowLock{"SELECT version FROM record_versions WHERE workspace_key=? AND field='@core' AND record_key='root'", []any{workspace}}
	}
	t.Run("journal mode before resource epoch", func(t *testing.T) {
		f, view, workspace := lockOrderFixture(t)
		ctx := ContextWithActor(t.Context(), f.data.Viewer)
		requireLockOrder(t, f, rowLock{"SELECT id FROM record_journal_mode WHERE id=?", []any{1}}, epochRow(f), func() error {
			return pointProjectAdd(ctx, view, workspace, project, "ordered", nil)
		})
	})
	t.Run("session before summary epoch", func(t *testing.T) {
		f, _, workspace := lockOrderFixture(t)
		actor, token := rotationMember(t, f, true)
		view := coldIncrementalReloadedView(t, f, workspace)
		ctx := WithProjectResourceSession(summaryEditContext(t.Context(), actor), token, allowProjectFixtureMethod)
		requireLockOrder(t, f, rowLock{"SELECT token_hash FROM auth_sessions WHERE token_hash=?", []any{tokenHash(token)}}, epochRow(f), func() error {
			return editSummary(ctx, view, workspace, "ordered", nil)
		})
	})
	t.Run("field version before summary epoch", func(t *testing.T) {
		f, _, workspace := lockOrderFixture(t)
		actor, token := rotationMember(t, f, true)
		view := coldIncrementalReloadedView(t, f, workspace)
		ctx := WithProjectResourceSession(summaryEditContext(t.Context(), actor), token, allowProjectFixtureMethod)
		requireLockOrder(t, f, rowLock{"SELECT version FROM metadata_field_versions WHERE workspace_key=? AND field='users'", []any{workspace}}, epochRow(f), func() error {
			return editSummary(ctx, view, workspace, "ordered", nil)
		})
	})
	t.Run("version before create epoch", func(t *testing.T) {
		f, view, workspace := lockOrderFixture(t)
		ctx := ContextWithActor(t.Context(), f.data.Viewer)
		requireLockOrder(t, f, root(workspace), epochRow(f), func() error {
			return pointProjectCreate(ctx, view, workspace, "ordered-project", nil)
		})
	})
	t.Run("row before archive version", func(t *testing.T) {
		f, view, workspace, snapshot, now := archiveProjectFixture(t, 2)
		id := snapshot.Projects[0].ID
		requireLockOrder(t, f,
			rowLock{"SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", []any{workspace, id}},
			rowLock{"SELECT version FROM record_versions WHERE workspace_key=? AND field='projects' AND record_key=?", []any{workspace, id}},
			func() error { return view.ArchiveStaleProjects(t.Context(), workspace, snapshot, now) })
	})
	t.Run("version before document epoch", func(t *testing.T) {
		f, view, workspace := lockOrderFixture(t)
		create := projectLinkCreate(view, workspace, document, nil, time.Now().UTC())
		requireLockOrder(t, f, root(workspace), epochRow(f), func() error {
			return create(scaleResourceOutputContext(t))
		})
	})
}

func TestScheduledNotifyLockOrder(t *testing.T) {
	const id = "workflow_lock_order"
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	fixture := func(t *testing.T) (scaleFixture, string, func() error) {
		f, _, workspace := lockOrderFixture(t)
		creator := f.data.Viewer.ID
		if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "workflow.lock_order", "", nil, func(data *domain.Bootstrap) error {
			data.WorkflowDefinitions = append(data.WorkflowDefinitions, domain.WorkflowDefinition{
				ID: id, CreatorID: creator, Enabled: true, Name: id, Trigger: "schedule", Schedule: "* * * * *", MaxAttempts: 3, NextRunAt: &now,
				Actions: []domain.WorkflowAction{{Type: "notify", Config: map[string]string{}}},
			})
			data.WorkflowRuns = []domain.WorkflowRun{}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		view := coldIncrementalReloadedView(t, f, workspace)
		ctx := scaleResourceOutputContext(t)
		return f, workspace, func() error {
			handled, err := view.TryScheduledNotify(ctx, workspace, WorkflowScheduleItem{WorkflowID: id, Trigger: "schedule"}, func(data *domain.Bootstrap) error {
				next, d := now.Add(time.Minute), &data.WorkflowDefinitions[0]
				data.Notifications = []domain.Notification{{
					ID: "notification_lock_order", RecipientID: creator, Type: "workflow", SourceType: "workflow", SourceID: d.ID,
					Actor: data.Viewer, Category: "loops", GroupKey: "workflow:" + d.ID, OccurrenceCount: 1,
					LatestActorIDs: []string{creator}, CreatedAt: now, UpdatedAt: now,
				}}
				data.WorkflowRuns = append(data.WorkflowRuns, domain.WorkflowRun{
					ID: "workflow_run_lock_order", WorkflowID: d.ID, Trigger: "schedule", Status: "succeeded", Attempt: 1,
					Output: map[string]string{}, ScheduledAt: now, StartedAt: now, CompletedAt: &now,
				})
				d.LastRunAt, d.UpdatedAt, d.NextRunAt = &now, now, &next
				d.LastRunStatus, d.ConsecutiveErr = "succeeded", 0
				return nil
			})
			if err == nil && !handled {
				return errors.New("the bounded notify declined the job")
			}
			return err
		}
	}
	version := func(workspace string) rowLock {
		return rowLock{"SELECT version FROM record_versions WHERE workspace_key=? AND field='@core' AND record_key='root'", []any{workspace}}
	}
	t.Run("journal mode before account", func(t *testing.T) {
		f, _, notify := fixture(t)
		requireLockOrder(t, f, rowLock{"SELECT id FROM record_journal_mode WHERE id=?", []any{1}},
			rowLock{"SELECT id FROM auth_users WHERE id=?", []any{f.data.Viewer.ID}}, notify)
	})
	t.Run("account before membership", func(t *testing.T) {
		f, _, notify := fixture(t)
		requireLockOrder(t, f, rowLock{"SELECT id FROM auth_users WHERE id=?", []any{f.data.Viewer.ID}},
			rowLock{"SELECT user_id FROM workspace_memberships WHERE workspace_id=? AND user_id=?", []any{f.data.Workspace.ID, f.data.Viewer.ID}}, notify)
	})
	t.Run("definition before version", func(t *testing.T) {
		f, workspace, notify := fixture(t)
		requireLockOrder(t, f, rowLock{"SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='workflowDefinitions' AND record_key=?", []any{workspace, id}},
			version(workspace), notify)
	})
	t.Run("version before epoch", func(t *testing.T) {
		f, workspace, notify := fixture(t)
		requireLockOrder(t, f, version(workspace), epochRow(f), notify)
	})
}

func TestLabelDeletionLockOrder(t *testing.T) {
	fixture := func(t *testing.T) (scaleFixture, string, string, func() error) {
		f, labels := labelBurstFixture(t, 1)
		ctx, workspace, id := t.Context(), f.data.Workspace.URLKey, labels[0].ID
		_, token, err := f.createSession(ctx, f.data.Viewer)
		if err != nil {
			t.Fatal(err)
		}
		view := prepareLabelBurstView(t, f)
		request := WithLabelDeletionAuthorization(ContextWithActor(ctx, f.data.Viewer), LabelDeletionAuthorization{
			WorkspaceID: f.data.Workspace.ID, PrincipalID: f.data.Viewer.ID, SessionToken: token, SessionUserID: f.data.Viewer.ID,
			Check: func(context.Context, domain.Bootstrap, IssueRecordAccess) error { return nil },
		})
		return f, tokenHash(token), id, func() error {
			return view.MutateLabelDeletion(request, workspace, "label.deleted", id, false, removeTestLabel(id))
		}
	}
	session := func(hash string) rowLock {
		return rowLock{"SELECT token_hash FROM auth_sessions WHERE token_hash=?", []any{hash}}
	}
	t.Run("journal mode before session", func(t *testing.T) {
		f, hash, _, remove := fixture(t)
		requireLockOrder(t, f, rowLock{"SELECT id FROM record_journal_mode WHERE id=?", []any{1}}, session(hash), remove)
	})
	t.Run("session before label", func(t *testing.T) {
		f, hash, id, remove := fixture(t)
		requireLockOrder(t, f, session(hash),
			rowLock{"SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='labels' AND record_key=?", []any{f.data.Workspace.URLKey, id}}, remove)
	})
}

// Two writers queue behind a third for a counter neither has seen. If the
// insert shared the existing row, both would then wait for the other to let
// go before raising the lock.
func TestExclusiveReservationsQueue(t *testing.T) {
	f, view, workspace := lockOrderFixture(t)
	if f.dialect == "sqlite" {
		t.Skip("SQLite has one writer")
	}
	if _, err := f.db.ExecContext(t.Context(), "INSERT INTO metadata_field_versions(workspace_key,field,version) VALUES(?,'users',0) ON CONFLICT(workspace_key,field) DO NOTHING", workspace); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name    string
		held    rowLock
		reserve func(context.Context, *sqlTx) error
	}{
		{"field version", rowLock{"SELECT version FROM metadata_field_versions WHERE workspace_key=? AND field='users'", []any{workspace}},
			func(_ context.Context, tx *sqlTx) error {
				err := lockFieldVersions(tx, workspace, []string{"users"}, nil, "users")
				if errors.Is(err, errFieldVersionConflict) {
					return nil // The counter had moved before this test.
				}
				return err
			}},
		{"epoch", epochRow(f), func(ctx context.Context, tx *sqlTx) error {
			a := &smallRecordAttempt{store: view, tx: tx, base: copyStamp{workspaceID: f.data.Workspace.ID}, lock: " FOR UPDATE"}
			if err := a.reserveAuthorizationEpoch(ctx, true); err != nil {
				return err
			}
			_, err := a.authorizationEpoch(ctx, a.lock)
			return err
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			holder := beginFenceTx(t, f.SQLiteStore)
			if err := lockRows(ctx, holder, test.held.query+" FOR UPDATE", test.held.args...); err != nil {
				t.Fatal(err)
			}
			results := make(chan error, 2)
			for range 2 {
				go func() {
					tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
					if err == nil {
						err = errors.Join(test.reserve(ctx, tx), tx.Rollback())
					}
					results <- err
				}()
			}
			awaitRowLockWaiters(t, f.SQLiteStore, 2, nil)
			if err := holder.Rollback(); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(<-results, <-results); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestWorkspaceRenameLocksMetadataBeforeVersions(t *testing.T) {
	f, _, ws := lockOrderFixture(t)
	next := f.data.Workspace
	next.URLKey = ws + "-moved"
	ctx := t.Context()
	requireLockOrder(t, f, rowLock{"SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", []any{ws, "ci-project-00"}},
		rowLock{"SELECT version FROM record_versions WHERE workspace_key=? AND field='projects' AND record_key=?", []any{ws, "ci-project-00"}}, func() error {
			_, err := f.UpdateWorkspace(ctx, ws, next)
			return err
		})
	if _, err := f.UpdateWorkspace(ctx, next.URLKey, f.data.Workspace); err != nil {
		t.Fatal(err)
	}
}

func TestCatalogRemovalLocksMembershipBeforeRoot(t *testing.T) {
	f := journalScaleDatabase(t)
	if f.dialect == "sqlite" {
		t.Skip("one writer")
	}
	ctx := t.Context()
	key := f.data.Workspace.URLKey + "-catalog"
	data, err := f.CreateWorkspace(ContextWithActor(ctx, f.data.Viewer), "Catalog removal", key, "us")
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int64{}
	requireLockOrder(t, f, rowLock{"SELECT user_id FROM workspace_memberships WHERE workspace_id=? AND user_id=?", []any{data.Workspace.ID, f.data.Viewer.ID}},
		rowLock{"SELECT workspace_id FROM workspace_states WHERE workspace_key=?", []any{key}},
		func() error {
			return f.RemoveWorkspaceFromCatalog(ctx, WorkspacePurgeTarget{Key: key, ID: data.Workspace.ID}, counts)
		})
	if counts["workspace_states"] != 1 || counts["workspace_memberships"] != 1 {
		t.Errorf("counts %v", counts)
	}
	if err := f.PurgeWorkspaceRows(ctx, WorkspacePurgeTarget{Key: key, ID: data.Workspace.ID}, map[string]int64{}); err != nil {
		t.Fatal(err)
	}
}

func TestSearchPruneWhileMetadataLocked(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	if f.dialect != "mysql" {
		t.Skip("MySQL locking subquery")
	}
	ctx := t.Context()
	if _, err := f.db.ExecContext(ctx, `INSERT INTO metadata_search_documents(workspace_key,field,record_key,content) VALUES(?,'projects','ci-project-00','project') ON CONFLICT(workspace_key,field,record_key) DO UPDATE SET content=excluded.content`, ws); err != nil {
		t.Fatal(err)
	}
	tx := beginFenceTx(t, f.SQLiteStore)
	defer tx.Rollback()
	if err := lockRows(ctx, tx, "SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=? FOR UPDATE", ws, "ci-project-00"); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var err error
	go func() { defer close(done); err = f.pruneMetadataSearchDocuments(ctx, ws, "projects") }()
	waited := awaitRowLockWait(t, f.SQLiteStore, done)
	tx.Rollback()
	<-done
	if waited || err != nil {
		t.Fatalf("prune waited=%t err=%v", waited, err)
	}
}

func TestSearchPruneRechecksOrphans(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "mysql" {
		t.Skip("MySQL paged search prune")
	}
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	var args []any
	for i := range 130 {
		args = append(args, ws, fmt.Sprintf("prune-%03d", i))
	}
	values := strings.TrimSuffix(strings.Repeat("(?, 'projects', ?, 'old'),", 130), ",")
	if _, err := f.db.ExecContext(t.Context(), "INSERT INTO metadata_search_documents(workspace_key,field,record_key,content) VALUES "+values, args...); err != nil {
		t.Fatal(err)
	}
	// Restore a project after the first page was selected but before its
	// search row was locked. Only the remaining orphans should be removed.
	const id = "prune-001"
	restored := false
	ctx := WithSQLStatementObserver(t.Context(), func(q string) {
		if !restored && strings.Contains(q, "FROM metadata_search_documents") && strings.HasSuffix(q, "FOR UPDATE") {
			restored = true
			insertSearchMetadata(t, f.SQLiteStore, ws, "projects", id, domain.Project{ID: id, Name: "Restored"})
		}
	})
	if err := f.pruneMetadataSearchDocuments(ctx, ws, "projects"); err != nil {
		t.Fatal(err)
	}
	got, err := queryStrings(t.Context(), f.db, "SELECT record_key FROM metadata_search_documents WHERE workspace_key=? AND field='projects' AND record_key LIKE 'prune-%'", ws)
	if err != nil || !restored || len(got) != 1 || got[0] != id {
		t.Fatalf("restored=%t remaining=%v err=%v", restored, got, err)
	}
}

func TestInstallApplicationLockOrder(t *testing.T) {
	for _, action := range []string{"install", "uninstall", "grant", "race"} {
		t.Run(action, func(t *testing.T) {
			f, view, ws := lockOrderFixture(t)
			if f.dialect == "sqlite" {
				t.Skip("one writer")
			}
			ctx := WithColdWork(ContextWithActor(t.Context(), f.data.Viewer), "lock order fixture")
			app := domain.ApplicationInstallation{ClientID: "lock-order", Name: "Lock order", InstalledBy: f.data.Viewer.ID, Scopes: []string{"read"}, Active: true, TeamIDs: []string{f.data.Teams[0].ID}}
			install := func() error { _, err := view.InstallApplication(ctx, ws, app, ""); return err }
			users := rowLock{"SELECT version FROM metadata_field_versions WHERE workspace_key=? AND field='users'", []any{ws}}
			switch action {
			case "install":
				requireLockOrder(t, f, users, epochRow(f), install)
			case "uninstall":
				a, err := view.InstallApplication(ctx, ws, app, "")
				if err != nil {
					t.Fatal(err)
				}
				requireLockOrder(t, f, users, epochRow(f), func() error { _, err := view.UninstallApplication(ctx, ws, a.ID); return err })
			case "grant":
				membership := rowLock{"SELECT user_id FROM workspace_memberships WHERE workspace_id=? AND user_id=?", []any{f.data.Workspace.ID, f.data.Viewer.ID}}
				requireLockOrder(t, f, membership, epochRow(f), func() error {
					_, err := view.CreateOAuthAuthorizationGrant(ctx, "order-code", domain.OAuthAuthorizationCode{ClientID: app.ClientID, UserID: f.data.Viewer.ID, WorkspaceKey: ws, Scopes: app.Scopes, ExpiresAt: time.Now().Add(time.Hour)}, domain.OAuthAuthorization{ID: "order-grant"}, nil)
					return err
				})
			case "race":
				requireLockRace(t, f, users, epochRow(f), " FOR SHARE", install)
			}
		})
	}
}

func TestOAuthRevokeLockOrder(t *testing.T) {
	f, _, ws := lockOrderFixture(t)
	ctx := WithColdWork(t.Context(), "lock order fixture")
	const id = "lock-order-grant"
	var keyID string
	if err := f.MutateWorkspace(ctx, ws, "test.grant", id, nil, func(data *domain.Bootstrap) error {
		data.OAuthAuthorizations = append(data.OAuthAuthorizations, domain.OAuthAuthorization{ID: id, ClientID: "client-0", UserID: f.data.Viewer.ID, Scopes: []string{"read"}, CreatedAt: time.Now().UTC()})
		keyID = data.APIKeys[0].ID
		data.APIKeys[0].AuthorizationID = id
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	requireLockOrder(t, f, rowLock{"SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='apiKeys' AND record_key=?", []any{ws, keyID}}, epochRow(f), func() error {
		return view.RevokeOAuthAuthorizationRecords(ctx, ws, id, f.data.Viewer.ID)
	})
}

// Complete both transactions with ordinary blocking locks. The peer holds
// its first row until the writer reaches it, then takes the second row.
func requireLockRace(t *testing.T, f scaleFixture, first, second rowLock, clause string, write func() error) {
	t.Helper()
	ctx := t.Context()
	peer := beginFenceTx(t, f.SQLiteStore)
	defer peer.Rollback()
	if f.dialect == "mysql" {
		// Give the peer a larger lock set so it can finish its check.
		if err := lockRows(ctx, peer, "SELECT version FROM record_versions WHERE workspace_key=? FOR SHARE", f.data.Workspace.URLKey); err != nil {
			t.Fatal(err)
		}
	}
	if err := lockRows(ctx, peer, first.query+clause, first.args...); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var writeErr error
	go func() { defer close(done); writeErr = write() }()
	if !awaitRowLockWait(t, f.SQLiteStore, done) {
		t.Fatalf("writer did not wait: %v", writeErr)
	}
	err := lockRows(ctx, peer, second.query+clause, second.args...)
	peer.Rollback()
	<-done
	if err != nil || writeErr != nil {
		t.Fatalf("peer %v, writer %v", err, writeErr)
	}
}

func TestIssueCreateLabelLockOrder(t *testing.T) {
	for _, race := range []bool{false, true} {
		t.Run(fmt.Sprint("race-", race), func(t *testing.T) {
			f, p := projectIssueFixture(t)
			if f.dialect == "sqlite" {
				t.Skip("one writer")
			}
			ws := f.data.Workspace.URLKey
			p.input.LabelIDs = []string{"ci-label-0"}
			row := func(field, key string) rowLock {
				return rowLock{"SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?", []any{ws, field, key}}
			}
			create := func() error {
				_, err := p.create(ContextWithActor(t.Context(), f.data.Viewer), func(data *domain.Bootstrap) error {
					for _, label := range data.Labels {
						if label.ID == p.input.LabelIDs[0] {
							data.Issues[0].Labels = []domain.IssueLabel{label}
							return projectIssueCallback(data)
						}
					}
					return errors.New("missing label input")
				})
				return err
			}
			label, project := row("labels", p.input.LabelIDs[0]), row("projects", *p.input.ProjectID)
			if race {
				requireLockRace(t, f, label, project, " FOR UPDATE", create)
			} else {
				requireLockOrder(t, f, label, project, create)
			}
		})
	}
}

func TestIssueFamilyLockOrder(t *testing.T) {
	for _, mode := range []string{"batch", "expand", "status"} {
		t.Run(mode, func(t *testing.T) {
			f, parent, child, _ := issueFamilyFixture(t)
			ws := f.data.Workspace.URLKey
			row := func(id string) rowLock {
				return rowLock{"SELECT id FROM issue_records WHERE workspace_key=? AND id=?", []any{ws, id}}
			}
			stop := errors.New("family selected")
			requireLockOrder(t, f, row(parent.ID), row(child.ID), func() error {
				var err error
				if mode == "batch" {
					err = runIssueBatchTarget(t, f.SQLiteStore, ws, child.ID, domain.IssueUpdateInput{StateID: &child.State.ID}, func(*domain.Bootstrap) error { return stop })
				} else {
					scope := MutationScope{IssueIDs: []string{child.ID}, StatusAutomation: mode == "status"}
					if mode == "expand" {
						scope.Expand = func([]domain.Issue) MutationScope { return MutationScope{IssueIDs: []string{parent.ID}} }
					}
					err = f.mutateScoped(t.Context(), ws, "issue.updated", nil, scope, func(*domain.Bootstrap) (string, error) { return "", stop })
				}
				if errors.Is(err, stop) {
					return nil
				}
				return fmt.Errorf("family callback: %v", err)
			})
		})
	}
}

// The first grant declares the empty inline array. Later grants use
// the record-only path exercised by TestOAuthRecordOnlyLockOrder.
func TestOAuthFirstGrantRootLock(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver == "sqlite" {
		t.Skip("requires row locks")
	}
	f, _, ws := lockOrderFixture(t)
	rootCollection(t, f.SQLiteStore, ws, "oauthAuthorizations", []byte("[]"))
	view := coldIncrementalReloadedView(t, f, ws)
	root := rowLock{"SELECT workspace_key FROM workspace_states WHERE workspace_key=?", []any{ws}}
	locked := false
	ctx := WithSQLStatementObserver(WithColdWork(ContextWithActor(t.Context(), f.data.Viewer), "first grant"), func(q string) {
		if q == root.query+" FOR UPDATE" {
			locked = true
		}
	})
	grant := domain.OAuthAuthorizationCode{ClientID: "first-grant", UserID: f.data.Viewer.ID, WorkspaceKey: ws, Scopes: []string{"read"}, ExpiresAt: time.Now().Add(time.Hour)}
	requireLockOrder(t, f, root, epochRow(f), func() error {
		_, err := view.CreateOAuthAuthorizationGrant(ctx, "first-grant-code", grant, domain.OAuthAuthorization{ID: "first-grant"}, nil)
		return err
	})
	if !locked {
		t.Fatal("first grant did not lock the root")
	}
	var count int
	if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='oauthAuthorizations' AND record_key=?", ws, "first-grant").Scan(&count); err != nil || count != 1 {
		t.Fatalf("grant rows=%d err=%v", count, err)
	}
}
