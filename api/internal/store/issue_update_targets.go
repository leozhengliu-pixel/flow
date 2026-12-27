package store

import (
	"context"
	"reflect"

	"flow/api/internal/domain"
)

// CycleVisibleInProjection reports whether any occurrence of id in this
// generation survives PagedWorkspaceMetadata's cycle filter for scope (the
// cycle's team is a content team) and, with a non-nil credential, a
// selected-team credential filter applied after it (the credential allows
// that team). It decodes only the ID and TeamID of cycles.
func (r *InstalledMetadataRead) CycleVisibleInProjection(ctx context.Context, scope ViewerProjectionScope, id string, credential func(teamID string) bool) (bool, error) {
	owner, ctx, err := r.commentActionOwner(ctx)
	if err != nil {
		return false, err
	}
	defer owner.Close()
	visible := false
	err = owner.visitNative(ctx, "cycles", func(_ int, node metadataLogicalNode) error {
		return owner.withHeader(ctx, node, []string{"ID", "TeamID"}, func(header reflect.Value) error {
			cycle := header.Interface().(domain.Cycle)
			if cycle.ID == id && scope.Content[cycle.TeamID] && (credential == nil || credential(cycle.TeamID)) {
				visible = true
				return ErrMetadataIterationDone
			}
			return nil
		})
	})
	if canceled := ctx.Err(); canceled != nil {
		err = canceled
	}
	if err != nil {
		return false, err
	}
	return visible, nil
}

// RecordIDPresent reports whether the installed projects, cycles or users
// collection holds an entry with exactly this ID, as a lookup over the
// complete unprojected collection does (a request without authorization).
// It decodes only IDs.
func (r *InstalledMetadataRead) RecordIDPresent(ctx context.Context, kind, id string) (bool, error) {
	if kind != "projects" && kind != "cycles" && kind != "users" {
		return false, ErrMetadataRecordQuery
	}
	owner, ctx, err := r.commentActionOwner(ctx)
	if err != nil {
		return false, err
	}
	defer owner.Close()
	present := false
	err = owner.visitNative(ctx, kind, func(_ int, node metadataLogicalNode) error {
		return owner.withHeader(ctx, node, []string{"ID"}, func(header reflect.Value) error {
			if header.FieldByName("ID").String() == id {
				present = true
				return ErrMetadataIterationDone
			}
			return nil
		})
	})
	if canceled := ctx.Err(); canceled != nil {
		err = canceled
	}
	if err != nil {
		return false, err
	}
	return present, nil
}

// UnknownIssueCreateState reports a state the issue writer refuses as unknown
// on teamID: the team is active, its effective workflow (stateForTeam) has
// states and id is not one of them, in a current snapshot. Only that workflow
// is read, so a state of any other team answers like a missing one. Anything
// else is left to the writer.
func (r *InstalledMetadataRead) UnknownIssueCreateState(ctx context.Context, teamID, id string) (bool, error) {
	owner, ctx, err := r.commentActionOwner(ctx)
	if err != nil {
		return false, err
	}
	defer owner.Close()
	if owner.source.behind.Load() || owner.source.Stamp().revision < 0 {
		return false, nil
	}
	active, err := owner.issueCreateTeamActive(ctx, teamID)
	if err != nil || !active {
		return false, err
	}
	workflow, ok, err := owner.issueCreateWorkflowOwner(ctx, teamID)
	if err != nil || !ok {
		return false, err
	}
	// A state of the team's own workflow needs no scan.
	known := false
	err = owner.visitNativeID(ctx, "states", id, func(_ int, node metadataLogicalNode) error {
		return owner.withHeader(ctx, node, []string{"TeamID"}, func(header reflect.Value) error {
			if workflow != "" && header.FieldByName("TeamID").String() == workflow {
				known = true
				return ErrMetadataIterationDone
			}
			return nil
		})
	})
	if err != nil || known {
		return false, err
	}
	// workflowStateTeam: the shared states serve a team whose workflow
	// owner has none of its own.
	var own, shared, listed bool
	err = owner.visitNative(ctx, "states", func(_ int, node metadataLogicalNode) error {
		return owner.withHeader(ctx, node, []string{"ID", "TeamID"}, func(header reflect.Value) error {
			team := header.FieldByName("TeamID").String()
			if workflow != "" && team == workflow {
				own = true
				return ErrMetadataIterationDone
			}
			if team == "" {
				shared = true
				listed = listed || header.FieldByName("ID").String() == id
			}
			return nil
		})
	})
	if canceled := ctx.Err(); canceled != nil {
		err = canceled
	}
	if err != nil || !own && (!shared || listed) {
		return false, err
	}
	if key := IssueCreationKey(ctx); key != "" {
		var present int
		if err := r.store.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM issue_records WHERE workspace_key=? AND id=?", r.workspace, key).Scan(&present); err != nil || present != 0 {
			return false, err
		}
	}
	stamp, err := readMetadataStamp(ctx, r.store.db, r.workspace)
	return err == nil && stamp == owner.source.Stamp() && !owner.source.behind.Load(), err
}

// issueCreateTeamActive reports whether the first team with teamID is
// neither archived nor retired, as createIssueInWorkspace requires.
func (r *ResourceRead) issueCreateTeamActive(ctx context.Context, teamID string) (bool, error) {
	found, active := false, true
	err := r.visitNativeID(ctx, "teams", teamID, func(_ int, record metadataLogicalNode) error {
		found = true
		if err := record.Children(ctx, func(key reflect.Value, node metadataLogicalNode) error {
			if key.String() != "ArchivedAt" && key.String() != "RetiredAt" {
				return nil
			}
			return node.Children(ctx, func(_ reflect.Value, _ metadataLogicalNode) error {
				active = false
				return nil
			})
		}); err != nil {
			return err
		}
		return ErrMetadataIterationDone
	})
	return found && active, err
}

// issueCreateWorkflowOwner follows teamID's workflow inheritance through the
// team settings it names, as domain.WorkflowOwner does over all of them.
func (r *ResourceRead) issueCreateWorkflowOwner(ctx context.Context, teamID string) (string, bool, error) {
	index, _, _ := metadataLogicalField("teamSettings")
	settings := map[string]domain.TeamSettings{}
	for next := teamID; ; {
		if _, seen := settings[next]; seen {
			break
		}
		var current domain.TeamSettings
		found := false
		err := r.source.fields[index].MapEntries(ctx, func(key, record metadataLogicalNode) error {
			if found {
				return nil
			}
			equal, err := key.StringEqual(ctx, next)
			if err != nil || !equal {
				return err
			}
			value, err := r.projectNode(ctx, record, "ParentTeamID", "InheritWorkflowStatuses")
			if err == nil {
				current, found = value.Interface().(domain.TeamSettings), true
			}
			return err
		})
		if err != nil {
			return "", false, err
		}
		if !found {
			break
		}
		settings[next] = current
		if !current.InheritWorkflowStatuses || current.ParentTeamID == "" {
			break
		}
		next = current.ParentTeamID
	}
	owner, ok := domain.WorkflowOwner(settings, teamID)
	return owner, ok, nil
}
