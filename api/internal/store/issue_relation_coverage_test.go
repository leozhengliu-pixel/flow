package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Exercise historical coverage in an isolated workspace. The migration
// checkpoint belongs to the real startup code, so serialize only with other
// startup jobs. Normal writers do not acquire that lock.
func TestIssueRelationCoverage(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	legacy := &SQLiteStore{db: f.db, dialect: f.dialect, maxStateBytes: f.maxStateBytes, workspaces: map[string]domain.Bootstrap{ws: {Workspace: f.data.Workspace}}}
	now := time.Now().UTC()
	source := domain.Issue{ID: "edge-01", Number: 1, Identifier: "COVER-1", Title: "Archived source", Team: f.data.Teams[0], Creator: f.data.Viewer, CreatedAt: now, UpdatedAt: now, ArchivedAt: &now}
	source.Relations = []domain.IssueRelation{{ID: "r1", IssueID: source.ID, Type: "", RelatedIssueID: "before"}, {ID: "r2", IssueID: source.ID, Type: strings.Repeat("界", 256), RelatedIssueID: "before"}}
	after := source
	after.ID, after.Number, after.Identifier = "edge-02", 2, "COVER-2"
	after.Relations = []domain.IssueRelation{{ID: "r3", IssueID: after.ID, Type: "unknown", RelatedIssueID: "after"}}
	ctx := t.Context()
	if err := f.ImportIssues(ctx, ws, []domain.Issue{source, after}); err != nil {
		t.Fatal(err)
	}
	before := attributeMigrationSourceHash(t, f)
	// A version-seven writer knows only the original type fields. Reproduce
	// the exact set difference, including deletion of unknown target fields.
	oldDiff := func(tx *sqlTx) error {
		var rows [][]string
		for _, rel := range source.Relations {
			rows = append(rows, []string{source.ID, indexKey("relation:" + rel.Type), "true"})
		}
		return syncIssueIndexRows(ctx, tx, ws, "issue_attribute_records", []string{"issue_id", "field", "value"}, 2, []string{source.ID}, rows)
	}
	check := func(t *testing.T, first, second bool) {
		t.Helper()
		state := attributeMigrationOutcomeFor(t, f)
		if !state.Checkpoint || state.Complete != issueAttributeVersion {
			t.Fatalf("checkpoint=%t version=%d", state.Checkpoint, state.Complete)
		}
		var types int
		for _, row := range state.Rows {
			if row[0] == source.ID && strings.HasPrefix(row[1], "relation:") && row[2] == "true" {
				types++
			}
		}
		if types != 2 {
			t.Fatalf("counted %d type rows, want both empty and long type", types)
		}
		tx, err := f.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		for id, want := range map[string]bool{"before": first, "after": second} {
			got, err := hasIndexedIssueRelationTarget(ctx, tx, ws, id)
			if err != nil || got != want {
				t.Fatalf("target %q found=%t want=%t err=%v", id, got, want, err)
			}
		}
	}
	err := f.WithStartupLock(ctx, "relation coverage test", func(ctx context.Context) error {
		for _, s := range []*SQLiteStore{legacy, attributeMigrationProbe(f, legacy)} {
			// Model an interrupted upgrade: the prefix was written by an older
			// binary. Resuming from the old last_id cannot certify the new field.
			tx, err := f.db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if err := oldDiff(tx); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM issue_attribute_records WHERE workspace_key=? AND issue_id=?`, ws, after.ID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM issue_attribute_migrations WHERE workspace_key=?`, ws); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO issue_attribute_migrations(workspace_key,last_id,complete) VALUES(?,?,0)`, ws, source.ID); err != nil {
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
			if err := s.migrateIssueAttributes(ctx); err != nil {
				return err
			}
			check(t, false, true)

			// Interrupt an attempted repair before commit. Neither the row nor
			// the checkpoint may escape that transaction.
			tx, err = f.db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if err := writeIssueAttributes(ctx, tx, ws, []domain.Issue{source}); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE issue_attribute_migrations SET complete=0,last_id='' WHERE workspace_key=?`, ws); err != nil {
				return err
			}
			if err := tx.Rollback(); err != nil {
				return err
			}
			check(t, false, true)
			// An offline scan from the beginning is the oracle. A subsequent old
			// writer can silently invalidate it without changing the checkpoint.
			if _, err := f.db.ExecContext(ctx, `UPDATE issue_attribute_migrations SET complete=0,last_id='' WHERE workspace_key=?`, ws); err != nil {
				return err
			}
			if err := s.migrateIssueAttributes(ctx); err != nil {
				return err
			}
			check(t, true, true)
			tx, err = f.db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if err := oldDiff(tx); err != nil {
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
			check(t, false, true)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if before != attributeMigrationSourceHash(t, f) {
		t.Fatal("index replay changed authoritative issue data")
	}
}

// A READ COMMITTED migration can read an old source and then a new set
// of attributes. Replay the historical v7 ordering without relying on
// connection defaults, process timing or a second database container.
func TestIssueRelationCoveragePeer(t *testing.T) {
	f := journalScaleDatabase(t)
	if f.dialect == "sqlite" {
		t.Skip("requires independent writer connections")
	}
	ws := f.data.Workspace.URLKey
	now := time.Now().UTC()
	issue := domain.Issue{ID: "legacy-source", Number: 1, Identifier: "COVER-1", Title: "Source", Team: f.data.Teams[0], Creator: f.data.Viewer, CreatedAt: now, UpdatedAt: now}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := f.ImportIssues(ctx, ws, []domain.Issue{issue}); err != nil {
		t.Fatal(err)
	}
	target := "imported-later"
	field := issueRelationTargetField(target)
	rel := domain.IssueRelation{ID: "rel", IssueID: issue.ID, RelatedIssueID: target, Type: "nonstandard"}
	read := func(tx *sqlTx) (domain.Issue, error) {
		var raw []byte
		var stored domain.Issue
		if err := tx.QueryRowContext(ctx, `SELECT data FROM issue_records WHERE workspace_key=? AND id=?`, ws, issue.ID).Scan(&raw); err != nil {
			return stored, err
		}
		err := json.Unmarshal(raw, &stored)
		return stored, err
	}
	err := f.WithStartupLock(ctx, "relation peer coverage", func(ctx context.Context) error {
		tx, err := f.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		stale, err := read(tx)
		if err != nil {
			return err
		}
		if len(stale.Relations) != 0 {
			t.Fatal("unexpected relation before peer commit")
		}
		issue.Relations = []domain.IssueRelation{rel}
		if err := f.ImportIssues(ctx, ws, []domain.Issue{issue}); err != nil {
			return err
		}
		found, err := hasIndexedIssueRelationTarget(ctx, tx, ws, target)
		if err != nil {
			return err
		}
		if !found {
			t.Fatal("missing committed peer projection")
		}
		// Use the v7 writer's empty desired set for the old source. Its
		// index diff may now remove all evidence of the new relation.
		if err := syncIssueIndexRows(ctx, tx, ws, "issue_attribute_records", []string{"issue_id", "field", "value"}, 2, []string{stale.ID}, nil); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM issue_attribute_migrations WHERE workspace_key=?`, ws); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO issue_attribute_migrations(workspace_key,last_id,complete) VALUES(?,?,7)`, ws, issue.ID); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		outcome := attributeMigrationOutcomeFor(t, f)
		if !outcome.Checkpoint || outcome.Complete != 7 {
			t.Fatal("expected completed historical checkpoint")
		}
		for _, row := range outcome.Rows {
			if row[0] == issue.ID && (strings.HasPrefix(row[1], "relation:") || row[1] == field) {
				t.Fatal("legacy diff did not reproduce the missing index")
			}
		}
		tx, err = f.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		current, err := read(tx)
		if err != nil {
			return err
		}
		if len(current.Relations) != 1 || current.Relations[0] != rel {
			t.Fatal("index lost but authoritative relation also changed")
		}
		if err := writeIssueAttributes(ctx, tx, ws, []domain.Issue{current}); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		if f.dialect != "mysql" {
			return nil
		}

		// A compatibility writer can still see a removed projection after
		// acquiring the source lock. Compare plain and current reads in one tx.
		tx, err = f.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := read(tx); err != nil {
			return err
		}
		issue.Relations = nil
		if err := f.ImportIssues(ctx, ws, []domain.Issue{issue}); err != nil {
			return err
		}
		var id string
		if err := tx.QueryRowContext(ctx, `SELECT id FROM issue_records WHERE workspace_key=? AND id=? FOR UPDATE`, ws, issue.ID).Scan(&id); err != nil {
			return err
		}
		found, err = hasIndexedIssueRelationTarget(ctx, tx, ws, target)
		if err != nil {
			return err
		}
		if !found {
			t.Fatal("expected pre-removal snapshot")
		}
		var value string
		err = tx.QueryRowContext(ctx, `SELECT value FROM issue_attribute_records WHERE workspace_key=? AND issue_id=? AND field=? FOR UPDATE`, ws, id, field).Scan(&value)
		if err != sql.ErrNoRows {
			t.Fatalf("current read should see removal, got %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
