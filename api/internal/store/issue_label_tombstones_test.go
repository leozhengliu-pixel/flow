package store

import (
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestIssueLabelTombstoneMigrationUpgradeFrom50(t *testing.T) {
	ctx := t.Context()
	config := preparationDatabase(t)
	config.FixtureProfile = "test"
	config.FixturePassword = "test-password"
	old := openPreparationDatabase(t, config)
	defer old.Close()

	data := old.Bootstrap()
	workspace := data.Workspace.URLKey
	issue := data.Issues[0]
	const first, second = "upgrade-first-label", "upgrade-second-label"
	issue.Labels = []domain.IssueLabel{{ID: first}, {ID: second}}
	issue.Version++
	if err := old.ImportIssues(ctx, workspace, []domain.Issue{issue}); err != nil {
		t.Fatal(err)
	}
	// Remove only migration 51. MySQL keeps its real version 50 index and
	// marker. The other dialects model the same occupied migration number.
	for _, statement := range []string{
		"DROP TABLE issue_label_tombstones",
		"DELETE FROM schema_migrations WHERE version=51",
	} {
		if _, err := old.db.ExecContext(ctx, statement); err != nil {
			t.Fatalf("prepare version 50 with %s: %v", statement, err)
		}
	}
	const oauthMigrationName = "live OAuth client lookup index"
	if config.Driver != "mysql" {
		if _, err := old.db.ExecContext(ctx, `INSERT INTO schema_migrations(version,name,applied_at) VALUES(50,?,?)`, oauthMigrationName, formatStoredTime(time.Now())); err != nil {
			t.Fatal(err)
		}
	}
	type migration struct{ name, appliedAt string }
	readMigration := func(t *testing.T, repo *SQLiteStore, version int) migration {
		t.Helper()
		var row migration
		if err := repo.db.QueryRowContext(ctx, `SELECT name,applied_at FROM schema_migrations WHERE version=?`, version).Scan(&row.name, &row.appliedAt); err != nil {
			t.Fatalf("read migration %d: %v", version, err)
		}
		return row
	}
	prior := readMigration(t, old, 50)
	if prior.name != oauthMigrationName {
		t.Fatalf("migration 50 = %q, want %q", prior.name, oauthMigrationName)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	var installed migration
	for _, phase := range []string{"upgrade", "reopen"} {
		t.Run(phase, func(t *testing.T) {
			repo := openPreparationDatabase(t, config)
			defer repo.Close()
			if got := readMigration(t, repo, 50); got != prior {
				t.Fatalf("migration 50 changed from %+v to %+v", prior, got)
			}
			if config.Driver == "mysql" {
				var count int
				if err := repo.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.STATISTICS
					WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='workspace_metadata_records' AND INDEX_NAME=? AND SEQ_IN_INDEX=1`, mysqlOAuthClientIndexName).Scan(&count); err != nil || count != 1 {
					t.Fatalf("migration 50 OAuth index count = %d, want 1: %v", count, err)
				}
			}
			got := readMigration(t, repo, 51)
			viewLookup := `SELECT COUNT(*) FROM main.sqlite_schema WHERE type='view' AND name='issue_first_live_label'`
			switch repo.dialect {
			case "mysql":
				viewLookup = `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name='issue_first_live_label' AND table_type='VIEW'`
			case "postgres":
				viewLookup = `SELECT COUNT(*) FROM pg_catalog.pg_views WHERE schemaname=current_schema() AND viewname='issue_first_live_label'`
			}
			var views int
			if err := repo.db.QueryRowContext(ctx, viewLookup).Scan(&views); err != nil || views != 0 {
				t.Fatalf("legacy views after %s = %d, want 0: %v", phase, views, err)
			}
			assertFirstLabel := func(want string) {
				t.Helper()
				var value string
				statement := `SELECT g.value FROM ` + issueAttributeTable(repo.dialect, "firstLabel") + ` g WHERE g.workspace_key=? AND g.issue_id=?`
				if err := repo.db.QueryRowContext(ctx, statement, workspace, issue.ID).Scan(&value); err != nil || value != want {
					t.Fatalf("first live label = %q, want %q: %v", value, want, err)
				}
			}
			if phase == "upgrade" {
				if got.name != "issue label tombstones" {
					t.Fatalf("migration 51 = %q, want issue label tombstones", got.name)
				}
				installed = got
				assertFirstLabel(first)
				if _, err := repo.db.ExecContext(ctx, `INSERT INTO issue_label_tombstones(workspace_key,label_id,first_label_value,suggested_field) VALUES(?,?,?,?)`,
					workspace, first, indexKey(first), indexKey("suggestedLabel:"+first)); err != nil {
					t.Fatal(err)
				}
			} else if got != installed {
				t.Fatalf("migration 51 changed from %+v to %+v on reopen", installed, got)
			}
			assertFirstLabel(second)
			var refs int
			if err := repo.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM issue_label_records WHERE workspace_key=? AND issue_id=? AND label_id IN (?,?)`, workspace, issue.ID, first, second).Scan(&refs); err != nil || refs != 2 {
				t.Fatalf("preexisting issue label references = %d, want 2: %v", refs, err)
			}
			if phase == "upgrade" {
				// An unreleased build may already have recorded migration 51.
				if _, err := repo.db.ExecContext(ctx, `CREATE VIEW issue_first_live_label AS SELECT 'legacy' AS value`); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestIssueLabelTombstoneLegacyViewDropDeniedMySQL(t *testing.T) {
	ctx := t.Context()
	schema := newCaptureSchema(t, false)
	repo := openCaptureStore(t, schema.restricted, RecordJournalCaptureApplication)
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		"CREATE VIEW " + schema.name + ".issue_first_live_label AS SELECT 'legacy' AS value",
		"REVOKE DROP ON " + schema.name + ".* FROM '" + schema.user + "'@'%'",
	} {
		if _, err := schema.admin.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	repo = openCaptureStore(t, schema.restricted, RecordJournalCaptureApplication)
	defer repo.Close()
	var legacy string
	if err := repo.db.QueryRowContext(ctx, `SELECT value FROM issue_first_live_label`).Scan(&legacy); err != nil || legacy != "legacy" {
		t.Fatalf("view without DROP authority = %q: %v", legacy, err)
	}
	groups, err := repo.QueryIssueGroups(ctx, IssueRecordQuery{Workspace: "absent", GroupBy: "label"})
	if err != nil || len(groups) != 0 {
		t.Fatalf("first-label groups with legacy view still present: %v (%v)", groups, err)
	}
}

func TestIssueFirstLiveLabelGrouping(t *testing.T) {
	f, labels := labelBurstFixture(t, 3)
	ctx, workspace := t.Context(), f.data.Workspace.URLKey
	deleted, low, high := labels[0], labels[1], labels[2]
	issues := make([]domain.Issue, 4)
	for i := range issues {
		issues[i] = labelBurstIssue(f, i)
	}
	issues[0].Labels = []domain.IssueLabel{deleted, high, low}
	issues[1].Labels = []domain.IssueLabel{deleted}
	issues[2].Labels = []domain.IssueLabel{low}
	issues[3].ParentID = &issues[0].ID
	if err := f.ImportIssues(ctx, workspace, issues); err != nil {
		t.Fatal(err)
	}
	if err := f.MutateLabelDeletion(ctx, workspace, "label.deleted", deleted.ID, false, removeTestLabel(deleted.ID)); err != nil {
		t.Fatal(err)
	}

	q := IssueRecordQuery{Workspace: workspace, GroupBy: "label"}
	flat := []IssueRecordGroup{{Value: "", Count: 2}, {Value: low.ID, Count: 1}, {Value: high.ID, Count: 1}}
	assertGroups := func(name string, got, want []IssueRecordGroup, err error) {
		t.Helper()
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("%s groups (%s) = %v, want %v: %v", name, f.dialect, got, want, err)
		}
	}
	groups, err := f.QueryIssueGroups(ctx, q)
	assertGroups("SQL", groups, flat, err)
	q.TeamIDs = []string{f.data.Teams[0].ID}
	groups, handled, err := f.issueForestGroups(ctx, q, false)
	if !handled {
		t.Fatal("first-label grouping did not use the forest plan")
	}
	assertGroups("forest", groups, flat, err)
	filter := q
	filter.Filter = IssueFilter{Field: "firstLabel", Values: []string{high.ID}}
	groups, handled, err = f.issueForestGroups(ctx, filter, false)
	if !handled {
		t.Fatal("first-label filter did not use the forest plan")
	}
	assertGroups("filtered forest", groups, flat[2:], err)
	q.GroupValue = &high.ID
	page, err := f.QueryIssueRecords(ctx, q)
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != issues[0].ID {
		t.Fatalf("first surviving label group = %v: %v", page.Items, err)
	}
	q.GroupValue, q.Nested = nil, true
	nested := []IssueRecordGroup{{Value: "", Count: 1}, {Value: low.ID, Count: 1}, {Value: high.ID, Count: 2}}
	groups, err = f.nestedIssueGroupsByWalk(ctx, q)
	assertGroups("nested walk", groups, nested, err)
	groups, err = f.nestedIssueGroupsByMoves(ctx, q)
	assertGroups("nested moves", groups, nested, err)
	t.Logf("first-label grouping verified on %s", f.dialect)
}
