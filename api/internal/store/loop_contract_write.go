package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"

	"flow/api/internal/domain"
)

// Keep the cold slot for the lifetime of the canonical rows, callback and
// sinks. The contract writer needs neither a decoded facade nor its unlock
// publication: the transaction installs just the rows it wrote.
func (s *SQLiteStore) mutateBoundedLoopContract(ctx context.Context, workspace string, payload any, mutate func(*domain.Bootstrap) (string, error)) error {
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	loopID := mutationAggregateID(ctx)
	if loopID == "" {
		return errors.New("loop contract mutation requires a loop ID")
	}
	traceStart(ctx, "loop_contract")
	ctx = context.WithValue(metadataLogicalUnpinnedContext(ctx), metadataWorkLeaseKey{}, nil)
	return retryColdWorkspaceLock(ctx, func() error {
		queue := s.metadataResidency.coldQueue()
		if err := queue.acquire(ctx); err != nil {
			return err
		}
		defer queue.release()

		// Recovery can race a new publication. Keep it outside both
		// writer locks, within the same attempt budget as the row check.
		refresh := true
		var committed loopContractWrite
		attempt := func(ctx context.Context) error {
			if refresh {
				if err := s.refreshCoordinatedSource(ctx, workspace); err != nil {
					return PreWriteDatabaseError(err)
				}
			}
			source, err := s.retainMetadataLogicalSource(ctx, workspace)
			if err != nil {
				return err
			}
			owner := &ResourceRead{store: s, source: source}
			defer owner.Close()
			index, _, _ := metadataLogicalField("workspace")
			value, err := owner.node(ctx, source.fields[index], false)
			if err != nil {
				return err
			}
			identity := value.Interface().(domain.Workspace)
			if identity.ID != source.Stamp().workspaceID {
				return ErrResourceAccessChanged
			}
			configured := s.webhookConfigured()
			var metadataHook bool
			if configured {
				metadataHook, err = logicalWebhookRecipients(ctx, source)
				if err != nil {
					return err
				}
			}
			apply := func() error {
				webhook := metadataHook
				if configured && !webhook {
					// A peer can change chat while we queue without advancing
					// the metadata stamp. Sample after coordination, before
					// borrowing the transaction connection. As on the facade,
					// a failed lookup does not force a snapshot.
					connected, lookupErr := s.chatSnapshotsNeeded(ctx, workspace)
					webhook = lookupErr == nil && connected
				}
				tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
				if err != nil {
					return err
				}
				defer tx.Rollback()
				a := newSmallRecordAttempt(s, tx, owner, workspace, source.Stamp(), source)
				var write loopContractWrite
				if err := s.writeLoopContractRows(ctx, tx, workspace, identity, loopID, payload, mutate, webhook, a, &write); err != nil {
					return err
				}
				if len(write.changes) == 0 {
					return nil
				}
				candidate, err := loopContractCandidate(ctx, source, write.changes)
				if err != nil {
					return err
				}
				if err := a.commit(ctx, candidate); err != nil {
					return err
				}
				traceMark(ctx, "persist")
				committed = write
				return nil
			}
			// Publishing a new version can insert a row not in our locked
			// result. Preserve coordination with the version writers.
			if s.coordinator != nil {
				err = s.coordinator.WithWorkspaceLock(ctx, workspace, apply)
			} else {
				err = apply()
			}
			if sqliteBusy(err) {
				return errors.Join(ErrConcurrentWrite, err)
			}
			return err
		}
		err := mutationAttempts(ctx, fullMutationAttempts, attempt, func(err error) error {
			refresh = errors.Is(err, errMutationCopyStale)
			if errors.Is(err, errLoopContractParentBusy) {
				return s.waitLoopContractParent(ctx, workspace, loopID)
			}
			return nil
		})
		if errors.Is(err, ErrNoMutation) {
			return nil
		}
		if err != nil {
			return err
		}
		if committed.event.ID != "" {
			s.publishMutation(ctx, workspace, committed.event, committed.realtime)
		}
		return nil
	})
}

var errLoopContractParentBusy = fmt.Errorf("%w: loop contract parent busy", ErrConcurrentWrite)

func lockLoopContractParent(ctx context.Context, tx *sqlTx, workspace, loopID string) ([]byte, error) {
	keys, _ := storedMetadataRecordKeys(tx.dialect, []string{loopID})
	if len(keys) == 0 {
		return nil, nil
	}
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='loops' AND record_key=? FOR UPDATE NOWAIT`, workspace, keys[0]).Scan(&raw)
	if err == nil || errors.Is(err, sql.ErrNoRows) {
		return raw, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// Only this explicit NOWAIT is safe to retry as a parent conflict.
	// Keep the diagnostic code but not the driver's 55P03 in the chain:
	// mutationAttempts treats a general lock timeout as terminal.
	code := DatabaseErrorCode(err)
	if code == "mysql_3572" || code == "postgres_55P03" {
		return nil, fmt.Errorf("%w (%s)", errLoopContractParentBusy, code)
	}
	return nil, err
}

// Wait once without the history locks or coordinator instead of burning
// every retry against one busy publisher. No row survives into the retry.
func (s *SQLiteStore) waitLoopContractParent(ctx context.Context, workspace, loopID string) error {
	tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
	if err != nil {
		return PreWriteDatabaseError(err)
	}
	defer tx.Rollback()
	keys, _ := storedMetadataRecordKeys(tx.dialect, []string{loopID})
	if len(keys) == 0 {
		return nil
	}
	var present int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM workspace_metadata_records WHERE workspace_key=? AND field='loops' AND record_key=? FOR UPDATE`, workspace, keys[0]).Scan(&present)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return PreWriteDatabaseError(err)
}

func currentLoopContractSource(ctx context.Context, a *smallRecordAttempt) error {
	// A legacy transaction can leave a dirty marker without changing
	// the stamp while we wait for the rows. Check both in one snapshot.
	stamp, err := readMetadataStampWithCoverage(ctx, a.tx, a.workspace)
	if errors.Is(err, ErrRecordJournalCoverage) {
		return errors.Join(errMutationCopyStale, err)
	}
	if err != nil {
		return err
	}
	if stamp != a.base || a.source.Stamp() != a.base || a.source.behind.Load() {
		return errMutationCopyStale
	}
	return nil
}

// One loop and fifty matching published versions can exceed the single
// page patch limit. Replace exactly one occurrence of each changed key,
// retaining the original array order and all unrelated frames. Decode the
// actual upserts, including SQL string normalization and timestamp offsets.
func loopContractCandidate(ctx context.Context, source *metadataLogicalSource, changes []metadataRecordChange) (*metadataLogicalSource, error) {
	frames, err := newMetadataLogicalBuilder(metadataLogicalSourceScratchContext(ctx, source))
	if err != nil {
		return nil, err
	}
	defer frames.Close()
	rows := map[string]map[string]metadataLogicalNode{}
	for _, change := range changes {
		_, kind, ok := metadataRecordType(change.field)
		if !ok || change.field != "loops" && change.field != "loopVersions" {
			return nil, ErrMetadataRecordQuery
		}
		record, err := decodeMetadataRecord(kind, change.raw, reflect.Value{})
		if err != nil {
			return nil, err
		}
		if id, ok := metadataRecordValueKey(record); !ok || id != change.key {
			return nil, ErrMetadataRecordQuery
		}
		if err := frames.auditJSONLocations(record); err != nil {
			return nil, err
		}
		node, err := frames.writeValue(record, 0, false)
		if err != nil {
			return nil, err
		}
		if rows[change.field] == nil {
			rows[change.field] = map[string]metadataLogicalNode{}
		}
		rows[change.field][change.key] = node
	}
	return source.Transform(ctx, func(name string, original metadataLogicalNode) (metadataAggregateNode, bool, error) {
		field := rows[name]
		if len(field) == 0 {
			return metadataAggregateStoredNode{value: original}, false, nil
		}
		patch := legacyDiscussionSlicePatch{base: original, shape: original, replacements: map[int]metadataLogicalNode{}}
		seen := map[string]bool{}
		err := original.Children(ctx, func(index reflect.Value, item metadataLogicalNode) error {
			idNode, err := issueHotField(ctx, item, "ID")
			if err != nil {
				return err
			}
			id, ok, err := metadataLogicalReferenceID(ctx, idNode)
			if err != nil {
				return err
			}
			if !ok {
				return ErrMetadataRecordQuery
			}
			if replacement, found := field[id]; found {
				if seen[id] {
					return ErrMetadataRecordQuery
				}
				seen[id] = true
				patch.replacements[int(index.Int())] = replacement
			}
			return nil
		})
		if err != nil {
			return nil, false, err
		}
		if len(seen) != len(field) {
			return nil, false, ErrMetadataRecordQuery
		}
		return patch, true, nil
	})
}
