package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// personalDataFixture is a signed-in member of the test workspace who created
// an issue, commented on it (mentioning themselves), searched, and has a
// private Flow Agent conversation.
type personalDataFixture struct {
	baseURL  string
	repo     *store.SQLiteStore
	database *scaleDatabase
	admin    *http.Client
	member   *http.Client
	user     domain.User
	issue    domain.Issue
	comment  domain.Comment
}

func newPersonalDataFixture(t *testing.T, repo *store.SQLiteStore, label string) personalDataFixture {
	t.Helper()
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	// External test databases may already have accounts and no default
	// test administrator. Own the workspace, administrator and members.
	server, admin, database := newOwnedAuthServerForStore(t, repo)
	// Shared external databases keep earlier runs: names and keys are unique per run.
	suffix := fmt.Sprint(time.Now().UnixNano() / 1000)
	team := authRequest[domain.Team](t, admin, http.MethodPost, server.URL+"/api/workspaces/test-workspace/teams", map[string]any{"name": "Personal Data " + suffix, "key": "PD" + suffix[len(suffix)-6:]}, "", http.StatusCreated)
	member, user := joinByInvitation(t, server.URL, admin, "Pat "+label+" "+suffix[len(suffix)-6:], "pat-"+label+"-"+suffix+"@example.com", "member", team.ID)
	database.users = append(database.users, user)
	issue := authRequest[domain.Issue](t, member, http.MethodPost, server.URL+"/api/issues", map[string]any{"title": "Written for the " + label + " check", "teamId": team.ID}, "test-workspace", http.StatusCreated)
	mention := map[string]any{"type": "doc", "content": []any{map[string]any{"type": "paragraph", "content": []any{map[string]any{"type": "mention", "attrs": map[string]any{"id": user.ID, "label": user.DisplayName}}}}}}
	comment := authRequest[domain.Comment](t, member, http.MethodPost, server.URL+"/api/issues/"+issue.ID+"/comments", map[string]any{"body": "Pat's own comment", "bodyData": mention}, "test-workspace", http.StatusCreated)
	ctx := context.Background()
	if err := repo.RecordSearch(ctx, database.workspaceID, user.ID, "pat's private search"); err != nil {
		t.Fatal(err)
	}
	session := domain.AgentSession{ID: "agent_session_pd_" + suffix, UserID: user.ID, Title: "Pat's private chat", Messages: []domain.AgentMessage{{ID: "msg_" + suffix, Role: "user", Content: "Only Pat may read this"}}, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	err := repo.MutateWorkspace(workspaceFixtureContext(store.ContextWithActor(ctx, user)), database.key, "agent.session_created", session.ID, nil, func(data *domain.Bootstrap) error {
		data.AgentSessions = append(data.AgentSessions, session)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return personalDataFixture{database: database, baseURL: server.URL, repo: repo, admin: admin, member: member, user: user, issue: issue, comment: comment}
}

func personalDataRequest(t *testing.T, client *http.Client, method, url string, input any, workspaceKey string) (int, []byte) {
	t.Helper()
	var body io.Reader
	if input != nil {
		raw, _ := json.Marshal(input)
		body = bytes.NewReader(raw)
	}
	request, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatal(err)
	}
	if input != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if workspaceKey != "" {
		request.Header.Set("X-Workspace-Key", workspaceKey)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	return response.StatusCode, raw
}

func waitForPersonalDataExport(t *testing.T, client *http.Client, baseURL, id string) domain.PersonalDataExport {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		items := authRequest[[]domain.PersonalDataExport](t, client, http.MethodGet, baseURL+"/api/account/data-exports", nil, "", http.StatusOK)
		for _, item := range items {
			if item.ID == id && item.Status != "queued" && item.Status != "running" {
				return item
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("export %s did not finish", id)
	return domain.PersonalDataExport{}
}

func TestPersonalDataExport(t *testing.T) {
	for name, repo := range favoriteTabTestStores(t) {
		t.Run(name, func(t *testing.T) { testPersonalDataExport(t, repo) })
	}
}

func testPersonalDataExport(t *testing.T, repo *store.SQLiteStore) {
	f := newPersonalDataFixture(t, repo, "export")
	drafts := f.baseURL + "/api/drafts"
	saved := authRequest[domain.Draft](t, f.member, http.MethodPost, drafts, map[string]any{
		"type": "issue", "metadata": map[string]any{"templateId": "support-form", "formValues": map[string]string{"steps": "Private form answer"}},
	}, f.database.key, http.StatusCreated)
	requested := authRequest[domain.PersonalDataExport](t, f.member, http.MethodPost, f.baseURL+"/api/account/data-exports", nil, "", http.StatusAccepted)
	done := waitForPersonalDataExport(t, f.member, f.baseURL, requested.ID)
	if done.Status != "completed" || done.DownloadURL == "" || done.ExpiresAt == nil || done.ExpiresAt.Before(time.Now().Add(6*24*time.Hour)) {
		t.Fatalf("export = %+v", done)
	}

	// Only its owner can download it.
	if status, _ := personalDataRequest(t, f.admin, http.MethodGet, f.baseURL+done.DownloadURL, nil, ""); status != http.StatusNotFound {
		t.Fatalf("another account downloaded the export: %d", status)
	}
	status, archive := personalDataRequest(t, f.member, http.MethodGet, f.baseURL+done.DownloadURL, nil, "")
	if status != http.StatusOK {
		t.Fatalf("download = %d %s", status, archive)
	}
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, file := range reader.File {
		handle, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(handle)
		handle.Close()
		files[file.Name] = string(raw)
	}
	expect := func(name string, needles ...string) {
		t.Helper()
		content, ok := files[name]
		if !ok {
			t.Fatalf("%s missing from the export (%d files)", name, len(files))
		}
		for _, needle := range needles {
			if !strings.Contains(content, needle) {
				t.Fatalf("%s lacks %q:\n%s", name, needle, content)
			}
		}
	}
	expect("README.txt", "Deleted user")
	expect("account.json", f.user.Email, f.database.key)
	expect("identities.json")
	expect("sessions.json")
	expect("workspaces/"+f.database.key+"/issues.json", f.issue.ID, "Written for the export check")
	expect("workspaces/"+f.database.key+"/comments.json", f.comment.ID, "Pat's own comment")
	expect("workspaces/"+f.database.key+"/agent-chats.json", "Only Pat may read this")
	expect("workspaces/"+f.database.key+"/search-history.json", "pat's private search")
	expect("workspaces/"+f.database.key+"/personal.json", saved.ID, "support-form")
	listed := authRequest[[]domain.Draft](t, f.member, http.MethodGet, drafts, nil, f.database.key, http.StatusOK)
	if !slices.ContainsFunc(listed, func(d domain.Draft) bool {
		values, _ := d.Metadata["formValues"].(map[string]any)
		return d.ID == saved.ID && values["steps"] == "Private form answer"
	}) {
		t.Fatal("expected the saved answer after export")
	}
	for name, content := range files {
		if strings.Contains(content, "Private form answer") {
			t.Fatalf("%s contains a draft answer", name)
		}
		for _, secret := range []string{"secretHash", "passwordHash", "password_hash", "credentialJson", "claimsJson\": \"{"} {
			if strings.Contains(content, secret) {
				t.Fatalf("%s carries %s", name, secret)
			}
		}
	}
	// Someone else's private agent chat is not in it.
	adminExport := authRequest[domain.PersonalDataExport](t, f.admin, http.MethodPost, f.baseURL+"/api/account/data-exports", nil, "", http.StatusAccepted)
	adminDone := waitForPersonalDataExport(t, f.admin, f.baseURL, adminExport.ID)
	_, adminArchive := personalDataRequest(t, f.admin, http.MethodGet, f.baseURL+adminDone.DownloadURL, nil, "")
	if bytes.Contains(adminArchive, []byte("Only Pat may read this")) {
		t.Fatal("another person's agent chat is in the admin's export")
	}

	// Rate limit: three per day.
	for range 2 {
		next := authRequest[domain.PersonalDataExport](t, f.member, http.MethodPost, f.baseURL+"/api/account/data-exports", nil, "", http.StatusAccepted)
		waitForPersonalDataExport(t, f.member, f.baseURL, next.ID)
	}
	authRequest[map[string]any](t, f.member, http.MethodPost, f.baseURL+"/api/account/data-exports", nil, "", http.StatusTooManyRequests)

	// The request is audited in the member's workspace.
	audit := authRequest[[]domain.AuditLogEntry](t, f.admin, http.MethodGet, f.baseURL+"/api/workspace/audit-log", nil, "test-workspace", http.StatusOK)
	if !slices.ContainsFunc(audit, func(entry domain.AuditLogEntry) bool {
		return entry.Action == "data_export_requested" && entry.ResourceID == f.user.ID
	}) {
		t.Fatal("the export request was not audited")
	}
}

// auditMentions lists the audit chains (workspace ids) whose entries still
// show any of texts.
func auditMentions(t *testing.T, repo *store.SQLiteStore, texts ...string) []string {
	t.Helper()
	ctx := context.Background()
	chains, err := repo.AuditWorkspaces(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := []string{}
	for _, chain := range chains {
		entries, err := repo.ListAuditEntries(ctx, chain, store.AuditQuery{})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(entries)
		for _, text := range texts {
			if strings.Contains(strings.ToLower(string(raw)), strings.ToLower(text)) {
				found = append(found, chain)
				break
			}
		}
	}
	return found
}

// requireAuditChainsVerify is what `server audit-verify` checks: every chain
// (each workspace's and the instance log) verifies.
func requireAuditChainsVerify(t *testing.T, repo *store.SQLiteStore) {
	t.Helper()
	ctx := context.Background()
	chains, err := repo.AuditWorkspaces(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, chain := range chains {
		report, err := repo.VerifyAuditChain(ctx, chain)
		if err != nil || !report.Valid {
			t.Fatalf("audit chain %q does not verify: %+v, %v", chain, report, err)
		}
	}
}

func TestAccountDeletionErasesPersonalData(t *testing.T) {
	for name, repo := range favoriteTabTestStores(t) {
		t.Run(name, func(t *testing.T) { testAccountDeletionErasesPersonalData(t, repo) })
	}
}

func testAccountDeletionErasesPersonalData(t *testing.T, repo *store.SQLiteStore) {
	f := newPersonalDataFixture(t, repo, "delete")
	// The person's export request and sign-ins are in the audit log, by name.
	authRequest[domain.PersonalDataExport](t, f.member, http.MethodPost, f.baseURL+"/api/account/data-exports", nil, "", http.StatusAccepted)
	if len(auditMentions(t, repo, f.user.Email)) == 0 {
		t.Fatal("setup: the audit log does not name the person")
	}
	authRequest[map[string]any](t, f.member, http.MethodDelete, f.baseURL+"/api/account", map[string]string{"confirmation": "someone-else@example.com"}, "", http.StatusBadRequest)
	authRequest[any](t, f.member, http.MethodDelete, f.baseURL+"/api/account", map[string]string{"confirmation": strings.ToUpper(f.user.Email)}, "", http.StatusNoContent)
	// The audit log keeps what they did under the pseudonymous identity, and
	// every chain still verifies.
	if chains := auditMentions(t, repo, f.user.Email, f.user.DisplayName); len(chains) > 0 {
		t.Fatalf("audit chains %v still name the person", chains)
	}
	erasedAudit := authRequest[[]domain.AuditLogEntry](t, f.admin, http.MethodGet, f.baseURL+"/api/workspace/audit-log", nil, "test-workspace", http.StatusOK)
	if !slices.ContainsFunc(erasedAudit, func(entry domain.AuditLogEntry) bool {
		return entry.Action == "data_export_requested" && entry.Actor.ID == f.user.ID && entry.Actor.DisplayName == domain.DeletedUserDisplayName && entry.IP == ""
	}) {
		t.Fatal("the person's own audit entries were not kept pseudonymously")
	}
	requireAuditChainsVerify(t, repo)

	// Signed out everywhere, and the sign-in is gone.
	authRequest[map[string]any](t, f.member, http.MethodGet, f.baseURL+"/api/account/bootstrap", nil, "", http.StatusUnauthorized)
	authRequest[map[string]any](t, authClient(t), http.MethodPost, f.baseURL+"/api/auth/login", map[string]string{"email": f.user.Email, "password": "initial-pass"}, "", http.StatusUnauthorized)

	// The content stays, attributed to the pseudonymous "Deleted user".
	detail := issueContext(t, f)
	issue, comments := detail.Issue, detail.Comments
	if issue.Creator.ID != f.user.ID || issue.Creator.DisplayName != domain.DeletedUserDisplayName || issue.Creator.Email != "" || !issue.Creator.Deleted {
		t.Fatalf("creator = %+v", issue.Creator)
	}
	index := slices.IndexFunc(comments, func(item domain.Comment) bool { return item.ID == f.comment.ID })
	if index < 0 || comments[index].User.DisplayName != domain.DeletedUserDisplayName || comments[index].User.Email != "" {
		t.Fatalf("comments = %+v", comments)
	}
	raw, _ := json.Marshal(comments[index].BodyData)
	if strings.Contains(string(raw), f.user.DisplayName) || !strings.Contains(string(raw), domain.DeletedUserDisplayName) {
		t.Fatalf("the mention keeps the name: %s", raw)
	}
	bootstrap := authRequest[domain.Bootstrap](t, f.admin, http.MethodGet, f.baseURL+"/api/bootstrap", nil, "test-workspace", http.StatusOK)
	encoded, _ := json.Marshal(bootstrap)
	for _, personal := range []string{f.user.Email, f.user.DisplayName, "Pat's private chat"} {
		if strings.Contains(string(encoded), personal) {
			t.Fatalf("the workspace still shows %q", personal)
		}
	}
	// Nothing at rest keeps the name or email either.
	if leaks := repo.PersonalDataLeaks(context.Background(), f.database.key, f.user.Email, f.user.DisplayName); len(leaks) > 0 {
		t.Fatalf("stored copies keep personal data: %v", leaks)
	}
	// The address can sign up again, as a new account.
	_, again := verifiedAuthClient(t, f.baseURL, "Pat Again", f.user.Email)
	f.database.users = append(f.database.users, again)
	if again.ID == f.user.ID {
		t.Fatal("the new sign-up reused the deleted account")
	}
	// A deleted person cannot be newly assigned.
	authRequest[map[string]any](t, f.admin, http.MethodPatch, f.baseURL+"/api/issues/"+f.issue.ID, map[string]any{"assigneeId": f.user.ID}, "test-workspace", http.StatusBadRequest)
	audit := authRequest[[]domain.AuditLogEntry](t, f.admin, http.MethodGet, f.baseURL+"/api/workspace/audit-log", nil, "test-workspace", http.StatusOK)
	if !slices.ContainsFunc(audit, func(entry domain.AuditLogEntry) bool {
		return entry.Action == "erased" && entry.ResourceID == f.user.ID
	}) {
		t.Fatal("the erasure was not audited")
	}
	// Their data export archives are gone with the account.
	if exports, err := repo.LivePersonalDataExports(context.Background(), []string{f.user.ID}); err != nil || len(exports) != 0 {
		t.Fatalf("exports left: %+v, %v", exports, err)
	}
}

func TestAccountDeletionRefusesTheLastAdmin(t *testing.T) {
	f := newPersonalDataFixture(t, openPersonalDataStore(t), "owner")
	key := "pat-owned-" + fmt.Sprint(time.Now().UnixNano()%100000)
	authRequest[domain.Bootstrap](t, f.member, http.MethodPost, f.baseURL+"/api/workspaces", map[string]string{"name": "Pat's own", "urlKey": key}, "", http.StatusCreated)
	f.database.workspaces = append(f.database.workspaces, key)
	refused := authRequest[struct {
		Code       string              `json:"code"`
		Workspaces []map[string]string `json:"workspaces"`
	}](t, f.member, http.MethodDelete, f.baseURL+"/api/account", map[string]string{"confirmation": f.user.Email}, "", http.StatusConflict)
	if refused.Code != "LAST_ADMIN" || len(refused.Workspaces) != 1 || refused.Workspaces[0]["urlKey"] != key {
		t.Fatalf("refusal = %+v", refused)
	}
	// Nothing was erased.
	authRequest[domain.AccountBootstrap](t, f.member, http.MethodGet, f.baseURL+"/api/account/bootstrap", nil, "", http.StatusOK)
}

func TestAdminErasesAMemberInTheirWorkspaceOnly(t *testing.T) {
	f := newPersonalDataFixture(t, openPersonalDataStore(t), "erase")
	erase := f.baseURL + "/api/workspaces/test-workspace/members/" + f.user.ID + "/erase"
	// The member has a workspace of their own too, with another admin, so
	// the account lives on.
	key := "pat-elsewhere-" + fmt.Sprint(time.Now().UnixNano()%100000)
	authRequest[domain.Bootstrap](t, f.member, http.MethodPost, f.baseURL+"/api/workspaces", map[string]string{"name": "Pat elsewhere", "urlKey": key}, "", http.StatusCreated)
	f.database.workspaces = append(f.database.workspaces, key)

	// Members cannot erase anyone, and admins confirm with the email.
	authRequest[map[string]any](t, f.member, http.MethodPost, erase, map[string]string{"confirmation": f.user.Email}, "test-workspace", http.StatusForbidden)
	authRequest[map[string]any](t, f.admin, http.MethodPost, erase, map[string]string{"confirmation": "wrong"}, "test-workspace", http.StatusBadRequest)
	result := authRequest[map[string]string](t, f.admin, http.MethodPost, erase, map[string]string{"confirmation": f.user.Email}, "test-workspace", http.StatusOK)
	if result["scope"] != "workspace" {
		t.Fatalf("result = %v", result)
	}

	// The account and its other workspace remain, with its name.
	account := authRequest[domain.AccountBootstrap](t, f.member, http.MethodGet, f.baseURL+"/api/account/bootstrap", nil, "", http.StatusOK)
	if account.Viewer.DisplayName != f.user.DisplayName || slices.ContainsFunc(account.Workspaces, func(item domain.WorkspaceMembership) bool { return item.Workspace.URLKey == f.database.key }) {
		t.Fatalf("account = %+v", account)
	}
	// In the workspace, their content shows the pseudonymous identity.
	issue := issueContext(t, f).Issue
	if issue.Creator.DisplayName != domain.DeletedUserDisplayName || issue.Creator.Email != "" {
		t.Fatalf("creator = %+v", issue.Creator)
	}
	if leaks := f.repo.PersonalDataLeaks(context.Background(), f.database.key, f.user.Email, f.user.DisplayName); len(leaks) > 0 {
		t.Fatalf("stored copies keep personal data: %v", leaks)
	}
	// This workspace's audit log no longer names them (their own workspace's
	// still does: the account lives on there), and every chain verifies.
	if chains := auditMentions(t, f.repo, f.user.Email, f.user.DisplayName); slices.Contains(chains, f.database.workspaceID) {
		t.Fatalf("the workspace's audit log still names the person: %v", chains)
	}
	requireAuditChainsVerify(t, f.repo)
	// The workspace cannot take the account back (its old content would be
	// re-identified), and a second erasure finds nobody.
	invitations := authRequest[[]domain.Invitation](t, f.admin, http.MethodPost, f.baseURL+"/api/workspaces/test-workspace/invitations", map[string]any{"emails": []string{f.user.Email}, "role": "member"}, "", http.StatusCreated)
	authRequest[map[string]any](t, f.member, http.MethodPost, f.baseURL+"/api/invitations/accept", map[string]string{"token": invitations[0].Token}, "", http.StatusConflict)
	authRequest[map[string]any](t, f.admin, http.MethodPost, erase, map[string]string{"confirmation": f.user.Email}, "test-workspace", http.StatusNotFound)
	// Admins cannot erase themselves here.
	admin := authRequest[domain.AccountBootstrap](t, f.admin, http.MethodGet, f.baseURL+"/api/account/bootstrap", nil, "", http.StatusOK).Viewer
	authRequest[map[string]any](t, f.admin, http.MethodPost, f.baseURL+"/api/workspaces/test-workspace/members/"+admin.ID+"/erase", map[string]string{"confirmation": admin.Email}, "test-workspace", http.StatusBadRequest)
}

func TestAdminErasureDeletesAnAccountOnlyThisWorkspaceHas(t *testing.T) {
	f := newPersonalDataFixture(t, openPersonalDataStore(t), "only")
	result := authRequest[map[string]string](t, f.admin, http.MethodPost, f.baseURL+"/api/workspaces/test-workspace/members/"+f.user.ID+"/erase", map[string]string{"confirmation": f.user.Email}, "test-workspace", http.StatusOK)
	if result["scope"] != "account" {
		t.Fatalf("result = %v", result)
	}
	authRequest[map[string]any](t, f.member, http.MethodGet, f.baseURL+"/api/account/bootstrap", nil, "", http.StatusUnauthorized)
	user, err := f.repo.UserByID(context.Background(), f.user.ID)
	if err != nil || !user.Deleted || user.Email != "" || user.DisplayName != domain.DeletedUserDisplayName || user.Active {
		t.Fatalf("account = %+v, %v", user, err)
	}
}

type personalDataIssueContext struct {
	Issue    domain.Issue     `json:"issue"`
	Comments []domain.Comment `json:"comments"`
}

func issueContext(t *testing.T, f personalDataFixture) personalDataIssueContext {
	t.Helper()
	return authRequest[personalDataIssueContext](t, f.admin, http.MethodGet, f.baseURL+"/api/issue-records/"+f.issue.ID+"/context", nil, "test-workspace", http.StatusOK)
}

func openPersonalDataStore(t *testing.T) *store.SQLiteStore {
	t.Helper()
	stores := favoriteTabTestStores(t)
	return stores["sqlite"]
}

func TestMemberErasureResumesAtEachCommit(t *testing.T) {
	for name, repo := range favoriteTabTestStores(t) {
		for _, scope := range []string{"workspace", "account"} {
			t.Run(name+"/"+scope, func(t *testing.T) {
				f := newPersonalDataFixture(t, repo, "resume")
				if scope == "workspace" {
					key := "elsewhere-" + fmt.Sprint(time.Now().UnixNano())
					authRequest[domain.Bootstrap](t, f.member, http.MethodPost, f.baseURL+"/api/workspaces", map[string]string{"name": "Elsewhere", "urlKey": key}, "", http.StatusCreated)
					f.database.workspaces = append(f.database.workspaces, key)
				}
				ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), f.database.users[0]))
				data := f.database.bootstrap(t)
				var sessionID string
				for _, session := range data.AgentSessions {
					if session.UserID == f.user.ID {
						sessionID = session.ID
					}
				}
				if err := repo.SaveAgentSessionState(ctx, store.AgentSessionState{WorkspaceKey: f.database.key, SessionID: sessionID, Data: []byte("private")}); err != nil {
					t.Fatal(err)
				}
				s := &server{store: repo, uploadPath: t.TempDir()}
				// Stop before each statement, allowing committed work to survive.
				interrupt := func(statement string) {
					t.Helper()
					defer func() {
						if got := recover(); got != http.ErrAbortHandler {
							t.Fatalf("expected interruption at %q, got %v", statement, got)
						}
					}()
					observed := store.WithSQLStatementObserver(ctx, func(query string) {
						if strings.Contains(query, statement) && (statement != "FROM issue_records" || strings.Contains(query, " LIKE ? ESCAPE")) {
							panic(http.ErrAbortHandler)
						}
					})
					var err error
					if scope == "workspace" {
						err = s.erasePersonInWorkspace(observed, f.database.key, f.user.ID)
					} else {
						err = s.eraseAccount(observed, f.user.ID)
					}
					t.Fatalf("did not reach %q: %v", statement, err)
				}
				interrupt("DELETE FROM agent_session_states")
				interrupt("FROM issue_records")
				if _, err := repo.AgentSessionStateFor(ctx, f.database.key, sessionID); err != store.ErrAgentRunNotFound {
					t.Errorf("session state after recovery: %v", err)
				}
				if erased, err := repo.ErasedFromWorkspace(ctx, data.Workspace.ID, f.user.ID); err != nil || !erased {
					t.Fatal("expected a committed departure", err)
				}
				if scope == "account" {
					interrupt(" FROM personal_connections WHERE user_id=? ORDER BY provider")
					interrupt("DELETE FROM auth_session_security WHERE token_hash IN")
				}
				erase := f.baseURL + "/api/workspaces/test-workspace/members/" + f.user.ID + "/erase"
				authRequest[map[string]any](t, f.admin, http.MethodPost, erase, map[string]string{"confirmation": "wrong"}, "test-workspace", http.StatusBadRequest)
				result := authRequest[map[string]string](t, f.admin, http.MethodPost, erase, map[string]string{"confirmation": f.user.Email}, "test-workspace", http.StatusOK)
				if result["scope"] != scope {
					t.Fatal(result)
				}
				authRequest[map[string]any](t, f.admin, http.MethodPost, erase, map[string]string{"confirmation": f.user.Email}, "test-workspace", http.StatusNotFound)
				user, err := repo.UserByID(ctx, f.user.ID)
				if err != nil || scope == "account" && (!user.Deleted || user.Active || user.Email != "") || scope == "workspace" && (!user.Active || user.Email != f.user.Email) {
					t.Fatal("account erasure incomplete", err)
				}
				if leaks := repo.PersonalDataLeaks(ctx, f.database.key, f.user.Email, f.user.DisplayName); len(leaks) != 0 {
					t.Fatal(leaks)
				}
				if chains := auditMentions(t, repo, f.user.Email, f.user.DisplayName); slices.Contains(chains, data.Workspace.ID) || scope == "account" && len(chains) != 0 {
					t.Fatal("audit still names member", chains)
				}
				requireAuditChainsVerify(t, repo)
			})
		}
	}
}

func TestFinishedErasureStaysFinished(t *testing.T) {
	stores, configs := configuredTestStores(t)
	for name, repo := range stores {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			f := newPersonalDataFixture(t, repo, "finished")
			f.database.config = configs[name]
			if err := repo.RemoveMember(ctx, f.database.workspaceID, f.user.ID); err != nil {
				t.Fatal(err)
			}
			// A completed departure from an earlier release.
			query := "UPDATE workspace_departures SET role='erased' WHERE workspace_id=? AND user_id=?"
			if name == "postgres" || name == "postgresql" {
				query = "UPDATE workspace_departures SET role='erased' WHERE workspace_id=$1 AND user_id=$2"
			}
			if _, err := f.database.sqlDB(t).ExecContext(ctx, query, f.database.workspaceID, f.user.ID); err != nil {
				t.Fatal(err)
			}
			// A second writer that had already checked the membership finishes late.
			if err := repo.ErasePersonFromWorkspace(ctx, f.database.key, f.user.ID); err != nil {
				t.Fatal(err)
			}
			if erased, done, err := repo.WorkspaceErasureStatus(ctx, f.database.workspaceID, f.user.ID); err != nil || !erased || !done {
				t.Errorf("completed departure changed: %v %v %v", erased, done, err)
			}
			url := f.baseURL + "/api/workspaces/test-workspace/members/" + f.user.ID + "/erase"
			status, _ := personalDataRequest(t, f.admin, http.MethodPost, url, map[string]string{"confirmation": f.user.Email}, "test-workspace")
			if status != http.StatusNotFound {
				t.Errorf("finished erasure returned %d", status)
			}
			if user, err := repo.UserByID(ctx, f.user.ID); err != nil || user.Deleted || !user.Active {
				t.Fatal("account changed", err)
			}
		})
	}
}

func TestAccountDeletionAfterWorkspaceDeparture(t *testing.T) {
	for name, repo := range favoriteTabTestStores(t) {
		t.Run(name, func(t *testing.T) {
			f := newPersonalDataFixture(t, repo, "left")
			ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), domain.DeletedUserIdentity(f.user.ID)))
			if err := (&server{store: repo}).erasePersonInWorkspace(ctx, f.database.key, f.user.ID); err != nil {
				t.Fatal(err)
			}
			for _, test := range []struct {
				confirmation string
				want         int
			}{{"wrong", http.StatusBadRequest}, {f.user.Email, http.StatusNoContent}, {f.user.Email, http.StatusUnauthorized}} {
				status, _ := personalDataRequest(t, f.member, http.MethodDelete, f.baseURL+"/api/account", map[string]string{"confirmation": test.confirmation}, f.database.key)
				if status != test.want {
					t.Fatalf("account deletion returned %d, want %d", status, test.want)
				}
			}
		})
	}
}

func TestAdminFinishesDirectoryMemberErasure(t *testing.T) {
	for name, repo := range favoriteTabTestStores(t) {
		t.Run(name, func(t *testing.T) {
			f := newPersonalDataFixture(t, repo, "directory")
			ctx := workspaceFixtureContext(t.Context())
			if err := repo.MutateWorkspace(ctx, f.database.key, "test.directory", "", nil, func(data *domain.Bootstrap) error {
				data.WorkspaceSettings.SCIMEnabled = true
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := repo.CreateSCIMToken(ctx, f.database.workspaceID, "Directory"); err != nil {
				t.Fatal(err)
			}
			if _, err := repo.ProvisionSCIMUser(ctx, f.database.workspaceID, f.user.ID, f.user.Email, f.user.DisplayName, f.user.Email, "", "member", true); err != nil {
				t.Fatal(err)
			}
			url := f.baseURL + "/api/workspaces/test-workspace/members/" + f.user.ID + "/erase"
			body := map[string]string{"confirmation": f.user.Email}
			authRequest[map[string]any](t, f.admin, http.MethodPost, url, body, f.database.key, http.StatusForbidden)
			func() {
				defer func() {
					if got := recover(); got != http.ErrAbortHandler {
						t.Fatalf("expected interruption before departure, got %v", got)
					}
				}()
				observed := store.WithSQLStatementObserver(store.ContextWithActor(ctx, domain.DeletedUserIdentity(f.user.ID)), func(query string) {
					if strings.HasPrefix(query, "DELETE FROM search_history WHERE workspace_id=? AND user_id=?") {
						panic(http.ErrAbortHandler)
					}
				})
				if err := (&server{store: repo}).eraseAccount(observed, f.user.ID); err != nil {
					t.Fatal(err)
				}
			}()
			if managed, err := repo.IsSCIMManagedMember(ctx, f.database.workspaceID, f.user.ID); err != nil || !managed {
				t.Fatal("expected directory membership", err)
			}
			authRequest[map[string]string](t, f.admin, http.MethodPost, url, body, f.database.key, http.StatusOK)
			if user, err := repo.UserByID(ctx, f.user.ID); err != nil || !user.Deleted {
				t.Fatal("erasure incomplete", err)
			}
		})
	}
}

func TestAgentAttachmentCleanupWithoutFiles(t *testing.T) {
	s := &server{uploadPath: t.TempDir()}
	if err := s.deleteAgentAttachments(t.Context(), []domain.AgentMessageAttachment{{}, {URL: "inline"}}); err != nil || s.objectStore != nil {
		t.Fatal("opened storage for metadata", err)
	}
}

func TestMissingAccountRedactionAndPasswordChange(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	s, _, _, data, _ := databaseScaleOwnedWorkspace(t, repo)
	id := data.Workspace.ID
	person := domain.User{ID: "gone-" + id, DisplayName: "Removed member"}
	ctx := context.WithValue(t.Context(), authUserContextKey{}, person)
	if err := repo.AppendAuditEntries(ctx, id, domain.AuditLogEntry{Action: "signed_in", ResourceType: "account", ResourceID: person.ID, Actor: person, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := s.redactPerson(ctx, []string{id}, person.ID); err != nil {
		t.Error(err)
	}
	entries, err := repo.ListAuditEntries(ctx, id, store.AuditQuery{})
	if err != nil || !slices.ContainsFunc(entries, func(entry domain.AuditLogEntry) bool {
		return entry.Actor.ID == person.ID && entry.Actor.DisplayName == domain.DeletedUserDisplayName
	}) {
		t.Error("missing redacted actor", err)
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/account/password", strings.NewReader(`{"currentPassword":"old-password","newPassword":"new-password"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.changeAccountPassword(w, req)
	if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "Your session has expired") {
		t.Errorf("password change status %d", w.Code)
	}
}
