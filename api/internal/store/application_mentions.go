package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
)

// applicationReadsTeamTx reports whether the stored installation may read the
// team. An unselected team needs its own record for all teams and its
// ancestors as well for all public teams.
func applicationReadsTeamTx(ctx context.Context, tx *sqlTx, workspace string, app domain.ApplicationInstallation, id string) (bool, error) {
	if slices.Contains(app.TeamIDs, id) {
		return true, nil
	}
	if !app.AllTeams && !app.AllPublicTeams {
		return false, nil
	}
	teams, settings := []domain.Team{}, map[string]domain.TeamSettings{}
	for next := id; next != ""; next = settings[next].ParentTeamID {
		if _, seen := settings[next]; seen {
			break
		}
		team, policy, found, err := teamAccessRecordsTx(ctx, tx, workspace, next)
		if err != nil {
			return false, err
		}
		if !found {
			break
		}
		teams, settings[next] = append(teams, team), policy
		if app.AllTeams {
			break
		}
	}
	app.ResolveTeamAccess(teams, settings)
	return slices.Contains(app.GrantedTeamIDs, id), nil
}

// teamAccessRecordsTx reads what a team and its settings say about access.
func teamAccessRecordsTx(ctx context.Context, tx *sqlTx, workspace, id string) (team domain.Team, settings domain.TeamSettings, found bool, err error) {
	match := (&SQLiteStore{dialect: tx.dialect}).metadataRecordKeyEquals("record_key", "?")
	rows, err := tx.QueryContext(ctx, `SELECT field,data FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('teams','teamSettings') AND `+match, workspace, id)
	if err != nil {
		return team, settings, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var field string
		var raw []byte
		if err := rows.Scan(&field, &raw); err != nil {
			return team, settings, false, err
		}
		var record struct {
			Private               bool       `json:"private"`
			RetiredAt             *time.Time `json:"retiredAt"`
			ArchivedAt            *time.Time `json:"archivedAt"`
			ParentTeamID          string     `json:"parentTeamId"`
			Access                string     `json:"access"`
			MembershipRestriction string     `json:"membershipRestriction"`
		}
		release, err := reserveIssueRecordDecoding(ctx, issueRecordWriteAdmission(ctx), raw)
		if err != nil {
			return team, settings, false, err
		}
		err = json.Unmarshal(raw, &record)
		release()
		if err != nil {
			return team, settings, false, err
		}
		if field == "teams" {
			found, team = true, domain.Team{ID: id, Private: record.Private, RetiredAt: record.RetiredAt, ArchivedAt: record.ArchivedAt}
		} else {
			settings.ParentTeamID, settings.Access, settings.MembershipRestriction = record.ParentTeamID, record.Access, record.MembershipRestriction
		}
	}
	return team, settings, found, rows.Err()
}

func syncApplicationMentions(ctx context.Context, tx *sqlTx, workspace, resource string, raw []byte) error {
	var comment domain.Comment
	if err := json.Unmarshal(raw, &comment); err != nil {
		return err
	}
	if comment.User.App || strings.HasPrefix(comment.User.ID, "app_") {
		return nil
	}
	ids := map[string]bool{}
	var visit func(any, int)
	visit = func(value any, depth int) {
		if depth > 64 {
			return
		}
		switch v := value.(type) {
		case map[string]any:
			if v["type"] == "mention" {
				// Only user mentions name an app user; an issue or document id is never one.
				if attrs, ok := v["attrs"].(map[string]any); ok && domain.IsUserMention(attrs) {
					if id, ok := attrs["id"].(string); ok && strings.HasPrefix(id, "app_") {
						ids[id] = true
					}
				}
			}
			if content, ok := v["content"]; ok {
				visit(content, depth+1)
			}
		case []any:
			for _, child := range v {
				visit(child, depth+1)
			}
		}
	}
	visit(comment.BodyData, 0)
	if len(ids) == 0 {
		return nil
	}
	if len(ids) > 20 {
		return ErrIssueQuery
	}
	var issueRaw []byte
	err := tx.QueryRowContext(ctx, `SELECT list_data FROM issue_records WHERE workspace_key=? AND id=?`, workspace, resource).Scan(&issueRaw)
	resourceType := "issue"
	var teamIDs []string
	if errors.Is(err, sql.ErrNoRows) {
		var field string
		err = tx.QueryRowContext(ctx, `SELECT field,data FROM workspace_metadata_records WHERE workspace_key=? AND record_key=? AND field IN ('documents','projects')`, workspace, resource).Scan(&field, &issueRaw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var metadata struct {
			TeamIDs    []string `json:"teamIds"`
			ProjectIDs []string `json:"projectIds"`
			IssueID    string   `json:"issueId"`
		}
		if err := json.Unmarshal(issueRaw, &metadata); err != nil {
			return err
		}
		teamIDs = metadata.TeamIDs
		if metadata.IssueID != "" {
			// A document attached to an issue belongs to the issue's team.
			var raw []byte
			if err := tx.QueryRowContext(ctx, `SELECT list_data FROM issue_records WHERE workspace_key=? AND id=?`, workspace, metadata.IssueID).Scan(&raw); err == nil {
				var issue domain.Issue
				if json.Unmarshal(raw, &issue) == nil && issue.Team.ID != "" {
					teamIDs = append(teamIDs, issue.Team.ID)
				}
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if len(metadata.ProjectIDs) > 0 {
			clause, args := bindList("record_key", metadata.ProjectIDs)
			args = append([]any{workspace}, args...)
			rows, err := tx.QueryContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND `+clause, args...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var raw []byte
				var project domain.Project
				if err := rows.Scan(&raw); err != nil {
					rows.Close()
					return err
				}
				if err := json.Unmarshal(raw, &project); err != nil {
					rows.Close()
					return err
				}
				teamIDs = append(teamIDs, project.TeamIDs...)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
		}
		if field == "documents" {
			resourceType = "document"
		} else {
			resourceType = "project"
		}
		if resourceType == "document" && len(teamIDs) == 0 {
			// A workspace document (no team, project or issue) is open to every member: an agent that can work in
			// any of the workspace's teams answers there.
			rows, err := tx.QueryContext(ctx, `SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='teams' ORDER BY record_key`, workspace)
			if err != nil {
				return err
			}
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					rows.Close()
					return err
				}
				teamIDs = append(teamIDs, id)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
		}
	} else if err != nil {
		return err
	} else {
		var issue domain.Issue
		if err := json.Unmarshal(issueRaw, &issue); err != nil {
			return err
		}
		teamIDs = []string{issue.Team.ID}
	}
	var role string
	if err := tx.QueryRowContext(ctx, `SELECT m.role FROM workspace_memberships m JOIN workspace_states w ON w.workspace_id=m.workspace_id WHERE w.workspace_key=? AND m.user_id=? AND m.status='active'`, workspace, comment.User.ID).Scan(&role); err != nil {
		return err
	}
	if role == "guest" {
		var policy []byte
		if err := tx.QueryRowContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='workspaceSettings' AND record_key='preventGuestAgents'`, workspace).Scan(&policy); err == nil && string(policy) == "true" {
			return nil
		}
	}
	for id := range ids {
		var app domain.ApplicationInstallation
		var raw []byte
		if err := tx.QueryRowContext(ctx, `SELECT data FROM application_installations WHERE workspace_key=? AND user_id=?`, workspace, id).Scan(&raw); errors.Is(err, sql.ErrNoRows) {
			continue
		} else if err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &app); err != nil {
			return err
		}
		teamID := ""
		for _, id := range teamIDs {
			readable, err := applicationReadsTeamTx(ctx, tx, workspace, app, id)
			if err != nil {
				return err
			}
			if readable {
				teamID = id
				break
			}
		}
		if !app.Active || teamID == "" || !slices.Contains(app.Scopes, "app:mentionable") {
			continue
		}
		// An agent's own comment (written as the person it acts for) that names the agent does not start another
		// session of it: a reply that mentions itself would otherwise answer itself.
		if comment.BotActor != nil && app.ClientID != "" && comment.BotActor.ID == app.ClientID {
			continue
		}
		taskID := fmt.Sprintf("mention_%x", sha256.Sum256([]byte(workspace+":"+comment.ID+":"+id)))
		task := domain.AgentTask{ID: taskID, CommentID: comment.ID, WorkspaceKey: workspace, ResourceType: resourceType, ResourceID: resource, TeamID: teamID, AppUserID: id, CreatorID: comment.User.ID, Status: "pending", Prompt: comment.Body, Trigger: "mention", Version: 1, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
		if resourceType == "issue" {
			task.IssueID = resource
		}
		raw, err := json.Marshal(task)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO application_agent_tasks(id,workspace_key,issue_id,app_user_id,status,version,data,created_at) VALUES(?,?,?,?,?,1,?,?) ON CONFLICT(id) DO NOTHING`, task.ID, workspace, resource, id, "pending", raw, formatStoredTime(task.CreatedAt)); err != nil {
			return err
		}
	}
	return nil
}
