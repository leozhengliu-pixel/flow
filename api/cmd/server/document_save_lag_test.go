package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestDocumentSaveHTTPDuringPeerLag(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := apiKeyScopeFixture(t, writer)
	ws := f.data.Workspace.URLKey
	peer := documentDetailPeer(t, config, ws)
	// The peer has already opened its copy and its refresh worker is
	// blocked. Only SQL knows about this document.
	remote := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]string{"title": "Remote"}, ws, http.StatusCreated)
	assertBehind := func() {
		t.Helper()
		state, err := peer.store.WorkspacePeerState(t.Context(), ws)
		if err != nil || state.Current || state.InstalledRevision >= state.MetadataRevision {
			t.Fatalf("expected lagging replica, installed=%d SQL=%d current=%t err=%v", state.InstalledRevision, state.MetadataRevision, state.Current, err)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/documents", peer.createPortfolioDocument)
	mux.HandleFunc("PATCH /api/documents/{id}", peer.updateDocument)
	handler := peer.documentRequestBodies(peer.withColdMetadataRouteMux(mux, peer.authenticate(mux)))
	var token string
	send := func(id, body string, status int) domain.Document {
		t.Helper()
		method, path := http.MethodPost, "/api/documents"
		if id != "" {
			method, path = http.MethodPatch, path+"/"+id
		}
		var sessionReads atomic.Int32
		var refreshed atomic.Bool
		ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
			// Admission reads the session once. The writer must read it
			// again even if logout removed it before it could read settings.
			if strings.Contains(query, "SELECT created_at,expires_at FROM auth_sessions WHERE token_hash=? AND user_id=?") {
				sessionReads.Add(1)
			}
			if documentDetailPeerProbe(query) {
				refreshed.Store(true)
			}
		})
		req := httptest.NewRequestWithContext(ctx, method, f.host.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Workspace-Key", ws)
		for _, cookie := range f.admin.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
			if cookie.Name == sessionCookieName {
				token = cookie.Value
			}
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != status || sessionReads.Load() < 2 || refreshed.Load() {
			t.Fatalf("%s %s got %d want %d session reads=%d peer read=%t", method, path, w.Code, status, sessionReads.Load(), refreshed.Load())
		}
		var doc domain.Document
		if status < 300 {
			if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil || doc.ID == "" {
				t.Fatalf("missing saved document: %v", err)
			}
		}
		return doc
	}
	assertBehind()
	saved := send(remote.ID, `{"title":"Edited here","content":"Updated body"}`, http.StatusOK)
	if saved.ID != remote.ID || saved.Title != "Edited here" || saved.Content != "Updated body" || saved.Version != remote.Version+1 {
		t.Fatal("lagging replica did not return the committed edit")
	}
	assertBehind()
	created := send("", `{"title":"Draft","projectIds":["scope-allowed-project"]}`, http.StatusCreated)
	id := created.ID
	renamed := send(id, `{"title":"Published"}`, http.StatusOK)
	read, err := peer.store.BeginIssueReadSnapshot(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	grant, err := read.DocumentSaveAccess(ws, f.data.Viewer.ID, id, nil)
	read.Close()
	if err != nil || len(grant.Documents) != 1 || grant.Documents[0].Version != renamed.Version {
		t.Fatalf("read edited grant: %v, records=%d", err, len(grant.Documents))
	}
	edited := send(id, `{"content":"Body"}`, http.StatusOK)
	moved := send(id, `{"teamIds":["scope-public"],"projectIds":[],"issueId":""}`, http.StatusOK)
	archived := send(id, `{"archived":true}`, http.StatusOK)
	restored := send(id, `{"archived":false}`, http.StatusOK)
	if renamed.Title != "Published" || edited.Content != "Body" || len(moved.TeamIDs) != 1 || len(moved.ProjectIDs) != 0 ||
		archived.ArchivedAt == nil || restored.ArchivedAt != nil || restored.Version != created.Version+5 ||
		restored.Content != edited.Content || restored.Title != renamed.Title {
		t.Fatal("save response lost a committed change")
	}
	assertBehind()
	defer store.SetResidentWriteBeforeCommitForTesting(func() {
		if err := writer.Logout(t.Context(), token); err != nil {
			t.Fatal(err)
		}
	})()
	send(id, `{"title":"revoked"}`, http.StatusUnauthorized)
}

// A standalone server has no peer refresh worker. A committed edit that
// could not replace a stale copy must be visible on the very next read.
func TestDocumentSaveStandaloneReadback(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	owner := openScaleServerTestStore(t, config)
	data, err := owner.CreateWorkspace(t.Context(), "Local readback", idgen.New("local-readback-"), "us")
	if err != nil {
		t.Fatal(err)
	}
	ws := data.Workspace.URLKey
	resources := platformDatabaseFixtureScaleTrackResources(t, owner)
	resources.workspaces = append(resources.workspaces, ws)
	service := &server{store: openScaleServerTestStore(t, config), authDisabled: true, uploadPath: t.TempDir(), realtime: newRealtimeHub()}
	cleanupTestServer(t, service)
	const id = "document_standalone_readback"
	err = owner.MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(t.Context(), data.Viewer)), ws, "document.test.seed", "", nil, func(data *domain.Bootstrap) error {
		data.Documents = append(data.Documents, domain.Document{ID: id, Title: "Earlier", Creator: data.Viewer, Version: 1})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("PATCH /api/documents/{id}", service.updateDocument)
	handler := service.documentRequestBodies(service.withColdMetadataRouteMux(mux, service.authenticate(mux)))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, "/api/documents/"+id, strings.NewReader(`{"title":"Saved"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Workspace-Key", ws)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !service.store.WorkspaceUnpublished(ws) {
		t.Fatalf("save status=%d unpublished=%t", w.Code, service.store.WorkspaceUnpublished(ws))
	}
	if err := service.ensureCurrentWorkspace(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	var title string
	err = service.store.WithColdMetadataRead(t.Context(), "server/oauth_authorized_applications.go:listAuthorizedApplications", func(_ context.Context, facade *store.SQLiteStore) error {
		data, _ := facade.WorkspaceMetadata(ws)
		for _, doc := range data.Documents {
			if doc.ID == id {
				title = doc.Title
			}
		}
		return nil
	})
	if err != nil || title != "Saved" || service.store.WorkspaceUnpublished(ws) {
		t.Fatalf("standalone read title=%q unpublished=%t err=%v", title, service.store.WorkspaceUnpublished(ws), err)
	}
}

// No peer or later write can repair these copies. Even a previous skipped
// install must not make a second editor wait for the workspace lock.
func TestDocumentSaveStandaloneLocked(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	data, err := repo.CreateWorkspace(t.Context(), "Local documents", idgen.New("local-save-"), "us")
	if err != nil {
		t.Fatal(err)
	}
	resources := platformDatabaseFixtureScaleTrackResources(t, repo)
	resources.workspaces = append(resources.workspaces, data.Workspace.URLKey)
	client := &http.Client{}
	ws := data.Workspace.URLKey
	const count = 11
	var docs [count]domain.Document
	err = repo.MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(t.Context(), data.Viewer)), ws, "document.test.seed", "", nil, func(seed *domain.Bootstrap) error {
		for i := range docs {
			id, project := fmt.Sprintf("document_locked_%d", i), fmt.Sprintf("project_locked_%d", i)
			docs[i] = domain.Document{ID: id, Title: "Before", Content: "Old body", Creator: data.Viewer, Version: 1, ProjectIDs: []string{project}}
			seed.Documents = append(seed.Documents, docs[i])
			seed.Projects = append(seed.Projects, domain.Project{
				ID: project, Name: project, TeamIDs: []string{data.Teams[0].ID}, Status: data.ProjectStatuses[0],
				Resources: []domain.ProjectResource{{ID: id, ProjectID: project, Type: "document", Title: "Before", URL: "/" + ws + "/document/" + id}},
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	service := &server{store: repo, authDisabled: true, uploadPath: t.TempDir()}
	host := httptest.NewServer(newTestHandler(t, service))
	t.Cleanup(host.Close)
	if err := service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	base := host.URL + "/api/"
	for _, batch := range [][]domain.Document{docs[:1], docs[1:]} {
		t.Run(fmt.Sprintf("saves=%d", len(batch)), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			unlock := repo.HoldWriteLockForTesting()
			defer unlock()
			if len(batch) > 1 {
				status, _, err := activationRequest[domain.Document](ctx, client, http.MethodPatch, base+"documents/"+batch[0].ID, ws, map[string]string{"title": "Intermediate"})
				if status != http.StatusOK || err != nil || !repo.WorkspaceUnpublished(ws) {
					t.Fatalf("prior save status=%d unpublished=%t err=%v", status, repo.WorkspaceUnpublished(ws), err)
				}
			}
			var saves sync.WaitGroup
			start := make(chan struct{})
			for i := range batch {
				doc := &batch[i]
				doc.Title, doc.Content = "Saved "+doc.ID, "Body "+doc.ID
				saves.Go(func() {
					<-start
					input := map[string]string{"title": doc.Title, "content": doc.Content}
					status, result, err := activationRequest[domain.Document](ctx, client, http.MethodPatch, base+"documents/"+doc.ID, ws, input)
					if status != http.StatusOK || err != nil || result.ID != doc.ID || result.Title != doc.Title || result.Content != doc.Content {
						t.Errorf("save %s while locked status=%d err=%v", doc.ID, status, err)
					}
				})
			}
			close(start)
			saves.Wait()
			unlock()
			if t.Failed() {
				return
			}
			if !repo.WorkspaceUnpublished(ws) {
				t.Fatal("missing unpublished save")
			}
			for _, doc := range batch {
				got := authRequest[domain.Document](t, client, http.MethodGet, base+"documents/"+doc.ID, nil, ws, http.StatusOK)
				if got.ID != doc.ID || got.Title != doc.Title || got.Content != doc.Content || repo.WorkspaceUnpublished(ws) {
					t.Errorf("detail did not publish %s", doc.ID)
				}
				project := authRequest[domain.Project](t, client, http.MethodGet, base+"projects/"+doc.ProjectIDs[0], nil, ws, http.StatusOK)
				if !slices.ContainsFunc(project.Resources, func(link domain.ProjectResource) bool { return link.ID == doc.ID && link.Title == doc.Title }) {
					t.Errorf("project missing updated link to %s", doc.ID)
				}
			}
			list := authRequest[[]domain.Document](t, client, http.MethodGet, base+"documents", nil, ws, http.StatusOK)
			for _, doc := range batch {
				if !slices.ContainsFunc(list, func(got domain.Document) bool { return got.ID == doc.ID && got.Title == doc.Title && got.Content == doc.Content }) {
					t.Errorf("list missing updated %s", doc.ID)
				}
			}
		})
	}
}

// Move either workspace policy or the target row before every commit.
// Only a stale version supplied by the client requires reconciliation.
func TestDocumentSaveExhaustedAdmission(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	ws := f.data.Workspace.URLKey
	doc := authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents", map[string]string{"title": "Original"}, ws, http.StatusCreated)
	peer := documentDetailPeer(t, config, ws)
	mux := http.NewServeMux()
	mux.HandleFunc("PATCH /api/documents/{id}", peer.updateDocument)
	handler := peer.documentRequestBodies(peer.withColdMetadataRouteMux(mux, peer.authenticate(mux)))
	patch := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, f.host.URL+"/api/documents/"+doc.ID, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Workspace-Key", ws)
		for _, cookie := range f.admin.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}
	t.Run("policy", func(t *testing.T) {
		attempts := 0
		defer store.SetResidentWriteBeforeCommitForTesting(func() {
			attempts++
			ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), f.data.Viewer))
			if err := repo.MutateWorkspace(ctx, ws, "test.policy", "", nil, func(data *domain.Bootstrap) error {
				key := fmt.Sprintf("LAG%d", attempts)
				data.Teams = append(data.Teams, domain.Team{ID: "team_" + key, Key: key, Name: key, Private: true})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})()
		w := patch(`{"title":"Uncommitted"}`)
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" || attempts != 2 {
			t.Fatalf("status=%d retry=%q attempts=%d", w.Code, w.Header().Get("Retry-After"), attempts)
		}
		got := authRequest[domain.Document](t, f.admin, http.MethodGet, f.host.URL+"/api/documents/"+doc.ID, nil, ws, http.StatusOK)
		if got.Title != doc.Title || got.Version != doc.Version {
			t.Fatal("an edit committed despite an authorization change")
		}
	})
	t.Run("same document", func(t *testing.T) {
		intervening := false
		attempts := 0
		defer store.SetResidentWriteBeforeCommitForTesting(func() {
			if intervening {
				return
			}
			intervening = true
			attempts++
			other := patch(fmt.Sprintf(`{"title":"Other %d"}`, attempts))
			if other.Code != http.StatusOK {
				t.Fatalf("competing save status=%d", other.Code)
			}
			intervening = false
		})()
		w := patch(`{"title":"Uncommitted"}`)
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" || attempts < 2 {
			t.Fatalf("status=%d retry=%q attempts=%d", w.Code, w.Header().Get("Retry-After"), attempts)
		}
		stale := patch(fmt.Sprintf(`{"title":"Stale","expectedVersion":%d}`, doc.Version))
		if stale.Code != http.StatusConflict {
			t.Fatalf("stale version status=%d", stale.Code)
		}
	})
}
