package store

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"weak"

	"flow/api/internal/domain"
)

// ErrIssueAuthorizationPolicyChanged asks the caller to rebuild the SQLite
// session's issue query after its standalone policy snapshot became stale.
var ErrIssueAuthorizationPolicyChanged = errors.New("issue authorization policy changed during read")

// CurrentCommentActionSettings preserves AccountCollections' current installed
// source and contextless timing. Its selected output belongs to this read.
func (r *IssueWriteAuthorizationRead) CurrentCommentActionSettings(ctx context.Context, userID string) (domain.UserSettings, bool, error) {
	if r == nil || r.owner == nil {
		return domain.UserSettings{}, false, errMetadataLogicalClosed
	}
	r.owner.mu.Lock()
	closed := r.owner.closed
	r.owner.mu.Unlock()
	if closed {
		return domain.UserSettings{}, false, errMetadataLogicalClosed
	}
	ctx = metadataLogicalUnpinnedContext(context.WithoutCancel(ctx))
	current, found, err := r.owner.store.BeginInstalledMetadataRead(ctx, r.query.Workspace)
	if err != nil || !found {
		return domain.UserSettings{}, false, err
	}
	defer current.Close()
	var settings domain.UserSettings
	saved := false
	index, _, _ := metadataLogicalField("userSettings")
	err = current.source.fields[index].MapEntries(ctx, func(key, record metadataLogicalNode) error {
		equal, err := key.StringEqual(ctx, userID)
		if err != nil || !equal {
			return err
		}
		value, err := r.owner.projectNode(ctx, record, "UserID", "AgentEnabled", "SuggestedActionsOnComments")
		if err == nil {
			settings, saved = value.Interface().(domain.UserSettings), true
		}
		return err
	})
	return settings, saved, err
}

func (r *IssueWriteAuthorizationRead) loadPolicy(ctx context.Context, userID string, key *domain.APIKey) error {
	s := r.owner.store
	workspace := r.query.Workspace
	ctx = r.owner.metadataOutputContext(ctx)
	var caller domain.Bootstrap
	tx, borrowed := (*sqlTx)(nil), false
	if existing, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && existing.database == s.db {
		if existing.workspace != workspace || existing.reader == nil {
			return ErrMetadataRecordQuery
		}
		tx, borrowed, caller = existing.reader, true, existing.metadata
		if caller.Workspace.ID == "" {
			return ErrAuthForbidden
		}
	} else {
		var err error
		tx, err = s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
		if err != nil {
			return err
		}
		defer tx.Rollback()
	}
	snapshot := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: s.db, workspace: workspace, reader: tx})
	var head int64
	stamp, epoch, pinned := s.pinnedSnapshotStamp(ctx, tx, workspace)
	journal := !pinned && !borrowed && r.commentPolicy != nil && key == nil && s.standaloneSQLite()
	var err error
	if journal {
		var gaps int
		stamp, epoch, err = s.readAccessStampForWrite(ctx, tx, workspace, &gaps, nil, nil, &head)
		journal = gaps == 0 && head >= 0
	} else if !pinned {
		stamp, epoch, err = s.readAccessStamp(ctx, tx, workspace, nil)
	}
	if err != nil {
		return err
	}
	if policy := r.commentPolicy; policy != nil {
		// Bind the policy snapshot, not a later sample taken by a writer
		// that may already have missed a revocation.
		if epoch == "" || stamp.workspaceID == "" {
			return issuePointPolicyChanged(false)
		}
		if !borrowed && r.owner.source.lacksCommit(stamp) {
			return errCommentPolicySourceStale
		}
		policy.workspaceID, policy.epoch = stamp.workspaceID, epoch
		if journal && r.owner.source.Stamp() == stamp {
			policy.journal = commentCursor{weak.Make(r.owner.source), stamp, head}
		}
	}
	data, err := r.issueAuthorizationPolicy(snapshot, caller, borrowed)
	if err != nil {
		return err
	}
	if err := r.trimIssueAuthorizationSettings(snapshot, &data, caller, borrowed); err != nil {
		return err
	}
	if borrowed {
		if len(caller.ViewerTeamIDs) > (metadataWorkBytes()-4096)/32 {
			return ErrMetadataWorkBudget
		}
		cost := uint64(len(caller.ViewerTeamIDs))*32 + 4096
		for _, id := range caller.ViewerTeamIDs {
			if uint64(len(id)) > (uint64(metadataWorkBytes())-cost)/8 {
				return ErrMetadataWorkBudget
			}
			cost += uint64(len(id)) * 8
		}
		if err := r.owner.reserve(snapshot, cost); err != nil {
			return err
		}
		data.ViewerTeamIDs = slices.Clone(caller.ViewerTeamIDs)
		for index, id := range data.ViewerTeamIDs {
			data.ViewerTeamIDs[index] = strings.Clone(id)
		}
	}
	if err := s.validateMetadataLogicalOrigin(snapshot, metadataLogicalOrigin{
		workspace: workspace, stamp: copyStamp{workspaceID: data.Workspace.ID},
	}, stamp.workspaceID); err != nil {
		return err
	}
	if userID == "" {
		// The development accessor bypasses viewer policy, but SQL still hides
		// archived teams using the unfiltered source's archive headers.
		if err := r.owner.reserve(snapshot, uint64(len(data.Teams))*32+4096); err != nil {
			return err
		}
		r.query.Access, r.query.AllowedTeamIDs = nil, nil
		if archived := ArchivedTeamIDs(data); len(archived) != 0 {
			r.query.Access = &IssueRecordAccess{Admin: true, ArchivedTeamIDs: archived}
		}
		viewerField, _, _ := metadataLogicalField("viewer")
		viewer, err := r.owner.node(snapshot, r.owner.source.fields[viewerField], false)
		if err != nil {
			return err
		}
		data.Viewer = viewer.Interface().(domain.User)
		data.ViewerRole = "admin"
		if err := r.loadCommentActionPolicy(snapshot, &data, caller, borrowed); err != nil {
			return err
		}
		r.Data = data
		return snapshot.Err()
	}
	user, role, members, err := r.owner.authorizationPrincipal(snapshot, data.Workspace.ID, userID)
	if err != nil {
		return err
	}
	if borrowed && key == nil {
		s.pinnedSnapshotState(ctx, workspace, data.Workspace.ID).rememberPrincipal(user, role, members)
	}
	data.Viewer, data.ViewerRole, data.TeamMembers = user, role, members
	if err := r.loadCommentActionPolicy(snapshot, &data, caller, borrowed); err != nil {
		return err
	}
	// Cover the projection helpers' team maps and ancestry scratch.
	cost := uint64(len(data.Teams))*4096 + uint64(len(data.TeamSettings))*1024 + uint64(len(members))*1024 + 64<<10
	if err := r.owner.reserve(snapshot, cost); err != nil {
		return err
	}
	if r.commentPolicy != nil {
		if err := r.checkCommentQueryAccess(snapshot, data, key); err != nil {
			return err
		}
	}
	allowed := visibleTeamSet(&data, userID, role)
	scope := viewerTeamScope(data, allowed, userID, role)
	r.projectionScope = ViewerProjectionScope{Teams: scope.Teams, Content: scope.Content}
	filterBootstrapTeams(&data, scope, role == "guest")
	for id := range data.TeamSettings {
		if !allowed[id] {
			delete(data.TeamSettings, id)
		}
	}
	data.TeamMembers = slices.DeleteFunc(data.TeamMembers, func(member domain.TeamMember) bool { return !allowed[member.TeamID] })
	// Match filterBootstrapForAPIKey's team projection without replacing the
	// incoming query's independent SQL visibility or credential restrictions.
	if (&resourceAccessPolicy{key: key}).selected() {
		selected := func(id string) bool { return slices.Contains(key.TeamIDs, id) }
		data.Teams = slices.DeleteFunc(data.Teams, func(team domain.Team) bool { return !selected(team.ID) })
		data.TeamMembers = slices.DeleteFunc(data.TeamMembers, func(member domain.TeamMember) bool { return !selected(member.TeamID) })
		for id := range data.TeamSettings {
			if !selected(id) {
				delete(data.TeamSettings, id)
			}
		}
	}
	r.Data = data
	if r.commentPolicy != nil {
		// Release membership lives in the original caller or installed
		// source. The SQL-only snapshot below has no release directory.
		if err := r.applyReleaseScope(ctx, &r.query); err != nil {
			return err
		}
		r.query.ReleaseIDs = nil
		if err := r.loadIssueHeaders(snapshot); err != nil {
			return err
		}
	}
	if err := metadataOutputError(snapshot); err != nil {
		return err
	}
	if !borrowed {
		if err := tx.Rollback(); err != nil {
			return err
		}
		if s.db.journalReady.Load() {
			current, err := s.AuthzEpoch(ctx, stamp.workspaceID)
			if err != nil {
				return err
			}
			if current != epoch && (key != nil || s.sessionPolicyEpoch(ctx, stamp.workspaceID, epoch) == "") {
				if key == nil && s.dialect == "sqlite" {
					return errors.Join(ErrAuthForbidden, ErrResourceAccessChanged, ErrIssueAuthorizationPolicyChanged)
				}
				return errors.Join(ErrAuthForbidden, ErrResourceAccessChanged)
			}
		}
	}
	return ctx.Err()
}

// CoversPermissionWrite keeps the full projection for incomplete or
// cross-team ancestry, where a parent can have different visibility.
func (r *IssueWriteAuthorizationRead) CoversPermissionWrite(id string, development bool) bool {
	issues := r.Data.Issues
	if len(issues) == 0 || issues[0].ID != id {
		return false
	}
	team := issues[0].Team.ID
	for i, issue := range issues {
		if issue.Team.ID != team || issue.ParentID != nil && *issue.ParentID != "" &&
			(i+1 == len(issues) || issues[i+1].ID != *issue.ParentID) {
			return false
		}
	}
	return development || r.projectionScope.Content[team] ||
		issuePermissionAllows(r.Data, issues[0], r.projectionScope.Content, map[string]bool{team: true})
}

// PermissionUsers selects only the IDs consumed by grant validation. Guest
// directory visibility precedes any API key restriction on team subjects.
func (r *IssueWriteAuthorizationRead) PermissionUsers(ctx context.Context, grants []domain.IssuePermission, development bool) ([]domain.User, error) {
	var ids []string
	for _, grant := range grants {
		id := strings.TrimSpace(grant.SubjectID)
		if strings.ToLower(strings.TrimSpace(grant.SubjectType)) == "user" && id != "" && !strings.ContainsRune(id, '\x00') {
			ids = append(ids, id)
		}
	}
	var users []domain.User
	if development { // Development uses the installed directory.
		for _, id := range ids {
			if found, err := r.installed.RecordIDPresent(ctx, "users", id); err != nil {
				return nil, err
			} else if found {
				users = append(users, domain.User{ID: id})
			}
		}
		return users, nil
	}
	directory := PublicDirectoryRead{Data: r.Data}
	if r.Data.ViewerRole == "guest" {
		directory.Data.Teams = nil
		for id := range r.projectionScope.Teams {
			directory.Data.Teams = append(directory.Data.Teams, domain.Team{ID: id})
		}
	}
	from, args := directory.directoryUsersWhere()
	for batch := range slices.Chunk(ids, 250) {
		where, values := bindBootstrapRecordKeys("m.user_id", batch, r.owner.store.dialect == "sqlite")
		found, err := r.owner.store.workspaceStrings(ctx, "SELECT u.id"+from+" AND "+where, append(args, values...)...)
		if err != nil {
			return nil, err
		}
		for _, id := range found {
			users = append(users, domain.User{ID: id})
		}
	}
	return users, nil
}

// A request can cache its SQL visibility query before this snapshot.
// Compare against the unfiltered team graph and never widen the query's
// independent credential restriction, including a selected empty scope.
func (r *IssueWriteAuthorizationRead) checkCommentQueryAccess(ctx context.Context, data domain.Bootstrap, key *domain.APIKey) error {
	old := r.query.Access
	if old == nil || old.UserID != data.Viewer.ID || old.WorkspaceID != data.Workspace.ID || len(old.closedTeamIDs) != 0 {
		return ErrAuthForbidden
	}
	if (&resourceAccessPolicy{key: key}).selected() &&
		(r.query.AllowedTeamIDs == nil || !slices.Equal(r.query.AllowedTeamIDs, key.TeamIDs)) {
		return ErrAuthForbidden
	}
	cost := uint64(len(data.Teams))*1024 + uint64(len(data.TeamSettings)+len(data.TeamMembers))*256 + 4096
	release, err := r.owner.retain(ctx, cost)
	if err != nil {
		return err
	}
	defer release()
	current := issueAccessFromPolicy(data, data.Viewer.ID, data.ViewerRole)
	if old.Admin != current.Admin || old.WorkspaceAdmin != current.WorkspaceAdmin ||
		!slices.Equal(old.VisibleTeamIDs, current.VisibleTeamIDs) || !slices.Equal(old.ArchivedTeamIDs, current.ArchivedTeamIDs) {
		return issuePointPolicyChanged(true)
	}
	return ctx.Err()
}

// The shared policy loader synthesizes zero settings for missing teams.
// PagedWorkspaceMetadata preserves saved-key presence, including in dev mode.
func (r *IssueWriteAuthorizationRead) trimIssueAuthorizationSettings(ctx context.Context, data *domain.Bootstrap, caller domain.Bootstrap, borrowed bool) error {
	field, _, _ := metadataLogicalField("teamSettings")
	for id := range data.TeamSettings {
		_, found := caller.TeamSettings[id]
		if !borrowed {
			if err := r.owner.source.fields[field].MapEntries(ctx, func(key, _ metadataLogicalNode) error {
				equal, err := key.StringEqual(ctx, id)
				found = found || equal
				return err
			}); err != nil {
				return err
			}
		}
		if !found {
			delete(data.TeamSettings, id)
		}
	}
	return nil
}

func (r *IssueWriteAuthorizationRead) issueAuthorizationPolicy(ctx context.Context, caller domain.Bootstrap, borrowed bool) (domain.Bootstrap, error) {
	if !borrowed {
		return r.owner.installedResourcePolicy(ctx)
	}
	// Capture only caller-owned policy headers; the enclosing transaction
	// remains responsible for its final live authority revalidation.
	source, err := r.owner.installedResourceCallerSource(ctx, domain.Bootstrap{
		Workspace: caller.Workspace, Teams: caller.Teams, TeamSettings: caller.TeamSettings,
	}, "", "")
	if err != nil {
		return domain.Bootstrap{}, err
	}
	defer source.Release()
	installed := r.owner.source
	r.owner.source = source
	defer func() { r.owner.source = installed }()
	return r.owner.installedResourcePolicy(ctx)
}

func (r *IssueWriteAuthorizationRead) loadCommentActionPolicy(ctx context.Context, data *domain.Bootstrap, caller domain.Bootstrap, borrowed bool) error {
	var settings domain.UserSettings
	var saved bool
	if borrowed {
		data.WorkspaceSettings.HIPAACompliance = caller.WorkspaceSettings.HIPAACompliance
		data.WorkspaceSettings.PreventGuestAgents = caller.WorkspaceSettings.PreventGuestAgents
		for _, flag := range []string{"ai-agent", "ai"} {
			if enabled, found := caller.WorkspaceSettings.FeatureFlags[flag]; found {
				if err := r.owner.reserve(ctx, 4096); err != nil {
					return err
				}
				if data.WorkspaceSettings.FeatureFlags == nil {
					data.WorkspaceSettings.FeatureFlags = map[string]bool{}
				}
				data.WorkspaceSettings.FeatureFlags[flag] = enabled
			}
		}
		if original, found := caller.UserSettings[data.Viewer.ID]; found {
			if uint64(len(original.UserID)) > (uint64(metadataWorkBytes())-8192)/8 {
				return ErrMetadataWorkBudget
			}
			if err := r.owner.reserve(ctx, uint64(len(original.UserID))*8+8192); err != nil {
				return err
			}
			settings = domain.UserSettings{UserID: strings.Clone(original.UserID), AgentEnabled: original.AgentEnabled}
			if original.SuggestedActionsOnComments != nil {
				enabled := *original.SuggestedActionsOnComments
				settings.SuggestedActionsOnComments = &enabled
			}
			saved = true
		}
	} else {
		index, _, _ := metadataLogicalField("workspaceSettings")
		node := r.owner.source.fields[index]
		value, err := r.owner.projectNode(ctx, node, "HIPAACompliance", "PreventGuestAgents")
		if err != nil {
			return err
		}
		data.WorkspaceSettings = value.Interface().(domain.WorkspaceSettings)
		if err := node.Children(ctx, func(key reflect.Value, flags metadataLogicalNode) error {
			if key.String() != "FeatureFlags" {
				return nil
			}
			return flags.MapEntries(ctx, func(key, value metadataLogicalNode) error {
				for _, flag := range []string{"ai-agent", "ai"} {
					equal, err := key.StringEqual(ctx, flag)
					if err != nil || !equal {
						if err != nil {
							return err
						}
						continue
					}
					if err := r.owner.reserve(ctx, 4096); err != nil {
						return err
					}
					enabled, err := r.owner.node(ctx, value, false)
					if err != nil {
						return err
					}
					if data.WorkspaceSettings.FeatureFlags == nil {
						data.WorkspaceSettings.FeatureFlags = map[string]bool{}
					}
					data.WorkspaceSettings.FeatureFlags[flag] = enabled.Bool()
					break
				}
				return nil
			})
		}); err != nil {
			return err
		}
		index, _, _ = metadataLogicalField("userSettings")
		if err := r.owner.source.fields[index].MapEntries(ctx, func(key, record metadataLogicalNode) error {
			equal, err := key.StringEqual(ctx, data.Viewer.ID)
			if err != nil || !equal {
				return err
			}
			value, err := r.owner.projectNode(ctx, record, "UserID", "AgentEnabled", "SuggestedActionsOnComments")
			if err == nil {
				settings, saved = value.Interface().(domain.UserSettings), true
			}
			return err
		}); err != nil {
			return err
		}
	}
	// An absent settings key differs from a saved zero-valued preference.
	if saved {
		if err := r.owner.reserve(ctx, 4096); err != nil {
			return err
		}
		data.UserSettings = map[string]domain.UserSettings{data.Viewer.ID: settings}
	}
	return nil
}
