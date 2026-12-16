//go:build loadtest

package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func loadtestSeedQuery(t *testing.T, repo *SQLiteStore, query string, args ...any) []string {
	t.Helper()
	rows, err := repo.db.QueryContext(t.Context(), query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	columns, _ := rows.Columns()
	result := []string{}
	for rows.Next() {
		parts := make([]string, len(columns))
		pointers := make([]any, len(parts))
		for i := range parts {
			pointers[i] = &parts[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			t.Fatal(err)
		}
		result = append(result, strings.Join(parts, "|"))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestSyntheticSeedSurvivesRestart(t *testing.T) {
	clock, batch := syntheticSeedClock, syntheticSeedBatchBytes
	t.Cleanup(func() { syntheticSeedClock, syntheticSeedBatchBytes = clock, batch })
	stamp := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)
	syntheticSeedClock = func() time.Time { return stamp }
	syntheticSeedBatchBytes = 3000
	ctx := WithColdWork(t.Context(), "synthetic seed fixture")
	path := filepath.Join(t.TempDir(), "flow.db")
	const workspace = "test-workspace"
	open := func() *SQLiteStore {
		t.Helper()
		repo, err := OpenSQLiteTestFixture(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = repo.Close() })
		return repo
	}
	repo := open()
	data, ok := repo.WorkspaceMetadataFields(workspace, "teams", "users")
	if !ok || len(data.Teams) == 0 || len(data.Users) == 0 {
		t.Fatal("load fixture is missing its team or users")
	}
	users := make([]string, 0, len(data.Users))
	for _, user := range data.Users {
		users = append(users, user.ID)
	}
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := repo.MutateWorkspace(WithMetadataFields(ctx, "trash", "aiConversations"), workspace, "application_policy.updated", "", nil, func(data *domain.Bootstrap) error {
		data.Trash = append(data.Trash, domain.TrashEntry{ID: "sw276-trash-old", ResourceType: "document", ResourceID: "sw276-old", Title: "Old", Payload: json.RawMessage(`{"id":"sw276-old"}`), DeletedAt: at, ExpiresAt: at})
		data.AIConversations = append(data.AIConversations, domain.AIConversation{ID: "sw276-conv-old", UserID: data.Viewer.ID, Title: "Old", CreatedAt: at, UpdatedAt: at})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.WorkspaceStateBytes(ctx, "sw276-missing"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("missing workspace: %v", err)
	}
	spec := SyntheticMetadata{
		Projects: 5, ProjectBytes: 1000, Trash: 4, TrashBytes: 1000, Documents: 3, DocumentBytes: 1500,
		Conversations: 5, ConversationBytes: 700, Notifications: 7, TeamIDs: []string{data.Teams[0].ID}, UserIDs: users, Relations: true,
	}
	var realtime []string
	repo.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) { realtime = append(realtime, event.Type) })
	decodes := repo.WorkspaceMetadataDecodes()
	if err := repo.SeedSyntheticMetadata(ctx, workspace, spec); err != nil {
		t.Fatal(err)
	}
	repo.SetRealtimeSink(nil)
	const batches = 2 + 2 + 2 + 2 + 3
	if got := len(slices.DeleteFunc(slices.Clone(realtime), func(kind string) bool { return kind != "loadtest.seeded" })); got != batches {
		t.Fatalf("seed realtime publications = %d, want %d", got, batches)
	}
	keys := loadtestSeedQuery(t, repo, `SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND (record_key LIKE 'lt-%' OR record_key LIKE 'document_load_%' OR record_key LIKE 'project_load_%' OR record_key LIKE 'sw276-%') ORDER BY field,collection_order,record_key`, workspace)
	want := []string{
		"sw276-conv-old", "lt-conv-0000", "lt-conv-0001", "lt-conv-0002", "lt-conv-0003", "lt-conv-0004",
		"document_load_0000", "document_load_0001", "document_load_0002",
		"project_load_00000", "project_load_00001", "project_load_00002", "project_load_00003", "project_load_00004",
		"sw276-trash-old", "lt-trash-0000", "lt-trash-0001", "lt-trash-0002", "lt-trash-0003",
	}
	if !slices.Equal(keys, want) {
		t.Fatalf("seed record order = %v, want %v", keys, want)
	}
	const rowsSQL = `SELECT field,record_key,collection_order,data FROM workspace_metadata_records WHERE workspace_key=? AND (record_key LIKE 'lt-%' OR record_key LIKE 'document_load_%' OR record_key LIKE 'project_load_%' OR record_key LIKE 'sw276-%') ORDER BY field,collection_order,record_key`
	const contentSQL = `SELECT kind,resource_id,id,record_version,data FROM workspace_content_records WHERE workspace_key=? AND id LIKE 'notification_load_%' ORDER BY kind,id`
	const eventsSQL = `SELECT seq,id,event_type,aggregate_id,payload,COALESCE(previous_values,''),COALESCE(actor_id,'') FROM domain_events WHERE workspace_id=? AND event_type='loadtest.seeded' ORDER BY seq`
	records := loadtestSeedQuery(t, repo, rowsSQL, workspace)
	content := loadtestSeedQuery(t, repo, contentSQL, workspace)
	events := loadtestSeedQuery(t, repo, eventsSQL, data.Workspace.ID)
	if len(content) != spec.Notifications || len(events) != batches {
		t.Fatalf("seed saved %d notifications and %d events", len(content), len(events))
	}
	sizes, err := repo.WorkspaceStateBytes(ctx, workspace)
	if err != nil || sizes["projects"] < spec.Projects*spec.ProjectBytes || repo.WorkspaceMetadataDecodes() != decodes || repo.metadataResidency.work.used != 0 {
		t.Fatalf("seed sizes %v, decodes added %d, work %d: %v", sizes, repo.WorkspaceMetadataDecodes()-decodes, repo.metadataResidency.work.used, err)
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := open()
	for _, check := range []struct {
		name, query, key string
		want             []string
	}{{"records", rowsSQL, workspace, records}, {"content", contentSQL, workspace, content}, {"events", eventsSQL, data.Workspace.ID, events}} {
		if got := loadtestSeedQuery(t, reopened, check.query, check.key); !slices.Equal(got, check.want) {
			t.Errorf("%s changed after restart", check.name)
		}
	}
	if got, err := reopened.WorkspaceStateBytes(ctx, workspace); err != nil || !reflect.DeepEqual(got, sizes) {
		t.Fatalf("reopened sizes %v, want %v: %v", got, sizes, err)
	}
}

// TestSyntheticProjectsUseRealIDPrefixes keeps the seeded projects on the
// lookup path real projects take: the API names every project "project_...",
// and an ID lookup finds the projects collection from that prefix. An
// unprefixed fixture ID made each project write search the whole workspace.
func TestSyntheticProjectsUseRealIDPrefixes(t *testing.T) {
	spec := SyntheticMetadata{Projects: 3, ProjectBytes: 1024, TeamIDs: []string{"team_load"}, Relations: true}
	for i := range spec.Projects {
		project := scaleSyntheticProject(domain.User{ID: "usr_load"}, spec, i, time.Unix(0, 0))
		ids := []string{project.ID, project.Milestones[0].ID, project.DescriptionRevisions[0].ID}
		ids = append(ids, project.DependencyIDs...)
		for _, id := range ids {
			if field, _ := metadataAggregatePrefixField(id); field != "projects" {
				t.Errorf("project %d: ID %q resolves to field %q, want projects", i, id, field)
			}
		}
		for _, comment := range project.Comments {
			if !strings.HasPrefix(comment.ID, "comment_") {
				t.Errorf("project %d: comment ID %q lacks the comment_ prefix", i, comment.ID)
			}
		}
	}
}
