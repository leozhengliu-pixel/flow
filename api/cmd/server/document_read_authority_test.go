package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// documentReadAuthorityEnv runs the literal store with bounded metadata off
// (its probe turns it on) and sizes metadata memory from a fixed 1 GiB
// ceiling instead of the host's physical memory.
func documentReadAuthorityEnv(t *testing.T) {
	t.Helper()
	t.Setenv("FLOW_METADATA_MEMORY_BYTES", "1073741824")
	t.Cleanup(func() {
		documentListEncodedHook, documentReadPreparedHook = nil, nil
	})
}

// documentReadAuthorityCall is one response through the authorization
// middleware and the route's handler, with the SQL statements it ran, the
// metadata work it held when it answered and the bytes it allocated.
type documentReadAuthorityCall struct {
	code       int
	header     http.Header
	body       []byte
	statements int
	authority  int
	held       int
	allocated  uint64
}

type documentReadAuthorityWriter struct {
	*httptest.ResponseRecorder
	source *store.SQLiteStore
	held   int
}

func (w *documentReadAuthorityWriter) WriteHeader(code int) {
	w.held = max(w.held, w.source.MetadataWorkUsedForTesting())
	w.ResponseRecorder.WriteHeader(code)
}

func (w *documentReadAuthorityWriter) Write(raw []byte) (int, error) {
	w.held = max(w.held, w.source.MetadataWorkUsedForTesting())
	return w.ResponseRecorder.Write(raw)
}

func serveDocumentReadAuthority(t *testing.T, f policyDifferentialFixture, user domain.User, key *domain.APIKey, path string) documentReadAuthorityCall {
	t.Helper()
	service := &server{store: f.probe}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/documents", service.listDocuments)
	mux.HandleFunc("GET /api/documents/{id}", service.getDocument)
	mux.HandleFunc("GET /api/documents/{id}/comments", service.listDocumentComments)
	mux.HandleFunc("GET /api/documents/{id}/history", service.documentContentHistory)
	var call documentReadAuthorityCall
	r := f.literalRequest(user, key, nil)
	r.Method = http.MethodGet
	var err error
	if r.URL, err = url.Parse(path); err != nil {
		t.Fatal(err)
	}
	r.RequestURI = path
	r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(statement string) {
		call.statements++
		if strings.Contains(statement, "SUM(revision)") || strings.Contains(statement, "workspace_authz_epochs") {
			call.authority++
		}
	}))
	r, closeReads := beginRequestResourceReads(r)
	w := &documentReadAuthorityWriter{ResponseRecorder: httptest.NewRecorder(), source: f.probe}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if service.authorizeResourceRequest(w, r, f.data.Workspace.URLKey, user.ID) {
		mux.ServeHTTP(w, r)
	}
	closeReads()
	runtime.ReadMemStats(&after)
	if f.probe.MetadataWorkUsedForTesting() != 0 || f.probe.WorkspaceMetadataDecodes() != 0 {
		t.Fatalf("path=%s leaked metadata work or decoded complete metadata", path)
	}
	call.code, call.header, call.body, call.held = w.Code, w.Header(), w.Body.Bytes(), w.held
	call.allocated = after.TotalAlloc - before.TotalAlloc
	return call
}

func sameDocumentReadAuthorityResponse(a, b documentReadAuthorityCall) bool {
	return a.code == b.code && reflect.DeepEqual(a.header, b.header) && bytes.Equal(a.body, b.body)
}

func TestDocumentHistoryAuthorizationRefusal(t *testing.T) {
	documentReadAuthorityEnv(t)
	for _, repo := range scaleServerTestStores(t) {
		d := seedDocumentReadAuthority(t, repo, 0)
		viewer := d.principals[2].user
		workspace := d.data.Workspace.URLKey
		path := "/api/documents/" + d.granted + "/history"
		s := &server{store: d.probe}
		mux := http.NewServeMux()
		mux.HandleFunc("GET /api/documents/{id}/history", s.documentContentHistory)
		handler := requestLog(mux, resourceAuthorizationStage(s, mux, workspace, viewer))
		var logs bytes.Buffer
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
		t.Cleanup(func() { slog.SetDefault(previous) })

		// The selection cannot fit even without other requests holding work.
		restore := d.probe.SetMetadataWorkLimitForTesting(1 << 20)
		t.Cleanup(restore)
		read, err := d.probe.BeginDocumentRead(t.Context(), workspace, viewer.ID, nil, store.DocumentReadRequest{
			Ref: d.granted, ReadOnly: true, Trash: true, AuthorizationOnly: true, ProjectionFallback: true, SkipProjects: true,
		})
		if read != nil {
			read.Close()
		}
		if err != store.ErrMetadataWorkBudget {
			t.Fatalf("history selection error = %v, want the plain work budget error", err)
		}
		for _, projection := range []string{"", "&projection=summary"} {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path+"?limit=1&test=untrusted-query"+projection, nil)
			r.Header.Set("X-Workspace-Key", workspace)
			r.Header.Set("X-Request-ID", "untrusted-request-id")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "2" {
				t.Fatalf("history work refusal%s = %d, Retry-After %q", projection, w.Code, w.Header().Get("Retry-After"))
			}
			t.Logf("history work refusal%s: status=%d Retry-After=%s", projection, w.Code, w.Header().Get("Retry-After"))
		}
		restore()
		logged := logs.String()
		if strings.Count(logged, "phase=authorization cause=work_budget request_id=") != 2 ||
			strings.Contains(logged, "untrusted-") || strings.Contains(logged, d.granted) || strings.Contains(logged, workspace) {
			t.Fatal("history refusal did not emit sanitized authorization telemetry")
		}
		t.Log("both history refusals recorded phase=authorization cause=work_budget")

		allowed := resourceAuthorizationRequest(t, handler, workspace, http.MethodGet, path, "")
		denied := resourceAuthorizationRequest(t, handler, workspace, http.MethodGet, "/api/documents/"+d.private+"/history", "")
		if allowed.Code != http.StatusOK || denied.Code != http.StatusForbidden || denied.Header().Get("Retry-After") != "" {
			t.Fatalf("permitted and denied history = %d/%d, denial Retry-After %q", allowed.Code, denied.Code, denied.Header().Get("Retry-After"))
		}
		logs.Reset()
		failure := fmt.Errorf("private read detail: %w", io.ErrUnexpectedEOF)
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/initiatives", nil)
		r.Header.Set("X-Workspace-Key", workspace)
		r = r.WithContext(context.WithValue(r.Context(), issueRequestAccessKey{}, issueRequestAccess{workspace: workspace, userID: viewer.ID, err: failure}))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusInternalServerError || w.Header().Get("Retry-After") != "" ||
			!strings.Contains(logs.String(), "phase=authorization cause=unexpected_eof") ||
			strings.Contains(logs.String(), failure.Error()) || strings.Contains(w.Body.String(), failure.Error()) {
			t.Fatalf("collection authorization read failure = %d, want a sanitized 500", w.Code)
		}
	}
}

func TestDocumentHistoryLargeProjectPage(t *testing.T) {
	documentReadAuthorityEnv(t)
	for _, repo := range scaleServerTestStores(t) {
		d := seedDocumentReadAuthority(t, repo, 0)
		workspace, viewer := d.data.Workspace.URLKey, d.principals[2].user
		actor := mcpActor{WorkspaceKey: workspace, User: viewer, APIKey: *d.keys[viewer.ID][1]}
		s := &server{store: d.probe}
		body := func(i int) string { return fmt.Sprintf("%04d", i) + strings.Repeat("x", 17769-4) }
		baseline := map[string]int{}
		var baselineSQL int
		for _, total := range []int{3, 120} {
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "document_history.project", d.linked, nil, func(data *domain.Bootstrap) error {
				doc, err := documentByID(data, d.linked)
				if err != nil {
					return err
				}
				doc.Content, doc.Revisions = body(0), nil
				for i := range total {
					doc.Revisions = append(doc.Revisions, domain.DocumentRevision{ID: fmt.Sprint(i), DocumentID: doc.ID, Title: doc.Title, Content: body(i), Author: doc.Creator, CreatedAt: doc.CreatedAt})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
				t.Fatal(err)
			}
			if err := d.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
				t.Fatal(err)
			}
			measure := func(name string, call func()) {
				d.probe.MetadataWorkPeakForTesting()
				call()
				peak := d.probe.MetadataWorkPeakForTesting()
				t.Logf("%s revisions=%d peak=%d", name, total, peak)
				if before, ok := baseline[name]; ok && peak > before+64<<10 {
					t.Errorf("%s work grew from %d to %d", name, before, peak)
				}
				baseline[name] = peak
				if d.probe.MetadataWorkUsedForTesting() != 0 {
					t.Fatal("history leaked metadata work")
				}
			}
			measure("fallback", func() {
				r := d.literalRequest(viewer, &actor.APIKey, nil)
				r.Method = http.MethodGet
				r.URL, _ = url.Parse("/api/documents/" + d.linked + "/history?limit=1&cursor=1")
				r.SetPathValue("id", d.linked)
				r, closeReads := beginRequestResourceReads(r)
				defer closeReads()
				w := httptest.NewRecorder()
				s.documentContentHistory(w, r)
				var page struct {
					Nodes      []domain.DocumentRevision
					Total      int
					NextCursor string
				}
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || page.Total != total || page.NextCursor != "2" || len(page.Nodes) != 1 || page.Nodes[0].Content != body(1) {
					t.Fatalf("invalid history page: status=%d total=%d", w.Code, page.Total)
				}
			})
			// Advance SQL without refreshing the serving replica's installed view.
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "document_history.advance_replica", "", nil, func(data *domain.Bootstrap) error {
				data.WorkspaceSettings.InviteLinksEnabled = !data.WorkspaceSettings.InviteLinksEnabled
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			measure("MCP", func() {
				prepared, statements := false, 0
				documentReadPreparedHook = func() { prepared = true }
				defer func() { documentReadPreparedHook = nil }()
				ctx := store.WithSQLStatementObserver(t.Context(), func(string) { statements++ })
				out, err := s.runFlowTool(ctx, actor, "list_document_history", map[string]any{"id": d.linked, "limit": 1.0, "cursor": "1"})
				if err != nil {
					t.Fatal(err)
				}
				if prepared {
					t.Fatal("expected the lagging replica to use auxiliary history selection")
				}
				t.Logf("MCP revisions=%d SQL=%d", total, statements)
				if baselineSQL > 0 && statements > baselineSQL+4 {
					t.Errorf("MCP SQL grew from %d to %d statements", baselineSQL, statements)
				}
				baselineSQL = statements
				page := out.(map[string]any)
				items := page["items"].([]map[string]any)
				if page["total"] != total || page["nextCursor"] != "2" || len(items) != 1 || items[0]["content"] != body(1) {
					t.Fatal("invalid MCP history page")
				}
			})
		}
	}
}

func TestDocumentHistoryPageBounds(t *testing.T) {
	documentReadAuthorityEnv(t)
	for _, repo := range scaleServerTestStores(t) {
		d := seedDocumentReadAuthority(t, repo, 0)
		workspace, viewer := d.data.Workspace.URLKey, d.principals[2].user
		path := "/api/documents/" + d.granted
		var pageWork map[string]int
		for _, total := range []int{3, 100} {
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "document_history.page_bounds", d.granted, nil, func(data *domain.Bootstrap) error {
				for index := range data.Documents {
					doc := &data.Documents[index]
					if doc.ID != d.granted {
						continue
					}
					doc.Revisions[0].Title, doc.Revisions[0].Content = doc.Title, doc.Content
					for i := len(doc.Revisions); i < total; i++ {
						doc.Revisions = append(doc.Revisions, domain.DocumentRevision{
							ID: fmt.Sprintf("%s-v%d", doc.ID, i+1), DocumentID: doc.ID, Title: "Earlier version",
							Content: strings.Repeat("earlier draft ", 512), Author: doc.Creator, CreatedAt: doc.CreatedAt,
						})
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
				t.Fatal(err)
			}
			if err := d.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
				t.Fatal(err)
			}
			get := func(suffix string) documentReadAuthorityCall {
				t.Helper()
				call := serveDocumentReadAuthority(t, d.policyDifferentialFixture, viewer, nil, path+suffix)
				if call.code != http.StatusOK {
					t.Fatalf("%d revisions: GET %s returned %d %s", total, suffix, call.code, call.body)
				}
				return call
			}
			var detail domain.Document
			if err := json.Unmarshal(get("").body, &detail); err != nil || detail.ID != d.granted || len(detail.Revisions) != total {
				t.Fatal("document detail did not return the saved document and its revisions", err)
			}
			var comments []domain.Comment
			if err := json.Unmarshal(get("/comments").body, &comments); err != nil || len(comments) != 3 {
				t.Fatal("document comments disappeared as history grew", err)
			}
			if pageWork == nil {
				pageWork = make(map[string]int)
			}
			for _, query := range []string{"", "&projection=summary"} {
				for _, cursor := range []int{0, 1} {
					suffix := fmt.Sprintf("/history?limit=1&cursor=%d%s", cursor, query)
					call := get(suffix)
					var page struct {
						Nodes      []scaleRevisionHeader `json:"nodes"`
						NextCursor string                `json:"nextCursor"`
						Total      int                   `json:"total"`
					}
					if err := json.Unmarshal(call.body, &page); err != nil || page.Total != total || page.NextCursor != fmt.Sprint(cursor+1) || len(page.Nodes) != 1 {
						t.Fatalf("%d revisions: %s returned %d nodes, total %d and cursor %q", total, suffix, len(page.Nodes), page.Total, page.NextCursor)
					}
					item, expected := page.Nodes[0], detail.Revisions[cursor]
					if item.ID != expected.ID || query == "" && item.Content != expected.Content || query != "" && (!item.BodyOmitted || item.Current != (cursor == 0) || item.Content != "" || item.ContentData != nil || len(item.Offloaded) != 0) {
						t.Fatalf("%d revisions: %s returned the wrong revision or projection", total, suffix)
					}
					if before, ok := pageWork[suffix]; ok && call.held > before+(64<<10) {
						t.Fatalf("work for %s grew from %d to %d with the unrequested history", suffix, before, call.held)
					}
					pageWork[suffix] = call.held
				}
			}
		}
	}
}

// documentReadAuthorityFixture is the documents both tests read: a team
// document with a large current body, comments and an offloaded version, a
// private-team document, a project-linked one, one scoped by a private
// team's project, one shared by a user grant, a deleted one and one without
// history.
type documentReadAuthorityFixture struct {
	policyDifferentialFixture
	prefix                                                      string
	public, private, linked, inherited, granted, deleted, plain string
	keys                                                        map[string][]*domain.APIKey
	bodyBytes                                                   int
}

func seedDocumentReadAuthority(t *testing.T, repo *store.SQLiteStore, bodyBytes int) documentReadAuthorityFixture {
	t.Helper()
	f := setupPolicyDifferential(t, repo)
	prefix := idgen.New("doc-authority-")
	d := documentReadAuthorityFixture{
		policyDifferentialFixture: f, prefix: prefix, bodyBytes: bodyBytes, keys: map[string][]*domain.APIKey{},
		public: prefix + "public", private: prefix + "private", linked: prefix + "linked", inherited: prefix + "inherited",
		granted: prefix + "granted", deleted: prefix + "deleted", plain: prefix + "plain",
	}
	at := time.Date(2026, time.March, 4, 5, 6, 7, 0, time.UTC)
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "document_authority.seed", "", nil, func(data *domain.Bootstrap) error {
		privateTeam := ""
		for _, team := range data.Teams {
			if strings.HasPrefix(team.ID, "m2-private-") {
				privateTeam = team.ID
			}
		}
		author := f.principals[1].user
		revisions := func(id string) []domain.DocumentRevision {
			return []domain.DocumentRevision{
				{ID: id + "-v1", DocumentID: id, Title: "First version", Content: "inline history", Author: author, AuthorIDs: []string{author.ID}, CreatedAt: at},
				{ID: id + "-v2", DocumentID: id, Title: "Offloaded version", Content: strings.Repeat("offloaded history ", 12000), ContentData: map[string]any{"native": int64(9007199254740993)}, Author: data.Viewer, CreatedAt: at.Add(time.Hour)},
				{ID: id + "-v3", DocumentID: id, Title: "Third version", ContentState: "history-state", Author: author, CreatedAt: at.Add(2 * time.Hour)},
			}
		}
		owner := domain.DocumentPermission{SubjectType: "user", SubjectID: author.ID, Role: "owner"}
		workspace := domain.DocumentPermission{SubjectType: "workspace", Role: "viewer"}
		publicProject, privateProject := prefix+"project-public", prefix+"project-private"
		data.Projects = append(data.Projects,
			domain.Project{ID: publicProject, Name: "Linked project", SlugID: publicProject, TeamIDs: []string{f.public}, Resources: []domain.ProjectResource{{ID: d.linked, Title: "Linked", Type: "document"}}, CreatedAt: at, UpdatedAt: at},
			domain.Project{ID: privateProject, Name: "Private project", SlugID: privateProject, TeamIDs: []string{privateTeam}, Resources: []domain.ProjectResource{{ID: d.inherited, Title: "Inherited", Type: "document"}}, CreatedAt: at, UpdatedAt: at},
		)
		data.Documents = append(data.Documents,
			domain.Document{ID: d.public, SlugID: prefix + "public-slug", PreviousSlugIDs: []string{prefix + "public-old"}, Title: "Public needle", Content: strings.Repeat("current body ", bodyBytes/13+1), ContentData: map[string]any{"type": "doc"}, Creator: author, TeamIDs: []string{f.public}, Permissions: []domain.DocumentPermission{owner, workspace}, Revisions: revisions(d.public), CreatedAt: at, UpdatedAt: at},
			domain.Document{ID: d.private, Title: "Private", Content: "private body", Creator: author, TeamIDs: []string{privateTeam}, Revisions: revisions(d.private), CreatedAt: at, UpdatedAt: at.Add(time.Minute)},
			domain.Document{ID: d.linked, Title: "Linked", Content: "linked body", Creator: author, TeamIDs: []string{f.public}, ProjectIDs: []string{publicProject}, Revisions: revisions(d.linked), CreatedAt: at, UpdatedAt: at.Add(2 * time.Minute)},
			domain.Document{ID: d.inherited, Title: "Inherited", Content: "inherited body", Creator: author, ProjectIDs: []string{privateProject}, InheritedTeamIDs: []string{privateTeam}, Permissions: []domain.DocumentPermission{owner, workspace}, Revisions: revisions(d.inherited), CreatedAt: at, UpdatedAt: at.Add(3 * time.Minute)},
			domain.Document{ID: d.granted, Title: "Granted", Content: "granted body", Creator: author, Permissions: []domain.DocumentPermission{owner, {SubjectType: "user", SubjectID: f.principals[3].user.ID, Role: "commenter"}, {SubjectType: "user", SubjectID: f.principals[2].user.ID, Role: "viewer"}}, Revisions: revisions(d.granted), CreatedAt: at, UpdatedAt: at.Add(4 * time.Minute)},
			domain.Document{ID: d.plain, Title: "Without history", Creator: author, TeamIDs: []string{f.public}, ArchivedAt: &at, CreatedAt: at, UpdatedAt: at.Add(5 * time.Minute)},
		)
		for _, id := range []string{d.public, d.private, d.linked, d.inherited, d.granted} {
			for index := range 3 {
				data.Comments[id] = append(data.Comments[id], domain.Comment{ID: fmt.Sprintf("%s-comment-%d", id, index), Body: fmt.Sprintf("Comment %d on %s", index, id), User: []domain.User{author, data.Viewer, f.principals[3].user}[index], CreatedAt: at.Add(time.Duration(index) * time.Minute)})
			}
		}
		raw, err := json.Marshal(domain.Document{ID: d.deleted, SlugID: prefix + "deleted-slug", Title: "Deleted", Content: "deleted body", Creator: author, TeamIDs: []string{f.public}, Permissions: []domain.DocumentPermission{workspace}, Revisions: revisions(d.deleted)})
		if err != nil {
			return err
		}
		data.Trash = append(data.Trash, domain.TrashEntry{ID: d.deleted + "-trash", ResourceType: "document", ResourceID: d.deleted, Payload: raw, DeletedBy: author, DeletedAt: at, ExpiresAt: at.AddDate(0, 0, 30), Links: &domain.TrashLinks{}})
		for _, principal := range f.principals {
			for _, key := range []domain.APIKey{
				{Scopes: []string{"read"}, TeamRestriction: "all"},
				{Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{f.public}},
				{Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{}},
			} {
				data.APIKeys = append(data.APIKeys, *documentAuxiliaryRoutesKey(prefix, principal.user, &key))
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, principal := range f.principals {
		d.keys[principal.user.ID] = []*domain.APIKey{nil}
		for _, key := range []domain.APIKey{
			{Scopes: []string{"read"}, TeamRestriction: "all"},
			{Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{f.public}},
			{Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{}},
		} {
			stored := documentAuxiliaryRoutesKey(prefix, principal.user, &key)
			credential, err := repo.AuthenticateAPIKeyRecord(t.Context(), f.data.Workspace.URLKey, stored.SecretHash, nil)
			if err != nil || credential.Key.ID != stored.ID {
				t.Fatal("document authority test key is not live", err)
			}
			d.keys[principal.user.ID] = append(d.keys[principal.user.ID], &credential.Key)
		}
	}
	// Reloaded, the installed source is current: the reads select from it.
	if err := repo.ReloadWorkspace(t.Context(), f.data.Workspace.URLKey); err != nil {
		t.Fatal(err)
	}
	if err := f.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, f.data.Workspace.URLKey); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestScaleDocumentReadAuthorityGolden(t *testing.T) {
	documentReadAuthorityEnv(t)
	for _, repo := range scaleServerTestStores(t) {
		d := seedDocumentReadAuthority(t, repo, 64<<10)
		base := "/api/documents/"
		paths := []struct {
			path, document string
			start, count   int
		}{
			{d.public + "/comments", d.public, 0, 3}, {d.prefix + "public-old/comments", "", 0, 0}, {d.private + "/comments", d.private, 0, 3},
			{d.linked + "/comments", d.linked, 0, 3}, {d.inherited + "/comments", d.inherited, 0, 3}, {d.granted + "/comments", d.granted, 0, 3},
			{d.deleted + "/comments", "", 0, 0}, {d.prefix + "missing/comments", "", 0, 0},
			{d.public + "/history", d.public, 0, 3}, {d.prefix + "public-slug/history", d.public, 0, 3}, {d.prefix + "public-old/history", "", 0, 0},
			{d.public + "/history?limit=1", d.public, 0, 1}, {d.public + "/history?cursor=1&limit=1", d.public, 1, 1},
			{d.private + "/history", d.private, 0, 3}, {d.linked + "/history", d.linked, 0, 3}, {d.inherited + "/history", d.inherited, 0, 3},
			{d.granted + "/history", d.granted, 0, 3}, {d.plain + "/history", d.plain, 0, 0}, {d.deleted + "/history", "", 0, 0},
			{d.prefix + "deleted-slug/history", "", 0, 0}, {d.prefix + "missing/history", "", 0, 0},
		}
		author, owner, guest := d.principals[1].user.ID, d.data.Viewer.ID, d.principals[3].user.ID
		commentAuthors := []string{author, owner, guest}
		revisionAuthors := []string{author, owner, author}
		revisionTitles := []string{"First version", "Offloaded version", "Third version"}
		revisionBodies := []string{"inline history", strings.Repeat("offloaded history ", 12000), ""}
		for _, state := range []string{"reloaded", "warm", "canonical"} {
			switch state {
			case "warm":
				// A write leaves the installed source behind the rows until it
				// is reloaded: document reads select from canonical rows.
				if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), d.data.Workspace.URLKey, "document_authority.warm", "", nil, func(data *domain.Bootstrap) error {
					data.WorkspaceSettings.InviteLinksEnabled = !data.WorkspaceSettings.InviteLinksEnabled
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			case "canonical":
				if err := repo.ForgetInstalledMetadataRevisionForTesting(d.data.Workspace.URLKey); err != nil {
					t.Fatal(err)
				}
			}
			if err := d.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, d.data.Workspace.URLKey); err != nil {
				t.Fatal(err)
			}
			for _, principal := range d.principals {
				keys := d.keys[principal.user.ID]
				if state != "reloaded" {
					keys = keys[:2]
				}
				for index, key := range keys {
					inherited := principal.name == "sub-team-inheritance"
					public := index != 3
					private := index < 2 && (principal.name == "admin" || inherited)
					granted := index < 2 && !inherited
					statuses := map[string]int{}
					for id, allowed := range map[string]bool{d.public: public, d.linked: public, d.plain: public, d.private: private, d.inherited: private, d.granted: granted} {
						if allowed {
							statuses[id] = http.StatusOK
						}
					}
					if inherited && public {
						statuses[d.linked], statuses[d.plain] = http.StatusNotFound, http.StatusNotFound
					}
					for _, route := range paths {
						want := statuses[route.document]
						if want == 0 {
							want = http.StatusForbidden
						}
						call := serveDocumentReadAuthority(t, d.policyDifferentialFixture, principal.user, key, base+route.path)
						limit := 40
						if state == "canonical" && strings.Contains(route.path, "/history") {
							limit = 80 // The canonical source also reads and validates the history page.
						}
						if call.code != want || call.statements > limit {
							t.Fatalf("%s/%s key=%d %s: status=%d want=%d SQL=%d limit=%d", state, principal.name, index, route.path, call.code, want, call.statements, limit)
						}
						if want != http.StatusOK {
							if bytes.Contains(call.body, []byte("Comment 0 on")) || bytes.Contains(call.body, []byte("First version")) {
								t.Fatalf("%s returned a denied document payload", route.path)
							}
							continue
						}
						if strings.HasSuffix(route.path, "/comments") {
							comments := decodeInto[[]domain.Comment](t, call.body)
							if len(comments) != route.count {
								t.Fatalf("%s returned %d comments", route.path, len(comments))
							}
							for i, comment := range comments {
								if comment.ID != fmt.Sprintf("%s-comment-%d", route.document, i) || comment.Body != fmt.Sprintf("Comment %d on %s", i, route.document) || comment.User.ID != commentAuthors[i] {
									t.Fatalf("%s comment %d lost its body, order or author: %+v", route.path, i, comment)
								}
							}
							continue
						}
						page := decodeInto[struct {
							Nodes      []domain.DocumentRevision
							NextCursor string
							Total      int
						}](t, call.body)
						total, next := 3, ""
						if route.document == d.plain {
							total = 0
						}
						if end := route.start + route.count; end < total {
							next = fmt.Sprint(end)
						}
						if len(page.Nodes) != route.count || page.Total != total || page.NextCursor != next {
							t.Fatalf("%s history: %d nodes total=%d next=%q", route.path, len(page.Nodes), page.Total, page.NextCursor)
						}
						for i, revision := range page.Nodes {
							j := i + route.start
							if revision.ID != fmt.Sprintf("%s-v%d", route.document, j+1) || revision.DocumentID != route.document || revision.Author.ID != revisionAuthors[j] || revision.Title != revisionTitles[j] || revision.Content != revisionBodies[j] || (j == 2 && revision.ContentState != "history-state") {
								t.Fatalf("%s revision %d lost its identity, author or content", route.path, j)
							}
						}
					}
					for _, list := range []struct {
						query string
						order []string
					}{
						{"", []string{d.granted, d.inherited, d.linked, d.private, d.public}},
						{"?teamId=" + d.policyDifferentialFixture.public, []string{d.linked, d.public}},
						{"?archived=all", []string{d.plain, d.granted, d.inherited, d.linked, d.private, d.public}},
						{"?q=needle", []string{d.public}},
					} {
						want := slices.DeleteFunc(list.order, func(id string) bool { return statuses[id] != http.StatusOK })
						call := serveDocumentReadAuthority(t, d.policyDifferentialFixture, principal.user, key, "/api/documents"+list.query)
						if call.code != http.StatusOK || call.statements > 40 {
							t.Fatalf("%s/%s key=%d list%s: status=%d SQL=%d", state, principal.name, index, list.query, call.code, call.statements)
						}
						var ids []string
						for _, doc := range decodeInto[[]domain.Document](t, call.body) {
							ids = append(ids, doc.ID)
							if doc.Creator.ID != author {
								t.Fatalf("%s list lost document author for %s", state, doc.ID)
							}
						}
						if !slices.Equal(ids, want) {
							t.Fatalf("%s/%s key=%d list%s: got %v, want %v", state, principal.name, index, list.query, ids, want)
						}
					}
				}
			}
		}
	}
}

// TestScaleDocumentReadAuthorityWorkBudget pins the reads' cost for an
// authenticated viewer: the comment list and history authorize from the
// document's header (never its large current body, and no project scan),
// and the plain list runs the same SQL statements however many documents it
// returns. It logs SQL statements, held work and allocated bytes.
func TestScaleDocumentReadAuthorityWorkBudget(t *testing.T) {
	documentReadAuthorityEnv(t)
	const bodyBytes = 1 << 20
	for _, repo := range scaleServerTestStores(t) {
		d := seedDocumentReadAuthority(t, repo, bodyBytes)
		viewers := []policyFixturePrincipal{d.principals[0], d.principals[2]}
		for _, principal := range viewers {
			for _, path := range []string{"/api/documents/" + d.public + "/comments", "/api/documents/" + d.public + "/history?limit=1"} {
				current := serveDocumentReadAuthority(t, d.policyDifferentialFixture, principal.user, nil, path)
				maxSQL, maxHeld := 8, 3<<20
				if strings.Contains(path, "/history") {
					maxSQL, maxHeld = 40, 5<<20
				}
				if current.code != http.StatusOK || len(current.body) > 64<<10 || current.held > maxHeld || current.statements > maxSQL {
					t.Fatalf("principal=%s path=%s status=%d response=%d held=%d SQL=%d", principal.name, path, current.code, len(current.body), current.held, current.statements)
				}
				t.Logf("principal=%s path=%s SQL=%d authority=%d held=%d allocated=%d", principal.name, path, current.statements, current.authority, current.held, current.allocated)
			}
		}
		// The authorization reads behind both routes select the document's
		// header: no current body, no project closure for a session.
		for _, history := range []bool{false, true} {
			read, err := d.probe.BeginDocumentRead(t.Context(), d.data.Workspace.URLKey, d.principals[2].user.ID, nil, store.DocumentReadRequest{
				Ref: d.public, ReadOnly: true, ProjectionFallback: true, Trash: history, AuthorizationOnly: true, History: history, SkipProjects: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(read.Data.Documents) != 1 || read.Data.Documents[0].Content != "" || read.Data.Documents[0].ContentData != nil || len(read.Data.Projects) != 0 || (len(read.Data.Documents[0].Revisions) == 3) != history {
				t.Fatalf("history=%t header read selected %+v", history, read.Data.Documents)
			}
			if err := read.ValidateAuthority(t.Context()); err != nil {
				t.Fatal(err)
			}
			read.Close()
		}
		// The plain list at 3, 8 and 32 visible documents of one team.
		team := d.policyDifferentialFixture.public
		visible := 3 // the public, linked and archived-only seeds below
		list := "/api/documents?archived=all&teamId=" + team
		type cost struct{ statements, authority int }
		costs := map[string]cost{}
		for _, target := range []int{3, 8, 32} {
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), d.data.Workspace.URLKey, "document_authority.budget", "", nil, func(data *domain.Bootstrap) error {
				for ; visible < target; visible++ {
					id := fmt.Sprintf("%sbudget-%d", d.prefix, visible)
					data.Documents = append(data.Documents, domain.Document{ID: id, Title: id, Content: "budget body", Creator: data.Viewer, TeamIDs: []string{team}, UpdatedAt: time.Date(2026, 1, 1, 0, visible, 0, 0, time.UTC)})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := d.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, d.data.Workspace.URLKey); err != nil {
				t.Fatal(err)
			}
			for _, principal := range viewers {
				current := serveDocumentReadAuthority(t, d.policyDifferentialFixture, principal.user, nil, list)
				var items []json.RawMessage
				if current.code != http.StatusOK || json.Unmarshal(current.body, &items) != nil || len(items) != target {
					t.Fatalf("principal=%s list of %d: status=%d items=%d", principal.name, target, current.code, len(items))
				}
				spent := cost{current.statements, current.authority}
				if previous, ok := costs[principal.user.ID]; ok && spent != previous {
					t.Fatalf("principal=%s list SQL grew with its items: %d (%d authority) for %d documents", principal.name, spent.statements, spent.authority, target)
				}
				costs[principal.user.ID] = spent
				t.Logf("principal=%s list documents=%d SQL=%d authority=%d allocated=%d", principal.name, target, current.statements, current.authority, current.allocated)
			}
		}
	}
}

// TestScaleDocumentReadAuthorityChangedDuringResponse changes authorization
// while a response is prepared: after a comment list or history page is
// read, and after the plain list encodes its first item. A revocation of the
// viewer's grant and an unrelated workspace change are both detected: the
// comment list and history answer as a request made after the change, and
// the list, as before, refuses to publish what it prepared.
func TestScaleDocumentReadAuthorityChangedDuringResponse(t *testing.T) {
	documentReadAuthorityEnv(t)
	for _, repo := range scaleServerTestStores(t) {
		d := seedDocumentReadAuthority(t, repo, 64<<10)
		workspace := d.data.Workspace.URLKey
		viewer := d.principals[2] // a member who reads d.granted through a user grant
		grant := domain.DocumentPermission{SubjectType: "user", SubjectID: viewer.user.ID, Role: "viewer"}
		setGrant := func(granted bool) {
			t.Helper()
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "document_authority.grant", "", nil, func(data *domain.Bootstrap) error {
				for index := range data.Documents {
					if data.Documents[index].ID != d.granted {
						continue
					}
					permissions := []domain.DocumentPermission{}
					for _, permission := range data.Documents[index].Permissions {
						if permission.SubjectID != viewer.user.ID {
							permissions = append(permissions, permission)
						}
					}
					if granted {
						permissions = append(permissions, grant)
					}
					data.Documents[index].Permissions = permissions
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		unrelated := func() {
			t.Helper()
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "document_authority.unrelated", "", nil, func(data *domain.Bootstrap) error {
				for index := range data.Documents {
					if data.Documents[index].ID == d.private {
						data.Documents[index].Title += " renamed"
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		reset := func() {
			t.Helper()
			setGrant(true)
			if err := d.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
				t.Fatal(err)
			}
		}
		changes := map[string]func(){"revoked": func() { setGrant(false) }, "unrelated": unrelated}
		for _, path := range []string{"/api/documents/" + d.granted + "/comments", "/api/documents/" + d.granted + "/history", "/api/documents"} {
			for name, change := range changes {
				reset()
				fired := false
				hook := func() {
					if !fired {
						fired = true
						change()
					}
				}
				if path == "/api/documents" {
					documentListEncodedHook = hook
				} else {
					documentReadPreparedHook = hook
				}
				during := serveDocumentReadAuthority(t, d.policyDifferentialFixture, viewer.user, nil, path)
				documentListEncodedHook, documentReadPreparedHook = nil, nil
				if !fired {
					t.Fatalf("path=%s change=%s did not reach the response hook", path, name)
				}
				if path == "/api/documents" {
					if name == "revoked" {
						if during.code != http.StatusServiceUnavailable || during.header.Get("Retry-After") == "" || bytes.Contains(during.body, []byte(d.granted)) {
							t.Fatalf("revoked list published its stale response: %d", during.code)
						}
					} else if during.code != http.StatusOK || !bytes.Contains(during.body, []byte(d.granted)) {
						t.Fatalf("unrelated write invalidated the authorized directory: %d", during.code)
					}
					// A new request on this isolated probe needs the current installed source.
					if err := d.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
						t.Fatal(err)
					}
					after := serveDocumentReadAuthority(t, d.policyDifferentialFixture, viewer.user, nil, path)
					if after.code != http.StatusOK || bytes.Contains(after.body, []byte(d.granted)) != (name != "revoked") {
						t.Fatalf("list after %s: status=%d, document visible=%t", name, after.code, bytes.Contains(after.body, []byte(d.granted)))
					}
					continue
				}
				after := serveDocumentReadAuthority(t, d.policyDifferentialFixture, viewer.user, nil, path)
				want := http.StatusOK
				if name == "revoked" {
					want = http.StatusForbidden
				}
				if during.code != want || !sameDocumentReadAuthorityResponse(during, after) {
					t.Fatalf("path=%s change=%s during=%d after=%d want=%d", path, name, during.code, after.code, want)
				}
			}
		}
		for _, tail := range []string{"/comments", "/history"} {
			reset()
			fired := false
			documentReadPreparedHook = func() {
				if !fired {
					fired = true
					setGrant(false)
				}
			}
			key := &domain.APIKey{ID: "document-authority-key", Scopes: []string{"read"}}
			during := serveDocumentReadAuthority(t, d.policyDifferentialFixture, viewer.user, key, "/api/documents/"+d.granted+tail)
			documentReadPreparedHook = nil
			if !fired || during.code != http.StatusServiceUnavailable || during.header.Get("Retry-After") == "" {
				t.Fatalf("%s: an epoch change with a key must be retryable, got %d %s", tail, during.code, during.body)
			}
		}
	}
}

// TestScaleDocumentReadAuthorityStaleInstalledSource revokes a viewer's
// document grant in the canonical store while the bounded reader's installed
// source still holds it, and refuses the reader's canonical hydration. With
// no source of the current generation to authorize from, the comment list
// and history answer a retryable refusal. It asserts separately
// that the canonical store holds the revocation, which source each read
// selected, and what the viewer receives; once the installed source catches
// up, the revocation answers 403, and a restored grant answers 200 again.
func TestScaleDocumentReadAuthorityStaleInstalledSource(t *testing.T) {
	documentReadAuthorityEnv(t)
	for _, repo := range scaleServerTestStores(t) {
		d := seedDocumentReadAuthority(t, repo, 64<<10)
		workspace := d.data.Workspace.URLKey
		viewer := d.principals[2] // a member who reads d.granted through a user grant
		t.Cleanup(func() { d.probe.RefuseDocumentCanonicalHydrationForTesting(false) })
		setGrant := func(granted bool) {
			t.Helper()
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "document_authority.stale_grant", "", nil, func(data *domain.Bootstrap) error {
				for index := range data.Documents {
					if data.Documents[index].ID != d.granted {
						continue
					}
					permissions := []domain.DocumentPermission{}
					for _, permission := range data.Documents[index].Permissions {
						if permission.SubjectID != viewer.user.ID {
							permissions = append(permissions, permission)
						}
					}
					if granted {
						permissions = append(permissions, domain.DocumentPermission{SubjectType: "user", SubjectID: viewer.user.ID, Role: "viewer"})
					}
					data.Documents[index].Permissions = permissions
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		refresh := func() {
			t.Helper()
			if err := d.probe.RefreshInstalledMetadataViewForTesting(t.Context(), repo, workspace); err != nil {
				t.Fatal(err)
			}
		}
		hasGrant := func(document domain.Document) bool {
			return slices.ContainsFunc(document.Permissions, func(permission domain.DocumentPermission) bool {
				return permission.SubjectType == "user" && permission.SubjectID == viewer.user.ID
			})
		}
		// The authoritative state: the canonical document record.
		canonicalGrant := func() bool {
			t.Helper()
			found, granted := false, false
			if err := repo.StreamMetadataRecords(t.Context(), workspace, "documents", func(key store.RecordKey, reader io.Reader) error {
				if key.ID != d.granted {
					return nil
				}
				var document domain.Document
				if err := json.NewDecoder(reader).Decode(&document); err != nil {
					return err
				}
				found, granted = true, hasGrant(document)
				return nil
			}); err != nil || !found {
				t.Fatal("read the canonical document record", err)
			}
			return granted
		}
		// The selected source: the bounded reader's own document read.
		request := store.DocumentReadRequest{Ref: d.granted, ReadOnly: true, ProjectionFallback: true}
		selected := func(userID string) (store.DocumentReadOrigin, bool, error) {
			t.Helper()
			read, err := d.probe.BeginDocumentRead(t.Context(), workspace, userID, nil, request)
			if err != nil {
				return "", false, err
			}
			defer read.Close()
			granted := false
			for _, document := range read.Data.Documents {
				if document.ID == d.granted {
					granted = hasGrant(document)
				}
			}
			return read.Origin(), granted, nil
		}
		// The response from both routes.
		paths := []string{"/api/documents/" + d.granted + "/comments", "/api/documents/" + d.granted + "/history"}
		answer := func(phase string, want int) {
			t.Helper()
			for _, path := range paths {
				call := serveDocumentReadAuthority(t, d.policyDifferentialFixture, viewer.user, nil, path)
				if call.code != want {
					t.Fatalf("%s path=%s: %d %s, want %d", phase, path, call.code, call.body, want)
				}
				if want != http.StatusOK && (bytes.Contains(call.body, []byte("Comment 0 on")) || bytes.Contains(call.body, []byte("First version"))) {
					t.Fatalf("%s path=%s answered document data: %s", phase, path, call.body)
				}
				if want == http.StatusServiceUnavailable && call.header.Get("Retry-After") == "" {
					t.Fatalf("%s path=%s: a refusal without Retry-After: %s", phase, path, call.body)
				}
			}
		}

		// Granted, with a current installed source: the viewer reads.
		if !canonicalGrant() {
			t.Fatal("the fixture's canonical document has no grant for the viewer")
		}
		if origin, granted, err := selected(viewer.user.ID); err != nil || origin != store.DocumentReadInstalled || !granted {
			t.Fatalf("current source: origin=%q granted=%t err=%v", origin, granted, err)
		}
		answer("granted", http.StatusOK)

		// Revoked in the canonical store; the installed source keeps the grant.
		setGrant(false)
		if canonicalGrant() {
			t.Fatal("the canonical store still holds the revoked grant")
		}
		if origin, _, err := selected(viewer.user.ID); err != nil || origin != store.DocumentReadCanonical {
			t.Fatalf("stale source with canonical hydration: origin=%q err=%v, want canonical", origin, err)
		}
		d.probe.RefuseDocumentCanonicalHydrationForTesting(true)
		// The installed source is stale: a principal-free read still sees the grant there.
		if origin, granted, err := selected(""); err != nil || origin != store.DocumentReadStaleInstalled || !granted {
			t.Fatalf("development read of the stale source: origin=%q granted=%t err=%v", origin, granted, err)
		}
		// A viewer's read selects no source rather than the stale one.
		if origin, granted, err := selected(viewer.user.ID); !errors.Is(err, store.ErrResourceAccessChanged) || !errors.Is(err, store.ErrAuthForbidden) {
			t.Fatalf("viewer read of the stale source: origin=%q granted=%t err=%v, want a refused authority change", origin, granted, err)
		}
		answer("revoked, stale source, canonical refused", http.StatusServiceUnavailable)

		// A revocation while the response is prepared, with canonical
		// hydration refused: the handoff's live check sends the request back
		// to an authorization that has no current source.
		for _, path := range paths {
			d.probe.RefuseDocumentCanonicalHydrationForTesting(false)
			setGrant(true)
			refresh()
			fired := false
			documentReadPreparedHook = func() {
				if !fired {
					fired = true
					setGrant(false)
					d.probe.RefuseDocumentCanonicalHydrationForTesting(true)
				}
			}
			call := serveDocumentReadAuthority(t, d.policyDifferentialFixture, viewer.user, nil, path)
			documentReadPreparedHook = nil
			if canonicalGrant() {
				t.Fatal("the canonical store still holds the revoked grant")
			}
			if !fired || call.code != http.StatusServiceUnavailable || call.header.Get("Retry-After") == "" {
				t.Fatalf("revoked during path=%s fired=%t: %d %s, want a retryable refusal", path, fired, call.code, call.body)
			}
		}

		// The installed source catches up with the revocation: with canonical
		// hydration still refused, it authorizes and answers 403.
		refresh()
		if canonicalGrant() {
			t.Fatal("the canonical store still holds the revoked grant")
		}
		if origin, granted, err := selected(viewer.user.ID); err != nil || origin != store.DocumentReadInstalled || granted {
			t.Fatalf("caught-up source: origin=%q granted=%t err=%v, want installed without the grant", origin, granted, err)
		}
		answer("revoked, current source", http.StatusForbidden)

		// A restored grant reads again.
		setGrant(true)
		refresh()
		answer("granted again", http.StatusOK)
	}
}
