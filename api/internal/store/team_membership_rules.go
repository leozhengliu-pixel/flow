package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"flow/api/internal/domain"
)

// TeamMembershipGain is a team in which a change makes the user a new member:
// the team of the change or one of its parent teams. The team's settings and
// the roles of the person who asks are read in the transaction that writes,
// and stay as they are until it ends. Roles do not count what the change adds.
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

// refusedTeamMembershipGains asks request.Allow about every team that gains the
// user, on what is stored now, and returns the refusals by team.
func (s *SQLiteStore) refusedTeamMembershipGains(ctx context.Context, tx *sqlTx, workspace string, data *domain.Bootstrap, request TeamMembershipChangeRequest, planned []string, changes []domain.TeamMemberChange) (map[string]error, error) {
	gained := []string{}
	for _, change := range changes {
		if change.Action == domain.TeamMemberAdded {
			gained = append(gained, change.TeamID)
		}
	}
	if request.Allow == nil || len(gained) == 0 {
		return nil, nil
	}
	actors := make([]issueQueryMembership, len(request.ActorIDs))
	for index, actorID := range request.ActorIDs {
		membership, err := s.readTeamSettingsMemberships(ctx, tx, request.WorkspaceID, actorID, planned)
		if err != nil {
			return nil, err
		}
		if actorID == request.UserID {
			membership.Teams = slices.DeleteFunc(membership.Teams, func(member domain.TeamMember) bool { return slices.Contains(gained, member.TeamID) })
		}
		actors[index] = membership
	}
	settings, err := s.readTeamChain(ctx, tx, workspace, data, planned, request.DryRun)
	if err != nil {
		return nil, err
	}
	if stored := teamChain(settings, request.TeamID); !slices.Equal(stored, planned) {
		return nil, teamParentsChangedError{stored}
	}
	refused := map[string]error{}
	for index, actorID := range request.ActorIDs {
		policy := domain.Bootstrap{TeamSettings: settings, TeamMembers: actors[index].Teams}
		for _, teamID := range gained {
			if refused[teamID] != nil {
				continue
			}
			if err := request.Allow(TeamMembershipGain{TeamID: teamID, UserID: request.UserID, ActorID: actorID, Settings: settings[teamID], WorkspaceRole: actors[index].Role, TeamRole: teamSettingsActorRole(policy, teamID)}); err != nil {
				refused[teamID] = err
			}
		}
	}
	return refused, nil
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
	roles := slices.Clone(grants.Teams)
	return func(settings map[string]domain.TeamSettings, gained []string) error {
		policy := domain.Bootstrap{TeamSettings: settings, TeamMembers: roles}
		for _, teamID := range gained {
			if err := a.AllowMember(TeamMembershipGain{TeamID: teamID, ActorID: actorID, Settings: settings[teamID], WorkspaceRole: grants.Role, TeamRole: teamSettingsActorRole(policy, teamID)}); err != nil {
				return err
			}
		}
		return nil
	}
}

type teamCreatorKey struct{}

// WithTeamCreator has the creation of a sub-team check that creator.UserID owns
// the parent team or one above it, or administers the workspace, and ask
// creator.Allow about every parent team that gains this user. Both refuse the
// team.
func WithTeamCreator(ctx context.Context, creator TeamMembershipChangeRequest) context.Context {
	return context.WithValue(ctx, teamCreatorKey{}, creator)
}

func (s *SQLiteStore) checkTeamCreator(ctx context.Context, tx *sqlTx, workspace string, data *domain.Bootstrap, teamID string) error {
	creator, ok := ctx.Value(teamCreatorKey{}).(TeamMembershipChangeRequest)
	parentID := data.TeamSettings[teamID].ParentTeamID
	if !ok || parentID == "" {
		return nil
	}
	parents := teamChain(data.TeamSettings, parentID)
	membership, err := s.readTeamSettingsMemberships(ctx, tx, data.Workspace.ID, creator.UserID, parents)
	if err != nil {
		return err
	}
	settings, err := s.unchangedTeamParents(ctx, tx, workspace, data, parentID)
	if err != nil {
		return err
	}
	policy := domain.Bootstrap{TeamSettings: settings, TeamMembers: membership.Teams}
	if !(TeamSettingsAccess{WorkspaceRole: membership.Role, TeamRole: teamSettingsActorRole(policy, parentID)}).AllowsPatch(true) {
		return ErrAuthForbidden
	}
	gained := []domain.TeamMemberChange{}
	for _, id := range parents {
		if !slices.ContainsFunc(membership.Teams, func(member domain.TeamMember) bool { return member.TeamID == id }) {
			gained = append(gained, domain.TeamMemberChange{TeamID: id, Action: domain.TeamMemberAdded})
		}
	}
	creator.WorkspaceID, creator.TeamID = data.Workspace.ID, parentID
	refused, err := s.refusedTeamMembershipGains(ctx, tx, workspace, data, creator, parents, gained)
	if err != nil {
		return err
	}
	for _, change := range gained {
		if err := refused[change.TeamID]; err != nil {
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

// changeCheckedTeamMembership runs an addition that request.Allow decides. It
// writes nothing before its commit, so a lost race or a changed parent team is
// the same request again.
func (s *SQLiteStore) changeCheckedTeamMembership(ctx context.Context, request TeamMembershipChangeRequest) (TeamMembershipChangeResult, error) {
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
