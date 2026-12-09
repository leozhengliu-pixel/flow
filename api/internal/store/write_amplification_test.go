package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func auditWrites(t *testing.T, repo *SQLiteStore) func() map[string]int {
	t.Helper()
	ctx := context.Background()
	if _, err := repo.db.ExecContext(ctx, `CREATE TABLE write_audit (table_name TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"issue_records", "issue_label_records", "issue_permission_records", "issue_subscriber_records", "issue_attribute_records", "workspace_metadata_records", "workspace_states", "workspace_content_records"} {
		for _, op := range []string{"INSERT", "UPDATE", "DELETE"} {
			if _, err := repo.db.ExecContext(ctx, fmt.Sprintf("CREATE TRIGGER audit_%s_%s AFTER %s ON %s BEGIN INSERT INTO write_audit VALUES('%s'); END", table, op, op, table, table)); err != nil {
				t.Fatal(err)
			}
		}
	}
	return func() map[string]int {
		t.Helper()
		rows, err := repo.db.QueryContext(ctx, "SELECT table_name,COUNT(*) FROM write_audit GROUP BY table_name")
		if err != nil {
			t.Fatal(err)
		}
		result := map[string]int{}
		for rows.Next() {
			var key string
			var n int
			if err := rows.Scan(&key, &n); err != nil {
				t.Fatal(err)
			}
			result[key] = n
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
		if _, err := repo.db.ExecContext(ctx, "DELETE FROM write_audit"); err != nil {
			t.Fatal(err)
		}
		return result
	}
}

// Issue writes maintain one field-CAS checkpoint per changed issue, but must
// not rewrite unrelated discussion or other issues' checkpoints.
func allowOnlyIssueHistoryWrites(t *testing.T, repo *SQLiteStore, ids []string) {
	t.Helper()
	if _, err := repo.db.ExecContext(t.Context(), `CREATE TABLE allowed_history_writes(issue_id TEXT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if _, err := repo.db.ExecContext(t.Context(), `INSERT INTO allowed_history_writes VALUES(?)`, id); err != nil {
			t.Fatal(err)
		}
	}
	for _, operation := range []string{"INSERT", "UPDATE", "DELETE"} {
		row := "NEW"
		if operation == "DELETE" {
			row = "OLD"
		}
		query := fmt.Sprintf(`CREATE TRIGGER guard_content_%s BEFORE %s ON workspace_content_records
			WHEN %s.kind<>'issue_field_history' OR NOT EXISTS (SELECT 1 FROM allowed_history_writes WHERE issue_id=%s.resource_id)
			BEGIN SELECT RAISE(ABORT,'unrelated content write'); END`, operation, operation, row, row)
		if _, err := repo.db.ExecContext(t.Context(), query); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUnchangedImportAndIndexDeltasDoNotRewriteRows(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ctx := context.Background()
	data := repo.Bootstrap()
	key := data.Workspace.URLKey
	issues := make([]domain.Issue, 100)
	for i := range issues {
		issue := data.Issues[0]
		issue.ID = fmt.Sprintf("write-%03d", i)
		issue.Identifier = fmt.Sprintf("WRITE-%d", i)
		issue.SubscriberIDs = []string{data.Viewer.ID}
		issue.Labels = []domain.IssueLabel{{ID: "one", Name: "One"}}
		issue.Permissions = []domain.IssuePermission{{SubjectType: "user", SubjectID: data.Viewer.ID, Role: "viewer"}}
		issues[i] = issue
	}
	if err := repo.ImportIssues(ctx, key, issues); err != nil {
		t.Fatal(err)
	}
	writes := auditWrites(t, repo)
	allowOnlyIssueHistoryWrites(t, repo, []string{issues[0].ID})
	if err := repo.ImportIssues(ctx, key, issues); err != nil {
		t.Fatal(err)
	}
	if changes := writes(); len(changes) != 0 {
		t.Fatalf("no-op import wrote rows: %+v", changes)
	}
	issues[0].Title = "Only the title changes"
	if err := repo.ImportIssues(ctx, key, issues); err != nil {
		t.Fatal(err)
	}
	if changes := writes(); !reflect.DeepEqual(changes, map[string]int{"issue_records": 1, "workspace_content_records": 1}) {
		t.Fatalf("title edit rewrote indexes: %+v", changes)
	}
	issues[0].Labels = append(issues[0].Labels, domain.IssueLabel{ID: "two", Name: "Two"})
	if err := repo.ImportIssues(ctx, key, issues[:1]); err != nil {
		t.Fatal(err)
	}
	if changes := writes(); !reflect.DeepEqual(changes, map[string]int{"issue_records": 1, "issue_label_records": 1, "workspace_content_records": 1}) {
		t.Fatalf("adding label rewrote unchanged indexes: %+v", changes)
	}
}

func TestMetadataPersistsOnlyChangedEntitiesAndPreservesReloadOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flow.db")
	repo, err := OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { repo.Close() }()
	ctx := WithColdWork(t.Context(), "write amplification fixture")
	data := repo.Bootstrap()
	key := data.Workspace.URLKey
	if err := repo.MutateWorkspace(ctx, key, "project.created", "large-metadata", nil, func(data *domain.Bootstrap) error {
		for i := 0; i < 100; i++ {
			project := data.Projects[0]
			project.ID = fmt.Sprintf("project-%03d", i)
			project.Description = strings.Repeat("p", 2048)
			data.Projects = append(data.Projects, project)
		}
		data.ImportJobs = append(data.ImportJobs, domain.ImportJob{ID: "input", Status: "mapping", Rows: []map[string]string{{"title": strings.Repeat("r", 20000)}}, CreatedAt: time.Now().UTC()})
		data.ProjectUpdates["project-000"] = []domain.ProjectUpdate{{ID: "old", Body: "Old update", CreatedAt: time.Now().UTC()}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	writes := auditWrites(t, repo)
	if err := repo.MutateWorkspace(ctx, key, "project.updated", "project-000", nil, func(data *domain.Bootstrap) error {
		for i := range data.Projects {
			if data.Projects[i].ID == "project-000" {
				data.Projects[i].Name = "Only one changed"
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	changes := writes()
	if changes["workspace_metadata_records"] != 1 || changes["workspace_states"] != 0 || changes["workspace_content_records"] != 0 || changes["issue_records"] != 0 {
		t.Fatalf("project edit amplified: %+v", changes)
	}
	projectID := "project-000"
	updateCtx := WithMutationScope(ctx, MutationScope{Resources: []string{projectID}})
	if err := repo.MutateWorkspace(updateCtx, key, "project.update_created", projectID, nil, func(data *domain.Bootstrap) error {
		data.ProjectUpdates[projectID] = append([]domain.ProjectUpdate{{ID: "new", ProjectID: projectID, Body: "New update", CreatedAt: time.Now().UTC()}}, data.ProjectUpdates[projectID]...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if changes := writes(); changes["workspace_metadata_records"] != 1 || changes["workspace_states"] != 0 {
		t.Fatalf("adding update rewrote history: %+v", changes)
	}
	before := repo.Bootstrap()
	if err := repo.ReloadAllWorkspaces(ctx); err != nil {
		t.Fatal(err)
	}
	after := repo.Bootstrap()
	if !reflect.DeepEqual(before.Projects, after.Projects) || !reflect.DeepEqual(before.ProjectUpdates, after.ProjectUpdates) || len(after.ImportJobs[0].Rows) != 1 {
		t.Fatal("reload lost ordered metadata or input")
	}
	repo.Close()
	repo, err = OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	after = repo.Bootstrap()
	if !reflect.DeepEqual(before.Projects, after.Projects) || !reflect.DeepEqual(before.ProjectUpdates, after.ProjectUpdates) || len(after.ImportJobs[0].Rows) != 1 {
		t.Fatal("restart lost metadata or import input")
	}
	var raw []byte
	if err := repo.db.QueryRowContext(ctx, "SELECT data FROM workspace_states WHERE workspace_key=?", key).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if len(raw) > 10000 || strings.Contains(string(raw), strings.Repeat("r", 100)) {
		t.Fatal("uploaded source remains inside root metadata")
	}
	if err := repo.MutateWorkspace(ctx, key, "import.committed", "input", nil, func(data *domain.Bootstrap) error {
		data.ImportJobs[0].Status = "completed"
		data.ImportJobs[0].Rows = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var inputs int
	if err := repo.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_content_records WHERE kind='import_input'").Scan(&inputs); err != nil {
		t.Fatal(err)
	}
	if inputs != 0 {
		t.Fatal("completed CSV import retained its discarded source file")
	}
}

func TestReleaseFavoriteMutationDoesNotScanOrRewriteUnrelatedMetadata(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ctx := WithColdWork(t.Context(), "write amplification fixture")
	data := repo.Bootstrap()
	workspace := data.Workspace.URLKey
	for index := range 5000 {
		id := fmt.Sprintf("unrelated-%05d", index)
		raw := []byte(fmt.Sprintf(`{"id":%q,"value":%q}`, id, strings.Repeat("x", 128)))
		if _, err := repo.db.ExecContext(ctx, `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'unrelated',?,?,?)`, workspace, id, index, raw); err != nil {
			t.Fatal(err)
		}
	}
	writes := auditWrites(t, repo)
	created := domain.Favorite{ID: "favorite-release", UserID: data.Viewer.ID, ResourceType: "release", ResourceID: "release-large", Position: -1, CreatedAt: time.Now().UTC()}
	if err := repo.MutateWorkspace(ctx, workspace, "favorite.added", created.ResourceID, map[string]string{"type": "release"}, func(next *domain.Bootstrap) error {
		next.Favorites = append(next.Favorites, created)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if changed := writes(); !reflect.DeepEqual(changed, map[string]int{"workspace_metadata_records": 1}) {
		t.Fatalf("release favorite amplified writes: %+v", changed)
	}
	var unrelated int
	if err := repo.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='unrelated'`, workspace).Scan(&unrelated); err != nil || unrelated != 5000 {
		t.Fatalf("unrelated metadata changed: count=%d err=%v", unrelated, err)
	}
	if err := repo.MutateWorkspace(ctx, workspace, "favorite.removed", created.ResourceID, map[string]string{"type": "release"}, func(next *domain.Bootstrap) error {
		next.Favorites = slices.DeleteFunc(next.Favorites, func(item domain.Favorite) bool { return item.ID == created.ID })
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if changed := writes(); !reflect.DeepEqual(changed, map[string]int{"workspace_metadata_records": 1}) {
		t.Fatalf("release unfavorite amplified writes: %+v", changed)
	}
}

func TestLegacyPrependDoesNotRenumberExistingIssueRows(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ctx := context.Background()
	data := repo.Bootstrap()
	key := data.Workspace.URLKey
	writes := auditWrites(t, repo)
	issue := data.Issues[0]
	issue.ID = "prepended"
	issue.Identifier = "PRE-10000"
	issue.Number = 10000
	if err := repo.MutateWorkspace(WithColdWork(ctx, "prepend write"), key, "issue.created", issue.ID, nil, func(data *domain.Bootstrap) error {
		data.Issues = append([]domain.Issue{issue}, data.Issues...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if changes := writes(); changes["issue_records"] > 2 {
		t.Fatalf("prepend rewrote existing rows: %+v", changes)
	}
	actual := repo.Bootstrap()
	if actual.Issues[0].ID != issue.ID {
		t.Fatal("prepend order changed")
	}
	if err := repo.MutateWorkspace(WithColdWork(ctx, "prepend write"), key, "issue.deleted", issue.ID, nil, func(data *domain.Bootstrap) error { data.Issues = data.Issues[1:]; return nil }); err != nil {
		t.Fatal(err)
	}
	if changes := writes(); changes["issue_records"] != 1 {
		t.Fatalf("delete renumbered existing rows: %+v", changes)
	}
}

func TestTransactionWriteBudgetRollsBackEvenWhenCallerIgnoresFailure(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ctx := context.Background()
	if _, err := repo.db.ExecContext(ctx, "CREATE TABLE budget_probe(value TEXT)"); err != nil {
		t.Fatal(err)
	}
	tx, err := repo.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	tx.maxTransactionBytes = 1024
	if _, err := tx.ExecContext(ctx, "INSERT INTO budget_probe(value) VALUES(?)", "small"); err != nil {
		t.Fatal(err)
	}
	_, err = tx.ExecContext(ctx, "UPDATE budget_probe SET value=?", strings.Repeat("x", 2048))
	if !errors.Is(err, ErrTransactionWriteBudget) {
		t.Fatal(err)
	}
	if err := tx.Commit(); !errors.Is(err, ErrTransactionWriteBudget) {
		t.Fatalf("oversized transaction committed: %v", err)
	}
	var count int
	if err := repo.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM budget_probe").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("partial transaction survived")
	}
}

func TestMetadataMigrationRestoresLegacyJSONWithoutMutatingIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flow.db")
	repo, err := OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	data := repo.Bootstrap()
	data = collectionMetadata(data)
	data.ImportJobs = []domain.ImportJob{{ID: "legacy-input", Status: "mapping", Rows: []map[string]string{{"Title": "Legacy"}}, CreatedAt: time.Now().UTC()}}
	data.MigrationJobs = []domain.MigrationJob{{ID: "legacy-migration", Status: "mapping", Bundle: json.RawMessage(`{"version":1}`), CreatedAt: time.Now().UTC()}}
	raw, _ := json.Marshal(data)
	if _, err := repo.db.ExecContext(ctx, "DELETE FROM workspace_metadata_records"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.db.ExecContext(ctx, "UPDATE workspace_states SET data=?", raw); err != nil {
		t.Fatal(err)
	}
	// A database with inline metadata predates the data migrations as well.
	if _, err := repo.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version>=1000`); err != nil {
		t.Fatal(err)
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	maintenance, err := OpenDatabaseForMaintenance(ctx, DatabaseConfig{Driver: "sqlite", Path: path})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := maintenance.PrepareMetadata(ctx); err != nil {
		_ = maintenance.Close()
		t.Fatal(err)
	}
	if err := maintenance.Close(); err != nil {
		t.Fatal(err)
	}
	repo, err = OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	actual := repo.Bootstrap()
	if !reflect.DeepEqual(actual.Projects, data.Projects) || !reflect.DeepEqual(actual.Teams, data.Teams) {
		t.Fatal("legacy migration lost entities")
	}
	if len(actual.ImportJobs[0].Rows) != 1 || string(actual.MigrationJobs[0].Bundle) != `{"version":1}` {
		t.Fatal("legacy migration lost uploaded source")
	}
}

func TestMetadataRawObjectRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "raw-metadata.db")
	repo, err := OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	key := repo.Bootstrap().Workspace.URLKey
	values := map[string]any{}
	for i := 0; i < 200; i++ {
		values[fmt.Sprintf("field-%03d", i)] = map[string]any{"visible": i%2 == 0, "width": i + 1}
	}
	raw, _ := json.Marshal(values)
	err = repo.MutateWorkspace(WithColdWork(t.Context(), "write amplification fixture"), key, "project_display_default.updated", "defaults", nil, func(data *domain.Bootstrap) error {
		data.ProjectDisplayDefault = raw
		return nil
	})
	repo.Close()
	if err != nil {
		t.Fatal(err)
	}
	repo, err = OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	metadata, ok := repo.WorkspaceMetadata(key)
	if !ok || string(metadata.ProjectDisplayDefault) != string(raw) {
		t.Fatal("split raw object did not survive restart")
	}
}

func TestImportBoundsRejectBeforeWriting(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ctx := context.Background()
	data := repo.Bootstrap()
	issue := data.Issues[0]
	writes := auditWrites(t, repo)
	for _, batch := range [][]domain.Issue{{issue, issue}, make([]domain.Issue, 1001), {{ID: ""}}} {
		if err := repo.ImportIssues(ctx, data.Workspace.URLKey, batch); err == nil {
			t.Fatal("invalid import accepted")
		}
	}
	issue.Description = strings.Repeat("x", 1<<20)
	if err := repo.ImportIssues(ctx, data.Workspace.URLKey, []domain.Issue{issue}); err == nil {
		t.Fatal("oversized issue accepted")
	}
	if changed := writes(); len(changed) != 0 {
		t.Fatalf("rejected imports wrote rows: %+v", changed)
	}
}

func TestDisplayChangesDoNotRewriteReferencedIssuesOrComments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flow.db")
	repo, err := OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { repo.Close() }()
	ctx := WithColdWork(t.Context(), "write amplification fixture")
	data := repo.Bootstrap()
	key := data.Workspace.URLKey
	issue := data.Issues[0]
	if err := repo.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), key, "test.seed_comment", issue.ID, nil, func(data *domain.Bootstrap) error {
		data.Comments[issue.ID] = append(data.Comments[issue.ID], domain.Comment{ID: "display-comment", Body: "Preserved body", User: issue.Creator, CreatedAt: time.Now().UTC()})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	writes := auditWrites(t, repo)
	if err := repo.MutateWorkspace(ctx, key, "user.updated", issue.Creator.ID, nil, func(data *domain.Bootstrap) error {
		for i := range data.Users {
			if data.Users[i].ID == issue.Creator.ID {
				data.Users[i].DisplayName = "Renamed person"
			}
		}
		for i := range data.Teams {
			if data.Teams[i].ID == issue.Team.ID {
				data.Teams[i].Name = "Renamed team"
			}
		}
		for i := range data.States {
			if data.States[i].ID == issue.State.ID {
				data.States[i].Name = "Renamed status"
			}
		}
		for i := range data.Labels {
			if data.Labels[i].ID == issue.Labels[0].ID {
				data.Labels[i].Name = "Renamed label"
			}
		}
		refreshIssueReferences(data)
		refreshDisplayReferences(data)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if changed := writes(); changed["issue_records"] != 0 || changed["workspace_content_records"] != 0 {
		t.Fatalf("display update cascaded to stored history: %+v", changed)
	}
	verify := func() {
		t.Helper()
		current, err := repo.IssueRecord(ctx, key, issue.ID)
		if err != nil || current.Creator.DisplayName != "Renamed person" || current.Team.Name != "Renamed team" || current.State.Name != "Renamed status" || current.Labels[0].Name != "Renamed label" {
			t.Fatalf("stale references: %+v %v", current, err)
		}
		comments, _, err := repo.IssueContent(ctx, key, issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, comment := range comments {
			if comment.ID == "display-comment" {
				found = comment.User.DisplayName == "Renamed person" && comment.Body == "Preserved body"
			}
		}
		if !found {
			t.Fatal("comment author display did not refresh")
		}
	}
	verify()
	repo.Close()
	repo, err = OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	verify()
}

func TestTitleMutationDoesNotCopyUnchangedDescriptionIntoDomainEvent(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ctx := context.Background()
	data := repo.Bootstrap()
	issue := data.Issues[0]
	issue.Description = strings.Repeat("large description", 4096)
	if err := repo.ImportIssues(ctx, data.Workspace.URLKey, []domain.Issue{issue}); err != nil {
		t.Fatal(err)
	}
	var event domain.DomainEvent
	repo.SetWebhookSink(func(_ string, value domain.DomainEvent) { event = value })
	result, err := repo.UpdateIssueRecord(ctx, data.Workspace.URLKey, issue.ID, nil, IssueMutationScope{}, func(_ *domain.Bootstrap, current *domain.Issue) error { current.Title = "Changed title"; return nil })
	if err != nil || result.Description != issue.Description {
		t.Fatal("title update lost description")
	}
	if len(event.Payload) > 1024 || len(event.PreviousValues) != 0 {
		t.Fatalf("title update copied an unchanged document into the event: payload=%d previous=%d", len(event.Payload), len(event.PreviousValues))
	}
	var changes map[string]any
	if json.Unmarshal(event.Payload, &changes) != nil || changes["title"] != "Changed title" {
		t.Fatal("event lost the actual change")
	}
}

func TestUnchangedIssueRecordCallbackDoesNotWrite(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ctx := context.Background()
	data := repo.Bootstrap()
	issue := data.Issues[0]
	writes := auditWrites(t, repo)
	result, err := repo.UpdateIssueRecord(ctx, data.Workspace.URLKey, issue.ID, nil, IssueMutationScope{}, func(*domain.Bootstrap, *domain.Issue) error {
		return ErrNoMutation
	})
	if err != nil || result.Version != issue.Version || result.ID != issue.ID {
		t.Fatalf("no-op mutation failed: %#v %v", result, err)
	}
	if changes := writes(); len(changes) != 0 {
		t.Fatalf("no-op issue callback wrote rows: %+v", changes)
	}
}

func TestDiscussionWritesPreserveUnrelatedMetadataWithoutRewritingIt(t *testing.T) {
	for _, path := range []string{"issue", "scoped"} {
		t.Run(path, func(t *testing.T) {
			if path == "scoped" {
				// Exercise the compatibility MutationScope writer instead of the issue point writer.
			}
			repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "discussion.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer repo.Close()
			base := repo.Bootstrap()
			workspace, issue := base.Workspace.URLKey, base.Issues[0]
			if err := repo.MutateWorkspace(WithColdWork(t.Context(), "write amplification fixture"), workspace, "test.seed_metadata", issue.ID, nil, func(data *domain.Bootstrap) error {
				for i := range 20 {
					id := fmt.Sprintf("discussion-metadata-%d", i)
					data.IssueSLAs = append(data.IssueSLAs, domain.IssueSLA{ID: id, IssueID: issue.ID})
					data.SLAEvents = append(data.SLAEvents, domain.SLAEvent{ID: id, IssueID: issue.ID})
					data.Subscriptions = append(data.Subscriptions, domain.Subscription{ID: id, ResourceID: id})
					data.Favorites = append(data.Favorites, domain.Favorite{ID: id, ResourceID: id})
					data.AuditLog = append(data.AuditLog, domain.AuditLogEntry{ID: id})
					data.IntegrationDeliveries = append(data.IntegrationDeliveries, domain.IntegrationDelivery{ID: id, Payload: json.RawMessage(`{}`)})
					data.Trash = append(data.Trash, domain.TrashEntry{ID: id, Payload: json.RawMessage(`{}`)})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			fields := []string{"issueSlas", "slaEvents", "subscriptions", "favorites", "auditLog", "integrationDeliveries", "trash"}
			before, _ := repo.WorkspaceMetadataFields(workspace, fields...)
			writes := auditWrites(t, repo)
			ctx := WithIssueDiscussionMutation(t.Context(), issue.ID, "isolated-comment")
			if path == "scoped" {
				ctx = WithMutationScope(WithoutIssueRecordMutations(ctx), MutationScope{IssueIDs: []string{issue.ID}})
			}
			ctx = WithMetadataOutputOwner(ctx, func(close func()) bool {
				t.Cleanup(close)
				return true
			})
			input := domain.CommentCreateInput{Body: "Only this comment changes"}
			if err := repo.MutateIssueCommentCreation(ctx, workspace, issue.ID, input, input, func(data *domain.Bootstrap) error {
				data.Comments[issue.ID] = append(data.Comments[issue.ID], domain.Comment{ID: "isolated-comment", Body: input.Body, CreatedAt: time.Now().UTC()})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if got := writes(); !reflect.DeepEqual(got, map[string]int{"workspace_content_records": 1}) {
				t.Fatalf("comment rewrote unrelated rows: %v", got)
			}
			if err := repo.ReloadAllWorkspaces(t.Context()); err != nil {
				t.Fatal(err)
			}
			if after, _ := repo.WorkspaceMetadataFields(workspace, fields...); !reflect.DeepEqual(before, after) {
				t.Fatal("comment changed unrelated metadata after reload")
			}
		})
	}
}
