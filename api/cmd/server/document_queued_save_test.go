package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Change the policy after preparing the edit and its audience, before
// starting the commit transaction. Count the attempts up to that boundary.
func TestDocumentSaveQueuedAccess(t *testing.T) {
	for _, change := range []string{"project", "feature", "grant", "membership", "restored", "session", "subscriber"} {
		t.Run(change, func(t *testing.T) {
			repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
			f := resourceAccessScaleFixture(t, repo)
			ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
			member, user := resourceAccessScaleJoin(t, f, "Editor", fmt.Sprintf("edit%d@example.com", time.Now().UnixNano()), "member", team)
			doc := domain.Document{ID: "document_queued", Title: "Before", Creator: f.data.Viewer, Version: 1, Restricted: true, TeamIDs: []string{team}}
			doc.Permissions = defaultDocumentGrants(doc, time.Now().UTC())
			editor := member
			if change == "subscriber" {
				editor = f.admin
				doc.SubscriberIDs = []string{user.ID}
			}
			mutate := func(fn func(*domain.Bootstrap)) {
				t.Helper()
				ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), f.data.Viewer))
				if err := repo.MutateWorkspace(ctx, ws, "test.policy", "", nil, func(data *domain.Bootstrap) error {
					fn(data)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			setFeature := func(data *domain.Bootstrap, enabled bool) {
				if data.WorkspaceSettings.FeatureFlags == nil {
					data.WorkspaceSettings.FeatureFlags = make(map[string]bool)
				}
				data.WorkspaceSettings.FeatureFlags["documents"] = enabled
			}
			mutate(func(data *domain.Bootstrap) {
				data.Documents = append(data.Documents, doc)
				if change == "feature" {
					setFeature(data, true)
				}
			})
			membership := func(on bool) {
				t.Helper()
				if err := repo.SetTeamMembership(t.Context(), f.data.Workspace.ID, team, user.ID, "member", on); err != nil {
					t.Fatal(err)
				}
			}
			var attempts, checks atomic.Int32
			ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
				if attempts.Load() > 0 && strings.Contains(query, "SELECT provider,issuer,mfa_verified_at FROM auth_session_security") {
					checks.Add(1)
				}
			})
			url := f.host.URL + "/api/documents/" + doc.ID
			req := httptest.NewRequestWithContext(ctx, http.MethodPatch, url, strings.NewReader(`{"title":"After","content":"Saved"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Workspace-Key", ws)
			var token string
			for _, cookie := range editor.Jar.Cookies(req.URL) {
				req.AddCookie(cookie)
				if cookie.Name == sessionCookieName {
					token = cookie.Value
				}
			}
			var changing atomic.Bool
			defer store.SetResidentWriteBeforeCommitForTesting(func() {
				if changing.Load() || attempts.Add(1) != 1 {
					return
				}
				changing.Store(true)
				defer changing.Store(false)
				switch change {
				case "project":
					authRequest[domain.Project](t, f.admin, http.MethodPost, f.host.URL+"/api/projects", map[string]any{"name": "Unrelated", "teamIds": []string{team}}, ws, http.StatusCreated)
				case "feature":
					before, err := repo.AuthzEpoch(t.Context(), f.data.Workspace.ID)
					if err != nil {
						t.Fatal(err)
					}
					mutate(func(data *domain.Bootstrap) { setFeature(data, false) })
					after, err := repo.AuthzEpoch(t.Context(), f.data.Workspace.ID)
					if err != nil || before != after {
						t.Fatalf("expected only the workspace settings version to protect this change, epoch moved=%t err=%v", before != after, err)
					}
				case "grant":
					mutate(func(data *domain.Bootstrap) {
						for i := range data.Documents {
							if data.Documents[i].ID == doc.ID {
								data.Documents[i].Permissions = []domain.DocumentPermission{{ID: "owner", DocumentID: doc.ID, SubjectType: "user", SubjectID: doc.Creator.ID, Role: "owner"}}
							}
						}
					})
				case "membership", "subscriber":
					membership(false)
				case "restored":
					membership(false)
					membership(true)
				case "session":
					if err := repo.Logout(t.Context(), token); err != nil {
						t.Fatal(err)
					}
				}
			})()
			w := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, req)
			if change == "feature" {
				mutate(func(data *domain.Bootstrap) { setFeature(data, true) })
			}
			got := authRequest[domain.Document](t, f.admin, http.MethodGet, url, nil, ws, http.StatusOK)
			wantAttempts := int32(1)
			if change == "subscriber" {
				wantAttempts = 2
			}
			if attempts.Load() != wantAttempts {
				t.Fatalf("status %d, attempts %d, want %d", w.Code, attempts.Load(), wantAttempts)
			}
			if change == "project" || change == "restored" || change == "subscriber" {
				if w.Code != http.StatusOK || got.Title != "After" || got.Content != "Saved" || checks.Load() == 0 {
					t.Fatalf("status %d, policy checks %d, saved %q / %q", w.Code, checks.Load(), got.Title, got.Content)
				}
			} else if w.Code != http.StatusForbidden && w.Code != http.StatusUnauthorized || got.Title != doc.Title || got.Content != "" || got.Version != doc.Version {
				t.Fatalf("status %d, stored %q / %q version %d", w.Code, got.Title, got.Content, got.Version)
			}
			if change == "subscriber" {
				page, err := repo.QueryNotifications(t.Context(), store.NotificationQuery{Workspace: ws, UserID: user.ID, IncludeArchived: true, IncludeDeleted: true, IncludeSnoozed: true, Limit: 200})
				if err != nil {
					t.Fatal(err)
				}
				for _, notice := range page.Notifications {
					if notice.SourceID == doc.ID {
						t.Fatal("a subscriber who lost access was notified")
					}
				}
			}
		})
	}
}

// A creation has no stored grant to project, so its provider check can
// reach the budget with less than 2 MiB free. Hold that room until both
// the response and a second workspace writer have finished.
func TestDocumentSaveQueuedCreation(t *testing.T) {
	for _, budget := range []bool{false, true} {
		t.Run(fmt.Sprintf("budget=%t", budget), func(t *testing.T) {
			repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
			f := resourceAccessScaleFixture(t, repo)
			ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
			var other string
			if budget {
				_, user := resourceAccessScaleJoin(t, f, "Writer", fmt.Sprintf("writer%d@example.com", time.Now().UnixNano()), "member", team)
				other = user.ID
				defer store.SetMetadataWorkRetryWaitForTesting(time.Second)()
			}
			var attempts atomic.Int32
			var moving atomic.Bool
			defer store.SetResidentWriteBeforeCommitForTesting(func() {
				if moving.Load() || attempts.Add(1) != 1 {
					return
				}
				moving.Store(true)
				defer moving.Store(false)
				authRequest[domain.Project](t, f.admin, http.MethodPost, f.host.URL+"/api/projects", map[string]any{"name": "Unrelated", "teamIds": []string{team}}, ws, http.StatusCreated)
			})()
			var last, read atomic.Bool
			var release func()
			done := make(chan error, 1)
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			ctx = store.WithSQLStatementObserver(ctx, func(query string) {
				if attempts.Load() == 0 {
					return
				}
				if last.Load() && strings.Contains(query, "SELECT created_at,expires_at FROM auth_sessions") {
					read.Store(true)
				}
				if !(strings.HasPrefix(query, "SELECT epoch,(SELECT generation FROM record_journal_mode") ||
					strings.HasPrefix(query, "SELECT COALESCE((SELECT epoch FROM workspace_authz_epochs")) || last.Swap(true) || !budget {
					return
				}
				room := repo.MetadataWorkLimitForTesting() - repo.MetadataWorkUsedForTesting()
				var err error
				release, err = repo.HoldMetadataWorkForTesting(room - 1<<20)
				if err != nil {
					t.Fatal(err)
				}
				go func() {
					// Changing a role updates the same workspace epoch.
					write, stop := context.WithTimeout(t.Context(), 600*time.Millisecond)
					defer stop()
					done <- repo.SetTeamMembership(write, f.data.Workspace.ID, team, other, "owner", true)
				}()
			})
			url := f.host.URL + "/api/documents"
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(`{"title":"Queued creation"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Workspace-Key", ws)
			for _, cookie := range f.admin.Jar.Cookies(req.URL) {
				req.AddCookie(cookie)
			}
			w := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, req)
			if release != nil {
				err := <-done
				release()
				if err != nil {
					t.Fatalf("second writer blocked during budget refusal: %v", err)
				}
			}
			if ctx.Err() != nil || !last.Load() || attempts.Load() != 1 || read.Load() == budget {
				t.Fatalf("status=%d deadline=%v epoch lock=%t attempts=%d decision read=%t", w.Code, ctx.Err(), last.Load(), attempts.Load(), read.Load())
			}
			if budget {
				if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" || repo.MetadataWorkUsedForTesting() != 0 {
					t.Fatalf("status=%d retry=%q work=%d", w.Code, w.Header().Get("Retry-After"), repo.MetadataWorkUsedForTesting())
				}
			} else if w.Code != http.StatusCreated {
				t.Fatalf("status=%d", w.Code)
			}
			docs := authRequest[[]domain.Document](t, f.admin, http.MethodGet, url, nil, ws, http.StatusOK)
			count := 0
			for _, doc := range docs {
				if doc.Title == "Queued creation" {
					count++
				}
			}
			if budget && count != 0 || !budget && count != 1 {
				t.Fatalf("stored %d creations", count)
			}
		})
	}
}
