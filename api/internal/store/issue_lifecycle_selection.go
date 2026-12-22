package store

import (
	"context"
	"slices"
	"strings"
)

// A directory belongs to one snapshot. Both the small-page reader and
// streaming recovery use exactly the same predicates. An unrequested
// collection has no rows, including when a page has to be retried.
type lifecycleDirectory struct {
	store   *SQLiteStore
	reserve func(context.Context, uint64) error
	ids     map[string]map[string]bool
	extra   map[string]lifecyclePredicate
	read    map[RecordKey]bool
	write   map[RecordKey]bool
}

type lifecyclePredicate struct {
	sql  string
	args []any
}

type lifecycleDirectoryKey struct{}

func (s *SQLiteStore) lifecycleDirectory() *lifecycleDirectory {
	return &lifecycleDirectory{
		store: s, ids: map[string]map[string]bool{}, extra: map[string]lifecyclePredicate{},
		read: map[RecordKey]bool{}, write: map[RecordKey]bool{},
	}
}

func (d *lifecycleDirectory) add(field string, ids ...string) {
	if d.ids[field] == nil {
		d.ids[field] = map[string]bool{}
	}
	for _, id := range ids {
		if id != "" {
			d.ids[field][id] = true
		}
	}
}

func (d *lifecycleDirectory) target(field string, id *string) {
	if id != nil {
		d.add(field, *id)
	}
}

func (d *lifecycleDirectory) match(field, query string, args ...any) {
	previous := d.extra[field]
	if previous.sql != "" {
		query = "(" + previous.sql + ") OR (" + query + ")"
	}
	d.extra[field] = lifecyclePredicate{query, append(previous.args, args...)}
}

func (d *lifecycleDirectory) linked(field, path string, ids map[string]bool) {
	if len(ids) != 0 {
		where, args := bindList(d.store.jsonText("data", path), sortedKeys(ids))
		d.match(field, where, args...)
	}
}

func (d *lifecycleDirectory) predicate(field string) (string, []any) {
	p := d.extra[field]
	if keys := sortedKeys(d.ids[field]); len(keys) > 0 {
		clause, args := bindList("record_key", keys)
		if d.store.dialect == "sqlite" {
			clause += " OR record_key IN (" + placeholders(len(keys)) + ")"
			for _, key := range keys {
				args = append(args, []byte(key))
			}
		}
		if p.sql != "" {
			clause += " OR (" + p.sql + ")"
		}
		return clause, append(args, p.args...)
	}
	if p.sql != "" {
		return p.sql, p.args
	}
	switch field {
	case "workspace", "viewer", "viewerRole", "workspaceSettings",
		"labelGroups", "slaRules", "workflowDefinitions", "triageRoutingRules", "triageResponsibilities":
		return "1=1", nil
	}
	return "1=0", nil
}

func (d *lifecycleDirectory) where(fields []string) (string, []any) {
	if d == nil {
		return bindList("field", fields)
	}
	var clauses []string
	var args []any
	for _, field := range fields {
		condition, values := d.predicate(field)
		if condition == "1=0" {
			continue
		}
		clauses = append(clauses, "(field=? AND ("+condition+"))")
		args = append(append(args, field), values...)
	}
	if len(clauses) == 0 {
		return "1=0", nil
	}
	return "(" + strings.Join(clauses, " OR ") + ")", args
}

func (d *lifecycleDirectory) remember(field, id string) {
	if d != nil {
		d.read[RecordKey{Kind: field, ID: id}] = true
	}
}

func (d *lifecycleDirectory) versions() []RecordKey {
	keys := []RecordKey{{Kind: "@core", ID: "root"}}
	for key := range d.read {
		switch key.Kind {
		case "projects", "cycles", "issueTemplates", "labelGroups", "cycleSettings", "userSettings",
			"workflowDefinitions", "triageRoutingRules", "triageResponsibilities", "slaRules":
			keys = append(keys, key)
		}
	}
	slices.SortFunc(keys, compareRecordKeys)
	return keys
}

func (d *lifecycleDirectory) context(ctx context.Context) context.Context {
	return context.WithValue(ctx, lifecycleDirectoryKey{}, d)
}
