package store

import (
	"context"
	"strings"

	"flow/api/internal/domain"
)

const maxProjectEventDependencies = 8

// ProjectEventDependency identifies a specific, live version of a directly
// linked project. Team membership is projected per viewer by the caller.
type ProjectEventDependency struct {
	ID      string
	Version int64
}

// ReadLinkedProjectEvent binds the root and reads only its direct references.
// The two reads can straddle another commit. Callers must recheck the
// entire set in one statement immediately before delivery.
func (s *SQLiteStore) ReadLinkedProjectEvent(ctx context.Context, workspace, workspaceID, epoch, id, version string) (domain.Project, []domain.Project, []ProjectEventDependency, bool, error) {
	return s.readLinkedProjectEvent(ctx, workspace, workspaceID, epoch, id, version, nil)
}

// ReadLiveProjectEvent pairs a live proof token with its canonical body. Call
// LinkedProjectEventCurrent with the returned version and refs before sending.
func (s *SQLiteStore) ReadLiveProjectEvent(ctx context.Context, workspace, workspaceID, epoch, id string) (domain.Project, []domain.Project, []ProjectEventDependency, string, error) {
	var version string
	item, deps, refs, ok, err := s.readLinkedProjectEvent(ctx, workspace, workspaceID, epoch, id, "", &version)
	if !ok {
		return domain.Project{}, nil, nil, "", err
	}
	return item, deps, refs, version, nil
}

func (s *SQLiteStore) readLinkedProjectEvent(ctx context.Context, workspace, workspaceID, epoch, id, version string, capture *string) (domain.Project, []domain.Project, []ProjectEventDependency, bool, error) {
	var item domain.Project
	ok, err := s.readProjectEventProof(ctx, workspace, workspaceID, epoch, id, version, nil, &item, nil, capture)
	if !ok {
		return domain.Project{}, nil, nil, false, err
	}
	if len(item.DependencyIDs) == 0 {
		return item, nil, nil, true, nil
	}
	projects, refs, ok, err := s.readProjectEventDependencies(ctx, workspace, id, item.DependencyIDs)
	if !ok {
		return domain.Project{}, nil, nil, false, err
	}
	return item, projects, refs, true, nil
}

func (s *SQLiteStore) readProjectEventDependencies(ctx context.Context, workspace, root string, ids []string) ([]domain.Project, []ProjectEventDependency, bool, error) {
	ctx, err := s.LiveEventContext(ctx)
	if err != nil {
		return nil, nil, false, err
	}
	return s.readProjectEventDependenciesAt(ctx, workspace, root, ids, false)
}

func (s *SQLiteStore) readProjectEventDependenciesAt(ctx context.Context, workspace, root string, ids []string, allowMissing bool) ([]domain.Project, []ProjectEventDependency, bool, error) {
	n := len(ids)
	if n == 0 || n > maxProjectEventDependencies {
		return nil, nil, false, nil
	}
	pending := make(map[string]int, n)
	for i, id := range ids {
		if _, dup := pending[id]; dup || id == "" || id == root || !validMetadataKey(RecordKey{"projects", id}) {
			return nil, nil, false, nil
		}
		pending[id] = i
	}
	ctx, release, err := s.tryAdmitAdditionalMetadataWork(ctx, (4+n)*ProjectEventProofBytes)
	if err != nil {
		return nil, nil, false, err
	}
	defer release()
	// Keep the version and body in the same statement. Reject a large row
	// before transferring it. Only team IDs survive this read.
	args := []any{ProjectEventProofBytes, workspace}
	marks := make([]string, n)
	for i, id := range ids {
		args = append(args, id)
		marks[i] = recordJournalIdentity(s.db, "?")
	}
	split := s.db.projectSplitReads.Load()
	owner := &ResourceRead{store: s}
	defer owner.Close()
	phaseColumn := ""
	if split {
		phaseColumn = ",COALESCE((SELECT ps.phase FROM project_split_state ps JOIN workspace_states ws ON ws.workspace_id=ps.workspace_id WHERE ws.workspace_key=v.workspace_key),0)"
	}
	q := "SELECT v.record_key,v.version,CASE WHEN " + metadataByteLength(s.dialect, "p.data") + "<=? THEN p.data END" + phaseColumn + " FROM record_versions v" +
		" JOIN workspace_metadata_records p ON " + s.metadataRecordKeyEquals("p.workspace_key", "v.workspace_key") + " AND " + s.metadataRecordKeyEquals("p.field", "v.field") + " AND " + s.metadataRecordKeyEquals("p.record_key", "v.record_key") +
		" WHERE " + s.metadataRecordKeyEquals("v.workspace_key", "?") + " AND " + s.metadataRecordKeyEquals("v.field", "'projects'") + " AND v.deleted=0 AND v.record_key IN (" + strings.Join(marks, ",") + ")"
	if split && s.dialect == "sqlite" {
		// Reject a TEXT/BLOB alias for the same logical dependency.
		q += " AND (SELECT COUNT(*) FROM workspace_metadata_records p2 WHERE p2.workspace_key IN (p.workspace_key,CAST(p.workspace_key AS BLOB)) AND p2.field IN (p.field,CAST(p.field AS BLOB)) AND p2.record_key IN (p.record_key,CAST(p.record_key AS BLOB)))=1"
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, nil, false, err
	}
	defer rows.Close()
	projects := make([]domain.Project, n)
	refs := make([]ProjectEventDependency, n)
	present := make([]bool, n)
	for rows.Next() {
		var dep ProjectEventDependency
		var raw []byte
		var phase int
		fields := []any{&dep.ID, &dep.Version, &raw}
		if split {
			fields = append(fields, &phase)
		}
		if err := rows.Scan(fields...); err != nil {
			return nil, nil, false, err
		}
		idx, exists := pending[dep.ID]
		if !exists || len(raw) == 0 || len(raw) > ProjectEventProofBytes {
			return nil, nil, false, nil
		}
		item, ok, err := s.projectEventTeams(ctx, owner, raw, dep.ID, phase)
		if !ok {
			return nil, nil, false, err
		}
		projects[idx] = item
		refs[idx] = dep
		present[idx] = true
		delete(pending, dep.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, false, err
	}
	if len(pending) != 0 {
		if !allowMissing {
			return nil, nil, false, nil
		}
		keptProjects := make([]domain.Project, 0, n-len(pending))
		keptRefs := make([]ProjectEventDependency, 0, n-len(pending))
		for i := range n {
			if present[i] {
				keptProjects = append(keptProjects, projects[i])
				keptRefs = append(keptRefs, refs[i])
			}
		}
		return keptProjects, keptRefs, true, nil
	}
	return projects, refs, true, nil
}

// LinkedProjectEventCurrent checks every retained version in the same live
// statement as the policy epoch, journal coverage and root version.
func (s *SQLiteStore) LinkedProjectEventCurrent(ctx context.Context, workspace, workspaceID, epoch, id, version string, refs []ProjectEventDependency) (bool, error) {
	if len(refs) > maxProjectEventDependencies {
		return false, nil
	}
	return s.checkProjectEvent(ctx, workspace, workspaceID, epoch, id, version, nil, nil, refs)
}

func (s *SQLiteStore) projectDependencyPredicates(refs []ProjectEventDependency, args []any) (string, []any) {
	var b strings.Builder
	for _, ref := range refs {
		b.WriteString(" AND EXISTS(SELECT 1 FROM record_versions d WHERE d.workspace_key=v.workspace_key AND d.field=v.field AND " + s.metadataRecordKeyEquals("d.record_key", "?") + " AND d.deleted=0 AND d.version=?)")
		args = append(args, ref.ID, ref.Version)
	}
	return b.String(), args
}
