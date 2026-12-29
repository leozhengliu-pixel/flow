package store

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

// ResourceDirectoryToken identifies an occurrence rather than a resource ID.
// Child is -1 for a top-level record and the milestone ordinal otherwise.
type ResourceDirectoryToken struct {
	Ordinal int
	Child   int
}

// Relation reads keep their own source while borrowing SQL for authority.
type resourceDirectoryInstalledSourceKey struct{}

type resourceDirectoryMode uint8

const (
	resourceDirectoryDefault resourceDirectoryMode = iota
	resourceDirectoryLabelList
	resourceDirectoryLabelPage
	resourceDirectoryProjectPage
)

// ResourceDirectoryRead owns the compact policy graph and its installed source.
// Data contains policy fields only. Name/Title carry internal occurrence tags;
// Visit and Load always restore the source's real names before returning values.
type ResourceDirectoryRead struct {
	Data                  domain.Bootstrap
	ProjectViewerOnly     bool
	projectAccess         AccessContext
	owner                 *ResourceRead
	nodes                 map[string][]metadataLogicalNode
	indices               map[string]map[int]int
	kind                  string
	workspace             string
	stamp                 copyStamp
	epoch                 string
	borrowed              bool
	documentReader        *sqlTx
	pinned                *sqlTx
	labelPage             bool
	noPortfolioLabelLinks bool // The snapshot's complete catalog has no project or initiative label links.
	labelIssueAccess      *IssueRecordAccess
	labelContentTeams     map[string]bool
	principal             bool
	trusted               bool
	key                   *domain.APIKey
	// captured is set when the source is this read's own capture of a
	// caller's projection: no other read shares its frames.
	captured bool
	// labelKeys holds, per label ordinal, the selection fields the label
	// policy does not carry. The policy pass reads them from the same header,
	// so the label directory selects candidates without a second traversal.
	labelKeys []resourceDirectoryLabelKey
}

// resourceDirectoryLabelKey is one label's selection header beyond its policy
// fields: what the label connection's coarse filter and sort key read.
type resourceDirectoryLabelKey struct {
	ResourceType string
	CreatedAt    time.Time
	ArchivedAt   *time.Time
}

func (r *ResourceDirectoryRead) Close() {
	if r != nil {
		r.Data, r.nodes, r.indices, r.labelKeys = domain.Bootstrap{}, nil, nil, nil
		r.projectAccess = AccessContext{}
		r.labelIssueAccess = nil
		r.owner.Close()
	}
}

// Reserve retains caller-owned selection metadata until Close.
func (r *ResourceDirectoryRead) Reserve(ctx context.Context, size uint64) error {
	if r == nil || r.owner == nil || r.owner.source == nil {
		return errMetadataLogicalClosed
	}
	return r.owner.reserve(ctx, size)
}

// RetainSelection admits one retained page key independently, so a displaced
// winner can release its allowance before the next candidate is visited.
func (r *ResourceDirectoryRead) RetainSelection(ctx context.Context, size uint64) (func(), error) {
	if r == nil || r.owner == nil || r.owner.source == nil {
		return nil, errMetadataLogicalClosed
	}
	return r.owner.retain(ctx, size)
}

// BeginResourceDirectoryRead preserves the public connections' caller-snapshot
// and already-projected handoffs. An owned read recovers mismatched installed
// fields from its policy snapshot.
func (s *SQLiteStore) BeginResourceDirectoryRead(ctx context.Context, workspace, userID string, key *domain.APIKey, kind string, handed *domain.Bootstrap) (_ *ResourceDirectoryRead, err error) {
	return s.beginResourceDirectoryRead(ctx, workspace, userID, key, kind, handed, resourceDirectoryDefault)
}

// BeginAuthorizedProjectConnectionRead accepts a session's collection policy
// only as an eligibility check. The directory still resolves its own principal.
func (s *SQLiteStore) BeginAuthorizedProjectConnectionRead(ctx context.Context, workspace, userID string, access AccessContext) (*ResourceDirectoryRead, error) {
	if workspace == "" || userID == "" {
		return nil, ErrAuthForbidden
	}
	return s.beginResourceDirectoryRead(ctx, workspace, userID, nil, "projects", nil, resourceDirectoryDefault, access)
}

func (r *ResourceDirectoryRead) projectMember(access AccessContext, userID string) bool {
	s, p := r.owner.store, access.policy
	return s.metadataResidency.requireCoverage && s.RecordJournalReady() &&
		r.stamp.revision >= 0 && r.owner.source.Stamp() == r.stamp && !r.owner.source.behind.Load() &&
		access.checkBinding(s) == nil && p.workspace == r.workspace && p.stamp == r.stamp && p.epoch == r.epoch &&
		p.metadata.Workspace.ID == r.stamp.workspaceID && p.metadata.Workspace.URLKey == r.workspace &&
		p.principal == userID && p.key == nil && p.pointContent == nil && p.projectRef == "" &&
		p.metadata.ViewerRole == "member" && p.metadata.Viewer.ID == userID && p.metadata.Viewer.Active &&
		!p.metadata.Viewer.Deleted && !p.metadata.Viewer.App && !isApplicationUserID(userID)
}

// BeginProjectConnectionRead keeps the projection's full policy for issue
// counts when the request has no collection access yet.
func (s *SQLiteStore) BeginProjectConnectionRead(ctx context.Context, workspace, userID string, key *domain.APIKey) (*ResourceDirectoryRead, error) {
	return s.beginResourceDirectoryRead(ctx, workspace, userID, key, "projects", nil, resourceDirectoryProjectPage)
}

// BeginLegacyLabelDirectoryRead uses the same snapshot for labels and policy
// when the installed source has fallen behind. The caller must check the
// credential and Validate before delivering the list.
func (s *SQLiteStore) BeginLegacyLabelDirectoryRead(ctx context.Context, workspace, userID string, key *domain.APIKey, handed *domain.Bootstrap) (*ResourceDirectoryRead, error) {
	return s.beginResourceDirectoryRead(ctx, workspace, userID, key, "labels", handed, resourceDirectoryLabelList)
}

// BeginIssueLabelDirectoryRead defers relationship counts until the connection
// has selected its page. Borrowed and projected inputs keep their own counts.
func (s *SQLiteStore) BeginIssueLabelDirectoryRead(ctx context.Context, workspace, userID string, key *domain.APIKey, handed *domain.Bootstrap) (*ResourceDirectoryRead, error) {
	return s.beginResourceDirectoryRead(ctx, workspace, userID, key, "labels", handed, resourceDirectoryLabelPage)
}

func (s *SQLiteStore) beginResourceDirectoryRead(ctx context.Context, workspace, userID string, key *domain.APIKey, kind string, handed *domain.Bootstrap, mode resourceDirectoryMode, admitted ...AccessContext) (_ *ResourceDirectoryRead, err error) {
	if !s.BoundedMetadataEnabled() {
		return nil, ErrBoundedMetadataCoverage
	}
	if !slices.Contains([]string{"projects", "projectMilestones", "initiatives", "documents", "labels"}, kind) {
		return nil, ErrMetadataRecordQuery
	}
	ctx = context.WithValue(ctx, metadataWorkLeaseKey{}, nil)
	if kind == "documents" && issueRecordSQLSnapshot(ctx) {
		if handed != nil {
			return nil, ErrPeerSnapshotRequired
		}
		page := &ResourceDirectoryRead{nodes: map[string][]metadataLogicalNode{}, kind: kind, workspace: workspace, principal: true, borrowed: true, key: key}
		read, err := s.pinnedDocumentDirectory(ctx, workspace, userID, page)
		if err != nil {
			return nil, err
		}
		page.stamp, page.documentReader = read.stamp, read.pinnedReader
		return page, nil
	}
	r := &ResourceDirectoryRead{owner: &ResourceRead{store: s}, nodes: map[string][]metadataLogicalNode{}, kind: kind, workspace: workspace, principal: userID != "", key: key}
	var original *metadataLogicalSource
	pinned := issueRecordSQLSnapshot(ctx)
	if pinned {
		if handed != nil || kind != "labels" && kind != "initiatives" {
			return nil, ErrPeerSnapshotRequired
		}
		if key != nil && key.Actor == "app" {
			return nil, ErrAuthForbidden
		}
		binding, epoch, err := s.directorySnapshot(ctx, workspace, userID)
		if err != nil {
			return nil, err
		}
		r.pinned, r.stamp, r.epoch = binding.reader, binding.stamp, epoch
	} else {
		installed, found, err := s.BeginInstalledMetadataRead(ctx, workspace)
		if err != nil || !found {
			if err == nil {
				err = ErrAuthForbidden
			}
			return nil, err
		}
		defer installed.Close()
		r.workspace = installed.workspace
		r.owner.source, err = installed.retainSource(ctx, installed.workspace)
		if err != nil {
			return nil, err
		}
		if len(admitted) == 1 && workspace == r.workspace && !installed.pinned && !workspaceReadPinned(ctx) && !r.owner.source.snapshotDerived {
			original = r.owner.source
		}
	}
	defer func() {
		if err != nil {
			r.Close()
		}
	}()
	held, _ := ctx.Value(workspaceReadKey{}).(workspaceRead)
	borrowing := held.database == s.db && held.workspace == r.workspace
	var labelAllowance *resourceReadAllowance
	if kind == "labels" && mode != resourceDirectoryDefault && (!borrowing || pinned) {
		// Recovery needs the lease in its parser context. Never wait for
		// admission while the request already holds a SQL connection.
		var release func()
		if pinned {
			ctx, release, err = s.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
		} else {
			ctx, release, err = s.admitMetadataWork(ctx, 2<<20)
		}
		if err != nil {
			return nil, err
		}
		labelAllowance = &resourceReadAllowance{available: 2 << 20, owners: 1, release: release}
		r.owner.release = append(r.owner.release, func() { labelAllowance.close(0) })
	} else {
		if err = r.owner.reserve(ctx, 2<<20); err != nil {
			return nil, err
		}
	}
	if userID == "" && handed == nil {
		r.trusted = true
		r.owner.allowance = labelAllowance
		if err = r.nativePolicy(ctx); err != nil {
			return nil, err
		}
		r.Data.ViewerRole = "admin"
		return r, ctx.Err()
	}
	tx, borrowed := (*sqlTx)(nil), false
	var finish func()
	var caller *domain.Bootstrap
	labelPage := mode == resourceDirectoryLabelPage
	relationSource, _ := ctx.Value(resourceDirectoryInstalledSourceKey{}).(bool)
	if borrowing {
		tx, borrowed = held.reader, true
		// A request pin carries issue policy only, never the complete
		// directory that internal projection callers can hand off.
		if userID != "" && !relationSource && !pinned {
			caller = &held.metadata
		}
		if tx == nil {
			return nil, ErrMetadataRecordQuery
		}
	} else if kind == "labels" && handed == nil && s.metadataResidency.requireCoverage {
		// Only this reader owns its transaction and can reopen it when
		// the installed generation is catching up to a local commit.
		tx, finish, err = r.beginLabelDirectorySnapshot(ctx)
		if err != nil {
			return nil, err
		}
		defer finish()
	} else {
		if labelPage {
			tx, finish, err = s.beginDirectorySnapshot(ctx)
		} else {
			tx, err = s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
		}
		if err != nil {
			return nil, err
		}
		if finish != nil {
			defer finish()
		} else {
			defer tx.Rollback()
		}
	}
	r.borrowed = borrowed
	snapshot := ctx
	if !pinned {
		snapshot = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: s.db, workspace: r.workspace, reader: tx})
	}
	snapshot = r.owner.metadataOutputContext(snapshot)
	if r.stamp.workspaceID == "" {
		r.stamp, r.epoch, err = s.accessStampAndEpoch(snapshot, r.workspace)
		if err != nil {
			return nil, err
		}
	}
	snapshotLabelList := mode == resourceDirectoryLabelList && (!borrowed || pinned) && r.epoch != ""
	if handed != nil {
		caller = handed
	}
	r.labelPage = labelPage && (!borrowed || pinned) && caller == nil
	if r.labelPage {
		projection := telemetry.Begin(ctx, telemetry.DirectoryProjection)
		defer projection.End()
		if !pinned {
			err = checkDirectorySource(r.owner.source, r.stamp)
		}
		if pinned || r.epoch != "" && errors.Is(err, ErrResourceAccessChanged) {
			err = r.bindLabelDirectorySource(snapshot, tx)
		}
		if err != nil {
			return nil, err
		}
		r.owner.allowance = labelAllowance
		r.Data.Workspace = domain.Workspace{ID: r.stamp.workspaceID, URLKey: r.workspace}
		if err = r.owner.directoryPrincipal(snapshot, &r.Data, userID); err != nil {
			return nil, err
		}
		if finish != nil {
			finish()
		}
		if err = r.owner.directoryTeams(ctx, &r.Data, nil); err != nil {
			return nil, err
		}
		if err = r.policy(ctx); err != nil {
			return nil, err
		}
		r.projectLabelPage(userID)
		return r, ctx.Err()
	}
	if caller != nil {
		if caller.Workspace.ID == "" {
			return nil, ErrAuthForbidden
		}
		candidate := domain.Bootstrap{
			Workspace: caller.Workspace, Viewer: caller.Viewer, ViewerRole: caller.ViewerRole,
			Teams: caller.Teams, TeamSettings: caller.TeamSettings, TeamParents: caller.TeamParents,
			WorkspaceSettings: caller.WorkspaceSettings, Favorites: caller.Favorites,
			TeamMembers: caller.TeamMembers,
			Projects:    caller.Projects, Initiatives: caller.Initiatives, InitiativeRelations: caller.InitiativeRelations,
			Labels: caller.Labels, LabelGroups: caller.LabelGroups,
		}
		if kind == "documents" {
			candidate.Documents = caller.Documents
		}
		captured, captureErr := captureMetadataLogicalSource(snapshot, candidate, r.stamp)
		if captureErr != nil {
			return nil, captureErr
		}
		r.owner.source.Release()
		r.owner.source = captured
		r.captured = true
	} else if r.epoch != "" && userID != "" {
		projection := telemetry.Begin(ctx, telemetry.DirectoryProjection)
		fields := resourceDirectorySnapshotFields
		switch {
		case kind == "documents":
			fields = resourceDocumentDirectorySnapshotFields
		case kind == "projects" && relationSource:
			fields = resourceProjectRelationSnapshotFields
		}
		if snapshotLabelList {
			err = r.bindLabelDirectorySource(snapshot, tx)
		} else if kind == "labels" {
			err = r.owner.bindDirectorySnapshotSource(snapshot, tx, r.workspace, r.stamp, r.epoch, labelDirectorySnapshotFields)
		} else if !borrowed && !relationSource && (kind == "projects" || kind == "projectMilestones") {
			if r.owner.source.Stamp().workspaceID != r.stamp.workspaceID {
				err = ErrAuthForbidden
			} else if kind == "projects" {
				if original != nil && (original.Stamp() != r.stamp || original.behind.Load()) {
					original = nil
				}
				// Derive the installed view when possible, keeping the raw SQL fallback.
				err = r.owner.recoverDirectoryFields(snapshot, tx, r.workspace, r.stamp, fields, directoryProjects)
			} else {
				err = r.owner.recoverDirectorySource(snapshot, tx, r.workspace, r.stamp, fields, false)
			}
		} else {
			// Relations keep installed values until a stale source requires recovery.
			err = r.owner.bindDirectorySnapshotSource(snapshot, tx, r.workspace, r.stamp, r.epoch, fields)
		}
		if errors.Is(err, ErrResourceAccessChanged) {
			projection.EndKind("installed_source_changed")
		} else {
			projection.End()
		}
		if err != nil {
			return nil, err
		}
	}
	r.owner.allowance = labelAllowance
	if err = r.nativePolicy(snapshot); err != nil {
		return nil, err
	}
	document := &DocumentRead{Data: r.Data, owner: r.owner}
	if userID != "" && handed == nil {
		document.Data = r.Data
		if kind == "labels" {
			err = r.projectLabelDirectory(snapshot, userID, snapshotLabelList)
		} else {
			var viewer *DocumentRead
			if original != nil && original == r.owner.source && !r.captured && !borrowed && !relationSource && key == nil &&
				r.Data.Workspace.URLKey == workspace && ctx.Value(collaborationProjectionCaptureKey{}) == nil && r.projectMember(admitted[0], userID) {
				viewer = document
				err = document.documentPrincipalWork(snapshot, r.stamp.workspaceID, userID)
			} else {
				err = document.documentProjectionWork(snapshot, r.stamp.workspaceID, userID)
			}
			if err == nil {
				memoContext, closeMemo := withResourcePolicyMemo(snapshot, r.owner)
				var projection *ResourceDirectoryRead
				generation, epoch, _ := strings.Cut(r.epoch, ":")
				if kind == "projects" && !borrowed && !relationSource && (tx.repeatableRead || tx.dialect == "sqlite") &&
					generation != "" && epoch != "" && r.stamp.workspaceID != "" && r.Data.Workspace.ID == r.stamp.workspaceID {
					projection = r
				}
				var access AccessContext
				r.Data, access, err = s.projectDocumentRecordMetadataWithAccess(memoContext, r.workspace, userID, key, r.Data, projection, tx, viewer)
				if mode == resourceDirectoryProjectPage && !borrowed && r.epoch != "" {
					// The read owns the memo's policy reservation until Close.
					r.projectAccess = access
				} else {
					closeMemo()
				}
			}
		}
		if err != nil {
			return nil, err
		}
		r.Data.IssueCollectionPaged = true
	} else if handed != nil {
		r.Data.ViewerRole = handed.ViewerRole
		document.Data = r.Data
		if err = document.documentNativeField(snapshot, "teamMembers", true); err != nil {
			return nil, err
		}
		r.Data.TeamMembers = document.Data.TeamMembers
		r.Data.IssueCollectionPaged = handed.IssueCollectionPaged
		if userID != "" {
			// The handoff already owns viewer projection. Recheck only the
			// live principal; canonical team policy cannot replace its source.
			if err = document.documentProjectionRows(snapshot,
				[]string{"u.id", "u.email", "u.name", "u.display_name", "u.avatar_url", "u.email_verified_at", "u.active", "u.deleted_at", "m.role", "m.status", "t.team_id", "t.role"},
				`FROM workspace_memberships m JOIN auth_users u ON u.id=m.user_id LEFT JOIN team_memberships t ON t.workspace_id=m.workspace_id AND t.user_id=m.user_id WHERE m.workspace_id=? AND m.user_id=?`,
				r.stamp.workspaceID, userID); err != nil {
				return nil, err
			}
			if _, _, _, err = s.resourceAccessPrincipal(snapshot, r.stamp.workspaceID, userID); err != nil {
				return nil, err
			}
		}
	} else {
		r.Data.ViewerRole = "admin"
	}
	if !borrowed {
		if err = tx.Rollback(); err != nil {
			return nil, err
		}
	}
	if err = r.Validate(ctx); err != nil {
		return nil, err
	}
	return r, nil
}

var resourceDirectoryNativeFields = append([]string{"workspace", "viewer", "favorites", "initiativeRelations"}, documentReadPolicyFields...)
var resourceDirectorySnapshotFields = slices.Concat(resourceDirectoryNativeFields,
	[]string{"states", "projects", "initiatives", "labels", "labelGroups", "projectStatuses", "users"})
var resourceDocumentDirectorySnapshotFields = append(slices.Clone(resourceDirectorySnapshotFields), "documents")
var resourceProjectRelationSnapshotFields = append(slices.Clone(resourceDirectorySnapshotFields), "projectRelations")

func (r *ResourceDirectoryRead) nativePolicy(ctx context.Context) error {
	document := &DocumentRead{owner: r.owner}
	fields := resourceDirectoryNativeFields
	if r.kind == "labels" {
		// Favorites and initiative relations only set favorite flags and
		// initiative parents, neither of which reaches a label.
		fields = labelDirectoryNativeFields
	}
	for _, field := range fields {
		if err := document.documentNativeField(ctx, field, true); err != nil {
			return err
		}
	}
	r.Data = document.Data
	return r.policy(ctx)
}

// These fields form the visibility/reference/count closure. They exclude all
// descriptions, histories, attachments, resource URLs and unrelated settings.
var resourceDirectoryPolicy = map[string][]string{
	"projects":    {"ID", "TeamIDs", "DependencyIDs", "Initiatives", "Customers", "LabelIDs", "Progress", "IssueCount", "ArchivedAt"},
	"initiatives": {"ID", "LeadTeamID", "ContributingTeamIDs", "ProjectIDs", "ParentInitiativeIDs", "LabelIDs", "Favorite"},
	"labels":      {"ID", "Scope", "GroupID", "IssueCount"},
	"labelGroups": {"ID", "Scope"},
	"documents":   {"ID", "SlugID", "TeamIDs", "ProjectIDs", "InheritedTeamIDs", "IssueID", "IssueTeamID", "Permissions", "Favorite", "Restricted"},
}

// resourceDirectoryLabelPolicy narrows the label directory's closure: project
// and initiative visibility plus the label counts they contribute, and each
// label's selection keys. Every other policy field only reaches another
// directory's output.
var resourceDirectoryLabelPolicy = map[string][]string{
	"projects":    {"ID", "TeamIDs", "LabelIDs", "ArchivedAt"},
	"initiatives": {"ID", "LeadTeamID", "ContributingTeamIDs", "ProjectIDs", "LabelIDs"},
	"labels":      {"ID", "Scope", "GroupID", "IssueCount", "ResourceType", "CreatedAt", "ArchivedAt"},
	"labelGroups": {"ID", "Scope"},
}

// resourceDirectoryLabelWindowBytes bounds the records the label policy pass
// reads in one copy; a larger record (a project with a long description) is
// read field by field, skipping the fields the policy does not select.
const resourceDirectoryLabelWindowBytes = 64 << 10

func (r *ResourceDirectoryRead) policy(ctx context.Context) error {
	count, examined := 0, 0
	if r.labelPage {
		stage := telemetry.Begin(ctx, telemetry.DirectoryRows)
		defer func() { stage.EndDirectoryRows(examined) }()
	}
	kinds := []string{"projects", "initiatives", "labels", "labelGroups", "documents"}
	linkedProjects := map[string]bool{}
	if r.kind == "documents" && issueRecordSQLSnapshot(ctx) {
		kinds = []string{"documents"}
	} else if r.labelPage || r.noPortfolioLabelLinks {
		kinds = []string{"labels", "labelGroups"}
	} else if r.kind == "labels" {
		kinds = []string{"initiatives", "projects", "labels", "labelGroups"}
	}
	for _, kind := range kinds {
		if kind == "documents" && r.kind != "documents" {
			continue
		}
		fields := resourceDirectoryPolicy[kind]
		if r.kind == "labels" {
			fields = resourceDirectoryLabelPolicy[kind]
		} else {
			indexed, err := r.indexedPolicy(ctx, kind, fields)
			if err != nil {
				return err
			}
			if indexed >= 0 {
				count += indexed
				continue
			}
		}
		err := r.owner.visitNative(ctx, kind, func(_ int, node metadataLogicalNode) error {
			examined++
			if r.kind == "labels" && (kind == "projects" || kind == "initiatives") {
				needed, err := labelCountContributor(ctx, node, linkedProjects)
				if err != nil || !needed {
					return err
				}
			}
			read := node
			if r.kind == "labels" && node.size <= resourceDirectoryLabelWindowBytes {
				// A header reads every field's frame header twice: from one
				// copy of a small record instead of one cache lookup each.
				// The window is dropped with this visit; nodes keep none.
				read = node.windowed()
			}
			value, err := (&DocumentDirectoryRead{owner: r.owner}).decodeHeader(ctx, read, fields, r.kind != "labels")
			if err != nil {
				return err
			}
			if err := r.owner.reserve(ctx, 512); err != nil {
				return err
			}
			index := len(r.nodes[kind])
			r.nodes[kind] = append(r.nodes[kind], node)
			count++
			tag := strconv.Itoa(index)
			switch kind {
			case "projects":
				item := value.Interface().(domain.Project)
				item.Name = tag
				r.Data.Projects = append(r.Data.Projects, item)
			case "initiatives":
				item := value.Interface().(domain.Initiative)
				if r.kind == "labels" {
					for _, id := range item.ProjectIDs {
						linkedProjects[id] = true
					}
				}
				item.Name = tag
				r.Data.Initiatives = append(r.Data.Initiatives, item)
			case "labels":
				item := value.Interface().(domain.IssueLabel)
				item.Name = tag
				if r.kind == "labels" {
					// Keep the projection's input to the policy fields.
					if err := r.owner.reserve(ctx, uint64(len(item.ResourceType))*8+128); err != nil {
						return err
					}
					r.labelKeys = append(r.labelKeys, resourceDirectoryLabelKey{ResourceType: item.ResourceType, CreatedAt: item.CreatedAt, ArchivedAt: item.ArchivedAt})
					item.ResourceType, item.CreatedAt, item.ArchivedAt = "", time.Time{}, nil
				}
				r.Data.Labels = append(r.Data.Labels, item)
			case "labelGroups":
				r.Data.LabelGroups = append(r.Data.LabelGroups, value.Interface().(domain.LabelGroup))
			case "documents":
				item := value.Interface().(domain.Document)
				// Only the creator's ID participates in document policy.
				creator, err := r.creatorID(ctx, node)
				if err != nil {
					return err
				}
				item.Creator.ID, item.Title = creator, tag
				r.Data.Documents = append(r.Data.Documents, item)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return r.owner.reserve(ctx, uint64(count)*256+4096)
}

// resourcePolicyIndex is the policy pass over one collection frame: every
// record's node and policy header in frame order, with the tags policy sets.
// The frame's bytes never change while the index exists (directoryIndexFor),
// so every directory read of that frame shares it instead of reading each
// record's header from the spool again; a read copies the headers it keeps.
type resourcePolicyIndex struct {
	nodes  []metadataLogicalNode
	values reflect.Value
	// bytes is what one read's copy of the headers and nodes holds.
	bytes uint64
}

var resourcePolicyIndexBuilds, resourcePolicyIndexReads atomic.Int64

// resourcePolicyIndexOff makes directory reads read every header themselves
// (tests compare that against the indexed reads).
var resourcePolicyIndexOff atomic.Bool

// ResourcePolicyIndexStats reports the directory policy indexes built and the
// directory reads they served.
func ResourcePolicyIndexStats() (builds, reads int64) {
	return resourcePolicyIndexBuilds.Load(), resourcePolicyIndexReads.Load()
}

// indexedPolicy appends kind's policy headers and nodes from the frame's
// shared index and reports how many it appended, or -1 when the frame has no
// index (a generic frame, or the process's index budget is in use) and the
// caller reads the headers itself.
func (r *ResourceDirectoryRead) indexedPolicy(ctx context.Context, kind string, fields []string) (int, error) {
	field, _, _ := metadataLogicalField(kind)
	frame := r.owner.source.fields[field]
	if r.captured || resourcePolicyIndexOff.Load() || frame.source == nil || frame.blocked || frame.generic || frame.typ == nil || frame.typ.Kind() != reflect.Slice {
		return -1, nil
	}
	index, err := directoryIndexForUse(ctx, r.owner, kind, "policy:"+strings.Join(fields, ","), func(reserve func(int64) error) (*resourcePolicyIndex, error) {
		return r.buildPolicyIndex(ctx, kind, frame.typ, fields, reserve)
	})
	if errors.Is(err, errDirectoryIndexFull) {
		return -1, nil
	}
	if err != nil {
		return 0, err
	}
	if err := r.owner.reserve(ctx, index.bytes); err != nil {
		return 0, err
	}
	resourcePolicyIndexReads.Add(1)
	r.nodes[kind] = append(r.nodes[kind], index.nodes...)
	values := cloneSnapshotValue(index.values)
	switch kind {
	case "projects":
		r.Data.Projects = append(r.Data.Projects, values.Interface().([]domain.Project)...)
	case "initiatives":
		r.Data.Initiatives = append(r.Data.Initiatives, values.Interface().([]domain.Initiative)...)
	case "labels":
		r.Data.Labels = append(r.Data.Labels, values.Interface().([]domain.IssueLabel)...)
	case "labelGroups":
		r.Data.LabelGroups = append(r.Data.LabelGroups, values.Interface().([]domain.LabelGroup)...)
	case "documents":
		r.Data.Documents = append(r.Data.Documents, values.Interface().([]domain.Document)...)
	}
	return len(index.nodes), nil
}

// buildPolicyIndex reads every header of kind once, as policy does, charging
// the index to the process's directory index budget. Each header's decode
// allowance is released once the index holds its copy.
func (r *ResourceDirectoryRead) buildPolicyIndex(ctx context.Context, kind string, typ reflect.Type, fields []string, reserve func(int64) error) (*resourcePolicyIndex, error) {
	scratch := &ResourceRead{store: r.owner.store, allowance: r.owner.allowance}
	defer scratch.Close()
	headers := &DocumentDirectoryRead{owner: scratch}
	index := &resourcePolicyIndex{values: reflect.MakeSlice(typ, 0, 0), bytes: 4096}
	element := uint64(typ.Elem().Size()) + uint64(reflect.TypeFor[metadataLogicalNode]().Size())
	err := r.owner.visitNative(ctx, kind, func(_ int, node metadataLogicalNode) error {
		defer func() {
			for _, release := range scratch.release {
				release()
			}
			clear(scratch.release)
			scratch.release = scratch.release[:0]
		}()
		value, err := headers.header(ctx, node, fields)
		if err != nil {
			return err
		}
		tag := strconv.Itoa(len(index.nodes))
		switch kind {
		case "projects", "initiatives", "labels":
			value.FieldByName("Name").SetString(tag)
		case "documents":
			// Only the creator's ID participates in document policy.
			creator, err := creatorIDOf(ctx, headers, node)
			if err != nil {
				return err
			}
			item := value.Addr().Interface().(*domain.Document)
			item.Creator.ID, item.Title = creator, tag
		}
		bytes := element + uint64(decodedValueBytes(value))
		if err := reserve(int64(bytes)); err != nil {
			return err
		}
		// A read keeps a copy of the header and its node (policy's 512).
		index.bytes += bytes + 512
		index.nodes = append(index.nodes, node)
		index.values = reflect.Append(index.values, value)
		return nil
	})
	if err != nil {
		return nil, err
	}
	resourcePolicyIndexBuilds.Add(1)
	return index, nil
}

func (r *ResourceDirectoryRead) creatorID(ctx context.Context, node metadataLogicalNode) (string, error) {
	return creatorIDOf(ctx, &DocumentDirectoryRead{owner: r.owner}, node)
}

func creatorIDOf(ctx context.Context, headers *DocumentDirectoryRead, node metadataLogicalNode) (string, error) {
	id := ""
	err := node.Children(ctx, func(key reflect.Value, child metadataLogicalNode) error {
		if key.String() != "Creator" {
			return nil
		}
		value, err := headers.header(ctx, child, []string{"ID"})
		if err == nil {
			id = value.Interface().(domain.User).ID
		}
		return err
	})
	return id, err
}

func (r *ResourceDirectoryRead) Validate(ctx context.Context) error {
	if r == nil || r.owner == nil || r.owner.source == nil {
		return errMetadataLogicalClosed
	}
	if r.pinned != nil {
		binding, _ := ctx.Value(issueRecordSQLSnapshotKey{}).(issueReadBinding)
		held, _ := ctx.Value(workspaceReadKey{}).(workspaceRead)
		if binding.reader != r.pinned || binding.workspace != r.workspace || binding.stamp != r.stamp || !binding.matches(r.owner.store, held) {
			return ErrPeerSnapshotRequired
		}
		// All rows belong to the request snapshot. The HTTP caller checks
		// the live epoch and credentials after closing that transaction.
		return ctx.Err()
	}
	if r.trusted {
		return ctx.Err()
	}
	defer telemetry.Begin(ctx, telemetry.DirectoryAuthority).End()
	return (&DocumentDirectoryRead{owner: r.owner, workspace: r.workspace, stamp: r.stamp, epoch: r.epoch, borrowed: r.borrowed, principal: r.principal, pinnedReader: r.documentReader}).Validate(ctx)
}

func (r *ResourceDirectoryRead) ConfirmProjectAccess(ctx context.Context) (AccessContext, bool, error) {
	return r.owner.store.ConfirmAccess(ctx, r.projectAccess)
}

// CountProjectIssues overlays only the winning occurrences. The directory
// may have removed private teams, so use the original collection policy.
func (r *ResourceDirectoryRead) CountProjectIssues(ctx context.Context, access AccessContext, tokens []ResourceDirectoryToken) error {
	if r.kind != "projects" || access.checkBinding(r.owner.store) != nil ||
		access.WorkspaceID != r.stamp.workspaceID || access.PrincipalID != r.Data.Viewer.ID || !access.MatchesCredential(r.key) {
		return ErrAuthForbidden
	}
	if r.epoch != "" && access.AuthzEpoch != r.epoch || r.epoch == "" && access.policy.stamp != r.stamp {
		return ErrAccessPolicyMoved
	}
	if err := r.Reserve(ctx, uint64(len(tokens))*uint64(reflect.TypeFor[domain.Project]().Size())); err != nil {
		return err
	}
	projects := make([]domain.Project, len(tokens))
	for i, token := range tokens {
		at, ok := r.indices["projects"][token.Ordinal]
		if !ok {
			return ErrMetadataRecordQuery
		}
		projects[i].ID = r.Data.Projects[at].ID
	}
	if err := r.owner.store.CountProjectPage(ctx, access, projects); err != nil {
		return err
	}
	for i, token := range tokens {
		r.Data.Projects[r.indices["projects"][token.Ordinal]].IssueCount = projects[i].IssueCount
	}
	return nil
}

// ResourceDirectoryValue owns a filter header or a complete connection node.
// Milestone visits also include one parent-only value (Child == -1), including
// parents with no milestones, for the legacy last-wins project-name relation.
type ResourceDirectoryValue struct {
	Token      ResourceDirectoryToken
	Project    domain.Project
	Initiative domain.Initiative
	Label      domain.IssueLabel
	Document   domain.Document
	Milestone  domain.ProjectMilestone
	owner      *ResourceRead
}

type resourceDirectoryIDs struct {
	target *[]string
	source []string
}

func (v *ResourceDirectoryValue) Close() {
	if v != nil {
		v.Project, v.Initiative, v.Label, v.Document, v.Milestone = domain.Project{}, domain.Initiative{}, domain.IssueLabel{}, domain.Document{}, domain.ProjectMilestone{}
		v.owner.Close()
	}
}

var resourceDirectoryHeaders = map[string][]string{
	"projects":    {"ID", "Name", "SlugID", "Health", "Priority", "Status", "Lead", "TeamIDs", "LabelIDs", "MemberIDs", "Initiatives", "StartDate", "TargetDate", "CreatedAt", "UpdatedAt", "ArchivedAt"},
	"initiatives": {"ID", "Name", "SlugID", "Status", "Health", "Owner", "Creator", "TargetDate", "ProjectIDs", "ParentInitiativeIDs", "CreatedAt", "UpdatedAt"},
	"labels":      {"ID", "Name", "Color", "Scope", "GroupID", "ResourceType", "CreatedAt", "ArchivedAt"},
	"documents":   {"ID", "Title", "Icon", "SlugID", "PreviousSlugIDs", "SearchSnippet", "MatchedTerms", "Creator", "TeamIDs", "ProjectIDs", "IssueID", "IssueTeamID", "InheritedTeamIDs", "Permissions", "Restricted", "CreatedAt", "UpdatedAt", "UpdatedBy", "ArchivedAt"},
	"milestones":  {"ID", "ProjectID", "Name", "TargetDate", "CreatedAt", "UpdatedAt"},
}

func directoryOutputFields(typ reflect.Type, excluded ...string) []string {
	fields := make([]string, 0, typ.NumField())
	for index := 0; index < typ.NumField(); index++ {
		name := typ.Field(index).Name
		if !slices.Contains(excluded, name) {
			fields = append(fields, name)
		}
	}
	return fields
}

func (r *ResourceDirectoryRead) ordinal(kind, tag, id string) (int, error) {
	index, err := strconv.Atoi(tag)
	if err != nil || index < 0 || index >= len(r.nodes[kind]) {
		return 0, ErrMetadataRecordQuery
	}
	return index, nil
}

// Complete all credential filtering before the first Visit/Load. Indexing the
// surviving ordinal tags then avoids rescanning the policy graph per candidate.
func (r *ResourceDirectoryRead) prepare() error {
	if r.indices != nil {
		return nil
	}
	r.indices = map[string]map[int]int{}
	for _, kind := range []string{"projects", "initiatives", "labels", "documents"} {
		r.indices[kind] = map[int]int{}
	}
	put := func(kind, tag, id string, index int) error {
		ordinal, err := r.ordinal(kind, tag, id)
		if err == nil {
			r.indices[kind][ordinal] = index
		}
		return err
	}
	// A pinned document page uses project headers only to scope links.
	if r.documentReader == nil {
		for index, item := range r.Data.Projects {
			if err := put("projects", item.Name, item.ID, index); err != nil {
				return err
			}
		}
	}
	for index, item := range r.Data.Initiatives {
		if err := put("initiatives", item.Name, item.ID, index); err != nil {
			return err
		}
	}
	for index, item := range r.Data.Labels {
		if err := put("labels", item.Name, item.ID, index); err != nil {
			return err
		}
	}
	for index, item := range r.Data.Documents {
		if err := put("documents", item.Title, item.ID, index); err != nil {
			return err
		}
	}
	return nil
}

// Visit releases each header immediately after the typed callback returns.
func (r *ResourceDirectoryRead) Visit(ctx context.Context, visit func(*ResourceDirectoryValue) error) error {
	return r.visit(ctx, nil, visit)
}

// VisitSearchDocuments loads headers only for indexed candidates that also
// appear in the directory's authorized projection.
func (r *ResourceDirectoryRead) VisitSearchDocuments(ctx context.Context, ids []string, visit func(*ResourceDirectoryValue) error) error {
	if r.kind != "documents" {
		return ErrMetadataRecordQuery
	}
	if err := r.Reserve(ctx, uint64(len(ids))*64); err != nil {
		return err
	}
	candidates := make(map[string]bool, len(ids))
	for _, id := range ids {
		candidates[id] = true
	}
	return r.visit(ctx, candidates, visit)
}

func (r *ResourceDirectoryRead) visit(ctx context.Context, candidates map[string]bool, visit func(*ResourceDirectoryValue) error) error {
	accept := func(tag, id string) error {
		kind := r.kind
		if kind == "projectMilestones" {
			kind = "projects"
		}
		ordinal, err := r.ordinal(kind, tag, id)
		if err != nil {
			return err
		}
		token := ResourceDirectoryToken{Ordinal: ordinal, Child: -1}
		value, err := r.load(ctx, token, false)
		if err != nil {
			return err
		}
		defer value.Close()
		err = visit(value)
		if err != nil || r.kind != "projectMilestones" {
			return err
		}
		return r.nodes[kind][ordinal].Children(ctx, func(key reflect.Value, child metadataLogicalNode) error {
			if key.String() != "Milestones" {
				return nil
			}
			return r.owner.nativeArray(ctx, child, func(index int, node metadataLogicalNode) error {
				milestone := &ResourceDirectoryValue{Token: ResourceDirectoryToken{Ordinal: ordinal, Child: index}, Project: value.Project, owner: &ResourceRead{store: r.owner.store}}
				defer milestone.Close()
				header, err := (&DocumentDirectoryRead{owner: milestone.owner}).header(ctx, node, resourceDirectoryHeaders["milestones"])
				if err != nil {
					return err
				}
				milestone.Milestone = header.Interface().(domain.ProjectMilestone)
				return visit(milestone)
			})
		})
	}
	switch r.kind {
	case "projects", "projectMilestones":
		for _, item := range r.Data.Projects {
			if err := accept(item.Name, item.ID); err != nil {
				return err
			}
		}
	case "initiatives":
		for _, item := range r.Data.Initiatives {
			if err := accept(item.Name, item.ID); err != nil {
				return err
			}
		}
	case "labels":
		for _, item := range r.Data.Labels {
			if err := accept(item.Name, item.ID); err != nil {
				return err
			}
		}
	case "documents":
		for _, item := range r.Data.Documents {
			if candidates != nil && !candidates[item.ID] {
				continue
			}
			if err := accept(item.Title, item.ID); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

// Load admits only fields present in the public connection output. In
// particular project and milestone histories never enter an output allocation.
func (r *ResourceDirectoryRead) Load(ctx context.Context, token ResourceDirectoryToken) (*ResourceDirectoryValue, error) {
	if err := r.Validate(ctx); err != nil {
		return nil, err
	}
	return r.load(ctx, token, true)
}

func (r *ResourceDirectoryRead) LoadHeader(ctx context.Context, token ResourceDirectoryToken) (*ResourceDirectoryValue, error) {
	return r.load(ctx, token, false)
}

// LoadPageItem is Load without its per-item authority check. The caller
// validates the pinned label source before delivering the complete result.
func (r *ResourceDirectoryRead) LoadPageItem(ctx context.Context, token ResourceDirectoryToken) (*ResourceDirectoryValue, error) {
	if r == nil || r.kind != "labels" {
		return nil, ErrMetadataRecordQuery
	}
	return r.load(ctx, token, true)
}

// VisitLabelKeys visits the authorized labels in Visit's order with the
// fields Visit's label headers carry except Name and Color, which stay
// empty: ID, Scope, ResourceType, CreatedAt and ArchivedAt from the policy
// pass's header, GroupID and IssueCount from the projection. It reads no
// source bytes; a caller that needs Name or Color loads that candidate's
// header (LoadHeader).
func (r *ResourceDirectoryRead) VisitLabelKeys(ctx context.Context, visit func(*ResourceDirectoryValue) error) error {
	if r == nil || r.owner == nil || r.owner.source == nil {
		return errMetadataLogicalClosed
	}
	if r.kind != "labels" || len(r.labelKeys) != len(r.nodes["labels"]) {
		return ErrMetadataRecordQuery
	}
	if err := r.prepare(); err != nil {
		return err
	}
	for _, item := range r.Data.Labels {
		if err := ctx.Err(); err != nil {
			return err
		}
		ordinal, err := r.ordinal("labels", item.Name, item.ID)
		if err != nil {
			return err
		}
		keys := r.labelKeys[ordinal]
		value := &ResourceDirectoryValue{Token: ResourceDirectoryToken{Ordinal: ordinal, Child: -1}, Label: domain.IssueLabel{
			ID: item.ID, Scope: item.Scope, GroupID: item.GroupID, IssueCount: item.IssueCount,
			ResourceType: keys.ResourceType, CreatedAt: keys.CreatedAt, ArchivedAt: keys.ArchivedAt,
		}}
		err = visit(value)
		value.Label = domain.IssueLabel{}
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}

// SearchDocument loads one candidate body under an independent owner, leaving
// its stripped histories and attachments unread during ranking.
func (r *ResourceDirectoryRead) SearchDocument(ctx context.Context, token ResourceDirectoryToken) (*ResourceDirectoryValue, error) {
	if r.kind != "documents" {
		return nil, ErrMetadataRecordQuery
	}
	value, err := r.load(ctx, token, false)
	if err != nil {
		return nil, err
	}
	err = r.nodes["documents"][token.Ordinal].Children(ctx, func(key reflect.Value, child metadataLogicalNode) error {
		if key.String() != "Content" {
			return nil
		}
		if child.cost > (uint64(metadataWorkBytes())-(128<<10))/32 {
			return ErrMetadataWorkBudget
		}
		if err := value.owner.reserve(ctx, child.cost*32+128<<10); err != nil {
			return err
		}
		body, err := value.owner.node(ctx, child, true)
		if err == nil {
			value.Document.Content = body.String()
		}
		return err
	})
	if err != nil {
		value.Close()
		return nil, err
	}
	return value, nil
}

// resourceDirectoryLoads counts the records directory reads load from their
// sources after the policy pass (headers and output nodes).
var resourceDirectoryLoads atomic.Int64

// ResourceDirectoryLoadsForTesting reports how many records directory reads
// have loaded from their sources after their policy pass.
func ResourceDirectoryLoadsForTesting() int64 {
	if !testing.Testing() {
		return 0
	}
	return resourceDirectoryLoads.Load()
}

func (r *ResourceDirectoryRead) load(ctx context.Context, token ResourceDirectoryToken, output bool) (_ *ResourceDirectoryValue, err error) {
	if r == nil || r.owner == nil || r.owner.source == nil {
		return nil, errMetadataLogicalClosed
	}
	resourceDirectoryLoads.Add(1)
	kind := r.kind
	if kind == "projectMilestones" {
		kind = "projects"
	}
	if token.Ordinal < 0 || token.Ordinal >= len(r.nodes[kind]) {
		return nil, ErrMetadataRecordQuery
	}
	if err := r.prepare(); err != nil {
		return nil, err
	}
	coreIndex, allowed := r.indices[kind][token.Ordinal]
	if !allowed {
		return nil, errors.Join(ErrAuthForbidden, ErrMetadataRecordQuery)
	}
	v := &ResourceDirectoryValue{Token: token, owner: &ResourceRead{store: r.owner.store, allowance: r.owner.allowance}}
	defer func() {
		if err != nil {
			v.Close()
		}
	}()
	header := &DocumentDirectoryRead{owner: v.owner}
	node := r.nodes[kind][token.Ordinal]
	fields := resourceDirectoryHeaders[kind]
	if output {
		switch kind {
		case "projects":
			fields = directoryOutputFields(reflect.TypeFor[domain.Project](), append(slices.Clone(legacyProgressHistoryFields), "Comments", "CommentAttachments", "DescriptionRevisions", "Milestones")...)
		case "initiatives":
			fields = directoryOutputFields(reflect.TypeFor[domain.Initiative](), "Comments", "DescriptionHistory")
		case "labels":
			fields = directoryOutputFields(reflect.TypeFor[domain.IssueLabel]())
		case "documents":
			fields = directoryOutputFields(reflect.TypeFor[domain.Document](), "ContentState", "ContentData", "Revisions", "Permissions")
		}
	}
	if r.kind == "projectMilestones" {
		fields = []string{"ID", "Name", "SlugID", "ArchivedAt"}
	}
	if !output {
		fields = slices.DeleteFunc(slices.Clone(fields), func(name string) bool {
			return name == "Creator" || name == "Lead" || name == "Owner"
		})
	}
	value, err := header.header(ctx, node, fields)
	if err != nil {
		return nil, err
	}
	overlays := []resourceDirectoryIDs{}
	switch kind {
	case "projects":
		v.Project = value.Interface().(domain.Project)
		core := r.Data.Projects[coreIndex]
		if r.kind != "projectMilestones" {
			overlays = append(overlays, resourceDirectoryIDs{&v.Project.TeamIDs, core.TeamIDs}, resourceDirectoryIDs{&v.Project.Initiatives, core.Initiatives}, resourceDirectoryIDs{&v.Project.LabelIDs, core.LabelIDs})
			if output {
				overlays = append(overlays, resourceDirectoryIDs{&v.Project.DependencyIDs, core.DependencyIDs}, resourceDirectoryIDs{&v.Project.Customers, core.Customers})
			}
			v.Project.Progress, v.Project.IssueCount = core.Progress, core.IssueCount
		}
		if output && r.kind == "projects" {
			err = node.Children(ctx, func(key reflect.Value, child metadataLogicalNode) error {
				if key.String() != "Milestones" {
					return nil
				}
				// Preserve nil versus a native empty milestone slice.
				cursor := metadataLogicalCursor{child, child.offset + 16, ctx}
				var present [1]byte
				if err := cursor.read(present[:]); err != nil {
					return err
				}
				if present[0] != 0 {
					v.Project.Milestones = []domain.ProjectMilestone{}
				}
				return v.owner.nativeArray(ctx, child, func(_ int, milestone metadataLogicalNode) error {
					item, err := header.header(ctx, milestone, directoryOutputFields(reflect.TypeFor[domain.ProjectMilestone](), "DescriptionRevisions"))
					if err == nil {
						v.Project.Milestones = append(v.Project.Milestones, item.Interface().(domain.ProjectMilestone))
					}
					return err
				})
			})
		}
		if r.kind == "projectMilestones" && token.Child >= 0 {
			found := false
			err = node.Children(ctx, func(key reflect.Value, child metadataLogicalNode) error {
				if key.String() != "Milestones" {
					return nil
				}
				return v.owner.nativeArray(ctx, child, func(index int, milestone metadataLogicalNode) error {
					if index != token.Child {
						return nil
					}
					found = true
					fields := resourceDirectoryHeaders["milestones"]
					if output {
						fields = directoryOutputFields(reflect.TypeFor[domain.ProjectMilestone](), "DescriptionRevisions")
					}
					item, err := header.header(ctx, milestone, fields)
					if err == nil {
						v.Milestone = item.Interface().(domain.ProjectMilestone)
					}
					return err
				})
			})
			if err == nil && !found {
				err = ErrMetadataRecordQuery
			}
		}
	case "initiatives":
		v.Initiative = value.Interface().(domain.Initiative)
		core := r.Data.Initiatives[coreIndex]
		v.Initiative.LeadTeamID, v.Initiative.Favorite = core.LeadTeamID, core.Favorite
		overlays = append(overlays, resourceDirectoryIDs{&v.Initiative.ProjectIDs, core.ProjectIDs}, resourceDirectoryIDs{&v.Initiative.ParentInitiativeIDs, core.ParentInitiativeIDs})
		if output {
			overlays = append(overlays, resourceDirectoryIDs{&v.Initiative.ContributingTeamIDs, core.ContributingTeamIDs}, resourceDirectoryIDs{&v.Initiative.LabelIDs, core.LabelIDs})
		}
	case "labels":
		v.Label = value.Interface().(domain.IssueLabel)
		core := r.Data.Labels[coreIndex]
		v.Label.GroupID, v.Label.IssueCount = core.GroupID, core.IssueCount
	case "documents":
		v.Document = value.Interface().(domain.Document)
		core := r.Data.Documents[coreIndex]
		v.Document.ProjectedRole = core.ProjectedRole
		overlays = append(overlays, resourceDirectoryIDs{&v.Document.TeamIDs, core.TeamIDs}, resourceDirectoryIDs{&v.Document.InheritedTeamIDs, core.InheritedTeamIDs}, resourceDirectoryIDs{&v.Document.ProjectIDs, core.ProjectIDs})
		v.Document.IssueID, v.Document.IssueTeamID, v.Document.Favorite = core.IssueID, core.IssueTeamID, core.Favorite
		if !output {
			v.Document.Permissions = slices.Clone(core.Permissions)
		}
	}
	if err != nil {
		return nil, err
	}
	if output && r.principal {
		if err := r.filterDocumentLinks(ctx, v); err != nil {
			return nil, err
		}
	}
	for _, overlay := range overlays {
		if err := v.copyIDs(ctx, overlay.target, overlay.source); err != nil {
			return nil, err
		}
	}
	if !output {
		if err := v.filterActors(ctx, node, kind); err != nil {
			return nil, err
		}
	}
	if r.key != nil && (r.key.TeamRestriction == "selected" || r.key.TeamRestriction == "" && len(r.key.TeamIDs) > 0) {
		allowedTeam := func(id string) bool { return slices.Contains(r.key.TeamIDs, id) }
		for _, user := range []*domain.User{v.Project.Creator, v.Project.Lead, v.Initiative.Owner, &v.Initiative.Creator, &v.Document.Creator} {
			if user != nil {
				RedactUserTeams(user, allowedTeam)
			}
		}
		for index := range v.Project.Resources {
			v.Project.Resources[index].PinnedTeamIDs = slices.DeleteFunc(v.Project.Resources[index].PinnedTeamIDs, func(id string) bool { return !allowedTeam(id) })
		}
	}
	return v, ctx.Err()
}

func (r *ResourceDirectoryRead) filterDocumentLinks(ctx context.Context, value *ResourceDirectoryValue) error {
	var data domain.Bootstrap
	switch r.kind {
	case "projects":
		if !slices.ContainsFunc(value.Project.Resources, func(item domain.ProjectResource) bool { return item.Type == "document" }) {
			return nil
		}
		data.Projects = []domain.Project{value.Project}
	case "initiatives":
		if !slices.ContainsFunc(value.Initiative.Resources, func(item domain.InitiativeResource) bool { return item.Type == "document" }) {
			return nil
		}
		data.Initiatives = []domain.Initiative{value.Initiative}
	default:
		return nil
	}
	ctx, closeMemo := withResourcePolicyMemo(ctx, r.owner)
	defer closeMemo()
	access, err := r.owner.store.ResolveAccess(ctx, r.workspace, r.Data.Viewer.ID, r.key)
	if err != nil {
		return err
	}
	if err := value.owner.filterRestrictedDocumentLinks(ctx, access.policy, &data, nil); err != nil {
		return err
	}
	if r.kind == "projects" {
		value.Project.Resources = data.Projects[0].Resources
	} else {
		value.Initiative.Resources = data.Initiatives[0].Resources
	}
	return nil
}

func (v *ResourceDirectoryValue) copyIDs(ctx context.Context, target *[]string, source []string) error {
	size := uint64(len(source))*32 + 256
	if size > uint64(metadataWorkBytes()) {
		return ErrMetadataWorkBudget
	}
	for _, id := range source {
		if uint64(len(id)) > (uint64(metadataWorkBytes())-size)/8 {
			return ErrMetadataWorkBudget
		}
		size += uint64(len(id)) * 8
	}
	if err := v.owner.reserve(ctx, size); err != nil {
		return err
	}
	if source == nil {
		*target = nil
		return nil
	}
	result := make([]string, len(source))
	for index, id := range source {
		result[index] = strings.Clone(id)
	}
	*target = result
	return nil
}

func (v *ResourceDirectoryValue) filterActors(ctx context.Context, node metadataLogicalNode, kind string) error {
	return node.Children(ctx, func(key reflect.Value, child metadataLogicalNode) error {
		name := key.String()
		if !(kind == "projects" && name == "Lead" || kind == "initiatives" && (name == "Creator" || name == "Owner") || kind == "documents" && name == "Creator") {
			return nil
		}
		var actor *domain.User
		load := func(record metadataLogicalNode) error {
			value, err := (&DocumentDirectoryRead{owner: v.owner}).header(ctx, record, []string{"ID", "Name", "DisplayName", "Email"})
			if err == nil {
				user := value.Interface().(domain.User)
				actor = &user
			}
			return err
		}
		var err error
		if child.typ.Kind() == reflect.Pointer {
			err = child.Children(ctx, func(_ reflect.Value, record metadataLogicalNode) error { return load(record) })
		} else {
			err = load(child)
		}
		if err != nil {
			return err
		}
		switch {
		case kind == "projects":
			v.Project.Lead = actor
		case kind == "initiatives" && name == "Owner":
			v.Initiative.Owner = actor
		case kind == "initiatives" && actor != nil:
			v.Initiative.Creator = *actor
		case kind == "documents" && actor != nil:
			v.Document.Creator = *actor
		}
		return nil
	})
}
