package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Team membership origins (domain.TeamMemberOrigin*) are stored on each
// team_memberships row. Rows written before the column existed take the
// column default, manual; SCIM-managed rows read as scim whatever the column
// says (scim_team_memberships.managed stays the source of truth for what SCIM
// may remove).

var (
	// ErrTeamMemberOriginMismatch: an origin-scoped removal found a
	// membership with a different origin (see TeamMemberOriginMismatchError).
	ErrTeamMemberOriginMismatch = errors.New("team membership has a different origin")
	// ErrTeamOwnerProtected: an origin-scoped (sync) removal never removes a
	// team owner; owners are removed by a person in team settings.
	ErrTeamOwnerProtected = errors.New("team owners are kept by origin-scoped removals; remove the owner role first")
	// ErrInvalidTeamMemberOrigin: an origin outside domain.TeamMemberOrigins,
	// or one Flow sets itself (invitation, scim).
	ErrInvalidTeamMemberOrigin = errors.New("origin must be manual, api or sync")
)

// TeamMemberOriginMismatchError carries the membership's actual origin.
type TeamMemberOriginMismatchError struct{ Origin string }

func (e TeamMemberOriginMismatchError) Error() string {
	return fmt.Sprintf("team membership origin is %q, not the origin this removal is limited to", e.Origin)
}

func (e TeamMemberOriginMismatchError) Unwrap() error { return ErrTeamMemberOriginMismatch }

// addTeamMembershipOrigin is schema migration 7.
func (s *SQLiteStore) addTeamMembershipOrigin(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `ALTER TABLE team_memberships ADD COLUMN origin VARCHAR(16) NOT NULL DEFAULT 'manual'`)
	if err != nil {
		message := strings.ToLower(err.Error())
		if strings.Contains(message, "duplicate column") || strings.Contains(message, "already exists") {
			return nil
		}
	}
	return err
}

// TeamMembershipChangeRequest adds, updates or removes one team membership.
type TeamMembershipChangeRequest struct {
	WorkspaceID string
	TeamID      string
	UserID      string
	// Member false removes the membership.
	Member bool
	Role   string
	// Origin of an added membership (default manual). With SetOrigin it also
	// replaces the origin of an existing membership.
	Origin    string
	SetOrigin bool
	// RequireOrigins limits a removal to memberships with one of these
	// origins; others fail with TeamMemberOriginMismatchError.
	RequireOrigins []string
	// MembershipCountHint is the sync roster count for this user. It only
	// selects a query plan. Zero means unknown.
	MembershipCountHint int
	// KeepOwners makes a removal fail with ErrTeamOwnerProtected for an owner.
	KeepOwners bool
	// SelfLeave allows the last owner to remove their own membership.
	SelfLeave bool
	// DryRun computes the result without writing; guards that would fail
	// are reported in Kept instead of as errors.
	DryRun bool
	// RetryConcurrentWrites uses the background retry budget for a
	// membership added after the team itself has already committed.
	RetryConcurrentWrites bool
	// Allow decides about every team in which an addition makes the user a new
	// member; ActorID is who asks. Its error refuses to add the user to the
	// request's team. A user who is in that team already keeps outside the
	// parent teams it refuses, and the rest of the change is stored. Nil is for
	// writers that no person asks, such as a directory.
	ActorID string
	Allow   func(TeamMembershipGain) error
	// Creator: the user has just created the team and becomes its member in any
	// case. Allow decides only about the parent teams, as for a user who is in
	// the team already.
	Creator bool
}

// TeamMembershipChangeResult lists what the request changed (or, in a dry
// run, would change). Kept is set when a removal left the member in place.
type TeamMembershipChangeResult struct {
	Changes []domain.TeamMemberChange
	Kept    *domain.TeamMemberKept
}

type individualMembershipSQLKey struct{}

// WithIndividualMembershipSQLForTesting selects the original statement order
// for comparisons through the same request and transaction boundaries.
func WithIndividualMembershipSQLForTesting(ctx context.Context) context.Context {
	if !testing.Testing() {
		return ctx
	}
	return context.WithValue(ctx, individualMembershipSQLKey{}, true)
}

type teamMembershipWriteHookKey struct{}

// WithTeamMembershipWriteHookForTesting runs hook in every membership change
// transaction made with ctx, after its reads and before its first write.
func WithTeamMembershipWriteHookForTesting(ctx context.Context, hook func()) context.Context {
	if !testing.Testing() {
		return ctx
	}
	return context.WithValue(ctx, teamMembershipWriteHookKey{}, hook)
}

// ChangeTeamMembership is SetTeamMembership with origins, removal guards, a
// dry run and the list of changes (including parent-team memberships added
// because the user joined a sub-team) for the audit log.
func (s *SQLiteStore) ChangeTeamMembership(ctx context.Context, request TeamMembershipChangeRequest) (TeamMembershipChangeResult, error) {
	if s.BoundedMetadataEnabled() && !request.Member && !request.DryRun {
		// Admit the legacy issue cleanup before committing a removal, and
		// before taking teamMembershipMu. Its batches borrow the same slot.
		var result TeamMembershipChangeResult
		err := s.withColdMetadataRead(WithColdWork(ctx, "team member cleanup"), func(ctx context.Context, _ *SQLiteStore) error {
			var err error
			result, err = s.removeTeamMembership(ctx, request)
			return err
		})
		return result, err
	}
	if request.Member && (!request.DryRun || request.Allow != nil) {
		return s.addTeamMembership(ctx, request)
	}
	if !request.Member && !request.DryRun {
		return s.removeTeamMembership(ctx, request)
	}
	return s.changeTeamMembership(ctx, request, nil)
}

// removeTeamMembership runs a removal that lost a write race or a deadlock
// again, which wrote nothing, and cleans up once after its commit.
func (s *SQLiteStore) removeTeamMembership(ctx context.Context, request TeamMembershipChangeRequest) (TeamMembershipChangeResult, error) {
	var result TeamMembershipChangeResult
	err := mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
		var err error
		result, err = s.changeTeamMembership(ctx, request, nil)
		return err
	}, nil)
	if err != nil || len(result.Changes) == 0 {
		result.Changes = nil // Only confirmed removals survive a cleanup error.
		return result, err
	}
	workspaceKey, err := s.memberWorkspaceKey(ctx, request.WorkspaceID)
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrAuthForbidden) {
		return result, nil // The removed or replaced workspace has no remaining cleanup for this membership.
	}
	if err != nil {
		return result, err
	}
	return result, s.cleanupTeamMemberData(ctx, workspaceKey, request.TeamID, request.UserID)
}

// chain names the team and its parent teams, nil for those of the installed
// copy.
func (s *SQLiteStore) changeTeamMembership(ctx context.Context, request TeamMembershipChangeRequest, chain []string) (TeamMembershipChangeResult, error) {
	result := TeamMembershipChangeResult{}
	workspaceID, teamID, userID, role := request.WorkspaceID, request.TeamID, request.UserID, request.Role
	if role == "" {
		role = "member"
	}
	if role != "owner" && role != "member" {
		return result, fmt.Errorf("invalid team role")
	}
	origin := domain.TeamMemberOriginManual
	if strings.TrimSpace(request.Origin) != "" {
		if !domain.ValidTeamMemberOrigin(request.Origin) {
			return result, ErrInvalidTeamMemberOrigin
		}
		origin = domain.TeamMemberOriginOrDefault(request.Origin)
	}
	data, _, ok := s.workspaceByID(workspaceID)
	if !ok || !slices.ContainsFunc(data.Teams, func(team domain.Team) bool { return team.ID == teamID }) {
		return result, ErrAuthForbidden
	}
	if chain == nil {
		chain = teamChain(data.TeamSettings, teamID)
	}
	// Read the role in the same transaction as the addition, including
	// on SQLite where the write must use the snapshot that read it.
	s.teamMembershipMu.Lock()
	defer s.teamMembershipMu.Unlock()
	tx, err := s.db.BeginTx(ctx, s.recordTxOptions())
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	workspaceRole, err := lockTeamMembers(ctx, tx, request, chain)
	if err != nil {
		return result, err
	}
	var workspaceKey string
	if request.Member {
		lock := ""
		if !request.DryRun {
			lock = s.documentBodyReadLock()
		}
		if err := tx.QueryRowContext(ctx, "SELECT workspace_key FROM workspace_states WHERE workspace_id=?"+lock, workspaceID).Scan(&workspaceKey); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return result, ErrAuthForbidden
			}
			return result, err
		}
	}
	var currentRole, currentOrigin string
	var currentErr error
	var parent sql.NullString
	if request.Member && !request.DryRun && domain.InheritsParentTeams(workspaceRole) && len(chain) == 1 {
		// The child row is already locked. Check a planned root alongside
		// the existing membership so a role-only edit needs no extra read.
		currentErr = tx.QueryRowContext(ctx, `SELECT m.role,m.origin,`+s.jsonText("t.data", "parentTeamId")+`
			FROM team_memberships m LEFT JOIN workspace_metadata_records t
			ON t.workspace_key=? AND t.field='teamSettings' AND t.record_key=m.team_id
			WHERE m.workspace_id=? AND m.team_id=? AND m.user_id=?`, workspaceKey, workspaceID, teamID, userID).Scan(&currentRole, &currentOrigin, &parent)
	} else {
		currentErr = tx.QueryRowContext(ctx, `SELECT role,origin FROM team_memberships WHERE workspace_id=? AND team_id=? AND user_id=?`, workspaceID, teamID, userID).Scan(&currentRole, &currentOrigin)
	}
	if currentErr != nil && !errors.Is(currentErr, sql.ErrNoRows) {
		return result, currentErr
	}
	exists := currentErr == nil
	if request.Member && !exists && workspaceRole == "app" {
		// Installation grants define direct memberships. Public access alone
		// does not enroll the application in a team.
		var raw []byte
		err := tx.QueryRowContext(ctx, "SELECT data FROM application_installations WHERE workspace_key=? AND user_id=?", workspaceKey, userID).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return result, ErrAuthForbidden
		}
		if err != nil {
			return result, err
		}
		var app domain.ApplicationInstallation
		if err := json.Unmarshal(raw, &app); err != nil {
			return result, err
		}
		if !app.Active || !app.AllTeams && !slices.Contains(app.TeamIDs, teamID) {
			return result, ErrAuthForbidden
		}
	}
	var managed int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM scim_team_memberships WHERE workspace_id=? AND team_id=? AND user_id=? AND managed=1`, workspaceID, teamID, userID).Scan(&managed); err != nil {
		return result, err
	}
	if hook, ok := ctx.Value(teamMembershipWriteHookKey{}).(func()); ok && hook != nil {
		hook()
	}
	if exists {
		currentOrigin = domain.TeamMemberOriginOrDefault(currentOrigin)
		if managed > 0 {
			currentOrigin = domain.TeamMemberOriginSCIM
		}
	}
	teamKey := ""
	if index := slices.IndexFunc(data.Teams, func(team domain.Team) bool { return team.ID == teamID }); index >= 0 {
		teamKey = data.Teams[index].Key
	}
	keep := func(reason string, err error) (TeamMembershipChangeResult, error) {
		result.Kept = &domain.TeamMemberKept{TeamID: teamID, UserID: userID, Role: currentRole, Origin: currentOrigin, Reason: reason}
		if request.DryRun {
			return result, nil
		}
		return result, err
	}
	if !request.Member {
		if !exists {
			result.Kept = &domain.TeamMemberKept{TeamID: teamID, UserID: userID, Reason: domain.TeamMemberKeptNotMember}
			return result, nil
		}
		if managed > 0 {
			return keep(domain.TeamMemberKeptSCIMManaged, ErrManagedTeamMembership)
		}
		if len(request.RequireOrigins) > 0 && !slices.Contains(request.RequireOrigins, currentOrigin) {
			return keep(domain.TeamMemberKeptOriginMismatch, TeamMemberOriginMismatchError{Origin: currentOrigin})
		}
		if request.KeepOwners && currentRole == "owner" {
			return keep(domain.TeamMemberKeptOwner, ErrTeamOwnerProtected)
		}
		if domain.InheritsParentTeams(workspaceRole) {
			// Bound both the number of bindings and their ID bytes. A lone
			// ID always uses the point lookup, even if it exceeds the budget.
			for remaining := descendantTeamIDs(&data, teamID); len(remaining) > 0; {
				end, used := 1, len(remaining[0])
				for end < len(remaining) && end < 100 && len(remaining[end]) <= (16<<10)-used {
					used += len(remaining[end])
					end++
				}
				ids := remaining[:end]
				remaining = remaining[end:]
				var err error
				if len(ids) == 1 {
					var role string
					err = tx.QueryRowContext(ctx, `SELECT role FROM team_memberships WHERE workspace_id=? AND team_id=? AND user_id=?`, workspaceID, ids[0], userID).Scan(&role)
				} else {
					clause, args := bindList("team_id", ids)
					// Keep IN as a residual on the viewer index prefix for small
					// rosters. Keep range lookups for large or unknown rosters.
					if tx.dialect == "mysql" && len(ids) > 16 && request.MembershipCountHint > 0 && request.MembershipCountHint <= 16 {
						clause = "CASE WHEN " + clause + " THEN 1 ELSE 0 END=1"
					}
					var found int
					err = tx.QueryRowContext(ctx, `SELECT 1 FROM team_memberships WHERE workspace_id=? AND user_id=? AND `+clause+` LIMIT 1`, append([]any{workspaceID, userID}, args...)...).Scan(&found)
				}
				if err == nil {
					return keep(domain.TeamMemberKeptSubTeamMember, ErrTeamHasSubteamMembership)
				}
				if !errors.Is(err, sql.ErrNoRows) {
					return result, err
				}
			}
		}
		if currentRole == "owner" && !request.SelfLeave {
			if err := ensureAnotherTeamOwner(ctx, tx, workspaceID, teamID, userID); err != nil {
				if errors.Is(err, ErrLastTeamOwner) {
					return keep(domain.TeamMemberKeptLastOwner, err)
				}
				return result, err
			}
		}
		result.Changes = append(result.Changes, domain.TeamMemberChange{TeamID: teamID, TeamKey: teamKey, UserID: userID, Action: domain.TeamMemberRemoved, RoleBefore: currentRole, Origin: currentOrigin})
		if request.DryRun {
			return result, nil
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM team_memberships WHERE workspace_id=? AND team_id=? AND user_id=?`, workspaceID, teamID, userID); err != nil {
			return result, err
		}
		return result, tx.Commit()
	}
	if managed > 0 {
		return result, ErrManagedTeamMembership
	}
	nextOrigin := origin
	// The roles of whoever asks are read before the first membership row is
	// written: other writers take them in this order, and what the change adds
	// does not count.
	inTeam := exists || request.Creator
	var asking issueQueryMembership
	var missing []domain.TeamMemberChange
	var refused map[string]error
	var settings map[string]domain.TeamSettings
	if inTeam {
		// Re-adding an existing member also restores parent-team memberships
		// it is missing (as the former upsert did), where the caller may add
		// people.
		if missing, err = addTeamAncestorMemberships(ctx, tx, data, chain, userID, workspaceRole, "", true, nil); err != nil {
			return result, err
		}
	}
	// The permission check below also checks the chain. Otherwise
	// confirm every link, even when all planned parents already have
	// this member. An existing root was checked with the child row.
	checksGains := request.Allow != nil && (!inTeam || len(missing) > 0)
	if !checksGains && !request.DryRun && domain.InheritsParentTeams(workspaceRole) && (!exists || len(chain) > 1 || parent.String != "") {
		settings, err := s.lockTeamParentLinks(ctx, tx, workspaceKey, data.TeamSettings, chain)
		if err != nil {
			return result, err
		}
		if stored := teamChain(settings, teamID); !slices.Equal(stored, chain) {
			return result, teamParentsChangedError{stored}
		}
	}
	if checksGains {
		if asking, err = s.readAskingRoles(ctx, tx, request, chain); err != nil {
			return result, err
		}
		// A membership insert advances the epoch. Lock the settings first,
		// even when we learn which parents gained members from the insert.
		settings, err = s.readTeamChain(ctx, tx, workspaceKey, &data, chain, request.DryRun)
		if err != nil {
			return result, err
		}
		if stored := teamChain(settings, teamID); !slices.Equal(stored, chain) {
			return result, teamParentsChangedError{stored}
		}
		if inTeam {
			refused = refusedTeamMembershipGains(request, asking, settings, missing)
		}
	}
	if exists {
		if currentRole == "owner" && role != "owner" {
			if err := ensureAnotherTeamOwner(ctx, tx, workspaceID, teamID, userID); err != nil {
				return result, err
			}
		}
		if currentRole != role {
			result.Changes = append(result.Changes, domain.TeamMemberChange{TeamID: teamID, TeamKey: teamKey, UserID: userID, Action: domain.TeamMemberRoleChanged, RoleBefore: currentRole, RoleAfter: role, Origin: currentOrigin})
		}
		nextOrigin = currentOrigin
		if request.SetOrigin && origin != currentOrigin {
			nextOrigin = origin
			result.Changes = append(result.Changes, domain.TeamMemberChange{TeamID: teamID, TeamKey: teamKey, UserID: userID, Action: domain.TeamMemberOriginChanged, RoleBefore: currentRole, RoleAfter: role, Origin: origin, OriginBefore: currentOrigin})
		}
		if !request.DryRun && len(result.Changes) > 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE team_memberships SET role=?,origin=? WHERE workspace_id=? AND team_id=? AND user_id=?`, role, nextOrigin, workspaceID, teamID, userID); err != nil {
				return result, err
			}
		}
	} else {
		if !request.DryRun {
			added, err := tx.ExecContext(ctx, `INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at,origin) VALUES(?,?,?,?,?,?) ON CONFLICT(workspace_id,team_id,user_id) DO NOTHING`, workspaceID, teamID, userID, role, formatStoredTime(time.Now()), origin)
			if err != nil {
				return result, err
			}
			if count, err := added.RowsAffected(); err != nil {
				return result, err
			} else if count == 0 {
				// Read the committed role and apply the existing-member rules.
				return TeamMembershipChangeResult{}, ErrConcurrentWrite
			}
		}
		result.Changes = append(result.Changes, domain.TeamMemberChange{TeamID: teamID, TeamKey: teamKey, UserID: userID, Action: domain.TeamMemberAdded, RoleAfter: role, Origin: origin})
	}
	if inTeam {
		if len(missing) > 0 {
			restored := slices.DeleteFunc(slices.Clone(chain), func(id string) bool { return refused[id] != nil })
			inherited, err := addTeamAncestorMemberships(ctx, tx, data, restored, userID, workspaceRole, nextOrigin, request.DryRun, nil)
			if err != nil {
				return result, err
			}
			result.Changes = append(result.Changes, inherited...)
		}
		if request.DryRun || len(result.Changes) == 0 {
			return result, nil
		}
		return result, tx.Commit()
	}
	inherited, err := addTeamAncestorMemberships(ctx, tx, data, chain, userID, workspaceRole, origin, request.DryRun, nil)
	if err != nil {
		return result, err
	}
	result.Changes = append(result.Changes, inherited...)
	// A refusal rolls back what was added.
	refused = refusedTeamMembershipGains(request, asking, settings, result.Changes)
	for _, change := range result.Changes {
		if err := refused[change.TeamID]; err != nil {
			return TeamMembershipChangeResult{}, err
		}
	}
	if request.DryRun {
		return result, nil
	}
	return result, tx.Commit()
}

// addTeamAncestorMemberships is syncTeamAncestorMembers for one user who
// just joined the first team of chain: they become an ordinary member of every
// other one (its parent teams) they are not on yet, with the same origin.
// Guests and applications have direct memberships only.
func addTeamAncestorMemberships(ctx context.Context, tx *sqlTx, data domain.Bootstrap, chain []string, userID, workspaceRole, origin string, dryRun bool, confirmed map[string]bool) ([]domain.TeamMemberChange, error) {
	if !domain.InheritsParentTeams(workspaceRole) {
		return nil, nil
	}
	changes := []domain.TeamMemberChange{}
	stamp := formatStoredTime(time.Now())
	for _, parent := range chain[1:] {
		if confirmed[parent] {
			continue
		}
		var role string
		err := tx.QueryRowContext(ctx, `SELECT role FROM team_memberships WHERE workspace_id=? AND team_id=? AND user_id=?`, data.Workspace.ID, parent, userID).Scan(&role)
		if err == nil {
			if confirmed != nil {
				confirmed[parent] = true
			}
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if !dryRun {
			added, err := tx.ExecContext(ctx, `INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at,origin) VALUES(?,?,?,'member',?,?) ON CONFLICT(workspace_id,team_id,user_id) DO NOTHING`, data.Workspace.ID, parent, userID, stamp, origin)
			if err != nil {
				return nil, err
			}
			if count, err := added.RowsAffected(); err != nil {
				return nil, err
			} else if count == 0 {
				continue
			}
			if confirmed != nil {
				confirmed[parent] = true
			}
		}
		teamKey := ""
		if index := slices.IndexFunc(data.Teams, func(team domain.Team) bool { return team.ID == parent }); index >= 0 {
			teamKey = data.Teams[index].Key
		}
		changes = append(changes, domain.TeamMemberChange{TeamID: parent, TeamKey: teamKey, UserID: userID, Action: domain.TeamMemberAdded, RoleAfter: "member", Origin: origin, Inherited: true})
	}
	return changes, nil
}

// RemoveMemberWithChanges is RemoveMember that also returns the team
// memberships the removal deleted, for the audit log.
func (s *SQLiteStore) RemoveMemberWithChanges(ctx context.Context, workspaceID, userID string) ([]domain.TeamMemberChange, error) {
	if err := s.ensureAdminRemains(ctx, workspaceID, userID); err != nil {
		return nil, err
	}
	data, _, _ := s.workspaceByID(workspaceID)
	var replaced string
	var event domain.DomainEvent
	var changes []domain.TeamMemberChange
	if err := s.membershipWrite(ctx, func(ctx context.Context, tx *sqlTx) error {
		var err error
		replaced, err = s.replaceDepartingViewerTx(ctx, tx, workspaceID, userID)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT m.team_id,m.role,m.origin,
		CASE WHEN EXISTS (SELECT 1 FROM scim_team_memberships sm WHERE sm.workspace_id=m.workspace_id AND sm.team_id=m.team_id AND sm.user_id=m.user_id AND sm.managed=1) THEN 1 ELSE 0 END
		FROM team_memberships m WHERE m.workspace_id=? AND m.user_id=? ORDER BY m.team_id`, workspaceID, userID)
		if err != nil {
			return err
		}
		changes = []domain.TeamMemberChange{}
		for rows.Next() {
			var teamID, role, origin string
			var managed int
			if err := rows.Scan(&teamID, &role, &origin, &managed); err != nil {
				rows.Close()
				return err
			}
			origin = domain.TeamMemberOriginOrDefault(origin)
			if managed == 1 {
				origin = domain.TeamMemberOriginSCIM
			}
			change := domain.TeamMemberChange{TeamID: teamID, UserID: userID, Action: domain.TeamMemberRemoved, RoleBefore: role, Origin: origin}
			if index := slices.IndexFunc(data.Teams, func(team domain.Team) bool { return team.ID == teamID }); index >= 0 {
				change.TeamKey = data.Teams[index].Key
			}
			changes = append(changes, change)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := revokeMemberInvitations(ctx, tx, workspaceID, userID); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM team_memberships WHERE workspace_id=? AND user_id=?`, workspaceID, userID); err != nil {
			return err
		}
		if err = recordWorkspaceDepartureTx(ctx, tx, workspaceID, userID, time.Now()); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM workspace_memberships WHERE workspace_id=? AND user_id=?`, workspaceID, userID)
		if err != nil {
			return err
		}
		if count, err := result.RowsAffected(); err != nil || count == 0 {
			return ErrAuthForbidden
		}
		event, err = recordMemberStatusTx(ctx, tx, workspaceID, userID, "removed")
		return err
	}); err != nil {
		return nil, err
	}
	s.accountAccessChanged(userID)
	s.reloadReplacedViewer(ctx, replaced)
	s.publishMemberStatus(ctx, workspaceID, event)
	return changes, nil
}

// InvitationAcceptance is AcceptInvitation's result with the invitation and
// the team memberships it added.
type InvitationAcceptance struct {
	Membership   domain.WorkspaceMembership
	InvitationID string
	InviterID    string
	Changes      []domain.TeamMemberChange
}

// SCIMTokenIdentity names the active SCIM token a secret belongs to (id and
// name only), so SCIM changes can be attributed to their connection.
func (s *SQLiteStore) SCIMTokenIdentity(ctx context.Context, secret string) (SCIMToken, error) {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return SCIMToken{}, ErrAuthInvalid
	}
	var item SCIMToken
	err := s.db.QueryRowContext(ctx, `SELECT id,workspace_id,name FROM scim_tokens WHERE token_hash=? AND revoked_at IS NULL`, tokenHash(secret)).Scan(&item.ID, &item.WorkspaceID, &item.Name)
	if err != nil {
		return SCIMToken{}, ErrAuthInvalid
	}
	return item, nil
}
