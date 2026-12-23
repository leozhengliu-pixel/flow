package store

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
)

// ApplicationGrant is one person's own authorization of an application.
type ApplicationGrant struct {
	ID, UserID string
}

// ApplicationGrantAccess is what ReadApplicationGrantAccess found: the asked
// teams somebody may read, some authorizations of people who may, and the
// parent teams that had a say.
type ApplicationGrantAccess struct {
	Teams   []string
	Grants  []ApplicationGrant
	Parents []string
}

// ApplicationGrants lists the standing personal authorizations of an
// application. It walks all the workspace's authorizations, which have no
// index by application.
func (s *SQLiteStore) ApplicationGrants(ctx context.Context, workspace, clientID string) ([]ApplicationGrant, error) {
	text := "CAST(data AS TEXT)"
	switch s.dialect {
	case "mysql":
		text = "CAST(data AS CHAR)"
	case "postgres":
		text = "flow_utf8(data)"
	}
	// The pattern skips other applications' rows before their JSON is read.
	rows, err := s.db.QueryContext(ctx, `SELECT record_key,`+s.jsonText("data", "clientId")+`,`+s.jsonText("data", "userId")+` FROM workspace_metadata_records
		WHERE workspace_key=? AND field='oauthAuthorizations' AND `+text+` LIKE ? ESCAPE '!' AND `+s.jsonText("data", "revokedAt")+` IS NULL`,
		workspace, labelReferencePattern(clientID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var grants []ApplicationGrant
	for rows.Next() {
		var grant ApplicationGrant
		var client, person sql.NullString
		if err := rows.Scan(&grant.ID, &client, &person); err != nil {
			return nil, err
		}
		if client.String == clientID {
			grant.UserID = person.String
			grants = append(grants, grant)
		}
	}
	return grants, rows.Err()
}

// applicationGrantReaders bounds the authorizations named for each team.
const applicationGrantReaders = 4

// ReadApplicationGrantAccess asks which of the teams are public and may be read
// by somebody whose authorization in grants still stands. One statement reads
// the authorizations, people and teams by key. parents names the parent teams
// seen last time; it is read again only when another parent turns up.
func (s *SQLiteStore) ReadApplicationGrantAccess(ctx context.Context, workspace string, grants []ApplicationGrant, teams, parents []string) (ApplicationGrantAccess, error) {
	asked := slices.Clone(teams)
	for _, parent := range parents {
		if !slices.Contains(asked, parent) {
			asked = append(asked, parent)
		}
	}
	for {
		read, err := s.readApplicationGrantRows(ctx, workspace, grants, teams, asked)
		if err != nil {
			return ApplicationGrantAccess{}, err
		}
		result := ApplicationGrantAccess{}
		known := len(asked)
		for _, team := range teams {
			for parent := read.settings[team].ParentTeamID; parent != "" && parent != team && !slices.Contains(result.Parents, parent); parent = read.settings[parent].ParentTeamID {
				result.Parents = append(result.Parents, parent)
				if !slices.Contains(asked, parent) {
					asked = append(asked, parent)
				}
			}
		}
		if len(asked) > known {
			continue
		}
		scope := NewDocumentLinkScope(read.teams, read.settings)
		for _, team := range read.teams {
			if !slices.Contains(teams, team.ID) || team.ArchivedAt != nil || scope.TeamClosed(team.ID) {
				continue
			}
			readers := 0
			for _, grant := range grants {
				memberOf, active := read.people[grant.UserID]
				if !read.standing[grant.ID] || !active || memberOf != nil && !memberOf[team.ID] {
					continue
				}
				if !slices.Contains(result.Grants, grant) {
					result.Grants = append(result.Grants, grant)
				}
				if readers++; readers == applicationGrantReaders {
					break
				}
			}
			if readers > 0 {
				result.Teams = append(result.Teams, team.ID)
			}
		}
		return result, nil
	}
}

type applicationGrantRows struct {
	standing map[string]bool
	// people holds the active ones: nil for those who read every public team,
	// else their own teams.
	people   map[string]map[string]bool
	teams    []domain.Team
	settings map[string]domain.TeamSettings
}

func (s *SQLiteStore) readApplicationGrantRows(ctx context.Context, workspace string, grants []ApplicationGrant, teams, asked []string) (applicationGrantRows, error) {
	read := applicationGrantRows{standing: map[string]bool{}, people: map[string]map[string]bool{}, settings: map[string]domain.TeamSettings{}}
	if len(grants) == 0 || len(teams) == 0 {
		return read, ctx.Err()
	}
	ids, people := make([]string, len(grants)), make([]string, len(grants))
	for i, grant := range grants {
		ids[i], people[i] = grant.ID, grant.UserID
	}
	slices.Sort(people)
	records := func(kind, field string, keys []string, columns ...string) (string, []any) {
		mark, index := "?", ""
		if s.dialect == "mysql" {
			// For several keys MySQL prefers to walk the whole collection in order.
			mark, index = "CAST(? AS BINARY)", " FORCE INDEX (PRIMARY)"
		}
		args := []any{workspace}
		for _, key := range keys {
			args = append(args, key)
		}
		return "SELECT '" + kind + "'," + s.metadataRecordKeySQL("record_key") + "," + strings.Join(columns, ",") + " FROM workspace_metadata_records" + index + " WHERE workspace_key=? AND field='" + field +
			"' AND record_key IN (" + strings.TrimSuffix(strings.Repeat(mark+",", len(keys)), ",") + ")", args
	}
	grantSQL, args := records("grant", "oauthAuthorizations", ids, s.jsonText("data", "revokedAt"), "NULL", "NULL")
	teamClause, teamArgs := bindList("t.team_id", teams)
	peopleClause, peopleArgs := bindList("m.user_id", slices.Compact(people))
	args = append(append(append(args, teamArgs...), workspace), peopleArgs...)
	teamSQL, more := records("team", "teams", asked, s.jsonText("data", "private"), s.jsonText("data", "archivedAt"), s.jsonText("data", "retiredAt"))
	args = append(args, more...)
	settingsSQL, more := records("settings", "teamSettings", asked, s.jsonText("data", "access"), s.jsonText("data", "membershipRestriction"), s.jsonText("data", "parentTeamId"))
	args = append(args, more...)
	rows, err := s.db.QueryContext(ctx, grantSQL+`
		UNION ALL SELECT 'person',m.user_id,m.role,t.team_id,NULL FROM workspace_memberships m JOIN auth_users u ON u.id=m.user_id
			JOIN workspace_states w ON w.workspace_id=m.workspace_id
			LEFT JOIN team_memberships t ON t.workspace_id=m.workspace_id AND t.user_id=m.user_id AND m.role IN ('guest','app') AND `+teamClause+`
			WHERE w.workspace_key=? AND m.status='active' AND u.active=1 AND u.deleted_at IS NULL AND `+peopleClause+`
		UNION ALL `+teamSQL+` UNION ALL `+settingsSQL, args...)
	if err != nil {
		return read, err
	}
	defer rows.Close()
	for rows.Next() {
		var kind, id string
		var a, b, c sql.NullString
		if err := rows.Scan(&kind, &id, &a, &b, &c); err != nil {
			return read, err
		}
		switch kind {
		case "grant":
			read.standing[id] = !a.Valid
		case "person":
			if a.String != "guest" && a.String != "app" {
				read.people[id] = nil
				continue
			}
			if read.people[id] == nil {
				read.people[id] = map[string]bool{}
			}
			read.people[id][b.String] = b.Valid
		case "team":
			team := domain.Team{ID: id, Private: a.String == "1" || a.String == "true"}
			if b.Valid || c.Valid {
				// Archived or retired: only that it is, not when.
				team.ArchivedAt = new(time.Time)
			}
			read.teams = append(read.teams, team)
		case "settings":
			read.settings[id] = domain.TeamSettings{Access: a.String, MembershipRestriction: b.String, ParentTeamID: c.String}
		}
	}
	return read, rows.Err()
}
