package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// The upload may outlive the session or the workspace that authorized it.
// Run the competing operation synchronously after Put reads the final byte,
// before the server tries to append the attachment.
func TestDocumentAttachmentUploadIdentity(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	for driver, repo := range scaleServerTestStores(t) {
		for _, mode := range []string{"current", "project", "cycle", "initiative", "longer-session", "logout", "suspended", "recreated", "policy"} {
			t.Run(driver+"/"+mode, func(t *testing.T) {
				if !repo.SmallRecordWritesEnabled() {
					t.Fatal("expected the bounded document writer")
				}
				storage := &cancelAfterAttachmentPut{}
				svc := &server{store: repo, objectStore: storage, uploadPath: t.TempDir()}
				host := httptest.NewServer(newTestHandler(t, svc))
				t.Cleanup(host.Close)
				f := scaleCreateFixture(t, repo, svc, host)
				workspace := f.data.Workspace.URLKey
				doc := authRequest[domain.Document](t, f.admin, http.MethodPost, host.URL+"/api/documents",
					map[string]string{"title": "Upload target"}, workspace, http.StatusCreated)
				body, contentType := agentUploadFormType(t, "small.txt", "text/plain", []byte("hello"))
				r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/documents/"+doc.ID+"/attachments", body)
				r.Header.Set("Content-Type", contentType)
				r.Header.Set("X-Workspace-Key", workspace)
				origin, err := url.Parse(host.URL)
				if err != nil {
					t.Fatal(err)
				}
				for _, cookie := range f.admin.Jar.Cookies(origin) {
					r.AddCookie(cookie)
				}
				session, err := r.Cookie(sessionCookieName)
				if err != nil {
					t.Fatal(err)
				}
				var published atomic.Int32
				repo.SetRealtimeSink(func(key string, event domain.RealtimeEvent) {
					if key == workspace && event.AggregateID == doc.ID && event.Type == "document.attachment_created" {
						published.Add(1)
					}
				})
				defer repo.SetRealtimeSink(nil)
				interleaved := false
				reader := f.data.Viewer.ID
				change := func(event string, edit func(*domain.Bootstrap)) {
					t.Helper()
					before, err := repo.DocumentBodySocketEpoch(t.Context(), workspace)
					if err != nil {
						t.Fatal(err)
					}
					if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, event, "unrelated", nil, func(data *domain.Bootstrap) error {
						edit(data)
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					if after, err := repo.DocumentBodySocketEpoch(t.Context(), workspace); err != nil || after == before {
						t.Fatalf("%s did not advance the access policy stamp: %v", event, err)
					}
				}
				storage.cancel = func() {
					switch mode {
					case "project":
						change("project.created", func(data *domain.Bootstrap) {
							data.Projects = append(data.Projects, domain.Project{ID: "project_unrelated", Name: "Unrelated", TeamIDs: []string{data.Teams[0].ID}})
						})
					case "cycle":
						change("cycle.created", func(data *domain.Bootstrap) {
							data.Cycles = append(data.Cycles, domain.Cycle{ID: "cycle_unrelated", Name: "Unrelated", TeamID: data.Teams[0].ID})
						})
					case "initiative":
						change("initiative.created", func(data *domain.Bootstrap) {
							data.Initiatives = append(data.Initiatives, domain.Initiative{ID: "initiative_unrelated", Name: "Unrelated"})
						})
					case "longer-session":
						// The access rules changed, but this session still satisfies them.
						change("workspace_preferences.updated", func(data *domain.Bootstrap) {
							data.WorkspaceSettings.SessionDurationDays = 90
						})
					case "suspended":
						other, _, err := repo.Register(t.Context(), "Second owner", idgen.New("attachment-owner-")+"@example.test", "attachment-fixture-password")
						if err != nil {
							t.Fatal(err)
						}
						if err := repo.EnsureWorkspaceMembership(t.Context(), f.data.Workspace.ID, other.ID); err != nil {
							t.Fatal(err)
						}
						if err := repo.UpdateMemberRole(t.Context(), f.data.Workspace.ID, other.ID, "owner"); err != nil {
							t.Fatal(err)
						}
						if err := repo.SuspendMember(t.Context(), f.data.Workspace.ID, f.data.Viewer.ID); err != nil {
							t.Fatal(err)
						}
						reader = other.ID
					case "policy":
						auth, err := repo.SessionAuthentication(t.Context(), session.Value)
						if err != nil || auth.MFAVerifiedAt != nil {
							t.Fatalf("expected a session without second-factor verification: %v", err)
						}
						err = repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "workspace_preferences.updated", "workspace", nil, func(data *domain.Bootstrap) error {
							data.WorkspaceSettings.RequireTwoFactor = true
							return nil
						})
						if err != nil {
							t.Fatal(err)
						}
						if data, ok := repo.WorkspaceSettingsMetadata(workspace); !ok || !data.WorkspaceSettings.RequireTwoFactor {
							t.Fatal("new policy was not installed")
						}
					case "logout":
						if err := repo.Logout(t.Context(), session.Value); err != nil {
							t.Fatal(err)
						}
						if _, err := repo.AuthenticateSession(t.Context(), session.Value); !errors.Is(err, store.ErrAuthInvalid) {
							t.Fatalf("expected the uploaded file's session to be revoked, got %v", err)
						}
					case "recreated":
						// Keep the actor, URL key and document ID. The replacement
						// is already installed when the attachment writer starts.
						if err := repo.DeleteWorkspace(t.Context(), workspace); err != nil {
							t.Fatal(err)
						}
						ctx := store.ContextWithActor(t.Context(), f.data.Viewer)
						next, err := repo.CreateWorkspaceWith(ctx, "Replacement", workspace, "us", func(data *domain.Bootstrap) error {
							data.Documents = []domain.Document{doc}
							return nil
						})
						if err != nil || next.Workspace.ID == f.data.Workspace.ID || next.Workspace.URLKey != workspace {
							t.Fatalf("failed to replace the workspace under the original key: %v", err)
						}
					}
					interleaved = true
				}
				if mode == "current" {
					defer checkMySQLCaptureStep(t, repo, workspace, "documents", doc.ID)()
				}
				w := httptest.NewRecorder()
				host.Config.Handler.ServeHTTP(w, r)
				if !interleaved || storage.put == "" {
					t.Fatalf("upload did not reach storage, status=%d", w.Code)
				}
				want := 0
				switch mode {
				case "current", "project", "cycle", "initiative", "longer-session":
					want = 1
				}
				if want == 1 {
					if w.Code != http.StatusCreated || storage.deleted != "" {
						t.Errorf("live session status=%d deleted=%t", w.Code, storage.deleted != "")
					}
				} else {
					if w.Code != http.StatusForbidden && w.Code != http.StatusUnauthorized && !(mode == "recreated" && w.Code == http.StatusNotFound) {
						t.Errorf("upload should be refused, got HTTP %d", w.Code)
					}
					if storage.deleted != storage.put || storage.deleteErr != nil {
						t.Errorf("refused object was not removed: %v", storage.deleteErr)
					}
				}
				events, err := repo.Events(t.Context(), doc.ID)
				if err != nil {
					t.Fatal(err)
				}
				committed := 0
				for _, event := range events {
					if event.Type == "document.attachment_created" {
						committed++
					}
				}
				if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
					t.Fatal(err)
				}
				read, err := repo.BeginDocumentRead(t.Context(), workspace, reader, nil, store.DocumentReadRequest{Ref: doc.ID, SkipProjects: true})
				if err != nil {
					t.Fatal(err)
				}
				defer read.Close()
				if len(read.Data.Documents) != 1 || read.Data.Documents[0].ID != doc.ID {
					t.Fatal("missing upload target after SQL reload")
				}
				if count := len(read.Data.Documents[0].Attachments); count != want || committed != want || int(published.Load()) != want {
					t.Errorf("attachments=%d committed=%d published=%d want=%d", count, committed, published.Load(), want)
				}
			})
		}
	}
}
