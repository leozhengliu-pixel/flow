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

func TestIssueRelationWriter(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	now := time.Now().UTC()
	issue := domain.Issue{ID: "edge-source", Identifier: "EDGE-1", Number: 1, Title: "Source", Team: f.data.Teams[0], Creator: f.data.Viewer, CreatedAt: now, UpdatedAt: now}
	if err := f.ImportIssues(t.Context(), ws, []domain.Issue{issue}); err != nil {
		t.Fatal(err)
	}
	issue.Title = "Changed"
	var reads, writes int
	ctx := WithSQLStatementObserver(t.Context(), func(query string) {
		if strings.HasPrefix(query, "INSERT INTO issue_attribute_records") ||
			strings.HasPrefix(query, "DELETE FROM issue_attribute_records") ||
			strings.HasPrefix(query, "UPDATE issue_attribute_records") {
			writes++
		}
		if !strings.HasPrefix(query, "SELECT issue_id,field,value FROM issue_attribute_records ") {
			return
		}
		reads++
		if strings.Contains(query, " FOR UPDATE") != (f.dialect == "mysql") || strings.Contains(query, " FORCE INDEX (PRIMARY)") != (f.dialect == "mysql") {
			t.Errorf("unexpected attribute preimage query: %q", query)
		}
	})
	if err := f.ImportIssues(ctx, ws, []domain.Issue{issue}); err != nil {
		t.Fatal(err)
	}
	if reads != 1 || writes != 0 {
		t.Fatalf("title edit: attribute reads=%d writes=%d", reads, writes)
	}
}

// The second connection commits between the compatibility writer's first
// snapshot and its batch upsert. Its source row lock then protects both
// sides of the attribute diff, even when the final relation set is empty.
func TestIssueRelationWriterPeer(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "mysql" {
		t.Skip("requires MySQL repeatable-read semantics")
	}
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	now := time.Now().UTC()
	const target = "edge-target"
	issue := domain.Issue{ID: "edge-source", Identifier: "EDGE-1", Number: 1, Title: "Source", Team: f.data.Teams[0], Creator: f.data.Viewer, CreatedAt: now, UpdatedAt: now}
	edges := []domain.IssueRelation{{ID: "edge", IssueID: issue.ID, Type: "blocks", RelatedIssueID: target}}
	for _, tc := range []struct {
		name         string
		before, peer []domain.IssueRelation
	}{
		{"restore", edges, nil}, {"remove", nil, edges},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			source := issue
			source.Relations = tc.before
			if err := f.ImportIssues(ctx, ws, []domain.Issue{source}); err != nil {
				t.Fatal(err)
			}
			tx, err := f.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			var raw []byte
			if err := tx.QueryRowContext(ctx, "SELECT data FROM issue_records WHERE workspace_key=? AND id=?", ws, source.ID).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var rewrite domain.Issue
			if err := json.Unmarshal(raw, &rewrite); err != nil {
				t.Fatal(err)
			}
			if len(rewrite.Relations) != len(tc.before) {
				t.Fatal("unexpected source snapshot")
			}
			source.Relations = tc.peer
			if err := f.ImportIssues(ctx, ws, []domain.Issue{source}); err != nil {
				t.Fatal(err)
			}
			check := func(want int) {
				t.Helper()
				for _, field := range []string{issueRelationTargetField(target), "relation:blocks"} {
					var count int
					if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM issue_attribute_records WHERE workspace_key=? AND issue_id=? AND field=? AND value='true'", ws, source.ID, field).Scan(&count); err != nil || count != want {
						t.Fatalf("attribute %s: got %d want %d: %v", field, count, want, err)
					}
				}
			}
			check(len(tc.peer))
			rewrite.Title = "Rewritten " + tc.name
			if err := f.importIssueRecordBatch(ctx, tx, ws, []domain.Issue{rewrite}); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := f.db.QueryRowContext(ctx, "SELECT data FROM issue_records WHERE workspace_key=? AND id=?", ws, source.ID).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var stored domain.Issue
			if err := json.Unmarshal(raw, &stored); err != nil {
				t.Fatal(err)
			}
			if stored.Title != rewrite.Title || len(stored.Relations) != len(tc.before) || len(stored.Relations) > 0 && stored.Relations[0].RelatedIssueID != target {
				t.Fatal("source rewrite missing")
			}
			check(len(tc.before))
		})
	}
}
