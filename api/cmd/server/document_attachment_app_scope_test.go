package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// An application owns a document on a project shared by A and B. Its key
// now covers only A. While both teams are private the app can edit through A.
// Once A opens, B alone restricts the document and the same key cannot edit.
func TestDocumentAttachmentAppInheritedScope(t *testing.T) {
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			base := f.host.URL + "/api"
			teams := base + "/workspaces/" + workspace + "/teams"
			private := func(key string) string {
				t.Helper()
				return authRequest[domain.Team](t, f.admin, http.MethodPost, teams,
					map[string]any{"name": key, "key": key, "private": true}, "", http.StatusCreated).ID
			}
			a, b := private("UPA"), private("UPB")
			project := authRequest[domain.Project](t, f.admin, http.MethodPost, base+"/projects",
				map[string]any{"name": "Shared project", "teamIds": []string{a, b}}, workspace, http.StatusCreated)
			app := authRequest[domain.OAuthApplication](t, f.admin, http.MethodPost, base+"/oauth-applications",
				map[string]any{"name": "Document author", "scopes": []string{"read", "write"}, "supportsClientCredentials": true}, workspace, http.StatusCreated)
			token := applicationFormToken(t, f.host, app, "read write", http.StatusOK)
			f.resources.appUsers = append(f.resources.appUsers, struct{ workspace, id string }{workspace, token.Subject})
			apps := authRequest[[]domain.ApplicationInstallation](t, f.admin, http.MethodGet, base+"/application-installations", nil, workspace, http.StatusOK)
			index := slices.IndexFunc(apps, func(item domain.ApplicationInstallation) bool { return item.ClientID == app.ClientID })
			if index < 0 {
				t.Fatal("missing application installation")
			}
			installation := apps[index]
			grant := func(ids ...string) {
				t.Helper()
				installation.AllPublicTeams, installation.TeamIDs = false, ids
				authRequest[map[string]any](t, f.admin, http.MethodPatch, base+"/application-installations/"+installation.ID, installation, workspace, http.StatusOK)
			}
			grant(a, b)
			input, err := json.Marshal(map[string]any{"title": "Inherited", "projectIds": []string{project.ID}})
			if err != nil {
				t.Fatal(err)
			}
			raw := applicationBearerRequest(t, f.host, token.Token, http.MethodPost, "/api/documents", string(input), http.StatusCreated)
			doc := decodeInto[domain.Document](t, raw)
			if doc.ID == "" || doc.Creator.ID != token.Subject || token.Actor != "app" {
				t.Fatal("expected the application to create the document")
			}
			grant(a)

			// Use the complete graph and the current credential independently of
			// the writer's projected callback inputs.
			checkScope := func(outside bool) {
				t.Helper()
				ctx, closeOutputs := beginMetadataOutputReads(t.Context())
				defer closeOutputs()
				auth, err := repo.AuthenticateAPIKeyRecord(ctx, workspace, secretHash(token.Token), applicationApproved)
				if err != nil || !auth.User.App || auth.User.ID != doc.Creator.ID || !slices.Equal(auth.Key.TeamIDs, []string{a}) {
					t.Fatalf("expected the same live application credential restricted to A: %v", err)
				}
				data, found, err := repo.WorkspaceMetadataScoped(t.Context(), workspace, store.MetadataRecordScope{
					Fields: []string{"teams", "teamSettings"}, Read: []store.RecordKey{{Kind: "documents", ID: doc.ID}},
				})
				if err != nil || !found || len(data.Documents) != 1 {
					t.Fatalf("read the complete team graph and document: %v", err)
				}
				target := data.Documents[0]
				if len(target.TeamIDs) != 0 || !slices.Contains(target.InheritedTeamIDs, a) || !slices.Contains(target.InheritedTeamIDs, b) {
					t.Fatal("expected the project to supply both inherited teams")
				}
				if got := !store.NewDocumentRoleEvaluator(data, &auth.Key).WithinKeyTeams(target); got != outside {
					t.Fatalf("complete graph outside scope=%t, want %t", got, outside)
				}
			}
			checkScope(false)
			upload := func(storage *cancelAfterAttachmentPut) int {
				t.Helper()
				f.service.objectStore = storage
				body, contentType := agentUploadFormType(t, "tiny.txt", "text/plain", []byte("upload"))
				r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/documents/"+doc.ID+"/attachments", body)
				r.Header.Set("Content-Type", contentType)
				r.Header.Set("Authorization", "Bearer "+token.Token)
				r.Header.Set("X-Workspace-Key", workspace)
				w := httptest.NewRecorder()
				f.host.Config.Handler.ServeHTTP(w, r)
				if storage.put == "" {
					t.Fatalf("upload refused before transfer, HTTP %d", w.Code)
				}
				return w.Code
			}
			first := &cancelAfterAttachmentPut{cancel: func() {}}
			if status := upload(first); status != http.StatusCreated {
				t.Fatalf("authorized upload status=%d", status)
			}
			next := &cancelAfterAttachmentPut{cancel: func() {
				authRequest[domain.Team](t, f.admin, http.MethodPatch, teams+"/"+a, map[string]any{"private": false}, "", http.StatusOK)
				checkScope(true)
			}}
			if status := upload(next); status != http.StatusForbidden || next.deleted != next.put || next.deleteErr != nil {
				t.Errorf("after scope narrowed status=%d object removed=%t error=%v", status, next.deleted == next.put, next.deleteErr)
			}
			events, err := repo.Events(t.Context(), doc.ID)
			if err != nil {
				t.Fatal(err)
			}
			var created int
			for _, event := range events {
				if event.Type == "document.attachment_created" {
					created++
				}
			}
			stored := mustDocument(t, repo, workspace, doc.ID)
			if created != 1 || len(stored.Attachments) != 1 || stored.Attachments[0].URL != "/uploads/"+first.put {
				t.Errorf("expected only the first upload, events=%d attachments=%d", created, len(stored.Attachments))
			}
		})
	}
}
