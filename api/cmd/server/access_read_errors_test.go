package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func codingRoleForTesting(t *testing.T, s *server, workspace, userID string) string {
	t.Helper()
	role, err := s.codingMemberRoleOf(t.Context(), workspace, userID)
	if err != nil {
		t.Fatal(err)
	}
	return role
}

// failInstalledRead refuses one read of a workspace's installed copy.
func failInstalledRead(ctx context.Context, method string) *settingsReadFault {
	fault := failSettingsRead(ctx, method, context.DeadlineExceeded)
	fault.operation = method
	return fault
}

const installedFieldsRead = ".waitLegacyViewLane"

// unreadPasskeys refuses the passkeys of every workspace.
type unreadPasskeys struct {
	context.Context
	fired atomic.Bool
}

func (c *unreadPasskeys) Err() error {
	if calledFrom(".BeginInstalledMetadataRead") && outageInWriter("accountPasskeys") {
		c.fired.Store(true)
		return context.DeadlineExceeded
	}
	return c.Context.Err()
}

// unreadRole refuses the database read inside one store method.
type unreadRole struct {
	context.Context
	method string
	fired  *atomic.Bool
	done   chan struct{}
}

func failRoleRead(ctx context.Context, method string) unreadRole {
	done := make(chan struct{})
	close(done)
	return unreadRole{ctx, method, new(atomic.Bool), done}
}

func (c unreadRole) Done() <-chan struct{} {
	if outageInWriter(c.method) {
		return c.done
	}
	return c.Context.Done()
}

func (c unreadRole) Err() error {
	if outageInWriter(c.method) {
		c.fired.Store(true)
		return context.DeadlineExceeded
	}
	return c.Context.Err()
}

func TestUnreadPasskeyKeepsSecondFactor(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		key, user := f.data.Workspace.URLKey, f.data.Viewer
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.factor", "", nil, func(data *domain.Bootstrap) error {
			data.WorkspaceSettings.RequireTwoFactor = true
			data.Passkeys = append(data.Passkeys, domain.Passkey{ID: idgen.New("passkey_"), UserID: user.ID, Name: "Key", CredentialJSON: "{}"})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		request := func(ctx context.Context, method, path string) *http.Request {
			r := httptest.NewRequest(method, path, strings.NewReader("{}"))
			origin, _ := url.Parse(f.host.URL)
			for _, cookie := range f.admin.Jar.Cookies(origin) {
				r.AddCookie(cookie)
			}
			return r.WithContext(context.WithValue(ctx, authUserContextKey{}, user))
		}
		data, ok := repo.WorkspaceSettingsMetadata(key)
		if !ok {
			t.Fatal("workspace missing")
		}
		const start = "/api/account/passkeys/register/start"
		check := func(name string, allowed bool, w *httptest.ResponseRecorder, status int) {
			t.Helper()
			if allowed || w.Code != status {
				t.Errorf("%s: allowed %v, status %d", name, allowed, w.Code)
			}
		}
		fault, w := &unreadPasskeys{Context: t.Context()}, httptest.NewRecorder()
		checkRead := func(name string) {
			t.Helper()
			if !fault.fired.Swap(false) {
				t.Errorf("%s did not reach the passkey read", name)
			}
		}
		check("policy", f.service.authorizeAuthenticationPolicy(w, request(fault, "POST", start), data, "admin"), w, 503)
		checkRead("policy")
		w = httptest.NewRecorder()
		check("policy after recovery", f.service.authorizeAuthenticationPolicy(w, request(t.Context(), "POST", start), data, "admin"), w, 403)
		if passkeys, err := f.service.accountPasskeys(fault, user.ID); err == nil || len(passkeys) != 0 {
			t.Errorf("expected a read error, got %d passkeys", len(passkeys))
		}
		checkRead("account")
		w = httptest.NewRecorder()
		f.service.beginMFA(w, request(fault, "POST", "/api/account/mfa/start"))
		check("start", false, w, 503)
		checkRead("start")
	}
}

func TestUnreadRoleApprovesNothing(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		key := f.data.Workspace.URLKey
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.member", "", nil, func(data *domain.Bootstrap) error {
			data.Members = []domain.WorkspaceMember{{User: f.data.Viewer, Role: "admin", Status: "active"}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		_, guest := resourceAccessScaleJoin(t, f, "Guest", idgen.New("guest")+"@example.com", "guest", f.data.Teams[0].ID)
		fault := failInstalledRead(t.Context(), installedFieldsRead)
		if role, err := f.service.codingMemberRoleOf(fault, key, guest.ID); err == nil || !fault.fired.Load() {
			t.Errorf("failed read answered role %q", role)
		}
		if role := codingRoleForTesting(t, f.service, key, guest.ID); codingMemberRole(role) {
			t.Errorf("guest has role %q", role)
		}
		if role := codingRoleForTesting(t, f.service, "missing-workspace", guest.ID); codingMemberRole(role) {
			t.Errorf("missing workspace answered role %q", role)
		}
		fault = failInstalledRead(t.Context(), installedFieldsRead)
		if _, err := (codingCommenterResolver{f.service}).ResolveCommenter(fault, key, "", "", "", f.data.Viewer.Email); err == nil || !fault.fired.Load() {
			t.Error("a failed read classified the commenter")
		}
		commenter, err := codingCommenterResolver{f.service}.ResolveCommenter(t.Context(), key, "", "", "", f.data.Viewer.Email)
		if err != nil || !commenter.Member || commenter.UserID != f.data.Viewer.ID {
			t.Errorf("commenter %+v: %v", commenter, err)
		}
	}
}

func TestUnreadLoopRefusesRequest(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		called := 0
		handler := f.service.withLoopRef(func(w http.ResponseWriter, _ *http.Request) { called++ })
		for _, id := range []string{"loop_1", "name-0123456789ab"} {
			serve := func(ctx context.Context) int {
				r := httptest.NewRequest("GET", "/api/loops/"+id, nil)
				r.SetPathValue("id", id)
				ctx = context.WithValue(ctx, workspaceKeyContextKey{}, f.data.Workspace.URLKey)
				w := httptest.NewRecorder()
				handler(w, r.WithContext(context.WithValue(ctx, authUserContextKey{}, f.data.Viewer)))
				return w.Code
			}
			fault := failInstalledRead(t.Context(), installedFieldsRead)
			if code := serve(fault); code != 503 || called != 0 || !fault.fired.Load() {
				t.Errorf("%s: status %d, handler called %d times", id, code, called)
			}
			if serve(t.Context()); called != 1 {
				t.Errorf("%s: handler not called after recovery", id)
			}
			called = 0
		}
	}
}

func TestUnreadAuthorizerKeepsChatEvent(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		data, _ := repo.WorkspaceSettingsMetadata(f.data.Workspace.URLKey)
		viewer := f.data.Viewer.ID
		initiative := domain.ChatInitiativeBinding{Authorization: &domain.ChatInitiativeBindingAuthorization{UserID: viewer}}
		fault := failRoleRead(t.Context(), "WorkspaceRole")
		if valid, err := f.service.chatInitiativeAuthorizerValid(fault, data, initiative, domain.Initiative{}); valid || err == nil || !fault.fired.Load() {
			t.Errorf("failed read answered %v, %v", valid, err)
		}
		if valid, err := f.service.chatInitiativeAuthorizerValid(t.Context(), data, initiative, domain.Initiative{}); !valid || err != nil {
			t.Errorf("administrator: %v, %v", valid, err)
		}
		initiative.Authorization.UserID = "nobody"
		if valid, err := f.service.chatInitiativeAuthorizerValid(t.Context(), data, initiative, domain.Initiative{}); valid || err != nil {
			t.Errorf("unknown person: %v, %v", valid, err)
		}
		team := domain.ChatBinding{TeamID: f.data.Teams[0].ID, Authorization: &domain.ChatBindingAuthorization{UserID: viewer, PrivateTeam: true}}
		fault = failRoleRead(t.Context(), "TeamRole")
		if err := f.service.checkChatBindingAuthorizer(fault, f.data.Workspace.URLKey, team); !accessReadFailed(err) || !fault.fired.Load() {
			t.Errorf("failed read answered %v", err)
		}
		team.Authorization.UserID = "nobody"
		if err := f.service.checkChatBindingAuthorizer(t.Context(), f.data.Workspace.URLKey, team); err == nil || accessReadFailed(err) {
			t.Errorf("unknown person: %v", err)
		}
	}
}

func TestUnreadWorkspaceKeepsTriageJob(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	peer := openScaleServerTestStore(t, config) // Knows no workspace created later.
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
	actor := mcpActor{WorkspaceKey: f.data.Workspace.URLKey}
	ctx := context.WithValue(t.Context(), triageTeamContextKey{}, f.data.Teams[0].ID)
	if query, err := f.service.triageIssueQuery(ctx, actor); err != nil || len(query.AllowedTeamIDs) != 1 {
		t.Fatalf("query %+v: %v", query.AllowedTeamIDs, err)
	}
	if _, err := (&server{store: peer}).triageIssueQuery(ctx, actor); err != store.ErrWorkspaceReloadRace || postCommitTriageObsolete(err) {
		t.Errorf("an unread workspace ended the job: %v", err)
	}
	actor.WorkspaceKey = "missing-workspace"
	if _, err := f.service.triageIssueQuery(ctx, actor); !postCommitTriageObsolete(err) {
		t.Errorf("a missing workspace keeps the job: %v", err)
	}
}

func TestUnreadIssueLeavesPresenceOpen(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]any{"title": "Open", "teamId": f.data.Teams[0].ID}, f.data.Workspace.URLKey, http.StatusCreated).ID
		serve := func(ctx context.Context, id string, list bool) int {
			r := httptest.NewRequest("GET", "/api/realtime/presence?issueId="+id, nil)
			handler := f.service.listPresence
			if !list {
				r = httptest.NewRequest("POST", "/api/realtime/presence?issues=paged", strings.NewReader(`{"clientId":"tab","issueId":"`+id+`"}`))
				handler = f.service.updatePresence
			}
			ctx = context.WithValue(ctx, workspaceKeyContextKey{}, f.data.Workspace.URLKey)
			w := httptest.NewRecorder()
			handler(w, r.WithContext(context.WithValue(ctx, authUserContextKey{}, f.data.Viewer)))
			return w.Code
		}
		for _, list := range []bool{false, true} {
			fault := failRoleRead(t.Context(), "VisibleIssueRecordIDs")
			if code := serve(fault, issue, list); code != 503 || !fault.fired.Load() {
				t.Errorf("list=%v: failed read answered %d", list, code)
			}
			if code := serve(t.Context(), issue, list); code != 200 {
				t.Errorf("list=%v: visible issue answered %d", list, code)
			}
			if code := serve(t.Context(), "missing-issue", list); code != 403 {
				t.Errorf("list=%v: missing issue answered %d", list, code)
			}
		}
	}
}

type unreadLoopPolicy struct {
	error
	fired atomic.Bool
}

func (e *unreadLoopPolicy) Unwrap() error {
	e.fired.Store(true)
	return e.error
}

func TestLoopLookupPropagatesReadErrors(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		key := f.data.Workspace.URLKey
		loop := domain.Loop{ID: idgen.New("loop_"), Name: "Daily", TeamID: f.data.Teams[0].ID, Level: "team", TriggerType: "issue", Status: "draft", OwnerID: f.data.Viewer.ID}
		personalCheck(t, repo.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "loop.created", loop.ID, nil, func(data *domain.Bootstrap) error {
			data.Loops = append(data.Loops, loop)
			return nil
		}))
		ctx := context.WithValue(t.Context(), workspaceKeyContextKey{}, key)
		ctx = context.WithValue(ctx, authUserContextKey{}, f.data.Viewer)
		target := ""
		serve := func(ctx context.Context, method, id string, want int) {
			t.Helper()
			handler, path, body := f.service.getLoop, "/api/loops/"+id, ""
			switch method {
			case "PATCH":
				handler, body = f.service.updateLoop, `{"name":"Updated"}`
			case "POST":
				handler, path, body = f.service.runLoopNow, path+"/runs", target
			}
			r := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
			r.SetPathValue("id", id)
			w := httptest.NewRecorder()
			f.service.withLoopRef(handler)(w, r)
			if want == http.StatusRequestTimeout {
				checkCanceledLoopRead(t, w)
			} else if w.Code != want || w.Body.Len() == 0 {
				t.Errorf("%s %s: got %d, want %d with a body", method, id, w.Code, want)
			}
		}
		slug := domain.LoopSlugID(loop)
		for _, method := range []string{"GET", "POST", "PATCH"} {
			id := loop.ID
			if method == "PATCH" {
				id = slug
			}
			// PostgreSQL and MySQL read the role together with the teams.
			fault := failRoleRead(ctx, "issueQueryViewer")
			serve(fault, method, id, 503)
			if !fault.fired.Load() {
				t.Errorf("%s did not reach team policy", method)
			}
			failure := &unreadLoopPolicy{error: io.ErrUnexpectedEOF}
			unexpected := context.WithValue(ctx, issueRequestAccessKey{}, issueRequestAccess{workspace: key, userID: f.data.Viewer.ID, err: failure})
			serve(unexpected, method, id, 500)
			if !failure.fired.Load() {
				t.Errorf("%s did not check the cached policy error", method)
			}
		}
		read := failInstalledRead(ctx, installedFieldsRead)
		serve(read, "POST", loop.ID, 503)
		canceled := failInstalledRead(ctx, installedFieldsRead)
		canceled.cause = context.Canceled
		serve(canceled, "PATCH", slug, 408)
		if !read.fired.Load() || !canceled.fired.Load() {
			t.Error("expected both metadata reads")
		}
		serve(ctx, "GET", slug, 200)
		serve(ctx, "POST", loop.ID, 400) // A visible event loop needs a target.
		target = `{"entityId":"missing"}`
		issue := failRoleRead(ctx, "IssueRecord")
		serve(issue, "POST", loop.ID, 503)
		if !issue.fired.Load() {
			t.Fatal("expected a target read")
		}
		serve(ctx, "POST", loop.ID, 400)
	}
}
