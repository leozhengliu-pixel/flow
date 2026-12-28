package main

import (
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Count dedicated access reads, including default favorites, the provider
// aggregate and the run token. A joined statement counts once.
func checkAccessReads(t *testing.T, name string, statements []string, want int) {
	t.Helper()
	var reads []string
	for _, query := range statements {
		if !strings.HasPrefix(query, "SELECT ") {
			continue
		}
		for _, part := range []string{"FROM auth_sessions ", "FROM auth_session_security ", "FROM auth_users ",
			"FROM workspace_memberships ", "FROM team_memberships ", "FROM team_default_favorites ", "FROM agent_run_tokens ",
			"FROM workspace_cache_revisions ", "FROM workspace_authz_epochs ", "r.field='identityProviders'"} {
			if strings.Contains(query, part) {
				reads = append(reads, query)
				break
			}
		}
	}
	if len(reads) != want {
		t.Errorf("%s: %d access statements, want %d: %v", name, len(reads), want, reads)
	}
}

func TestJoinedAccessStatementCounts(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		doc := liveEditDocument(t, f, "Access counts")
		workspace := f.data.Workspace.URLKey
		if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}
		queries, _ := scaleSQLStatements(t, f, "/api/documents/"+doc+"?history=summary&checkpoint=latest")
		checkAccessReads(t, "document", queries, 8)
	}
}

func TestJoinedSignInDifferential(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	_, token := (documentSaves{host: f.host}).session(f.admin)
	db := (&scaleDatabase{config: config}).sqlDB(t)
	defer db.Close()
	ctx := t.Context()
	wantRole, wantStatus, err := repo.WorkspaceRole(ctx, f.data.Workspace.ID, f.data.Viewer.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, evidence := range []string{"password", "mfa", "missing"} {
		if evidence == "missing" {
			if _, err := db.ExecContext(ctx, pinnedRequestRebind(config.Driver, "DELETE FROM auth_session_security WHERE token_hash=?"), store.SessionHash(token)); err != nil {
				t.Fatal(err)
			}
		} else if err := repo.SetSessionAuthentication(ctx, token, "password", "", evidence == "mfa"); err != nil {
			t.Fatal(err)
		}
		want, err := repo.SessionAuthentication(ctx, token)
		if err != nil || evidence == "missing" && want.Provider != "legacy" {
			t.Fatalf("reference evidence %s: %v", evidence, err)
		}
		for _, document := range []bool{false, true} {
			calls := 0
			traced := store.WithSQLStatementObserver(ctx, func(string) { calls++ })
			auth, role, status, err := repo.EnforceReadSession(traced, token, 30, f.data.Workspace.ID, f.data.Viewer.ID, document)
			if err != nil || calls != 1 || !reflect.DeepEqual(auth, want) || document && (role != wantRole || status != wantStatus) {
				t.Fatalf("document=%t evidence=%s reads=%d role=%q status=%q err=%v", document, evidence, calls, role, status, err)
			}
			for _, role := range []string{"owner", "admin", "member", "guest", "app"} {
				for _, settings := range []domain.WorkspaceSettings{
					{EmailAuthEnabled: true, GoogleAuthEnabled: true}, {EmailAuthEnabled: true},
					{EmailAuthEnabled: true, GoogleAuthEnabled: true, RequireTwoFactor: true}, {DisableAdminBypass: true},
				} {
					data := domain.Bootstrap{Workspace: f.data.Workspace, WorkspaceSettings: settings}
					r := scaleSmallReadRequest(f, "/api/issue-records")
					old, joined := httptest.NewRecorder(), httptest.NewRecorder()
					allowed := f.service.authorizeAuthenticationPolicy(old, r, data, role)
					if got := f.service.authorizeSignIn(joined, r, data, role, &auth); got != allowed || joined.Code != old.Code || joined.Body.String() != old.Body.String() {
						t.Fatalf("policy answer changed for %s/%s, settings %+v", role, evidence, settings)
					}
				}
			}
		}
	}
}
