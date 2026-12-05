package store

import (
	"context"
	"reflect"
)

var labelDirectoryNativeFields = append([]string{"workspace", "viewer"}, documentReadPolicyFields...)

// The revision selects the source and the epoch protects delivery. Recover
// the label fields from the grants' SQL snapshot if the installed generation
// cannot be certified at its revision.
func (r *ResourceDirectoryRead) bindLabelDirectorySource(ctx context.Context, tx *sqlTx) error {
	source := r.owner.source
	if source.Stamp().workspaceID != r.stamp.workspaceID {
		return ErrAuthForbidden
	}
	if source.Stamp() == r.stamp && !source.behind.Load() {
		return nil
	}
	s := r.owner.store
	// A local writer may already have installed the snapshot's generation.
	if current, err := s.retainMetadataLogicalSource(metadataLogicalUnpinnedContext(ctx), r.workspace); err == nil {
		if current.Stamp() == r.stamp && !current.behind.Load() {
			source.Release()
			r.owner.source = current
			return nil
		}
		current.Release()
	}
	parser, release, err := s.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
	if err != nil {
		return err
	}
	defer release()
	fields := make(map[string]bool, len(labelDirectoryNativeFields)+len(resourceDirectoryLabelPolicy))
	for _, field := range labelDirectoryNativeFields {
		fields[field] = true
	}
	for field := range resourceDirectoryLabelPolicy {
		fields[field] = true
	}
	raw, err := s.readRawMetadataLogicalSourcePart(parser, tx, r.workspace, s.metadataResidency.requireCoverage, fields, nil, nil)
	if err != nil {
		return err
	}
	defer raw.Release()
	if err := validateMetadataLogicalRootIdentity(parser, raw); err != nil {
		return err
	}
	canonical, err := s.normalizeMetadataLogicalSource(parser, raw)
	if err != nil {
		return err
	}
	source.Release()
	r.owner.source = canonical
	return nil
}

// LabelIssueAccess provides count policy from an owned label list snapshot.
// Other sources retain the caller's count policy.
func (r *ResourceDirectoryRead) LabelIssueAccess() *IssueRecordAccess {
	return r.labelIssueAccess
}

// The label directory projects team rows, groups and the records that
// contribute to counts. Only the viewer's team memberships affect it.
func (r *ResourceDirectoryRead) projectLabelDirectory(ctx context.Context, userID string, countIssues bool) error {
	data := &r.Data
	user, role, memberships, err := r.owner.authorizationPrincipal(ctx, r.stamp.workspaceID, userID)
	if err != nil {
		return err
	}
	data.Viewer, data.ViewerRole, data.TeamMembers = user, role, memberships
	if countIssues {
		access := issueAccessFromPolicy(*data, userID, role)
		r.labelIssueAccess = &access
	}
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
