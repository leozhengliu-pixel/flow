package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"sync"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

type boundedIssueReactionAttempt struct {
	*boundedDiscussionAttempt
	content          *issueChildContentRows
	attachmentInputs *issueHotInputs
	releases         *issueReleaseInputs
	once             sync.Once
}

func (r *boundedIssueReactionAttempt) Close() {
	if r == nil {
		return
	}
	r.once.Do(func() {
		r.boundedDiscussionAttempt.Close()
		if r.content != nil {
			r.content.Close()
			r.content = nil
		}
		if r.attachmentInputs != nil {
			r.attachmentInputs.close()
			r.attachmentInputs = nil
		}
		r.releases.close()
		r.releases = nil
	})
}

// This adapter retains the scoped writer's canonical issue and content
// preimage. It publishes counts for the projects linked to reactions and
// recurrence timing edits using the complete issue records in the transaction.
func (s *SQLiteStore) mutateBoundedScopedIssuePoint(ctx context.Context, workspace, eventType string, payload any, profile scopedIssuePointProfile, mutate func(*domain.Bootstrap) (string, error)) error {
	ids, _ := ctx.Value(issueRecordMutationContext{}).([]string)
	timing := profile == scopedIssueRecurrenceTimingProfile
	validScope := UsesIssueRecordMutations(ctx) && len(ids) == 1 && ids[0] != ""
	if timing {
		ids, validScope = recurrenceTimingScope(ctx)
	}
	if s == nil || !s.BoundedMetadataEnabled() || !validScope || IsIssueDiscussionMutation(ctx) ||
		!scopedIssuePointEvent(ctx, eventType, profile) || mutate == nil || issueRenumbering(ctx) ||
		!metadataOutputOwnerPresent(ctx) {
		return fmt.Errorf("%w: unsupported bounded scoped issue reaction", ErrBoundedMetadataCoverage)
	}
	attachment := profile == scopedIssueAttachmentProfile
	relation := profile == scopedIssueRelationProfile
	releases := profile == scopedIssueReleasesProfile
	releaseInput, _ := issueReleasesFromContext(ctx)
	if releases && releaseInput.issueID != ids[0] {
		return fmt.Errorf("%w: unsupported bounded scoped issue releases", ErrBoundedMetadataCoverage)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	ctx = metadataLogicalUnpinnedContext(ctx)
	ctx = context.WithValue(ctx, metadataWorkLeaseKey{}, nil)
	var err error
	webhookEnabled := false
	if timing && s.webhookConfigured() {
		webhookEnabled, err = s.boundedLegacyWebhookNeeded(ctx, workspace)
		if err != nil {
			return err
		}
	}
	// Release links need an exact image even without a coordinator.
	// Refresh without the callback's timestamp operation or lease.
	var needsRefresh bool
	refreshCtx := ctx
	if timing {
		ctx, _ = s.WithMetadataTimestampInputs(ctx)
	}
	ctx, finishTimestampInputs, err := s.startMetadataTimestampInputs(ctx)
	if err != nil {
		return err
	}
	defer finishTimestampInputs()
	var event domain.DomainEvent
	var realtime json.RawMessage
	metadataWritten := false
	committed := false
	var changedIssues []string
	traceStart(ctx, "issue")
	var callbackStarted bool
	apply := func(ctx context.Context) error {
		if err := s.writeMu.LockContext(ctx); err != nil {
			return err
		}
		defer s.writeMu.Unlock()
		traceLocked(ctx)
		defer traceUnlocked(ctx)
		if needsRefresh {
			if err := s.checkResidentMutationCopy(ctx, workspace); err != nil {
				return err
			}
		}
		if _, found := s.storedWorkspace(workspace); !found {
			return fmt.Errorf("workspace not found")
		}
		unbindTimestampInputs, err := s.bindMetadataTimestampInputs(ctx)
		if err != nil {
			return err
		}
		defer unbindTimestampInputs()
		attempt := &boundedIssueReactionAttempt{boundedDiscussionAttempt: &boundedDiscussionAttempt{owner: &ResourceRead{store: s}}}
		transferred := false
		defer func() {
			if !transferred {
				attempt.Close()
			}
		}()
		if err := attempt.owner.reserve(ctx, 128<<10); err != nil {
			return err
		}
		stored, err := s.retainMetadataLogicalSource(ctx, workspace)
		if err != nil {
			return err
		}
		attempt.owner.source = stored
		metadataBefore, err := metadataLogicalInstalledCandidate(ctx, stored)
		if err != nil {
			return err
		}
		defer metadataBefore.Release()
		cloned, err := cloneMetadataLogicalSnapshot(ctx, metadataBefore)
		if err != nil {
			return err
		}
		defer cloned.Release()
		var data domain.Bootstrap
		attempt.data = &data
		for _, name := range []string{"workspace", "viewer", "viewerRole"} {
			index, _, _ := metadataLogicalField(name)
			value, err := attempt.owner.node(ctx, cloned.fields[index], false)
			if err != nil {
				return err
			}
			reflect.ValueOf(&data).Elem().Field(index).Set(value)
		}
		if actor, found := actorFromContext(ctx); found {
			if err := attempt.reserveValue(ctx, actor); err != nil {
				return err
			}
			if actor.Via != nil {
				if err := attempt.reserveValue(ctx, actor.Via); err != nil {
					return err
				}
			}
			data.Viewer = mutationInputActor(actor)
			directory := &DocumentRead{owner: attempt.owner}
			if err := directory.documentProjectionRows(ctx, []string{"role", "status"},
				`FROM workspace_memberships WHERE workspace_id=? AND user_id=?`, data.Workspace.ID, actor.ID); err != nil {
				return err
			}
			if timing {
				role, teams, applyRole, err := s.boundedLegacyActorDirectory(ctx, data.Workspace.ID, actor.ID, attempt.owner)
				if err != nil {
					return err
				}
				if applyRole {
					data.ViewerRole = role
				}
				data.ViewerTeamIDs = teams
			} else {
				role, err := s.mutationWorkspaceRole(ctx, data.Workspace.ID, actor.ID)
				if err != nil {
					return err
				}
				data.ViewerRole = role
			}
		}
		tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := tx.lockIssueFamilySession(ctx, workspace, data.Workspace.ID); err != nil {
			return err
		}
		if s.metadataResidency.requireCoverage {
			if err := checkRecordJournalCoverage(ctx, tx, workspace); err != nil {
				return err
			}
		}
		baseStamp, err := readMetadataStamp(ctx, tx, workspace)
		if err != nil {
			return err
		}
		if data.Workspace.ID != baseStamp.workspaceID {
			return ErrResourceAccessChanged
		}
		// A local publication can be missed after the preflight.
		if (releases || timing) && (stored.Stamp() != baseStamp || stored.behind.Load()) {
			return errMutationCopyStale
		}
		attempt.rows = s.newIssueMutationRows(tx, workspace)
		var records map[string]storedIssueRecord
		if relation {
			records, err = loadScopedIssueRelationRows(ctx, attempt.rows, ids, payload)
		} else {
			records, err = attempt.rows.load(ctx, ids, true)
		}
		if err != nil {
			return err
		}
		if err := attempt.owner.reserve(ctx, uint64(len(records))*4096+64<<10); err != nil {
			return err
		}
		data.Issues = make([]domain.Issue, 0, len(records))
		rawBefore := make(map[string][]byte, len(records))
		loaded := make([]domain.Issue, 0, len(records))
		keys := make([]string, 0, len(records))
		order := make([]string, 0, len(records))
		for id := range records {
			order = append(order, id)
		}
		if timing {
			slices.Sort(order)
			sort.SliceStable(order, func(i, j int) bool { return records[order[i]].order < records[order[j]].order })
		}
		for _, id := range order {
			record := records[id]
			data.Issues = append(data.Issues, record.issue)
			loaded = append(loaded, record.issue)
			rawBefore[id] = record.raw
			keys = append(keys, id)
		}
		data.Comments = map[string][]domain.Comment{}
		data.Activities = map[string][]domain.ActivityEvent{}
		data.Notifications = []domain.Notification{}
		data.NotificationDeliveries = []domain.NotificationDelivery{}
		tx.beginIssueInbox()
		attempt.content = s.newIssueChildContentRows(tx, workspace)
		if len(keys) != 0 && !relation {
			var content domain.Bootstrap
			if timing {
				content, err = attempt.content.loadMutationScope(ctx, keys)
			} else {
				content, err = attempt.content.load(ctx, keys[0])
			}
			if err != nil {
				return err
			}
			data.Comments, data.Activities = content.Comments, content.Activities
			data.Notifications, data.NotificationDeliveries = content.Notifications, content.NotificationDeliveries
		}
		beforeFrameData := data
		if timing {
			beforeFrameData, err = recurrenceTimingFrameData(ctx, data)
			if err != nil {
				return err
			}
		}
		selected, err := boundedDiscussionEventSource(ctx, cloned, beforeFrameData)
		if err != nil {
			return err
		}
		defer selected.Release()
		display, err := s.refreshLegacyDisplayImage(ctx, selected)
		if err != nil {
			return err
		}
		defer display.Release()
		if timing {
			var actor *domain.User
			if value, present := actorFromContext(ctx); present {
				actor = &value
			}
			prepared, err := s.prepareLegacyActorImage(ctx, display, actor)
			if err != nil {
				return err
			}
			defer prepared.Close()
			display = prepared.Source()
		}
		for _, name := range []string{"issues", "comments", "activities", "notifications", "notificationDeliveries"} {
			index, _, _ := metadataLogicalField(name)
			value, err := attempt.owner.node(ctx, display.fields[index], false)
			if err != nil {
				return err
			}
			reflect.ValueOf(&data).Elem().Field(index).Set(value)
		}
		attempt.inputs, err = s.loadIssueDiscussionInputs(ctx, workspace, &data)
		if err != nil {
			return err
		}
		var replyAudience map[string]bool
		if profile == scopedIssueAgentReplyProfile {
			replyAudience, err = s.loadAgentReplyIssueInputs(ctx, attempt.owner, attempt.inputs.source, &data)
			if err != nil {
				return err
			}
		}
		if timing {
			teams, err := attempt.inputs.keys(ctx)
			if err != nil {
				return err
			}
			for _, issue := range data.Issues {
				if err := attempt.inputs.addKey(ctx, teams, issue.Team.ID); err != nil {
					return err
				}
			}
			if err := attempt.inputs.selectMap(ctx, "teamSettings", teams, "TeamID", "Timezone", "ResolvedSummaries"); err != nil {
				return err
			}
			data.TeamSettings = attempt.inputs.data.TeamSettings
		}
		var target domain.Issue
		if len(data.Issues) > 0 {
			target = data.Issues[0]
		}
		if attachment && eventType == "attachment.created" && !issueAttachmentUpsertMutation(ctx) {
			attempt.attachmentInputs, err = s.loadIssueAttachmentInputs(ctx, workspace, &data, target)
			if err != nil {
				return err
			}
		}
		attempt.lookups, err = newIssueEditorLookups(ctx, attempt.inputs, tx, workspace, data.Workspace.ID, target)
		if err != nil {
			return err
		}
		if releases {
			attempt.releases, err = s.loadIssueReleaseInputs(ctx, display, &data, ids[0], releaseInput.requested)
			if err != nil {
				return err
			}
		}
		if err := attempt.reserveContent(ctx, data, payload); err != nil {
			return err
		}
		callbackInput := data
		if releases {
			// The release inputs own their selected records and snapshot.
			callbackInput.Releases, callbackInput.ReleasePipelines = nil, nil
		}
		callbackCost, err := metadataAggregateNativeCost(ctx, reflect.ValueOf(callbackInput), 0)
		if err != nil {
			return err
		}
		if callbackCost > (uint64(metadataWorkBytes())-(64<<10))/3 {
			return ErrMetadataWorkBudget
		}
		if err := attempt.owner.reserve(ctx, callbackCost*3+64<<10); err != nil {
			return err
		}
		beforeCallback := cloneBootstrap(callbackInput)
		if data.Viewer.Via != nil {
			beforeCallback.Viewer.Via = cloneSnapshotValue(reflect.ValueOf(data.Viewer.Via)).Interface().(*domain.ActorBot)
		}
		data.FormerMembers, data.IssueReaders = attempt.lookups.formerMembers, attempt.lookups.issueReaders
		data.CollaborationUpdates = attempt.lookups.collaborationUpdates
		if !registerMetadataOutputClose(ctx, attempt.Close) {
			return ErrBoundedMetadataCoverage
		}
		transferred = true
		traceMark(ctx, "load")
		callbackStarted = true
		aggregate, callbackErr := tx.mutateWithIssueInbox(&data, s.releaseLinkCallback(ctx, tx, mutate))
		data.FormerMembers, data.IssueReaders, data.CollaborationUpdates = nil, nil, nil
		if err := attempt.lookups.check(); err != nil {
			return err
		}
		traceMark(ctx, "mutate")
		if callbackErr != nil {
			return callbackErr
		}
		var releaseEdits map[int]domain.Release
		if releases {
			releaseEdits, err = attempt.releases.detach(ctx, ids[0])
			if err != nil {
				return err
			}
		}
		if timing {
			err = validateScopedIssueRecurrenceTiming(beforeCallback, data)
		} else if releases {
			err = validateScopedIssueReleases(beforeCallback, data)
		} else if relation {
			err = validateScopedIssueRelation(beforeCallback, data)
		} else if attachment {
			err = validateScopedIssueAttachment(beforeCallback, data, eventType, issueAttachmentUpsertMutation(ctx))
		} else if profile == scopedIssueAgentReplyProfile {
			err = validateAgentReplyNotifications(beforeCallback, data, replyAudience)
		} else {
			err = validateScopedIssueReaction(beforeCallback, data)
		}
		if err != nil {
			return err
		}
		frameData := data
		if timing {
			frameData, err = recurrenceTimingFrameData(ctx, data)
			if err != nil {
				return err
			}
		}
		if err := attempt.reserveContent(ctx, data, payload); err != nil {
			return err
		}
		if relation {
			if err := checkExpectedAuthzEpoch(ctx, tx, baseStamp.workspaceID); err != nil {
				return err
			}
			// The relation selection already holds both endpoints and any
			// ancestors. The batch writer need not select them again.
			if err := tx.holdExpectedAuthzEpoch(ctx); err != nil {
				return err
			}
		}
		if attachment && eventType == "attachment.created" && !issueAttachmentUpsertMutation(ctx) {
			before := map[string]domain.Issue{target.ID: target}
			if err := lockCallbackCycles(ctx, tx, workspace, nil, before, data.Issues); err != nil {
				return err
			}
		}
		written, err := s.writeIssueRecordBatch(ctx, tx, workspace, data.Issues, data, rawBefore)
		if err != nil {
			return err
		}
		if timing {
			changedIssues = written
		}
		writeCtx := context.WithValue(ctx, legacyContentWriteBudgetKey{}, s)
		if relation {
			if err := writeScopedIssueRelationContent(writeCtx, tx, workspace, data); err != nil {
				return err
			}
		} else {
			if err := syncContentRecords(writeCtx, tx, workspace, "comment", data.Comments, data, keys); err != nil {
				return err
			}
			if err := syncContentRecords(writeCtx, tx, workspace, "activity", data.Activities, data, keys); err != nil {
				return err
			}
			if err := tx.writeIssueInbox(writeCtx, workspace, data); err != nil {
				return err
			}
		}
		requested, err := boundedDiscussionEventSource(ctx, display, frameData)
		if err != nil {
			return err
		}
		defer requested.Release()
		if releases {
			patched, err := issueReleasePatch(ctx, requested, attempt.releases, releaseEdits)
			if err != nil {
				return err
			}
			defer patched.Release()
			requested = patched
		}
		restored, err := requested.Transform(ctx, func(name string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
			if name == "viewer" && !timing || name == "viewerRole" {
				index, _, _ := metadataLogicalField(name)
				return metadataAggregateStoredNode{stored.fields[index]}, true, nil
			}
			return metadataAggregateStoredNode{node}, false, nil
		})
		if err != nil {
			return err
		}
		defer restored.Release()
		for _, name := range []string{"viewer", "viewerRole"} {
			if timing && name == "viewer" {
				continue
			}
			index, _, _ := metadataLogicalField(name)
			value, err := attempt.owner.node(ctx, stored.fields[index], false)
			if err != nil {
				return err
			}
			reflect.ValueOf(&data).Elem().Field(index).Set(value)
		}
		var previous json.RawMessage
		if webhookEnabled {
			eventPublication, err := s.prepareMetadataAggregatePrevious(ctx, metadataAggregateImage{Source: selected}, metadataAggregateImage{Source: restored}, eventAggregateRef(eventType, aggregate))
			if err != nil {
				return err
			}
			attempt.owner.release = append(attempt.owner.release, eventPublication.Close)
			previous = eventPublication.PreviousValues
		}
		var progress *scopedIssueReactionProgress
		if progressEvent(eventType) {
			progress, err = s.prepareScopedIssueReactionProgress(ctx, restored, loaded, data.Issues)
			if err != nil {
				return err
			}
			defer progress.Close()
		}
		var merged *metadataLogicalSource
		persistCtx := ctx
		if releases {
			persistCtx = context.WithValue(ctx, legacyMetadataExtraFieldsKey{}, []string{"releases"})
		}
		if progress != nil {
			merged, err = s.persistLegacyMetadataImageWithProgress(persistCtx, tx, workspace, stored, restored, progress)
		} else {
			merged, err = s.persistLegacyMetadataImage(persistCtx, tx, workspace, stored, restored)
		}
		if err != nil {
			return err
		}
		defer merged.Release()
		payloadRaw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		event = domain.DomainEvent{ID: idgen.New("evt_"), Type: eventType, AggregateID: aggregate, Payload: payloadRaw, PreviousValues: previous, CreatedAt: time.Now().UTC()}
		eventSource, err := boundedDiscussionEventSource(ctx, merged, frameData)
		if err != nil {
			return err
		}
		defer eventSource.Release()
		eventPublication, err := s.prepareMetadataAggregatePublication(ctx, metadataAggregateImage{Source: metadataBefore},
			metadataAggregateImage{Source: eventSource}, eventAggregateRef(eventType, aggregate), false, payloadRaw, eventType)
		if err != nil {
			return err
		}
		attempt.owner.release = append(attempt.owner.release, eventPublication.Close)
		realtime = eventPublication.RealtimePayload
		if timing || profile == scopedIssueReactionProfile {
			counted, err := scopedIssueProjectCountImage(ctx, tx, workspace, attempt.owner, merged, data.Issues)
			if err != nil {
				return err
			}
			defer counted.Release()
			merged = counted
		}
		candidate, err := metadataLogicalInstalledCandidate(ctx, merged)
		if err != nil {
			return err
		}
		publication, err := s.prepareLegacyResidentPublication(ctx, tx, workspace, candidate, baseStamp, stored.Stamp() == baseStamp, timing)
		if err != nil {
			candidate.Release()
			return err
		}
		defer publication.Close()
		if timing {
			if err := attempt.reserveValue(ctx, s.viewer); err != nil {
				return err
			}
			viewerRaw, _ := json.Marshal(s.viewer)
			if len(viewerRaw) == 0 || string(viewerRaw) == "{}" {
				index, _, _ := metadataLogicalField("viewer")
				viewer, err := attempt.owner.node(ctx, merged.fields[index], false)
				if err != nil {
					return err
				}
				if err := attempt.reserveValue(ctx, viewer.Interface()); err != nil {
					return err
				}
				viewerRaw, _ = json.Marshal(viewer.Interface())
			}
			if err := writeAccountMetadata(ctx, tx, workspace, viewerRaw); err != nil {
				return err
			}
			previous, err = storedEventPreviousValues(ctx, tx, workspace, event.Type, aggregate, previous)
			if err != nil {
				return err
			}
		}
		if _, err := insertDomainEvent(ctx, tx, domainEventRow{
			ID: event.ID, Type: event.Type, AggregateID: aggregate, Payload: payloadRaw, PreviousValues: previous,
			CreatedAt: event.CreatedAt.Format(time.RFC3339Nano), WorkspaceID: data.Workspace.ID, WorkspaceKey: workspace,
		}); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		if err := publication.Install(); err != nil {
			s.noteMissedInstall(ctx, workspace, err)
		}
		traceMark(ctx, "persist")
		metadataWritten = tx.metadataWritten
		committed = true
		return nil
	}
	refresh := s.refreshConflictedLogicalMetadata(refreshCtx, workspace)
	err = mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
		callbackStarted = false
		needsRefresh = releases || timing && s.needsWriterRefresh(workspace)
		if needsRefresh {
			if err := s.refreshCoordinatedSource(refreshCtx, workspace); err != nil {
				return PreWriteDatabaseError(err)
			}
		}
		if timing {
			var release func()
			var err error
			ctx, release, err = s.tryAdmitAdditionalMetadataWork(ctx, metadataTimestampInputBytes)
			if err != nil {
				return err
			}
			defer release()
			if s.coordinator != nil {
				return s.coordinator.WithWorkspaceLock(ctx, workspace, func() error { return apply(ctx) })
			}
		}
		return apply(ctx)
	}, func(conflict error) error {
		if needsRefresh && errors.Is(conflict, errMutationCopyStale) {
			// Only a pre-callback conflict may use the next preflight
			// to recover a missing baseline.
			if callbackStarted {
				return conflict
			}
			return nil
		}
		return refresh(conflict)
	})
	if metadataWritten || timing && committed {
		s.dropMetadataCache(ctx, workspace)
	}
	if err != nil {
		if errors.Is(err, ErrNoMutation) {
			return nil
		}
		return err
	}
	if timing && len(changedIssues) != 0 {
		s.invalidateIssueRecords(ctx, workspace, changedIssues)
	}
	s.publishMutation(ctx, workspace, event, realtime)
	return nil
}

func scopedIssueProjectCountImage(ctx context.Context, tx *sqlTx, workspace string, owner *ResourceRead, source *metadataLogicalSource, issues []domain.Issue) (*metadataLogicalSource, error) {
	counts, err := scopedIssueProjectCounts(ctx, tx, workspace, issues)
	if err != nil {
		return nil, err
	}
	if len(counts) == 0 {
		return source, source.Retain()
	}
	patches := map[int]metadataAggregateNode{}
	index, _, _ := metadataLogicalField("projects")
	err = source.fields[index].Children(ctx, func(ordinal reflect.Value, node metadataLogicalNode) error {
		id, err := issueHotField(ctx, node, "ID")
		if err != nil {
			return err
		}
		for key, count := range counts {
			matches, err := id.StringEqual(ctx, key)
			if err != nil {
				return err
			}
			if matches {
				field, err := issueHotField(ctx, node, "IssueCount")
				if err != nil {
					return err
				}
				value, err := field.Value(ctx, 1024)
				if err != nil {
					return err
				}
				if value.Int() != int64(count) {
					if err := owner.reserve(ctx, 1024); err != nil {
						return err
					}
					patches[int(ordinal.Int())] = metadataLogicalRetainedRecord{fresh: node, keep: map[string]metadataAggregateNode{
						"IssueCount": metadataAggregateNativeNode{reflect.ValueOf(count)},
					}}
				}
				break
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(patches) == 0 {
		return source, source.Retain()
	}
	return source.Transform(ctx, func(name string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
		if name == "projects" {
			return scopedIssueReactionProjectCollection{base: node, patches: patches}, true, nil
		}
		return metadataAggregateStoredNode{node}, false, nil
	})
}

func validateScopedIssueReaction(before, after domain.Bootstrap) error {
	if len(before.Issues) != len(after.Issues) {
		return fmt.Errorf("%w: scoped reaction changed its issue scope", ErrBoundedMetadataCoverage)
	}
	for index, original := range before.Issues {
		next := after.Issues[index]
		original.Version, original.UpdatedAt, original.Reactions = next.Version, next.UpdatedAt, next.Reactions
		if !reflect.DeepEqual(original, next) {
			return fmt.Errorf("%w: scoped reaction changed an unsupported issue field", ErrBoundedMetadataCoverage)
		}
	}
	if len(changedMetadataFields(collectionMetadata(before), collectionMetadata(after))) != 0 ||
		!reflect.DeepEqual(before.Comments, after.Comments) || !reflect.DeepEqual(before.Activities, after.Activities) ||
		!reflect.DeepEqual(before.Notifications, after.Notifications) || !reflect.DeepEqual(before.NotificationDeliveries, after.NotificationDeliveries) {
		return fmt.Errorf("%w: scoped reaction changed unrelated metadata or content", ErrBoundedMetadataCoverage)
	}
	return nil
}

type scopedIssueReactionProgress struct {
	persistFamily   func(*metadataLogicalSource) error
	deleteKeys      *coldPublishState // Only this attempt's removal keys, checked against viewerStamp before planning.
	store           *SQLiteStore
	inputs          *issueHotInputs
	before, after   []domain.Issue
	projects        []string
	rebuildProjects []string
	selected        []scopedIndexedRecord
	points          []legacyMetadataWriteRow
}

func (*scopedIssueReactionProgress) legacyImportCompaction() bool { return true }

func (p *scopedIssueReactionProgress) Close() {
	if p != nil && p.inputs != nil {
		p.inputs.close()
		p.inputs = nil
	}
}

func scopedIssueReactionTeams(ctx context.Context, inputs *issueHotInputs, before, after []domain.Issue) error {
	teams := map[string]bool{}
	for _, issues := range [][]domain.Issue{before, after} {
		for _, issue := range issues {
			if issue.Project == nil || issue.Project.ID == "" {
				continue
			}
			if err := inputs.addKey(ctx, teams, issue.Team.ID); err != nil {
				return err
			}
		}
	}
	if len(teams) == 0 {
		return ctx.Err()
	}
	return inputs.selectProgressTeams(ctx, teams)
}

func (s *SQLiteStore) prepareScopedIssueReactionProgress(ctx context.Context, source *metadataLogicalSource, before, after []domain.Issue) (_ *scopedIssueReactionProgress, err error) {
	if err := source.Retain(); err != nil {
		return nil, err
	}
	p := &scopedIssueReactionProgress{store: s, inputs: &issueHotInputs{store: s, source: source}, before: before, after: after}
	defer func() {
		if err != nil {
			p.Close()
		}
	}()
	if err := p.inputs.reserve(ctx, 64<<10); err != nil {
		return nil, err
	}
	if err := scopedIssueReactionTeams(ctx, p.inputs, before, after); err != nil {
		return nil, err
	}
	p.projects, err = p.inputs.progressProjects(ctx, before, after, p.inputs.data.TeamSettings, &p.selected)
	if err != nil {
		return nil, err
	}
	return p, nil
}

func (p *scopedIssueReactionProgress) HasProject(ctx context.Context, id string) (bool, error) {
	if p == nil || p.inputs == nil {
		return false, errMetadataLogicalClosed
	}
	return slices.Contains(p.projects, id), ctx.Err()
}

func (p *scopedIssueReactionProgress) ForEachProject(ctx context.Context, visit func(string) error) error {
	if p == nil || p.inputs == nil {
		return errMetadataLogicalClosed
	}
	for _, id := range p.projects {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := visit(id); err != nil {
			return err
		}
	}
	return nil
}

func (p *scopedIssueReactionProgress) Rebuild(ctx context.Context, tx *sqlTx, workspace string, source *metadataLogicalSource, now time.Time) (_ *metadataLogicalSource, err error) {
	if p == nil || p.inputs == nil || tx == nil || tx.database != p.store.db || source == nil {
		return nil, ErrBoundedMetadataCoverage
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(p.projects) == 0 {
		if err := source.Retain(); err != nil {
			return nil, err
		}
		return source, nil
	}
	if err := source.Retain(); err != nil {
		return nil, err
	}
	inputs := &issueHotInputs{store: p.store, source: source}
	defer inputs.close()
	if err := inputs.reserve(ctx, 128<<10); err != nil {
		return nil, err
	}
	keys, err := inputs.keys(ctx, p.projects...)
	if err != nil {
		return nil, err
	}
	var ordinals []int
	var projectNodes []metadataLogicalNode
	index, _, _ := metadataLogicalField("projects")
	visit := func(ordinal int, node metadataLogicalNode) error {
		cost, err := issueHotProjectionCost(ctx, node, legacyProgressProjectFields)
		if err != nil {
			return err
		}
		if err := inputs.reserve(ctx, cost+512); err != nil {
			return err
		}
		value, err := issueHotProjection(ctx, node, legacyProgressProjectFields, cost)
		if err != nil {
			return err
		}
		inputs.data.Projects = append(inputs.data.Projects, value.Interface().(domain.Project))
		ordinals = append(ordinals, ordinal)
		projectNodes = append(projectNodes, node)
		return nil
	}
	if p.points != nil {
		for _, row := range p.points {
			if err := visit(row.ordinal, row.before); err != nil {
				return nil, err
			}
		}
	} else if err := source.fields[index].visitProjectIDs(ctx, keys, visit); err != nil {
		return nil, err
	}
	// Share settings with the data copy even for a start-date rebuild with no selected issues.
	inputs.data.TeamSettings = map[string]domain.TeamSettings{}
	if err := scopedIssueReactionTeams(ctx, inputs, p.before, p.after); err != nil {
		return nil, err
	}
	data := inputs.data
	before := slices.Clone(data.Projects)
	work := &issueProgressWork{inputs: inputs, states: map[string]domain.WorkflowState{}, seen: map[string]bool{}, weeklyPrefix: map[string]bool{}}
	work.prepareTeams = inputs.prepareProgressTeams
	ctx = context.WithValue(ctx, issueProgressWorkKey{}, work)
	// Synchronous progress reads the remaining issues from SQL. Consume
	// the deletion here instead of at the first metadata write.
	if p.persistFamily != nil {
		if err := p.persistFamily(nil); err != nil {
			return nil, err
		}
		p.persistFamily = nil
	}
	if _, err := refreshIssueProjectProgress(ctx, tx, workspace, &data, p.before, p.after, now); err != nil {
		return nil, err
	}
	for index := range data.Projects {
		project := &data.Projects[index]
		if !slices.Contains(p.rebuildProjects, project.ID) {
			continue
		}
		start, err := projectProgressStart(ctx, tx, workspace, *project)
		if err != nil {
			return nil, err
		}
		if err := work.admitGrid(ctx, start, now, progressCompactionEnabled(tx) || project.ProgressHistoryCompact); err != nil {
			return nil, err
		}
		if _, err := rebuildProjectProgress(ctx, tx, workspace, &data, project, work.states, now); err != nil {
			return nil, err
		}
		delete(work.weeklyPrefix, project.ID)
	}
	patches := map[int]metadataAggregateNode{}
	for index, project := range data.Projects {
		if reflect.DeepEqual(before[index], project) {
			continue
		}
		base := projectNodes[index]
		keep := make(map[string]metadataAggregateNode, len(legacyProgressHistoryFields))
		if err := base.Children(ctx, func(key reflect.Value, original metadataLogicalNode) error {
			name := key.String()
			if !slices.Contains(legacyProgressHistoryFields, name) {
				return nil
			}
			value := reflect.ValueOf(project).FieldByName(name)
			var patch metadataAggregateNode = metadataAggregateNativeNode{value}
			if work.weeklyPrefix[project.ID] && value.Kind() == reflect.Slice && value.Len() != 0 {
				patch = scopedIssueProgressTail{original, value.Len() - 1, value.Index(value.Len() - 1)}
			}
			keep[name] = patch
			return nil
		}); err != nil {
			return nil, err
		}
		patches[ordinals[index]] = metadataLogicalRetainedRecord{fresh: base, keep: keep}
	}
	if len(patches) == 0 {
		return source, source.Retain()
	}
	return source.Transform(ctx, func(name string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
		if name == "projects" {
			return scopedIssueReactionProjectCollection{base: node, patches: patches}, true, nil
		}
		return metadataAggregateStoredNode{node}, false, nil
	})
}

type scopedIssueReactionProjectCollection struct {
	base    metadataLogicalNode
	patches map[int]metadataAggregateNode
}

func (n scopedIssueReactionProjectCollection) nodeType() reflect.Type           { return n.base.typ }
func (n scopedIssueReactionProjectCollection) logicalBase() metadataLogicalNode { return n.base }
func (n scopedIssueReactionProjectCollection) borrowSmallRuns() bool            { return true }
func (n scopedIssueReactionProjectCollection) nodeValue(ctx context.Context, limit int) (reflect.Value, error) {
	return metadataAggregateMaterializeChildren(ctx, n, limit)
}
func (n scopedIssueReactionProjectCollection) nodeChildren(ctx context.Context, visit func(reflect.Value, metadataAggregateNode) error) error {
	return n.base.Children(ctx, func(key reflect.Value, node metadataLogicalNode) error {
		if patch, found := n.patches[int(key.Int())]; found {
			return visit(key, patch)
		}
		return visit(key, metadataAggregateStoredNode{node})
	})
}

// The incremental progress calculation copies each weekly prefix unchanged.
// Preserve those frames as a range and encode only the final point.
type scopedIssueProgressTail struct {
	base  metadataLogicalNode
	index int
	tail  reflect.Value
}

func (n scopedIssueProgressTail) nodeType() reflect.Type           { return n.base.typ }
func (n scopedIssueProgressTail) logicalBase() metadataLogicalNode { return n.base }
func (n scopedIssueProgressTail) nodeValue(ctx context.Context, limit int) (reflect.Value, error) {
	return metadataAggregateMaterializeChildren(ctx, n, limit)
}
func (n scopedIssueProgressTail) nodeChildren(ctx context.Context, visit func(reflect.Value, metadataAggregateNode) error) error {
	return n.base.Children(ctx, func(key reflect.Value, point metadataLogicalNode) error {
		if int(key.Int()) == n.index {
			return visit(key, metadataAggregateNativeNode{n.tail})
		}
		return visit(key, metadataAggregateStoredNode{point})
	})
}
