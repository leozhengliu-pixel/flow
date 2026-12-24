package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// TryRecordTeamMemberAudit records the audit for an already committed
// membership change. This does not change membership or run a callback.
// Only a refusal before writing may use the legacy mutation.
func (s *SQLiteStore) TryRecordTeamMemberAudit(ctx context.Context, workspace, workspaceID, teamID string, entries []domain.AuditLogEntry) (bool, error) {
	actor, ok := actorFromContext(ctx)
	field, _ := metadataAggregatePrefixField(teamID)
	if !ok || actor.ID == "" || workspace == "" || workspaceID == "" || field != "teams" ||
		strings.ContainsRune(teamID, '\x00') || strings.ContainsRune(workspace, '\x00') ||
		len(entries) == 0 || !s.BoundedMetadataEnabled() || !s.metadataResidency.requireCoverage || !s.RecordJournalReady() {
		return false, nil
	}
	for _, entry := range entries {
		if entry.Actor.ID != actor.ID || entry.ResourceType != "team_member" {
			return false, nil
		}
	}
	ctx, err := s.LiveEventContext(ctx)
	if err != nil {
		return true, err
	}
	// As in mutateFull, an actor who just left still gets attributed.
	if _, _, err := s.mutationActorAccess(ctx, workspaceID, actor.ID); err != nil && !errors.Is(err, ErrAuthForbidden) {
		return true, err
	}
	ctx, release, err := s.tryMetadataWork(ctx, 8<<20, true)
	if err != nil {
		return false, nil
	}
	defer release()
	var handled bool
	remaining := fullMutationAttempts
	err = mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
		remaining--
		var err error
		handled, err = s.recordTeamMemberAuditAttempt(ctx, workspace, workspaceID, teamID, entries)
		// Membership already committed. Retry a rolled-back lock wait here
		// since the caller cannot repeat the membership change.
		if remaining > 0 && !errors.Is(err, ErrCommitOutcomeUnknown) && (databaseLockWait(err) || sqliteBusy(err)) {
			return ErrConcurrentWrite
		}
		return err
	}, nil)
	return handled, err
}

func (s *SQLiteStore) recordTeamMemberAuditAttempt(ctx context.Context, workspace, workspaceID, teamID string, entries []domain.AuditLogEntry) (bool, error) {
	tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
	if err != nil {
		return true, err
	}
	defer tx.Rollback()
	if err := tx.lockSQLiteOAuthWriter(ctx); err != nil {
		return true, err
	}

	// Pin the mode and the actual workspace identity before reading any
	// projection. This transaction writes no policy and never upgrades.
	lock := authzEpochLockClause(tx.dialect, authzEpochShared)
	var generation, key, id string
	if err := tx.QueryRowContext(ctx, `SELECT generation FROM record_journal_mode WHERE id=1 AND enabled=1`+lock).Scan(&generation); err != nil {
		return true, err
	}
	err = tx.QueryRowContext(ctx, `SELECT workspace_key,workspace_id FROM workspace_states WHERE workspace_key=?`+lock, workspace).Scan(&key, &id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (id != workspaceID || key != workspace) {
		return true, ErrResourceAccessChanged
	}
	if err != nil {
		return true, err
	}
	var epoch int64
	err = tx.QueryRowContext(ctx, `SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?`+lock, workspaceID).Scan(&epoch)
	if errors.Is(err, sql.ErrNoRows) && tx.dialect != "sqlite" {
		return false, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return true, err
	}
	if err := s.checkAuthorizationJournal(ctx, tx, workspace); err != nil {
		return true, err
	}
	team, err := s.readTeam(ctx, tx, workspace, teamID)
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrMetadataRecordQuery) || errors.Is(err, ErrMetadataPageBudget) || errors.Is(err, ErrMetadataWorkBudget) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	raw, err := json.Marshal(map[string]int{"auditEntries": len(entries)})
	if err != nil {
		return true, err
	}
	event := domain.DomainEvent{
		ID: idgen.New("evt_"), Type: "team_member.updated", AggregateID: teamID,
		Payload: raw, CreatedAt: time.Now().UTC(),
	}
	request, _ := AuditRequestFrom(ctx)
	collector := &auditCollector{
		workspaceKey: workspace, workspaceID: workspaceID,
		request: request, pending: stagedAuditEntries(nil, entries),
	}
	// insertDomainEvent binds this collector to the transaction. Commit
	// flushes the chain alongside the durable event and delivery work.
	_, err = insertDomainEvent(context.WithValue(ctx, auditCollectorKey{}, collector), tx, domainEventRow{
		ID: event.ID, Type: event.Type, AggregateID: teamID, Payload: raw,
		CreatedAt: event.CreatedAt.Format(time.RFC3339Nano), WorkspaceID: workspaceID, WorkspaceKey: workspace,
	})
	if err != nil {
		return true, err
	}
	if err := tx.Commit(); err != nil {
		return true, err
	}
	s.publishMutation(ctx, workspace, event, enrichRealtimePayload(raw, realtimeJSONValue(team), event.Type))
	return true, nil
}
