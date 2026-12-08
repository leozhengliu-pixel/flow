package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestPointReadDeliveryRechecksCredential(t *testing.T) {
	documentReadAuthorityEnv(t)
	t.Setenv("FLOW_CONNECTOR_SECRET_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{43}, 32)))
	db := newScaleDatabase(t)
	repo, viewer := db.repo, db.users[0]
	const id, description = "point-delivery-project", "point delivery detail"
	const bearer, keyID = "point-delivery-credential", "point-delivery-key"
	admin := db.register(t, "Project delivery admin")
	if err := repo.EnsureWorkspaceMembership(t.Context(), db.workspaceID, admin.ID); err != nil {
		t.Fatal(err)
	}
	if err := repo.UpdateMemberRole(t.Context(), db.workspaceID, admin.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := repo.MutateWorkspace(t.Context(), db.key, "test.point_delivery", id, nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects, domain.Project{ID: id, Name: "Point delivery", Description: description, TeamIDs: []string{data.Teams[0].ID}})
		data.ProjectUpdates[id] = []domain.ProjectUpdate{{ID: "update", ProjectID: id, Body: description, User: viewer, CreatedAt: time.Now().UTC()}}
		data.Initiatives = append(data.Initiatives, domain.Initiative{ID: id, Name: "Point delivery", Description: description, ProjectIDs: []string{id}})
		data.InitiativeUpdates[id] = []domain.InitiativeUpdate{{ID: "update", InitiativeID: id, Body: description, User: viewer, CreatedAt: time.Now().UTC()}}
		for _, change := range []string{"teams", "scopes", "revoke"} {
			data.APIKeys = append(data.APIKeys, domain.APIKey{ID: keyID + "-" + change, CreatorID: viewer.ID, SecretHash: secretHash(bearer + "-" + change), Scopes: []string{"read"}, TeamRestriction: "all"})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"project", "initiative"} {
		if err := repo.AppendAuditEntries(t.Context(), db.workspaceID, domain.AuditLogEntry{
			ID: idgen.New("point-audit-"), Actor: viewer, Action: "updated", ResourceType: kind, ResourceID: id,
			Metadata: map[string]any{"title": description}, CreatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), db.key)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, kind, tail, keyChange string
		fallback, legacy, demote    bool
		revokeWhileReadingAuditRows bool
	}{
		{name: "detail"},
		{name: "canonical-detail", fallback: true},
		{name: "updates", tail: "/updates"},
		{name: "update-window", tail: "/updates?window=1"},
		{name: "history", tail: "/history", revokeWhileReadingAuditRows: true},
		{name: "initiative-history", kind: "initiatives", tail: "/history", revokeWhileReadingAuditRows: true},
		{name: "legacy-history", tail: "/history", legacy: true, revokeWhileReadingAuditRows: true},
		{name: "initiative-updates", kind: "initiatives", tail: "/updates"},
		{name: "legacy-updates", tail: "/updates", legacy: true},
		{name: "key-teams", keyChange: "teams"},
		{name: "key-scope", keyChange: "scopes"},
		{name: "key-revoked", keyChange: "revoke"},
		{name: "demoted", demote: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			actor := viewer
			if test.demote {
				actor = admin
			}
			_, session, err := repo.Login(t.Context(), actor.Email, scalePassword)
			if err != nil {
				t.Fatal(err)
			}
			if err := view.ReloadWorkspace(t.Context(), db.key); err != nil {
				t.Fatal(err)
			}
			service := &server{store: view}
			if test.legacy {
				service.store = repo
			}
			routes := http.NewServeMux()
			routes.HandleFunc("GET /api/projects/{id}", service.getProjectRecord)
			routes.HandleFunc("GET /api/projects/{id}/updates", service.listProjectUpdates)
			routes.HandleFunc("GET /api/projects/{id}/history", service.projectHistory)
			routes.HandleFunc("GET /api/initiatives/{id}/updates", service.listInitiativeUpdates)
			routes.HandleFunc("GET /api/initiatives/{id}/history", service.initiativeHistory)
			kind := firstNonEmpty(test.kind, "projects")
			call := func(revoke bool) *httptest.ResponseRecorder {
				t.Helper()
				r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/"+kind+"/"+id+test.tail, nil)
				r.Header.Set("X-Workspace-Key", db.key)
				if test.keyChange != "" {
					r.Header.Set("Authorization", "Bearer "+bearer+"-"+test.keyChange)
				} else {
					r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session})
				}
				if test.fallback {
					r = r.WithContext(context.WithValue(r.Context(), legacyPointRouteKey{}, true))
				}
				entered, revoked := false, false
				w := httptest.NewRecorder()
				service.authenticate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					entered = true
					if revoke && test.revokeWhileReadingAuditRows {
						r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(query string) {
							if !revoked && strings.Contains(query, " FROM audit_events WHERE ") {
								revoked = true
								if err := repo.Logout(t.Context(), session); err != nil {
									t.Fatal(err)
								}
							}
						}))
					} else if revoke {
						revoked = true
						if test.keyChange != "" {
							err := repo.MutateWorkspace(t.Context(), db.key, "test.point_scope", keyID, nil, func(data *domain.Bootstrap) error {
								for i := range data.APIKeys {
									key := &data.APIKeys[i]
									if key.ID != keyID+"-"+test.keyChange {
										continue
									}
									switch test.keyChange {
									case "teams":
										key.TeamRestriction, key.TeamIDs = "selected", []string{}
									case "scopes":
										key.Scopes = []string{"create_issues"}
									case "revoke":
										now := time.Now().UTC()
										key.RevokedAt = &now
									}
									return nil
								}
								t.Fatal("fixture key missing")
								return nil
							})
							if err != nil {
								t.Fatal(err)
							}
						} else if test.demote {
							if err := repo.UpdateMemberRole(t.Context(), db.workspaceID, actor.ID, "guest"); err != nil {
								t.Fatal(err)
							}
						} else if err := repo.Logout(t.Context(), session); err != nil {
							t.Fatal(err)
						}
					}
					routes.ServeHTTP(w, r)
				})).ServeHTTP(w, r)
				if !entered {
					t.Fatalf("authorization failed before the handler: %d %.200s", w.Code, w.Body)
				}
				if revoke && !revoked {
					t.Fatal("request did not load the protected content")
				}
				if used := view.MetadataWorkUsedForTesting(); used != 0 {
					t.Fatalf("request retained %d work bytes", used)
				}
				return w
			}
			if w := call(false); w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(description)) {
				t.Fatalf("credential control returned %d: %.200s", w.Code, w.Body)
			}
			if w := call(true); w.Code != http.StatusForbidden || bytes.Contains(w.Body.Bytes(), []byte(description)) {
				t.Fatalf("changed credential returned %d: %.200s", w.Code, w.Body)
			}
		})
	}
}

func TestPointProjectUpdatesRecoverSQLSnapshot(t *testing.T) {
	documentReadAuthorityEnv(t)
	db := newScaleDatabase(t)
	repo, viewer := db.repo, db.users[0]
	const projectID = "point-update-project"
	if err := repo.MutateWorkspace(t.Context(), db.key, "test.seed_point_update", projectID, nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects, domain.Project{ID: projectID, Name: "Point updates", TeamIDs: []string{data.Teams[0].ID}})
		data.ProjectUpdates[projectID] = []domain.ProjectUpdate{{ID: "point-update", ProjectID: projectID, Body: "old body", User: viewer, CreatedAt: time.Now().UTC()}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_, session, err := repo.Login(t.Context(), viewer.Email, scalePassword)
	if err != nil {
		t.Fatal(err)
	}
	view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), db.key)
	if err != nil {
		t.Fatal(err)
	}
	if err := view.ReloadWorkspace(t.Context(), db.key); err != nil {
		t.Fatal(err)
	}
	epoch, err := repo.AuthzEpoch(t.Context(), db.workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.MutateWorkspace(t.Context(), db.key, "test.edit_point_update", projectID, nil, func(data *domain.Bootstrap) error {
		data.ProjectUpdates[projectID][0].Body = "current update body"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if current, err := repo.AuthzEpoch(t.Context(), db.workspaceID); err != nil || current != epoch {
		t.Fatalf("update only should keep the policy epoch: %q -> %q (%v)", epoch, current, err)
	}
	service := &server{store: view}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/projects/{id}/updates", service.listProjectUpdates)
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/projects/"+projectID+"/updates", nil)
	r.Header.Set("X-Workspace-Key", db.key)
	r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session})
	w := httptest.NewRecorder()
	service.authenticate(mux).ServeHTTP(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "current update body") || strings.Contains(w.Body.String(), "old body") {
		t.Fatalf("point updates did not use the recovered source: %d %.300s", w.Code, w.Body)
	}
}
