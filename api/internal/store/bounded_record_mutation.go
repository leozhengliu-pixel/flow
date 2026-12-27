package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Only existing point edits are ready here. Creates, deletes, complete-field
// writes, issue/content side effects and resource windows's snapshot selectors stay blocked.
func residentRecordEvent(event string) bool {
	switch event {
	case "project.updated", "project.resource_created", "project.resource_updated", "project.resource_deleted",
		"project.milestone_created", "project.milestone_updated", "project.milestones_reordered",
		"project.commented", "project.comment_updated", "project.comment_resolved", "project.comment_unresolved", "project.comment_reaction_toggled",
		"initiative.updated", "initiative.commented", "initiative.comment_updated", "initiative.comment_resolved", "initiative.comment_unresolved", "initiative.comment_reaction_toggled",
		"ai.conversation_updated", "agent.message_updated", "agent.message_completed", "agent.session_updated", "agent.session_titled", "agent.session_read":
		return true
	}
	return false
}

// residentRecordWriterReady reports whether mutateResidentRecords serves the
// write (a point edit of resident records) rather than refusing it.
func residentRecordWriterReady(ctx context.Context, eventType string) bool {
	scope, scoped := metadataRecordScopeFromContext(ctx)
	if !scoped || len(scope.Write) != 1 || !residentRecordEvent(eventType) {
		return false
	}
	_, content := mutationScopeFromContext(ctx)
	// Reserve two display keys and the project thread's team setting.
	return !content && len(scope.Read)+len(scope.Write) <= MetadataRecordBatchMaxKeys-3 &&
		(len(scope.Fields) == 0 || eventType == "project.comment_resolved" && slices.Equal(scope.Fields, []string{"teamSettings"}))
}

func (s *SQLiteStore) mutateResidentRecords(ctx context.Context, workspace, eventType string, payload any, mutate func(*domain.Bootstrap) (string, error)) error {
	scope, scoped := metadataRecordScopeFromContext(ctx)
	if !scoped || len(scope.Write) != 1 || !residentRecordEvent(eventType) {
		return fmt.Errorf("%w: mutation %q has no migrated point writer", ErrBoundedMetadataCoverage, eventType)
	}
	if _, content := mutationScopeFromContext(ctx); content {
		return fmt.Errorf("%w: mutation %q still needs issue/content records", ErrBoundedMetadataCoverage, eventType)
	}
	ctx, release, err := s.admitMetadataWork(ctx, 8<<20)
	if err != nil {
		return err
	}
	defer release()
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	var event domain.DomainEvent
	var realtime json.RawMessage
	var publication *ResourceRead
	defer func() { publication.Close() }()
	webhookEnabled := false
	if s.webhookConfigured() {
		webhookEnabled, err = s.residentWebhookNeeded(ctx, workspace)
		if err != nil {
			return err
		}
	}
	apply := func(ctx context.Context) error {
		if err := s.writeMu.LockContext(ctx); err != nil {
			return err
		}
		defer s.writeMu.Unlock()
		actor, hasActor := actorFromContext(ctx)
		actor = mutationInputActor(actor)
		workspaceID, err := s.WorkspaceIDForKey(ctx, workspace)
		if err != nil {
			return err
		}
		role, teams := "", []string(nil)
		if hasActor {
			role, teams, err = s.mutationActorAccess(ctx, workspaceID, actor.ID)
			if err != nil {
				return err
			}
		}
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
		selection := MetadataRecordScope{Read: slices.Clone(scope.Read), Write: scope.Write, Fields: scope.Fields}
		if err := lockResidentRecordWrites(ctx, tx, workspace, &selection); err != nil {
			return err
		}
		var raw []byte
		var takeViewer bool
		if err := tx.QueryRowContext(ctx, `SELECT CASE WHEN LENGTH(data)<=? THEN data ELSE NULL END`+s.viewerRootColumn(ctx)+` FROM workspace_states WHERE workspace_key=?`, MetadataRecordPageMaxBytes, actor.ID, workspace).Scan(&raw, &takeViewer); err != nil {
			return err
		}
		if raw == nil {
			return ErrMetadataPageBudget
		}
		var inline []string
		if _, shapes, err := residentMetadataRootForPolicy(raw, projectRecordSelectionEnabled(ctx)); err != nil {
			return err
		} else if shapes["users"] == "" {
			selection.Read = slices.DeleteFunc(selection.Read, func(k RecordKey) bool {
				if k.Kind == "users" {
					inline = append(inline, k.ID)
				}
				return k.Kind == "users"
			})
		}
		before, err := s.decodeWorkspaceMetadata(WithMetadataRecords(ctx, selection), workspace, raw, tx)
		if err == nil && len(inline) > 0 {
			read := &ResourceRead{store: s}
			defer read.Close()
			slices.Sort(inline)
			err = read.inlineProjectPageUsers(ctx, tx, workspace, inline, func(u domain.User) error { before.Users = append(before.Users, u); return nil })
		}
		if err != nil {
			return err
		}
		next := cloneBootstrap(before)
		refreshDisplayReferences(&next)
		refreshIssueReferences(&next)
		originalRole := next.ViewerRole
		if hasActor {
			next.Viewer, next.ViewerRole, next.ViewerTeamIDs = actor, role, teams
		}
		next.FormerMembers = s.formerMemberLookup(ctx, tx, &next)
		next.CollaborationUpdates = collaborationUpdatesLookup(ctx, tx, workspace)
		aggregate, err := mutate(&next)
		next.ViewerRole, next.ViewerTeamIDs, next.FormerMembers, next.CollaborationUpdates = originalRole, nil, nil, nil
		if err != nil {
			return err
		}
		restoreStoredViewer(ctx, takeViewer, before.Viewer, &next.Viewer)
		if err := s.recheckViewer(ctx, tx, workspace, before.Viewer, &next.Viewer, false); err != nil {
			return err
		}
		if err := validateResidentRecordChanges(before, next, scope); err != nil {
			return err
		}
		output := &ResourceRead{store: s}
		defer func() {
			if publication != output {
				output.Close()
			}
		}()
		payloadRaw, err := encodeOwnedMetadataValue(ctx, output, payload)
		if err != nil {
			return err
		}
		resolve := func(prior bool) (metadataAggregateNode, error) {
			data := next
			if prior {
				data = before
			}
			if entity := nativeAggregateEntityRef(data, eventAggregateRef(eventType, aggregate)); entity != nil {
				return metadataAggregateNativeNode{value: reflect.ValueOf(entity)}, nil
			}
			return nil, ctx.Err()
		}
		encoded, err := s.prepareMetadataAggregateResolvedOutputs(ctx, resolve, aggregate, webhookEnabled, payloadRaw, eventType, true)
		if err != nil {
			return err
		}
		output.release = append(output.release, encoded.Close)
		event = domain.DomainEvent{ID: idgen.New("evt_"), Type: eventType, AggregateID: aggregate, Payload: payloadRaw,
			PreviousValues: encoded.PreviousValues, CreatedAt: time.Now().UTC()}
		realtime = encoded.RealtimePayload
		if len(realtime) > MetadataRecordPageMaxBytes {
			return ErrMetadataPageBudget
		}
		delta := &ResourceRead{store: s}
		defer delta.Close()
		if err := s.persistWorkspaceTx(withLegacyMetadataDeltaReadBudget(ctx, delta), tx, workspace, &before, &next, nil, &event, nil); err != nil {
			return err
		}
		delta.Close()
		if err := tx.Commit(); err != nil {
			return err
		}
		publication = output
		s.mu.Lock()
		s.forgetCopyRevisionLocked(workspace)
		s.mu.Unlock()
		// Issue writers consult the installed project record for milestone
		// validation. Publish the committed children before those writers run.
		if err := s.reloadResidentWorkspace(ctx, workspace); err != nil {
			s.markUnpublished(workspace)
			slog.Warn("bounded metadata: committed record refresh deferred")
		}
		return nil
	}
	err = mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
		if s.coordinator != nil {
			return s.coordinator.WithWorkspaceLock(ctx, workspace, func() error { return apply(ctx) })
		}
		return apply(ctx)
	}, nil)
	if errors.Is(err, ErrNoMutation) {
		return nil
	}
	if err != nil {
		return err
	}
	s.dropMetadataCache(ctx, workspace)
	s.publishMutation(ctx, workspace, event, realtime)
	return nil
}

func lockResidentRecordWrites(ctx context.Context, tx *sqlTx, workspace string, scope *MetadataRecordScope) error {
	keys := slices.Clone(scope.Write)
	slices.SortFunc(keys, func(a, b RecordKey) int { return compareResidentRecordKeys(a, b) })
	budget := newMetadataHydrationBudget()
	lock := ""
	if tx.dialect != "sqlite" {
		lock = " FOR UPDATE"
	}
	for _, key := range slices.Compact(keys) {
		field, ok := metadataFieldByName(key.Kind)
		if !ok || metadataResidencyFields()[key.Kind] != "records" || !rebaseableMetadataField(field, reflect.TypeFor[domain.Bootstrap]().Field(field.index).Type) {
			return ErrBoundedMetadataCoverage
		}
		var raw []byte
		if err := tx.QueryRowContext(ctx, `SELECT CASE WHEN LENGTH(data)<=? THEN data ELSE NULL END FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?`+lock, budget.bytes, workspace, key.Kind, key.ID).Scan(&raw); err != nil {
			// This write named the record. A missing one stays not found: running
			// the callback again cannot bring it back.
			return err
		}
		if raw == nil {
			return ErrMetadataPageBudget
		}
		if err := budget.consume(raw); err != nil {
			return err
		}
		if key.Kind == "projects" || key.Kind == "initiatives" {
			var parent struct {
				Lead, Creator, Owner *domain.User
				TeamIDs              []string
			}
			if err := unmarshalMetadataRecord(raw, &parent); err != nil {
				return err
			}
			for _, user := range []*domain.User{parent.Lead, parent.Creator, parent.Owner} {
				if user != nil && user.ID != "" && !metadataRecordSelected(*scope, "users", user.ID, false) {
					scope.Read = append(scope.Read, RecordKey{"users", user.ID})
				}
			}
			if len(parent.TeamIDs) > 0 && slices.Contains(scope.Fields, "teamSettings") {
				scope.Read = append(scope.Read, RecordKey{"teamSettings", parent.TeamIDs[0]})
			}
			scope.Fields = slices.DeleteFunc(slices.Clone(scope.Fields), func(field string) bool { return field == "teamSettings" })
		}
	}
	return nil
}

func compareResidentRecordKeys(a, b RecordKey) int {
	if c := strings.Compare(a.Kind, b.Kind); c != 0 {
		return c
	}
	return strings.Compare(a.ID, b.ID)
}

func (s *SQLiteStore) residentWebhookNeeded(ctx context.Context, workspace string) (bool, error) {
	if s.BoundedMetadataEnabled() {
		read, found, err := s.BeginInstalledMetadataRead(ctx, workspace)
		if err != nil {
			return false, err
		}
		if !found {
			if workspace == "" {
				s.mu.RLock()
				workspace = s.lastWorkspaceKey
				s.mu.RUnlock()
			}
			needed := s.chatSnapshotFlag(ctx, workspace)
			if err := ctx.Err(); err != nil {
				return false, err
			}
			return needed, nil
		}
		defer read.Close()
		// The handle pins the exact installed generation and physical default
		// key while the predicate streams its scalar inputs.
		needed, err := s.logicalWebhookNeeded(ctx, read.source, read.workspace)
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			return false, err
		}
		return needed, nil
	}
	enabled := s.jsonText("data", "enabled") + ` IN ('1','true')`
	if s.dialect == "sqlite" {
		enabled = s.jsonText("data", "enabled") + `=1`
	}
	var needed int
	err := s.db.QueryRowContext(ctx, `SELECT CASE WHEN EXISTS(SELECT 1 FROM workspace_metadata_records WHERE workspace_key=? AND (
		(field='webhooks' AND `+enabled+` AND TRIM(COALESCE(`+s.jsonText("data", "url")+`,''))<>'') OR
		(field='loops' AND `+enabled+` AND COALESCE(`+s.jsonText("data", "status")+`,'')<>'draft' AND COALESCE(`+s.jsonText("data", "triggerType")+`,'') NOT IN ('','schedule')) OR
		(field='integrationConnections' AND `+s.jsonText("data", "provider")+` IN ('feishu','lark') AND `+s.jsonText("data", "status")+`='connected')
	)) THEN 1 ELSE 0 END`, workspace).Scan(&needed)
	if err != nil {
		return false, err
	}
	return needed != 0 || s.chatSnapshotFlag(ctx, workspace), nil
}

func validateResidentRecordChanges(before, after domain.Bootstrap, scope MetadataRecordScope) error {
	if after.Issues != nil || after.Comments != nil || after.Activities != nil || after.Notifications != nil || after.NotificationDeliveries != nil {
		return ErrBoundedMetadataCoverage
	}
	left, right := reflect.ValueOf(&before).Elem(), reflect.ValueOf(&after).Elem()
	for _, field := range changedMetadataFields(before, after) {
		// Viewer attribution is the existing root scalar update; every body
		// collection must retain its length, order and unselected records.
		if field.name == "viewer" {
			continue
		}
		a, b := left.Field(field.index), right.Field(field.index)
		if a.Kind() != reflect.Slice || a.Type().Elem().Kind() != reflect.Struct || !rebaseableMetadataField(field, a.Type()) || a.Len() != b.Len() || a.IsNil() != b.IsNil() {
			return fmt.Errorf("%w: complete-field write to %s", ErrBoundedMetadataCoverage, field.name)
		}
		for i := 0; i < a.Len(); i++ {
			id := a.Index(i).FieldByName("ID").String()
			if id != b.Index(i).FieldByName("ID").String() || !slices.Contains(scope.Write, RecordKey{field.name, id}) && !metadataValueEqual(a.Index(i), b.Index(i)) {
				return fmt.Errorf("%w: undeclared record write to %s/%s", ErrBoundedMetadataCoverage, field.name, id)
			}
		}
	}
	return nil
}
