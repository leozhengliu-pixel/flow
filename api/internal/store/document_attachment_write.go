package store

import (
	"context"
	"errors"
	"reflect"
	"time"

	"flow/api/internal/domain"
)

// AppendDocumentAttachment validates the caller's header edit under the
// document and policy fences. Body and collaboration rows are untouched.
func (s *SQLiteStore) AppendDocumentAttachment(ctx context.Context, workspace, ref, attachmentID string, mutate func(*domain.Bootstrap) error) error {
	const event = "document.attachment_created"
	payload := map[string]string{"attachmentId": attachmentID}
	legacy := func() error {
		return s.MutateWorkspace(ctx, workspace, "document.attachment_created", ref, payload, mutate)
	}
	if !s.SmallRecordWritesEnabled() {
		return legacy()
	}
	// A reused URL key can resolve to another workspace with the same
	// document ID. Neither a private record patch nor a later retry may
	// carry an attachment across that identity change.
	authority, bound := ctx.Value(attachmentAuthorityKey{}).(attachmentAuthority)
	var workspaceID string
	initial := s.recordTxOptions()
	if s.dialect == "sqlite" {
		initial = sqlitePreparation
	}
	var start sqliteAttachmentStart
	var readBase smallRecordBaseReader
	if s.dialect == "sqlite" && attachmentPointRequest(ctx, ref) {
		start.store, start.id = s, ref
		readBase = start.read
	}
	err := s.preparedSmallRecordAttempts(ctx, workspace, false, initial, nil, readBase, func(ctx context.Context, a *smallRecordAttempt) error {
		if bound && (authority.workspaceID == "" || authority.workspaceID != a.base.workspaceID) {
			return ErrAuthForbidden
		}
		if workspaceID == "" {
			workspaceID = a.source.Stamp().workspaceID
		}
		if workspaceID == "" || a.base.workspaceID != workspaceID || a.source.Stamp().workspaceID != workspaceID {
			return ErrResourceAccessChanged
		}
		index, _, _ := metadataLogicalField("documents")
		frame := a.source.fields[index]
		lookup, err := buildDocumentPointIndex(ctx, frame, nil, nil)
		if err != nil {
			return err
		}
		if lookup == nil {
			return ErrMetadataFieldInline
		}
		ordinal, matches := lookup.resolve(ref)
		if ordinal < 0 || len(matches) != 1 {
			if err := a.current(ctx); err != nil {
				return err
			}
			if ordinal < 0 {
				return mutate(&domain.Bootstrap{})
			}
			return ErrMetadataFieldInline
		}
		fence, prior, err := a.beginAttachment(ctx, ref, lookup, ordinal, &start)
		if err != nil {
			return err
		}
		row := lookup.rows[ordinal]
		if fence == nil {
			// Slugs and legacy layouts need the exact-image writer. Recheck
			// the original revision before using the selected row.
			if a.tx.preparation {
				if err := a.tx.Rollback(); err != nil {
					return err
				}
				tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
				if err != nil {
					return err
				}
				a.tx = tx
				stamp, err := tx.snapshotRecordBase(ctx, workspace)
				if err != nil {
					return err
				}
				if stamp != a.base || a.source.Stamp() != a.base || a.source.behind.Load() {
					return errMutationCopyStale
				}
			} else if err := a.current(ctx); err != nil {
				return err
			}
			prior = a.source
		} else if prior != a.source {
			defer prior.Release()
			lookup, err = buildDocumentPointIndex(ctx, prior.fields[index], nil, nil)
			if err != nil {
				return err
			}
			if lookup == nil || len(lookup.byID[ref]) != 1 || lookup.byID[ref][0] != ordinal {
				return errMutationCopyStale
			}
			row = lookup.rows[ordinal]
		}
		value, err := a.owner.projectNode(ctx, row.node, "ID", "SlugID", "PreviousSlugIDs", "Creator", "Restricted", "Permissions", "TeamIDs", "InheritedTeamIDs", "Attachments", "CreatedAt")
		if err != nil {
			return err
		}
		document := value.Interface().(domain.Document)
		if prior != a.source {
			normalizeDocumentPermissions(&document)
		}
		document.CreatedAt = time.Time{}
		data := domain.Bootstrap{Documents: []domain.Document{document}}
		if fence != nil {
			if err := fence.inputs(ctx, a, &data); err != nil {
				return err
			}
		} else {
			lock, err := a.lockAttachmentRecord(ctx, row.id, document.Permissions)
			if err != nil {
				return err
			}
			if err := a.lockAttachmentEpoch(ctx, lock, nil); err != nil {
				return err
			}
			if err := a.current(ctx); err != nil {
				return err
			}
			if err := portfolioReadFields(ctx, a.owner, a.source, &data, "workspace", "viewer", "viewerRole"); err != nil {
				return err
			}
			settings, _, _ := metadataLogicalField("workspaceSettings")
			flags, err := a.owner.projectNode(ctx, a.source.fields[settings], "FeatureFlags")
			if err != nil {
				return err
			}
			data.WorkspaceSettings = flags.Interface().(domain.WorkspaceSettings)
			if err := a.loadActor(ctx, &data); err != nil {
				return err
			}
			if err := portfolioReadFields(ctx, a.owner, a.source, &data, "teams", "teamSettings"); err != nil {
				return err
			}
		}
		if err := (&boundedDiscussionAttempt{owner: a.owner}).reserveCallback(ctx, data, payload); err != nil {
			return err
		}
		// Retain an independent projected header. Slices, nested metadata and
		// creator records are mutable even when the callback takes a copy.
		cost, err := cycleScheduleCloneValueWork(ctx, reflect.ValueOf(document), false, 0)
		if err != nil {
			return err
		}
		if err := a.owner.reserve(ctx, cost); err != nil {
			return err
		}
		data.Documents[0] = cloneSnapshotValue(reflect.ValueOf(document)).Interface().(domain.Document)
		// SQLite cannot upgrade a snapshot across an intervening commit.
		// Release the read transaction before user code, then validate the
		// captured inputs in a fresh transaction before touching SQL.
		reopen := fence != nil && a.tx.dialect == "sqlite"
		if reopen {
			if err := a.tx.Rollback(); err != nil {
				return err
			}
		}
		if err := mutate(&data); err != nil {
			return err
		}
		if len(data.Documents) != 1 || !validAttachmentAppend(document, data.Documents[0], attachmentID) {
			return ErrBoundedMetadataCoverage
		}
		updated := data.Documents[0]
		if reopen {
			tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
			if err != nil {
				return err
			}
			a.tx = tx
			if fence.standalone {
				if err := tx.beginRecordJournal(ctx); err != nil {
					return err
				}
			}
		}
		fields := []string{"attachments", "updatedAt"}
		values := []any{updated.Attachments, updated.UpdatedAt}
		if updated.UpdatedBy != nil {
			fields = append(fields, "updatedBy")
			values = append(values, updated.UpdatedBy)
		}
		// A loaded document can already have the synthesized creator grant
		// even when its row does not. The legacy save persists that grant.
		if len(updated.Permissions) != 0 {
			fields = append(fields, "permissions")
			values = append(values, updated.Permissions)
		}
		persist := func() error {
			if fence != nil {
				if err := fence.lock(ctx, a, updated.Permissions); err != nil {
					return err
				}
				if reopen {
					return a.patchProbedRecordJSON(ctx, "documents", row.id, fields, values, fence.size, fence.canonical)
				}
			}
			return a.patchOffloadedRecordJSON(ctx, "documents", row.id, fields, values)
		}
		changes := map[string]reflect.Value{
			"Attachments": reflect.ValueOf(updated.Attachments), "UpdatedAt": reflect.ValueOf(updated.UpdatedAt), "UpdatedBy": reflect.ValueOf(updated.UpdatedBy),
		}
		if prior != a.source {
			changes["Permissions"] = reflect.ValueOf(document.Permissions)
		}
		edit := *a
		edit.source = prior
		candidate, err := edit.replaceFields(ctx, "documents", ordinal, changes)
		if err != nil {
			return err
		}
		next, err := buildDocumentPointIndex(ctx, candidate.fields[index], lookup, []residentRecordChange{{field: "documents", ordinal: ordinal, after: document}})
		if err != nil {
			candidate.Release()
			return err
		}
		if fence == nil {
			if err := persist(); err != nil {
				candidate.Release()
				return err
			}
			return a.commitEvent(ctx, candidate, event, ref, payload)
		}
		a.recordFenced = true
		a.fenceRecipients = true
		resolve := func(before bool) (metadataAggregateNode, error) {
			if before {
				if prior != a.source {
					return legacyDiscussionNativeDelta{base: row.node, changed: map[string]reflect.Value{"Permissions": reflect.ValueOf(document.Permissions)}}, nil
				}
				return metadataAggregateStoredNode{row.node}, nil
			}
			if next != nil {
				return metadataAggregateStoredNode{next.rows[ordinal].node}, nil
			}
			return metadataAggregateResolveRef(ctx, metadataAggregateImage{Source: candidate}, eventAggregateRef(event, ref))
		}
		return a.commitResolvedEvent(ctx, candidate, event, ref, payload, resolve, persist, func() error { return fence.check(ctx, a, next) })
	})
	if errors.Is(err, ErrMetadataFieldInline) {
		return legacy()
	}
	return err
}

// The callback owns exactly one appended file and the document edit stamp.
// Compare against the independent header, including all existing attachments.
func validAttachmentAppend(before, after domain.Document, attachmentID string) bool {
	n := len(before.Attachments)
	if len(after.Attachments) != n+1 || after.Attachments[n].ID != attachmentID {
		return false
	}
	if n > 0 && !reflect.DeepEqual(before.Attachments, after.Attachments[:n]) {
		return false
	}
	after.Attachments = before.Attachments
	after.UpdatedAt, after.UpdatedBy = before.UpdatedAt, before.UpdatedBy
	return reflect.DeepEqual(before, after)
}
