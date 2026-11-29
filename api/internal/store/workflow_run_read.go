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
