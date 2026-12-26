package store

import (
	"context"
	"maps"
	"reflect"

	"flow/api/internal/telemetry"
)

// The legacy write/install/refresh chain (metadata_copy_revision.go,
// refreshMetadataRecords) edits the whole resident copy of a workspace. On a
// bounded store that copy holds the core and policy fields only, so the
// remaining flag-on callers of the chain dispatch here before it: the copy is
// never patched with record collections, and the installed logical generation
// receives the change the legacy copy would have received, with the unknown
// stamp the legacy copy's revision takes (forgetCopyRevisionLocked).

// refreshConflictedLogicalRecords is refreshMetadataRecords on a bounded
// store: the named records of the installed logical generation are replaced
// by the stored rows (dropped when no longer stored), under writeMu, and the
// generation is installed with an unknown stamp. Agent sessions are framed
// from disk; every other field uses the generic retry adapter, which skips
// the fields the legacy refresh skips (metadataRecordType). A workspace this
// server has not installed is left alone, as the legacy refresh does.
func (s *SQLiteStore) refreshConflictedLogicalRecords(ctx context.Context, workspace string) func(error) error {
	refresh := s.refreshAgentSessionLifecycleConflict(ctx, workspace)
	return func(conflict error) error {
		keys, ok := conflictedMetadataKeys(conflict)
		if !ok {
			return nil
		}
		return s.refreshLogicalMetadataRecords(workspace, keys, refresh)
	}
}

func (s *SQLiteStore) refreshLogicalMetadataRecords(workspace string, keys []metadataRecordKey, refresh func(error) error) error {
	var selected []metadataRecordKey
	for _, key := range keys {
		if _, _, ok := metadataRecordType(key.field); ok {
			selected = append(selected, key)
		}
	}
	s.mu.RLock()
	_, installed := s.workspaces[workspace]
	s.mu.RUnlock()
	if !installed || len(selected) == 0 {
		return nil
	}
	return refresh(&metadataConflictError{keys: selected})
}

// publishBoundedAPIKeyUse installs telemetry after its SQL commit. Serving
// stores mirror the rows SQL updated only when that commit directly follows
// the revision the installed generation last committed; otherwise the
// generation keeps its stamp and readers see it trail SQL. Compatibility
// views mirror the use in their warm state, even when the row's predicate
// skipped the update.
//
// Like the legacy patch it takes no request work: it runs on the store's one
// API-key-use worker after the request has answered, so a lease here would be
// held against whichever requests are being served then and could refuse
// them (ErrMetadataWorkBudget), or be refused itself and leave the generation
// without the use the row has. Its memory is bounded without the budget: one
// worker publishes one use at a time, decoding at most two records of at most
// 2 MiB each and writing their frames to disk.
func (s *SQLiteStore) publishBoundedAPIKeyUse(ctx context.Context, use apiKeyUse, written map[string]bool, base, final copyStamp, capture *metadataCommitStamp) error {
	behind, confirmed := capture != nil && capture.behind, capture != nil && capture.confirmed
	published := false
	defer func() {
		if !published && len(written) != 0 {
			s.markSaveUnpublished(use.workspace, base.workspaceID, false)
		}
	}()
	serving := base.workspaceID != ""
	if serving && (len(written) == 0 || final.workspaceID != base.workspaceID || behind || final.revision != base.revision+1) {
		return nil
	}
	// Check SQL before taking the writer lock. The swap still checks the
	// installed predecessor under the lock, including any intervening install.
	current := !serving || capture.verified(s, use.workspace) || s.committedStampCurrent(ctx, use.workspace, final)
	// Event numbering follows this callback. A busy writer leaves the
	// installation to the shared incremental refresh.
	if !s.writeMu.TryLock() {
		return nil
	}
	defer s.writeMu.Unlock()
	s.mu.RLock()
	_, installed := s.workspaces[use.workspace]
	s.mu.RUnlock()
	if !installed {
		return nil
	}
	ctx = context.WithValue(metadataLogicalUnpinnedContext(ctx), metadataWorkLeaseKey{}, nil)
	source, err := s.retainMetadataLogicalSource(ctx, use.workspace)
	if err != nil {
		return err
	}
	defer source.Release()
	if serving && (source.behind.Load() || source.committedStamp() != base ||
		source.Stamp() == base && !current) {
		// Another commit can be visible in SQL before its writer installs
		// it. A patch of this generation would lack it while ordering after
		// it, and that writer would then drop its generation.
		return nil
	}
	ids := map[string]string{"apiKeys": use.keyID, "oauthAuthorizations": use.authorizationID}
	frames, err := newMetadataLogicalBuilder(metadataLogicalSourceScratchContext(ctx, source))
	if err != nil {
		return err
	}
	defer frames.Close()
	at := use.at
	if err := frames.auditJSONLocations(reflect.ValueOf(at)); err != nil {
		return err
	}
	mirrored := map[string]bool{}
	candidate, err := source.Transform(ctx, func(name string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
		current := metadataAggregateNode(metadataAggregateStoredNode{node})
		id := ids[name]
		if id == "" || (serving && !written[name]) || node.Type().Kind() != reflect.Slice {
			return current, false, nil
		}
		old, err := metadataLogicalFirstRecord(ctx, current, id)
		if err != nil || old == nil {
			return current, false, err
		}
		value, err := old.nodeValue(ctx, 2<<20)
		if err != nil {
			return nil, false, err
		}
		record := reflect.New(value.Type()).Elem()
		record.Set(value)
		if !record.FieldByName("RevokedAt").IsNil() {
			return current, false, nil
		}
		used := at
		record.FieldByName("LastUsedAt").Set(reflect.ValueOf(&used))
		fresh, err := frames.writeValue(record, 0, false)
		if err != nil {
			return nil, false, err
		}
		mirrored[name] = true
		return metadataLogicalPatchedCollection{current, node, id, metadataAggregateStoredNode{fresh}}, true, nil
	})
	if err != nil {
		return err
	}
	if len(mirrored) == 0 || serving && !maps.Equal(written, mirrored) {
		candidate.Release()
		return nil
	}
	// When the final revision is confirmed, an exact source keeps
	// an exact stamp, an unknown one stays unknown but orders at final.
	stamp, committed := source.Stamp(), final
	if !serving {
		stamp.revision = -1
		committed = stamp
	} else if stamp == base {
		stamp = final
	} else {
		stamp.revision = -1
	}
	if err := candidate.setPublicationStamp(stamp, committed, behind, confirmed); err != nil {
		candidate.Release()
		return err
	}
	defer telemetry.Begin(ctx, telemetry.MetadataInstall).End()
	mode := swapCommitted
	if serving {
		mode = swapExact
	}
	retired := s.swapLogicalCandidate(use.workspace, candidate, source, nil, mode)
	published = retired != candidate
	if retired != nil {
		retired.Release()
	}
	return nil
}
