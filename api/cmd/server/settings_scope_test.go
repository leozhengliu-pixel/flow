package main

import (
	"bytes"
	"fmt"
	"mime/multipart"
	"net/http"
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
		data.Webhooks = append(data.Webhooks, domain.Webhook{ID: "settings-hook", CreatorID: owner.ID, TeamRestriction: "selected", TeamIDs: []string{data.Teams[0].ID}})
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
