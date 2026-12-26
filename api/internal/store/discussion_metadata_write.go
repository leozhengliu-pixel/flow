package store

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"flow/api/internal/domain"
)

// persistDiscussionMetadata prepares metadata publication inside the caller's
// issue/content transaction and writeMu interval. The caller commits, installs
// and closes the returned publication; this helper never owns the transaction.
// Actual core/policy edits need the resident-policy writer and are unsupported.
func (s *SQLiteStore) persistDiscussionMetadata(ctx context.Context, tx *sqlTx, workspace string, source *metadataLogicalSource, before, next domain.Bootstrap, scope MetadataRecordScope, baseStamp copyStamp, exact bool) (_ *metadataLogicalPublication, err error) {
	if !s.BoundedMetadataEnabled() || source == nil || tx == nil || tx.database != s.db {
		return nil, ErrBoundedMetadataCoverage
	}
	if workspace == "" || before.Workspace.ID == "" || before.Workspace.ID != next.Workspace.ID ||
		before.Workspace.ID != source.Stamp().workspaceID || before.Workspace.ID != baseStamp.workspaceID {
		return nil, ErrMetadataRecordQuery
	}
	if err := validateMetadataRecordScope(scope); err != nil {
		return nil, err
	}
	for _, data := range []domain.Bootstrap{before, next} {
		if data.Issues != nil || data.Comments != nil || data.Activities != nil || data.Notifications != nil || data.NotificationDeliveries != nil {
			return nil, ErrMetadataRecordQuery
		}
	}
	changed := changedMetadataFields(before, next)
	for _, field := range changed {
		if mode := metadataResidencyFields()[field.name]; mode == "core" || mode == "policy" {
			return nil, fmt.Errorf("%w: discussion metadata cannot publish %s policy", ErrBoundedMetadataCoverage, field.name)
		}
	}
	if len(changed) == 0 && len(metadataRecordFields(scope)) == 0 {
		// The transaction still checks its commit stamp and installs/reloads
		// on the normal boundary. It has no metadata rows to prepare or encode.
		candidate, err := source.Transform(ctx, func(_ string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
			return metadataAggregateStoredNode{node}, false, nil
		})
		if err != nil {
			return nil, err
		}
		publication, err := s.prepareMetadataLogicalPublication(ctx, tx, workspace, candidate, baseStamp, exact, false)
		if err != nil {
			candidate.Release()
		}
		return publication, err
	}
	if issueID, _ := ctx.Value(discussionThreadTargetKey{}).(string); issueID != "" {
		for _, field := range changed {
			if field.name != "threadSubscriptions" {
				return nil, ErrBoundedMetadataCoverage
			}
		}
		return s.prepareDiscussionThreadPublication(ctx, tx, workspace, source,
			before.ThreadSubscriptions, next.ThreadSubscriptions, issueID, baseStamp, exact)
	}
	inlineFields, err := s.inlineMetadataFields(ctx, tx, workspace, metadataRecordFields(scope)...)
	if err != nil {
		return nil, err
	}
	if slices.Contains(inlineFields, "threadSubscriptions") && !slices.Contains(scope.Fields, "threadSubscriptions") {
		ids, _ := ctx.Value(issueRecordMutationContext{}).([]string)
		if len(ids) == 1 && ids[0] != "" {
			// The discussion reader selected every native occurrence for
			// this issue and retained their ordinals. Reuse that exact
			// closure instead of turning duplicate IDs into point rows.
			for _, field := range changedMetadataFields(before, next) {
				if field.name != "threadSubscriptions" {
					return nil, ErrBoundedMetadataCoverage
				}
			}
			return s.prepareDiscussionThreadPublication(ctx, tx, workspace, source,
				before.ThreadSubscriptions, next.ThreadSubscriptions, ids[0], baseStamp, exact)
		}
	}
	work := &ResourceRead{store: s}
	defer work.Close()
	if err := work.reserve(ctx, 64<<10); err != nil {
		return nil, err
	}
	for _, data := range []domain.Bootstrap{before, next} {
		if err := s.validateDiscussionInlineSelection(ctx, data, scope, inlineFields); err != nil {
			return nil, err
		}
	}
	// These images remain immutable: canonical rebasing below must never
	// replace the native values later supplied to Fork.
	nativeBefore, nativeNext := before, next
	writeScope, appendOrders, err := s.prepareMetadataAppends(ctx, tx, workspace, nativeBefore, nativeNext, scope)
	if err != nil {
		return nil, err
	}
	if err := validateScopedMetadataChanges(nativeBefore, nativeNext, writeScope); err != nil {
		return nil, err
	}
	output := &ResourceRead{store: s}
	defer output.Close()
	root, shapes, _, err := splitMetadataImage(ctx, output, reflect.ValueOf(nativeNext), false)
	if err != nil {
		return nil, err
	}
	for _, name := range metadataRecordFields(writeScope) {
		if slices.Contains(inlineFields, name) || slices.Contains(scope.Fields, name) {
			continue
		}
		value := root[name]
		if shapes[name] == "" && len(value) > 2 && (value[0] == '[' || value[0] == '{') && metadataResidencyFields()[name] != "core" {
			return nil, fmt.Errorf("%w: unsplittable discussion metadata %s", ErrMetadataRecordQuery, name)
		}
	}
	output.Close()
	changes, _, err := scaleRecordChanges(ctx, work, nativeBefore, nativeNext)
	if err != nil {
		return nil, err
	}
	var completeFields []string
	for _, field := range changedMetadataFields(nativeBefore, nativeNext) {
		if slices.Contains(scope.Fields, field.name) && !slices.Contains(inlineFields, field.name) {
			completeFields = append(completeFields, field.name)
		}
	}
	changes = slices.DeleteFunc(changes, func(change metadataRecordChange) bool {
		return slices.Contains(scope.Fields, change.field) || slices.Contains(inlineFields, change.field)
	})
	for _, change := range changes {
		if !metadataRecordSelected(writeScope, change.field, change.key, true) {
			return nil, fmt.Errorf("%w: undeclared discussion metadata %s/%s", ErrMetadataRecordQuery, change.field, change.key)
		}
		field, _, typed := metadataRecordType(change.field)
		isMap := typed && reflect.TypeFor[domain.Bootstrap]().Field(field.index).Type.Kind() == reflect.Map
		_, appended := appendOrders[metadataRecordKey{field: change.field, key: change.key}]
		if change.insert && !isMap && !appended {
			return nil, fmt.Errorf("%w: point creation requires an append contract or complete field", ErrMetadataRecordQuery)
		}
	}
	if err := s.discussionMetadataWriteWork(ctx, tx, workspace, work, completeFields, changes); err != nil {
		return nil, err
	}
	var complete domain.Bootstrap
	if len(completeFields) != 0 {
		for _, data := range []domain.Bootstrap{nativeBefore, nativeNext} {
			cost, err := metadataAggregateNativeCost(ctx, reflect.ValueOf(data), 0)
			if err != nil {
				return nil, err
			}
			if err := work.reserve(ctx, cost); err != nil {
				return nil, err
			}
		}
		complete = cloneBootstrap(nativeNext)
		canonicalBefore := cloneBootstrap(nativeBefore)
		left, right := reflect.ValueOf(&canonicalBefore).Elem(), reflect.ValueOf(&complete).Elem()
		for _, field := range persistedMetadataFields() {
			if field.name != "viewer" && !slices.Contains(scope.Fields, field.name) {
				right.Field(field.index).Set(left.Field(field.index))
			}
		}
		// Only complete fields reach the legacy metadata delta writer. Point
		// rows are merged once, separately, and no content collections load.
		if err := s.persistScopedCompleteFields(ctx, tx, workspace, &canonicalBefore, &complete, scope, inlineFields); err != nil {
			return nil, err
		}
	}
	lock := ""
	if s.dialect != "sqlite" {
		lock = " FOR UPDATE"
	}
	for _, change := range changes {
		if !change.insert {
			continue
		}
		field, _, _ := metadataRecordType(change.field)
		shape := "array"
		if reflect.TypeFor[domain.Bootstrap]().Field(field.index).Type.Kind() == reflect.Map {
			shape = "map"
		}
		if err := ensureOAuthMetadataShape(ctx, tx, workspace, change.field, shape, lock); err != nil {
			return nil, err
		}
	}
	writeCtx := ctx
	if len(appendOrders) != 0 {
		writeCtx = context.WithValue(ctx, metadataAppendOrdersKey{}, appendOrders)
	}
	if err := scaleWriteChanges(writeCtx, tx, workspace, newIssueReferences(nativeNext), changes); err != nil {
		return nil, err
	}
	exact = exact && source.Stamp().revision >= 0 && source.Stamp() == baseStamp
	publication, err := s.prepareMetadataLogicalDeltaPublication(ctx, tx, workspace, source,
		nativeBefore, nativeNext, writeScope, changes, appendOrders, baseStamp, exact, false)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			publication.Close()
		}
	}()
	if len(completeFields) == 0 && len(inlineFields) == 0 {
		return publication, nil
	}
	candidate := publication.candidate
	publication.candidate = nil
	defer func() {
		if candidate != nil {
			candidate.Release()
		}
	}()
	for _, name := range inlineFields {
		index, _, _ := metadataLogicalField(name)
		actual, err := s.persistMetadataLogicalInlinePostimage(ctx, tx, workspace, name,
			candidate, source.fields[index], candidate.fields[index])
		if err != nil {
			return nil, err
		}
		candidate.Release()
		candidate = actual
	}
	if len(completeFields) != 0 {
		completeScope := scope
		completeScope.Fields = slices.DeleteFunc(slices.Clone(scope.Fields), func(name string) bool {
			return slices.Contains(inlineFields, name)
		})
		actual, err := metadataLogicalCompletePostimage(ctx, candidate, nativeNext, complete, completeScope)
		if err != nil {
			return nil, err
		}
		candidate.Release()
		candidate = actual
	}
	publication.Close()
	publication, err = s.prepareMetadataLogicalPublication(ctx, tx, workspace, candidate, baseStamp, exact, false)
	if err != nil {
		return nil, err
	}
	candidate = nil
	return publication, nil
}

// Admit the same canonical rows the existing merge/delta writers will read.
// Header locks use their existing metadata lock order after issue/content rows.
func (s *SQLiteStore) discussionMetadataWriteWork(ctx context.Context, tx *sqlTx, workspace string, work *ResourceRead, completeFields []string, changes []metadataRecordChange) error {
	clauses := make([]string, 0, len(completeFields)+len(changes))
	args := []any{workspace}
	for _, name := range completeFields {
		clauses = append(clauses, "field=?")
		args = append(args, name)
	}
	for _, change := range changes {
		clauses = append(clauses, "(field=? AND record_key=?)")
		args = append(args, change.field, change.key)
	}
	if len(clauses) == 0 {
		return nil
	}
	lock := ""
	if s.dialect != "sqlite" {
		lock = " FOR UPDATE"
	}
	rows, err := tx.QueryContext(ctx, "SELECT "+work.byteLength("data")+","+work.byteLength("record_key")+
		" FROM workspace_metadata_records WHERE workspace_key=? AND ("+strings.Join(clauses, " OR ")+") ORDER BY "+rowLockOrder(tx.dialect, "field,record_key")+lock, args...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var size, keyBytes int64
		if err := rows.Scan(&size, &keyBytes); err != nil {
			rows.Close()
			return err
		}
		if size < 0 || keyBytes < 0 || uint64(size) > (uint64(metadataWorkBytes())-8192)/128 ||
			uint64(keyBytes) > (uint64(metadataWorkBytes())-8192-uint64(size)*128)/16 {
			rows.Close()
			return ErrMetadataWorkBudget
		}
		if err := work.reserve(ctx, uint64(size)*128+uint64(keyBytes)*16+8192); err != nil {
			rows.Close()
			return err
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	var rootBytes int64
	if err := tx.QueryRowContext(ctx, "SELECT "+work.byteLength("data")+" FROM workspace_states WHERE workspace_key=?", workspace).Scan(&rootBytes); err != nil {
		return err
	}
	if rootBytes > MetadataRecordPageMaxBytes {
		return s.discussionStreamedRootWork(ctx, tx, workspace, work, rootBytes, changes)
	}
	if rootBytes < 0 || uint64(rootBytes) > (uint64(metadataWorkBytes())-(64<<10))/128 {
		return ErrMetadataWorkBudget
	}
	if err := work.reserve(ctx, uint64(rootBytes)*128+64<<10); err != nil {
		return err
	}
	var raw []byte
	if err := tx.QueryRowContext(ctx, "SELECT CASE WHEN "+work.byteLength("data")+"<=? THEN data ELSE NULL END FROM workspace_states WHERE workspace_key=?", rootBytes, workspace).Scan(&raw); err != nil {
		return err
	}
	if raw == nil {
		return ErrMetadataWorkBudget
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		return err
	}
	var shapes map[string]string
	if manifest := root[metadataCollectionsKey]; manifest != nil {
		if err := json.Unmarshal(manifest, &shapes); err != nil {
			return err
		}
	}
	for _, change := range changes {
		field, _, ok := metadataRecordType(change.field)
		if !ok {
			return ErrMetadataRecordQuery
		}
		shape := "array"
		if reflect.TypeFor[domain.Bootstrap]().Field(field.index).Type.Kind() == reflect.Map {
			shape = "map"
		}
		inline := root[change.field]
		nonemptyInline := len(inline) > 2 && (inline[0] == '[' || inline[0] == '{')
		if actual := shapes[change.field]; actual != "" && actual != shape || nonemptyInline {
			return fmt.Errorf("%w: discussion point write requires split %s", ErrBoundedMetadataCoverage, change.field)
		}
	}
	return nil
}
