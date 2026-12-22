package store

import (
	"context"
	"encoding/json"
	"slices"

	"flow/api/internal/domain"
)

type issueRestoreReferences struct {
	entries []domain.TrashEntry
	ids     []string
}

// Version checks alone cannot protect a reference when a concurrent
// deletion has already inspected its dependants. Share the physical rows
// with the deleting writer before locking issues. Inline fields are covered
// by the root version and field counters.
func (in *issueLifecycleInputs) lockReferences(ctx context.Context, tx *sqlTx, payload any, selected *issueCreateInputs) error {
	if tx.dialect == "sqlite" {
		return nil
	}
	var refs []RecordKey
	add := func(field, id string) {
		if id != "" {
			refs = append(refs, RecordKey{Kind: field, ID: id})
		}
	}
	target := func(field string, id *string) {
		if id != nil {
			add(field, *id)
		}
	}
	var labels []string
	allStates := false
	switch v := payload.(type) {
	case domain.IssueCreateInput:
		add("teams", v.TeamID)
		add("teamSettings", v.TeamID)
		target("projects", v.ProjectID)
		target("cycles", v.CycleID)
		target("users", v.AssigneeID)
		target("users", v.DelegateID)
		labels = slices.Clone(v.LabelIDs)
		if selected == nil {
			allStates = true
		} else {
			for _, team := range selected.data.Teams {
				add("teams", team.ID)
			}
			for _, user := range selected.data.Users {
				add("users", user.ID)
			}
			for _, state := range selected.data.States {
				add("states", state.ID)
			}
			for _, project := range selected.data.Projects {
				add("projects", project.ID)
			}
			for _, cycle := range selected.data.Cycles {
				add("cycles", cycle.ID)
			}
			for _, label := range selected.data.Labels {
				labels = append(labels, label.ID)
			}
		}
	case issueRestoreReferences:
		// Restore resolves projects and cycles again and removes labels
		// deleted since trashing. Lock only references of this family.
		for _, entry := range v.entries {
			if entry.ResourceType != "issue" || !slices.Contains(v.ids, entry.ResourceID) {
				continue
			}
			var body struct {
				Issue struct {
					Project  *domain.ProjectSummary
					CycleID  *string
					Team     domain.Team
					State    domain.WorkflowState
					Labels   []domain.IssueLabel
					Assignee *domain.User
				}
			}
			if err := json.Unmarshal(entry.Payload, &body); err != nil {
				continue // The existing restore callback reports invalid input.
			}
			if body.Issue.Project != nil {
				add("projects", body.Issue.Project.ID)
			}
			target("cycles", body.Issue.CycleID)
			add("teams", body.Issue.Team.ID)
			add("states", body.Issue.State.ID)
			if body.Issue.Assignee != nil {
				add("users", body.Issue.Assignee.ID)
			}
			for _, label := range body.Issue.Labels {
				labels = append(labels, label.ID)
			}
		}
	case domain.BatchIssueUpdateInput:
		u := v.Update
		target("teams", u.TeamID)
		target("teamSettings", u.TeamID)
		target("projects", u.ProjectID)
		target("cycles", u.CycleID)
		target("users", u.AssigneeID)
		target("users", u.DelegateID)
		target("states", u.StateID)
		allStates = u.TeamID != nil || u.StateID != nil
		if u.LabelIDs != nil {
			labels = *u.LabelIDs
		}
	}
	if allStates {
		var states domain.Bootstrap
		if err := portfolioReadFields(ctx, in.owner, in.owner.source, &states, "states"); err != nil {
			return err
		}
		for _, state := range states.States {
			add("states", state.ID)
		}
	}
	for _, id := range labels {
		add("labels", id)
	}
	// Include references resolved indirectly by the snapshot, such as a
	// destination team's matching labels. Acquire mutable links and active
	// automation rows exclusively in the same order as shared references.
	for key := range in.rows.read {
		switch key.Kind {
		case "teams", "teamSettings", "states", "labels", "users", "projects", "cycles", "issueTemplates":
			refs = append(refs, key)
		default:
			if lifecycleArray(ctx, key.Kind) || in.rows.write[key] {
				in.rows.write[key] = true
				refs = append(refs, key)
			}
		}
	}
	slices.SortFunc(refs, compareRecordKeys)
	refs = slices.Compact(refs)
	for len(refs) > 0 {
		update := in.rows.write[refs[0]]
		n := 1
		for n < len(refs) && in.rows.write[refs[n]] == update {
			n++
		}
		part := refs[:n]
		refs = refs[n:]
		if update {
			found, err := lockRecordRows(ctx, tx, in.grant.workspace, part, true)
			if err != nil {
				return err
			}
			if len(found) != len(part) {
				return ErrConcurrentWrite
			}
			continue
		}
		missing, err := lockReferencedRecords(ctx, tx, in.grant.workspace, part)
		if err != nil {
			return err
		}
		for _, key := range missing {
			if in.rows.read[key] {
				return ErrConcurrentWrite
			}
		}
	}
	if len(labels) != 0 {
		ids := slices.Clone(labels)
		slices.Sort(ids)
		ids = slices.Compact(ids)
		if _, restore := payload.(issueRestoreReferences); restore {
			// Restore drops deleted labels instead of rejecting them.
			_, err := readIssueLabelTombstones(ctx, tx, in.grant.workspace, ids, in.owner, " ORDER BY label_id FOR SHARE")
			return err
		}
		return rejectDeletedIssueLabelIDs(ctx, tx, in.grant.workspace, ids)
	}
	return nil
}

type issueLockPlanKey struct{}

type issueLockPlan struct {
	wanted   map[string]bool
	locked   bool
	expected map[string][32]byte
}

// Discover the complete family without locking. Repeat the selection after
// taking the locks in one sorted pass. A new edge outside the set restarts
// against the current rows instead of locking another ID out of order.
func (s *SQLiteStore) lockLifecycleIssues(ctx context.Context, tx *sqlTx, workspace string, ids []string, discover func(context.Context, *issueMutationRows) error) (context.Context, error) {
	plan, _ := ctx.Value(issueLockPlanKey{}).(*issueLockPlan)
	if plan == nil {
		plan = &issueLockPlan{wanted: map[string]bool{}}
		ctx = context.WithValue(ctx, issueLockPlanKey{}, plan)
		for _, id := range ids {
			plan.wanted[id] = true
		}
	} else {
		// Discovery already ran on the directory snapshot.
		discover = nil
	}
	if discover != nil {
		rows := s.newIssueMutationRows(tx, workspace)
		defer rows.Close()
		if err := discover(ctx, rows); err != nil {
			return ctx, err
		}
	}
	ordered := sortedKeys(plan.wanted)
	if len(ordered) > maxScopedIssues {
		return ctx, errScopeTooLarge
	}
	if tx.dialect != "sqlite" && len(ordered) != 0 {
		where, args := bindList("id", ordered)
		table, order := "issue_records", "id"
		if tx.dialect == "mysql" {
			table += " FORCE INDEX (PRIMARY)"
		} else if tx.dialect == "postgres" {
			order += ` COLLATE "C"`
		}
		query := "SELECT id FROM " + table + " WHERE workspace_key=? AND " + where + " ORDER BY " + order + " FOR UPDATE"
		locked, err := issueDeleteIDs(ctx, tx, query, append([]any{workspace}, args...)...)
		if err != nil {
			return ctx, err
		}
		for _, id := range ordered {
			plan.wanted[id] = false
		}
		for _, id := range locked {
			plan.wanted[id] = true
		}
	}
	plan.locked = true
	return ctx, nil
}

// Permission deletes fire policy triggers. Lock their index rows immediately
// after the issue family, before content or epoch locks, including stale
// index entries that are absent from the embedded issue permissions.
func (p *issueDeleteImage) lockPermissions(ctx context.Context, tx *sqlTx, workspace string) (bool, error) {
	table, order := "issue_permission_records", "issue_id,subject_type,subject_id"
	switch tx.dialect {
	case "mysql":
		table += " FORCE INDEX (PRIMARY)"
	case "postgres":
		order = `issue_id COLLATE "C",subject_type COLLATE "C",subject_id COLLATE "C"`
	}
	found := false
	for batch := range slices.Chunk(sortedKeys(p.deleting), recordFenceBatch) {
		where, args := bindList("issue_id", batch)
		query := "SELECT 1 FROM " + table + " WHERE workspace_key=? AND " + where + " ORDER BY " + order + fenceLock(tx, true)
		rows, err := tx.QueryContext(ctx, query, append([]any{workspace}, args...)...)
		if err != nil {
			return false, err
		}
		for rows.Next() {
			found = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return false, err
		}
	}
	return found, nil
}
