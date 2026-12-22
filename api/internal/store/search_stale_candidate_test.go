package store

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Save the text and the journal stamp from the same snapshot. Replaying it
// after the source changes simulates a delayed index consumer without
// changing foreground write behavior.
type searchCopyFixture struct {
	text, generation string
	version          int64
}

func readSearchCopyFixture(t *testing.T, f scaleFixture, field, key string) searchCopyFixture {
	t.Helper()
	table, id, kind := "metadata_search_documents", "d.record_key", "d.field"
	if field == "issues" {
		table, id, kind = "issue_search_documents", "d.issue_id", "'issues'"
	}
	var c searchCopyFixture
	query := "SELECT d.content,v.version,j.generation FROM " + table + " d JOIN record_versions v ON v.workspace_key=" + recordJournalIdentitySQL(f.dialect, "d.workspace_key") + " AND v.field=" + recordJournalIdentitySQL(f.dialect, kind) + " AND v.record_key=" + recordJournalIdentitySQL(f.dialect, id) + " CROSS JOIN record_journal_mode j WHERE j.id=1 AND j.enabled=1 AND v.deleted=0 AND d.workspace_key=? AND " + kind + "=? AND " + id + "=?"
	if err := f.db.QueryRowContext(t.Context(), query, f.data.Workspace.URLKey, field, key).Scan(&c.text, &c.version, &c.generation); err != nil || c.version < 1 || c.generation == "" {
		t.Fatalf("missing live %s search fixture, err=%v", field, err)
	}
	return c
}

func (c searchCopyFixture) install(t *testing.T, f scaleFixture, field, key string) {
	t.Helper()
	statement := "UPDATE metadata_search_documents SET content=?,source_version=?,source_generation=? WHERE workspace_key=? AND field=? AND record_key=?"
	args := []any{c.text, c.version, c.generation, f.data.Workspace.URLKey}
	if field == "issues" {
		statement = "UPDATE issue_search_documents SET content=?,source_version=?,source_generation=? WHERE workspace_key=? AND issue_id=?"
	} else {
		args = append(args, field)
	}
	if _, err := f.db.ExecContext(t.Context(), statement, append(args, key)...); err != nil {
		t.Fatal(err)
	}
}

func putSearchFixture(t *testing.T, f scaleFixture, field, id string, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := writeMetadataRecordRow(t.Context(), tx, f.data.Workspace.URLKey, metadataRecordKey{field, id}, metadataRecord{data: raw}, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestSearchStaleIssueCandidates(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	const term = "Kestrel01"
	issues := issueSearchProjectionIssues(f.data, 3)
	for i := range issues {
		issues[i].Title, issues[i].Description = term, ""
		issues[i].Version = 1
	}
	issues[0].UpdatedAt = issues[0].UpdatedAt.Add(time.Hour)
	issues[1].Team = domain.Team{ID: "otherprivate", Key: "PRV", Private: true}
	if err := f.ImportIssues(ctx, workspace, issues); err != nil {
		t.Fatal(err)
	}
	q := IssueRecordQuery{Workspace: workspace, Archived: "all", Access: &IssueRecordAccess{UserID: f.data.Viewer.ID, WorkspaceID: f.data.Workspace.ID, VisibleTeamIDs: []string{f.data.Teams[0].ID}}}
	old := readSearchCopyFixture(t, f, "issues", issues[0].ID)
	issues[0].Title = "Replacement"
	issues[0].Version++
	if err := f.ImportIssues(ctx, workspace, issues[:1]); err != nil {
		t.Fatal(err)
	}
	current := readSearchCopyFixture(t, f, "issues", issues[0].ID)
	if old.version >= current.version {
		t.Fatal("issue source did not advance")
	}
	want := []string{issues[2].ID}
	check := func(stage string) {
		t.Helper()
		ids, more, err := f.SearchIssueIDs(ctx, q, term, 1)
		if err != nil || more || !slices.Equal(ids, want) {
			t.Errorf("%s IDs count=%d more=%t err=%v", stage, len(ids), more, err)
		}
		var candidates []string
		err = f.SearchIssueCandidateTerms(ctx, q, []string{term, "Puffinzz"}, nil, 1, func(item domain.Issue) error { candidates = append(candidates, item.ID); return nil })
		if err != nil || !slices.Equal(candidates, want) {
			t.Errorf("%s text candidates count=%d err=%v", stage, len(candidates), err)
		}
		filter := q
		filter.SearchText, filter.IncludeTotal = term, true
		page, err := f.QueryIssueRecords(ctx, filter)
		if err != nil || len(page.Items) != 1 || page.Items[0].ID != want[0] || page.Total != 1 {
			t.Errorf("%s issue filter count=%d total=%d err=%v", stage, len(page.Items), page.Total, err)
		}
	}
	check("synchronous")
	readSearchCopyFixture(t, f, "issues", issues[2].ID).install(t, f, "issues", issues[2].ID)
	old.install(t, f, "issues", issues[0].ID)
	check("old text")
	current.install(t, f, "issues", issues[0].ID)
	check("repaired")
	if got, _, err := f.SearchIssueIDs(ctx, q, issues[0].Title, 1); err != nil || !slices.Equal(got, []string{issues[0].ID}) {
		t.Errorf("repaired issue count=%d err=%v", len(got), err)
	}
}

func TestSearchStaleMetadataCandidates(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	const term = "Kestrel01"
	project := domain.Project{ID: "d4-旧", Name: term, TeamIDs: []string{f.data.Teams[0].ID}, UpdatedAt: time.Now().UTC()}
	putSearchFixture(t, f, "projects", project.ID, project)
	old := readSearchCopyFixture(t, f, "projects", project.ID)
	project.Name = "Replacement"
	putSearchFixture(t, f, "projects", project.ID, project)
	current := readSearchCopyFixture(t, f, "projects", project.ID)
	if old.version >= current.version {
		t.Fatal("project source did not advance")
	}
	live := domain.Project{ID: "d4-live", Name: term, TeamIDs: project.TeamIDs, UpdatedAt: project.UpdatedAt.Add(-time.Hour)}
	putSearchFixture(t, f, "projects", live.ID, live)
	policy, access, err := f.IssueQueryAccess(ctx, workspace, f.data.Viewer.ID)
	if err != nil {
		t.Fatal(err)
	}
	q := SearchMetadataQuery{Scope: IssueRecordQuery{Workspace: workspace, Access: &access}, Types: map[string]bool{"project": true}, Terms: []string{term}, Limit: 1}
	check := func(stage string) {
		t.Helper()
		got, err := f.SearchMetadata(ctx, policy, q)
		if err != nil || len(got.Projects) != 1 || got.Projects[0].ID != live.ID {
			t.Errorf("%s wrong project page, count=%d err=%v", stage, len(got.Projects), err)
		}
		hits, err := f.metadataSearchHits(ctx, workspace, term, []string{"projects"}, 1)
		if err != nil || !slices.Equal(hits["projects"], []string{live.ID}) {
			t.Errorf("%s wrong batch before cap, count=%d err=%v", stage, len(hits["projects"]), err)
		}
	}
	check("synchronous")
	readSearchCopyFixture(t, f, "projects", live.ID).install(t, f, "projects", live.ID)
	old.install(t, f, "projects", project.ID)
	check("old text")
	old.version = current.version
	old.generation = "old-generation"
	old.install(t, f, "projects", project.ID)
	check("old generation")
	if _, err := f.db.ExecContext(ctx, "UPDATE metadata_search_documents SET source_version=NULL WHERE workspace_key=? AND field='projects' AND record_key=?", workspace, project.ID); err != nil {
		t.Fatal(err)
	}
	check("incomplete stamp")
	current.install(t, f, "projects", project.ID)
	check("repaired")
	q.Terms = []string{project.Name}
	if got, err := f.SearchMetadata(ctx, policy, q); err != nil || len(got.Projects) != 1 || got.Projects[0].ID != project.ID {
		t.Errorf("repaired project count=%d err=%v", len(got.Projects), err)
	}
}

func TestSearchStaleDocumentCap(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	const term = "Kestrel01"
	if _, err := f.db.ExecContext(ctx, "INSERT INTO metadata_search_documents(workspace_key,field,record_key,content) VALUES(?,'documents',?,?)", workspace, "d4-gone", term); err != nil {
		t.Fatal(err)
	}
	if ids, err := f.SearchDocumentIDs(ctx, workspace, []string{term}, true, 1); err != nil || len(ids) != 0 {
		t.Errorf("tombstone consumed a result slot, count=%d err=%v", len(ids), err)
	}
	for _, name := range []string{"d4-before", "d4-live"} {
		putSearchFixture(t, f, "documents", name, domain.Document{ID: name, Title: term + " 中文"})
	}
	stale := readSearchCopyFixture(t, f, "documents", "d4-before")
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := deleteMetadataRecordRow(ctx, tx, workspace, metadataRecordKey{"documents", "d4-before"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	putSearchFixture(t, f, "documents", "d4-before", domain.Document{ID: "d4-before", Title: "Replacement"})
	if reinserted := readSearchCopyFixture(t, f, "documents", "d4-before"); reinserted.version <= stale.version {
		t.Fatal("recreated document lost its prior version")
	}
	stale.install(t, f, "documents", "d4-before")
	readSearchCopyFixture(t, f, "documents", "d4-live").install(t, f, "documents", "d4-live")
	for _, all := range []bool{true, false} {
		for _, terms := range [][]string{{term}, {"中文"}, {term, "中文"}} {
			ids, err := f.SearchDocumentIDs(ctx, workspace, terms, all, 1)
			if err != nil || !slices.Equal(ids, []string{"d4-live"}) {
				t.Errorf("document limit, all=%v terms=%d count=%d err=%v", all, len(terms), len(ids), err)
			}
		}
	}
}
