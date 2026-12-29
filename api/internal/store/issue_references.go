package store

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"iter"
	"slices"
	"strconv"
	"strings"

	"flow/api/internal/domain"
)

// Display metadata has one owner. Refresh it on reads instead of rewriting
// every referencing issue when a member, team, status or label is renamed.
type issueReferences struct {
	teams         map[string]domain.Team
	states        map[string]domain.WorkflowState
	users         map[string]domain.User
	labels        map[string]domain.IssueLabel
	projects      map[string]domain.ProjectSummary
	deletedLabels map[string]bool
}

func newIssueReferences(data domain.Bootstrap) issueReferences {
	r := issueReferences{
		teams: map[string]domain.Team{}, states: map[string]domain.WorkflowState{}, users: map[string]domain.User{},
		labels: map[string]domain.IssueLabel{}, projects: map[string]domain.ProjectSummary{},
	}
	for _, v := range data.Teams {
		r.teams[v.ID] = v
	}
	for _, v := range data.States {
		r.states[v.ID] = v
	}
	for _, v := range data.Users {
		r.users[v.ID] = v
	}
	for _, v := range data.Labels {
		r.labels[v.ID] = v
	}
	for _, v := range data.Projects {
		r.projects[v.ID] = domain.ProjectSummary{ID: v.ID, Name: v.Name, Icon: v.Icon, Color: v.Color}
	}
	return r
}

func (r issueReferences) resolve(issue domain.Issue) domain.Issue {
	if v, ok := r.teams[issue.Team.ID]; ok {
		issue.Team = v
	}
	if v, ok := r.states[issue.State.ID]; ok {
		issue.State = v
	}
	if v, ok := r.users[issue.Creator.ID]; ok {
		issue.Creator = v
	}
	// Keep the original attribution for departures and external creators.
	cloned := false
	for i := range issue.Attachments {
		if user := r.users[issue.Attachments[i].Creator.ID]; user.Deleted {
			if !cloned {
				issue.Attachments = slices.Clone(issue.Attachments)
				cloned = true
			}
			issue.Attachments[i].Creator = user
		}
	}
	if issue.Assignee != nil {
		if v, ok := r.users[issue.Assignee.ID]; ok {
			issue.Assignee = &v
		}
	}
	if issue.Delegate != nil {
		if v, ok := r.users[issue.Delegate.ID]; ok {
			issue.Delegate = &v
		}
	}
	if issue.Project != nil {
		if v, ok := r.projects[issue.Project.ID]; ok {
			issue.Project = &v
		}
	}
	issue = hideDeletedIssueLabels(issue, r.deletedLabels)
	issue.Labels = slices.Clone(issue.Labels)
	for i, v := range issue.Labels {
		if current, ok := r.labels[v.ID]; ok {
			issue.Labels[i] = current
		}
		issue.Labels[i].IssueCount = 0
	}
	return issue
}

func (r issueReferences) equalOwned(previous []byte, next domain.Issue) bool {
	if len(previous) == 0 {
		return false
	}
	var old domain.Issue
	if json.Unmarshal(previous, &old) != nil {
		return false
	}
	equal, _ := r.equalDecodedOwned(old, next, nil)
	return equal
}

// equalDecodedOwned is equalOwned for a stored payload its caller already
// decoded. Only the data columns are compared, so only those are encoded.
// A non-nil admit admits each encoding before it is made; its refusal is
// returned (an encoding failure is an inequality, as in equalOwned).
func (r issueReferences) equalDecodedOwned(old, next domain.Issue, admit *issueRecordComparisonAdmission) (bool, error) {
	// Status type is an indexed issue dimension and must still be updated.
	if old.State.Type != next.State.Type {
		return false, nil
	}
	resolved := r.resolve(old)
	if err := admit.encode(resolved); err != nil {
		return false, err
	}
	before, err := issueRecordDetail(resolved)
	if err != nil {
		return false, nil
	}
	// The first encoding stays live, by its own size, while the second is
	// made.
	if err := admit.retain(before); err != nil {
		return false, err
	}
	resolved = r.resolve(next)
	if err := admit.encode(resolved); err != nil {
		return false, err
	}
	after, err := issueRecordDetail(resolved)
	if err != nil {
		return false, nil
	}
	return bytes.Equal(before, after), nil
}

func (r issueReferences) equalDisplayData(previous, next []byte) bool {
	if bytes.Equal(previous, next) {
		return true
	}
	if len(previous) == 0 {
		return false
	}
	return bytes.Equal(r.canonicalDisplayData(previous), r.canonicalDisplayData(next))
}

// canonicalDisplayData re-encodes a record with its people (user, actor,
// lead, creator, owner) as the directory shows them now.
func (r issueReferences) canonicalDisplayData(raw []byte) []byte {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return raw
	}
	for _, field := range []string{"user", "actor", "lead", "creator", "owner"} {
		var user domain.User
		if json.Unmarshal(fields[field], &user) == nil {
			if current, ok := r.users[user.ID]; ok {
				fields[field], _ = json.Marshal(current)
			}
		}
	}
	if _, wrapped := fields["parent"]; wrapped && len(fields["item"]) > 0 {
		fields["item"] = r.canonicalDisplayData(fields["item"])
	}
	out, err := marshalMetadataRawObject(fields)
	if err != nil {
		return raw
	}
	return out
}

func refreshDisplayReferences(data *domain.Bootstrap) {
	r := newIssueReferences(*data)
	user := func(value domain.User) domain.User {
		if current, ok := r.users[value.ID]; ok {
			return current
		}
		return value
	}
	for i := range data.Members {
		data.Members[i].User = user(data.Members[i].User)
	}
	for i := range data.Projects {
		if data.Projects[i].Lead != nil {
			value := user(*data.Projects[i].Lead)
			data.Projects[i].Lead = &value
		}
		if data.Projects[i].Creator != nil {
			value := user(*data.Projects[i].Creator)
			data.Projects[i].Creator = &value
		}
	}
	for i := range data.Initiatives {
		data.Initiatives[i].Creator = user(data.Initiatives[i].Creator)
		if data.Initiatives[i].Owner != nil {
			value := user(*data.Initiatives[i].Owner)
			data.Initiatives[i].Owner = &value
		}
	}
	for key, items := range data.ProjectUpdates {
		for i := range items {
			items[i].User = user(items[i].User)
		}
		data.ProjectUpdates[key] = items
	}
	for key, items := range data.InitiativeUpdates {
		for i := range items {
			items[i].User = user(items[i].User)
		}
		data.InitiativeUpdates[key] = items
	}
	for key, items := range data.Comments {
		for i := range items {
			items[i].User = user(items[i].User)
		}
		data.Comments[key] = items
	}
	for key, items := range data.Activities {
		for i := range items {
			items[i].Actor = user(items[i].Actor)
		}
		data.Activities[key] = items
	}
	for i := range data.Notifications {
		data.Notifications[i].Actor = user(data.Notifications[i].Actor)
	}
}

func refreshIssueReferences(data *domain.Bootstrap) {
	refreshIssueReferencesWithBase(data, nil)
}

func refreshIssueReferencesWithBase(data *domain.Bootstrap, base *recordBase) {
	refs := newIssueReferences(*data)
	for i, issue := range data.Issues {
		data.Issues[i] = refs.resolve(issue)
		if base != nil && issue.State.Type != data.Issues[i].State.Type {
			base.checkReferences = false
		}
	}
	if base != nil {
		base.resolvedIssues = base.checkReferences
	}
}

// IssueMilestoneNames collects names by project and milestone ID in the existing reference read.
type IssueMilestoneNames map[[2]string]string

func (names IssueMilestoneNames) Context(ctx context.Context) context.Context {
	return context.WithValue(ctx, issueMilestoneNamesKey{}, names)
}

type issueMilestoneNamesKey struct{}

func (s *SQLiteStore) resolveIssueReferences(ctx context.Context, workspace string, issues []domain.Issue) error {
	return s.resolveIssueReferencesWithin(ctx, workspace, issues, 0)
}

func (s *SQLiteStore) resolveIssueReferencesWithin(ctx context.Context, workspace string, issues []domain.Issue, maxBytes int) error {
	if len(issues) == 0 {
		return nil
	}
	names, _ := ctx.Value(issueMilestoneNamesKey{}).(IssueMilestoneNames)
	ids := []string{}
	for _, issue := range issues {
		ids = append(ids, issue.Team.ID, issue.State.ID, issue.Creator.ID)
		for i := range issue.Attachments {
			ids = append(ids, issue.Attachments[i].Creator.ID)
		}
		if issue.Assignee != nil {
			ids = append(ids, issue.Assignee.ID)
		}
		if issue.Delegate != nil {
			ids = append(ids, issue.Delegate.ID)
		}
		if issue.Project != nil {
			ids = append(ids, issue.Project.ID)
			if names != nil && issue.ProjectMilestoneID != nil {
				names[[2]string{issue.Project.ID, *issue.ProjectMilestoneID}] = ""
			}
		}
		for _, label := range issue.Labels {
			ids = append(ids, label.ID)
		}
	}
	refs, err := s.readIssueReferencesWithin(ctx, workspace, ids, maxBytes)
	if err != nil {
		return err
	}
	if err := s.HideDeletedIssueLabels(ctx, workspace, issues); err != nil {
		return err
	}
	for i, issue := range issues {
		issues[i] = refs.resolve(issue)
	}
	return nil
}

// Drop large, unused values without rebuilding the object from JSON paths.
// The original spelling, order and types of display fields matter to Unmarshal,
// including repeated keys and nulls. Keep malformed input for the same decoder.
func issueReferenceProjection(dialect string, milestones bool) string {
	fields := "'users','projects'"
	if milestones {
		fields = "'users'"
	}
	size := metadataByteLength(dialect, "data")
	guard := "CASE WHEN field IN (" + fields + ") AND " + size + " BETWEEN 4097 AND " + strconv.Itoa(MetadataRecordPageMaxBytes-metadataPageOverhead) + " THEN "
	switch dialect {
	case "mysql":
		// JSON_REMOVE normalizes duplicate keys. Splice out a string only
		// up to a plain closing quote, leaving escaped descriptions intact.
		const key = `IF(field='projects','"description":"','"profile":"')`
		start := "(LOCATE(" + key + ",data)+LENGTH(" + key + "))"
		end := `LOCATE('"',data,` + start + ")"
		return guard + `CASE WHEN LOCATE(` + key + `,data)>0 AND LOCATE(X'00',data)=0
			AND CAST(CONVERT(data USING utf8mb4) AS BINARY)=data AND JSON_VALID(CONVERT(data USING utf8mb4))
			THEN CASE WHEN SUBSTR(data,` + end + `-1,1)<>X'5C'
				THEN INSERT(data,` + start + "," + end + "-" + start + ",'') END END END"
	default:
		// Keep duplicate members in document order. For non-string display
		// values let Go report the original type (including booleans).
		return guard + `CASE WHEN instr(CAST(data AS BLOB),x'00')=0 AND instr(CAST(data AS BLOB),x'5C75')=0
			AND substr(CAST(data AS BLOB),1,3)<>x'EFBBBF' AND json_valid(CAST(data AS TEXT)) THEN
			CASE WHEN field='users' THEN ` + recordWithoutFieldsSQL(dialect, []string{"profile", "bio"}) + `
			WHEN json_type(CAST(data AS TEXT))='object' THEN (
				SELECT CAST(json_group_object(j.key,j.value ORDER BY j.id) AS BLOB)
				FROM json_each(CAST(data AS TEXT)) j WHERE lower(j.key) IN ('id','name','icon','color')
				HAVING count(*)=count(CASE WHEN j.type IN ('text','null') THEN 1 END)
			) END END END`
	}
}

// Keep the first occurrence of each reference in request order. A nil
// set preserves repeated labels, with a separate charge for each occurrence.
func referencePages(ids []string, seen map[string]bool, limit int, separateNUL bool) iter.Seq[[]string] {
	return func(yield func([]string) bool) {
		var page []string
		size := 0
		for _, id := range ids {
			if seen[id] {
				continue
			}
			if seen != nil {
				seen[id] = true
			}
			// Detail reads need the requested spelling even when PostgreSQL
			// strips NUL on binding. Oversized keys also stay point reads.
			point := len(id) > 16<<10 || separateNUL && strings.IndexByte(id, 0) >= 0
			if len(page) > 0 && (point || len(page) == limit || size+len(id) > 16<<10 || seen == nil && slices.Contains(page, id)) {
				if !yield(page) {
					return
				}
				page, size = nil, 0
			}
			if point {
				if !yield([]string{id}) {
					return
				}
				continue
			}
			page = append(page, id)
			size += len(id)
		}
		if len(page) > 0 {
			yield(page)
		}
	}
}

func (s *SQLiteStore) visitReferenceRows(ctx context.Context, query string, args []any, visit func(*sql.Rows) error) error {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := visit(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// Build the window around the shared metadata selection for the current allowance.
func issueReferenceWindow(dialect string, milestones bool, pageBytes int) (prefix, suffix string) {
	length := metadataByteLength(dialect, "data")
	limit := strconv.Itoa(pageBytes)
	if dialect == "postgres" {
		// Sorting keys and lengths and fetching the rows that fit costs less
		// than scanning wide project descriptions with a regular expression.
		prefix = `SELECT p.field,p.record_key,p.size_bytes,m.data FROM (
			SELECT workspace_key,field,record_key,` + length + ` AS size_bytes,
			SUM(` + length + `) OVER (ORDER BY ` + length + `,field,record_key ROWS UNBOUNDED PRECEDING) AS page_bytes
			`
		suffix = `
		) p LEFT JOIN workspace_metadata_records m ON p.page_bytes<=` + limit + `
			AND m.workspace_key=p.workspace_key AND m.field=p.field AND m.record_key=p.record_key`
		return prefix, suffix
	}
	projection := issueReferenceProjection(dialect, milestones)
	projected := metadataByteLength(dialect, "projected")
	barrier := ""
	if dialect == "sqlite" {
		barrier = " LIMIT -1 OFFSET 0"
	}
	// Order by original size and charge projected bytes. Rebuild wide
	// projections only on the accepted side of the join, in this snapshot.
	prefix = `SELECT p.kind,p.record_key,p.size_bytes,
			CASE WHEN p.page_bytes<=` + limit + ` THEN
				CASE WHEN p.projected_bytes IS NULL THEN m.data ELSE COALESCE(p.small,` + projection + `) END END FROM (
			SELECT /*+ NO_MERGE(r) */ r.*,SUM(COALESCE(projected_bytes,size_bytes)) OVER
				(ORDER BY size_bytes,kind,record_key ROWS UNBOUNDED PRECEDING) AS page_bytes
			FROM (SELECT /*+ NO_MERGE(v) */ workspace_key,field AS kind,record_key,size_bytes,` + projected + ` AS projected_bytes,
				CASE WHEN ` + projected + `<=` + strconv.Itoa(metadataSummaryMaxBytes) + ` THEN projected END AS small
				FROM (SELECT workspace_key,field,record_key,` + length + ` AS size_bytes,` + projection + ` AS projected
					`
	suffix = barrier + `
				) v` + barrier + `
			) r
		) p LEFT JOIN workspace_metadata_records m ON p.small IS NULL AND p.page_bytes<=` + limit + `
			AND m.workspace_key=p.workspace_key AND m.field=p.kind AND m.record_key=p.record_key`
	return prefix, suffix
}

// Validators may call queries while holding the workspace mutation lock.
// Resolve references through bounded SQL reads rather than reacquiring that lock.
func (s *SQLiteStore) readIssueReferences(ctx context.Context, workspace string, ids []string) (issueReferences, error) {
	return s.readIssueReferencesWithin(ctx, workspace, ids, 0)
}

func (s *SQLiteStore) readIssueReferencesWithin(ctx context.Context, workspace string, ids []string, maxBytes int) (issueReferences, error) {
	refs := newIssueReferences(domain.Bootstrap{})
	used := 0
	names, _ := ctx.Value(issueMilestoneNamesKey{}).(IssueMilestoneNames)
	const budget = MetadataRecordPageMaxBytes - metadataPageOverhead
	prefix, suffix := issueReferenceWindow(s.dialect, len(names) > 0, budget)
	var pending []issueCandidateReferenceRow
	read := func(where string, args []any) error {
		if maxBytes > 0 && maxBytes-used < budget {
			prefix, suffix = issueReferenceWindow(s.dialect, len(names) > 0, maxBytes-used)
		}
		filter, args := s.deliveryOwnerFilter(ctx, workspace, append([]any{workspace}, args...))
		query := prefix + "FROM workspace_metadata_records WHERE workspace_key=? AND (" + where + ")" + filter + suffix
		return s.visitReferenceRows(ctx, query, args, func(rows *sql.Rows) error {
			var row issueCandidateReferenceRow
			if err := rows.Scan(&row.field, &row.key, &row.size, &row.raw); err != nil {
				return err
			}
			// A limited group shares one allowance across all pages. An
			// omitted row already exceeded the SQL window for this page.
			if maxBytes > 0 {
				if row.raw == nil || len(row.raw) > maxBytes-used {
					return ErrMetadataPageBudget
				}
				used += len(row.raw)
			}
			if row.raw == nil {
				pending = append(pending, row)
			} else if err := refs.decodeReference(row.field, names, func(target any) error {
				return json.Unmarshal(row.raw, target)
			}); err != nil {
				return err
			}
			return nil
		})
	}
	for ids := range referencePages(ids, map[string]bool{"": true}, MetadataRecordBatchMaxKeys, false) {
		where, args := bindList("record_key", ids)
		if err := read("field IN ('teams','states','users','labels','projects') AND "+where, args); err != nil {
			return refs, err
		}
		// Pack only omitted field/key pairs. The query rechecks the budget
		// in case a record grew between statements.
		for len(pending) > 0 {
			slices.SortFunc(pending, func(a, b issueCandidateReferenceRow) int { return cmp.Compare(b.size, a.size) })
			if row := pending[0]; row.size > budget {
				if err := refs.decodeReference(row.field, names, func(target any) error {
					held := &ResourceRead{store: s}
					defer held.Close()
					return s.issueCandidateReferenceValue(ctx, s.db, workspace, held, row, target)
				}); err != nil {
					return refs, err
				}
				pending = pending[1:]
				continue
			}
			group := map[string][]string{}
			left := int64(budget)
			pending = slices.DeleteFunc(pending, func(row issueCandidateReferenceRow) bool {
				if row.size > left {
					return false
				}
				left -= row.size
				group[row.field] = append(group[row.field], row.key)
				return true
			})
			var clauses []string
			var bindings []any
			for _, field := range sortedKeys(group) {
				keys, values := bindList("record_key", group[field])
				clauses = append(clauses, "(field=? AND "+keys+")")
				bindings = append(append(bindings, field), values...)
			}
			if err := read(strings.Join(clauses, " OR "), bindings); err != nil {
				return refs, err
			}
		}
	}
	return refs, nil
}

type issueReferenceMilestone struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}
type issueReferenceProject struct {
	ID         string                    `json:"id"`
	Name       string                    `json:"name"`
	Icon       string                    `json:"icon"`
	Color      string                    `json:"color"`
	Milestones []issueReferenceMilestone `json:"milestones"`
}
