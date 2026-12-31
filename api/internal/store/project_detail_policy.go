package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

var errProjectDetailTeamIdentity = errors.New("project detail team identity cannot be recovered by key")

type projectDetailTeamPolicy struct {
	owner     *ResourceRead
	principal domain.Bootstrap
	inline    []string
	point     bool
	rows      map[string]projectDetailTeamRow
	snapshot  *sqlTx
	recovered *domain.Bootstrap
}

type projectDetailTeamRow struct {
	Teams    []domain.Team
	Settings domain.TeamSettings
	Member   domain.TeamMember
}

// A team's content policy depends on its ancestors and this viewer's
// memberships along that chain. Cache each row only within the SQL snapshot.
func (p *projectDetailTeamPolicy) load(ctx context.Context, ids ...string) (domain.Bootstrap, error) {
	data := p.principal
	data.TeamSettings = make(map[string]domain.TeamSettings)
	for _, id := range ids {
		for id != "" {
			if _, visited := data.TeamSettings[id]; visited {
				break
			}
			row, found := p.rows[id]
			if !found {
				var err error
				row, err = p.read(ctx, id)
				if err != nil {
					return domain.Bootstrap{}, err
				}
				p.rows[id] = row
			}
			data.TeamSettings[id] = row.Settings
			data.Teams = append(data.Teams, row.Teams...)
			if row.Member.UserID != "" {
				data.TeamMembers = append(data.TeamMembers, row.Member)
			}
			id = row.Settings.ParentTeamID
		}
	}
	return data, nil
}

func (p *projectDetailTeamPolicy) read(ctx context.Context, id string) (projectDetailTeamRow, error) {
	var row projectDetailTeamRow
	s := p.owner.store
	projection := s.projectDetailHeader("id", "key", "externalSource", "private", "archivedAt", "retiredAt")
	err := p.readHeaders(ctx, "teams", id, projection, reflect.TypeFor[domain.Team](),
		[]string{"ID", "Key", "ExternalSource", "Private", "ArchivedAt", "RetiredAt"}, func(value reflect.Value) error {
			team := value.Interface().(domain.Team)
			if team.ID != id {
				return errProjectDetailTeamIdentity
			}
			row.Teams = append(row.Teams, team)
			return nil
		})
	if err == nil && len(row.Teams) == 0 {
		// Legacy metadata can keep a physical key that differs from the JSON
		// identity (for example, when JSON stripped a NUL from the key).
		err = errProjectDetailTeamIdentity
	}
	if errors.Is(err, errProjectDetailTeamIdentity) && p.snapshot != nil {
		row, err = p.recoverHeader(ctx, id)
	} else if err == nil {
		settings := s.projectDetailHeader("teamId", "parentTeamId", "access", "membershipRestriction")
		err = p.readHeaders(ctx, "teamSettings", id, settings, reflect.TypeFor[domain.TeamSettings](),
			[]string{"TeamID", "ParentTeamID", "Access", "MembershipRestriction"}, func(value reflect.Value) error {
				row.Settings = value.Interface().(domain.TeamSettings)
				return nil
			})
	}
	if err != nil {
		return row, err
	}
	if p.point && len(row.Teams) > 0 {
		// The installed point directory and its normalizer use the last inline row.
		row.Teams = row.Teams[len(row.Teams)-1:]
	}
	if row.Settings.TeamID == "" {
		row.Settings.TeamID = id
	}
	if row.Settings.Access == "" {
		row.Settings.Access = "public"
		if len(row.Teams) > 0 && row.Teams[0].Private {
			row.Settings.Access = "private"
		}
	}
	if p.principal.Viewer.ID == "" {
		return row, nil
	}
	member := &row.Member
	err = s.db.scanAuthorizationRow(ctx, s.db, telemetry.AuthorizationTeamGrant, telemetry.SQL, `SELECT team_id,user_id,role FROM team_memberships
		WHERE workspace_id=? AND team_id=? AND user_id=?`, []any{p.principal.Workspace.ID, id, p.principal.Viewer.ID}, &member.TeamID, &member.UserID, &member.Role)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (member.TeamID != id || member.UserID != p.principal.Viewer.ID) {
		*member = domain.TeamMember{}
		err = nil
	}
	if err == nil {
		err = p.owner.reserve(ctx, uint64(len(id)+len(member.Role))*32+4096)
	}
	return row, err
}

func (p *projectDetailTeamPolicy) recoverHeader(ctx context.Context, id string) (projectDetailTeamRow, error) {
	if p.recovered == nil {
		data, err := p.owner.readAuthorizationTeamDirectory(ctx, p.snapshot, p.principal.Workspace.URLKey)
		if err != nil {
			return projectDetailTeamRow{}, err
		}
		p.recovered = &data
	}
	row := projectDetailTeamRow{Settings: p.recovered.TeamSettings[id]}
	for _, team := range p.recovered.Teams {
		if team.ID == id {
			row.Teams = append(row.Teams, team)
		}
	}
	return row, nil
}

// Keep JSON types and literal strings such as "null" in policy headers.
func (s *SQLiteStore) projectDetailHeader(fields ...string) string {
	var pairs []string
	for _, field := range fields {
		value := journalPolicyExtract(s.dialect, "data", field)
		switch s.dialect {
		case "sqlite":
			value = "(CAST(data AS TEXT)->'$." + field + "')"
		case "postgres":
			value = "(flow_utf8(data)::json->'" + field + "')"
		}
		pairs = append(pairs, "'"+field+"'", value)
	}
	values := strings.Join(pairs, ",")
	if s.dialect == "postgres" {
		return fmt.Sprintf("CAST(JSON_BUILD_OBJECT(%s) AS TEXT)", values)
	}
	return "JSON_OBJECT(" + values + ")"
}

func (p *projectDetailTeamPolicy) readHeaders(ctx context.Context, field, id, projection string, typ reflect.Type, fields []string, read func(reflect.Value) error) error {
	r := p.owner
	s := r.store
	workspace := p.principal.Workspace.URLKey
	inline := slices.Contains(p.inline, field)
	if p.snapshot != nil && !inline {
		return r.visitCanonicalAuthorizationRecord(ctx, p.snapshot, workspace, field, id, telemetry.AuthorizationTeam, typ, fields, read)
	}
	from := " FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND " + s.metadataRecordKeyEquals("record_key", "?")
	args := []any{workspace, field, id}
	if inline {
		from, args = s.inlineAuthorizationRecords(workspace, field, id)
	}
	length := r.byteLength(projection)
	stage := telemetry.AuthorizationTeam
	if inline {
		stage = telemetry.AuthorizationMetadataRoot
	}
	return s.db.visitAuthorizationRows(ctx, stage, telemetry.SQL, "SELECT CASE WHEN "+length+"<=? THEN "+projection+" END"+from,
		append([]any{MetadataRecordPageMaxBytes}, args...), func(rows *sql.Rows) error {
			var raw []byte
			if err := rows.Scan(&raw); err != nil {
				return err
			}
			if raw == nil {
				return ErrMetadataPageBudget
			}
			if err := r.reserve(ctx, uint64(len(raw))*32+4096); err != nil {
				return err
			}
			value := reflect.New(typ)
			if err := json.Unmarshal(raw, value.Interface()); err != nil {
				return err
			}
			return read(value.Elem())
		})
}

// Older imports can keep these collections inline. Select the named entry
// inside SQL, and send only its policy header to the reader.
func (s *SQLiteStore) inlineAuthorizationRecords(workspace, field, id string) (string, []any) {
	if field == "teamSettings" || field == "userSettings" {
		switch s.dialect {
		case "mysql":
			return ` FROM (SELECT CAST(JSON_EXTRACT(CONVERT(data USING utf8mb4),
				CONCAT('$.` + field + `.',JSON_QUOTE(?))) AS BINARY) AS data FROM workspace_states WHERE workspace_key=?) team`,
				[]any{id, workspace}
		case "postgres":
			return ` FROM (SELECT convert_to((flow_utf8(data)::json #> ARRAY['` + field + `',?])::text,'UTF8') AS data
				FROM workspace_states WHERE workspace_key=?) team`, []any{id, workspace}
		default:
			return ` FROM (SELECT item.value AS data FROM workspace_states w,json_each(w.data,'$.` + field + `') item
				WHERE w.workspace_key=? AND item.key=? ORDER BY item.id DESC LIMIT 1) team`, []any{workspace, id}
		}
	}
	switch s.dialect {
	case "mysql":
		return ` FROM (SELECT CAST(item.body AS BINARY) AS data,item.ordinal FROM workspace_states w
			JOIN JSON_TABLE(CONVERT(w.data USING utf8mb4),'$.` + field + `[*]' COLUMNS (ordinal FOR ORDINALITY, body JSON PATH '$')) item
			WHERE w.workspace_key=? AND CAST(JSON_UNQUOTE(JSON_EXTRACT(item.body,'$.id')) AS BINARY)=CAST(? AS BINARY)) team
			ORDER BY ordinal`, []any{workspace, id}
	case "postgres":
		return ` FROM (SELECT convert_to(item.body::text,'UTF8') AS data,item.ordinal FROM workspace_states w,
			json_array_elements(flow_utf8(w.data)::json->'` + field + `') WITH ORDINALITY item(body,ordinal)
			WHERE w.workspace_key=? AND item.body->>'id'=?) team ORDER BY ordinal`, []any{workspace, id}
	default:
		return ` FROM (SELECT item.value AS data,item.key AS ordinal FROM workspace_states w,json_each(w.data,'$.` + field + `') item
			WHERE w.workspace_key=? AND json_extract(item.value,'$.id')=?) team ORDER BY ordinal`, []any{workspace, id}
	}
}
