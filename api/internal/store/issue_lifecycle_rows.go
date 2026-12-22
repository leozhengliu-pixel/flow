package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// ErrIssueRestoreNeedsFullWrite is returned during discovery only, before
// any callback or write. The original scoped restore uses a full workspace
// mutation above maxScopedIssues and must be authorized on that path.
var ErrIssueRestoreNeedsFullWrite = errors.New("issue restore requires a full workspace write")

func (s *SQLiteStore) writeIssueLifecycleRows(ctx context.Context, workspace, event string, payload any, deletion *issueDeleteImage, mutate func(*domain.Bootstrap) (string, error)) error {
	grant := issueLifecycleWrite(ctx, event)
	id := mutationAggregateID(ctx)
	if grant == nil || id == "" || !metadataOutputOwnerPresent(ctx) {
		return ErrBoundedMetadataCoverage
	}
	restore := event == "trash.restored"
	relation := event == "issue.relation_added" || event == "issue.relation_removed"
	subscription := event == "subscription.added" || event == "subscription.removed"
	fields := []string{"users", "teams", "teamSettings", "teamParents", "states", "labels", "projects", "members", "teamMembers"}
	var edits []string
	switch {
	case deletion != nil, restore:
		edits = (&issueDeleteImage{}).extraFields()
		fields = append(fields, edits...)
		if restore {
			fields = append(fields, "cycles", "favoriteFolders")
		}
	case subscription:
		edits = []string{"subscriptions"}
		fields = nil
	case relation:
		fields = nil
	default:
		return ErrBoundedMetadataCoverage
	}
	ctx = withIssueRecordWriteAdmission(context.WithValue(metadataLogicalUnpinnedContext(ctx), metadataWorkLeaseKey{}, nil), s)
	ctx, finish, err := s.startMetadataTimestampInputs(ctx)
	if err != nil {
		return err
	}
	defer finish()
	var committed domain.DomainEvent
	var realtime json.RawMessage
	var changed []string
	err = mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) (result error) {
		var tx *sqlTx
		defer func() { result = issueLifecycleAttemptError(ctx, tx, result) }()
		unbind, err := s.bindMetadataTimestampInputs(ctx)
		if err != nil {
			return err
		}
		defer unbind()
		a := &scopedImageAttempt{owner: &ResourceRead{store: s}}
		transferred := false
		defer func() {
			if !transferred {
				a.Close()
			}
		}()
		if err := a.owner.reserve(ctx, 128<<10); err != nil {
			return err
		}
		var selection any = id
		if deletion != nil {
			selection = deletion
		}
		live, err := s.issueLifecycleSnapshot(ctx, a.owner, workspace, grant, fields, selection)
		if err != nil {
			return err
		}
		if live.plan != nil {
			ctx = context.WithValue(ctx, issueLockPlanKey{}, live.plan)
		}
		source := a.owner.source
		if err := portfolioReadFields(ctx, a.owner, source, &a.data, "workspace"); err != nil {
			return err
		}
		scope := MutationScope{IssueIDs: []string{id}}
		if restore {
			if err := portfolioReadFields(ctx, a.owner, source, &a.data, "trash"); err != nil {
				return err
			}
			request, ok := mutationScopeFromContext(ctx)
			if !ok || request.Resolve == nil {
				return ErrBoundedMetadataCoverage
			}
			for _, entry := range a.data.Trash {
				if entry.ID == id && entry.ResourceType != "issue" {
					return ErrAuthForbidden
				}
			}
			scope = request.Resolve(a.data)
			if len(scope.IssueIDs) > maxScopedIssues {
				return ErrIssueRestoreNeedsFullWrite
			}
		}
		tx, err = s.db.BeginTx(ctx, s.recordTxOptions())
		if err != nil {
			return err
		}
		defer tx.Rollback()
		references := payload
		if restore {
			references = issueRestoreReferences{entries: a.data.Trash, ids: scope.Resources}
		}
		if err := live.begin(ctx, tx, references, nil); err != nil {
			return err
		}
		var discover func(context.Context, *issueMutationRows) error
		if relation {
			discover = func(ctx context.Context, rows *issueMutationRows) error {
				preview := &scopedImageAttempt{owner: rows.owner, rows: rows}
				records, err := preview.issueRecords(ctx, scope.IssueIDs)
				if err != nil {
					return err
				}
				return loadLifecycleRelation(ctx, rows, records, id, event, payload)
			}
		}
		ctx, err = s.lockLifecycleIssues(ctx, tx, workspace, scope.IssueIDs, discover)
		if err != nil {
			return err
		}
		if restore && scope.CreateIssues {
			// Restores keep their old numbers. Lock the high-water mark
			// after their existing relatives and before content rows.
			if _, err := s.lockedNextIssueNumber(ctx, tx, workspace); err != nil {
				return err
			}
		}
		a.rows = s.newIssueMutationRows(tx, workspace)
		var records map[string]storedIssueRecord
		if deletion != nil {
			records, err = deletion.loadRecords(ctx, a, tx, workspace, scope, source)
		} else {
			records, err = a.issueRecords(ctx, scope.IssueIDs)
		}
		if err != nil {
			return err
		}
		var removesPermissions bool
		if deletion != nil {
			removesPermissions, err = deletion.lockPermissions(ctx, tx, workspace)
			if err != nil {
				return err
			}
		}
		if relation {
			if err := loadLifecycleRelation(ctx, a.rows, records, id, event, payload); err != nil {
				return err
			}
		}
		callbackFields := fields
		if subscription {
			if _, ok := records[id]; !ok && event == "subscription.added" {
				return ErrAuthForbidden
			}
			callbackFields = edits
		}
		if subscription || deletion != nil {
			// Subscription IDs are generated. Serialize by issue, then read
			// the links so duplicate PUTs and a concurrent delete see them.
			current := &ResourceRead{store: s}
			defer current.Close()
			parser, release, err := s.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
			if err != nil {
				return err
			}
			directory := s.lifecycleDirectory()
			if deletion != nil {
				directory.linked("subscriptions", "resourceId", deletion.deleting)
			} else {
				directory.match("subscriptions", s.jsonText("data", "resourceId")+"=? AND "+s.jsonText("data", "userId")+"=?", id, grant.actor)
			}
			err = s.issueLifecycleSource(directory.context(parser), current, tx, workspace, source.Stamp(), []string{"workspace", "viewer", "viewerRole", "subscriptions"})
			release()
			if err != nil {
				return err
			}
			i, _, _ := metadataLogicalField("subscriptions")
			source, err = source.Transform(ctx, func(name string, original metadataLogicalNode) (metadataAggregateNode, bool, error) {
				if name == "subscriptions" {
					return metadataAggregateStoredNode{current.source.fields[i]}, true, nil
				}
				return metadataAggregateStoredNode{original}, false, nil
			})
			if err != nil {
				return err
			}
			defer source.Release()
		}
		loaded, raw := map[string]domain.Issue{}, map[string][]byte{}
		if !subscription {
			for _, key := range sortedKeys(records) {
				row := records[key]
				loaded[key], raw[key] = row.issue, row.raw
				a.data.Issues = append(a.data.Issues, row.issue)
			}
		}
		keys := scopedResourceKeys(scope.Resources, loaded)
		deliveries := map[string]bool{}
		if deletion != nil || restore {
			a.content = s.newIssueChildContentRows(tx, workspace)
			content, err := a.content.loadMutationScope(ctx, keys)
			if err != nil {
				return err
			}
			a.data.Comments, a.data.Activities = content.Comments, content.Activities
			a.data.Notifications, a.data.NotificationDeliveries = content.Notifications, content.NotificationDeliveries
			for _, delivery := range content.NotificationDeliveries {
				deliveries[delivery.ID] = true
			}
		} else if relation {
			a.data.Activities = map[string][]domain.ActivityEvent{}
		}
		before, err := boundedDiscussionEventSource(ctx, source, a.data)
		if err != nil {
			return err
		}
		defer before.Release()
		display, err := s.refreshLegacyDisplayImage(ctx, before)
		if err != nil {
			return err
		}
		defer display.Release()
		if deletion != nil {
			a.data, err = deletion.inputs(ctx, a.owner, display)
			if err != nil {
				return err
			}
		} else if err := portfolioReadFields(ctx, a.owner, display, &a.data, callbackFields...); err != nil {
			return err
		}
		if !subscription {
			if err := portfolioReadFields(ctx, a.owner, display, &a.data, "issues", "comments", "activities", "notifications", "notificationDeliveries"); err != nil {
				return err
			}
		}
		a.data.Viewer, _ = actorFromContext(ctx)
		a.data.ViewerRole = live.role
		if err := reserveCycleScheduleClone(ctx, a.owner, a.data); err != nil {
			return err
		}
		a.before = cloneCallbackInput(a.data)
		if err := (&boundedDiscussionAttempt{owner: a.owner}).reserveCallback(ctx, a.data, payload); err != nil {
			return err
		}
		if !registerMetadataOutputClose(ctx, a.Close) {
			return ErrBoundedMetadataCoverage
		}
		aggregate, err := mutate(&a.data)
		if err != nil && !errors.Is(err, ErrNoMutation) {
			return err
		}
		// Issue inserts and deletes alone do not move the epoch. Restoring
		// links can change existing parents and document visibility, and a
		// permission insert or delete always changes policy.
		policy := restore || deletion != nil
		if deletion != nil && len(a.before.Issues) == 1 && len(a.data.Issues) == 0 {
			policy = removesPermissions || len(a.before.Issues[0].Permissions) != 0 || len(deletion.ordinals["documents"]) != 0
		}
		if restore && len(a.before.Issues) == 0 && len(a.data.Issues) == 1 {
			policy = len(a.data.Issues[0].Permissions) != 0 || !reflect.DeepEqual(a.before.Documents, a.data.Documents)
		}
		if relation {
			if err := validateScopedIssueRelationEvent(a.before, a.data, event); err != nil {
				return err
			}
			for i, issue := range a.before.Issues {
				if !reflect.DeepEqual(issue.ParentID, a.data.Issues[i].ParentID) {
					policy = true
				}
			}
		}
		if lockErr := live.lock(ctx, tx, a.data, policy); lockErr != nil {
			return lockErr
		}
		if err != nil {
			transferred = true
			return err
		}
		var target *metadataLogicalSource
		if deletion != nil {
			if err := deletion.validate(a.before, a.data); err != nil {
				return err
			}
			target, err = deletion.image(ctx, a.owner, display, a.before, a.data)
		} else {
			target, err = display.Transform(ctx, func(name string, original metadataLogicalNode) (metadataAggregateNode, bool, error) {
				if slices.Contains(edits, name) {
					i, _, _ := metadataLogicalField(name)
					value := reflect.ValueOf(a.data).Field(i)
					if !metadataValueEqual(reflect.ValueOf(a.before).Field(i), value) {
						return legacyMetadataWriteNative{base: original, value: value}, true, nil
					}
				}
				return metadataAggregateStoredNode{original}, false, nil
			})
		}
		if err != nil {
			return err
		}
		defer target.Release()
		var deleted []string
		if deletion != nil {
			deleted, err = deletion.persistDeleted(ctx, tx, workspace, loaded)
			if err != nil {
				return err
			}
		}
		writeCtx := context.WithValue(ctx, legacyContentWriteBudgetKey{}, s)
		if !subscription {
			data, err := a.persistenceInputs(ctx, target)
			if err != nil {
				return err
			}
			release, err := reserveIssueBatchContentEncoding(ctx, s, data)
			if err != nil {
				return err
			}
			defer release()
			if relation {
				changed, err = s.writeIssueRecordBatch(ctx, tx, workspace, data.Issues, data, raw)
				if err == nil {
					err = writeScopedIssueRelationContent(writeCtx, tx, workspace, data)
				}
			} else {
				for _, issue := range data.Issues {
					if _, ok := raw[issue.ID]; !ok && restore {
						raw[issue.ID] = nil
					}
				}
				changed, err = s.persistScopedRecords(writeCtx, tx, workspace, data, loaded, raw, restore, keys, deliveries)
			}
			if err != nil {
				return err
			}
			changed = append(changed, deleted...)
		}
		progress, err := s.prepareScopedIssueReactionProgress(ctx, target, a.before.Issues, a.data.Issues)
		if err != nil {
			return err
		}
		defer progress.Close()
		persistCtx := context.WithValue(ctx, legacyMetadataExtraFieldsKey{}, edits)
		merged, err := s.persistLegacyMetadataImageWithProgress(persistCtx, tx, workspace, source, target, progress)
		if err != nil {
			return err
		}
		defer merged.Release()
		post, err := boundedDiscussionEventSource(ctx, merged, a.data)
		if err != nil {
			return err
		}
		defer post.Release()
		payloadRaw, release, err := s.encodeMetadataMutationPayload(ctx, payload)
		if err != nil {
			return err
		}
		a.owner.release = append(a.owner.release, release)
		output, err := s.prepareMetadataAggregatePublication(ctx, metadataAggregateImage{Source: before}, metadataAggregateImage{Source: post},
			eventAggregateRef(event, aggregate), (subscription || restore) && s.webhookConfigured(), payloadRaw, event)
		if err != nil {
			return err
		}
		a.owner.release = append(a.owner.release, output.Close)
		committed = domain.DomainEvent{ID: idgen.New("evt_"), Type: event, AggregateID: aggregate, Payload: payloadRaw, PreviousValues: output.PreviousValues, CreatedAt: time.Now().UTC()}
		realtime = output.RealtimePayload
		previous, err := storedEventPreviousValuesOwned(ctx, a.owner, tx, workspace, event, aggregate, committed.PreviousValues)
		if err != nil {
			return err
		}
		point := newSmallRecordAttempt(s, tx, a.owner, workspace, source.Stamp(), source)
		if err := point.insertEvent(ctx, committed, previous); err != nil {
			return err
		}
		if err := live.commit(ctx, tx); err != nil {
			return err
		}
		transferred = true
		return nil
	}, nil)
	if errors.Is(err, ErrNoMutation) {
		return nil
	}
	if err != nil {
		return err
	}
	s.dropMetadataCache(ctx, workspace)
	if len(changed) != 0 {
		s.invalidateIssueRecords(ctx, workspace, changed)
	}
	s.publishMutation(ctx, workspace, committed, realtime)
	return nil
}

func loadLifecycleRelation(ctx context.Context, rows *issueMutationRows, records map[string]storedIssueRecord, id, event string, payload any) error {
	input := payload
	if event == "issue.relation_removed" {
		body, ok := payload.(map[string]string)
		if !ok || body["relationId"] == "" {
			return ErrBoundedMetadataCoverage
		}
		target := domain.RelationCreateInput{}
		for _, edge := range records[id].issue.Relations {
			if edge.ID == body["relationId"] {
				target.RelatedIssueID, target.Type = edge.RelatedIssueID, edge.Type
				break
			}
		}
		input = target
	}
	return loadScopedIssueRelationRows(ctx, rows, records, input)
}
