package store

import (
	"context"
	"errors"
	"slices"
	"strings"

	"flow/api/internal/domain"
)

// issueReadersLookup answers Bootstrap.IssueReaders for one write: which of
// the people a callback is about to notify can open the issue. It applies the
// ordinary issue rule (team access, or a share of the issue or of an ancestor);
// having created or followed the issue is not access to it.
//
// It reads the recipients' memberships, and the shares of the issue's
// ancestors when it has a parent, in one statement without row locks, through
// the write's reader and never through the store lock, which some writers
// hold. The rows are kept for the whole write.
//
// Team settings come from the copy the writer works on. That copy can be
// behind another server that has just closed a team, so the checks when a
// notification is read and when it is sent remain the second line.
//
// The first failure is kept and must be returned by the write once its
// callback is done: the transaction may be unusable, and the notifications
// that were left out must not be lost silently.
type issueReadersLookup struct {
	ctx                    context.Context
	q                      metadataReader
	workspace, workspaceID string
	// policy returns the named teams and their ancestors with their settings.
	policy func(ids []string) (domain.Bootstrap, error)
	// snapshot returns the members of a workspace without memberships
	// (development without sign-in).
	snapshot func(ids []string) ([]domain.WorkspaceMember, []domain.TeamMember, error)
	admit    func(cost uint64) error

	members  map[string]*issueReader
	grants   map[string][]domain.IssuePermission
	policies map[string]domain.Bootstrap
	// signedIn is set once the workspace is known to have memberships.
	signedIn bool
	err      error
}

type issueReader struct {
	role  string
	teams []domain.TeamMember
}

// newIssueReadersLookup reads the team settings from the writer's own copy.
func newIssueReadersLookup(ctx context.Context, q metadataReader, workspace string, stored domain.Bootstrap) *issueReadersLookup {
	return &issueReadersLookup{
		ctx: ctx, q: q, workspace: workspace, workspaceID: stored.Workspace.ID,
		policy: func(ids []string) (domain.Bootstrap, error) {
			teams, settings := authorizationTeamPolicy(stored, ids)
			return domain.Bootstrap{Teams: teams, TeamSettings: settings}, nil
		},
		snapshot: func([]string) ([]domain.WorkspaceMember, []domain.TeamMember, error) {
			return stored.Members, stored.TeamMembers, nil
		},
		admit: func(uint64) error { return nil },
	}
}

func (r *issueReadersLookup) readers(issue domain.Issue, people []domain.User) map[string]bool {
	readers := map[string]bool{}
	if r.err != nil || len(people) == 0 {
		return readers
	}
	if err := r.find(issue, people, readers); err != nil {
		r.err = err
		clear(readers)
	}
	return readers
}

func (r *issueReadersLookup) find(issue domain.Issue, people []domain.User, readers map[string]bool) error {
	parent := ""
	if issue.ParentID != nil {
		parent = *issue.ParentID
	}
	if err := r.load(parent, people); err != nil {
		return err
	}
	// The issue's own shares and its parent are the callback's, so a change
	// made by this write counts.
	grants := slices.Concat(issue.Permissions, r.grants[parent])
	teams := []string{issue.Team.ID}
	for _, grant := range grants {
		if grant.SubjectType == "team" && !slices.Contains(teams, grant.SubjectID) {
			teams = append(teams, grant.SubjectID)
		}
	}
	policy, err := r.teamPolicy(teams)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(policy.Teams, func(team domain.Team) bool { return team.ID == issue.Team.ID && team.ArchivedAt != nil }) {
		return nil
	}
	for _, person := range people {
		member := r.members[person.ID]
		if member == nil {
			continue
		}
		if person.AppAllPublicTeams {
			// Its stored record does not follow teams added or closed later.
			app := domain.ApplicationInstallation{AllPublicTeams: true}
			for _, team := range member.teams {
				app.TeamIDs = append(app.TeamIDs, team.TeamID)
			}
			app.ResolveTeamAccess(policy.Teams, policy.TeamSettings)
			person.AppTeamIDs = app.GrantedTeamIDs
		}
		policy.Viewer, policy.TeamMembers = person, member.teams
		visible := visibleIssueTeams(policy, person.ID, member.role)
		if slices.Contains(visible, issue.Team.ID) || slices.ContainsFunc(grants, func(grant domain.IssuePermission) bool {
			switch grant.SubjectType {
			case "user":
				return grant.SubjectID == person.ID
			case "workspace":
				return grant.SubjectID == "" || grant.SubjectID == r.workspaceID || grant.SubjectID == r.workspace
			}
			return grant.SubjectType == "team" && slices.Contains(visible, grant.SubjectID)
		}) {
			readers[person.ID] = true
		}
	}
	return nil
}

func (r *issueReadersLookup) teamPolicy(ids []string) (domain.Bootstrap, error) {
	key := strings.Join(ids, "\x00")
	if policy, found := r.policies[key]; found {
		return policy, nil
	}
	policy, err := r.policy(ids)
	if err == nil {
		if r.policies == nil {
			r.policies = map[string]domain.Bootstrap{}
		}
		r.policies[key] = policy
	}
	return policy, err
}

// load reads what this write has not read yet: the people's memberships and
// the shares of parent and its ancestors.
func (r *issueReadersLookup) load(parent string, people []domain.User) error {
	if r.members == nil {
		r.members, r.grants = map[string]*issueReader{}, map[string][]domain.IssuePermission{}
	}
	ids := []string{}
	for _, person := range people {
		if _, read := r.members[person.ID]; !read && !slices.Contains(ids, person.ID) {
			ids = append(ids, person.ID)
		}
	}
	_, shared := r.grants[parent]
	shared = shared || parent == ""
	if len(ids) == 0 && shared {
		return nil
	}
	query, args, parts := "", []any(nil), []string{}
	if !shared {
		query, args = issueAncestorsCTE(r.workspace, []string{parent})
		parts = append(parts, `SELECT 'share' AS kind,p.subject_type AS a,p.subject_id AS b,'' AS c,'' AS d FROM issue_ancestors s CROSS JOIN issue_permission_records p WHERE p.workspace_key=? AND p.issue_id=s.id`)
		args = append(args, r.workspace)
	}
	if len(ids) != 0 {
		clause, values := bindList("m.user_id", ids)
		parts = append(parts, `SELECT 'member' AS kind,m.user_id AS a,m.role AS b,COALESCE(t.team_id,'') AS c,COALESCE(t.role,'') AS d FROM workspace_memberships m JOIN auth_users u ON u.id=m.user_id LEFT JOIN team_memberships t ON t.workspace_id=m.workspace_id AND t.user_id=m.user_id WHERE m.workspace_id=? AND m.status='active' AND u.active=1 AND u.deleted_at IS NULL AND `+clause)
		args = append(append(args, r.workspaceID), values...)
		if !r.signedIn {
			parts = append(parts, `SELECT kind,a,b,c,d FROM (SELECT 'signed in' AS kind,'' AS a,'' AS b,'' AS c,'' AS d FROM workspace_memberships WHERE workspace_id=? AND role<>'app' LIMIT 1) anybody`)
			args = append(args, r.workspaceID)
		}
	}
	rows, err := r.q.QueryContext(r.ctx, query+strings.Join(parts, " UNION ALL "), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	members, grants := map[string]*issueReader{}, []domain.IssuePermission{}
	for rows.Next() {
		var kind, a, b, c, d string
		if err := rows.Scan(&kind, &a, &b, &c, &d); err != nil {
			return err
		}
		if err := r.admit(uint64(len(a)+len(b)+len(c)+len(d))*2 + 512); err != nil {
			return err
		}
		switch kind {
		case "share":
			grants = append(grants, domain.IssuePermission{SubjectType: a, SubjectID: b})
			continue
		case "signed in":
			r.signedIn = true
			continue
		}
		member := members[a]
		if member == nil {
			member = &issueReader{role: b}
			members[a] = member
		}
		if c != "" {
			member.teams = append(member.teams, domain.TeamMember{TeamID: c, UserID: a, Role: d})
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if !shared {
		r.grants[parent] = grants
	}
	if len(ids) == 0 {
		return nil
	}
	if !r.signedIn {
		snapshot, err := r.withoutSignIn(ids)
		if err != nil {
			return err
		}
		for id, member := range snapshot {
			if members[id] == nil {
				members[id] = member
			}
		}
	}
	for _, id := range ids {
		r.members[id] = members[id]
	}
	return nil
}

// withoutSignIn returns the snapshot's members, for a workspace that has no
// memberships but those of applications.
func (r *issueReadersLookup) withoutSignIn(ids []string) (map[string]*issueReader, error) {
	directory, teams, err := r.snapshot(ids)
	if err != nil {
		return nil, err
	}
	members := map[string]*issueReader{}
	for _, id := range ids {
		index := slices.IndexFunc(directory, func(member domain.WorkspaceMember) bool { return member.User.ID == id })
		member := &issueReader{role: "member"}
		if index >= 0 {
			if status := directory[index].Status; status != "" && status != "active" {
				continue
			}
			member.role = directory[index].Role
		} else if len(directory) != 0 {
			continue
		}
		for _, team := range teams {
			if team.UserID == id {
				member.teams = append(member.teams, team)
			}
		}
		members[id] = member
	}
	return members, nil
}

// issueReaders is Bootstrap.IssueReaders for a write with editor lookups. The
// teams come from the source the write already holds; check returns a failure.
func (r *issueEditorLookups) issueReaders(issue domain.Issue, people []domain.User) map[string]bool {
	if r.check() != nil {
		return map[string]bool{}
	}
	if r.readers == nil {
		q := r.reader
		if !r.legacy {
			q = r.tx
		}
		r.readers = &issueReadersLookup{
			ctx: r.ctx, q: q, workspace: r.workspace, workspaceID: r.workspaceID, admit: r.reserve,
			policy: r.readerPolicy,
			snapshot: func(ids []string) ([]domain.WorkspaceMember, []domain.TeamMember, error) {
				inputs := &issueHotInputs{store: r.store, source: r.source}
				defer func() { r.releases = append(r.releases, inputs.release...) }()
				return inputs.issueMoveSnapshotAudience(r.ctx, ids)
			},
		}
	}
	readers := r.readers.readers(issue, people)
	if r.readers.err != nil {
		r.failure(r.readers.err)
	}
	return readers
}

func (r *issueEditorLookups) readerPolicy(ids []string) (domain.Bootstrap, error) {
	inputs := &issueHotInputs{store: r.store, source: r.source}
	defer func() { r.releases = append(r.releases, inputs.release...) }()
	seen, level := map[string]bool{}, map[string]bool{}
	for _, id := range ids {
		level[id] = true
	}
	for len(level) != 0 {
		if err := inputs.selectMap(r.ctx, "teamSettings", level, "ParentTeamID", "Access", "MembershipRestriction"); err != nil {
			return domain.Bootstrap{}, err
		}
		parents := map[string]bool{}
		for id := range level {
			seen[id] = true
		}
		for id := range level {
			if parent := inputs.data.TeamSettings[id].ParentTeamID; parent != "" && !seen[parent] {
				parents[parent] = true
			}
		}
		level = parents
	}
	if err := inputs.selectSliceByID(r.ctx, "teams", seen, "ID", "Private", "ArchivedAt", "RetiredAt"); err != nil {
		return domain.Bootstrap{}, err
	}
	return domain.Bootstrap{Teams: inputs.data.Teams, TeamSettings: inputs.data.TeamSettings}, nil
}
