package store

import (
	"context"
	"reflect"
	"slices"
	"time"

	"flow/api/internal/domain"
)

// WorkflowRunPage owns the selected runs through response encoding.
type WorkflowRunPage struct {
	Items      []domain.WorkflowRun
	End, Total int
	owner      *ResourceRead
}

func (r *WorkflowRunPage) Close() {
	r.Items = nil
	if r.owner != nil {
		r.owner.Close()
	}
}

// BeginWorkflowRunPage reads the run collection for the authorized workspace ID.
// An empty workspace ID allows development reads. The bounded reader owns only
// headers for sorting and the bodies on the page.
func (s *SQLiteStore) BeginWorkflowRunPage(ctx context.Context, workspace, workspaceID, workflowID string, offset, limit int) (_ *WorkflowRunPage, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	page := &WorkflowRunPage{Items: []domain.WorkflowRun{}}
	defer func() {
		if err != nil {
			page.Close()
		}
	}()
	if !s.BoundedMetadataEnabled() {
		s.mu.RLock()
		if workspace == "" {
			workspace = s.lastWorkspaceKey
		}
		data := s.workspaces[workspace]
		s.mu.RUnlock()
		if workspaceID != "" && workspaceID != data.Workspace.ID {
			return nil, ErrAuthForbidden
		}
		var matches []domain.WorkflowRun
		for _, run := range data.WorkflowRuns {
			if workflowID == "" || run.WorkflowID == workflowID {
				matches = append(matches, run)
			}
		}
		slices.SortFunc(matches, func(a, b domain.WorkflowRun) int { return b.StartedAt.Compare(a.StartedAt) })
		start := page.setWindow(len(matches), offset, limit)
		for _, run := range matches[start:page.End] {
			page.Items = append(page.Items, exactCopyValue(reflect.ValueOf(run)).Interface().(domain.WorkflowRun))
		}
		return page, ctx.Err()
	}
	installed, found, err := s.BeginInstalledMetadataRead(ctx, workspace)
	if err != nil {
		return nil, err
	}
	if !found {
		if workspaceID != "" {
			return nil, ErrAuthForbidden
		}
		return page, nil
	}
	defer installed.Close()
	source, err := installed.retainSource(ctx, installed.workspace)
	if err != nil {
		return nil, err
	}
	page.owner = &ResourceRead{store: s, source: source}
	if workspaceID != "" && workspaceID != source.Stamp().workspaceID {
		return nil, ErrAuthForbidden
	}
	type header struct {
		node      metadataLogicalNode
		startedAt time.Time
	}
	var matches []header
	err = page.owner.visitNative(ctx, "workflowRuns", func(_ int, node metadataLogicalNode) error {
		if workflowID != "" {
			field, err := issueHotField(ctx, node, "WorkflowID")
			if err != nil {
				return err
			}
			match, err := field.StringEqual(ctx, workflowID)
			if err != nil || !match {
				return err
			}
		}
		return page.owner.withHeader(ctx, node, []string{"StartedAt"}, func(value reflect.Value) error {
			if err := page.owner.reserve(ctx, uint64(reflect.TypeFor[header]().Size())*3); err != nil {
				return err
			}
			matches = append(matches, header{node: node, startedAt: value.Interface().(domain.WorkflowRun).StartedAt})
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(matches, func(a, b header) int { return b.startedAt.Compare(a.startedAt) })
	start := page.setWindow(len(matches), offset, limit)
	for _, match := range matches[start:page.End] {
		value, err := page.owner.node(ctx, match.node, false)
		if err != nil {
			return nil, err
		}
		page.Items = append(page.Items, value.Interface().(domain.WorkflowRun))
	}
	return page, ctx.Err()
}

func (r *WorkflowRunPage) setWindow(total, offset, limit int) int {
	if offset < 0 || offset > total {
		offset = 0
	}
	r.Total = total
	r.End = offset + min(total-offset, min(100, max(1, limit)))
	return offset
}

// WorkflowRetry selects the run and checks its definition and resource
// against the viewer's teams and any narrower credential.
func (r *InstalledMetadataRead) WorkflowRetry(ctx context.Context, id string, policy domain.Bootstrap, q IssueRecordQuery) (domain.WorkflowRun, error) {
	owner, ctx, err := r.commentActionOwner(ctx)
	if err != nil {
		return domain.WorkflowRun{}, err
	}
	defer owner.Close()
	var run domain.WorkflowRun
	err = owner.visitNativeID(ctx, "workflowRuns", id, func(_ int, node metadataLogicalNode) error {
		value, err := owner.projectNode(ctx, node, "ID", "WorkflowID", "Status", "ResourceType", "ResourceID", "Output")
		if err != nil {
			return err
		}
		run = value.Interface().(domain.WorkflowRun)
		return ErrMetadataIterationDone
	})
	if err != nil || run.ID == "" || q.Access == nil {
		return run, err
	}
	teams := visibleTeamSet(&policy, q.Access.UserID, policy.ViewerRole)
	var credential func(string) bool
	if q.AllowedTeamIDs != nil {
		credential = func(team string) bool { return slices.Contains(q.AllowedTeamIDs, team) }
	}
	found := run.WorkflowID == ""
	err = owner.visitNativeID(ctx, "workflowDefinitions", run.WorkflowID, func(_ int, node metadataLogicalNode) error {
		return owner.withHeader(ctx, node, []string{"TeamID"}, func(v reflect.Value) error {
			team := v.Interface().(domain.WorkflowDefinition).TeamID
			found = found || team == "" || teams[team] && (credential == nil || credential(team))
			return nil
		})
	})
	if err != nil || !found || q.Access.WorkspaceID != owner.source.Stamp().workspaceID {
		return domain.WorkflowRun{}, err
	}
	if run.ResourceID != "" && run.ResourceType == "issue" {
		visible, err := r.store.visibleIssueRecordIDs(ctx, q, []string{run.ResourceID}, true)
		if err != nil || !visible[run.ResourceID] {
			// The full viewer projection checks issue links only in a nonempty collection.
			var empty bool
			const check = `SELECT (SELECT collection_order FROM issue_records WHERE workspace_key=? ORDER BY collection_order LIMIT 1) IS NULL`
			if err == nil && credential == nil {
				err = r.store.db.QueryRowContext(ctx, check, q.Workspace).Scan(&empty)
			}
			if err != nil || !empty {
				return domain.WorkflowRun{}, err
			}
		}
	}
	if run.ResourceID != "" && run.ResourceType == "project" {
		scope := viewerTeamScope(policy, teams, q.Access.UserID, policy.ViewerRole)
		if ok, err := r.ProjectVisibleInProjection(ctx, ViewerProjectionScope{Content: scope.Content}, run.ResourceID, credential); err != nil || !ok {
			return domain.WorkflowRun{}, err
		}
	}
	return run, err
}
