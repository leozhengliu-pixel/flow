package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync/atomic"
)

// legacyMetadataPointFieldsKey names the record-backed arrays a scoped
// image writer edits in place or filters without reordering (pointHeaders).
type legacyMetadataPointFieldsKey struct{}

// legacyMetadataPointRequest is one write's declaration, shared by its
// attempts. An attempt whose point rows the fast path cannot write marks it
// refused and runs again; the later attempts plan those fields completely.
type legacyMetadataPointRequest struct {
	fields  []string
	refused atomic.Bool

	sessionOrdinal int
	sessionID      string
}

func newLegacyMetadataPointRequest(fields []string) *legacyMetadataPointRequest {
	return &legacyMetadataPointRequest{fields: fields}
}

func withLegacyMetadataPointFields(ctx context.Context, request *legacyMetadataPointRequest) context.Context {
	if request == nil || len(request.fields) == 0 {
		return ctx
	}
	return context.WithValue(ctx, legacyMetadataPointFieldsKey{}, request)
}

func legacyMetadataPointRequestFrom(ctx context.Context) *legacyMetadataPointRequest {
	request, _ := ctx.Value(legacyMetadataPointFieldsKey{}).(*legacyMetadataPointRequest)
	return request
}

func legacyMetadataPointFields(ctx context.Context) []string {
	request := legacyMetadataPointRequestFrom(ctx)
	if legacyMetadataPointPlansOff.Load() || request == nil || request.refused.Load() {
		return nil
	}
	return request.fields
}

// legacyMetadataPointPlansOff plans every declared point field with the
// complete header plan: differential tests compare both plans.
var legacyMetadataPointPlansOff atomic.Bool

// legacyMetadataPointPlans counts the point fields planned (tests).
var legacyMetadataPointPlans atomic.Int64

// legacyMetadataPointRefusedForTesting makes the fast path refuse every point
// field: the refused attempt's write runs again with the complete plan.
var legacyMetadataPointRefusedForTesting atomic.Bool

// legacyMetadataPointRowsMax bounds the rows a point plan reads. A callback
// that changed more rows than this takes the complete header plan.
const legacyMetadataPointRowsMax = 64

func legacyMetadataPointFits(drops, survivors int) bool {
	return survivors > 0 && drops >= 0 && drops+min(2, survivors) <= legacyMetadataPointRowsMax
}

// pointHeaders plans a declared point field from the rows the callback image
// changed. It answers false, having planned nothing, when the field is not
// one it can plan exactly as headers would; headers then plans it.
//
// The plan equals the header plan of the same field:
//
//   - rows are edited in place with unchanged IDs, or the new array is
//     an ordered subsequence of verbatim copies of the stored frames;
//   - removals match every original ID to a distinct stored key in recovery order.
//
// A point field is then written by the array fast path only (writeArray):
// pointFastReady refuses it otherwise, and the write runs again with the
// complete plan.
func (p *legacyMetadataWritePlan) pointHeaders(ctx context.Context, f *legacyMetadataWriteField) (bool, error) {
	if f.before.typ != f.next.typ || f.before.typ.Kind() != reflect.Slice || updateMetadataField(f.field.name) {
		return false, nil
	}
	if _, ok := f.before.typ.Elem().FieldByName("ID"); !ok {
		return false, nil
	}
	var sizes [2]int
	for i, node := range []metadataLogicalNode{f.before, f.next} {
		if node.blocked || node.unavailable || node.generic {
			return false, nil
		}
		size, present, err := metadataLogicalCollectionSize(ctx, node)
		if err != nil || !present || size == 0 {
			return false, err
		}
		sizes[i] = size
	}
	drops := sizes[0] - sizes[1]
	if !legacyMetadataPointFits(drops, sizes[1]) {
		return false, nil
	}
	// The before rows' origins, in ordinal order (header index reads).
	unit := uint64(reflect.TypeFor[metadataLogicalNode]().Size())
	var origins []metadataLogicalNode
	err := f.before.Children(ctx, func(_ reflect.Value, node metadataLogicalNode) error {
		if len(origins) == cap(origins) {
			grow := max(1024, len(origins))
			if err := p.work.reserve(ctx, uint64(grow)*unit*2); err != nil {
				return err
			}
			origins = append(make([]metadataLogicalNode, 0, len(origins)+grow), origins...)
		}
		origins = append(origins, metadataLogicalFrameOrigin(node))
		return nil
	})
	if err != nil || len(origins) != sizes[0] {
		return false, err
	}
	var changed []int
	var before, next []metadataLogicalNode
	skipped := 0
	drop := func(ordinal int) {
		changed = append(changed, ordinal)
		next = append(next, metadataLogicalNode{})
		skipped++
	}
	count := 0
	err = f.next.Children(ctx, func(key reflect.Value, node metadataLogicalNode) error {
		ordinal := int(key.Int())
		if ordinal != count || ordinal >= sizes[1] {
			return errMetadataAggregateStop
		}
		count++
		origin := metadataLogicalFrameOrigin(node)
		if drops > 0 {
			// Each mismatch must consume a removal. Retain only the two
			// boundary matches for the array writer's order lookups.
			for origins[ordinal+skipped] != origin {
				if skipped == drops {
					return errMetadataAggregateStop
				}
				drop(ordinal + skipped)
			}
			if ordinal != 0 && ordinal != sizes[1]-1 {
				return nil
			}
			ordinal += skipped
		} else if origin == origins[ordinal] {
			return nil
		}
		if len(changed) == legacyMetadataPointRowsMax {
			return errMetadataAggregateStop
		}
		changed = append(changed, ordinal)
		next = append(next, node)
		return nil
	})
	if err != nil && !errors.Is(err, errMetadataAggregateStop) {
		return false, err
	}
	if err != nil || count != sizes[1] {
		return false, nil
	}
	for skipped < drops {
		drop(count + skipped)
	}
	if len(changed) == 0 {
		// Every row is a verbatim copy: the field did not change.
		return true, nil
	}
	state, name := p.keyState, f.field.name
	if drops > 0 && (state == nil || state.workspace != p.workspace || state.stamp != p.baseStamp ||
		state.manifest[name] != "array" || !state.fenceableCollection(name) || len(state.records[name]) != len(origins)) {
		return false, nil
	}
	// Equal counts and strict recovery order prove a one-to-one match.
	prior, matched := "", 0
	err = f.before.Children(ctx, func(key reflect.Value, node metadataLogicalNode) error {
		if len(before) < len(changed) && int(key.Int()) == changed[len(before)] {
			before = append(before, node)
		}
		if drops > 0 {
			id, err := legacyMetadataRecordField(ctx, node, "ID")
			if err != nil || id.size > 1024 {
				return err
			}
			k, plain, err := metadataLogicalPlainString(ctx, id)
			row, found := state.records[name][k]
			prev := state.records[name][prior]
			if err != nil || !plain || !found || row.physical || !issueKeyUsable(RecordKey{name, k}) ||
				prior != "" && (row.order < prev.order || row.order == prev.order && k <= prior) {
				return err
			}
			prior, matched = k, matched+1
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	if len(before) != len(changed) || drops > 0 && matched != len(origins) {
		return false, nil
	}
	if backed, err := p.pointRowsBacked(ctx, f, len(origins)); !backed || err != nil {
		return false, err
	}
	rows := make([]legacyMetadataWriteRow, 0, len(changed))
	seen := map[string]bool{}
	removed := 0
	for i, ordinal := range changed {
		var ids [2]string
		for side, node := range []metadataLogicalNode{before[i], next[i]} {
			idNode, err := legacyMetadataRecordField(ctx, node, "ID")
			if err != nil {
				return false, err
			}
			idWork := &ResourceRead{store: p.store}
			id, _, full, err := p.headerID(ctx, idWork, idNode, "", false)
			idWork.Close()
			if err != nil || full {
				return false, err
			}
			ids[side] = id
			if drops > 0 {
				break // An anchor is a verbatim copy. A dropped row has no next ID.
			}
		}
		if seen[ids[0]] || drops == 0 && ids[0] != ids[1] {
			return false, nil
		}
		seen[ids[0]] = true
		position := ordinal - removed
		if next[i].typ == nil {
			position = -1
			removed++
		}
		rows = append(rows, legacyMetadataWriteRow{id: ids[0], before: before[i], next: next[i], oldOrdinal: ordinal, ordinal: position})
	}
	return true, p.retainPointRows(ctx, f, rows)
}

// The progress selector already resolved these IDs in collection order.
// Only their histories can change. The rebase locks each canonical row and
// reads its SQL order, even if a peer changed the collection since install.
func (p *legacyMetadataWritePlan) scopedProjectHeaders(ctx context.Context, f *legacyMetadataWriteField, progress *scopedIssueReactionProgress) (bool, error) {
	if len(progress.selected) == 0 || progress.inputs.source.fields[f.field.index] != f.before {
		return false, nil
	}
	if backed, err := metadataFieldRecordBacked(ctx, p.tx, p.workspace, "projects", f.before.typ); !backed || err != nil {
		return false, err
	}
	index := f.before.documentProjectIndex()
	rows := make([]legacyMetadataWriteRow, 0, len(progress.selected))
	for _, record := range progress.selected {
		if index != nil && len(index.projects[record.id]) != 1 {
			return false, nil
		}
		rows = append(rows, legacyMetadataWriteRow{id: record.id, before: record.node, next: record.node,
			oldOrdinal: record.position, ordinal: record.position, forced: true})
	}
	return true, p.retainPointRows(ctx, f, rows)
}

// Rebase may have replaced or deleted a selected project. Resolve surviving
// rows at their adjusted ordinals in the new frame, retaining the locked SQL
// order separately from the local position.
func rebasedProjectPoints(ctx context.Context, prior *legacyMetadataWriteField, frame metadataLogicalNode) ([]legacyMetadataWriteRow, error) {
	if prior.before == frame {
		return prior.rows, nil
	}
	rows := make([]legacyMetadataWriteRow, 0, len(prior.rows))
	for i, row := range prior.rows {
		if !row.deleted {
			row.ordinal -= i - len(rows)
			row.oldOrdinal = row.ordinal
			rows = append(rows, row)
		}
	}
	err := visitMetadataPoints(ctx, frame, rows, func(i int, node metadataLogicalNode) {
		rows[i].before, rows[i].next = node, node
	})
	return rows, err
}

func visitMetadataPoints(ctx context.Context, frame metadataLogicalNode, rows []legacyMetadataWriteRow, visit func(int, metadataLogicalNode)) error {
	if len(rows) == 0 {
		return nil
	}
	count, _, err := metadataLogicalCollectionSize(ctx, frame)
	if err != nil {
		return err
	}
	if headers, ok := frame.source.childIndex(frame.offset, frame.size, frame.offset+metadataLogicalCollectionHeaderBytes, count); ok {
		for i, row := range rows {
			if row.ordinal < 0 || row.ordinal >= len(headers) {
				return ErrMetadataRecordQuery
			}
			visit(i, headers[row.ordinal].node(frame.source, frame.typ.Elem()))
		}
		return ctx.Err()
	}
	i := 0
	err = frame.Children(ctx, func(key reflect.Value, node metadataLogicalNode) error {
		if int(key.Int()) == rows[i].ordinal {
			visit(i, node)
			i++
			if i == len(rows) {
				return errMetadataAggregateStop
			}
		}
		return nil
	})
	if errors.Is(err, errMetadataAggregateStop) {
		return nil
	}
	if err == nil {
		return ErrMetadataRecordQuery
	}
	return err
}

// projectProgressPointHeaders needs an exact, unchanged projects array with
// distinct record keys. As in pointHeaders, a mixed or inline field falls
// back when the record count differs. Rebase still locks each affected row.
func (p *legacyMetadataWritePlan) projectProgressPointHeaders(ctx context.Context, f *legacyMetadataWriteField) (bool, error) {
	if f.before != f.next {
		return false, nil
	}
	index := f.before.documentProjectIndex()
	if index == nil || !index.recordIDs {
		return false, nil
	}
	var rows []legacyMetadataWriteRow
	err := p.progress.ForEachProject(ctx, func(id string) error {
		ordinals := index.projects[id]
		if len(ordinals) != 1 || len(rows) == legacyMetadataPointRowsMax {
			return errMetadataAggregateStop
		}
		ordinal := ordinals[0]
		node := index.rows[ordinal].node
		rows = append(rows, legacyMetadataWriteRow{id: id, before: node, next: node, oldOrdinal: ordinal, ordinal: ordinal, forced: true})
		return nil
	})
	if errors.Is(err, errMetadataAggregateStop) || err == nil && len(rows) == 0 {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if backed, err := p.pointRowsBacked(ctx, f, len(index.rows)); !backed || err != nil {
		return false, err
	}
	slices.SortFunc(rows, func(a, b legacyMetadataWriteRow) int { return a.ordinal - b.ordinal })
	return true, p.retainPointRows(ctx, f, rows)
}

func (p *legacyMetadataWritePlan) rebuiltProjectPointHeaders(ctx context.Context, f *legacyMetadataWriteField) (bool, error) {
	scoped, ok := p.progress.(*scopedIssueReactionProgress)
	if !ok || scoped.points == nil {
		return p.pointHeaders(ctx, f)
	}
	if f.before == f.next {
		return true, nil
	}
	rows := make([]legacyMetadataWriteRow, 0, len(scoped.points))
	err := visitMetadataPoints(ctx, f.next, scoped.points, func(i int, node metadataLogicalNode) {
		old := scoped.points[i]
		if metadataLogicalFrameOrigin(old.before) != metadataLogicalFrameOrigin(node) {
			old.next = node
			old.forced = false
			rows = append(rows, old)
		}
	})
	if err != nil {
		return false, err
	}
	if len(rows) == 0 {
		return true, nil
	}
	return true, p.retainPointRows(ctx, f, rows)
}

func (p *legacyMetadataWritePlan) pointRowsBacked(ctx context.Context, f *legacyMetadataWriteField, count int) (bool, error) {
	var stored int64
	err := p.tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field=?`, p.workspace, f.field.name).Scan(&stored)
	return stored == int64(count), err
}

func (p *legacyMetadataWritePlan) retainPointRows(ctx context.Context, f *legacyMetadataWriteField, rows []legacyMetadataWriteRow) error {
	f.point = map[int]int{}
	for i := range rows {
		if err := p.retainHeaderRow(ctx, rows[i].id, rows[i].id, true); err != nil {
			return err
		}
		for range 2 {
			if err := p.retainHeaderOrder(ctx); err != nil {
				return err
			}
		}
		same, err := p.equal(ctx, rows[i].before, rows[i].next)
		if err != nil {
			return err
		}
		rows[i].changed = !same
		f.changed = f.changed || rows[i].changed
		f.point[rows[i].oldOrdinal] = i
		f.oldOrder = append(f.oldOrder, i)
		if rows[i].ordinal >= 0 {
			f.order = append(f.order, i)
		}
	}
	f.rows = rows
	legacyMetadataPointPlans.Add(1)
	return nil
}

// pointFastReady reports whether the array fast path writes a point field.
// Its rows hold stored records at ascending orders unless a concurrent write
// deleted or moved them during the rebase, or the stored collection is not
// the record array its row count showed. The attempt then fails as a
// concurrent write, and the write runs again with the complete plan.
func (p *legacyMetadataWritePlan) pointFastReady(ctx context.Context, f *legacyMetadataWriteField, shapes map[string]string) error {
	fast := shapes[f.field.name] == "array" && !legacyMetadataPointRefusedForTesting.Load()
	if fast {
		if f.rebuiltPoints {
			orders := make(map[string]int, len(f.rows))
			for _, row := range f.rows {
				if !row.hasLockedOrder || row.deleted {
					break
				}
				orders[row.id] = row.lockedOrder
			}
			if len(orders) == len(f.rows) {
				f.lockedOrders = orders
				return nil
			}
		}
		var err error
		if fast, err = p.arrayFastReady(ctx, f); err != nil {
			return err
		}
	}
	if fast {
		return nil
	}
	return refuseLegacyMetadataPointRows(ctx, f.field.name)
}

// canKeepPointImage retains the exact projects frame across a rebase that
// leaves its selected rows alone. A rebuilt point image already has the patch.
func (f *legacyMetadataWriteField) canKeepPointImage(original metadataLogicalNode) bool {
	if f.point == nil || f.next != original {
		return false
	}
	// Pure removals have no surviving edits to rebase. The requested
	// frame already contains every survivor at its new ordinal.
	if f.rebuiltPoints || len(f.order) < len(f.oldOrder) {
		return true
	}
	if f.session != nil {
		row := f.rows[0]
		return !row.deleted && row.next.source == original.source
	}
	if f.changed || f.before != original {
		return false
	}
	for _, row := range f.rows {
		if row.deleted || row.before != row.next || row.next.source != original.source {
			return false
		}
	}
	return true
}

func refuseLegacyMetadataPointRows(ctx context.Context, field string) error {
	if request := legacyMetadataPointRequestFrom(ctx); request != nil {
		request.refused.Store(true)
	}
	return fmt.Errorf("%w: the fast path cannot write the point rows of %s", ErrConcurrentWrite, field)
}

// pointChildren visits a point field's complete side: the stored side's rows
// with each planned row at its ordinal (a row a rebase deleted is left out).
func (n legacyMetadataWriteCollection) pointChildren(ctx context.Context, visit func(reflect.Value, metadataAggregateNode) error) error {
	base := n.field.before
	if n.next {
		base = n.field.next
		if len(n.field.order) < len(n.field.oldOrder) {
			return metadataAggregateStoredNode{base}.nodeChildren(ctx, visit)
		}
	}
	ordinal := 0
	return base.Children(ctx, func(key reflect.Value, node metadataLogicalNode) error {
		if index, ok := n.field.point[int(key.Int())]; ok {
			row := n.field.rows[index]
			if row.deleted {
				return nil
			}
			node = row.before
			if n.next {
				node = row.next
			}
		}
		err := visit(reflect.ValueOf(ordinal), metadataAggregateStoredNode{value: node})
		ordinal++
		return err
	})
}

// legacyMetadataRecordField returns the named field of a typed record,
// reading the frame headers of the fields before it only (issueHotField reads
// every field header of the record). A generic JSON record, whose object may
// repeat a key, is read as issueHotField reads it.
func legacyMetadataRecordField(ctx context.Context, record metadataLogicalNode, name string) (metadataLogicalNode, error) {
	if record.generic || record.typ == nil || record.typ.Kind() != reflect.Struct {
		return issueHotField(ctx, record, name)
	}
	var result metadataLogicalNode
	err := record.Children(ctx, func(key reflect.Value, node metadataLogicalNode) error {
		if key.String() == name {
			result = node
			return errMetadataAggregateStop
		}
		return nil
	})
	if errors.Is(err, errMetadataAggregateStop) {
		err = nil
	}
	return result, err
}

// Keep the array writer's two SQL order probes even when planning just
// one row. The immutable frame owns this proof, independently of the
// generation's version counters (which ordinary writes cannot transfer).
type sessionLayout struct {
	rows        []sessionLayoutRow
	first, last string
	count       int

	ids, slugs    map[string]int
	firstMessages int
	bytes         int64
}

func (frame metadataLogicalNode) sessionLayout() *sessionLayout {
	if frame.source == nil || frame.generic || frame.unavailable || frame.blocked {
		return nil
	}
	frame.source.memoMu.Lock()
	defer frame.source.memoMu.Unlock()
	entry := frame.source.directoryIndexes[directoryIndexKey{frame.offset, "session-rows"}]
	if entry == nil || entry.ready != nil || entry.size != frame.size {
		return nil
	}
	return entry.value.(*sessionLayout)
}

func (frame metadataLogicalNode) keepSessionLayout(ctx context.Context, layout *sessionLayout) {
	_, _ = directoryIndexForFrame(ctx, frame, "session-rows", func(reserve func(int64) error) (*sessionLayout, error) {
		return layout, reserve(layout.bytes)
	})
}

// Strict recovery order and equal counts prove every ID has exactly one
// canonical row. Inline, mixed and unverified frames use complete headers.
func (s *metadataLogicalSource) checkSessionLayout(ctx context.Context, state *coldPublishState) {
	const name = "agentSessions"
	index, _, _ := metadataLogicalField(name)
	frame := s.fields[index]
	if state == nil || state.stamp != s.Stamp() || state.manifest[name] != "array" || !state.fenceableCollection(name) || frame.sessionLayout() != nil {
		return
	}
	rows := state.records[name]
	_, _ = directoryIndexForFrame(ctx, frame, "session-rows", func(reserve func(int64) error) (*sessionLayout, error) {
		return frame.buildSessionLayout(ctx, rows, reserve)
	})
}

func (frame metadataLogicalNode) buildSessionLayout(ctx context.Context, rows map[string]coldPublishRecord, reserve func(int64) error) (*sessionLayout, error) {
	// Charge both maps, row slots, growth and bounded strings to each
	// frame, even when the immutable index is shared across generations.
	layout := sessionLayout{bytes: 512, firstMessages: len(rows)}
	if size := int64(len(rows)) * 768; size > 0 && reserve(size) == nil {
		layout.bytes = size
		layout.rows = make([]sessionLayoutRow, len(rows))
		layout.ids, layout.slugs = make(map[string]int, len(rows)), make(map[string]int, len(rows))
	} else if err := reserve(layout.bytes); err != nil {
		return nil, err
	}
	err := frame.Children(ctx, func(_ reflect.Value, node metadataLogicalNode) error {
		field, err := legacyMetadataRecordField(ctx, node, "ID")
		if err != nil || field.size > 1024 {
			return errMetadataAggregateStop
		}
		id, plain, err := metadataLogicalPlainString(ctx, field)
		row, ok := rows[id]
		prev := rows[layout.last]
		if err != nil || !plain || !ok || row.physical || !issueKeyUsable(RecordKey{agentSessionField, id}) ||
			layout.count > 0 && (row.order < prev.order || row.order == prev.order && id <= layout.last) {
			return errMetadataAggregateStop
		}
		if layout.count == 0 {
			layout.first = id
		}
		if layout.ids != nil && !layout.indexSession(ctx, node, id) {
			layout.ids, layout.slugs, layout.rows, layout.bytes = nil, nil, nil, 512
		}
		layout.last = id
		layout.count++
		return nil
	})
	if err == nil && layout.count > 0 && layout.count == len(rows) {
		return &layout, nil
	}
	return nil, ErrBoundedMetadataCoverage
}

// merge validates immutable fields and replaces only the selected ordinal.
// The request is issued only for its exact input and output collections.
func (p *legacyMetadataWritePlan) sessionPointHeaders(ctx context.Context, f *legacyMetadataWriteField) (bool, error) {
	layout := f.before.sessionLayout()
	r := legacyMetadataPointRequestFrom(ctx)
	count, ok, err := metadataLogicalCollectionSize(ctx, f.next)
	if err != nil || layout == nil || f.next.sessionLayout() != layout || !ok || count != layout.count || r.sessionID == "" || !legacySessionLifecycleWrite(ctx) {
		return false, err
	}
	rows := []legacyMetadataWriteRow{{id: r.sessionID, ordinal: r.sessionOrdinal, oldOrdinal: r.sessionOrdinal}}
	if err := visitMetadataPoints(ctx, f.before, rows, func(_ int, node metadataLogicalNode) { rows[0].before = node }); err != nil {
		return false, err
	}
	if err := visitMetadataPoints(ctx, f.next, rows, func(_ int, node metadataLogicalNode) { rows[0].next = node }); err != nil {
		return false, err
	}
	f.session = layout
	return true, p.retainPointRows(ctx, f, rows)
}

type sessionLayoutRow struct {
	id, slug string
	messages bool
}

func (layout *sessionLayout) indexSession(ctx context.Context, node metadataLogicalNode, id string) bool {
	field, err := legacyMetadataRecordField(ctx, node, "SlugID")
	if err != nil || field.size > 256 {
		return false
	}
	slug, ok, err := metadataLogicalPlainString(ctx, field)
	if err != nil || !ok {
		return false
	}
	return layout.addRow(id, slug, node, false)
}

func (layout *sessionLayout) addRow(id, slug string, node metadataLogicalNode, populated bool) bool {
	layout.ids[id] = layout.count
	if _, seen := layout.slugs[slug]; seen {
		layout.slugs[slug] = -1
	} else {
		layout.slugs[slug] = layout.count
	}
	if node.source != nil {
		messages, err := legacyMetadataRecordField(ctx, node, "Messages")
		if err != nil {
			return false
		}
		n, _, err := metadataLogicalCollectionSize(ctx, messages)
		if err != nil {
			return false
		}
		populated = n > 0
	}
	layout.rows[layout.count] = sessionLayoutRow{id, slug, populated}
	if populated && layout.count < layout.firstMessages {
		layout.firstMessages = layout.count
	}
	return true
}

func (frame metadataLogicalNode) sessionAt(ctx context.Context, ordinal int) (metadataLogicalNode, error) {
	var item metadataLogicalNode
	err := visitMetadataPoints(ctx, frame, []legacyMetadataWriteRow{{ordinal: ordinal}}, func(_ int, node metadataLogicalNode) { item = node })
	return item, err
}

func (frame metadataLogicalNode) visitSessionInputs(ctx context.Context, scope AgentSessionLifecycleScope, visit func(reflect.Value, metadataLogicalNode) error) error {
	index := frame.sessionLayout()
	if index == nil || index.ids == nil {
		return frame.Children(ctx, visit)
	}
	ordinal, found := index.ids[scope.ID]
	if slug, ok := index.slugs[scope.ID]; scope.MatchSlug && ok {
		if slug < 0 || found && slug != ordinal {
			return frame.Children(ctx, visit)
		}
		ordinal, found = slug, true
	}
	if !found {
		return ctx.Err()
	}
	node, err := frame.sessionAt(ctx, ordinal)
	if err != nil {
		return err
	}
	return visit(reflect.ValueOf(ordinal), node)
}

// A prefix prefers the session itself. In a recursive search an earlier
// message or its children could win, so preserve that search when present.
func indexedSessionAggregate(ctx context.Context, node metadataAggregateNode, id string, prefix bool) (metadataAggregateNode, error) {
	stored, ok := node.(metadataAggregateStoredNode)
	if !ok {
		return nil, nil
	}
	index := stored.value.sessionLayout()
	if index == nil || index.ids == nil {
		return nil, nil
	}
	ordinal, found := index.ids[id]
	if !found || !prefix && ordinal > index.firstMessages {
		return nil, nil
	}
	countAggregateRecords(1)
	item, err := stored.value.sessionAt(ctx, ordinal)
	if err != nil {
		return nil, err
	}
	return metadataAggregateStoredNode{item}, errMetadataAggregateStop
}
