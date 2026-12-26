package store

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestSQLiteSnapshotPoolOwnership(t *testing.T) {
	t.Setenv("FLOW_SQLITE_SNAPSHOT_CONNS", "2")
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "pool.db")
	open := func() *SQLiteStore {
		t.Helper()
		repo, err := OpenDatabase(DatabaseConfig{Driver: "sqlite", Path: path, MaxOpenConns: 1})
		if err != nil {
			t.Fatal(err)
		}
		return repo
	}
	seed := open()
	t.Cleanup(func() { _ = seed.Close() })
	user, token, err := seed.Register(ctx, "Snapshot owner", idgen.New("snapshot-")+"@example.test", "snapshot-fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := seed.VerifyEmail(ctx, token); err != nil {
		t.Fatal(err)
	}
	user.EmailVerified = true
	label := domain.IssueLabel{ID: "pool-label", Name: "Pool", Scope: "Workspace", ResourceType: "issue"}
	created, err := seed.CreateWorkspaceWith(ContextWithActor(ctx, user), "Snapshot", "snapshot", "us", func(data *domain.Bootstrap) error {
		data.Labels = []domain.IssueLabel{label}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	workspace := created.Workspace.URLKey
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}

	repo := open()
	defer repo.Close()
	if !repo.BoundedMetadataEnabled() || repo.db.snapshots == nil || repo.db.sqliteReads == nil {
		t.Fatal("bounded file-backed SQLite must have both read pools")
	}
	if repo.db.Stats().MaxOpenConnections != 1 || repo.db.snapshots.Stats().MaxOpenConnections != 2 || repo.db.sqliteReads.Stats().MaxOpenConnections != 1 {
		t.Fatal("writer, snapshot and point-read pool capacities changed")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	writer, err := repo.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if _, err := writer.ExecContext(ctx, `UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='labels' AND record_key=?`, []byte(`{"id":"pool-label","name":"Committed","scope":"Workspace","resourceType":"issue"}`), workspace, label.ID); err != nil {
		t.Fatal(err)
	}
	view, ok := repo.WorkspaceMetadataForRead(WithColdWork(ctx, "pool test"), workspace)
	if !ok || view.Workspace.ID != created.Workspace.ID || !slices.Equal(view.Labels, []domain.IssueLabel{label}) {
		t.Fatalf("snapshot view lost the committed label: %+v", view.Labels)
	}

	const query = `SELECT json_extract(data, '$.name') FROM workspace_metadata_records WHERE workspace_key=? AND field='labels' AND record_key=?`
	reader, err := repo.db.BeginTx(ctx, metadataReadOptions(repo.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Rollback()
	var queryOnly int
	if err := reader.QueryRowContext(ctx, `PRAGMA query_only`).Scan(&queryOnly); err != nil || queryOnly != 1 {
		t.Fatalf("snapshot query_only=%d: %v", queryOnly, err)
	}
	var name string
	if err := reader.QueryRowContext(ctx, query, workspace, label.ID).Scan(&name); err != nil || name != "Pool" {
		t.Fatalf("snapshot during write = %q, %v", name, err)
	}
	// Saturate both other pools before checking the point reader's connection.
	secondReader, err := repo.db.BeginTx(ctx, metadataReadOptions(repo.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer secondReader.Rollback()
	if repo.db.Stats().InUse != 1 || repo.db.snapshots.Stats().InUse != 2 {
		t.Fatal("transactions did not occupy their designated pools")
	}
	if err := repo.db.QueryRowContext(ctx, query, workspace, label.ID).Scan(&name); err != nil || name != "Pool" {
		t.Fatalf("point read during write = %q, %v", name, err)
	}
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := reader.QueryRowContext(ctx, query, workspace, label.ID).Scan(&name); err != nil || name != "Pool" {
		t.Fatalf("existing snapshot after commit = %q, %v", name, err)
	}
	if err := repo.db.QueryRowContext(ctx, query, workspace, label.ID).Scan(&name); err != nil || name != "Committed" {
		t.Fatalf("new point read after commit = %q, %v", name, err)
	}
}

func TestSQLiteSearchReadsUseWAL(t *testing.T) {
	t.Setenv("FLOW_SQLITE_SNAPSHOT_CONNS", "2")
	repo, data := searchVisibilityWorkspace(t)
	q := IssueRecordQuery{Workspace: data.Workspace.URLKey, Access: &IssueRecordAccess{
		UserID: data.Viewer.ID, WorkspaceID: data.Workspace.ID, VisibleTeamIDs: []string{"team_search_public"},
	}}
	if repo.db.snapshots == nil || repo.db.sqliteReads == nil {
		t.Fatal("search and point-read pools are required")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	writer, err := repo.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if _, err := writer.ExecContext(ctx, `UPDATE issue_records SET archived=1 WHERE workspace_key=? AND id='search_shared_child'`, q.Workspace); err != nil {
		t.Fatal(err)
	}
	point, err := repo.db.sqliteReads.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer point.Close()
	// Retain one search connection while a scoped FTS query uses the other.
	// It must complete even though both the writer and point reader are busy.
	reader, err := repo.db.snapshots.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	writerBefore, pointBefore := repo.db.Stats(), repo.db.sqliteReads.Stats()
	var found bool
	err = repo.SearchIssueCandidates(ctx, q, "Needle", nil, 20, func(issue domain.Issue) error {
		if issue.ID == "search_shared_child" {
			found = true
		}
		return nil
	})
	if err != nil || !found {
		t.Fatalf("scoped search did not read the committed snapshot: child=%v err=%v", found, err)
	}
	if repo.db.Stats().WaitCount != writerBefore.WaitCount || repo.db.sqliteReads.Stats().WaitCount != pointBefore.WaitCount {
		t.Fatal("search competed for the writer or point-read connection")
	}
}

func TestSQLiteWritePreparationWithBusySnapshots(t *testing.T) {
	f := openJournalScaleDatabase(t, DatabaseConfig{Driver: "sqlite", Path: filepath.Join(t.TempDir(), "preparation.db"), MaxOpenConns: 1})
	ws, actor := f.data.Workspace.URLKey, f.data.Viewer
	_, session, err := f.createSession(t.Context(), actor)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	issue := domain.Issue{ID: idgen.New("issue_"), Title: "Target", Version: 1, Number: 1, Identifier: "DISC-1",
		Team: f.data.Teams[0], Creator: actor, CreatedAt: now, UpdatedAt: now, SubscriberIDs: []string{actor.ID}}
	if err := f.ImportIssues(t.Context(), ws, []domain.Issue{issue}); err != nil {
		t.Fatal(err)
	}
	const doc = "document_snapshot"
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), ws, "test.delete_seed", "", nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects, domain.Project{ID: "existing", Name: "Existing", CreatedAt: now, UpdatedAt: now})
		data.Documents = append(data.Documents, domain.Document{ID: doc, SlugID: doc, Title: doc, Creator: actor, CreatedAt: now, UpdatedAt: now, Version: 1})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if report, err := f.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
		t.Fatalf("prepare: %+v %v", report, err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	discussion := &discussionWriteFixture{scaleFixture: f, view: view, ws: ws, actor: actor, session: session}
	input := domain.CommentCreateInput{Body: "Comment"}
	ctx := ContextWithActor(scaleResourceOutputContext(t), actor)
	comment := discussion.native(t, ctx, issue.ID, input, nil)
	if f.db.snapshots == nil || !f.db.useSQLiteSnapshots {
		t.Fatal("expected the serving snapshot pool")
	}
	for range f.db.snapshots.Stats().MaxOpenConnections {
		reader, err := f.db.BeginTx(t.Context(), metadataReadOptions("sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Rollback()
	}
	waits := f.db.snapshots.Stats().WaitCount
	t.Run("comment", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(comment, 2*time.Second)
		defer cancel()
		id := "comment_snapshot"
		err := view.MutateIssueCommentCreation(ctx, ws, issue.ID, input, map[string]string{"body": input.Body, "commentId": id}, func(data *domain.Bootstrap) error {
			data.Comments[issue.ID] = []domain.Comment{{ID: id, Version: 1, Body: input.Body, User: actor, CreatedAt: now}}
			discussion.activity(data, data.Issues[0], "comment.created", id, now)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
	t.Run("project", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if err := pointProjectCreate(ctx, view, ws, "created-local", nil); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("document", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		source, err := view.retainMetadataLogicalSource(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		owner := &ResourceRead{store: view, source: source}
		defer owner.Close()
		fence, err := view.beginDocumentDelete(ctx, owner, ws, &portfolioDocumentImage{ref: doc})
		if err != nil || fence == nil {
			t.Fatalf("document delete preparation: %v", err)
		}
		fence.source.Release()
	})
	if extra := f.db.snapshots.Stats().WaitCount - waits; extra != 0 {
		t.Fatalf("write preparation waited for readers %d times", extra)
	}
}
