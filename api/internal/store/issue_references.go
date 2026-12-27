package store

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strconv"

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
	refs := newIssueReferences(*data)
	for i, issue := range data.Issues {
		data.Issues[i] = refs.resolve(issue)
	}
}

// IssueMilestoneNames collects names by project and milestone ID in the existing reference read.
type IssueMilestoneNames map[[2]string]string

func (names IssueMilestoneNames) Context(ctx context.Context) context.Context {
	return context.WithValue(ctx, issueMilestoneNamesKey{}, names)
}

type issueMilestoneNamesKey struct{}

func (s *SQLiteStore) resolveIssueReferences(ctx context.Context, workspace string, issues []domain.Issue) error {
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
	refs, err := s.readIssueReferences(ctx, workspace, ids)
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

// Validators may call queries while holding the workspace mutation lock.
// Resolve references through bounded SQL reads rather than reacquiring that lock.
func (s *SQLiteStore) readIssueReferences(ctx context.Context, workspace string, ids []string) (issueReferences, error) {
	refs := newIssueReferences(domain.Bootstrap{})
	seen := map[string]bool{}
	unique := []string{}
	for _, id := range ids {
		if id != "" && !seen[id] {
			unique = append(unique, id)
			seen[id] = true
		}
	}
	names, _ := ctx.Value(issueMilestoneNamesKey{}).(IssueMilestoneNames)
	err := VisitMetadataBatches(unique, 1, func(ids []string) error {
		where, args := bindList("record_key", ids)
		filter, args := s.deliveryOwnerFilter(ctx, workspace, append([]any{workspace}, args...))
		// A physical key can occur once in each of these five collections.
		limit := strconv.Itoa((MetadataRecordPageMaxBytes - metadataPageOverhead) / (5 * len(ids)))
		rows, err := s.db.QueryContext(ctx, "SELECT field,CASE WHEN "+metadataByteLength(s.dialect, "data")+"<="+limit+" THEN data END FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('teams','states','users','labels','projects') AND "+where+filter, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		var page []issueCandidateReferenceRow
		for rows.Next() {
			var row issueCandidateReferenceRow
			if err := rows.Scan(&row.field, &row.raw); err != nil {
				return err
			}
			if row.raw == nil && len(ids) > 1 {
				return ErrMetadataPageBudget
			}
			page = append(page, row)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, row := range page {
			decode := func(target any) error {
				if row.raw != nil {
					return json.Unmarshal(row.raw, target)
				}
				return s.readWideIssueReference(ctx, workspace, row.field, ids[0], target)
			}
			if err := refs.decodeReference(row.field, names, decode); err != nil {
				return err
			}
		}
		return nil
	})
	return refs, err
}

// Keep the size, owner check and all chunks of a wide record in one snapshot.
func (s *SQLiteStore) readWideIssueReference(ctx context.Context, workspace, field, key string, target any) error {
	tx, pinned := heldWorkspaceReader(ctx, s, workspace)
	if !pinned {
		var err error
		tx, err = s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
		if err != nil {
			return err
		}
		defer tx.Rollback()
	}
	held := &ResourceRead{store: s}
	defer held.Close()
	row := issueCandidateReferenceRow{field: field, key: key}
	filter, args := s.deliveryOwnerFilter(ctx, workspace, []any{workspace, field, key})
	if err := tx.QueryRowContext(ctx, "SELECT "+held.byteLength("data")+" FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?"+filter, args...).Scan(&row.size); err != nil {
		return err
	}
	return s.issueCandidateReferenceValue(ctx, tx, workspace, held, row, target)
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
