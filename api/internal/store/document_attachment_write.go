package store

import (
	"context"
	"errors"
	"reflect"

	"flow/api/internal/domain"
)

// AppendDocumentAttachment applies the caller's edit check to the locked
// document header. The body, revisions and collaboration rows are untouched.
func (s *SQLiteStore) AppendDocumentAttachment(ctx context.Context, workspace, ref, attachmentID string, mutate func(*domain.Bootstrap) error) error {
	const event = "document.attachment_created"
	payload := map[string]string{"attachmentId": attachmentID}
	legacy := func() error {
		return s.MutateWorkspace(ctx, workspace, "document.attachment_created", ref, payload, mutate)
	}
	if !s.SmallRecordWritesEnabled() {
		return legacy()
	}
	err := s.smallRecordWrite(ctx, workspace, true, func(ctx context.Context, a *smallRecordAttempt) error {
		index, _, _ := metadataLogicalField("documents")
		frame := a.source.fields[index]
		lookup, err := buildDocumentPointIndex(ctx, frame, nil, nil)
		if err != nil {
			return err
		}
		if lookup == nil {
			return ErrMetadataFieldInline
		}
		ordinal, matches := lookup.resolve(ref)
		if ordinal < 0 {
			return mutate(&domain.Bootstrap{})
		}
		if len(matches) != 1 {
			return ErrMetadataFieldInline
		}
		row := lookup.rows[ordinal]
		if err := a.checkAuthorization(ctx); err != nil {
			return err
		}
		if err := a.lockArrayRecord(ctx, "documents", row.id); err != nil {
			return err
		}
		if err := a.current(ctx); err != nil {
			return err
		}
		value, err := a.owner.projectNode(ctx, row.node, "ID", "SlugID", "PreviousSlugIDs", "Creator", "Restricted", "Permissions", "TeamIDs", "InheritedTeamIDs", "Attachments")
		if err != nil {
			return err
		}
		document := value.Interface().(domain.Document)
		data := domain.Bootstrap{Documents: []domain.Document{document}}
		if err := portfolioReadFields(ctx, a.owner, a.source, &data, "workspace", "viewer", "viewerRole"); err != nil {
			return err
		}
		settings, _, _ := metadataLogicalField("workspaceSettings")
		flags, err := a.owner.projectNode(ctx, a.source.fields[settings], "FeatureFlags")
		if err != nil {
			return err
		}
		data.WorkspaceSettings = flags.Interface().(domain.WorkspaceSettings)
		if err := a.loadActor(ctx, &data); err != nil {
			return err
		}
		if !isWorkspaceAdminRole(data.ViewerRole) && document.Creator.ID != data.Viewer.ID && len(document.InheritedTeamIDs) > 0 {
			if err := portfolioReadFields(ctx, a.owner, a.source, &data, "teams", "teamSettings"); err != nil {
				return err
			}
		}
		if err := (&boundedDiscussionAttempt{owner: a.owner}).reserveCallback(ctx, data, payload); err != nil {
			return err
		}
		if err := mutate(&data); err != nil {
			return err
		}
		if len(data.Documents) != 1 || data.Documents[0].ID != row.id || len(data.Documents[0].Attachments) != len(document.Attachments)+1 {
			return ErrBoundedMetadataCoverage
		}
		updated := data.Documents[0]
		fields := []string{"attachments", "updatedAt"}
		values := []any{updated.Attachments, updated.UpdatedAt}
		if updated.UpdatedBy != nil {
			fields = append(fields, "updatedBy")
			values = append(values, updated.UpdatedBy)
		}
		// A loaded document can already have the synthesized creator grant
		// even when its row does not. The legacy save persists that grant.
		if len(updated.Permissions) != 0 {
			fields = append(fields, "permissions")
			values = append(values, updated.Permissions)
		}
		if err := a.patchOffloadedRecordJSON(ctx, "documents", row.id, fields, values); err != nil {
			return err
		}
		candidate, err := a.replaceFields(ctx, "documents", ordinal, map[string]reflect.Value{
			"Attachments": reflect.ValueOf(updated.Attachments), "UpdatedAt": reflect.ValueOf(updated.UpdatedAt), "UpdatedBy": reflect.ValueOf(updated.UpdatedBy),
		})
		if err != nil {
			return err
		}
		if _, err := buildDocumentPointIndex(ctx, candidate.fields[index], lookup, []residentRecordChange{{field: "documents", ordinal: ordinal, after: document}}); err != nil {
			candidate.Release()
			return err
		}
		return a.commitEvent(ctx, candidate, event, ref, payload)
	})
	if errors.Is(err, ErrMetadataFieldInline) {
		return legacy()
	}
	return err
}
