package store

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"reflect"
	"slices"
	"strings"

	"flow/api/internal/domain"
)

func compareRecordKeys(a, b RecordKey) int {
	return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.ID, b.ID))
}

// lockReferencedRecords holds the metadata rows a write is about to reference
// (states, projects, cycles, labels, teams and so on) FOR SHARE until the
// transaction ends, and returns the keys that have no live row, sorted. An
// entity's deletion takes the same row FOR UPDATE before it looks for
// references, so it either waits for this write and then sees its row, or
// has committed and the key is reported missing here.
//
// Call it before locking issue rows, record versions or the authorization
// epoch, once, with every reference of the transaction. A row the transaction
// also changes belongs in lockRecordRows with update set instead: raising a
// shared lock deadlocks two writers.
func lockReferencedRecords(ctx context.Context, tx *sqlTx, workspace string, keys []RecordKey) (missing []RecordKey, err error) {
	present, err := lockRecordRows(ctx, tx, workspace, keys, false)
	if err != nil {
		return nil, err
	}
	for _, key := range keys {
		if !present[key] {
			missing = append(missing, key)
		}
	}
	slices.SortFunc(missing, compareRecordKeys)
	return slices.Compact(missing), nil
}

// lockRecordRows locks the canonical metadata rows of keys in one global
// order, by field and then by the bytes of the record key, whatever the
// caller's order, the plan and the collation are. It reports the rows found.
//
// A record whose ID is too long for a row has none: its whole collection stays
// in the workspace_states row, which a write of that collection locks FOR
// UPDATE until it commits (writeWorkspaceMetadataDelta).
func lockRecordRows(ctx context.Context, tx *sqlTx, workspace string, keys []RecordKey, update bool) (map[RecordKey]bool, error) {
	tx.metadataRootNoWait = true
	keys = slices.DeleteFunc(slices.Clone(keys), overlongMetadataKey)
	slices.SortFunc(keys, compareRecordKeys)
	keys = slices.Compact(keys)
	present := make(map[RecordKey]bool, len(keys))
	for len(keys) != 0 {
		field, n := keys[0].Kind, 0
		for n < min(len(keys), recordFenceBatch) && keys[n].Kind == field {
			if !validMetadataKey(keys[n]) {
				return nil, ErrMetadataRecordQuery
			}
			n++
		}
		if err := lockFieldRows(ctx, tx, workspace, field, keys[:n], update, present); err != nil {
			return nil, err
		}
		keys = keys[n:]
	}
	return present, nil
}

func lockMetadataRowsBeforeEpoch(ctx context.Context, tx *sqlTx, workspace, where string, args ...any) error {
	if tx.dialect == "sqlite" {
		return nil
	}
	for _, field := range tx.oauthArrays {
		if ready, err := metadataFieldRecordBacked(ctx, tx, workspace, field, reflect.TypeFor[[]string]()); err != nil {
			return err
		} else if !ready {
			tx.oauthArrays = nil
			if err := lockRows(ctx, tx, "SELECT workspace_key FROM workspace_states WHERE workspace_key=? FOR UPDATE", workspace); err != nil {
				return err
			}
			break
		}
	}
	tx.metadataRootNoWait = true
	table, _ := metadataRowLockOrder(tx.dialect)
	return lockRows(ctx, tx, "SELECT record_key FROM "+table+" WHERE workspace_key=? AND ("+where+") ORDER BY "+rowLockOrder(tx.dialect, "field,record_key")+" FOR UPDATE", append([]any{workspace}, args...)...)
}

// metadataRowLockOrder names the canonical table and the order of one field's
// rows for a locking read.
func metadataRowLockOrder(dialect string) (table, order string) {
	table, order = "workspace_metadata_records", "record_key"
	switch dialect {
	case "mysql":
		// Row locks follow the index scan. Within one field, record_key compares bytes.
		table += " FORCE INDEX (PRIMARY)"
	case "postgres":
		order += ` COLLATE "C"`
	}
	return table, order
}

// MySQL locks rows in index order before sorting. Only combine fields
// whose index order agrees with their byte order.
func metadataFieldsLockOrder(dialect string) (string, string) {
	table, order := metadataRowLockOrder(dialect)
	if dialect == "postgres" {
		return table, `field COLLATE "C",` + order
	}
	return table, "field," + order
}

func lockWorkspaceMetadataForRename(ctx context.Context, tx *sqlTx, workspace string) error {
	if tx.dialect == "sqlite" {
		return nil
	}
	table, order := metadataFieldsLockOrder(tx.dialect)
	if tx.dialect != "mysql" {
		return lockRows(ctx, tx, "SELECT record_key FROM "+table+" WHERE workspace_key=? ORDER BY "+order+" FOR UPDATE", workspace)
	}
	rows, err := tx.QueryContext(ctx, "SELECT DISTINCT field FROM "+table+" WHERE workspace_key=?", workspace)
	if err != nil {
		return err
	}
	defer rows.Close()
	var fields []string
	for rows.Next() {
		var field string
		if err := rows.Scan(&field); err != nil {
			return err
		}
		fields = append(fields, field)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	return lockMetadataFields(ctx, tx, workspace, fields)
}

func lockMetadataFields(ctx context.Context, tx *sqlTx, workspace string, fields []string) error {
	slices.Sort(fields)
	table, order := metadataRowLockOrder(tx.dialect)
	for _, field := range slices.Compact(fields) {
		if err := lockRows(ctx, tx, "SELECT record_key FROM "+table+" WHERE workspace_key=? AND field=? ORDER BY "+order+" FOR UPDATE", workspace, field); err != nil {
			return err
		}
	}
	return nil
}

func lockFieldRows(ctx context.Context, tx *sqlTx, workspace, field string, keys []RecordKey, update bool, present map[RecordKey]bool) error {
	table, order := metadataRowLockOrder(tx.dialect)
	args := []any{workspace, field}
	for _, key := range keys {
		args = append(args, key.ID)
		if tx.dialect == "sqlite" {
			args = append(args, []byte(key.ID))
		}
	}
	rows, err := tx.QueryContext(ctx, "SELECT record_key FROM "+table+" WHERE workspace_key=? AND field=? AND record_key IN ("+
		strings.TrimSuffix(strings.Repeat("?,", len(args)-2), ",")+") ORDER BY "+order+fenceLock(tx, update), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		present[RecordKey{field, id}] = true
	}
	return rows.Err()
}

// lockMatchingIssues locks the issue rows a cascade is about to rewrite in id
// order, before it pages through them in another order. The caller already
// holds the entity row they share, so no further issue can join them.
func lockMatchingIssues(ctx context.Context, tx *sqlTx, workspace, where string, args ...any) error {
	if tx.dialect == "sqlite" {
		return nil
	}
	rows, err := tx.QueryContext(ctx, "SELECT id FROM issue_records WHERE workspace_key=? AND "+where, append([]any{workspace}, args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	return lockIssueIDs(ctx, tx, workspace, ids)
}

func issueLockOrder(dialect string) (string, string) {
	table, order := "issue_records", "id"
	if dialect == "mysql" {
		table += " FORCE INDEX (PRIMARY)"
	}
	if dialect == "postgres" {
		order += ` COLLATE "C"`
	}
	return table, order
}

func lockIssueIDs(ctx context.Context, tx *sqlTx, workspace string, ids []string) error {
	slices.Sort(ids)
	table, order := issueLockOrder(tx.dialect)
	for batch := range slices.Chunk(ids, issueRecordBatchSize) {
		clause, args := bindList("id", batch)
		if err := lockRows(ctx, tx, "SELECT id FROM "+table+" WHERE workspace_key=? AND "+clause+" ORDER BY "+order+" FOR UPDATE", append([]any{workspace}, args...)...); err != nil {
			return err
		}
	}
	return nil
}

// Synchronous progress can rebase a project after the issue write has
// claimed the policy epoch. Lock the discovered projects first, then check
// that the issues still have the same project assignments.
func (s *SQLiteStore) lockIssueProgressPreimages(ctx context.Context, tx *sqlTx, workspace string, loaded map[string]domain.Issue, raw map[string][]byte) error {
	if expected, _ := ctx.Value(expectedAuthzEpochKey{}).(string); expected != "" && tx.dialect != "sqlite" {
		var keys []RecordKey
		for _, issue := range loaded {
			if project := issue.Project; project != nil && project.ID != "" {
				keys = append(keys, RecordKey{"projects", project.ID})
			}
		}
		if len(keys) > 0 {
			if err := s.lockIssueMetadataTargets(ctx, tx, workspace, nil); err != nil {
				return err
			}
			if _, err := lockRecordRows(ctx, tx, workspace, keys, true); err != nil {
				return err
			}
		}
	}
	return lockIssuePreimages(ctx, tx, workspace, raw, nil)
}

// A full replacement can rebase a record or rewrite the collection order
// after it has locked issues and content. Hold the root and the affected
// collections in field/key order first, including any progress rebuild.
func lockReplacementMetadata(ctx context.Context, tx *sqlTx, workspace string, before, after domain.Bootstrap, base *recordBase) error {
	before = collectionMetadata(before)
	fields := map[string]metadataField{}
	for _, field := range changedMetadataFields(before, after) {
		fields[field.name] = field
	}
	projects := slices.Concat(base.progressProjects, initiativeLinkBasisFrom(ctx).records()["projects"])
	if len(projects) > 0 {
		fields["projects"], _ = metadataFieldByName("projects")
	}
	if len(fields) == 0 {
		return nil
	}
	if err := lockRows(ctx, tx, "SELECT workspace_id FROM workspace_states WHERE workspace_key=?"+tx.metadataRootLock(), workspace); err != nil {
		return deleteLockError(err)
	}
	tx.metadataRootNoWait = true
	left, right := reflect.ValueOf(&before).Elem(), reflect.ValueOf(&after).Elem()
	for _, name := range sortedKeys(fields) {
		if name == "workspace" || name == "viewer" {
			continue // Scalars in the locked root.
		}
		field := fields[name]
		keys, exact := replacementRecordKeys(field, left.Field(field.index), right.Field(field.index))
		if !exact {
			if err := lockMetadataFields(ctx, tx, workspace, []string{name}); err != nil {
				return err
			}
			continue
		}
		if name == "projects" {
			for _, id := range projects {
				if id != "" {
					keys = append(keys, RecordKey{name, id})
				}
			}
		}
		if _, err := lockRecordRows(ctx, tx, workspace, keys, true); err != nil {
			return err
		}
	}
	return nil
}

// A scoped write that expects a policy epoch claims it with the issues it
// creates, and changes the metadata after them. Hold the changed rows and the
// labels the new issues name first, as their deletion does.
func lockCreationMetadata(ctx context.Context, tx *sqlTx, workspace string, before, after domain.Bootstrap, loaded map[string]domain.Issue) error {
	if tx.expectedEpoch == nil || tx.dialect == "sqlite" {
		return nil
	}
	created := false
	var labels []RecordKey
	for _, issue := range after.Issues {
		if _, ok := loaded[issue.ID]; ok {
			continue
		}
		created = true
		for _, label := range issue.Labels {
			if key := (RecordKey{"labels", label.ID}); validMetadataKey(key) {
				labels = append(labels, key)
			}
		}
	}
	if !created {
		return nil
	}
	before, after = collectionMetadata(before), collectionMetadata(after)
	left, right := reflect.ValueOf(&before).Elem(), reflect.ValueOf(&after).Elem()
	var first, last []RecordKey // Around the shared labels, in field order.
	for _, field := range changedMetadataFields(before, after) {
		if field.name == "workspace" || field.name == "viewer" {
			continue
		}
		// A field without exact keys is rewritten under the workspace row.
		keys, exact := replacementRecordKeys(field, left.Field(field.index), right.Field(field.index))
		if !exact {
			continue
		}
		if field.name <= "labels" {
			first = append(first, keys...)
		} else {
			last = append(last, keys...)
		}
	}
	labels = slices.DeleteFunc(labels, func(key RecordKey) bool { return slices.Contains(first, key) })
	if _, err := lockRecordRows(ctx, tx, workspace, first, true); err != nil {
		return err
	}
	if _, err := lockRecordRows(ctx, tx, workspace, labels, false); err != nil {
		return err
	}
	_, err := lockRecordRows(ctx, tx, workspace, last, true)
	return err
}

// Ordinary array removals and edits keep surviving rows in their stored
// order. A reorder, a layout conversion or a nested update list can require
// a full field sync, so take that field's rows together.
func replacementRecordKeys(field metadataField, before, after reflect.Value) ([]RecordKey, bool) {
	if !rebaseableMetadataField(field, before.Type()) || !splitDeltaField(before) || !splitDeltaField(after) {
		return nil, false
	}
	old, next := newMetadataCollection(field, before), newMetadataCollection(field, after)
	var keys []RecordKey
	for id := range old.ids {
		value, kept := next.record(id)
		if kept {
			prior, _ := old.record(id)
			if metadataValueEqual(prior, value) {
				continue
			}
		}
		keys = append(keys, RecordKey{field.name, id})
	}
	for id := range next.ids {
		if _, existed := old.ids[id]; !existed {
			keys = append(keys, RecordKey{field.name, id})
		}
	}
	for _, key := range keys {
		if !validMetadataKey(key) {
			return nil, false
		}
	}
	if !old.isMap() {
		last := -1
		for i := 0; i < after.Len(); i++ {
			id, _ := metadataRecordValueKey(after.Index(i))
			if pos, kept := old.ids[id]; kept {
				if pos <= last {
					return nil, false
				}
				last = pos
			} else if last >= 0 {
				// Only trailing additions can follow a surviving row.
				last = before.Len()
			}
		}
	}
	return keys, true
}

// The replacement holds the retired rows before checking for references
// that arrived after it loaded the issues. SQLite has a single writer.
func (s *SQLiteStore) lockRetiredRecords(ctx context.Context, tx *sqlTx, workspace string, before, after domain.Bootstrap, base *recordBase) error {
	if base.issues == nil {
		return nil
	}
	retired := map[string][]string{
		"projects": removedRecordIDs(before.Projects, after.Projects, func(v *domain.Project) string { return v.ID }),
		"cycles":   removedRecordIDs(before.Cycles, after.Cycles, func(v *domain.Cycle) string { return v.ID }),
		"states":   removedRecordIDs(before.States, after.States, func(v *domain.WorkflowState) string { return v.ID }),
		"labels":   removedRecordIDs(before.Labels, after.Labels, func(v *domain.IssueLabel) string { return v.ID }),
	}
	if tx.dialect == "sqlite" {
		var keys []RecordKey
		for field, ids := range retired {
			for _, id := range ids {
				keys = append(keys, RecordKey{Kind: field, ID: id})
			}
		}
		if len(keys) == 0 {
			return nil
		}
		if _, err := lockRecordRows(ctx, tx, workspace, keys, true); err != nil {
			return err
		}
	}
	const labeled = "SELECT i.id,i.data FROM issue_label_records l JOIN issue_records i ON i.workspace_key=l.workspace_key AND i.id=l.issue_id WHERE l.workspace_key=? AND "
	const direct = "SELECT i.id,i.data FROM issue_records i WHERE i.workspace_key=? AND "
	for _, reference := range []struct{ field, query, column string }{
		{"cycles", direct, "i.cycle_id"}, {"labels", labeled, "l.label_id"}, {"projects", direct, "i.project_id"}, {"states", direct, "i.state_id"},
	} {
		for batch := range slices.Chunk(retired[reference.field], recordFenceBatch) {
			clause, args := bindList(reference.column, batch)
			if err := checkLoadedIssues(ctx, tx, base, reference.query+clause, append([]any{workspace}, args...)...); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkLoadedIssues(ctx context.Context, tx *sqlTx, base *recordBase, query string, args ...any) error {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return err
		}
		if loaded, ok := base.issues[id]; !ok || loaded.stored != sha256.Sum256(raw) {
			return ErrConcurrentWrite
		}
	}
	return rows.Err()
}

func removedRecordIDs[T any](before, after []T, id func(*T) string) []string {
	kept := make(map[string]bool, len(after))
	for i := range after {
		kept[id(&after[i])] = true
	}
	var removed []string
	for i := range before {
		if key := id(&before[i]); key != "" && !kept[key] {
			removed = append(removed, key)
		}
	}
	return removed
}

// Return the references added by this callback. In particular, an initiative
// can also edit the projects it joins, so lock those rows for update once.
func metadataLinkTargets(event, id string, before, after *domain.Bootstrap) []RecordKey {
	var keys []RecordKey
	added := func(kind string, old, next []string) {
		for _, key := range next {
			if key != "" && !slices.Contains(old, key) {
				keys = append(keys, RecordKey{kind, key})
			}
		}
	}
	switch event {
	case "project.created", "project.updated":
		var old domain.Project
		for _, v := range before.Projects {
			if v.ID == id {
				old = v
				break
			}
		}
		for _, v := range after.Projects {
			if v.ID == id {
				added("labels", old.LabelIDs, v.LabelIDs)
				added("projects", old.DependencyIDs, v.DependencyIDs)
				break
			}
		}
		// A blocking relation need not appear in DependencyIDs.
		for _, v := range after.ProjectRelations {
			if v.ProjectID == id && !slices.ContainsFunc(before.ProjectRelations, func(old domain.ProjectRelation) bool { return old.ID == v.ID }) {
				keys = append(keys, RecordKey{"projects", v.RelatedProjectID})
			}
		}
	case "initiative.created", "initiative.updated":
		var old domain.Initiative
		for _, v := range before.Initiatives {
			if v.ID == id {
				old = v
				break
			}
		}
		for _, v := range after.Initiatives {
			if v.ID != id {
				continue
			}
			added("labels", old.LabelIDs, v.LabelIDs)
			added("projects", old.ProjectIDs, v.ProjectIDs)
			break
		}
	case "label.created", "label.updated", "issue_label.created", "issue_label.updated":
		for _, v := range after.Labels {
			if v.ID == id && v.GroupID != "" && !slices.ContainsFunc(before.Labels, func(old domain.IssueLabel) bool { return old.ID == id && old.GroupID == v.GroupID }) {
				keys = append(keys, RecordKey{"labelGroups", v.GroupID})
			}
		}
	case "favorite.added":
		for _, v := range after.Favorites {
			if v.ResourceID == id && (v.ResourceType == "label" || v.ResourceType == "project") && !slices.ContainsFunc(before.Favorites, func(old domain.Favorite) bool { return old.ID == v.ID }) {
				keys = append(keys, RecordKey{v.ResourceType + "s", id})
			}
		}
	case "project.relation_created":
		for _, v := range after.ProjectRelations {
			if v.ProjectID == id && !slices.ContainsFunc(before.ProjectRelations, func(old domain.ProjectRelation) bool { return old.ID == v.ID }) {
				keys = append(keys, RecordKey{"projects", id}, RecordKey{"projects", v.RelatedProjectID})
			}
		}
	}
	return keys
}

func checkMetadataLinkRows(ctx context.Context, tx *sqlTx, workspace string, keys []RecordKey, present map[RecordKey]bool) error {
	for _, key := range keys {
		if present[key] {
			continue
		}
		backed, err := metadataFieldRecordBacked(ctx, tx, workspace, key.Kind, reflect.TypeFor[[]string]())
		if err != nil {
			return err
		}
		if backed {
			return &metadataConflictError{keys: []metadataRecordKey{{key.Kind, key.ID}}}
		}
	}
	return nil
}

func lockMetadataLinks(ctx context.Context, tx *sqlTx, workspace, event, id string, before, after *domain.Bootstrap) error {
	targets := metadataLinkTargets(event, id, before, after)
	if len(targets) == 0 {
		return nil
	}
	keys := targets
	switch event {
	case "initiative.updated":
		keys = append(keys, RecordKey{"initiatives", id})
	case "project.updated":
		keys = append(keys, RecordKey{"projects", id})
	}
	present, err := lockRecordRows(ctx, tx, workspace, keys, true)
	if err != nil {
		return err
	}
	return checkMetadataLinkRows(ctx, tx, workspace, targets, present)
}
