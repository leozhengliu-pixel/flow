package store

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"flow/api/internal/domain"
)

// A document edit needs both the named projects and projects with a resource
// pointing back to the document. Index both on the immutable projects frame
// so a title edit can still repair old, one-sided links without a spool scan.
type documentProjectIndex struct {
	frame        metadataLogicalNode
	present      bool
	recordIDs    bool // Every row has a distinct, storable record key.
	rows         []documentProjectRow
	projects     map[string][]int
	slugs        map[string][]int
	resources    map[string][]int
	nextPosition float64
	display      atomic.Pointer[documentProjectDisplay]
	bytes        int64
}

type documentProjectRow struct {
	node      metadataLogicalNode
	id        string
	name      string
	slug      string
	previous  []string
	resources []string
	position  float64
	// A full header walk proved both user pointers nil on this row.
	// A missing directory entry or a partial link patch cannot prove it.
	noDisplay bool
}

type documentProjectDisplay struct {
	users   coldFrameKey
	current bool
}

const documentProjectIndexLimit = 32 << 20

var documentProjectIndexBytes atomic.Int64

func (n metadataLogicalNode) documentProjectIndex() *documentProjectIndex {
	if n.source == nil {
		return nil
	}
	n.source.memoMu.Lock()
	defer n.source.memoMu.Unlock()
	index := n.source.documentProjects
	if index != nil && index.frame.offset == n.offset && index.frame.size == n.size && index.frame.typ == n.typ {
		return index
	}
	return nil
}

func (s *metadataLogicalStorage) keepDocumentProjectIndex(index *documentProjectIndex) *documentProjectIndex {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	s.memoMu.Lock()
	defer s.memoMu.Unlock()
	if s.closed || !s.settled || index.frame.offset+index.frame.size > s.logicalSizeLocked() {
		return nil
	}
	if prior := s.documentProjects; prior != nil {
		if prior.frame == index.frame {
			return prior
		}
		return nil
	}
	s.documentProjects = index
	return index
}

func (i *documentProjectIndex) reserve(bytes int64) error {
	if !reserveMetadataLogicalBytes(&documentProjectIndexBytes, bytes, documentProjectIndexLimit) {
		return ErrMetadataWorkBudget
	}
	i.bytes += bytes
	return nil
}

// buildDocumentProjectIndex indexes a settled collection's project and resource IDs.
// A document publication already knows which rows changed, so it reuses all
// other IDs and their display checks and takes the new offsets from the child
// headers the builder just wrote.
func buildDocumentProjectIndex(ctx context.Context, source *metadataLogicalSource, prior *documentProjectIndex, changes []residentRecordChange, checkDisplay bool) (_ *documentProjectIndex, err error) {
	field, _, _ := metadataLogicalField("projects")
	frame := source.fields[field]
	if frame.source == nil || frame.generic || frame.blocked || frame.unavailable {
		return nil, nil
	}
	frame.window = nil
	usersField, _, _ := metadataLogicalField("users")
	users, keyed := coldFrameKeyOf(source.fields[usersField])
	if index := frame.documentProjectIndex(); index != nil {
		// A publication can replace the directory while sharing the
		// projects frame. Refresh the proof for that pairing once.
		if checkDisplay && keyed && !index.checkedDisplay(users) {
			if err := index.checkDisplay(ctx, source, users, nil, nil); err != nil {
				return nil, err
			}
		}
		return index, nil
	}
	count, present, err := metadataLogicalCollectionSize(ctx, frame)
	if err != nil {
		return nil, err
	}
	if count > documentProjectIndexLimit/256 {
		return nil, nil
	}
	index := &documentProjectIndex{frame: frame, present: present, recordIDs: true}
	if err := index.reserve(256 + int64(count)*256); err != nil {
		return nil, nil
	}
	defer func() {
		if index != nil {
			documentProjectIndexBytes.Add(-index.bytes)
		}
	}()
	index.rows = make([]documentProjectRow, 0, count)
	index.projects = make(map[string][]int, count)
	index.slugs = make(map[string][]int, count)
	index.resources = make(map[string][]int, count)
	patches := map[int]domain.Project{}
	if prior != nil {
		// Lookup-only rebuilds can reuse unchanged frames across an
		// insertion. Display checks require matching ordinal ranges.
		if (checkDisplay && len(prior.rows) != count) || prior.present != present {
			prior = nil
		}
		for _, change := range changes {
			if change.field == "projects" {
				patches[change.ordinal] = change.after.(domain.Project)
			}
		}
	}
	visit := func(ordinal int, node metadataLogicalNode) error {
		if ordinal >= count {
			return ErrMetadataRecordQuery
		}
		row := documentProjectRow{node: node}
		row.node.window = nil
		project, replaced := patches[ordinal]
		switch {
		case replaced:
			// Link edits can supply a partial project. Read the name from
			// the published row for MCP's ordered name/ID lookup.
			if err := index.readLookupFields(ctx, &row); err != nil {
				return err
			}
			if err := index.reserve(int64(len(project.ID) + len(project.SlugID))); err != nil {
				return err
			}
			row.id, row.slug = project.ID, project.SlugID
			if err := readDocumentProjectPosition(ctx, &row); err != nil {
				return err
			}
			for _, resource := range project.Resources {
				if err := index.reserve(128 + int64(len(resource.ID))); err != nil {
					return err
				}
				row.resources = append(row.resources, resource.ID)
			}
		case prior != nil && ordinal < len(prior.rows) && sameDocumentProjectFrame(node, prior.rows[ordinal].node):
			previous := prior.rows[ordinal]
			if err := index.reserve(int64(len(previous.id)+len(previous.slug)+len(previous.name)) + decodedValueBytes(reflect.ValueOf(previous.previous))); err != nil {
				return err
			}
			row.id, row.name, row.slug, row.previous, row.resources, row.position = previous.id, previous.name, previous.slug, previous.previous, previous.resources, previous.position
			row.noDisplay = previous.noDisplay
			for _, id := range row.resources {
				if err := index.reserve(128 + int64(len(id))); err != nil {
					return err
				}
			}
		default:
			if err := index.readLookupFields(ctx, &row); err != nil {
				return err
			}
			if err := index.readRow(ctx, &row); err != nil {
				return err
			}
		}
		index.rows = append(index.rows, row)
		if row.position >= index.nextPosition {
			index.nextPosition = row.position + 1
		}
		index.recordIDs = index.recordIDs && len(index.projects[row.id]) == 0 &&
			row.id != "" && len(row.id) <= 191 && utf8.ValidString(row.id) && !strings.ContainsRune(row.id, 0)
		index.projects[row.id] = append(index.projects[row.id], ordinal)
		if row.slug != "" && row.slug != row.id {
			index.slugs[row.slug] = append(index.slugs[row.slug], ordinal)
		}
		for _, id := range row.resources {
			index.resources[id] = append(index.resources[id], ordinal)
		}
		return nil
	}
	if headers, found := frame.source.childIndex(frame.offset, frame.size, frame.offset+metadataLogicalCollectionHeaderBytes, count); found {
		for ordinal, header := range headers {
			if err = ctx.Err(); err != nil {
				break
			}
			if err = visit(ordinal, header.node(frame.source, frame.typ.Elem())); err != nil {
				break
			}
		}
	} else {
		err = frame.Children(ctx, func(ordinal reflect.Value, node metadataLogicalNode) error {
			return visit(int(ordinal.Int()), node)
		})
	}
	if errors.Is(err, ErrMetadataWorkBudget) || errors.Is(err, ErrBoundedMetadataCoverage) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(index.rows) != count {
		return nil, ErrMetadataRecordQuery
	}
	if checkDisplay && keyed {
		if err := index.checkDisplay(ctx, source, users, prior, patches); err != nil {
			return nil, err
		}
	}
	kept := frame.source.keepDocumentProjectIndex(index)
	if kept == index {
		index = nil // The frame owns the index's budget charge.
	}
	return kept, nil
}

func (i *documentProjectIndex) checkedDisplay(users coldFrameKey) bool {
	display := i.display.Load()
	return display != nil && display.users == users
}

func sameDocumentProjectFrame(a, b metadataLogicalNode) bool {
	return metadataLogicalFrameOrigin(a) == metadataLogicalFrameOrigin(b)
}

func (i *documentProjectIndex) checkDisplay(ctx context.Context, source *metadataLogicalSource, users coldFrameKey, prior *documentProjectIndex, patches map[int]domain.Project) error {
	known := false
	if prior != nil {
		display := prior.display.Load()
		known = display != nil && display.users == users && display.current
	}
	current := true
	for ordinal, row := range i.rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		if row.noDisplay {
			continue
		}
		if _, replaced := patches[ordinal]; known && !replaced && sameDocumentProjectFrame(row.node, prior.rows[ordinal].node) {
			continue
		}
		refresh := metadataAggregateRefreshRecord{source: source, field: "projects", base: metadataAggregateStoredNode{row.node}}
		_, same, err := refresh.unchanged(ctx)
		if err != nil {
			return err
		}
		if !same {
			current = false
			break
		}
	}
	i.display.Store(&documentProjectDisplay{users: users, current: current})
	return nil
}

func (i *documentProjectIndex) readLookupFields(ctx context.Context, row *documentProjectRow) error {
	node, err := legacyMetadataRecordField(ctx, row.node, "Name")
	if err != nil {
		return err
	}
	if err := i.reserve(node.size); err != nil {
		return err
	}
	name, plain, err := metadataLogicalPlainString(ctx, node)
	if err == nil && !plain {
		return ErrBoundedMetadataCoverage
	}
	row.name = name
	if err != nil {
		return err
	}
	previous, err := legacyMetadataRecordField(ctx, row.node, "PreviousSlugIDs")
	if err != nil || previous.typ == nil {
		return err
	}
	if err := i.reserve(previous.size); err != nil {
		return err
	}
	value, err := previous.Value(ctx, int(previous.cost))
	if err == nil {
		row.previous = value.Interface().([]string)
	}
	return err
}

func (i *documentProjectIndex) readRow(ctx context.Context, row *documentProjectRow) error {
	readString := func(record metadataLogicalNode, field string, overhead int64) (string, error) {
		id, err := legacyMetadataRecordField(ctx, record, field)
		if err != nil {
			return "", err
		}
		if err := i.reserve(overhead + id.size); err != nil {
			return "", err
		}
		value, plain, err := metadataLogicalPlainString(ctx, id)
		if err == nil && !plain {
			err = ErrBoundedMetadataCoverage
		}
		return value, err
	}
	var err error
	row.id, err = readString(row.node, "ID", 0)
	if err != nil {
		return err
	}
	row.slug, err = readString(row.node, "SlugID", 0)
	if err != nil {
		return err
	}
	if err := readDocumentProjectPosition(ctx, row); err != nil {
		return err
	}
	resources, err := row.readResources(ctx)
	if err != nil || resources.typ == nil {
		return err
	}
	return resources.Children(ctx, func(_ reflect.Value, resource metadataLogicalNode) error {
		id, err := readString(resource, "ID", 128)
		if err == nil {
			row.resources = append(row.resources, id)
		}
		return err
	})
}

// Reuse the walk to Resources. If both pointers are nil, finish checking
// the headers here instead of repeating that work on each directory change.
// Set the proof only before publishing the index. The normal display check
// remains responsible for any unsupported or incomplete row.
func (row *documentProjectRow) readResources(ctx context.Context) (metadataLogicalNode, error) {
	node := row.node
	if node.typ != reflect.TypeFor[domain.Project]() || node.generic || node.blocked || node.unavailable {
		return legacyMetadataRecordField(ctx, node, "Resources")
	}
	var resources metadataLogicalNode
	empty := 0
	err := node.Children(ctx, func(field reflect.Value, child metadataLogicalNode) error {
		name := field.String()
		if name == "Resources" {
			resources = child
			if empty != 2 {
				return errMetadataAggregateStop
			}
		}
		if metadataAggregateRefreshReplaces("projects", name) && !child.generic && !child.blocked && !child.unavailable {
			if absent, err := child.isNil(ctx); err == nil && absent {
				empty++
			}
		}
		return nil
	})
	if resources.typ == nil {
		return resources, err
	}
	if err := ctx.Err(); err != nil {
		return metadataLogicalNode{}, err
	}
	// Errors past Resources cannot invalidate the lookup itself. They
	// leave the full display and canonical row checks on the original path.
	row.noDisplay = err == nil && empty == 2
	return resources, nil
}

// Document resource edits project only the link fields into their callback.
// Their immutable postimage still retains the project's position.
func readDocumentProjectPosition(ctx context.Context, row *documentProjectRow) error {
	position, err := legacyMetadataRecordField(ctx, row.node, "Position")
	if err != nil || position.typ == nil {
		return err
	}
	value, err := position.Value(ctx, 256)
	if err == nil {
		row.position = value.Float()
	}
	return err
}

func (i *documentProjectIndex) exactMatches(ref string) []int {
	ids, slugs := i.projects[ref], i.slugs[ref]
	if len(ids) == 0 {
		return slugs
	}
	if len(slugs) == 0 {
		return ids
	}
	matches := slices.Concat(ids, slugs)
	slices.Sort(matches)
	return matches
}

// visitProjectIDs selects exact IDs in collection order, keeping duplicate
// rows. A single ID can use the index without allocating a selection.
func (n metadataLogicalNode) visitProjectIDs(ctx context.Context, ids map[string]bool, visit func(int, metadataLogicalNode) error) error {
	if len(ids) == 0 {
		return ctx.Err()
	}
	if index := n.documentProjectIndex(); index != nil {
		if len(ids) == 1 {
			for id := range ids {
				for _, ordinal := range index.projects[id] {
					if err := ctx.Err(); err != nil {
						return err
					}
					if err := visit(ordinal, index.rows[ordinal].node); err != nil {
						return err
					}
				}
			}
		} else {
			for _, ordinal := range index.selected(sortedKeys(ids), nil) {
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := visit(ordinal, index.rows[ordinal].node); err != nil {
					return err
				}
			}
		}
		return ctx.Err()
	}
	return n.Children(ctx, func(ordinal reflect.Value, project metadataLogicalNode) error {
		id, err := legacyMetadataRecordField(ctx, project, "ID")
		if err != nil {
			return err
		}
		for key := range ids {
			match, err := id.StringEqual(ctx, key)
			if err != nil {
				return err
			}
			if match {
				return visit(int(ordinal.Int()), project)
			}
		}
		return nil
	})
}

func (i *documentProjectIndex) selected(projects, documents []string) []int {
	var ordinals []int
	seen := map[int]bool{}
	add := func(matches []int) {
		for _, ordinal := range matches {
			if !seen[ordinal] {
				seen[ordinal] = true
				ordinals = append(ordinals, ordinal)
			}
		}
	}
	for _, id := range projects {
		add(i.projects[id])
	}
	for _, id := range documents {
		add(i.resources[id])
	}
	slices.Sort(ordinals)
	return ordinals
}

// keepSummaryProjectIndex is only for the exact-source replaceFields before
// publication. Summary and UpdatedAt affect neither ordinal lookups nor the
// Lead and Creator checks against the same users. A lagging source can have
// a different project at that ordinal and must use the regular builder.
func keepSummaryProjectIndex(ctx context.Context, before, after *metadataLogicalSource, updated domain.Project) error {
	field, _, _ := metadataLogicalField("projects")
	prior := before.fields[field].documentProjectIndex()
	if prior == nil {
		return nil
	}
	frame := after.fields[field]
	usersField, _, _ := metadataLogicalField("users")
	users, keyed := coldFrameKeyOf(after.fields[usersField])
	display := prior.display.Load()
	if frame.source != nil && !frame.generic && !frame.blocked && !frame.unavailable && keyed && display != nil && display.users == users {
		headers, ok := frame.source.childIndex(frame.offset, frame.size, frame.offset+metadataLogicalCollectionHeaderBytes, len(prior.rows))
		if ok {
			return prior.rebindSummary(ctx, frame, headers, display)
		}
	}
	return keepScopedProjectIndex(ctx, before, after, []domain.Project{updated}, []metadataRecordChange{{field: "projects", key: updated.ID}})
}

func (prior *documentProjectIndex) rebindSummary(ctx context.Context, frame metadataLogicalNode, headers []metadataLogicalChildHeader, display *documentProjectDisplay) error {
	frame.window = nil
	index := &documentProjectIndex{
		frame: frame, present: prior.present, recordIDs: prior.recordIDs,
		projects: prior.projects, slugs: prior.slugs, resources: prior.resources, nextPosition: prior.nextPosition,
	}
	// Charge the entire index to each frame even though immutable lookup
	// data is shared. Either frame may release its memo first.
	if err := index.reserve(prior.bytes); err != nil {
		return nil
	}
	index.display.Store(display)
	index.rows = make([]documentProjectRow, len(headers))
	// A longer summary shifts later records. Every node must refer to the
	// new storage, including records before the edit and borrowed ranges.
	for ordinal, header := range headers {
		if err := ctx.Err(); err != nil {
			documentProjectIndexBytes.Add(-index.bytes)
			return err
		}
		row := prior.rows[ordinal]
		row.node = header.node(frame.source, frame.typ.Elem())
		index.rows[ordinal] = row
	}
	if frame.source.keepDocumentProjectIndex(index) != index {
		documentProjectIndexBytes.Add(-index.bytes)
	}
	return nil
}
