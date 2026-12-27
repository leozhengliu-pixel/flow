package main

import (
	"context"
	"encoding/json"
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

type inviteJoinFixture struct {
	scalePlatformFixture
	db   *scaleDatabase
	link string
	user domain.User
}

func newInviteJoinFixture(t *testing.T, seed func(*domain.Bootstrap, domain.User)) inviteJoinFixture {
	t.Helper()
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	db := &scaleDatabase{config: config, key: f.data.Workspace.URLKey}
	t.Cleanup(func() {
		if db.reader != nil {
			_ = db.reader.Close()
		}
	})
	_, user := platformDatabaseFixtureScaleRegisteredClient(t, f.resources, f.host.URL, "Member", idgen.New("join-")+"@example.test")
	link := idgen.New("link_")
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.join_fixture", "", nil, func(d *domain.Bootstrap) error {
		owner := f.data.Viewer
		d.Users = []domain.User{owner}
		d.Members = []domain.WorkspaceMember{{User: owner, Role: "owner", Status: "active", JoinedAt: d.Workspace.CreatedAt}}
		d.WorkspaceSettings.InviteLinksEnabled = true
		d.WorkspaceInviteLink = &domain.WorkspaceInviteLink{Token: link, Enabled: true, CreatedBy: owner.ID, CreatedAt: d.Workspace.CreatedAt}
		if seed != nil {
			seed(d, user)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return inviteJoinFixture{f, db, link, user}
}

func (f inviteJoinFixture) actor(ctx context.Context) context.Context {
	return store.ContextWithActor(context.WithValue(workspaceFixtureContext(ctx), authUserContextKey{}, f.user), f.user)
}

func (f inviteJoinFixture) join(t *testing.T, wantFull bool) domain.WorkspaceMembership {
	t.Helper()
	var issues atomic.Bool
	ctx := store.WithSQLStatementObserver(f.actor(t.Context()), func(q string) {
		if strings.Contains(q, " issue_records ") {
			issues.Store(true)
		}
	})
	w := httptest.NewRecorder()
	f.service.joinOrganization(w, inviteJoinRequest(ctx, f.scalePlatformFixture, f.link))
	var got domain.WorkspaceMembership
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Workspace.ID != f.data.Workspace.ID || got.Role != "member" || issues.Load() != wantFull {
		t.Fatalf("join status=%d role=%q issue rows=%t", w.Code, got.Role, issues.Load())
	}
	return got
}

func TestInviteJoinLargeDirectory(t *testing.T) {
	for _, n := range []int{44, 45} {
		t.Run(fmt.Sprintf("empty members/%d", n), func(t *testing.T) {
			f := newInviteJoinFixture(t, func(d *domain.Bootstrap, _ domain.User) {
				d.Notifications = []domain.Notification{}
				d.Webhooks = []domain.Webhook{{ID: "invite-hook", Enabled: true, URL: "https://example.invalid", CreatorID: d.Viewer.ID}}
				d.Members = []domain.WorkspaceMember{}
				d.TeamMembers = []domain.TeamMember{{TeamID: d.Teams[0].ID, UserID: d.Viewer.ID, Role: "member", JoinedAt: d.Workspace.CreatedAt}}
				for len(d.Users) < n {
					id := fmt.Sprintf("directory-%d", len(d.Users))
					d.Users = append(d.Users, domain.User{ID: id, Name: id, Email: id + "@example.test"})
				}
			})
			// The link has five properties and the join reads one settings key.
			rows := f.db.query(t, `SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND
				(field IN ('users','members','workspaceInviteLink') OR (field='workspaceSettings' AND record_key='inviteLinksEnabled'))`, f.db.key)
			var count int
			if !rows.Next() || rows.Scan(&count) != nil || count != n+6 {
				rows.Close()
				t.Fatalf("join records = %d, want %d", count, n+6)
			}
			rows.Close()
			if loopRunStartRows(t, f.db, f.db.key).shapes["members"] != "array" {
				t.Fatal("expected split members")
			}
			join := func(full bool) string {
				return inviteJoinOutcome(t, f.scalePlatformFixture, []domain.User{f.user}, f.link, "empty members", 200, 1, 0, full)
			}
			got := join(false)
			metadataReloadSourceExec(t, f.db, "DELETE FROM workspace_memberships WHERE workspace_id=? AND user_id=?", f.data.Workspace.ID, f.user.ID)
			repairFixtureJournal(t, f.repository)
			if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.db.key, "test.join_fixture", "", nil, func(d *domain.Bootstrap) error {
				d.Users = slices.DeleteFunc(d.Users, func(u domain.User) bool { return u.ID == f.user.ID })
				d.Members = []domain.WorkspaceMember{}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if want := join(true); got != want {
				t.Fatal("join result differs", policyFirstDifference(want, got))
			}
		})
	}
	directory := func(n int) func(*domain.Bootstrap, domain.User) {
		return func(d *domain.Bootstrap, _ domain.User) {
			for i := range n {
				d.Users = append(d.Users, domain.User{ID: fmt.Sprintf("directory-%d", i), Name: strings.Repeat("a", 32<<10)})
			}
		}
	}
	t.Run("full writer above scoped capacity", func(t *testing.T) {
		f := newInviteJoinFixture(t, directory(8))
		// The scoped writer has 128 KiB beyond its 2 MiB base at this limit.
		store.LowerMetadataOperationWorkForTesting(t, 17<<20)
		f.join(t, true)
	})
	f := newInviteJoinFixture(t, directory(72))
	rows := f.db.query(t, "SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='users'", f.db.key)
	var n int
	if !rows.Next() || rows.Scan(&n) != nil || n != 73 {
		rows.Close()
		t.Fatal("expected a split directory")
	}
	rows.Close()
	f.join(t, false)
	d, ok, err := f.repository.WorkspaceMetadataFieldsContext(workspaceFixtureContext(t.Context()), f.db.key, "users")
	if err != nil || !ok || len(d.Users) != 74 || userByID(&d, f.user.ID) == nil {
		t.Fatalf("directory after join: %d users, %v", len(d.Users), err)
	}
}

func TestInviteJoinPolicyWork(t *testing.T) {
	f := newInviteJoinFixture(t, nil)
	defer f.repository.SetMetadataWorkLimitForTesting(196 << 20)()
	if f.repository.MetadataWorkLimitForTesting() != 196<<20 {
		t.Fatal("expected bounded work")
	}
	f.join(t, false)
}

func TestInviteJoinWorkspaceIssueCount(t *testing.T) {
	f := newInviteJoinFixture(t, func(d *domain.Bootstrap, _ domain.User) {
		now := d.Workspace.CreatedAt
		d.Issues = nil
		for i := range 20 {
			id := fmt.Sprintf("invite-%d", i)
			d.Issues = append(d.Issues, domain.Issue{ID: id, Number: 100 + i, Identifier: fmt.Sprintf("%s-%d", d.Teams[0].Key, 100+i), Title: id, Team: d.Teams[0], State: d.States[0], Creator: d.Viewer, CreatedAt: now, UpdatedAt: now})
		}
		d.Issues[0].ArchivedAt = &now
	})
	for _, q := range []string{"UPDATE issue_collection_counts SET total=7 WHERE workspace_key=?", "DELETE FROM issue_collection_counts WHERE workspace_key=?"} {
		metadataReloadSourceExec(t, f.db, q, f.db.key)
		if got := f.join(t, false).IssueCount; got != 20 {
			t.Errorf("after %s got %d issues, want 20", q, got)
		}
	}
}

func (f inviteJoinFixture) checkWelcome(t *testing.T) {
	t.Helper()
	d, ok := f.repository.BootstrapForContext(workspaceFixtureContext(t.Context()), f.db.key)
	if !ok || !slices.ContainsFunc(d.Notifications, func(n domain.Notification) bool { return n.RecipientID == f.user.ID && n.Type == "welcomeMessage" }) {
		t.Fatal("expected a welcome notification")
	}
	if u := userByID(&d, f.user.ID); u == nil || u.Name != f.user.Name {
		t.Fatal("expected current directory profile")
	}
}

func TestInviteJoinWelcomeLargeAnnouncement(t *testing.T) {
	f := newInviteJoinFixture(t, func(d *domain.Bootstrap, _ domain.User) {
		d.WorkspaceSettings.WelcomeMessageEnabled = true
		d.WorkspaceSettings.WelcomeMessage = "Welcome"
		d.Settings = map[string]any{"onboardingAnnouncement": map[string]any{"enabled": false, "message": strings.Repeat("a", store.MetadataRecordPageMaxBytes+1)}}
	})
	if _, _, err := f.repository.WorkspaceMetadataScoped(t.Context(), f.db.key, store.MetadataRecordScope{Read: []store.RecordKey{{Kind: "settings", ID: "onboardingAnnouncement"}}}); !errors.Is(err, store.ErrMetadataPageBudget) {
		t.Fatalf("announcement projection: %v", err)
	}
	f.join(t, false)
	f.checkWelcome(t)
}

func TestInvitationWelcomeLockOrder(t *testing.T) {
	f := newInviteJoinFixture(t, func(d *domain.Bootstrap, user domain.User) {
		d.WorkspaceSettings.WelcomeMessageEnabled = true
		d.WorkspaceSettings.WelcomeMessage = "Welcome"
		user.Name = "Earlier"
		d.Users = append(d.Users, user)
	})
	invites := authRequest[[]domain.Invitation](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces/"+f.db.key+"/invitations", map[string]any{"emails": []string{f.user.Email}, "role": "member"}, "", http.StatusCreated)
	var locked, inbox atomic.Bool
	ctx := store.WithSQLStatementArgsObserverForTesting(f.actor(t.Context()), func(q string, args []any) {
		if !strings.Contains(q, "FOR UPDATE") {
			return
		}
		if strings.Contains(q, "FROM workspace_metadata_records") && slices.Contains(args, any("users")) && slices.Contains(args, any(f.user.ID)) {
			locked.Store(true)
		}
		if strings.Contains(q, "FROM workspace_content_records") && slices.Contains(args, any("notification")) {
			inbox.Store(true)
			if !locked.Load() {
				t.Error("expected profile lock before inbox")
			}
		}
	})
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/invitations/accept", strings.NewReader(fmt.Sprintf(`{"token":%q}`, invites[0].Token)))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	f.service.acceptInvitation(w, r)
	if w.Code != 200 {
		t.Fatalf("accept status=%d", w.Code)
	}
	if f.db.config.Driver != "sqlite" && !inbox.Load() {
		t.Fatal("expected locking inbox read")
	}
	f.checkWelcome(t)
}

// The membership row decides access; the directory list is only a copy.
func TestInviteJoinStoresMembership(t *testing.T) {
	for _, tc := range []struct {
		name, role string
		seed       func(*domain.Bootstrap, domain.User)
	}{
		{"new", "member", nil},
		{"empty list", "member", func(d *domain.Bootstrap, _ domain.User) { d.Members = []domain.WorkspaceMember{} }},
		{"listed without membership", "member", func(d *domain.Bootstrap, user domain.User) {
			d.Users = append(d.Users, user)
			d.Members = append(d.Members, domain.WorkspaceMember{User: user, Role: "admin", Status: "active", JoinedAt: d.Workspace.CreatedAt})
		}},
		{"managed guest", "guest", func(d *domain.Bootstrap, _ domain.User) { d.WorkspaceSettings.SCIMEnabled = true }},
		{"managed owner", "member", func(d *domain.Bootstrap, _ domain.User) { d.WorkspaceSettings.SCIMEnabled = true }},
		{"removed by the directory", "", func(d *domain.Bootstrap, _ domain.User) { d.WorkspaceSettings.SCIMEnabled = true }},
		{"deleted in the directory", "", func(d *domain.Bootstrap, _ domain.User) { d.WorkspaceSettings.SCIMEnabled = true }},
		{"invited again", "member", func(d *domain.Bootstrap, _ domain.User) { d.WorkspaceSettings.SCIMEnabled = true }},
		{"complete writer", "member", func(d *domain.Bootstrap, _ domain.User) {
			for i := range 8 {
				d.Users = append(d.Users, domain.User{ID: fmt.Sprintf("directory-%d", i), Name: strings.Repeat("a", 32<<10)})
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newInviteJoinFixture(t, func(d *domain.Bootstrap, user domain.User) {
				d.Notifications = []domain.Notification{}
				d.WorkspaceSettings.WelcomeMessageEnabled = true
				d.WorkspaceSettings.WelcomeMessage = "Welcome"
				if tc.seed != nil {
					tc.seed(d, user)
				}
			})
			ctx, ws := workspaceFixtureContext(t.Context()), f.data.Workspace.ID
			if _, _, err := f.repository.WorkspaceRole(ctx, ws, f.user.ID); !errors.Is(err, store.ErrAuthForbidden) {
				t.Fatalf("membership before joining: %v", err)
			}
			managed := map[string]string{"managed guest": "guest", "managed owner": "owner", "removed by the directory": "owner", "deleted in the directory": "guest", "invited again": "admin"}[tc.name]
			if managed != "" {
				if _, err := f.repository.CreateSCIMToken(ctx, ws, "Directory"); err != nil {
					t.Fatal(err)
				}
				id, provider := idgen.New("identity_"), "scim"
				if tc.name == "deleted in the directory" {
					provider = "scim_deleted"
				}
				metadataReloadSourceExec(t, f.db, "INSERT INTO auth_identities(id,user_id,provider,issuer,subject,identity_key,username,claims_json,created_at,last_login_at) VALUES(?,?,?,?,?,?,'','{}','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')", id, f.user.ID, provider, ws, id, id)
				metadataReloadSourceExec(t, f.db, "INSERT INTO scim_user_roles(workspace_id,user_id,role,updated_at) VALUES(?,?,?,'2026-01-01T00:00:00Z')", ws, f.user.ID, managed)
			}
			if tc.name == "removed by the directory" || tc.name == "invited again" {
				metadataReloadSourceExec(t, f.db, "INSERT INTO workspace_departures(workspace_id,user_id,role,joined_at,left_at) VALUES(?,?,'owner','2026-01-01T00:00:00Z','2026-01-02T00:00:00Z')", ws, f.user.ID)
			}
			if tc.name == "invited again" {
				if _, err := f.repository.Invite(ctx, ws, f.data.Viewer.ID, f.user.Email, "member", nil); err != nil {
					t.Fatal(err)
				}
			}
			repairFixtureJournal(t, f.repository)
			if tc.role == "" {
				w := httptest.NewRecorder()
				f.service.joinOrganization(w, inviteJoinRequest(f.actor(t.Context()), f.scalePlatformFixture, f.link))
				_, _, err := f.repository.WorkspaceRole(ctx, ws, f.user.ID)
				if w.Code != http.StatusForbidden || !errors.Is(err, store.ErrAuthForbidden) {
					t.Fatalf("join status=%d membership: %v", w.Code, err)
				}
				if d, ok, err := f.repository.WorkspaceMetadataFieldsContext(ctx, f.db.key, "users"); err != nil || !ok || userByID(&d, f.user.ID) != nil {
					t.Fatal("a refused person was listed", err)
				}
				return
			}
			if tc.name == "complete writer" {
				store.LowerMetadataOperationWorkForTesting(t, 17<<20)
			}
			for try := range 2 {
				w := httptest.NewRecorder()
				f.service.joinOrganization(w, inviteJoinRequest(f.actor(t.Context()), f.scalePlatformFixture, f.link))
				var got domain.WorkspaceMembership
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Role != tc.role {
					t.Fatalf("join %d status=%d role=%q", try+1, w.Code, got.Role)
				}
				role, status, err := f.repository.WorkspaceRole(ctx, ws, f.user.ID)
				if err != nil || role != tc.role || status != "active" {
					t.Fatalf("join %d stored role=%q status=%q: %v", try+1, role, status, err)
				}
			}
			d, ok := f.repository.BootstrapForContext(ctx, f.db.key)
			if !ok {
				t.Fatal("workspace missing")
			}
			welcomes := 0
			for _, n := range d.Notifications {
				if n.RecipientID == f.user.ID && n.Type == "welcomeMessage" {
					welcomes++
				}
			}
			if welcomes != 1 {
				t.Errorf("welcome notices=%d, want 1", welcomes)
			}
		})
	}
}

func TestInviteJoinRefusesClosedAccount(t *testing.T) {
	f := newInviteJoinFixture(t, nil)
	ctx, ws := workspaceFixtureContext(t.Context()), f.data.Workspace.ID
	metadataReloadSourceExec(t, f.db, "UPDATE auth_users SET active=0 WHERE id=?", f.user.ID)
	repairFixtureJournal(t, f.repository)
	if role, added, err := f.repository.AddInviteLinkMember(ctx, ws, f.user.ID); err == nil || added || role != "" {
		t.Fatalf("closed account got role=%q added=%t: %v", role, added, err)
	}
	if _, _, err := f.repository.WorkspaceRole(ctx, ws, f.user.ID); !errors.Is(err, store.ErrAuthForbidden) {
		t.Fatalf("closed account has a membership: %v", err)
	}
}
