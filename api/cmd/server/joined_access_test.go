package main

import (
	"context"
	"database/sql"
	"errors"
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

const (
	separateSessionProfile = "SELECT user_id,expires_at,last_seen_at FROM auth_sessions"
	separateAccount        = "FROM auth_users WHERE id=?"
	separateRole           = "SELECT role,status FROM workspace_memberships WHERE workspace_id=? AND user_id=?"
	separateTeams          = "SELECT team_id,role FROM team_memberships WHERE workspace_id=? AND user_id=?"
	separateAge            = "SELECT created_at FROM auth_sessions WHERE token_hash=?"
	separateEvidence       = "FROM auth_session_security WHERE token_hash=?"
	joinedSessionProfile   = "FROM auth_sessions s LEFT JOIN auth_users u ON u.id=s.user_id"
	joinedSessionPolicy    = "FROM auth_sessions s LEFT JOIN auth_session_security p ON p.token_hash=s.token_hash"
	joinedViewerTeams      = "FROM team_memberships WHERE workspace_id=? AND user_id=? ORDER BY kind,team_id"
	joinedRunActor         = "FROM auth_users u LEFT JOIN workspace_memberships m ON m.workspace_id=? AND m.user_id=u.id"
)

// Check the provider aggregate independently so the document count includes
// the default favorite lookup on the same basis as the original measurement.
func checkAccessReads(t *testing.T, name string, statements []string, want, wantProviders int, joins map[string]int) {
	t.Helper()
	var reads []string
	providers := 0
	for _, query := range statements {
		if !strings.HasPrefix(query, "SELECT ") {
			continue
		}
		if strings.Contains(query, "r.field='identityProviders'") {
			providers++
			continue
		}
		for _, part := range []string{"FROM auth_sessions ", "FROM auth_session_security ", "FROM auth_users ",
			"FROM workspace_memberships ", "FROM team_memberships ", "FROM team_default_favorites ", "FROM agent_run_tokens ",
			"FROM workspace_cache_revisions ", "FROM workspace_authz_epochs "} {
			if strings.Contains(query, part) {
				reads = append(reads, query)
				break
			}
		}
	}
	sql := strings.Join(reads, "\n")
	for fragment, count := range joins {
		if got := strings.Count(sql, fragment); got != count {
			t.Errorf("%s: %d reads matching %q, want %d", name, got, fragment, count)
		}
	}
	if len(reads) != want || providers != wantProviders {
		t.Errorf("%s: %d reads and %d provider queries, want %d and %d: %v", name, len(reads), providers, want, wantProviders, reads)
	}
}

func TestJoinedAccessStatementCounts(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		doc := liveEditDocument(t, f, "Access counts")
		workspace := f.data.Workspace.URLKey
		issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
			map[string]any{"teamId": f.data.Teams[0].ID, "title": "Access counts"}, workspace, http.StatusCreated)
		if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}
		queries, _ := scaleSQLStatements(t, f, "/api/documents/"+doc+"?history=summary&checkpoint=latest")
		const liveSession = "FROM auth_sessions s JOIN auth_users u ON u.id=s.user_id"
		if driver == "sqlite" {
			checkAccessReads(t, "document", queries, 11, 1, map[string]int{
				separateSessionProfile: 1, separateAccount: 1, separateAge: 1, separateRole: 1, separateEvidence: 1, liveSession: 1,
			})
		} else {
			checkAccessReads(t, "document", queries, 8, 1, map[string]int{
				joinedSessionProfile: 1, joinedSessionPolicy: 1, liveSession: 1,
				"LEFT JOIN workspace_memberships m ON m.workspace_id=? AND m.user_id=?": 1,
			})
		}
		for _, path := range []string{"/api/issue-records/" + issue.ID, "/api/issue-records?projection=list&limit=25"} {
			queries, _ = scaleSQLStatements(t, f, path)
			if driver == "sqlite" {
				checkAccessReads(t, path, queries, 7, 1, map[string]int{
					separateSessionProfile: 1, separateAccount: 2, separateRole: 1, separateTeams: 1, separateAge: 1, separateEvidence: 1,
				})
			} else {
				checkAccessReads(t, path, queries, 3, 1, map[string]int{joinedSessionProfile: 1, joinedSessionPolicy: 1, joinedViewerTeams: 1})
			}
		}

		s, handler := f.service, f.host.Config.Handler
		s.agent.Enabled, s.agent.ToolsEnabled, s.agent.WorkerSecret = true, true, testWorkerSecret
		_, token := startWorkerTestRun(t, s, handler, store.AgentRunInput{WorkspaceKey: workspace, SessionID: idgen.New("chat-"), Kind: store.AgentRunKindChat},
			agentRunPrincipal{Mode: agentRunModeUser, UserID: f.data.Viewer.ID})
		var mu sync.Mutex
		var tool []string
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			mu.Lock()
			defer mu.Unlock()
			tool = append(tool, q)
		})
		mcpSuccessfulReceipt(t, callMCPReceipt(t, ctx, handler, token, "", "get_issue", map[string]any{"id": issue.ID}))
		mu.Lock()
		if driver == "sqlite" {
			checkAccessReads(t, "get_issue", tool, 13, 0, map[string]int{separateAccount: 4, separateRole: 5, separateTeams: 3})
		} else {
			checkAccessReads(t, "get_issue", tool, 6, 0, map[string]int{joinedRunActor: 1, joinedViewerTeams: 3})
		}
		mu.Unlock()
	}
}

// The separate session read checks expiry before looking up the account.
// Point and polling reads require both rows before checking expiry.
func TestJoinedSessionMissingAccountHTTP(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	db := (&scaleDatabase{config: config}).sqlDB(t)
	defer db.Close()
	// Only this fixture connection inserts sessions without a parent row.
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	setting := "PRAGMA foreign_keys=OFF"
	switch config.Driver {
	case "mysql":
		setting = "SET SESSION foreign_key_checks=0"
	case "postgres", "postgresql":
		setting = "SET SESSION session_replication_role=replica"
	}
	if _, err := conn.ExecContext(t.Context(), setting); err != nil {
		t.Fatal(err)
	}
	missing := idgen.New("missing-")
	insert := pinnedRequestRebind(config.Driver, "INSERT INTO auth_sessions(token_hash,user_id,expires_at,created_at,last_seen_at) VALUES(?,?,?,?,?)")
	for _, tc := range []struct {
		name, path    string
		deleteExpired bool
	}{
		{"ordinary", "/api/issue-records", true},
		{"point", "/api/projects/example", false},
		{"polling", "/api/agent-tasks?issueId=example", false},
	} {
		for _, state := range []string{"current", "expired"} {
			t.Run(tc.name+"/"+state, func(t *testing.T) {
				ctx, token, now := t.Context(), idgen.New("session-"), time.Now().UTC()
				expires := now.Add(time.Hour)
				if state == "expired" {
					expires = now.Add(-time.Hour)
				}
				created := now.Add(-2 * time.Hour).Format(time.RFC3339Nano)
				if _, err := conn.ExecContext(ctx, insert, store.SessionHash(token), missing, expires.Format(time.RFC3339Nano), created, created); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := repo.Logout(ctx, token); err != nil {
						t.Error(err)
					}
				}()
				if _, err := repo.SessionCreatedAt(ctx, token); err != nil {
					t.Fatal(err)
				}
				r := (outageRequest{http.MethodGet, tc.path, "", outageCookie(f.data.Workspace.URLKey, token)}).request(ctx)
				w := httptest.NewRecorder()
				f.host.Config.Handler.ServeHTTP(w, r)
				if w.Code != http.StatusUnauthorized || decodeErrorBody(t, w)["error"] != "Your session has expired" {
					t.Errorf("HTTP %d, want the expired session response", w.Code)
				}
				want := &http.Cookie{Name: sessionCookieName, Path: "/", HttpOnly: true, Secure: secureCookie(r), SameSite: http.SameSiteLaxMode, Expires: time.Unix(1, 0), MaxAge: -1}
				if !slices.Equal(w.Header().Values("Set-Cookie"), []string{want.String()}) {
					t.Error("expected only the session deletion cookie")
				}
				var wantErr error
				if tc.deleteExpired && state == "expired" {
					wantErr = sql.ErrNoRows
				}
				if _, err := repo.SessionCreatedAt(ctx, token); !errors.Is(err, wantErr) {
					t.Errorf("session lookup after read: %v, want %v", err, wantErr)
				}
			})
		}
	}
}

// Issues check membership before age. A document checks the same two
// conditions in the other order, even with a missing sign-in record.
func TestJoinedReadDenialOrder(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	doc := liveEditDocument(t, f, "Session checks")
	client, member := resourceAccessScaleJoin(t, f, "Read checks", idgen.New("read-")+"@example.test", "member", f.data.Teams[0].ID)
	_, token := (documentSaves{host: f.host}).session(client)
	if err := repo.SuspendMember(t.Context(), f.data.Workspace.ID, member.ID); err != nil {
		t.Fatal(err)
	}
	db := (&scaleDatabase{config: config}).sqlDB(t)
	defer db.Close()
	if _, err := db.ExecContext(t.Context(), pinnedRequestRebind(config.Driver, "DELETE FROM auth_session_security WHERE token_hash=?"), store.SessionHash(token)); err != nil {
		t.Fatal(err)
	}
	f.admin = client
	for _, tc := range []struct {
		path    string
		status  int
		message string
	}{
		{"/api/issue-records?projection=list&limit=25", http.StatusForbidden, "You don't have access to this workspace"},
		{"/api/documents/" + doc, http.StatusUnauthorized, "Your workspace session has expired"},
		{"/api/documents/" + doc, http.StatusUnauthorized, "Your session has expired"},
	} {
		r := scaleSmallReadRequest(f, tc.path)
		ctx := store.WithSessionDurationClockForTesting(r.Context(), func() time.Time { return time.Now().Add(366 * 24 * time.Hour) })
		w := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
		if w.Code != tc.status || decodeErrorBody(t, w)["error"] != tc.message {
			t.Fatalf("%s: status %d, expected %d with %q", tc.path, w.Code, tc.status, tc.message)
		}
	}
}

// Use the same cookie on both sides of each committed role change. The
// reference reads the session age, membership and sign-in evidence separately.
func TestJoinedAccessRoleChangesHTTP(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	ctx, ws, team := t.Context(), f.data.Workspace, f.data.Teams[0].ID
	doc := liveEditDocument(t, f, "Workspace policy")
	issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
		map[string]any{"teamId": team, "title": "Workspace policy"}, ws.URLKey, http.StatusCreated)
	client, member := resourceAccessScaleJoin(t, f, "Reader", idgen.New("reader-")+"@example.test", "member", team)
	_, token := (documentSaves{host: f.host}).session(client)
	app, err := repo.InstallApplication(store.ContextWithActor(ctx, f.data.Viewer), ws.URLKey, domain.ApplicationInstallation{
		ClientID: idgen.New("reader-"), Name: "Reader", Active: true, InstalledBy: f.data.Viewer.ID, TeamIDs: []string{team}, Scopes: []string{"read"},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	f.resources.appUsers = append(f.resources.appUsers, struct{ workspace, id string }{ws.URLKey, app.UserID})
	if err := repo.MutateWorkspace(workspaceFixtureContext(ctx), ws.URLKey, "workspace.settings_updated", "", nil, func(data *domain.Bootstrap) error {
		data.WorkspaceSettings.SessionDurationDays = 7
		data.WorkspaceSettings.DisableAdminBypass = false
		data.WorkspaceSettings.RequireTwoFactor = true
		data.IdentityProviders = []domain.IdentityProvider{{ID: "provider", Enabled: true, Enforced: true, Issuer: "https://sso.example.test"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReloadWorkspace(ctx, ws.URLKey); err != nil {
		t.Fatal(err)
	}
	data, ok := repo.WorkspaceSettingsMetadata(ws.URLKey)
	if !ok || data.WorkspaceSettings.SessionDurationDays != 7 {
		t.Fatal("missing session policy")
	}
	db := (&scaleDatabase{config: config}).sqlDB(t)
	defer db.Close()
	session := func(user string, age time.Duration) string {
		t.Helper()
		value, now := idgen.New("session-"), time.Now().UTC()
		query := pinnedRequestRebind(config.Driver, "INSERT INTO auth_sessions(token_hash,user_id,expires_at,created_at,last_seen_at) VALUES(?,?,?,?,?)")
		if _, err := db.ExecContext(ctx, query, store.SessionHash(value), user, now.Add(time.Hour).Format(time.RFC3339Nano), now.Add(-age).Format(time.RFC3339Nano), now.Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
		return value
	}
	for _, actor := range []struct {
		id, cookie string
		roles      []string
	}{
		{member.ID, token, []string{"member", "owner", "guest", "admin", "member"}},
		{app.UserID, session(app.UserID, 0), []string{"app", "admin", "guest"}},
	} {
		if err := repo.SetSessionAuthentication(ctx, actor.cookie, "password", "", actor.id == member.ID); err != nil {
			t.Fatal(err)
		}
		for i, role := range actor.roles {
			if i > 0 {
				if err := repo.UpdateMemberRole(ctx, ws.ID, actor.id, role); err != nil {
					t.Fatal(err)
				}
			}
			for _, path := range []string{"/api/issue-records/" + issue.ID, "/api/issue-records?projection=list&limit=25", "/api/documents/" + doc, "/api/realtime/events"} {
				for _, expired := range []bool{false, true} {
					cookie := actor.cookie
					if expired {
						cookie = session(actor.id, 8*24*time.Hour)
					}
					r := (outageRequest{http.MethodGet, path, "", outageCookie(ws.URLKey, cookie)}).request(ctx)
					want, got := httptest.NewRecorder(), httptest.NewRecorder()
					age := repo.CheckSessionDuration(ctx, cookie, data.WorkspaceSettings.SessionDurationDays)
					if expired {
						if !errors.Is(age, store.ErrAuthExpired) {
							t.Fatalf("expected age refusal, got %v", age)
						}
						writeError(want, http.StatusUnauthorized, "Your workspace session has expired")
					} else {
						current, status, err := repo.WorkspaceRole(ctx, ws.ID, actor.id)
						if age != nil || err != nil || current != role || status != "active" {
							t.Fatalf("age=%v membership=%s/%s: %v", age, current, status, err)
						}
						allowed := f.service.authorizeAuthenticationPolicy(want, r, data, current)
						if allowed != (actor.id == member.ID && (role == "admin" || role == "owner")) {
							t.Fatalf("unexpected reference policy for %s: %d", role, want.Code)
						}
					}
					read, cancel := context.WithCancel(ctx)
					f.host.Config.Handler.ServeHTTP(endAtFirstFlush{got, &sync.Once{}, cancel}, r.WithContext(read))
					cancel()
					if got.Code != want.Code ||
						(got.Header().Get("Set-Cookie") != "") != expired || got.Header().Get("Retry-After") != "" {
						t.Fatalf("%s role=%s app=%t expired=%t: HTTP %d, want %d %s", path, role, actor.id == app.UserID, expired, got.Code, want.Code, want.Body)
					}
					if got.Code != http.StatusOK {
						actual, reference := decodeErrorBody(t, got), decodeErrorBody(t, want)
						if actual["error"] != reference["error"] || !expired && actual["code"] != reference["code"] {
							t.Fatalf("%s role=%s: got %v, want %v", path, role, actual, reference)
						}
					} else if path == "/api/realtime/events" && !got.Flushed {
						t.Fatal("live connection did not open")
					}
				}
			}
		}
	}
}

func TestJoinedRoleChangeBetweenReadsHTTP(t *testing.T) {
	f := newStreamCredentialFixture(t)
	doc := liveEditDocument(t, f.scalePlatformFixture, "Role change")
	user := f.member(t)
	client := f.signIn(t, user)
	_, token := (documentSaves{host: f.host}).session(client)
	reader, peer := f.peers.stores[0], f.peers.stores[1]
	if err := reader.MutateWorkspace(workspaceFixtureContext(t.Context()), f.workspace, "identity_provider.updated", "workspace", nil, func(data *domain.Bootstrap) error {
		data.WorkspaceSettings.DisableAdminBypass = false
		data.IdentityProviders = []domain.IdentityProvider{{ID: "provider", Enabled: true, Enforced: true, Issuer: "https://sso.example.test"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := reader.ReloadWorkspace(t.Context(), f.workspace); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, path, firstRead string }{
		{"issue", "/api/issue-records/" + f.issue.ID, "FROM workspace_memberships"}, // The first membership read on every database.
		{"document", "/api/documents/" + doc, "FROM auth_sessions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			read := func(ctx context.Context) *httptest.ResponseRecorder {
				t.Helper()
				q := outageRequest{http.MethodGet, tc.path, "", outageCookie(f.workspace, token)}
				w := q.serve(ctx, f.host.Config.Handler)
				if w.Header().Get("Set-Cookie") != "" || w.Header().Get("Retry-After") != "" {
					t.Fatalf("HTTP %d changed the cookie or requested a retry", w.Code)
				}
				return w
			}
			member := read(ctx)
			if member.Code != http.StatusForbidden || decodeErrorBody(t, member)["code"] != "authentication_method_required" {
				t.Fatalf("member: HTTP %d, want sign-in policy refusal", member.Code)
			}
			if err := peer.UpdateMemberRole(ctx, f.data.Workspace.ID, user.ID, "admin"); err != nil {
				t.Fatal(err)
			}
			stream := f.open(t, client, f.host.URL, "", "")
			owner := f.open(t, f.admin, f.host.URL, "", "")
			shown := f.edit(t)
			streamWait(t, "the edit before the role change", func() bool {
				text, _, _ := stream.state()
				return strings.Contains(text, shown)
			})
			admin := read(ctx)
			if admin.Code != http.StatusOK {
				t.Fatalf("admin: HTTP %d", admin.Code)
			}

			// The observer runs before execution. Commit on the peer after
			// the viewer (issue) or session (document), before the age read.
			var first, changed atomic.Bool
			during := read(store.WithSQLStatementObserver(ctx, func(query string) {
				if strings.Contains(query, "FROM auth_sessions") && strings.Contains(query, "created_at") {
					if first.Load() && changed.CompareAndSwap(false, true) {
						ok, err := peer.UpdateMemberRoleWithChange(ctx, f.data.Workspace.ID, user.ID, "member")
						if err != nil || !ok {
							t.Errorf("peer role change: committed=%t err=%v", ok, err)
						}
					}
				} else if strings.Contains(query, tc.firstRead) {
					first.Store(true)
				}
			}))
			if !changed.Load() {
				t.Fatal("did not reach the age read after the first read")
			}
			if during.Code == admin.Code {
				compareSmallRead(t, during, admin)
			} else {
				compareSmallRead(t, during, member)
			}
			compareSmallRead(t, read(ctx), member)

			// A peer announcement can arrive after the request returns.
			// The next delivery must also respect the credential age limit.
			start := time.Now()
			streamWait(t, "stream closure or credential expiry", func() bool {
				_, _, closed := stream.state()
				return closed || time.Since(start) > streamCredentialAge
			})
			next := f.edit(t)
			streamWait(t, "the next edit on the owner's stream", func() bool {
				text, _, _ := owner.state()
				return strings.Contains(text, next)
			})
			streamWait(t, "the member's stream to close", func() bool {
				_, _, closed := stream.state()
				return closed
			})
			if text, _, _ := stream.state(); strings.Contains(text, next) {
				t.Error("member received the next edit")
			}
		})
	}
}

func TestJoinedReadFailuresHTTP(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		doc := "/api/documents/" + liveEditDocument(t, f, "Session reads")
		const list = "/api/issue-records?projection=list&limit=25"
		const events = "/api/realtime/events"
		handler := apiErrorEnvelope(f.service.authenticate(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Fatal("request passed a failed read")
		})))
		check := func(ctx context.Context, path string, status int, message, retry string) {
			t.Helper()
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, scaleSmallReadRequest(f, path).WithContext(ctx))
			checkSettingsFailure(t, w, status, message)
			if w.Header().Get("Retry-After") != retry || w.Header().Get("Set-Cookie") != "" {
				t.Fatalf("%s: retry %q, changed cookie %t", path, w.Header().Get("Retry-After"), w.Header().Get("Set-Cookie") != "")
			}
		}
		roleMethod, policyQuery, evidenceMethod := "EnforceReadSession", joinedSessionPolicy, ".EnforceReadSession"
		if driver == "sqlite" {
			roleMethod, policyQuery, evidenceMethod = "WorkspaceRole", separateEvidence, ".SessionAuthentication"
		}
		for _, tc := range []struct {
			path, method   string
			cause          error
			message, retry string
		}{
			{list, ".readSessionIdentity", store.ErrDatabaseUnavailable, databaseUnavailableMessage, "2"},
			{list, ".EnforceReadSession", context.DeadlineExceeded, databaseUnavailableMessage, "2"},
			{list, ".EnforceReadSession", store.ErrDatabaseUnavailable, databaseUnavailableMessage, "2"},
			{list, evidenceMethod, errors.New("sign-in read"), "could not validate authentication policy", ""},
			{events, evidenceMethod, context.Canceled, "could not validate authentication policy", "2"},
		} {
			fault := failSettingsRead(t.Context(), tc.method, tc.cause)
			check(fault, tc.path, http.StatusServiceUnavailable, tc.message, tc.retry)
			if !fault.fired.Load() {
				t.Fatalf("%s did not reach %s", tc.path, tc.method)
			}
		}
		role := failRoleRead(t.Context(), roleMethod)
		check(role, doc, http.StatusServiceUnavailable, metadataReadBusyMessage, "2")
		if !role.fired.Load() {
			t.Fatal("document did not reach role read")
		}
		for _, path := range []string{list, doc} {
			check(refuseWorkerRead(t, policyQuery, ""), path, http.StatusRequestTimeout, "Request canceled", "")
			scaleSQLStatements(t, f, path)
		}
	}
}
