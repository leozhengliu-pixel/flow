package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func boundedIssueDiscussionEvent(event string) bool {
	switch event {
	case "comment.created", "comment.updated", "comment.resolved", "comment.unresolved",
		"comment.deleted", "comment.reaction_toggled", "comment.thread_subscription":
		return true
	}
	return false
}

type boundedDiscussionAttempt struct {
	owner   *ResourceRead
	rows    *issueMutationRows
	inputs  *issueHotInputs
	lookups *issueEditorLookups
	data    *domain.Bootstrap
	once    sync.Once
}

func (r *boundedDiscussionAttempt) Close() {
	if r == nil {
		return
	}
	r.once.Do(func() {
		if r.data != nil {
			*r.data = domain.Bootstrap{}
			r.data = nil
		}
		if r.lookups != nil {
			r.lookups.close()
		}
		if r.inputs != nil {
			r.inputs.close()
		}
		if r.rows != nil {
			r.rows.Close()
		}
		r.owner.Close()
	})
}

func (r *boundedDiscussionAttempt) reserveValue(ctx context.Context, value any) error {
	cost, err := metadataAggregatePayloadEncodingWork(ctx, reflect.ValueOf(value), 0)
	if err != nil {
		return err
	}
	return r.owner.reserve(ctx, uint64(cost))
}

func (r *boundedDiscussionAttempt) reserveContent(ctx context.Context, data domain.Bootstrap, payload any) error {
	for _, value := range []any{
		data.Issues, data.Comments, data.Activities, data.Notifications, data.NotificationDeliveries, payload,
	} {
		if err := r.reserveValue(ctx, value); err != nil {
			return err
		}
	}
	return nil
}

// Notification callbacks allocate containers before their exact output exists.
// Count every possible directory/subscriber/thread participant conservatively;
// body and encoding work are admitted separately from these fixed records.
func (r *boundedDiscussionAttempt) reserveCallback(ctx context.Context, data domain.Bootstrap, payload any) error {
	if err := r.reserveContent(ctx, data, payload); err != nil {
		return err
	}
	return r.reserveCallbackNotifications(ctx, data, 1)
}

func (r *boundedDiscussionAttempt) reserveCallbackNotifications(ctx context.Context, data domain.Bootstrap, waves uint64) error {
	recipients := uint64(len(data.Users)) + uint64(len(data.ThreadSubscriptions))
	var issueBytes uint64
	for _, issue := range data.Issues {
		recipients += uint64(len(issue.SubscriberIDs))
		if uint64(len(issue.ID)) > uint64(metadataWorkBytes())-issueBytes {
			return ErrMetadataWorkBudget
		}
		issueBytes += uint64(len(issue.ID))
	}
	for _, comments := range data.Comments {
		recipients += uint64(len(comments))
	}
	fixed := uint64(reflect.TypeFor[domain.Notification]().Size())*2 +
		uint64(reflect.TypeFor[domain.NotificationDelivery]().Size())*8 + 8192
	if issueBytes > (uint64(metadataWorkBytes())-fixed)/32 {
		return ErrMetadataWorkBudget
	}
	fixed += issueBytes * 32
	limit := uint64(metadataWorkBytes())
	if waves == 0 || waves > limit/(64<<10) ||
		recipients > (limit/waves-(64<<10))/fixed {
		return ErrMetadataWorkBudget
	}
	return r.owner.reserve(ctx, waves*(recipients*fixed+64<<10))
}

// mutateBoundedIssueDiscussion owns the installed metadata and all preimages.
// The native top-level path ends its read snapshot before callback
// and revalidates the complete dependency set in a short write transaction.
// Every attempted callback remains charged through the containing response:
// captured result pointers cannot be proven reset when an attempt retries.
func (s *SQLiteStore) mutateBoundedIssueDiscussion(ctx context.Context, workspace, eventType string, payload any, mutate func(*domain.Bootstrap) (string, error)) error {
	discussion, discussionOnly := ctx.Value(discussionMutationKey{}).(discussionMutation)
	creation := issueCommentCreation(ctx)
	ids, _ := ctx.Value(issueRecordMutationContext{}).([]string)
	if !s.BoundedMetadataEnabled() || !discussionOnly || !boundedIssueDiscussionEvent(eventType) ||
		len(ids) != 1 || ids[0] == "" || mutate == nil || issueRenumbering(ctx) {
		return fmt.Errorf("%w: unsupported bounded issue discussion %s", ErrBoundedMetadataCoverage, eventType)
	}
	if !metadataOutputOwnerPresent(ctx) {
		return ErrBoundedMetadataCoverage
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx = metadataLogicalUnpinnedContext(ctx)
	ctx = context.WithValue(ctx, metadataWorkLeaseKey{}, nil)
	if eventType == "comment.thread_subscription" {
		ctx = context.WithValue(ctx, discussionThreadTargetKey{}, ids[0])
	}
	var err error
	// Catch-up runs between attempts, when the callback's timestamp
	// operation has already been unbound from its work lease.
	refreshCtx := ctx
	ctx, finishTimestampInputs, err := s.startMetadataTimestampInputs(ctx)
	if err != nil {
		return err
	}
	defer finishTimestampInputs()
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	var event domain.DomainEvent
	var unanswered *sqlTx
	var realtime json.RawMessage
	var creationWorkspaceID, creationViewerID, refreshEpoch string
	refreshCreation := creation != nil && eventType == "comment.created" && s.metadataResidency.requireCoverage
	policy, guarded := ctx.Value(commentCreationPolicyKey{}).(commentCreationPolicy)
	session, _ := ctx.Value(nativeCommentSessionKey{}).(string)
	merge, _ := ctx.Value(nativeCommentNotifyKey{}).(nativeCommentNotify)
	native := refreshCreation && guarded && session != ""
	snapshot := native
	metadataWritten := false
	traceStart(ctx, "issue")
	apply := func(ctx context.Context, stopWorkRetry func()) error {
		// Give each timestamp operation its own live lease. Unbind below
		// before releasing it, and hold neither across a conflict refresh.
		if ctx.Value(metadataTimestampOperationKey{}) != nil {
			var release func()
			var err error
			ctx, release, err = s.tryAdmitAdditionalMetadataWork(ctx, metadataTimestampInputBytes)
			if err != nil {
				return err
			}
			defer release()
		}
		unlock := func() {}
		if !snapshot {
			if err := s.writeMu.LockContext(ctx); err != nil {
				return err
			}
			unlock = sync.OnceFunc(func() {
				traceUnlocked(ctx)
				s.writeMu.Unlock()
			})
			defer unlock()
			traceLocked(ctx)
		}
		if _, found := s.storedWorkspace(workspace); !found {
			return fmt.Errorf("workspace not found")
		}
		unbindTimestampInputs, err := s.bindMetadataTimestampInputs(ctx)
		if err != nil {
			return err
		}
		defer unbindTimestampInputs()
		attempt := &boundedDiscussionAttempt{owner: &ResourceRead{store: s}}
		transferred := false
		defer func() {
			if !transferred {
				attempt.Close()
			}
		}()
		if err := attempt.owner.reserve(ctx, 128<<10); err != nil {
			return err
		}
		source, err := s.retainMetadataLogicalSource(ctx, workspace)
		if err != nil {
			return err
		}
		attempt.owner.source = source
		var data domain.Bootstrap
		attempt.data = &data
		workspaceField, _, _ := metadataLogicalField("workspace")
		value, err := attempt.owner.projectNode(ctx, source.fields[workspaceField], "ID", "URLKey")
		if err != nil {
			return err
		}
		data.Workspace = value.Interface().(domain.Workspace)
		viewerField, _, _ := metadataLogicalField("viewer")
		value, err = attempt.owner.node(ctx, source.fields[viewerField], false)
		if err != nil {
			return err
		}
		data.Viewer = value.Interface().(domain.User)
		roleField, _, _ := metadataLogicalField("viewerRole")
		value, err = attempt.owner.node(ctx, source.fields[roleField], false)
		if err != nil {
			return err
		}
		data.ViewerRole = value.String()
		nativeViewer, nativeRole := data.Viewer, data.ViewerRole
		if actor, ok := actorFromContext(ctx); ok {
			if err := attempt.reserveValue(ctx, actor); err != nil {
				return err
			}
			if actor.Via != nil {
				if err := attempt.reserveValue(ctx, actor.Via); err != nil {
					return err
				}
			}
			// Deletions read the role under a shared membership lock below.
			if eventType != "comment.deleted" {
				data.Viewer = mutationInputActor(actor)
				access := &DocumentRead{owner: attempt.owner}
				if err := access.documentProjectionRows(ctx, []string{"role", "status"},
					`FROM workspace_memberships WHERE workspace_id=? AND user_id=?`, data.Workspace.ID, actor.ID); err != nil {
					return PreWriteDatabaseError(err)
				}
				role, err := s.mutationWorkspaceRole(ctx, data.Workspace.ID, actor.ID)
				if err != nil {
					if refreshCreation && errors.Is(err, ErrAuthForbidden) {
						countCommentRefusal("membership")
					}
					return err
				}
				data.ViewerRole = role
			}
		}
		traceLoadMark(ctx, "actor")
		options := s.recordTxOptions()
		if snapshot {
			options = s.preparationOptions()
		}
		tx, err := s.db.BeginTx(ctx, options)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if !snapshot && creation != nil {
			if err := tx.reserveInboxRetry(ctx); err != nil {
				return err
			}
		}
		var baseStamp copyStamp
		var version int64
		var epoch string
		var window *commentWindow
		if options == sqlitePreparation {
			if err := attempt.owner.reserve(ctx, 256<<10); err != nil {
				return err
			}
			window = &commentWindow{start: commentCursor{head: -1}}
			if policy.journal.source.Value() == source && policy.journal.stamp == source.Stamp() && !source.behind.Load() {
				window.start = policy.journal
			}
			baseStamp, epoch, version, err = s.sqliteCommentBase(ctx, tx, workspace, ids[0], nil, window)
		} else {
			baseStamp, err = tx.smallRecordBase(ctx, workspace, s.metadataResidency.requireCoverage)
		}
		if err != nil {
			return err
		}
		if data.Workspace.ID != baseStamp.workspaceID {
			return ErrResourceAccessChanged
		}
		if refreshCreation {
			if guarded && (s != policy.store || workspace != policy.workspace || baseStamp.workspaceID != policy.workspaceID ||
				data.Viewer.ID != policy.viewer || ids[0] != policy.issue || policy.epoch == "") {
				countCommentRefusal("binding")
				return issuePointPolicyChanged(false)
			}
			if creationWorkspaceID == "" {
				creationWorkspaceID, creationViewerID = baseStamp.workspaceID, data.Viewer.ID
			} else if creationWorkspaceID != baseStamp.workspaceID || creationViewerID != data.Viewer.ID {
				return ErrResourceAccessChanged
			}
			stale := source.lacksCommit(baseStamp) || (snapshot || refreshEpoch != "") && source.Stamp() != baseStamp
			// Checking a project key requires the issue in this same snapshot.
			if stale && (window == nil || window.start.head < 0 || source.behind.Load()) {
				// Retry with a fresh copy before locking the issue or calling the callback.
				if guarded {
					refreshEpoch = policy.epoch
				} else if refreshEpoch == "" {
					refreshEpoch, err = readAuthzEpoch(ctx, tx, baseStamp.workspaceID)
					if err != nil {
						return beforeCommitReadError(ctx, err)
					}
				}
				return errMutationCopyStale
			}
		}
		var sessionDeadline time.Time
		if native && !snapshot {
			if sessionDeadline, err = s.lockCommentSession(ctx, tx, workspace, session, policy.viewer); err != nil {
				return err
			}
		}
		thread := &discussionWriteInputs{
			boundedDiscussionAttempt: attempt,
			small:                    newSmallRecordAttempt(s, tx, attempt.owner, workspace, baseStamp, source),
			write:                    &DiscussionWrite{IssueID: ids[0], CommentID: discussion.CommentID},
			event:                    eventType,
		}
		if edit := discussion.Edit; eventType == "comment.updated" && edit != nil {
			thread.write.Text, thread.write.BodyData = edit.Text, edit.BodyData
			thread.write.MentionsOnly, thread.write.BuildSummary = edit.MentionsOnly, edit.BuildSummary
			thread.plainEdit = edit.PlainEdit
		}
		if eventType == "comment.deleted" {
			if actor, ok := actorFromContext(ctx); ok {
				if err := thread.small.loadActorRole(ctx, &data, actor); err != nil {
					return err
				}
			}
		}
		if !snapshot && tx.dialect != "sqlite" && thread.editsSubscriptions() {
			// Follow the session writer's thread selection before taking the issue.
			// Inline and first subscriptions instead need the root itself.
			backed := func() (bool, error) {
				return metadataFieldRecordBacked(ctx, tx, workspace, "threadSubscriptions", reflect.TypeFor[[]domain.ThreadSubscription]())
			}
			split, err := backed()
			if err != nil {
				return err
			}
			if !split {
				if err := lockRows(ctx, tx, "SELECT workspace_id FROM workspace_states WHERE workspace_key=? FOR UPDATE", workspace); err != nil {
					return err
				}
				if split, err = backed(); err != nil {
					return err
				}
			}
			if split {
				thread.split = map[string]bool{"threadSubscriptions": true}
				if _, err := thread.lockSubscriptions(ctx); err != nil {
					return err
				}
			}
		}
		attempt.rows = s.newIssueMutationRows(tx, workspace)
		records, err := attempt.rows.load(ctx, ids, !snapshot)
		if err != nil {
			return err
		}
		expectedEpoch := refreshEpoch
		if refreshCreation && guarded {
			expectedEpoch = policy.epoch
		}
		if expectedEpoch != "" {
			if options == sqlitePreparation {
				err = s.compareCommentEpoch(ctx, tx, creationWorkspaceID, expectedEpoch, epoch, false, !policy.credential)
			} else {
				err = s.checkCommentEpoch(ctx, tx, creationWorkspaceID, expectedEpoch, false, guarded && !policy.credential)
			}
			if err != nil {
				return err
			}
		}
		if snapshot {
			record, ok := records[ids[0]]
			if !ok {
				// Confirm absence under the regular writer's issue lock and
				// let the callback report the missing target.
				return errCommentAudienceChanged
			}
			if record.issue.ID != ids[0] {
				countCommentRefusal("target")
				return issuePointPolicyChanged(false)
			}
			if merge == nil && !commentOnlyActor(record.issue, data.Viewer.ID) {
				return errCommentAudienceChanged
			}
			if window != nil {
				if record.issue.Project != nil {
					window.project = record.issue.Project.ID
				}
				if source.behind.Load() || source.Stamp() != baseStamp && !window.covers(baseStamp, policy, epoch) {
					refreshEpoch = policy.epoch
					return errMutationCopyStale
				}
				// The next range starts at the preparation snapshot, including
				// when that snapshot established a new source's first exact pair.
				if source.Stamp() != baseStamp {
					window.live = baseStamp
				}
				window.start = commentCursor{stamp: baseStamp, head: window.head}
				window.rows = nil
			} else {
				version, err = commentIssueVersion(ctx, tx, workspace, ids[0])
				if err != nil {
					return err
				}
			}
			if version <= 0 {
				return ErrRecordJournalCoverage
			}
		}
		if err := attempt.owner.reserve(ctx, uint64(len(records))*4096+64<<10); err != nil {
			return err
		}
		data.Issues = make([]domain.Issue, 0, len(records))
		stored := make(map[string][]byte, len(records))
		for id, record := range records {
			data.Issues = append(data.Issues, record.issue)
			stored[id] = record.raw
		}
		traceLoadMark(ctx, "issue")
		// Generic callbacks without an edit declaration can still merge
		// arbitrary inbox rows. REST edits and resolutions have known inputs.
		scoped := !thread.notifies() || thread.mentionsOnly() || eventType == "comment.resolved" || eventType == "comment.unresolved"
		var audience map[string]bool
		if scoped {
			if err := source.Retain(); err != nil {
				return err
			}
			attempt.inputs = &issueHotInputs{store: s, source: source}
			data.Comments = map[string][]domain.Comment{}
			audience = map[string]bool{}
			if err := thread.loadThread(ctx, thread.write.Text, thread.addRecipient(ctx, audience)); err != nil {
				return err
			}
			delete(audience, data.Viewer.ID)
			if thread.ordinals != nil {
				ctx = context.WithValue(ctx, discussionThreadOrdinalsKey{}, thread.ordinals)
			}
		} else {
			data.Comments, err = attempt.rows.loadDiscussionComment(ctx, ids[0], discussion.CommentID)
			if err != nil {
				return err
			}
		}
		commentCount := len(data.Comments[ids[0]])
		data.Activities = map[string][]domain.ActivityEvent{}
		traceLoadMark(ctx, "discussion")
		if creation != nil {
			if err := source.Retain(); err != nil {
				return err
			}
			attempt.inputs = &issueHotInputs{store: s, source: source}
			recipients, err := s.loadCommentCreationInputs(ctx, tx, attempt.inputs, &data, workspace, ids[0], creation)
			if err != nil {
				return err
			}
			delete(recipients, data.Viewer.ID)
			audience = recipients
			traceLoadMark(ctx, "metadata_inputs")
		}
		multi := snapshot && len(audience) > 0
		if snapshot && (audience == nil || len(audience) > 500 || multi && merge == nil || commentCount != 0 || len(data.ThreadSubscriptions) != 0) {
			return errCommentAudienceChanged
		}
		if multi {
			if err := selectCommentHistory(ctx, tx, workspace, ids[0], nil, nil); err != nil {
				return err
			}
		}
		// Keep the exact preimages in case a delivery worker updates a notification.
		fallback := !snapshot && merge != nil
		var preimages [][]byte
		var groups, channels int
		if !snapshot && thread.notifies() {
			tx.beginIssueInbox()
		}
		if !multi && (!scoped || len(audience) > 0) {
			start := len(attempt.rows.discussion.raw)
			notifications, err := attempt.rows.activeDiscussionNotifications(ctx, ids[0], audience)
			if err != nil {
				return err
			}
			data.Notifications = []domain.Notification{}
			for _, items := range notifications {
				if err := attempt.owner.reserve(ctx, uint64(len(items))*uint64(reflect.TypeFor[domain.Notification]().Size())*2+4096); err != nil {
					return err
				}
				data.Notifications = append(data.Notifications, items...)
			}
			data.NotificationDeliveries, err = attempt.rows.issueNotificationDeliveries(ctx, data.Notifications)
			if err != nil {
				return err
			}
			if fallback {
				preimages = attempt.rows.discussion.raw[start:]
				groups, channels = len(data.Notifications), len(data.NotificationDeliveries)
			} else {
				if err := attempt.owner.reserve(ctx, uint64(len(data.NotificationDeliveries))*512+4096); err != nil {
					return err
				}
			}
			traceLoadMark(ctx, "notification_records")
		}
		if scoped {
			if err := thread.loadReferences(ctx, audience); err != nil {
				return err
			}
			traceLoadMark(ctx, "metadata_inputs")
		} else if creation == nil {
			attempt.inputs, err = s.loadIssueDiscussionInputs(ctx, workspace, &data)
			if err != nil {
				return err
			}
			traceLoadMark(ctx, "metadata_inputs")
		}
		metadataBefore := domain.Bootstrap{Workspace: data.Workspace, Viewer: nativeViewer, ViewerRole: nativeRole, ThreadSubscriptions: data.ThreadSubscriptions}
		if err := attempt.reserveValue(ctx, metadataBefore); err != nil {
			return err
		}
		metadataBefore = cloneBootstrap(metadataBefore)
		refreshDisplayReferences(&data)
		refreshIssueReferences(&data)
		traceLoadMark(ctx, "references")
		if snapshot {
			// No editor or notification lookup is reachable for this input.
			if err := tx.Rollback(); err != nil {
				return err
			}
		} else {
			var target domain.Issue
			if len(data.Issues) != 0 {
				target = data.Issues[0]
			}
			attempt.lookups, err = newIssueEditorLookups(ctx, attempt.inputs, tx, workspace, data.Workspace.ID, target)
			if err != nil {
				return err
			}
			data.FormerMembers, data.IssueReaders = attempt.lookups.formerMembers, attempt.lookups.issueReaders
			data.CollaborationUpdates = attempt.lookups.collaborationUpdates
		}
		// Match the discussion writer's read-only parent inputs. Only the
		// target belongs to the set of records persisted after the callback.
		ancestorCount := 0
		if issueAncestorInputs(ctx) && len(data.Issues) > 0 && data.Issues[0].ParentID != nil {
			target := data.Issues[0]
			chain, err := loadIssueAncestorChain(target, func(id string) (storedIssueRecord, bool, error) {
				parents, err := attempt.rows.load(ctx, []string{id}, false)
				parent, found := parents[id]
				return parent, found, err
			})
			if err != nil {
				return err
			}
			ancestorCount = len(chain)
			for _, parent := range chain {
				data.Issues = append(data.Issues, parent.issue)
			}
		}
		if err := thread.reserveDiscussionCallback(ctx, payload); err != nil {
			return err
		}
		metadataInput := collectionMetadata(data)
		inputCost, err := metadataAggregateNativeCost(ctx, reflect.ValueOf(metadataInput), 0)
		if err != nil {
			return err
		}
		if inputCost > uint64(metadataWorkBytes())/2 {
			return ErrMetadataWorkBudget
		}
		if err := attempt.owner.reserve(ctx, inputCost*2); err != nil {
			return err
		}
		metadataInput = cloneBootstrap(metadataInput)
		traceLoadMark(ctx, "callback_inputs")
		traceMark(ctx, "load")
		if !registerMetadataOutputClose(ctx, attempt.Close) {
			return ErrBoundedMetadataCoverage
		}
		transferred = true
		stopWorkRetry()
		aggregate, callbackErr := tx.mutateWithIssueInbox(&data, mutate)
		if callbackErr == nil && fallback {
			if err := attempt.lockFallbackPreimages(ctx, tx, workspace, ids[0], preimages, groups, channels); err != nil {
				return err
			}
			merge(&data)
		}
		data.FormerMembers, data.IssueReaders, data.CollaborationUpdates = nil, nil, nil
		if attempt.lookups != nil {
			if err := attempt.lookups.check(); err != nil {
				return err
			}
		}
		traceMark(ctx, "mutate")
		if callbackErr != nil {
			return callbackErr
		}
		if err := validateDiscussionThreadEdits(metadataInput.ThreadSubscriptions, data.ThreadSubscriptions, ids[0]); err != nil {
			return err
		}
		if creation != nil && !reflect.DeepEqual(metadataInput.ThreadSubscriptions, data.ThreadSubscriptions) {
			return fmt.Errorf("%w: comment creation changed thread subscriptions", ErrBoundedMetadataCoverage)
		}
		for _, field := range changedMetadataFields(metadataInput, collectionMetadata(data)) {
			if field.name != "threadSubscriptions" {
				return fmt.Errorf("%w: discussion callback changed metadata %s", ErrBoundedMetadataCoverage, field.name)
			}
		}
		if len(data.Issues) != len(records)+ancestorCount {
			return fmt.Errorf("%w: discussion callback changed its issue scope", ErrBoundedMetadataCoverage)
		}
		data.Issues = data.Issues[:len(records)]
		for _, issue := range data.Issues {
			if _, found := stored[issue.ID]; !found {
				return fmt.Errorf("%w: discussion callback replaced its issue", ErrBoundedMetadataCoverage)
			}
		}
		if err := attempt.reserveContent(ctx, data, payload); err != nil {
			return err
		}
		commentID := discussion.CommentID
		if creation == nil {
			if _, err := s.writeIssueRecordBatch(ctx, tx, workspace, data.Issues, data, stored); err != nil {
				return err
			}
		} else {
			if err := keepCreatedComment(&data, ids[0], commentCount); err != nil {
				return err
			}
			commentID = ""
		}
		if snapshot {
			if len(data.Notifications) != 0 || len(data.NotificationDeliveries) != 0 || len(data.Activities) != 1 ||
				len(data.Activities[ids[0]]) != 1 || data.Comments[ids[0]][0].ParentID != nil {
				return ErrBoundedMetadataCoverage
			}
			tx, err = s.db.BeginTx(ctx, s.recordTxOptions())
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if err := tx.reserveInboxRetry(ctx); err != nil {
				return err
			}
			if sessionDeadline, err = s.lockCommentSession(ctx, tx, workspace, session, policy.viewer); err != nil {
				return err
			}
			if err := s.lockCommentIssue(ctx, tx, policy, baseStamp, version, stored[ids[0]], window); err != nil {
				if errors.Is(err, errMutationCopyStale) {
					refreshEpoch = policy.epoch
				}
				return err
			}
		}
		if multi {
			if err := attempt.mergeNativeNotifications(ctx, tx, workspace, ids[0], audience, merge); err != nil {
				return err
			}
		} else if fallback {
			if err := attempt.persistNativeNotifications(ctx, tx, workspace, ids[0], groups, channels, nil, true); err != nil {
				return err
			}
		} else if eventType != "comment.thread_subscription" {
			// Subscription callbacks receive parent headers only. Their
			// changes belong to the metadata publication below.
			if err := persistDiscussion(ctx, tx, workspace, ids[0], commentID, data); err != nil {
				return err
			}
			if tx.issueInbox != nil {
				if err := tx.writeIssueInbox(ctx, workspace, data); err != nil {
					return err
				}
			}
		}
		data.Viewer, data.ViewerRole = nativeViewer, nativeRole
		metadataNext := domain.Bootstrap{Workspace: data.Workspace, Viewer: nativeViewer, ViewerRole: nativeRole, ThreadSubscriptions: data.ThreadSubscriptions}
		diff := &ResourceRead{store: s}
		scope, err := boundedDiscussionMetadataScope(ctx, diff, metadataBefore, metadataNext)
		diff.Close()
		if err != nil && discussionNeedsOrdinalScope(metadataBefore, metadataNext, ids[0], scope, err) {
			ctx = context.WithValue(ctx, discussionThreadTargetKey{}, ids[0])
			scope, err = MetadataRecordScope{}, nil
		}
		if err != nil {
			return err
		}
		eventSource := attempt.inputs.source
		inputsChecked := window != nil && window.live.workspaceID != ""
		if inputsChecked {
			baseStamp = window.live
		}
		exact := eventSource.Stamp() == baseStamp
		var publication *metadataLogicalPublication
		var afterCommit func() error
		if creation != nil && eventType == "comment.created" && workspace != "" && baseStamp.workspaceID != "" &&
			(exact || inputsChecked) && baseStamp.revision >= 0 && !eventSource.behind.Load() && !tx.metadataWritten &&
			len(metadataRecordFields(scope)) == 0 && len(changedMetadataFields(metadataBefore, metadataNext)) == 0 {
			// A checked range proves only the comment inputs. Guard the
			// writer's live revision without publishing the retained image.
			tx.captureMetadataCommitStampFrom(workspace, baseStamp)
			// Release only after SQL commit, before event numbering and
			// notification signals. Failed attempts unlock on return.
			afterCommit = func() error {
				unlock()
				return nil
			}
		} else {
			if snapshot {
				if !exact || eventSource.behind.Load() {
					refreshEpoch = policy.epoch
					return errMutationCopyStale
				}
				return ErrBoundedMetadataCoverage
			}
			publication, err = s.persistDiscussionMetadata(ctx, tx, workspace, eventSource, metadataBefore, metadataNext, scope, baseStamp, exact)
			if err != nil {
				return err
			}
			defer publication.Close()
			eventSource = publication.candidate
		}
		if err := attempt.reserveValue(ctx, payload); err != nil {
			return err
		}
		payloadRaw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		event = domain.DomainEvent{ID: idgen.New("evt_"), Type: eventType, AggregateID: aggregate, Payload: payloadRaw, CreatedAt: time.Now().UTC()}
		eventImage := metadataAggregateImage{Source: eventSource, transient: &data}
		if len(data.Comments) > 1 || len(data.Activities) > 1 {
			// For several resource buckets, keep the framed map's iteration
			// order when looking for the legacy aggregate winner.
			eventImage.Source, err = boundedDiscussionEventSource(ctx, eventSource, data)
			if err != nil {
				return err
			}
			defer eventImage.Source.Release()
			eventImage.transient = nil
		}
		eventPublication, err := s.prepareMetadataAggregatePublication(ctx, metadataAggregateImage{Source: attempt.inputs.source},
			eventImage, eventAggregateRef(eventType, aggregate), false, payloadRaw, eventType)
		if err != nil {
			return err
		}
		attempt.owner.release = append(attempt.owner.release, eventPublication.Close)
		realtime = eventPublication.RealtimePayload
		// The epoch is the last row lock, after the issue, its content and
		// the metadata: other writers hold those when they lock or move it.
		if expectedEpoch != "" {
			if err := s.checkCommentEpoch(ctx, tx, creationWorkspaceID, expectedEpoch, true, guarded && !policy.credential); err != nil {
				return err
			}
		}
		if _, err := insertDomainEvent(ctx, tx, domainEventRow{ID: event.ID, Type: event.Type, AggregateID: aggregate,
			Payload: payloadRaw, CreatedAt: event.CreatedAt.Format(time.RFC3339Nano), WorkspaceID: data.Workspace.ID, WorkspaceKey: workspace}); err != nil {
			return err
		}
		if native && !time.Now().Before(sessionDeadline) {
			countCommentRefusal("session")
			return ErrAuthForbidden
		}
		if err := tx.commit(afterCommit); err != nil {
			if errors.Is(err, ErrCommitOutcomeUnknown) {
				unanswered = tx
			}
			return err
		}
		if capture := tx.metadataCommitStamps[workspace]; inputsChecked && capture != nil &&
			eventSource == source && !tx.metadataWritten && publication == nil {
			if stamp, ok := capture.result(); ok && stamp == baseStamp {
				event.CommentRange = &domain.CommentReceiverRange{
					EventID: event.ID, WorkspaceID: stamp.workspaceID,
					From: source.Stamp().revision, Through: stamp.revision,
				}
			}
		}
		if publication != nil {
			if err := publication.Install(); err != nil {
				return err
			}
		}
		traceMark(ctx, "persist")
		metadataWritten = tx.metadataWritten
		return nil
	}
	refresh := s.refreshConflictedLogicalMetadata(refreshCtx, workspace)
	remaining := fullMutationAttempts
	retry, _ := ctx.Value(nativeCommentRetryKey{}).(*NativeCommentRetry)
	if retry != nil {
		if !snapshot || merge == nil || retry.remaining <= 0 || retry.remaining >= remaining {
			return ErrAuthForbidden
		}
		remaining = retry.remaining
	}
	err = mutationAttempts(ctx, remaining, func(ctx context.Context) error {
		remaining--
		err := s.retryMetadataWriteWork(ctx, apply)
		if snapshot && errors.Is(err, errCommentAudienceChanged) {
			// A late overflow can follow the replayable callback. Its
			// transaction is rolled back before the original writer runs.
			// Only the successful attempt publishes or escapes the request.
			snapshot = false
			err = s.retryMetadataWriteWork(ctx, apply)
		}
		// Only the epoch checks return this exact error, and each rolls its
		// transaction back. Do not replay a denial or an ambiguous commit.
		if err == errCommentEpochChanged && native && merge != nil && retry == nil && remaining > 0 {
			return &NativeCommentRetry{remaining: remaining}
		}
		return err
	}, func(conflict error) error {
		if refreshEpoch == "" || !errors.Is(conflict, errMutationCopyStale) {
			return refresh(conflict)
		}
		return PreWriteDatabaseError(s.refreshDiscussionCreation(refreshCtx, workspace))
	})
	if metadataWritten {
		s.dropMetadataCache(ctx, workspace)
	}
	if unanswered != nil {
		s.recoverDiscussionEvent(ctx, unanswered, workspace, event, realtime)
		return err
	}
	if err != nil {
		if creation != nil && sqliteBusy(err) && !MayHaveCommitted(err) {
			return errors.Join(ErrDatabaseWriteBusy, err)
		}
		if errors.Is(err, ErrNoMutation) {
			return nil
		}
		return err
	}
	s.publishMutation(ctx, workspace, event, realtime)
	traceMark(ctx, "publish")
	return nil
}

// Check the attempted event outside the request snapshot and write lock.
// A committed event may still be waiting for its sequence.
func (s *SQLiteStore) recoverDiscussionEvent(ctx context.Context, tx *sqlTx, workspace string, event domain.DomainEvent, realtime json.RawMessage) {
	check, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	check = context.WithValue(check, workspaceReadKey{}, nil)
	var found int
	if s.db.QueryRowContext(s.db.withCriticalReads(check), "SELECT 1 FROM domain_events WHERE id=?", event.ID).Scan(&found) == nil {
		tx.sequenceCommittedEvents()
		s.publishMutation(ctx, workspace, event, realtime)
	}
}

// Both authorization and mutation retry from a fresh SQL snapshot after
// an install race. Share the writer build slot and propagate other errors.
func (s *SQLiteStore) refreshDiscussionCreation(ctx context.Context, workspace string) error {
	err := s.refreshCoordinatedSourceWithRetry(ctx, workspace, true)
	if err == nil || errors.Is(err, errResidentReloadRace) || ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func boundedDiscussionMetadataScope(ctx context.Context, owner *ResourceRead, before, next domain.Bootstrap) (MetadataRecordScope, error) {
	changes, _, err := scaleRecordChanges(ctx, owner, before, next)
	if err != nil {
		return MetadataRecordScope{}, err
	}
	scope := MetadataRecordScope{}
	for _, change := range changes {
		if change.field != "threadSubscriptions" {
			return scope, fmt.Errorf("%w: unsupported discussion metadata edit", ErrBoundedMetadataCoverage)
		}
		scope.Write = append(scope.Write, RecordKey{Kind: change.field, ID: change.key})
	}
	add := func(id string) {
		key := RecordKey{Kind: "threadSubscriptions", ID: id}
		if !slices.Contains(scope.Write, key) {
			scope.Write = append(scope.Write, key)
		}
	}
	if len(next.ThreadSubscriptions) < len(before.ThreadSubscriptions) {
		kept := 0
		for _, subscription := range before.ThreadSubscriptions {
			if kept < len(next.ThreadSubscriptions) && reflect.DeepEqual(subscription, next.ThreadSubscriptions[kept]) {
				kept++
			} else {
				add(subscription.ID)
			}
		}
	} else {
		for index, subscription := range next.ThreadSubscriptions {
			if index >= len(before.ThreadSubscriptions) || !reflect.DeepEqual(subscription, before.ThreadSubscriptions[index]) {
				add(subscription.ID)
			}
		}
	}
	if err := validateMetadataRecordScope(scope); err != nil {
		return scope, err
	}
	return scope, nil
}

func validateDiscussionThreadEdits(before, next []domain.ThreadSubscription, issueID string) error {
	if len(next) < len(before) {
		kept := 0
		for _, subscription := range before {
			if kept < len(next) && reflect.DeepEqual(subscription, next[kept]) {
				kept++
			}
		}
		if kept == len(next) {
			return nil
		}
		return fmt.Errorf("%w: thread deletion changed a surviving subscription", ErrBoundedMetadataCoverage)
	}
	for index, subscription := range next {
		if index < len(before) && reflect.DeepEqual(subscription, before[index]) {
			continue
		}
		if subscription.IssueID != issueID || subscription.State != "subscribed" && subscription.State != "muted" {
			return fmt.Errorf("%w: unsupported thread subscription", ErrBoundedMetadataCoverage)
		}
		if index < len(before) {
			original := before[index]
			original.State, original.UpdatedAt = subscription.State, subscription.UpdatedAt
			if !reflect.DeepEqual(original, subscription) {
				return fmt.Errorf("%w: thread edit changed subscription identity", ErrBoundedMetadataCoverage)
			}
		}
	}
	return nil
}

func boundedDiscussionEventSource(ctx context.Context, source *metadataLogicalSource, data domain.Bootstrap) (*metadataLogicalSource, error) {
	value := reflect.ValueOf(data)
	return source.Transform(ctx, func(name string, original metadataLogicalNode) (metadataAggregateNode, bool, error) {
		switch name {
		case "issues", "comments", "activities", "notifications", "notificationDeliveries":
			index, _, _ := metadataLogicalField(name)
			return metadataAggregateNativeNode{value.Field(index)}, true, nil
		default:
			return metadataAggregateStoredNode{original}, false, nil
		}
	})
}
