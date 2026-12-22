package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"unicode/utf8"
)

const projectSplitSchemaVersion = 57

// Persisted values. Installing the table does not authorize any phase change.
const (
	projectSplitEmbedded  = 0
	projectSplitDualWrite = 1
	projectSplitBackfill  = 2
	projectSplitReadRows  = 3
	projectSplitCompact   = 4
	projectSplitComplete  = 5
)

func (s *SQLiteStore) createProjectSplitSchema(ctx context.Context) error {
	workspace, key := "TEXT", "TEXT"
	size := "typeof(checkpoint)='text' AND length(CAST(checkpoint AS BLOB)) <= 191"
	options := ""
	switch s.dialect {
	case "mysql":
		// workspace_states holds up to 191 characters. Metadata record keys
		// use 191 bytes. Both comparisons must preserve case and trailing bytes.
		workspace, key = "VARBINARY(764)", "VARBINARY(191)"
		size = "OCTET_LENGTH(checkpoint) <= 191"
		options = " ENGINE=InnoDB"
	case "postgres":
		workspace, key = `TEXT COLLATE "C"`, `VARCHAR(191) COLLATE "C"`
		size = "OCTET_LENGTH(checkpoint) <= 191"
	}
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS project_split_state (
        workspace_id `+workspace+` NOT NULL PRIMARY KEY CHECK (workspace_id <> ''),
        phase INTEGER NOT NULL DEFAULT 0 CHECK (phase IN (0,1,2,3,4,5)),
        checkpoint `+key+` NOT NULL DEFAULT '',
        CHECK (phase IN (2,4) OR checkpoint = ''),
        CHECK (`+size+`)
    )`+options); err != nil {
		return err
	}
	// A replay after an interrupted installation must preserve existing cursors.
	_, err := s.db.ExecContext(ctx, `INSERT INTO project_split_state(workspace_id)
        SELECT workspace_id FROM workspace_states WHERE workspace_id <> ''
        ON CONFLICT(workspace_id) DO NOTHING`)
	return err
}

type projectSplitState struct {
	phase      int
	checkpoint string // last committed project record key, in byte order
}

func (s projectSplitState) valid() bool {
	if s.checkpoint == "" {
		return s.phase >= projectSplitEmbedded && s.phase <= projectSplitComplete
	}
	return (s.phase == projectSplitBackfill || s.phase == projectSplitCompact) &&
		len(s.checkpoint) <= 191 && utf8.ValidString(s.checkpoint) && !strings.ContainsRune(s.checkpoint, 0)
}

func validProjectSplitWorkspace(workspaceID string) bool {
	// PostgreSQL text arguments drop NULs. Never alias a different workspace.
	return workspaceID != "" && utf8.ValidString(workspaceID) && !strings.ContainsRune(workspaceID, 0)
}

func readProjectSplitState(ctx context.Context, reader metadataRowReader, workspaceID string) (projectSplitState, error) {
	state, err := queryProjectSplitState(ctx, reader, workspaceID, "")
	if errors.Is(err, sql.ErrNoRows) {
		// Older replicas can create a workspace without a split state.
		return projectSplitState{}, nil
	}
	return state, err
}

func queryProjectSplitState(ctx context.Context, reader metadataRowReader, workspaceID, lock string) (projectSplitState, error) {
	if !validProjectSplitWorkspace(workspaceID) {
		return projectSplitState{}, errors.New("invalid project split workspace")
	}
	var state projectSplitState
	err := reader.QueryRowContext(ctx, `SELECT phase,checkpoint FROM project_split_state WHERE workspace_id=?`+lock, workspaceID).Scan(&state.phase, &state.checkpoint)
	if err != nil {
		return projectSplitState{}, err
	}
	if !state.valid() {
		return projectSplitState{}, errors.New("invalid project split state")
	}
	return state, nil
}

func (tx *sqlTx) ensureProjectSplitState(ctx context.Context, workspaceID string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO project_split_state(workspace_id)
            SELECT workspace_id FROM workspace_states WHERE workspace_id=?
            ON CONFLICT(workspace_id) DO NOTHING`, workspaceID)
	return err
}

// Only a writer with a pinned phase may choose which representation to
// persist. The first writer of an older workspace must pin a real row too.
// Batch workers use advanceProjectSplitState instead of upgrading this lock.
func (tx *sqlTx) lockProjectSplitState(ctx context.Context, workspaceID string) (projectSplitState, error) {
	lock := ""
	if tx.dialect == "mysql" || tx.dialect == "postgres" {
		lock = " FOR SHARE NOWAIT"
	}
	state, err := queryProjectSplitState(ctx, tx, workspaceID, lock)
	if errors.Is(err, sql.ErrNoRows) {
		if err = tx.ensureProjectSplitState(ctx, workspaceID); err == nil {
			state, err = queryProjectSplitState(ctx, tx, workspaceID, lock)
		}
	}
	if errors.Is(err, sql.ErrNoRows) || databaseLockWait(err) || DatabaseErrorCode(err) == "mysql_3572" {
		err = errors.Join(ErrConcurrentWrite, err)
	}
	if err != nil && tx.writeErr == nil {
		tx.writeErr = err
	}
	return state, err
}

// Advance in the same transaction as the batch. Before changing phases the
// caller must verify replica compatibility and completion of any current scan.
// Neither installing the schema nor observing a checkpoint proves readiness.
func (tx *sqlTx) advanceProjectSplitState(ctx context.Context, workspaceID string, old, next projectSplitState) (err error) {
	// A rejected checkpoint must also abort any batch writes already staged.
	defer func() {
		if err != nil && tx.writeErr == nil {
			tx.writeErr = err
		}
	}()
	advance := next.phase == old.phase+1 && next.checkpoint == ""
	resume := next.phase == old.phase && next.checkpoint > old.checkpoint
	if !validProjectSplitWorkspace(workspaceID) || !old.valid() || !next.valid() || (!advance && !resume) {
		return errors.New("invalid project split transition")
	}
	if old.phase == projectSplitEmbedded {
		// Only materialize a missing initial row for an existing workspace.
		if err := tx.ensureProjectSplitState(ctx, workspaceID); err != nil {
			return err
		}
	}
	if next.phase >= projectSplitBackfill {
		// A rollback can only cause an extra check, never authorize a read.
		tx.database.projectSplitReads.Store(true)
	}
	result, err := tx.ExecContext(ctx, `UPDATE project_split_state SET phase=?,checkpoint=?
        WHERE workspace_id=? AND phase=? AND checkpoint=?`, next.phase, next.checkpoint, workspaceID, old.phase, old.checkpoint)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrConcurrentWrite
	}
	return nil
}
