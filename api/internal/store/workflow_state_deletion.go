package store

import (
	"context"
	"encoding/json"
	"errors"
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
	workspace = s.ResolveWorkspaceKey(workspace)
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
		current, ok := s.workspaces[workspace]
		if !ok {
			return ErrAuthForbidden
		}
		lock := s.lockClause()
		metadata := domain.Bootstrap{TeamSettings: make(map[string]domain.TeamSettings)}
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
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		// One counter covers both parent links and inheritance, including teams
		// added since the last install. Read it before projecting the links.
		versions, err := (issueCreateSession{workspace: workspace}).readWorkflowVersions(ctx, tx, "")
		if err != nil {
			return err
		}
		if inline, err := metadataFieldStoredInline(ctx, tx, tx.dialect, workspace, "teamSettings"); err != nil {
			return err
		} else if inline {
			return ErrMetadataFieldInline
		}
		parent := s.writeNameSQL("parentTeamId")
		query := "SELECT record_key,COALESCE(" + parent + ",''),COALESCE(" + s.jsonText("data", "inheritWorkflowStatuses") + ",'false')" +
			" FROM workspace_metadata_records WHERE workspace_key=? AND field='teamSettings' AND (record_key=? OR " + parent + " IS NOT NULL)"
		rows, err = tx.QueryContext(ctx, query, workspace, teamID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var settings domain.TeamSettings
			if err := rows.Scan(&settings.TeamID, &settings.ParentTeamID, &settings.InheritWorkflowStatuses); err != nil {
				rows.Close()
				return err
			}
			metadata.TeamSettings[settings.TeamID] = settings
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		teamClause, teamArgs := deletionTeamClause(metadata.TeamSettings, teamID)
		// Take the shared counter last, after issue pages and the state
		// deletion's own version writes. A conflict rolls back every page.
		verify := func(result error) error {
			if err := fenceFieldVersions(tx, workspace, []string{"teamSettings"}, versions); err != nil {
				return err
			}
			return result
		}
		state, replacement, err := validate(&metadata, false)
		if err != nil {
			return verify(err)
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
			return verify(err)
		}
		if count > 0 && replacement == nil {
			return fmt.Errorf("replacement state missing")
		}
		if replacement != nil && (replacement.ID == state.ID || replacement.TeamID != teamID) {
			return ErrAuthForbidden
		}
		progress := map[string]bool{}
		var migrated int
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
				if err := errors.Join(rows.Err(), rows.Close()); err != nil {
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
				migrated += len(batch)
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='states' AND record_key=?`, workspace, state.ID); err != nil {
			return err
		}
		if err := verify(nil); err != nil {
			return err
		}
		replacementID := ""
		if replacement != nil {
			replacementID = replacement.ID
		}
		payload, err := json.Marshal(map[string]any{"teamId": teamID, "stateId": state.ID, "replacementStateId": replacementID, "affectedIssueCount": migrated})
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

func deletionTeamClause(settings map[string]domain.TeamSettings, teamID string) (string, []any) {
	teams := []string{teamID}
	for candidateID := range settings {
		if owner, ok := domain.WorkflowOwner(settings, candidateID); ok && candidateID != teamID && owner == teamID {
			teams = append(teams, candidateID)
		}
	}
	return bindList("team_id", teams)
}

const deletionIssueMinBytes = 1360

// DeletionTooLarge uses counters only as a hint and checks matching rows in one snapshot.
// A refusal reflects the committed rows at the time of the check. A retry
// after another deletion commits can succeed.
func (s *SQLiteStore) DeletionTooLarge(ctx context.Context, workspace, id, teamID string, validate func(*domain.Bootstrap, bool) (domain.WorkflowState, *domain.WorkflowState, error)) bool {
	limit := int64(s.db.maxTransactionBytes)
	where, scope, args := "project_id=?", "scope_type='project' AND scope_id=?", []any{workspace, id}
	if validate != nil {
		scope, args = "scope_type='workspace' AND scope_id='' AND state_id IN (?,?)", append(args, teamID+"_"+id)
	}
	var count, minimum int64
	if err := s.db.QueryRowContext(ctx, "SELECT COALESCE(SUM(total),0) FROM issue_scope_counts WHERE workspace_key=? AND "+scope, args...).Scan(&count); err != nil || count <= limit/2048 {
		return false
	}
	if validate != nil {
		read, release, err := s.BeginWorkspaceRead(WithMetadataRecords(ctx, MetadataRecordScope{}), workspace)
		if err != nil {
			return false
		}
		defer release()
		ctx = read
		_, data, _ := s.workspaceReadSource(ctx, workspace)
		// Bound both collections across pages, leaving room in the 2 MiB
		// snapshot reservation for the workspace root and validation copies.
		const maxHeaders = 128
		stringBytes := 0
		data.TeamSettings = make(map[string]domain.TeamSettings)
		flag := func(name string) string { return "COALESCE(" + s.jsonText("data", name) + ",'false')" }
		parent, owner := s.writeNameSQL("parentTeamId"), s.writeNameSQL("teamId")
		headers := "SELECT field,record_key,COALESCE(" + owner + ",''),COALESCE(" + s.writeNameSQL("type") + ",'')," + flag("default") + "," + flag("reserved") + ",COALESCE(" + parent + ",'')," + flag("inheritWorkflowStatuses") +
			" FROM workspace_metadata_records WHERE workspace_key=? AND ((field='states' AND " + owner + "=?)" +
			" OR (field='teamSettings' AND (" + owner + "=? OR " + parent + " IS NOT NULL))) ORDER BY field,record_key LIMIT ? OFFSET ?"
		for offset, n := 0, MetadataRecordBatchMaxKeys; n == MetadataRecordBatchMaxKeys; offset += n {
			rows, err := s.db.QueryContext(ctx, headers, workspace, teamID, teamID, MetadataRecordBatchMaxKeys, offset)
			if err != nil {
				return false
			}
			n = 0
			for rows.Next() {
				var field, key string
				var state domain.WorkflowState
				var settings domain.TeamSettings
				if rows.Scan(&field, &key, &state.TeamID, &state.Type, &state.Default, &state.Reserved, &settings.ParentTeamID, &settings.InheritWorkflowStatuses) != nil {
					rows.Close()
					return false
				}
				stringBytes += len(key) + len(state.TeamID) + len(state.Type) + len(settings.ParentTeamID)
				if offset+n >= maxHeaders || stringBytes > 128<<10 {
					rows.Close()
					return false
				}
				if field == "states" {
					state.ID = key
					data.States = append(data.States, state)
				} else {
					settings.TeamID = state.TeamID
					data.TeamSettings[key] = settings
				}
				n++
			}
			if rows.Close() != nil || rows.Err() != nil {
				return false
			}
		}
		state, _, err := validate(&data, true)
		if err != nil {
			return false
		}
		clause, teams := deletionTeamClause(data.TeamSettings, teamID)
		where, args = "state_id=? AND "+clause, append([]any{workspace, state.ID}, teams...)
	}
	// Detail and list with archivedAt or statusChangedAt cost >=525+542,
	// issue tuple, scalars and dates 41+64+60, history tuple, kind, date
	// and JSON >=21+19+20+80. Each string is in both JSONs and a column,
	// with three more copies of the ID in history and two workspace keys.
	query := "SELECT SUM(?+3*(2*LENGTH(id)+LENGTH(identifier)+LENGTH(team_id)+LENGTH(creator_id)+LENGTH(title))) FROM issue_records WHERE workspace_key=? AND " + s.deletionTextIDSQL() + " AND " + where
	return s.db.QueryRowContext(ctx, query, append([]any{deletionIssueMinBytes + 2*len(workspace)}, args...)...).Scan(&minimum) == nil && minimum > limit
}
