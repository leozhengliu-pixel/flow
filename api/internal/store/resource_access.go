package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

var ErrResourceAccessChanged = errors.New("resource access metadata changed during read")

// ErrAccessPolicyMoved refuses a resolved policy because the workspace's epoch
// moved since. The change can be another person's: a caller that resolves the
// access again may find it unchanged.
var ErrAccessPolicyMoved = fmt.Errorf("access policy moved: %w", ErrAuthForbidden)

// AccessContext owns an immutable policy. Exported identity fields are also
// checked against that policy, so copying or editing them cannot widen access.
type AccessContext struct {
	WorkspaceID, PrincipalID, CredentialScope, AuthzEpoch string
	policy                                                *resourceAccessPolicy
}

type resourceAccessPolicy struct {
	store                       *SQLiteStore
	workspace, principal, scope string
	epoch                       string
	stamp                       copyStamp
	metadata                    domain.Bootstrap
	teams                       bootstrapTeamScope
	settingsTeams               map[string]bool
	key                         *domain.APIKey
	pointContent                func(string) bool
	projectRef                  string
}

// ResolveAccess reads policy and a ready journal's authoritative epoch in one
// small snapshot. Credential scope stays bound separately from the epoch.
func (s *SQLiteStore) ResolveAccess(ctx context.Context, workspace, principal string, key *domain.APIKey) (AccessContext, error) {
	return s.resolveAccess(ctx, workspace, principal, key, false, nil, nil, nil)
}

// ResolveProjectDirectoryAccess uses the installed team headers when they
// match the directory's policy snapshot.
func (s *SQLiteStore) ResolveProjectDirectoryAccess(ctx context.Context, workspace, principal string, key *domain.APIKey) (AccessContext, error) {
	return s.resolveAccess(ctx, workspace, principal, key, true, nil, nil, nil)
}

func (s *SQLiteStore) resolveAccess(ctx context.Context, workspace, principal string, key *domain.APIKey, installedPolicy bool, live *EventPolicySource, directory *ResourceDirectoryRead, reader *sqlTx) (AccessContext, error) {
	if s.metadataResidency != nil {
		ctx = trackMetadataWorkDemand(ctx)
		var release func()
		var err error
		if workspaceReadPinned(ctx) || issueRecordSQLSnapshot(ctx) {
			ctx, release, err = s.tryAdmitSnapshotWork(ctx, 2<<20, true)
		} else {
			ctx, release, err = s.admitMetadataWork(ctx, 2<<20)
		}
		if err != nil {
			return AccessContext{}, err
		}
		defer release()
	}
	if workspace == "" || principal == "" {
		return AccessContext{}, ErrAuthForbidden
	}
	var proof *liveAccessRead
	if s.db.journalReady.Load() {
		if snapshot, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); !ok || snapshot.database != s.db {
			tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
			if err != nil {
				return AccessContext{}, err
			}
			defer tx.Rollback()
			snapshot = workspaceRead{database: s.db, workspace: workspace, reader: tx}
			ctx = context.WithValue(ctx, workspaceReadKey{}, snapshot)
			if live != nil && s.metadataResidency != nil && s.metadataResidency.requireCoverage {
				proof = &liveAccessRead{tx: tx, workspace: workspace}
			}
		}
	}
	var gaps *int
	if proof != nil {
		gaps = &proof.gaps
	}
	stamp, epoch, err := copyStamp{}, "", ctx.Err()
	// Only the two synchronous resolutions in this directory's own snapshot.
	if directory != nil && gaps == nil {
		memo := resourcePolicyMemoFor(ctx, s, workspace)
		if memo != nil && memo.owner == directory.owner && memo.tx == reader && directory.owner.source.Stamp() == directory.stamp {
			stamp, epoch = directory.stamp, directory.epoch
		}
	}
	if epoch == "" {
		stamp, epoch, err = s.snapshotAccessStamp(ctx, nil, workspace, gaps)
	}
	if err != nil {
		return AccessContext{}, err
	}
	s.mu.RLock()
	data, ok := s.workspaces[workspace]
	known, exact := s.copyRevisionLocked(workspace)
	current := ok && exact && known.workspaceID == stamp.workspaceID && known.revision == stamp.revision
	if current {
		data = resourcePolicyMetadata(data)
	}
	s.mu.RUnlock()
	if shared, ok := eventPolicySourceFor(ctx, s, workspace, stamp); ok {
		data, current = shared, true
	}
	round := roundPolicyFor(ctx, s, workspace)
	if !current {
		data, current = round.lookup(stamp, epoch)
	}
	if !current {
		memo := resourcePolicyMemoFor(ctx, s, workspace)
		var reused bool
		if memo != nil {
			data, reused = memo.lookup(stamp, epoch)
			if !reused {
				data, reused, err = memo.installed(ctx, stamp, epoch)
				if err != nil {
					return AccessContext{}, err
				}
			}
		} else if (installedPolicy || round != nil) && s.BoundedMetadataEnabled() && s.RecordJournalReady() {
			work, err := s.retainInstalledResourcePolicy(ctx, workspace, stamp)
			if err != nil {
				return AccessContext{}, err
			}
			if work != nil {
				defer work.Close()
				data, err = work.nativeEventPolicy(ctx)
				if err != nil {
					return AccessContext{}, err
				}
				reused = true
			}
		}
		if !reused {
			data, err = s.liveTeamDirectory(ctx, live, workspace, stamp, epoch, proof)
			if err != nil {
				return AccessContext{}, err
			}
			if memo != nil {
				if err := memo.remember(ctx, stamp, epoch, data); err != nil {
					return AccessContext{}, err
				}
			}
		}
		round.remember(ctx, stamp, epoch, data)
	}
	user, role, members, err := s.snapshotPrincipal(ctx, workspace, data.Workspace.ID, principal, key)
	if err != nil {
		return AccessContext{}, err
	}
	data.Viewer, data.ViewerRole = user, role
	data.TeamMembers = members
	policy := &resourceAccessPolicy{store: s, workspace: workspace, principal: principal, stamp: stamp, metadata: data}
	policy.key = resourceAccessCredential(key)
	raw, err := json.Marshal(policy.key)
	if err != nil {
		return AccessContext{}, err
	}
	policy.scope = fmt.Sprintf("%x", sha256.Sum256(raw))
	allowed := visibleTeamSet(&data, principal, role)
	policy.teams = viewerTeamScope(data, allowed, principal, role)
	policy.settingsTeams = resourceSettingsTeams(data)
	if s.db.journalReady.Load() {
		policy.epoch = epoch
		return AccessContext{data.Workspace.ID, principal, policy.scope, policy.epoch, policy}, nil
	}
	// Restricted MySQL installations keep the proven live-policy digest
	// until triggers can be installed. It cannot enable journal consumers.
	raw, err = json.Marshal(struct {
		Workspace, Principal, Scope string
		Revision                    int64
		Policy                      domain.Bootstrap
	}{data.Workspace.ID, principal, policy.scope, stamp.revision, data})
	if err != nil {
		return AccessContext{}, err
	}
	policy.epoch = fmt.Sprintf("compat:%x", sha256.Sum256(raw))
	return AccessContext{data.Workspace.ID, principal, policy.scope, policy.epoch, policy}, nil
}

func (s *SQLiteStore) snapshotPrincipal(ctx context.Context, workspace, workspaceID, principal string, key *domain.APIKey) (domain.User, string, []domain.TeamMember, error) {
	var state *issueSnapshotState
	if key == nil {
		state = s.pinnedSnapshotState(ctx, workspace, workspaceID)
	}
	if user, role, members, ok := state.principalFor(principal); ok {
		return user, role, members, nil
	}
	user, role, members, err := s.resourceAccessPrincipal(ctx, workspaceID, principal)
	if err == nil {
		state.rememberPrincipal(user, role, members)
	}
	return user, role, members, err
}

// One statement observes the principal, workspace role and explicit team
// grants together. Close its rows before decorating an application user.
func (s *SQLiteStore) resourceAccessPrincipal(ctx context.Context, workspaceID, principal string, reserve ...func(uint64) error) (user domain.User, role string, members []domain.TeamMember, err error) {
	return s.readResourcePrincipal(ctx, workspaceID, principal, true, reserve...)
}

func (s *SQLiteStore) readResourcePrincipal(ctx context.Context, workspaceID, principal string, allTeams bool, reserve ...func(uint64) error) (user domain.User, role string, members []domain.TeamMember, err error) {
	return s.readResourcePrincipalTeams(ctx, workspaceID, principal, allTeams, nil, reserve...)
}

func (s *SQLiteStore) readResourcePrincipalTeams(ctx context.Context, workspaceID, principal string, includeTeams bool, teamIDs []string, reserve ...func(uint64) error) (user domain.User, role string, members []domain.TeamMember, err error) {
	teamColumns, teamsJoin, order := ",NULL,NULL", "", ""
	var args []any
	if includeTeams {
		teamColumns = ",t.team_id,t.role"
		teamsJoin = " LEFT JOIN team_memberships t ON t.workspace_id=m.workspace_id AND t.user_id=m.user_id"
		if len(teamIDs) > 0 && len(teamIDs) <= 512 {
			clause, values := bindList("t.team_id", teamIDs)
			teamsJoin += " AND " + clause
			args = values
		}
		order = " ORDER BY t.team_id"
	}
	args = append(args, workspaceID, principal)
	err = s.db.visitAuthorizationRows(ctx, telemetry.AuthorizationPrincipal, telemetry.PresenceMembership, `SELECT u.id,u.email,u.name,u.display_name,u.avatar_url,u.email_verified_at,u.active,u.deleted_at,m.role,m.status`+teamColumns+`
		FROM workspace_memberships m JOIN auth_users u ON u.id=m.user_id`+teamsJoin+`
		WHERE m.workspace_id=? AND m.user_id=?`+order, args, func(rows *sql.Rows) error {
		var email, verified, deleted, teamID, teamRole sql.NullString
		var active int
		var status string
		if err := rows.Scan(&user.ID, &email, &user.Name, &user.DisplayName, &user.AvatarURL, &verified, &active, &deleted, &role, &status, &teamID, &teamRole); err != nil {
			return err
		}
		if status != "active" {
			return ErrAuthForbidden
		}
		if len(reserve) != 0 {
			bytes := len(user.ID) + len(email.String) + len(user.Name) + len(user.DisplayName) + len(user.AvatarURL) + len(role) + len(teamID.String) + len(teamRole.String)
			if err := reserve[0](4096 + uint64(bytes)*32); err != nil {
				return err
			}
		}
		user.Email, user.Active, user.EmailVerified, user.Deleted = email.String, active == 1, verified.Valid, deleted.Valid
		if teamID.Valid {
			members = append(members, domain.TeamMember{UserID: principal, TeamID: teamID.String, Role: teamRole.String})
		}
		return nil
	})
	if err != nil {
		return user, role, members, err
	}
	if user.ID == "" {
		return user, role, members, ErrAuthForbidden
	}
	err = s.decorateAppUser(applicationPolicyContext(ctx, user.ID, workspaceID), &user)
	return user, role, members, err
}

func resourceAccessCredential(key *domain.APIKey) *domain.APIKey {
	if key == nil {
		return nil
	}
	// Authentication already checked the live credential. Retain only its
	// effective scope, never its secret or usage telemetry.
	return &domain.APIKey{ID: key.ID, Actor: key.Actor, Scopes: slices.Clone(key.Scopes), TeamIDs: slices.Clone(key.TeamIDs), TeamRestriction: key.TeamRestriction}
}

func (access AccessContext) MatchesCredential(key *domain.APIKey) bool {
	return access.policy != nil && access.CredentialScope == access.policy.scope && reflect.DeepEqual(access.policy.key, resourceAccessCredential(key))
}

func resourceSettingsTeams(data domain.Bootstrap) map[string]bool {
	roles := map[string]string{}
	for _, member := range data.TeamMembers {
		roles[member.TeamID] = member.Role
	}
	allowed := map[string]bool{}
	for _, team := range data.Teams {
		if isWorkspaceAdminRole(data.ViewerRole) {
			allowed[team.ID] = true
			continue
		}
		if data.ViewerRole == "guest" {
			continue
		}
		role := roles[team.ID]
		seen := map[string]bool{team.ID: true}
		for parent := data.TeamSettings[team.ID].ParentTeamID; parent != "" && !seen[parent] && role != "owner"; parent = data.TeamSettings[parent].ParentTeamID {
			seen[parent] = true
			if roles[parent] == "owner" {
				role = "owner"
			}
		}
		permission := data.TeamSettings[team.ID].SettingsPermission
		if role == "owner" || role == "member" && (permission == "teamMembers" || permission == "allMembers") {
			allowed[team.ID] = true
		}
	}
	return allowed
}

func resourcePolicyMetadata(data domain.Bootstrap) domain.Bootstrap {
	result := domain.Bootstrap{Workspace: domain.Workspace{ID: data.Workspace.ID, URLKey: data.Workspace.URLKey}, TeamSettings: map[string]domain.TeamSettings{}}
	for _, team := range data.Teams {
		result.Teams = append(result.Teams, domain.Team{ID: team.ID, Key: team.Key, ExternalSource: team.ExternalSource, Private: team.Private, ArchivedAt: team.ArchivedAt, RetiredAt: team.RetiredAt})
	}
	for id, settings := range data.TeamSettings {
		result.TeamSettings[id] = domain.TeamSettings{ParentTeamID: settings.ParentTeamID, Access: settings.Access, MembershipRestriction: settings.MembershipRestriction, SettingsPermission: settings.SettingsPermission, LabelPermission: settings.LabelPermission, MemberPermission: settings.MemberPermission}
	}
	return cloneBootstrap(result)
}

// ValidateAccess rejects policy objects retained across a permission change.
// Callers sending queued or replayed batches must resolve/validate per batch.
func (s *SQLiteStore) ValidateAccess(ctx context.Context, access AccessContext) error {
	if err := access.checkBinding(s); err != nil {
		return err
	}
	p := access.policy
	if p.projectRef != "" {
		return s.validateProjectRead(ctx, p)
	}
	if p.pointContent != nil {
		return p.validatePointRead(ctx)
	}
	if s.db.journalReady.Load() {
		epoch, err := s.AuthzEpoch(ctx, access.WorkspaceID)
		if err != nil {
			return err
		}
		if epoch != access.AuthzEpoch {
			return ErrAccessPolicyMoved
		}
		return nil
	}
	current, err := s.ResolveAccess(ctx, p.workspace, p.principal, p.key)
	if err != nil {
		return err
	}
	if current.WorkspaceID == access.WorkspaceID && current.policy.stamp != p.stamp {
		// Compatibility policy and record data are bound to the metadata
		// revision. Reread both before deciding whether access changed.
		return errors.Join(ErrAuthForbidden, ErrResourceAccessChanged)
	}
	if current.AuthzEpoch != access.AuthzEpoch {
		return ErrAccessPolicyMoved
	}
	return nil
}

// ConfirmAccess returns an access that was resolved earlier, for the metadata
// revision that is current now, while no access has changed since: every change
// of a policy moves the live policy epoch, which only grows. It is false when
// the caller has to resolve the access again. An application that is registered
// in another workspace always is, because deleting the registration there
// disables the application here and moves only the epoch of the other one.
func (s *SQLiteStore) ConfirmAccess(ctx context.Context, access AccessContext) (AccessContext, bool, error) {
	if access.checkBinding(s) != nil || !s.db.journalReady.Load() {
		return AccessContext{}, false, nil
	}
	p := access.policy
	if p.projectRef != "" || p.pointContent != nil {
		return AccessContext{}, false, nil
	}
	if snapshot, held := ctx.Value(workspaceReadKey{}).(workspaceRead); held && snapshot.database == s.db {
		return AccessContext{}, false, nil // An open snapshot can be older than a change.
	}
	if p.metadata.Viewer.App {
		if registered, err := s.applicationRegisteredHere(ctx, p.workspace, p.metadata.Viewer.OAuthClientID); err != nil || !registered {
			return AccessContext{}, false, err
		}
	}
	stamp, epoch, err := s.accessStampAndEpoch(ctx, p.workspace)
	if errors.Is(err, ErrRecordJournalUnavailable) {
		return AccessContext{}, false, nil
	}
	if err != nil || epoch != p.epoch || stamp.workspaceID != p.stamp.workspaceID || stamp.revision < p.stamp.revision {
		return AccessContext{}, false, err
	}
	policy := *p
	policy.stamp = stamp
	access.policy = &policy
	return access, true, nil
}

// applicationRegisteredHere reports whether nothing outside the workspace
// decides that its application is active.
func (s *SQLiteStore) applicationRegisteredHere(ctx context.Context, workspace, clientID string) (bool, error) {
	if !strings.HasPrefix(clientID, "flow_client_") {
		return true, nil
	}
	if !s.BoundedMetadataEnabled() {
		return false, nil
	}
	s.mu.RLock()
	s.metadataResidency.mu.Lock()
	source := s.metadataResidency.logical[workspace]
	var err error
	if source != nil {
		err = source.Retain()
	}
	s.metadataResidency.mu.Unlock()
	s.mu.RUnlock()
	if source == nil || err != nil {
		return false, err
	}
	defer source.Release()
	registered := false
	err = visitApplicationRegistrations(ctx, applicationAccessField(source, "oauthApplications"), clientID, func(metadataLogicalNode) error {
		registered = true
		return nil
	})
	return registered, err
}

func (access AccessContext) checkBinding(s *SQLiteStore) error {
	p := access.policy
	if p == nil || p.store != s || access.WorkspaceID != p.metadata.Workspace.ID || access.PrincipalID != p.principal || access.CredentialScope != p.scope || access.AuthzEpoch != p.epoch {
		return ErrAuthForbidden
	}
	return nil
}

func (p *resourceAccessPolicy) teamAllowed(id string) bool {
	return p.teamContent(id) && (!p.selected() || slices.Contains(p.key.TeamIDs, id))
}

func (p *resourceAccessPolicy) teamContent(id string) bool {
	if p.pointContent != nil {
		return p.pointContent(id)
	}
	return p.teams.Content[id]
}

func (p *resourceAccessPolicy) selected() bool {
	return p.key != nil && (p.key.TeamRestriction == "selected" || p.key.TeamRestriction == "" && len(p.key.TeamIDs) > 0)
}

func (p *resourceAccessPolicy) projectVisible(project domain.Project) bool {
	return len(project.TeamIDs) == 0 || slices.ContainsFunc(project.TeamIDs, p.teamContent)
}

func (p *resourceAccessPolicy) projectAllowed(project domain.Project) bool {
	return p.projectVisible(project) && (len(project.TeamIDs) == 0 || slices.ContainsFunc(project.TeamIDs, p.teamAllowed))
}

func (p *resourceAccessPolicy) projectByID(data domain.Bootstrap, id string, credential bool) bool {
	return slices.ContainsFunc(data.Projects, func(project domain.Project) bool {
		return project.ID == id && p.projectVisible(project) && (!credential || p.projectAllowed(project) && (!p.selected() || slices.ContainsFunc(project.TeamIDs, p.teamAllowed)))
	})
}

func (p *resourceAccessPolicy) initiativeVisible(data domain.Bootstrap, item domain.Initiative) bool {
	if p.metadata.ViewerRole == "guest" || item.LeadTeamID != "" && !p.teamContent(item.LeadTeamID) {
		return false
	}
	return item.LeadTeamID != "" || len(item.ContributingTeamIDs) == 0 && len(item.ProjectIDs) == 0 ||
		slices.ContainsFunc(item.ContributingTeamIDs, p.teamContent) ||
		slices.ContainsFunc(item.ProjectIDs, func(id string) bool { return p.projectByID(data, id, false) })
}

func (p *resourceAccessPolicy) initiativeAllowed(data domain.Bootstrap, item domain.Initiative) bool {
	if item.LeadTeamID != "" {
		return p.teamAllowed(item.LeadTeamID)
	}
	contributing := slices.ContainsFunc(item.ContributingTeamIDs, p.teamContent)
	projects := slices.ContainsFunc(item.ProjectIDs, func(id string) bool { return p.projectByID(data, id, false) })
	if !contributing && !projects {
		return p.metadata.ViewerRole != "guest"
	}
	return slices.ContainsFunc(item.ContributingTeamIDs, p.teamAllowed) || slices.ContainsFunc(item.ProjectIDs, func(id string) bool {
		return slices.ContainsFunc(data.Projects, func(project domain.Project) bool { return project.ID == id && p.projectAllowed(project) })
	})
}

func (p *resourceAccessPolicy) initiativeReadable(data domain.Bootstrap, item domain.Initiative) bool {
	if !p.initiativeVisible(data, item) || !p.initiativeAllowed(data, item) {
		return false
	}
	if p.key != nil && p.key.Actor == "app" && !resourceKeyHasScope(*p.key, "initiative:read") && !resourceKeyHasScope(*p.key, "initiative:write") {
		return false
	}
	return !p.selected() || slices.ContainsFunc(item.ProjectIDs, func(id string) bool { return p.projectByID(data, id, true) })
}

func (p *resourceAccessPolicy) labelAllowed(data domain.Bootstrap, id string) bool {
	return slices.ContainsFunc(data.Labels, func(label domain.IssueLabel) bool {
		scope := strings.ToLower(strings.TrimSpace(label.Scope))
		return label.ID == id && (scope == "" || scope == "workspace" || p.teamAllowed(label.Scope))
	})
}

func resourceSlugIndex[T any](items []T, ref string, key func(T) (string, string, []string), visible func(T) bool) int {
	best, rank := -1, domain.SlugNoMatch
	for index, item := range items {
		id, slug, previous := key(item)
		match := domain.MatchSlugRef(ref, id, slug, previous)
		if match > rank && visible(item) {
			best, rank = index, match
			if match == domain.SlugMatchExact {
				break
			}
		}
	}
	return best
}

// ResourceReadMetadata returns only the requested detail. allowed is the
// legacy middleware decision; an empty collection after allowed=true is the
// handler's 404 (application scopes and selected-team keys can narrow it).
// Access must be resolved for this request; retained contexts require an
// explicit ValidateAccess before reading. The trailing stamp protects records.
func (s *SQLiteStore) ResourceReadMetadata(ctx context.Context, access AccessContext, kind, ref string) (data domain.Bootstrap, allowed bool, err error) {
	if s.BoundedMetadataEnabled() {
		read, err := s.BeginResourceRead(ctx, access, kind, ref)
		if err != nil {
			return data, false, recordMetadataOutputError(ctx, err)
		}
		if !registerMetadataOutputClose(ctx, read.Close) {
			read.Close()
			return data, false, recordMetadataOutputError(ctx, ErrBoundedMetadataCoverage)
		}
		return read.Data, read.Allowed, nil
	}
	if err = access.checkBinding(s); err != nil {
		return data, false, err
	}
	p := access.policy
	s.mu.RLock()
	source, ok := s.workspaces[p.workspace]
	known, exact := s.copyRevisionLocked(p.workspace)
	current := ok && exact && known.workspaceID == p.stamp.workspaceID && known.revision == p.stamp.revision
	if current {
		data, allowed, err = resourceReadMetadata(p, source, kind, ref)
	}
	s.mu.RUnlock()
	if !current {
		source, err = s.resourceReadRecords(ctx, p, kind, ref)
		if err == nil {
			data, allowed, err = resourceReadMetadata(p, source, kind, ref)
		}
	}
	if err == nil {
		owner := &ResourceRead{store: s}
		err = owner.filterRestrictedDocumentLinks(ctx, p, &data, nil)
		owner.Close()
	}
	if err == nil && len(data.Initiatives) == 1 && !data.Initiatives[0].Favorite {
		// Defaults are live SQL policy, independent of the metadata revision.
		var favorite int
		err = s.db.QueryRowContext(ctx, `SELECT CASE WHEN EXISTS (
			SELECT 1 FROM workspace_metadata_records WHERE workspace_key=? AND field='favorites' AND `+s.jsonText("data", "userId")+`=? AND `+s.jsonText("data", "resourceType")+`='initiative' AND `+s.jsonText("data", "resourceId")+`=?
		) OR EXISTS (
			SELECT 1 FROM team_default_favorites d JOIN team_memberships tm ON tm.team_id=d.team_id AND tm.workspace_id=? AND tm.user_id=?
			WHERE d.workspace_key=? AND d.resource_type='initiative' AND d.resource_id=? AND NOT EXISTS (
			SELECT 1 FROM team_default_favorite_overrides o WHERE o.workspace_key=d.workspace_key AND o.user_id=tm.user_id AND o.resource_type=d.resource_type AND o.resource_id=d.resource_id AND o.hidden=1)
		) THEN 1 ELSE 0 END`, p.workspace, access.PrincipalID, data.Initiatives[0].ID, access.WorkspaceID, access.PrincipalID, p.workspace, data.Initiatives[0].ID).Scan(&favorite)
		data.Initiatives[0].Favorite = favorite == 1
	}
	if err == nil {
		if s.db.journalReady.Load() {
			// Credential usage can advance the metadata revision without
			// changing policy. Check the live authorization authority; this
			// also catches membership revocations with no metadata write.
			epoch, epochErr := s.AuthzEpoch(ctx, access.WorkspaceID)
			if epochErr != nil {
				return domain.Bootstrap{}, false, epochErr
			}
			if epoch != access.AuthzEpoch {
				return domain.Bootstrap{}, false, errors.Join(ErrAuthForbidden, ErrResourceAccessChanged)
			}
			return data, allowed, nil
		}
		stamp, stampErr := readMetadataStamp(ctx, s.db, p.workspace)
		if stampErr != nil {
			return domain.Bootstrap{}, false, stampErr
		}
		if stamp != p.stamp {
			return domain.Bootstrap{}, false, errors.Join(ErrAuthForbidden, ErrResourceAccessChanged)
		}
	}
	return data, allowed, err
}

func selectResourceProject(p *resourceAccessPolicy, projects []domain.Project, ref string) (int, bool) {
	index := resourceSlugIndex(projects, ref, domain.ProjectSlugKey, p.projectVisible)
	if index < 0 || !p.projectAllowed(projects[index]) {
		return -1, false
	}
	if p.selected() {
		index = resourceSlugIndex(projects, ref, domain.ProjectSlugKey, func(project domain.Project) bool {
			return p.projectVisible(project) && slices.ContainsFunc(project.TeamIDs, p.teamAllowed)
		})
	}
	return index, true
}

func projectDetailProjection(p *resourceAccessPolicy, source domain.Bootstrap, item domain.Project) domain.Project {
	project := cloneSnapshotValue(reflect.ValueOf(item)).Interface().(domain.Project)
	project.TeamIDs = slices.DeleteFunc(project.TeamIDs, func(id string) bool { return !p.teamContent(id) })
	project.DependencyIDs = slices.DeleteFunc(project.DependencyIDs, func(id string) bool { return !p.projectByID(source, id, true) })
	if p.selected() || p.key != nil && p.key.Actor == "app" {
		project.Initiatives = slices.DeleteFunc(project.Initiatives, func(id string) bool {
			return !slices.ContainsFunc(source.Initiatives, func(item domain.Initiative) bool {
				return item.ID == id && p.initiativeReadable(source, item)
			})
		})
	}
	if p.key != nil && p.key.Actor == "app" && !resourceKeyHasScope(*p.key, "customer:read") && !resourceKeyHasScope(*p.key, "customer:write") {
		project.Customers = slices.DeleteFunc(project.Customers, func(string) bool { return true })
	}
	// PagedWorkspaceMetadata deliberately contains no issues, so its
	// final refreshResourceCounts sets this count to zero as well.
	project.IssueCount = 0
	if p.selected() {
		if slices.ContainsFunc(project.TeamIDs, func(id string) bool { return !p.teamAllowed(id) }) {
			RedactProjectProgress(&project)
		}
		project.TeamIDs = slices.DeleteFunc(project.TeamIDs, func(id string) bool { return !p.teamAllowed(id) })
		project.LabelIDs = slices.DeleteFunc(project.LabelIDs, func(id string) bool { return !p.labelAllowed(source, id) })
		for i := range project.Resources {
			project.Resources[i].PinnedTeamIDs = slices.DeleteFunc(project.Resources[i].PinnedTeamIDs, func(id string) bool { return !p.teamAllowed(id) })
		}
		for _, user := range []*domain.User{project.Creator, project.Lead} {
			if user != nil {
				RedactUserTeams(user, p.teamAllowed)
			}
		}
		children := ChildrenOf(&project)
		comments, revisions := children.Comments(), children.Revisions()
		for i := range comments {
			RedactUserTeams(&comments[i].User, p.teamAllowed)
		}
		for i := range revisions {
			RedactUserTeams(&revisions[i].Author, p.teamAllowed)
		}
	}
	return project
}

func resourceReadMetadata(p *resourceAccessPolicy, source domain.Bootstrap, kind, ref string) (data domain.Bootstrap, allowed bool, err error) {
	switch kind {
	case "projects":
		index, allowed := selectResourceProject(p, source.Projects, ref)
		if index >= 0 {
			data.Projects = []domain.Project{projectDetailProjection(p, source, source.Projects[index])}
		}
		return data, allowed, nil
	case "initiatives":
		index := resourceSlugIndex(source.Initiatives, ref, domain.InitiativeSlugKey, func(item domain.Initiative) bool { return p.initiativeVisible(source, item) })
		if index < 0 {
			return data, false, nil
		}
		item := source.Initiatives[index]
		if !p.initiativeAllowed(source, item) {
			return data, false, nil
		}
		if p.key != nil && p.key.Actor == "app" && !resourceKeyHasScope(*p.key, "initiative:read") && !resourceKeyHasScope(*p.key, "initiative:write") {
			return data, true, nil
		}
		if p.selected() {
			index = resourceSlugIndex(source.Initiatives, ref, domain.InitiativeSlugKey, func(candidate domain.Initiative) bool {
				return p.initiativeVisible(source, candidate) && slices.ContainsFunc(candidate.ProjectIDs, func(id string) bool { return p.projectByID(source, id, true) })
			})
			if index < 0 {
				return data, true, nil
			}
			item = source.Initiatives[index]
		}
		item = cloneSnapshotValue(reflect.ValueOf(item)).Interface().(domain.Initiative)
		item.ProjectIDs = slices.DeleteFunc(item.ProjectIDs, func(id string) bool { return !p.projectByID(source, id, true) })
		item.ContributingTeamIDs = slices.DeleteFunc(item.ContributingTeamIDs, func(id string) bool { return !p.teamAllowed(id) })
		if p.selected() {
			item.LabelIDs = slices.DeleteFunc(item.LabelIDs, func(id string) bool { return !p.labelAllowed(source, id) })
			RedactUserTeams(&item.Creator, p.teamAllowed)
			if item.Owner != nil {
				RedactUserTeams(item.Owner, p.teamAllowed)
			}
			for i := range item.Comments {
				RedactUserTeams(&item.Comments[i].User, p.teamAllowed)
			}
			for i := range item.DescriptionHistory {
				RedactUserTeams(&item.DescriptionHistory[i].Editor, p.teamAllowed)
			}
		}
		parents := append([]string(nil), item.ParentInitiativeIDs...)
		for _, relation := range source.InitiativeRelations {
			if relation.Type == "parent" && relation.InitiativeID == item.ID && !slices.Contains(parents, relation.RelatedInitiativeID) {
				parents = append(parents, relation.RelatedInitiativeID)
			}
		}
		item.ParentInitiativeIDs = slices.DeleteFunc(parents, func(id string) bool {
			return !slices.ContainsFunc(source.Initiatives, func(parent domain.Initiative) bool {
				return parent.ID == id && p.initiativeVisible(source, parent) && (!p.selected() || p.initiativeReadable(source, parent))
			})
		})
		item.Favorite = slices.ContainsFunc(source.Favorites, func(f domain.Favorite) bool {
			return f.UserID == p.principal && f.ResourceType == "initiative" && f.ResourceID == item.ID
		})
		data.Initiatives = []domain.Initiative{item}
	default:
		return data, false, sql.ErrNoRows
	}
	return data, true, nil
}

func (s *SQLiteStore) AuthorizedProjectRecord(ctx context.Context, access AccessContext, ref string) (domain.Project, error) {
	data, allowed, err := s.ResourceReadMetadata(ctx, access, "projects", ref)
	if err != nil {
		return domain.Project{}, err
	}
	if !allowed || len(data.Projects) == 0 {
		return domain.Project{}, sql.ErrNoRows
	}
	return data.Projects[0], nil
}

func (s *SQLiteStore) AuthorizedInitiativeRecord(ctx context.Context, access AccessContext, ref string) (domain.Initiative, error) {
	data, allowed, err := s.ResourceReadMetadata(ctx, access, "initiatives", ref)
	if err != nil {
		return domain.Initiative{}, err
	}
	if !allowed || len(data.Initiatives) == 0 {
		return domain.Initiative{}, sql.ErrNoRows
	}
	return data.Initiatives[0], nil
}

func resourceKeyHasScope(key domain.APIKey, scope string) bool {
	if key.Scopes == nil {
		return true
	}
	return slices.ContainsFunc(key.Scopes, func(value string) bool {
		return strings.EqualFold(strings.TrimSpace(value), scope) || strings.EqualFold(strings.TrimSpace(value), "admin")
	})
}
