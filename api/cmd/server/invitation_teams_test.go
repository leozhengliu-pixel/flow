package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// An invitation of any role names the teams the invitee joins on accepting. Workspace admins may use any team;
// anyone else is held to the rule for adding a member to a team directly, so a member who may invite cannot put
// someone into a private team they are not on.
func TestInvitationTeamsApplyToEveryRoleAndRespectTheInviter(t *testing.T) {
	server := newSingleAuthServer(t)
	admin := peerAdmin(t, server.URL)
	base := server.URL + "/api/workspaces/test-workspace"
	open := authRequest[domain.Team](t, admin, http.MethodPost, base+"/teams", map[string]any{"name": "Invite Open", "key": "IOPN"}, "", http.StatusCreated)
	other := authRequest[domain.Team](t, admin, http.MethodPost, base+"/teams", map[string]any{"name": "Invite Other", "key": "IOTH"}, "", http.StatusCreated)
	private := authRequest[domain.Team](t, admin, http.MethodPost, base+"/teams", map[string]any{"name": "Invite Private", "key": "IPRV", "private": true}, "", http.StatusCreated)
	authRequest[domain.WorkspaceSettings](t, admin, http.MethodPatch, server.URL+"/api/workspace/preferences", map[string]any{"invitePermission": "members"}, "", http.StatusOK)

	teamsOf := func(userID string) []string {
		bootstrap := authRequest[domain.Bootstrap](t, admin, http.MethodGet, server.URL+"/api/bootstrap", nil, "test-workspace", http.StatusOK)
		teams := []string{}
		for _, member := range bootstrap.TeamMembers {
			if member.UserID == userID {
				teams = append(teams, member.TeamID)
			}
		}
		slices.Sort(teams)
		return teams
	}
	invitedByAdmin := func(role string, emails []string, teams ...string) []domain.Invitation {
		return authRequest[[]domain.Invitation](t, admin, http.MethodPost, base+"/invitations", map[string]any{"emails": emails, "role": role, "teamIds": teams}, "", http.StatusCreated)
	}
	join := func(name, email, role string, teams ...string) (*http.Client, domain.User) {
		client, user := verifiedAuthClient(t, server.URL, name, email)
		invitations := invitedByAdmin(role, []string{user.Email}, teams...)
		authRequest[domain.WorkspaceMembership](t, client, http.MethodPost, server.URL+"/api/invitations/accept", map[string]string{"token": invitations[0].Token}, "", http.StatusOK)
		return client, user
	}

	// A Member (and an Admin) invitation carries its teams, private ones included for an admin inviter.
	_, member := join("Invited Member", "invited-member@example.com", "member", open.ID, private.ID)
	want := []string{open.ID, private.ID}
	slices.Sort(want)
	if teams := teamsOf(member.ID); !slices.Equal(teams, want) {
		t.Fatalf("a member invited with teams joins them on accepting: %v, want %v", teams, want)
	}
	_, admin2 := join("Invited Admin", "invited-admin@example.com", "admin", other.ID)
	if teams := teamsOf(admin2.ID); !slices.Equal(teams, []string{other.ID}) {
		t.Fatalf("an admin invited with a team joins it: %v", teams)
	}
	repeated := invitedByAdmin("member", []string{"repeat@example.com"}, open.ID, open.ID, "")
	if !slices.Equal(repeated[0].TeamIDs, []string{open.ID}) {
		t.Fatalf("repeated and empty team ids are dropped: %v", repeated[0].TeamIDs)
	}

	// A member who may invite is on the open team, not the private one.
	inviterClient, inviter := join("Inviter", "inviter@example.com", "member", open.ID)
	sent := 0
	invite := func(status int, teams ...string) {
		sent++
		authRequest[any](t, inviterClient, http.MethodPost, base+"/invitations", map[string]any{"emails": []string{fmt.Sprintf("from-member-%d@example.com", sent)}, "role": "member", "teamIds": teams}, "", status)
	}
	invite(http.StatusCreated, open.ID)
	// A team that is not in the workspace is not a team, and one the inviter is
	// not shown answers the same.
	invite(http.StatusBadRequest, "team_missing")
	invite(http.StatusBadRequest, private.ID)
	invite(http.StatusBadRequest, open.ID, private.ID)
	// Nothing was left behind by the refused invitations.
	bootstrap := authRequest[domain.Bootstrap](t, admin, http.MethodGet, server.URL+"/api/bootstrap", nil, "test-workspace", http.StatusOK)
	for _, pending := range bootstrap.Invitations {
		if pending.InviterID == inviter.ID && slices.Contains(pending.TeamIDs, private.ID) {
			t.Fatalf("a refused invitation was stored: %+v", pending)
		}
	}
}

func TestInvitationAdministrativeRoles(t *testing.T) {
	host := newSingleAuthServer(t)
	admin := peerAdmin(t, host.URL)
	member, user := verifiedAuthClient(t, host.URL, "Inviter", "inviter@example.com")
	url := host.URL + "/api/workspaces/test-workspace/invitations"
	send := func(client *http.Client, status int, role string, emails ...string) []domain.Invitation {
		return authRequest[[]domain.Invitation](t, client, http.MethodPost, url, map[string]any{"emails": emails, "role": role}, "", status)
	}
	invite := send(admin, http.StatusCreated, "member", user.Email)[0]
	authRequest[domain.WorkspaceMembership](t, member, http.MethodPost, host.URL+"/api/invitations/accept", map[string]string{"token": invite.Token}, "", http.StatusOK)
	authRequest[domain.WorkspaceSettings](t, admin, http.MethodPatch, host.URL+"/api/workspace/preferences", map[string]any{"invitePermission": "members"}, "", http.StatusOK)
	for _, role := range []string{"admin", "owner"} {
		authRequest[any](t, member, http.MethodPost, url, map[string]any{"emails": []string{"a@example.com", "b@example.com"}, "role": role}, "", http.StatusForbidden)
		pending := send(admin, http.StatusCreated, role, role+"@example.com")[0]
		resend := url + "/" + pending.ID + "/resend"
		authRequest[any](t, member, http.MethodPost, resend, nil, "", http.StatusForbidden)
		authRequest[domain.Invitation](t, admin, http.MethodPost, resend, nil, "", http.StatusOK)
	}
}

func TestInvitationWriteResponses(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	ws := f.data.Workspace
	client, inviter := resourceAccessScaleJoin(t, f, "Inviter", idgen.New("inviter-")+"@example.test", "admin")
	url := f.host.URL + "/api/workspaces/" + ws.URLKey + "/invitations"
	send := func(client *http.Client, path, body string, answer func() error) *httptest.ResponseRecorder {
		t.Helper()
		var inserted atomic.Bool
		var commits atomic.Int32
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.HasPrefix(q, "INSERT INTO workspace_invitations(") {
				inserted.Store(true)
			}
		})
		defer repo.SetObservedCommitAnswerForTesting(func() error {
			if inserted.Swap(false) {
				commits.Add(1)
				return answer()
			}
			return nil
		})()
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Workspace-Key", ws.URLKey)
		for _, cookie := range client.Jar.Cookies(r.URL) {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(w, r)
		if commits.Load() != 1 {
			t.Fatalf("invitation commits=%d status=%d", commits.Load(), w.Code)
		}
		return w
	}
	// Both addresses passed the request check. Change the inviter's role
	// between their two transactions.
	w := send(client, url, `{"role":"admin","emails":["first@example.test","second@example.test"]}`, func() error {
		return repo.UpdateMemberRole(t.Context(), ws.ID, inviter.ID, "member")
	})
	if w.Code != http.StatusForbidden {
		t.Errorf("role changed: status=%d", w.Code)
	}
	items, err := repo.ListInvitations(t.Context(), ws.ID)
	if err != nil || slices.ContainsFunc(items, func(item domain.Invitation) bool { return item.Email == "second@example.test" }) {
		t.Fatalf("check refused invitation: %v", err)
	}
	pending, err := repo.Invite(t.Context(), ws.ID, f.data.Viewer.ID, "pending@example.test", "member", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ path, body string }{
		{url, `{"emails":["new@example.test"]}`},
		{url + "/" + pending.ID + "/resend", ""},
	} {
		w := send(f.admin, tc.path, tc.body, func() error { return context.DeadlineExceeded })
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "" ||
			!strings.Contains(w.Body.String(), "write_unconfirmed") || !strings.Contains(w.Body.String(), writeUnconfirmedMessage) || strings.Contains(w.Body.String(), store.ErrCommitOutcomeUnknown.Error()) || strings.Contains(w.Body.String(), context.DeadlineExceeded.Error()) {
			t.Errorf("commit reply: status=%d retry=%q, expected an unconfirmed write", w.Code, w.Header().Get("Retry-After"))
		}
	}
}

func TestInvitationLookupOutage(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	s := &server{store: repo}
	user, workspace := f.data.Viewer, f.data.Workspace
	invite, err := repo.Invite(t.Context(), workspace.ID, user.ID, user.Email, "member", nil)
	if err != nil {
		t.Fatal(err)
	}
	preview := func(ctx context.Context, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil)
		r.SetPathValue("token", token)
		w := httptest.NewRecorder()
		s.invitationPreview(w, r)
		return w
	}
	if w := preview(t.Context(), "missing"); w.Code != http.StatusNotFound {
		t.Errorf("missing invitation returned %d", w.Code)
	}
	assertDatabaseOutage(t, preview(interruptStoreLookup(t, t.Context(), ".InvitationPreview"), invite.Token))
	repo.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, run func() error) error { return run() }))
	defer repo.SetWorkspaceCoordinator(nil)
	for _, method := range []string{".AcceptInvitationWithChanges", ".authUserByID", ".currentWorkspaceByID"} {
		t.Run(method, func(t *testing.T) {
			ctx := interruptStoreLookup(t, context.WithValue(t.Context(), authUserContextKey{}, user), method)
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", strings.NewReader(fmt.Sprintf(`{"token":%q}`, invite.Token)))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			s.acceptInvitation(w, r)
			assertDatabaseOutage(t, w)
		})
	}
	if _, err := repo.PendingInvitation(interruptStoreLookup(t, t.Context(), ".PendingInvitation"), workspace.ID, invite.ID); !errors.Is(err, store.ErrDatabaseUnavailable) {
		t.Errorf("pending invitation lookup returned %v", err)
	}
	if w := preview(t.Context(), invite.Token); w.Code != http.StatusOK {
		t.Errorf("invitation after recovery returned %d", w.Code)
	}
}
