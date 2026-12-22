package store

import (
	"context"
	"reflect"
	"slices"
)

// Called after the project interval proof and coldPublishUserChange. The
// latter checked each changed row's new ID and its old ID when present.
// A first insertion or a same-key replacement can affect a retained
// project only through the exact IDs of its two display pointers.
func compactProjectUserReaders(ctx context.Context, installed *metadataLogicalSource, before, after *coldPublishState, changes map[string]*coldPublishChange) ([]string, bool, error) {
	return compactProjectUserReadersWithOrder(ctx, installed, before, after, changes, nil)
}

func compactProjectUserReadersWithOrder(ctx context.Context, installed *metadataLogicalSource, before, after *coldPublishState, changes map[string]*coldPublishChange, plan *coldPublishPlan) ([]string, bool, error) {
	users := changes["users"]
	if users == nil || users.root || users.manifest || !coldPublishPatchShape("users", installed, before) {
		return nil, false, nil
	}
	changed := users.keys
	if len(changed) == 0 || len(changed) > MetadataRecordBatchMaxKeys ||
		!coldPublishPatchShape("projects", installed, before) ||
		!coldPublishOnlyUsersChanged("projects", changes) {
		return nil, false, nil
	}
	if edit := changes["projects"]; edit != nil && (edit.root || edit.manifest) {
		return nil, false, nil
	}
	// The user point read on MySQL can match alternate spellings
	// under the column collation. Do not ignore unknown physical fields.
	for _, state := range []*coldPublishState{before, after} {
		for field := range state.records {
			if field != projectMilestoneField && metadataResidencyFields()[field] == "" {
				return nil, false, nil
			}
		}
	}
	// A peer can miss both a first edit and a directory update. Classify
	// each changed key independently. Reject deletions even if an insertion
	// elsewhere keeps the overall size unchanged.
	inserted := 0
	for _, key := range changed {
		old, present := before.records["users"][key]
		row, live := after.records["users"][key]
		if !live || row.physical || !validProjectChildID(key) || !coldPublishPlainID(key) {
			return nil, false, nil
		}
		if present {
			if old.version <= 0 || row.version <= old.version || row.version != old.version+1 || row.order != old.order {
				return nil, false, nil
			}
		} else {
			if row.version != 1 {
				return nil, false, nil
			}
			inserted++
		}
	}
	if len(after.records["users"]) != len(before.records["users"])+inserted {
		return nil, false, nil
	}
	// A preexisting row under another key could have a changed user's ID.
	// Check canonical identity before borrowing any normalized display.
	for _, name := range []string{"users", "projects"} {
		field, _, _ := metadataLogicalField(name)
		order := plan.arrayOrder(before, name)
		var index *documentProjectIndex
		if name == "projects" {
			if prior := installed.fields[field].documentProjectIndex(); prior != nil && prior.recordIDs && len(prior.rows) == len(order) {
				index = prior
			}
		}
		pos := 0
		var readers []string
		err := installed.fields[field].Children(ctx, func(_ reflect.Value, item metadataLogicalNode) error {
			if pos >= len(order) || item.generic || item.blocked || item.unavailable {
				return errMetadataAggregateStop
			}
			key := order[pos]
			pos++
			if name == "users" {
				row := before.records[name][key]
				if row.physical || row.version <= 0 || !validProjectChildID(key) {
					return errMetadataAggregateStop
				}
				match, err := coldPublishItemID(ctx, item, key)
				if err != nil {
					return err
				}
				if !match {
					return errMetadataAggregateStop
				}
				return nil
			}
			// An immutable row without display pointers cannot read any
			// directory entry, even one inserted after the index was built.
			if index != nil {
				row := index.rows[pos-1]
				if row.noDisplay && row.id == key && row.node == item {
					return ctx.Err()
				}
			}
			hit, err := projectReadsInsertedUser(ctx, item, key, changed)
			if err != nil {
				return err
			}
			if hit {
				readers = append(readers, key)
			}
			return nil
		})
		if err == errMetadataAggregateStop {
			return nil, false, nil
		}
		if err != nil || pos != len(order) {
			return nil, false, err
		}
		if name == "projects" {
			slices.Sort(readers)
			return readers, true, nil
		}
	}
	return nil, false, nil
}

// Both v2 expansion and normalization preserve the IDs of Lead and Creator.
// The scalar CreatorID alone never resolves a display. Read only top-level
// pointer fields of the certified source, including in the mixed phase where
// the SQL parent may still contain the entire comment history.
func projectReadsInsertedUser(ctx context.Context, project metadataLogicalNode, key string, changed []string) (bool, error) {
	// Check every header and the canonical ID before following either
	// display pointer. Keep the handles in declaration order, scoped to
	// this project while the enclosing collection retains its storage.
	var displays [2]metadataLogicalNode
	count, match := 0, false
	err := project.Children(ctx, func(field reflect.Value, child metadataLogicalNode) error {
		name := field.String()
		if name == "ID" {
			var err error
			match, err = child.StringEqual(ctx, key)
			return err
		}
		if metadataAggregateRefreshReplaces("projects", name) {
			if count == len(displays) {
				return errMetadataAggregateStop
			}
			// Avoid retaining a separate read-ahead chunk per pointer.
			if child.window != project.window {
				child.window = nil
			}
			displays[count] = child
			count++
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	if !match {
		return false, errMetadataAggregateStop
	}
	for _, child := range displays[:count] {
		user, err := metadataAggregateUnwrap(ctx, metadataAggregateStoredNode{child}, true)
		if err != nil {
			return false, err
		}
		if user == nil {
			continue
		}
		id, err := metadataAggregateChild(ctx, user, "ID")
		if err != nil {
			return false, err
		}
		if id == nil || id.nodeType().Kind() != reflect.String {
			return false, errMetadataAggregateStop
		}
		for _, candidate := range changed {
			hit, err := metadataAggregateStringEqual(ctx, id, candidate)
			if hit || err != nil {
				return hit, err
			}
		}
	}
	return false, nil
}
