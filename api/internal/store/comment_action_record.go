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

func (s *SQLiteStore) writeCommentAction(ctx context.Context, workspace, event string, payload any, mutate func(*domain.Bootstrap) (string, error)) error {
	p, ok := commentActionProposalFromContext(ctx)
	discussion, scoped := ctx.Value(discussionMutationKey{}).(discussionMutation)
	ids, _ := ctx.Value(issueRecordMutationContext{}).([]string)
	if !ok || !scoped || !commentActionProposalEvent(ctx, event) || len(p.Proposed) > 3 || discussion.CommentID != p.CommentID ||
		len(ids) != 1 || ids[0] != p.IssueID || mutate == nil || issueRenumbering(ctx) || !metadataOutputOwnerPresent(ctx) {
		return ErrBoundedMetadataCoverage
	}
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	ctx = context.WithValue(metadataLogicalUnpinnedContext(ctx), metadataWorkLeaseKey{}, nil)
	ctx = withIssueRecordWriteAdmission(ctx, s)
	ctx, finish, err := s.startMetadataTimestampInputs(ctx)
	if err != nil {
		return err
	}
	defer finish()
	traceStart(ctx, "discussion")
	var committed *discussionCommit
	err = mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
		return s.retryMetadataWriteWork(ctx, func(ctx context.Context, stop func()) error {
			var err error
			committed, err = s.tryCommentAction(ctx, workspace, event, payload, p, mutate, stop)
			if sqliteBusy(err) && !MayHaveCommitted(err) {
				return errors.Join(ErrConcurrentWrite, err)
			}
			return err
		})
	}, nil)
	if errors.Is(err, ErrNoMutation) && !MayHaveCommitted(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if committed.metadata {
		s.dropMetadataCache(ctx, workspace)
	}
	s.publishMutation(ctx, workspace, committed.event, committed.realtime)
	traceMark(ctx, "publish")
	return nil
}

func (s *SQLiteStore) tryCommentAction(ctx context.Context, workspace, eventType string, payload any, p CommentActionProposal, mutate func(*domain.Bootstrap) (string, error), stop func()) (*discussionCommit, error) {
	unbind, err := s.bindMetadataTimestampInputs(ctx)
	if err != nil {
		return nil, err
	}
	defer unbind()
	data := &domain.Bootstrap{}
	attempt := &boundedDiscussionAttempt{owner: &ResourceRead{store: s}, data: data}
	kept := false
	defer func() {
		if !kept {
			attempt.Close()
		}
	}()
	if err := attempt.owner.reserve(ctx, 128<<10); err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
	if err != nil {
		return nil, PreWriteDatabaseError(err)
	}
	defer tx.Rollback()
	if err := tx.lockSQLiteOAuthWriter(ctx); err != nil {
		return nil, err
	}
	var gaps int
	var coverage *int
	if s.metadataResidency.requireCoverage {
		coverage = &gaps
	}
	base, epoch, err := s.readAccessStamp(ctx, tx, workspace, coverage)
	if err != nil {
		return nil, err
	}
	if gaps != 0 {
		return nil, ErrRecordJournalCoverage
	}
	source, err := s.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		return nil, err
	}
	attempt.owner.source = source
	if id := source.Stamp().workspaceID; id != "" && id != base.workspaceID {
		return nil, ErrResourceAccessChanged
	}
	a := newSmallRecordAttempt(s, tx, attempt.owner, workspace, base, source)
	r := &discussionWriteInputs{boundedDiscussionAttempt: attempt, small: a, event: eventType, plainEdit: true, write: &DiscussionWrite{IssueID: p.IssueID, CommentID: p.CommentID}}
	appending := len(p.Proposed) != 0
	var plan actionAppendPlan
	if appending {
		if err := plan.read(ctx, r); err != nil {
			return nil, err
		}
	}
	if epoch != "" {
		if err := lockDocumentJournalMode(ctx, tx); err != nil {
			return nil, err
		}
	}
	if err := r.actionActor(ctx); err != nil {
		return nil, err
	}
	if appending {
		if err := plan.prepare(ctx, r, p); err != nil {
			return nil, err
		}
	}
	tx.beginIssueInbox()
	if err := r.actionTarget(ctx); err != nil {
		return nil, err
	}
	var former map[string]bool
	if appending {
		former, err = r.proposalReferences(ctx, p)
		if err != nil {
			return nil, err
		}
	}
	if err := r.reserveContent(ctx, *data, payload); err != nil {
		return nil, err
	}
	cost, err := metadataAggregateNativeCost(ctx, reflect.ValueOf(*data), 0)
	if err != nil {
		return nil, err
	}
	if cost > uint64(metadataWorkBytes())/3 {
		return nil, ErrMetadataWorkBudget
	}
	if err := r.owner.reserve(ctx, cost*3); err != nil {
		return nil, err
	}
	before := cloneCallbackInput(*data)
	traceMark(ctx, "load")
	if !registerMetadataOutputClose(ctx, attempt.Close) {
		return nil, ErrBoundedMetadataCoverage
	}
	kept = true
	stop()
	if appending {
		data.FormerMembers = func() map[string]bool { return former }
	}
	aggregate, err := mutate(data)
	data.FormerMembers = nil
	traceMark(ctx, "mutate")
	if err != nil {
		return nil, err
	}
	if aggregate != p.IssueID {
		return nil, ErrBoundedMetadataCoverage
	}
	if err := validateCommentActionProposal(before, *data, p, appending); err != nil {
		return nil, err
	}
	// References and preferences were read at READ COMMITTED. Repeat the
	// selection if any of those metadata reads crossed a commit.
	if current, err := readMetadataStamp(ctx, tx, workspace); err != nil {
		return nil, err
	} else if current != base {
		return nil, ErrConcurrentWrite
	}
	var publication *metadataLogicalPublication
	if appending {
		publication, err = plan.persist(ctx, r)
		if err != nil {
			return nil, err
		}
		defer publication.Close()
	} else {
		if reflect.DeepEqual(before.Comments, data.Comments) {
			return nil, ErrBoundedMetadataCoverage
		}
		if err := r.persist(ctx, before); err != nil {
			return nil, err
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	outputs, err := r.actionOutputs(ctx, raw, publication)
	if err != nil {
		return nil, err
	}
	r.owner.release = append(r.owner.release, outputs.Close)
	event := domain.DomainEvent{ID: idgen.New("evt_"), Type: eventType, AggregateID: aggregate, Payload: raw, CreatedAt: time.Now().UTC()}
	if epoch != "" {
		current, err := lockAuthzEpochRow(ctx, tx, base.workspaceID, authzEpochShared)
		if err != nil {
			return nil, err
		}
		if current != epoch {
			return nil, ErrConcurrentWrite
		}
	}
	if appending {
		if err := plan.fence(ctx, a); err != nil {
			return nil, err
		}
	}
	if err := a.insertEvent(ctx, event, nil); err != nil {
		return nil, err
	}
	install := func() error {
		if publication != nil {
			return publication.Install()
		}
		if tx.metadataWritten {
			s.recordMiss(workspace, base.workspaceID, true, false)
		}
		return nil
	}
	if err := tx.commit(install); err != nil {
		if errors.Is(err, ErrCommitOutcomeUnknown) {
			s.recoverDiscussionEvent(ctx, tx, workspace, event, outputs.RealtimePayload)
		}
		return nil, err
	}
	traceMark(ctx, "persist")
	return &discussionCommit{event: event, realtime: outputs.RealtimePayload, metadata: tx.metadataWritten}, nil
}

func (r *discussionWriteInputs) actionActor(ctx context.Context) error {
	a, data := r.small, r.data
	data.Workspace = domain.Workspace{ID: a.base.workspaceID, URLKey: a.workspace}
	actor, ok := actorFromContext(ctx)
	if !ok {
		return ErrAuthForbidden
	}
	if err := r.reserveValue(ctx, actor); err != nil {
		return err
	}
	if actor.Via != nil {
		if err := r.reserveValue(ctx, actor.Via); err != nil {
			return err
		}
	}
	if err := a.loadActorRole(ctx, data, actor); err != nil {
		return err
	}
	rows, err := a.tx.QueryContext(ctx, `SELECT team_id,role FROM team_memberships WHERE workspace_id=? AND user_id=? ORDER BY `+rowLockOrder(a.tx.dialect, "team_id")+a.shareLock, a.base.workspaceID, actor.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		member := domain.TeamMember{UserID: actor.ID}
		if err := rows.Scan(&member.TeamID, &member.Role); err != nil {
			return err
		}
		if err := r.reserveValue(ctx, member); err != nil {
			return err
		}
		data.TeamMembers = append(data.TeamMembers, member)
	}
	return rows.Err()
}

// Plan the chain without locks, take one sorted pass, then walk the locked
// parents. A new parent needs a new pass from the start of the transaction.
func (r *discussionWriteInputs) actionTarget(ctx context.Context) error {
	a, data, id := r.small, r.data, r.write.IssueID
	prefix, args := issueAncestorsCTE(a.workspace, []string{id})
	rows, err := a.tx.QueryContext(ctx, prefix+"SELECT id FROM issue_ancestors", args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	planned := map[string]bool{id: true}
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return err
		}
		if err := r.owner.reserve(ctx, uint64(len(key))+128); err != nil {
			return err
		}
		planned[key] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	r.rows = a.store.newIssueMutationRows(a.tx, a.workspace)
	records, err := r.rows.load(ctx, sortedKeys(planned), true)
	if err != nil {
		return err
	}
	target, ok := records[id]
	if !ok {
		return ErrResourceAccessChanged
	}
	data.Issues = []domain.Issue{target.issue}
	chain, err := loadIssueAncestorChain(target.issue, func(key string) (storedIssueRecord, bool, error) {
		if !planned[key] {
			return storedIssueRecord{}, false, ErrConcurrentWrite
		}
		record, found := records[key]
		return record, found, nil
	})
	if err != nil {
		return err
	}
	for _, record := range chain {
		data.Issues = append(data.Issues, record.issue)
	}
	if err := r.loadThread(ctx, "", nil); err != nil {
		return err
	}
	// Older roots can keep references inline. Select those by the same
	// IDs as the row-backed inputs, including the actor's own preferences.
	r.inlineReferences, err = a.store.inlineMetadataFields(ctx, a.tx, a.workspace, "userSettings", "teamSettings", "teams", "users", "labels", "states", "projects", "workspaceSettings")
	if err != nil {
		return err
	}
	if err := r.loadReferences(ctx, nil); err != nil {
		return err
	}
	if err := r.actionSettings(ctx); err != nil {
		return err
	}
	refreshIssueReferences(data)
	return nil
}

func (r *discussionWriteInputs) actionSettings(ctx context.Context) error {
	data := r.data
	settings := map[string]json.RawMessage{}
	keys := map[string]map[string]bool{
		"workspaceSettings": {"featureFlags": true, "preventGuestAgents": true, "hipaaCompliance": true},
		"userSettings":      {data.Viewer.ID: true},
	}
	if slices.Contains(r.inlineReferences, "workspaceSettings") {
		delete(keys, "workspaceSettings")
		if err := r.inlineActionValue(ctx, "workspaceSettings", &data.WorkspaceSettings); err != nil {
			return err
		}
	}
	for team := data.Issues[0].Team.ID; len(keys) != 0 || team != ""; team = data.TeamSettings[team].ParentTeamID {
		if _, ok := data.TeamSettings[team]; ok {
			break
		}
		keys["teamSettings"] = map[string]bool{team: true}
		if err := r.records(ctx, keys, func(field, key string, raw []byte) error {
			switch field {
			case "workspaceSettings":
				settings[key] = raw
			case "userSettings":
				var value domain.UserSettings
				if err := unmarshalMetadataRecord(raw, &value); err != nil {
					return err
				}
				data.UserSettings = map[string]domain.UserSettings{key: value}
			case "teamSettings":
				var value domain.TeamSettings
				if err := unmarshalMetadataRecord(raw, &value); err != nil {
					return err
				}
				data.TeamSettings[key] = value
			}
			return nil
		}); err != nil {
			return err
		}
		clear(keys)
	}
	raw, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, &data.WorkspaceSettings)
}

func (r *discussionWriteInputs) inlineActionValue(ctx context.Context, field string, dst any) error {
	a := r.small
	var raw []byte
	if err := a.tx.QueryRowContext(ctx, "SELECT "+a.store.jsonText("data", field)+" FROM workspace_states WHERE workspace_key=?", a.workspace).Scan(&raw); err != nil {
		return err
	}
	if err := r.owner.reserve(ctx, uint64(len(raw))*8+1024); err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}

func (r *discussionWriteInputs) actionOutputs(ctx context.Context, raw json.RawMessage, publication *metadataLogicalPublication) (*metadataAggregatePublication, error) {
	a, id := r.small, r.write.IssueID
	ref := eventAggregateRef(r.event, id)
	if ref.Kind == "issues" {
		return a.store.prepareMetadataAggregateResolvedOutputs(ctx, func(bool) (metadataAggregateNode, error) {
			return metadataAggregateNativeNode{reflect.ValueOf(&r.data.Issues[0]).Elem()}, nil
		}, id, false, raw, r.event, true)
	}
	// Imported milestone IDs retain the earlier embedded-entity lookup.
	source := a.source
	if publication != nil {
		source = publication.candidate
	}
	overlay, err := boundedDiscussionEventSource(ctx, source, *r.data)
	if err != nil {
		return nil, err
	}
	defer overlay.Release()
	return a.store.prepareMetadataAggregatePublication(ctx, metadataAggregateImage{Source: source}, metadataAggregateImage{Source: overlay}, ref, false, raw, r.event)
}
