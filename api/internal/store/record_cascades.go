package store

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"

	"flow/api/internal/domain"
)

const scaleCascadePageSize = 32

// Match inspects immutable record headers under mu; Apply owns only one page.
// SQL rows are locked and all pages publish in the parent's transaction.
type ProjectRecordCascade struct {
	Field, ProjectID string
	Match            func(*domain.Bootstrap, int) bool
	Apply            func(source *domain.Bootstrap, page *domain.Bootstrap) error
}
type ProjectRecordCascadePlan func(source, before, after *domain.Bootstrap) []ProjectRecordCascade
type projectRecordCascadesKey struct{}

func WithProjectRecordCascades(ctx context.Context, plan ProjectRecordCascadePlan) context.Context {
	return context.WithValue(ctx, projectRecordCascadesKey{}, plan)
}

type projectRecordPageObserverKey struct{}

// The observer runs before commit, permitting cancellation and failure probes.
func WithProjectRecordPageObserver(ctx context.Context, visit func(string, int) error) context.Context {
	return context.WithValue(ctx, projectRecordPageObserverKey{}, visit)
}

func scaleCascadeField(data *domain.Bootstrap, name string) (reflect.Value, error) {
	for _, field := range persistedMetadataFields() {
		if field.name == name {
			return reflect.ValueOf(data).Elem().Field(field.index), nil
		}
	}
	return reflect.Value{}, fmt.Errorf("unknown cascade field %s", name)
}

func scaleCascadeKeys(source *domain.Bootstrap, plan ProjectRecordCascade, start int) ([]string, int, error) {
	value, err := scaleCascadeField(source, plan.Field)
	if err != nil {
		return nil, 0, err
	}
	keys := make([]string, 0, scaleCascadePageSize)
	index := start
	for ; index < value.Len(); index++ {
		if !plan.Match(source, index) {
			continue
		}
		id, ok := metadataRecordValueKey(value.Index(index))
		if !ok {
			return nil, 0, ErrMetadataRecordQuery
		}
		keys = append(keys, id)
		if len(keys) == scaleCascadePageSize {
			index++
			break
		}
	}
	return keys, index, nil
}

func scaleReadCascadePage(ctx context.Context, reader metadataReader, workspace, field string, keys []string, lock string) (domain.Bootstrap, error) {
	page := domain.Bootstrap{}
	value, err := scaleCascadeField(&page, field)
	if err != nil {
		return page, err
	}
	value.Set(reflect.MakeSlice(value.Type(), 0, len(keys)))
	clause, args := bindList("record_key", keys)
	rows, err := reader.QueryContext(ctx, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND `+clause+` ORDER BY collection_order,record_key`+lock, append([]any{workspace, field}, args...)...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return page, err
		}
		record := reflect.New(value.Type().Elem())
		if err := json.Unmarshal(raw, record.Interface()); err != nil {
			return page, err
		}
		value.Set(reflect.Append(value, record.Elem()))
	}
	return page, rows.Err()
}

// lockCascadeRecords locks every metadata row the cascades rewrite, together
// with the retired ones, in one order before the first page is read.
func lockCascadeRecords(ctx context.Context, tx *sqlTx, workspace string, source *domain.Bootstrap, plans []ProjectRecordCascade, keys []RecordKey) error {
	for _, plan := range plans {
		if plan.Field == "issues" {
			continue
		}
		for cursor := 0; ; {
			ids, next, err := scaleCascadeKeys(source, plan, cursor)
			if err != nil {
				return err
			}
			if len(ids) == 0 {
				break
			}
			for _, id := range ids {
				keys = append(keys, RecordKey{Kind: plan.Field, ID: id})
			}
			cursor = next
		}
	}
	_, err := lockRecordRows(ctx, tx, workspace, keys, true)
	return err
}

// The selection and page reads already locked these keys. Only group a
// complete page of plain deletes without a revision guard or side writes.
// All other changes keep the usual sorted writer and its rebase checks.
func writeCascadePage(ctx context.Context, tx *sqlTx, workspace, field string, keys []string, refs issueReferences, changes []metadataRecordChange) error {
	point := func() error { return scaleWriteChanges(ctx, tx, workspace, refs, changes) }
	if len(keys) < 2 || len(changes) != len(keys) || ctx.Value(pointCascadeKey{}) != nil || metadataSearchFieldSet[field] {
		return point()
	}
	switch field {
	case "drafts":
		if revisions, _ := ctx.Value(draftRevisionsKey{}).(map[string]string); revisions != nil {
			return point()
		}
	case "favorites", "subscriptions", "projectRelations", "initiativeRelations":
	default:
		return point()
	}
	// scaleRecordChanges emits distinct keys. Require the same set even
	// when the stored ID differs from the key in the selection.
	for _, change := range changes {
		if !change.drop || change.field != field || !slices.Contains(keys, change.key) {
			return point()
		}
	}
	slices.Sort(keys)
	const prefix = `DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND `
	clause, args := bindList("record_key", keys)
	common := len(workspace) + len(field)
	bill := len(keys) * (len(prefix+"record_key=?") + common)
	if tx.maxTransactionBytes > 0 {
		needed := bill
		for _, key := range keys {
			needed += len(key)
		}
		if needed > tx.maxTransactionBytes-tx.writtenBytes {
			return point()
		}
	}
	tx.metadataWritten = true
	result, err := tx.ExecContext(ctx, prefix+clause, append([]any{workspace, field}, args...)...)
	if err != nil {
		return err
	}
	if rowsAffected(result) != int64(len(keys)) {
		return ErrConcurrentWrite
	}
	// Keep the single-row bill, after ExecContext classifies the first write.
	return tx.admitStatementWriteBytes(bill - len(prefix+clause) - common)
}

func (s *SQLiteStore) scaleRunCascade(ctx context.Context, tx *sqlTx, workspace string, source *domain.Bootstrap, plan ProjectRecordCascade) error {
	if plan.Field == "issues" {
		return s.scaleCascadeIssues(ctx, tx, workspace, source, plan)
	}
	if plan.Field == "documents" {
		return s.scaleCascadeDocumentScopes(ctx, tx, workspace, source, plan)
	}
	lock := ""
	if s.dialect != "sqlite" {
		lock = " FOR UPDATE"
	}
	for cursor, pageNumber := 0, 1; ; pageNumber++ {
		keys, next, err := scaleCascadeKeys(source, plan, cursor)
		if err != nil || len(keys) == 0 {
			return err
		}
		page, err := scaleReadCascadePage(ctx, tx, workspace, plan.Field, keys, lock)
		if err != nil {
			return err
		}
		before := cloneCallbackInput(page)
		if err := plan.Apply(source, &page); err != nil {
			return err
		}
		changes, root, err := scaleRecordChanges(ctx, nil, before, page)
		if err != nil {
			return err
		}
		if len(root) != 0 {
			return ErrMetadataRecordQuery
		}
		if err := writeCascadePage(ctx, tx, workspace, plan.Field, keys, newIssueReferences(domain.Bootstrap{Users: source.Users}), changes); err != nil {
			return err
		}
		if visit, ok := ctx.Value(projectRecordPageObserverKey{}).(func(string, int) error); ok {
			if err := visit(plan.Field, pageNumber); err != nil {
				return err
			}
		}
		cursor = next
	}
}

func (s *SQLiteStore) scaleCascadeIssues(ctx context.Context, tx *sqlTx, workspace string, source *domain.Bootstrap, plan ProjectRecordCascade) error {
	lock := ""
	if s.dialect != "sqlite" {
		lock = " FOR UPDATE"
	}
	// The pages follow the collection order; the locks follow the ids.
	if err := lockMatchingIssues(ctx, tx, workspace, "project_id=?", plan.ProjectID); err != nil {
		return err
	}
	var cursorID string
	var cursorOrder int64
	for pageNumber := 1; ; pageNumber++ {
		where, args := "workspace_key=? AND project_id=?", []any{workspace, plan.ProjectID}
		if cursorID != "" {
			where += " AND (collection_order>? OR (collection_order=? AND id>?))"
			args = append(args, cursorOrder, cursorOrder, cursorID)
		}
		rows, err := tx.QueryContext(ctx, `SELECT id,collection_order,data,`+s.deletionTextIDSQL()+` FROM issue_records WHERE `+where+` ORDER BY collection_order,id LIMIT 32`+lock, args...)
		if err != nil {
			return err
		}
		page := domain.Bootstrap{Activities: map[string][]domain.ActivityEvent{}}
		var locked deletionIssuePage
		for rows.Next() {
			var raw []byte
			var textID bool
			if err := rows.Scan(&cursorID, &cursorOrder, &raw, &textID); err != nil {
				rows.Close()
				return err
			}
			var issue domain.Issue
			if err := json.Unmarshal(raw, &issue); err != nil {
				rows.Close()
				return err
			}
			locked.add(cursorID, raw, textID)
			page.Issues = append(page.Issues, issue)
		}
		err = rows.Err()
		rows.Close()
		if err != nil || len(page.Issues) == 0 {
			return err
		}
		if err := plan.Apply(source, &page); err != nil {
			return err
		}
		if err := s.writeDeletionIssuePage(ctx, tx, workspace, page.Issues, locked); err != nil {
			return err
		}
		var content []contentRecordRow
		for resource, activities := range page.Activities {
			for _, activity := range activities {
				row, err := contentRecordRowFor(workspace, "activity", resource, activity)
				if err != nil {
					return err
				}
				content = append(content, row)
			}
		}
		if err := writeContentRecordRows(ctx, tx, content); err != nil {
			return err
		}
		if visit, ok := ctx.Value(projectRecordPageObserverKey{}).(func(string, int) error); ok {
			if err := visit(plan.Field, pageNumber); err != nil {
				return err
			}
		}
	}
}

func (s *SQLiteStore) scaleInstallCascade(ctx context.Context, workspace string, source *domain.Bootstrap, plan ProjectRecordCascade) error {
	if plan.Field == "issues" {
		return nil
	}
	if plan.Field == "documents" {
		return s.scaleInstallDocumentScopes(ctx, workspace, source, plan)
	}
	for cursor := 0; ; {
		keys, next, err := scaleCascadeKeys(source, plan, cursor)
		if err != nil || len(keys) == 0 {
			return err
		}
		page, err := scaleReadCascadePage(ctx, s.db, workspace, plan.Field, keys, "")
		if err != nil {
			return err
		}
		value, _ := scaleCascadeField(&page, plan.Field)
		present := map[string]json.RawMessage{}
		for index := 0; index < value.Len(); index++ {
			id, _ := metadataRecordValueKey(value.Index(index))
			raw, err := json.Marshal(value.Index(index).Interface())
			if err != nil {
				return err
			}
			present[id] = raw
		}
		changes := make([]metadataRecordChange, 0, len(keys))
		dropped := 0
		for _, id := range keys {
			raw, ok := present[id]
			changes = append(changes, metadataRecordChange{field: plan.Field, key: id, raw: raw, drop: !ok})
			if !ok {
				dropped++
			}
		}
		if err := scaleInstallChanges(source, *source, changes); err != nil {
			return err
		}
		cursor = next - dropped
	}
}
