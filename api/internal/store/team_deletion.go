package store

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"

	"flow/api/internal/domain"
)

var (
	ErrTeamNotFound      = errors.New("team not found")
	ErrLastWorkspaceTeam = errors.New("a workspace needs at least one team")
)

// teamDeletionSnapshot keeps only the deleted team's own rows and the records
// that directly reference it. It does not clone the rest of the catalog.
type teamDeletionSnapshot struct {
	teamID          string
	team            domain.Team
	hasSettings     bool
	ownSettings     domain.TeamSettings
	hasCycle        bool
	ownCycle        domain.CycleSettings
	childSettings   map[string]domain.TeamSettings
	states          []domain.WorkflowState
	labels          []domain.IssueLabel
	cycles          []domain.Cycle
	templates       []domain.IssueTemplate
	sections        []domain.TeamResourceSection
	resources       []domain.TeamPinnedResource
	members         []domain.TeamMember
	favorites       []domain.Favorite
	subscriptions   []domain.Subscription
	projects        []domain.Project
	pipelines       []domain.ReleasePipeline
	removedIssues   int64
	projectsTouched bool
}

func snapshotTeamDeletion(teamID string, data *domain.Bootstrap) *teamDeletionSnapshot {
	if teamID == "" || data == nil || domain.TeamIndex(data, teamID) < 0 {
		return nil
	}
	snap := &teamDeletionSnapshot{teamID: teamID, team: data.Teams[domain.TeamIndex(data, teamID)]}
	if settings, ok := data.TeamSettings[teamID]; ok {
		snap.hasSettings = true
		snap.ownSettings = settings
	}
	if settings, ok := data.CycleSettings[teamID]; ok {
		snap.hasCycle = true
		snap.ownCycle = settings
	}
	snap.childSettings = map[string]domain.TeamSettings{}
	for _, childID := range data.TeamChildren[teamID] {
		if settings, ok := data.TeamSettings[childID]; ok && settings.ParentTeamID == teamID {
			snap.childSettings[childID] = settings
		}
	}
	for _, state := range data.States {
		if state.TeamID == teamID {
			snap.states = append(snap.states, state)
		}
	}
	for _, label := range data.Labels {
		if label.Scope == teamID {
			snap.labels = append(snap.labels, label)
		}
	}
	for _, cycle := range data.Cycles {
		if cycle.TeamID == teamID {
			snap.cycles = append(snap.cycles, cycle)
		}
	}
	for _, template := range data.IssueTemplates {
		if template.TeamID == teamID {
			snap.templates = append(snap.templates, template)
		}
	}
	for _, section := range data.TeamResourceSections {
		if section.TeamID == teamID {
			snap.sections = append(snap.sections, section)
		}
	}
	for _, resource := range data.TeamPinnedResources {
		if resource.TeamID == teamID {
			snap.resources = append(snap.resources, resource)
		}
	}
	for _, member := range data.TeamMembers {
		if member.TeamID == teamID {
			snap.members = append(snap.members, member)
		}
	}
	cycleIDs := map[string]bool{}
	for _, cycle := range snap.cycles {
		cycleIDs[cycle.ID] = true
	}
	for _, favorite := range data.Favorites {
		if referencesDeletedTeam(favorite.ResourceType, favorite.ResourceID, teamID, cycleIDs) {
			snap.favorites = append(snap.favorites, favorite)
		}
	}
	for _, subscription := range data.Subscriptions {
		if referencesDeletedTeam(subscription.ResourceType, subscription.ResourceID, teamID, cycleIDs) {
			snap.subscriptions = append(snap.subscriptions, subscription)
		}
	}
	for _, project := range data.Projects {
		if slices.Contains(project.TeamIDs, teamID) {
			project.TeamIDs = slices.Clone(project.TeamIDs)
			snap.projects = append(snap.projects, project)
		}
	}
	for _, pipeline := range data.ReleasePipelines {
		if slices.Contains(pipeline.TeamIDs, teamID) {
			pipeline.TeamIDs = slices.Clone(pipeline.TeamIDs)
			snap.pipelines = append(snap.pipelines, pipeline)
		}
	}
	return snap
}

func referencesDeletedTeam(kind, id, teamID string, cycleIDs map[string]bool) bool {
	return kind == "team" && id == teamID || kind == "cycle" && cycleIDs[id]
}

func restoreTeamDeletion(next *domain.Bootstrap, snap *teamDeletionSnapshot) bool {
	if snap == nil {
		return false
	}
	if domain.TeamIndex(next, snap.teamID) >= 0 {
		return true
	}
	next.Teams = append(next.Teams, snap.team)
	if next.TeamSettings == nil {
		next.TeamSettings = map[string]domain.TeamSettings{}
	}
	if snap.hasSettings {
		next.TeamSettings[snap.teamID] = snap.ownSettings
	}
	if next.CycleSettings == nil {
		next.CycleSettings = map[string]domain.CycleSettings{}
	}
	if snap.hasCycle {
		next.CycleSettings[snap.teamID] = snap.ownCycle
	}
	for id, settings := range snap.childSettings {
		next.TeamSettings[id] = settings
	}
	next.States = append(next.States, snap.states...)
	next.Labels = append(next.Labels, snap.labels...)
	next.Cycles = append(next.Cycles, snap.cycles...)
	next.IssueTemplates = append(next.IssueTemplates, snap.templates...)
	next.TeamResourceSections = append(next.TeamResourceSections, snap.sections...)
	next.TeamPinnedResources = append(next.TeamPinnedResources, snap.resources...)
	next.TeamMembers = append(next.TeamMembers, snap.members...)
	next.Favorites = append(next.Favorites, snap.favorites...)
	next.Subscriptions = append(next.Subscriptions, snap.subscriptions...)
	restoreProjectTeams(next.Projects, snap.projects)
	restorePipelineTeams(next.ReleasePipelines, snap.pipelines)
	domain.RebuildTeamDirectory(next)
	return true
}

func restoreProjectTeams(current, previous []domain.Project) {
	previousByID := make(map[string]domain.Project, len(previous))
	for _, project := range previous {
		previousByID[project.ID] = project
	}
	for i := range current {
		if old, ok := previousByID[current[i].ID]; ok {
			current[i].TeamIDs = slices.Clone(old.TeamIDs)
		}
	}
}

func restorePipelineTeams(current, previous []domain.ReleasePipeline) {
	previousByID := make(map[string]domain.ReleasePipeline, len(previous))
	for _, pipeline := range previous {
		previousByID[pipeline.ID] = pipeline
	}
	for i := range current {
		if old, ok := previousByID[current[i].ID]; ok {
			current[i].TeamIDs = slices.Clone(old.TeamIDs)
		}
	}
}

// ApplyTeamDeletion removes one team and the rows that point at it.
// Issue rows are deleted later by team_id, not by scanning data.Issues.
func ApplyTeamDeletion(data *domain.Bootstrap, teamID string) error {
	if data == nil || teamID == "" {
		return ErrTeamNotFound
	}
	domain.EnsureTeamDirectory(data)
	if len(data.Teams) <= 1 {
		return ErrLastWorkspaceTeam
	}
	index := domain.TeamIndex(data, teamID)
	if index < 0 {
		return ErrTeamNotFound
	}
	children := append([]string(nil), data.TeamChildren[teamID]...)
	domain.NoteTeamRemoved(data, index)
	delete(data.TeamSettings, teamID)
	delete(data.CycleSettings, teamID)
	for _, childID := range children {
		settings, ok := data.TeamSettings[childID]
		if !ok || settings.ParentTeamID != teamID {
			continue
		}
		settings.ParentTeamID = ""
		data.TeamSettings[childID] = settings
	}
	data.States = dropMatching(data.States, func(state domain.WorkflowState) bool { return state.TeamID == teamID })
	removeTeamLabels(data, teamID)
	var cycleIDs map[string]bool
	data.Cycles, cycleIDs = dropCycles(data.Cycles, teamID)
	data.IssueTemplates = dropMatching(data.IssueTemplates, func(template domain.IssueTemplate) bool { return template.TeamID == teamID })
	data.TeamResourceSections = dropMatching(data.TeamResourceSections, func(section domain.TeamResourceSection) bool { return section.TeamID == teamID })
	data.TeamPinnedResources = dropMatching(data.TeamPinnedResources, func(resource domain.TeamPinnedResource) bool { return resource.TeamID == teamID })
	data.TeamMembers = dropMatching(data.TeamMembers, func(member domain.TeamMember) bool { return member.TeamID == teamID })
	data.Favorites = dropMatching(data.Favorites, func(favorite domain.Favorite) bool {
		return referencesDeletedTeam(favorite.ResourceType, favorite.ResourceID, teamID, cycleIDs)
	})
	data.Subscriptions = dropMatching(data.Subscriptions, func(subscription domain.Subscription) bool {
		return referencesDeletedTeam(subscription.ResourceType, subscription.ResourceID, teamID, cycleIDs)
	})
	for i := range data.Projects {
		if slices.Contains(data.Projects[i].TeamIDs, teamID) {
			data.Projects[i].TeamIDs = removeID(data.Projects[i].TeamIDs, teamID)
		}
	}
	for i := range data.ReleasePipelines {
		if slices.Contains(data.ReleasePipelines[i].TeamIDs, teamID) {
			data.ReleasePipelines[i].TeamIDs = removeID(data.ReleasePipelines[i].TeamIDs, teamID)
		}
	}
	return nil
}

func dropMatching[T any](items []T, drop func(T) bool) []T {
	for i := 0; i < len(items); {
		if !drop(items[i]) {
			i++
			continue
		}
		last := len(items) - 1
		items[i] = items[last]
		items = items[:last]
	}
	return items
}

func dropCycles(items []domain.Cycle, teamID string) ([]domain.Cycle, map[string]bool) {
	ids := map[string]bool{}
	for i := 0; i < len(items); {
		if items[i].TeamID != teamID {
			i++
			continue
		}
		ids[items[i].ID] = true
		last := len(items) - 1
		items[i] = items[last]
		items = items[:last]
	}
	return items, ids
}

func removeTeamLabels(data *domain.Bootstrap, teamID string) {
	if data.LabelIndex == nil {
		data.Labels = dropMatching(data.Labels, func(label domain.IssueLabel) bool { return label.Scope == teamID })
		return
	}
	indexes := append([]int(nil), data.LabelIndex[teamID]...)
	slices.Sort(indexes)
	for i := len(indexes) - 1; i >= 0; i-- {
		index := indexes[i]
		if index < 0 || index >= len(data.Labels) {
			continue
		}
		last := len(data.Labels) - 1
		if index != last {
			moved := data.Labels[last]
			data.Labels[index] = moved
			if moved.Scope != "" {
				// A new list: the old one may belong to an installed snapshot.
				refs := slices.Clone(data.LabelIndex[moved.Scope])
				for j, ref := range refs {
					if ref == last {
						refs[j] = index
						break
					}
				}
				data.LabelIndex[moved.Scope] = refs
			}
		}
		data.Labels = data.Labels[:last]
	}
	delete(data.LabelIndex, teamID)
}

// removeID returns a new list: items may belong to an installed snapshot.
func removeID(items []string, target string) []string {
	kept := make([]string, 0, len(items))
	for _, item := range items {
		if item != target {
			kept = append(kept, item)
		}
	}
	return kept
}

func collectTeamDeletionRecords(snap *teamDeletionSnapshot, next domain.Bootstrap) []metadataRecordChange {
	changes := []metadataRecordChange{}
	drop := func(field, key string) {
		if key == "" {
			return
		}
		changes = append(changes, metadataRecordChange{field: field, key: key, drop: true})
	}
	drop("teams", snap.teamID)
	if snap.hasSettings {
		drop("teamSettings", snap.teamID)
	}
	if snap.hasCycle {
		drop("cycleSettings", snap.teamID)
	}
	for _, state := range snap.states {
		drop("states", state.ID)
	}
	for _, label := range snap.labels {
		drop("labels", label.ID)
	}
	for _, cycle := range snap.cycles {
		drop("cycles", cycle.ID)
	}
	for _, template := range snap.templates {
		drop("issueTemplates", template.ID)
	}
	for _, section := range snap.sections {
		drop("teamResourceSections", section.ID)
	}
	for _, resource := range snap.resources {
		drop("teamPinnedResources", resource.ID)
	}
	for _, favorite := range snap.favorites {
		drop("favorites", favorite.ID)
	}
	for _, subscription := range snap.subscriptions {
		drop("subscriptions", subscription.ID)
	}
	for id, old := range snap.childSettings {
		current, ok := next.TeamSettings[id]
		if !ok || metadataTeamSettingsEqual(old, current) {
			continue
		}
		raw, err := json.Marshal(current)
		if err != nil {
			continue
		}
		base, err := json.Marshal(old)
		if err != nil {
			continue
		}
		changes = append(changes, metadataRecordChange{field: "teamSettings", key: id, base: base, raw: raw})
	}
	if len(snap.projects) > 0 {
		previous := make(map[string]domain.Project, len(snap.projects))
		for _, project := range snap.projects {
			previous[project.ID] = project
		}
		for _, project := range next.Projects {
			old, ok := previous[project.ID]
			if !ok || slices.Equal(old.TeamIDs, project.TeamIDs) {
				continue
			}
			raw, err := json.Marshal(project)
			if err != nil {
				continue
			}
			base, err := json.Marshal(old)
			if err != nil {
				continue
			}
			snap.projectsTouched = true
			changes = append(changes, metadataRecordChange{field: "projects", key: project.ID, base: base, raw: raw})
		}
	}
	if len(snap.pipelines) > 0 {
		previous := make(map[string]domain.ReleasePipeline, len(snap.pipelines))
		for _, pipeline := range snap.pipelines {
			previous[pipeline.ID] = pipeline
		}
		for _, pipeline := range next.ReleasePipelines {
			old, ok := previous[pipeline.ID]
			if !ok || slices.Equal(old.TeamIDs, pipeline.TeamIDs) {
				continue
			}
			raw, err := json.Marshal(pipeline)
			if err != nil {
				continue
			}
			base, err := json.Marshal(old)
			if err != nil {
				continue
			}
			changes = append(changes, metadataRecordChange{field: "releasePipelines", key: pipeline.ID, base: base, raw: raw})
		}
	}
	return changes
}

type teamIssueDeletion struct {
	workspace string
	count     int64
	ids       teamPurgeRows[string]
	stats     teamPurgeRows[issueStatsKey]
}

func (d *teamIssueDeletion) close() {
	d.ids.close()
	d.stats.close()
}

// Match applyIssueStats, including the decimal representation of priority.
func compareTeamPurgeStats(a, b issueStatsKey) int {
	return cmp.Or(cmp.Compare(a.Scope, b.Scope), cmp.Compare(a.ID, b.ID), cmp.Compare(a.State, b.State), cmp.Compare(a.Type, b.Type),
		cmp.Compare(strconv.Itoa(a.Priority), strconv.Itoa(b.Priority)), cmp.Compare(strconv.Itoa(a.Archived), strconv.Itoa(b.Archived)))
}

func (d *teamIssueDeletion) flush(ctx context.Context, tx *sqlTx) error {
	// Keep a repeated key together across input pages. Emit each counter
	// once, in the same order as ordinary issue writers.
	deltas := make(map[issueStatsKey]int64, 250)
	err := d.stats.batches(250, func(keys []issueStatsKey) error {
		for _, key := range keys {
			if len(deltas) == 250 && deltas[key] == 0 {
				if err := applyIssueStats(ctx, tx, d.workspace, deltas); err != nil {
					return err
				}
				clear(deltas)
			}
			deltas[key]--
		}
		return nil
	})
	if err != nil {
		return err
	}
	return applyIssueStats(ctx, tx, d.workspace, deltas)
}

func readTeamIssueDeletion(ctx context.Context, tx *sqlTx, store *SQLiteStore, workspace, teamID string) (_ *teamIssueDeletion, err error) {
	d := &teamIssueDeletion{workspace: workspace}
	d.ids.owner.store, d.stats.owner.store = store, store
	d.ids.ctx, d.ids.compare = ctx, strings.Compare
	d.stats.ctx, d.stats.compare = ctx, compareTeamPurgeStats
	defer func() {
		if err != nil {
			d.close()
		}
	}()
	if teamID == "" {
		return d, nil
	}
	if tx.dialect != "sqlite" {
		if err := lockTeamIssues(ctx, tx, store, workspace, teamID); err != nil {
			return nil, err
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,project_id,assignee_id,state_id,state_type,priority,archived FROM issue_records WHERE workspace_key=? AND team_id=?`, workspace, teamID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		dim := issueStatsDimensions{Team: teamID}
		if err := rows.Scan(&id, &dim.Project, &dim.Assignee, &dim.State, &dim.Type, &dim.Priority, &dim.Archived); err != nil {
			return nil, err
		}
		if err := d.ids.add(id, 64+len(id)); err != nil {
			return nil, err
		}
		d.count++
		keys := map[issueStatsKey]int64{}
		addIssueStats(keys, &dim, -1)
		for key := range keys {
			if err := d.stats.add(key, 192+len(key.ID)+len(key.Type)+len(key.State)); err != nil {
				return nil, err
			}
		}
	}
	return d, rows.Err()
}

func lockTeamIssues(ctx context.Context, tx *sqlTx, store *SQLiteStore, workspace, team string) error {
	ids := teamPurgeRows[string]{ctx: ctx, compare: strings.Compare}
	ids.owner.store = store
	defer ids.close()
	rows, err := tx.QueryContext(ctx, "SELECT id FROM issue_records WHERE workspace_key=? AND team_id=?", workspace, team)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		if err := ids.add(id, 64+len(id)); err != nil {
			return err
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	return ids.batches(issueRecordBatchSize, func(batch []string) error { return lockIssueIDs(ctx, tx, workspace, batch) })
}

func deleteTeamOwnedIssueRecords(ctx context.Context, tx *sqlTx, workspace, teamID string, d *teamIssueDeletion) (int64, error) {
	if d.count == 0 {
		return 0, nil
	}
	queueIssueCountRevision(ctx, tx, workspace)
	tx.issueCounts.purge = d
	err := d.ids.batches(500, func(ids []string) error {
		for _, table := range []string{"issue_label_records", "issue_permission_records", "issue_subscriber_records", "issue_actor_records", "issue_attribute_records", "issue_attachment_records", "issue_search_documents", "issue_identifier_aliases"} {
			if err := deleteRowsByIDs(ctx, tx, table, "issue_id", workspace, ids); err != nil {
				return err
			}
		}
		return deleteTeamIssueContent(ctx, tx, workspace, ids)
	})
	if err != nil {
		return 0, err
	}
	d.ids.close()
	// MySQL journal capture keeps the matched keys until the statement
	// finishes. Bound that set too, after locking all issues in ID order.
	statement := "DELETE FROM issue_records WHERE workspace_key=? AND team_id=?"
	if tx.dialect == "mysql" {
		statement += " LIMIT 500"
	}
	for {
		result, err := tx.ExecContext(ctx, statement, workspace, teamID)
		if err != nil {
			return 0, err
		}
		if tx.dialect != "mysql" {
			break
		}
		n, err := result.RowsAffected()
		if err != nil {
			return 0, err
		}
		if n < 500 {
			break
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE issue_collection_counts SET total=total-? WHERE workspace_key=? AND total>=?`, d.count, workspace, d.count); err != nil {
		return 0, err
	}
	return d.count, nil
}

func deleteTeamIssueContent(ctx context.Context, tx *sqlTx, workspace string, ids []string) error {
	// Resource IDs can also identify projects and import jobs. Even a
	// notification can be keyed by SourceID when it has no IssueID.
	issueID := (&SQLiteStore{dialect: tx.dialect}).jsonText("data", "issueId")
	for chunk := range slices.Chunk(ids, 500) {
		resources, args := bindList("resource_id", chunk)
		// Use the activity IDs while they still exist. The cycle index has
		// a (workspace_key, activity_id) prefix, not an issue_id prefix.
		if _, err := tx.ExecContext(ctx, `DELETE FROM issue_activity_cycles
			WHERE workspace_key=? AND (activity_id, issue_id) IN (
				SELECT id, resource_id FROM workspace_content_records
				WHERE workspace_key=? AND kind='activity' AND `+resources+`)`, append([]any{workspace, workspace}, args...)...); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM workspace_content_records
			WHERE workspace_key=? AND kind IN ('comment','activity','`+issueFieldHistoryKind+`','notification') AND `+resources+`
			AND CASE WHEN kind='notification' THEN `+issueID+`=resource_id ELSE TRUE END`, append([]any{workspace}, args...)...); err != nil {
			return err
		}
	}
	return nil
}

func deleteRowsByIDs(ctx context.Context, tx *sqlTx, table, column, workspace string, ids []string) error {
	if table == "issue_search_documents" {
		if async, err := tx.asyncSearch(ctx, workspace); err != nil || async {
			return err
		}
	}
	const batch = 500
	for start := 0; start < len(ids); start += batch {
		chunk := ids[start:min(start+batch, len(ids))]
		args := make([]any, 0, len(chunk)+1)
		args = append(args, workspace)
		placeholders := make([]string, len(chunk))
		for i, id := range chunk {
			placeholders[i] = "?"
			args = append(args, id)
		}
		query := `DELETE FROM ` + table + ` WHERE workspace_key=? AND ` + column + ` IN (` + strings.Join(placeholders, ",") + `)`
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return err
		}
	}
	return nil
}

// A team deletion can advance authorization on its first inline or split
// change. Hold all affected rows before either representation is written.
func lockTeamDeletion(ctx context.Context, tx *sqlTx, workspace, workspaceID, team string, changes []metadataRecordChange) error {
	if tx.dialect == "sqlite" {
		return nil
	}
	if err := lockRows(ctx, tx, "SELECT user_id FROM team_memberships WHERE workspace_id=? AND team_id=? ORDER BY user_id FOR UPDATE", workspaceID, team); err != nil {
		return err
	}
	if err := lockRows(ctx, tx, "SELECT workspace_key FROM workspace_states WHERE workspace_key=? FOR UPDATE", workspace); err != nil {
		return err
	}
	keys := make([]RecordKey, 0, len(changes))
	for _, c := range changes {
		keys = append(keys, RecordKey{c.field, c.key})
	}
	if _, err := lockRecordRows(ctx, tx, workspace, keys, true); err != nil {
		return err
	}
	return nil
}

func lockTeamDeletionChildren(ctx context.Context, tx *sqlTx, workspace string, ids *teamPurgeRows[string], changes []metadataRecordChange, inline []string) error {
	if tx.dialect == "sqlite" {
		return nil
	}
	index := ""
	if tx.dialect == "mysql" {
		index = " FORCE INDEX (PRIMARY)"
	}
	versions := teamPurgeRows[RecordKey]{ctx: ctx, compare: compareRecordKeys}
	versions.owner.store = ids.owner.store
	defer versions.close()
	add := func(field, key string) error { return versions.add(RecordKey{field, key}, 96+len(field)+len(key)) }
	if len(inline) > 0 {
		if err := add("@core", "root"); err != nil {
			return err
		}
	}
	fields := make([]string, 0, len(changes))
	for _, c := range changes {
		fields = append(fields, c.field)
		if !slices.Contains(inline, c.field) {
			if err := add(c.field, c.key); err != nil {
				return err
			}
		}
	}
	if err := ids.batches(issueRecordBatchSize, func(batch []string) error {
		for _, id := range batch {
			if err := add("issues", id); err != nil {
				return err
			}
		}
		clause, args := bindList("issue_id", batch)
		if err := lockRows(ctx, tx, "SELECT issue_id FROM issue_permission_records"+index+" WHERE workspace_key=? AND "+clause+" ORDER BY issue_id,subject_type,subject_id FOR UPDATE", append([]any{workspace}, args...)...); err != nil {
			return err
		}
		return nil
	}); err != nil {
		return err
	}
	for _, kind := range []string{"activity", "comment", issueFieldHistoryKind, "notification"} {
		if err := ids.batches(issueRecordBatchSize, func(batch []string) error {
			clause, args := bindList("resource_id", batch)
			rows, err := tx.QueryContext(ctx, "SELECT "+recordJournalContentFieldSQL("kind")+",resource_id,id FROM workspace_content_records"+index+" WHERE workspace_key=? AND kind=? AND "+clause+" ORDER BY resource_id,id FOR UPDATE", append([]any{workspace, kind}, args...)...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var field, resource, id string
				if err := rows.Scan(&field, &resource, &id); err != nil {
					rows.Close()
					return err
				}
				key, err := json.Marshal([2]string{resource, id})
				if err != nil {
					rows.Close()
					return err
				}
				if err := add(field, string(key)); err != nil {
					rows.Close()
					return err
				}
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return err
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if err := versions.batches(recordFenceBatch, func(batch []RecordKey) error {
		_, err := tx.lockRecordVersions(workspace, slices.Compact(batch), true)
		return err
	}); err != nil {
		return err
	}
	if len(fields) == 0 {
		return nil
	}
	slices.Sort(fields)
	clause, args := bindList("field", slices.Compact(fields))
	return lockRows(ctx, tx, "SELECT field FROM metadata_field_versions WHERE workspace_key=? AND "+clause+" ORDER BY field FOR UPDATE", append([]any{workspace}, args...)...)
}
