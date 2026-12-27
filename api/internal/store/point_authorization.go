package store

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

// PointAuthorization owns the principal and source used to check named
// resources. Validate must succeed before using a decision.
type PointAuthorization struct {
	Workspace                domain.Workspace
	Viewer                   domain.User
	Role                     string
	owner                    *ResourceRead
	source                   domain.Bootstrap
	policy                   resourceAccessPolicy
	members                  []domain.TeamMember
	teams                    map[string]bootstrapTeamScope
	updateReferenceDecisions map[RecordKey]bool
	recent                   *recentSnapshot
}

// ErrPointAuthorizationSource indicates that the installed source could not
// be used, before any record was authorized from it.
var ErrPointAuthorizationSource = errors.New("point authorization source is unavailable")

// collections limits SQL recovery to the record collections the caller reads.
// Workspace identity and team policy are always recovered on this path.
func (s *SQLiteStore) BeginPointAuthorization(ctx context.Context, workspace, userID string, key *domain.APIKey, collections ...string) (*PointAuthorization, error) {
	return s.beginPointAuthorization(ctx, workspace, userID, key, 128<<10, &pointRecovery{collections: collections})
}

type pointRecovery struct {
	collections []string
	recent      *RecordKey
}

type triageRecoveryWorkspaceKey struct{}

// TriagePointContext lets a poll check access at the recovery epoch before
// comparing it with the detached browser policy for its one retry.
func (r *IssueReadSnapshot) TriagePointContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, triageRecoveryWorkspaceKey{}, r.workspaceID)
}

func (s *SQLiteStore) beginPointAuthorization(ctx context.Context, workspace, userID string, key *domain.APIKey, allowance uint64, recovery *pointRecovery) (_ *PointAuthorization, err error) {
	if !s.BoundedMetadataEnabled() {
		return nil, ErrBoundedMetadataCoverage
	}
	stamp, epoch, pinned := s.pinnedSnapshotStamp(ctx, nil, workspace)
	snapshot, _ := ctx.Value(workspaceReadKey{}).(workspaceRead)
	if snapshot.database == s.db && (!pinned || recovery == nil || recovery.recent == nil) {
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
	var recentTx *sqlTx
	policy := snapshot.metadata
	if pinned {
		recentTx = snapshot.reader
	} else {
		s.mu.RLock()
		policy = s.workspaces[workspace]
		r.owner.source, err = s.retainMetadataLogicalSource(metadataLogicalUnpinnedContext(ctx), workspace)
		s.mu.RUnlock()
		if err != nil && !errors.Is(err, ErrBoundedMetadataCoverage) {
			return nil, err
		}
		stamp, epoch, err = s.accessStampAndEpoch(ctx, workspace)
		if err != nil {
			return nil, err
		}
	}
	if policy.Workspace.ID != "" && policy.Workspace.ID != stamp.workspaceID {
		return nil, ErrAuthForbidden
	}
	var installed copyStamp
	if r.owner.source != nil {
		installed = r.owner.source.Stamp()
		if installed.workspaceID != stamp.workspaceID {
			return nil, ErrAuthForbidden
		}
	}
	current := r.owner.source != nil && !r.owner.source.behind.Load() && policy.Workspace.ID == stamp.workspaceID &&
		(installed == stamp || epoch == "" && installed.revision < 0)
	if recovery == nil && (!current || epoch == "") {
		return nil, ErrPointAuthorizationSource
	}
	if current {
		r.owner.image = s.metadataResidency.cachedResidentImage(workspace)
	} else if epoch == "" {
		return nil, errors.Join(ErrPointAuthorizationSource, ErrResourceAccessChanged)
	} else if !pinned {
		tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: s.db, workspace: workspace, reader: tx})
		snapshot, snapshotEpoch, err := s.accessStampAndEpoch(ctx, workspace)
		if err != nil {
			return nil, err
		}
		if snapshot.workspaceID != stamp.workspaceID || snapshotEpoch != epoch && ctx.Value(triageRecoveryWorkspaceKey{}) != stamp.workspaceID {
			return nil, errors.Join(ErrAuthForbidden, ErrResourceAccessChanged)
		}
		stamp, epoch = snapshot, snapshotEpoch
		if recovery.recent != nil {
			recentTx = tx
			policy = domain.Bootstrap{Workspace: domain.Workspace{ID: stamp.workspaceID, URLKey: workspace}}
		} else {
			fields := append([]string{"workspace", "viewer", "viewerRole", "states"}, metadataLogicalPolicyFields()...)
			fields = append(fields, recovery.collections...)
			if err := r.owner.recoverSnapshotSource(ctx, tx, workspace, stamp, fields); err != nil {
				return nil, err
			}
			// This private source ends with the request. The project and document
			// indexes of an installed source only serve later edits.
			policy, _, err = s.projectLogicalPolicy(ctx, r.owner.source, func(bytes uint64) error {
				return r.owner.reserve(ctx, bytes)
			})
			if err != nil {
				return nil, err
			}
		}
	}
	r.Workspace = policy.Workspace
	r.source = domain.Bootstrap{Teams: policy.Teams, TeamSettings: policy.TeamSettings, TeamByID: policy.TeamByID, WorkspaceSettings: policy.WorkspaceSettings}
	if userID == "" {
		r.Viewer, r.Role = policy.Viewer, "admin"
	} else {
		r.Viewer, r.Role, r.members, err = s.readResourcePrincipal(r.owner.metadataOutputContext(ctx), stamp.workspaceID, userID, recentTx == nil,
			func(bytes uint64) error { return r.owner.reserve(ctx, bytes) })
		if err != nil {
			return nil, err
		}
	}
	r.policy = resourceAccessPolicy{
		store: s, workspace: workspace, principal: userID, stamp: stamp, epoch: epoch,
		key: resourceAccessCredential(key), metadata: domain.Bootstrap{Workspace: r.Workspace, Viewer: r.Viewer, ViewerRole: r.Role},
		pointContent: func(id string) bool { return r.teamScope(id).Content[id] },
	}
	if recovery != nil && recovery.recent != nil {
		if recentTx != nil {
			if err := r.startRecentSnapshot(ctx, recentTx); err != nil {
				return nil, err
			}
			defer func() { r.recent = nil }()
		}
		r.owner.Allowed, err = r.RecentVisible(ctx, recovery.recent.Kind, recovery.recent.ID)
		if err != nil {
			return nil, err
		}
		if r.recent != nil && r.recent.err != nil {
			return nil, r.recent.err
		}
	}
	return r, nil
}

func (r *PointAuthorization) Close() {
	if r != nil {
		r.owner.Close()
	}
}

func (r *PointAuthorization) Validate(ctx context.Context) error {
	return r.policy.validatePointRead(ctx)
}

// TriageCurrent checks authority and the revision of both suggestions and feature flags.
func (r *PointAuthorization) TriageCurrent(ctx context.Context) (bool, error) {
	return r.policy.pointReadCurrent(ctx)
}

func (p *resourceAccessPolicy) validatePointRead(ctx context.Context) error {
	_, err := p.pointReadCurrent(ctx)
	return err
}

func (p *resourceAccessPolicy) pointReadCurrent(ctx context.Context) (bool, error) {
	s := p.store
	if snapshot, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && snapshot.database == s.db {
		if s.db.Stats().MaxOpenConnections == 1 {
			return false, ErrRecordJournalUnavailable
		}
		ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{})
	}
	stamp, epoch, err := s.accessStampAndEpoch(ctx, p.workspace)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (stamp.workspaceID != p.stamp.workspaceID || epoch != p.epoch || epoch == "" && stamp != p.stamp) {
		err = errors.Join(ErrAuthForbidden, ErrResourceAccessChanged)
	}
	return stamp == p.stamp, err
}

func (r *PointAuthorization) teamPolicy(ids ...string) (domain.Bootstrap, bootstrapTeamScope) {
	data := domain.Bootstrap{Workspace: r.Workspace, Viewer: r.Viewer, ViewerRole: r.Role, TeamMembers: r.members}
	if r.recent != nil {
		data = r.recent.teamPolicy(ids)
	} else {
		data.Teams, data.TeamSettings = authorizationTeamPolicy(r.source, ids)
	}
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

// PreparePointProjectRead returns the detail selected under its point policy.
// The caller must validate the returned access immediately before delivery.
func (s *SQLiteStore) PreparePointProjectRead(ctx context.Context, workspace, userID string, key *domain.APIKey, ref string) (_ *ResourceRead, access AccessContext, err error) {
	if workspace == "" || userID == "" || ref == "" {
		return nil, access, ErrAuthForbidden
	}
	timing := telemetry.Begin(ctx, telemetry.ProjectDetailPointPolicy)
	point, err := s.beginPointAuthorization(ctx, workspace, userID, key, 2<<20, nil)
	if errors.Is(err, ErrPointAuthorizationSource) {
		defer timing.End()
		return s.prepareProjectRead(ctx, workspace, userID, key, ref, true)
	}
	timing.End()
	if err != nil {
		return nil, access, err
	}
	defer func() {
		if err != nil {
			point.Close()
		}
	}()
	owner := point.owner
	data, err := owner.installed(ctx, &point.policy, "projects", ref)
	if err == nil && slices.ContainsFunc(data.Projects, func(p domain.Project) bool {
		return p.Lead != nil && p.Lead.ID != "" || p.Creator != nil && p.Creator.ID != ""
	}) {
		current, indexed := owner.installedProjectDisplayReady()
		if !current && !indexed {
			var matched bool
			matched, err = point.overlayPointProjectUsers(ctx, data.Projects)
			if err == nil && !matched {
				// Never combine generations or treat inline users as missing.
				point.Close()
				return s.prepareProjectRead(ctx, workspace, userID, key, ref, true)
			}
		} else if !current {
			err = owner.overlayInstalledProjectDetail(ctx, data.Projects)
		}
	}
	if err == nil {
		owner.Data, owner.Allowed, err = resourceReadMetadata(&point.policy, data, "projects", ref)
	}
	if err == nil {
		err = owner.filterRestrictedDocumentLinks(ctx, &point.policy, &owner.Data, func(document domain.Document) (domain.Bootstrap, error) {
			return point.DocumentPolicy(document), nil
		})
	}
	if err == nil && !owner.Allowed {
		// Refusals end in middleware, before the delivery check can retry.
		err = point.Validate(ctx)
	}
	if err != nil {
		return nil, access, err
	}
	return owner, AccessContext{WorkspaceID: point.Workspace.ID, PrincipalID: userID, AuthzEpoch: point.policy.epoch, policy: &point.policy}, nil
}

func (r *PointAuthorization) record(ctx context.Context, kind, id string, fields ...string) (reflect.Value, error) {
	if r.recent != nil {
		return r.recent.record(ctx, kind, id, fields)
	}
	var value reflect.Value
	read := func(_ int, node metadataLogicalNode) error {
		var err error
		value, err = r.owner.projectNode(ctx, node, fields...)
		if err != nil {
			return err
		}
		return ErrMetadataIterationDone
	}
	if kind == "documents" {
		field, _, _ := metadataLogicalField(kind)
		if index := r.owner.source.fields[field].documentPointIndex(); index != nil {
			if rows := index.byID[id]; len(rows) > 0 {
				return r.owner.projectNode(ctx, index.rows[rows[0]].node, fields...)
			}
			return value, ctx.Err()
		}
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

// BeginProjectUpdates retains the same generation that authorized the project.
func (r *PointAuthorization) BeginProjectUpdates(ctx context.Context) (*PulseRead, error) {
	read := &PulseRead{Snapshot: &PulseFeedSnapshot{}, store: r.owner.store, workspace: r.policy.workspace}
	release, err := read.reserve(ctx, 128<<10)
	if err != nil {
		return nil, err
	}
	if err := r.owner.source.Retain(); err != nil {
		release()
		return nil, err
	}
	read.source = r.owner.source
	read.releases = append(read.releases, release)
	return read, nil
}

// ProjectUpdateReferenceVisible applies the selected key's reference policy
// to the records named in an update diff.
func (r *PointAuthorization) ProjectUpdateReferenceVisible(ctx context.Context, kind, id string) (bool, error) {
	if r.updateReferenceDecisions != nil {
		return r.projectUpdateReference(ctx, kind, id)
	}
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
		if access.Admin && slices.ContainsFunc(teams, func(id string) bool {
			if r.recent != nil {
				return len(r.recent.teams.rows[id].Teams) == 0
			}
			_, exists := r.source.TeamByID[id]
			return !exists
		}) {
			if r.recent != nil {
				directory, err := r.owner.readAuthorizationTeamDirectory(ctx, r.recent.teams.snapshot, q.Workspace)
				if err != nil {
					return q, err
				}
				data.Teams, data.TeamSettings = directory.Teams, directory.TeamSettings
			} else {
				data.Teams, data.TeamSettings = r.source.Teams, r.source.TeamSettings
			}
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
