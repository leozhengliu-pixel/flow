package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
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

type smallWriteLoadKey struct{}

const smallWritePastRevision = "Historical body "
const smallWriteOffloadedReply = "Agent reply body "

// Includes request authentication, authorization and response encoding.
var smallWriteWorkBudgetMiB = map[string]int{
	"label-unused": 12, "label-referenced": 12, "agent-read": 13, "document-attachment": 16,
	"document-create": 32, "document-create-linked": 32, "document-trash": 28, "document-trash-linked": 32,
	"oauth-code": 10, "oauth-refresh": 10,
	"project-create": 32, "project-resource-remove": 32, "project-resource-missing": 32,
}

func TestScaleSmallWriteBudget(t *testing.T) {
	t.Run("point", func(t *testing.T) { measureSmallWrites(t, store.RecordJournalCaptureApplication, nil) })
}

func measureSmallWrites(t *testing.T, capture string, outcome func(*testing.T, string, any)) {
	t.Helper()
	samples, projects := 16, 2000
	if outcome != nil {
		samples, projects = 0, 12
	}

	t.Setenv("FLOW_COLD_DECODE_CACHE_BYTES", "0")
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	if config.Driver == "mysql" {
		setFixtureCapture(t, &config, capture)
	}
	legacy, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = legacy.Close() })
	resources := platformDatabaseFixtureScaleTrackResources(t, legacy)
	owner := (&scaleDatabase{repo: legacy}).register(t, "Small write owner")
	resources.users = append(resources.users, owner)
	key := idgen.New("small-write-")
	ctx := store.ContextWithActor(t.Context(), owner)
	data, err := legacy.CreateWorkspace(ctx, "Small writes", key, "us")
	if err != nil {
		t.Fatal(err)
	}
	resources.workspaces = append(resources.workspaces, key)
	team, status := data.Teams[0].ID, data.ProjectStatuses[0]
	var lockDB *sql.DB
	var subscriber domain.User
	var appUserID string
	if outcome == nil {
		lockDB = seedSmallWriteMembers(t, config, data.Workspace.ID, team, owner.ID, key)
	} else {
		subscriber = (&scaleDatabase{repo: legacy}).register(t, "Small write subscriber")
		resources.users = append(resources.users, subscriber)
		invite, err := legacy.Invite(ctx, data.Workspace.ID, owner.ID, subscriber.Email, "member", []string{team})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := legacy.AcceptInvitation(ctx, invite.Token, subscriber.ID); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC().Add(-time.Hour)
	client := key + "-client"
	const redirect, verifier = "https://example.test/callback", "small-write-testing-verifier-0123456789012345"
	err = legacy.RegisterOAuthClient(ctx, domain.OAuthClient{
		ClientID: client, ClientName: "Small write client", RedirectURIs: []string{redirect},
		GrantTypes: []string{"authorization_code", "refresh_token"}, TokenEndpointAuthMethod: "none", CreatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	grantID := idgen.New("small-write-consent-")
	indexedID := func(prefix string, n int) string { return fmt.Sprintf("%s-%04d", prefix, n) }
	if err := legacy.MutateWorkspace(workspaceFixtureContext(ctx), key, "test.small_write_seed", "", nil, func(data *domain.Bootstrap) error {
		description := strings.Repeat("Unrelated project description.\n", 32)
		for i := range projects {
			id := indexedID("project", i)
			p := domain.Project{ID: id, Name: id, Description: description, Status: status, TeamIDs: []string{team}, Position: float64(i + 1)}
			if i < samples+1 {
				label := indexedID("used-label", i)
				data.Labels = append(data.Labels, domain.IssueLabel{ID: label, Name: label, Scope: "Workspace", ResourceType: "project"})
				p.LabelIDs = []string{label}
				linked := indexedID("linked-doc", i)
				data.Documents = append(data.Documents, domain.Document{ID: linked, SlugID: linked, Title: linked, Creator: owner, ProjectIDs: []string{id}, InheritedTeamIDs: []string{team}, Content: "Test body", Version: 1, CreatedAt: now, UpdatedAt: now})
				p.Resources = []domain.ProjectResource{{ID: linked, ProjectID: id, Type: "document", Title: linked, URL: "/" + key + "/document/" + linked}, {ID: "remove-me", ProjectID: id, Type: "link", URL: "https://example.test/resource"}}
				standalone := indexedID("standalone-doc", i)
				data.Documents = append(data.Documents, domain.Document{ID: standalone, SlugID: standalone, Title: standalone, Creator: owner, Version: 1, CreatedAt: now, UpdatedAt: now})
				unused := indexedID("unused-label", i)
				data.Labels = append(data.Labels, domain.IssueLabel{ID: unused, Name: unused, Scope: "Workspace", ResourceType: "project"})
			}
			data.Projects = append(data.Projects, p)
		}
		if outcome != nil {
			data.Documents[0].SubscriberIDs = []string{subscriber.ID}
			data.Documents[1].SubscriberIDs = []string{subscriber.ID}
			for i := range 2 {
				doc := &data.Documents[i]
				doc.Permissions = append(doc.Permissions, domain.DocumentPermission{ID: "subscriber-grant", DocumentID: doc.ID, SubjectType: "user", SubjectID: subscriber.ID, Role: "viewer", CreatedAt: now, UpdatedAt: now})
			}
			data.Documents[1].Revisions = []domain.DocumentRevision{
				{ID: "attachment-current", Content: data.Documents[1].Content, CreatedAt: now},
				{ID: "attachment-revision", Content: strings.Repeat(smallWritePastRevision, 128), CreatedAt: now},
			}
			data.DocumentTemplates = append(data.DocumentTemplates, domain.DocumentTemplate{ID: "small-write-template", Name: "Sample", Title: "From template", TeamID: team, Content: "Template body", Creator: owner, CreatedAt: now, UpdatedAt: now})
			data.ProjectTemplates = append(data.ProjectTemplates, domain.ProjectTemplate{ID: "small-write-template", Name: "From template", TeamIDs: []string{team}})
			data.LabelGroups = append(data.LabelGroups, domain.LabelGroup{ID: "small-write-group", Name: "Small write group", Scope: "Workspace"})
			for _, id := range []string{"group-label-b", "group-label-a"} {
				data.Labels = append(data.Labels, domain.IssueLabel{ID: id, Name: id, Scope: "Workspace", ResourceType: "project", GroupID: "small-write-group"})
				data.Projects[0].LabelIDs = append(data.Projects[0].LabelIDs, id)
			}
			data.AgentSessions = append(data.AgentSessions,
				domain.AgentSession{ID: "other-session", SlugID: "other-session-slug", UserID: subscriber.ID, CreatedAt: now, UpdatedAt: now},
				domain.AgentSession{ID: "deleted-session", SlugID: "deleted-session-slug", UserID: owner.ID, CreatedAt: now, UpdatedAt: now, DeletedAt: &now},
			)
		}
		messages := []domain.AgentMessage{{ID: "test-message", Role: "user", Content: "Test message", CreatedAt: now}}
		if outcome != nil {
			messages = append(messages, domain.AgentMessage{ID: "offloaded-reply", Role: "assistant", Content: strings.Repeat(smallWriteOffloadedReply, 1024), CreatedAt: now})
		}
		data.AgentSessions = append(data.AgentSessions, domain.AgentSession{ID: "budget-session", SlugID: "budget-session-slug", Title: "Budget session", UserID: owner.ID, CreatedAt: now, UpdatedAt: now, Messages: messages})
		data.OAuthAuthorizations = append(data.OAuthAuthorizations, domain.OAuthAuthorization{ID: grantID, ClientID: client, UserID: owner.ID, Scopes: []string{"read"}, CreatedAt: now})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	challenge := sha256.Sum256([]byte(verifier))
	for i := range samples + 1 {
		code := indexedID(grantID+"-code", i)
		grant := domain.OAuthAuthorizationCode{WorkspaceKey: key, UserID: owner.ID, ClientID: client, AuthorizationID: grantID, Scopes: []string{"read"}, ExpiresAt: time.Now().Add(time.Hour), RedirectURI: redirect,
			CodeChallenge: base64.RawURLEncoding.EncodeToString(challenge[:])}
		if err := legacy.CreateOAuthAuthorizationCode(ctx, code, grant); err != nil {
			t.Fatal(err)
		}
		refresh := domain.OAuthRefreshGrant{WorkspaceKey: key, UserID: owner.ID, ClientID: client, AuthorizationID: grantID, Scopes: []string{"read"}, ExpiresAt: time.Now().Add(time.Hour)}
		if err := legacy.CreateOAuthRefreshToken(ctx, indexedID(grantID+"-refresh", i), refresh); err != nil {
			t.Fatal(err)
		}
	}
	if outcome != nil {
		for _, name := range []string{"expired", "revoked"} {
			grant := domain.OAuthRefreshGrant{WorkspaceKey: key, UserID: owner.ID, ClientID: client, AuthorizationID: grantID, Scopes: []string{"read"}, ExpiresAt: time.Now().Add(time.Hour)}
			if name == "expired" {
				grant.ExpiresAt = now
			}
			if err := legacy.CreateOAuthRefreshToken(ctx, grantID+"-"+name, grant); err != nil {
				t.Fatal(err)
			}
			if name == "revoked" {
				if err := legacy.RevokeOAuthRefreshToken(ctx, grantID+"-"+name); err != nil {
					t.Fatal(err)
				}
			}
		}
		for i := range 2 {
			grant, err := legacy.CreateOAuthAuthorizationGrant(ctx, indexedID(grantID+"-app", i), domain.OAuthAuthorizationCode{
				Actor: "app", InstallerID: owner.ID, UserID: owner.ID, WorkspaceKey: key, ClientID: client, TeamIDs: []string{team}, Scopes: []string{"read"},
				ExpiresAt: time.Now().Add(time.Hour), RedirectURI: redirect, CodeChallenge: base64.RawURLEncoding.EncodeToString(challenge[:]),
			}, domain.OAuthAuthorization{ID: grantID + "-app-grant"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			appUserID = grant.UserID
		}
		resources.appUsers = append(resources.appUsers, struct{ workspace, id string }{key, appUserID})
	}
	prepared, err := legacy.PrepareBoundedMetadata(t.Context())
	if err != nil || !prepared.Ready {
		t.Fatalf("prepare bounded metadata: ready=%t: %v", prepared.Ready, err)
	}
	repo, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	if !repo.BoundedMetadataEnabled() || !repo.RecordJournalReady() {
		t.Fatal("fixture requires bounded metadata and a ready record journal")
	}
	if err := repo.ReloadWorkspace(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	if outcome != nil {
		t.Run("refused-label-cascade", func(t *testing.T) {
			keys := []store.RecordKey{{Kind: "labels", ID: "used-label-0000"}, {Kind: "projects", ID: "project-0000"}}
			before := policyCanonicalRecords(t, repo, key, keys...)
			head, err := repo.RecordJournalHead(t.Context(), data.Workspace.ID)
			if err != nil {
				t.Fatal(err)
			}
			mutated := false
			err = func() error {
				restore := func() {}
				defer func() { restore() }()
				ctx := store.WithSQLStatementObserver(store.ContextWithActor(t.Context(), owner), func(query string) {
					if !mutated && strings.HasPrefix(query, "UPDATE workspace_metadata_records SET data=") {
						mutated = true
						restore = repo.SetMetadataWorkLimitForTesting(1)
					}
				})
				return repo.MutateLabelDeletion(ctx, key, "label.deleted", "used-label-0000", false, func(data *domain.Bootstrap) error {
					data.Labels = nil
					removeLabelReferences(data, map[string]struct{}{"used-label-0000": {}})
					return nil
				})
			}()
			if !mutated || !errors.Is(err, store.ErrMetadataWorkBudget) {
				t.Fatalf("want work refusal after the cascade starts, wrote=%t err=%v", mutated, err)
			}
			checkRefusedLabelCascade(t, repo, key, data.Workspace.ID, head, keys, before)
		})
	}
	database := &scaleDatabase{repo: repo, key: key, users: []domain.User{owner}, config: config}
	handler := database.handler(t, true)
	var upload bytes.Buffer
	form := multipart.NewWriter(&upload)
	file, err := form.CreateFormFile("file", "small-write.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write([]byte("Attachment contents")); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	type route struct {
		name, method string
		status       int
		request      func(int) (path, body, contentType string)
	}
	jsonBody := func(path, body string) (string, string, string) { return path, body, "application/json" }
	routes := []route{
		{"label-unused", http.MethodDelete, 204, func(i int) (string, string, string) { return jsonBody("/api/labels/"+indexedID("unused-label", i), "") }},
		{"label-referenced", http.MethodDelete, 204, func(i int) (string, string, string) { return jsonBody("/api/labels/"+indexedID("used-label", i), "") }},
		{"agent-read", http.MethodPost, 200, func(int) (string, string, string) {
			return jsonBody("/api/agent/sessions/budget-session-slug/read", "{}")
		}},
		{"document-attachment", http.MethodPost, 201, func(i int) (string, string, string) {
			return "/api/documents/" + indexedID("standalone-doc", i) + "/attachments", upload.String(), form.FormDataContentType()
		}},
		{"document-create", http.MethodPost, 201, func(int) (string, string, string) {
			return jsonBody("/api/documents", `{"title":"New document","content":"Small body"}`)
		}},
		{"document-create-linked", http.MethodPost, 201, func(i int) (string, string, string) {
			return jsonBody("/api/documents", fmt.Sprintf(`{"title":"New linked document","projectIds":[%q]}`, indexedID("project", i)))
		}},
		{"document-trash", http.MethodDelete, 204, func(i int) (string, string, string) {
			return jsonBody("/api/documents/"+indexedID("standalone-doc", i), "")
		}},
		{"document-trash-linked", http.MethodDelete, 204, func(i int) (string, string, string) {
			return jsonBody("/api/documents/"+indexedID("linked-doc", i), "")
		}},
		{"oauth-code", http.MethodPost, 200, func(i int) (string, string, string) {
			values := url.Values{"grant_type": {"authorization_code"}, "client_id": {client}, "code": {indexedID(grantID+"-code", i)}, "redirect_uri": {redirect}, "code_verifier": {verifier}}
			return "/oauth/token", values.Encode(), "application/x-www-form-urlencoded"
		}},
		{"oauth-refresh", http.MethodPost, 200, func(i int) (string, string, string) {
			values := url.Values{"grant_type": {"refresh_token"}, "client_id": {client}, "refresh_token": {indexedID(grantID+"-refresh", i)}}
			return "/oauth/token", values.Encode(), "application/x-www-form-urlencoded"
		}},
		{"project-create", http.MethodPost, 201, func(int) (string, string, string) {
			return jsonBody("/api/projects", fmt.Sprintf(`{"name":"New project","teamIds":[%q]}`, team))
		}},
		{"project-resource-remove", http.MethodDelete, 204, func(i int) (string, string, string) {
			return jsonBody("/api/projects/"+indexedID("project", i)+"/resources/remove-me", "")
		}},
		{"project-resource-missing", http.MethodDelete, 404, func(i int) (string, string, string) {
			return jsonBody("/api/projects/"+indexedID("project", i)+"/resources/remove-me", "")
		}},
	}
	if outcome != nil {
		refreshRequest := func(token string) func(int) (string, string, string) {
			return func(int) (string, string, string) {
				values := url.Values{"grant_type": {"refresh_token"}, "client_id": {client}, "refresh_token": {token}}
				return "/oauth/token", values.Encode(), "application/x-www-form-urlencoded"
			}
		}
		appRequest := func(i int) func(int) (string, string, string) {
			return func(int) (string, string, string) {
				values := url.Values{"grant_type": {"authorization_code"}, "client_id": {client}, "code": {indexedID(grantID+"-app", i)}, "redirect_uri": {redirect}, "code_verifier": {verifier}}
				return "/oauth/token", values.Encode(), "application/x-www-form-urlencoded"
			}
		}
		routes = append(routes,
			route{"label-group", http.MethodDelete, 204, func(int) (string, string, string) {
				return jsonBody("/api/label-groups/small-write-group", "")
			}},
			route{"document-create-template", http.MethodPost, 201, func(int) (string, string, string) {
				return jsonBody("/api/documents", `{"templateId":"small-write-template"}`)
			}},
			route{"agent-read-id", http.MethodPost, 200, func(int) (string, string, string) {
				return jsonBody("/api/agent/sessions/budget-session/read", "{}")
			}},
			route{"agent-read-other-owner", http.MethodPost, 404, func(int) (string, string, string) {
				return jsonBody("/api/agent/sessions/other-session-slug/read", "{}")
			}},
			route{"agent-read-deleted", http.MethodPost, 404, func(int) (string, string, string) {
				return jsonBody("/api/agent/sessions/deleted-session/read", "{}")
			}},
			route{"oauth-replay", http.MethodPost, 200, refreshRequest(indexedID(grantID+"-refresh", 0))},
			route{"oauth-revoked", http.MethodPost, 400, refreshRequest(grantID + "-revoked")},
			route{"oauth-expired", http.MethodPost, 400, refreshRequest(grantID + "-expired")},
			route{"oauth-app-code", http.MethodPost, 200, appRequest(0)},
			route{"oauth-app-supersede", http.MethodPost, 200, appRequest(1)},
			route{"project-create-dependency", http.MethodPost, 201, func(int) (string, string, string) {
				return jsonBody("/api/projects", fmt.Sprintf(`{"name":"With dependency","teamIds":[%q],"dependencyIds":["project-0001"]}`, team))
			}},
			route{"project-create-template", http.MethodPost, 201, func(int) (string, string, string) {
				return jsonBody("/api/projects", fmt.Sprintf(`{"templateId":"small-write-template","teamIds":[%q]}`, team))
			}},
		)
	}
	replacements := map[string]string{}
	for i, value := range []string{owner.ID, owner.Email, data.Workspace.ID, key, team, status.ID, client, grantID, subscriber.ID, subscriber.Email, appUserID} {
		if value != "" {
			replacements[value] = fmt.Sprintf("<fixture-%d>", i)
		}
	}
	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			if outcome != nil {
				path, body, kind := route.request(0)
				r := httptest.NewRequestWithContext(t.Context(), route.method, path, strings.NewReader(body))
				r.Header.Set("Content-Type", kind)
				outcome(t, route.name, captureSmallWriteOutcome(t, database, handler, r, data.Workspace.ID, route.name, route.status, replacements))
				return
			}
			var elapsed, waits, holds []time.Duration
			var combinedPeak, requestPeak, statements, locks int
			writerID := indexedID("project", projects-1)
			for i := range samples + 1 {
				gate := make(chan struct{}, 1)
				entered := make(chan struct{})
				done := make(chan error, 1)
				var firstLoad sync.Once
				var heldRowErr error
				var wait, held time.Duration
				var acquired int
				releaseLoad := make(chan struct{})
				repo.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(ctx context.Context, _ string, apply func() error) error {
					load, _ := ctx.Value(smallWriteLoadKey{}).(bool)
					start := time.Now()
					select {
					case gate <- struct{}{}:
					case <-ctx.Done():
						return ctx.Err()
					}
					defer func() { <-gate }()
					if load {
						firstLoad.Do(func() {
							if i == 0 {
								release := repo.HoldWriteLockForTesting()
								defer release()
							}
							if i == 0 && config.Driver == "mysql" {
								heldRowErr = holdSmallWriteMySQLRow(ctx, lockDB, key, writerID, strings.HasPrefix(route.name, "oauth-"), entered, releaseLoad)
								return
							}
							close(entered)
							// The unrelated writer holds the workspace lock across
							// the measured request and commits only after it. A
							// commit landing inside the request's window made the
							// point write redo its whole mutation (ErrConcurrentWrite),
							// so the budget depended on timing.
							<-releaseLoad
						})
						if heldRowErr != nil {
							return heldRowErr
						}
						return apply()
					}
					acquired++
					wait += time.Since(start)
					start = time.Now()
					err := apply()
					held += time.Since(start)
					return err
				}))
				loadCtx := store.WithScopedSelectionWrite(context.WithValue(t.Context(), smallWriteLoadKey{}, true))
				go func() {
					done <- repo.MutateWorkspaceScoped(loadCtx, key, "project.updated", writerID, nil,
						store.MetadataRecordScope{Write: []store.RecordKey{{Kind: "projects", ID: writerID}}}, func(data *domain.Bootstrap) error {
							data.Projects[0].Summary += "."
							return nil
						})
				}()
				select {
				case <-entered:
				case err := <-done:
					t.Fatalf("unrelated writer: %v", err)
				case <-time.After(10 * time.Second):
					t.Fatal("unrelated writer did not acquire the workspace lock")
				}
				path, body, kind := route.request(i)
				var calls atomic.Int32
				deadline, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				requestCtx, admission := store.WithInteractiveWrite(deadline, time.Time{})
				requestCtx = store.WithSQLStatementObserver(requestCtx, func(string) { calls.Add(1) })
				r := httptest.NewRequestWithContext(requestCtx, route.method, path, strings.NewReader(body))
				r.Header.Set("Content-Type", kind)
				w := httptest.NewRecorder()
				repo.MetadataWorkPeakForTesting()
				began := time.Now()
				handler.ServeHTTP(&writeAdmissionWriter{ResponseWriter: w, ctx: requestCtx, admission: admission}, r)
				duration := time.Since(began)
				work := repo.MetadataWorkPeakForTesting()
				cancel()
				close(releaseLoad)
				if err := <-done; err != nil {
					t.Fatalf("unrelated writer failed: %v", err)
				}
				repo.SetWorkspaceCoordinator(nil)
				if w.Code != route.status {
					t.Fatalf("response status = %d, want %d (server timing %q)", w.Code, route.status, w.Header().Values("Server-Timing"))
				}
				if _, count := admission.LockWait(); count != 0 {
					t.Fatalf("point write waited %d times for writeMu", count)
				}
				if i == 0 {
					requestPeak = work
				}
				if i != 0 {
					elapsed, waits, holds = append(elapsed, duration), append(waits, wait), append(holds, held)
					combinedPeak, statements, locks = max(combinedPeak, work), max(statements, int(calls.Load())), locks+acquired
				}
			}
			p := func(timings []time.Duration, percentile int) time.Duration {
				slices.Sort(timings)
				return timings[(percentile*len(timings)+99)/100-1].Round(time.Millisecond)
			}
			t.Logf("%s n=%d p50=%s p95=%s lock_wait_p50=%s lock_wait_p95=%s lock_held_p50=%s lock_held_p95=%s lock_acquisitions=%d max_sql=%d request_work=%d combined_peak_work=%d", config.Driver, samples,
				p(elapsed, 50), p(elapsed, 95), p(waits, 50), p(waits, 95), p(holds, 50), p(holds, 95), locks, statements, requestPeak, combinedPeak)
			if locks != 0 || statements > 150 || requestPeak > smallWriteWorkBudgetMiB[route.name]<<20 {
				t.Fatalf("point write exceeded budget: coordinator acquisitions=%d, SQL statements=%d, work bytes=%d", locks, statements, requestPeak)
			}
		})
	}
}

func holdSmallWriteMySQLRow(ctx context.Context, db *sql.DB, workspace, project string, lockRoot bool, entered chan<- struct{}, release <-chan struct{}) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var found int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=? FOR UPDATE`, workspace, project).Scan(&found); err != nil {
		return err
	}
	if lockRoot {
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM workspace_states WHERE workspace_key=? FOR UPDATE`, workspace).Scan(&found); err != nil {
			return err
		}
	}
	close(entered)
	select {
	case <-release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func seedSmallWriteMembers(t *testing.T, config store.DatabaseConfig, workspaceID, teamID, ownerID, prefix string) *sql.DB {
	t.Helper()
	database := &scaleDatabase{config: config}
	rows := database.query(t, "SELECT id FROM auth_users WHERE id=?", ownerID)
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	db := database.reader
	t.Cleanup(func() { _ = db.Close() })
	bind := func(statement string) string {
		if config.Driver == "postgres" || config.Driver == "postgresql" {
			for i := 1; strings.Contains(statement, "?"); i++ {
				statement = strings.Replace(statement, "?", fmt.Sprintf("$%d", i), 1)
			}
		}
		return statement
	}
	ctx := t.Context()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	var ids []string
	for i := 1; i < 300; i++ {
		id := fmt.Sprintf("%s-member-%03d", prefix, i)
		ids = append(ids, id)
		statements := []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO auth_users(id,email,name,display_name,avatar_url,password_hash,email_verified_at,active,created_at,updated_at)
			 SELECT ?,?,?,?,?,password_hash,?,1,?,? FROM auth_users WHERE id=?`, []any{id, id + "@example.test", id, id, strings.Repeat("a", 256), stamp, stamp, stamp, ownerID}},
			{`INSERT INTO workspace_memberships(workspace_id,user_id,role,status,joined_at,last_seen_at) VALUES(?,?,'member','active',?,?)`, []any{workspaceID, id, stamp, stamp}},
			{`INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at,origin) VALUES(?,?,?,'member',?,'invitation')`, []any{workspaceID, teamID, id, stamp}},
		}
		for _, statement := range statements {
			if _, err := tx.ExecContext(ctx, bind(statement.sql), statement.args...); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer tx.Rollback()
		for _, id := range ids {
			for _, statement := range []struct {
				sql  string
				args []any
			}{
				{`DELETE FROM team_memberships WHERE workspace_id=? AND user_id=?`, []any{workspaceID, id}},
				{`DELETE FROM workspace_memberships WHERE workspace_id=? AND user_id=?`, []any{workspaceID, id}},
				{`DELETE FROM auth_users WHERE id=?`, []any{id}},
			} {
				if _, err := tx.ExecContext(ctx, bind(statement.sql), statement.args...); err != nil {
					t.Error(err)
					return
				}
			}
		}
		if err := tx.Commit(); err != nil && err != sql.ErrTxDone {
			t.Error(err)
		}
	})
	return db
}
