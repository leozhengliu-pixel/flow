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
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	t.Setenv("FLOW_METADATA_MEMORY_BYTES", "1073741824")
	t.Cleanup(func() {
		documentReadAuthorityOff.Store(false)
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

// serveDocumentReadAuthority serves one GET with the request handoffs on
// (current) or off (the reads each route made before them).
func serveDocumentReadAuthority(t *testing.T, f policyDifferentialFixture, current bool, user domain.User, key *domain.APIKey, path string) documentReadAuthorityCall {
	t.Helper()
	documentReadAuthorityOff.Store(!current)
	defer documentReadAuthorityOff.Store(false)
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
		t.Fatalf("path=%s current=%t leaked metadata work or decoded complete metadata", path, current)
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

func TestDocumentHistoryPageBounds(t *testing.T) {
	documentReadAuthorityEnv(t)
	for _, repo := range scaleServerTestStores(t) {
		d := seedDocumentReadAuthority(t, repo, 0)
		workspace, viewer := d.data.Workspace.URLKey, d.principals[2].user
		path := "/api/documents/" + d.granted
		var pageWork map[string]int
		for _, total := range []int{3, 100} {
			if err := repo.MutateWorkspace(t.Context(), workspace, "document_history.page_bounds", d.granted, nil, func(data *domain.Bootstrap) error {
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
				call := serveDocumentReadAuthority(t, d.policyDifferentialFixture, true, viewer, nil, path+suffix)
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
	if err := repo.MutateWorkspace(t.Context(), f.data.Workspace.URLKey, "document_authority.seed", "", nil, func(data *domain.Bootstrap) error {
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

// TestScaleDocumentReadAuthorityDifferential compares every comment list,
// history page and plain list response with the handoffs on against the
// reads each route made before them, byte for byte: for the owner, an admin,
// a member outside a private team, a guest and a private sub-team member,
// each with a session, an unrestricted key and team-restricted keys, over
// team, private-team, project-linked, project-scoped, granted, deleted and
// missing documents, from the installed source and from canonical rows.
func TestScaleDocumentReadAuthorityDifferential(t *testing.T) {
	documentReadAuthorityEnv(t)
	for _, repo := range scaleServerTestStores(t) {
		d := seedDocumentReadAuthority(t, repo, 64<<10)
		base := "/api/documents/"
		paths := []string{
			base + d.public + "/comments", base + d.prefix + "public-old/comments", base + d.private + "/comments",
			base + d.linked + "/comments", base + d.inherited + "/comments", base + d.granted + "/comments",
			base + d.deleted + "/comments", base + d.prefix + "missing/comments",
			base + d.public + "/history", base + d.prefix + "public-slug/history", base + d.prefix + "public-old/history",
			base + d.public + "/history?limit=1", base + d.public + "/history?cursor=1&limit=1",
			base + d.private + "/history", base + d.linked + "/history", base + d.inherited + "/history",
			base + d.granted + "/history", base + d.plain + "/history", base + d.deleted + "/history",
			base + d.prefix + "deleted-slug/history", base + d.prefix + "missing/history",
			"/api/documents", "/api/documents?teamId=" + d.policyDifferentialFixture.public, "/api/documents?archived=all", "/api/documents?q=needle",
		}
		codes := map[int]int{}
		for _, state := range []string{"reloaded", "warm", "canonical"} {
			switch state {
			case "warm":
				// A write leaves the installed source behind the rows until it
				// is reloaded: document reads select from canonical rows.
				if err := repo.MutateWorkspace(t.Context(), d.data.Workspace.URLKey, "document_authority.warm", "", nil, func(data *domain.Bootstrap) error {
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
				for _, key := range keys {
					for _, path := range paths {
						old := serveDocumentReadAuthority(t, d.policyDifferentialFixture, false, principal.user, key, path)
						current := serveDocumentReadAuthority(t, d.policyDifferentialFixture, true, principal.user, key, path)
						if !sameDocumentReadAuthorityResponse(old, current) {
							t.Fatalf("state=%s principal=%s key=%v path=%s status=%d/%d\nbefore=%s\nafter=%s", state, principal.name, key != nil, path, old.code, current.code, old.body, current.body)
						}
						if current.statements > old.statements {
							t.Fatalf("state=%s principal=%s key=%v path=%s ran %d SQL statements, %d before", state, principal.name, key != nil, path, current.statements, old.statements)
						}
						codes[current.code]++
					}
				}
			}
		}
		// The matrix must exercise both answers, not only refusals.
		if codes[http.StatusOK] == 0 || codes[http.StatusNotFound]+codes[http.StatusForbidden] == 0 {
			t.Fatalf("differential statuses %v", codes)
		}
		t.Logf("document read authority differential statuses=%v", codes)
	}
}

// TestScaleDocumentReadAuthorityWorkBudget pins the reads' cost for an
// authenticated viewer: the comment list and history authorize from the
// document's header (never its large current body, and no project scan),
// and the plain list runs the same SQL statements however many documents it
// returns. It logs before/after statements, held metadata work and bytes
// allocated.
func TestScaleDocumentReadAuthorityWorkBudget(t *testing.T) {
	documentReadAuthorityEnv(t)
	const bodyBytes = 1 << 20
	for _, repo := range scaleServerTestStores(t) {
		d := seedDocumentReadAuthority(t, repo, bodyBytes)
		viewers := []policyFixturePrincipal{d.principals[0], d.principals[2]}
		for _, principal := range viewers {
			for _, path := range []string{"/api/documents/" + d.public + "/comments", "/api/documents/" + d.public + "/history?limit=1"} {
				old := serveDocumentReadAuthority(t, d.policyDifferentialFixture, false, principal.user, nil, path)
				current := serveDocumentReadAuthority(t, d.policyDifferentialFixture, true, principal.user, nil, path)
				if old.code != http.StatusOK || !sameDocumentReadAuthorityResponse(old, current) {
					t.Fatalf("principal=%s path=%s status=%d/%d", principal.name, path, old.code, current.code)
				}
				// The response is small, and the work held when it is written
				// no longer carries the current body.
				if len(current.body) > 64<<10 || old.held-current.held < bodyBytes {
					t.Fatalf("principal=%s path=%s response=%d held before=%d after=%d (body %d)", principal.name, path, len(current.body), old.held, current.held, bodyBytes)
				}
				history := strings.Contains(path, "/history")
				if current.statements > old.statements || history && current.statements >= old.statements || current.allocated >= old.allocated {
					t.Fatalf("principal=%s path=%s statements %d -> %d allocated %d -> %d", principal.name, path, old.statements, current.statements, old.allocated, current.allocated)
				}
				t.Logf("principal=%s path=%s statements=%d->%d authority=%d->%d held=%d->%d allocated=%d->%d", principal.name, path, old.statements, current.statements, old.authority, current.authority, old.held, current.held, old.allocated, current.allocated)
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
		type cost struct{ old, current, oldAuthority, currentAuthority int }
		costs := map[string]cost{}
		for _, target := range []int{3, 8, 32} {
			if err := repo.MutateWorkspace(t.Context(), d.data.Workspace.URLKey, "document_authority.budget", "", nil, func(data *domain.Bootstrap) error {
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
				old := serveDocumentReadAuthority(t, d.policyDifferentialFixture, false, principal.user, nil, list)
				current := serveDocumentReadAuthority(t, d.policyDifferentialFixture, true, principal.user, nil, list)
				var items []json.RawMessage
				if old.code != http.StatusOK || !sameDocumentReadAuthorityResponse(old, current) || json.Unmarshal(current.body, &items) != nil || len(items) != target {
					t.Fatalf("principal=%s list of %d: status=%d/%d items=%d", principal.name, target, old.code, current.code, len(items))
				}
				spent := cost{old.statements, current.statements, old.authority, current.authority}
				if previous, ok := costs[principal.user.ID]; ok && (spent.current != previous.current || spent.currentAuthority != previous.currentAuthority) {
					t.Fatalf("principal=%s list SQL grew with its items: %d (%d authority) for %d documents", principal.name, spent.current, spent.currentAuthority, target)
				}
				costs[principal.user.ID] = spent
				t.Logf("principal=%s list documents=%d statements=%d->%d authority=%d->%d allocated=%d->%d", principal.name, target, old.statements, current.statements, old.authority, current.authority, old.allocated, current.allocated)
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
			if err := repo.MutateWorkspace(t.Context(), workspace, "document_authority.grant", "", nil, func(data *domain.Bootstrap) error {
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
			if err := repo.MutateWorkspace(t.Context(), workspace, "document_authority.unrelated", "", nil, func(data *domain.Bootstrap) error {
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
				responses := map[bool][2]documentReadAuthorityCall{}
				for _, current := range []bool{false, true} {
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
					during := serveDocumentReadAuthority(t, d.policyDifferentialFixture, current, viewer.user, nil, path)
					documentListEncodedHook, documentReadPreparedHook = nil, nil
					if !fired {
						// The previous history read had no check after its
						// auxiliary read; it answered from before the change.
						if current || !strings.HasSuffix(path, "/history") {
							t.Fatalf("path=%s change=%s current=%t: the change never ran", path, name, current)
						}
						change()
					}
					after := serveDocumentReadAuthority(t, d.policyDifferentialFixture, current, viewer.user, nil, path)
					responses[current] = [2]documentReadAuthorityCall{during, after}
					t.Logf("path=%s change=%s current=%t during=%d after=%d", path, name, current, during.code, after.code)
				}
				old, current := responses[false], responses[true]
				// After the change both paths answer alike.
				if !sameDocumentReadAuthorityResponse(old[1], current[1]) {
					t.Fatalf("path=%s change=%s: answers after the change differ %d/%d", path, name, old[1].code, current[1].code)
				}
				if path == "/api/documents" {
					// Nothing prepared before the change is published.
					if current[0].code == http.StatusOK || !sameDocumentReadAuthorityResponse(old[0], current[0]) {
						t.Fatalf("list change=%s during response: %d/%d %s", name, old[0].code, current[0].code, current[0].body)
					}
					continue
				}
				// A change during preparation answers as a request after it.
				if !sameDocumentReadAuthorityResponse(current[0], current[1]) {
					t.Fatalf("path=%s change=%s: during=%d %s after=%d %s", path, name, current[0].code, current[0].body, current[1].code, current[1].body)
				}
				if name == "revoked" && current[0].code == http.StatusOK || name == "unrelated" && (current[0].code != http.StatusOK || !sameDocumentReadAuthorityResponse(old[0], current[0])) {
					t.Fatalf("path=%s change=%s: before=%d after=%d", path, name, old[0].code, current[0].code)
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
			during := serveDocumentReadAuthority(t, d.policyDifferentialFixture, true, viewer.user, key, "/api/documents/"+d.granted+tail)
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
// and history answer a retryable refusal in both comparison modes, never
// the comments or versions the stale grant allowed. It asserts separately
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
			if err := repo.MutateWorkspace(t.Context(), workspace, "document_authority.stale_grant", "", nil, func(data *domain.Bootstrap) error {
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
		// The response: both comparison modes, both routes.
		paths := []string{"/api/documents/" + d.granted + "/comments", "/api/documents/" + d.granted + "/history"}
		answer := func(phase string, want int) {
			t.Helper()
			for _, path := range paths {
				for _, current := range []bool{false, true} {
					call := serveDocumentReadAuthority(t, d.policyDifferentialFixture, current, viewer.user, nil, path)
					if call.code != want {
						t.Fatalf("%s path=%s current=%t: %d %s, want %d", phase, path, current, call.code, call.body, want)
					}
					if want != http.StatusOK && (bytes.Contains(call.body, []byte("Comment 0 on")) || bytes.Contains(call.body, []byte("First version"))) {
						t.Fatalf("%s path=%s current=%t answered document data: %s", phase, path, current, call.body)
					}
					if want == http.StatusServiceUnavailable && call.header.Get("Retry-After") == "" {
						t.Fatalf("%s path=%s current=%t: a refusal without Retry-After", phase, path, current)
					}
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
			call := serveDocumentReadAuthority(t, d.policyDifferentialFixture, true, viewer.user, nil, path)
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
