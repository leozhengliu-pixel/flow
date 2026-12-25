package store

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// The callback is a deterministic barrier between the completed issue image
// and the legacy writer transaction. Peer commits use a separate transaction.
func TestLegacyDiscussionTarget(t *testing.T) {
	for _, mode := range []string{"delete", "recreate", "retry-recreate", "late-create", "no-op", "callback-error", "unrelated-orphan"} {
		t.Run(mode, func(t *testing.T) {
			f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected project"}}, nil)
			ws := f.data.Workspace.URLKey
			id := issue.ID
			var original []byte
			if err := f.db.QueryRowContext(t.Context(), "SELECT data FROM issue_records WHERE workspace_key=? AND id=?", ws, id).Scan(&original); err != nil {
				t.Fatal(err)
			}
			remove := func() {
				t.Helper()
				tx := beginFenceTx(t, f.SQLiteStore)
				if _, err := tx.ExecContext(t.Context(), "DELETE FROM issue_records WHERE workspace_key=? AND id=?", ws, id); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			restore := func() {
				t.Helper()
				values, err := f.issueRecordColumns(ws, issue)
				if err != nil {
					t.Fatal(err)
				}
				values[len(values)-1] = original
				tx := beginFenceTx(t, f.SQLiteStore)
				if _, err := tx.ExecContext(t.Context(), issueRecordInsert+issueRecordValuesSQL, values...); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			switch mode {
			case "late-create", "no-op", "callback-error":
				remove()
			case "unrelated-orphan":
				tx := beginFenceTx(t, f.SQLiteStore)
				if err := writeContentRecord(t.Context(), tx, ws, "comment", "old-orphan", domain.Comment{ID: "old-comment", Body: "unchanged", User: f.data.Viewer, CreatedAt: issue.CreatedAt}); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			view := scaleIssuePersistenceView(t, f, true, false)
			prior := eventIDs(t, view, ws)
			ctx := ContextWithActor(withMutationAggregateID(scaleResourceOutputContext(t), id), f.data.Viewer)
			calls := 0
			modeHeld, issueHeld, versionHeld := false, false, false
			if mode == "unrelated-orphan" && f.dialect != "sqlite" {
				ctx = WithSQLStatementObserver(ctx, func(q string) {
					if calls == 0 || !strings.Contains(q, " FOR ") {
						return
					}
					switch {
					case strings.Contains(q, "FROM record_versions"):
						if !issueHeld || !strings.Contains(q, " FOR UPDATE") || strings.Contains(q, "record_journal_mode") {
							t.Error("expected an exclusive target version lock after the issue")
						}
						versionHeld = true
					case strings.Contains(q, "FROM record_journal_mode"):
						modeHeld = true
					case strings.Contains(q, "FROM issue_records"):
						if !modeHeld {
							t.Error("expected journal mode before issue")
						}
						issueHeld = true
					case strings.Contains(q, "FROM workspace_content_records"):
						if !issueHeld {
							t.Error("expected issue before content")
						}
					}
				})
			}
			err := view.mutateBoundedLegacyDiscussion(ctx, ws, "comment.created", nil, func(data *domain.Bootstrap) (string, error) {
				calls++
				if calls > 1 {
					t.Fatal("callback replayed on a different target")
				}
				switch mode {
				case "delete":
					remove()
				case "recreate", "retry-recreate":
					remove()
					restore()
					if mode == "retry-recreate" {
						return id, ErrConcurrentWrite
					}
				case "late-create":
					restore()
				case "no-op":
					return id, ErrNoMutation
				case "callback-error":
					return id, ErrIssueQuery
				}
				if data.Comments == nil {
					data.Comments = map[string][]domain.Comment{}
				}
				if data.Activities == nil {
					data.Activities = map[string][]domain.ActivityEvent{}
				}
				data.Comments[id] = append(data.Comments[id], domain.Comment{ID: "new-comment", Version: 1, Body: "new", User: data.Viewer, CreatedAt: issue.CreatedAt})
				data.Activities[id] = append(data.Activities[id], domain.ActivityEvent{ID: "new-activity", Type: "comment.created", Actor: data.Viewer, CreatedAt: issue.CreatedAt})
				return id, nil
			})
			wantErr, events, content := ErrConcurrentWrite, 0, 0
			switch mode {
			case "no-op":
				wantErr = nil
			case "callback-error":
				wantErr = ErrIssueQuery
			case "unrelated-orphan":
				wantErr, events, content = nil, 1, 2
				if f.dialect != "sqlite" && !versionHeld {
					t.Error("missing target version lock")
				}
				var count int
				if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND resource_id='old-orphan' AND id='old-comment'", ws).Scan(&count); err != nil || count != 1 {
					t.Fatalf("old record count %d: %v", count, err)
				}
			}
			if !errors.Is(err, wantErr) || calls != 1 {
				t.Fatalf("err=%v calls=%d, want %v and one call", err, calls, wantErr)
			}
			if got := newEvents(t, view, ws, prior); len(got) != events {
				t.Fatalf("got %d events, want %d", len(got), events)
			}
			var rows int
			if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND resource_id=? AND kind IN ('comment','activity')", ws, id).Scan(&rows); err != nil || rows != content {
				t.Fatalf("content=%d want=%d err=%v", rows, content, err)
			}
			switch mode {
			case "delete", "no-op", "callback-error":
				if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM issue_records WHERE workspace_key=? AND id=?", ws, id).Scan(&rows); err != nil || rows != 0 {
					t.Fatalf("deleted issue count=%d err=%v", rows, err)
				}
			case "recreate", "retry-recreate", "late-create":
				var current []byte
				if err := f.db.QueryRowContext(t.Context(), "SELECT data FROM issue_records WHERE workspace_key=? AND id=?", ws, id).Scan(&current); err != nil || !bytes.Equal(current, original) {
					t.Fatalf("recreated issue changed: %v", err)
				}
			}
		})
	}
}
