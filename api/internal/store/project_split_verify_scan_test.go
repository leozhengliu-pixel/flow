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

func TestProjectSplitVerifyScanPages(t *testing.T) {
	// A full parent page must make a final visit past its last key. The
	// comment count crosses a separate, larger reverse-scan page boundary.
	projects := make([]domain.Project, projectSplitBatchParents)
	for i := range projects {
		projects[i].ID = fmt.Sprintf("p%02d", i)
	}
	for i := range MetadataRecordBatchMaxKeys + 1 {
		projects[0].Comments = append(projects[0].Comments, domain.Comment{ID: fmt.Sprint(i)})
	}
	f := projectBackfillFixture(t, projects...)
	ctx, w := t.Context(), f.data.Workspace
	page, err := f.backfillProjectSplit(ctx, w.URLKey, w.ID, projectSplitBatchParents)
	if err != nil || page.completed != len(projects) {
		t.Fatalf("backfill %+v err=%v", page, err)
	}
	head := scaleHead(t, f)
	var parentPages, reversePages, stamps, verified int
	probe := WithSQLStatementObserver(ctx, func(q string) {
		switch {
		case strings.HasPrefix(q, "SELECT CASE WHEN ") && strings.Contains(q, " THEN record_key ELSE '' END FROM workspace_metadata_records WHERE ") && strings.Contains(q, "field='projects'"):
			parentPages++
		case strings.Contains(q, "SUBSTR(") && strings.Contains(q, ",1,3600) FROM workspace_"):
			reversePages++
		case strings.HasPrefix(q, "SELECT head,pruned FROM workspace_record_journal_heads"):
			stamps++
		case strings.HasPrefix(q, "SELECT workspace_key,field,record_key FROM workspace_metadata_records WHERE"):
			verified++
		}
		if strings.HasPrefix(q, "UPDATE ") || strings.HasPrefix(q, "DELETE ") || strings.HasPrefix(q, "INSERT ") || strings.Contains(q, "FOR SHARE") || strings.Contains(q, "FOR UPDATE") {
			t.Fatal("scan wrote or requested a writer fence")
		}
	})
	if err := f.verifyProjectSplitWorkspace(probe, w.URLKey, w.ID); err != nil {
		t.Fatal(err)
	}
	if parentPages != 2 || verified != len(projects) || reversePages != 5 || stamps != parentPages+reversePages+1 || scaleHead(t, f) != head {
		t.Fatalf("parent=%d projects=%d reverse=%d stamps=%d", parentPages, verified, reversePages, stamps)
	}
}

func TestProjectSplitVerifyScanEmptyAndOrphans(t *testing.T) {
	f := projectBackfillFixture(t)
	ctx, w := t.Context(), f.data.Workspace
	if err := f.verifyProjectSplitWorkspace(ctx, w.URLKey, w.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.verifyProjectSplitWorkspace(ctx, w.URLKey, w.ID+"other"); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("wrong identity accepted: %v", err)
	}
	tx := projectSplitTx(t, f)
	if err := f.writeProjectSplitProgress(ctx, tx, w.URLKey, nil, &domain.Project{ID: "gone"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := f.verifyProjectSplitWorkspace(ctx, w.URLKey, w.ID); !errors.Is(err, errProjectSplitMismatch) {
		t.Fatalf("orphan in last source passed: %v", err)
	}
}

func TestProjectSplitVerifyScanIgnoresOldCheckpoint(t *testing.T) {
	p := domain.Project{ID: "before", Comments: []domain.Comment{{ID: "a", Body: "old"}}}
	f := verifiedProjectFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	p.Comments[0].Body = "new"
	tx := projectSplitTx(t, f)
	journalScalePut(t, tx, w.URLKey, "projects", p.ID, p)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := f.verifyProjectSplitWorkspace(ctx, w.URLKey, w.ID); !errors.Is(err, errProjectSplitMismatch) {
		t.Fatalf("trusted stale checkpoint: %v", err)
	}
}

func TestProjectSplitVerifyScanSnapshotChanges(t *testing.T) {
	p := domain.Project{ID: "p"}
	f := verifiedProjectFixture(t, p)
	ctx, w := t.Context(), f.data.Workspace
	scan := projectSplitVerification{cursor: projectOrphanCursor{workspace: w.URLKey, workspaceID: w.ID}}
	if _, err := scan.parentPage(ctx, f.SQLiteStore); err != nil {
		t.Fatal(err)
	}
	bad := scan
	bad.cursor.generation += "-older"
	if err := bad.orphanPage(ctx, f.SQLiteStore); !errors.Is(err, ErrRecordJournalCoverage) {
		t.Fatalf("reused generation: %v", err)
	}
	bad = scan
	bad.cursor.workspaceID += "-different"
	if err := bad.orphanPage(ctx, f.SQLiteStore); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("changed identity: %v", err)
	}
	bad = scan
	bad.cursor.head++
	if err := bad.orphanPage(ctx, f.SQLiteStore); !errors.Is(err, ErrRecordJournalCoverage) {
		t.Fatalf("regressed head: %v", err)
	}
	for scan.cursor.source != projectOrphanEnd {
		if err := scan.orphanPage(ctx, f.SQLiteStore); err != nil {
			t.Fatal(err)
		}
	}
	// The last data page already returned. A parent inserted behind its
	// cursor would be invisible if we reused that page's observation.
	tx := projectSplitTx(t, f)
	journalScalePut(t, tx, w.URLKey, "projects", "a", domain.Project{ID: "a"})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := scan.observe(ctx, f.SQLiteStore, nil); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("tail mutation passed: %v", err)
	}
	if err := f.verifyProjectSplitWorkspace(ctx, w.URLKey, w.ID); !errors.Is(err, errProjectSplitMismatch) {
		t.Fatalf("new scan missed lower key: %v", err)
	}
}

func TestProjectSplitVerifyScanPhaseAndCheckpoint(t *testing.T) {
	f := projectBackfillFixture(t)
	ctx, w := t.Context(), f.data.Workspace
	scan := projectSplitVerification{cursor: projectOrphanCursor{workspace: w.URLKey, workspaceID: w.ID}}
	if _, err := scan.parentPage(ctx, f.SQLiteStore); err != nil {
		t.Fatal(err)
	}
	advance := func(old, next projectSplitState) {
		t.Helper()
		tx := projectSplitTx(t, f)
		if err := tx.advanceProjectSplitState(ctx, w.ID, old, next); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	moved := projectSplitState{projectSplitBackfill, "b"}
	advance(scan.state, moved)
	if err := scan.orphanPage(ctx, f.SQLiteStore); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("ignored checkpoint movement: %v", err)
	}
	scan = projectSplitVerification{cursor: projectOrphanCursor{workspace: w.URLKey, workspaceID: w.ID}}
	if _, err := scan.parentPage(ctx, f.SQLiteStore); err != nil {
		t.Fatal(err)
	}
	advance(moved, projectSplitState{phase: projectSplitReadRows})
	if err := scan.orphanPage(ctx, f.SQLiteStore); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("ignored phase movement: %v", err)
	}
}

func TestProjectSplitVerifyScanCancelAtFinalSnapshot(t *testing.T) {
	f := projectBackfillFixture(t)
	ctx, w := t.Context(), f.data.Workspace
	stopped, cancel := context.WithCancel(ctx)
	defer cancel()
	n := 0
	probe := WithSQLStatementObserver(stopped, func(q string) {
		if strings.HasPrefix(q, "SELECT head,pruned FROM workspace_record_journal_heads") {
			n++
			// One empty parent page, four empty reverse pages, then final.
			if n == 6 {
				cancel()
			}
		}
	})
	if err := f.verifyProjectSplitWorkspace(probe, w.URLKey, w.ID); err == nil || stopped.Err() == nil || n != 6 {
		t.Fatalf("final check missing n=%d err=%v", n, err)
	}
	if err := f.verifyProjectSplitWorkspace(ctx, w.URLKey, w.ID); err != nil {
		t.Fatalf("retry: %v", err)
	}
}

func TestProjectSplitVerifyScanSQLiteBlobParent(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "sqlite" {
		t.Skip("SQLite storage classes")
	}
	f := verifiedProjectFixture(t, domain.Project{ID: "p"})
	ctx, w := t.Context(), f.data.Workspace
	// SQLite's JSON journal trigger rejects BLOB keys before a write can
	// model an older database. Use a connection-local copy of the fixture.
	f.db.SetMaxOpenConns(1)
	if _, err := f.db.ExecContext(ctx, `CREATE TEMP TABLE workspace_metadata_records AS
		SELECT workspace_key,field,CASE WHEN field='projects' THEN CAST(record_key AS BLOB) ELSE record_key END AS record_key,
		       collection_order,data FROM main.workspace_metadata_records`); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := f.db.ExecContext(ctx, "DROP TABLE temp.workspace_metadata_records"); err != nil {
			t.Error(err)
		}
	}()
	var count int
	if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM temp.workspace_metadata_records WHERE workspace_key=? AND field='projects' AND typeof(record_key)='blob'", w.URLKey).Scan(&count); err != nil || count != 1 {
		t.Fatal("expected one BLOB key", count, err)
	}
	if err := f.verifyProjectSplitWorkspace(ctx, w.URLKey, w.ID); !errors.Is(err, errProjectSplitMismatch) {
		t.Fatalf("accepted BLOB parent: %v", err)
	}
}

func TestProjectSplitVerifyScanChildOnlyWrites(t *testing.T) {
	p := domain.Project{ID: "p", Comments: []domain.Comment{{ID: "one"}, {ID: "two"}}, DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "r"}}, Milestones: []domain.ProjectMilestone{{ID: "a"}, {ID: "b"}}}
	for _, kind := range []string{projectCommentKind, projectRevisionKind, projectMilestoneField, projectProgressKind} {
		t.Run(kind, func(t *testing.T) {
			f := verifiedProjectFixture(t, p)
			ctx, w := t.Context(), f.data.Workspace
			scan := projectSplitVerification{cursor: projectOrphanCursor{workspace: w.URLKey, workspaceID: w.ID}}
			if _, err := scan.parentPage(ctx, f.SQLiteStore); err != nil {
				t.Fatal(err)
			}
			if err := f.verifyProjectSplit(ctx, w.URLKey, w.ID, p.ID); err != nil {
				t.Fatal(err)
			}
			// Do not touch the parent. Its own journal entry would mask
			// incomplete capture of a child-only mutation.
			write := func(tx *sqlTx) error {
				next := p
				switch kind {
				case projectCommentKind:
					next.Comments = append([]domain.Comment(nil), p.Comments...)
					next.Comments[1].ParentID = &p.Comments[0].ID
					return f.writeProjectChildRows(ctx, tx, w.URLKey, &p, &next)
				case projectRevisionKind:
					next.DescriptionRevisions = append([]domain.ProjectDescriptionRevision(nil), p.DescriptionRevisions...)
					next.DescriptionRevisions[0].CreatedAt = p.DescriptionRevisions[0].CreatedAt.Add(time.Hour)
					return f.writeProjectChildRows(ctx, tx, w.URLKey, &p, &next)
				case projectMilestoneField:
					next.Milestones = []domain.ProjectMilestone{p.Milestones[1], p.Milestones[0]}
					return f.writeProjectMilestoneRows(ctx, tx, w.URLKey, &p, &next)
				default:
					next.ScopeHistory = []domain.ProjectProgressHistoryPoint{{Value: 3}}
					return f.writeProjectSplitProgress(ctx, tx, w.URLKey, &p, &next)
				}
			}
			tx := projectSplitTx(t, f)
			if err := write(tx); err != nil {
				t.Fatal(err)
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			if err := scan.observe(ctx, f.SQLiteStore, nil); err != nil {
				t.Fatalf("rollback invalidated scan: %v", err)
			}
			tx = projectSplitTx(t, f)
			if err := write(tx); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := scan.orphanPage(ctx, f.SQLiteStore); !errors.Is(err, ErrConcurrentWrite) && !errors.Is(err, ErrRecordJournalCoverage) {
				t.Fatalf("missed committed %s write: %v", kind, err)
			}
			if err := f.verifyProjectSplitWorkspace(ctx, w.URLKey, w.ID); !errors.Is(err, errProjectSplitMismatch) {
				t.Fatalf("fresh check accepted inconsistent %s: %v", kind, err)
			}
		})
	}
}
