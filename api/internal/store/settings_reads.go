package store

import (
	"context"
	"errors"
	"reflect"
	"slices"

	"flow/api/internal/domain"
)

// BeginAPIKeySettingsRead selects live key records in their installed order.
// The caller supplies the already-authorized workspace and list policy.
func (s *SQLiteStore) BeginAPIKeySettingsRead(ctx context.Context, workspace, workspaceID, userID, keyID string, admin bool) (_ *ResourceRead, err error) {
	if !s.BoundedMetadataEnabled() {
		data, found := s.storedWorkspace(workspace)
		if !found || data.Workspace.ID != workspaceID {
			return nil, ErrAuthForbidden
		}
		var keys []domain.APIKey
		for _, key := range data.APIKeys {
			if key.RevokedAt != nil {
				continue
			}
			if keyID != "" {
				if key.ID == keyID {
					keys = append(keys, key)
				}
			} else if admin || key.CreatorID == userID {
				keys = append(keys, key)
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return &ResourceRead{Data: cloneBootstrap(domain.Bootstrap{APIKeys: keys})}, nil
	}
	source, err := s.beginSettingsReadSource(ctx, workspace, workspaceID, userID, "apiKeys")
	if err != nil {
		return nil, err
	}
	defer source.Close()
	read := &ResourceRead{store: s}
	defer func() {
		if err != nil {
			read.Close()
		}
	}()
	read.Data.APIKeys, err = settingsRows[domain.APIKey](ctx, source, read, "apiKeys", false, func(node metadataLogicalNode) (bool, error) {
		if keyID != "" {
			if match, err := settingsRowMatches(ctx, node, "ID", keyID); err != nil || !match {
				return false, err
			}
		} else if !admin {
			if match, err := settingsRowMatches(ctx, node, "CreatorID", userID); err != nil || !match {
				return false, err
			}
		}
		revoked, err := issueHotField(ctx, node, "RevokedAt")
		if err != nil {
			return false, err
		}
		return revoked.isNil(ctx)
	})
	if err != nil {
		return nil, err
	}
	return read, nil
}

// BeginWebhookSettingsRead selects the list or a single exact webhook ID.
// Failure history is only used by the failures route, which has an ID.
func (s *SQLiteStore) BeginWebhookSettingsRead(ctx context.Context, workspace, workspaceID, viewer, id string, includeFailures bool) (_ *ResourceRead, err error) {
	if !s.BoundedMetadataEnabled() {
		data, found := s.storedWorkspace(workspace)
		if !found || data.Workspace.ID != workspaceID {
			return nil, ErrAuthForbidden
		}
		var selected domain.Bootstrap
		if id == "" {
			selected.Webhooks = data.Webhooks
		} else if i := slices.IndexFunc(data.Webhooks, func(hook domain.Webhook) bool { return hook.ID == id }); i >= 0 {
			selected.Webhooks = data.Webhooks[i : i+1]
			if includeFailures {
				for _, failure := range data.WebhookFailureEvents {
					if failure.WebhookID == id {
						selected.WebhookFailureEvents = append(selected.WebhookFailureEvents, failure)
					}
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return &ResourceRead{Data: cloneBootstrap(selected)}, nil
	}
	source, err := s.beginSettingsReadSource(ctx, workspace, workspaceID, viewer, "webhooks")
	if err != nil {
		return nil, err
	}
	defer source.Close()
	read := &ResourceRead{store: s}
	defer func() {
		if err != nil {
			read.Close()
		}
	}()
	read.Data.Webhooks, err = settingsRows[domain.Webhook](ctx, source, read, "webhooks", id != "", func(node metadataLogicalNode) (bool, error) {
		if id == "" {
			return true, nil
		}
		return settingsRowMatches(ctx, node, "ID", id)
	})
	if err != nil {
		return nil, err
	}
	if includeFailures && id != "" && len(read.Data.Webhooks) != 0 {
		read.Data.WebhookFailureEvents, err = settingsRows[domain.WebhookFailureEvent](ctx, source, read, "webhookFailureEvents", false, func(node metadataLogicalNode) (bool, error) {
			return settingsRowMatches(ctx, node, "WebhookID", id)
		})
		if err != nil {
			return nil, err
		}
	}
	return read, nil
}

// BeginApplicationWebhookSettingsRead loads one application's webhook settings.
func (s *SQLiteStore) BeginApplicationWebhookSettingsRead(ctx context.Context, workspace, workspaceID, id string) (*ResourceRead, error) {
	if !s.BoundedMetadataEnabled() {
		data, found := s.storedWorkspace(workspace)
		if !found || data.Workspace.ID != workspaceID {
			return nil, ErrAuthForbidden
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var selected domain.Bootstrap
		if i := slices.IndexFunc(data.OAuthApplications, func(app domain.OAuthApplication) bool { return app.ID == id }); i >= 0 {
			selected.OAuthApplications = data.OAuthApplications[i : i+1]
		}
		return &ResourceRead{Data: cloneBootstrap(selected)}, nil
	}
	source, err := s.beginSettingsReadSource(ctx, workspace, workspaceID, "", "")
	if err != nil {
		return nil, err
	}
	selection, err := source.Select(ctx, MetadataRecordScope{Read: []RecordKey{{Kind: "oauthApplications", ID: id}}})
	if err != nil {
		source.Close()
		return nil, err
	}
	return &ResourceRead{Data: selection.Data, release: []func(){source.Close}}, nil
}

func (s *SQLiteStore) beginSettingsReadSource(ctx context.Context, workspace, workspaceID, viewer, field string) (*InstalledMetadataRead, error) {
	if field != "" && issueRecordSQLSnapshot(ctx) {
		binding, _, err := s.directorySnapshot(ctx, workspace, viewer)
		if err != nil || binding.stamp.workspaceID != workspaceID {
			return nil, ErrPeerSnapshotRequired
		}
		owner := &ResourceRead{store: s}
		if field == "webhooks" {
			if !owner.adoptDirectorySnapshotSource(ctx, workspace, binding.stamp) {
				return nil, ErrPeerSnapshotRequired
			}
		} else if err := owner.recoverSnapshotSource(ctx, binding.reader, workspace, binding.stamp, []string{"workspace", field}); err != nil {
			owner.Close()
			return nil, err
		}
		read := &InstalledMetadataRead{store: s, workspace: workspace, source: owner.source, release: owner.Close, pinned: true}
		owner.source = nil
		return read, nil
	}
	read, found, err := s.BeginInstalledMetadataRead(ctx, workspace)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrAuthForbidden
	}
	index, _, _ := metadataLogicalField("workspace")
	match, err := settingsRowMatches(ctx, read.source.fields[index], "ID", workspaceID)
	if err != nil || !match {
		read.Close()
		if err == nil {
			err = ErrAuthForbidden
		}
		return nil, err
	}
	return read, nil
}

func settingsRowMatches(ctx context.Context, node metadataLogicalNode, field, value string) (bool, error) {
	node, err := issueHotField(ctx, node, field)
	if err != nil {
		return false, err
	}
	return node.StringEqual(ctx, value)
}

func settingsRows[T any](ctx context.Context, source *InstalledMetadataRead, read *ResourceRead, field string, first bool, keep func(metadataLogicalNode) (bool, error)) ([]T, error) {
	var result []T
	index, _, _ := metadataLogicalField(field)
	err := source.source.fields[index].Children(ctx, func(_ reflect.Value, node metadataLogicalNode) error {
		if match, err := keep(node); err != nil || !match {
			return err
		}
		cost, err := issueHotProjectionCost(ctx, node, nil)
		if err != nil {
			return err
		}
		if err := read.reserve(ctx, cost); err != nil {
			return err
		}
		value, err := node.Value(ctx, int(node.cost))
		if err != nil {
			return err
		}
		result = append(result, value.Interface().(T))
		if first {
			return ErrMetadataIterationDone
		}
		return nil
	})
	if errors.Is(err, ErrMetadataIterationDone) {
		err = ctx.Err()
	}
	return result, err
}

// WebhookVisibleTeams applies the directory visibility rule for just the
// teams named by restricted subscriptions. Private teams are visible to an
// admin managing webhooks. Retired and directory-only teams require a grant.
func (s *SQLiteStore) WebhookVisibleTeams(ctx context.Context, workspace, workspaceID string, actor domain.User, role string, development bool, wanted map[string]bool) (map[string]bool, error) {
	if len(wanted) == 0 {
		return nil, ctx.Err()
	}
	admin := isWorkspaceAdminRole(role)
	var data domain.Bootstrap
	var found bool
	if issueRecordSQLSnapshot(ctx) {
		data, found = s.IssueAccessMetadata(ctx, workspace)
	} else {
		s.mu.RLock()
		data, found = s.workspaces[workspace]
		s.mu.RUnlock()
	}
	if !found || data.Workspace.ID != workspaceID {
		return nil, ErrAuthForbidden
	}
	visible := make(map[string]bool, len(wanted))
	var membersOnly map[string]bool
	var policy domain.Bootstrap
	if admin || development {
		for _, team := range data.Teams {
			if !wanted[team.ID] || !development && team.ArchivedAt != nil {
				continue
			}
			if development || !directoryExcludedTeam(team) {
				visible[team.ID] = true
			} else {
				if membersOnly == nil {
					membersOnly = map[string]bool{}
				}
				membersOnly[team.ID] = true
			}
		}
	} else {
		// Non-admin directory visibility can depend on ancestor team policy.
		policy = resourcePolicyMetadata(data)
	}
	if development || admin && len(membersOnly) == 0 {
		return visible, ctx.Err()
	}
	membership, err := s.readIssueMemberships(ctx, workspaceID, actor.ID, role)
	if err != nil {
		return nil, err
	}
	if admin {
		for _, member := range membership.Teams {
			if member.Role != "" && membersOnly[member.TeamID] {
				visible[member.TeamID] = true
			}
		}
		return visible, nil
	}
	policy.Viewer, policy.TeamMembers = actor, membership.Teams
	for id := range wanted {
		if teamVisibleToUser(policy, id, actor.ID, role) {
			visible[id] = true
		}
	}
	return visible, nil
}

func (r *IssueReadSnapshot) WorkspaceAccessStatus(ctx context.Context, workspace, userID string) (bool, bool, string, domain.Bootstrap, bool) {
	binding, _, err := r.store.directorySnapshot(ctx, workspace, userID)
	data, ok := r.store.IssueAccessMetadata(ctx, workspace)
	if err != nil || binding.reader != r.tx || !ok || r.work.recoverSnapshotSource(ctx, r.tx, workspace, binding.stamp, []string{"workspace", "identityProviders"}) != nil ||
		portfolioReadFields(ctx, r.work, r.work.source, &data, "identityProviders") != nil {
		return false, false, "", domain.Bootstrap{}, false
	}
	role, status, err := r.store.WorkspaceRole(ctx, data.Workspace.ID, userID)
	return true, err == nil && status == "active", role, data, true
}

// As on installed reads, an unavailable connection reports disconnected.
func (r *IssueReadSnapshot) CodingConnectionActive(ctx context.Context, workspace string) bool {
	stamp, _, ok := r.store.pinnedSnapshotStamp(ctx, r.tx, workspace)
	if !ok || r.tx == nil || r.work.recoverSnapshotSource(ctx, r.tx, workspace, stamp, []string{"workspace", "integrationConnections"}) != nil {
		return false
	}
	active := false
	err := visitDirectoryHeaders(ctx, r.work, "integrationConnections", []string{"Provider", "Status", "OAuthAuthorized", "Config"}, func(_ metadataLogicalNode, value reflect.Value) error {
		item := value.Interface().(domain.IntegrationConnection)
		active = active || item.Provider == domain.CodeHostGitLab && (item.Status == "connected" || item.Status == "configured") && (item.OAuthAuthorized || item.Config["mode"] != "oauth")
		return nil
	})
	return err == nil && active
}

func (r *IssueReadSnapshot) IntegrationList(ctx context.Context, workspace string) ([]domain.IntegrationConnection, error) {
	stamp, _, ok := r.store.pinnedSnapshotStamp(ctx, r.tx, workspace)
	if !ok || r.tx == nil || r.state.browserSource == nil || r.state.browserSource.Stamp() != stamp {
		return nil, ErrPeerSnapshotRequired
	}
	var data domain.Bootstrap
	err := portfolioReadFields(ctx, r.work, r.state.browserSource, &data, "integrationConnections")
	return data.IntegrationConnections, err
}

func (r *IssueReadSnapshot) ViewerPushSubscriptions(ctx context.Context, workspace, userID string) ([]domain.PushSubscription, error) {
	stamp, _, ok := r.store.pinnedSnapshotStamp(ctx, r.tx, workspace)
	if !ok || r.tx == nil || r.state.browserSource == nil || r.state.browserSource.Stamp() != stamp || !r.state.matchesBrowserActor(userID) {
		return nil, ErrPeerSnapshotRequired
	}
	var items []domain.PushSubscription
	err := portfolioSelectRows(ctx, r.work, r.state.browserSource, "pushSubscriptions", "UserID", []string{userID}, &items, nil)
	return items, err
}
