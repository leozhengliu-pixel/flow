package main

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// Without authentication no handler can pick the caller's first team, so the
// create itself fills it in.
func TestProjectCreateWithoutAuthenticationUsesFirstTeam(t *testing.T) {
	f := apiKeyScopeFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
	if !f.repository.SmallRecordWritesEnabled() {
		t.Fatal("bounded project writer disabled")
	}
	projects := func() ([]domain.Project, string) {
		data, ok := f.repository.BootstrapForContext(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey)
		if !ok || len(data.Teams) < 2 {
			t.Fatal("workspace fixture is missing")
		}
		return data.Projects, data.Teams[0].ID
	}
	_, first := projects()
	// The request acts as the workspace's owner. The default viewer of a shared
	// test database can be a deleted account of another test.
	viewer := f.data.Viewer
	ctx := context.WithValue(t.Context(), workspaceKeyContextKey{}, f.data.Workspace.URLKey)
	ctx = store.ContextWithActor(context.WithValue(ctx, authUserContextKey{}, viewer), viewer)
	ctx, finish := beginMetadataOutputReads(store.WithColdWork(ctx, "request without authentication"))
	defer finish()
	service := &server{store: f.repository, uploadPath: t.TempDir(), authDisabled: true}
	response := httptest.NewRecorder()
	service.createProject(response, httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/projects", strings.NewReader(`{"name":"Without a team"}`)))
	var created domain.Project
	if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil || response.Code != http.StatusCreated || !slices.Equal(created.TeamIDs, []string{first}) {
		t.Fatalf("status=%d teams=%v, want %s: %s", response.Code, created.TeamIDs, first, response.Body)
	}
	stored, _ := projects()
	index := slices.IndexFunc(stored, func(project domain.Project) bool { return project.ID == created.ID })
	if index < 0 || !slices.Equal(stored[index].TeamIDs, []string{first}) {
		t.Fatalf("stored projects = %+v", stored)
	}
}

// Without sign-in every team is open, one that the default viewer never joined
// included. A team that does not exist is a wrong request, not a refusal.
func TestProjectEditsWithoutAuthenticationInAnyTeam(t *testing.T) {
	f := apiKeyScopeFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
	ws, viewer := f.data.Workspace.URLKey, f.data.Viewer
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(t.Context(), viewer)), ws, "test.closed_team", "", nil, func(data *domain.Bootstrap) error {
		data.Teams = append(data.Teams, domain.Team{ID: "closed-team", Key: "CLO", Name: "Closed", Private: true})
		data.TeamSettings["closed-team"] = domain.TeamSettings{TeamID: "closed-team", Access: "private"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	service := &server{store: f.repository, uploadPath: t.TempDir(), authDisabled: true}
	send := func(serverViewer bool, method, path, body string, values map[string]string, handle http.HandlerFunc) *httptest.ResponseRecorder {
		ctx := context.WithValue(t.Context(), workspaceKeyContextKey{}, ws)
		ctx = store.ContextWithActor(context.WithValue(ctx, authUserContextKey{}, viewer), viewer)
		if serverViewer {
			ctx = store.ContextWithServerViewer(ctx, viewer)
		}
		ctx, finish := beginMetadataOutputReads(store.WithColdWork(ctx, "request without authentication"))
		defer finish()
		r := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		for name, value := range values {
			r.SetPathValue(name, value)
		}
		w := httptest.NewRecorder()
		handle(w, r)
		return w
	}
	const closed = `{"name":"In a closed team","teamIds":["closed-team"]}`
	if w := send(false, http.MethodPost, "/api/projects", closed, nil, service.createProject); w.Code != http.StatusForbidden {
		t.Fatalf("an ordinary actor outside the team: %d %s", w.Code, w.Body)
	}
	w := send(true, http.MethodPost, "/api/projects", closed, nil, service.createProject)
	var project domain.Project
	if err := json.Unmarshal(w.Body.Bytes(), &project); err != nil || w.Code != http.StatusCreated || !slices.Equal(project.TeamIDs, []string{"closed-team"}) {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if w := send(true, http.MethodPost, "/api/projects", `{"name":"Nowhere","teamIds":["absent-team"]}`, nil, service.createProject); w.Code != http.StatusBadRequest {
		t.Errorf("unknown team: %d %s", w.Code, w.Body)
	}
	path := "/api/projects/" + project.ID + "/resources"
	w = send(true, http.MethodPost, path, `{"url":"https://example.test/plan"}`, map[string]string{"id": project.ID}, service.createProjectResource)
	var resource domain.ProjectResource
	if err := json.Unmarshal(w.Body.Bytes(), &resource); err != nil || w.Code != http.StatusCreated || resource.ID == "" {
		t.Fatalf("add a link: %d %s", w.Code, w.Body)
	}
	if w := send(true, http.MethodDelete, path+"/"+resource.ID, "", map[string]string{"id": project.ID, "resourceId": resource.ID}, service.deleteProjectResource); w.Code != http.StatusNoContent {
		t.Errorf("remove the link: %d %s", w.Code, w.Body)
	}
}

// outageContext belongs to a request whose database stops answering on demand.
type outageContext struct {
	context.Context
	done chan struct{}
}

func (c *outageContext) Done() <-chan struct{} { return c.done }

func (c *outageContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// projectOutage sends one request whose database fails from its given SQL
// statement on, or never for 0. It reports whether the request ran that many.
func projectOutage(t *testing.T, f scalePlatformFixture, client *http.Client, at int64, method, path, body string, observe func(string)) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	origin, err := url.Parse(f.host.URL)
	if err != nil {
		t.Fatal(err)
	}
	failing := &outageContext{Context: t.Context(), done: make(chan struct{})}
	var statements atomic.Int64
	ctx := store.WithSQLStatementObserver(failing, func(query string) {
		if observe != nil {
			observe(query)
		}
		if statements.Add(1) == at {
			close(failing.done)
			time.Sleep(2 * time.Millisecond) // Let derived contexts end.
		}
	})
	request := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
	for _, cookie := range client.Jar.Cookies(origin) {
		request.AddCookie(cookie)
	}
	response := httptest.NewRecorder()
	f.host.Config.Handler.ServeHTTP(response, request)
	return response, statements.Load() >= at
}

// A lookup that fails says so. Only a caller without a team is told to join one.
func TestProjectCreateDefaultTeamLookup(t *testing.T) {
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t)))
	const body = `{"name":"No team chosen"}`
	var last string
	create := func(client *http.Client, failAt int64) (*httptest.ResponseRecorder, bool) {
		return projectOutage(t, f, client, failAt, http.MethodPost, "/api/projects", body, func(query string) { last = query })
	}
	member, _ := resourceAccessScaleJoin(t, f, "Team person", idgen.New("team-person-")+"@example.test", "member", f.data.Teams[0].ID)
	response, _ := create(member, 0)
	var created domain.Project
	if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil || response.Code != http.StatusCreated || !slices.Equal(created.TeamIDs, []string{f.data.Teams[0].ID}) {
		t.Fatalf("member of one team: status=%d %s", response.Code, response.Body)
	}
	// Members see every public team, so only a private one leaves them without any.
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "test.team_hidden", "", nil, func(data *domain.Bootstrap) error {
		for i := range data.Teams {
			id := data.Teams[i].ID
			settings := data.TeamSettings[id]
			settings.TeamID, settings.Access = id, "private"
			data.Teams[i].Private, data.TeamSettings[id] = true, settings
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	teamless, _ := resourceAccessScaleJoin(t, f, "Teamless person", idgen.New("teamless-")+"@example.test", "member")
	for range 2 { // The second request finds every cache warm, like the failing ones.
		if response, _ := create(teamless, 0); response.Code != http.StatusForbidden || !strings.Contains(response.Body.String(), "Join a team") {
			t.Fatalf("member without a team: status=%d %s", response.Code, response.Body)
		}
	}
	refused := 0
	for at := int64(1); ; at++ {
		response, failed := create(teamless, at)
		if !failed {
			break
		}
		refused++
		if response.Code != http.StatusServiceUnavailable || response.Header().Get("Retry-After") == "" || strings.Contains(response.Body.String(), "Join a team") {
			t.Fatalf("lookup failed at statement %d: status=%d %s; last statement %s", at, response.Code, response.Body, last)
		}
	}
	if refused == 0 {
		t.Fatal("the requests read nothing")
	}
	for name, err := range map[string]error{"lost": driver.ErrBadConn, "refused": syscall.ECONNREFUSED} {
		w := httptest.NewRecorder()
		if !writeAuthCheckFailure(w, fmt.Errorf("read teams: %w", err)) || w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
			t.Errorf("%s connection: status=%d %s", name, w.Code, w.Body)
		}
	}
}
