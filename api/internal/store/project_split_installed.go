package store

import (
	"context"
	"reflect"
	"slices"

	"flow/api/internal/domain"
)

// New pools must also check the phase of reads served from resident data.
// Existing pools must be armed by the deployment before the switch. This
// monotone hint enables checks only. It never authorizes use of child rows.
func (s *SQLiteStore) detectProjectSplitReads(ctx context.Context) error {
	var check int
	if err := s.db.QueryRowContext(ctx, "SELECT CASE WHEN EXISTS(SELECT 1 FROM project_split_state WHERE phase>=?) THEN 1 ELSE 0 END", projectSplitBackfill).Scan(&check); err != nil {
		return err
	}
	if check != 0 {
		s.db.projectSplitReads.Store(true)
	}
	return nil
}

// Only reached for the selected, authorized node, or an explicitly trusted
// point read. Do not replace a pinned generation with a different SQL one.
func (r *ResourceRead) installedProjectDetail(ctx context.Context, workspace string, node metadataLogicalNode) (reflect.Value, error) {
	s := r.store
	if s.db == nil || !s.db.projectSplitReads.Load() {
		return r.projectDetailNode(ctx, node)
	}
	var empty reflect.Value
	var tx *sqlTx
	var err error
	snap, ok := ctx.Value(workspaceReadKey{}).(workspaceRead)
	if ok && snap.database != nil {
		if snap.database != s.db || snap.workspace != workspace || snap.reader == nil {
			return empty, ErrResourceAccessChanged
		}
		tx = snap.reader
	} else {
		tx, err = s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
		if err != nil {
			return empty, err
		}
		defer tx.Rollback()
	}
	var phase int
	var key string
	var stamp copyStamp
	if err := tx.QueryRowContext(ctx, "SELECT workspace_key,"+metadataStampColumns+`,COALESCE((SELECT phase FROM project_split_state WHERE workspace_id=workspace_states.workspace_id),0) FROM workspace_states WHERE workspace_key=?`, workspace, cacheKindMetadata, workspace).Scan(&key, &stamp.workspaceID, &stamp.revision, &phase); err != nil {
		return empty, err
	}
	if phase >= projectSplitEmbedded && phase < projectSplitReadRows {
		return r.projectDetailNode(ctx, node)
	}
	if phase < projectSplitReadRows || phase > projectSplitComplete {
		return empty, ErrBoundedMetadataCoverage
	}
	if key != workspace || r.source == nil || r.source.Stamp().workspaceID != stamp.workspaceID {
		return empty, ErrResourceAccessChanged
	}
	if inline, err := metadataFieldStoredInline(ctx, tx, tx.dialect, workspace, "projects"); err != nil {
		return empty, err
	} else if inline {
		return empty, ErrBoundedMetadataCoverage
	}
	if r.source.Stamp() != stamp && !(snap.reader == tx && snap.metadata.Workspace.ID == stamp.workspaceID && r.source.Stamp().revision < 0) {
		return empty, ErrResourceAccessChanged
	}

	// Use the installed header for selection and reference projection, then
	// recheck its identity and teams before touching independent child rows.
	fields := directoryOutputFields(reflect.TypeFor[domain.Project](), append(slices.Clone(legacyProgressHistoryFields), "Comments", "DescriptionRevisions", "Milestones")...)
	value, err := r.projectNodeMode(ctx, node, true, fields...)
	if err != nil {
		return empty, err
	}
	project := value.Interface().(domain.Project)
	scratch := &ResourceRead{store: s, allowance: r.allowance}
	defer scratch.Close()
	if phase >= projectSplitCompact && snap.reader != tx {
		ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: s.db, workspace: workspace, reader: tx})
	}
	parent, shape, err := scratch.projectDetailParent(ctx, tx, workspace, project.ID, project, phase)
	if err != nil {
		return empty, err
	}
	if parent.ID != project.ID || !slices.Equal(parent.TeamIDs, project.TeamIDs) {
		return empty, ErrResourceAccessChanged
	}
	project.Comments, project.DescriptionRevisions, err = r.readProjectSplitContent(ctx, tx, workspace, project.ID, shape.projectSplitContentShape)
	if err != nil {
		return empty, err
	}
	project.Milestones, err = r.readProjectSplitMilestones(ctx, tx, workspace, project.ID, shape.milestones, shape.milestonesNil)
	if err != nil {
		return empty, err
	}
	return reflect.ValueOf(project), ctx.Err()
}
