package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// An access that the authorization of a request kept answers for the same
// principal, workspace and credential only, and only while nothing has changed.
func TestKeptAccessAnswersForItsCaller(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	service, repository, key := f.peers.servers[0], f.peers.stores[0], f.data.Workspace.URLKey
	_, first := resourceAccessScaleJoin(t, f.scalePlatformFixture, "First", idgen.New("kept-first-")+"@example.test", "member", f.public, f.private)
	_, second := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Second", idgen.New("kept-second-")+"@example.test", "member", f.public)
	_, installed := f.applicationIn(t, []string{f.public}, "read", "write")
	other, err := f.repository.CreateWorkspace(store.ContextWithActor(t.Context(), f.data.Viewer), "Other workspace", idgen.New("kept-other-"), "us")
	if err != nil {
		t.Fatal(err)
	}
	f.resources.workspaces = append(f.resources.workspaces, other.Workspace.URLKey)

	ctx, finish := beginMetadataOutputReads(t.Context())
	defer finish()
	resolve := func(user string, credential *domain.APIKey) store.AccessContext {
		t.Helper()
		access, err := repository.ResolveAccess(ctx, key, user, credential)
		if err != nil {
			t.Fatal(err)
		}
		return access
	}
	request := func(user, workspace string, credential *domain.APIKey) *http.Request {
		ctx := context.WithValue(ctx, authUserContextKey{}, domain.User{ID: user})
		ctx = context.WithValue(ctx, workspaceKeyContextKey{}, workspace)
		if credential != nil {
			ctx = context.WithValue(ctx, apiKeyContextKey{}, *credential)
		}
		return httptest.NewRequest(http.MethodPatch, "/api/projects/any", nil).WithContext(ctx)
	}
	statements := func(r *http.Request) (views []store.AccessContext, count int64, err error) {
		var n atomic.Int64
		views, err = service.editViews(store.WithSQLStatementObserver(r.Context(), func(string) { n.Add(1) }), r, nil)
		return views, n.Load(), err
	}
	shows := func(view store.AccessContext, team string) bool {
		return linkChanges{views: []store.AccessContext{view}}.showsTeam(team)
	}
	narrow := domain.APIKey{ID: "narrow", TeamRestriction: "selected", TeamIDs: []string{f.public}, Scopes: []string{"read", "write"}}

	r := request(first.ID, key, nil)
	keepAccess(r, key, resolve(first.ID, nil))
	views, confirmed, err := statements(r)
	if err != nil || len(views) != 1 || views[0].PrincipalID != first.ID || !shows(views[0], f.private) || confirmed != 1 {
		t.Fatalf("the caller's own access: %d statements, %v", confirmed, err)
	}
	for _, test := range []struct {
		when, user, workspace string
		credential            *domain.APIKey
	}{{"another person", second.ID, key, nil}, {"another key", first.ID, key, &narrow}} {
		r := request(test.user, test.workspace, test.credential)
		keepAccess(r, key, resolve(first.ID, nil))
		views, _, err := statements(r)
		if err != nil || len(views) != 1 || views[0].PrincipalID != test.user || !views[0].MatchesCredential(test.credential) || shows(views[0], f.private) {
			t.Errorf("%s is shown the private team, or %v", test.when, err)
		}
	}
	r = request(first.ID, other.Workspace.URLKey, nil)
	keepAccess(r, key, resolve(first.ID, nil))
	if _, _, err := statements(r); !errors.Is(err, store.ErrAuthForbidden) {
		t.Errorf("another workspace: %v", err)
	}
	if _, count, err := statements(request(first.ID, key, nil)); err != nil || count <= confirmed {
		t.Errorf("another request reads %d statements, %v", count, err)
	}

	// An application that acts for a person has two accesses. Neither answers for
	// the other, also when the authorization kept only one.
	actor := mcpActor{WorkspaceKey: key, User: domain.User{ID: installed.SubjectUserID}, APIKey: installed, AuthorizationUserID: first.ID}
	for _, kept := range [][]string{{installed.SubjectUserID, first.ID}, {first.ID}, {installed.SubjectUserID}} {
		r := request(installed.SubjectUserID, key, &installed)
		r = r.WithContext(context.WithValue(r.Context(), internalRequesterAuthorizationKey{}, internalRequesterAuthorization{service: service, actor: actor}))
		for _, principal := range kept {
			keepAccess(r, key, resolve(principal, &installed))
		}
		views, _, err := statements(r)
		if err != nil || len(views) != 2 || views[0].PrincipalID != installed.SubjectUserID || views[1].PrincipalID != first.ID {
			t.Errorf("kept %v: %d accesses, %v", kept, len(views), err)
		}
	}

	r = request(first.ID, key, nil)
	keepAccess(r, key, resolve(first.ID, nil))
	if err := f.peers.stores[1].SetTeamMembership(t.Context(), f.data.Workspace.ID, f.private, first.ID, "member", false); err != nil {
		t.Fatal(err)
	}
	if views, _, err := statements(r); err != nil || shows(views[0], f.private) {
		t.Errorf("after the membership ended the private team is shown, or %v", err)
	}
}

// The registration of an application can be stored in another workspace, whose
// policy epoch then moves when it changes. Its access is resolved in full.
func TestKeptAccessOfForeignApplication(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	repository := f.peers.stores[0]
	other, err := f.repository.CreateWorkspace(store.ContextWithActor(t.Context(), f.data.Viewer), "Home workspace", idgen.New("kept-home-"), "us")
	if err != nil {
		t.Fatal(err)
	}
	f.resources.workspaces = append(f.resources.workspaces, other.Workspace.URLKey)
	ctx, finish := beginMetadataOutputReads(t.Context())
	defer finish()
	for _, home := range []string{f.key, other.Workspace.URLKey} {
		client := idgen.New("flow_client_kept_")
		registration := func(change func(*domain.Bootstrap)) {
			t.Helper()
			if err := repository.MutateWorkspace(workspaceFixtureContext(t.Context()), home, "test.registration", client, nil, func(data *domain.Bootstrap) error {
				change(data)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		registration(func(data *domain.Bootstrap) {
			data.OAuthApplications = append(data.OAuthApplications, domain.OAuthApplication{ID: idgen.New("kept-app-"), ClientID: client, Name: "Kept", Scopes: []string{"read", "write"}, PublicEnabled: true})
		})
		app, err := repository.InstallApplication(workspaceFixtureContext(t.Context()), f.key, domain.ApplicationInstallation{ClientID: client, Name: "Kept", Active: true, InstalledBy: f.data.Viewer.ID, TeamIDs: []string{f.public}, Scopes: []string{"read", "write"}}, "")
		if err != nil {
			t.Fatal(err)
		}
		f.resources.appUsers = append(f.resources.appUsers, struct{ workspace, id string }{f.key, app.UserID})
		access, err := repository.ResolveAccess(ctx, f.key, app.UserID, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, confirmed, err := repository.ConfirmAccess(ctx, access); err != nil || confirmed != (home == f.key) {
			t.Errorf("registered here %v: confirmed %v, %v", home == f.key, confirmed, err)
		}
		registration(func(data *domain.Bootstrap) {
			data.OAuthApplications = slices.DeleteFunc(data.OAuthApplications, func(a domain.OAuthApplication) bool { return a.ClientID == client })
		})
		if _, confirmed, err := repository.ConfirmAccess(ctx, access); err != nil || confirmed {
			t.Errorf("registered here %v: confirmed %v after the registration went, %v", home == f.key, confirmed, err)
		}
	}
}
