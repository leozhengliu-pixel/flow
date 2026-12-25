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

// Only a read that exceeded its own limit is retryable. The end of the request
// is not, and neither is another failure.
func TestBeforeCommitReadError(t *testing.T) {
	ended, end := context.WithCancel(t.Context())
	end()
	expired, stop := context.WithDeadline(t.Context(), time.Now())
	defer stop()
	for name, test := range map[string]struct {
		ctx       context.Context
		err       error
		retryable bool
	}{
		"own limit":       {t.Context(), context.DeadlineExceeded, true},
		"client left":     {ended, context.DeadlineExceeded, false},
		"request expired": {expired, context.DeadlineExceeded, false},
		"canceled":        {ended, context.Canceled, false},
		"access changed":  {t.Context(), ErrResourceAccessChanged, false},
	} {
		if err := beforeCommitReadError(test.ctx, test.err); !errors.Is(err, test.err) || errors.Is(err, ErrDatabaseUnavailable) != test.retryable {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := beforeCommitReadError(t.Context(), nil); err != nil {
		t.Error(err)
	}
}
