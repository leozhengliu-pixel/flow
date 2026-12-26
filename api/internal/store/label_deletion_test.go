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

	"flow/api/internal/domain"
)

func removeTestLabel(id string) func(*domain.Bootstrap) error {
	return func(data *domain.Bootstrap) error {
		if len(data.Labels) != 1 || data.Labels[0].ID != id {
			return errors.New("label not found")
		}
		if len(data.Issues) > 1 || len(data.Projects) > 1 || len(data.Comments)+len(data.Activities)+len(data.Users) != 0 {
			return errors.New("unbounded label projection")
		}
		data.Labels = nil
		for i := range data.Issues {
			data.Issues[i].Labels = slices.DeleteFunc(data.Issues[i].Labels, func(label domain.IssueLabel) bool { return label.ID == id })
			data.Issues[i].SuggestedLabelIDs = slices.DeleteFunc(data.Issues[i].SuggestedLabelIDs, func(value string) bool { return value == id })
		}
		for i := range data.Projects {
			data.Projects[i].LabelIDs = slices.DeleteFunc(data.Projects[i].LabelIDs, func(value string) bool { return value == id })
		}
		data.Favorites = slices.DeleteFunc(data.Favorites, func(value domain.Favorite) bool { return value.ResourceType == "label" && value.ResourceID == id })
		return nil
	}
}

func addDeletionLabel(t testing.TB, repo *SQLiteStore, resource string) domain.IssueLabel {
	t.Helper()
	label := domain.IssueLabel{ID: "delete_target", Name: "Unused label", ResourceType: resource, Scope: "Workspace"}
	if err := repo.MutateWorkspace(WithColdWork(context.Background(), "workspace fixture"), "test-workspace", "label.created", label.ID, nil, func(data *domain.Bootstrap) error { data.Labels = append(data.Labels, label); return nil }); err != nil {
		t.Fatal(err)
	}
	return label
}

func TestUnusedProjectLabelDeletionDoesNotReadOrRewriteUnrelatedCollections(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "labels.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	label := addDeletionLabel(t, repo, "project")
	// Unrelated corrupt bodies make accidental workspace hydration fail loudly.
	for _, query := range []string{
		`UPDATE issue_records SET data='invalid issue JSON'`,
		`UPDATE workspace_content_records SET data='invalid discussion JSON'`,
		// Keep the searchable scalar fields valid for the indexing trigger, but
		// make full Project decoding fail on the unrelated revision collection.
		`UPDATE workspace_metadata_records SET data='{"descriptionRevisions":"invalid project body"}' WHERE field='projects'`,
	} {
		if _, err := repo.db.ExecContext(t.Context(), query); err != nil {
			t.Fatal(err)
		}
	}
	writes := auditWrites(t, repo)
	if err := repo.MutateLabelDeletion(t.Context(), "test-workspace", "label.deleted", label.ID, false, removeTestLabel(label.ID)); err != nil {
		t.Fatal(err)
	}
	changed := writes()
	if changed["workspace_metadata_records"] != 1 || len(changed) != 1 {
		t.Fatalf("unused label touched unrelated rows: %v", changed)
	}
	metadata, _ := repo.WorkspaceMetadata("test-workspace")
	if slices.ContainsFunc(metadata.Labels, func(value domain.IssueLabel) bool { return value.ID == label.ID }) {
		t.Fatal("deleted label remained in cache")
	}
	if err := repo.MutateLabelDeletion(t.Context(), "test-workspace", "label.deleted", label.ID, false, removeTestLabel(label.ID)); err == nil || err.Error() != "label not found" {
		t.Fatalf("missing label did not retain handler validation: %v", err)
	}
}

func TestLabelDeletionUpdatesOnlyAssociatedEntitiesAndPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "labels.db")
	repo, err := OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { repo.Close() }()
	label := addDeletionLabel(t, repo, "issue")
	data := repo.Bootstrap()
	issue := data.Issues[0]
	issue.ID = "associated-issue"
	issue.Identifier = "DEL-1"
	issue.Labels = []domain.IssueLabel{label}
	issue.SuggestedLabelIDs = []string{label.ID, "keep"}
	suggested := issue
	suggested.ID = "suggested-only"
	suggested.Identifier = "DEL-2"
	suggested.Labels = nil
	if err := repo.ImportIssues(t.Context(), "test-workspace", []domain.Issue{issue, suggested}); err != nil {
		t.Fatal(err)
	}
	project := data.Projects[0]
	project.ID = "associated-project"
	project.LabelIDs = []string{label.ID, "keep"}
	if err := repo.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), "test-workspace", "project.updated", project.ID, nil, func(next *domain.Bootstrap) error {
		next.Projects = append(next.Projects, project)
		next.Favorites = append(next.Favorites, domain.Favorite{ID: "label-favorite", ResourceType: "label", ResourceID: label.ID})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	allowOnlyIssueHistoryWrites(t, repo, []string{issue.ID, suggested.ID})
	writes := auditWrites(t, repo)
	revision, err := repo.issueCountRevision(t.Context(), "test-workspace")
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.MutateLabelDeletion(t.Context(), "test-workspace", "label.deleted", label.ID, false, removeTestLabel(label.ID)); err != nil {
		t.Fatal(err)
	}
	if current, err := repo.issueCountRevision(t.Context(), "test-workspace"); err != nil || current != revision+1 {
		t.Fatalf("issue revision after cascade: got %d, want %d (%v)", current, revision+1, err)
	}
	changed := writes()
	if changed["issue_records"] != 0 || changed["workspace_metadata_records"] != 3 || changed["workspace_states"] != 0 || changed["workspace_content_records"] != 0 {
		t.Fatalf("unexpected request writes: %v", changed)
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	repo, err = OpenSQLiteTestFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	drainLabelCascades(t, repo)
	updated := repo.Bootstrap()
	for _, item := range updated.Issues {
		if item.ID == issue.ID || item.ID == suggested.ID {
			if len(item.Labels) != 0 || !slices.Equal(item.SuggestedLabelIDs, []string{"keep"}) || item.Version != issue.Version+1 {
				t.Fatalf("stale issue after restart: %s labels=%v suggestions=%v version=%d", item.ID, item.Labels, item.SuggestedLabelIDs, item.Version)
			}
		}
	}
	for _, item := range updated.Projects {
		if item.ID == project.ID && !slices.Equal(item.LabelIDs, []string{"keep"}) {
			t.Fatal("project cascade was not persisted")
		}
	}
	if slices.ContainsFunc(updated.Favorites, func(item domain.Favorite) bool { return item.ID == "label-favorite" }) {
		t.Fatal("favorite survived deletion")
	}
}

func TestLabelDeletionRollbackLeavesAllRowsAndCacheUntouched(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "labels.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	label := addDeletionLabel(t, repo, "project")
	data := repo.Bootstrap()
	project := data.Projects[0]
	project.LabelIDs = []string{label.ID}
	if err := repo.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), "test-workspace", "project.updated", project.ID, nil, func(next *domain.Bootstrap) error { next.Projects[0] = project; return nil }); err != nil {
		t.Fatal(err)
	}
	validation := errors.New("injected cascade failure")
	err = repo.MutateLabelDeletion(t.Context(), "test-workspace", "label.deleted", label.ID, false, func(next *domain.Bootstrap) error {
		if len(next.Projects) > 0 {
			return validation
		}
		return removeTestLabel(label.ID)(next)
	})
	if !errors.Is(err, validation) {
		t.Fatalf("got %v", err)
	}
	updated := repo.Bootstrap()
	if !slices.ContainsFunc(updated.Labels, func(item domain.IssueLabel) bool { return item.ID == label.ID }) || !slices.Contains(updated.Projects[0].LabelIDs, label.ID) {
		t.Fatal("failed cascade changed state")
	}
}

func TestLabelDeletionCatalogReferences(t *testing.T) {
	for _, mode := range []string{"complete", "incomplete", "omitted", "missing"} {
		t.Run(mode, func(t *testing.T) {
			f := journalScaleDatabase(t)
			ctx, workspace := t.Context(), f.data.Workspace.URLKey
			seed := WithColdWork(ctx, "label catalog fixture")
			const labelID, projectID, initiativeID = "cascade-label", "cascade-project", "cascade-initiative"
			if err := f.MutateWorkspace(seed, workspace, "directory.labels", labelID, nil, func(data *domain.Bootstrap) error {
				data.Labels = append(data.Labels, domain.IssueLabel{ID: labelID, Name: "Cascade label", Scope: "Workspace", ResourceType: "project"})
				data.Projects = append(data.Projects, domain.Project{ID: projectID, LabelIDs: []string{labelID, "keep"}})
				data.Initiatives = append(data.Initiatives, domain.Initiative{ID: initiativeID, LabelIDs: []string{"keep"}, ProjectIDs: []string{projectID}})
				if mode == "complete" {
					name := strings.Repeat("project name ", 360)
					for i := range 128 {
						data.Projects = append(data.Projects, domain.Project{ID: fmt.Sprintf("unlabeled-%03d", i), Name: name})
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if report, err := f.PrepareBoundedMetadata(ctx); err != nil || !report.Ready {
				t.Fatalf("prepare bounded metadata: %+v, %v", report, err)
			}
			view := coldIncrementalReloadedView(t, f, workspace)
			// Advance the SQL snapshot past the view's installed generation.
			if err := f.MutateWorkspace(seed, workspace, "initiative.updated", initiativeID, nil, func(data *domain.Bootstrap) error {
				for i := range data.Initiatives {
					if data.Initiatives[i].ID == initiativeID {
						data.Initiatives[i].LabelIDs = []string{labelID, "keep"}
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			var query string
			switch mode {
			case "incomplete":
				query = `UPDATE metadata_catalog_collections SET phase=1 WHERE workspace_key=? AND field IN ('projects','initiatives')`
			case "omitted":
				query = `UPDATE metadata_catalog_collections SET omissions=1 WHERE workspace_key=? AND field IN ('projects','initiatives')`
			case "missing":
				query = `DELETE FROM metadata_catalog_collections WHERE workspace_key=? AND field IN ('projects','initiatives')`
			}
			if query != "" {
				if _, err := f.db.ExecContext(ctx, query, workspace); err != nil {
					t.Fatal(err)
				}
			}
			headers, references := 0, 0
			observed := WithSQLStatementObserver(ctx, func(statement string) {
				if strings.HasPrefix(statement, "SELECT summary FROM metadata_catalog WHERE") {
					headers++
				}
				if strings.HasPrefix(statement, "SELECT field,record_key FROM metadata_catalog_relations WHERE") && strings.Contains(statement, "relation='labelIds'") {
					references++
				}
			})
			budget := view.metadataResidency.work
			budget.mu.Lock()
			limit := budget.limit
			if mode == "complete" {
				// Reserving each catalog header until Close would exceed this
				// budget. The parser can reuse its allowance as it streams.
				budget.limit = 4 << 20
			}
			budget.mu.Unlock()
			read, err := view.BeginIssueLabelDirectoryRead(observed, workspace, f.data.Viewer.ID, nil, nil)
			budget.mu.Lock()
			budget.limit = limit
			budget.mu.Unlock()
			if mode == "incomplete" || mode == "missing" {
				if !errors.Is(err, ErrBoundedMetadataCoverage) {
					t.Fatalf("stale label read with uncovered catalog: %v", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				defer read.Close()
				var tokens []ResourceDirectoryToken
				if err := read.Visit(ctx, func(row *ResourceDirectoryValue) error {
					if row.Label.ID == labelID {
						tokens = append(tokens, row.Token)
					}
					return nil
				}); err != nil || len(tokens) != 1 {
					t.Fatalf("label selection: %v, %v", tokens, err)
				}
				if err := read.CountLabelPage(ctx, tokens, true); err != nil {
					t.Fatal(err)
				}
				value, err := read.Load(ctx, tokens[0])
				if err != nil {
					t.Fatal(err)
				}
				if value.Label.IssueCount != 2 {
					t.Errorf("want two contributors, got %d", value.Label.IssueCount)
				}
				value.Close()
				read.Close()
			}
			events := 0
			view.SetRealtimeSink(func(_ string, _ domain.RealtimeEvent) { events++ })
			mutate := func(data *domain.Bootstrap) error {
				for i := range data.Initiatives {
					data.Initiatives[i].LabelIDs = slices.DeleteFunc(data.Initiatives[i].LabelIDs, func(id string) bool { return id == labelID })
				}
				return removeTestLabel(labelID)(data)
			}
			if err := view.MutateLabelDeletion(observed, workspace, "label.deleted", labelID, false, mutate); err != nil {
				t.Fatal(err)
			}
			if indexed := mode == "complete"; (headers == 2) != indexed || (references > 0) != indexed || events != 1 {
				t.Fatalf("headers=%d references=%d events=%d", headers, references, events)
			}
			for field, id := range map[string]string{"projects": projectID, "initiatives": initiativeID} {
				var raw []byte
				if err := f.db.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?`, workspace, field, id).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				var record struct{ LabelIDs []string }
				if err := json.Unmarshal(raw, &record); err != nil || !slices.Equal(record.LabelIDs, []string{"keep"}) {
					t.Fatalf("%s references: %v, %v", field, record.LabelIDs, err)
				}
			}
		})
	}
}

func BenchmarkUnusedProjectLabelDeletion(b *testing.B) {
	for _, count := range []int{0, 75000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			repo, err := OpenSQLiteTestFixture(filepath.Join(b.TempDir(), "labels.db"))
			if err != nil {
				b.Fatal(err)
			}
			defer repo.Close()
			label := addDeletionLabel(b, repo, "project")
			// Deliberately tiny synthetic rows model cardinality without large disk use.
			if _, err := repo.db.ExecContext(context.Background(), `WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x<?) INSERT INTO issue_records(workspace_key,id,identifier,team_id,state_id,state_type,priority,assignee_id,project_id,creator_id,cycle_id,parent_id,sort_order,title,archived,version,created_at,updated_at,collection_order,data) SELECT 'test-workspace','scale-'||x,'S-'||x,'','','',0,'','','','','',0,'',0,0,'','',x,'{}' FROM n WHERE x<=?`, count, count); err != nil {
				b.Fatal(err)
			}
			raw, _ := json.Marshal(label)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				if _, err := repo.db.ExecContext(context.Background(), `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES('test-workspace','labels',?,0,?) ON CONFLICT(workspace_key,field,record_key) DO UPDATE SET data=excluded.data`, label.ID, raw); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				if err := repo.MutateLabelDeletion(context.Background(), "test-workspace", "label.deleted", label.ID, false, removeTestLabel(label.ID)); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestProjectLabelRemoval(t *testing.T) {
	removed := map[string]bool{"gone": true, "gone2": true}
	patch := func(ctx context.Context, raw []byte, expected ...string) ([]byte, error) {
		return projectLabelRemoval(ctx, nil, "p", raw, []domain.Project{{ID: "p", LabelIDs: expected}}, removed)
	}
	const prefix = `{"id":"p","name":"gone","nested":{"labelIds":["gone"]},"lab\u0065lIds": `
	const suffix = ` ,"scopeHistory":[]}`
	const input = prefix + `["gone","keep","gone2","gone"]` + suffix
	if got, err := patch(t.Context(), []byte(input), "keep"); err != nil || string(got) != prefix+`["keep"]`+suffix {
		t.Fatalf("escaped label key: %s, %v", got, err)
	}
	for _, input := range []string{`{"name":"gone"}`, `{"labelIds":null}`, `{"labelIds":   [  ] }`} {
		raw := []byte(input)
		if got, err := patch(t.Context(), raw); err != nil || string(got) != input || &got[0] != &raw[0] {
			t.Fatalf("expected original bytes for %s, got %s, %v", input, got, err)
		}
	}
	for _, tc := range []struct {
		name, raw string
		expected  []string
	}{
		{"duplicate key", `{"labelIds":[],"LABELIDS":["gone"]}`, nil},
		{"different result", input, []string{"other"}},
		{"missing list", `{"id":"p"}`, []string{"keep"}},
	} {
		if got, err := patch(t.Context(), []byte(tc.raw), tc.expected...); !errors.Is(err, ErrMetadataRecordQuery) || got != nil {
			t.Errorf("%s: got %s, %v", tc.name, got, err)
		}
	}
	var typeErr *json.UnmarshalTypeError
	if got, err := patch(t.Context(), []byte(`{"labelIds":0}`)); !errors.As(err, &typeErr) || got != nil {
		t.Fatalf("non-list labels: got %s, %v", got, err)
	}
	for _, projects := range [][]domain.Project{nil, {{ID: "other"}}, {{ID: "p"}, {ID: "p"}}} {
		if _, err := projectLabelRemoval(t.Context(), nil, "p", []byte(`{}`), projects, removed); !errors.Is(err, ErrMetadataRecordQuery) {
			t.Errorf("unexpected project selection accepted: %v", err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	// Cancellation takes precedence even over validating the selected project.
	if _, err := projectLabelRemoval(ctx, nil, "p", []byte(input), nil, removed); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled selection: %v", err)
	}
	if _, err := patch(ctx, []byte(input), "keep"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled removal: %v", err)
	}
}
