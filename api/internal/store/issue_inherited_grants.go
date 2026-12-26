package store

import (
	"context"
	"fmt"
	"slices"

	"flow/api/internal/domain"
)

type inheritedIssueGrantsKey struct{}

// InheritedIssueGrants are the grants, their own and those of their ancestors,
// that issues have before a write gives them another parent. The write reads
// them before it runs the callback, again on every attempt.
type InheritedIssueGrants struct {
	newParent string
	loaded    bool
	parents   map[string]string
	grants    map[string][]domain.IssuePermission
	locked    map[string]bool // Rows of the one lock pass; nil without one.
}

// ContextWithInheritedIssueGrants makes a batch update that sets the parent of
// its issues load the grants they have before it.
func ContextWithInheritedIssueGrants(ctx context.Context, newParent string) (context.Context, *InheritedIssueGrants) {
	inherited := &InheritedIssueGrants{newParent: newParent}
	return context.WithValue(ctx, inheritedIssueGrantsKey{}, inherited), inherited
}

// ParentDescendsFrom checks the locked ancestry even when the callback
// receives only the immediate family. Full workspace callbacks check it
// directly in the issue list.
func (g *InheritedIssueGrants) ParentDescendsFrom(ids []string) bool {
	if g.locked == nil || g.newParent == "" {
		return false
	}
	for _, ancestor := range issueAncestry(g.parents[g.newParent], g.parents) {
		if slices.Contains(ids, ancestor) {
			return true
		}
	}
	return false
}

// Of returns the grants of each issue whose parent changes. Ask before the
// callback changes the first one, which can be the parent of another. A writer
// that hands its callback the whole workspace loads none; then they come from
// data.
func (g *InheritedIssueGrants) Of(data *domain.Bootstrap, ids []string) map[string][]domain.IssuePermission {
	if g.loaded {
		return g.grants
	}
	parents, own := make(map[string]string, len(data.Issues)), map[string][]domain.IssuePermission{}
	for i := range data.Issues {
		issue := &data.Issues[i]
		parents[issue.ID] = issueParentID(*issue)
		if len(issue.Permissions) > 0 {
			own[issue.ID] = issue.Permissions
		}
	}
	return inheritedIssueGrants(ids, parents, own)
}

func issueParentID(issue domain.Issue) string {
	if issue.ParentID == nil {
		return ""
	}
	return *issue.ParentID
}

// issueAncestry lists the issue and its ancestors, nearest first. A cycle ends
// the list, as it ends issueAncestorsCTE.
func issueAncestry(id string, parents map[string]string) []string {
	line, seen := []string{}, map[string]bool{}
	for ; id != "" && !seen[id]; id = parents[id] {
		seen[id] = true
		line = append(line, id)
	}
	return line
}

func inheritedIssueGrants(ids []string, parents map[string]string, own map[string][]domain.IssuePermission) map[string][]domain.IssuePermission {
	result := map[string][]domain.IssuePermission{}
	for _, id := range ids {
		named := map[[2]string]bool{}
		for _, ancestor := range issueAncestry(id, parents) {
			for _, grant := range own[ancestor] {
				if subject := [2]string{grant.SubjectType, grant.SubjectID}; !named[subject] {
					named[subject] = true
					result[id] = append(result[id], domain.IssuePermission{SubjectType: grant.SubjectType, SubjectID: grant.SubjectID})
				}
			}
		}
	}
	return result
}

// lockInheritedIssueGrants runs before the write locks any other issue row.
// It reads the ancestors and the family without a lock and, if an issue gets
// another parent, locks them and the write's own issues in one pass sorted by
// ID. A change of a grant or a parent rewrites the row of its issue, so none
// can commit until the write has. Ancestors that changed before the lock was
// granted end the attempt with ErrConcurrentWrite, and so does a family row
// that the pass does not hold (covers): locking the new ones now would leave
// the order.
//
// The grants are read after the lock and must show what was committed while
// this write waited for it. That holds only while each statement of the
// transaction reads committed rows: PostgreSQL's default, and on MySQL the
// isolation of recordTxOptions. In MySQL's own default the first read above
// would fix what the later one sees; call this in no other transaction. SQLite
// refuses the first write of a transaction that read before such a change,
// which repeats the attempt too.
func (s *SQLiteStore) lockInheritedIssueGrants(ctx context.Context, tx *sqlTx, workspace string, ids []string, lockFamily bool, parent *string) (*InheritedIssueGrants, error) {
	inherited, wanted := ctx.Value(inheritedIssueGrantsKey{}).(*InheritedIssueGrants)
	if !wanted {
		if !lockFamily {
			return nil, nil
		}
		inherited = &InheritedIssueGrants{newParent: optionalString(parent)}
	}
	readParents := func(query string, args []any) (map[string]string, error) {
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		parents := map[string]string{}
		for rows.Next() {
			var id, parent string
			if err := rows.Scan(&id, &parent); err != nil {
				return nil, err
			}
			parents[id] = parent
		}
		return parents, rows.Err()
	}
	named := ids
	if inherited.newParent != "" && !slices.Contains(ids, inherited.newParent) {
		named = append(slices.Clone(ids), inherited.newParent)
	}
	prefix, args := issueAncestorsCTE(workspace, named)
	parents, err := readParents(prefix+`SELECT DISTINCT i.id,COALESCE(i.parent_id,'') FROM issue_ancestors a CROSS JOIN issue_records i WHERE i.workspace_key=? AND i.id=a.id`, append(args, workspace))
	if err != nil {
		return nil, err
	}
	inherited.loaded, inherited.parents, inherited.grants, inherited.locked = true, parents, nil, nil
	if !lockFamily && !slices.ContainsFunc(ids, func(id string) bool { parent, found := parents[id]; return found && parent != inherited.newParent }) {
		return inherited, nil
	}
	chain := []string{}
	for _, id := range named {
		chain = append(chain, issueAncestry(id, parents)...)
	}
	chain = slices.DeleteFunc(chain, func(id string) bool { _, found := parents[id]; return !found })
	slices.Sort(chain)
	chain = slices.Compact(chain)
	family, err := issueFamilyIDs(ctx, tx, workspace, named, parents)
	if err != nil {
		return nil, err
	}
	held := slices.Concat(chain, family)
	slices.Sort(held)
	held = slices.Compact(held)
	lock := ""
	if s.dialect != "sqlite" {
		lock = " FOR UPDATE"
	}
	clause, args := bindList("id", held)
	args = append([]any{workspace}, args...)
	table, order := issueLockOrder(tx.dialect)
	locked, err := readParents(`SELECT id,COALESCE(parent_id,'') FROM `+table+` WHERE workspace_key=? AND `+clause+` ORDER BY `+order+lock, args)
	if err != nil {
		return nil, err
	}
	for _, id := range chain {
		if parent, found := locked[id]; !found || parent != parents[id] {
			return nil, fmt.Errorf("ancestors of issue %s: %w", id, ErrConcurrentWrite)
		}
	}
	inherited.locked = make(map[string]bool, len(held))
	for _, id := range held {
		inherited.locked[id] = true
	}
	if !wanted || len(chain) == 0 {
		return inherited, nil
	}
	clause, args = bindList("issue_id", chain)
	rows, err := tx.QueryContext(ctx, `SELECT issue_id,subject_type,subject_id FROM issue_permission_records WHERE workspace_key=? AND `+clause+` ORDER BY issue_id,subject_type,subject_id`, append([]any{workspace}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	own := map[string][]domain.IssuePermission{}
	for rows.Next() {
		var id string
		var grant domain.IssuePermission
		if err := rows.Scan(&id, &grant.SubjectType, &grant.SubjectID); err != nil {
			return nil, err
		}
		own[id] = append(own[id], grant)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	inherited.grants = inheritedIssueGrants(ids, parents, own)
	return inherited, nil
}

// issueFamilyIDs names the rows that a family-aware write loads besides its own
// issues: their parents, and the children of the issues, of their parents and
// of the parents' parents.
func issueFamilyIDs(ctx context.Context, tx *sqlTx, workspace string, ids []string, parents map[string]string) ([]string, error) {
	family, holders := slices.Clone(ids), slices.Clone(ids)
	for _, id := range ids {
		if parent := parents[id]; parent != "" {
			family, holders = append(family, parent), append(holders, parent)
			if parent = parents[parent]; parent != "" {
				holders = append(holders, parent)
			}
		}
	}
	slices.Sort(holders)
	clause, args := bindList("parent_id", slices.Compact(holders))
	rows, err := tx.QueryContext(ctx, `SELECT id FROM issue_records WHERE workspace_key=? AND `+clause+` ORDER BY id LIMIT 1001`, append([]any{workspace}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	children := 0
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		family = append(family, id)
		children++
	}
	if children > 1000 {
		return nil, ErrIssueQuery
	}
	return family, rows.Err()
}

// covers reports whether the lock pass, if there was one, took these rows.
func (g *InheritedIssueGrants) covers(ids []string) error {
	if g == nil || g.locked == nil {
		return nil
	}
	for _, id := range ids {
		if !g.locked[id] {
			return fmt.Errorf("family issue %s: %w", id, ErrConcurrentWrite)
		}
	}
	return nil
}

// check refuses issues that got another parent between the read of their
// ancestors and the lock of their own rows.
func (g *InheritedIssueGrants) check(ids []string, issues map[string]domain.Issue) error {
	if g == nil {
		return nil
	}
	for _, id := range ids {
		if issue, found := issues[id]; found && issueParentID(issue) != g.parents[id] {
			return fmt.Errorf("parent of issue %s: %w", id, ErrConcurrentWrite)
		}
	}
	return nil
}
