package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func (s *server) registerScaleRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/resource-windows/members", s.scaleMembers)
	mux.HandleFunc("GET /api/resource-windows/trash", s.scaleTrash)
	mux.HandleFunc("GET /api/documents/{id}/history/{revisionId}", s.scaleRevision)
}

func scaleSyncRequest(r *http.Request) bool {
	return r.URL.Query().Get("surface") == "resource-window" && syncReadRequest(r)
}

func scaleReadRequest(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if r.URL.Path == "/api/resource-windows/members" || r.URL.Path == "/api/resource-windows/trash" {
		return true
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	return len(parts) >= 3 && parts[0] == "api" && parts[1] == "documents" &&
		(len(parts) == 3 && r.URL.Query().Get("history") == "summary" || len(parts) == 4 && parts[3] == "history" && r.URL.Query().Get("projection") == "summary" || len(parts) == 5 && parts[3] == "history")
}

func (s *server) resourceReadsScaleMetadata(w http.ResponseWriter, r *http.Request, kind string) (domain.Bootstrap, string, store.AccessContext, bool) {
	access, ok := s.syncAccess(w, r)
	if !ok {
		return domain.Bootstrap{}, "", access, false
	}
	if kind == "trash" && s.store.BoundedMetadataEnabled() {
		// TrashWindowPage reads its own revision and needs only the viewer policy.
		return access.IssueRolePolicy(), "", access, true
	}
	userID := authUser(r).ID
	if s.authDisabled {
		userID = ""
	}
	if userID != "" && r.URL.Path == "/api/resource-windows/members" && s.store.BoundedMetadataEnabled() {
		kind = "people"
	} else if kind == "people" {
		writeSyncError(w, store.ErrMetadataRecordQuery)
		return domain.Bootstrap{}, "", access, false
	}
	data, revision, err := s.store.ResourceWindowMetadata(r.Context(), workspaceKey(r), userID, documentRecordCredential(r), kind)
	if deferAuthorizationRetry(r, err) {
		return domain.Bootstrap{}, "", access, false
	}
	if err != nil {
		if errors.Is(err, store.ErrMetadataPageBudget) {
			if kind == "core" {
				s.writeSyncFallbackManifest(w, r, "manifest_budget")
			} else {
				writeSyncWindowUnavailable(w, "page_budget")
			}
		} else {
			writeSyncError(w, err)
		}
		return domain.Bootstrap{}, "", access, false
	}
	if r.Context().Value(installedReadKey{}) != nil && data.Workspace.ID != access.WorkspaceID {
		writeSyncError(w, store.ErrAuthForbidden)
		return domain.Bootstrap{}, "", access, false
	}
	if !s.authDisabled {
		store.OmitAdminPrivateTeamsFromDirectory(&data)
	}
	filterBootstrapForAPIKey(&data, r)
	if s.authDisabled {
		materializeDevelopmentMembers(&data)
	}
	sanitizeBootstrap(&data)
	s.applyCalendarAway(r.Context(), &data)
	if kind == "trash" {
		for index := range data.Trash {
			var payload map[string]json.RawMessage
			if json.Unmarshal(data.Trash[index].Payload, &payload) == nil && payload != nil {
				delete(payload, "issue")
				delete(payload, "inheritedTeamIds")
				payload["deletedAt"], _ = json.Marshal(data.Trash[index].DeletedAt)
				data.Trash[index].Payload, _ = json.Marshal(payload)
			}
		}
	}
	return data, revision, access, true
}

func resourceWindowUnavailable() string {
	if !store.RecordCursorReady() {
		return "cursor_key_unavailable"
	}
	return ""
}

func (s *server) resourceReadsScaleManifest(w http.ResponseWriter, r *http.Request) bool {
	if !scaleSyncRequest(r) {
		return false
	}
	if cause := resourceWindowUnavailable(); cause != "" {
		s.writeSyncFallbackManifest(w, r, cause)
		return true
	}
	// This conservative adapter fixes H0 before reading any directory. Until
	// every collection has journal deltas, a changed head requests a new set
	// of bounded windows instead of claiming an incomplete transaction applied.
	head, err := s.store.WorkspaceChangeHead(r.Context(), workspaceKey(r))
	if err != nil {
		writeSyncError(w, err)
		return true
	}
	data, revision, access, ok := s.resourceReadsScaleMetadata(w, r, "core")
	if !ok {
		return true
	}
	// These rows have already served the projection. The manifest carries
	// their revisions; the directories serialize the rows on demand.
	data.Documents, data.Projects, data.Initiatives, data.Cycles = nil, nil, nil, nil
	data.Users, data.Members, data.TeamMembers, data.DepartedMembers, data.Invitations = nil, nil, nil, nil, nil
	raw, _ := json.Marshal(data)
	var core map[string]json.RawMessage
	_ = json.Unmarshal(raw, &core)
	for field, value := range core {
		if string(value) == "null" {
			delete(core, field)
		}
	}
	collections := map[string]any{}
	for _, kind := range []string{"documents", "projects", "initiatives", "cycles", "users", "members", "teamMembers", "departedMembers", "invitations", "trash"} {
		delete(core, kind)
		collections[kind] = map[string]any{"revision": revision, "complete": false}
	}
	if !s.validateResourceWindowAccess(w, r, access) {
		return true
	}
	result := map[string]any{"schema": 2, "workspaceId": data.Workspace.ID, "viewerId": data.Viewer.ID, "authzEpoch": access.AuthzEpoch, "head": strconv.FormatInt(head, 10), "capabilities": []string{"resource-windows"}, "core": core, "collections": collections}
	encoded, _ := json.Marshal(result)
	if len(encoded)+1 > store.MetadataRecordPageMaxBytes {
		s.writeSyncFallbackManifest(w, r, "manifest_budget")
		return true
	}
	s.writeSyncJSON(w, r, result, store.MetadataRecordPageMaxBytes)
	return true
}

func scaleNodes(data domain.Bootstrap, kind string) ([]any, error) {
	value := reflect.ValueOf(data)
	typ := value.Type()
	for i := range value.NumField() {
		if strings.Split(typ.Field(i).Tag.Get("json"), ",")[0] != kind || value.Field(i).Kind() != reflect.Slice {
			continue
		}
		items := value.Field(i)
		result := make([]any, items.Len())
		for j := range items.Len() {
			result[j] = items.Index(j).Interface()
		}
		return result, nil
	}
	return nil, store.ErrMetadataRecordQuery
}

func (s *server) scalePage(w http.ResponseWriter, r *http.Request, kind string) {
	if cause := resourceWindowUnavailable(); cause != "" {
		writeSyncWindowUnavailable(w, cause)
		return
	}
	data, revision, access, ok := s.resourceReadsScaleMetadata(w, r, kind)
	if !ok {
		return
	}
	if read, pinned := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt); pinned {
		id, epoch := read.Authority()
		if id != access.WorkspaceID || id != data.Workspace.ID || epoch != access.AuthzEpoch {
			// Match the installed window's credential check before retrying a policy change.
			if err := s.validateReadCredential(r); err != nil {
				writeSyncError(w, err)
				return
			}
			if !deferAuthorizationRetry(r, store.ErrResourceAccessChanged) {
				writeSyncError(w, store.ErrAuthForbidden)
			}
			return
		}
	}
	q := store.PageRequest{Kind: kind, Cursor: r.URL.Query().Get("cursor"), Filter: r.URL.Query().Get("q"), Limit: maxPageSize, MaxBytes: store.MetadataRecordPageMaxBytes}
	var err error
	q.Limit, err = syncPageNumber(r.URL.Query().Get("limit"), maxPageSize, 1, maxPageSize)
	if err != nil || len(q.Filter) > 4096 {
		writeSyncError(w, store.ErrMetadataRecordQuery)
		return
	}
	q.MaxBytes, err = syncPageNumber(r.URL.Query().Get("maxBytes"), store.MetadataRecordPageMaxBytes, 8<<10, store.MetadataRecordPageMaxBytes)
	if err != nil || r.URL.Query().Get("filter") != "" || r.URL.Query().Get("order") != "" {
		writeSyncError(w, store.ErrMetadataRecordQuery)
		return
	}
	if kind == "trash" && s.store.BoundedMetadataEnabled() {
		ctx, release := beginIndependentMetadataOutputReads(r.Context())
		defer release()
		page, err := s.store.TrashWindowPage(ctx, access, q, s.authDisabled)
		if deferAuthorizationRetry(r, err) {
			return
		}
		if errors.Is(err, store.ErrMetadataPageBudget) {
			writeSyncWindowUnavailable(w, "page_budget")
		} else if err != nil {
			writeSyncError(w, err)
		} else if s.validateResourceWindowAccess(w, r, access, release) {
			s.writeSyncJSON(w, r, page, q.MaxBytes)
		}
		return
	}
	start, err := store.ResourceWindowCursor(access, q, revision)
	if err != nil {
		writeSyncError(w, err)
		return
	}
	if kind == "users" {
		store.MarkSuspendedMembersInactive(&data)
	}
	nodes, err := scaleNodes(data, kind)
	if err != nil || start > len(nodes) {
		writeSyncError(w, store.ErrMetadataCursor)
		return
	}
	page := store.RecordPage{Items: []store.MetadataRecord{}, Revision: revision, AuthzEpoch: access.AuthzEpoch}
	budget := q.MaxBytes - 4096
	remaining, index := budget, start
	for index < len(nodes) {
		node := nodes[index]
		raw, _ := json.Marshal(node)
		var identity struct {
			ID     string      `json:"id"`
			UserID string      `json:"userId"`
			TeamID string      `json:"teamId"`
			User   domain.User `json:"user"`
		}
		_ = json.Unmarshal(raw, &identity)
		id := identity.ID
		if kind == "members" || kind == "departedMembers" {
			id = identity.User.ID
		}
		if kind == "teamMembers" {
			id = identity.TeamID + ":" + identity.UserID
		}
		if q.Filter != "" && (kind == "users" || kind == "members") {
			user := identity.User
			if kind == "users" {
				_ = json.Unmarshal(raw, &user)
			}
			if !strings.Contains(strings.ToLower(user.Name+" "+user.DisplayName+" "+user.Username+" "+user.Email), strings.ToLower(strings.TrimSpace(q.Filter))) {
				index++
				continue
			}
		}
		item := store.MetadataRecord{Key: store.RecordKey{Kind: kind, ID: id}, Version: revision, Data: raw}
		encoded, _ := json.Marshal(item)
		if len(page.Items) == q.Limit || len(encoded)+1 > remaining && len(page.Items) > 0 {
			break
		}
		if len(encoded)+1 > remaining {
			writeSyncWindowUnavailable(w, "page_budget")
			return
		}
		page.Items = append(page.Items, item)
		remaining -= len(encoded) + 1
		index++
	}
	if kind == "projects" && !s.authDisabled {
		// Repack the contiguous candidates from the full budget. A larger
		// count can move the last record to the next page.
		projects := data.Projects[start:index]
		if err := s.store.CountProjectPage(r.Context(), access, projects); err != nil {
			writeSyncError(w, err)
			return
		}
		remaining = budget
		for i, project := range projects {
			raw, err := json.Marshal(project)
			if err != nil {
				writeSyncError(w, err)
				return
			}
			page.Items[i].Data = raw
			encoded, err := json.Marshal(page.Items[i])
			if err != nil {
				writeSyncError(w, err)
				return
			}
			if len(encoded)+1 > remaining {
				if i == 0 {
					writeSyncWindowUnavailable(w, "page_budget")
					return
				}
				page.Items, index = page.Items[:i], start+i
				break
			}
			remaining -= len(encoded) + 1
		}
	}
	page.HasMore = index < len(nodes)
	if page.HasMore {
		page.Next, err = store.SealResourceWindowCursor(access, q, revision, index)
		if err != nil {
			writeSyncError(w, err)
			return
		}
	}
	if s.validateResourceWindowAccess(w, r, access) {
		s.writeSyncJSON(w, r, page, q.MaxBytes)
	}
}

func (s *server) validateResourceWindowAccess(w http.ResponseWriter, r *http.Request, access store.AccessContext, beforeRetry ...func()) bool {
	if r.Context().Value(issueReadSnapshotKey{}) != nil && (r.URL.Path == "/api/resource-windows/trash" ||
		r.Pattern == "GET /api/documents/{id}/history" || r.Pattern == "GET /api/documents/{id}/history/{revisionId}") {
		return s.validateIssueRead(w, r, append(beforeRetry, nil)[0])
	}
	if err := s.validateReadCredential(r); err != nil {
		writeSyncError(w, err)
		return false
	}
	if err := s.store.ValidateAccess(r.Context(), access); err != nil {
		if !errors.Is(err, store.ErrAuthForbidden) || !deferAuthorizationRetry(r, store.ErrResourceAccessChanged) {
			writeSyncError(w, err)
		}
		return false
	}
	return true
}

func (s *server) scaleRecords(w http.ResponseWriter, r *http.Request) bool {
	if !scaleSyncRequest(r) {
		return false
	}
	s.scalePage(w, r, r.URL.Query().Get("kind"))
	return true
}

func (s *server) scaleMembers(w http.ResponseWriter, r *http.Request) {
	kind := r.URL.Query().Get("collection")
	if kind == "" {
		kind = "members"
	}
	if !slices.Contains([]string{"users", "members", "teamMembers", "departedMembers", "invitations"}, kind) {
		writeSyncError(w, store.ErrMetadataRecordQuery)
		return
	}
	s.scalePage(w, r, kind)
}

func (s *server) scaleDocumentMetadata(w http.ResponseWriter, r *http.Request, ref string, trashOnly bool) (domain.Bootstrap, domain.Document, *domain.TrashEntry, func(), bool) {
	userID := authUser(r).ID
	if s.authDisabled {
		userID = ""
	}
	closeRead := func() {}
	var data domain.Bootstrap
	var err error
	var read *store.DocumentRead
	defer func() { read.Close() }()
	if s.store.BoundedMetadataEnabled() {
		request := store.DocumentReadRequest{Ref: ref, Trash: true, TrashOnly: trashOnly, Suffix: true, ReadOnly: true}
		if r.Context().Value(issueReadSnapshotKey{}) != nil && r.Pattern == "GET /api/documents/{id}/history/{revisionId}" {
			request.AuthorizationOnly = true
			read, err = s.beginDocumentDetailRead(r, request)
			if err == nil && len(read.Data.Documents) == 1 {
				read.Data.Documents[0].Revisions, err = read.SelectBrowserRevision(r.Context(), ref, r.PathValue("revisionId"))
				if err != nil {
					read.Close()
				}
			}
			if s.retryBrowserRead(w, r, err, nil) {
				return data, domain.Document{}, nil, closeRead, false
			}
		} else {
			read, err = s.store.BeginDocumentRead(r.Context(), workspaceKey(r), userID, documentRecordCredential(r), request)
		}
		if err == nil {
			data = read.Data
		}
	} else {
		collections := []string{"trash"}
		if !trashOnly {
			collections = append(collections, "documents", "projects")
		}
		data, err = s.store.SelectedDocumentMetadata(r.Context(), workspaceKey(r), userID, documentRecordCredential(r), collections, func(source domain.Bootstrap) (store.MetadataRecordScope, bool) {
			scope := store.MetadataRecordScope{Fields: documentRecordReadFields}
			if !trashOnly {
				if doc, err := scaleDocumentByRef(&source, ref); err == nil {
					scope.Read = append(scope.Read, store.RecordKey{Kind: "documents", ID: doc.ID})
					for _, project := range source.Projects {
						if slices.Contains(doc.ProjectIDs, project.ID) || slices.ContainsFunc(project.Resources, func(item domain.ProjectResource) bool { return item.ID == doc.ID }) {
							scope.Read = append(scope.Read, store.RecordKey{Kind: "projects", ID: project.ID})
						}
					}
				}
			}
			exact := slices.ContainsFunc(source.Trash, func(entry domain.TrashEntry) bool {
				return entry.ResourceType == "document" && (entry.ResourceID == ref || entry.ID == ref)
			})
			for _, entry := range source.Trash {
				if entry.ResourceType != "document" {
					continue
				}
				match := entry.ResourceID == ref || entry.ID == ref
				if !match && !exact {
					var header struct {
						ID, SlugID      string
						PreviousSlugIDs []string
					}
					if json.Unmarshal(entry.Payload, &header) == nil {
						match = header.ID == ref || header.SlugID == ref || slices.Contains(header.PreviousSlugIDs, ref) || scaleSameDocumentSuffix(header.SlugID, ref)
					}
				}
				if match {
					scope.Read = append(scope.Read, store.RecordKey{Kind: "trash", ID: entry.ID})
				}
			}
			return scope, true
		})
	}
	if err != nil {
		writeSyncError(w, err)
		return data, domain.Document{}, nil, closeRead, false
	}
	filterBootstrapForAPIKey(&data, r)
	doc, entry, ok := s.selectScaleDocument(w, r, data, ref, trashOnly)
	if ok && read != nil {
		if err := read.ProjectWindowLinks(r.Context(), &doc); err != nil {
			writeSyncError(w, err)
			return data, domain.Document{}, nil, closeRead, false
		}
		closeRead, read = read.Close, nil
	}
	return data, doc, entry, closeRead, ok
}

func (s *server) selectScaleDocument(w http.ResponseWriter, r *http.Request, data domain.Bootstrap, ref string, trashOnly bool) (domain.Document, *domain.TrashEntry, bool) {
	if doc, err := scaleDocumentByRef(&data, ref); !trashOnly && err == nil && s.projectedDocumentVisible(data, *doc) {
		return *doc, nil, true
	}
	var batch *documentRoleBatch
	if len(data.Trash) > 1 {
		batch = &documentRoleBatch{}
	}
	policy := deletedDocumentPolicies(data)
	for _, entry := range data.Trash {
		var doc domain.Document
		if json.Unmarshal(entry.Payload, &doc) != nil {
			continue
		}
		doc.ProjectedRole = entry.ProjectedDocumentRole
		if s.resolveDocumentRole(r.Context(), data, policy(doc), batch) != "none" {
			at := entry.DeletedAt
			doc.DeletedAt = &at
			return doc, &entry, true
		}
	}
	writeError(w, http.StatusNotFound, "document not found")
	return domain.Document{}, nil, false
}

func scaleSameDocumentSuffix(slug, ref string) bool {
	suffix := domain.SlugSuffix(ref)
	return suffix != "" && suffix == domain.SlugSuffix(slug)
}

func scaleDocumentByRef(data *domain.Bootstrap, ref string) (*domain.Document, error) {
	if document, err := documentByID(data, ref); err == nil {
		return document, nil
	}
	for index := range data.Documents {
		if scaleSameDocumentSuffix(data.Documents[index].SlugID, ref) {
			return &data.Documents[index], nil
		}
	}
	return nil, errNotFound
}

type scaleRevisionHeader struct {
	domain.DocumentRevision
	Content     string `json:"content,omitempty"`
	BodyOmitted bool   `json:"_bodyOmitted"`
	Current     bool   `json:"_current"`
}

func scaleRevisionHeaders(doc domain.Document) []scaleRevisionHeader {
	result := make([]scaleRevisionHeader, len(doc.Revisions))
	for index, revision := range doc.Revisions {
		current := index == 0 && revision.Title == doc.Title && revision.Content == doc.Content && len(revision.Offloaded) == 0
		revision.Content, revision.ContentState, revision.ContentData, revision.Offloaded = "", "", nil, nil
		result[index] = scaleRevisionHeader{DocumentRevision: revision, BodyOmitted: true, Current: current}
	}
	return result
}

type scaleDocumentSummary struct {
	domain.Document
	Revisions []scaleRevisionHeader `json:"revisions"`
}

type scaleDocumentSnapshot struct {
	scaleDocumentSummary
	RecordRevision    string `json:"recordRevision,omitempty"`
	AuthzEpoch        string `json:"authzEpoch,omitempty"`
	CheckpointReceipt string `json:"checkpointReceipt,omitempty"`
}

func scaleDocumentJSON(doc domain.Document) scaleDocumentSummary {
	headers := scaleRevisionHeaders(doc)
	doc.Revisions = nil
	return scaleDocumentSummary{Document: doc, Revisions: headers}
}

func (s *server) scaleDocumentResult(r *http.Request, doc domain.Document) any {
	if r.URL.Query().Get("history") == "summary" {
		return scaleDocumentJSON(doc)
	}
	return s.withDocumentVersions(r, doc)
}

func (s *server) scaleDocumentRead(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Query().Get("history") != "summary" {
		return false
	}
	_, signed := requestedFileURLLifetime(r)
	wire := !signed && s.store.DocumentCheckpointRecoveryEnabled()
	editor := documentEditorSnapshot(r)
	snapshot, _ := r.Context().Value(issueReadSnapshotKey{}).(*issueReadAttempt)
	for attempt := range 3 {
		read, err := s.documentDetailRead(r, true, wire)
		if err != nil {
			writeSyncError(w, err)
			return true
		}
		data := read.Data
		filterBootstrapForAPIKey(&data, r)
		doc, entry, ok := s.selectScaleDocument(w, r, data, r.PathValue("id"), false)
		if !ok {
			read.Close()
			return true
		}
		if !s.finishDocumentSnapshot(w, r, read) {
			read.Close()
			return true
		}
		read.ReleaseDetailSource()
		if read.WireSummary && entry == nil {
			key := documentSnapshotKey{read.Data.Workspace.URLKey, doc.ID, "", doc.Version, doc.ContentVersion}
			var body documentSnapshot
			var receipt string
			var packed *store.RecordSpool
			var err error
			release := func() {}
			if !editor {
				packed, body.currentRevision, err = s.store.SpoolPackedDocumentSummary(r.Context(), key.workspace, key.id, key.version, key.contentVersion)
				if errors.Is(err, store.ErrRecordSpoolBudget) {
					err = nil
				}
			}
			if err == nil && packed == nil {
				body, receipt, release, err = s.readDocumentWireBody(r, key)
			}
			if err != nil {
				read.Close()
				if errors.Is(err, store.ErrDocumentCheckpointConflict) {
					// The snapshot has ended. A newer body must come with
					// a newly authorized header and document selection.
					if snapshot != nil {
						if s.retryIssueRead(w, r.Context(), snapshot) {
							return true
						}
					} else if attempt < 2 {
						continue
					}
					err = store.ErrDatabaseWriteBusy
				}
				writeSyncError(w, err)
				return true
			}
			if err := s.validateDocumentDetailDelivery(r, read); err != nil {
				read.Close()
				release()
				if packed != nil {
					packed.Close()
				}
				if errors.Is(err, store.ErrResourceAccessChanged) && attempt < 2 {
					if snapshot != nil {
						if s.retryIssueRead(w, r.Context(), snapshot) {
							return true
						}
					} else {
						continue
					}
				}
				writeSyncError(w, err)
				return true
			}
			defer read.Close()
			defer release()
			if packed != nil {
				defer packed.Close()
			}
			revision, epoch := "", ""
			if editor {
				revision, epoch = read.WorkspaceRevision(), read.AuthzEpoch()
			}
			writeDocumentWireSummary(w, r, doc, body, packed, revision, epoch, receipt)
			return true
		}
		defer read.Close()
		if err := s.validateDocumentDetailDelivery(r, read); err != nil {
			writeSyncError(w, err)
			return true
		}
		result := scaleDocumentSnapshot{scaleDocumentSummary: scaleDocumentJSON(doc)}
		if entry == nil && editor && read.AuthzEpoch() != "" {
			result.RecordRevision, result.AuthzEpoch = read.WorkspaceRevision(), read.AuthzEpoch()
			w.Header().Set("Cache-Control", "private, no-store")
		}
		writeJSON(w, http.StatusOK, result)
		return true
	}
	return true
}

func (s *server) readDocumentWireBody(r *http.Request, key documentSnapshotKey) (documentSnapshot, string, func(), error) {
	ctx := r.Context()
	if documentEditorSnapshot(r) && s.store.DocumentCheckpointRecoveryEnabled() {
		return s.documentCheckpointWireBody(ctx, key)
	}
	body, release, cached := s.documentSnapshots.get(key)
	if cached {
		return body, "", release, nil
	}
	body, release, err := s.loadDocumentSnapshot(ctx, key, false)
	if err == nil {
		s.cacheDocumentSnapshot(ctx, key, body)
	}
	return body, "", release, err
}

func writeDocumentWireSummary(w http.ResponseWriter, r *http.Request, doc domain.Document, body documentSnapshot, packed *store.RecordSpool, revision, epoch, receipt string) {
	if !body.editedAt.IsZero() && body.editedAt.UnixMilli() >= doc.UpdatedAt.UnixMilli() {
		doc.MarkUpdated(body.editor, body.editedAt)
	}
	summary := scaleDocumentJSON(doc)
	if len(summary.Revisions) > 0 {
		summary.Revisions[0].Current = body.currentRevision
	}
	header, err := json.Marshal(struct {
		scaleDocumentSnapshot
		Content string `json:"content,omitempty"`
	}{scaleDocumentSnapshot: scaleDocumentSnapshot{
		scaleDocumentSummary: summary, RecordRevision: revision, AuthzEpoch: epoch, CheckpointReceipt: receipt,
	}})
	if err != nil {
		writeSyncError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(http.StatusOK)
	out := bufio.NewWriterSize(w, 64<<10)
	out.Write(header[:len(header)-1])
	if packed != nil {
		out.WriteByte(',')
		if _, err := io.CopyBuffer(out, packed, make([]byte, 64<<10)); err != nil {
			panic(http.ErrAbortHandler)
		}
		out.WriteByte('\n')
		if err := out.Flush(); err != nil {
			panic(http.ErrAbortHandler)
		}
		return
	}
	out.WriteString(`,"content":`)
	if err := encodeHydratedString(r.Context(), out, body.content); err != nil {
		panic(http.ErrAbortHandler)
	}
	if body.state != "" {
		out.WriteString(`,"contentState":`)
		if err := encodeHydratedString(r.Context(), out, body.state); err != nil {
			panic(http.ErrAbortHandler)
		}
	}
	if body.data != "" && body.data != "null" && body.data != "{}" {
		out.WriteString(`,"contentData":`)
		if _, err := out.WriteString(body.data); err != nil {
			panic(http.ErrAbortHandler)
		}
	}
	out.WriteString("}\n")
	if err := out.Flush(); err != nil {
		panic(http.ErrAbortHandler)
	}
}

func (s *server) scaleTrash(w http.ResponseWriter, r *http.Request) {
	ref := r.URL.Query().Get("resourceId")
	if ref == "" {
		s.scalePage(w, r, "trash")
		return
	}
	access, allowed := s.syncAccess(w, r)
	if !allowed {
		return
	}
	_, doc, entry, closeRead, ok := s.scaleDocumentMetadata(w, r, ref, true)
	defer closeRead()
	if !ok {
		return
	}
	raw, _ := json.Marshal(scaleDocumentJSON(doc))
	entry.Payload, entry.Links = raw, nil
	if s.validateResourceWindowAccess(w, r, access) {
		writeJSON(w, http.StatusOK, entry)
	}
}

func (s *server) scaleHistory(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Query().Get("projection") != "summary" {
		return false
	}
	key := documentRecordCredential(r)
	access, err := s.store.ResolveAccess(r.Context(), workspaceKey(r), authUser(r).ID, key)
	if err != nil {
		if !writeAuthorizationReadFailure(w, r, err) {
			writeSyncError(w, err)
		}
		return true
	}
	ref := r.PathValue("id")
	var doc domain.Document
	var read *store.DocumentRead
	if s.store.BoundedMetadataEnabled() {
		userID := authUser(r).ID
		if s.authDisabled {
			userID = ""
		}
		request := store.DocumentReadRequest{Ref: ref, Trash: true, Suffix: true, ReadOnly: true, AuthorizationOnly: true}
		pinned := r.Context().Value(issueReadSnapshotKey{}) != nil
		if pinned {
			read, err = s.beginDocumentDetailRead(r, request)
			if s.retryBrowserRead(w, r, err, nil) {
				return true
			}
		} else {
			read, err = s.store.BeginDocumentRead(r.Context(), workspaceKey(r), userID, key, request)
		}
		if err != nil {
			if !writeAuthorizationReadFailure(w, r, err) {
				writeSyncError(w, err)
			}
			return true
		}
		defer read.Close()
		data := read.Data
		filterBootstrapForAPIKey(&data, r)
		selected, entry, ok := s.selectScaleDocument(w, r, data, ref, false)
		if !ok {
			return true
		}
		if entry == nil && (pinned || read.InstalledSource()) {
			start, limit := pageRequest(r)
			page, total, current, err := read.LoadRevisionSummaryPage(r.Context(), ref, start, limit)
			if s.retryBrowserRead(w, r, err, read.Close) {
				return true
			}
			if err != nil {
				writeDocumentHistoryFailure(w, r, "history_page", err)
				return true
			}
			headers := make([]scaleRevisionHeader, len(page))
			for index, item := range page {
				headers[index] = scaleRevisionHeader{DocumentRevision: item, BodyOmitted: true, Current: index == 0 && current}
			}
			if s.validateResourceWindowAccess(w, r, access, read.Close) {
				writeSelectedPage(w, headers, min(start, total)+len(page), total)
			}
			return true
		}
		if entry == nil {
			// A source that is behind supplied only the header, without versions.
			read.Close()
			_, current, _, closeRead, ok := s.scaleDocumentMetadata(w, r, ref, false)
			defer closeRead()
			if !ok {
				return true
			}
			selected = current
		}
		doc = selected
	} else {
		_, selected, _, closeRead, ok := s.scaleDocumentMetadata(w, r, ref, false)
		defer closeRead()
		if !ok {
			return true
		}
		doc = selected
	}
	total := len(doc.Revisions)
	start, end := pageBounds(r, total)
	doc.Revisions = doc.Revisions[start:end]
	headers := scaleRevisionHeaders(doc)
	if start > 0 && len(headers) > 0 {
		headers[0].Current = false
	}
	if s.validateResourceWindowAccess(w, r, access, read.Close) {
		writeSelectedPage(w, headers, end, total)
	}
	return true
}

func (s *server) scaleRevision(w http.ResponseWriter, r *http.Request) {
	access, allowed := s.syncAccess(w, r)
	if !allowed {
		return
	}
	data, doc, _, closeRead, ok := s.scaleDocumentMetadata(w, r, r.PathValue("id"), false)
	defer closeRead()
	if !ok {
		return
	}
	index := slices.IndexFunc(doc.Revisions, func(revision domain.DocumentRevision) bool { return revision.ID == r.PathValue("revisionId") })
	if index < 0 {
		writeError(w, http.StatusNotFound, "version not found")
		return
	}
	revisions := []domain.DocumentRevision{doc.Revisions[index]}
	if err := s.store.LoadDocumentRevisionBodies(r.Context(), data.Workspace.URLKey, revisions); err != nil {
		writeError(w, http.StatusServiceUnavailable, "document history is temporarily unavailable")
		return
	}
	if s.validateResourceWindowAccess(w, r, access, closeRead) {
		writeJSON(w, http.StatusOK, revisions[0])
	}
}

func (s *server) scaleBatch(w http.ResponseWriter, r *http.Request, keys []store.RecordKey, projection string) bool {
	if !scaleSyncRequest(r) {
		return false
	}
	if len(keys) > 50 || projection != "detail" {
		writeSyncError(w, store.ErrMetadataRecordQuery)
		return true
	}
	access, ok := s.syncAccess(w, r)
	if !ok {
		return true
	}
	batch := store.RecordBatch{Items: []store.MetadataRecord{}, AuthzEpoch: access.AuthzEpoch}
	revision, err := s.store.ResourceWindowRevision(r.Context(), workspaceKey(r))
	if err != nil {
		writeSyncError(w, err)
		return true
	}
	var window *store.DocumentRead
	if len(keys) > 1 && s.store.BoundedMetadataEnabled() && !s.authDisabled {
		window, err = s.store.BeginDocumentRead(r.Context(), workspaceKey(r), authUser(r).ID, documentRecordCredential(r), store.DocumentReadRequest{Window: keys})
		if err == nil {
			filterBootstrapForAPIKey(&window.Data, r)
		}
	}
	remaining := store.MetadataRecordPageMaxBytes - 4096
	for _, key := range keys {
		if key.Kind != "documents" {
			writeSyncError(w, store.ErrMetadataRecordQuery)
			return true
		}
		var doc domain.Document
		var found bool
		closeRead := func() {}
		if window != nil {
			doc, found = window.WindowDocument(key.ID)
			found = found && s.projectedDocumentVisible(window.Data, doc)
		} else {
			recorder := &httptest.ResponseRecorder{}
			// A declined window can retry individually. An access denial is final.
			if !errors.Is(err, store.ErrAuthForbidden) {
				probe := *r
				probe.SetPathValue("id", key.ID)
				_, doc, _, closeRead, found = s.scaleDocumentMetadata(recorder, &probe, key.ID, false)
			}
			if !found && recorder.Code != http.StatusNotFound {
				closeRead()
				if s.validateResourceWindowAccess(w, r, access) {
					writeSyncError(w, errors.New("record read unavailable"))
				}
				return true
			}
		}
		item := store.MetadataRecord{Key: key, Missing: !found || doc.DeletedAt != nil}
		if !item.Missing {
			item.Version = revision
			item.Data, _ = json.Marshal(scaleDocumentJSON(doc))
			encoded, _ := json.Marshal(item)
			if len(encoded)+1 > remaining {
				item.Data, item.Omitted, item.Detail = nil, true, &item.Key
			}
		}
		closeRead()
		encoded, _ := json.Marshal(item)
		remaining -= len(encoded) + 1
		batch.Items = append(batch.Items, item)
	}
	window.Close()
	current, err := s.store.ResourceWindowRevision(r.Context(), workspaceKey(r))
	if !s.validateResourceWindowAccess(w, r, access) {
		return true
	}
	if err != nil || current != revision {
		writeSyncError(w, store.ErrMetadataCursor)
		return true
	}
	s.writeSyncJSON(w, r, batch, store.MetadataRecordPageMaxBytes)
	return true
}

func (s *server) resourceReadsScaleChanges(w http.ResponseWriter, r *http.Request) bool {
	if s.localStoreChanges(w, r) {
		return true
	}
	if !scaleSyncRequest(r) {
		return false
	}
	access, ok := s.syncAccess(w, r)
	if !ok {
		return true
	}
	head, err := s.store.WorkspaceChangeHeadByID(r.Context(), access.WorkspaceID)
	if err != nil {
		writeSyncError(w, err)
		return true
	}
	after, err := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	if err != nil || after < 0 {
		writeSyncError(w, store.ErrMetadataCursor)
		return true
	}
	cursor := strconv.FormatInt(head, 10)
	page := struct {
		syncV2ChangesResponse
		ViewerSettingsChanged bool `json:"viewerSettingsChanged,omitempty"`
	}{syncV2ChangesResponse: syncV2ChangesResponse{Next: cursor, Head: cursor, AuthzEpoch: access.AuthzEpoch, Transactions: []syncV2Transaction{}, ResyncRequired: after != head}}
	if after < head && r.URL.Query().Get("settings") == "1" {
		onlySettings, own := s.store.WorkspaceSettingsChanges(r.Context(), access.WorkspaceID, access.PrincipalID, after, head)
		page.ResyncRequired, page.ViewerSettingsChanged = !onlySettings, own
	}
	// The pinned page rechecks live access after encoding and releasing its SQL reader.
	if pinnedSyncChanges(r.Context()) || s.validateResourceWindowAccess(w, r, access) {
		s.writeSyncJSON(w, r, page, store.MetadataRecordPageMaxBytes)
	}
	return true
}
