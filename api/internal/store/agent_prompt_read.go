package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"flow/api/internal/domain"
)

// AgentPromptRead owns only records selected for an agent request. The team
// policy is supplied by IssueQueryAccess and stays separate from the bodies.
type AgentPromptRead struct {
	Data  domain.Bootstrap
	owner *ResourceRead
}

func (r *AgentPromptRead) Close() {
	r.Data = domain.Bootstrap{}
	r.owner.Close()
}

type AgentPromptSelection struct {
	Projects, Documents, Initiatives, Users, Skills, Loops []string
	ProjectLinks, DocumentLinks                            []string
	Message                                                string
	IncludePrompt                                          bool
	Unrestricted                                           bool
	AllowedTeams                                           []string
}

// ReadAgentPromptRecords loads explicit references, prompt settings and the
// resources named in the latest message. Only the referencing predicates run
// across a collection in SQL. Unrelated record bodies never reach Go.
func (s *SQLiteStore) ReadAgentPromptRecords(ctx context.Context, policy domain.Bootstrap, selection AgentPromptSelection) (_ *AgentPromptRead, err error) {
	read := &AgentPromptRead{Data: policy, owner: &ResourceRead{store: s}}
	defer func() {
		if err != nil {
			read.Close()
		}
	}()
	workspace := policy.Workspace.URLKey
	owner := read.owner
	if err := owner.reserve(ctx, 128<<10); err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	data := &read.Data
	if err := loadAgentChoices(ctx, tx, owner, workspace, selection.Skills, selection.Loops, data); err != nil {
		return nil, err
	}
	if selection.IncludePrompt {
		var settings domain.UserSettings
		if _, found, err := readAgentRecord(ctx, tx, owner, workspace, "userSettings", data.Viewer.ID, &settings); err != nil {
			return nil, err
		} else if found {
			data.UserSettings = map[string]domain.UserSettings{data.Viewer.ID: settings}
		}
		var policies any
		if _, found, err := readAgentRecord(ctx, tx, owner, workspace, "settings", "applicationPolicies", &policies); err != nil {
			return nil, err
		} else if found {
			data.Settings = map[string]any{"applicationPolicies": policies}
		}
	}
	users := selection.Users
	var guestTeams []string
	if !selection.Unrestricted && data.ViewerRole == "guest" && len(users) > 0 {
		guestTeams = visibleIssueTeams(*data, data.Viewer.ID, data.ViewerRole)
		if len(guestTeams) == 0 {
			users = slices.DeleteFunc(slices.Clone(users), func(id string) bool { return id != data.Viewer.ID })
		}
	}
	if selection.Unrestricted {
		if err := visitAgentRecords(ctx, tx, owner, workspace, "users", users, appendAgentItem(&data.Users)); err != nil {
			return nil, err
		}
	} else if len(users) > 0 {
		requested, values := agentRequestedIDs(users, data.Viewer.ID, s.dialect == "mysql")
		query := workspaceMemberJoin + " JOIN " + requested + " ON u.id=wanted.ref WHERE m.workspace_id=?"
		values = append(values, data.Workspace.ID)
		if len(guestTeams) > 0 && slices.ContainsFunc(users, func(id string) bool { return id != data.Viewer.ID }) {
			teams, args := bindList("tm.team_id", guestTeams)
			query += " AND (wanted.is_self=1 OR EXISTS (SELECT 1 FROM team_memberships tm WHERE tm.workspace_id=m.workspace_id AND tm.user_id=u.id AND " + teams + "))"
			values = append(values, args...)
		}
		rows, err := tx.QueryContext(ctx, query+" ORDER BY wanted.ordinal", values...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			member, err := scanWorkspaceMember(rows)
			if err != nil {
				return nil, err
			}
			data.Users = append(data.Users, member.User)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	if err := s.readAgentPromptResources(ctx, tx, owner, data, selection); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return read, nil
}

func appendAgentItem[T any](items *[]T) func(string, int, []byte) error {
	return func(_ string, _ int, raw []byte) error {
		var zero T
		*items = append(*items, zero)
		return json.Unmarshal(raw, &(*items)[len(*items)-1])
	}
}

func loadAgentChoices(ctx context.Context, tx *sqlTx, owner *ResourceRead, workspace string, skillIDs, loopIDs []string, data *domain.Bootstrap) error {
	for _, id := range skillIDs {
		if err := visitAgentRecords(ctx, tx, owner, workspace, "agentSkills", []string{id}, appendAgentItem(&data.AgentSkills)); err != nil {
			return err
		}
	}
	for _, id := range loopIDs {
		if err := visitAgentRecords(ctx, tx, owner, workspace, "loops", []string{id}, appendAgentItem(&data.Loops)); err != nil {
			return err
		}
	}
	return nil
}

func readAgentRecord(ctx context.Context, tx *sqlTx, owner *ResourceRead, workspace, field, id string, value any) (order int, found bool, err error) {
	err = visitAgentRecords(ctx, tx, owner, workspace, field, []string{id}, func(_ string, pos int, raw []byte) error {
		order, found = pos, true
		return json.Unmarshal(raw, value)
	})
	return order, found, err
}

// readAgentDocument also resolves a stored body that is packed, and versions
// that refer to the document's body.
func (s *SQLiteStore) readAgentDocument(ctx context.Context, tx *sqlTx, owner *ResourceRead, workspace, id string) (doc domain.Document, found bool, err error) {
	var raw []byte
	err = visitAgentRecords(ctx, tx, owner, workspace, "documents", []string{id}, func(_ string, _ int, data []byte) error { raw = data; return nil })
	if raw == nil || err != nil {
		return doc, false, err
	}
	resolved, err := s.resolveStoredDocument(ctx, tx, workspace, "documents", raw, owner)
	if err != nil {
		return doc, false, fmt.Errorf("load document %s: %w", id, err)
	}
	// Unpacking has already reserved the memory to decode the body.
	if grown := len(resolved) - len(raw); grown > 0 && !isPackedDocumentRecord("documents", raw) {
		if err := reserveAgentRecord(ctx, owner, grown); err != nil {
			return doc, false, err
		}
	}
	return doc, true, json.Unmarshal(resolved, &doc)
}

// Preserve request order and test guest self membership before SQL collation.
func agentRequestedIDs(ids []string, viewer string, mysqlMembers bool) (string, []any) {
	arm := "SELECT ? AS ref,%d AS ordinal,%d AS is_self"
	if mysqlMembers {
		// Carry the stored ID's collation through the union.
		arm = "SELECT id AS ref,%d AS ordinal,%d AS is_self FROM auth_users WHERE id=?"
	}
	parts, args := make([]string, len(ids)), make([]any, len(ids))
	for i, id := range ids {
		parts[i] = fmt.Sprintf(arm, i, boolInt(id == viewer))
		args[i] = id
	}
	return "(" + strings.Join(parts, " UNION ALL ") + ") wanted", args
}

func visitAgentRecords(ctx context.Context, tx *sqlTx, owner *ResourceRead, workspace, field string, ids []string, visit func(string, int, []byte) error) error {
	ids = slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == "" || strings.ContainsRune(id, 0) })
	s := owner.store
	expression := "data"
	if field == "projects" {
		expression = projectRecordWithoutProgressSQL(s.dialect)
	}
	return VisitMetadataBatches(ids, 1, func(batch []string) error {
		requested, args := agentRequestedIDs(batch, "", false)
		from := " FROM workspace_metadata_records JOIN " + requested + " ON " + s.metadataRecordKeyEquals("record_key", "wanted.ref") + " WHERE workspace_key=? AND field=?"
		args = append(args, workspace, field)
		records := make([]metadataRecord, len(batch))
		count := 0
		for pass, columns := range []string{owner.byteLength(expression) + from + " ORDER BY wanted.ordinal", expression + from} {
			rows, err := tx.QueryContext(ctx, "SELECT wanted.ordinal,collection_order,"+columns, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var i, order, size int
				var raw []byte
				if pass == 0 {
					if err = rows.Scan(&i, &order, &size); err == nil {
						err = reserveAgentRecord(ctx, owner, size)
					}
					count++
				} else {
					if err = rows.Scan(&i, &order, &raw); err == nil {
						records[i] = metadataRecord{raw, order}
					}
					count--
				}
				if err != nil {
					return err
				}
			}
			if err := rows.Err(); err != nil || pass == 0 && count == 0 {
				return err
			}
		}
		if count != 0 {
			return sql.ErrNoRows
		}
		for i, record := range records {
			if record.data != nil {
				if err := visit(batch[i], record.order, record.data); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (s *SQLiteStore) readAgentPromptResources(ctx context.Context, tx *sqlTx, owner *ResourceRead, data *domain.Bootstrap, selection AgentPromptSelection) error {
	workspace := data.Workspace.URLKey
	readable := visibleIssueTeams(*data, data.Viewer.ID, data.ViewerRole)
	teamAllowed := func(id string) bool {
		return selection.Unrestricted || slices.Contains(readable, id) && (selection.AllowedTeams == nil || slices.Contains(selection.AllowedTeams, id))
	}
	teamRows := visibleTeamSet(data, data.Viewer.ID, data.ViewerRole)
	documentScope := viewerTeamScope(*data, teamRows, data.Viewer.ID, data.ViewerRole)
	visibleTeams := slices.DeleteFunc(slices.Clone(data.Teams), func(team domain.Team) bool { return !teamRows[team.ID] })
	links := NewDocumentLinkScope(visibleTeams, data.TeamSettings)
	projectOrders := map[string]int{}
	initiativeOrders := map[string]int{}
	addProject := func(id string, order int, raw []byte) error {
		var item domain.Project
		if err := json.Unmarshal(raw, &item); err != nil {
			return err
		}
		if len(item.TeamIDs) == 0 && selection.AllowedTeams == nil || slices.ContainsFunc(item.TeamIDs, teamAllowed) {
			item.TeamIDs = slices.DeleteFunc(item.TeamIDs, func(id string) bool { return !teamAllowed(id) })
			data.Projects = append(data.Projects, item)
			projectOrders[id] = order
		}
		return nil
	}
	readProjects := func(ids []string) error {
		return VisitMetadataBatches(ids, 1, func(batch []string) error {
			selected := slices.DeleteFunc(slices.Clone(batch), func(id string) bool {
				return slices.ContainsFunc(data.Projects, func(item domain.Project) bool { return item.ID == id })
			})
			// Split before reserving twice for a project a prior result can supply.
			if len(selected) > 1 && len(distinctLabelRefs(selected)) != len(selected) {
				return ErrMetadataPageBudget
			}
			return visitAgentRecords(ctx, tx, owner, workspace, "projects", selected, addProject)
		})
	}
	readProject := func(id string) error { return readProjects([]string{id}) }
	readDocument := func(id string) error {
		if slices.ContainsFunc(data.Documents, func(item domain.Document) bool { return item.ID == id }) {
			return nil
		}
		item, found, err := s.readAgentDocument(ctx, tx, owner, workspace, id)
		if !found || err != nil {
			return err
		}
		if selection.Unrestricted {
			data.Documents = append(data.Documents, item)
			return nil
		}
		if bootstrapDocumentVisible(data, item, documentScope, links) {
			item.TeamIDs = slices.DeleteFunc(item.TeamIDs, func(id string) bool { return !teamRows[id] })
			data.Documents = append(data.Documents, item)
		}
		return nil
	}
	if err := readProjects(selection.Projects); err != nil {
		return err
	}
	for _, id := range selection.Documents {
		if err := readDocument(id); err != nil {
			return err
		}
	}
	slug := s.jsonText("data", "slugId")
	exact := s.metadataRecordKeyEquals("record_key", "?") + " OR " + s.metadataRecordKeyEquals(slug, "?")
	for _, ref := range selection.ProjectLinks {
		where := exact + " OR " + s.searchJSONArrayMember("data", "previousSlugIds")
		args := []any{ref, ref, ref}
		if suffix := domain.SlugSuffix(ref); suffix != "" {
			where += " OR " + slug + " LIKE ?"
			args = append(args, "%"+suffix)
		}
		if err := s.visitAgentRecordKeys(ctx, tx, workspace, "projects", "("+where+")", args, readProject); err != nil {
			return err
		}
	}
	for _, ref := range selection.DocumentLinks {
		if err := s.visitAgentRecordKeys(ctx, tx, workspace, "documents", "("+exact+")", []any{ref, ref}, readDocument); err != nil {
			return err
		}
	}
	if selection.Message != "" {
		name := "LOWER(TRIM(" + s.jsonText("data", "name") + "))"
		contains, length := "INSTR(?,"+name+")", "LENGTH("+name+")"
		if s.dialect == "postgres" {
			contains = "STRPOS(?," + name + ")"
		} else if s.dialect == "mysql" {
			length = "CHAR_LENGTH(" + name + ")"
		}
		start := len(data.Projects)
		if err := s.visitAgentRecordKeys(ctx, tx, workspace, "projects", length+`>=4 AND `+contains+`>0`, []any{selection.Message}, func(id string) error {
			if len(data.Projects) >= start+5 {
				return ErrMetadataIterationDone
			}
			return readProject(id)
		}); err != nil {
			return err
		}
	}
	readInitiative := func(id, parent string) error {
		if !selection.Unrestricted && data.ViewerRole == "guest" {
			return nil
		}
		if index := slices.IndexFunc(data.Initiatives, func(item domain.Initiative) bool { return id == item.ID }); index >= 0 {
			item := &data.Initiatives[index]
			if parent != "" && !slices.Contains(item.ParentInitiativeIDs, parent) {
				item.ParentInitiativeIDs = append(item.ParentInitiativeIDs, parent)
			}
			return nil
		}
		var item domain.Initiative
		order, found, err := readAgentRecord(ctx, tx, owner, workspace, "initiatives", id, &item)
		if err != nil || !found {
			return err
		}
		if !selection.Unrestricted && item.LeadTeamID != "" && !slices.Contains(readable, item.LeadTeamID) {
			return nil
		}
		scoped := item.LeadTeamID != "" || len(item.ContributingTeamIDs) > 0 || len(item.ProjectIDs) > 0
		projects := len(data.Projects)
		if err := readProjects(item.ProjectIDs); err != nil {
			return err
		}
		item.ProjectIDs = slices.DeleteFunc(item.ProjectIDs, func(id string) bool {
			return !slices.ContainsFunc(data.Projects, func(project domain.Project) bool { return project.ID == id })
		})
		hiddenFromViewer := scoped && item.LeadTeamID == "" && !slices.ContainsFunc(item.ContributingTeamIDs, teamAllowed) && len(item.ProjectIDs) == 0
		if !selection.Unrestricted && (hiddenFromViewer || selection.AllowedTeams != nil && len(item.ProjectIDs) == 0) {
			data.Projects = data.Projects[:projects]
			return nil
		}
		item.ContributingTeamIDs = slices.DeleteFunc(item.ContributingTeamIDs, func(id string) bool { return !teamAllowed(id) })
		if parent != "" && !slices.Contains(item.ParentInitiativeIDs, parent) {
			item.ParentInitiativeIDs = append(item.ParentInitiativeIDs, parent)
		}
		initiativeOrders[id] = order
		data.Initiatives = append(data.Initiatives, item)
		return nil
	}
	for _, id := range selection.Initiatives {
		if err := readInitiative(id, ""); err != nil {
			return err
		}
	}
	if selection.IncludePrompt {
		for _, initiative := range slices.Clone(data.Initiatives) {
			if err := s.visitAgentRecordKeys(ctx, tx, workspace, "projects", s.searchJSONArrayMember("data", "initiatives"), []any{initiative.ID}, readProject); err != nil {
				return err
			}
			if err := s.readAgentInitiativeContext(ctx, tx, owner, data, initiative.ID, readInitiative); err != nil {
				return err
			}
		}
	}
	slices.SortStableFunc(data.Projects, func(a, b domain.Project) int { return projectOrders[a.ID] - projectOrders[b.ID] })
	slices.SortStableFunc(data.Initiatives, func(a, b domain.Initiative) int { return initiativeOrders[a.ID] - initiativeOrders[b.ID] })
	if !selection.Unrestricted {
		data.Teams = slices.DeleteFunc(visibleTeams, func(team domain.Team) bool {
			return selection.AllowedTeams != nil && !slices.Contains(selection.AllowedTeams, team.ID)
		})
		settings := make(map[string]domain.TeamSettings, len(data.Teams))
		for _, team := range data.Teams {
			if value, ok := data.TeamSettings[team.ID]; ok {
				settings[team.ID] = value
			}
		}
		data.TeamSettings = settings
	}
	return nil
}

// visitAgentRecordKeys closes each lookup before visiting its row. MySQL
// permits only one live result on a transaction's connection.
func (s *SQLiteStore) visitAgentRecordKeys(ctx context.Context, tx *sqlTx, workspace, field, predicate string, values []any, visit func(string) error) error {
	order, id := -1, ""
	where := ` FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND (` + predicate + `)`
	args := append([]any{workspace, field}, values...)
	for {
		err := tx.QueryRowContext(ctx, `SELECT record_key,collection_order`+where+` AND (collection_order>? OR (collection_order=? AND record_key>?)) ORDER BY collection_order,record_key LIMIT 1`,
			append(args, order, order, id)...).Scan(&id, &order)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := visit(id); err != nil {
			if errors.Is(err, ErrMetadataIterationDone) {
				return nil
			}
			return err
		}
	}
}

func (s *SQLiteStore) readAgentInitiativeContext(ctx context.Context, tx *sqlTx, owner *ResourceRead, data *domain.Bootstrap, initiative string, readInitiative func(string, string) error) error {
	workspace := data.Workspace.URLKey
	child := func(id string) error {
		if id == initiative {
			return nil
		}
		return readInitiative(id, initiative)
	}
	if err := s.visitAgentRecordKeys(ctx, tx, workspace, "initiatives", s.searchJSONArrayMember("data", "parentInitiativeIds"), []any{initiative}, child); err != nil {
		return err
	}
	where := s.jsonText("data", "type") + `='parent' AND ` + s.metadataRecordKeyEquals(s.jsonText("data", "relatedInitiativeId"), "?")
	if err := s.visitAgentRecordKeys(ctx, tx, workspace, "initiativeRelations", where, []any{initiative}, func(key string) error {
		var relation domain.InitiativeRelation
		_, found, err := readAgentRecord(ctx, tx, owner, workspace, "initiativeRelations", key, &relation)
		if err != nil || !found {
			return err
		}
		return child(relation.InitiativeID)
	}); err != nil {
		return err
	}
	if data.InitiativeUpdates == nil {
		data.InitiativeUpdates = map[string][]domain.InitiativeUpdate{}
	}
	where = s.metadataRecordKeyEquals(s.jsonText("data", "parent"), "?") + ` AND ` + s.jsonText("data", "item.id") + ` IS NOT NULL`
	return s.visitAgentRecordKeys(ctx, tx, workspace, "initiativeUpdates", where, []any{initiative}, func(id string) error {
		var row metadataUpdate
		_, found, err := readAgentRecord(ctx, tx, owner, workspace, "initiativeUpdates", id, &row)
		if err != nil || !found {
			return err
		}
		var update domain.InitiativeUpdate
		if err := json.Unmarshal(row.Item, &update); err != nil {
			return err
		}
		data.InitiativeUpdates[initiative] = append(data.InitiativeUpdates[initiative], update)
		return nil
	})
}
