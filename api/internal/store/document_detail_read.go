package store

import (
	"context"
	"errors"
	"reflect"
	"slices"

	"flow/api/internal/domain"
)

// BeginDocumentDetailRead selects the document and its viewer policy from one
// generation. Full detail and history summaries share this read.
func (s *SQLiteStore) BeginDocumentDetailRead(ctx context.Context, workspace, userID string, key *domain.APIKey, request DocumentReadRequest) (*DocumentRead, error) {
	if !s.BoundedMetadataEnabled() {
		return nil, ErrBoundedMetadataCoverage
	}
	if !s.RecordJournalReady() {
		return nil, ErrRecordJournalUnavailable
	}
	if issueRecordSQLSnapshot(ctx) {
		// Validate the binding before even the first SQL query. In particular,
		// never recover through a different transaction on the same database.
		binding, epoch, err := s.directorySnapshot(ctx, workspace, userID)
		if err != nil {
			return nil, err
		}
		owner := &ResourceRead{store: s}
		read := &DocumentRead{owner: owner, workspace: workspace, stamp: binding.stamp, epoch: epoch, origin: DocumentReadCaller}
		handedOff := false
		defer func() {
			if !handedOff {
				read.Close()
			}
		}()
		ctx = context.WithValue(ctx, metadataWorkLeaseKey{}, nil)
		if err = owner.reserve(ctx, 64<<10); err == nil {
			err = read.selectDocumentSnapshot(ctx, binding.reader, workspace, userID, key, request)
		}
		if err != nil {
			return nil, err
		}
		handedOff = true
		// The HTTP caller owns the transaction and live delivery check.
		return read, nil
	}
	if workspace == "" {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	ctx = context.WithValue(ctx, metadataWorkLeaseKey{}, nil)
	stamp, epoch, err := s.accessStampAndEpoch(ctx, workspace)
	if err != nil {
		return nil, err
	}
	for attempt := 1; ; attempt++ {
		read, err := s.beginDocumentDetailRead(ctx, workspace, userID, key, request, stamp, epoch, attempt)
		if !errors.Is(err, ErrResourceAccessChanged) || errors.Is(err, ErrAuthForbidden) || attempt == 3 {
			return read, err
		}
		if snapshot, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && snapshot.database == s.db {
			return nil, err
		}
		current, currentEpoch, err := s.accessStampAndEpoch(ctx, workspace)
		if err != nil {
			return nil, err
		}
		if current.workspaceID != stamp.workspaceID {
			return nil, ErrAuthForbidden
		}
		// SQL can get ahead of the installed generation, even on a usage
		// write that leaves access alone. Select again under live policy.
		if err := s.refreshDocumentDetailCopy(ctx, workspace, current); err != nil {
			return nil, err
		}
		// The HTTP response still filters with the request's original key.
		if key != nil && currentEpoch != epoch {
			if request.RecheckCredential == nil {
				return nil, ErrAuthForbidden
			}
			checked, err := request.RecheckCredential(ctx)
			if err != nil {
				return nil, err
			}
			if !reflect.DeepEqual(resourceAccessCredential(key), resourceAccessCredential(checked)) {
				return nil, ErrAuthForbidden
			}
		}
		stamp, epoch = current, currentEpoch
	}
}

func (s *SQLiteStore) refreshDocumentDetailCopy(ctx context.Context, workspace string, wanted copyStamp) error {
	current := func() bool {
		r := s.metadataResidency
		r.mu.Lock()
		defer r.mu.Unlock()
		source := r.logical[workspace]
		if source == nil || source.behind.Load() {
			return false
		}
		stamp := source.Stamp()
		return stamp.workspaceID == wanted.workspaceID && stamp.revision >= wanted.revision
	}
	// Cover the entire reload, including journal repair and the fallback
	// loader. Serializing just delta preparation still lets fallbacks pile up.
	for range fullMutationAttempts {
		if current() {
			return nil
		}
		shared, err := s.awaitWorkspaceReload(ctx, "\x00bounded\x00"+workspace, func() error {
			if current() {
				return nil
			}
			return s.ReloadWorkspace(ctx, workspace)
		})
		if shared && ctx.Err() == nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			continue
		}
		if err != nil || !shared || current() {
			return err
		}
	}
	return ErrResourceAccessChanged
}

func (s *SQLiteStore) beginDocumentDetailRead(ctx context.Context, workspace, userID string, key *domain.APIKey, request DocumentReadRequest, stamp copyStamp, epoch string, attempt int) (_ *DocumentRead, err error) {
	owner := &ResourceRead{store: s}
	read := &DocumentRead{owner: owner, stamp: stamp, epoch: epoch, workspace: workspace}
	defer func() {
		if err != nil {
			read.Close()
		}
	}()
	if err = owner.reserve(ctx, 64<<10); err != nil {
		return nil, err
	}
	err = read.installedDocumentDetail(ctx, workspace, userID, key, request)
	if errors.Is(err, ErrResourceAccessChanged) {
		accessChangedReadHook(ctx, attempt)
		if _, borrowed := ctx.Value(workspaceReadKey{}).(workspaceRead); !borrowed {
			s.tryRefreshKnownMetadataSource(ctx, workspace)
		}
		err = read.documentDetailFromSnapshot(ctx, workspace, userID, key, request)
	}
	if err != nil {
		return nil, err
	}
	if err = read.ValidateDetail(ctx); err != nil {
		return nil, err
	}
	return read, nil
}

// ReleaseDetailSource drops the generation after a pinned detail or summary
// has materialized its fields. The handler loads offloaded bodies separately.
// Close still owns the response budget through encoding, and live validation
// still uses the original workspace, stamp and epoch.
func (r *DocumentRead) ReleaseDetailSource() {
	if r.origin != DocumentReadCaller {
		return
	}
	owner := r.owner
	owner.mu.Lock()
	defer owner.mu.Unlock()
	owner.image = nil
	if owner.source != nil {
		owner.source.Release()
		owner.source = nil
	}
}

// ValidateDetail also guards summary bodies read after selecting the document.
func (r *DocumentRead) ValidateDetail(ctx context.Context) error {
	stamp, epoch, err := r.owner.store.accessStampAndEpoch(ctx, r.workspace)
	if err != nil {
		return err
	}
	if stamp.workspaceID != r.stamp.workspaceID {
		return ErrAuthForbidden
	}
	// Wire bodies loaded later must match the selected document's versions.
	// The policy epoch protects delivery of that versioned response.
	if epoch != r.epoch {
		return ErrResourceAccessChanged
	}
	return ctx.Err()
}

func (r *DocumentRead) AuthzEpoch() string { return r.epoch }

func (r *DocumentRead) documentDetailFromSnapshot(ctx context.Context, workspace, userID string, key *domain.APIKey, request DocumentReadRequest) error {
	s := r.owner.store
	var tx *sqlTx
	if held, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && held.database == s.db && held.workspace == workspace {
		tx = held.reader
		if tx == nil {
			return ErrMetadataRecordQuery
		}
	} else {
		var err error
		tx, err = s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
		if err != nil {
			return err
		}
		defer tx.Rollback()
		ctx = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: s.db, workspace: workspace, reader: tx})
	}
	stamp, epoch, err := s.accessStampAndEpochFrom(ctx, tx, workspace)
	if err != nil {
		return err
	}
	if stamp.workspaceID != r.stamp.workspaceID {
		return ErrAuthForbidden
	}
	if epoch != r.epoch {
		return ErrResourceAccessChanged
	}
	r.stamp = stamp
	return r.selectDocumentSnapshot(ctx, tx, workspace, userID, key, request)
}

// A checkpoint read and a detail read can borrow independently. Only the
// original transaction may lend its source, while the snapshot is open.
func (r *DocumentRead) borrowDocument(ctx context.Context, tx *sqlTx, workspace string) *keptDocument {
	s := r.owner.store
	st := s.pinnedSnapshotState(ctx, workspace, r.stamp.workspaceID)
	if st == nil || st.tx != tx || st.kept == nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	k := st.kept
	if !st.open.Load() || ctx.Err() != nil || k.store != s || k.epoch != r.epoch || k.policy.Workspace.URLKey != workspace ||
		k.source == nil || k.source.Stamp() != r.stamp || k.source.Retain() != nil {
		return nil
	}
	if k.source.behind.Load() {
		k.source.Release()
		return nil
	}
	r.owner.source = k.source
	return k
}

func (r *DocumentRead) selectDocumentSnapshot(ctx context.Context, tx *sqlTx, workspace, userID string, key *domain.APIKey, request DocumentReadRequest) error {
	if r.origin == DocumentReadCaller {
		if kept := r.borrowDocument(ctx, tx, workspace); kept != nil {
			// residentField checks each cached frame against the borrowed source.
			r.owner.image = r.owner.store.metadataResidency.cachedResidentImage(workspace)
			return r.selectInstalledDocumentDetail(ctx, userID, key, request, kept.policy)
		}
	}
	policyFields := append([]string{"workspace", "viewer"}, documentReadPolicyFields...)
	fields := append(slices.Clone(policyFields), "documents")
	if request.Trash {
		fields = append(fields, "trash")
	}
	if userID != "" && !request.AuthorizationOnly {
		fields = append(fields, "favorites")
	}
	if (&resourceAccessPolicy{key: key}).selected() {
		fields = append(fields, "projects")
	}
	if state := r.owner.store.pinnedSnapshotState(ctx, workspace, r.stamp.workspaceID); state != nil && state.browserSource != nil {
		if state.tx != tx || !r.owner.adoptDirectorySnapshotSource(ctx, workspace, r.stamp) {
			return ErrPeerSnapshotRequired
		}
	} else if err := r.owner.recoverSnapshotSource(ctx, tx, workspace, r.stamp, fields); err != nil {
		return err
	}
	if r.origin == DocumentReadCaller {
		if r.owner.source.Stamp() != r.stamp {
			return ErrPeerSnapshotRequired
		}
		// residentField verifies the field's identity against this source.
		r.owner.image = r.owner.store.metadataResidency.cachedResidentImage(workspace)
		s := r.owner.store
		residency := s.metadataResidency
		s.mu.RLock()
		residency.mu.Lock()
		policyData, found := s.workspaces[workspace]
		matches := found && residency.logical[workspace] == r.owner.source &&
			residency.stamps[workspace] == r.stamp &&
			!r.owner.source.behind.Load() &&
			policyData.Workspace.ID == r.stamp.workspaceID
		residency.mu.Unlock()
		s.mu.RUnlock()
		if matches {
			return r.selectInstalledDocumentDetail(ctx, userID, key, request, policyData)
		}
	}
	for _, field := range policyFields {
		if err := r.documentNativeField(ctx, field, true); err != nil {
			return err
		}
	}
	return r.selectInstalledDocumentDetail(ctx, userID, key, request, r.Data)
}

func (r *DocumentRead) installedDocumentDetail(ctx context.Context, workspace, userID string, key *domain.APIKey, request DocumentReadRequest) error {
	s := r.owner.store
	// Pair the small resident policy with its logical document generation.
	s.mu.RLock()
	source, err := s.retainMetadataLogicalSource(metadataLogicalUnpinnedContext(ctx), workspace)
	data := s.workspaces[workspace]
	s.mu.RUnlock()
	if err != nil {
		return err
	}
	r.owner.source = source
	stamp := source.Stamp()
	if stamp.workspaceID != r.stamp.workspaceID {
		return ErrAuthForbidden
	}
	if source.behind.Load() || stamp != r.stamp && (request.Versioned || stamp.revision >= 0) {
		return ErrResourceAccessChanged
	}
	r.owner.image = s.metadataResidency.cachedResidentImage(workspace)
	return r.selectInstalledDocumentDetail(ctx, userID, key, request, data)
}

func (r *DocumentRead) selectInstalledDocumentDetail(ctx context.Context, userID string, key *domain.APIKey, request DocumentReadRequest, data domain.Bootstrap) error {
	r.Data = resourcePolicyMetadata(data)
	r.Data.Viewer = data.Viewer
	if err := r.documentDetailViewer(r.owner.metadataOutputContext(ctx), userID, key); err != nil {
		return err
	}
	scope, visible := r.documentDetailVisibility(userID, key)
	choice, err := r.documentDetailChoice(ctx, request, visible)
	if err != nil {
		return err
	}
	if choice.id != "" {
		r.detailOrdinal = choice.ordinal + 1
		r.Data.Documents = make([]domain.Document, 1)
		r.Data.Documents[0], err = r.loadDocumentRecord(ctx, choice.ordinal, choice.node, request)
		if err != nil {
			return err
		}
		if userID != "" && !request.AuthorizationOnly {
			if err := r.documentFavorites(ctx); err != nil {
				return err
			}
		}
		if (&resourceAccessPolicy{key: key}).selected() && len(r.Data.Documents[0].ProjectIDs) > 0 {
			if err := r.documentDetailProjects(ctx, scope.Content); err != nil {
				return err
			}
		}
	}
	if request.Trash && len(r.Data.Documents) == 0 {
		if err := r.documentTrash(ctx, request); err != nil {
			return err
		}
	}
	return r.finishDocumentDetail(ctx, userID, request.AuthorizationOnly)
}

func (r *DocumentRead) documentDetailViewer(ctx context.Context, userID string, key *domain.APIKey) error {
	if userID == "" {
		r.Data.ViewerRole = "admin"
		return nil
	}
	user, role, teams, err := r.owner.store.snapshotPrincipal(ctx, r.workspace, r.Data.Workspace.ID, userID, key)
	r.Data.Viewer, r.Data.ViewerRole, r.Data.TeamMembers = user, role, teams
	return err
}

// Rank only documents visible to the viewer and credential. An invisible
// document's current slug must not hide a visible document's former slug.
func (r *DocumentRead) documentDetailVisibility(userID string, key *domain.APIKey) (bootstrapTeamScope, func(domain.Document) bool) {
	data := &r.Data
	role := data.ViewerRole
	allowed := make(map[string]bool, len(data.Teams))
	for _, team := range data.Teams {
		if userID == "" || teamVisibleToUser(*data, team.ID, userID, role) {
			allowed[team.ID] = true
		}
	}
	scope := viewerTeamScope(*data, allowed, userID, role)
	data.ArchivedDocumentTeams = scope.archivedDocumentTeams
	data.Teams = slices.DeleteFunc(data.Teams, func(team domain.Team) bool { return !allowed[team.ID] })
	links := NewDocumentLinkScope(data.Teams, data.TeamSettings)
	projected := make(map[string]domain.TeamSettings, len(allowed))
	data.TeamMembers = slices.DeleteFunc(data.TeamMembers, func(member domain.TeamMember) bool { return !allowed[member.TeamID] })
	for id := range allowed {
		if settings, found := data.TeamSettings[id]; found {
			projected[id] = settings
		}
	}
	data.TeamSettings = projected
	var keyLinks *DocumentLinkScope
	if (&resourceAccessPolicy{key: key}).selected() {
		teams := make([]domain.Team, 0, len(key.TeamIDs))
		for _, team := range data.Teams {
			if slices.Contains(key.TeamIDs, team.ID) {
				teams = append(teams, team)
			}
		}
		keyLinks = NewDocumentLinkScope(teams, projected)
	}
	if userID == "" {
		scope.Content = allowed
	}
	return scope, func(document domain.Document) bool {
		return (userID == "" || bootstrapDocumentVisible(data, document, scope, links)) &&
			(keyLinks == nil || documentWithinKeyTeams(document, key, keyLinks))
	}
}

func documentDetailIndex(documents []domain.Document, request DocumentReadRequest, visible func(domain.Document) bool) int {
	best, rank := -1, 0
	for i, doc := range documents {
		if next := documentReadRank(doc, request); next > rank && visible(doc) {
			best, rank = i, next
			if rank == 3 {
				break
			}
		}
	}
	return best
}

func (r *DocumentRead) documentDetailChoice(ctx context.Context, request DocumentReadRequest, visible func(domain.Document) bool) (documentNativeChoice, error) {
	choice := documentNativeChoice{}
	if field := r.owner.residentField("documents"); field.IsValid() {
		docs := field.Interface().([]domain.Document)
		i := documentDetailIndex(docs, request, visible)
		if i < 0 {
			return choice, ctx.Err()
		}
		err := r.owner.visitResidentOrdinals(ctx, "documents", len(docs), []int{i}, func(_ int, node metadataLogicalNode) error {
			choice = documentNativeChoice{node, docs[i].ID, i}
			return nil
		})
		return choice, err
	}
	if request.Ref != "" && !request.Suffix {
		field, _, _ := metadataLogicalField("documents")
		if lookup := r.owner.source.fields[field].documentPointIndex(); lookup != nil {
			ordinal, _ := lookup.resolve(request.Ref)
			if ordinal < 0 {
				return choice, ctx.Err()
			}
			row := lookup.rows[ordinal]
			header, err := collaborationNativeDocument(ctx, r.owner, row.node)
			if err != nil {
				return choice, err
			}
			if visible(header) {
				return documentNativeChoice{row.node, row.id, ordinal}, ctx.Err()
			}
			// An invisible match must not hide a visible duplicate or former slug.
		}
	}
	rank := 0
	err := r.owner.visitNative(ctx, "documents", func(i int, node metadataLogicalNode) error {
		return r.owner.withHeader(ctx, node, []string{"ID", "SlugID", "PreviousSlugIDs"}, func(value reflect.Value) error {
			doc := value.Interface().(domain.Document)
			next := documentReadRank(doc, request)
			if next <= rank {
				return nil
			}
			header, err := collaborationNativeDocument(ctx, r.owner, node)
			if err != nil || !visible(header) {
				return err
			}
			choice, rank = documentNativeChoice{node, doc.ID, i}, next
			if rank == 3 {
				return ErrMetadataIterationDone
			}
			return nil
		})
	})
	return choice, err
}

func (r *DocumentRead) appendDocumentDetailProject(project domain.Project, readable map[string]bool) {
	teams := make([]string, 0, len(project.TeamIDs))
	for _, id := range project.TeamIDs {
		if readable[id] {
			teams = append(teams, id)
		}
	}
	if len(teams) > 0 {
		r.Data.Projects = append(r.Data.Projects, domain.Project{ID: project.ID, TeamIDs: teams})
	}
}

func (r *DocumentRead) documentDetailProjects(ctx context.Context, readable map[string]bool) error {
	ids := r.Data.Documents[0].ProjectIDs
	return r.owner.visitNative(ctx, "projects", func(_ int, node metadataLogicalNode) error {
		return r.owner.withHeader(ctx, node, []string{"ID"}, func(value reflect.Value) error {
			if !slices.Contains(ids, value.Interface().(domain.Project).ID) {
				return nil
			}
			fields, err := r.owner.projectNode(ctx, node, "ID", "TeamIDs")
			if err == nil {
				r.appendDocumentDetailProject(fields.Interface().(domain.Project), readable)
			}
			return err
		})
	})
}

func (r *DocumentRead) documentDetailTrashVisible(entry domain.TrashEntry) bool {
	return entry.ResourceType == "document" && (isWorkspaceAdminRole(r.Data.ViewerRole) || entry.DeletedBy.ID == r.Data.Viewer.ID)
}

func (r *DocumentRead) finishDocumentDetail(ctx context.Context, userID string, authorizationOnly bool) error {
	data := &r.Data
	data.Trash = slices.DeleteFunc(data.Trash, func(entry domain.TrashEntry) bool { return !r.documentDetailTrashVisible(entry) })
	stripTrashLinks(data)
	if userID == "" || len(data.Documents) == 0 || authorizationOnly {
		return ctx.Err()
	}
	doc := &data.Documents[0]
	doc.Favorite = slices.ContainsFunc(data.Favorites, func(item domain.Favorite) bool {
		return item.UserID == data.Viewer.ID && item.ResourceID == doc.ID
	})
	if doc.Favorite {
		return ctx.Err()
	}
	err := r.owner.store.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM team_default_favorites d
		JOIN team_memberships tm ON tm.team_id=d.team_id AND tm.workspace_id=? AND tm.user_id=?
		WHERE d.workspace_key=? AND d.resource_type='document' AND d.resource_id=? AND NOT EXISTS (
			SELECT 1 FROM team_default_favorite_overrides o
			WHERE o.workspace_key=d.workspace_key AND o.user_id=tm.user_id AND o.resource_type=d.resource_type AND o.resource_id=d.resource_id AND o.hidden=1
		))`, data.Workspace.ID, data.Viewer.ID, data.Workspace.URLKey, doc.ID).Scan(&doc.Favorite)
	return err
}
