package store

import (
	"context"
	"errors"
	"slices"
)

// Check the serving projections in the verifier's existing snapshot. The
// caller separately validates the original bytes and the four mirrors.
// Binding the snapshot here grants no authority to serve project data.
func (s *SQLiteStore) verifyProjectSplitReadable(ctx context.Context, tx *sqlTx, workspace, project string) error {
	return s.projectSplitReadableShape(ctx, tx, workspace, project, nil)
}

func (s *SQLiteStore) projectSplitReadableShape(ctx context.Context, tx *sqlTx, workspace, project string, shape *projectSplitParentShape) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if tx == nil || tx.Tx == nil || tx.database != s.db || !validProjectChildID(workspace) || !validProjectChildID(project) {
		return ErrMetadataRecordQuery
	}
	if _, bound := ctx.Value(workspaceReadKey{}).(workspaceRead); !bound {
		ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: s.db, workspace: workspace, reader: tx})
	}
	read := &ResourceRead{store: s}
	defer read.Close()
	header, err := read.readProjectSplitAuthority(ctx, tx, workspace, project)
	if err != nil {
		return errors.Join(errProjectSplitMismatch, err)
	}
	parent, got, err := read.readProjectSplitParent(ctx, tx, workspace, project)
	if err != nil {
		return errors.Join(errProjectSplitMismatch, err)
	}
	if header.ID != project || parent.ID != project || (header.TeamIDs == nil) != (parent.TeamIDs == nil) || !slices.Equal(header.TeamIDs, parent.TeamIDs) {
		return errProjectSplitMismatch
	}
	if shape != nil {
		*shape = got
	}
	return ctx.Err()
}
