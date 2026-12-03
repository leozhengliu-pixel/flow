package store

import (
	"context"
	"reflect"
)

// The label directory projects team rows, groups and the records that
// contribute to counts. Only the viewer's team memberships affect it.
func (r *ResourceDirectoryRead) projectLabelDirectory(ctx context.Context, userID string) error {
	data := &r.Data
	user, role, memberships, err := r.owner.authorizationPrincipal(ctx, r.stamp.workspaceID, userID)
	if err != nil {
		return err
	}
	data.Viewer, data.ViewerRole, data.TeamMembers = user, role, memberships
	allowed := visibleTeamSet(data, userID, role)
	filterBootstrapTeams(data, viewerTeamScope(*data, allowed, userID, role), role == "guest")
	refreshResourceCounts(data)
	return metadataOutputError(ctx)
}

func labelCountContributor(ctx context.Context, node metadataLogicalNode, linkedProjects map[string]bool) (bool, error) {
	var needed bool
	err := node.Children(ctx, func(key reflect.Value, field metadataLogicalNode) error {
		switch key.String() {
		case "LabelIDs":
			return field.Children(ctx, func(_ reflect.Value, _ metadataLogicalNode) error {
				needed = true
				return ErrMetadataIterationDone
			})
		case "ID":
			for id := range linkedProjects {
				match, err := field.StringEqual(ctx, id)
				if err != nil {
					return err
				}
				if match {
					needed = true
					return ErrMetadataIterationDone
				}
			}
		}
		return nil
	})
	if err == ErrMetadataIterationDone {
		err = nil
	}
	return needed, err
}
