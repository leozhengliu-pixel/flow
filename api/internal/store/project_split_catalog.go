package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"

	"flow/api/internal/domain"

	jsoniter "github.com/json-iterator/go"
)

// Only the physical parent feeds the catalog's digest and byte count. A
// marker extends its summary from the same transaction, never from a cache
// or the order-dependent state of another catalog row being rebuilt.
type projectCatalogSplit struct {
	marker   *projectSplitCompactMarker
	embedded bool
}

func (s *projectCatalogSplit) readMarker(r *canonicalMetadataReader, iter *jsoniter.Iterator) error {
	if s.marker != nil || s.embedded {
		return errProjectSplitMismatch
	}
	r.boundedCapture, r.captureLeft = true, 47
	raw := iter.SkipAndReturnBytes()
	r.boundedCapture = false
	if iter.Error != nil {
		return errProjectSplitMismatch
	}
	marker, err := parseProjectSplitCompactMarker(legacySessionJSONPart{bytes.NewReader(raw), 0, int64(len(raw))})
	if err != nil {
		return err
	}
	s.marker = &marker
	return nil
}

func projectCatalogPhase(ctx context.Context, tx *sqlTx, workspace string) (int, error) {
	var key string
	var phase int
	err := tx.QueryRowContext(ctx, "SELECT workspace_key,COALESCE((SELECT phase FROM project_split_state WHERE workspace_id=workspace_states.workspace_id),0) FROM workspace_states WHERE workspace_key=?", workspace).Scan(&key, &phase)
	if err != nil {
		return 0, err
	}
	if key != workspace || phase < projectSplitEmbedded || phase > projectSplitComplete {
		return 0, errProjectSplitMismatch
	}
	return phase, nil
}

func (s projectCatalogSplit) complete(ctx context.Context, r *canonicalMetadataReader, fields map[string]json.RawMessage, used int) (bool, error) {
	var id string
	if s.embedded || r.tx == nil || r.tx.database == nil || r.tx.database.store == nil || !validProjectChildID(r.key.ID) || json.Unmarshal(fields["id"], &id) != nil || id != r.key.ID || fields["teamIds"] == nil {
		return false, errProjectSplitMismatch
	}
	authority := projectSplitCompactIndex{fields: map[string]legacySessionJSONPart{}}
	for _, name := range []string{"id", "teamIds"} {
		raw := fields[name]
		authority.fields[name] = legacySessionJSONPart{bytes.NewReader(raw), 0, int64(len(raw))}
	}
	if err := authority.checkAuthority(ctx); err != nil {
		return false, err
	}
	phase, err := projectCatalogPhase(ctx, r.tx, r.workspace)
	if err != nil {
		return false, err
	}
	if phase != projectSplitCompact && phase != projectSplitComplete {
		return false, errProjectSplitMismatch
	}
	shape := s.marker.shape
	// Every stored milestone contains id, projectId, name, createdAt and
	// updatedAt. Even just charging the five field names exceeds 32 bytes.
	used += len("milestones") + 4
	if shape.milestones > (metadataSummaryMaxBytes-used)/32 {
		return true, nil
	}
	owner := &ResourceRead{store: r.tx.database.store}
	defer owner.Close()
	if err := owner.reserve(ctx, uint64(shape.milestones)*1024+metadataSummaryMaxBytes*4); err != nil {
		return false, err
	}
	items := make([]map[string]json.RawMessage, 0, shape.milestones)
	reader := projectSplitMilestoneReader{owner: owner, tx: r.tx, workspace: r.workspace, project: id}
	err = reader.visitDirectoryMilestones(ctx, shape.milestones, true, func(fields map[string]json.RawMessage, cost int) error {
		used += cost
		if used > metadataSummaryMaxBytes {
			return errProjectCatalogOmitted
		}
		items = append(items, fields)
		return nil
	})
	if errors.Is(err, errProjectCatalogOmitted) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	raw := []byte("null")
	if !shape.milestonesNil {
		raw, err = marshalMetadataRawObjects(items)
		if err != nil {
			return false, err
		}
	}
	if used+len(raw) > metadataSummaryMaxBytes {
		return true, nil
	}
	fields["milestones"] = raw
	return false, nil
}

var errProjectCatalogOmitted = errors.New("project milestone exceeds catalog summary")

// headers checks both indexed key ranges, the count and the ordinal
// permutation before any result is exposed. Prefetch only short rows in
// bounded groups. Page through descriptions and revisions without keeping
// their contents, even when a summary is too wide and needs raw paging.
func (p projectSplitMilestoneReader) visitDirectoryMilestones(ctx context.Context, count int, catalog bool, visit func(map[string]json.RawMessage, int) error) error {
	if count < 0 || count > metadataWorkBytes()/2048 {
		return ErrMetadataWorkBudget
	}
	release, err := p.owner.retain(ctx, uint64(count)*1024+64<<10)
	if err != nil {
		return err
	}
	defer release()
	headers, err := p.headers(ctx, count)
	if err != nil {
		return err
	}
	for len(headers) > 0 {
		n := min(len(headers), MetadataRecordBatchMaxKeys)
		if err := p.visitDirectoryGroup(ctx, headers[:n], catalog, visit); err != nil {
			return err
		}
		headers = headers[n:]
	}
	return ctx.Err()
}

func (p projectSplitMilestoneReader) visitDirectoryGroup(ctx context.Context, headers []projectSplitMilestoneHeader, catalog bool, visit func(map[string]json.RawMessage, int) error) error {
	rows := make([]metadataCatalogRow, len(headers))
	total := 0
	for i, h := range headers {
		rows[i] = metadataCatalogRow{key: RecordKey{Kind: projectMilestoneField, ID: h.key}, bodyBytes: int64(h.size)}
		total += min(h.size, 32<<10)
	}
	release, err := p.owner.retain(ctx, uint64(min(total, metadataCatalogBatchBytes))*3+64<<10)
	if err != nil {
		return err
	}
	defer release()
	prefetched, err := prefetchCatalogRecords(ctx, p.tx, p.workspace, projectMilestoneField, rows)
	if err != nil {
		return err
	}
	for _, row := range rows {
		r := &canonicalMetadataReader{ctx: ctx, tx: p.tx, workspace: p.workspace, key: row.key, size: row.bodyBytes, pageBytes: MetadataRecordPageMaxBytes, readAhead: prefetched[row.key.ID]}
		if err := p.visitDirectoryItem(ctx, r, catalog, visit); err != nil {
			return err
		}
	}
	return nil
}

// A directory fallback can include names wider than a catalog row. Charge
// only the parser windows retained for those values. Skipping a multi-MiB
// description or revision history takes the same scratch space as one page.
type directoryMilestoneStream struct {
	reader   *canonicalMetadataReader
	scratch  *ResourceRead
	captured int
	err      error
}

func (s *directoryMilestoneStream) Read(dst []byte) (int, error) {
	n, err := s.reader.Read(dst)
	if n > 0 && s.reader.boundedCapture {
		s.captured += n
		if s.captured > metadataRecordChunkBytes {
			if s.err = s.scratch.reserve(s.reader.ctx, 4*metadataRecordChunkBytes); s.err != nil {
				return 0, s.err
			}
			s.captured -= metadataRecordChunkBytes
		}
	}
	if err != nil && err != io.EOF {
		s.err = err
	}
	return n, err
}

func (p projectSplitMilestoneReader) visitDirectoryItem(ctx context.Context, r *canonicalMetadataReader, catalog bool, visit func(map[string]json.RawMessage, int) error) error {
	limit := int(r.size)
	if catalog {
		limit = min(limit, metadataSummaryMaxBytes)
	}
	scratch := &ResourceRead{store: p.owner.store}
	defer scratch.Close()
	if err := scratch.reserve(ctx, uint64(min(r.size, MetadataRecordPageMaxBytes))*2+128<<10); err != nil {
		return err
	}
	fields := make(map[string]json.RawMessage, 7)
	source := directoryMilestoneStream{reader: r, scratch: scratch}
	iter := jsoniter.Parse(jsoniter.ConfigCompatibleWithStandardLibrary, &source, 4096)
	used := 0
	for iter.Error == nil {
		r.boundedCapture, r.captureLeft = true, 128
		name := iter.ReadObject()
		r.boundedCapture = false
		if name == "" || iter.Error != nil {
			break
		}
		switch name {
		case "description", "descriptionRevisions":
			iter.Skip()
			continue
		case "milestoneProjectId", "id", "projectId", "name", "targetDate", "createdAt", "updatedAt":
		default:
			return errProjectMilestoneRow
		}
		if fields[name] != nil {
			return errProjectMilestoneRow
		}
		r.boundedCapture, r.captureLeft = true, limit
		value := iter.SkipAndReturnBytes()
		r.boundedCapture = false
		if iter.Error != nil {
			break
		}
		if name != "milestoneProjectId" {
			used += len(value) + len(name) + 4
			if catalog && used > metadataSummaryMaxBytes {
				return errProjectCatalogOmitted
			}
		}
		fields[name] = value
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if catalog && r.captureExceeded {
		return errProjectCatalogOmitted
	}
	if source.err != nil {
		return source.err
	}
	if iter.Error != nil {
		return errProjectMilestoneRow
	}
	var parent, id, project string
	if json.Unmarshal(fields["milestoneProjectId"], &parent) != nil || parent != p.project ||
		json.Unmarshal(fields["id"], &id) != nil || !validMilestoneRowID(id) || projectMilestoneKey(parent, id) != r.key ||
		json.Unmarshal(fields["projectId"], &project) != nil || project != "" && project != parent ||
		fields["name"] == nil || fields["createdAt"] == nil || fields["updatedAt"] == nil {
		return errProjectMilestoneRow
	}
	delete(fields, "milestoneProjectId")
	return visit(fields, used)
}

func (p projectSplitMilestoneReader) appendDirectoryMilestone(ctx context.Context, items *[]domain.ProjectMilestone) func(map[string]json.RawMessage, int) error {
	return func(fields map[string]json.RawMessage, cost int) error {
		if err := p.owner.reserve(ctx, uint64(cost)*4+512); err != nil {
			return err
		}
		raw, err := marshalMetadataRawObject(fields)
		if err != nil {
			return err
		}
		var item domain.ProjectMilestone
		if err := json.Unmarshal(raw, &item); err != nil {
			return err
		}
		*items = append(*items, item)
		return nil
	}
}

func reserveDirectoryMilestones(ctx context.Context, owner *ResourceRead, shape projectSplitParentShape) ([]domain.ProjectMilestone, error) {
	if shape.milestones < 0 || shape.milestones > metadataWorkBytes()/2048 {
		return nil, ErrMetadataWorkBudget
	}
	if err := owner.reserve(ctx, uint64(shape.milestones)*1024+4096); err != nil {
		return nil, err
	}
	var items []domain.ProjectMilestone
	if !shape.milestonesNil {
		items = make([]domain.ProjectMilestone, 0, shape.milestones)
	}
	return items, nil
}

func (p projectSplitMilestoneReader) directoryMilestones(ctx context.Context, shape projectSplitParentShape) ([]domain.ProjectMilestone, error) {
	items, err := reserveDirectoryMilestones(ctx, p.owner, shape)
	if err != nil {
		return nil, err
	}
	err = p.visitDirectoryMilestones(ctx, shape.milestones, false, p.appendDirectoryMilestone(ctx, &items))
	if err != nil {
		return nil, err
	}
	return items, nil
}
