package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestSettingsSkipUnrelatedRows(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	db := openOutageVerificationDB(t, config)
	ws, owner := f.data.Workspace.URLKey, f.data.Viewer
	marker := idgen.New("settings-unrelated-")
	const size = 300
	app := idgen.New("settings-app-")
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.settings_rows", "", nil, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		for i := range size {
			id := fmt.Sprintf("%s%d", marker, i)
			data.Issues = append(data.Issues, domain.Issue{ID: id, Identifier: fmt.Sprintf("SET-%d", i+1), Title: id, Team: data.Teams[0], State: data.States[0], Creator: owner, Version: 1, CreatedAt: now, UpdatedAt: now})
			data.Comments[id] = []domain.Comment{{ID: id + "-comment", Body: id, User: owner, Version: 1, CreatedAt: now}}
		}
		data.IntegrationConnections = append(data.IntegrationConnections, domain.IntegrationConnection{ID: "provider", Provider: "gitlab", Status: "connected", Config: map[string]string{}})
		data.OAuthApplications = append(data.OAuthApplications, domain.OAuthApplication{ID: app, Name: "Settings", ClientID: idgen.New("settings-client-"), CreatorID: owner.ID})
		data.Webhooks = append(data.Webhooks, domain.Webhook{ID: "settings-audit", AuditLog: true}, domain.Webhook{ID: "settings-hook", CreatorID: owner.ID, TeamRestriction: "selected", TeamIDs: []string{data.Teams[0].ID}})
		return nil
	}); err != nil {
		t.Fatal("settings fixture failed")
	}
	for _, table := range []string{"issue_records WHERE", "workspace_content_records WHERE kind='comment' AND"} {
		read := taskIssueSelect{"SELECT id FROM " + table + " workspace_key=?", []any{ws}}
		if n := read.markedRows(t, db, config.Driver, marker); n != size {
			t.Fatalf("seeded %d unrelated rows in %s", n, table)
		}
	}
	cookie := outageCookie(ws, sessionTokenOf(t, f.admin, f.host.URL))
	workspace := "/api/workspaces/" + ws
	application := "/api/oauth-applications/" + app
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("file", "logo.png")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write([]byte("\x89PNG\r\n\x1a\nflow"))
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		method, path, body string
		status             int
	}{
		{"PATCH", workspace, `{"icon":"star"}`, 200},
		{"POST", workspace + "/logo", body.String(), 200},
		{"DELETE", workspace + "/logo", "", 200},
		{"POST", "/api/identity-providers", `{"name":"Settings","type":"oidc","issuer":"https://issuer.example.test","clientId":"test"}`, 201},
		{"GET", "/api/identity-providers", "", 200},
		{"GET", "/api/integrations", "", 200},
		{"GET", "/api/integrations/gitlab/provider/oauth-application", "", 200},
		{"POST", "/api/integrations/gitlab/provider/token/rotate", "", 422},
		{"PUT", "/api/integrations/gitlab/provider/token/rotation", `{"enabled":true}`, 422},
		{"GET", application + "/failures", "", 200},
		{"GET", application + "/sync-groups", "", 200},
		{"GET", application + "/manifest", "", 200},
		{"GET", application + "/installs", "", 200},
		{"GET", application + "/developer-token", "", 404},
		{"POST", "/api/webhooks/settings-audit/test", "", 404},
		{"POST", "/api/webhooks/settings-hook/deliveries/missing/redeliver", "", 404},
		{"DELETE", "/api/integrations/gitlab/provider", "", 204},
	} {
		t.Run(item.method+item.path, func(t *testing.T) {
			var mu sync.Mutex
			var statements, detached int
			var reads []taskIssueSelect
			// BootstrapFor starts its own context, outside the request observer.
			repo.SetSkeletalReadObserverForTesting(func(name string) {
				if name == "BootstrapFor" {
					mu.Lock()
					detached++
					mu.Unlock()
				}
			})
			defer repo.SetSkeletalReadObserverForTesting(nil)
			ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
				mu.Lock()
				defer mu.Unlock()
				statements++
				q = strings.TrimSpace(q)
				if (strings.HasPrefix(q, "SELECT ") || strings.HasPrefix(q, "WITH ")) && (strings.Contains(q, " issue_records ") || strings.Contains(q, " workspace_content_records ")) {
					reads = append(reads, taskIssueSelect{q, slices.Clone(args)})
				}
			})
			req := outageRequest{item.method, item.path, item.body, func(r *http.Request) {
				cookie(r)
				if item.method == "POST" && item.path == workspace+"/logo" {
					r.Header.Set("Content-Type", form.FormDataContentType())
				}
			}}
			w := req.serve(ctx, f.host.Config.Handler)
			mu.Lock()
			total, full, observed := statements, detached, slices.Clone(reads)
			mu.Unlock()
			var issues, content, locked int
			for _, read := range observed {
				n := read.markedRows(t, db, config.Driver, marker)
				if strings.Contains(read.query, " workspace_content_records ") {
					content += n
				} else {
					issues += n
				}
				if strings.Contains(read.query, " FOR UPDATE") || strings.Contains(read.query, " FOR SHARE") {
					locked += n
				}
			}
			t.Logf("statements=%d unrelated issues=%d content=%d locked=%d detached bootstraps=%d", total, issues, content, locked, full)
			if w.Code != item.status || total == 0 || issues+content+locked+full != 0 {
				t.Errorf("HTTP %d, want %d and observed SQL with no unrelated rows or full reads", w.Code, item.status)
			}
		})
	}
}

func TestSettingsScopeDifferential(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := setupPolicyDifferential(t, repo)
	ws := f.data.Workspace.URLKey
	app := idgen.New("settings-app-")
	client := idgen.New("settings-client-")
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.settings_access", "", nil, func(data *domain.Bootstrap) error {
		index := slices.IndexFunc(data.Projects, func(p domain.Project) bool { return p.ID == "m2-unrelated" })
		if index < 0 || len(data.Projects[index].TeamIDs) == 0 {
			return fmt.Errorf("private team fixture missing")
		}
		private := data.Projects[index].TeamIDs[0]
		data.IdentityProviders = []domain.IdentityProvider{{ID: "provider", Name: "Issuer", WorkspaceID: data.Workspace.ID}}
		data.IntegrationConnections = []domain.IntegrationConnection{{ID: "connection", Provider: "gitlab", Config: map[string]string{"memberOAuthApplicationId": "configured"}}}
		data.OAuthApplications = []domain.OAuthApplication{{ID: app, ClientID: client, Name: "Settings"}}
		data.OAuthAuthorizations = []domain.OAuthAuthorization{{ID: "grant", ClientID: client, UserID: f.data.Viewer.ID}}
		data.OAuthSyncGroupRequests = []domain.OAuthSyncGroupRequest{{ID: "sync", ApplicationID: app, TeamID: private}}
		data.Webhooks = []domain.Webhook{
			{ID: "public", ApplicationID: app, CreatorID: f.principals[2].user.ID, TeamRestriction: "selected", TeamIDs: []string{f.public}},
			{ID: "private", CreatorID: f.principals[3].user.ID, TeamRestriction: "selected", TeamIDs: []string{private}},
			{ID: "audit", CreatorID: f.data.Viewer.ID, AuditLog: true},
		}
		for i := range store.MetadataRecordBatchMaxKeys + 1 {
			data.WebhookFailureEvents = append(data.WebhookFailureEvents, domain.WebhookFailureEvent{ID: fmt.Sprintf("failure-%d", i), WebhookID: "public"})
		}
		return nil
	}); err != nil {
		t.Fatal("settings fixture failed")
	}
	service := &server{store: repo}
	f.matrix(t, func(t *testing.T, user domain.User, key *domain.APIKey) {
		r := f.literalRequest(user, key, nil)
		legacy, err := service.workspaceDataWithError(r)
		if err != nil || legacy.Viewer.ID != user.ID {
			t.Fatal("legacy settings projection failed")
		}
		w := httptest.NewRecorder()
		got, ok := service.settingsFields(w, r, "identityProviders", "integrationConnections", "oauthApplications", "oauthAuthorizations", "oauthSyncGroupRequests", "webhookFailureEvents", "webhooks", "viewer")
		if !ok || got.Viewer.ID != legacy.Viewer.ID || got.ViewerRole != legacy.ViewerRole || !reflect.DeepEqual(got.Workspace, legacy.Workspace) ||
			!reflect.DeepEqual(got.IdentityProviders, legacy.IdentityProviders) || !reflect.DeepEqual(got.IntegrationConnections, legacy.IntegrationConnections) ||
			!reflect.DeepEqual(got.OAuthApplications, legacy.OAuthApplications) || !reflect.DeepEqual(got.OAuthAuthorizations, legacy.OAuthAuthorizations) ||
			!reflect.DeepEqual(got.OAuthSyncGroupRequests, legacy.OAuthSyncGroupRequests) || !reflect.DeepEqual(got.WebhookFailureEvents, legacy.WebhookFailureEvents) ||
			!reflect.DeepEqual(got.Webhooks, legacy.Webhooks) {
			t.Fatalf("settings projection changed (HTTP %d)", w.Code)
		}
		for _, id := range []string{"public", "private", "audit", "missing"} {
			r.SetPathValue("id", id)
			want := slices.ContainsFunc(legacy.Webhooks, func(h domain.Webhook) bool { return h.ID == id && webhookActorCanManage(&legacy, user, h) })
			response := httptest.NewRecorder()
			read := service.readWebhookSettingsPoint(response, r, false)
			if read != nil {
				defer read.Close()
			}
			if want != (read != nil) || !want && response.Code != http.StatusNotFound || want && (response.Code != http.StatusOK || read.Data.Webhooks[0].ID != id) {
				t.Errorf("webhook %s management changed (HTTP %d)", id, response.Code)
			}
		}
	})
}

func TestSettingsScopeUnavailable(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	cookie := outageCookie(f.data.Workspace.URLKey, sessionTokenOf(t, f.admin, f.host.URL))
	req := outageRequest{"GET", "/api/integrations", "", cookie}
	handler := f.host.Config.Handler
	t.Run("queue", func(t *testing.T) {
		repo.SetLegacyViewQueueForTesting(0, time.Second)
		release := repo.HoldLegacyViewLaneForTesting()
		defer release()
		r := req.request(t.Context())
		ctx, refused, finish := store.WithLegacyViewBusyRecorder(r.Context())
		defer finish()
		ctx = context.WithValue(ctx, authUserContextKey{}, f.data.Viewer)
		w := httptest.NewRecorder()
		(&server{store: repo}).listIntegrations(w, r.WithContext(ctx))
		if !refused() {
			t.Fatal("settings queue refusal not observed")
		}
		assertRetryableOutage(t, w)
	})
	t.Run("membership", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		w := serveAtWriterRead(t, ctx, handler, req, "settingsFields", outageRoleRead, func() { <-ctx.Done() })
		assertDatabaseOutage(t, w)
	})
	t.Run("membership canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		w := serveAtWriterRead(t, ctx, handler, req, "settingsFields", outageRoleRead, cancel)
		if w.Code != http.StatusRequestTimeout || w.Header().Get("Retry-After") != "" {
			t.Fatalf("canceled membership read returned HTTP %d, want 408 without retry", w.Code)
		}
	})
}

func TestSettingsWebhookReadReleasedBeforeDelivery(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := resourceAccessScaleFixture(t, repo)
	ws := f.data.Workspace
	receiver := newWebhookReceiver(t, http.StatusOK)
	id := idgen.New("settings-hook-")
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws.URLKey, "test.settings_delivery", "", nil, func(data *domain.Bootstrap) error {
		data.Webhooks = append(data.Webhooks, domain.Webhook{ID: id, Enabled: true, URL: receiver.server.URL, CreatorID: f.data.Viewer.ID})
		return nil
	}); err != nil {
		t.Fatal("webhook fixture failed")
	}
	before := repo.MetadataWorkUsedForTesting()
	probe, err := repo.BeginWebhookSettingsRead(t.Context(), ws.URLKey, ws.ID, f.data.Viewer.ID, id, false)
	if err != nil {
		t.Fatal("webhook read failed")
	}
	reserved := repo.MetadataWorkUsedForTesting() - before
	probe.Close()
	if reserved <= 0 || repo.MetadataWorkUsedForTesting() != before {
		t.Fatal("webhook reservation was not observable")
	}
	// The receiver cannot answer until it has measured the work still held by the sender.
	during := make(chan int, 2)
	receiver.mu.Lock()
	receiver.status = func() int {
		during <- repo.MetadataWorkUsedForTesting()
		return http.StatusOK
	}
	receiver.mu.Unlock()
	service := &server{store: repo, authDisabled: true}
	var original string
	for _, action := range []string{"test", "redeliver"} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/webhooks/"+id+"/"+action, nil)
		r.Header.Set("X-Workspace-Key", ws.URLKey)
		r.SetPathValue("id", id)
		w := httptest.NewRecorder()
		if action == "test" {
			service.testWebhook(w, r)
		} else {
			r.SetPathValue("deliveryId", original)
			service.redeliverWebhookDelivery(w, r)
		}
		var result domain.WebhookDelivery
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.ID == "" || result.Status != domain.WebhookDeliverySucceeded {
			t.Fatalf("%s did not complete delivery (HTTP %d)", action, w.Code)
		}
		original = result.ID
		select {
		case used := <-during:
			if used != before {
				t.Errorf("%s held %d additional bytes before the response, want zero", action, used-before)
			}
		default:
			t.Fatalf("%s did not reach the receiver", action)
		}
	}
}
