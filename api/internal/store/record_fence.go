package store

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// The retry path already recovers these keys through conflictedMetadataKeys.
type errRecordVersionConflict = metadataConflictError

var errFieldVersionConflict = fmt.Errorf("metadata collection version conflict: %w", ErrConcurrentWrite)

// Only an exact snapshot with a settled journal can serve as a baseline
// for a later range proof. Bind the snapshot identity as well as its revision:
// a copied or repurposed state cannot certify an unrelated publication.
type recordFenceJournal struct {
	state                 *coldPublishState
	workspace, generation string
	stamp                 copyStamp
	head, epoch           int64
}

// readFieldVersions runs in the same SQL snapshot as the canonical records.
// A missing counter starts at zero, including workspaces predating migration 53.
// Append at most one header via indexed probes, without an extra round trip
// or a join that would drop a workspace with no field counters.
func (state *coldPublishState) readFieldVersions(ctx context.Context, tx *sqlTx, workspace string) error {
	state.journal = nil
	rows, err := tx.QueryContext(ctx, `SELECT field,version,0,0 FROM metadata_field_versions WHERE workspace_key=?
 UNION ALL
 SELECT NULL,h.head,1,COALESCE((SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?),0)
 FROM workspace_record_journal_heads h WHERE h.workspace_id=? AND h.head>=0 AND h.pruned<=h.head
 AND NOT EXISTS (SELECT 1 FROM record_journal WHERE workspace_id=? AND seq IS NULL)`,
		workspace, state.stamp.workspaceID, state.stamp.workspaceID, state.stamp.workspaceID)
	if err != nil {
		return err
	}
	defer rows.Close()
	state.workspace = workspace
	state.fieldVersions = make(map[string]int64)
	var journal *recordFenceJournal
	for rows.Next() {
		var field *string
		var version, epoch int64
		var header int
		if err := rows.Scan(&field, &version, &header, &epoch); err != nil {
			return err
		}
		if header == 1 {
			journal = &recordFenceJournal{state: state, workspace: workspace, generation: state.generation, stamp: state.stamp, head: version, epoch: epoch}
		} else if field != nil {
			state.fieldVersions[*field] = version
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	state.journal = journal
	return nil
}

// Each retained generation keeps its own immutable view even when a peer
// replaces the workspace's known publication. Never bind a newer view to an
// older source, or carry it into a fork whose new versions are unknown.
func (source *metadataLogicalSource) pinFenceState(workspace string, state *coldPublishState) {
	if state != nil && state.workspace == workspace && state.stamp == source.Stamp() && state.stamp.revision >= 0 && !source.behind.Load() {
		source.fenceState.CompareAndSwap(nil, state)
	}
}

func (source *metadataLogicalSource) versionOf(field, key string) (int64, bool, error) {
	state := source.fenceState.Load()
	if state == nil || state.records == nil || !state.fenceableCollection(field) {
		return 0, false, ErrRecordJournalCoverage
	}
	record, present := state.records[field][key]
	if present && record.version <= 0 {
		// A canonical row with no captured version is not an absent key.
		return 0, false, ErrRecordJournalCoverage
	}
	return record.version, present, nil
}

// Inline legacy collections have no complete per-row version history.
func (state *coldPublishState) fenceableCollection(field string) bool {
	root := state.occurrences[field]
	switch state.manifest[field] {
	case "array":
		return coldPublishRootEmpty(root, "[]")
	case "map", "updates":
		return coldPublishRootEmpty(root, "{}")
	default:
		return false
	}
}

func validateFenceSource(tx *sqlTx, workspace string, source *metadataLogicalSource) (*coldPublishState, error) {
	if source == nil || source.behind.Load() {
		return nil, ErrRecordJournalCoverage
	}
	state := source.fenceState.Load()
	if state == nil || state.workspace != workspace || state.stamp != source.Stamp() || state.generation == "" {
		return nil, ErrRecordJournalCoverage
	}
	ctx := tx.context()
	if err := checkRecordJournalCoverage(ctx, tx, workspace); err != nil {
		return nil, err
	}
	var valid int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_states w CROSS JOIN record_journal_mode m
        WHERE w.workspace_key=? AND w.workspace_id=? AND m.id=1 AND m.capturing=1 AND m.generation=?`,
		workspace, state.stamp.workspaceID, state.generation).Scan(&valid)
	if err != nil {
		return nil, err
	}
	if valid != 1 {
		return nil, ErrRecordJournalCoverage
	}
	return state, nil
}

// The whole-field fence is reserved for cold inputs. A missing counter has
// to be materialized before locking it, or an insert could escape the check.
func fenceFields(tx *sqlTx, workspace string, fields []string, source *metadataLogicalSource) error {
	if len(fields) == 0 {
		return nil
	}
	for _, field := range fields {
		if !slices.Contains(fenceableFields, field) {
			return ErrMetadataRecordQuery
		}
	}
	state, err := validateFenceSource(tx, workspace, source)
	if err != nil {
		return err
	}
	if state.fieldVersions == nil {
		return ErrRecordJournalCoverage
	}
	return fenceFieldVersions(tx, workspace, fields, state.fieldVersions)
}

// A narrow SQL projection can carry its own counters without certifying
// the rest of a lagging installed generation.
func fenceFieldVersions(tx *sqlTx, workspace string, fields []string, expected map[string]int64) error {
	return lockFieldVersions(tx, workspace, fields, expected, "")
}

func lockFieldVersions(tx *sqlTx, workspace string, fields []string, expected map[string]int64, writing string) error {
	ctx := tx.context()
	fields = slices.Clone(fields)
	slices.Sort(fields)
	for _, field := range slices.Compact(fields) {
		if !slices.Contains(fenceableFields, field) {
			return ErrMetadataRecordQuery
		}
		if _, ok := expected[field]; !ok {
			reserve := "INSERT INTO metadata_field_versions(workspace_key,field,version) VALUES(?,?,0) ON CONFLICT(workspace_key,field) DO "
			if field == writing {
				// MySQL shares an existing row for DO NOTHING. Two writers
				// could then never raise their locks.
				reserve += "UPDATE SET version=metadata_field_versions.version"
			} else {
				reserve += "NOTHING"
			}
			if _, err := tx.ExecContext(ctx, reserve, workspace, field); err != nil {
				return err
			}
		}
		var version int64
		err := tx.QueryRowContext(ctx, "SELECT version FROM metadata_field_versions WHERE workspace_key=? AND field=?"+fenceLock(tx, field == writing), workspace, field).Scan(&version)
		if err != nil {
			return err
		}
		if version != expected[field] {
			return errFieldVersionConflict
		}
	}
	return nil
}

func fenceLock(tx *sqlTx, write bool) string {
	// SQLite serializes writes. A stale snapshot cannot upgrade to a writer.
	if tx.dialect == "sqlite" {
		return ""
	}
	if write {
		return " FOR UPDATE"
	}
	return " FOR SHARE"
}

// Each SQLite key may be stored either as text or as a BLOB. Two parameters
// per identity, even for both encodings, fit below 999 per statement.
const recordFenceBatch = 200

// fenceRecords locks the canonical rows of every key before the first
// version, as each writer's journal capture does, and both in key order.
func fenceRecords(tx *sqlTx, workspace string, read, write []RecordKey, source *metadataLogicalSource) error {
	if len(read)+len(write) == 0 {
		return nil
	}
	if _, err := validateFenceSource(tx, workspace, source); err != nil {
		return err
	}
	exclusive := make(map[RecordKey]bool, len(read)+len(write))
	for _, key := range read {
		exclusive[key] = false
	}
	for _, key := range write {
		exclusive[key] = true
	}
	keys := slices.SortedFunc(maps.Keys(exclusive), compareRecordKeys)
	present := make(map[RecordKey]bool, len(keys))
	for _, key := range keys {
		if !validMetadataKey(key) {
			return ErrMetadataRecordQuery
		}
		_, ok, err := source.versionOf(key.Kind, key.ID)
		if err != nil {
			return err
		}
		present[key] = ok
	}
	for rest := keys; len(rest) != 0 && tx.dialect != "sqlite"; {
		n := 1
		for n < len(rest) && exclusive[rest[n]] == exclusive[rest[0]] {
			n++
		}
		if _, err := lockRecordRows(tx.context(), tx, workspace, rest[:n], exclusive[rest[0]]); err != nil {
			return err
		}
		rest = rest[n:]
	}
	var conflicts []metadataRecordKey
	// Lock the union in key order, taking each key's strongest mode once.
	// Absent keys are inserted before they are locked, so they share no
	// statement with present ones, and a shared one is reserved alone.
	for len(keys) != 0 {
		update := exclusive[keys[0]]
		n := 1
		for n < min(len(keys), recordFenceBatch) && exclusive[keys[n]] == update && present[keys[n]] == present[keys[0]] && (update || present[keys[n]]) {
			n++
		}
		part := keys[:n]
		keys = keys[n:]
		var absent []RecordKey
		if !present[part[0]] {
			absent = part
		}
		actual, err := tx.reserveAndLockVersions(workspace, part, absent, update)
		if err != nil {
			return err
		}
		for _, key := range part {
			expected, present, err := source.versionOf(key.Kind, key.ID)
			if err != nil {
				return err
			}
			row, found := actual[key]
			if !found && !present && tx.dialect != "sqlite" {
				return ErrRecordJournalCoverage
			}
			if present != (found && !row.deleted) || present && expected != row.version {
				conflicts = append(conflicts, metadataRecordKey{key.Kind, key.ID})
			}
		}
	}
	if len(conflicts) > 0 {
		return &errRecordVersionConflict{keys: conflicts}
	}
	return nil
}

// reserveAndLockVersions also supports create-only operations. Their expected
// state is always absence, independent of what the local replica has seen.
func (tx *sqlTx) reserveAndLockVersions(workspace string, part, absent []RecordKey, update bool) (map[RecordKey]lockedRecordVersion, error) {
	if tx.dialect != "sqlite" && len(absent) > 0 {
		if err := tx.reserveAbsentRecords(workspace, absent, update); err != nil {
			return nil, err
		}
	}
	actual, err := tx.lockRecordVersions(workspace, part, update)
	if err != nil {
		return nil, err
	}
	if tx.dialect != "sqlite" && len(absent) > 0 {
		// A real tombstone only needs a shared lock for a reader. Avoid
		// upgrading it with a DELETE at commit on MySQL.
		list := tx.fenceReservations[workspace]
		list = list[:len(list)-len(absent)]
		for _, key := range absent {
			if row, ok := actual[key]; ok && row.deleted && row.version == 0 {
				list = append(list, key)
			}
		}
		tx.fenceReservations[workspace] = list
	}
	return actual, nil
}

// A locking SELECT cannot protect an absent PostgreSQL row. Reserve its
// unique key in the transaction before the locking read, which also checks
// a competing creator's winning version. Zero advances to one on first insert.
// A pre-existing tombstone is never reset.
func (tx *sqlTx) reserveAbsentRecords(workspace string, keys []RecordKey, update bool) error {
	args := make([]any, 0, len(keys)*3)
	for _, key := range keys {
		args = append(args, workspace, key.Kind, key.ID)
	}
	q := "INSERT INTO record_versions(workspace_key,field,record_key,version,deleted) VALUES " +
		strings.TrimSuffix(strings.Repeat("(?,?,?,0,1),", len(keys)), ",")
	q += " ON CONFLICT(workspace_key,field,record_key) DO "
	if update {
		// Lock a duplicate exclusively and in key order. MySQL would share
		// it for DO NOTHING and PostgreSQL would skip it.
		q += "UPDATE SET version=record_versions.version"
	} else {
		q += "NOTHING"
	}
	if _, err := tx.ExecContext(tx.context(), q, args...); err != nil {
		return err
	}
	if tx.fenceReservations == nil {
		tx.fenceReservations = make(map[string][]RecordKey)
	}
	tx.fenceReservations[workspace] = append(tx.fenceReservations[workspace], keys...)
	return nil
}

func recordFencePredicate(workspace string, keys []RecordKey, sqlite bool) (string, []any) {
	args := []any{workspace}
	for _, key := range keys {
		args = append(args, key.Kind, key.ID)
		if sqlite {
			args = append(args, key.Kind, []byte(key.ID))
		}
	}
	return "workspace_key=? AND (field,record_key) IN (" + strings.TrimSuffix(strings.Repeat("(?,?),", (len(args)-1)/2), ",") + ")", args
}

type lockedRecordVersion struct {
	version int64
	deleted bool
}

func (tx *sqlTx) lockRecordVersions(workspace string, keys []RecordKey, update bool) (map[RecordKey]lockedRecordVersion, error) {
	where, args := recordFencePredicate(workspace, keys, tx.dialect == "sqlite")
	rows, err := tx.QueryContext(tx.context(), "SELECT field,record_key,version,deleted FROM record_versions WHERE "+where+" ORDER BY field,record_key"+fenceLock(tx, update), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	actual := make(map[RecordKey]lockedRecordVersion, len(keys))
	for rows.Next() {
		var key RecordKey
		var version int64
		var deleted int
		if err := rows.Scan(&key.Kind, &key.ID, &version, &deleted); err != nil {
			return nil, err
		}
		if _, duplicate := actual[key]; duplicate {
			return nil, ErrRecordJournalCoverage
		}
		actual[key] = lockedRecordVersion{version, deleted != 0}
	}
	return actual, rows.Err()
}

// lockedRecordAdvanced checks one mutation after locking the canonical
// record and its exact prior version until commit. During the MySQL
// switchover both capture paths may bump it. A replica can still have
// captureTriggers set after the triggers are dropped. Never use this to
// infer how many writes occurred between separate transactions.
func (tx *sqlTx) lockedRecordAdvanced(before, after int64) bool {
	if before <= 0 || after <= before {
		return false
	}
	return after-before == 1 || after-before == 2 && tx.dialect == "mysql" &&
		tx.database.appCapture.Load() && tx.database.captureTriggers.Load()
}

// Drop only unused reservations. No caller can observe a synthetic tombstone
// after commit, and a real create (including create followed by delete) wins.
func (tx *sqlTx) releaseRecordReservations() error {
	for _, workspace := range sortedKeys(tx.fenceReservations) {
		keys := tx.fenceReservations[workspace]
		slices.SortFunc(keys, compareRecordKeys)
		for part := range slices.Chunk(keys, recordFenceBatch) {
			where, args := recordFencePredicate(workspace, part, false)
			if _, err := tx.ExecContext(tx.context(), "DELETE FROM record_versions WHERE version=0 AND deleted=1 AND "+where, args...); err != nil {
				return err
			}
		}
	}
	return nil
}
