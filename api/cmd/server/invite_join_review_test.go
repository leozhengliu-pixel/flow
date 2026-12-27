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
