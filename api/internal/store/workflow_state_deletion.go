package store

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// DeleteWorkflowStateRecords only loads the state catalog and matching issues.
// The transaction keeps the state, issue records, list projections and counters
// consistent; a failed batch cannot leave a partially migrated workflow.
func (s *SQLiteStore) DeleteWorkflowStateRecords(ctx context.Context, workspace, teamID string, validate func(*domain.Bootstrap, bool) (domain.WorkflowState, *domain.WorkflowState, error)) error {
	var event domain.DomainEvent
	apply := func(ctx context.Context) error {
		var tx *sqlTx
		var err error
		if s.metadataResidency == nil {
			tx, err = s.lockWorkspaceWritesTx(ctx)
			if err != nil {
				return err
			}
			defer s.unlockWorkspaceWrites()
		} else {
			// Bounded: the states live in the installed logical source, so
			// the deletion publishes it as a COLD legacy write does (from the
			// records it changed, or reloaded), under the same write lock.
			// (Nothing committed leaves the stored stamp, and so the installed
			// generation, as they were: the publication is then a no-op.)
			if err := s.writeMu.LockContext(ctx); err != nil {
				return err
			}
			var base *coldPublishBase
			defer func() {
				s.publishColdLegacyWriteLocked(ctx, workspace, true, base)
				base.release()
				s.writeMu.Unlock()
			}()
			if workspace == "" {
				s.mu.RLock()
				workspace = s.lastWorkspaceKey
				s.mu.RUnlock()
			}
			var reason string
			if base, reason = s.captureColdPublishBase(ctx, workspace); base == nil {
				noteColdPublishFallback(reason)
			}
			// Count references committed by writers that held a shared state
			// lock while this transaction was acquiring the catalog.
			tx, err = s.db.BeginTx(ctx, s.recordTxOptions())
			if err != nil {
				return err
			}
			s.mu.Lock()
			defer s.mu.Unlock()
		}
		defer tx.Rollback()
		if workspace == "" {
			workspace = s.lastWorkspaceKey
		}
		current, ok := s.workspaces[workspace]
		if !ok {
			return ErrAuthForbidden
		}
		lock := ""
		if s.dialect != "sqlite" {
			lock = " FOR UPDATE"
		}
		metadata := domain.Bootstrap{}
		metadata.Teams = slices.Clone(current.Teams)
		metadata.TeamSettings = current.TeamSettings
		teams := []string{teamID}
		for candidateID, settings := range current.TeamSettings {
			if !settings.InheritWorkflowStatuses || settings.ParentTeamID == "" {
				continue
			}
			seen := map[string]bool{candidateID: true}
			for parent := settings.ParentTeamID; parent != "" && !seen[parent]; parent = current.TeamSettings[parent].ParentTeamID {
				seen[parent] = true
				if parent == teamID {
					teams = append(teams, candidateID)
					break
				}
			}
		}
		teamClause, teamArgs := bindList("team_id", teams)
		rows, err := tx.QueryContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='states' ORDER BY `+rowLockOrder(tx.dialect, "record_key")+lock, workspace)
		if err != nil {
			return err
		}
		for rows.Next() {
			var raw []byte
			var state domain.WorkflowState
			if err := rows.Scan(&raw); err != nil {
				rows.Close()
				return err
			}
			if err := json.Unmarshal(raw, &state); err != nil {
				rows.Close()
				return err
			}
			metadata.States = append(metadata.States, state)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		state, replacement, err := validate(&metadata, false)
		if err != nil {
			return err
		}
		// Never delete a shared legacy default on behalf of one team.
		if state.TeamID != teamID {
			return ErrAuthForbidden
		}
		var count int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM issue_records WHERE workspace_key=? AND state_id=? AND `+teamClause, append([]any{workspace, state.ID}, teamArgs...)...).Scan(&count); err != nil {
			return err
		}
		if _, _, err := validate(&metadata, count > 0); err != nil {
			return err
		}
		if count > 0 && replacement == nil {
			return fmt.Errorf("replacement state missing")
		}
		if replacement != nil && (replacement.ID == state.ID || replacement.TeamID != teamID) {
			return ErrAuthForbidden
		}
		progress := map[string]bool{}
		if count > 0 {
			// The pages follow the list order; the locks follow the ids.
			if err := lockMatchingIssues(ctx, tx, workspace, "state_id=? AND "+teamClause, append([]any{state.ID}, teamArgs...)...); err != nil {
				return err
			}
			lastOrder, lastID, started := float64(0), "", false
			for {
				query := `SELECT data,sort_order,id,` + s.deletionTextIDSQL() + ` FROM issue_records WHERE workspace_key=? AND state_id=? AND ` + teamClause
				args := append([]any{workspace, state.ID}, teamArgs...)
				if started {
					query += ` AND (sort_order>? OR (sort_order=? AND id>?))`
					args = append(args, lastOrder, lastOrder, lastID)
				}
				rows, err := tx.QueryContext(ctx, query+` ORDER BY sort_order,id LIMIT 100`+lock, args...)
				if err != nil {
					return err
				}
				batch := []domain.Issue{}
				var page deletionIssuePage
				for rows.Next() {
					var raw []byte
					var issue domain.Issue
					var textID bool
					if err := rows.Scan(&raw, &lastOrder, &lastID, &textID); err != nil {
						rows.Close()
						return err
					}
					if err := json.Unmarshal(raw, &issue); err != nil {
						rows.Close()
						return err
					}
					page.add(lastID, raw, textID)
					batch = append(batch, issue)
				}
				err = rows.Err()
				rows.Close()
				if err != nil {
					return err
				}
				if len(batch) == 0 {
					break
				}
				started = true
				for i := range batch {
					issue := &batch[i]
					now := time.Now().UTC()
					if issue.Project != nil && issue.Project.ID != "" && issue.State.Type != replacement.Type {
						progress[issue.Project.ID] = true
					}
					issue.State = *replacement
					issue.StatusChangedAt = &now
					if replacement.Type == "started" && issue.StartedAt == nil {
						issue.StartedAt = &now
					}
					switch replacement.Type {
					case "completed":
						issue.CompletedAt, issue.CanceledAt = &now, nil
					case "canceled":
						issue.CanceledAt, issue.CompletedAt = &now, nil
					default:
						issue.CompletedAt, issue.CanceledAt = nil, nil
					}
					issue.Version++
					issue.UpdatedAt = now
				}
				if err := s.writeDeletionIssuePage(ctx, tx, workspace, batch, page); err != nil {
					return err
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='states' AND record_key=?`, workspace, state.ID); err != nil {
			return err
		}
		replacementID := ""
		if replacement != nil {
			replacementID = replacement.ID
		}
		payload, err := json.Marshal(map[string]any{"teamId": teamID, "stateId": state.ID, "replacementStateId": replacementID, "affectedIssueCount": count})
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		event = domain.DomainEvent{ID: idgen.New("evt_"), Type: "workflow_state.deleted", AggregateID: state.ID, Payload: payload, CreatedAt: now}
		// Publish one rebuild per affected project with the deletion event.
		tx.progressJobs = sortedKeys(progress)
		if _, err := insertDomainEvent(ctx, tx, domainEventRow{ID: event.ID, Type: event.Type, AggregateID: event.AggregateID, Payload: []byte(payload), PreviousValues: []byte(nil), CreatedAt: now.Format(time.RFC3339Nano), WorkspaceID: current.Workspace.ID, WorkspaceKey: workspace}); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		current.States = slices.DeleteFunc(slices.Clone(current.States), func(item domain.WorkflowState) bool { return item.ID == state.ID && item.TeamID == teamID })
		s.setWorkspaceLocked(workspace, current)
		return nil
	}
	err := s.workspaceMutationAttempts(ctx, workspace, apply)
	if err != nil {
		return err
	}
	if sink := s.webhook(); sink != nil {
		sink(workspace, event)
	}
	if sink := s.realtime(); sink != nil {
		actor, _ := actorFromContext(ctx)
		sink(workspace, domain.RealtimeEvent{ID: event.ID, Type: event.Type, AggregateID: event.AggregateID, ActorID: actor.ID, ClientID: realtimeClientFromContext(ctx), Payload: event.Payload, CreatedAt: event.CreatedAt})
	}
	return nil
}
