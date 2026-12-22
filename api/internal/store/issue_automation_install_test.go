package store

import (
	"testing"
	"time"

	"flow/api/internal/domain"
)

// This exercises the scheduler's untyped payload and an ordinary edit that
// requires synchronous progress installation for an inline collection.
func TestIssueAutomationNumbering(t *testing.T) {
	for _, deferred := range []bool{true, false} {
		name := "archive"
		if !deferred {
			name = "inline-progress"
		}
		t.Run(name, func(t *testing.T) {
			projects := []domain.Project{{ID: "p21-project", Name: "Selected"}}
			if !deferred {
				projects = append(projects, domain.Project{ID: "p21-project", Name: "Duplicate"})
			}
			f, issue := scaleIssuePersistenceFixture(t, projects, nil)
			s := scaleIssuePersistenceView(t, f, true, false)
			if !s.RecordJournalReady() {
				t.Fatal("journal unavailable")
			}
			unlocked := func() bool {
				if !s.writeMu.TryLock() {
					return false
				}
				s.writeMu.Unlock()
				return true
			}
			var observed *sqlTx
			numberingSQL := 0
			ctx := WithSQLStatementObserver(t.Context(), func(string) {
				if observed != nil {
					numberingSQL++
					if unlocked() != deferred {
						t.Errorf("wrong barrier during numbering SQL, deferred=%t", deferred)
					}
				}
			})
			commits, sequences := 0, 0
			previous := f.db.commitHooks.Load()
			defer f.db.commitHooks.Store(previous)
			f.db.commitHooks.Store(&commitHooks{
				afterCommit: func(tx *sqlTx) {
					if tx.writtenBytes == 0 {
						return
					}
					observed = tx
					commits++
					if unlocked() {
						t.Error("lost barrier at physical commit")
					}
					if deferred == tx.metadataWritten {
						t.Error("unexpected metadata installation path")
					}
				},
				afterSequence: func(tx *sqlTx) {
					if observed != tx {
						return
					}
					observed = nil
					sequences++
					if unlocked() != deferred {
						t.Errorf("wrong barrier during independent numbering, deferred=%t", deferred)
					}
				},
			})
			if !deferred {
				updated := scaleIssuePersistenceUpdate(t, s, f.data.Workspace.URLKey, issue, false, ctx)
				if updated.State.Type != "completed" || commits != 1 || sequences != 1 || !unlocked() {
					t.Fatalf("no synchronous install: commits=%d numbered=%d", commits, sequences)
				}
				return
			}
			scope := IssueMutationScope{Payload: map[string]string{"automation": "archive"}}
			result, err := s.UpdateIssueRecord(ctx, f.data.Workspace.URLKey, issue.ID, &issue.Version, scope, func(_ *domain.Bootstrap, current *domain.Issue) error {
				at := time.Now().UTC()
				current.ArchivedAt = &at
				current.UpdatedAt = at
				return nil
			})
			// SQLite assigns sequences in the original transaction.
			if s.dialect != "sqlite" && numberingSQL == 0 {
				t.Error("no independent numbering query")
			}
			if err != nil || result.Version != issue.Version+1 || result.ArchivedAt == nil || commits != 1 || sequences != 1 || !unlocked() {
				t.Fatalf("err=%v version=%d commits=%d numbered=%d", err, result.Version, commits, sequences)
			}
		})
	}
}
