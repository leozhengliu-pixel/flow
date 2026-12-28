package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
	"unsafe"

	"flow/api/internal/domain"
)

// The full writer records the locked SQL bytes before rebase normalizes counts.
type fullProjectRowsKey struct{}

type metadataField struct {
	index int
	name  string
}

var (
	metadataFieldsOnce sync.Once
	metadataFieldList  []metadataField
)

// persistedMetadataFields lists the Bootstrap fields stored in the workspace
// metadata document (root scalars plus record-backed collections). Issue and
// discussion collections live in their own tables.
func persistedMetadataFields() []metadataField {
	metadataFieldsOnce.Do(func() {
		kind := reflect.TypeFor[domain.Bootstrap]()
		for i := 0; i < kind.NumField(); i++ {
			field := kind.Field(i)
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if field.PkgPath != "" || name == "-" {
				continue
			}
			if name == "" {
				name = field.Name
			}
			switch name {
			case "issues", "activities", "comments", "notifications", "notificationDeliveries":
				continue
			}
			metadataFieldList = append(metadataFieldList, metadataField{index: i, name: name})
		}
	})
	return metadataFieldList
}

// changedMetadataFields compares two in-memory metadata snapshots field by
// field. It costs a walk of each collection but no JSON encoding and no
// database reads, so unchanged collections of any size stay untouched.
func changedMetadataFields(before, after domain.Bootstrap) []metadataField {
	left, right := reflect.ValueOf(&before).Elem(), reflect.ValueOf(&after).Elem()
	changed := []metadataField{}
	for _, field := range persistedMetadataFields() {
		a, b := left.Field(field.index), right.Field(field.index)
		if sameMetadataValue(a, b) {
			continue
		}
		changed = append(changed, field)
	}
	return changed
}

// sameMetadataValue short-circuits collections that still share storage (a
// field the mutation never replaced) before falling back to a deep compare.
func sameMetadataValue(a, b reflect.Value) bool {
	switch a.Kind() {
	case reflect.Slice:
		if a.IsNil() != b.IsNil() || a.Len() != b.Len() {
			return false
		}
		if a.Len() == 0 || a.Pointer() == b.Pointer() {
			return true
		}
	case reflect.Map:
		if a.IsNil() != b.IsNil() || a.Len() != b.Len() {
			return false
		}
		if a.Len() == 0 || a.Pointer() == b.Pointer() {
			return true
		}
	}
	return metadataValueEqual(a, b)
}

// structEqualPlan lists the byte ranges of a struct that a value copy
// reproduces exactly (every field except deep exported fields and json:"-"
// fields), and the deep fields to compare recursively.
type structEqualPlan struct {
	ranges [][2]uintptr
	deep   []int
}

var structEqualPlans sync.Map

func structEqualPlanFor(t reflect.Type) *structEqualPlan {
	if cached, ok := structEqualPlans.Load(t); ok {
		return cached.(*structEqualPlan)
	}
	plan := &structEqualPlan{}
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		if field.PkgPath == "" {
			if field.Tag.Get("json") == "-" {
				continue
			}
			if !typeCloneFlat(field.Type) {
				plan.deep = append(plan.deep, i)
				continue
			}
		}
		start, end := field.Offset, field.Offset+field.Type.Size()
		if last := len(plan.ranges) - 1; last >= 0 && plan.ranges[last][1] == start {
			plan.ranges[last][1] = end
		} else if end > start {
			plan.ranges = append(plan.ranges, [2]uintptr{start, end})
		}
	}
	actual, _ := structEqualPlans.LoadOrStore(t, plan)
	return actual.(*structEqualPlan)
}

func valueBytes(value reflect.Value, offset, size uintptr) []byte {
	return unsafe.Slice((*byte)(unsafe.Add(unsafe.Pointer(value.UnsafeAddr()), offset)), size)
}

// metadataValueEqual reports whether two metadata values persist the same
// way. Snapshots are value copies of each other, so flat element runs are
// compared as memory and only reference fields are walked; any byte
// difference falls back to reflect.DeepEqual. It never reports different
// values as equal.
func metadataValueEqual(a, b reflect.Value) bool {
	switch a.Kind() {
	case reflect.Slice:
		if a.IsNil() != b.IsNil() || a.Len() != b.Len() {
			return false
		}
		if a.Len() == 0 || a.Pointer() == b.Pointer() {
			return true
		}
		elem := a.Type().Elem()
		if typeCloneFlat(elem) {
			size := elem.Size() * uintptr(a.Len())
			if size > 0 && bytes.Equal(valueBytes(a.Index(0), 0, size), valueBytes(b.Index(0), 0, size)) {
				return true
			}
			return reflect.DeepEqual(a.Interface(), b.Interface())
		}
		for i := 0; i < a.Len(); i++ {
			if !metadataValueEqual(a.Index(i), b.Index(i)) {
				return false
			}
		}
		return true
	case reflect.Struct:
		if !a.CanAddr() || !b.CanAddr() {
			return reflect.DeepEqual(a.Interface(), b.Interface())
		}
		plan := structEqualPlanFor(a.Type())
		for _, span := range plan.ranges {
			if !bytes.Equal(valueBytes(a, span[0], span[1]-span[0]), valueBytes(b, span[0], span[1]-span[0])) {
				return reflect.DeepEqual(a.Interface(), b.Interface())
			}
		}
		for _, index := range plan.deep {
			if !metadataValueEqual(a.Field(index), b.Field(index)) {
				return false
			}
		}
		return true
	case reflect.Map:
		if a.IsNil() != b.IsNil() || a.Len() != b.Len() {
			return false
		}
		if a.Len() == 0 || a.Pointer() == b.Pointer() {
			return true
		}
		if a.Type().Key().Kind() != reflect.String {
			return reflect.DeepEqual(a.Interface(), b.Interface())
		}
		// Per-key compare so slices of structs (project updates by project)
		// take the memory fast path instead of a deep walk.
		iter := a.MapRange()
		for iter.Next() {
			other := b.MapIndex(iter.Key())
			if !other.IsValid() || !metadataValueEqual(addressable(iter.Value()), addressable(other)) {
				return false
			}
		}
		return true
	case reflect.Pointer:
		if a.IsNil() || b.IsNil() {
			return a.IsNil() == b.IsNil()
		}
		return a.Pointer() == b.Pointer() || metadataValueEqual(a.Elem(), b.Elem())
	case reflect.String:
		return a.String() == b.String()
	default:
		return reflect.DeepEqual(a.Interface(), b.Interface())
	}
}

type releaseOrderEntry struct {
	pipeline string
	position float64
	archived bool
}

type releaseOrderCheck struct {
	previous  map[string]releaseOrderEntry
	pipelines map[string]bool
}

// Capture the callback's order before the per-record merge can replace its
// preimages. A new release can take a position even in an empty collection.
func changedReleaseOrder(before, after *domain.Bootstrap, field string) *releaseOrderCheck {
	entries := func(data *domain.Bootstrap) map[string]releaseOrderEntry {
		result := map[string]releaseOrderEntry{}
		if field == "releases" {
			for i := range data.Releases {
				r := &data.Releases[i]
				result[r.ID] = releaseOrderEntry{r.PipelineID, r.Position, r.ArchivedAt != nil}
			}
		} else {
			for i := range data.ReleasePipelines {
				p := &data.ReleasePipelines[i]
				result[p.ID] = releaseOrderEntry{position: p.Position}
			}
		}
		return result
	}
	check := &releaseOrderCheck{previous: entries(before), pipelines: map[string]bool{}}
	for id, entry := range entries(after) {
		if old, ok := check.previous[id]; !ok || old != entry {
			// A move changes both orders. The empty ID is the unassigned list.
			check.pipelines[entry.pipeline] = true
			if ok {
				check.pipelines[old.pipeline] = true
			}
		}
	}
	if len(check.pipelines) == 0 {
		return nil
	}
	return check
}

// Serialize allocations on the collection's own counter. Check the live
// ordering columns after the wait, including rows added by another writer.
func (s *SQLiteStore) checkReleaseOrder(ctx context.Context, tx *sqlTx, workspace, field string, check *releaseOrderCheck) error {
	previous := check.previous
	// Inline lists use the root comparison.
	if len(previous) > 0 {
		backed, err := metadataFieldRecordBacked(ctx, tx, workspace, field, reflect.TypeFor[[]string]())
		if err != nil || !backed {
			return err
		}
	}
	if tx.dialect != "sqlite" {
		if _, err := tx.ExecContext(ctx, "INSERT INTO metadata_field_versions(workspace_key,field,version) VALUES(?,?,0) ON CONFLICT(workspace_key,field) DO UPDATE SET version=metadata_field_versions.version", workspace, field); err != nil {
			return err
		}
	}
	columns := "COALESCE(" + s.jsonText("data", "position") + ",'0')"
	where, params := "workspace_key=? AND field=?", []any{workspace, field}
	if field == "releases" {
		pipeline := "COALESCE(" + s.jsonText("data", "pipelineId") + ",'')"
		columns += "," + pipeline + ",CASE WHEN " + s.jsonText("data", "archivedAt") + " IS NULL THEN 0 ELSE 1 END"
		clause, ids := bindList(pipeline, sortedKeys(check.pipelines))
		where += " AND " + clause
		params = append(params, ids...)
	}
	rows, err := tx.QueryContext(ctx, "SELECT record_key,"+columns+" FROM workspace_metadata_records WHERE "+where, params...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var conflicts []metadataRecordKey
	for rows.Next() {
		var id string
		var live releaseOrderEntry
		args := []any{&id, &live.position}
		if field == "releases" {
			args = append(args, &live.pipeline, &live.archived)
		}
		if err := rows.Scan(args...); err != nil {
			return err
		}
		// SQL collations can also match a differently cased pipeline ID.
		if !check.pipelines[live.pipeline] {
			continue
		}
		if old, ok := previous[id]; !ok || old != live {
			conflicts = append(conflicts, metadataRecordKey{field, id})
		}
		delete(previous, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for id, old := range previous {
		if check.pipelines[old.pipeline] {
			conflicts = append(conflicts, metadataRecordKey{field, id})
		}
	}
	if len(conflicts) > 0 {
		return &metadataConflictError{keys: conflicts}
	}
	return nil
}

// writeWorkspaceMetadataDelta persists target as the workspace metadata when
// before is the state it was changed from. It produces the same rows and
// root document as writeWorkspaceMetadata(target) but only encodes, reads and
// rewrites the top-level fields that differ. A record another write changed
// since before was read gets only target's change (see rebaseMetadata);
// target then holds the merged record. It reports whether anything was
// written.
func (s *SQLiteStore) writeWorkspaceMetadataDelta(ctx context.Context, tx *sqlTx, workspace string, before domain.Bootstrap, target *domain.Bootstrap) (bool, error) {
	owner := legacyMetadataDeltaOwner(ctx)
	before, after := compactImportInputs(collectionMetadata(before)), compactImportInputs(collectionMetadata(*target))
	changed := changedMetadataFields(before, after)
	// A missing delivery policy has no row to lock. Take the existing
	// root read before rebase whenever this edit can change a collection
	// that the scheduler checks under its shared root lock.
	const readRoot = "SELECT workspace_id,data FROM workspace_states WHERE workspace_key=?"
	var previousID string
	var previousRoot []byte
	var err error
	lockRoot := false
	for _, field := range changed {
		switch field.name {
		case "pushSubscriptions", "notificationPreferences", "settings", "teamSettings", "userSettings", "users", "workspaceSettings":
			lockRoot = true
		}
	}
	// Decide conservatively before reading the stored shapes. Inline
	// values and nil collections can require a root patch.
	if !lockRoot && tx.dialect != "sqlite" && !tx.metadataRootNoWait && tx.metadataWrites == 0 {
		for _, field := range changed {
			if field.name == "workspace" || field.name == "viewer" ||
				!splitDeltaField(reflect.ValueOf(&before).Elem().Field(field.index)) ||
				!splitDeltaField(reflect.ValueOf(&after).Elem().Field(field.index)) {
				lockRoot = true
				break
			}
		}
	}
	var rows []metadataRecordChange
	if len(changed) > 0 && tx.expectedEpoch != nil {
		var left, right domain.Bootstrap
		for _, f := range changed {
			reflect.ValueOf(&left).Elem().Field(f.index).Set(reflect.ValueOf(&before).Elem().Field(f.index))
			reflect.ValueOf(&right).Elem().Field(f.index).Set(reflect.ValueOf(&after).Elem().Field(f.index))
		}
		var root map[string]json.RawMessage
		rows, root, err = scaleRecordChanges(ctx, owner, left, right)
		if err != nil {
			return false, err
		}
		lockRoot = lockRoot || len(root) > 0 && tx.dialect != "sqlite"
	}
	if lockRoot {
		err = tx.QueryRowContext(ctx, readRoot+tx.metadataRootLock(), workspace).Scan(&previousID, &previousRoot)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, deleteLockError(err)
		}
	}
	if len(changed) > 0 {
		if tx.expectedEpoch != nil {
			tx.deltaInserts = map[metadataRecordKey]bool{}
			defer func() { tx.deltaInserts = nil }()
			var keys []RecordKey
			for _, r := range rows {
				key := RecordKey{r.field, r.key}
				// Reuse only rows found and locked before cycle selection.
				if r.field != "cycleSettings" || tx.cycleLockWorkspace != workspace || !tx.cycleSettingsLocks[key] {
					keys = append(keys, key)
				}
				tx.deltaInserts[metadataRecordKey{r.field, r.key}] = r.insert
			}
			// Relative moves can renumber even rows whose payloads and
			// logical positions stayed the same. Include the surviving group
			// in the existing sorted lock pass. End insertions keep old orders.
			if tx.dialect != "sqlite" {
				for _, field := range changed {
					old := reflect.ValueOf(&before).Elem().Field(field.index)
					next := reflect.ValueOf(&after).Elem().Field(field.index)
					if old.Kind() != reflect.Slice || !splitDeltaField(old) || !splitDeltaField(next) {
						continue
					}
					positions := newMetadataCollection(field, old).ids
					if metadataArrayReordered(positions, next) {
						for id := range positions {
							keys = append(keys, RecordKey{field.name, id})
						}
					}
				}
			}
			for _, id := range initiativeLinkBasisFrom(ctx).records()["projects"] {
				keys = append(keys, RecordKey{"projects", id})
			}
			if _, err := lockRecordRows(ctx, tx, workspace, keys, true); err != nil {
				return false, err
			}
		}
		// The repair of initiative links adds to an initiative what a project
		// says. That project's row is locked and read again here too.
		basis := initiativeLinkBasisFrom(ctx)
		var releases, pipelines *releaseOrderCheck
		for _, field := range changed {
			switch field.name {
			case "releases":
				releases = changedReleaseOrder(&before, &after, field.name)
			case "releasePipelines":
				pipelines = changedReleaseOrder(&before, &after, field.name)
			}
		}
		replaced, touched, err := s.rebaseMetadata(ctx, tx, workspace, &before, &after, changed, basis.records())
		if err == nil {
			err = basis.check(after.Projects)
		}
		if err == nil && pipelines != nil {
			err = s.checkReleaseOrder(ctx, tx, workspace, "releasePipelines", pipelines)
		}
		if err == nil && releases != nil {
			err = s.checkReleaseOrder(ctx, tx, workspace, "releases", releases)
		}
		if err == nil {
			err = tx.holdExpectedAuthzEpoch(ctx)
		}
		if err != nil {
			return false, err
		}
		if touched {
			// Compacted jobs are copies of target's: merges made in them in
			// place go back too.
			for _, field := range changed {
				if (field.name == "importJobs" || field.name == "migrationJobs") && !slices.Contains(replaced, field) {
					replaced = append(replaced, field)
				}
			}
		}
		source, destination := reflect.ValueOf(&after).Elem(), reflect.ValueOf(target).Elem()
		for _, field := range replaced {
			setRebasedField(field, destination.Field(field.index), source.Field(field.index))
		}
		if touched {
			changed = changedMetadataFields(before, after)
		}
	}
	if !lockRoot {
		err = tx.QueryRowContext(ctx, readRoot, workspace).Scan(&previousID, &previousRoot)
	}
	if errors.Is(err, sql.ErrNoRows) {
		// No stored document to patch: write the whole snapshot.
		raw, err := s.encodeWorkspaceMetadata(after)
		if err != nil {
			return false, err
		}
		return true, writeWorkspaceMetadata(ctx, tx, workspace, after.Workspace.ID, raw)
	}
	if err != nil {
		return false, err
	}
	if len(changed) == 0 && previousID == after.Workspace.ID {
		return false, nil
	}
	root := map[string]json.RawMessage{}
	if err := json.Unmarshal(previousRoot, &root); err != nil {
		return false, err
	}
	storedShapes := map[string]string{}
	if manifest, ok := root[metadataCollectionsKey]; ok {
		if err := json.Unmarshal(manifest, &storedShapes); err != nil {
			return false, err
		}
	}
	refs := newIssueReferences(domain.Bootstrap{Users: after.Users})
	// Record-backed entity lists whose edit keeps the stored order (in-place
	// edits, removals, additions at either end) are written element by
	// element; everything else goes through the per-field record sync.
	slow := changed[:0:0]
	for _, field := range changed {
		if storedShapes[field.name] == "updates" {
			done, err := writeUpdatesFieldDelta(ctx, tx, workspace, refs, field, reflect.ValueOf(&before).Elem().Field(field.index), reflect.ValueOf(&after).Elem().Field(field.index))
			if err != nil {
				return false, err
			}
			if done {
				continue
			}
		}
		if storedShapes[field.name] == "array" {
			done, err := writeArrayFieldDelta(ctx, tx, workspace, refs, field, reflect.ValueOf(&before).Elem().Field(field.index), reflect.ValueOf(&after).Elem().Field(field.index))
			if err != nil {
				return false, err
			}
			if done {
				continue
			}
		}
		slow = append(slow, field)
	}
	changed = slow
	partial := reflect.New(reflect.TypeFor[domain.Bootstrap]()).Elem()
	prior := reflect.New(reflect.TypeFor[domain.Bootstrap]()).Elem()
	source, original := reflect.ValueOf(&after).Elem(), reflect.ValueOf(&before).Elem()
	names := make([]string, 0, len(changed))
	for _, field := range changed {
		partial.Field(field.index).Set(source.Field(field.index))
		prior.Field(field.index).Set(original.Field(field.index))
		names = append(names, field.name)
	}
	partRoot, partShapes, partRecords, err := splitMetadataImage(ctx, owner, partial, false)
	if err != nil {
		return false, err
	}
	// The stored rows of these fields are the before snapshot's records, so
	// the database only needs to supply keys and orders.
	_, _, knownRecords, err := splitMetadataImage(ctx, owner, prior, false)
	if err != nil {
		return false, err
	}
	selected := map[string]bool{}
	for _, name := range names {
		selected[name] = true
	}
	wanted := map[metadataRecordKey]metadataRecord{}
	for key, value := range partRecords {
		if selected[key.field] {
			wanted[key] = value
		}
	}
	shapes := map[string]string{}
	for name, shape := range partShapes {
		if selected[name] {
			shapes[name] = shape
		}
	}
	if err := s.syncMetadataDelta(ctx, tx, workspace, refs, storedShapes, shapes, partRoot, wanted, names, knownRecords); err != nil {
		return false, err
	}
	patchRoot := func(root map[string]json.RawMessage, storedShapes map[string]string) ([]byte, error) {
		for _, name := range names {
			if value, ok := partRoot[name]; ok {
				root[name] = value
			} else {
				delete(root, name)
			}
			if shape, ok := shapes[name]; ok {
				storedShapes[name] = shape
			} else {
				delete(storedShapes, name)
			}
		}
		return encodeLegacyMetadataRoot(ctx, owner, root, storedShapes)
	}
	raw, err := patchRoot(root, storedShapes)
	if err != nil {
		return false, err
	}
	if previousID == after.Workspace.ID && bytes.Equal(previousRoot, raw) {
		return true, nil
	}
	// A rebase or a different stored layout can still require a root patch.
	if !lockRoot {
		tx.metadataRootNoWait = true
		if err := tx.QueryRowContext(ctx, readRoot+tx.metadataRootLock(), workspace).Scan(&previousID, &previousRoot); err != nil {
			return false, deleteLockError(err)
		}
		root, storedShapes = map[string]json.RawMessage{}, map[string]string{}
		if err := json.Unmarshal(previousRoot, &root); err != nil {
			return false, err
		}
		if manifest, ok := root[metadataCollectionsKey]; ok {
			if err := json.Unmarshal(manifest, &storedShapes); err != nil {
				return false, err
			}
		}
		if raw, err = patchRoot(root, storedShapes); err != nil {
			return false, err
		}
	}
	if len(raw) > s.maxStateBytes {
		return false, fmt.Errorf("workspace state exceeds %d bytes", s.maxStateBytes)
	}
	if previousID == after.Workspace.ID && bytes.Equal(previousRoot, raw) {
		return true, nil
	}
	tx.metadataWritten = true
	_, err = tx.ExecContext(ctx, `UPDATE workspace_states SET workspace_id=?,data=?,updated_at=? WHERE workspace_key=?`, after.Workspace.ID, raw, formatStoredTime(time.Now()), workspace)
	return true, err
}

func splitDeltaField(value reflect.Value) bool {
	switch value.Kind() {
	case reflect.Slice:
		if value.IsNil() || value.Type().Elem().Kind() != reflect.Struct {
			return false
		}
		id, ok := value.Type().Elem().FieldByName("ID")
		if !ok || id.Type.Kind() != reflect.String || len(id.Index) != 1 {
			return false
		}
		seen := make(map[string]bool, value.Len())
		for i := 0; i < value.Len(); i++ {
			if !addMetadataArrayID(seen, value.Index(i).Field(id.Index[0]).String()) {
				return false
			}
		}
		return true
	case reflect.Map:
		if value.Type().Key().Kind() != reflect.String {
			return false
		}
		keys := value.MapRange()
		for keys.Next() {
			if keys.Key().Len() > 191 {
				return false
			}
		}
		return !value.IsNil()
	default:
		// Workspace and viewer are handled by the caller. Other structs
		// are stored as dictionaries.
		return value.Kind() == reflect.Struct
	}
}

// A row-backed list keeps its [] placeholder even when the encoder emits
// null or omits the empty slice. Only the rows change. A nonempty list with
// unusable IDs still needs the ordinary conversion to inline storage.
func keepEmptyMetadataArray(name, prior string, root map[string]json.RawMessage, shapes map[string]string) {
	if prior != "array" || shapes[name] != "" || (root[name] != nil && !bytes.Equal(root[name], []byte("null"))) {
		return
	}
	// A raw JSON setting can also have held an array.
	field, ok := metadataFieldByName(name)
	if !ok {
		return
	}
	kind := reflect.TypeFor[domain.Bootstrap]().Field(field.index).Type
	if kind.Kind() == reflect.Slice && kind.Elem().Kind() == reflect.Struct {
		root[name] = json.RawMessage("[]")
		shapes[name] = "array"
	}
}

type inlinePreimageKey struct{}

// A conversion removes every stored row. Lock them without retaining
// payloads, then check the revision of the image the callback read.
// Defaults and packed data have no byte-for-byte SQL counterpart.
func (s *SQLiteStore) syncMetadataDelta(ctx context.Context, tx *sqlTx, workspace string, refs issueReferences, prior, shapes map[string]string, root map[string]json.RawMessage, wanted map[metadataRecordKey]metadataRecord, names []string, known map[metadataRecordKey]metadataRecord) error {
	var moving []string
	for _, name := range names {
		keepEmptyMetadataArray(name, prior[name], root, shapes)
		if prior[name] != "" && shapes[name] == "" {
			moving = append(moving, name)
		}
	}
	slices.Sort(moving)
	for _, name := range moving {
		// Rebase may already hold later rows or the epoch. Never queue
		// for an earlier lock while those are held.
		if tx.dialect != "sqlite" {
			table, order := metadataRowLockOrder(tx.dialect)
			if err := lockRows(ctx, tx, "SELECT 1 FROM "+table+" WHERE workspace_key=? AND field=? ORDER BY "+order+" FOR UPDATE NOWAIT", workspace, name); err != nil {
				return deleteLockError(err)
			}
		}
	}
	if len(moving) != 0 {
		stamp, err := readMetadataStamp(ctx, tx, workspace)
		if err != nil {
			return err
		}
		if base, ok := ctx.Value(inlinePreimageKey{}).(copyStamp); ok {
			if base != stamp {
				return errMutationCopyStale
			}
		} else if write, _ := ctx.Value(metadataWriteKey{}).(*metadataWrite); write != nil && write.workspace == workspace {
			if !write.exact || write.base.workspaceID != stamp.workspaceID || write.base.revision != stamp.revision {
				return errMutationCopyStale
			}
		} else {
			// A caller supplying an explicit image need not have installed it.
			// Certify the converted rows themselves when the copy cannot do so.
			current := false
			if s.metadataResidency != nil {
				current = s.metadataResidency.checkInstalledStamp(workspace, stamp) == nil
			} else if base, ok := s.copyRevisionOf(workspace); ok {
				current = base.workspaceID == stamp.workspaceID && base.revision == stamp.revision
			}
			if !current {
				stored := storedMetadataRecordMap(tx.dialect, known)
				for _, name := range moving {
					if prior[name] != "array" || legacyMetadataDeltaOwner(ctx) != nil {
						return errMutationCopyStale
					}
					if err := checkInlineRows(ctx, tx, workspace, name, refs, stored); err != nil {
						return err
					}
				}
			}
		}
	}
	return syncMetadataRecords(ctx, tx, workspace, refs, shapes, wanted, names, known)
}

// Every row must still be present, in the same relative order. Read one
// payload at a time under the locks taken by syncMetadataDelta.
func checkInlineRows(ctx context.Context, tx *sqlTx, workspace, field string, refs issueReferences, known map[metadataRecordKey]metadataRecord) error {
	remaining := 0
	for key := range known {
		if key.field == field {
			remaining++
		}
	}
	rows, err := tx.QueryContext(ctx, "SELECT record_key,data FROM workspace_metadata_records WHERE workspace_key=? AND field=? ORDER BY collection_order,record_key", workspace, field)
	if err != nil {
		return err
	}
	defer rows.Close()
	index := 0
	for rows.Next() {
		var key string
		var data []byte
		if err := rows.Scan(&key, &data); err != nil {
			return err
		}
		record, ok := known[metadataRecordKey{field, key}]
		if !ok || record.order != index || !storedRecordEqual(tx, refs, field, data, record.data) {
			return errMutationCopyStale
		}
		index++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if index != remaining {
		return errMutationCopyStale
	}
	return nil
}

func splitMetadataImage(ctx context.Context, owner *ResourceRead, value reflect.Value, pageLimited bool) (map[string]json.RawMessage, map[string]string, map[metadataRecordKey]metadataRecord, error) {
	raw, release, err := encodeLegacyDeltaJSON(ctx, owner, value)
	if err != nil {
		return nil, nil, nil, err
	}
	defer release()
	if pageLimited {
		budget := newMetadataHydrationBudget()
		if err := budget.consume(raw); err != nil {
			return nil, nil, nil, err
		}
	}
	if err := reserveLegacyMetadataSplit(ctx, owner, raw); err != nil {
		return nil, nil, nil, err
	}
	return splitWorkspaceMetadataOwned(ctx, owner, raw)
}

func reserveLegacyMetadataSplit(ctx context.Context, owner *ResourceRead, raw []byte) error {
	if owner == nil {
		return nil
	}
	// Splitting can copy root members, parent lists and their items, then
	// put each item in a separately encoded update row.
	work, err := metadataOffloadAssemblyWork(ctx, raw, 5)
	if err != nil {
		return err
	}
	return owner.reserve(ctx, work)
}

func encodeLegacyDeltaJSON(ctx context.Context, owner *ResourceRead, value reflect.Value) ([]byte, func(), error) {
	if owner != nil {
		return owner.store.encodeMetadataMutationPayload(ctx, value.Interface())
	}
	raw, err := json.Marshal(value.Interface())
	return raw, func() {}, err
}

func encodeLegacyMetadataRoot(ctx context.Context, owner *ResourceRead, root map[string]json.RawMessage, shapes map[string]string) ([]byte, error) {
	encode := func(value any) ([]byte, error) {
		if owner != nil {
			return encodeOwnedMetadataRecord(ctx, owner, reflect.ValueOf(value))
		}
		return json.Marshal(value)
	}
	manifest, err := encode(shapes)
	if err != nil {
		return nil, err
	}
	root[metadataCollectionsKey] = manifest
	raw, err := encode(root)
	if err != nil {
		return nil, err
	}
	return StripJSONNUL(raw), nil
}

// setRebasedField sets a target's field to its rebased (compacted) value.
// Import and migration jobs keep the target's inputs (compactImportInputs).
func setRebasedField(field metadataField, destination, source reflect.Value) {
	if field.name != "importJobs" && field.name != "migrationJobs" {
		destination.Set(source)
		return
	}
	merged := cloneMetadataContainer(source)
	old := newMetadataCollection(field, destination)
	rebased := newMetadataCollection(field, merged)
	for key := range rebased.ids {
		if record, ok := old.record(key); ok {
			current, _ := rebased.record(key)
			keepImportInputs(field.name, current, record)
		}
	}
	destination.Set(merged)
}

// persistMetadataTx writes the metadata delta relative to the stored state.
func (s *SQLiteStore) persistMetadataTx(ctx context.Context, tx *sqlTx, workspace string, before domain.Bootstrap, after *domain.Bootstrap) error {
	_, err := s.writeWorkspaceMetadataDelta(ctx, tx, workspace, before, after)
	return err
}

// WorkspaceMetadataFields clones only the named top-level metadata fields
// (JSON names) plus the workspace record. Background checks that look at one
// collection (webhooks, loops, integration deliveries) use it instead of
// copying every record in the workspace under the read lock.
func (s *SQLiteStore) WorkspaceMetadataFields(workspace string, fields ...string) (domain.Bootstrap, bool) {
	data, ok, _ := s.WorkspaceMetadataFieldsContext(context.Background(), workspace, fields...)
	return data, ok
}

// WorkspaceMetadataFieldsContext retains the caller's wait limits and
// distinguishes a refused view from a missing workspace.
func (s *SQLiteStore) WorkspaceMetadataFieldsContext(ctx context.Context, workspace string, fields ...string) (domain.Bootstrap, bool, error) {
	if view, release, handled, err := s.coldAccessorViewKept(ctx, "WorkspaceMetadataFields", workspace, append(make([]string, 0, len(fields)), fields...), false, false); handled {
		defer release()
		if view == nil {
			return domain.Bootstrap{}, false, err
		}
		return view.WorkspaceMetadataFieldsContext(ctx, view.lastWorkspaceKey, fields...)
	}
	if s.skeletalFields(fields) {
		return domain.Bootstrap{}, false, ErrBoundedMetadataCoverage
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if workspace == "" {
		workspace = s.lastWorkspaceKey
	}
	data, ok := s.workspaces[workspace]
	if !ok {
		return domain.Bootstrap{}, false, nil
	}
	result := domain.Bootstrap{Workspace: data.Workspace}
	source, target := reflect.ValueOf(&data).Elem(), reflect.ValueOf(&result).Elem()
	for _, field := range persistedMetadataFields() {
		for _, name := range fields {
			if name == field.name {
				target.Field(field.index).Set(source.Field(field.index))
			}
		}
	}
	return cloneBootstrap(result), true, nil
}

// writeArrayFieldDelta persists a changed record-backed entity list without
// encoding or reading the unchanged entries. It handles lists whose surviving
// entries keep their relative order and whose new entries sit before the first
// or after the last surviving entry; the assigned orders then equal what
// issueCollectionOrder gives the full write. It reports false (and writes
// nothing) for any other shape of change.
func writeArrayFieldDelta(ctx context.Context, tx *sqlTx, workspace string, refs issueReferences, field metadataField, before, after reflect.Value) (bool, error) {
	if before.Kind() != reflect.Slice || before.Type().Elem().Kind() != reflect.Struct || after.IsNil() || before.IsNil() {
		return false, nil
	}
	idField, ok := before.Type().Elem().FieldByName("ID")
	if !ok || idField.Type.Kind() != reflect.String || len(idField.Index) != 1 {
		return false, nil
	}
	idOf := func(list reflect.Value, i int) string { return list.Index(i).Field(idField.Index[0]).String() }
	positions := make(map[string]int, before.Len())
	for i := 0; i < before.Len(); i++ {
		positions[idOf(before, i)] = i
	}
	locked, _ := ctx.Value(fullProjectRowsKey{}).(map[string][32]byte)
	seen := make(map[string]bool, after.Len())
	first, last, lastPosition, tail := -1, -1, -1, false
	for i := 0; i < after.Len(); i++ {
		id := idOf(after, i)
		if id == "" || len(id) > 191 || seen[id] {
			return false, nil
		}
		// PostgreSQL strips NULs, so an earlier upsert can alias any locked key.
		if locked != nil && tx.dialect == "postgres" && strings.ContainsRune(id, 0) {
			locked = nil
		}
		seen[id] = true
		position, existed := positions[id]
		if !existed {
			// New entries before the first surviving entry form the head; any
			// after it start the tail.
			tail = tail || first >= 0
			continue
		}
		if tail || position <= lastPosition {
			return false, nil
		}
		if first < 0 {
			first = i
		}
		last, lastPosition = i, position
	}
	if first < 0 {
		return false, nil
	}
	type pending struct {
		index int
		key   metadataRecordKey
	}
	changed := []pending{}
	for i := first; i <= last; i++ {
		if !metadataValueEqual(before.Index(positions[idOf(after, i)]), after.Index(i)) {
			changed = append(changed, pending{i, metadataRecordKey{field.name, idOf(after, i)}})
		}
	}
	lookup := []string{idOf(after, first), idOf(after, last)}
	for _, item := range changed {
		lookup = append(lookup, item.key.key)
	}
	orders := map[string]int{}
	budget := legacyMetadataDeltaBudget(ctx)
	if budget != nil {
		locked = nil
		selected, err := budget.arrayOrders(ctx, tx, workspace, field.name, lookup)
		if err != nil {
			return false, err
		}
		orders = selected
	} else {
		clause, args := bindList("record_key", lookup)
		columns := "record_key,collection_order"
		var key, storage string
		var order int
		dest := []any{&key, &order}
		checkType := tx.dialect == "sqlite" && field.name == "projects" && len(locked) > 0
		if checkType {
			// SQLite also compares the storage class when updating record versions.
			columns += ",typeof(data)"
			dest = append(dest, &storage)
		}
		rows, err := tx.QueryContext(ctx, `SELECT `+columns+` FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND `+clause, append([]any{workspace, field.name}, args...)...)
		if err != nil {
			return false, err
		}
		for rows.Next() {
			if err := rows.Scan(dest...); err != nil {
				rows.Close()
				return false, err
			}
			if checkType && storage != "blob" {
				delete(locked, key)
			}
			orders[key] = order
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return false, err
		}
	}
	for _, key := range lookup {
		if _, ok := orders[key]; !ok {
			// The stored rows differ from the snapshot; let the full sync fix it.
			return false, nil
		}
	}
	firstOrder, lastOrder := orders[idOf(after, first)], orders[idOf(after, last)]
	var search []any
	flush := func() error {
		if len(search) == 0 {
			return nil
		}
		page := search
		search = nil
		if tx.dialect == "mysql" {
			return repairImportProjectSearchPage(ctx, tx, workspace, page)
		}
		one := metadataSQLStageLegacySearchSQL(tx.dialect)
		const tuple = "(?,?,?,?)"
		n := len(page) / 4
		q := strings.Replace(one, tuple, strings.TrimSuffix(strings.Repeat(tuple+",", n), ","), 1)
		// Keep the single-row bill, including the journal repair threshold.
		if err := tx.admitStatementWriteBytes(n*len(one) - len(q)); err != nil {
			return err
		}
		return writeSearchIndexRepair(ctx, tx, workspace, q, page...)
	}
	owner := legacyMetadataDeltaOwner(ctx)
	write := func(i, order int, previous []byte) error {
		raw, release, err := encodeLegacyDeltaJSON(ctx, owner, after.Index(i))
		if err != nil {
			return err
		}
		defer release()
		if owner != nil {
			scratch := &ResourceRead{store: owner.store}
			defer scratch.Close()
			if err := reserveLegacyDisplayComparison(ctx, scratch, field.name, previous, raw); err != nil {
				return err
			}
		}
		if previous != nil && refs.equalDisplayData(previous, raw) {
			return nil
		}
		key, record := metadataRecordKey{field.name, idOf(after, i)}, metadataRecord{data: raw, order: order}
		// Surviving entries on this path keep the exact stored order.
		// A matching project still needs the ordinary search repair.
		if field.name == "projects" && previous != nil && owner == nil && !tx.deltaInserts[key] {
			if hash, ok := locked[key.key]; ok && hash == sha256.Sum256(StripJSONNUL(raw)) {
				tx.metadataWritten = true
				if err := tx.checkProjectWriter(ctx, workspace); err != nil {
					return err
				}
				data := StripJSONNUL(raw)
				if err := tx.admitStatementWriteBytes(len(metadataSQLStageLegacyRowSQL) + len(workspace) + len(field.name) + len(key.key) + 16 + len(data)); err != nil {
					return err
				}
				if err := syncNewCommentMentions(ctx, tx, workspace, key.key, data, previous); err != nil {
					return err
				}
				text := metadataSearchText(data)
				content := capSearchText(text, tx.database.searchMaxChars)
				if len(content) > 2048 {
					if err := flush(); err != nil {
						return err
					}
					if tx.dialect == "mysql" {
						return repairImportProjectSearch(ctx, tx, workspace, key.key, content)
					}
					return writeSearchIndexRepair(ctx, tx, workspace, metadataSQLStageLegacySearchSQL(tx.dialect), workspace, field.name, key.key, content)
				}
				if len(content) < len(text) {
					content = strings.Clone(content)
				}
				search = append(search, workspace, field.name, key.key, content)
				if len(search) == 64*4 {
					return flush()
				}
				return nil
			}
		}
		if err := flush(); err != nil {
			return err
		}
		if owner != nil {
			return writeOwnedMetadataRecordRow(ctx, owner.store, tx, workspace, key, record, previous)
		}
		return writeMetadataRecordRow(ctx, tx, workspace, key, record, previous)
	}
	for i := 0; i < first; i++ {
		if err := write(i, firstOrder-first+i, nil); err != nil {
			return false, err
		}
	}
	for i := last + 1; i < after.Len(); i++ {
		if err := write(i, lastOrder+i-last, nil); err != nil {
			return false, err
		}
	}
	for _, item := range changed {
		err := func() error {
			previous, release, err := encodeLegacyDeltaJSON(ctx, owner, before.Index(positions[item.key.key]))
			if err != nil {
				return err
			}
			defer release()
			return write(item.index, orders[item.key.key], previous)
		}()
		if err != nil {
			return false, err
		}
	}
	if err := flush(); err != nil {
		return false, err
	}
	for i := 0; i < before.Len(); i++ {
		if id := idOf(before, i); !seen[id] {
			if err := deleteMetadataRecordRow(ctx, tx, workspace, metadataRecordKey{field.name, id}); err != nil {
				return false, err
			}
		}
	}
	return true, nil
}

// addressable returns value itself when it can be addressed (slice elements,
// struct fields) or an addressable copy (map values), so metadataValueEqual
// can compare its memory.
func addressable(value reflect.Value) reflect.Value {
	if value.CanAddr() {
		return value
	}
	copied := reflect.New(value.Type()).Elem()
	copied.Set(value)
	return copied
}

// writeUpdatesFieldDelta persists a changed per-parent update collection
// (projectUpdates, initiativeUpdates: parent id -> updates) by rewriting only
// the parents whose update list changed. Only those parents' updates are
// encoded, and only their stored rows (whose keys derive from the parent and
// update ids) are read, so a comment on one project's update costs the same
// however many updates the workspace holds. It reports false (and writes
// nothing) when the stored rows differ from the before snapshot, leaving the
// full field sync to repair them.
func writeUpdatesFieldDelta(ctx context.Context, tx *sqlTx, workspace string, refs issueReferences, field metadataField, before, after reflect.Value) (bool, error) {
	if before.Kind() != reflect.Map || before.Type().Key().Kind() != reflect.String || before.IsNil() || after.IsNil() {
		return false, nil
	}
	partialBefore, partialAfter := reflect.MakeMap(before.Type()), reflect.MakeMap(after.Type())
	changed := 0
	iter := after.MapRange()
	for iter.Next() {
		previous := before.MapIndex(iter.Key())
		if previous.IsValid() && metadataValueEqual(addressable(previous), addressable(iter.Value())) {
			continue
		}
		partialAfter.SetMapIndex(iter.Key(), iter.Value())
		if previous.IsValid() {
			partialBefore.SetMapIndex(iter.Key(), previous)
		}
		changed++
	}
	iter = before.MapRange()
	for iter.Next() {
		if !after.MapIndex(iter.Key()).IsValid() {
			partialBefore.SetMapIndex(iter.Key(), iter.Value())
			changed++
		}
	}
	if changed == 0 {
		return true, nil
	}
	owner := legacyMetadataDeltaOwner(ctx)
	split := func(value reflect.Value) (map[metadataRecordKey]metadataRecord, bool, error) {
		raw, release, err := encodeLegacyDeltaJSON(ctx, owner, value)
		if err != nil {
			return nil, false, err
		}
		defer release()
		if err := reserveLegacyMetadataSplit(ctx, owner, raw); err != nil {
			return nil, false, err
		}
		var items map[string]json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, false, err
		}
		return splitUpdateMetadataOwned(ctx, owner, field.name, items)
	}
	wanted, ok, err := split(partialAfter)
	if err != nil || !ok {
		return false, err
	}
	known, ok, err := split(partialBefore)
	if err != nil || !ok {
		return false, err
	}
	lookup := make([]string, 0, len(wanted)+len(known))
	for key := range known {
		lookup = append(lookup, key.key)
	}
	for key := range wanted {
		if _, ok := known[key]; !ok {
			lookup = append(lookup, key.key)
		}
	}
	previous := make(map[metadataRecordKey]metadataRecord, len(known))
	for start := 0; start < len(lookup); start += 500 {
		chunk := lookup[start:min(start+500, len(lookup))]
		if budget := legacyMetadataDeltaBudget(ctx); budget != nil {
			orders, err := budget.arrayOrders(ctx, tx, workspace, field.name, chunk)
			if err != nil {
				return false, err
			}
			for id, order := range orders {
				key := metadataRecordKey{field: field.name, key: id}
				value := metadataRecord{order: order}
				if stored, ok := known[key]; ok {
					value.data = stored.data
				}
				previous[key] = value
			}
			continue
		}
		clause, args := bindList("record_key", chunk)
		rows, err := tx.QueryContext(ctx, `SELECT record_key,collection_order FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND `+clause, append([]any{workspace, field.name}, args...)...)
		if err != nil {
			return false, err
		}
		for rows.Next() {
			key := metadataRecordKey{field: field.name}
			var value metadataRecord
			if err := rows.Scan(&key.key, &value.order); err != nil {
				rows.Close()
				return false, err
			}
			if stored, ok := known[key]; ok {
				value.data = stored.data
			}
			previous[key] = value
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return false, err
		}
	}
	for key := range known {
		if _, ok := previous[key]; !ok {
			// The stored rows differ from the snapshot; let the full sync fix it.
			return false, nil
		}
	}
	return true, applyMetadataRecords(ctx, tx, workspace, refs, map[string]string{field.name: "updates"}, wanted, previous, nil)
}

func (tx *sqlTx) readImportPacket(ctx context.Context) error {
	if tx.dialect == "mysql" && tx.importPacket == 0 {
		return tx.QueryRowContext(ctx, "SELECT @@SESSION.max_allowed_packet").Scan(&tx.importPacket)
	}
	return nil
}

// Only exact matches of the fixed-width digest and key can skip a repair.
// The columns can use another character set, so both are compared as UTF-8.
func repairImportProjectSearchPage(ctx context.Context, tx *sqlTx, workspace string, page []any) error {
	if err := tx.readImportPacket(ctx); err != nil {
		return err
	}
	var hits []string
	var err error
	if tx.importPacket >= 64<<10 {
		keys := make([]string, len(page)/4)
		for i := range keys {
			keys[i] = page[4*i+2].(string)
		}
		where, args := bindList("record_key", keys)
		query := `SELECT CONCAT(LOWER(SHA2(CONVERT(content USING utf8mb4),256)),CAST(CONVERT(record_key USING utf8mb4) AS BINARY)) FROM metadata_search_documents FORCE INDEX(PRIMARY)
			WHERE workspace_key=? AND field=? AND ` + where + " ORDER BY record_key FOR UPDATE"
		hits, err = queryStrings(ctx, tx, query, append([]any{workspace, "projects"}, args...)...)
		if err != nil {
			return err
		}
	}
	for row := range slices.Chunk(page, 4) {
		key, content := row[2].(string), row[3].(string)
		if len(hits) > 0 && slices.Contains(hits, metadataFingerprint([]byte(content))+key) {
			bill := len(metadataSQLStageLegacySearchSQL("mysql")) + len(workspace) + len("projects")
			err = tx.admitStatementWriteBytes(bill + len(key) + len(content))
		} else {
			// A repair can change a later key under the search column's collation.
			hits = nil
			err = repairImportProjectSearch(ctx, tx, workspace, key, content)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// Use the column's comparison and a single binding of the text per statement.
// Existing MySQL full-text documents need in-place updates. Preserve the
// original single upsert charge even when the document already matches.
func repairImportProjectSearch(ctx context.Context, tx *sqlTx, workspace, key, content string) error {
	var different bool
	err := tx.QueryRowContext(ctx, "SELECT content<>? FROM metadata_search_documents WHERE workspace_key=? AND field=? AND record_key=? FOR UPDATE", content, workspace, "projects", key).Scan(&different)
	bill := len(metadataSQLStageLegacySearchSQL("mysql"))
	if err == nil && !different {
		return tx.admitStatementWriteBytes(bill + len(workspace) + len("projects") + len(key) + len(content))
	}
	q := "UPDATE metadata_search_documents SET content=? WHERE workspace_key=? AND field=? AND record_key=?"
	args := []any{content, workspace, "projects", key}
	if errors.Is(err, sql.ErrNoRows) {
		q = "INSERT INTO metadata_search_documents(workspace_key,field,record_key,content) VALUES(?,?,?,?)"
		args = []any{workspace, "projects", key, content}
	} else if err != nil {
		return err
	}
	if err := tx.admitStatementWriteBytes(bill - len(q)); err != nil {
		return err
	}
	err = writeSearchIndexRepair(ctx, tx, workspace, q, args...)
	if DatabaseErrorCode(err) == "mysql_1062" {
		return ErrConcurrentWrite
	}
	return err
}
