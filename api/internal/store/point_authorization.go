package store

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"strings"

	"flow/api/internal/domain"
)

// PointAuthorization owns a principal and the installed generation used to
// check named resources. Validate must succeed before using a decision.
type PointAuthorization struct {
	Workspace domain.Workspace
	Viewer    domain.User
	Role      string
	owner     *ResourceRead
	source    domain.Bootstrap
	policy    resourceAccessPolicy
	members   []domain.TeamMember
	teams     map[string]bootstrapTeamScope
}

// ErrPointAuthorizationSource indicates that the installed source could not
// be used, before any record was authorized from it.
var ErrPointAuthorizationSource = errors.New("point authorization source is unavailable")

func (s *SQLiteStore) BeginPointAuthorization(ctx context.Context, workspace, userID string, key *domain.APIKey) (*PointAuthorization, error) {
	return s.beginPointAuthorization(ctx, workspace, userID, key, 128<<10)
}

func (s *SQLiteStore) beginPointAuthorization(ctx context.Context, workspace, userID string, key *domain.APIKey, allowance uint64) (_ *PointAuthorization, err error) {
	if !s.BoundedMetadataEnabled() {
		return nil, ErrBoundedMetadataCoverage
	}
	if snapshot, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && snapshot.database == s.db {
		return nil, errors.Join(ErrPointAuthorizationSource, ErrResourceAccessChanged)
	}
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	ctx = context.WithValue(ctx, metadataWorkLeaseKey{}, nil)
	r := &PointAuthorization{owner: &ResourceRead{store: s}, teams: make(map[string]bootstrapTeamScope)}
	defer func() {
		if err != nil {
			r.Close()
		}
	}()
	if err := r.owner.reserve(ctx, allowance); err != nil {
		return nil, err
	}
	s.mu.RLock()
	policy := s.workspaces[workspace]
	r.owner.source, err = s.retainMetadataLogicalSource(metadataLogicalUnpinnedContext(ctx), workspace)
	s.mu.RUnlock()
	if err != nil {
		if errors.Is(err, ErrBoundedMetadataCoverage) {
			return nil, errors.Join(ErrPointAuthorizationSource, err)
		}
		return nil, err
	}
	r.owner.image = s.metadataResidency.cachedResidentImage(workspace)
	stamp, epoch, err := s.accessStampAndEpoch(ctx, workspace)
	if err != nil {
		return nil, err
	}
	installed := r.owner.source.Stamp()
	if r.owner.source.behind.Load() || installed.workspaceID != stamp.workspaceID || policy.Workspace.ID != stamp.workspaceID || installed.revision >= 0 && installed != stamp {
		return nil, errors.Join(ErrPointAuthorizationSource, ErrAuthForbidden, ErrResourceAccessChanged)
	}
	r.Workspace = policy.Workspace
	r.source = domain.Bootstrap{Teams: policy.Teams, TeamSettings: policy.TeamSettings, TeamByID: policy.TeamByID, WorkspaceSettings: policy.WorkspaceSettings}
	if userID == "" {
		r.Viewer, r.Role = policy.Viewer, "admin"
	} else {
		r.Viewer, r.Role, r.members, err = s.resourceAccessPrincipal(r.owner.metadataOutputContext(ctx), stamp.workspaceID, userID,
			func(bytes uint64) error { return r.owner.reserve(ctx, bytes) })
		if err != nil {
			return nil, err
		}
	}
	r.policy = resourceAccessPolicy{
		store: s, workspace: workspace, principal: userID, stamp: stamp, epoch: epoch,
		key: resourceAccessCredential(key), metadata: domain.Bootstrap{Viewer: r.Viewer, ViewerRole: r.Role},
		pointContent: func(id string) bool { return r.teamScope(id).Content[id] },
	}
	return r, nil
}

func (r *PointAuthorization) Close() {
	if r != nil {
		r.owner.Close()
	}
}

func (r *PointAuthorization) Validate(ctx context.Context) error {
	s := r.owner.store
	if snapshot, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && snapshot.database == s.db {
		if s.db.Stats().MaxOpenConnections == 1 {
			return ErrRecordJournalUnavailable
		}
		ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{})
	}
	stamp, epoch, err := s.accessStampAndEpoch(ctx, r.policy.workspace)
	checkRevision := epoch == "" || r.owner.source.Stamp() != r.policy.stamp
	if err == nil && (stamp.workspaceID != r.policy.stamp.workspaceID || epoch != r.policy.epoch || checkRevision && stamp != r.policy.stamp) {
		err = errors.Join(ErrAuthForbidden, ErrResourceAccessChanged)
	}
	return err
}

func (r *PointAuthorization) teamPolicy(ids ...string) (domain.Bootstrap, bootstrapTeamScope) {
	data := domain.Bootstrap{Workspace: r.Workspace, Viewer: r.Viewer, ViewerRole: r.Role, TeamMembers: r.members}
	data.Teams, data.TeamSettings = authorizationTeamPolicy(r.source, ids)
	allowed := visibleTeamSet(&data, r.Viewer.ID, r.Role)
	return data, viewerTeamScope(data, allowed, r.Viewer.ID, r.Role)
}

func (r *PointAuthorization) teamScope(id string) bootstrapTeamScope {
	if scope, ok := r.teams[id]; ok {
		return scope
	}
	_, scope := r.teamPolicy(id)
	r.teams[id] = scope
	return scope
}

func (r *PointAuthorization) TeamVisible(id string) bool {
	return r.teamScope(id).Teams[id] && (!r.policy.selected() || slices.Contains(r.policy.key.TeamIDs, id))
}

func (r *PointAuthorization) ProjectAllowed(ctx context.Context, ref string) (bool, error) {
	return (&ResourceAuthorizationRead{owner: r.owner}).installed(ctx, &r.policy, "projects", ref)
}

// BeginPointProjectRead transfers the selected detail and its allowance to
// the same response owner used by the canonical resource read.
func (s *SQLiteStore) BeginPointProjectRead(ctx context.Context, workspace, userID string, key *domain.APIKey, ref string) (_ *ResourceRead, access AccessContext, err error) {
	if workspace == "" || userID == "" {
		return nil, access, ErrAuthForbidden
	}
	point, err := s.beginPointAuthorization(ctx, workspace, userID, key, 2<<20)
	if err != nil {
		return nil, access, err
	}
	defer func() {
		if err != nil {
			point.Close()
		}
	}()
	owner := point.owner
	// Detail reads need a certified installed copy to preserve the canonical
	// reader's normalization and display references when the revision is unknown.
	if owner.source.Stamp() != point.policy.stamp {
		return nil, access, ErrPointAuthorizationSource
	}
	data, err := owner.installed(ctx, &point.policy, "projects", ref)
	if err == nil {
		owner.Data, owner.Allowed, err = resourceReadMetadata(&point.policy, data, "projects", ref)
	}
	if err == nil {
		err = owner.filterRestrictedDocumentLinks(ctx, &point.policy, &owner.Data, point)
	}
	if err == nil {
		err = point.Validate(ctx)
	}
	if err != nil {
		return nil, access, err
	}
	return owner, AccessContext{WorkspaceID: point.Workspace.ID, PrincipalID: userID, AuthzEpoch: point.policy.epoch, policy: &point.policy}, nil
}

func (r *PointAuthorization) record(ctx context.Context, kind, id string, fields ...string) (reflect.Value, error) {
	var value reflect.Value
	read := func(_ int, node metadataLogicalNode) error {
		var err error
		value, err = r.owner.projectNode(ctx, node, fields...)
		if err != nil {
			return err
		}
		return ErrMetadataIterationDone
	}
	if kind == "projects" {
		err := (&DocumentRead{owner: r.owner}).visitDocumentProjects(ctx, []string{id}, nil, func(index int, node metadataLogicalNode, _ string) error {
			return read(index, node)
		})
		return value, err
	}
	err := r.owner.visitNativeID(ctx, kind, id, read)
	return value, err
}

// ProjectVisible uses an exact ID, after applying the credential projection.
// The route authorization on an ID-or-slug reference has different semantics.
func (r *PointAuthorization) ProjectVisible(ctx context.Context, id string) (bool, error) {
	return r.projectVisible(ctx, id, r.policy.selected())
}

// ProjectUpdateReferenceVisible applies the selected key's reference policy
// to the records named in an update diff.
func (r *PointAuthorization) ProjectUpdateReferenceVisible(ctx context.Context, kind, id string) (bool, error) {
	if kind == "project" {
		return r.ProjectVisible(ctx, id)
	}
	value, err := r.record(ctx, "initiatives", id, "LeadTeamID", "ContributingTeamIDs", "ProjectIDs")
	if err != nil || !value.IsValid() {
		return false, err
	}
	_, _, readable, err := r.owner.nativeInitiativeFlags(ctx, &r.policy, value.Interface().(domain.Initiative))
	return readable, err
}

func (r *PointAuthorization) projectVisible(ctx context.Context, id string, selected bool) (bool, error) {
	value, err := r.record(ctx, "projects", id, "TeamIDs")
	if err != nil || !value.IsValid() {
		return false, err
	}
	project := value.Interface().(domain.Project)
	return r.policy.projectVisible(project) && (!selected || slices.ContainsFunc(project.TeamIDs, r.policy.teamAllowed)), nil
}

func (r *PointAuthorization) VisibleIssues(ctx context.Context, q IssueRecordQuery, ids []string) (map[string]bool, error) {
	return r.visibleIssues(ctx, q, ids, r.policy.selected())
}

func (r *PointAuthorization) visibleIssues(ctx context.Context, q IssueRecordQuery, ids []string, selected bool) (map[string]bool, error) {
	ids = slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return strings.TrimSpace(id) == "" })
	if len(ids) == 0 {
		return nil, nil
	}
	if len(ids) > 500 {
		visible := make(map[string]bool)
		for batch := range slices.Chunk(ids, 500) {
			part, err := r.visibleIssues(ctx, q, batch, selected)
			if err != nil {
				return nil, err
			}
			for id := range part {
				visible[id] = true
			}
		}
		return visible, nil
	}
	q, err := r.issueVisibilityQuery(ctx, q, ids, selected)
	if err != nil {
		return nil, err
	}
	return r.owner.store.visibleIssueRecordIDs(ctx, q, ids, true)
}

func (r *PointAuthorization) issueVisibilityQuery(ctx context.Context, q IssueRecordQuery, ids []string, selected bool) (IssueRecordQuery, error) {
	s := r.owner.store
	q.Workspace = r.Workspace.URLKey
	if selected {
		q.AllowedTeamIDs = append([]string{}, r.policy.key.TeamIDs...)
	}
	if r.policy.principal != "" {
		teams, err := issuePointVisibilityTeams(ctx, s.db, r.owner, q.Workspace, ids)
		if err != nil {
			return q, err
		}
		data, _ := r.teamPolicy(teams...)
		access := issueAccessFromPolicy(data, r.Viewer.ID, r.Role)
		if access.Admin && slices.ContainsFunc(teams, func(id string) bool { _, exists := r.source.TeamByID[id]; return !exists }) {
			data.Teams, data.TeamSettings = r.source.Teams, r.source.TeamSettings
			access.Admin = issueAccessFromPolicy(data, r.Viewer.ID, r.Role).Admin
		}
		q.Access = &access
	} else if archived := ArchivedTeamIDs(r.source); len(archived) > 0 {
		q.Access = &IssueRecordAccess{Admin: true, ArchivedTeamIDs: archived}
	}
	return q, nil
}

func (r *PointAuthorization) IssueID(ctx context.Context, ref string) (string, error) {
	id, err := r.owner.store.authorizedIssueLookupID(ctx, r.Workspace.URLKey, ref)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}
