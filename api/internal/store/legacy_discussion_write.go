package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

type legacyDiscussionAttempt struct {
	Owner      *ResourceRead
	Data       *domain.Bootstrap
	Stored     *metadataLogicalSource
	Before     *metadataLogicalSource
	NativeRole string
	inputs     *legacyDiscussionInputs
	lookups    *issueEditorLookups
	releases   *issueReleaseInputs
	base       *legacyRecordBase
	target     legacyDiscussionTarget
	ctx        context.Context
	workspace  string
	once       sync.Once
}

func (r *legacyDiscussionAttempt) Close() {
	if r == nil {
		return
	}
	r.once.Do(func() {
		if r.Data != nil {
			*r.Data = domain.Bootstrap{}
			r.Data = nil
		}
		if r.lookups != nil {
			r.lookups.close()
			r.lookups = nil
		}
		r.releases.close()
		r.releases = nil
		if r.inputs != nil {
			r.inputs.Close()
			r.inputs = nil
		}
		if r.base != nil {
			r.base.Close()
			r.base = nil
		}
		if r.Before != nil {
			r.Before.Release()
			r.Before = nil
		}
		r.Owner.Close()
		r.Stored, r.ctx = nil, nil
	})
}

// Scope and occurrence validation is performed by MergeCallback immediately
// afterward, against the immutable prepared source.
func (r *legacyDiscussionAttempt) CheckCallback() error {
	if r == nil || r.Data == nil || r.inputs == nil || r.lookups == nil {
		return errMetadataLogicalClosed
	}
	if err := r.ctx.Err(); err != nil {
		return err
	}
	return r.lookups.check()
}

func (r *legacyDiscussionAttempt) MergeCallback(ctx context.Context) (*metadataLogicalSource, error) {
	if err := r.CheckCallback(); err != nil {
		return nil, err
	}
	return r.inputs.MergeCallback(ctx)
}

func (r *legacyDiscussionAttempt) PersistExternal(ctx context.Context, tx *sqlTx, source *metadataLogicalSource) error {
	if r == nil || r.base == nil || r.inputs == nil {
		return errMetadataLogicalClosed
	}
	return r.base.Persist(ctx, tx, r.workspace, source)
}

// The literal count pass mutates existing label slices. Callback results may
// retain those slices, so update their selected native occurrences in place.
func (r *legacyDiscussionAttempt) applyCallbackCounts(ctx context.Context, source *metadataLogicalSource) error {
	if err := r.Owner.reserve(ctx, uint64(len(r.Data.Labels))*512+64<<10); err != nil {
		return err
	}
	wanted := make(map[string][]int, len(r.Data.Labels))
	for index := range r.Data.Labels {
		id := r.Data.Labels[index].ID
		wanted[id] = append(wanted[id], index)
	}
	labelIndex, _, _ := metadataLogicalField("labels")
	if err := source.fields[labelIndex].Children(ctx, func(_ reflect.Value, label metadataLogicalNode) error {
		work := &ResourceRead{store: r.Owner.store}
		defer work.Close()
		value, err := work.projectNode(ctx, label, "ID", "IssueCount")
		if err != nil {
			return err
		}
		item := value.Interface().(domain.IssueLabel)
		for _, index := range wanted[item.ID] {
			r.Data.Labels[index].IssueCount = item.IssueCount
		}
		return nil
	}); err != nil {
		return err
	}
	issueIndex, _, _ := metadataLogicalField("issues")
	selected := 0
	err := source.fields[issueIndex].Children(ctx, func(index reflect.Value, issue metadataLogicalNode) error {
		if selected == len(r.inputs.IssueOrdinals) || int(index.Int()) != r.inputs.IssueOrdinals[selected] {
			return nil
		}
		target := &r.Data.Issues[selected]
		labels, err := issueHotField(ctx, issue, "Labels")
		if err != nil {
			return err
		}
		seen := 0
		if err := labels.Children(ctx, func(index reflect.Value, label metadataLogicalNode) error {
			if int(index.Int()) != seen || seen >= len(target.Labels) {
				return ErrMetadataRecordQuery
			}
			value, err := r.Owner.node(ctx, label, false)
			if err != nil {
				return err
			}
			target.Labels[seen] = value.Interface().(domain.IssueLabel)
			seen++
			return nil
		}); err != nil {
			return err
		}
		if seen != len(target.Labels) {
			return ErrMetadataRecordQuery
		}
		selected++
		return nil
	})
	if err != nil {
		return err
	}
	if selected != len(r.inputs.IssueOrdinals) {
		return ErrMetadataRecordQuery
	}
	return ctx.Err()
}

// Each missing family uses a separate owned snapshot or borrows the caller's
// existing read snapshot. Returned frames retain no owned SQL transaction.
func (s *SQLiteStore) prepareLegacyDiscussionAttempt(ctx context.Context, workspace, issueID string, webhookEnabled bool) (_ *legacyDiscussionAttempt, err error) {
	if s == nil || !s.BoundedMetadataEnabled() || issueID == "" {
		return nil, ErrBoundedMetadataCoverage
	}
	r := &legacyDiscussionAttempt{Owner: &ResourceRead{store: s}, ctx: ctx, workspace: workspace}
	defer func() {
		if err != nil {
			r.Close()
		}
	}()
	if err := r.Owner.reserve(ctx, 128<<10); err != nil {
		return nil, err
	}
	r.Stored, err = s.retainMetadataLogicalSource(metadataLogicalUnpinnedContext(ctx), workspace)
	if err != nil {
		return nil, err
	}
	r.Owner.source = r.Stored
	r.base, err = s.newLegacyRecordBase(ctx, r.Stored)
	if err != nil {
		return nil, err
	}
	current, err := cloneMetadataLogicalSnapshot(ctx, r.Stored)
	if err != nil {
		return nil, err
	}
	defer func() {
		if current != nil {
			current.Release()
		}
	}()
	capture := contextWithLegacyRecordBase(ctx, r.base)
	for _, family := range []struct{ field, kind string }{
		{"issues", "issue"},
		{"", "import"},
		{"activities", "activity"},
		{"comments", "comment"},
		{"notifications", "notification"},
		{"notificationDeliveries", "delivery"},
	} {
		if family.kind == "import" {
			frozen, err := s.prepareLegacyImportImage(capture, workspace, current)
			if err != nil {
				return nil, err
			}
			current.Release()
			current = frozen
			continue
		}
		index, _, _ := metadataLogicalField(family.field)
		missing, err := current.fields[index].isNil(capture)
		if err != nil {
			return nil, err
		}
		if !missing && family.kind != "issue" {
			continue
		}
		var tx *sqlTx
		release := func() {}
		if snapshot, ok := capture.Value(workspaceReadKey{}).(workspaceRead); ok && snapshot.database == s.db {
			tx = snapshot.reader
		} else {
			tx, err = s.db.BeginTx(capture, metadataReadOptions(s.dialect))
			if err != nil {
				return nil, err
			}
			release = func() { _ = tx.Rollback() }
		}
		var frozen *metadataLogicalSource
		if family.kind == "issue" {
			r.target, err = r.discussionTarget(capture, tx, issueID)
			if !missing {
				// A warm native image may contain duplicate issue occurrences.
				// Keep them intact and verify its selected occurrence at write.
				release()
				if err != nil {
					return nil, err
				}
				continue
			}
			if err == nil {
				frozen, err = s.prepareLegacyIssueImage(capture, tx, workspace, current)
			}
		} else {
			frozen, err = s.prepareLegacyContentImage(capture, tx, workspace, current, family.kind)
		}
		// Transform has consumed every frame and raw-row receipt by now.
		release()
		if err != nil {
			return nil, err
		}
		current.Release()
		current = frozen
	}
	traceLoadMark(ctx, "workspace_records")
	r.Before, current = current, nil
	next := r.Before
	if webhookEnabled {
		next, err = cloneMetadataLogicalSnapshot(ctx, r.Before)
	} else {
		err = next.Retain()
	}
	if err != nil {
		return nil, err
	}
	defer next.Release()
	display, err := s.refreshLegacyDisplayImage(ctx, next)
	if err != nil {
		return nil, err
	}
	defer display.Release()
	var actor *domain.User
	if value, ok := actorFromContext(ctx); ok {
		actor = &value
	}
	prepared, err := s.prepareLegacyActorImage(ctx, display, actor)
	if err != nil {
		return nil, err
	}
	defer prepared.Close()
	var role string
	var teams []string
	applyRole := false
	if actor != nil {
		index, _, _ := metadataLogicalField("workspace")
		workspaceValue, err := r.Owner.projectNode(ctx, prepared.Source().fields[index], "ID")
		if err != nil {
			return nil, err
		}
		role, teams, applyRole, err = s.boundedLegacyActorDirectory(ctx, workspaceValue.Interface().(domain.Workspace).ID, actor.ID, r.Owner)
		if err != nil {
			return nil, err
		}
	}
	if err := r.base.FingerprintLoaded(ctx, prepared.Source()); err != nil {
		return nil, err
	}
	traceLoadMark(ctx, "workspace_materialization")
	r.inputs, err = s.loadLegacyDiscussionInputs(ctx, prepared.Source(), issueID)
	if err != nil {
		return nil, err
	}
	r.Data = r.inputs.Data
	r.NativeRole = r.Data.ViewerRole
	if applyRole {
		r.Data.ViewerRole = role
		r.Data.ViewerTeamIDs = teams
	}
	var target domain.Issue
	for _, issue := range r.Data.Issues {
		if issue.ID == issueID {
			target = issue
			break
		}
	}
	r.lookups, err = newLegacyIssueEditorLookups(ctx, r.inputs.input, workspace, r.Data.Workspace.ID, target)
	if err != nil {
		return nil, err
	}
	r.Data.FormerMembers, r.Data.IssueReaders = r.lookups.formerMembers, r.lookups.issueReaders
	r.Data.CollaborationUpdates = r.lookups.collaborationUpdates
	traceLoadMark(ctx, "discussion_inputs")
	return r, nil
}

func boundedLegacyIssueEvent(event string) bool {
	return boundedIssueDiscussionEvent(event) || event == "issue.reaction_toggled"
}

func (s *SQLiteStore) mutateBoundedLegacyDiscussion(ctx context.Context, workspace, eventType string, payload any, mutate func(*domain.Bootstrap) (string, error)) error {
	issueID := mutationAggregateID(ctx)
	attachment := boundedIssueAttachmentEvent(ctx, eventType) && !UsesIssueRecordMutations(ctx)
	releases := boundedIssueReleasesEvent(ctx, eventType)
	releaseInput, _ := issueReleasesFromContext(ctx)
	if !s.BoundedMetadataEnabled() || !(boundedLegacyIssueEvent(eventType) || attachment || releases) || issueID == "" ||
		mutate == nil || !metadataOutputOwnerPresent(ctx) || UsesIssueRecordMutations(ctx) {
		return ErrBoundedMetadataCoverage
	}
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	webhookEnabled := false
	if s.webhookConfigured() {
		var err error
		webhookEnabled, err = s.boundedLegacyWebhookNeeded(ctx, workspace)
		if err != nil {
			return err
		}
	}
	ctx = context.WithValue(metadataLogicalUnpinnedContext(ctx), metadataWorkLeaseKey{}, nil)
	ctx = trackMetadataWorkDemand(ctx)
	// A refresh builds an independent source and cannot borrow unbound
	// timestamp inputs from the pending callback.
	refreshCtx := ctx
	ctx, finishInputs, err := s.startMetadataTimestampInputs(ctx)
	if err != nil {
		return err
	}
	defer finishInputs()
	var boundTarget *legacyDiscussionTarget
	var committed domain.DomainEvent
	var realtime json.RawMessage
	written := false
	needsRefresh := releases || s.coordinator != nil
	apply := func(ctx context.Context) (err error) {
		if err := s.writeMu.LockContext(ctx); err != nil {
			return err
		}
		defer s.writeMu.Unlock()
		traceLocked(ctx)
		defer traceUnlocked(ctx)
		traceStart(ctx, "full")
		if needsRefresh {
			// A peer may have committed while we waited for either lock.
			// Reject that attempt before binding inputs or calling mutate.
			if err := s.checkResidentMutationCopy(ctx, workspace); err != nil {
				return fmt.Errorf("check workspace before mutation: %w", err)
			}
			traceMark(ctx, "reload")
		}
		if _, found := s.storedWorkspace(workspace); !found {
			return fmt.Errorf("workspace %q: not found", workspace)
		}
		unbind, err := s.bindMetadataTimestampInputs(ctx)
		if err != nil {
			return err
		}
		defer unbind()
		attempt, err := s.prepareLegacyDiscussionAttempt(ctx, workspace, issueID, webhookEnabled)
		if err != nil {
			return err
		}
		attempt.inputs.issueReaction = eventType == "issue.reaction_toggled"
		attempt.inputs.issueAttachment = attachment
		attempt.inputs.issueReleases = releases
		transferred := false
		defer func() {
			// A lost attempt publishes nothing. Return its work before the next.
			if !transferred || !written && (errors.Is(err, ErrConcurrentWrite) || databaseDeadlock(err)) {
				attempt.Close()
			}
		}()
		if boundTarget != nil && attempt.target != *boundTarget {
			return errLegacyDiscussionTargetChanged
		}
		if releases {
			attempt.releases, err = s.loadIssueReleaseInputs(ctx, attempt.inputs.input.source, attempt.Data, issueID, releaseInput.requested)
			if err != nil {
				return err
			}
		}
		// The fingerprint stage need not survive SQL commit/rollback, while
		// callback-captured native results survive until response release.
		defer attempt.base.Close()
		budget := &boundedDiscussionAttempt{owner: attempt.Owner}
		if err := budget.reserveCallback(ctx, *attempt.Data, payload); err != nil {
			return err
		}
		if !registerMetadataOutputClose(ctx, attempt.Close) {
			return ErrBoundedMetadataCoverage
		}
		transferred = true
		traceMark(ctx, "load")
		target := attempt.target
		boundTarget = &target
		aggregate, callbackErr := s.releaseLinkCallback(ctx, s.db, mutate)(attempt.Data)
		attempt.Data.FormerMembers, attempt.Data.IssueReaders, attempt.Data.CollaborationUpdates = nil, nil, nil
		attempt.Data.ViewerRole, attempt.Data.ViewerTeamIDs = attempt.NativeRole, nil
		traceMark(ctx, "mutate")
		if callbackErr != nil {
			return callbackErr
		}
		if aggregate != issueID {
			return fmt.Errorf("%w: legacy discussion replaced its aggregate", ErrBoundedMetadataCoverage)
		}
		if err := attempt.CheckCallback(); err != nil {
			return err
		}
		var releaseEdits map[int]domain.Release
		if releases {
			releaseEdits, err = attempt.releases.detach(ctx, issueID)
			if err != nil {
				return err
			}
		}
		if err := budget.reserveContent(ctx, *attempt.Data, payload); err != nil {
			return err
		}
		callback, err := attempt.MergeCallback(ctx)
		if err != nil {
			return err
		}
		defer callback.Release()
		if releases {
			patched, err := issueReleasePatch(ctx, callback, attempt.releases, releaseEdits)
			if err != nil {
				return err
			}
			defer patched.Release()
			callback = patched
		}
		var previous json.RawMessage
		if webhookEnabled {
			eventPublication, err := s.prepareMetadataAggregatePrevious(ctx, metadataAggregateImage{Source: attempt.Before}, metadataAggregateImage{Source: callback}, eventAggregateRef(eventType, aggregate))
			if err != nil {
				return err
			}
			attempt.Owner.release = append(attempt.Owner.release, eventPublication.Close)
			previous = eventPublication.PreviousValues
		}
		var progress *legacyProgressImage
		if eventType == "issue.reaction_toggled" || attachment {
			progress, err = s.prepareLegacyProgressImage(ctx, callback, time.Now().UTC())
			if err != nil {
				return err
			}
			defer progress.Close()
		}
		counted, err := s.refreshLegacyResourceCountsFromImage(ctx, callback)
		if err != nil {
			return err
		}
		defer counted.Release()
		if err := attempt.applyCallbackCounts(ctx, counted); err != nil {
			return err
		}
		payloadRaw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		event := domain.DomainEvent{ID: idgen.New("evt_"), Type: eventType, AggregateID: aggregate,
			Payload: payloadRaw, PreviousValues: previous, CreatedAt: time.Now().UTC()}
		eventPublication, err := s.prepareMetadataAggregatePublication(ctx, metadataAggregateImage{Source: attempt.Before}, metadataAggregateImage{Source: counted}, eventAggregateRef(eventType, aggregate), false, payloadRaw, eventType)
		if err != nil {
			return err
		}
		attempt.Owner.release = append(attempt.Owner.release, eventPublication.Close)
		nextRealtime := eventPublication.RealtimePayload
		// The literal full writer opens its default transaction only after
		// callback, progress classification, count and realtime planning.
		tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if s.metadataResidency.requireCoverage {
			if err := checkRecordJournalCoverage(ctx, tx, workspace); err != nil {
				return err
			}
		}
		// Stabilize the journal generation before the first issue lock.
		var baseStamp copyStamp
		if tx.dialect == "sqlite" {
			baseStamp, err = readMetadataStamp(ctx, tx, workspace)
		} else {
			var generation string
			mode := "SELECT generation FROM record_journal_mode WHERE id=1 AND enabled=1 AND capturing=1 AND " + attempt.Owner.byteLength("generation") + "<=64 FOR SHARE"
			err = tx.QueryRowContext(ctx, "SELECT "+metadataStampColumns+",COALESCE(("+mode+"),'') FROM workspace_states WHERE workspace_key="+recordJournalIdentity(tx, "?"), workspace, cacheKindMetadata, workspace).Scan(&baseStamp.workspaceID, &baseStamp.revision, &generation)
			if err == nil && generation != attempt.target.generation {
				return errLegacyDiscussionTargetChanged
			}
		}
		if err != nil {
			return err
		}
		if baseStamp.workspaceID == "" || baseStamp.workspaceID != attempt.Stored.Stamp().workspaceID {
			return ErrResourceAccessChanged
		}
		exact := attempt.Stored.Stamp() == baseStamp
		if releases && !exact {
			return errMutationCopyStale
		}
		// A native image has no issue replacement pass before content.
		native := tx.dialect != "sqlite" && !attempt.base.loaded["issue"]
		if native {
			if err := attempt.checkDiscussionTarget(ctx, tx, issueID); err != nil {
				return err
			}
		}
		if err := attempt.base.LockForPersistence(ctx, tx, workspace, counted); err != nil {
			return err
		}
		if !native {
			if err := attempt.checkDiscussionTarget(ctx, tx, issueID); err != nil {
				return err
			}
		}
		if err := attempt.checkDiscussionVersion(ctx, tx, issueID); err != nil {
			return err
		}
		if err := s.persistLegacyImportInputs(ctx, tx, workspace, counted); err != nil {
			return err
		}
		if err := attempt.PersistExternal(ctx, tx, counted); err != nil {
			return err
		}
		var progressPlan legacyMetadataProgress
		if progress != nil {
			progressPlan = progress
		}
		persistCtx := ctx
		if releases {
			persistCtx = context.WithValue(ctx, legacyMetadataExtraFieldsKey{}, []string{"releases"})
		}
		merged, err := s.persistLegacyMetadataImageWithProgress(persistCtx, tx, workspace, attempt.Stored, counted, progressPlan)
		if err != nil {
			return err
		}
		defer merged.Release()
		candidate, err := metadataLogicalInstalledCandidate(ctx, merged)
		if err != nil {
			return err
		}
		publication, err := s.prepareLegacyResidentPublication(ctx, tx, workspace, candidate, baseStamp, exact, true)
		if err != nil {
			candidate.Release()
			return err
		}
		defer publication.Close()
		if err := budget.reserveValue(ctx, s.viewer); err != nil {
			return err
		}
		viewerRaw, _ := json.Marshal(s.viewer)
		if len(viewerRaw) == 0 || string(viewerRaw) == "{}" {
			index, _, _ := metadataLogicalField("viewer")
			viewer, err := attempt.Owner.node(ctx, merged.fields[index], false)
			if err != nil {
				return err
			}
			if err := budget.reserveValue(ctx, viewer.Interface()); err != nil {
				return err
			}
			viewerRaw, _ = json.Marshal(viewer.Interface())
		}
		if err := writeAccountMetadata(ctx, tx, workspace, viewerRaw); err != nil {
			return err
		}
		storedPrevious, err := storedEventPreviousValues(ctx, tx, workspace, event.Type, event.AggregateID, event.PreviousValues)
		if err != nil {
			return err
		}
		if _, err := insertDomainEvent(ctx, tx, domainEventRow{ID: event.ID, Type: event.Type,
			AggregateID: aggregate, Payload: payloadRaw, PreviousValues: storedPrevious,
			CreatedAt: event.CreatedAt.Format(time.RFC3339Nano), WorkspaceID: baseStamp.workspaceID, WorkspaceKey: workspace}); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		written = true
		if err := publication.Install(); err != nil {
			s.noteMissedInstall(ctx, workspace, err)
		}
		committed, realtime = event, nextRealtime
		traceMark(ctx, "persist")
		return nil
	}
	refresh := s.refreshConflictedLogicalMetadata(refreshCtx, workspace)
	err = mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
		if needsRefresh {
			if err := s.refreshCoordinatedSource(refreshCtx, workspace); err != nil {
				return fmt.Errorf("reload workspace before mutation: %w", PreWriteDatabaseError(err))
			}
		}
		// Do not hold the parser allowance while waiting for a refresh.
		ctx, release, err := s.tryAdmitAdditionalMetadataWork(ctx, metadataTimestampInputBytes)
		if err != nil {
			return err
		}
		defer release()
		if s.coordinator != nil {
			return s.coordinator.WithWorkspaceLock(ctx, workspace, func() error { return apply(ctx) })
		}
		return apply(ctx)
	}, func(conflict error) error {
		// The next preflight also handles a lost incremental baseline.
		// Preserve the existing record-specific retry for other conflicts.
		if needsRefresh && errors.Is(conflict, errMutationCopyStale) {
			return nil
		}
		return refresh(conflict)
	})
	if errors.Is(err, errLegacyDiscussionTargetChanged) {
		return ErrConcurrentWrite
	}
	if written {
		s.dropMetadataCache(ctx, workspace)
	}
	if errors.Is(err, ErrNoMutation) {
		return nil
	}
	if err != nil {
		return err
	}
	s.publishMutation(ctx, workspace, committed, realtime)
	traceMark(ctx, "publish")
	return nil
}
