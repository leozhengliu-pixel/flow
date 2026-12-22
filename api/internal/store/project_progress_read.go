package store

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"
	"time"

	"flow/api/internal/domain"
)

const ProjectProgressMaxPage = 256

type ProjectProgressWindow struct {
	From, To, Before time.Time
	Limit            int
}

func (w ProjectProgressWindow) includes(date time.Time) bool {
	date = utcDay(date)
	return (w.From.IsZero() || !date.Before(w.From)) && (w.To.IsZero() || !date.After(w.To)) && (w.Before.IsZero() || date.Before(w.Before))
}

type ProjectProgressRead struct {
	History domain.ProjectProgressHistory
	owner   *ResourceRead
}

func (r *ProjectProgressRead) Close() { r.owner.Close() }

// BeginProjectProgressRead selects the same project and team authority as a
// project detail read by ID. The policy and the history use one SQL snapshot.
// A request with a pinned read owns its transaction and must validate the
// live credential and epoch after ending the read, before sending the page.
// An empty principal is reserved for the server's auth-disabled fixture mode.
func (s *SQLiteStore) BeginProjectProgressRead(ctx context.Context, workspace, principal string, key *domain.APIKey, id string, window ProjectProgressWindow) (_ *ProjectProgressRead, err error) {
	if window.Limit < 1 || window.Limit > ProjectProgressMaxPage || !window.To.IsZero() && window.To.Before(window.From) {
		return nil, ErrMetadataRecordQuery
	}
	if workspace == "" && principal == "" && key == nil {
		s.mu.RLock()
		workspace = s.lastWorkspaceKey
		s.mu.RUnlock()
	}
	if workspace == "" || id == "" || principal == "" && key != nil {
		return nil, sql.ErrNoRows
	}
	owner := &ResourceRead{store: s}
	defer func() {
		if err != nil {
			owner.Close()
		}
	}()
	if err := owner.reserve(ctx, 2<<20); err != nil {
		return nil, err
	}
	snapshot := ctx
	var tx *sqlTx
	binding, pinned := ctx.Value(issueRecordSQLSnapshotKey{}).(issueReadBinding)
	if pinned {
		held, ok := ctx.Value(workspaceReadKey{}).(workspaceRead)
		if !ok || held.workspace != workspace || !binding.matches(s, held) {
			return nil, ErrPeerSnapshotRequired
		}
		if principal == "" || strings.HasPrefix(principal, "app_") || key != nil && key.Actor == "app" {
			return nil, ErrAuthForbidden
		}
		tx = held.reader
	} else {
		tx, err = s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		snapshot = context.WithValue(ctx, workspaceReadKey{}, workspaceRead{database: s.db, workspace: workspace, reader: tx})
	}
	var access AccessContext
	if principal != "" {
		access, err = s.ResolveAccess(snapshot, workspace, principal, key)
		if err != nil {
			return nil, err
		}
	}
	p := access.policy
	if pinned && (p == nil || p.stamp != binding.stamp) {
		return nil, ErrPeerSnapshotRequired
	}
	read := &ProjectProgressRead{owner: owner}
	page := newProgressWindowPage(window)
	allowed := func(project domain.Project) bool {
		return p == nil || p.projectAllowed(project) && (!p.selected() || slices.ContainsFunc(project.TeamIDs, p.teamAllowed))
	}
	redacted := func(project domain.Project) bool {
		return p != nil && p.selected() && slices.ContainsFunc(project.TeamIDs, func(team string) bool { return !p.teamAllowed(team) })
	}
	// Keep phase, storage shape, team visibility and history on the same
	// snapshot. Fold phase into the existing root lookup.
	var shape sql.NullString
	var present, phase int
	if err := tx.QueryRowContext(snapshot, `SELECT `+s.jsonText("data", metadataCollectionsKey+".projects")+`, CASE WHEN `+s.jsonText("data", "projects")+` IS NULL THEN 0 ELSE 1 END,
		COALESCE((SELECT phase FROM project_split_state WHERE workspace_id=workspace_states.workspace_id),0)
		FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&shape, &present, &phase); err != nil {
		return nil, err
	}
	inline := present == 1 && shape.String != "array"
	if phase < projectSplitEmbedded || phase > projectSplitComplete || phase >= projectSplitReadRows && inline {
		return nil, ErrBoundedMetadataCoverage
	}
	authorize := func(project domain.Project, load func() error) error {
		if project.ID != id || p != nil && !p.projectVisible(project) {
			return nil
		}
		if !allowed(project) {
			return ErrAuthForbidden
		}
		if !redacted(project) {
			if err := load(); err != nil {
				return err
			}
		}
		return ErrMetadataIterationDone
	}
	visit := func(input io.ReaderAt, size int64) error {
		var project domain.Project
		header := &ResourceRead{store: s}
		defer header.Close()
		parser := taskIssueJSON{ctx: snapshot, input: input, owner: header, fields: map[reflect.Type][]string{
			reflect.TypeFor[domain.Project](): {"ID", "TeamIDs"},
		}}
		if err := parser.project(metadataCollectionRange{size: size}, reflect.ValueOf(&project).Elem(), 0); err != nil {
			return err
		}
		return authorize(project, func() error { return page.readJSON(snapshot, input, size) })
	}
	switch {
	case phase >= projectSplitReadRows:
		project, errHead := owner.readProjectSplitAuthority(snapshot, tx, workspace, id)
		if errHead != nil {
			return nil, errHead
		}
		err = authorize(project, func() error {
			if phase == projectSplitReadRows {
				return owner.readProjectSplitWindow(snapshot, tx, workspace, id, page)
			}
			mask := allProjectProgressFields
			err := owner.withProjectSplitHeader(snapshot, tx, workspace, id, phase, func(_ legacySessionJSONPart, index *projectSplitCompactIndex) error {
				if index.compact {
					mask = index.marker.mask
				}
				return nil
			})
			if err != nil {
				return err
			}
			return owner.readProjectSplitMaskedWindow(snapshot, tx, workspace, id, page, mask)
		})
	case inline:
		err = owner.visitInlineProgressProjects(snapshot, tx, workspace, visit)
	default:
		err = owner.withProgressRecord(snapshot, tx, workspace, id, visit)
	}
	if err == nil {
		err = sql.ErrNoRows
	}
	if !errors.Is(err, ErrMetadataIterationDone) {
		return nil, err
	}
	if !pinned {
		if err := tx.Rollback(); err != nil {
			return nil, err
		}
		if p != nil {
			if err := s.ValidateAccess(ctx, access); err != nil {
				return nil, err
			}
		}
	}
	read.History = page.history()
	return read, ctx.Err()
}

// Inline collections can have duplicate IDs. Visit records in their native
// order without decoding any other collection in the inline root.
func (r *ResourceRead) visitInlineProgressProjects(ctx context.Context, tx *sqlTx, workspace string, visit func(io.ReaderAt, int64) error) error {
	var size int64
	if err := tx.QueryRowContext(ctx, `SELECT `+r.byteLength("data")+` FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&size); err != nil {
		return err
	}
	snapshot := &metadataCollectionSnapshot{store: r.store, tx: tx, workspace: workspace}
	snapshot.root = &metadataSnapshotReaderAt{ctx: ctx, snapshot: snapshot, size: size}
	read := &MetadataCollectionRead{ctx: ctx, snapshot: snapshot, rootSize: size, collections: map[string]*metadataDetachedCollection{
		"projects": {array: true, inlineNil: true},
	}}
	defer read.Close()
	if err := read.scanRoot(nil); err != nil {
		return err
	}
	field := read.collections["projects"]
	if field.inlineNil {
		return nil
	}
	defer snapshot.readScope()()
	return read.scanner(field.inline).array(func(part metadataCollectionRange) error {
		return visit(io.NewSectionReader(snapshot.root, part.offset, part.size), part.size)
	}, 0)
}

// One row may contain a large description and five legacy arrays. Transfer
// large rows in chunks and materialize only the requested tuples.
func (r *ResourceRead) withProgressRecord(ctx context.Context, tx *sqlTx, workspace, id string, visit func(io.ReaderAt, int64) error) error {
	return r.withProjectParentRecord(ctx, tx, workspace, id, 0, visit)
}

func (r *ResourceRead) withProjectParentRecord(ctx context.Context, tx *sqlTx, workspace, id string, pageBytes int, visit func(io.ReaderAt, int64) error) error {
	length := r.byteLength("data")
	var size int64
	var raw []byte
	err := tx.QueryRowContext(ctx, "SELECT "+length+",CASE WHEN "+length+"<=? THEN data ELSE NULL END FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND "+r.store.metadataRecordKeyEquals("record_key", "?"), MetadataRecordPageMaxBytes, workspace, id).Scan(&size, &raw)
	if err != nil {
		return err
	}
	if size < 1 || size > 64<<20 {
		return ErrMetadataWorkBudget
	}
	if raw != nil {
		return visit(bytes.NewReader(raw), size)
	}
	spool, err := newMetadataLogicalRecordSpool(r.store.metadataLogicalScratchContext(ctx, workspace))
	if err != nil {
		return err
	}
	defer spool.Close()
	if err := spool.checkAppend(size); err != nil {
		return err
	}
	reader := &canonicalMetadataReader{ctx: ctx, tx: tx, workspace: workspace, key: RecordKey{Kind: "projects", ID: id}, size: size, pageBytes: pageBytes}
	count, err := io.CopyBuffer(spool, reader, make([]byte, metadataRecordChunkBytes))
	if err != nil {
		return err
	}
	if count != size {
		return io.ErrUnexpectedEOF
	}
	return visit(spool, size)
}

var projectProgressJSONFields = [...]string{"issueCountHistory", "scopeHistory", "completedScopeHistory", "inProgressScopeHistory", "progressHistory"}

// Legacy metadata loads still read full project headers. Project history is
// excluded before SQL transfers the rows, including on a cold cache fill.
func projectRecordWithoutProgressSQL(dialect string) string {
	fields := append(slices.Clone(projectProgressJSONFields[:]), "_flowProgressCompact")
	paths := func(prefix string) string { return "'" + prefix + strings.Join(fields, "','"+prefix) + "'" }
	switch dialect {
	case "mysql":
		return `CAST(JSON_REMOVE(CONVERT(data USING utf8mb4),` + paths("$.") + `) AS BINARY)`
	case "postgres":
		return `convert_to((flow_utf8(data)::jsonb - ARRAY[` + paths("") + `])::text,'UTF8')`
	default:
		return `CAST(json_remove(CAST(data AS TEXT),` + paths("$.") + `) AS BLOB)`
	}
}

func firstProjectProgressSampleSQL(dialect string) string {
	switch dialect {
	case "mysql":
		return `JSON_EXTRACT(CONVERT(data USING utf8mb4),'$.progressHistory[0]')`
	case "postgres":
		return `(flow_utf8(data)::jsonb #> '{progressHistory,0}')`
	default:
		return `json_type(CAST(data AS TEXT),'$.progressHistory[0]')`
	}
}

func (s *SQLiteStore) pendingProjectProgressIDs(ctx context.Context, workspace string) ([]string, error) {
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	inline, err := metadataFieldStoredInline(ctx, tx, s.dialect, workspace, "projects")
	if err != nil {
		return nil, err
	}
	var ids []string
	if inline {
		owner := &ResourceRead{store: s}
		defer owner.Close()
		err := owner.visitInlineProgressProjects(ctx, tx, workspace, func(input io.ReaderAt, size int64) error {
			var id string
			var history bool
			scanner := progressRecordScanner(ctx, input, metadataCollectionRange{size: size})
			err := scanner.object(func(key, value metadataCollectionRange) error {
				if key.size > 256 {
					return nil
				}
				var name string
				if err := decodeProgressJSONPart(input, key, &name); err != nil {
					return err
				}
				switch name {
				case "id":
					return decodeProgressJSONPart(input, value, &id)
				case "progressHistory":
					err := progressRecordScanner(ctx, input, value).array(func(metadataCollectionRange) error {
						history = true
						return ErrMetadataIterationDone
					}, 0)
					if err != nil && !errors.Is(err, ErrMetadataIterationDone) {
						return err
					}
				}
				return nil
			}, 0)
			if !history {
				ids = append(ids, id)
			}
			return err
		})
		slices.Sort(ids)
		return slices.Compact(ids), err
	}
	condition := firstProjectProgressSampleSQL(s.dialect) + " IS NULL"
	if s.db.projectSplitReads.Load() {
		marker := s.jsonText("data", projectSplitCompactKey)
		condition = "((" + marker + " IS NULL AND " + condition + ") OR (" + marker + " IS NOT NULL AND " + s.compactProgressFilter(false, true) + "))"
	}
	rows, err := tx.QueryContext(ctx, `SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND `+condition, workspace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, rows.Err()
}

type projectMetadataHeader domain.Project

type skippedProjectProgress struct{}

func (*skippedProjectProgress) UnmarshalJSON([]byte) error { return nil }

func (p *projectMetadataHeader) UnmarshalJSON(raw []byte) error {
	return json.Unmarshal(raw, &struct {
		*domain.Project
		IssueCountHistory      skippedProjectProgress `json:"issueCountHistory"`
		ScopeHistory           skippedProjectProgress `json:"scopeHistory"`
		CompletedScopeHistory  skippedProjectProgress `json:"completedScopeHistory"`
		InProgressScopeHistory skippedProjectProgress `json:"inProgressScopeHistory"`
		ProgressHistory        skippedProjectProgress `json:"progressHistory"`
		ProgressHistoryCompact skippedProjectProgress `json:"_flowProgressCompact"`
	}{Project: (*domain.Project)(p)})
}

func decodeMetadataRoot(raw []byte, data *domain.Bootstrap, omitHistory bool) error {
	if !omitHistory {
		return unmarshalMetadataRecord(raw, data)
	}
	value := struct {
		*domain.Bootstrap
		Projects []projectMetadataHeader `json:"projects"`
	}{Bootstrap: data}
	if err := unmarshalMetadataRecord(raw, &value); err != nil {
		return err
	}
	if value.Projects != nil {
		data.Projects = make([]domain.Project, len(value.Projects))
		for i, project := range value.Projects {
			data.Projects[i] = domain.Project(project)
		}
	}
	return nil
}

type progressPointPage struct {
	points []domain.ProjectProgressHistoryPoint
	next   int
}

func (p *progressPointPage) append(point domain.ProjectProgressHistoryPoint, capacity int) {
	if len(p.points) < capacity {
		p.points = append(p.points, point)
		return
	}
	p.points[p.next] = point
	p.next = (p.next + 1) % capacity
}

type progressWindowPage struct {
	window ProjectProgressWindow
	series [5]progressPointPage
}

func newProgressWindowPage(window ProjectProgressWindow) *progressWindowPage {
	page := &progressWindowPage{window: window}
	for i := range page.series {
		page.series[i].points = make([]domain.ProjectProgressHistoryPoint, 0, window.Limit+1)
	}
	return page
}

func (p *progressWindowPage) append(series int, point domain.ProjectProgressHistoryPoint) {
	if p.window.includes(point.Date) {
		p.series[series].append(point, p.window.Limit+1)
	}
}

func (p *progressWindowPage) expand(points []domain.ProjectProgressHistoryPoint) error {
	if len(points) == 0 || len(points) > maxCompactProgressPoints {
		return ErrMetadataRecordQuery
	}
	var series progressSeries
	for _, date := range compactProgressDates(points[0].Date, points[len(points)-1].Date) {
		if p.window.includes(date) {
			point := progressSampleAt(points, date)
			point.Date = date
			series.appendPoint(point)
		}
	}
	for i, points := range [...][]domain.ProjectProgressHistoryPoint{series.issueCount, series.scope, series.completed, series.started, series.progress} {
		for _, point := range points {
			p.append(i, point)
		}
	}
	return nil
}

func progressRecordScanner(ctx context.Context, input io.ReaderAt, part metadataCollectionRange) *metadataCollectionScanner {
	return &metadataCollectionScanner{ctx: ctx, input: bufio.NewReaderSize(io.NewSectionReader(input, part.offset, part.size), metadataRecordChunkBytes), offset: part.offset}
}

func decodeProgressJSONPart(input io.ReaderAt, part metadataCollectionRange, value any) error {
	if part.size > 4096 {
		return ErrMetadataRecordQuery
	}
	return json.NewDecoder(io.NewSectionReader(input, part.offset, part.size)).Decode(value)
}

func (p *progressWindowPage) readJSON(ctx context.Context, input io.ReaderAt, size int64) error {
	scanner := progressRecordScanner(ctx, input, metadataCollectionRange{size: size})
	if err := scanner.spaces(); err != nil {
		return err
	}
	var ranges [5]metadataCollectionRange
	var compact bool
	err := scanner.object(func(key, value metadataCollectionRange) error {
		// Overlong names cannot name any history member.
		if key.size > 256 {
			return nil
		}
		var name string
		if err := decodeProgressJSONPart(input, key, &name); err != nil {
			return err
		}
		if strings.EqualFold(name, "_flowProgressCompact") {
			return decodeProgressJSONPart(input, value, &compact)
		}
		for i, field := range projectProgressJSONFields {
			if strings.EqualFold(name, field) {
				ranges[i] = value
			}
		}
		return nil
	}, 0)
	if err != nil {
		return err
	}
	var points []domain.ProjectProgressHistoryPoint
	for i, part := range ranges {
		if part.size == 0 || compact && i != len(ranges)-1 {
			continue
		}
		scanner := progressRecordScanner(ctx, input, part)
		if first, err := scanner.peek(); err != nil || first == 'n' {
			if err != nil {
				return err
			}
			continue
		}
		if err := scanner.array(func(item metadataCollectionRange) error {
			var point domain.ProjectProgressHistoryPoint
			if err := decodeProgressJSONPart(input, item, &point); err != nil {
				return err
			}
			if compact {
				if len(points) == maxCompactProgressPoints {
					return ErrMetadataRecordQuery
				}
				points = append(points, point)
			} else {
				p.append(i, point)
			}
			return nil
		}, 0); err != nil {
			return err
		}
	}
	if compact {
		return p.expand(points)
	}
	return scanner.end()
}

func (p *progressWindowPage) history() domain.ProjectProgressHistory {
	var output [5][]domain.ProjectProgressHistoryPoint
	var before time.Time
	for i, series := range p.series {
		points := series.points
		if len(points) > p.window.Limit {
			points = slices.Concat(points[series.next:], points[:series.next])
			points = points[1:]
			if points[0].Date.After(before) {
				before = points[0].Date
			}
		}
		output[i] = points
	}
	var cursor string
	if !before.IsZero() {
		for i, points := range output {
			index := 0
			for index < len(points) && points[index].Date.Before(before) {
				index++
			}
			output[i] = points[index:]
		}
		cursor = before.Format(time.DateOnly)
	}
	return domain.ProjectProgressHistory{IssueCountHistory: output[0], ScopeHistory: output[1], CompletedScopeHistory: output[2], InProgressScopeHistory: output[3], ProgressHistory: output[4], Before: cursor}
}
