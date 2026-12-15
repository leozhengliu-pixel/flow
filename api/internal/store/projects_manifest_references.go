package store

import (
	"context"
	"reflect"

	"flow/api/internal/domain"
)

// The projects-page manifest only returns the viewer's favorite project
// headers. Every other project header is read to decide which favorites,
// subscriptions, saved views, initiatives, documents and releases the viewer
// may see. When the workspace has more project headers than the manifest
// budget admits, the manifest keeps only the projects those collections
// reference. Their visibility, and so the projected manifest, is the same as
// with every header present; the project rows themselves come from the
// bounded query-window pages.

// projectsManifestReferences lists the project IDs the manifest's other
// collections refer to, before any viewer projection. defaults are the
// workspace's team default favorites of projects.
func projectsManifestReferences(data *domain.Bootstrap, defaults []string) map[string]bool {
	ids := map[string]bool{}
	add := func(id string) {
		if id != "" {
			ids[id] = true
		}
	}
	for _, id := range defaults {
		add(id)
	}
	for _, item := range data.Favorites {
		if item.ResourceType == "project" {
			add(item.ResourceID)
		}
	}
	for _, item := range data.Subscriptions {
		if item.ResourceType == "project" {
			add(item.ResourceID)
		}
	}
	for _, view := range data.SavedViews {
		add(view.ProjectID)
	}
	for _, initiative := range data.Initiatives {
		for _, id := range initiative.ProjectIDs {
			add(id)
		}
	}
	for _, document := range data.Documents {
		for _, id := range document.ProjectIDs {
			add(id)
		}
	}
	for _, release := range data.Releases {
		for _, id := range release.ProjectIDs {
			add(id)
		}
	}
	return ids
}

// referencedProjects keeps the referenced projects in workspace order. The
// result is never nil, so later projections still treat the collection as
// present.
func referencedProjects(projects []domain.Project, ids map[string]bool) []domain.Project {
	selected := make([]domain.Project, 0, min(len(ids), len(projects)))
	for _, project := range projects {
		if ids[project.ID] {
			selected = append(selected, project)
		}
	}
	return selected
}

// teamDefaultFavoriteProjects lists every project a team pins as a default
// favorite. The viewer projection adds the viewer's own team defaults to their
// favorites, so the manifest needs those projects' headers.
func teamDefaultFavoriteProjects(ctx context.Context, tx *sqlTx, workspace string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT resource_id FROM team_default_favorites WHERE workspace_key=? AND resource_type='project'`, workspace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// nativeIDIn reports whether a record's ID is one of ids. A packed record is
// compared in this read's parser buffer without decoding the record.
func (r *ResourceRead) nativeIDIn(ctx context.Context, node metadataLogicalNode, ids map[string]bool) (bool, error) {
	if len(ids) == 0 {
		return false, ctx.Err()
	}
	if node.blocked || node.typ == nil || node.typ.Kind() != reflect.Struct || node.typ.NumField() == 0 || node.typ.Field(0).Name != "ID" || node.typ.Field(0).Type.Kind() != reflect.String {
		return false, ErrBoundedMetadataCoverage
	}
	if node.generic {
		return issueHotMatches(ctx, node, "ID", ids)
	}
	cursor := metadataLogicalCursor{node, node.offset + 16, ctx}
	child, err := r.nativeChild(&cursor, reflect.TypeFor[string]())
	if err != nil {
		return false, err
	}
	if child.blocked {
		return false, ErrBoundedMetadataCoverage
	}
	if child.generic {
		for id := range ids {
			if equal, err := child.StringEqual(ctx, id); err != nil || equal {
				return equal, err
			}
		}
		return false, nil
	}
	value := metadataLogicalCursor{child, child.offset + 16, ctx}
	length, err := r.nativeUint(&value)
	if err != nil {
		return false, err
	}
	if length > uint64(len(r.buffer)) {
		for id := range ids {
			if uint64(len(id)) != length {
				continue
			}
			if equal, err := r.nativeEqual(ctx, child, id); err != nil || equal {
				return equal, err
			}
		}
		return false, nil
	}
	if err := value.read(r.buffer[:length]); err != nil {
		return false, err
	}
	return ids[string(r.buffer[:length])], nil
}
