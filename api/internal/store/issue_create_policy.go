package store

import (
	"context"
	"slices"

	"flow/api/internal/domain"
)

// IssueCreatePolicy supplies the team rows and unfiltered content scope used
// by create target checks. The caller owns both until it calls release.
func (r *InstalledMetadataRead) IssueCreatePolicy(ctx context.Context, userID string) (_ domain.Bootstrap, _ ViewerProjectionScope, release func(), err error) {
	owner, ctx, err := r.commentActionOwner(ctx)
	if err != nil {
		return domain.Bootstrap{}, ViewerProjectionScope{}, nil, err
	}
	defer func() {
		if err != nil {
			owner.Close()
		}
	}()
	data, err := r.issueCreateTeamPolicy(ctx, owner)
	if err != nil {
		return domain.Bootstrap{}, ViewerProjectionScope{}, nil, err
	}
	data.Viewer, data.ViewerRole, data.TeamMembers, err = owner.store.readResourcePrincipal(owner.metadataOutputContext(ctx), data.Workspace.ID, userID, true,
		func(bytes uint64) error { return owner.reserve(ctx, bytes) })
	if err != nil {
		return domain.Bootstrap{}, ViewerProjectionScope{}, nil, err
	}
	// Cover the team indexes, ancestry walks, and scope retained for targets.
	if err := owner.reserve(ctx, uint64(len(data.Teams))*4096+64<<10); err != nil {
		return domain.Bootstrap{}, ViewerProjectionScope{}, nil, err
	}
	allowed := visibleTeamSet(&data, userID, data.ViewerRole)
	scope := viewerTeamScope(data, allowed, userID, data.ViewerRole)
	data.Teams = slices.DeleteFunc(data.Teams, func(team domain.Team) bool { return !scope.Teams[team.ID] })
	data.TeamMembers = slices.DeleteFunc(data.TeamMembers, func(member domain.TeamMember) bool { return !scope.Teams[member.TeamID] })
	for id := range data.TeamSettings {
		if !scope.Teams[id] {
			delete(data.TeamSettings, id)
		}
	}
	if err := ctx.Err(); err != nil {
		return domain.Bootstrap{}, ViewerProjectionScope{}, nil, err
	}
	return data, ViewerProjectionScope{Teams: scope.Teams, Content: scope.Content}, owner.Close, nil
}

func (r *InstalledMetadataRead) issueCreateTeamPolicy(ctx context.Context, owner *ResourceRead) (domain.Bootstrap, error) {
	s := r.store
	stamp := owner.source.Stamp()
	if stamp.revision >= 0 && !owner.source.behind.Load() {
		s.mu.RLock()
		residency := s.metadataResidency
		residency.mu.Lock()
		policy, cost := s.workspaces[r.workspace], residency.policy[r.workspace]
		current := residency.logical[r.workspace] == owner.source && residency.stamps[r.workspace] == stamp
		residency.mu.Unlock()
		// A logical-only write may have advanced the pinned source without
		// installing its policy. Only copy the matching resident projection.
		if current && cost > 0 && policy.Workspace.ID == stamp.workspaceID {
			if err := owner.reserve(ctx, uint64(cost)*2+64<<10); err == nil {
				data := resourcePolicyMetadata(policy)
				s.mu.RUnlock()
				return data, nil
			}
		}
		s.mu.RUnlock()
	}
	// Decode small policy fields together to avoid walking each team's frame
	// twice. Large settings stay on the field-by-field projection.
	fields := []string{"teams", "teamSettings"}
	var cost uint64
	for _, name := range append([]string{"workspace", "viewer", "viewerRole"}, fields...) {
		index, _, _ := metadataLogicalField(name)
		cost += owner.source.fields[index].cost
	}
	if cost <= 1<<20 {
		if err := owner.reserve(ctx, cost*8+128<<10); err == nil {
			policy, err := owner.source.Select(ctx, MetadataRecordScope{Fields: fields}, int(cost))
			if err != nil {
				return domain.Bootstrap{}, err
			}
			return resourcePolicyMetadata(policy), nil
		}
	}
	return owner.nativeEventPolicy(ctx)
}
