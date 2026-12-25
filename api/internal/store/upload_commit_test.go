package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestUploadRecordCommit(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, now := t.Context(), time.Now().UTC()
	item, _, err := f.CreatePersonalDataExport(ctx, f.data.Viewer.ID, now, time.Hour, 1)
	if err != nil {
		t.Fatal(err)
	}
	workspace := f.data.Workspace.URLKey
	artifact := domain.CodingArtifact{ID: idgen.New("artifact_"), SessionID: idgen.New("session_")}
	f.SetWriteCommitForTesting(t, false, nil, func(tx *sql.Tx) error {
		if err := tx.Commit(); err != nil {
			return err
		}
		return driver.ErrBadConn
	}, false)
	if err := f.AddCodingArtifact(ctx, workspace, artifact, artifact.ID); err != nil {
		t.Errorf("artifact: %v", err)
	}
	if _, key, err := f.CodingArtifact(ctx, workspace, artifact.SessionID, artifact.ID); err != nil || key != artifact.ID {
		t.Errorf("stored artifact: %v", err)
	}
	t.Run("missing", func(t *testing.T) {
		f.SetWriteCommitForTesting(t, false, nil, func(tx *sql.Tx) error {
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			return driver.ErrBadConn
		}, false)
		missing := artifact
		missing.ID = idgen.New("artifact_")
		if err := f.AddCodingArtifact(ctx, workspace, missing, missing.ID); !errors.Is(err, driver.ErrBadConn) || !errors.Is(err, ErrCommitOutcomeUnknown) {
			t.Fatalf("missing artifact: %v", err)
		}
	})
	if err := f.FinishPersonalDataExport(ctx, item.ID, item.ID, 4, "", now, now.Add(time.Hour)); !errors.Is(err, driver.ErrBadConn) || !errors.Is(err, ErrCommitOutcomeUnknown) {
		t.Errorf("export: %v", err)
	}
	if saved, err := f.PersonalDataExport(ctx, f.data.Viewer.ID, item.ID); err != nil || saved.ObjectKey != item.ID {
		t.Errorf("stored export: %v", err)
	}
}

func TestUploadUnmatchedTransitionsRollBack(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, now := t.Context(), time.Now().UTC()
	missing := idgen.New("missing_")
	prior := f.db.commitHooks.Swap(&commitHooks{commitAnswer: func(*sqlTx) error {
		t.Error("unmatched transition reached commit")
		return driver.ErrBadConn
	}})
	defer f.db.commitHooks.Store(prior)

	if err := f.FinishFileUpload(ctx, missing, true, 4, now); !errors.Is(err, ErrFileUploadBusy) || MayHaveCommitted(err) {
		t.Errorf("missing upload: %v", err)
	}
	if err := f.FinishPersonalDataExport(ctx, missing, missing, 4, "", now, now.Add(time.Hour)); !errors.Is(err, ErrPersonalDataExportGone) || MayHaveCommitted(err) {
		t.Errorf("missing export: %v", err)
	}
}

func TestUploadCommitAttempts(t *testing.T) {
	failure := &pgconn.PgError{SeverityUnlocalized: "FATAL", Code: "40001"}
	db := sql.OpenDB(commitErrorConnector{failure: failure})
	defer db.Close()
	calls := 0
	err := mutationAttempts(t.Context(), 2, func(ctx context.Context) error {
		calls++
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		return (&sqlTx{Tx: tx, ctx: ctx}).Commit()
	}, nil)
	if calls != 1 || !DatabaseWriteContended(err) || errors.Is(err, ErrDatabaseWriteBusy) || !errors.Is(err, failure) || !errors.Is(err, ErrCommitOutcomeUnknown) {
		t.Fatalf("attempts=%d err=%v", calls, err)
	}
}

func TestCommittedInstallFailureKeepsOutcome(t *testing.T) {
	cause := errors.Join(ErrConcurrentWrite, context.DeadlineExceeded)
	failure := afterCommitError(cause)
	calls := 0
	err := mutationAttempts(t.Context(), 2, func(context.Context) error {
		calls++
		return failure
	}, nil)
	if calls != 1 || !MayHaveCommitted(err) || errors.Is(err, ErrCommitOutcomeUnknown) || !errors.Is(err, cause) || PreWriteDatabaseError(err) != failure {
		t.Fatalf("install failure: attempts=%d err=%v", calls, err)
	}
}
