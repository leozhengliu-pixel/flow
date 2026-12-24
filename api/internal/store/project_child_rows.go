package store

import (
	"context"
	"errors"
	"math"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"

	"flow/api/internal/domain"
)

const (
	projectCommentKind  = "project_comment"
	projectRevisionKind = "project_revision"
)

var errProjectChildRows = errors.New("invalid project child rows")

// The predecessor follows insertion order, independent of clock skew, timestamp
// ties and imported IDs. It is storage metadata only. The API uses the embedded
// domain values, with revisions in reverse insertion order.
type projectCommentRow struct {
	domain.Comment
	PreviousID string `json:"projectPreviousId"`
}

type projectRevisionRow struct {
	domain.ProjectDescriptionRevision
	PreviousID string `json:"projectPreviousId"`
}

func validProjectChildID(id string) bool {
	return id != "" && len(id) <= 191 && utf8.ValidString(id) && !strings.ContainsRune(id, 0)
}

// writeProjectChildRows mirrors complete, independent snapshots of one fenced
// project inside its existing write transaction. nil denotes creation/deletion.
// The caller owns authorization, phase selection and the parent write.
func (s *SQLiteStore) writeProjectChildRows(ctx context.Context, tx *sqlTx, workspace string, before, after *domain.Project) error {
	if before == nil && after != nil {
		before = &domain.Project{ID: after.ID}
	} else if after == nil && before != nil {
		after = &domain.Project{ID: before.ID}
	}
	return s.writeProjectChildSpan(ctx, tx, workspace, before, after, "", "")
}

// writeProjectChildSpan accepts contiguous slices in API order. The caller
// must prove uniqueness against the untouched prefix and suffix under the
// same fence. Include the first surviving neighbor whose link changes.
// For an append pass only the new item and the prior tail ID (head for
// revisions). A collection omitted on both sides is left alone.
func (s *SQLiteStore) writeProjectChildSpan(ctx context.Context, tx *sqlTx, workspace string, before, after *domain.Project, commentPreviousID, revisionPreviousID string) (err error) {
	defer func() {
		if err != nil && tx.writeErr == nil {
			tx.writeErr = err
		}
	}()
	if tx.writeErr != nil {
		return tx.writeErr
	}
	if tx.database != s.db || !validProjectChildID(workspace) || before == nil || after == nil || !validProjectChildID(before.ID) || before.ID != after.ID {
		return errProjectChildRows
	}
	w := projectChildWriter{store: s, tx: tx, workspace: workspace, project: before.ID}
	if err := writeProjectChildSequence(ctx, w, projectCommentKind, commentPreviousID, before.Comments, after.Comments,
		func(c *domain.Comment) string { return c.ID },
		func(c *domain.Comment, previous string) any { return projectCommentRow{*c, previous} }); err != nil {
		return err
	}
	return writeProjectChildSequence(ctx, w, projectRevisionKind, revisionPreviousID, before.DescriptionRevisions, after.DescriptionRevisions,
		func(r *domain.ProjectDescriptionRevision) string { return r.ID },
		func(r *domain.ProjectDescriptionRevision, previous string) any {
			return projectRevisionRow{*r, previous}
		})
}

type projectChildWriter struct {
	store              *SQLiteStore
	tx                 *sqlTx
	workspace, project string
}

// JSON decoded into Comment.BodyData uses float64 even inside nested
// objects and arrays. After ordinary equality, only signed zeros can still
// have different encodings. The parent and its mirror must agree on both.
func sameCommentNumbers(a, b any) bool {
	switch x := a.(type) {
	case float64:
		y, ok := b.(float64)
		return ok && math.Float64bits(x) == math.Float64bits(y)
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok {
			return false
		}
		for k, v := range x {
			if !sameCommentNumbers(v, y[k]) {
				return false
			}
		}
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i, v := range x {
			if !sameCommentNumbers(v, y[i]) {
				return false
			}
		}
	}
	return true
}

func sameProjectChild[T any](a, b *T) bool {
	if !metadataValueEqual(reflect.ValueOf(a).Elem(), reflect.ValueOf(b).Elem()) {
		return false
	}
	if old, ok := any(a).(*domain.Comment); ok && len(old.BodyData) != 0 {
		return sameCommentNumbers(old.BodyData, any(b).(*domain.Comment).BodyData)
	}
	return true
}

// Work on the supplied span only. Compare native values before encoding and
// keep only the indices of changed rows, never the complete serialized history.
func writeProjectChildSequence[T any](ctx context.Context, w projectChildWriter, kind, previous string, before, after []T, id func(*T) string, value func(*T, string) any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if previous != "" && !validProjectChildID(previous) {
		return errProjectChildRows
	}
	if len(before) == 0 && len(after) == 0 {
		return nil
	}
	owner := &ResourceRead{store: w.store}
	defer owner.Close()
	if err := owner.reserve(ctx, (uint64(len(before))+uint64(len(after)))*128+8192); err != nil {
		return err
	}
	predecessor := func(items []T, i int) string {
		if kind == projectRevisionKind {
			i++
		} else {
			i--
		}
		if i < 0 || i >= len(items) {
			return previous
		}
		return id(&items[i])
	}
	// A nonnegative entry is an unmatched old row. Mark each new ID as
	// consumed, including newly inserted ones, to reject duplicates.
	positions := make(map[string]int, max(len(before), len(after)))
	for i := range before {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := id(&before[i])
		if _, found := positions[key]; found || !validProjectChildID(key) || key == previous {
			return errProjectChildRows
		}
		positions[key] = i
	}
	var changed []int
	for i := range after {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := id(&after[i])
		j, found := positions[key]
		if !validProjectChildID(key) || key == previous || found && j < 0 {
			return errProjectChildRows
		}
		positions[key] = -1
		if !found || predecessor(before, j) != predecessor(after, i) || !sameProjectChild(&before[j], &after[i]) {
			changed = append(changed, i)
		}
	}
	var removed []string
	for i := range before {
		if key := id(&before[i]); positions[key] >= 0 {
			removed = append(removed, key)
		}
	}
	for ids := range slices.Chunk(removed, contentRecordWriteBatchSize) {
		if err := w.remove(ctx, kind, ids); err != nil {
			return err
		}
	}
	for indices := range slices.Chunk(changed, contentRecordWriteBatchSize) {
		err := w.upsert(ctx, kind, indices, func(i int) any {
			return value(&after[i], predecessor(after, i))
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// Use the same predicate for reads and deletes. nil selects all children
// of this kind in one project. A non-nil empty selection matches nothing.
func projectChildRowFilter(dialect, workspace, kind, project string, ids []string) (string, []any) {
	where := "workspace_key=? AND kind=? AND resource_id=?"
	args := []any{workspace, kind, project}
	if ids != nil {
		clause, values := bindList("id", ids)
		where += " AND " + clause
		args = append(args, values...)
	}
	if dialect == "mysql" {
		// Preserve the indexed prefix and also require an exact byte match
		// on legacy tables whose primary key uses a folding collation.
		where += " AND CAST(workspace_key AS BINARY)=? AND CAST(kind AS BINARY)=? AND CAST(resource_id AS BINARY)=?"
		args = append(args, workspace, kind, project)
		if ids != nil {
			exact, values := bindList(recordJournalIdentitySQL(dialect, "id"), ids)
			where += " AND " + exact
			args = append(args, values...)
		}
	}
	return where, args
}

func (w projectChildWriter) remove(ctx context.Context, kind string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	where, args := projectChildRowFilter(w.tx.dialect, w.workspace, kind, w.project, ids)
	_, err := w.tx.ExecContext(ctx, "DELETE FROM workspace_content_records WHERE "+where, args...)
	return err
}

func (w projectChildWriter) upsert(ctx context.Context, kind string, indices []int, value func(int) any) error {
	owner := &ResourceRead{store: w.store}
	defer owner.Close()
	if err := owner.reserve(ctx, uint64(len(indices))*4096+8192); err != nil {
		return err
	}
	rows := make([]contentRecordRow, 0, len(indices))
	for _, i := range indices {
		item := value(i)
		switch v := item.(type) {
		case projectCommentRow:
			if v.ParentID != nil && *v.ParentID != "" && !validProjectChildID(*v.ParentID) || v.User.ID != "" && !validProjectChildID(v.User.ID) {
				return errProjectChildRows
			}
		case projectRevisionRow:
			if v.ProjectID != "" && v.ProjectID != w.project || v.Author.ID != "" && !validProjectChildID(v.Author.ID) {
				return errProjectChildRows
			}
		}
		raw, err := encodeOwnedMetadataValue(ctx, owner, item)
		if err != nil {
			return err
		}
		if err := owner.reserve(ctx, 4*uint64(len(raw))); err != nil {
			return err
		}
		row, err := buildContentRecordRow(w.workspace, kind, w.project, raw)
		if err != nil {
			return err
		}
		if revision, ok := item.(projectRevisionRow); ok {
			row.owner = revision.Author.ID
		}
		rows = append(rows, row)
	}
	if err := writeContentRecordRows(ctx, w.tx, rows); err != nil {
		return err
	}
	if w.tx.dialect == "mysql" {
		return w.checkStoredKeys(ctx, kind, rows)
	}
	return nil
}

// An upsert on a case-insensitive primary key can update a different ID.
// Check the actual keys of this batch in one locking read before commit.
func (w projectChildWriter) checkStoredKeys(ctx context.Context, kind string, rows []contentRecordRow) error {
	ids := make([]string, len(rows))
	expected := make(map[string]bool, len(rows))
	for i, row := range rows {
		ids[i], expected[row.id] = row.id, true
	}
	where, args := projectChildRowFilter(w.tx.dialect, w.workspace, kind, w.project, ids)
	found, err := w.tx.QueryContext(ctx, "SELECT id FROM workspace_content_records WHERE "+where+" ORDER BY "+rowLockOrder(w.tx.dialect, "resource_id,id")+" FOR UPDATE", args...)
	if err != nil {
		return err
	}
	defer found.Close()
	for found.Next() {
		var id string
		if err := found.Scan(&id); err != nil {
			return err
		}
		if !expected[id] {
			return errProjectChildRows
		}
		delete(expected, id)
	}
	if err := found.Err(); err != nil {
		return err
	}
	if len(expected) != 0 {
		return errProjectChildRows
	}
	return nil
}

// projectChildOrder validates a complete set of links, never a partial
// backfill. A fork, dangling link, cycle or duplicate ID has no valid order.
// The caller owns the row snapshot and the index allocation allowance.
func projectChildOrder(ids, previous []string, newestFirst bool) ([]int, error) {
	if len(ids) != len(previous) {
		return nil, errProjectChildRows
	}
	next := make(map[string]int, len(ids))
	seen := make(map[string]bool, len(ids))
	for i, id := range ids {
		if _, fork := next[previous[i]]; fork || seen[id] || !validProjectChildID(id) {
			return nil, errProjectChildRows
		}
		next[previous[i]], seen[id] = i, true
	}
	order := make([]int, len(ids))
	cursor := ""
	for i := range order {
		index, ok := next[cursor]
		if !ok {
			return nil, errProjectChildRows
		}
		order[i] = index
		delete(next, cursor)
		cursor = ids[index]
	}
	if newestFirst {
		slices.Reverse(order)
	}
	return order, nil
}
