package store

import (
	"context"
	"reflect"

	"flow/api/internal/domain"
)

const maxEventPolicySourceBytes = 256 << 10

// eventPolicySourcePayloadBytes measures only the narrow policy fields retained
// by EventPolicySource (workspace ID/key, team access fields, and team policy
// settings) rather than marshaling the full domain.Bootstrap/domain.TeamSettings
// structs, which carry ~1 KiB of omitted zero-value fields per team.
func eventPolicySourcePayloadBytes(data domain.Bootstrap) int {
	size := len(data.Workspace.ID) + len(data.Workspace.URLKey) + 32
	for _, team := range data.Teams {
		size += len(team.ID) + len(team.Key) + len(team.ExternalSource) + 32
		if team.ArchivedAt != nil {
			size += 24
		}
		if team.RetiredAt != nil {
			size += 24
		}
	}
	for id, settings := range data.TeamSettings {
		size += len(id) + len(settings.ParentTeamID) + len(settings.Access) +
			len(settings.MembershipRestriction) + len(settings.SettingsPermission) +
			len(settings.LabelPermission) + len(settings.MemberPermission) + 48
	}
	return size
}

func newEventPolicySource(s *SQLiteStore, workspace string, version EventSourceVersion, data domain.Bootstrap) (*EventPolicySource, error) {
	payloadBytes := eventPolicySourcePayloadBytes(data)
	if payloadBytes > maxEventPolicySourceBytes {
		return nil, ErrEventSourceBudget
	}
	// The existing event-source cache charges Bytes for retained projections.
	return &EventPolicySource{store: s, workspace: workspace, version: version, metadata: data, bytes: payloadBytes*3 + 1024}, nil
}

func (s *SQLiteStore) readBoundedEventPolicySource(ctx context.Context, workspace string, version EventSourceVersion) (*EventPolicySource, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	owner := &ResourceRead{store: s}
	defer owner.Close()
	s.mu.RLock()
	s.metadataResidency.mu.Lock()
	_, found := s.workspaces[workspace]
	source := s.metadataResidency.logical[workspace]
	stamp := copyStamp{revision: -1}
	if source != nil {
		stamp = source.Stamp()
	}
	current := found && stamp.revision >= 0 &&
		stamp.workspaceID == version.WorkspaceID && stamp.revision == version.Metadata
	var err error
	if current {
		err = source.Retain()
		if err == nil {
			owner.source = source
		}
	}
	s.metadataResidency.mu.Unlock()
	s.mu.RUnlock()
	if err != nil {
		return nil, err
	}
	var data domain.Bootstrap
	if current {
		data, err = owner.nativeEventPolicy(ctx)
	} else {
		data, err = s.readLegacyEventPolicyRecords(ctx, workspace, version.WorkspaceID)
	}
	if err != nil {
		return nil, err
	}
	result, err := newEventPolicySource(s, workspace, version, data)
	if err == nil {
		result.installed = current
		result.live = &liveTeamSlot{owner: result}
	}
	return result, err
}

// Project the certified logical generation itself. A separately refreshed
// resident policy must not replace this generation's native values.
func (r *ResourceRead) nativeEventPolicy(ctx context.Context) (domain.Bootstrap, error) {
	data := domain.Bootstrap{TeamSettings: map[string]domain.TeamSettings{}}
	if err := r.reserve(ctx, 2<<20); err != nil {
		return data, err
	}
	err := r.source.VisitFields(ctx, func(name string, node metadataLogicalNode) error {
		switch name {
		case "workspace":
			value, err := r.projectNode(ctx, node, "ID", "URLKey")
			if err == nil {
				data.Workspace = value.Interface().(domain.Workspace)
			}
			return err
		case "teams":
			return node.Children(ctx, func(_ reflect.Value, team metadataLogicalNode) error {
				value, err := r.projectNode(ctx, team, "ID", "Key", "ExternalSource", "Private", "ArchivedAt", "RetiredAt")
				if err == nil {
					data.Teams = append(data.Teams, value.Interface().(domain.Team))
				}
				return err
			})
		case "teamSettings":
			return node.MapEntries(ctx, func(key, settings metadataLogicalNode) error {
				if key.cost > (uint64(metadataWorkBytes())-512)/8 {
					return ErrMetadataWorkBudget
				}
				cost := key.cost*8 + 512
				if err := r.reserve(ctx, cost); err != nil {
					return err
				}
				id, err := key.Value(ctx, int(cost))
				if err != nil {
					return err
				}
				value, err := r.projectNode(ctx, settings, "ParentTeamID", "Access", "MembershipRestriction",
					"SettingsPermission", "LabelPermission", "MemberPermission")
				if err == nil {
					data.TeamSettings[id.String()] = value.Interface().(domain.TeamSettings)
				}
				return err
			})
		}
		return nil
	})
	return data, err
}
