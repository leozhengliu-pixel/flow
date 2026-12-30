package store

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"slices"
	"strconv"
	"unicode/utf8"

	"flow/api/internal/domain"
)

func (s *SQLiteStore) beginIssueCandidateQueryWork(ctx context.Context, q IssueRecordQuery, terms, labels []string) (_ *ResourceRead, err error) {
	q.Text = ""
	owner := &ResourceRead{store: s}
	defer func() {
		if err != nil {
			owner.Close()
		}
	}()
	value := struct {
		Query         IssueRecordQuery
		Terms, Labels []string
	}{q, terms, labels}
	work, err := metadataAggregateNativeCost(ctx, reflect.ValueOf(value), 0)
	if err != nil {
		return nil, err
	}
	if work > (uint64(metadataWorkBytes())-(128<<10))/8 {
		return nil, ErrMetadataWorkBudget
	}
	if err := owner.reserve(ctx, work*8+128<<10); err != nil {
		return nil, err
	}
	return owner, nil
}

type issueCandidateSQLRow struct {
	id                   string
	list                 []byte
	description          string
	listBytes, dataBytes int64
	blob                 int
}

func (s *SQLiteStore) searchIssueCandidateRows(ctx context.Context, workspace, prefix, inner string, prefixCount int, params []any, order string, orderArgs []any, includeDescription bool, visit func(domain.Issue) error) error {
	held := &ResourceRead{store: s}
	defer held.Close()
	wire := &ResourceRead{store: s}
	defer wire.Close()
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return err
	}
	defer tx.Rollback()
	from := " FROM (" + inner + ") candidates JOIN issue_records output ON output.id=candidates.id AND output.workspace_key=?"
	length := wire.byteLength
	var count, listBytes, maximumList, maximumID int64
	preflight := prefix + "SELECT COUNT(*),COALESCE(SUM(" + length("output.list_data") + "),0)," +
		"COALESCE(MAX(" + length("output.list_data") + "),0),COALESCE(MAX(" + length("output.id") + "),0)"
	headers := []any{&count, &listBytes, &maximumList, &maximumID}
	var locators []byte
	if s.dialect == "sqlite" {
		// Keep at most 500 integer locators from the size check. The body
		// query can then reuse the selected hits in this snapshot.
		preflight += ",json_group_array(output.rowid)"
		headers = append(headers, &locators)
	}
	var ids []string
	var idBytes, reserved uint64
	if s.dialect == "mysql" {
		// Charge ordered IDs to the existing wire allowance in 64 KiB chunks.
		rows, err := tx.QueryContext(ctx, prefix+"SELECT output.id,COALESCE("+length("output.list_data")+",0)"+from+order, append(params, orderArgs...)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var size int64
			if err := rows.Scan(&id, &size); err != nil {
				return err
			}
			idBytes += uint64(len(id)) + 64
			if idBytes > reserved {
				if err := wire.reserve(ctx, 64<<10); err != nil {
					return err
				}
				reserved += 64 << 10
			}
			ids = append(ids, id)
			count, listBytes = count+1, listBytes+size
			maximumList, maximumID = max(maximumList, size), max(maximumID, int64(len(id)))
		}
		if err := rows.Err(); err != nil {
			return err
		}
	} else if err := tx.QueryRowContext(ctx, preflight+from, params...).Scan(headers...); err != nil {
		return err
	}
	if count < 0 || count > 500 || listBytes < 0 || maximumList < 0 || maximumID < 0 ||
		listBytes > int64(metadataWorkBytes())/3 || maximumID > int64(metadataWorkBytes())/16 {
		return ErrMetadataWorkBudget
	}
	cost := uint64(listBytes)*3 + uint64(count)*512 + 64<<10
	if includeDescription {
		cost += uint64(count) * IssueCandidateDescriptionRunes * utf8.UTFMax * 3
	}
	if cost > uint64(metadataWorkBytes()) || uint64(maximumID) > (uint64(metadataWorkBytes())-cost)/uint64(max(count, 1))/8 {
		return ErrMetadataWorkBudget
	}
	cost += uint64(maximumID) * uint64(count) * 8
	if err := wire.reserve(ctx, cost-reserved); err != nil {
		return err
	}
	if err := held.reserve(ctx, uint64(count)*(uint64(reflect.TypeFor[domain.Issue]().Size())*4+512)+64<<10); err != nil {
		return err
	}
	storage := "0"
	var values []any
	if s.dialect == "sqlite" {
		if count == 0 {
			return nil
		}
		storage = "CASE WHEN typeof(output.id)='blob' THEN 1 ELSE 0 END"
		prefix = ""
		// Drive the join from the selected hits. A workspace predicate with
		// rowid IN (...) can otherwise scan the workspace index per query.
		from = " FROM json_each(?) hits CROSS JOIN issue_records output NOT INDEXED ON output.rowid=hits.value WHERE output.workspace_key=?"
		values = []any{maximumList, string(locators), workspace}
	} else if s.dialect == "mysql" {
		where, args := bindList("output.id", ids)
		prefix, from = "", " FROM issue_records output WHERE output.workspace_key=? AND "+where
		values = append([]any{maximumList, workspace}, args...)
	} else {
		// Prefix arguments (e.g. PostgreSQL's search CTE) precede this
		// SELECT's size guard and the inner query parameters.
		values = append(slices.Clone(params[:prefixCount]), maximumList)
		values = append(values, params[prefixCount:]...)
	}
	query := prefix + "SELECT CASE WHEN " + length("output.list_data") + "<=? THEN output.list_data ELSE NULL END," +
		"output.id,COALESCE(" + length("output.list_data") + ",0)," + length("output.data") + "," + storage + "," +
		s.issueCandidateDescriptionColumn(includeDescription) + from + order
	values = append(values, orderArgs...)
	rows, err := tx.QueryContext(ctx, query, values...)
	if err != nil {
		return err
	}
	var bodies []issueCandidateSQLRow
	var transferred int64
	for rows.Next() {
		var row issueCandidateSQLRow
		if err := rows.Scan(&row.list, &row.id, &row.listBytes, &row.dataBytes, &row.blob, &row.description); err != nil {
			rows.Close()
			return err
		}
		transferred += row.listBytes
		if int64(len(bodies)) >= count || ids != nil && row.id != ids[len(bodies)] ||
			row.listBytes < 0 || row.listBytes > maximumList || transferred > listBytes ||
			int64(len(row.list)) != row.listBytes || int64(len(row.id)) > maximumID || row.dataBytes < 0 {
			rows.Close()
			return ErrConcurrentWrite
		}
		bodies = append(bodies, row)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if int64(len(bodies)) != count || transferred != listBytes {
		return ErrConcurrentWrite
	}
	items := []domain.Issue{}
	seen := map[string]bool{}
	for _, row := range bodies {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := func() error {
			work := &ResourceRead{store: s}
			defer work.Close()
			raw := row.list
			if !json.Valid(raw) {
				if row.dataBytes > int64(metadataWorkBytes())/3 {
					return ErrMetadataWorkBudget
				}
				if err := work.reserve(ctx, uint64(row.dataBytes)*3+64<<10); err != nil {
					return err
				}
				id := issueAuthorizationLocator(s, row.id, row.blob)
				var actual int64
				if err := tx.QueryRowContext(ctx, "SELECT CASE WHEN "+length("data")+"<=? THEN data ELSE NULL END,"+length("data")+
					" FROM issue_records WHERE workspace_key=? AND id=?", row.dataBytes, workspace, id).Scan(&raw, &actual); err != nil {
					return err
				}
				if actual != row.dataBytes || int64(len(raw)) != actual {
					return ErrConcurrentWrite
				}
			}
			if !json.Valid(raw) {
				return nil
			}
			decode, err := metadataAggregatePayloadJSONWork(ctx, raw)
			if err != nil {
				return err
			}
			if err := work.reserve(ctx, decode+uint64(reflect.TypeFor[domain.Issue]().Size())*4+64<<10); err != nil {
				return err
			}
			var issue domain.Issue
			if json.Unmarshal(raw, &issue) != nil {
				return nil
			}
			normalizeIssueRecord(&issue)
			if issue.ID == "" || seen[issue.ID] {
				return nil
			}
			issue = issueListProjection(issue)
			issue.Description = row.description
			native, err := metadataAggregateNativeCost(ctx, reflect.ValueOf(issue), 0)
			if err != nil || native > (uint64(metadataWorkBytes())-512)/2 {
				if err == nil {
					err = ErrMetadataWorkBudget
				}
				return err
			}
			if err := held.reserve(ctx, native*2+512); err != nil {
				return err
			}
			seen[issue.ID] = true
			items = append(items, issue)
			return nil
		}()
		if err != nil {
			return err
		}
	}
	clear(bodies)
	bodies = nil
	wire.Close()
	if err := tx.Rollback(); err != nil {
		return err
	}
	if err := s.resolveIssueCandidateReferences(ctx, workspace, held, items); err != nil {
		return err
	}
	for _, issue := range items {
		if err := visit(issue); err != nil {
			return err
		}
	}
	return nil
}

var issueCandidateReferenceFields = func() map[reflect.Type][]string {
	fields := map[reflect.Type][]string{}
	for _, typ := range []reflect.Type{
		reflect.TypeFor[domain.Team](), reflect.TypeFor[domain.User](), reflect.TypeFor[domain.WorkflowState](),
		reflect.TypeFor[domain.IssueLabel](), reflect.TypeFor[domain.ProjectSummary](),
		reflect.TypeFor[issueReferenceProject](), reflect.TypeFor[issueReferenceMilestone](),
	} {
		fields[typ] = directoryOutputFields(typ)
	}
	return fields
}()

func (s *SQLiteStore) resolveIssueCandidateReferences(ctx context.Context, workspace string, held *ResourceRead, issues []domain.Issue) error {
	return s.resolveIssueCandidateReferencesInSnapshot(ctx, nil, workspace, held, issues)
}

func (s *SQLiteStore) resolveIssueCandidateReferencesInSnapshot(ctx context.Context, tx *sqlTx, workspace string, held *ResourceRead, issues []domain.Issue) error {
	var ids []string
	seen := map[string]bool{}
	add := func(id string) error {
		if id == "" || seen[id] {
			return nil
		}
		if err := held.reserve(ctx, 256); err != nil {
			return err
		}
		seen[id], ids = true, append(ids, id)
		return nil
	}
	for _, issue := range issues {
		for _, id := range []string{issue.Team.ID, issue.State.ID, issue.Creator.ID} {
			if err := add(id); err != nil {
				return err
			}
		}
		for i := range issue.Attachments {
			if err := add(issue.Attachments[i].Creator.ID); err != nil {
				return err
			}
		}
		for _, user := range []*domain.User{issue.Assignee, issue.Delegate} {
			if user != nil {
				if err := add(user.ID); err != nil {
					return err
				}
			}
		}
		if issue.Project != nil {
			if err := add(issue.Project.ID); err != nil {
				return err
			}
		}
		if err := issueLabelIDs(issue, add); err != nil {
			return err
		}
	}
	refs := newIssueReferences(domain.Bootstrap{})
	if tx == nil && len(ids) > 0 {
		var err error
		tx, err = s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
		if err != nil {
			return err
		}
		defer tx.Rollback()
	}
	if len(ids) > 0 {
		var err error
		refs.deletedLabels, err = readIssueLabelTombstones(ctx, tx, workspace, ids, held, "")
		if err != nil {
			return err
		}
	}
	for start := 0; start < len(ids); start += 250 {
		if err := s.issueCandidateReferenceBatch(ctx, tx, workspace, held, &refs, ids[start:min(start+250, len(ids))]); err != nil {
			return err
		}
	}
	for i, issue := range issues {
		issues[i] = refs.resolve(issue)
	}
	return nil
}

type issueCandidateReferenceRow struct {
	field, key string
	raw        []byte
	size       int64
	blob       int
}

func (s *SQLiteStore) issueCandidateReferenceBatch(ctx context.Context, tx *sqlTx, workspace string, held *ResourceRead, refs *issueReferences, ids []string) error {
	wire := &ResourceRead{store: s}
	defer wire.Close()
	length := wire.byteLength
	where, args := bindList("record_key", ids)
	where = " FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('teams','states','users','labels','projects') AND " + where
	args = append([]any{workspace}, args...)
	var count, keyBytes, smallBytes int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*),COALESCE(SUM("+length("record_key")+"),0),"+
		"COALESCE(SUM(CASE WHEN "+length("data")+"<=? THEN "+length("data")+" ELSE 0 END),0)"+where,
		append([]any{taskIssueBatchBytes}, args...)...).Scan(&count, &keyBytes, &smallBytes); err != nil {
		return err
	}
	if count < 0 || count > 1250 || keyBytes < 0 || keyBytes > int64(metadataWorkBytes())/16 || smallBytes < 0 || smallBytes > int64(metadataWorkBytes())/3 {
		return ErrMetadataWorkBudget
	}
	if err := wire.reserve(ctx, uint64(count)*512+uint64(keyBytes)*16+uint64(smallBytes)*3+64<<10); err != nil {
		return err
	}
	storage := "0"
	if s.dialect == "sqlite" {
		storage = "CASE WHEN typeof(record_key)='blob' THEN 1 ELSE 0 END"
	}
	rows, err := tx.QueryContext(ctx, "SELECT field,record_key,CASE WHEN "+length("data")+"<=? THEN data ELSE NULL END,"+
		length("data")+","+storage+where, append([]any{taskIssueBatchBytes}, args...)...)
	if err != nil {
		return err
	}
	var values []issueCandidateReferenceRow
	var transferred, transferredKeys int64
	for rows.Next() {
		var row issueCandidateReferenceRow
		if err := rows.Scan(&row.field, &row.key, &row.raw, &row.size, &row.blob); err != nil {
			rows.Close()
			return err
		}
		transferredKeys += int64(len(row.key))
		transferred += int64(len(row.raw))
		if int64(len(values)) >= count || row.size < 0 || transferredKeys > keyBytes || transferred > smallBytes ||
			row.size <= taskIssueBatchBytes && int64(len(row.raw)) != row.size {
			rows.Close()
			return ErrConcurrentWrite
		}
		values = append(values, row)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if int64(len(values)) != count || transferredKeys != keyBytes || transferred != smallBytes {
		return ErrConcurrentWrite
	}
	for _, row := range values {
		if err := refs.decodeReference(row.field, nil, func(target any) error {
			return s.issueCandidateReferenceValue(ctx, tx, workspace, held, row, target)
		}); err != nil {
			return err
		}
	}
	return nil
}

func (refs *issueReferences) decodeReference(field string, names IssueMilestoneNames, decode func(any) error) error {
	var target any
	switch field {
	case "teams":
		target = &domain.Team{}
	case "states":
		target = &domain.WorkflowState{}
	case "users":
		target = &domain.User{}
	case "labels":
		target = &domain.IssueLabel{}
	case "projects":
		target = &domain.ProjectSummary{}
		if len(names) > 0 {
			target = &issueReferenceProject{}
		}
	default:
		return nil
	}
	if err := decode(target); err != nil {
		return err
	}
	switch value := target.(type) {
	case *domain.Team:
		refs.teams[value.ID] = *value
	case *domain.WorkflowState:
		refs.states[value.ID] = *value
	case *domain.User:
		refs.users[value.ID] = *value
	case *domain.IssueLabel:
		refs.labels[value.ID] = *value
	case *issueReferenceProject:
		refs.projects[value.ID] = domain.ProjectSummary{ID: value.ID, Name: value.Name, Icon: value.Icon, Color: value.Color}
		for _, item := range value.Milestones {
			key := [2]string{value.ID, item.ID}
			if _, wanted := names[key]; wanted {
				names[key] = item.Name
			}
		}
	case *domain.ProjectSummary:
		refs.projects[value.ID] = *value
	}
	return nil
}

func (s *SQLiteStore) issueCandidateReferenceValue(ctx context.Context, reader metadataReader, workspace string, held *ResourceRead, row issueCandidateReferenceRow, target any) error {
	if row.raw != nil && row.size <= taskIssueBatchBytes {
		decode, err := metadataAggregatePayloadJSONWork(ctx, row.raw)
		if err != nil {
			return err
		}
		_, release, err := s.tryAdmitAdditionalMetadataWork(ctx, int(decode)+64<<10)
		if err != nil {
			return err
		}
		defer release()
		if err := json.Unmarshal(row.raw, target); err != nil {
			return err
		}
		work, err := metadataAggregateNativeCost(ctx, reflect.ValueOf(target), 0)
		if err != nil {
			return err
		}
		return held.reserve(ctx, work+1024)
	}
	scratch := &ResourceRead{store: s}
	defer scratch.Close()
	if err := scratch.reserve(ctx, taskIssueChunkBytes*4+64<<10); err != nil {
		return err
	}
	spool, err := newMetadataLogicalRecordSpool(s.metadataLogicalScratchContext(ctx, workspace))
	if err != nil {
		return taskIssueSpoolError(err)
	}
	defer spool.Close()
	if !spool.CanAppend(row.size) {
		return ErrMetadataWorkBudget
	}
	payload := "data"
	if s.dialect == "sqlite" {
		payload = "CAST(data AS BLOB)"
	}
	// Stream the row and check its size and owner in one statement. Doubling
	// chunk numbers keeps recursion depth logarithmic even for large rows.
	chunk := strconv.Itoa(taskIssueChunkBytes)
	filter, args := s.deliveryOwnerFilter(ctx, workspace, []any{(row.size-1)/taskIssueChunkBytes + 1, workspace, row.field, issueAuthorizationLocator(s, row.key, row.blob), row.size})
	rows, err := reader.QueryContext(ctx, `WITH RECURSIVE chunks(n) AS (
		SELECT 1 UNION ALL SELECT n*2+d FROM chunks CROSS JOIN (SELECT 0 AS d UNION ALL SELECT 1) digits WHERE n*2+d<=?
	) SELECT n,SUBSTR(`+payload+`,(n-1)*`+chunk+`+1,`+chunk+`) FROM workspace_metadata_records CROSS JOIN chunks
		WHERE workspace_key=? AND field=? AND record_key=? AND `+held.byteLength("data")+`=?`+filter, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var written int64
	for rows.Next() {
		var n int64
		var part []byte
		if err := rows.Scan(&n, &part); err != nil {
			return err
		}
		// Each chunk owns a disjoint range. Avoid sorting payloads in SQL.
		offset := (n - 1) * taskIssueChunkBytes
		if int64(len(part)) != min(int64(taskIssueChunkBytes), row.size-offset) {
			return io.ErrUnexpectedEOF
		}
		if _, err := spool.Seek(offset, io.SeekStart); err != nil {
			return taskIssueSpoolError(err)
		}
		if _, err := spool.Write(part); err != nil {
			return taskIssueSpoolError(err)
		}
		written += int64(len(part))
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if written != row.size {
		return ErrConcurrentWrite
	}
	part := metadataCollectionRange{size: row.size}
	typ := reflect.TypeOf(target).Elem()
	parser := taskIssueJSON{ctx: ctx, input: spool, owner: held, fields: issueCandidateReferenceFields}
	if err := parser.validate(part, typ, 0); err != nil {
		return err
	}
	if err := held.reserve(ctx, uint64(typ.Size())*2+4096); err != nil {
		return err
	}
	return parser.project(part, reflect.ValueOf(target).Elem(), 0)
}
