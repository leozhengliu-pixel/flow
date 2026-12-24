package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"flow/api/internal/domain"
)

// TeamMembershipGain is a team in which a change makes the user a new member:
// the team of the change or one of its parent teams. The team's settings and
// the roles of the person who asks are read in the transaction that writes,
// and stay as they are until it ends. The roles are those before the change.
type TeamMembershipGain struct {
	TeamID   string
	UserID   string
	ActorID  string
	Settings domain.TeamSettings
	// WorkspaceRole and TeamRole are the asking person's; TeamRole is "owner"
	// also for the owner of a parent team.
	WorkspaceRole string
	TeamRole      string
}

// teamParentsChangedError: the parent teams changed since the change was
// planned. Nothing is written; chain has the teams to plan with.
type teamParentsChangedError struct{ chain []string }

func (teamParentsChangedError) Error() string {
	return "parent teams changed: " + ErrConcurrentWrite.Error()
}

func (teamParentsChangedError) Unwrap() error { return ErrConcurrentWrite }

// teamChain lists teamID and its parent teams, the nearest first.
func teamChain(settings map[string]domain.TeamSettings, teamID string) []string {
	chain := []string{}
	for id := teamID; id != "" && !slices.Contains(chain, id); id = settings[id].ParentTeamID {
		chain = append(chain, id)
	}
	return chain
}

// readTeamChain reads the settings that decide about members for the teams of
// expected and any parent teams stored above them since. A team without a
// stored record keeps its settings from data. Unless dryRun, the rows are
// locked, so a change of them waits for this transaction. They come after the
// membership rows, as in a team settings write.
func (s *SQLiteStore) readTeamChain(ctx context.Context, tx *sqlTx, workspace string, data *domain.Bootstrap, expected []string, dryRun bool) (map[string]domain.TeamSettings, error) {
	lock := ""
	if !dryRun {
		lock = s.documentBodyReadLock()
	}
	columns := ""
	for _, name := range []string{"parentTeamId", "access", "membershipRestriction", "memberPermission"} {
		columns += "," + s.jsonText("data", name)
	}
	settings := map[string]domain.TeamSettings{}
	read := func(ids []string) error {
		for _, id := range ids {
			value := data.TeamSettings[id]
			settings[id] = domain.TeamSettings{TeamID: id, ParentTeamID: value.ParentTeamID, Access: value.Access, MembershipRestriction: value.MembershipRestriction, MemberPermission: value.MemberPermission}
		}
		clause, args := bindList("record_key", ids)
		rows, err := tx.QueryContext(ctx, `SELECT record_key`+columns+` FROM workspace_metadata_records WHERE workspace_key=? AND field='teamSettings' AND `+clause+` ORDER BY record_key`+lock, append([]any{workspace}, args...)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var parent, access, restriction, members sql.NullString
			if err := rows.Scan(&id, &parent, &access, &restriction, &members); err != nil {
				return err
			}
			settings[id] = domain.TeamSettings{TeamID: id, ParentTeamID: parent.String, Access: access.String, MembershipRestriction: restriction.String, MemberPermission: members.String}
		}
		return rows.Err()
	}
	if err := read(expected); err != nil {
		return nil, err
	}
	for seen := map[string]bool{}; ; {
		next := ""
		for id := expected[0]; id != "" && !seen[id]; id = settings[id].ParentTeamID {
			seen[id] = true
			if _, ok := settings[id]; !ok {
				next = id
				break
			}
		}
		if next == "" {
			break
		}
		clear(seen)
		if err := read([]string{next}); err != nil {
			return nil, err
		}
	}
	for id, value := range settings {
		index := slices.IndexFunc(data.Teams, func(team domain.Team) bool { return team.ID == id })
		if value.Access == "" && index >= 0 && data.Teams[index].Private {
			value.Access = "private"
			settings[id] = value
		}
	}
	return settings, nil
}

// lockTeamParentLinks checks the planned chains in one read. Only a
// different chain needs a new plan. Its new links are locked on retry,
// before the transaction using that plan can commit.
func (s *SQLiteStore) lockTeamParentLinks(ctx context.Context, tx *sqlTx, workspace string, cached map[string]domain.TeamSettings, planned []string) (map[string]domain.TeamSettings, error) {
	lock := s.documentBodyReadLock()
	clause, args := bindList("record_key", planned)
	rows, err := tx.QueryContext(ctx, `SELECT record_key,`+s.jsonText("data", "parentTeamId")+` FROM workspace_metadata_records WHERE workspace_key=? AND field='teamSettings' AND `+clause+` ORDER BY record_key`+lock, append([]any{workspace}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var updated map[string]domain.TeamSettings
	for rows.Next() {
		var id string
		var parent sql.NullString
		if err := rows.Scan(&id, &parent); err != nil {
			return nil, err
		}
		if cached[id].ParentTeamID != parent.String {
			if updated == nil {
				updated = make(map[string]domain.TeamSettings, len(cached))
				maps.Copy(updated, cached)
			}
			updated[id] = domain.TeamSettings{TeamID: id, ParentTeamID: parent.String}
		}
	}
	if updated == nil {
		updated = cached
	}
	return updated, rows.Err()
}

// Lock the target and the person asking in primary key order. The team
// owner check needs the whole first team. On ancestors only the two
// people's grants can be read or changed.
func lockTeamMembers(ctx context.Context, tx *sqlTx, request TeamMembershipChangeRequest, chain []string) (string, error) {
	ws, user := request.WorkspaceID, request.UserID
	locking := !request.DryRun && tx.dialect != "sqlite"
	asking := ""
	if request.Member && request.Allow != nil {
		asking = request.ActorID
	}
	users := []string{user}
	if asking != "" && asking != user {
		users = append(users, asking)
		slices.Sort(users)
	}
	if locking && request.Member {
		clause, args := bindList("id", users)
		if err := lockRows(ctx, tx, `SELECT id FROM auth_users WHERE `+clause+` ORDER BY id FOR SHARE`, args...); err != nil {
			return "", err
		}
	}
	var role, status string
	for _, id := range users {
		if id != user {
			if locking {
				if err := lockRows(ctx, tx, `SELECT user_id FROM workspace_memberships WHERE workspace_id=? AND user_id=? FOR UPDATE`, ws, id); err != nil {
					return "", err
				}
			}
			continue
		}
		lock := ""
		if locking && request.Member {
			lock = " FOR SHARE"
			if asking == user {
				lock = " FOR UPDATE"
			}
		}
		err := tx.QueryRowContext(ctx, `SELECT role,status FROM workspace_memberships WHERE workspace_id=? AND user_id=?`+lock, ws, user).Scan(&role, &status)
		if databaseDeadlock(err) || databaseLockWait(err) {
			return "", err
		}
		if _, err := activeMutationRole(role, status, err); err != nil {
			return "", err
		}
	}
	if !locking {
		return role, nil
	}
	where, args := "team_id=?", []any{ws, request.TeamID}
	if request.Member && len(chain) > 1 {
		teams, parents := bindList("team_id", chain[1:])
		people, ids := bindList("user_id", users)
		where = "(" + where + " OR (" + teams + " AND " + people + "))"
		args = append(append(args, parents...), ids...)
	}
	return role, lockRows(ctx, tx, `SELECT user_id FROM team_memberships WHERE workspace_id=? AND `+where+` ORDER BY team_id,user_id FOR UPDATE`, args...)
}

// lockMembershipsOf takes the account, workspace membership and all team
// memberships before locking the workspace or moving its access epoch.
func (s *SQLiteStore) lockMembershipsOf(ctx context.Context, tx *sqlTx, workspaceID, userID string) error {
	if s.dialect == "sqlite" {
		return tx.lockSQLiteOAuthWriter(ctx)
	}
	if err := lockMembershipAccount(ctx, tx, userID); err != nil {
		return err
	}
	if err := lockRows(ctx, tx, `SELECT user_id FROM workspace_memberships WHERE workspace_id=? AND user_id=? FOR UPDATE`, workspaceID, userID); err != nil {
		return err
	}
	return lockDepartingTeams(ctx, tx, workspaceID, userID)
}

func lockMembershipAccount(ctx context.Context, tx *sqlTx, userID string) error {
	lock := " FOR UPDATE"
	if tx.dialect == "postgres" {
		// Keep the account writer lock compatible with key references.
		// Team additions also hold the workspace membership below.
		lock = " FOR NO KEY UPDATE"
	}
	if err := lockRows(ctx, tx, `SELECT id FROM auth_users WHERE id=?`+lock, userID); err != nil {
		return err
	}
	return nil
}

// readAskingRoles reads the roles of request.ActorID in the workspace and the
// planned teams. Unless request.DryRun, the rows are locked.
func (s *SQLiteStore) readAskingRoles(ctx context.Context, tx *sqlTx, request TeamMembershipChangeRequest, planned []string) (issueQueryMembership, error) {
	var reader metadataReader = tx
	if request.DryRun {
		// Only a transaction itself locks what it reads.
		reader = struct{ metadataReader }{tx}
	}
	return s.readTeamSettingsMemberships(ctx, reader, request.WorkspaceID, request.ActorID, planned)
}

// refusedTeamMembershipGains asks request.Allow about every team that gains the
// user, on the stored settings and the roles that whoever asks had before, and
// returns the refusals by team.
func (s *SQLiteStore) refusedTeamMembershipGains(ctx context.Context, tx *sqlTx, workspace string, data *domain.Bootstrap, request TeamMembershipChangeRequest, asking issueQueryMembership, planned []string, changes []domain.TeamMemberChange) (map[string]error, error) {
	gained := []string{}
	for _, change := range changes {
		if change.Action == domain.TeamMemberAdded {
			gained = append(gained, change.TeamID)
		}
	}
	if request.Allow == nil || len(gained) == 0 {
		return nil, nil
	}
	settings, err := s.readTeamChain(ctx, tx, workspace, data, planned, request.DryRun)
	if err != nil {
		return nil, err
	}
	if stored := teamChain(settings, request.TeamID); !slices.Equal(stored, planned) {
		return nil, teamParentsChangedError{stored}
	}
	refused := map[string]error{}
	for _, teamID := range gained {
		if err := request.Allow(membershipGain(settings, asking, teamID, request.UserID, request.ActorID)); err != nil {
			refused[teamID] = err
		}
	}
	return refused, nil
}

func membershipGain(settings map[string]domain.TeamSettings, asking issueQueryMembership, teamID, userID, actorID string) TeamMembershipGain {
	policy := domain.Bootstrap{TeamSettings: settings, TeamMembers: asking.Teams}
	return TeamMembershipGain{TeamID: teamID, UserID: userID, ActorID: actorID, Settings: settings[teamID], WorkspaceRole: asking.Role, TeamRole: teamSettingsActorRole(policy, teamID)}
}

// movedTeamMembers decides about the parent teams that gained a member with a
// moved team, on their stored settings.
type movedTeamMembers func(settings map[string]domain.TeamSettings, gained []string) error

// movedMembers asks AllowMember about each of these teams with the roles that
// the person who moves the team had before.
func (a *TeamSettingsPatchAuthorization) movedMembers(actorID string, grants issueQueryMembership) movedTeamMembers {
	if a == nil || a.AllowMember == nil {
		return nil
	}
	grants.Teams = slices.Clone(grants.Teams)
	return func(settings map[string]domain.TeamSettings, gained []string) error {
		for _, teamID := range gained {
			if err := a.AllowMember(membershipGain(settings, grants, teamID, "", actorID)); err != nil {
				return err
			}
		}
		return nil
	}
}

type teamCreatorKey struct{}

// WithTeamCreator has the creation of a sub-team check that creator.UserID owns
// the parent team or one above it, or administers the workspace, and ask
// creator.Allow about every parent team in which they would be a new member.
// Both refuse the team.
func WithTeamCreator(ctx context.Context, creator TeamMembershipChangeRequest) context.Context {
	return context.WithValue(ctx, teamCreatorKey{}, creator)
}

func (s *SQLiteStore) checkTeamCreator(ctx context.Context, tx *sqlTx, workspace string, data *domain.Bootstrap, teamID string) error {
	creator, ok := ctx.Value(teamCreatorKey{}).(TeamMembershipChangeRequest)
	parentID := data.TeamSettings[teamID].ParentTeamID
	if !ok || parentID == "" {
		return nil
	}
	creator.WorkspaceID = data.Workspace.ID
	parents := teamChain(data.TeamSettings, parentID)
	roles, err := s.readTeamSettingsMemberships(ctx, tx, creator.WorkspaceID, creator.UserID, parents)
	if err != nil {
		return err
	}
	gained := slices.DeleteFunc(slices.Clone(parents), func(id string) bool {
		return slices.ContainsFunc(roles.Teams, func(member domain.TeamMember) bool { return member.TeamID == id })
	})
	asking := roles
	if len(gained) > 0 && creator.ActorID != creator.UserID {
		if asking, err = s.readAskingRoles(ctx, tx, creator, parents); err != nil {
			return err
		}
	}
	settings, err := s.unchangedTeamParents(ctx, tx, workspace, data, parentID)
	if err != nil {
		return err
	}
	if !(TeamSettingsAccess{WorkspaceRole: roles.Role, TeamRole: membershipGain(settings, roles, parentID, "", "").TeamRole}).AllowsPatch(true) {
		return ErrAuthForbidden
	}
	for _, id := range gained {
		if err := creator.Allow(membershipGain(settings, asking, id, creator.UserID, creator.ActorID)); err != nil {
			return err
		}
	}
	return nil
}

// unchangedTeamParents reads the settings of a moved team's new parent team and
// the teams above it, and fails the move below a parent team whose own
// parent teams changed since the write read them: they decide who may move a
// team there and who joins with it.
func (s *SQLiteStore) unchangedTeamParents(ctx context.Context, tx *sqlTx, workspace string, data *domain.Bootstrap, parentID string) (map[string]domain.TeamSettings, error) {
	planned := teamChain(data.TeamSettings, parentID)
	settings, err := s.readTeamChain(ctx, tx, workspace, data, planned, false)
	if err != nil {
		return nil, err
	}
	if !slices.Equal(teamChain(settings, parentID), planned) {
		return nil, fmt.Errorf("parent teams changed: %w", ErrConcurrentWrite)
	}
	return settings, nil
}

// addTeamMembership retries a rolled-back addition with fresh membership
// rows. Only the final attempt supplies changes for the audit log.
func (s *SQLiteStore) addTeamMembership(ctx context.Context, request TeamMembershipChangeRequest) (TeamMembershipChangeResult, error) {
	var result TeamMembershipChangeResult
	var chain []string
	attempts := fullMutationAttempts
	if request.RetryConcurrentWrites {
		attempts = max(attempts, backgroundWriteAttempts)
	}
	err := mutationAttempts(ctx, attempts, func(ctx context.Context) error {
		var err error
		result, err = s.changeTeamMembership(ctx, request, chain)
		var changed teamParentsChangedError
		if errors.As(err, &changed) {
			chain = changed.chain
		}
		return err
	}, nil)
	return result, err
}

// TeamOperationAllowed checks the team's permission for an operation.
func TeamOperationAllowed(settings domain.TeamSettings, permission, teamRole, workspaceRole string) bool {
	if workspaceRole == "guest" {
		return false
	}
	if teamRole == "owner" {
		return true
	}
	if strings.TrimSpace(permission) == "" {
		// A permission the team never stored (teams created before the setting existed, or by a path that did not
		// store it) is the default the team settings show: "allMembers" (teamSettings). Reading the unset value as
		// "nobody but owners" refused every member, e.g. pinning a link or document to Team resources.
		permission = "allMembers"
	}
	if permission == "teamMembers" {
		return teamRole == "member"
	}
	if permission == "allMembers" {
		// "allMembers" refers to every member of this team. Team visibility is
		// controlled separately and must never grant mutation rights to an
		// unrelated workspace member.
		return teamRole == "member"
	}
	return false
}

// CanAddMember applies the rule for adding someone else to a team.
func (g TeamMembershipGain) CanAddMember() bool {
	return isWorkspaceAdminRole(g.WorkspaceRole) || TeamOperationAllowed(g.Settings, g.Settings.MemberPermission, g.TeamRole, g.WorkspaceRole)
}
