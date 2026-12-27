package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

type issueRecordMutationContext struct{}
type issueCreationKeyContext struct{}

func WithIssueCreationKey(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, issueCreationKeyContext{}, id)
}
func IssueCreationKey(ctx context.Context) string {
	id, _ := ctx.Value(issueCreationKeyContext{}).(string)
	return id
}

func WithIssueRecordMutations(ctx context.Context, ids ...string) context.Context {
	return context.WithValue(ctx, issueRecordMutationContext{}, ids)
}
func UsesIssueRecordMutations(ctx context.Context) bool {
	return ctx.Value(issueRecordMutationContext{}) != nil
}

// WithoutIssueRecordMutations runs a follow-up metadata mutation against the
// full workspace even when the parent request used the scoped issue-record
// path. Triage Intelligence writes both issue content and suggestion records,
// so it cannot run through the issue-only scope.
func WithoutIssueRecordMutations(ctx context.Context) context.Context {
	return context.WithValue(ctx, issueRecordMutationContext{}, nil)
}

func (s *SQLiteStore) createIssueRecords(ctx context.Context, workspace string, payload any, mutate func(*domain.Bootstrap) (string, error)) error {
	if s.BoundedMetadataEnabled() {
		return s.createBoundedIssueRecords(ctx, workspace, payload, mutate)
	}
	metadata, ok := s.WorkspaceMetadata(workspace)
	if !ok {
		return fmt.Errorf("workspace not found")
	}
	workspace = metadata.Workspace.URLKey
	if actor, ok := actorFromContext(ctx); ok {
		metadata.Viewer = actor
	}
	var parent struct {
		ParentID, CycleID, ProjectID, StateID *string
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if err = json.Unmarshal(raw, &parent); err != nil {
		return err
	}
	var event domain.DomainEvent
	var realtime json.RawMessage
	lockReferences := s.issueReferenceLocks(workspace, parent.CycleID, parent.ProjectID, parent.StateID)
	metadataWritten := false
	traceStart(ctx, "issue_create")
	actor := metadata.Viewer
	// A metadata record the callback changed was changed on another server
	// in the same field: refresh it and run the creation again.
	err = mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
		// The callback edits a metadata clone; readers keep the committed
		// snapshot while the transaction runs (see SQLiteStore.writeMu).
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
		// writeMu holds the copy (and its revision) until the install.
		ctx, copyWrite := s.watchMetadataWrite(ctx, workspace)
		metadata = cloneBootstrap(collectionMetadata(current))
		metadata.Viewer = actor
		originalRole := metadata.ViewerRole
		if _, ok := actorFromContext(ctx); ok {
			role, err := s.mutationWorkspaceRole(ctx, metadata.Workspace.ID, actor.ID)
			if err != nil {
				return err
			}
			metadata.ViewerRole = role
		}
		metadata.Issues = []domain.Issue{}
		metadata.Activities = map[string][]domain.ActivityEvent{}
		metadata.Comments = map[string][]domain.Comment{}
		metadata.Notifications = []domain.Notification{}
		metadata.NotificationDeliveries = []domain.NotificationDelivery{}
		tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := lockReferences(ctx, tx, nil, false); err != nil {
			return err
		}
		verifyFamily, err := lockCreationFamily(ctx, tx, workspace, parent.ParentID)
		if err != nil {
			return err
		}
		if err := writeIssueNumber(ctx, tx, workspace, 0); err != nil {
			return err
		}
		lock := ""
		if s.dialect != "sqlite" {
			lock = " FOR UPDATE"
		}
		var last int
		if err := tx.QueryRowContext(ctx, `SELECT last_number FROM issue_number_sequences WHERE workspace_key=?`+lock, workspace).Scan(&last); err != nil {
			return err
		}
		metadata.NextIssueNumber = last + 1
		if err := s.reserveIssueKeys(ctx, tx, workspace, &metadata); err != nil {
			return err
		}
		if verifyFamily != nil {
			if err := verifyFamily(); err != nil {
				return err
			}
			lock = "" // Further reads use the rows already held.
		}
		if id := IssueCreationKey(ctx); id != "" {
			var raw []byte
			err := tx.QueryRowContext(ctx, `SELECT data FROM issue_records WHERE workspace_key=? AND id=?`, workspace, id).Scan(&raw)
			if err == nil {
				var existing domain.Issue
				if err = json.Unmarshal(raw, &existing); err != nil {
					return err
				}
				metadata.Issues = append(metadata.Issues, existing)
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		previous := map[string]domain.Issue{}
		if parent.ParentID != nil && *parent.ParentID != "" {
			for _, column := range []string{"id", "parent_id"} {
				rows, err := tx.QueryContext(ctx, `SELECT data FROM issue_records WHERE workspace_key=? AND `+column+`=? ORDER BY id LIMIT 1001`+lock, workspace, *parent.ParentID)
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
					if _, seen := previous[issue.ID]; !seen {
						previous[issue.ID] = issue
						metadata.Issues = append(metadata.Issues, issue)
					}
				}
				if err := rows.Err(); err != nil {
					rows.Close()
					return err
				}
				rows.Close()
			}
			if len(previous) > 1000 {
				return fmt.Errorf("issue family exceeds synchronous limit")
			}
		}
		traceMark(ctx, "load")
		metadata.FormerMembers = s.formerMemberLookup(ctx, tx, &metadata)
		readers := s.newIssueReadersLookup(ctx, tx, workspace, current)
		metadata.IssueReaders = readers.readers
		metadata.CollaborationUpdates = collaborationUpdatesLookup(ctx, tx, workspace)
		id, err := mutate(&metadata)
		metadata.CollaborationUpdates = nil
		metadata.FormerMembers, metadata.IssueReaders = nil, nil
		if readers.err != nil {
			return readers.err
		}
		traceMark(ctx, "mutate")
		if err != nil {
			return err
		}
		if err := lockCallbackCycles(ctx, tx, workspace, parent.CycleID, previous, metadata.Issues); err != nil {
			return err
		}
		newCount := 0
		var created domain.Issue
		for _, issue := range metadata.Issues {
			if issue.ID == id {
				created = issue
			}
			old, exists := previous[issue.ID]
			if !exists {
				newCount++
			}
			last = max(last, issue.Number)
			if !exists || !reflect.DeepEqual(old, issue) {
				if err := s.writeIssueRecord(ctx, tx, workspace, issue, metadata); err != nil {
					return err
				}
			}
		}
		if created.ID == "" || newCount < 1 || newCount > 1000 {
			return fmt.Errorf("invalid issue create result")
		}
		if err := writeIssueNumber(ctx, tx, workspace, last); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO issue_collection_counts(workspace_key,total) VALUES(?,?) ON CONFLICT(workspace_key) DO UPDATE SET total=issue_collection_counts.total+excluded.total`, workspace, newCount); err != nil {
			return err
		}
		for resource, items := range metadata.Activities {
			for _, item := range items {
				if err := writeContentRecord(ctx, tx, workspace, "activity", resource, item); err != nil {
					return err
				}
			}
		}
		for resource, items := range metadata.Comments {
			for _, item := range items {
				if err := writeContentRecord(ctx, tx, workspace, "comment", resource, item); err != nil {
					return err
				}
			}
		}
		for resource, items := range notificationRecords(metadata.Notifications) {
			for _, item := range items {
				if err := writeContentRecord(ctx, tx, workspace, "notification", resource, item); err != nil {
					return err
				}
			}
		}
		for _, item := range metadata.NotificationDeliveries {
			if err := writeContentRecord(ctx, tx, workspace, "delivery", "", item); err != nil {
				return err
			}
		}
		before := make([]domain.Issue, 0, len(previous))
		for _, issue := range previous {
			before = append(before, issue)
		}
		// Metadata is written from this server's copy, which can be behind:
		// rebase the changed records (and the projects whose progress the
		// issue changes) onto their stored rows first.
		metadata.ViewerRole = originalRole
		metadata.Viewer = current.Viewer
		if err := s.rebaseIssueMetadata(ctx, tx, workspace, &current, &metadata, before, metadata.Issues); err != nil {
			return err
		}
		if _, err = refreshIssueProjectProgress(ctx, tx, workspace, &metadata, before, metadata.Issues, time.Now().UTC()); err != nil {
			return err
		}
		metadata = collectionMetadata(metadata)
		if err := s.persistMetadataTx(ctx, tx, workspace, current, &metadata); err != nil {
			return err
		}
		event = domain.DomainEvent{ID: idgen.New("evt_"), Type: "issue.created", AggregateID: id, Payload: raw, CreatedAt: time.Now().UTC()}
		if _, err := insertDomainEvent(ctx, tx, domainEventRow{ID: event.ID, Type: event.Type, AggregateID: id, Payload: raw, CreatedAt: event.CreatedAt.Format(time.RFC3339Nano), WorkspaceID: metadata.Workspace.ID, WorkspaceKey: workspace}); err != nil {
			return err
		}
		realtime = enrichRealtimePayload(raw, created, event.Type)
		if err := tx.Commit(); err != nil {
			return err
		}
		traceMark(ctx, "persist")
		s.installWrittenWorkspace(workspace, metadata, false, copyWrite)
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
	if errors.Is(err, ErrNoMutation) {
		return nil
	}
	if err != nil {
		return err
	}
	s.invalidateHotCache(ctx, workspace, "issue.created", event.AggregateID)
	if sink := s.webhook(); sink != nil {
		sink(workspace, webhookEvent(ctx, event, realtime))
	}
	if sink := s.realtime(); sink != nil {
		actor, _ := actorFromContext(ctx)
		sink(workspace, domain.RealtimeEvent{ID: event.ID, Type: event.Type, AggregateID: event.AggregateID, ActorID: actor.ID, ClientID: realtimeClientFromContext(ctx), Payload: realtime, CreatedAt: event.CreatedAt})
	}
	return nil
}
