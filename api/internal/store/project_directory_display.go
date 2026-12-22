package store

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"

	"flow/api/internal/domain"
)

// Called only for the authorized, unprojected page. The policy's selected
// team and application projections take a separate path and must never have
// redacted identities replaced with a workspace-wide directory entry.
func (read *ProjectDirectoryQueryRead) overlayProjectDirectory(ctx context.Context, tx *sqlTx, workspace string) error {
	if err := read.loadProjectDirectory(ctx, tx, workspace); err != nil {
		return err
	}
	for _, resolved := range read.required {
		if !resolved {
			return errProjectSplitMismatch
		}
	}
	return ctx.Err()
}

func (read *ProjectDirectoryQueryRead) loadProjectDirectory(ctx context.Context, tx *sqlTx, workspace string) error {
	items := read.Page.Items
	if len(items) == 0 {
		return nil
	}
	// One page contains at most 100 projects. Do not retain directory scratch
	// or its decode allowance in the response owner.
	scratch := &ResourceRead{store: read.owner.store}
	defer scratch.Close()
	if err := scratch.reserve(ctx, 4096+uint64(len(items))*2048); err != nil {
		return err
	}
	refs := make(map[string][]**domain.User)
	for i := range items {
		p := &items[i]
		for _, ref := range []**domain.User{&p.Lead, &p.Creator} {
			if *ref != nil && (*ref).ID != "" {
				refs[(*ref).ID] = append(refs[(*ref).ID], ref)
			}
		}
	}
	if len(refs) == 0 {
		return ctx.Err()
	}
	apply := func(user domain.User) error {
		if found, required := read.required[user.ID]; required {
			if found || user.Deleted && !reflect.DeepEqual(user, domain.DeletedUserIdentity(user.ID)) {
				return errProjectSplitMismatch
			}
			read.required[user.ID] = true
		}
		dest := refs[user.ID]
		if len(dest) == 0 {
			return ErrMetadataRecordQuery
		}
		value := reflect.ValueOf(user)
		cost, err := metadataAggregatePayloadEncodingWork(ctx, value, 0)
		if err != nil {
			return err
		}
		per := uint64(cost) + uint64(decodedValueBytes(value)) + 1024
		if per > uint64(metadataWorkBytes())/uint64(len(dest)) {
			return ErrMetadataWorkBudget
		}
		if err := read.owner.reserve(ctx, per*uint64(len(dest))); err != nil {
			return err
		}
		for _, ref := range dest {
			u := cloneSnapshotValue(value).Interface().(domain.User)
			*ref = &u
		}
		return nil
	}
	// projectDirectoryPageAt retains the exact snapshot or recovers only
	// projects. Consult an existing complete index, never build one here.
	if src := read.owner.source; src != nil {
		field, _, _ := metadataLogicalField("users")
		users := src.fields[field]
		if users.source != nil {
			if index, ok := users.source.userIndex(users); ok && index.complete {
				for id := range refs {
					rows := index.users[id]
					if len(rows) == 0 {
						continue
					}
					user, err := cycleScheduleNativeValue(ctx, scratch, rows[len(rows)-1].node)
					if err != nil {
						return err
					}
					if err := apply(user.Interface().(domain.User)); err != nil {
						return err
					}
				}
				return ctx.Err()
			}
		}
	}
	ids := make([]string, 0, len(refs))
	for id := range refs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	if len(read.required) > 0 {
		inline, err := metadataFieldStoredInline(ctx, tx, tx.dialect, workspace, "users")
		if err != nil {
			return err
		}
		if inline {
			return scratch.inlineProjectPageUsers(ctx, tx, workspace, ids, apply)
		}
		return scratch.projectPageUsers(ctx, tx, workspace, ids, apply)
	}
	matched := false
	err := scratch.projectPageUsers(ctx, tx, workspace, ids, func(user domain.User) error {
		matched = true
		return apply(user)
	})
	if err != nil || matched || !scratch.store.BoundedMetadataEnabled() {
		return err
	}
	// A split collection and an inline collection are mutually exclusive.
	// On a complete miss distinguish absent users from an unsplit directory.
	inline, err := metadataFieldStoredInline(ctx, tx, scratch.store.dialect, workspace, "users")
	if err != nil || !inline {
		return err
	}
	return scratch.inlineProjectPageUsers(ctx, tx, workspace, ids, apply)
}

// Read the directory in the page's transaction. Keep only the last matching
// frame for each sorted page ID, as refreshDisplayReferences does for users.
// Missing IDs keep their embedded values. The page owns the final copies.
func (r *ResourceRead) inlineProjectPageUsers(ctx context.Context, tx *sqlTx, workspace string, ids []string, apply func(domain.User) error) error {
	parser, release, err := r.store.tryAdmitAdditionalMetadataWork(ctx, 2<<20)
	if err != nil {
		return err
	}
	err = r.readDirectorySource(parser, tx, workspace, []string{"workspace", "users"}, false, nil)
	release()
	if err != nil {
		return err
	}
	last := make([]metadataLogicalNode, len(ids))
	if err := r.visitNative(ctx, "users", func(_ int, user metadataLogicalNode) error {
		return r.withHeader(ctx, user, []string{"ID"}, func(header reflect.Value) error {
			if i, ok := slices.BinarySearch(ids, header.Interface().(domain.User).ID); ok {
				last[i] = user
			}
			return nil
		})
	}); err != nil {
		return err
	}
	for _, node := range last {
		if node.source == nil {
			continue
		}
		value, err := cycleScheduleNativeValue(ctx, r, node)
		if err != nil {
			return err
		}
		if err := apply(value.Interface().(domain.User)); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// Keep preflight and extraction on the page transaction, including when
// BeginProjectDirectoryQueryWithAccess borrowed it from its caller.
func (r *ResourceRead) projectPageUsers(ctx context.Context, tx *sqlTx, workspace string, ids []string, apply func(domain.User) error) error {
	clause, args := bindBootstrapRecordKeys("record_key", ids, r.store.dialect == "sqlite")
	args = append([]any{workspace}, args...)
	from := " FROM workspace_metadata_records WHERE workspace_key=? AND field='users' AND " + clause
	var size, count int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*),COALESCE(SUM("+r.byteLength("data")+"),0)"+from, args...).Scan(&count, &size); err != nil {
		return err
	}
	if count == 0 {
		return ctx.Err()
	}
	if count < 0 || count > int64(len(args)-1) || size < 0 || size > int64(metadataWorkBytes())/4 {
		return ErrMetadataWorkBudget
	}
	if err := r.reserve(ctx, uint64(size)*4+uint64(count)*4096); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, "SELECT record_key,data"+from+" ORDER BY collection_order,record_key", args...)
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
		size -= int64(len(raw))
		count--
		if size < 0 || count < 0 {
			return ErrConcurrentWrite
		}
		work, err := metadataAggregatePayloadJSONWork(ctx, raw)
		if err != nil {
			return err
		}
		if err := r.reserve(ctx, work); err != nil {
			return err
		}
		var user domain.User
		if err := json.Unmarshal(raw, &user); err != nil {
			return err
		}
		if user.ID != id {
			return ErrMetadataRecordQuery
		}
		if err := apply(user); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if count != 0 || size != 0 {
		return ErrConcurrentWrite
	}
	return ctx.Err()
}
