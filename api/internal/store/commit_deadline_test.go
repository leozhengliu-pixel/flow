package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"testing"
	"time"

	"flow/api/internal/idgen"
)

// expiredCommit is a connection whose COMMIT runs out of time.
type expiredCommit struct{}

func (expiredCommit) Connect(context.Context) (driver.Conn, error) { return expiredCommit{}, nil }
func (expiredCommit) Driver() driver.Driver                        { return nil }
func (expiredCommit) Prepare(string) (driver.Stmt, error)          { return nil, driver.ErrSkip }
func (expiredCommit) Close() error                                 { return nil }
func (expiredCommit) Begin() (driver.Tx, error)                    { return expiredCommit{}, nil }
func (expiredCommit) Commit() error                                { return context.DeadlineExceeded }
func (expiredCommit) Rollback() error                              { return nil }

// The outcome of a COMMIT that ran out of time is not known, so it must not be
// marked as retryable like a read before it.
func TestCommitDeadlineStaysAmbiguous(t *testing.T) {
	f := journalScaleDatabase(t)
	expired := sql.OpenDB(expiredCommit{})
	t.Cleanup(func() { _ = expired.Close() })
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := insertDomainEvent(t.Context(), tx, domainEventRow{ID: idgen.New("evt_"), Type: "test.commit_deadline", Payload: []byte(`null`),
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano), WorkspaceID: f.data.Workspace.ID, WorkspaceKey: f.data.Workspace.URLKey}); err != nil {
		t.Fatal(err)
	}
	// The check runs after the journal and before COMMIT.
	err = tx.commitChecked(nil, func() error {
		err := tx.Tx.Rollback()
		if err == nil {
			tx.Tx, err = expired.BeginTx(t.Context(), nil)
		}
		return err
	})
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrDatabaseUnavailable) || !tx.commitStarted || !errors.Is(err, ErrCommitOutcomeUnknown) || errors.Is(PreWriteDatabaseError(err), ErrDatabaseUnavailable) {
		t.Fatalf("started=%t err=%v", tx.commitStarted, err)
	}
}
