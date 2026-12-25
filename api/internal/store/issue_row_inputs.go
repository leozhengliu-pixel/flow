package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"flow/api/internal/domain"
)

// ErrIssueWriteShape reports an update the row-locked issue writer cannot
// perform: nothing was written, and the installed workspace still can.
var ErrIssueWriteShape = errors.New("issue update needs the installed workspace")

// issueRowFields are read whole on the SQL fallback: the workspace's teams and
// rules, which the callback walks. Every other field is read by key or by the
// few records that a condition selects. When the installed copy matches the
// transaction's metadata stamp and journal coverage after row locks, loadInstalled
// supplies these inputs directly without SQL metadata reads.
var issueRowFields = []string{"cycleSettings", "labelGroups", "slaRules", "teamParents", "teamSettings", "teams", "workspaceSettings"}

var issueKeyFields = []string{"cycles", "documents", "issueSlas", "labels", "notificationPreferences", "projects", "pushSubscriptions", "settings", "states", "userSettings", "users"}

var issueRecipientFields = []string{"integrationConnections", "loops", "webhooks"}

// issueRowInputs collects, in the write's own transaction, the metadata one
// issue update can read. Rows named in a lock are read again after it, so the
// callback sees exactly what the transaction holds.
type issueRowInputs struct {
	issueHotInputs // Reservations and key sets; its data and source stay empty.
	tx             *sqlTx
	workspace      string
	workspaceID    string
	root           []byte
	shapes         map[string]string
	rows           map[RecordKey]metadataCacheRow
	projects       map[string]issueProjectRow
}

type issueProjectRow struct {
	order int
	value domain.Project
}

func issueKeyUsable(key RecordKey) bool {
	return key.ID != "" && validMetadataKey(key) && utf8.ValidString(key.ID)
}

// loadInstalled takes the resident policy and logical source of one installed
// generation, then verifies them against the metadata stamp and journal
// coverage read in this transaction. A false ok falls back to SQL inputs.
func (r *issueRowInputs) loadInstalled(ctx context.Context, workspaceID string) (domain.Bootstrap, *metadataLogicalSource, bool, error) {
	s := r.store
	free := metadataLogicalUnpinnedContext(ctx)
	s.mu.RLock()
	data, found, err := s.storedWorkspaceForReadLocked(free, r.workspace)
	var src *metadataLogicalSource
	if err == nil && found {
		src, err = s.retainMetadataLogicalSource(free, r.workspace)
	}
	s.mu.RUnlock()
	if err != nil {
		if errors.Is(err, ErrBoundedMetadataCoverage) {
			return domain.Bootstrap{}, nil, false, nil
		}
		return domain.Bootstrap{}, nil, false, err
	}
	if src == nil {
		return domain.Bootstrap{}, nil, false, nil
	}
	stamp, err := readMetadataStampWithCoverage(ctx, r.tx, r.workspace)
	if err != nil {
		src.Release()
		if errors.Is(err, ErrRecordJournalCoverage) {
			return domain.Bootstrap{}, nil, false, nil
		}
		return domain.Bootstrap{}, nil, false, err
	}
	if stamp.workspaceID != workspaceID {
		src.Release()
		return domain.Bootstrap{}, nil, false, ErrResourceAccessChanged
	}
	if src.behind.Load() || src.Stamp().revision < 0 || src.Stamp() != stamp || data.Workspace.ID != workspaceID {
		src.Release()
		return domain.Bootstrap{}, nil, false, nil
	}
	policy := domain.Bootstrap{
		Workspace:         data.Workspace,
		Teams:             data.Teams,
		TeamSettings:      data.TeamSettings,
		TeamParents:       data.TeamParents,
		WorkspaceSettings: data.WorkspaceSettings,
		TeamByID:          data.TeamByID,
		TeamByKey:         data.TeamByKey,
		TeamChildren:      data.TeamChildren,
	}
	return policy, src, true, nil
}

// load reads the core fields and the complete small collections, without locks.
func (r *issueRowInputs) load(ctx context.Context) error {
	size := metadataByteLength(r.tx.dialect, "data")
	var length int64
	var raw []byte
	err := r.tx.QueryRowContext(ctx, `SELECT workspace_id,`+size+`,CASE WHEN `+size+`<=? THEN data ELSE NULL END FROM workspace_states WHERE workspace_key=?`,
		MetadataRecordPageMaxBytes, r.workspace).Scan(&r.workspaceID, &length, &raw)
	if err != nil {
		return err
	}
	if raw == nil {
		return ErrIssueWriteShape
	}
	if err := r.reserve(ctx, uint64(length)*8+64<<10); err != nil {
		return err
	}
	if r.root, r.shapes, err = residentMetadataRootForPolicy(raw, false); err != nil {
		if errors.Is(err, ErrBoundedMetadataCoverage) || errors.Is(err, ErrMetadataPageBudget) {
			return ErrIssueWriteShape
		}
		return err
	}
	// A collection that still has records inside the root needs its complete,
	// ordered writer and reader.
	var inline map[string]json.RawMessage
	if err := json.Unmarshal(raw, &inline); err != nil {
		return err
	}
	for _, field := range slices.Concat(issueRowFields, issueKeyFields, issueRecipientFields) {
		if value := strings.TrimSpace(string(inline[field])); value != "" && value != "null" && value != "[]" && value != "{}" {
			return ErrIssueWriteShape
		}
	}
	where, args := bindList("field", issueRowFields)
	return r.read(ctx, "workspace_key=? AND "+where, append([]any{r.workspace}, args...)...)
}

func (r *issueRowInputs) read(ctx context.Context, where string, args ...any) error {
	rows, err := r.tx.QueryContext(ctx, `SELECT field,record_key,collection_order,data FROM workspace_metadata_records WHERE `+where, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var cost uint64
	for rows.Next() {
		var row metadataCacheRow
		if err := rows.Scan(&row.Field, &row.Key, &row.Order, &row.Data); err != nil {
			return err
		}
		cost += uint64(len(row.Data))*8 + 1024
		r.rows[RecordKey{row.Field, row.Key}] = row
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	return r.reserve(ctx, cost+4096)
}

// refresh reads keys again. A record that is gone leaves the input.
func (r *issueRowInputs) refresh(ctx context.Context, keys []RecordKey) error {
	keys = slices.DeleteFunc(slices.Clone(keys), func(key RecordKey) bool { return key.Kind == "projects" || !issueKeyUsable(key) })
	slices.SortFunc(keys, compareRecordKeys)
	for part := range slices.Chunk(slices.Compact(keys), recordFenceBatch) {
		for _, key := range part {
			delete(r.rows, key)
		}
		where, args := recordFencePredicate(r.workspace, part, r.tx.dialect == "sqlite")
		if err := r.read(ctx, where, args...); err != nil {
			return err
		}
	}
	return nil
}

// related returns the keys of the records whose relation names one of values.
// The caller filters the decoded records again.
func (r *issueRowInputs) related(ctx context.Context, field, relation string, values []string) ([]RecordKey, error) {
	if len(values) == 0 {
		return nil, nil
	}
	complete, err := labelCatalogCollectionComplete(ctx, r.store, r.tx, r.workspace, field)
	if err != nil {
		return nil, err
	}
	var keys []RecordKey
	for part := range slices.Chunk(values, recordFenceBatch) {
		var rows *sql.Rows
		if complete {
			hashes := make([]string, len(part))
			for i, value := range part {
				hashes[i] = metadataFingerprint([]byte(value))
			}
			where, args := bindList("value_hash", hashes)
			rows, err = r.tx.QueryContext(ctx, `SELECT record_key FROM metadata_catalog_relations WHERE workspace_key=? AND field=? AND relation=? AND `+where, append([]any{r.workspace, field, relation}, args...)...)
		} else {
			where, args := bindList(r.store.jsonText("data", relation), part)
			rows, err = r.tx.QueryContext(ctx, `SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND `+where, append([]any{r.workspace, field}, args...)...)
		}
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			key := RecordKey{Kind: field}
			if err := rows.Scan(&key.ID); err != nil {
				rows.Close()
				return nil, err
			}
			keys = append(keys, key)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
	}
	return keys, nil
}

// loadStates reads the workflows the teams use, and the shared statuses.
func (r *issueRowInputs) loadStates(ctx context.Context, teams map[string]bool) error {
	settings := map[string]domain.TeamSettings{}
	for key, row := range r.rows {
		if key.Kind != "teamSettings" {
			continue
		}
		var value domain.TeamSettings
		if err := json.Unmarshal(row.Data, &value); err != nil {
			return err
		}
		settings[key.ID] = value
	}
	owners := map[string]bool{"": true}
	for team := range teams {
		if owner, found := domain.WorkflowOwner(settings, team); found {
			owners[owner] = true
		}
	}
	for part := range slices.Chunk(slices.Sorted(maps.Keys(owners)), recordFenceBatch) {
		where, args := bindList(`COALESCE(`+r.store.jsonText("data", "teamId")+`,'')`, part)
		if err := r.read(ctx, `workspace_key=? AND field='states' AND `+where, append([]any{r.workspace}, args...)...); err != nil {
			return err
		}
	}
	return nil
}

// loadLabelsNamed reads the labels that carry one of the names, in any case.
// The caller compares the names again.
func (r *issueRowInputs) loadLabelsNamed(ctx context.Context, names []string) error {
	name := `TRIM(` + r.store.jsonText("data", "name") + `)`
	folded, lengths := []string{}, []any{}
	for _, value := range names {
		value = strings.TrimSpace(value)
		folded = append(folded, strings.ToLower(value))
		if len(value) != utf8.RuneCountInString(value) {
			lengths = append(lengths, utf8.RuneCountInString(value))
		}
	}
	for part := range slices.Chunk(folded, recordFenceBatch) {
		where, args := bindList(`LOWER(`+name+`)`, part)
		if err := r.read(ctx, `workspace_key=? AND field='labels' AND `+where, append([]any{r.workspace}, args...)...); err != nil {
			return err
		}
	}
	if len(lengths) != 0 && r.tx.dialect != "mysql" {
		// LOWER may know ASCII letters only. Names of equal length can match.
		for part := range slices.Chunk(lengths, recordFenceBatch) {
			marks := strings.TrimSuffix(strings.Repeat("?,", len(part)), ",")
			if err := r.read(ctx, `workspace_key=? AND field='labels' AND LENGTH(`+name+`) IN (`+marks+`)`, append([]any{r.workspace}, part...)...); err != nil {
				return err
			}
		}
	}
	return nil
}

// mentioned returns the users whose handle the new description text can name:
// what domain.UserMatchesTextMention selects, or a little more.
func (r *issueRowInputs) mentioned(ctx context.Context, text string) ([]RecordKey, error) {
	text = strings.ReplaceAll(strings.ToLower(text), "\x00", "")
	if !strings.Contains(text, "@") {
		return nil, nil
	}
	body, position, octets := "?", "INSTR(m.body,'@'||%s)", "LENGTH(CAST(%s AS BLOB))"
	switch r.tx.dialect {
	case "mysql":
		body, position = "CONVERT(? USING utf8mb4) COLLATE utf8mb4_bin", "INSTR(m.body,CONCAT('@',%s))"
	case "postgres":
		body, position, octets = "CAST(? AS TEXT)", "STRPOS(m.body,'@'||%s)", "OCTET_LENGTH(%s)"
	}
	args, first := []any{text}, []string{}
	if r.tx.dialect != "mysql" {
		// LOWER may know ASCII letters only: then the first letter decides.
		seen := map[rune]bool{}
		for _, part := range strings.Split(text, "@")[1:] {
			start, size := utf8.DecodeRuneInString(part)
			if size == 0 || seen[start] {
				continue
			}
			for letter := start; !seen[letter]; letter = unicode.SimpleFold(letter) {
				seen[letter] = true
				first = append(first, string(letter))
			}
		}
	}
	args = append(args, r.workspace)
	var matches []string
	for _, field := range []string{"email", "name", "displayName"} {
		handle := `COALESCE(` + r.store.jsonText("u.data", field) + `,'')`
		if field == "displayName" {
			handle = `REPLACE(` + handle + `,' ','')`
		}
		matches = append(matches, fmt.Sprintf(position, `LOWER(`+handle+`)`)+">0")
		if len(first) != 0 {
			where, values := bindList(`SUBSTR(`+handle+`,1,1)`, first)
			matches = append(matches, fmt.Sprintf(octets, handle)+`<>LENGTH(`+handle+`) AND `+where)
			args = append(args, values...)
		}
	}
	rows, err := r.tx.QueryContext(ctx, `SELECT u.record_key FROM (SELECT `+body+` AS body) m CROSS JOIN workspace_metadata_records u
		WHERE u.workspace_key=? AND u.field='users' AND (`+strings.Join(matches, " OR ")+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []RecordKey
	for rows.Next() {
		key := RecordKey{Kind: "users"}
		if err := rows.Scan(&key.ID); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, errors.Join(rows.Err(), rows.Close())
}

// loadProjects reads the header of every project and the milestones of the
// complete ones, whose rows the caller has locked. The compact and split
// storage of a project never matters to the callback, and neither do its
// progress series: one placeholder point says that they exist.
func (r *issueRowInputs) loadProjects(ctx context.Context, ids, complete map[string]bool) error {
	keys := slices.DeleteFunc(slices.Sorted(maps.Keys(ids)), func(id string) bool { return !issueKeyUsable(RecordKey{"projects", id}) })
	if len(keys) == 0 {
		return nil
	}
	sample := firstProjectProgressSampleSQL(r.tx.dialect)
	history := sample + ` IS NOT NULL OR EXISTS(SELECT 1 FROM workspace_content_records h WHERE h.workspace_key=workspace_metadata_records.workspace_key AND h.kind='` + projectProgressKind + `' AND ` +
		r.store.metadataRecordKeyEquals("h.resource_id", "workspace_metadata_records.record_key") + ` AND ` + strings.ReplaceAll(sample, "data", "h.data") + ` IS NOT NULL)`
	columns := `record_key,collection_order,CASE WHEN ` + history + ` THEN 1 ELSE 0 END`
	for _, name := range []string{"id", "name", "icon", "color", "teamIds"} {
		columns += "," + r.store.jsonText("data", name)
	}
	for part := range slices.Chunk(keys, recordFenceBatch) {
		where, args := bindList("record_key", part)
		rows, err := r.tx.QueryContext(ctx, `SELECT `+columns+` FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND `+where, append([]any{r.workspace}, args...)...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var row issueProjectRow
			var key string
			var id, name, icon, color, teams sql.NullString
			var started int
			err := rows.Scan(&key, &row.order, &started, &id, &name, &icon, &color, &teams)
			if err == nil && teams.String != "" {
				err = json.Unmarshal([]byte(teams.String), &row.value.TeamIDs)
			}
			if err != nil {
				rows.Close()
				return err
			}
			if id.String != key {
				rows.Close()
				return ErrIssueWriteShape
			}
			row.value.ID, row.value.Name, row.value.Icon, row.value.Color = key, name.String, icon.String, color.String
			if started != 0 {
				row.value.ProgressHistory = make([]domain.ProjectProgressHistoryPoint, 1)
			}
			r.projects[key] = row
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
	}
	if err := r.reserve(ctx, uint64(len(r.projects)+1)*4096); err != nil {
		return err
	}
	phase := -1
	for _, id := range slices.Sorted(maps.Keys(complete)) {
		row, found := r.projects[id]
		if !found {
			continue
		}
		if phase < 0 {
			var err error
			if phase, err = r.store.coldProjectPhase(ctx, r.tx, copyStamp{workspaceID: r.workspaceID}); err != nil {
				return err
			}
		}
		project, err := r.completeProject(ctx, row.value, phase)
		if err != nil {
			return err
		}
		project.ProgressHistory = row.value.ProgressHistory
		row.value = project
		r.projects[id] = row
	}
	return nil
}

func (r *issueRowInputs) completeProject(ctx context.Context, header domain.Project, phase int) (domain.Project, error) {
	var project domain.Project
	if phase < projectSplitReadRows {
		var raw []byte
		err := r.tx.QueryRowContext(ctx, `SELECT `+projectRecordWithoutProgressSQL(r.tx.dialect)+` FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND `+
			r.store.metadataRecordKeyEquals("record_key", "?"), r.workspace, header.ID).Scan(&raw)
		if err != nil {
			return project, err
		}
		if err := r.reserve(ctx, uint64(len(raw))*8+4096); err != nil {
			return project, err
		}
		return project, json.Unmarshal(raw, &project)
	}
	owner := &ResourceRead{store: r.store}
	r.release = append(r.release, owner.Close)
	// The split readers take only the reader their context is bound to.
	ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: r.store.db, workspace: r.workspace, reader: r.tx})
	project, shape, err := owner.projectDetailParent(ctx, r.tx, r.workspace, header.ID, header, phase)
	if err != nil {
		if errors.Is(err, ErrResourceAccessChanged) {
			// The row is locked, so only a decoding difference is left.
			return project, ErrIssueWriteShape
		}
		return project, err
	}
	project.Milestones, err = owner.readProjectSplitMilestones(ctx, r.tx, r.workspace, header.ID, shape.milestones, shape.milestonesNil)
	return project, err
}

// assemble returns the resident policy and a source of every input. A
// selector that asks for a field this did not read fails; it never reads an
// empty collection.
func (r *issueRowInputs) assemble(ctx context.Context) (domain.Bootstrap, *metadataLogicalSource, error) {
	var policy domain.Bootstrap
	if err := json.Unmarshal(r.root, &policy); err != nil {
		return policy, nil, err
	}
	rows := slices.SortedFunc(maps.Values(r.rows), func(a, b metadataCacheRow) int {
		return cmp.Or(cmp.Compare(a.Field, b.Field), cmp.Compare(a.Order, b.Order), cmp.Compare(a.Key, b.Key))
	})
	add := func(data *domain.Bootstrap, resident bool) error {
		for _, row := range rows {
			if resident != (metadataResidencyFields()[row.Field] == "policy") {
				continue
			}
			shape := r.shapes[row.Field]
			if shape != "array" && shape != "map" {
				return ErrIssueWriteShape
			}
			if err := appendResidentMetadataRow(data, row, shape); err != nil {
				return err
			}
			if index, _, _ := metadataLogicalField(row.Field); shape == "array" {
				items := reflect.ValueOf(data).Elem().Field(index)
				if items.Index(items.Len()-1).FieldByName("ID").String() != row.Key {
					return ErrIssueWriteShape
				}
			}
		}
		return nil
	}
	if err := add(&policy, true); err != nil {
		return policy, nil, err
	}
	domain.RebuildTeamDirectory(&policy)
	data := cloneBootstrap(policy)
	if err := add(&data, false); err != nil {
		return policy, nil, err
	}
	for _, id := range slices.SortedFunc(maps.Keys(r.projects), func(a, b string) int {
		return cmp.Or(cmp.Compare(r.projects[a].order, r.projects[b].order), cmp.Compare(a, b))
	}) {
		data.Projects = append(data.Projects, r.projects[id].value)
	}
	domain.RebuildTeamDirectory(&data)
	normalizeStoredMetadata(&data)
	source, err := captureMetadataLogicalSource(ctx, data, copyStamp{workspaceID: r.workspaceID, revision: -1})
	if err != nil {
		return policy, nil, err
	}
	// Membership comes from SQL (issueMoveAudience, issueEditorLookups).
	loaded := slices.Concat(issueRowFields, issueKeyFields, []string{"members"})
	for _, field := range persistedMetadataFields() {
		if metadataResidencyFields()[field.name] == "records" && !slices.Contains(loaded, field.name) {
			source.fields[field.index].blocked, source.fields[field.index].unavailable = true, true
		}
	}
	return policy, source, nil
}

// recipientsConfigured reports whether a webhook, an event loop or a chat
// connection consumes the event's previous values.
func (r *issueRowInputs) recipientsConfigured(ctx context.Context) (bool, error) {
	where, args := bindList("field", issueRecipientFields)
	columns := "field"
	for _, name := range []string{"enabled", "url", "status", "triggerType", "provider"} {
		columns += "," + r.store.jsonText("data", name)
	}
	rows, err := r.tx.QueryContext(ctx, `SELECT `+columns+` FROM workspace_metadata_records WHERE workspace_key=? AND `+where, append([]any{r.workspace}, args...)...)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	needed := false
	for rows.Next() && !needed {
		var field string
		var enabled, url, status, trigger, provider sql.NullString
		if err := rows.Scan(&field, &enabled, &url, &status, &trigger, &provider); err != nil {
			return false, err
		}
		on := enabled.String == "true" || enabled.String == "1"
		switch field {
		case "webhooks":
			needed = on && strings.TrimSpace(url.String) != ""
		case "loops":
			needed = on && status.String != "draft" && trigger.String != "" && trigger.String != "schedule"
		case "integrationConnections":
			needed = (provider.String == "feishu" || provider.String == "lark") && status.String == "connected"
		}
	}
	return needed, errors.Join(rows.Err(), rows.Close())
}
