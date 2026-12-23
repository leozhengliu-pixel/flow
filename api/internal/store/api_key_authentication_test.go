package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func apiKeyRecordFixture(t testing.TB) (*SQLiteStore, domain.Bootstrap, domain.APIKey) {
	t.Helper()
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	data := repo.Bootstrap()
	key := domain.APIKey{ID: "indexed-access-key", CreatorID: data.Viewer.ID, SecretHash: strings.Repeat("a", 64), Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{data.Teams[0].ID}, CreatedAt: time.Now().UTC()}
	insertSearchMetadata(t, repo, data.Workspace.URLKey, "apiKeys", key.ID, key)
	return repo, data, key
}

func TestAPIKeyAuthenticationReadsLiveRecordsAndScopes(t *testing.T) {
	repo, data, key := apiKeyRecordFixture(t)
	ctx := context.Background()
	result, err := repo.AuthenticateAPIKeyRecord(ctx, "", key.SecretHash, nil)
	if err != nil || result.Workspace.ID != data.Workspace.ID || result.User.ID != key.CreatorID || len(result.Key.TeamIDs) != 1 || result.Key.TeamIDs[0] != key.TeamIDs[0] {
		t.Fatalf("live credential lookup failed: %+v %v", result, err)
	}
	if _, err := repo.AuthenticateAPIKeyRecord(ctx, "other-workspace", key.SecretHash, nil); !errors.Is(err, ErrAuthForbidden) {
		t.Fatal("wrong workspace accepted", err)
	}
	key.Scopes = []string{}
	insertSearchMetadata(t, repo, data.Workspace.URLKey, "apiKeys", key.ID, key)
	result, err = repo.AuthenticateAPIKeyRecord(ctx, "", key.SecretHash, nil)
	if err != nil || result.Key.Scopes == nil || len(result.Key.Scopes) != 0 {
		t.Fatal("empty scopes upgraded", err)
	}
	oldHash := key.SecretHash
	key.SecretHash = strings.Repeat("b", 64)
	insertSearchMetadata(t, repo, data.Workspace.URLKey, "apiKeys", key.ID, key)
	if _, err := repo.AuthenticateAPIKeyRecord(ctx, "", oldHash, nil); !errors.Is(err, ErrAuthForbidden) {
		t.Fatal("rotated hash still authorized", err)
	}
	if _, err := repo.AuthenticateAPIKeyRecord(ctx, "", key.SecretHash, nil); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	key.RevokedAt = &now
	insertSearchMetadata(t, repo, data.Workspace.URLKey, "apiKeys", key.ID, key)
	if _, err := repo.AuthenticateAPIKeyRecord(ctx, "", key.SecretHash, nil); !errors.Is(err, ErrAuthForbidden) {
		t.Fatal("revoked credential accepted from cache", err)
	}
}

func TestAPIKeyAuthenticationChecksCurrentOAuthPolicyAndAuthorization(t *testing.T) {
	repo, data, key := apiKeyRecordFixture(t)
	ctx := context.Background()
	key.OAuthClientID = "client"
	key.AuthorizationID = "authorization"
	grant := domain.OAuthAuthorization{ID: key.AuthorizationID, ClientID: key.OAuthClientID, UserID: key.CreatorID, Scopes: []string{"read"}}
	insertSearchMetadata(t, repo, data.Workspace.URLKey, "oauthAuthorizations", grant.ID, grant)
	insertSearchMetadata(t, repo, data.Workspace.URLKey, "apiKeys", key.ID, key)
	approved := func(policy *domain.Bootstrap, client string, scopes []string) bool {
		for _, app := range policy.OAuthApplications {
			if app.ClientID != client {
				t.Fatal("credential check loaded an unrelated OAuth application")
			}
		}
		if len(policy.OAuthApplications) > 0 {
			return !slices.ContainsFunc(scopes, func(scope string) bool { return !slices.Contains(policy.OAuthApplications[0].Scopes, scope) })
		}
		if !policy.WorkspaceSettings.ReviewThirdPartyApplications {
			return true
		}
		raw, _ := json.Marshal(policy.Settings["applicationPolicies"])
		var policies []struct {
			ID, Status string
			Scopes     []string
		}
		_ = json.Unmarshal(raw, &policies)
		return slices.ContainsFunc(policies, func(p struct {
			ID, Status string
			Scopes     []string
		}) bool {
			return p.ID == client && p.Status == "approved" && !slices.ContainsFunc(scopes, func(scope string) bool { return !slices.Contains(p.Scopes, scope) })
		})
	}
	check := func(want error) {
		t.Helper()
		for _, authCtx := range []context.Context{ctx, repo.PollingCredentialContext(ctx)} {
			if _, err := repo.AuthenticateAPIKeyRecord(authCtx, "", key.SecretHash, approved); !errors.Is(err, want) {
				t.Fatalf("credential authorization: got %v, want %v", err, want)
			}
		}
	}
	check(nil)
	insertSearchMetadata(t, repo, data.Workspace.URLKey, "workspaceSettings", "reviewThirdPartyApplications", true)
	check(ErrAuthForbidden)
	insertSearchMetadata(t, repo, data.Workspace.URLKey, "settings", "applicationPolicies", []map[string]any{{"id": "client", "status": "approved", "scopes": []string{"read"}}})
	check(nil)
	app := domain.OAuthApplication{ID: "application", ClientID: key.OAuthClientID, Scopes: []string{"read"}}
	insertSearchMetadata(t, repo, data.Workspace.URLKey, "oauthApplications", app.ID, app)
	insertSearchMetadata(t, repo, data.Workspace.URLKey, "oauthApplications", "unrelated", domain.OAuthApplication{ID: "unrelated", ClientID: "unrelated"})
	check(nil)
	app.Scopes = []string{}
	insertSearchMetadata(t, repo, data.Workspace.URLKey, "oauthApplications", app.ID, app)
	check(ErrAuthForbidden)
	app.Scopes = key.Scopes
	insertSearchMetadata(t, repo, data.Workspace.URLKey, "oauthApplications", app.ID, app)
	grant.Scopes = []string{}
	insertSearchMetadata(t, repo, data.Workspace.URLKey, "oauthAuthorizations", grant.ID, grant)
	check(ErrAuthForbidden)
	grant.Scopes = key.Scopes
	now := time.Now().UTC()
	grant.RevokedAt = &now
	insertSearchMetadata(t, repo, data.Workspace.URLKey, "oauthAuthorizations", grant.ID, grant)
	check(ErrAuthForbidden)
}

func TestScaleMySQLOAuthCredentialIndex(t *testing.T) {
	if os.Getenv("FLOW_TEST_DATABASE_DRIVER") != "mysql" {
		t.Skip("requires MySQL")
	}
	t.Run("startup-upgrade-from-49", testMySQLOAuthClientIndexStartupUpgrade)
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	client := idgen.New("credential-client-")
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "credential lookup fixture"), workspace, "test.seed_credential_lookup", "", nil, func(data *domain.Bootstrap) error {
		for i := range 400 {
			id := fmt.Sprintf("%s-%d", client, i)
			data.OAuthApplications = append(data.OAuthApplications, domain.OAuthApplication{ID: id, ClientID: id})
		}
		data.OAuthApplications = append(data.OAuthApplications,
			domain.OAuthApplication{ID: client, ClientID: client, Scopes: []string{"read"}},
			domain.OAuthApplication{ID: client + "-upper", ClientID: strings.ToUpper(client)},
			domain.OAuthApplication{ID: client + "-null", ClientID: "null"},
		)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.ensureMySQLOAuthClientIndex(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{client, "null", client + "-missing"} {
		policy, err := f.oauthCredentialPolicy(t.Context(), workspace, id)
		if err != nil {
			t.Fatal(err)
		}
		if id == client+"-missing" {
			if len(policy.OAuthApplications) != 0 {
				t.Fatal("missing client matched a stored application")
			}
			continue
		}
		if len(policy.OAuthApplications) != 1 || policy.OAuthApplications[0].ClientID != id {
			t.Fatal("client policy loaded the wrong application")
		}
	}
	query, args := mysqlOAuthCredentialPolicyQuery(workspace, client)
	var plan string
	if err := f.db.QueryRowContext(t.Context(), "EXPLAIN ANALYZE "+query, args...).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	seek := false
	for _, line := range strings.Split(plan, "\n") {
		if strings.Contains(line, "using "+mysqlOAuthClientIndexName) && strings.Contains(line, "oauth_client_digest=") && strings.HasSuffix(strings.TrimSpace(line), " rows=1 loops=1)") {
			seek = true
		}
	}
	if !seek {
		t.Fatal("live OAuth policy did not seek to one application row")
	}
	// A missing application would let a third-party client through when
	// review is disabled. Its legacy row must still enforce its own scopes.
	legacy := client + "-legacy"
	for _, raw := range []string{
		fmt.Sprintf(`{"ClientID":%q,"scopes":[]}`, legacy),
		fmt.Sprintf(`{"clientId":%q,"ClientID":%q,"scopes":[]}`, client, legacy),
		fmt.Sprintf(`{"clientId":%q,"clientId":null,"scopes":[]}`, legacy),
		fmt.Sprintf(`{"clientId":%q,"\u0063lientId":%q,"scopes":[]}`, client, legacy),
	} {
		insertSearchMetadata(t, f.SQLiteStore, workspace, "oauthApplications", legacy, json.RawMessage(raw))
		policy, err := f.oauthCredentialPolicy(t.Context(), workspace, legacy)
		if err != nil || len(policy.OAuthApplications) != 1 || len(policy.OAuthApplications[0].Scopes) != 0 {
			t.Fatalf("legacy client scope policy was skipped: %v", err)
		}
	}
	ordered := client + "-ordered"
	insertSearchMetadata(t, f.SQLiteStore, workspace, "oauthApplications", ordered+"-1", domain.OAuthApplication{ClientID: ordered})
	insertSearchMetadata(t, f.SQLiteStore, workspace, "oauthApplications", ordered+"-2", json.RawMessage(fmt.Sprintf(`{"clientId":%q,"scopes":["read"],"description":"\u0061"}`, ordered)))
	app, err := f.workspaceOAuthApplication(t.Context(), workspace, ordered)
	if err != nil || len(app.Scopes) != 0 {
		t.Fatalf("live credential lookup changed application precedence: %v", err)
	}
	insertSearchMetadata(t, f.SQLiteStore, workspace, "oauthApplications", client+"-malformed", json.RawMessage(`{"clientId":1}`))
	if _, err := f.oauthCredentialPolicy(t.Context(), workspace, client); err == nil {
		t.Fatal("live credential policy ignored a malformed client identity")
	}
}

func testMySQLOAuthClientIndexStartupUpgrade(t *testing.T) {
	config := preparationDatabase(t)
	config.FixtureProfile = "test"
	config.FixturePassword = "test-password"
	old := openPreparationDatabase(t, config)
	defer old.Close()
	ctx := t.Context()
	if _, err := old.db.ExecContext(ctx, `ALTER TABLE workspace_metadata_records DROP INDEX `+mysqlOAuthClientIndexName+`, DROP COLUMN oauth_client_digest`); err != nil {
		t.Fatal(err)
	}
	if _, err := old.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version=?`, mysqlOAuthClientIndexVersion); err != nil {
		t.Fatal(err)
	}
	// Model an upgrade from the journal and comment subscription migrations.
	type migration struct {
		version int
		name    string
	}
	previous := []migration{
		{48, "keep authorization current on first document insert"},
		{49, "issue comment thread lookup"},
	}
	for _, migration := range previous {
		if _, err := old.db.ExecContext(ctx, `INSERT INTO schema_migrations(version,name,applied_at) VALUES(?,?,?) ON CONFLICT(version) DO NOTHING`,
			migration.version, migration.name, formatStoredTime(time.Now())); err != nil {
			t.Fatal(err)
		}
	}
	workspace := old.Bootstrap().Workspace.URLKey
	app := domain.OAuthApplication{ID: "existing-app", ClientID: "existing-client", Scopes: []string{"read"}}
	insertSearchMetadata(t, old, workspace, "oauthApplications", app.ID, app)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	expected := append(previous, migration{50, "live OAuth client lookup index"})
	for _, phase := range []string{"upgrade", "reopen"} {
		t.Run(phase, func(t *testing.T) {
			repo := openPreparationDatabase(t, config)
			defer repo.Close()
			ctx := t.Context()
			for _, migration := range expected {
				var name string
				if err := repo.db.QueryRowContext(ctx, `SELECT name FROM schema_migrations WHERE version=?`, migration.version).Scan(&name); err != nil || name != migration.name {
					t.Fatalf("migration %d = %q, want %q: %v", migration.version, name, migration.name, err)
				}
			}
			policy, err := repo.oauthCredentialPolicy(ctx, workspace, app.ClientID)
			if err != nil || len(policy.OAuthApplications) != 1 || policy.OAuthApplications[0].ID != app.ID || !slices.Equal(policy.OAuthApplications[0].Scopes, app.Scopes) {
				t.Fatalf("index lookup missed the existing application policy: %v", err)
			}
		})
	}
}

func TestAPIKeyUsageCoalescesTwentyConcurrentRequestsWithoutWorkspaceWrites(t *testing.T) {
	repo, data, key := apiKeyRecordFixture(t)
	ctx := context.Background()
	writes := auditWrites(t, repo)
	var workers sync.WaitGroup
	failures := make(chan error, 20)
	for range 20 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			result, err := repo.AuthenticateAPIKeyRecord(ctx, "", key.SecretHash, nil)
			if err == nil {
				err = repo.RecordAPIKeyUse(ctx, result.Workspace.URLKey, result.Key.ID, "")
			}
			if err != nil {
				failures <- err
			}
		}()
	}
	workers.Wait()
	close(failures)
	for err := range failures {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		var used any
		err := repo.db.QueryRowContext(ctx, "SELECT "+repo.jsonText("data", "lastUsedAt")+" FROM workspace_metadata_records WHERE workspace_key=? AND field='apiKeys' AND record_key=?", data.Workspace.URLKey, key.ID).Scan(&used)
		if err != nil {
			t.Fatal(err)
		}
		if used != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("usage worker did not record last use")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if changed := writes(); len(changed) != 1 || changed["workspace_metadata_records"] != 1 {
		t.Fatalf("usage wrote unrelated rows or failed to coalesce: %v", changed)
	}
	if err := repo.MutateWorkspace(WithColdWork(ctx, "verify write after key use"), data.Workspace.URLKey, "test.after_usage", data.Workspace.ID, nil, func(next *domain.Bootstrap) error { return nil }); err != nil {
		t.Fatalf("usage changed SQLite BLOB affinity: %v", err)
	}
}

func TestAPIKeyAuthenticationIgnoresUnrelatedMetadataBodies(t *testing.T) {
	repo, data, key := apiKeyRecordFixture(t)
	if _, err := repo.db.ExecContext(t.Context(), `UPDATE workspace_metadata_records SET data='{"descriptionRevisions":"invalid-body"}' WHERE field='projects'`); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AuthenticateAPIKeyRecord(t.Context(), "", key.SecretHash, nil); err != nil {
		t.Fatal("authentication decoded unrelated project", err)
	}
	if _, err := repo.db.ExecContext(t.Context(), `UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?`, data.Workspace.ID, key.CreatorID); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AuthenticateAPIKeyRecord(t.Context(), "", key.SecretHash, nil); !errors.Is(err, ErrAuthForbidden) {
		t.Fatal("membership revocation ignored", err)
	}
}

func TestAPIKeyLookupMigrationBackfillsExistingRecords(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "lookup-backfill.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	dropAPIKeyLookupTriggers(t, repo)
	data := repo.Bootstrap()
	key := domain.APIKey{ID: "legacy-oauth-token", SecretHash: strings.Repeat("e", 64), CreatorID: data.Viewer.ID, Scopes: []string{"read"}, CreatedAt: time.Now().UTC()}
	raw, err := json.Marshal(key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.db.ExecContext(t.Context(), `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'apiKeys',?,0,?)`, data.Workspace.URLKey, key.ID, raw); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AuthenticateAPIKeyRecord(t.Context(), "", key.SecretHash, nil); !errors.Is(err, ErrAuthForbidden) {
		t.Fatal("unindexed token authenticated", err)
	}
	if err := repo.migrateAPIKeyLookup(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AuthenticateAPIKeyRecord(t.Context(), "", key.SecretHash, nil); err != nil {
		t.Fatalf("startup backfill missed the token: %v", err)
	}
}

func TestPersonalAPIKeyAuthenticatesWithoutLookupTriggers(t *testing.T) {
	repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "personal-key.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	dropAPIKeyLookupTriggers(t, repo)
	data := repo.Bootstrap()
	key := domain.APIKey{ID: "personal-cli-key", Name: "CLI", SecretHash: strings.Repeat("d", 64), CreatorID: data.Viewer.ID, Scopes: []string{"read", "write"}, CreatedAt: time.Now().UTC()}
	ctx := WithColdWork(t.Context(), "personal API key writes")
	if err := repo.MutateWorkspace(ctx, data.Workspace.URLKey, "api_key.created", key.ID, nil, func(next *domain.Bootstrap) error {
		next.APIKeys = append(next.APIKeys, key)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AuthenticateAPIKeyRecord(t.Context(), "", key.SecretHash, nil); err != nil {
		t.Fatalf("personal API key was not indexed: %v", err)
	}
	if err := repo.MutateWorkspace(ctx, data.Workspace.URLKey, "api_key.revoked", key.ID, nil, func(next *domain.Bootstrap) error {
		next.APIKeys = slices.DeleteFunc(next.APIKeys, func(item domain.APIKey) bool { return item.ID == key.ID })
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AuthenticateAPIKeyRecord(t.Context(), "", key.SecretHash, nil); !errors.Is(err, ErrAuthForbidden) {
		t.Fatal("removed API key remained in the hash index", err)
	}
}

func BenchmarkAPIKeyAuthenticationLargeDirectory(b *testing.B) {
	repo, data, key := apiKeyRecordFixture(b)
	repo.mu.Lock()
	snapshot := repo.workspaces[data.Workspace.URLKey]
	for i := 0; i < 10000; i++ {
		snapshot.Projects = append(snapshot.Projects, domain.Project{ID: fmt.Sprintf("project-%d", i), Description: strings.Repeat("large directory ", 100)})
	}
	repo.workspaces[data.Workspace.URLKey] = snapshot
	repo.mu.Unlock()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := repo.AuthenticateAPIKeyRecord(context.Background(), "", key.SecretHash, nil); err != nil {
			b.Fatal(err)
		}
		if err := repo.RecordAPIKeyUse(context.Background(), data.Workspace.URLKey, key.ID, ""); err != nil {
			b.Fatal(err)
		}
	}
}

func TestScaleAppCredentialLivePolicy(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace := f.data.Workspace.URLKey
	app, err := f.InstallApplication(ContextWithActor(t.Context(), f.data.Viewer), workspace, domain.ApplicationInstallation{
		Name: "Poll app", ClientID: idgen.New("poll-"), Active: true, InstalledBy: f.data.Viewer.ID,
		AllTeams: true, Scopes: []string{"read", "write"},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		output, err := f.BeginMetadataJSONRead(ctx)
		if err != nil {
			t.Error(err)
			return
		}
		defer output.Close()
		ctx = output.Context(ctx)
		if err := f.ErasePersonFromWorkspace(ctx, workspace, app.UserID); err != nil {
			t.Error(err)
		}
		if err := f.EraseAccount(ctx, app.UserID); err != nil {
			t.Error(err)
		}
	})
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	team := f.data.Teams[0].ID
	key := domain.APIKey{CreatorID: app.UserID, OAuthClientID: app.ClientID, SecretHash: "fixture",
		Scopes: []string{"read"}, TeamRestriction: "selected", TeamIDs: []string{team, "missing"}}
	check := func(key domain.APIKey, allowed bool, teams ...string) {
		t.Helper()
		var closes []func()
		ctx := WithMetadataOutputOwner(t.Context(), func(close func()) bool {
			closes = append(closes, close)
			return true
		})
		got, err := view.checkLiveKeyRecord(ctx, APIKeyAuthentication{Key: key}, workspace, key.SecretHash, nil, nil)
		for _, close := range closes {
			close()
		}
		if !allowed {
			if !errors.Is(err, ErrAuthForbidden) {
				t.Fatalf("expected forbidden, got %v", err)
			}
			return
		}
		if err != nil || len(closes) != 1 || !got.User.App || got.User.ID != app.UserID || got.Key.Actor != "app" ||
			got.Key.TeamRestriction != "selected" || !slices.Equal(got.Key.TeamIDs, teams) || !slices.Equal(got.User.AppTeamIDs, app.AccessTeamIDs()) {
			t.Fatalf("unexpected app policy: err=%v outputs=%d key teams=%v actor teams=%v", err, len(closes), got.Key.TeamIDs, got.User.AppTeamIDs)
		}
	}
	check(key, true, team)
	empty := key
	empty.TeamIDs = nil
	check(empty, true)
	now := time.Now().UTC()
	for _, change := range []func(*domain.APIKey){
		func(k *domain.APIKey) { k.RevokedAt = &now },
		func(k *domain.APIKey) { k.ExpiresAt = &now },
		func(k *domain.APIKey) { k.OAuthClientID = "different" },
		func(k *domain.APIKey) { k.Scopes = nil },
		func(k *domain.APIKey) { k.Scopes = []string{"admin"} },
		func(k *domain.APIKey) { k.AuthorizationID = "missing" },
	} {
		denied := key
		change(&denied)
		check(denied, false)
	}
	// Change only the live installation, leaving auth membership and key
	// untouched. Each poll must read it again even with warm indexes.
	for _, change := range []func(*domain.ApplicationInstallation){
		func(a *domain.ApplicationInstallation) { a.WorkspaceKey = "different" },
		func(a *domain.ApplicationInstallation) { a.Scopes = []string{"write"} },
		func(a *domain.ApplicationInstallation) { a.Active = false },
	} {
		disabled := app
		change(&disabled)
		if _, err := f.db.ExecContext(t.Context(), "UPDATE application_installations SET data=? WHERE user_id=?", mustMarshalScaleApplication(t, disabled), app.UserID); err != nil {
			t.Fatal(err)
		}
		check(key, false)
	}
}
