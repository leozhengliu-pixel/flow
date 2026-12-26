package store

import (
	"bytes"
	"context"
	"errors"
	"io"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"flow/api/internal/domain"
)

// Keep the raw reader as the reference for the codec, policy and cost comparisons.
func (s *SQLiteStore) legacyApplicationTaskContextRead(ctx context.Context, workspace, userID string, key *domain.APIKey, request ApplicationTaskContextRequest) (_ *ApplicationTaskContextRead, err error) {
	if !s.BoundedMetadataEnabled() {
		return nil, ErrBoundedMetadataCoverage
	}
	if request.ResourceType != "document" && request.ResourceType != "project" && request.ResourceType != "codingEnvironment" {
		return nil, ErrMetadataRecordQuery
	}
	ctx = context.WithValue(ctx, metadataWorkLeaseKey{}, nil)
	installed, found, err := s.BeginInstalledMetadataRead(ctx, workspace)
	if err != nil || !found {
		if err == nil {
			err = ErrAuthForbidden
		}
		return nil, err
	}
	defer installed.Close()
	source, err := installed.retainSource(ctx, installed.workspace)
	if err != nil {
		return nil, err
	}
	read := &ApplicationTaskContextRead{owner: &ResourceRead{store: s, source: source}}
	defer func() {
		if err != nil {
			read.Close()
		}
	}()
	if err = read.owner.reserve(ctx, 2<<20); err != nil {
		return nil, err
	}
	if request.MetadataOnly && userID != "" {
		if caller, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && caller.database == s.db && caller.workspace == installed.workspace {
			if caller.metadata.Workspace.ID == "" {
				return nil, ErrAuthForbidden
			}
			selected, captureErr := read.callerSource(ctx, caller.metadata, userID, request)
			if captureErr != nil {
				return nil, captureErr
			}
			read.owner.source.Release()
			read.owner.source = selected
			source = selected
		}
	}
	ctx = read.owner.metadataOutputContext(ctx)
	var access AccessContext
	if userID != "" {
		access, err = s.ResolveAccess(ctx, installed.workspace, userID, key)
		if err != nil {
			return nil, err
		}
	}
	if err = read.native(ctx, userID, request); err != nil {
		return nil, err
	}
	if userID != "" {
		if err = s.validateMetadataLogicalOrigin(ctx, metadataLogicalOrigin{workspace: installed.workspace, stamp: source.Stamp()}, access.WorkspaceID); err != nil {
			return nil, err
		}
	}
	if err := read.issueInputs(ctx, installed.workspace, request); err != nil {
		return nil, err
	}
	if !request.MetadataOnly {
		refreshDisplayReferences(&read.Data)
		refreshIssueReferences(&read.Data)
	}
	if userID != "" {
		document := &DocumentRead{Data: read.Data, owner: read.owner}
		if err = document.documentProjectionWork(ctx, access.WorkspaceID, userID); err != nil {
			return nil, err
		}
		var ok bool
		read.Data, ok, err = s.projectBootstrapForUser(ctx, read.Data, userID)
		if err != nil || !ok {
			if err == nil {
				err = ErrAuthForbidden
			}
			return nil, err
		}
	} else {
		read.Data.ViewerRole = "admin"
	}
	if request.ResourceType == "project" && !request.MetadataOnly {
		for _, issue := range read.Data.Issues {
			if issue.ArchivedAt == nil && issue.Project != nil && issue.Project.ID == request.ResourceID &&
				(userID == "" || key == nil || !taskContextSelectedKey(key) || slices.Contains(key.TeamIDs, issue.Team.ID)) {
				read.ProjectIssueCount++
			}
		}
	}
	read.Data.Issues = nil
	if userID != "" {
		if err = s.ValidateAccess(ctx, access); err != nil {
			// A changed epoch invalidates this read. Resolve the task's access again on the next attempt.
			if (request.ResourceType == "document" || request.ResourceType == "project") && errors.Is(err, ErrAuthForbidden) {
				return nil, errors.Join(err, ErrResourceAccessChanged)
			}
			return nil, err
		}
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	return read, nil
}

type taskIssuePhysicalHeader struct {
	id       string
	size     int64
	physical int
}

func (r *ApplicationTaskContextRead) issueInputs(ctx context.Context, physical string, request ApplicationTaskContextRequest) error {
	if request.MetadataOnly {
		return nil
	}
	index, _, _ := metadataLogicalField("issues")
	absent, err := r.owner.source.fields[index].isNil(ctx)
	if err != nil {
		return err
	}
	if absent {
		return r.rawIssueInputs(ctx, physical, request.ResourceType == "project")
	}
	if request.ResourceType != "project" {
		return nil
	}
	err = r.owner.visitNative(ctx, "issues", func(_ int, node metadataLogicalNode) error {
		value, err := r.owner.projectNode(ctx, node, "ID", "Team", "Project", "ArchivedAt", "ParentID", "Permissions")
		if err == nil {
			r.Data.Issues = append(r.Data.Issues, value.Interface().(domain.Issue))
		}
		return err
	})
	return err
}

// Raw JSON owns identity and grants. Indexed team/project/permission columns
// can differ after supported SQL writes and cannot reproduce BootstrapFor.
func (r *ApplicationTaskContextRead) rawIssueInputs(ctx context.Context, physical string, retain bool) error {
	store := r.owner.store
	tx, borrowed := (*sqlTx)(nil), false
	if held, ok := ctx.Value(workspaceReadKey{}).(workspaceRead); ok && held.database == store.db && held.workspace == physical && held.reader != nil {
		tx, borrowed = held.reader, true
	} else {
		var err error
		tx, err = store.db.BeginTx(ctx, metadataReadOptions(store.dialect))
		if err != nil {
			return err
		}
		defer tx.Rollback()
	}
	idLength := r.owner.byteLength("id")
	var count, size int64
	workspace := r.Data.Workspace.URLKey
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(`+idLength+`),0) FROM issue_records WHERE workspace_key=?`, workspace).Scan(&count, &size); err != nil {
		return err
	}
	if count < 0 || size < 0 || count > int64(metadataWorkBytes())/256 || size > int64(metadataWorkBytes())/16 || count*256+size*16 > int64(metadataWorkBytes())-(8<<20) {
		return ErrMetadataWorkBudget
	}
	_, release, err := store.tryAdmitAdditionalMetadataWork(ctx, int(count*256+size*16)+(8<<20))
	if err != nil {
		return err
	}
	defer release()
	headers := make([]taskIssuePhysicalHeader, 0, int(count))
	storage := "0"
	if store.dialect == "sqlite" {
		storage = "CASE WHEN typeof(id)='blob' THEN 1 ELSE 0 END"
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,`+r.owner.byteLength("data")+`,`+storage+` FROM issue_records WHERE workspace_key=? ORDER BY collection_order,id`, workspace)
	if err != nil {
		return err
	}
	for rows.Next() {
		var item taskIssuePhysicalHeader
		if err := rows.Scan(&item.id, &item.size, &item.physical); err != nil {
			rows.Close()
			return err
		}
		if int64(len(headers)) >= count || item.size < 0 {
			rows.Close()
			return ErrMetadataWorkBudget
		}
		headers = append(headers, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for start := 0; start < len(headers); {
		if headers[start].size <= taskIssueBatchBytes {
			end, size := start, int64(0)
			for end < len(headers) && end-start < taskIssueBatchRows && headers[end].size <= taskIssueBatchBytes-size {
				size += headers[end].size
				end++
			}
			if err := r.rawIssueBatch(ctx, tx, workspace, headers[start:end], size, retain); err != nil {
				return err
			}
			start = end
			continue
		}
		item := headers[start]
		if err := func() error {
			spool, err := newMetadataLogicalRecordSpool(ctx)
			if err != nil {
				return taskIssueSpoolError(err)
			}
			defer spool.Close()
			if !spool.CanAppend(item.size) {
				return ErrMetadataWorkBudget
			}
			data, id := "data", any(item.id)
			if store.dialect == "sqlite" {
				data = "CAST(data AS BLOB)"
				if item.physical != 0 {
					id = []byte(item.id)
				}
			}
			for offset := int64(0); offset < item.size; {
				wanted := min(int64(taskIssueChunkBytes), item.size-offset)
				var chunk []byte
				if err := tx.QueryRowContext(ctx, `SELECT SUBSTR(`+data+`,?,?) FROM issue_records WHERE workspace_key=? AND id=?`, offset+1, wanted, workspace, id).Scan(&chunk); err != nil {
					return err
				}
				if int64(len(chunk)) != wanted {
					return io.ErrUnexpectedEOF
				}
				if _, err := spool.Write(chunk); err != nil {
					return taskIssueSpoolError(err)
				}
				offset += wanted
			}
			return r.rawIssueHeader(ctx, spool, item.size, retain)
		}(); err != nil {
			return err
		}
		start++
	}
	if !borrowed {
		return tx.Rollback()
	}
	return nil
}

func (r *ApplicationTaskContextRead) rawIssueBatch(ctx context.Context, tx *sqlTx, workspace string, headers []taskIssuePhysicalHeader, size int64, retain bool) error {
	if len(headers) == 0 || len(headers) > taskIssueBatchRows || size < 0 || size > taskIssueBatchBytes {
		return ErrMetadataRecordQuery
	}
	// Hold raw rows and driver copies until the shared parser finishes. Close
	// SQL first so parser authority/admission never waits on an occupied cursor.
	_, release, err := r.owner.store.tryAdmitAdditionalMetadataWork(ctx, int(size)*3+len(headers)*512+64<<10)
	if err != nil {
		return err
	}
	defer release()
	queries, args := make([]string, 0, len(headers)), make([]any, 0, len(headers)*3)
	for index, header := range headers {
		id := any(header.id)
		if r.owner.store.dialect == "sqlite" && header.physical != 0 {
			id = []byte(header.id)
		}
		queries = append(queries, `SELECT `+strconv.Itoa(index)+` AS ordinal,CASE WHEN `+r.owner.byteLength("data")+`<=? THEN data ELSE NULL END AS data FROM issue_records WHERE workspace_key=? AND id=?`)
		args = append(args, header.size, workspace, id)
	}
	rows, err := tx.QueryContext(ctx, strings.Join(queries, " UNION ALL ")+` ORDER BY ordinal`, args...)
	if err != nil {
		return err
	}
	raw := make([][]byte, 0, len(headers))
	for rows.Next() {
		var ordinal int
		var body []byte
		if err := rows.Scan(&ordinal, &body); err != nil {
			rows.Close()
			return err
		}
		if ordinal != len(raw) || ordinal >= len(headers) || int64(len(body)) != headers[ordinal].size {
			rows.Close()
			return io.ErrUnexpectedEOF
		}
		raw = append(raw, body)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if len(raw) != len(headers) {
		return io.ErrUnexpectedEOF
	}
	for index, body := range raw {
		if err := r.rawIssueHeader(ctx, bytes.NewReader(body), headers[index].size, retain); err != nil {
			return err
		}
	}
	return nil
}

func (r *ApplicationTaskContextRead) rawIssueHeader(ctx context.Context, input io.ReaderAt, size int64, retain bool) error {
	part := metadataCollectionRange{size: size}
	parser := taskIssueJSON{ctx: ctx, input: input, owner: r.owner}
	if err := parser.validate(part, reflect.TypeFor[domain.Issue](), 0); err != nil {
		return err
	}
	if !retain {
		return nil
	}
	if err := r.owner.reserve(ctx, uint64(reflect.TypeFor[domain.Issue]().Size())*2+4096); err != nil {
		return err
	}
	var issue domain.Issue
	if err := parser.project(part, reflect.ValueOf(&issue).Elem(), 0); err != nil {
		return err
	}
	r.Data.Issues = append(r.Data.Issues, issue)
	return nil
}

func taskContextSelectedKey(key *domain.APIKey) bool {
	return key.TeamRestriction == "selected" || key.TeamRestriction == "" && len(key.TeamIDs) > 0
}
