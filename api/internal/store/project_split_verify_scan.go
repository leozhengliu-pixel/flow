package store

import (
	"context"
	"strconv"
)

// Private to a single invocation. Never persist a cursor or present a
// completed scan as permission to change a phase.
type projectSplitVerification struct {
	cursor projectOrphanCursor
	state  projectSplitState
	after  string
	from   int // zero retains the phase-2 diagnostic
}

// verifyProjectSplitWorkspace is an offline diagnostic for a deployment
// with confirmed writer coverage. Old writers, unjournaled key/index edits
// and direct SQL maintenance must be excluded. Its observation expires as
// soon as the final snapshot ends. Only the offline cutover below can
// retain a completed scan for immediate revalidation under its fence.
func (s *SQLiteStore) verifyProjectSplitWorkspace(ctx context.Context, workspace, workspaceID string) error {
	return s.scanProjectSplit(ctx, workspace, workspaceID, nil)
}

// Only a held deployment lease can request the extra serving checks and
// the final conditional update. Do not persist or return this scan.
func (s *SQLiteStore) scanProjectSplit(ctx context.Context, workspace, workspaceID string, lease projectSplitDeployment) error {
	return s.scanProjectSplitPhase(ctx, workspace, workspaceID, projectSplitBackfill, lease)
}

func (s *SQLiteStore) scanProjectSplitPhase(ctx context.Context, workspace, workspaceID string, from int, lease projectSplitDeployment) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if from < projectSplitBackfill || from > projectSplitCompact || !validProjectChildID(workspace) || !validProjectSplitWorkspace(workspaceID) {
		return ErrMetadataRecordQuery
	}
	if lease != nil {
		release, err := lease.holdProjectSplitReaders(ctx, workspaceID)
		if err != nil {
			return err
		}
		if release == nil {
			return ErrBoundedMetadataCoverage
		}
		defer release()
	}
	scan := projectSplitVerification{from: from, cursor: projectOrphanCursor{workspace: workspace, workspaceID: workspaceID}}
	for {
		ids, err := scan.parentPage(ctx, s)
		if err != nil {
			return err
		}
		// The key-page snapshot is closed. This also works with a one-
		// connection pool. Each project owns its own bounded read snapshot.
		for _, id := range ids {
			var err error
			if from == projectSplitBackfill && lease == nil {
				err = s.verifyProjectSplit(ctx, workspace, workspaceID, id)
			} else {
				err = scan.observe(ctx, s, func(tx *sqlTx) error {
					if from == projectSplitBackfill {
						return s.checkProjectSplitParent(ctx, tx, workspace, id, true, true)
					}
					return s.checkFinalProject(ctx, tx, workspace, id, from)
				})
			}
			if err != nil {
				return err
			}
		}
		if len(ids) < projectSplitBatchParents {
			break
		}
	}
	// Even a project inserted beyond the cursor in compact form must
	// be visited by the maintenance pass before reporting exhaustion.
	if from == projectSplitCompact && scan.after > scan.state.checkpoint {
		return ErrConcurrentWrite
	}
	for scan.cursor.source != projectOrphanEnd {
		if err := scan.orphanPage(ctx, s); err != nil {
			return err
		}
	}
	// Never reuse the last data page's snapshot for this observation.
	if err := scan.observe(ctx, s, nil); err != nil {
		return err
	}
	if lease == nil {
		return nil
	}
	return s.finishProjectSplitRead(ctx, scan)
}

// Every page and the final check bind the same identity, journal generation
// and initial checkpoint. Reject all head movement, including unrelated
// commits. Do not use ReadCommittedChanges here: it can repair sequencing.
func (v *projectSplitVerification) observe(ctx context.Context, s *SQLiteStore, visit func(*sqlTx) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !s.RecordJournalReady() {
		return ErrRecordJournalUnavailable
	}
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return err
	}
	defer tx.Rollback()
	c := &v.cursor
	first := c.generation == ""
	phase := v.from
	if phase == 0 {
		phase = projectSplitBackfill
	}
	var state projectSplitState
	if err := c.bindSnapshot(ctx, tx, c.workspace, c.workspaceID, phase, &state); err != nil {
		return err
	}
	if c.head != c.start {
		return ErrConcurrentWrite
	}
	if first {
		v.state = state
	}
	if state != v.state || state.phase != phase {
		return ErrConcurrentWrite
	}
	if visit != nil {
		if err := visit(tx); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// Start at the beginning even when backfill has already advanced. An
// earlier cursor could predate the progress singleton or a stale mirror.
func (v *projectSplitVerification) parentPage(ctx context.Context, s *SQLiteStore) ([]string, error) {
	owner := &ResourceRead{store: s}
	defer owner.Close()
	if err := owner.reserve(ctx, 128<<10); err != nil {
		return nil, err
	}
	ids := make([]string, 0, projectSplitBatchParents)
	err := v.observe(ctx, s, func(tx *sqlTx) error {
		workspace := v.cursor.workspace
		if err := rejectProjectBlobPrefix(ctx, tx, "workspace_metadata_records", "field", workspace, "projects"); err != nil {
			return err
		}
		key := "record_key"
		valid := metadataByteLength(tx.dialect, key) + " BETWEEN 1 AND 191"
		where := "workspace_key=? AND field='projects'"
		args := []any{workspace}
		switch tx.dialect {
		case "sqlite":
			valid += " AND typeof(record_key)='text'"
		case "postgres":
			key += ` COLLATE "C"`
		case "mysql":
			// record_key is VARBINARY. Keep the indexed workspace/field
			// prefix but do not admit a differently cased physical alias.
			valid += " AND CAST(workspace_key AS BINARY)=? AND CAST(field AS BINARY)='projects'"
			args = append([]any{workspace}, args...)
		}
		if v.after != "" {
			where += " AND " + key + ">?"
			args = append(args, v.after)
		}
		query := "SELECT CASE WHEN " + valid + " THEN record_key ELSE '' END FROM workspace_metadata_records WHERE " + where + " ORDER BY " + key + " LIMIT " + strconv.Itoa(projectSplitBatchParents)
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		last := v.after
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			if !validProjectChildID(id) || id <= last {
				return errProjectSplitMismatch
			}
			last = id
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		v.after = last
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ids, nil
}

func (v *projectSplitVerification) orphanPage(ctx context.Context, s *SQLiteStore) error {
	owner := &ResourceRead{store: s}
	defer owner.Close()
	if err := owner.reserve(ctx, 256<<10+MetadataRecordBatchMaxKeys*32768); err != nil {
		return err
	}
	return v.observe(ctx, s, func(tx *sqlTx) error {
		return v.cursor.scanChildren(ctx, tx, MetadataRecordBatchMaxKeys)
	})
}
