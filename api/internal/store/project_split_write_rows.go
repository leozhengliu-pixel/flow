package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"flow/api/internal/domain"
)

// The stable ID is already known to a full writer, including between the
// DELETE and INSERT of the workspace root during a rename.
type projectSplitRoot struct{ key, id string }
type projectSplitRootKey struct{}

type projectSplitPin struct {
	checkpoint string
	projectSplitRoot
	dual  bool
	phase int
}

func (tx *sqlTx) failProjectSplit(err error) error {
	if tx.writeErr == nil {
		tx.writeErr = err
	}
	return err
}

// Cache only inside this transaction. A shared phase lock lives until commit.
// The caller owns the workspace identity and parent project fences.
func (tx *sqlTx) projectSplitDualWrite(ctx context.Context, workspace string) (bool, error) {
	active, err := tx.pinProjectWriter(ctx, workspace)
	if err == nil && active && tx.projectSplit.phase >= projectSplitCompact {
		return false, tx.failProjectSplit(errProjectChildRows)
	}
	return active, err
}

// Only callers that can persist a compact parent may use the extended pin.
// An old writer must still fail even if another call already pinned phase 4.
func (tx *sqlTx) pinProjectWriter(ctx context.Context, workspace string) (bool, error) {
	if tx.writeErr != nil {
		return false, tx.writeErr
	}
	root, named := ctx.Value(projectSplitRootKey{}).(projectSplitRoot)
	named = named && root.key == workspace
	if pin := tx.projectSplit; pin != nil && pin.key == workspace && (!named || pin.id == root.id) {
		return pin.dual, nil
	}
	if !validProjectSplitWorkspace(workspace) {
		return false, tx.failProjectSplit(errProjectChildRows)
	}
	if named {
		if !validProjectSplitWorkspace(root.id) {
			return false, tx.failProjectSplit(errProjectChildRows)
		}
		// A new workspace or a renamed older workspace may have neither
		// row. Only the transaction writing the root can create this way.
		var exists int
		err := tx.QueryRowContext(ctx, "SELECT 1 FROM project_split_state WHERE workspace_id=?", root.id).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			_, err = tx.ExecContext(ctx, "INSERT INTO project_split_state(workspace_id) VALUES(?) ON CONFLICT(workspace_id) DO NOTHING", root.id)
		}
		if err != nil {
			return false, tx.failProjectSplit(err)
		}
	} else {
		if err := tx.QueryRowContext(ctx, "SELECT workspace_key,workspace_id FROM workspace_states WHERE workspace_key=?", workspace).Scan(&root.key, &root.id); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				err = ErrConcurrentWrite
			}
			return false, tx.failProjectSplit(err)
		}
		if root.key != workspace {
			return false, tx.failProjectSplit(ErrConcurrentWrite)
		}
	}
	state, err := tx.lockProjectSplitState(ctx, root.id)
	if err != nil {
		return false, err
	}
	if state.phase >= projectSplitDualWrite && tx.database.store == nil {
		return false, tx.failProjectSplit(errProjectChildRows)
	}
	dual := state.phase >= projectSplitDualWrite
	tx.projectSplit = &projectSplitPin{projectSplitRoot: root, dual: dual, phase: state.phase, checkpoint: state.checkpoint}
	return dual, nil
}

// A caller's previous value can be absent or older than the SQL row. Read
// the actual preimage under a row lock and use a plain INSERT if absent.
// Use a locking read for both statements even on MySQL REPEATABLE READ.
func (tx *sqlTx) prepareProjectSplitRows(ctx context.Context, workspace, projectID string) ([]byte, bool, func(), error) {
	return tx.prepareParentRows(ctx, workspace, projectID, false, nil)
}

func (tx *sqlTx) prepareParentRows(ctx context.Context, workspace, projectID string, canonical bool, serial *uint64) ([]byte, bool, func(), error) {
	noop := func() {}
	pin := tx.projectSplitDualWrite
	if canonical {
		pin = tx.pinProjectWriter
	}
	dual, err := pin(ctx, workspace)
	if err != nil || !dual {
		return nil, false, noop, err
	}
	if !validProjectChildID(projectID) {
		return nil, false, noop, tx.failProjectSplit(errProjectChildRows)
	}
	where := " FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?"
	if tx.dialect != "sqlite" {
		where += " FOR UPDATE"
	}
	var size uint64
	length := metadataByteLength(tx.dialect, "data")
	if tx.dialect == "sqlite" {
		// A legacy BLOB key and a text key can coexist. The text writer
		// cannot safely update either an alias or a BLOB-only parent.
		var binary int
		err = tx.QueryRowContext(ctx, "SELECT COALESCE(MAX("+length+"),0), MAX(typeof(record_key)='blob')"+
			" FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key IN (?,?) HAVING COUNT(*)>0",
			workspace, projectID, []byte(projectID)).Scan(&size, &binary)
		if err == nil && binary != 0 {
			return nil, false, noop, tx.failProjectSplit(errProjectChildRows)
		}
	} else {
		err = tx.QueryRowContext(ctx, "SELECT "+length+where, workspace, projectID).Scan(&size)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, true, noop, nil
	}
	if err != nil {
		return nil, false, noop, tx.failProjectSplit(err)
	}
	owner := &ResourceRead{store: tx.database.store}
	if err := owner.reserve(ctx, 2*size+2048); err != nil {
		return nil, false, noop, tx.failProjectSplit(err)
	}
	var raw []byte
	if err := tx.QueryRowContext(ctx, "SELECT data"+where, workspace, projectID).Scan(&raw); err != nil {
		owner.Close()
		return nil, false, noop, tx.failProjectSplit(err)
	}
	if size == 0 || uint64(len(raw)) != size {
		owner.Close()
		return nil, false, noop, tx.failProjectSplit(errProjectChildRows)
	}
	if tx.projectSplit.phase >= projectSplitCompact {
		expanded, err := tx.compactPreimage(ctx, owner, workspace, projectID, raw, serial)
		if err != nil {
			owner.Close()
			return nil, false, noop, tx.failProjectSplit(err)
		}
		raw = expanded
	}
	return raw, true, owner.Close, nil
}

func (tx *sqlTx) projectSplitInsertError(err error) error {
	switch DatabaseErrorCode(err) {
	case "mysql_1062", "postgres_23505", "sqlite_1555", "sqlite_2067":
		err = errors.Join(ErrConcurrentWrite, err)
	}
	return tx.failProjectSplit(err)
}

// A JSON null is a valid empty collection. An omitted field is not.
type projectSplitItems[T any] struct {
	items   []T
	present bool
}

func (v *projectSplitItems[T]) UnmarshalJSON(raw []byte) error {
	if v.present {
		return errProjectChildRows
	}
	v.present = true
	return json.Unmarshal(raw, &v.items)
}

func decodeProjectSplitRows(ctx context.Context, owner *ResourceRead, id string, raw []byte) (*domain.Project, error) {
	if raw == nil {
		return nil, nil
	}
	cost, err := MetadataJSONDecodeWork(ctx, raw)
	if err != nil {
		return nil, err
	}
	if err := owner.reserve(ctx, uint64(cost)); err != nil {
		return nil, err
	}
	var row struct {
		domain.ProjectProgressHistory
		Compact    bool                                                 `json:"_flowProgressCompact"`
		ID         string                                               `json:"id"`
		Omitted    bool                                                 `json:"descriptionOmitted"`
		Comments   projectSplitItems[domain.Comment]                    `json:"comments"`
		Milestones projectSplitItems[domain.ProjectMilestone]           `json:"milestones"`
		Revisions  projectSplitItems[domain.ProjectDescriptionRevision] `json:"descriptionRevisions"`
	}
	if err := json.Unmarshal(raw, &row); err != nil {
		return nil, err
	}
	if row.ID != id || row.Omitted || !row.Comments.present || !row.Revisions.present || !row.Milestones.present {
		return nil, errProjectChildRows
	}
	return &domain.Project{
		ID:                     id,
		Comments:               row.Comments.items,
		IssueCountHistory:      row.IssueCountHistory,
		ScopeHistory:           row.ScopeHistory,
		InProgressScopeHistory: row.InProgressScopeHistory,
		CompletedScopeHistory:  row.CompletedScopeHistory,
		ProgressHistory:        row.ProgressHistory,
		ProgressHistoryCompact: row.Compact,
		DescriptionRevisions:   row.Revisions.items,
		Milestones:             row.Milestones.items,
	}, nil
}

// Supply the real locked preimage and final embedded postimage. nil means
// verified absence, never an unloaded record or a list projection.
func (tx *sqlTx) syncProjectSplitRows(ctx context.Context, workspace, projectID string, before, after []byte) error {
	if before == nil && after == nil {
		return nil
	}
	dual, err := tx.pinProjectWriter(ctx, workspace)
	if err != nil || !dual {
		return err
	}
	owner := &ResourceRead{store: tx.database.store}
	defer owner.Close()
	old, err := decodeProjectSplitRows(ctx, owner, projectID, before)
	if err != nil {
		return tx.failProjectSplit(err)
	}
	if after == nil {
		if err := owner.store.writeProjectSplitProgress(ctx, tx, workspace, old, nil); err != nil {
			return err
		}
		if err := tx.deleteProjectSplitRows(ctx, workspace, projectID); err != nil {
			return err
		}
		return owner.store.writeProjectMilestoneRows(ctx, tx, workspace, old, nil)
	}
	next, err := decodeProjectSplitRows(ctx, owner, projectID, after)
	if err != nil {
		return tx.failProjectSplit(err)
	}
	// OmitHistory clears these fields to nil. A deliberate last-item
	// deletion preserves a non-nil empty slice.
	if old != nil && (len(old.Comments) > 0 && next.Comments == nil ||
		len(old.DescriptionRevisions) > 0 && next.DescriptionRevisions == nil ||
		len(old.Milestones) > 0 && next.Milestones == nil) {
		return tx.failProjectSplit(errProjectChildRows)
	}
	if err := owner.store.writeProjectSplitProgress(ctx, tx, workspace, old, next); err != nil {
		return err
	}
	if err := owner.store.writeProjectChildRows(ctx, tx, workspace, old, next); err != nil {
		return err
	}
	return owner.store.writeProjectMilestoneRows(ctx, tx, workspace, old, next)
}

// Only after this transaction deleted the parent. Backfill may be partial.
func (tx *sqlTx) deleteProjectSplitRows(ctx context.Context, workspace, projectID string) error {
	dual, err := tx.pinProjectWriter(ctx, workspace)
	if err != nil || !dual {
		return err
	}
	if !validProjectChildID(projectID) {
		return tx.failProjectSplit(errProjectChildRows)
	}
	for _, kind := range []string{projectCommentKind, projectRevisionKind} {
		where, args := projectChildRowFilter(tx.dialect, workspace, kind, projectID, nil)
		if _, err := tx.ExecContext(ctx, "DELETE FROM workspace_content_records WHERE "+where, args...); err != nil {
			return tx.failProjectSplit(err)
		}
	}
	return nil
}
