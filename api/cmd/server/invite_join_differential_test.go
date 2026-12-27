package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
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

// The reference runs the full callbacks on the fixture workspace. Peer
// discovery and its second attempt are covered by TestInviteLinkJoinBeforePeerRefresh.
func fullInviteJoin(w http.ResponseWriter, r *http.Request, repo *store.SQLiteStore, ws domain.Workspace, token string) {
	user, ctx := authUser(r), r.Context()
	if erased, err := repo.ErasedFromWorkspace(ctx, ws.ID, user.ID); err != nil || erased {
		if erased {
			err = store.ErrErasedFromWorkspace
		}
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	if _, status, err := repo.WorkspaceRole(ctx, ws.ID, user.ID); err == nil && status != "active" {
		respondMutation(w, store.ErrAuthForbidden, http.StatusOK, nil)
		return
	} else if err != nil && !errors.Is(err, store.ErrAuthForbidden) {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	var answer domain.WorkspaceMembership
	joined := false
	err := repo.MutateWorkspace(ctx, ws.URLKey, "workspace_invite_link.joined", "", nil, func(d *domain.Bootstrap) error {
		if link := d.WorkspaceInviteLink; link == nil || !link.Enabled || link.Token != token {
			return errNotFound
		}
		if !d.WorkspaceSettings.InviteLinksEnabled {
			return errInvalid
		}
		empty := len(d.Members) == 0
		materializeDevelopmentMembers(d)
		if empty {
			for i := range d.Members {
				if d.Members[i].User.ID == user.ID {
					d.Members[i].Role = "member"
				}
			}
		}
		answer = domain.WorkspaceMembership{Workspace: d.Workspace, IssueCount: len(d.Issues)}
		for _, member := range d.Members {
			if member.User.ID == user.ID || strings.EqualFold(member.User.Email, user.Email) {
				if member.Status == "suspended" {
					return errInvalid
				}
				answer.Role, answer.JoinedAt = member.Role, member.JoinedAt
				return nil
			}
		}
		if !slices.ContainsFunc(d.Users, func(u domain.User) bool { return u.ID == user.ID }) {
			d.Users = append(d.Users, user)
		}
		now := time.Now().UTC()
		d.Members = append(d.Members, domain.WorkspaceMember{User: user, Role: "member", Status: "active", JoinedAt: now, LastSeenAt: &now})
		joined, answer.Role, answer.JoinedAt = true, "member", now
		return nil
	})
	if err == errNotFound {
		writeError(w, http.StatusBadRequest, "This invite link is invalid or has expired")
		return
	}
	if err == nil {
		// The stored membership decides access and the answered role.
		var added bool
		answer.Role, added, err = repo.AddInviteLinkMember(ctx, ws.ID, user.ID)
		joined = joined || added
	}
	if err == nil && joined {
		d, ok := repo.WorkspaceMetadata(ws.URLKey)
		_, _, announce := onboardingAnnouncementContent(&d)
		if ok && (announce || d.WorkspaceSettings.WelcomeMessageEnabled && strings.TrimSpace(d.WorkspaceSettings.WelcomeMessage) != "") {
			_ = repo.MutateWorkspace(ctx, ws.URLKey, "notification.welcome_sent", user.ID, nil, func(data *domain.Bootstrap) error {
				now := time.Now().UTC()
				if data.WorkspaceSettings.WelcomeMessageEnabled {
					appendWelcomeNotification(data, user.ID, now)
				}
				appendOnboardingAnnouncement(data, user.ID, now)
				return nil
			})
		}
	}
	respondMutation(w, err, http.StatusOK, answer)
}

func TestInviteJoinDifferential(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	ws, owner := f.data.Workspace, f.data.Viewer
	register := func(name string) domain.User {
		user := (&scaleDatabase{repo: repo}).register(t, name)
		f.resources.users = append(f.resources.users, user)
		return user
	}
	first, second := register("First"), register("Second")
	token := idgen.New("join-")
	ctx := workspaceFixtureContext(t.Context())
	repo.SetWebhookSink(nil)
	for _, tc := range []struct {
		name                   string
		status, joins, notices int
	}{
		{"new", 200, 1, 0}, {"existing owner", 200, 1, 0}, {"welcome and announcement", 200, 1, 2}, {"development", 200, 1, 0},
		{"guest", 200, 1, 0}, {"directory email", 200, 1, 0}, {"managed", 200, 1, 0},
		{"old timestamp", 200, 1, 0}, {"disabled", 400, 0, 0}, {"disabled setting", 400, 0, 0},
		{"replaced", 400, 0, 0}, {"missing", 400, 0, 0}, {"disable during join", 400, 0, 0},
		{"suspended snapshot", 400, 0, 0}, {"two people", 200, 2, 2}, {"same person", 200, 2, 1},
		{"commit reply lost", 503, 1, 0}, {"suspended", 403, 0, 0}, {"removed", 200, 1, 0}, {"erased", 409, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user := first
			if tc.name == "existing owner" {
				user = owner
			}
			if tc.name == "suspended" || tc.name == "removed" || tc.name == "erased" {
				user = register(tc.name)
				if err := repo.EnsureWorkspaceMembership(ctx, ws.ID, user.ID); err != nil {
					t.Fatal(err)
				}
				var err error
				switch tc.name {
				case "suspended":
					err = repo.SuspendMember(ctx, ws.ID, user.ID)
				case "removed":
					err = repo.RemoveMember(ctx, ws.ID, user.ID)
				case "erased":
					err = repo.ErasePersonFromWorkspace(ctx, ws.URLKey, user.ID)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			people := []domain.User{user}
			if tc.name == "two people" {
				people = append(people, second)
			}
			if tc.name == "same person" {
				people = append(people, user)
			}
			db := &scaleDatabase{config: config, key: ws.URLKey}
			db.query(t, "SELECT 1 FROM workspace_states WHERE workspace_key=?", ws.URLKey).Close()
			defer func() { _ = db.reader.Close() }()
			var newcomers []string
			for _, user := range people {
				if _, _, err := repo.WorkspaceRole(ctx, ws.ID, user.ID); errors.Is(err, store.ErrAuthForbidden) {
					newcomers = append(newcomers, user.ID)
				}
			}
			var want string
			for _, full := range []bool{true, false} {
				for _, id := range newcomers {
					metadataReloadSourceExec(t, db, "DELETE FROM workspace_memberships WHERE workspace_id=? AND user_id=?", ws.ID, id)
				}
				repairFixtureJournal(t, repo)
				err := repo.MutateWorkspace(ctx, ws.URLKey, "test.join_fixture", "", nil, func(d *domain.Bootstrap) error {
					d.Users = []domain.User{owner}
					d.Members = []domain.WorkspaceMember{{User: owner, Role: "owner", Status: "active", JoinedAt: ws.CreatedAt}}
					d.TeamMembers = []domain.TeamMember{{TeamID: d.Teams[0].ID, UserID: owner.ID, Role: "member", JoinedAt: ws.CreatedAt}}
					d.Notifications = []domain.Notification{}
					d.Webhooks = []domain.Webhook{{ID: "invite-hook", Enabled: true, URL: "https://example.invalid", CreatorID: owner.ID}}
					d.Issues = []domain.Issue{}
					if tc.name == "existing owner" || tc.name == "welcome and announcement" {
						d.Issues = append(d.Issues, domain.Issue{ID: "invite-issue", Title: "Example", Identifier: d.Teams[0].Key + "-51", Number: 51, Creator: owner, Team: d.Teams[0], State: d.States[0], CreatedAt: ws.CreatedAt, UpdatedAt: ws.CreatedAt})
					}
					d.WorkspaceSettings.InviteLinksEnabled = tc.name != "disabled setting"
					d.WorkspaceSettings.GuestsAllowed = false
					d.WorkspaceSettings.SCIMEnabled = tc.name == "managed"
					d.WorkspaceSettings.WelcomeMessageEnabled = tc.notices > 0 || tc.name == "commit reply lost" || tc.name == "guest"
					d.WorkspaceSettings.WelcomeMessage = "Welcome"
					d.WorkspaceSettings.WelcomeMessageEditedByID = owner.ID
					if d.Settings == nil {
						d.Settings = map[string]any{}
					}
					d.Settings["onboardingAnnouncement"] = map[string]any{"enabled": tc.name == "welcome and announcement", "title": "News", "message": "Hello"}
					d.WorkspaceInviteLink = &domain.WorkspaceInviteLink{Token: token, Enabled: tc.name != "disabled", CreatedBy: owner.ID, CreatedAt: ws.CreatedAt}
					switch tc.name {
					case "development":
						d.Members, d.TeamMembers = nil, nil
					case "missing":
						d.WorkspaceInviteLink = nil
					case "old timestamp":
						d.WorkspaceInviteLink.CreatedAt = time.Unix(1, 0).UTC()
					case "replaced":
						d.WorkspaceInviteLink.Token = token + "-new"
					case "guest", "directory email", "managed", "suspended snapshot":
						m := domain.WorkspaceMember{User: user, Role: "guest", Status: "active", JoinedAt: ws.CreatedAt}
						if tc.name == "managed" {
							m.ManagedBy = domain.MemberManagedBySCIM
						}
						if tc.name == "suspended snapshot" {
							m.Status = "suspended"
						}
						if tc.name == "directory email" {
							m.User.ID = "directory-user"
							m.User.Email = strings.ToUpper(user.Email)
						}
						d.Users = append(d.Users, m.User)
						if tc.name == "directory email" {
							m.User.Email = "earlier@example.test"
						}
						d.Members = append(d.Members, m)
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				got := inviteJoinOutcome(t, f, people, token, tc.name, tc.status, tc.joins, tc.notices, full)
				if full {
					want = got
				} else if got != want {
					t.Fatal("join result differs", policyFirstDifference(want, got))
				}
			}
		})
	}
}

func inviteJoinOutcome(t *testing.T, f scalePlatformFixture, people []domain.User, token, name string, status, joins, notices int, full bool) string {
	t.Helper()
	repo, ws := f.repository, f.data.Workspace
	ctx := workspaceFixtureContext(t.Context())
	head := journalHead(t, repo, ws.ID)
	cursor := issueGoldenHead(t, repo, ws.URLKey)
	var mu sync.Mutex
	var capturedHooks []domain.DomainEvent
	var capturedLive []domain.RealtimeEvent
	repo.SetWebhookSink(func(key string, e domain.DomainEvent) {
		mu.Lock()
		defer mu.Unlock()
		if key == ws.URLKey {
			capturedHooks = append(capturedHooks, e)
		}
	})
	defer repo.SetWebhookSink(nil)
	repo.SetRealtimeSink(func(key string, e domain.RealtimeEvent) {
		mu.Lock()
		defer mu.Unlock()
		if key == ws.URLKey {
			capturedLive = append(capturedLive, e)
		}
	})
	defer repo.SetRealtimeSink(nil)
	var disabled, inserted, readIssues, readCount atomic.Bool
	var commits atomic.Int32
	if name == "commit reply lost" {
		defer repo.SetObservedCommitAnswerForTesting(func() error {
			if inserted.Swap(false) {
				commits.Add(1)
				return sql.ErrConnDone
			}
			return nil
		})()
	}
	observe := func(q string, args []any) {
		if strings.Contains(q, "FROM issue_scope_counts WHERE workspace_key=? AND scope_type='workspace' AND scope_id=''") {
			readCount.Store(true)
		}
		if strings.Contains(q, " issue_records ") {
			readIssues.Store(true)
		}
		if strings.HasPrefix(q, "INSERT INTO domain_events") && slices.Contains(args, any("workspace_invite_link.joined")) {
			inserted.Store(true)
		}
		if name == "disable during join" && strings.Contains(q, "SELECT role,status FROM workspace_memberships") && disabled.CompareAndSwap(false, true) {
			r := httptest.NewRequestWithContext(ctx, http.MethodDelete, "/", nil)
			r.SetPathValue("workspaceKey", ws.URLKey)
			w := httptest.NewRecorder()
			f.service.disableWorkspaceInviteLink(w, r)
			if w.Code != 204 {
				t.Errorf("disable status=%d", w.Code)
			}
		}
	}
	start := time.Now().UTC()
	var group sync.WaitGroup
	gate := make(chan struct{})
	responses := make([]*httptest.ResponseRecorder, len(people))
	for i, user := range people {
		c := store.ContextWithActor(context.WithValue(ctx, authUserContextKey{}, user), user)
		r := inviteJoinRequest(store.WithSQLStatementArgsObserverForTesting(c, observe), f, token)
		w := httptest.NewRecorder()
		responses[i] = w
		group.Go(func() {
			<-gate
			if full {
				fullInviteJoin(w, r, repo, ws, token)
			} else {
				f.service.joinOrganization(w, r)
			}
		})
	}
	close(gate)
	group.Wait()
	if name == "disable during join" && !disabled.Load() {
		t.Fatal("disable did not run")
	}
	if joins > 0 && (readIssues.Load() != full || !full && !readCount.Load()) {
		t.Fatalf("full=%t issue statements=%t count lookup=%t", full, readIssues.Load(), readCount.Load())
	}
	var answers []any
	for _, w := range responses {
		if name == "commit reply lost" {
			if w.Code != status || w.Header().Get("Retry-After") != "" || !strings.Contains(w.Body.String(), "write_unconfirmed") || commits.Load() != 1 {
				t.Fatalf("unconfirmed status=%d commits=%d", w.Code, commits.Load())
			}
		} else if w.Code != status {
			t.Fatalf("full=%t status=%d want %d", full, w.Code, status)
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		delete(body, "requestId")
		answers = append(answers, []any{w.Code, body})
	}
	if name == "same person" && !reflect.DeepEqual(answers[0], answers[1]) {
		t.Fatal("repeated join changed the membership")
	}
	if name == "commit reply lost" {
		// Simulate the rescue interval after a durable commit without its numbering reply.
		if config := platformDatabaseFixtureScaleDatabaseConfig(t); config.Driver != "sqlite" {
			db := openOutageVerificationDB(t, config)
			const age = "UPDATE domain_event_sequencing SET created_ms=0 WHERE workspace_id=?"
			if _, err := db.ExecContext(ctx, pinnedRequestRebind(config.Driver, age), ws.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	changes, err := repo.WorkspaceChanges(ctx, ws.ID, cursor, 100)
	if err != nil || changes.HasMore || changes.ResyncRequired {
		t.Fatalf("change log: %v", err)
	}
	page, err := repo.ReadCommittedChanges(ctx, ws.ID, head, 100, 0)
	if err != nil || page.HasMore || page.ResyncRequired {
		t.Fatalf("journal: %v", err)
	}
	var saved []domain.DomainEvent
	for _, change := range changes.Records {
		e := change.Event
		e.ActorID = change.ActorID
		saved = append(saved, e)
	}
	count := func(events []domain.DomainEvent) int {
		n := 0
		for _, e := range events {
			if e.Type == "workspace_invite_link.joined" {
				n++
			}
		}
		return n
	}
	mu.Lock()
	hooks, live := slices.Clone(capturedHooks), slices.Clone(capturedLive)
	mu.Unlock()
	broadcasts := 0
	for _, e := range live {
		if e.Type != "workspace_invite_link.joined" {
			continue
		}
		broadcasts++
		for _, role := range []string{"owner", "member", "guest"} {
			viewer := domain.Bootstrap{Viewer: domain.User{ID: "other"}, ViewerRole: role}
			event, visible := f.service.pagedPolicyEvent(nil, viewer, store.IssueRecordQuery{}, e)
			if visible != (role == "owner") || visible && (event.ActorID != "" || event.AggregateID != "" || len(event.Payload) != 0) {
				t.Fatal("join audience or payload changed", role)
			}
		}
	}
	if count(saved) != joins || name != "commit reply lost" && (count(hooks) != joins || broadcasts != joins) {
		t.Fatalf("expected %d joins, saved=%d hooks=%d live=%d", joins, count(saved), count(hooks), len(live))
	}
	members, err := repo.ListMembers(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	teams, err := repo.ListTeamMembers(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	audit, err := repo.ListAuditEntries(ctx, ws.ID, store.AuditQuery{Since: start})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.ReloadWorkspaceFromSQLForTesting(ctx, ws.URLKey); err != nil {
		t.Fatal(err)
	}
	d, ok := repo.BootstrapForContext(ctx, ws.URLKey)
	if !ok || len(d.Notifications) != notices {
		t.Fatalf("reload=%t notices=%d want %d", ok, len(d.Notifications), notices)
	}
	if joins > 0 {
		for _, user := range people {
			members := 0
			for _, m := range d.Members {
				if m.User.ID == user.ID || strings.EqualFold(m.User.Email, user.Email) {
					members++
				}
			}
			if members != 1 {
				t.Fatalf("joined member count=%d", members)
			}
		}
	}
	// The writers start at different revisions. Compare transaction boundaries,
	// keys, deletions and invalidations independent of generated versions.
	normalize := func(value any) string {
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		// Keep all pre-existing identities distinct, including both racing actors.
		text := string(raw)
		for _, n := range d.Notifications {
			text = strings.ReplaceAll(text, n.ID, n.Type+"-"+n.RecipientID)
		}
		return scaleReplaceScan(text, scaleClockAt, func(clock string) string {
			if at, err := time.Parse(time.RFC3339Nano, clock); err == nil && !at.Before(start) {
				return "<now>"
			}
			return clock
		})
	}
	var journal []string
	for _, tx := range page.Transactions {
		var keys []string
		for _, delta := range tx.Records {
			keys = append(keys, fmt.Sprintf("%s/%s/%t", delta.Key.Kind, delta.Key.ID, delta.Deleted))
		}
		slices.Sort(keys)
		journal = append(journal, normalize([]any{keys, tx.Invalidations}))
	}
	if joins > 0 && len(journal) < joins {
		t.Fatal("missing join journal transaction")
	}
	// Independent requests can acquire the workspace in either order.
	if len(people) > 1 {
		slices.SortFunc(d.Users, func(a, b domain.User) int { return strings.Compare(a.ID, b.ID) })
		slices.SortFunc(d.Members, func(a, b domain.WorkspaceMember) int { return strings.Compare(a.User.ID, b.User.ID) })
		slices.SortFunc(d.Notifications, func(a, b domain.Notification) int { return strings.Compare(a.RecipientID, b.RecipientID) })
		order := func(a, b domain.DomainEvent) int { return strings.Compare(a.ActorID+a.Type, b.ActorID+b.Type) }
		slices.SortFunc(saved, order)
		slices.SortFunc(hooks, order)
		slices.SortFunc(live, func(a, b domain.RealtimeEvent) int {
			return strings.Compare(normalize([]any{a.ActorID, a.Type, a.AggregateID}), normalize([]any{b.ActorID, b.Type, b.AggregateID}))
		})
		slices.Sort(journal)
	}
	return normalize([]any{answers, members, teams, d.Members, d.Users, d.TeamMembers, d.Notifications, d.WorkspaceInviteLink, audit, journal, notificationsEvents(t, saved, nil), notificationsEvents(t, hooks, live)})
}
