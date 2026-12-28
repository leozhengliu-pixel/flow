package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

type issueQueryMembership struct {
	Role  string
	Teams []domain.TeamMember
}

// Only the principal's memberships can be keyed by the authorization epoch.
// Profile edits need not advance it. Read the profile live with the stamp.
func (s *SQLiteStore) issueQueryViewer(ctx context.Context, workspace, workspaceID, userID string) (domain.User, issueQueryMembership, error) {
	if workspace != "" && userID != "" && s.RecordJournalReady() && !strings.HasPrefix(userID, "app_") {
		if epoch := s.searchViewerEpoch(ctx, workspace, workspaceID); epoch != "" {
			if cache, ok := s.coordinator.(sharedResultCache); ok && cache.SharedCacheEnabled() && cache.SharedCacheViewerEnabled() {
				// Keep flights separate. A live fill may need the connection
				// held by this snapshot. Read the profile even on cache hits.
				key := cache.SharedCacheKey(workspace, "viewer", "snapshot.1", workspaceID, userID, epoch)
				ctx = coordination.WithoutCacheFillWait(ctx)
				membership, err := s.cachedIssueMembership(ctx, cache, key, workspaceID, userID, func(ctx context.Context) bool {
					// Every fill uses the original repeatable snapshot. An
					// independent live probe here could exhaust the pool.
					return s.searchViewerEpoch(ctx, workspace, workspaceID) == epoch
				})
				if err != nil {
					return domain.User{}, issueQueryMembership{}, err
				}
				user, err := s.authUserByID(ctx, userID)
				return user, membership, err
			}
		} else if cache := s.sharedResults(ctx); cache != nil && cache.SharedCacheViewerEnabled() {
			user, generation, epoch, err := s.readIssueViewerEpoch(ctx, workspaceID, userID)
			if err == nil && generation != "" {
				version := "1." + strconv.FormatInt(epoch, 10)
				stamp := generation + ":" + strconv.FormatInt(epoch, 10)
				key := cache.SharedCacheKey(workspace, "viewer", version, workspaceID, userID, generation)
				membership, err := s.cachedIssueMembership(ctx, cache, key, workspaceID, userID, func(ctx context.Context) bool {
					current, err := s.AuthzEpoch(ctx, workspaceID)
					return err == nil && current == stamp
				})
				return user, membership, err
			}
		}
	}
	var state *issueSnapshotState
	pinned := workspace != "" && workspaceID != "" && userID != "" && !isApplicationUserID(userID) && s.pinnedIssueViewer(ctx, workspace, workspaceID)
	if pinned {
		state = s.pinnedSnapshotState(ctx, workspace, workspaceID)
		if user, role, teams, ok := state.principalFor(userID); ok {
			return user, issueQueryMembership{Role: role, Teams: teams}, nil
		}
	}
	if s.dialect != "sqlite" {
		return s.joinedIssueViewer(ctx, workspaceID, userID, state, pinned)
	}
	if pinned {
		browser := state != nil && state.matchesBrowserActor(userID)
		user, role, teams, err := s.readResourcePrincipal(ctx, workspaceID, userID, browser)
		if err == nil {
			if browser {
				state.rememberPrincipal(user, role, teams)
				return user, issueQueryMembership{Role: role, Teams: teams}, nil
			}
			membership, err := s.readIssueMemberships(ctx, workspaceID, userID, role)
			return user, membership, err
		}
		if !errors.Is(err, ErrAuthForbidden) {
			return domain.User{}, issueQueryMembership{}, err
		}
		// Distinguish a missing account from a missing or inactive membership.
	}
	role, status, err := s.WorkspaceRole(ctx, workspaceID, userID)
	if err != nil {
		return domain.User{}, issueQueryMembership{}, err
	}
	if status != "active" {
		return domain.User{}, issueQueryMembership{}, ErrAuthForbidden
	}
	user, err := s.authUserByID(applicationPolicyContext(ctx, userID, workspaceID), userID)
	if err != nil {
		return user, issueQueryMembership{}, err
	}
	membership, err := s.readIssueMemberships(ctx, workspaceID, userID, role)
	return user, membership, err
}

func (s *SQLiteStore) joinedIssueViewer(ctx context.Context, workspaceID, userID string, state *issueSnapshotState, pinned bool) (domain.User, issueQueryMembership, error) {
	// Return one profile followed by narrow team rows. Bind the original
	// IDs independently, including the spelling used for TeamMember.UserID.
	member, args := streamWorkspaceQuery(ctx, "SELECT role,status FROM workspace_memberships WHERE workspace_id=? AND user_id=?", workspaceID, userID)
	query := `SELECT 0 AS kind,u.id,u.email,u.name,u.display_name,u.avatar_url,u.email_verified_at,u.active,u.deleted_at,m.role,m.status,NULL AS team_id
		FROM (` + member + `) m LEFT JOIN auth_users u ON u.id=?
		UNION ALL SELECT 1,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,role,NULL,team_id
		FROM team_memberships WHERE workspace_id=? AND user_id=? ORDER BY kind,team_id`
	var user domain.User
	var membership issueQueryMembership
	var found bool
	var profile accessProfile
	var kind int
	var role string
	var status, team sql.NullString
	dest := append([]any{&kind}, profile.columns()...)
	dest = append(dest, &role, &status, &team)
	err := s.db.visitAuthorizationRows(ctx, telemetry.AuthorizationPrincipal, telemetry.PresenceMembership, query, append(args, userID, workspaceID, userID), func(rows *sql.Rows) error {
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		if kind == 0 {
			if status.String != "active" {
				return ErrAuthForbidden
			}
			if !profile.id.Valid {
				return sql.ErrNoRows
			}
			user, membership.Role, found = profile.user(), role, true
		} else if found {
			membership.Teams = append(membership.Teams, domain.TeamMember{UserID: userID, TeamID: team.String, Role: role})
		}
		return nil
	})
	if err != nil {
		return domain.User{}, issueQueryMembership{}, err
	}
	if !found {
		return domain.User{}, issueQueryMembership{}, ErrAuthForbidden
	}
	policyID := userID
	if pinned {
		policyID = user.ID
	}
	if err := s.decorateAppUser(applicationPolicyContext(ctx, policyID, workspaceID), &user); err != nil {
		return user, issueQueryMembership{}, err
	}
	if state != nil && state.matchesBrowserActor(userID) {
		state.rememberPrincipal(user, membership.Role, membership.Teams)
	}
	return user, membership, nil
}

// AgentRunActor looks up the account first and binds the role to its stored
// ID. The caller checks account eligibility before workspace policy.
func (s *SQLiteStore) AgentRunActor(ctx context.Context, workspaceID, userID string) (domain.User, string, string, error) {
	if s.dialect == "sqlite" {
		user, err := s.UserByID(ctx, userID)
		if err != nil || !user.Active || user.App {
			return user, "", "", err
		}
		role, status, err := s.WorkspaceRole(ctx, workspaceID, user.ID)
		if errors.Is(err, ErrAuthForbidden) {
			err = nil // A missing membership has no active status.
		}
		return user, role, status, err
	}
	return s.joinedRunActor(ctx, workspaceID, userID)
}

func (s *SQLiteStore) joinedRunActor(ctx context.Context, workspaceID, userID string) (domain.User, string, string, error) {
	var profile accessProfile
	var role, status sql.NullString
	query, args := streamWorkspaceQuery(ctx, `SELECT u.id,u.email,u.name,u.display_name,u.avatar_url,u.email_verified_at,u.active,u.deleted_at,m.role,m.status
		FROM auth_users u LEFT JOIN workspace_memberships m ON m.workspace_id=? AND m.user_id=u.id`, workspaceID)
	err := s.db.scanAuthorizationRow(ctx, s.db, telemetry.AuthorizationPrincipal, telemetry.PresenceUser, query+" WHERE u.id=?", append(args, userID), append(profile.columns(), &role, &status)...)
	user := profile.user()
	if err == nil {
		err = s.decorateAppUser(ctx, &user)
	}
	return user, role.String, status.String, err
}

func (s *SQLiteStore) cachedIssueMembership(ctx context.Context, cache sharedResultCache, key, workspaceID, userID string, current func(context.Context) bool) (issueQueryMembership, error) {
	return sharedJSONResult(ctx, cache, key, func(ctx context.Context) (issueQueryMembership, error) {
		role, status, err := s.WorkspaceRole(ctx, workspaceID, userID)
		if err != nil {
			return issueQueryMembership{}, err
		}
		if status != "active" {
			return issueQueryMembership{}, ErrAuthForbidden
		}
		return s.readIssueMemberships(ctx, workspaceID, userID, role)
	}, current)
}

func (s *SQLiteStore) readIssueViewerEpoch(ctx context.Context, workspaceID, userID string) (domain.User, string, int64, error) {
	var user domain.User
	var email, verified, deleted sql.NullString
	var generation string
	var active int
	var epoch int64
	query, args := streamWorkspaceQuery(ctx, `SELECT u.id,u.email,u.name,u.display_name,u.avatar_url,u.email_verified_at,u.active,u.deleted_at,m.generation,
		COALESCE((SELECT epoch FROM workspace_authz_epochs a WHERE a.workspace_id=`+recordJournalIdentitySQL(s.dialect, "w.workspace_id")+`),0)
		FROM workspace_states w CROSS JOIN record_journal_mode m JOIN auth_users u ON u.id=?
		WHERE w.workspace_id=? AND m.id=1 AND m.enabled=1`, userID, workspaceID)
	err := s.db.QueryRowContext(ctx, query, args...).
		Scan(&user.ID, &email, &user.Name, &user.DisplayName, &user.AvatarURL, &verified, &active, &deleted, &generation, &epoch)
	user.Email, user.Active, user.EmailVerified, user.Deleted = email.String, active == 1, verified.Valid, deleted.Valid
	return user, generation, epoch, err
}

func (s *SQLiteStore) readIssueMemberships(ctx context.Context, workspaceID, userID, role string) (issueQueryMembership, error) {
	result := issueQueryMembership{Role: role}
	rows, err := s.db.QueryContext(ctx, `SELECT team_id,role FROM team_memberships WHERE workspace_id=? AND user_id=?`, workspaceID, userID)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		member := domain.TeamMember{UserID: userID}
		if err := rows.Scan(&member.TeamID, &member.Role); err != nil {
			return result, err
		}
		result.Teams = append(result.Teams, member)
	}
	return result, rows.Err()
}
