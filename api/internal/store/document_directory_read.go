package store

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

// DocumentDirectoryEntry identifies an occurrence, including duplicate IDs.
// Document is a body-free header in the installed collection's original order.
type DocumentDirectoryEntry struct {
	Document domain.Document
	Ordinal  int
}

type documentDirectoryProjection struct {
	favorite   bool
	teamIDs    []string
	projectIDs []string
	issueID    string
}

// DocumentDirectoryRead owns policy, headers and their immutable source.
// Its caller owns final authority validation when lending a SQL snapshot.
type DocumentDirectoryRead struct {
	Data         domain.Bootstrap
	Entries      []DocumentDirectoryEntry
	owner        *ResourceRead
	nodes        []metadataLogicalNode
	visible      map[int]documentDirectoryProjection
	workspace    string
	stamp        copyStamp
	epoch        string
	borrowed     bool
	principal    bool
	pinnedReader *sqlTx
}

func (r *DocumentDirectoryRead) Close() {
	if r == nil {
		return
	}
	r.Data, r.Entries, r.nodes, r.visible = domain.Bootstrap{}, nil, nil, nil
	r.owner.Close()
}

var documentDirectoryNativeFields = append([]string{"workspace", "viewer", "favorites"}, documentReadPolicyFields...)
var documentDirectoryContentFields = []string{"workspace", "viewer", "favorites", "teamParents", "workspaceSettings"}

// BeginDocumentDirectoryRead uses an installed generation or the SQL snapshot
// that supplies its policy. An explicit caller snapshot still takes precedence
// for an uncertified installed source or duplicate IDs.
// A pinned plain list can narrow the directory by icon before projecting access.
func (s *SQLiteStore) BeginDocumentDirectoryRead(ctx context.Context, workspace, userID string, key *domain.APIKey, icon ...string) (_ *DocumentDirectoryRead, err error) {
	if !s.BoundedMetadataEnabled() {
		return nil, ErrBoundedMetadataCoverage
	}
	ctx = context.WithValue(ctx, metadataWorkLeaseKey{}, nil)
	if issueRecordSQLSnapshot(ctx) {
		return s.pinnedDocumentDirectory(ctx, workspace, userID, nil, icon...)
	}
	installed, found, err := s.BeginInstalledMetadataRead(ctx, workspace)
	if err != nil || !found {
		if err == nil {
			err = ErrAuthForbidden
		}
		return nil, err
	}
	defer installed.Close()
	source, err := installed.retainSource(ctx, installed.workspace)
	if err != nil {
		return nil, err
	}
	r := &DocumentDirectoryRead{owner: &ResourceRead{store: s, source: source}, workspace: installed.workspace, principal: userID != ""}
	defer func() {
		if err != nil {
			r.Close()
		}
	}()
	if err = r.owner.reserve(ctx, 2<<20); err != nil {
		return nil, err
	}
	var caller domain.Bootstrap
	var tx *sqlTx
	if held, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && held.database == s.db && held.workspace == r.workspace {
		tx, r.borrowed, caller = held.reader, true, held.metadata
		if tx == nil {
			return nil, ErrMetadataRecordQuery
		}
	} else {
		tx, err = s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
	}
	snapshot := context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: s.db, workspace: r.workspace, reader: tx})
	snapshot = r.owner.metadataOutputContext(snapshot)
	r.stamp, r.epoch, err = s.accessStampAndEpoch(snapshot, r.workspace)
	if err != nil {
		return nil, err
	}
	callerSelected := caller.Workspace.ID != "" && source.Stamp() != r.stamp
	var scopedPolicy bool
	if callerSelected {
		if err = r.callerSource(snapshot, caller); err != nil {
			return nil, err
		}
	} else if r.epoch != "" && userID != "" {
		if scopedPolicy, err = r.bindAuthorizationSource(snapshot, tx); err != nil {
			return nil, err
		}
	}
	duplicate, err := r.headers(snapshot)
	if err != nil {
		return nil, err
	}
	if duplicate && caller.Workspace.ID != "" && !callerSelected {
		if err = r.callerSource(snapshot, caller); err != nil {
			return nil, err
		}
		if _, err = r.headers(snapshot); err != nil {
			return nil, err
		}
		scopedPolicy = false
	}
	fields := documentDirectoryNativeFields
	if scopedPolicy {
		fields = documentDirectoryContentFields
	}
	document, err := r.nativePolicy(snapshot, fields)
	if err != nil {
		return nil, err
	}
	if userID != "" {
		if r.epoch == "" {
			// Without a journal, the compatibility projector checks its policy
			// digest against the snapshot before the directory is handed off.
			if err = document.documentProjectionWork(snapshot, r.stamp.workspaceID, userID); err == nil {
				r.Data, err = s.projectDocumentRecordMetadata(snapshot, r.workspace, userID, key, r.Data)
			}
		} else {
			err = r.projectViewer(snapshot, tx, userID, scopedPolicy)
		}
		if err != nil {
			return nil, err
		}
	} else {
		r.Data.ViewerRole = "admin"
	}
	if err = r.projectedEntries(ctx); err != nil {
		return nil, err
	}
	if !r.borrowed {
		if err = tx.Rollback(); err != nil {
			return nil, err
		}
	}
	if err = r.Validate(ctx); err != nil {
		return nil, err
	}
	return r, nil
}

// The request's workspaceRead contains team policy only. Neither a caller
// capture of that projection nor an uncertified installed source can supply
// the documents. Keep the original binding through every nested SQL read.
func (s *SQLiteStore) pinnedDocumentDirectory(ctx context.Context, workspace, userID string, page *ResourceDirectoryRead, icon ...string) (_ *DocumentDirectoryRead, err error) {
	binding, _ := ctx.Value(issueRecordSQLSnapshotKey{}).(issueReadBinding)
	held, _ := ctx.Value(workspaceReadKey{}).(workspaceRead)
	if !binding.matches(s, held) || binding.workspace != workspace || userID == "" {
		return nil, ErrPeerSnapshotRequired
	}
	r := &DocumentDirectoryRead{owner: &ResourceRead{store: s}, workspace: workspace, stamp: binding.stamp, borrowed: true, principal: true, pinnedReader: held.reader}
	defer func() {
		if err != nil {
			r.Close()
		}
	}()
	if err = r.owner.reserve(ctx, 2<<20); err != nil {
		return nil, err
	}
	ctx = r.owner.metadataOutputContext(ctx)
	r.owner.source, err = s.retainInstalledSourceAt(ctx, workspace, r.stamp)
	if err != nil {
		return nil, err
	}
	nativeProjects := r.owner.source != nil
	if r.owner.source == nil {
		if err = s.checkAuthorizationJournal(ctx, held.reader, workspace); err != nil {
			return nil, err
		}
		fields := append(slices.Clone(documentDirectoryContentFields), "documents")
		inline, err := s.authorizationInlineFields(ctx, held.reader, workspace, []string{"projects"})
		if err != nil {
			return nil, err
		}
		nativeProjects = len(inline) > 0
		scoped := context.WithValue(ctx, authorizationSnapshotKey{}, authorizationSnapshotScope{})
		if err = r.owner.recoverDirectorySource(scoped, held.reader, workspace, r.stamp, append(fields, inline...), true); err != nil {
			return nil, err
		}
	}
	if r.owner.source.Stamp() != binding.stamp {
		return nil, ErrPeerSnapshotRequired
	}
	if _, err = r.nativePolicy(ctx, documentDirectoryContentFields); err != nil {
		return nil, err
	}
	// Projection compacts team slices and deletes settings. Never mutate the
	// policy that authorized this request and will be used for its final check.
	teamsSize := uint64(len(held.metadata.Teams)) * uint64(reflect.TypeFor[domain.Team]().Size())
	settingsSize := uint64(len(held.metadata.TeamSettings)) * (256 + uint64(reflect.TypeFor[domain.TeamSettings]().Size()))
	if err = r.owner.reserve(ctx, 4096+teamsSize+settingsSize); err != nil {
		return nil, err
	}
	r.Data.Teams, r.Data.TeamSettings = slices.Clone(held.metadata.Teams), maps.Clone(held.metadata.TeamSettings)
	if page == nil {
		if _, err = r.headers(ctx, icon...); err != nil {
			return nil, err
		}
		// A redacted team or project link can make two different occurrences
		// appear identical. Preserve the original ordinal through projection.
		for i := range r.Data.Documents {
			r.Data.Documents[i].Title = strconv.Itoa(i)
		}
	} else {
		page.owner = r.owner
		if err = page.policy(ctx); err != nil {
			return nil, err
		}
		r.Data.Documents = page.Data.Documents
	}
	if err = r.readLinkedProjects(ctx, nativeProjects); err != nil {
		return nil, err
	}
	if err = r.projectViewer(ctx, held.reader, userID, false); err != nil {
		return nil, err
	}
	if page == nil {
		if err = r.restoreDocumentOrdinals(ctx); err != nil {
			return nil, err
		}
	} else {
		r.Data.IssueCollectionPaged = true
		page.Data = r.Data
	}
	return r, ctx.Err()
}

func (r *DocumentDirectoryRead) restoreDocumentOrdinals(ctx context.Context) error {
	if err := r.owner.reserve(ctx, 4096+uint64(len(r.Data.Documents))*1024); err != nil {
		return err
	}
	r.visible = make(map[int]documentDirectoryProjection, len(r.Data.Documents))
	previous := -1
	for i, header := range r.Data.Documents {
		ordinal, err := strconv.Atoi(header.Title)
		if err != nil || ordinal <= previous || ordinal >= len(r.Entries) || r.Entries[ordinal].Document.ID != header.ID {
			return ErrBoundedMetadataCoverage
		}
		previous = ordinal
		header.Title = r.Entries[ordinal].Document.Title
		r.Data.Documents[i] = header
		r.Entries[i] = DocumentDirectoryEntry{header, ordinal}
		r.visible[ordinal] = documentDirectoryProjection{header.Favorite, header.TeamIDs, header.ProjectIDs, header.IssueID}
	}
	r.Entries = r.Entries[:len(r.Data.Documents)]
	return ctx.Err()
}

// Project links require just the identity and team scope of each target.
// Never recover a project's descriptions or history to decide visibility.
func (r *DocumentDirectoryRead) readLinkedProjects(ctx context.Context, native bool) error {
	ids := map[string]bool{}
	for _, document := range r.Data.Documents {
		for _, id := range document.ProjectIDs {
			ids[id] = true
		}
	}
	if len(ids) == 0 {
		return nil
	}
	if err := r.owner.reserve(ctx, uint64(len(ids))*256); err != nil {
		return err
	}
	// A non-nil empty collection also redacts dangling links.
	r.Data.Projects = []domain.Project{}
	if native {
		field, _, _ := metadataLogicalField("projects")
		return r.owner.source.fields[field].visitProjectIDs(ctx, ids, func(_ int, node metadataLogicalNode) error {
			value, err := r.decodeHeader(ctx, node, []string{"ID", "TeamIDs"}, true)
			if err == nil {
				r.Data.Projects = append(r.Data.Projects, value.Interface().(domain.Project))
			}
			return err
		})
	}
	s := r.owner.store
	header := s.projectDetailHeader("id", "teamIds")
	for batch := range slices.Chunk(slices.Sorted(maps.Keys(ids)), 200) {
		where, args := bindBootstrapRecordKeys("record_key", batch, s.dialect == "sqlite")
		from := " FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND " + where
		err := r.owner.visitProjectRouteHeaders(ctx, r.pinnedReader, telemetry.AuthorizationProject, header, from, append([]any{r.workspace}, args...), func(raw []byte) error {
			var project domain.Project
			if err := json.Unmarshal(raw, &project); err != nil {
				return err
			}
			if ids[project.ID] {
				r.Data.Projects = append(r.Data.Projects, project)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// Reserve accounts for a spooled response's in-memory tail until Close.
func (r *DocumentDirectoryRead) Reserve(ctx context.Context, size uint64) error {
	if r == nil || r.owner == nil || r.owner.source == nil {
		return errMetadataLogicalClosed
	}
	return r.owner.reserve(ctx, size)
}

func (r *DocumentDirectoryRead) nativePolicy(ctx context.Context, fields []string) (*DocumentRead, error) {
	document := &DocumentRead{Data: r.Data, owner: r.owner}
	for _, field := range fields {
		if err := document.documentNativeField(ctx, field, true); err != nil {
			return nil, err
		}
	}
	r.Data = document.Data
	return document, nil
}

func (r *DocumentDirectoryRead) bindAuthorizationSource(ctx context.Context, tx *sqlTx) (bool, error) {
	if err := checkDirectorySource(r.owner.source, r.stamp); !errors.Is(err, ErrResourceAccessChanged) {
		return false, err
	}
	if r.owner.adoptDirectorySnapshotSource(ctx, r.workspace, r.stamp) {
		return false, nil
	}
	s := r.owner.store
	if err := s.checkAuthorizationJournal(ctx, tx, r.workspace); err != nil {
		return false, err
	}
	parser, release, err := s.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
	if err != nil {
		return false, err
	}
	defer release()
	parser = context.WithValue(parser, authorizationSnapshotKey{}, authorizationSnapshotScope{})
	fields := append(slices.Clone(documentDirectoryContentFields), "documents")
	return true, r.owner.readDirectorySource(parser, tx, r.workspace, fields, true, nil)
}

func (r *DocumentDirectoryRead) projectViewer(ctx context.Context, tx *sqlTx, userID string, scopedPolicy bool) error {
	data := &r.Data
	if data.Workspace.ID != r.stamp.workspaceID || data.Workspace.URLKey != r.workspace {
		return ErrAuthForbidden
	}
	requested := make(map[string]bool)
	for _, document := range data.Documents {
		for _, id := range documentPolicyTeamIDs(document) {
			if id != "" {
				requested[id] = true
			}
		}
	}
	for _, project := range data.Projects {
		for _, id := range project.TeamIDs {
			requested[id] = true
		}
	}
	if err := r.owner.reserve(ctx, 4096+uint64(len(requested))*4096); err != nil {
		return err
	}
	if scopedPolicy && len(requested) > 0 {
		if err := r.readPolicyTeams(ctx, tx, slices.Sorted(maps.Keys(requested))); err != nil {
			return err
		}
	}
	wanted := make(map[string]bool, len(requested))
	for id := range requested {
		for id != "" && !wanted[id] {
			wanted[id] = true
			id = data.TeamSettings[id].ParentTeamID
		}
	}
	data.Teams = slices.DeleteFunc(data.Teams, func(team domain.Team) bool { return !wanted[team.ID] })
	for id := range data.TeamSettings {
		if !wanted[id] {
			delete(data.TeamSettings, id)
		}
	}
	teamIDs := slices.Sorted(maps.Keys(wanted))
	user, role, memberships, err := r.owner.store.readResourcePrincipalTeams(ctx, r.stamp.workspaceID, userID, len(teamIDs) > 0, teamIDs,
		func(bytes uint64) error { return r.owner.reserve(ctx, bytes) })
	if err != nil {
		return err
	}
	data.Viewer, data.ViewerRole, data.TeamMembers = user, role, memberships
	if err := r.projectFavorites(ctx); err != nil {
		return err
	}
	allowed := visibleTeamSet(data, userID, role)
	scope := viewerTeamScope(*data, allowed, userID, role)
	filterBootstrapTeams(data, scope, role == "guest")
	data.TeamMembers = slices.DeleteFunc(data.TeamMembers, func(member domain.TeamMember) bool { return !allowed[member.TeamID] })
	for id := range data.TeamSettings {
		if !allowed[id] {
			delete(data.TeamSettings, id)
		}
	}
	for id, parent := range data.TeamParents {
		if !allowed[id] || parent != "" && !allowed[parent] {
			delete(data.TeamParents, id)
		}
	}
	data.Favorites = slices.DeleteFunc(data.Favorites, func(favorite domain.Favorite) bool { return favorite.UserID != userID })
	return ctx.Err()
}

func (r *DocumentDirectoryRead) readPolicyTeams(ctx context.Context, tx *sqlTx, ids []string) error {
	s := r.owner.store
	inline, err := s.projectRouteInlineFields(ctx, tx, r.workspace)
	if err != nil {
		return err
	}
	policy := projectDetailTeamPolicy{owner: r.owner, principal: domain.Bootstrap{Workspace: r.Data.Workspace}, inline: inline, rows: map[string]projectDetailTeamRow{}, snapshot: tx}
	data, err := policy.load(ctx, ids...)
	r.Data.Teams, r.Data.TeamSettings = data.Teams, data.TeamSettings
	return err
}

func (r *DocumentDirectoryRead) projectFavorites(ctx context.Context) error {
	data := &r.Data
	favorites := make(map[string]bool, len(data.Documents))
	for _, favorite := range data.Favorites {
		if favorite.UserID == data.Viewer.ID && favorite.ResourceType == "document" {
			favorites[favorite.ResourceID] = true
		}
	}
	// Personal favorites survive overrides. Overrides only hide defaults
	// from teams the viewer has explicitly joined.
	hidden := make(map[string]bool)
	readIDs := func(stage telemetry.Stage, query string, args []any, add func(string)) error {
		return r.owner.store.db.visitAuthorizationRows(ctx, stage, telemetry.SQL, query, args, func(rows *sql.Rows) error {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			if err := r.owner.reserve(ctx, 256+uint64(len(id))*4); err != nil {
				return err
			}
			add(id)
			return nil
		})
	}
	if err := readIDs(telemetry.AuthorizationDocumentOverrides, `SELECT resource_id FROM team_default_favorite_overrides
		WHERE workspace_key=? AND user_id=? AND resource_type='document' AND hidden=1`,
		[]any{r.workspace, data.Viewer.ID}, func(id string) { hidden[id] = true }); err != nil {
		return err
	}
	from := "team_memberships t JOIN team_default_favorites d"
	if r.owner.store.dialect == "mysql" {
		from = "team_memberships t FORCE INDEX (team_memberships_viewer_idx) STRAIGHT_JOIN team_default_favorites d"
	}
	if err := readIDs(telemetry.AuthorizationDocumentDefaults, `SELECT d.resource_id FROM `+from+`
		ON d.workspace_key=? AND d.team_id=t.team_id AND d.resource_type='document'
		WHERE t.workspace_id=? AND t.user_id=?`, []any{r.workspace, r.stamp.workspaceID, data.Viewer.ID}, func(id string) {
		if !hidden[id] {
			favorites[id] = true
		}
	}); err != nil {
		return err
	}
	for i := range data.Documents {
		data.Documents[i].Favorite = favorites[data.Documents[i].ID]
	}
	return nil
}

func (r *DocumentDirectoryRead) callerSource(ctx context.Context, data domain.Bootstrap) error {
	candidate := domain.Bootstrap{
		Workspace: data.Workspace, Viewer: data.Viewer, Teams: data.Teams,
		TeamSettings: data.TeamSettings, TeamParents: data.TeamParents,
		WorkspaceSettings: data.WorkspaceSettings, Favorites: data.Favorites,
		Documents: data.Documents,
	}
	source, err := captureMetadataLogicalSource(ctx, candidate, r.stamp)
	if err != nil {
		return err
	}
	r.owner.source.Release()
	r.owner.source = source
	return nil
}

func (r *DocumentDirectoryRead) headers(ctx context.Context, icon ...string) (bool, error) {
	r.Data.Documents, r.nodes, r.Entries = nil, nil, nil
	fields := []string{}
	typ := reflect.TypeFor[domain.Document]()
	for index := 0; index < typ.NumField(); index++ {
		name := typ.Field(index).Name
		if !slices.Contains([]string{"Content", "ContentState", "ContentData", "Revisions", "Attachments"}, name) {
			fields = append(fields, name)
		}
	}
	seen, duplicate := map[string]bool{}, false
	field, _, _ := metadataLogicalField("documents")
	documents := r.owner.source.fields[field]
	documents.sparse = true
	err := r.owner.nativeArray(ctx, documents, func(_ int, node metadataLogicalNode) error {
		if len(icon) > 0 && icon[0] != "" {
			node.sparse = true
			if match, err := documentPointStringEqual(ctx, node, "Icon", icon[0]); err != nil || !match {
				return err
			}
		}
		value, err := r.decodeHeader(ctx, node, fields, true)
		if err != nil {
			return err
		}
		header := value.Interface().(domain.Document)
		duplicate = duplicate || seen[header.ID]
		seen[header.ID] = true
		r.Data.Documents = append(r.Data.Documents, header)
		r.Entries = append(r.Entries, DocumentDirectoryEntry{header, len(r.nodes)})
		r.nodes = append(r.nodes, node)
		return nil
	})
	return duplicate, err
}

func (r *DocumentDirectoryRead) header(ctx context.Context, node metadataLogicalNode, fields []string) (reflect.Value, error) {
	return r.decodeHeader(ctx, node, fields, false)
}

// documentDirectoryHeaderBytes is what one listed header keeps until the read
// closes: its value in Data.Documents and in Entries, its node, and the heap
// its fields reference.
func documentDirectoryHeaderBytes(value reflect.Value) uint64 {
	inline := uint64(value.Type().Size())*2 + uint64(reflect.TypeFor[DocumentDirectoryEntry]().Size()) + uint64(reflect.TypeFor[metadataLogicalNode]().Size())
	return inline + uint64(decodedValueBytes(value)) + 256
}

// decodeHeader admits a header's decode estimate before decoding it. With
// only native fields selected in measured mode, the read
// then holds the header's measured size until Close: a directory keeps every
// header of the workspace, and the estimate (eight times each field's frame
// cost) is tens of times what a decoded header holds.
func (r *DocumentDirectoryRead) decodeHeader(ctx context.Context, node metadataLogicalNode, fields []string, measured bool) (reflect.Value, error) {
	return r.decodeHeaderVisiting(ctx, node, fields, measured, nil)
}

// metadataHeaderField is a selected child of a header: its field name and
// frame, found by the pass that admits the header's estimate.
type metadataHeaderField struct {
	name string
	node metadataLogicalNode
}

// decodeHeaderVisiting is decodeHeader in one pass over the node's frame
// headers: the pass that sums the selected fields' estimate keeps their
// frames, and the fields decode from those frames once the estimate is
// admitted. other, when set, sees every child the header does not decode
// during that pass, so a caller that needs more of the node (a project's
// status, lead and milestones) reads its frame headers once too. A directory
// scan reads every frame header through the installed source's shared block
// cache, so each extra pass over a record was as many cache reads again.
func (r *DocumentDirectoryRead) decodeHeaderVisiting(ctx context.Context, node metadataLogicalNode, fields []string, measured bool, other func(string, metadataLogicalNode) error) (reflect.Value, error) {
	// The frame offsets skip document bodies and history during header reads.
	node.sparse = true
	cost := uint64(2048)
	selected := make([]metadataHeaderField, 0, len(fields))
	if err := node.Children(ctx, func(key reflect.Value, child metadataLogicalNode) error {
		name := key.String()
		if !slices.Contains(fields, name) {
			if other != nil {
				return other(name, child)
			}
			return nil
		}
		if child.cost > (uint64(metadataWorkBytes())-cost)/8 {
			return ErrMetadataWorkBudget
		}
		cost += child.cost * 8
		// Wire decoding can create time zones the measured size omits.
		measured = measured && !child.unavailable
		selected = append(selected, metadataHeaderField{name, child})
		return nil
	}); err != nil {
		return reflect.Value{}, err
	}
	release, err := r.owner.retain(ctx, cost)
	if err != nil {
		return reflect.Value{}, err
	}
	if measured {
		defer release()
	} else {
		r.owner.release = append(r.owner.release, release)
	}
	value := reflect.New(node.typ).Elem()
	for _, chosen := range selected {
		if err = ctx.Err(); err != nil {
			break
		}
		var field reflect.Value
		if chosen.node.unavailable {
			// Headers are read-only. Native timestamps remain native when
			// available; wire-only locations support JSON/time comparisons.
			field, err = chosen.node.WireValue(ctx, int(cost))
		} else {
			field, err = chosen.node.Value(ctx, int(cost))
		}
		if err != nil {
			break
		}
		value.FieldByName(chosen.name).Set(field)
	}
	if err != nil || !measured {
		return value, err
	}
	return value, r.owner.reserve(ctx, documentDirectoryHeaderBytes(value))
}

func stringSliceSubset(sub, full []string) bool {
	if len(sub) > len(full) {
		return false
	}
	for _, id := range sub {
		if !slices.Contains(full, id) {
			return false
		}
	}
	return true
}

// Projection keeps document headers intact except Favorite and team/project/issue
// reference redaction. Match occurrences within each ID bucket so a hidden
// duplicate cannot select another body.
func (r *DocumentDirectoryRead) projectedEntries(ctx context.Context) error {
	if err := r.owner.reserve(ctx, uint64(len(r.Entries))*1024+4096); err != nil {
		return err
	}
	byID := map[string][]int{}
	for index, entry := range r.Entries {
		byID[entry.Document.ID] = append(byID[entry.Document.ID], index)
	}
	entries := make([]DocumentDirectoryEntry, 0, len(r.Data.Documents))
	r.visible = map[int]documentDirectoryProjection{}
	for _, header := range r.Data.Documents {
		found := false
		for position, index := range byID[header.ID] {
			before := r.Entries[index].Document
			if !stringSliceSubset(header.TeamIDs, before.TeamIDs) ||
				!stringSliceSubset(header.ProjectIDs, before.ProjectIDs) ||
				(header.IssueID != "" && header.IssueID != before.IssueID) {
				continue
			}
			before.Favorite = header.Favorite
			before.TeamIDs = header.TeamIDs
			before.ProjectIDs = header.ProjectIDs
			before.IssueID = header.IssueID
			if !reflect.DeepEqual(before, header) {
				continue
			}
			entry := DocumentDirectoryEntry{header, r.Entries[index].Ordinal}
			entries = append(entries, entry)
			r.visible[entry.Ordinal] = documentDirectoryProjection{
				favorite:   header.Favorite,
				teamIDs:    header.TeamIDs,
				projectIDs: header.ProjectIDs,
				issueID:    header.IssueID,
			}
			byID[header.ID] = slices.Delete(byID[header.ID], position, position+1)
			found = true
			break
		}
		if !found {
			return ErrBoundedMetadataCoverage
		}
	}
	r.Entries = entries
	return nil
}

func (r *DocumentDirectoryRead) Validate(ctx context.Context) error {
	if r == nil || r.owner == nil || r.owner.source == nil {
		return errMetadataLogicalClosed
	}
	if binding, pinned := ctx.Value(issueRecordSQLSnapshotKey{}).(issueReadBinding); pinned || r.pinnedReader != nil {
		held, _ := ctx.Value(workspaceReadKey{}).(workspaceRead)
		if r.pinnedReader != binding.reader || !binding.matches(r.owner.store, held) || binding.workspace != r.workspace || binding.stamp != r.stamp {
			return ErrPeerSnapshotRequired
		}
		// The caller checks the live epoch after ending this transaction.
		return ctx.Err()
	}
	if !r.borrowed && r.principal && r.epoch != "" {
		stamp, epoch, err := r.owner.store.accessStampAndEpoch(ctx, r.workspace)
		if err != nil {
			return err
		}
		if stamp.workspaceID != r.stamp.workspaceID || epoch != r.epoch {
			return errors.Join(ErrAuthForbidden, ErrResourceAccessChanged)
		}
		// The directory's initial revision certified the pinned source.
		if r.owner.source.Stamp() == r.stamp {
			return ctx.Err()
		}
	}
	stamp, err := readMetadataStamp(ctx, r.owner.store.db, r.workspace)
	if err != nil {
		return err
	}
	if stamp != r.stamp {
		return errors.Join(ErrAuthForbidden, ErrResourceAccessChanged)
	}
	return ctx.Err()
}

// MatchSearch streams strings.ToLower(Title+" "+Content), including matches
// crossing the separator or a UTF-8/chunk boundary.
func (r *DocumentDirectoryRead) MatchSearch(ctx context.Context, ordinal int, search string) (bool, error) {
	if _, ok := r.visible[ordinal]; !ok || ordinal < 0 || ordinal >= len(r.nodes) {
		return false, ErrMetadataRecordQuery
	}
	if search == "" {
		return true, ctx.Err()
	}
	if len(search) > (metadataWorkBytes()-(64<<10))/16 {
		return false, ErrMetadataWorkBudget
	}
	scratch := &ResourceRead{store: r.owner.store}
	defer scratch.Close()
	if err := scratch.reserve(ctx, uint64(len(search))*16+64<<10); err != nil {
		return false, err
	}
	prefix := make([]int, len(search))
	for i, j := 1, 0; i < len(search); i++ {
		for j > 0 && search[i] != search[j] {
			j = prefix[j-1]
		}
		if search[i] == search[j] {
			j++
		}
		prefix[i] = j
	}
	matched, position := false, 0
	accept := func(value byte) {
		for position > 0 && value != search[position] {
			position = prefix[position-1]
		}
		if value == search[position] {
			position++
		}
		matched = position == len(search)
	}
	nodes := [2]metadataLogicalNode{}
	err := r.nodes[ordinal].Children(ctx, func(key reflect.Value, child metadataLogicalNode) error {
		switch key.String() {
		case "Title":
			nodes[0] = child
		case "Content":
			nodes[1] = child
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	for index, node := range nodes {
		if index != 0 {
			accept(' ')
			if matched {
				return true, nil
			}
		}
		err := node.StreamBytes(ctx, func(input io.Reader) error {
			reader := bufio.NewReaderSize(input, 32<<10)
			var encoded [utf8.UTFMax]byte
			for {
				value, _, err := reader.ReadRune()
				if err == io.EOF {
					return nil
				}
				if err != nil {
					return err
				}
				for _, value := range encoded[:utf8.EncodeRune(encoded[:], unicode.ToLower(value))] {
					accept(value)
					if matched {
						return nil
					}
				}
			}
		})
		if err != nil || matched {
			return matched, err
		}
	}
	return false, nil
}

// DocumentDirectoryValue owns one complete output through its encoder. Close
// it before loading the next occurrence; RevisionError retains legacy partial
// hydration/logging behavior without hiding admission or cancellation failures.
type DocumentDirectoryValue struct {
	Document      domain.Document
	RevisionError error
	owner         *ResourceRead
}

// LoadRevisionPage uses the same native occurrence that supplied the history
// authorization header. Only revisions within the requested page are decoded.
func (r *DocumentRead) LoadRevisionPage(ctx context.Context, ref string, start, limit int) ([]domain.DocumentRevision, int, error) {
	revisions, total, _, err := r.loadRevisionPage(ctx, DocumentReadRequest{Ref: ref}, start, limit, false)
	if err == nil {
		err = r.LoadRevisionBodies(ctx, revisions)
	}
	return revisions, total, err
}

// LoadRevisionSummaryPage returns body-free revision headers and whether
// revision zero is the current version when it is on the page.
func (r *DocumentRead) LoadRevisionSummaryPage(ctx context.Context, ref string, start, limit int) ([]domain.DocumentRevision, int, bool, error) {
	return r.loadRevisionPage(ctx, DocumentReadRequest{Ref: ref, Suffix: true}, start, limit, true)
}

// Browser history must use the same occurrence as the authorized header,
// including when two documents share a reference.
func (r *DocumentRead) browserHistoryChoice(ctx context.Context, request DocumentReadRequest) (documentNativeChoice, error) {
	if r == nil || r.origin != DocumentReadCaller || r.owner == nil || r.owner.source == nil || r.detailOrdinal == 0 || len(r.Data.Documents) != 1 {
		return documentNativeChoice{}, errMetadataLogicalClosed
	}
	state := r.owner.store.pinnedSnapshotState(ctx, r.workspace, r.stamp.workspaceID)
	if state == nil || state.browserSource != r.owner.source || r.owner.source.Stamp() != r.stamp {
		return documentNativeChoice{}, ErrPeerSnapshotRequired
	}
	choice, err := r.documentChoice(ctx, request)
	if err == nil && (choice.ordinal+1 != r.detailOrdinal || choice.id != r.Data.Documents[0].ID) {
		err = ErrPeerSnapshotRequired
	}
	return choice, err
}

// SelectBrowserRevision loads just the first matching version. The handler
// hydrates its body and checks live access before sending it.
func (r *DocumentRead) SelectBrowserRevision(ctx context.Context, ref, id string) ([]domain.DocumentRevision, error) {
	choice, err := r.browserHistoryChoice(ctx, DocumentReadRequest{Ref: ref, Suffix: true})
	if err != nil {
		return nil, err
	}
	revisions, err := legacyMetadataRecordField(ctx, choice.node, "Revisions")
	if err != nil || revisions.typ == nil {
		return nil, err
	}
	var selected []domain.DocumentRevision
	err = r.owner.nativeArray(ctx, revisions, func(_ int, node metadataLogicalNode) error {
		match, err := documentPointStringEqual(ctx, node, "ID", id)
		if err != nil || !match {
			return err
		}
		value, err := r.owner.node(ctx, node, true)
		if err != nil {
			return err
		}
		selected = []domain.DocumentRevision{value.Interface().(domain.DocumentRevision)}
		return ErrMetadataIterationDone
	})
	if errors.Is(err, ErrMetadataIterationDone) {
		err = nil
	}
	return selected, err
}

func (r *DocumentRead) loadRevisionPage(ctx context.Context, request DocumentReadRequest, start, limit int, summary bool) ([]domain.DocumentRevision, int, bool, error) {
	if r == nil || r.owner == nil || r.owner.source == nil {
		return nil, 0, false, errMetadataLogicalClosed
	}
	if start < 0 || limit < 1 || limit > 200 {
		return nil, 0, false, ErrMetadataRecordQuery
	}
	selectChoice := r.documentChoice
	if !r.InstalledSource() {
		selectChoice = r.browserHistoryChoice
	}
	choice, err := selectChoice(ctx, request)
	if err != nil {
		return nil, 0, false, err
	}
	if choice.id == "" || len(r.Data.Documents) != 1 || r.Data.Documents[0].ID != choice.id {
		return nil, 0, false, ErrMetadataRecordQuery
	}
	return r.revisionPageFromNode(ctx, choice.node, start, limit, summary)
}

func (r *DocumentRead) revisionPageFromNode(ctx context.Context, document metadataLogicalNode, start, limit int, summary bool) ([]domain.DocumentRevision, int, bool, error) {
	var fields []string
	if summary {
		fields = directoryOutputFields(reflect.TypeFor[domain.DocumentRevision](), "Content", "ContentState", "ContentData", "Offloaded")
	}
	directory := &DocumentDirectoryRead{owner: r.owner}
	var revisions []domain.DocumentRevision
	var total int
	var current bool
	document.sparse = true
	err := document.Children(ctx, func(field reflect.Value, child metadataLogicalNode) error {
		if field.String() != "Revisions" {
			return nil
		}
		count, present, err := metadataLogicalCollectionSize(ctx, child)
		if err != nil || !present {
			return err
		}
		total = count
		start = min(start, total)
		end := start + min(limit, total-start)
		revisions = make([]domain.DocumentRevision, 0, end-start)
		if start == end {
			return ErrMetadataIterationDone
		}
		return r.owner.nativeArray(ctx, child, func(index int, revision metadataLogicalNode) error {
			if index < start {
				return nil
			}
			var value reflect.Value
			var err error
			if summary {
				value, err = directory.header(ctx, revision, fields)
			} else {
				value, err = r.owner.node(ctx, revision, true)
			}
			if err != nil {
				return err
			}
			item := value.Interface().(domain.DocumentRevision)
			if summary && index == 0 {
				current, err = r.revisionIsCurrent(ctx, document, revision, item.Title)
				if err != nil {
					return err
				}
			}
			revisions = append(revisions, item)
			if index+1 == end {
				return ErrMetadataIterationDone
			}
			return nil
		})
	})
	if err != nil && !errors.Is(err, ErrMetadataIterationDone) {
		return nil, 0, false, err
	}
	return revisions, total, current, nil
}

func (r *DocumentRead) revisionIsCurrent(ctx context.Context, document, revision metadataLogicalNode, title string) (bool, error) {
	match, err := documentPointStringEqual(ctx, document, "Title", title)
	if err != nil || !match {
		return false, err
	}
	offloaded, err := legacyMetadataRecordField(ctx, revision, "Offloaded")
	if err != nil {
		return false, err
	}
	if offloaded.typ != nil {
		count, _, err := metadataLogicalCollectionSize(ctx, offloaded)
		if err != nil || count > 0 {
			return false, err
		}
	}
	// Only the first revision can be current. Its inline content is needed
	// for this comparison, but never returned by the summary projection.
	var current bool
	err = r.owner.withHeader(ctx, revision, []string{"Content"}, func(value reflect.Value) error {
		var err error
		current, err = documentPointStringEqual(ctx, document, "Content", value.Interface().(domain.DocumentRevision).Content)
		return err
	})
	return current, err
}

func (r *DocumentDirectoryValue) Close() {
	if r != nil {
		r.Document, r.RevisionError = domain.Document{}, nil
		r.owner.Close()
	}
}

func (r *DocumentDirectoryRead) Load(ctx context.Context, ordinal int) (*DocumentDirectoryValue, error) {
	return r.load(ctx, ordinal, true)
}

// LoadPageItem is Load without its per-item authority check (two SQL
// statements), for a response its caller holds back until one Validate after
// its last item. Every item comes from the read's one pinned source, so that
// check and the one that ended BeginDocumentDirectoryRead bound the whole
// response to the authority the read began with.
func (r *DocumentDirectoryRead) LoadPageItem(ctx context.Context, ordinal int) (*DocumentDirectoryValue, error) {
	return r.load(ctx, ordinal, false)
}

func (r *DocumentDirectoryRead) load(ctx context.Context, ordinal int, validate bool) (_ *DocumentDirectoryValue, err error) {
	proj, ok := r.visible[ordinal]
	if !ok || ordinal < 0 || ordinal >= len(r.nodes) {
		return nil, ErrMetadataRecordQuery
	}
	if validate || r.pinnedReader != nil {
		if err := r.Validate(ctx); err != nil {
			return nil, err
		}
	} else if r.owner == nil || r.owner.source == nil {
		return nil, errMetadataLogicalClosed
	}
	value := &DocumentDirectoryValue{owner: &ResourceRead{store: r.owner.store}}
	defer func() {
		if err != nil {
			value.Close()
		}
	}()
	decoded, err := value.owner.node(ctx, r.nodes[ordinal], true)
	if err != nil {
		return nil, err
	}
	value.Document = decoded.Interface().(domain.Document)
	value.Document.Favorite = proj.favorite
	value.Document.TeamIDs = proj.teamIDs
	value.Document.ProjectIDs = proj.projectIDs
	value.Document.IssueID = proj.issueID
	err = value.revisions(ctx, r.workspace)
	if errors.Is(err, ErrMetadataWorkBudget) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil, err
	}
	value.RevisionError, err = err, nil
	return value, nil
}

type documentDirectoryBodyBuffer struct {
	bytes.Buffer
	ctx   context.Context
	owner *ResourceRead
}

func (b *documentDirectoryBodyBuffer) Write(data []byte) (int, error) {
	if len(data) != 0 {
		if err := b.owner.reserve(b.ctx, uint64(len(data))*32); err != nil {
			return 0, err
		}
	}
	return b.Buffer.Write(data)
}

func (r *DocumentDirectoryValue) revisions(ctx context.Context, workspace string) error {
	bodies := map[string][]byte{}
	seen := map[string]bool{}
	for _, revision := range r.Document.Revisions {
		ref, found := revision.Offloaded["body"]
		if !found {
			continue
		}
		if seen[ref.Key] {
			continue
		}
		seen[ref.Key] = true
		if body, found := r.owner.store.db.content.cache.get(workspace + "/" + ref.Key); found {
			if err := r.owner.reserve(ctx, uint64(len(body))*32+4096); err != nil {
				return err
			}
			bodies[ref.Key] = body
			continue
		}
		buffer := &documentDirectoryBodyBuffer{ctx: ctx, owner: r.owner}
		err := r.streamRevisionBody(ctx, workspace, ref, buffer)
		if errors.Is(err, errOffloadedObjectMissing) || errors.Is(err, fs.ErrNotExist) || err != nil && (strings.Contains(strings.ToLower(err.Error()), "nosuchkey") || strings.Contains(strings.ToLower(err.Error()), "not found")) {
			continue
		}
		if err != nil {
			return err
		}
		body := buffer.Bytes()
		bodies[ref.Key] = body
		r.owner.store.db.content.cache.put(workspace+"/"+ref.Key, body)
	}
	for index := range r.Document.Revisions {
		revision := &r.Document.Revisions[index]
		ref, found := revision.Offloaded["body"]
		body, loaded := bodies[ref.Key]
		if !found || !loaded {
			continue
		}
		work, err := metadataAggregatePayloadJSONWork(ctx, body)
		if err != nil {
			return fmt.Errorf("document version %s: %w", revision.ID, err)
		}
		if work != 0 {
			if err := r.owner.reserve(ctx, work); err != nil {
				return err
			}
		}
		var fields struct {
			Content      string         `json:"content"`
			ContentState string         `json:"contentState"`
			ContentData  map[string]any `json:"contentData"`
		}
		if err := json.Unmarshal(body, &fields); err != nil {
			return fmt.Errorf("document version %s: %w", revision.ID, err)
		}
		revision.Content, revision.ContentState, revision.ContentData = fields.Content, fields.ContentState, fields.ContentData
		revision.Offloaded = nil
	}
	return nil
}

// The general streaming API rejects an empty key. The old typed revision
// loader still looks it up, including SQL-created rows with that literal key.
func (r *DocumentDirectoryValue) streamRevisionBody(ctx context.Context, workspace string, ref domain.ContentRef, dst io.Writer) error {
	s := r.owner.store
	if ref.Key != "" {
		return s.StreamOffloadedBody(ctx, workspace, ref, dst)
	}
	var size sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT LENGTH(data) FROM metadata_blobs WHERE workspace_key=? AND blob_key=?`, workspace, ref.Key).Scan(&size); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errOffloadedObjectMissing
		}
		return err
	}
	var source io.Reader
	if size.Valid {
		source = &offloadedChunkReader{ctx: ctx, reader: s.db, workspace: workspace, key: ref.Key, size: size.Int64}
	} else {
		if s.db.content.objects == nil {
			return errOffloadedObjectMissing
		}
		body, _, _, err := s.db.content.objects.Open(ctx, offloadedObjectKey(workspace, ref.Key))
		if err != nil {
			return err
		}
		defer body.Close()
		source = body
	}
	zipped, err := gzip.NewReader(offloadedContextReader{ctx, source})
	if err != nil {
		return err
	}
	defer zipped.Close()
	_, err = io.CopyBuffer(dst, offloadedContextReader{ctx, zipped}, make([]byte, 32<<10))
	return err
}
