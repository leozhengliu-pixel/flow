package store

import (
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
		"DROP VIEW issue_first_live_label",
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
			assertFirstLabel := func(want string) {
				t.Helper()
				var value string
				if err := repo.db.QueryRowContext(ctx, `SELECT value FROM issue_first_live_label WHERE workspace_key=? AND issue_id=?`, workspace, issue.ID).Scan(&value); err != nil || value != want {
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
		})
	}
}
