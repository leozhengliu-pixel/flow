package store

import (
	"context"
	"reflect"
	"strings"

	"flow/api/internal/domain"
)

// DocumentTemplateHeaders reads only the metadata needed by the picker.
// The caller authorizes teamID and retains the release function through encoding.
func (s *SQLiteStore) DocumentTemplateHeaders(ctx context.Context, workspace, teamID string) ([]domain.DocumentTemplate, func(), error) {
	items := []domain.DocumentTemplate{}
	if !s.BoundedMetadataEnabled() {
		s.mu.RLock()
		defer s.mu.RUnlock()
		if workspace == "" {
			workspace = s.lastWorkspaceKey
		}
		for _, item := range s.workspaces[workspace].DocumentTemplates {
			if item.TeamID == "" || item.TeamID == teamID {
				items = append(items, domain.DocumentTemplate{ID: strings.Clone(item.ID), TeamID: strings.Clone(item.TeamID), Name: strings.Clone(item.Name), Description: strings.Clone(item.Description), Title: strings.Clone(item.Title), Icon: strings.Clone(item.Icon), Color: strings.Clone(item.Color)})
			}
		}
		return items, func() {}, nil
	}
	source, found, err := s.BeginInstalledMetadataRead(ctx, workspace)
	if err != nil || !found {
		return items, func() {}, err
	}
	owner := &ResourceRead{store: s}
	release := func() {
		owner.Close()
		source.Close()
	}
	err = source.source.VisitFields(ctx, func(name string, field metadataLogicalNode) error {
		if name != "documentTemplates" {
			return nil
		}
		return field.Children(ctx, func(_ reflect.Value, node metadataLogicalNode) error {
			team, err := issueHotField(ctx, node, "TeamID")
			if err != nil {
				return err
			}
			if team.source != nil {
				empty, err := team.StringEqual(ctx, "")
				if err != nil {
					return err
				}
				if !empty {
					match, err := team.StringEqual(ctx, teamID)
					if err != nil || !match {
						return err
					}
				}
			}
			value, err := owner.projectNode(ctx, node, "ID", "TeamID", "Name", "Description", "Title", "Icon", "Color")
			if err == nil {
				items = append(items, value.Interface().(domain.DocumentTemplate))
			}
			return err
		})
	})
	if err != nil {
		release()
		return nil, nil, err
	}
	return items, release, nil
}
