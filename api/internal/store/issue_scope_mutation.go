package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func scopedContent[T any](ctx context.Context, tx *sqlTx, workspace, kind string, ids []string) (map[string][]T, error) {
	clause, args := bindList("resource_id", ids)
	rows, err := tx.QueryContext(ctx, `SELECT resource_id,data FROM workspace_content_records WHERE workspace_key=? AND kind=? AND `+clause+` ORDER BY created_at,id`, append([]any{workspace, kind}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[string][]T{}
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		var value T
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, err
		}
		if n, ok := any(value).(domain.Notification); ok {
			tx.recordInboxRow(kind, id, n.ID, raw)
		}
		result[id] = append(result[id], value)
	}
	return result, rows.Err()
}

type toolAttachmentDeleteKey struct{}

var errAttachmentPreviousValues = errors.New("attachment deletion requires previous values")

func WithToolAttachmentDelete(ctx context.Context, issue string) context.Context {
	return context.WithValue(WithIssueRecordMutations(ctx, issue), toolAttachmentDeleteKey{}, true)
}

func toolAttachmentDelete(ctx context.Context, event string) bool {
	return event == "attachment.deleted" && ctx.Value(toolAttachmentDeleteKey{}) == true
}

func (s *SQLiteStore) mutateIssueScope(ctx context.Context, workspace, eventType string, payload any, mutate func(*domain.Bootstrap) (string, error)) error {
	discussion, discussionOnly := ctx.Value(discussionMutationKey{}).(discussionMutation)
	creation := issueCommentCreation(ctx)
	ids, _ := ctx.Value(issueRecordMutationContext{}).([]string)
	if len(ids) == 0 || len(ids) > 1000 {
		return fmt.Errorf("invalid issue mutation scope")
	}
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	var event domain.DomainEvent
	var realtime json.RawMessage
	var batch domain.BatchIssueUpdateInput
	if eventType == "issue.batch_updated" {
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &batch); err != nil {
			return err
		}
	}
	lockReferences := s.planIssueReferences(workspace, batch.Update.CycleID, batch.Update.ProjectID, batch.Update.StateID, batch.Update.LabelIDs, nil, nil)
	metadataWritten := false
	relationOnly := eventType == "issue.relation_added" || eventType == "issue.relation_removed"
	needsFamily := eventType == "issue.deleted" || eventType == "issue.batch_updated" && (batch.Update.StateID != nil || batch.Update.ParentID != nil)
	traceStart(ctx, "issue")
	// A metadata record the callback changed was changed on another server
	// in the same field: refresh it and run the write again.
	err := mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
		// The callback works on a clone; readers keep the committed snapshot
		// while the transaction runs (see SQLiteStore.writeMu).
		if err := s.writeMu.LockContext(ctx); err != nil {
			return err
		}
		defer s.writeMu.Unlock()
		traceLocked(ctx)
		defer traceUnlocked(ctx)
		current, ok := s.storedWorkspace(workspace)
		if !ok {
			return fmt.Errorf("workspace not found")
		}
		// Check the installed generation after taking the writer lock on every
		// attempt. Only the full writer captures previous values for this event.
		if toolAttachmentDelete(ctx, eventType) && s.webhookConfigured() && s.webhookNeeded(ctx, workspace) {
			return errAttachmentPreviousValues
		}
		// writeMu holds the copy (and its revision) until the install.
		ctx, copyWrite := s.watchMetadataWrite(ctx, workspace)
		var fields []string
		data := domain.Bootstrap{Workspace: current.Workspace, Viewer: current.Viewer, ViewerRole: current.ViewerRole, Members: current.Members}
		if creation == nil {
			data, fields = issueScopeCallbackInput(current, discussionOnly)
		}
		originalRole := data.ViewerRole
		if actor, ok := actorFromContext(ctx); ok {
			actor = mutationInputActor(actor)
			data.Viewer = actor
			role, err := s.mutationWorkspaceRole(ctx, data.Workspace.ID, actor.ID)
			if err != nil {
				return err
			}
			data.ViewerRole = role
		}
		// Team moves see the current memberships; the snapshot's copies are
		// put back before the write.
		storedMembers, storedTeamMembers := data.Members, data.TeamMembers
		if err := s.loadMemberAccess(ctx, &data); err != nil {
			return err
		}
		if creation != nil {
			traceLoadMark(ctx, "actor")
		} else if discussionOnly {
			traceLoadMark(ctx, "metadata_inputs")
		}
		tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := tx.reserveInboxRetry(ctx); err != nil {
			return err
		}
		if err := tx.lockIssueFamilySession(ctx, workspace, data.Workspace.ID); err != nil {
			return err
		}
		if err := lockReferences(ctx, tx, nil, false); err != nil {
			return err
		}
		lock := ""
		deleting := eventType == "issue.deleted"
		if !deleting && s.dialect != "sqlite" {
			lock = " FOR UPDATE"
		}
		loaded := map[string]domain.Issue{}
		stored := map[string][]byte{}
		// Load the named records (and, for family-aware events, their parents
		// and related issues) in batched id lookups rather than one round trip
		// per record.
		inherited, err := s.lockInheritedIssueGrants(ctx, tx, workspace, ids, needsFamily && issueRenumbering(ctx), batch.Update.ParentID)
		if err != nil {
			return err
		}
		records, err := s.loadIssueRecordsByID(ctx, tx, workspace, ids, !relationOnly && !deleting)
		if err != nil {
			return err
		}
		for id, record := range records {
			loaded[id], stored[id] = record.issue, record.raw
		}
		if err := inherited.check(ids, loaded); err != nil {
			return err
		}
		if relationOnly {
			var input struct {
				RelatedIssueID string `json:"relatedIssueId"`
				RelationID     string `json:"relationId"`
				Type           string `json:"type"`
			}
			raw, err := json.Marshal(payload)
			if err != nil {
				return err
			}
			if err := json.Unmarshal(raw, &input); err != nil {
				return err
			}
			if eventType == "issue.relation_removed" {
				for _, issue := range loaded {
					for _, relation := range issue.Relations {
						if relation.ID == input.RelationID {
							input.RelatedIssueID, input.Type = relation.RelatedIssueID, relation.Type
						}
					}
				}
			}
			related, err := s.loadIssueRecordsByID(ctx, tx, workspace, []string{input.RelatedIssueID}, false)
			if err != nil {
				return err
			}
			for id, record := range related {
				loaded[id], stored[id] = record.issue, record.raw
			}
			// Parent changes validate cycles and detach from the previous
			// parent. Load only those ancestor chains, never workspace issues.
			if eventType == "issue.relation_removed" || input.Type == "parent_of" || input.Type == "sub_issue_of" {
				for depth := 0; ; depth++ {
					parents := []string{}
					for _, issue := range loaded {
						if issue.ParentID != nil && *issue.ParentID != "" {
							if _, exists := loaded[*issue.ParentID]; !exists {
								parents = append(parents, *issue.ParentID)
							}
						}
					}
					if len(parents) == 0 {
						break
					}
					if depth == 64 {
						return fmt.Errorf("issue ancestor limit exceeded")
					}
					ancestors, err := s.loadIssueRecordsByID(ctx, tx, workspace, parents, false)
					if err != nil {
						return err
					}
					if len(ancestors) == 0 {
						break
					}
					for id, record := range ancestors {
						loaded[id], stored[id] = record.issue, record.raw
					}
				}
			}
			if len(loaded) > 1000 {
				return fmt.Errorf("issue mutation scope exceeds 1000 records")
			}
			if err := s.lockIssueProgressPreimages(ctx, tx, workspace, loaded, stored); err != nil {
				return err
			}
		}
		if needsFamily {
			related := []string{}
			for _, id := range ids {
				issue, ok := loaded[id]
				if !ok {
					continue
				}
				if issue.ParentID != nil {
					related = append(related, *issue.ParentID)
				}
				if eventType == "issue.deleted" {
					for _, relation := range issue.Relations {
						related = append(related, relation.RelatedIssueID)
					}
				}
			}
			related = slices.DeleteFunc(related, func(id string) bool { _, seen := loaded[id]; return seen })
			if err := inherited.covers(related); err != nil {
				return err
			}
			records, err := s.loadIssueRecordsByID(ctx, tx, workspace, related, !deleting)
			if err != nil {
				return err
			}
			for id, record := range records {
				loaded[id], stored[id] = record.issue, record.raw
			}
		}
		if discussionOnly && issueAncestorInputs(ctx) {
			if target, ok := loaded[ids[0]]; ok {
				chain, err := loadIssueAncestorChain(target, func(id string) (storedIssueRecord, bool, error) {
					if issue, exists := loaded[id]; exists {
						return storedIssueRecord{issue: issue, raw: stored[id]}, true, nil
					}
					records, err := s.loadIssueRecordsByID(ctx, tx, workspace, []string{id}, false)
					record, found := records[id]
					return record, found, err
				})
				if err != nil {
					return err
				}
				for _, record := range chain {
					loaded[record.issue.ID], stored[record.issue.ID] = record.issue, record.raw
				}
			}
		}
		if len(loaded) > 1000 {
			return fmt.Errorf("issue mutation scope exceeds 1000 records")
		}
		if needsFamily {
			parentIDs := slices.Clone(ids)
			if eventType == "issue.batch_updated" {
				for _, issue := range loaded {
					if issue.ParentID != nil {
						parentIDs = append(parentIDs, *issue.ParentID)
					}
				}
			}
			children := []string{}
			if inherited != nil && inherited.locked != nil {
				lock = "" // The one pass has locked the family.
			}
			for _, id := range parentIDs {
				query, args := issueChildrenQuery(tx, workspace, id, "data", lock)
				rows, err := tx.QueryContext(ctx, query, args...)
				if err != nil {
					return err
				}
				for rows.Next() {
					var raw []byte
					if err := rows.Scan(&raw); err != nil {
						rows.Close()
						return err
					}
					var issue domain.Issue
					if err := json.Unmarshal(raw, &issue); err != nil {
						rows.Close()
						return err
					}
					loaded[issue.ID] = issue
					if deleting {
						stored[issue.ID] = raw
					}
					children = append(children, issue.ID)
				}
				if err := rows.Err(); err != nil {
					rows.Close()
					return err
				}
				rows.Close()
			}
			if err := inherited.covers(children); err != nil {
				return err
			}
			if len(loaded) > 1000 {
				return fmt.Errorf("issue deletion requires a batch job")
			}
			if eventType == "issue.deleted" && deletesIssueFamily(ctx) {
				// The deletion trashes the whole family: follow the sub-issues
				// down one indexed level at a time, within the same limit.
				seen := map[string]bool{}
				for _, id := range append(slices.Clone(ids), children...) {
					seen[id] = true
				}
				for level := children; len(level) > 0; {
					parentIDs = append(parentIDs, level...)
					found, err := issueDeleteChildRecords(ctx, tx, workspace, level, 1001)
					if err != nil {
						return err
					}
					level = nil
					for _, child := range found {
						issue := child.issue
						if !seen[issue.ID] {
							stored[issue.ID] = child.raw
							seen[issue.ID] = true
							loaded[issue.ID] = issue
							level = append(level, issue.ID)
						}
					}
					if len(loaded) > 1000 {
						return fmt.Errorf("issue deletion requires a batch job")
					}
				}
			}
			if deleting && tx.dialect != "sqlite" {
				if err := s.lockIssueProgressPreimages(ctx, tx, workspace, loaded, stored); err != nil {
					return err
				}
				if err := checkDeleteChildren(ctx, tx, workspace, parentIDs, stored); err != nil {
					return err
				}
				if err := lockIssuePermissions(ctx, tx, workspace, sortedKeys(stored)); err != nil {
					return err
				}
			}
		}
		if batch.Update.StateID != nil {
			teams := map[string]bool{}
			for _, id := range ids {
				if issue, ok := loaded[id]; ok {
					teams[issue.Team.ID] = true
				}
			}
			for team := range teams {
				for _, direction := range []string{"ASC", "DESC"} {
					var raw []byte
					err := tx.QueryRowContext(ctx, `SELECT data FROM issue_records WHERE workspace_key=? AND team_id=? AND state_id=? ORDER BY sort_order `+direction+`,id `+direction+` LIMIT 1`, workspace, team, *batch.Update.StateID).Scan(&raw)
					if errors.Is(err, sql.ErrNoRows) {
						continue
					}
					if err != nil {
						return err
					}
					var issue domain.Issue
					if err := json.Unmarshal(raw, &issue); err != nil {
						return err
					}
					loaded[issue.ID] = issue
				}
			}
		}
		if issueRenumbering(ctx) {
			next, err := s.lockedNextIssueNumber(ctx, tx, workspace)
			if err != nil {
				return err
			}
			data.NextIssueNumber = max(data.NextIssueNumber, next)
		}
		keys := make([]string, 0, len(loaded))
		data.Issues = []domain.Issue{}
		for id, issue := range loaded {
			keys = append(keys, id)
			data.Issues = append(data.Issues, issue)
		}
		if discussionOnly {
			traceLoadMark(ctx, "issue")
		}
		tx.beginIssueInbox()
		var notifications map[string][]domain.Notification
		if relationOnly {
			data.Comments = map[string][]domain.Comment{}
			data.Activities = map[string][]domain.ActivityEvent{}
			notifications = map[string][]domain.Notification{}
		} else if discussionOnly {
			data.Comments, err = loadDiscussionComment(ctx, tx, workspace, ids[0], discussion.CommentID)
			if err != nil {
				return err
			}
			data.Activities = map[string][]domain.ActivityEvent{}
			traceLoadMark(ctx, "discussion")
			var audience map[string]bool
			if creation != nil {
				recipients, err := s.loadLegacyCommentCreationInputs(ctx, tx, current, &data, workspace, ids[0], creation)
				if err != nil {
					return err
				}
				delete(recipients, data.Viewer.ID)
				audience = recipients
				traceLoadMark(ctx, "recipient_inputs")
			}
			notifications, err = s.activeDiscussionNotifications(ctx, tx, workspace, ids[0], audience)
		} else {
			data.Comments, err = scopedContent[domain.Comment](ctx, tx, workspace, "comment", keys)
			if err != nil {
				return err
			}
			data.Activities, err = scopedContent[domain.ActivityEvent](ctx, tx, workspace, "activity", keys)
			if err != nil {
				return err
			}
			notifications, err = scopedContent[domain.Notification](ctx, tx, workspace, "notification", keys)
		}
		if err != nil {
			return err
		}
		data.Notifications = []domain.Notification{}
		for _, items := range notifications {
			data.Notifications = append(data.Notifications, items...)
		}
		data.NotificationDeliveries, err = issueNotificationDeliveries(ctx, tx, workspace, data.Notifications)
		if err != nil {
			return err
		}
		oldDeliveries := map[string]bool{}
		for _, delivery := range data.NotificationDeliveries {
			oldDeliveries[delivery.ID] = true
		}
		if deleting {
			if err := lockIssueDeleteContent(ctx, tx, workspace, keys, oldDeliveries); err != nil {
				return err
			}
		}
		if discussionOnly {
			traceLoadMark(ctx, "notification_records")
		}
		if len(fields) > 0 {
			copyMutationProjects(&data, current)
		}
		if creation != nil {
			// Member records are needed only for the former-member lookup.
			// The installed membership slice stays owned by current.
			data.FormerMembers = s.formerMemberLookup(ctx, tx, &data)
			data.Members = nil
		}
		refreshDisplayReferences(&data)
		refreshIssueReferences(&data)
		if discussionOnly {
			traceLoadMark(ctx, "references")
		}
		traceMark(ctx, "load")
		if creation == nil {
			data.FormerMembers = s.formerMemberLookup(ctx, tx, &data)
		}
		readers := s.newIssueReadersLookup(ctx, tx, workspace, current)
		data.IssueReaders = readers.readers
		data.CollaborationUpdates = collaborationUpdatesLookup(ctx, tx, workspace)
		commentCount := len(data.Comments[ids[0]])
		aggregate, err := tx.mutateWithIssueInbox(&data, s.releaseLinkCallback(ctx, tx, mutate))
		data.CollaborationUpdates = nil
		data.FormerMembers, data.IssueReaders = nil, nil
		if readers.err != nil {
			return readers.err
		}
		traceMark(ctx, "mutate")
		data.Members, data.TeamMembers = storedMembers, storedTeamMembers
		if len(fields) > 0 {
			restoreUnlistedMetadata(&data, current, fields)
		}
		if discussionOnly {
			data.Trash = current.Trash
		}
		if err != nil {
			return err
		}
		if creation != nil && (len(data.Issues) != 1 || data.Issues[0].ID != ids[0]) {
			return ErrBoundedMetadataCoverage
		}
		if err := checkExpectedAuthzEpoch(ctx, tx, data.Workspace.ID); err != nil {
			return err
		}
		if deleting || relationOnly {
			if err := tx.holdExpectedAuthzEpoch(ctx); err != nil {
				return err
			}
		}
		if err := lockCallbackCycles(ctx, tx, workspace, batch.Update.CycleID, loaded, data.Issues); err != nil {
			return err
		}
		remaining := map[string]bool{}
		for _, issue := range data.Issues {
			remaining[issue.ID] = true
		}
		if creation == nil {
			if _, err := s.writeIssueRecordBatch(ctx, tx, workspace, data.Issues, data, stored); err != nil {
				return err
			}
		}
		if issueRenumbering(ctx) {
			if err := advanceIssueNumberSequence(ctx, tx, workspace, data.Issues); err != nil {
				return err
			}
		}
		removed := 0
		for _, id := range sortedKeys(loaded) {
			issue := loaded[id]
			if remaining[id] {
				continue
			}
			removed++
			deltas := map[issueStatsKey]int64{}
			addIssueStats(deltas, issueStatsOf(issue), -1)
			if err := writeIssueStats(ctx, tx, workspace, deltas); err != nil {
				return err
			}
			for _, table := range []string{"issue_label_records", "issue_permission_records", "issue_subscriber_records", "issue_actor_records", "issue_attribute_records", "issue_attachment_records", "issue_search_documents", "issue_identifier_aliases"} {
				if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE workspace_key=? AND issue_id=?", workspace, id); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM issue_records WHERE workspace_key=? AND id=?`, workspace, id); err != nil {
				return err
			}
		}
		if removed > 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE issue_collection_counts SET total=total-? WHERE workspace_key=?`, removed, workspace); err != nil {
				return err
			}
		}
		if relationOnly {
			// The callback starts from empty timelines, so only what it
			// appended is written; existing history is never replaced.
			if len(data.Comments) > 0 {
				return fmt.Errorf("relation mutations cannot write comments")
			}
			for resource, items := range data.Activities {
				for _, item := range items {
					if err := writeContentRecord(ctx, tx, workspace, "activity", resource, item); err != nil {
						return err
					}
				}
			}
		} else if discussionOnly {
			commentID := discussion.CommentID
			if creation != nil {
				if err := keepCreatedComment(&data, ids[0], commentCount); err != nil {
					return err
				}
				commentID = ""
			}
			if err := persistDiscussion(ctx, tx, workspace, ids[0], commentID, data); err != nil {
				return err
			}
		} else {
			if err := syncContentRecords(ctx, tx, workspace, "comment", data.Comments, data, keys); err != nil {
				return err
			}
			if err := syncContentRecords(ctx, tx, workspace, "activity", data.Activities, data, keys); err != nil {
				return err
			}
		}
		if err := tx.writeIssueInbox(ctx, workspace, data); err != nil {
			return err
		}
		// Metadata is written from this server's copy, which can be behind:
		// rebase the changed records (and the projects whose progress the
		// write changes) onto their stored rows first.
		data.ViewerRole = originalRole
		data.Viewer = current.Viewer
		var before, after []domain.Issue
		if progressEvent(eventType) {
			before = make([]domain.Issue, 0, len(loaded))
			for _, issue := range loaded {
				before = append(before, issue)
			}
			after = data.Issues
		}
		if creation == nil {
			if err := s.rebaseIssueMetadata(ctx, tx, workspace, &current, &data, before, after); err != nil {
				return err
			}
		}
		if progressEvent(eventType) {
			if _, err = refreshIssueProjectProgress(ctx, tx, workspace, &data, before, after, time.Now().UTC()); err != nil {
				return err
			}
		}
		payloadRaw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		event = domain.DomainEvent{ID: idgen.New("evt_"), Type: eventType, AggregateID: aggregate, Payload: payloadRaw, CreatedAt: time.Now().UTC()}
		realtime = enrichRealtimePayload(payloadRaw, aggregateJSONValueRef(data, eventAggregateRef(eventType, aggregate)), eventType)
		// Issue writes rarely touch metadata; persist only the fields the
		// callback changed instead of re-encoding every metadata record.
		if creation == nil {
			data = collectionMetadata(data)
			if err := s.persistMetadataTx(ctx, tx, workspace, current, &data); err != nil {
				return err
			}
		}
		if eventType == "issue.reaction_toggled" {
			if err := installScopedIssueProjectCounts(ctx, tx, workspace, &data, after); err != nil {
				return err
			}
		}
		if _, err := insertDomainEvent(ctx, tx, domainEventRow{ID: event.ID, Type: event.Type, AggregateID: aggregate, Payload: payloadRaw, CreatedAt: event.CreatedAt.Format(time.RFC3339Nano), WorkspaceID: current.Workspace.ID, WorkspaceKey: workspace}); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		traceMark(ctx, "persist")
		if creation == nil {
			s.installWrittenWorkspace(workspace, data, false, copyWrite)
		}
		metadataWritten = tx.metadataWritten
		return nil
	}, func(err error) error {
		if keys, ok := conflictedMetadataKeys(err); ok {
			return s.refreshMetadataRecords(ctx, workspace, keys)
		}
		return nil
	})
	if metadataWritten {
		s.dropMetadataCache(ctx, workspace)
	}
	if err != nil {
		if errors.Is(err, ErrNoMutation) {
			return nil
		}
		return err
	}
	s.publishMutation(ctx, workspace, event, realtime)
	traceMark(ctx, "publish")
	return nil
}

type issueDeleteFamilyContext struct{}

// WithIssueDeleteFamily marks an issue deletion that trashes the issue's
// whole sub-issue family, so the scoped writer loads its descendants too.
func WithIssueDeleteFamily(ctx context.Context) context.Context {
	return context.WithValue(ctx, issueDeleteFamilyContext{}, true)
}

func deletesIssueFamily(ctx context.Context) bool {
	family, _ := ctx.Value(issueDeleteFamilyContext{}).(bool)
	return family
}

// issueDeleteChildRecords reads the stored sub-issues of the given parents,
// at most limit rows, in the order issueDeleteChildren lists them.
func issueDeleteChildRecords(ctx context.Context, tx *sqlTx, workspace string, parents []string, limit int) ([]storedIssueRecord, error) {
	parents = slices.Clone(parents)
	slices.Sort(parents)
	parents = slices.Compact(parents)
	issues := []storedIssueRecord{}
	for start := 0; start < len(parents) && len(issues) < limit; start += 500 {
		where, args := bindList("parent_id", parents[start:min(start+500, len(parents))])
		args = append(append([]any{workspace}, args...), limit-len(issues))
		rows, err := tx.QueryContext(ctx, `SELECT data FROM issue_records WHERE workspace_key=? AND `+where+` ORDER BY parent_id,id LIMIT ?`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var raw []byte
			var issue domain.Issue
			if err := rows.Scan(&raw); err != nil {
				rows.Close()
				return nil, err
			}
			if err := json.Unmarshal(raw, &issue); err != nil {
				rows.Close()
				return nil, err
			}
			issues = append(issues, storedIssueRecord{issue: issue, raw: raw})
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return issues, nil
}
