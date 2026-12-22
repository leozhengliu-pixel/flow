package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
)

// ProjectDirectoryQueryRead owns the complete list page, without retaining
// fields stripped by ProjectListProjection. Close after the final response use.
type ProjectDirectoryQueryRead struct {
	Page     ProjectRecordPage
	owner    *ResourceRead
	rows     []*ResourceRead
	required map[string]bool
}

func (r *ProjectDirectoryQueryRead) Close() {
	if r == nil {
		return
	}
	r.Page = ProjectRecordPage{}
	for _, owner := range r.rows {
		owner.Close()
	}
	r.rows = nil
	r.required = nil
	if r.owner != nil {
		r.owner.Close()
	}
}

func newProjectDirectoryQueryRead(ctx context.Context, s *SQLiteStore, query ProjectRecordQuery) (*ProjectDirectoryQueryRead, error) {
	r := &ProjectDirectoryQueryRead{Page: ProjectRecordPage{Items: []domain.Project{}, Total: -1}, owner: &ResourceRead{store: s}}
	cost, err := metadataAggregatePayloadEncodingWork(ctx, reflect.ValueOf(query), 0)
	if err == nil {
		err = r.owner.reserve(ctx, uint64(cost)*2+256<<10)
	}
	if err != nil {
		r.Close()
		return nil, err
	}
	return r, nil
}

// BeginProjectDirectoryQuery preserves the raw directory adapter's cache,
// current installed generation, indexed read and canonical fallback choices.
func (s *SQLiteStore) BeginProjectDirectoryQuery(ctx context.Context, query ProjectRecordQuery) (_ *ProjectDirectoryQueryRead, err error) {
	if !s.BoundedMetadataEnabled() {
		page, err := s.QueryProjectDirectory(ctx, query)
		if err != nil {
			return nil, err
		}
		return &ProjectDirectoryQueryRead{Page: page}, nil
	}
	ctx = metadataLogicalUnpinnedContext(ctx)
	ctx = context.WithValue(ctx, metadataWorkLeaseKey{}, nil)
	if s.db == nil {
		return s.legacyProjectDirectoryQueryOwned(ctx, query)
	}
	current, usable, err := s.projectDirectoryInstalledSource(ctx, query.Workspace)
	if current != nil {
		current.Close()
	}
	if err != nil {
		return nil, err
	}
	if usable {
		return s.legacyProjectDirectoryQueryOwned(ctx, query)
	}
	status, statusErr := s.MetadataCatalogStatus(ctx, query.Workspace, "projects")
	if statusErr != nil || !status.Ready {
		return s.legacyProjectDirectoryQueryOwned(ctx, query)
	}
	candidate, candidateErr := s.canonicalProjectDirectoryQueryOwned(ctx, query, true)
	if candidateErr == nil {
		after, err := s.MetadataCatalogStatus(ctx, query.Workspace, "projects")
		if err == nil && after.Revision == status.Revision && after.Ready {
			return candidate, nil
		}
	}
	if candidate != nil {
		candidate.Close()
	}
	return s.legacyProjectDirectoryQueryOwned(ctx, query)
}

// BeginProjectDirectoryQueryWithAccess checks policy in the page's snapshot.
// Callers must validate access again after consuming the page and any related data.
func (s *SQLiteStore) BeginProjectDirectoryQueryWithAccess(ctx context.Context, access AccessContext, query ProjectRecordQuery) (_ *ProjectDirectoryQueryRead, err error) {
	issueAccess, _, err := s.ProjectDirectoryScope(access)
	if err != nil {
		return nil, err
	}
	if query.Workspace != access.policy.workspace {
		return nil, ErrAuthForbidden
	}
	if access.policy.selected() || access.policy.key != nil && access.policy.key.Actor == "app" {
		return nil, ErrMetadataCatalogGap
	}
	// A request pinned to one SQL snapshot (BeginIssueReadSnapshot) reads its
	// page there, in the snapshot its access was resolved in.
	tx, held := heldWorkspaceReader(ctx, s, query.Workspace)
	if !held {
		if err := requireUnpinnedWorkspace(ctx); err != nil {
			return nil, err
		}
		if tx, err = s.db.BeginTx(ctx, metadataReadOptions(s.dialect)); err != nil {
			return nil, err
		}
		defer tx.Rollback()
	}
	stamp, err := s.projectReadStamp(ctx, tx, access)
	if err != nil {
		return nil, err
	}
	ctx = context.WithValue(ctx, metadataWorkLeaseKey{}, nil)
	read, err := newProjectDirectoryQueryRead(ctx, s, query)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			read.Close()
		}
	}()
	if err := s.projectDirectoryPageAt(ctx, tx, stamp, query, read); err != nil {
		return nil, err
	}
	if err := read.overlayProjectDirectory(ctx, tx, query.Workspace); err != nil {
		return nil, err
	}
	issueQuery := IssueRecordQuery{Workspace: query.Workspace, Access: &issueAccess}
	counts := telemetry.Begin(ctx, telemetry.ProjectListIssueCounts)
	err = refreshProjectPageIssueCounts(ctx, tx, issueQuery, read.Page.Items)
	counts.End()
	if err != nil {
		return nil, err
	}
	if !held {
		if err := tx.Rollback(); err != nil {
			return nil, err
		}
	}
	return read, ctx.Err()
}

// heldWorkspaceReader is the SQL snapshot ctx pins for workspace, if any.
func heldWorkspaceReader(ctx context.Context, s *SQLiteStore, workspace string) (*sqlTx, bool) {
	held, ok := ctx.Value(workspaceReadKey{}).(workspaceRead)
	if !ok || held.database != s.db || held.workspace != workspace || held.reader == nil {
		return nil, false
	}
	return held.reader, true
}

func (s *SQLiteStore) projectDirectoryPageAt(ctx context.Context, tx *sqlTx, stamp copyStamp, query ProjectRecordQuery, read *ProjectDirectoryQueryRead) error {
	if s.BoundedMetadataEnabled() {
		source, err := s.retainInstalledSourceAt(ctx, query.Workspace, stamp)
		if err != nil {
			return err
		}
		read.owner.source = source
	} else {
		s.mu.RLock()
		installed := s.workspaces[query.Workspace]
		known, exact := s.copyRevisionLocked(query.Workspace)
		if exact && (copyStamp{known.workspaceID, known.revision}) == stamp {
			read.Page = filterProjectDirectory(installed.Projects, query)
			s.mu.RUnlock()
			return ctx.Err()
		}
		s.mu.RUnlock()
	}
	if read.owner.source == nil {
		var shape sql.NullString
		if err := s.db.scanAuthorizationRow(ctx, tx, telemetry.AuthorizationMetadataRoot, telemetry.SQL,
			`SELECT `+s.jsonText("data", "_flowCollections.projects")+` FROM workspace_states WHERE workspace_key=?`, []any{query.Workspace}, &shape); err != nil {
			return err
		}
		if shape.String == "array" {
			return read.queryRecords(ctx, tx, query, "workspace_metadata_records", "data")
		}
		// Older workspaces can keep the project collection in the root.
		if err := read.owner.recoverDirectorySource(ctx, tx, query.Workspace, stamp, []string{"workspace", "projects"}, false); err != nil {
			return err
		}
	}
	pager := newProjectDirectoryPager(read, query)
	err := read.owner.visitNative(ctx, "projects", func(_ int, node metadataLogicalNode) error {
		return pager.native(ctx, s, node, nil, nil)
	})
	if err != nil && !errors.Is(err, ErrMetadataIterationDone) {
		return err
	}
	pager.finish()
	return ctx.Err()
}

func (r *ProjectDirectoryQueryRead) reserveEncoding(ctx context.Context, value any) error {
	cost, err := metadataAggregatePayloadEncodingWork(ctx, reflect.ValueOf(value), 0)
	if err != nil {
		return err
	}
	return r.owner.reserve(ctx, uint64(cost)*2+4096)
}

func (s *SQLiteStore) projectDirectoryInstalledSource(ctx context.Context, workspace string) (*ResourceRead, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	// A policy-only recovery has no project snapshot. Preserve the literal
	// SQL fallback without hiding a missing source for a populated registry.
	s.mu.RLock()
	selected := workspace
	if selected == "" {
		selected = s.lastWorkspaceKey
	}
	data, found := s.workspaces[selected]
	s.metadataResidency.mu.Lock()
	policyOnly := found && data.Projects == nil && s.metadataResidency.logical[selected] == nil
	s.metadataResidency.mu.Unlock()
	s.mu.RUnlock()
	if policyOnly {
		return nil, false, ctx.Err()
	}
	installed, found, err := s.BeginInstalledMetadataRead(metadataLogicalUnpinnedContext(ctx), workspace)
	if err != nil || !found {
		return nil, false, err
	}
	defer installed.Close()
	source, err := installed.retainSource(ctx, installed.workspace)
	if err != nil {
		return nil, false, err
	}
	read := &ResourceRead{store: s, source: source}
	index, _, _ := metadataLogicalField("projects")
	missing, err := source.fields[index].isNil(ctx)
	if err != nil || missing {
		read.Close()
		return nil, false, err
	}
	return read, true, nil
}

func (s *SQLiteStore) legacyProjectDirectoryQueryOwned(ctx context.Context, query ProjectRecordQuery) (_ *ProjectDirectoryQueryRead, err error) {
	read, err := newProjectDirectoryQueryRead(ctx, s, query)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			read.Close()
		}
	}()
	if strings.TrimSpace(query.Workspace) == "" {
		return nil, ErrIssueQuery
	}
	cacheable := !slices.ContainsFunc(query.Filters, func(filter ProjectDirectoryFilter) bool { return filter.Field == "customers" })
	cacheKey := ""
	if cacheable {
		var hit bool
		read.Page, cacheKey, hit, err = s.cacheGetProjectQueryOwned(ctx, query, read.owner)
		if err != nil {
			return nil, err
		}
		if hit {
			return read, ctx.Err()
		}
		read.Page = ProjectRecordPage{Items: []domain.Project{}, Total: -1}
	}
	source, installed, err := s.projectDirectoryInstalledSource(ctx, query.Workspace)
	if err != nil {
		return nil, err
	}
	if installed {
		read.owner.source = source.source
		source.source = nil
		source.Close()
		pager := newProjectDirectoryPager(read, query)
		err = read.owner.visitNative(ctx, "projects", func(_ int, node metadataLogicalNode) error {
			return pager.native(ctx, s, node, nil, nil)
		})
		if errors.Is(err, ErrMetadataIterationDone) {
			err = nil
		}
		pager.finish()
		if err == nil {
			err = ctx.Err()
		}
		return read, err
	}
	canonical, err := s.canonicalProjectDirectoryQueryOwned(ctx, query, false)
	if err != nil {
		return nil, err
	}
	read.Close()
	read = canonical
	if cacheable {
		if err = s.cacheSetProjectQueryOwned(ctx, cacheKey, read.Page, read.owner); err != nil {
			return nil, err
		}
	}
	return read, ctx.Err()
}

type projectDirectoryPager struct {
	read                   *ProjectDirectoryQueryRead
	query, predicate       ProjectRecordQuery
	offset, limit, matched int
	fields                 []string
	splitPhase             int
	catalog                bool
	beforeMilestones       ProjectRecordQuery
	pendingMilestones      []projectDirectoryMilestone
}

func newProjectDirectoryPager(read *ProjectDirectoryQueryRead, query ProjectRecordQuery) *projectDirectoryPager {
	limit := query.Limit
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	predicate := query
	predicate.Cursor, predicate.Limit, predicate.IncludeTotal = "", 1, false
	return &projectDirectoryPager{read: read, query: query, predicate: predicate, limit: limit, offset: decodeProjectCursor(query.Cursor), fields: projectDirectoryPredicateFields(query)}
}

func (p *projectDirectoryPager) accepts(project domain.Project) (bool, bool) {
	if len(filterProjectDirectory([]domain.Project{project}, p.predicate).Items) == 0 {
		return false, false
	}
	p.matched++
	if p.matched <= p.offset {
		return false, false
	}
	if len(p.read.Page.Items) < p.limit {
		return true, false
	}
	p.read.Page.HasMore = true
	return false, !p.query.IncludeTotal
}

func (p *projectDirectoryPager) finish() {
	if p.query.IncludeTotal {
		p.read.Page.Total = int64(p.matched)
	}
	if p.read.Page.HasMore {
		p.read.Page.NextCursor = encodeProjectCursor(p.offset + len(p.read.Page.Items))
	}
}

func projectDirectoryPredicateFields(query ProjectRecordQuery) []string {
	fields := []string{}
	add := func(names ...string) {
		for _, name := range names {
			if !slices.Contains(fields, name) {
				fields = append(fields, name)
			}
		}
	}
	if query.Archived != "all" {
		add("ArchivedAt")
	}
	if len(query.TeamIDs) != 0 || !query.Admin && query.AllowedTeamIDs != nil {
		add("TeamIDs")
	}
	if strings.TrimSpace(query.Search) != "" {
		add("Name", "SlugID", "Summary")
	}
	for _, filter := range query.Filters {
		switch filter.Field {
		case "customers":
			add("ID")
		case "status":
			add("Status")
		case "priority":
			add("Priority")
		case "lead":
			add("Lead")
		case "members":
			add("MemberIDs")
		case "health":
			add("Health")
		case "dates":
			add("TargetDate")
		case "milestones":
			add("Milestones")
		case "labels":
			add("LabelIDs")
		case "teams":
			add("TeamIDs")
		case "project":
			add("ID", "SlugID", "PreviousSlugIDs")
		}
	}
	return fields
}

var projectDirectoryListFields = directoryOutputFields(reflect.TypeFor[domain.Project](),
	"Description", "Resources", "Comments", "CommentAttachments", "DescriptionRevisions",
	"IssueCountHistory", "ScopeHistory", "CompletedScopeHistory", "InProgressScopeHistory",
	"ProgressHistory", "UpdateSchedule", "Milestones")

// projectDirectoryNative decodes a project's directory header: fields, and
// with output the list fields. Status, lead and milestones decode from their
// own headers. One pass over the project's frame headers finds every child
// it decodes; a predicate that needs no field reads nothing (an opaque
// record still fails as its header pass would).
func projectDirectoryNative(ctx context.Context, owner *ResourceRead, node metadataLogicalNode, fields []string, output bool) (domain.Project, error) {
	if !output && len(fields) == 0 && !node.blocked {
		return domain.Project{}, ctx.Err()
	}
	header := &DocumentDirectoryRead{owner: owner}
	selected := slices.DeleteFunc(slices.Clone(fields), func(name string) bool { return name == "Milestones" || !output && (name == "Lead" || name == "Status") })
	var status, lead, milestones *metadataLogicalNode
	value, err := header.decodeHeaderVisiting(ctx, node, selected, false, func(name string, child metadataLogicalNode) error {
		switch {
		case !output && name == "Status" && slices.Contains(fields, "Status"):
			status = &child
		case !output && name == "Lead" && slices.Contains(fields, "Lead"):
			lead = &child
		case name == "Milestones" && (output || slices.Contains(fields, "Milestones")):
			milestones = &child
		}
		return nil
	})
	if err != nil {
		return domain.Project{}, err
	}
	project := value.Interface().(domain.Project)
	if status != nil {
		value, err := header.header(ctx, *status, []string{"ID", "Name", "Type"})
		if err != nil {
			return project, err
		}
		project.Status = value.Interface().(domain.ProjectStatus)
	}
	if lead != nil {
		if err := lead.Children(ctx, func(_ reflect.Value, user metadataLogicalNode) error {
			actor, err := header.header(ctx, user, []string{"ID"})
			if err == nil {
				value := actor.Interface().(domain.User)
				project.Lead = &value
			}
			return err
		}); err != nil {
			return project, err
		}
	}
	if milestones == nil {
		return project, ctx.Err()
	}
	isNil, err := milestones.isNil(ctx)
	if err != nil || isNil {
		return project, err
	}
	project.Milestones = []domain.ProjectMilestone{}
	milestoneFields := []string{"ID", "Name"}
	if output {
		milestoneFields = directoryOutputFields(reflect.TypeFor[domain.ProjectMilestone](), "Description", "DescriptionRevisions")
	}
	err = owner.nativeArray(ctx, *milestones, func(_ int, milestone metadataLogicalNode) error {
		value, err := header.header(ctx, milestone, milestoneFields)
		if err == nil {
			project.Milestones = append(project.Milestones, value.Interface().(domain.ProjectMilestone))
		}
		return err
	})
	return project, err
}

func (p *projectDirectoryPager) native(ctx context.Context, s *SQLiteStore, node metadataLogicalNode, core *domain.Project, directory *ResourceDirectoryRead) error {
	predicateOwner := &ResourceRead{store: s}
	defer predicateOwner.Close()
	project, err := projectDirectoryNative(ctx, predicateOwner, node, p.fields, false)
	if err != nil {
		return err
	}
	if core != nil {
		project.TeamIDs, project.LabelIDs = core.TeamIDs, core.LabelIDs
	}
	selected, stop := p.accepts(project)
	if stop {
		return ErrMetadataIterationDone
	}
	if !selected {
		return nil
	}
	output := &ResourceRead{store: s}
	item, err := projectDirectoryNative(ctx, output, node, projectDirectoryListFields, true)
	if err == nil && core != nil {
		owned := &ResourceDirectoryValue{Project: item, owner: output}
		for _, pair := range []resourceDirectoryIDs{
			{&owned.Project.TeamIDs, core.TeamIDs}, {&owned.Project.Initiatives, core.Initiatives},
			{&owned.Project.LabelIDs, core.LabelIDs}, {&owned.Project.DependencyIDs, core.DependencyIDs},
			{&owned.Project.Customers, core.Customers},
		} {
			if err = owned.copyIDs(ctx, pair.target, pair.source); err != nil {
				break
			}
		}
		owned.Project.Progress, owned.Project.IssueCount = core.Progress, core.IssueCount
		if err == nil && directory.key != nil && (directory.key.TeamRestriction == "selected" || directory.key.TeamRestriction == "" && len(directory.key.TeamIDs) > 0) {
			for _, user := range []*domain.User{owned.Project.Creator, owned.Project.Lead} {
				if user != nil {
					RedactUserTeams(user, func(id string) bool { return slices.Contains(directory.key.TeamIDs, id) })
				}
			}
		}
		item = owned.Project
	}
	if err != nil {
		output.Close()
		return err
	}
	p.read.Page.Items = append(p.read.Page.Items, item)
	p.read.rows = append(p.read.rows, output)
	return nil
}

// QueryProjectDirectory pages the already-projected occurrence graph. Full
// connection Load is deliberately avoided: it materializes stripped details.
func (r *ResourceDirectoryRead) QueryProjectDirectory(ctx context.Context, query ProjectRecordQuery) (_ *ProjectDirectoryQueryRead, err error) {
	if r == nil || r.owner == nil || r.owner.source == nil || r.kind != "projects" {
		return nil, ErrMetadataRecordQuery
	}
	if err := r.prepare(); err != nil {
		return nil, err
	}
	read, err := newProjectDirectoryQueryRead(ctx, r.owner.store, query)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			read.Close()
		}
	}()
	pager := newProjectDirectoryPager(read, query)
	for _, project := range r.Data.Projects {
		ordinal, lookupErr := r.ordinal("projects", project.Name, project.ID)
		if lookupErr != nil {
			return nil, lookupErr
		}
		if err = pager.native(ctx, r.owner.store, r.nodes["projects"][ordinal], &project, r); err != nil {
			if errors.Is(err, ErrMetadataIterationDone) {
				err = nil
				break
			}
			return nil, err
		}
	}
	pager.finish()
	if err := r.Validate(ctx); err != nil {
		return nil, err
	}
	return read, nil
}

type projectDirectorySQLHeader struct {
	key  string
	blob bool
	size int64
	data []byte
}

func (s *SQLiteStore) canonicalProjectDirectoryQueryOwned(ctx context.Context, query ProjectRecordQuery, catalog bool) (_ *ProjectDirectoryQueryRead, err error) {
	read, err := newProjectDirectoryQueryRead(ctx, s, query)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			read.Close()
		}
	}()
	var tx *sqlTx
	if held, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); !catalog && ok && held.database == s.db {
		tx = held.reader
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
	if catalog {
		var phase int
		var omissions int64
		if err := tx.QueryRowContext(ctx, `SELECT phase,omissions FROM metadata_catalog_collections WHERE workspace_key=? AND field='projects'`, query.Workspace).Scan(&phase, &omissions); err != nil {
			return nil, err
		}
		if phase != 2 || omissions != 0 {
			return nil, ErrMetadataCatalogGap
		}
	}
	table, payload := "workspace_metadata_records", "data"
	if catalog {
		table, payload = "metadata_catalog", "summary"
	}
	if err := read.queryRecords(ctx, tx, query, table, payload); err != nil {
		return nil, err
	}
	if len(read.required) > 0 {
		if err := read.overlayProjectDirectory(ctx, tx, query.Workspace); err != nil {
			return nil, err
		}
	}
	return read, ctx.Err()
}

func (read *ProjectDirectoryQueryRead) queryRecords(ctx context.Context, tx *sqlTx, query ProjectRecordQuery, table, payload string) error {
	s := read.owner.store
	pager := newProjectDirectoryPager(read, query)
	pager.catalog = table == "metadata_catalog"
	if table == "workspace_metadata_records" && s.db.projectSplitReads.Load() {
		phase, err := projectCatalogPhase(ctx, tx, query.Workspace)
		if err != nil {
			return err
		}
		pager.splitPhase = phase
		if phase >= projectSplitCompact && slices.Contains(pager.fields, "Milestones") {
			// Authorize and narrow candidates before fetching any child.
			pager.beforeMilestones = pager.predicate
			pager.beforeMilestones.Filters = slices.DeleteFunc(slices.Clone(pager.predicate.Filters), func(f ProjectDirectoryFilter) bool { return f.Field == "milestones" })
		}
	}
	cursor := &ResourceRead{store: s}
	defer cursor.Close()
	length := cursor.byteLength("record_key")
	from := table
	if tx.dialect == "mysql" && table == "workspace_metadata_records" {
		from += " FORCE INDEX (workspace_metadata_order_idx)"
	}
	var maxKey int64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX("+length+"),0) FROM "+from+" WHERE workspace_key=? AND field='projects'", query.Workspace).Scan(&maxKey); err != nil {
		return err
	}
	if maxKey < 0 || maxKey > (int64(metadataWorkBytes())-4096)/16 {
		return ErrMetadataWorkBudget
	}
	// Ship small records alongside their locators. Larger rows keep the
	// chunked parser so the transport never holds an unbounded result page.
	const inlineBytes = 8 << 10
	rowCost := uint64(maxKey)*16 + 512 + 2*inlineBytes
	width := min(128, max(1, int((3<<20)/rowCost)))
	// Wider records up to a quarter of a batch arrive in batches
	// (fillProjectDirectoryRecords); the reservation is the same whatever the
	// records hold.
	if err := cursor.reserve(ctx, uint64(width)*rowCost+128<<10+2*projectDirectoryBatchBytes+uint64(projectDirectoryBatchKeys)*(uint64(maxKey)*2+64)); err != nil {
		return err
	}
	keyType := "'text'"
	if s.dialect == "sqlite" {
		keyType = "typeof(record_key)"
	}
scan:
	for offset := 0; ; {
		rows, err := tx.QueryContext(ctx, "SELECT CASE WHEN "+length+"<=? THEN record_key ELSE NULL END,"+keyType+","+cursor.byteLength(payload)+
			",CASE WHEN "+cursor.byteLength(payload)+"<=? THEN "+payload+" ELSE NULL END"+
			" FROM "+from+" WHERE workspace_key=? AND field='projects' ORDER BY collection_order,record_key LIMIT "+strconv.Itoa(width)+" OFFSET "+strconv.Itoa(offset), maxKey, inlineBytes, query.Workspace)
		if err != nil {
			return err
		}
		headers := make([]projectDirectorySQLHeader, 0, width)
		for rows.Next() {
			var key sql.NullString
			var storage string
			var header projectDirectorySQLHeader
			if err := rows.Scan(&key, &storage, &header.size, &header.data); err != nil {
				rows.Close()
				return err
			}
			if !key.Valid || int64(len(key.String)) > maxKey || header.size < 0 {
				rows.Close()
				return ErrConcurrentWrite
			}
			header.key, header.blob = key.String, storage == "blob"
			headers = append(headers, header)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		for index := range headers {
			if headers[index].data == nil {
				if err := fillProjectDirectoryRecords(ctx, tx, s.dialect, query.Workspace, table, payload, cursor.byteLength(payload), headers[index:]); err != nil {
					return err
				}
			}
			err := pager.canonical(ctx, s, tx, query.Workspace, table, payload, headers[index])
			headers[index].data = nil
			if err != nil {
				if errors.Is(err, ErrMetadataIterationDone) {
					break scan
				}
				return err
			}
		}
		if len(headers) < width {
			break
		}
		offset += len(headers)
	}
	if err := pager.loadPendingMilestones(ctx); err != nil {
		return err
	}
	pager.finish()
	return ctx.Err()
}

// A directory page fetches records over the inline size in batches of at
// most projectDirectoryBatchBytes and projectDirectoryBatchKeys, each record
// at most a quarter of a batch; larger records stay paged (canonical).
const (
	projectDirectoryBatchBytes = MetadataRecordPageMaxBytes
	projectDirectoryBatchKeys  = 64
)

// fillProjectDirectoryRecords fetches, in one query, the bodies of the next
// records of headers that have none and fit a batch, from headers[0] on,
// instead of one query per record. A record whose size changed since its
// header was read keeps no body: canonical then reads it in pages and
// reports the concurrent write as before.
func fillProjectDirectoryRecords(ctx context.Context, tx *sqlTx, dialect, workspace, table, payload, length string, headers []projectDirectorySQLHeader) error {
	limit := int64(projectDirectoryBatchBytes / 4)
	if headers[0].size > limit {
		return nil
	}
	var total int64
	wanted := map[string]int{}
	locators := []any{}
	for index, header := range headers {
		if len(locators) == projectDirectoryBatchKeys {
			break
		}
		if header.data != nil || header.size > limit {
			continue
		}
		if total+header.size > projectDirectoryBatchBytes {
			break
		}
		if _, duplicate := wanted[header.key]; duplicate {
			continue
		}
		total += header.size
		wanted[header.key] = index
		locator := any(header.key)
		if dialect == "sqlite" && header.blob {
			locator = []byte(header.key)
		}
		locators = append(locators, locator)
	}
	args := append([]any{limit, workspace}, locators...)
	rows, err := tx.QueryContext(ctx, "SELECT record_key,"+length+",CASE WHEN "+length+"<=? THEN "+payload+" ELSE NULL END FROM "+table+
		" WHERE workspace_key=? AND field='projects' AND record_key IN (?"+strings.Repeat(",?", len(locators)-1)+")", args...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var key, data []byte
		var size int64
		if err := rows.Scan(&key, &size, &data); err != nil {
			rows.Close()
			return err
		}
		if index, ok := wanted[string(key)]; ok && size == headers[index].size && int64(len(data)) == size {
			headers[index].data = data
		}
	}
	return errors.Join(rows.Err(), rows.Close())
}

func projectDirectoryJSONFields(projectFields []string, output bool) map[reflect.Type][]string {
	fields := map[reflect.Type][]string{
		reflect.TypeFor[domain.Project]():          projectFields,
		reflect.TypeFor[domain.ProjectStatus]():    directoryOutputFields(reflect.TypeFor[domain.ProjectStatus]()),
		reflect.TypeFor[domain.User]():             {"ID"},
		reflect.TypeFor[domain.ActorBot]():         directoryOutputFields(reflect.TypeFor[domain.ActorBot]()),
		reflect.TypeFor[domain.ProjectMilestone](): {"ID", "Name"},
	}
	if output {
		fields[reflect.TypeFor[domain.User]()] = directoryOutputFields(reflect.TypeFor[domain.User](), "Via")
		fields[reflect.TypeFor[domain.ProjectMilestone]()] = directoryOutputFields(reflect.TypeFor[domain.ProjectMilestone](), "Description", "DescriptionRevisions")
	} else {
		fields[reflect.TypeFor[domain.ProjectStatus]()] = []string{"ID", "Name", "Type"}
	}
	return fields
}

func (p *projectDirectoryPager) canonical(ctx context.Context, s *SQLiteStore, tx *sqlTx, workspace, table, payload string, header projectDirectorySQLHeader) (err error) {
	cursor := &ResourceRead{store: s}
	defer cursor.Close()
	if header.data != nil && int64(len(header.data)) == header.size {
		return p.projectJSON(ctx, cursor, tx, header.key, bytes.NewReader(header.data), header.size)
	}
	// Each SQLite SUBSTR walks the record's overflow pages. Read wide
	// records in bounded pages to avoid repeating that work for every parser
	// buffer, while keeping the body out of the directory's retained heap.
	const pageBytes = MetadataRecordPageMaxBytes
	if err := cursor.reserve(ctx, pageBytes*4+128<<10); err != nil {
		return err
	}
	spool, err := newMetadataLogicalRecordSpool(s.metadataLogicalScratchContext(ctx, workspace))
	if err != nil {
		return taskIssueSpoolError(err)
	}
	defer func() {
		if closeErr := spool.Close(); closeErr != nil {
			if errors.Is(err, ErrMetadataIterationDone) {
				err = closeErr
			} else {
				err = errors.Join(err, closeErr)
			}
		}
	}()
	if !spool.CanAppend(header.size) {
		return ErrMetadataWorkBudget
	}
	locator := any(header.key)
	if s.dialect == "sqlite" && header.blob {
		locator = []byte(header.key)
	}
	column := payload
	if s.dialect == "sqlite" {
		column = "CAST(" + payload + " AS BLOB)"
	}
	for offset := int64(0); offset < header.size; {
		size := min(int64(pageBytes), header.size-offset)
		var chunk []byte
		if err := tx.QueryRowContext(ctx, "SELECT CASE WHEN "+cursor.byteLength(payload)+"=? THEN SUBSTR("+column+",?,?) ELSE NULL END FROM "+table+
			" WHERE workspace_key=? AND field='projects' AND record_key=?", header.size, offset+1, size, workspace, locator).Scan(&chunk); err != nil {
			return err
		}
		if int64(len(chunk)) != size {
			return ErrConcurrentWrite
		}
		if _, err := spool.Write(chunk); err != nil {
			return taskIssueSpoolError(err)
		}
		offset += size
	}
	return p.projectJSON(ctx, cursor, tx, header.key, spool, header.size)
}

func (p *projectDirectoryPager) projectJSON(ctx context.Context, cursor *ResourceRead, tx *sqlTx, id string, input io.ReaderAt, size int64) error {
	part := metadataCollectionRange{size: size}
	parser := taskIssueJSON{ctx: ctx, input: input, owner: cursor, fields: projectDirectoryJSONFields(p.fields, false)}
	// One pass checks the record and finds its fields. The histories and bodies
	// a list leaves out are most of a record, and are not read again.
	fields, err := parser.validateFields(part, reflect.TypeFor[domain.Project](), 0, true)
	if err != nil {
		return err
	}
	var predicate domain.Project
	if err := parser.projectFields(part, fields, reflect.ValueOf(&predicate).Elem()); err != nil {
		return err
	}
	// The catalog already includes the milestone projection. A raw
	// fallback (including omitted summaries) must see the same names and
	// IDs before advancing the cursor, even during mixed-format scans.
	var shape *projectSplitParentShape
	var display *projectSplitDisplayRefs
	if p.splitPhase >= projectSplitCompact {
		if err := cursor.reserve(ctx, 128<<10); err != nil {
			return err
		}
		index, err := projectSplitCompactHeader(ctx, legacySessionJSONPart{input, 0, size}, id, p.splitPhase)
		if err != nil {
			return err
		}
		if index.compact {
			shape = &index.marker.shape
			display = index.display
			if display != nil {
				display.projectShell(&predicate)
			}
		}
	}
	var milestones *ResourceRead
	load := func() ([]domain.ProjectMilestone, error) {
		milestones = &ResourceRead{store: cursor.store}
		reader := projectSplitMilestoneReader{owner: milestones, tx: tx, workspace: p.query.Workspace, project: id}
		return reader.directoryMilestones(ctx, *shape)
	}
	defer func() {
		if milestones != nil {
			milestones.Close()
		}
	}()
	if shape != nil && slices.Contains(p.fields, "Milestones") {
		if len(filterProjectDirectory([]domain.Project{predicate}, p.beforeMilestones).Items) == 0 {
			return nil
		}
		var err error
		predicate.Milestones, err = load()
		if err != nil {
			return err
		}
	}
	selected, stop := p.accepts(predicate)
	if stop {
		return ErrMetadataIterationDone
	}
	if !selected {
		return nil
	}
	output := &ResourceRead{store: cursor.store}
	parser.owner = output
	parser.fields = projectDirectoryJSONFields(append(slices.Clone(projectDirectoryListFields), "Milestones"), true)
	var project domain.Project
	if err := parser.projectFields(part, fields, reflect.ValueOf(&project).Elem()); err != nil {
		output.Close()
		return err
	}
	required := display != nil && (display.leadID != "" || display.creator)
	if display != nil {
		if err := output.reserve(ctx, 4096); err != nil {
			output.Close()
			return err
		}
		display.projectShell(&project)
	} else if p.catalog && cursor.store.db.projectSplitReads.Load() {
		fields, err := projectBackfillFields(ctx, legacySessionJSONPart{input, 0, size}, projectCatalogDisplayKey)
		if err != nil {
			output.Close()
			return err
		}
		required = fields[projectCatalogDisplayKey].input != nil
	}
	if required {
		if err := p.read.requireProjectDisplay(project); err != nil {
			output.Close()
			return err
		}
	}
	if shape != nil {
		if milestones != nil {
			project.Milestones = predicate.Milestones
		} else if shape.milestones <= 1 {
			var err error
			project.Milestones, err = reserveDirectoryMilestones(ctx, output, *shape)
			if err != nil {
				output.Close()
				return err
			}
			p.pendingMilestones = append(p.pendingMilestones, projectDirectoryMilestone{
				reader: projectSplitMilestoneReader{owner: output, tx: tx, workspace: p.query.Workspace, project: id},
				index:  len(p.read.Page.Items), count: shape.milestones,
			})
		} else {
			var err error
			project.Milestones, err = load()
			if err != nil {
				output.Close()
				return err
			}
		}
		if milestones != nil {
			p.read.rows = append(p.read.rows, milestones)
			milestones = nil
		}
	}
	p.read.Page.Items = append(p.read.Page.Items, project)
	p.read.rows = append(p.read.rows, output)
	return ctx.Err()
}
