package store

import (
	"context"
	"errors"
	"reflect"

	"flow/api/internal/domain"
)

// The deployment arms every pool before enabling child reads. The hint
// cannot certify a phase. Read the actual phase alongside the stored stamp.
func (s *SQLiteStore) coldProjectPhase(ctx context.Context, tx *sqlTx, stamp copyStamp) (int, error) {
	if !s.db.projectSplitReads.Load() {
		return projectSplitEmbedded, nil
	}
	state, err := readProjectSplitState(ctx, tx, stamp.workspaceID)
	return state.phase, err
}

// Content records have no manifest entry. Even a complete manifest diff
// cannot prove that an unchanged compact parent has unchanged children.
func (s *SQLiteStore) checkColdProjectReuse(ctx context.Context, tx *sqlTx, stamp copyStamp) error {
	phase, err := s.coldProjectPhase(ctx, tx, stamp)
	if err != nil {
		return err
	}
	if phase >= projectSplitCompact {
		return coldPublishInexact("independent project children")
	}
	return nil
}

// Reverse coverage is necessary even if there are no parents. A forward
// traversal alone misses an orphan left by a delete or a move.
func (r *metadataLogicalRecovery) checkColdProjectOwners() error {
	if err := rejectProjectBlobPrefix(r.ctx, r.tx, "workspace_metadata_records", "field", r.workspace, "projects"); err != nil {
		return err
	}
	const page = MetadataRecordBatchMaxKeys
	if _, _, err := r.holdWork(256<<10 + page*32768); err != nil {
		return err
	}
	cursor := projectOrphanCursor{workspace: r.workspace}
	// Only this private cursor stays in one snapshot through all pages.
	// Resumable sweeps retain their portable byte order.
	primaryOrder := r.tx.dialect == "mysql" && r.tx.repeatableRead
	for cursor.source < projectOrphanEnd {
		if err := cursor.scanChildPage(r.ctx, r.tx, page, primaryOrder); err != nil {
			return err
		}
	}
	return nil
}

func (r *metadataLogicalRecovery) coldProjects(phase int, inline metadataCollectionRange, repeated bool, appendValue func(reflect.Value) error) error {
	markBuildPhase(r.ctx, "full.projects")
	defer markBuildPhase(r.ctx, "full.read")
	shape, manifested := r.manifest["projects"]
	if repeated || manifested && shape != "array" {
		return ErrBoundedMetadataCoverage
	}
	nilValue := true
	if inline.size > 0 {
		input := r.read.scanner(inline)
		first, err := input.peek()
		if err != nil {
			return err
		}
		nilValue = first == 'n'
		if !nilValue {
			if err := input.array(func(metadataCollectionRange) error { return ErrBoundedMetadataCoverage }, 0); err != nil {
				return err
			}
		}
	}
	// A keyed issue projection reads the children of selected parents only.
	// Reverse coverage of the workspace belongs to the full recovery.
	if directory, _ := r.ctx.Value(lifecycleDirectoryKey{}).(*lifecycleDirectory); directory == nil {
		if err := r.checkColdProjectOwners(); err != nil {
			return err
		}
	}
	if err := r.builder.BeginCollection("projects", nilValue); err != nil {
		return err
	}
	found, err := r.stageCanonicalHeaders("projects")
	if err != nil {
		return err
	}
	if !found {
		return r.builder.EndCollection()
	}
	if !manifested {
		return ErrBoundedMetadataCoverage
	}
	// Close the source cursor before reading children. Only the existing
	// private stage cursor remains open, in canonical collection order.
	headers, err := r.stage.db.QueryContext(r.ctx, "SELECT key,physical FROM canonical ORDER BY position,key,seq")
	if err != nil {
		return err
	}
	defer headers.Close()
	width := 1
	if phase == projectSplitComplete && r.tx.repeatableRead {
		width = coldProgressPageKeys
	}
	var keys [coldProgressPageKeys]string
	n := 0
	for headers.Next() {
		var key string
		var blob bool
		if err := headers.Scan(&key, &blob); err != nil {
			return err
		}
		if blob || !validProjectChildID(key) {
			return errProjectSplitMismatch
		}
		keys[n] = key
		n++
		if n == width {
			if err := r.coldProjectPage(phase, keys[:n], appendValue); err != nil {
				return err
			}
			n = 0
		}
	}
	if err := headers.Err(); err != nil {
		return err
	}
	if n > 0 {
		if err := r.coldProjectPage(phase, keys[:n], appendValue); err != nil {
			return err
		}
	}
	return r.builder.EndCollection()
}

func (r *metadataLogicalRecovery) coldProjectPage(phase int, keys []string, appendValue func(reflect.Value) error) error {
	page, err := r.coldProgressRows(phase, keys)
	if err != nil {
		return err
	}
	defer page.close()
	if err := page.loadParents(r, phase, keys); err != nil {
		return err
	}
	if err := page.loadMilestones(r, keys); err != nil {
		return err
	}
	for i, key := range keys {
		if err := page.loadContent(r, keys, i); err != nil {
			return err
		}
		// Only a failed private decode may be repeated. The builder is
		// append-only, so never re-enter it on a refusal from appendValue.
		appending := false
		err := r.coldProject(phase, key, page, func(v reflect.Value) error {
			appending = true
			return appendValue(v)
		})
		if !appending && page != nil && errors.Is(err, ErrMetadataWorkBudget) && r.ctx.Err() == nil {
			page.close()
			page = nil
			err = r.coldProject(phase, key, nil, appendValue)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (r *metadataLogicalRecovery) coldProject(phase int, key string, page *coldProgressPage, appendValue func(reflect.Value) error) error {
	spool, err := newMetadataLogicalRecordSpool(r.ctx)
	if err != nil {
		return err
	}
	defer spool.Close()
	defer r.releaseWork()
	owner := &ResourceRead{store: r.store}
	defer owner.Close()
	if err := owner.transcodeProjectSplitRows(r.ctx, r.tx, r.workspace, key, phase, false, spool, nil, nil, page); err != nil {
		return err
	}
	r.currentValueWork, r.currentValueBytes = 0, 0
	var project domain.Project
	value := reflect.ValueOf(&project).Elem()
	return r.decodeAt(spool, metadataCollectionRange{size: spool.bytes}, value, func() error {
		if project.ID != key {
			return errProjectSplitMismatch
		}
		return appendValue(value)
	})
}
