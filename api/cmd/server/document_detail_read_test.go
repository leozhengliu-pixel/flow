package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestInlineDocumentEditorSnapshot(t *testing.T) {
	config := httpAllocationDatabaseFixtureScaleDatabaseConfig(t)
	config.DocumentCheckpoints = new(false)
	repo := openScaleServerTestStore(t, config)
	// Recovery also covers outstanding receipts from other workspaces.
	// Only that database-wide state requires a separate database.
	if repo.DocumentCheckpointRecoveryEnabled() {
		if config.Driver == "sqlite" {
			config.Path = filepath.Join(t.TempDir(), "inline.db")
		} else {
			config = metadataPrepareDatabase(t)
			config.DocumentCheckpoints = new(false)
		}
		repo = openScaleServerTestStore(t, config)
	}
	db := newScaleDatabaseForStore(t, repo, config, false)
	reader, err := store.OpenDatabase(db.config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reader.Close() })
	if !reader.RecordJournalReady() || reader.DocumentCheckpointRecoveryEnabled() {
		t.Fatal("test requires an inline document snapshot with a ready journal")
	}
	service := &server{store: reader, authDisabled: true}
	const docID = "inline-editor-document"
	ctx := t.Context()
	if err := db.repo.MutateWorkspace(workspaceFixtureContext(ctx), db.key, "test.inline_editor_seed", docID, nil, func(data *domain.Bootstrap) error {
		data.Documents = append(data.Documents, domain.Document{ID: docID, Creator: data.Viewer, Content: "Installed body"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"installed", "stale", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			if err := reader.ReloadWorkspace(ctx, db.key); err != nil {
				t.Fatal(err)
			}
			body := "Installed body"
			if mode != "installed" {
				body = strings.Repeat(mode+" editor body ", 18000)
				if err := db.repo.MutateWorkspace(workspaceFixtureContext(ctx), db.key, "test.inline_editor_update", docID, nil, func(data *domain.Bootstrap) error {
					for i := range data.Documents {
						if data.Documents[i].ID == docID {
							data.Documents[i].Content = body
							return nil
						}
					}
					return errNotFound
				}); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "unknown" {
				if err := reader.ForgetInstalledMetadataRevisionForTesting(db.key); err != nil {
					t.Fatal(err)
				}
			}
			revision, err := db.repo.ResourceWindowRevision(ctx, db.key)
			if err != nil {
				t.Fatal(err)
			}
			epoch, err := db.repo.AuthzEpoch(ctx, db.workspaceID)
			if err != nil || epoch == "" {
				t.Fatalf("read authorization epoch: %q, %v", epoch, err)
			}
			r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/documents/"+docID+"?history=summary&checkpoint=latest", nil)
			r.SetPathValue("id", docID)
			r.Header.Set("X-Workspace-Key", db.key)
			w := httptest.NewRecorder()
			service.getDocument(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("editor snapshot returned %d: %.200s", w.Code, w.Body.String())
			}
			var got scaleDocumentSnapshot
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.ID != docID || got.Content != body || got.RecordRevision != revision || got.AuthzEpoch != epoch {
				t.Fatalf("snapshot id=%q body matches=%t revision=%q/%q epoch matches=%t", got.ID, got.Content == body, got.RecordRevision, revision, got.AuthzEpoch == epoch)
			}
			if w.Header().Get("Cache-Control") != "private, no-store" {
				t.Fatal("editor snapshot must not be cached")
			}
		})
	}
}

func TestDocumentDetailAcrossAuthorizationChanges(t *testing.T) {
	for _, phase := range []string{"warm", "reopened"} {
		t.Run(phase, func(t *testing.T) {
			db := newScaleDatabase(t)
			seed, found := db.repo.BootstrapFor(db.key)
			if !found {
				t.Fatal("workspace fixture missing")
			}
			viewer := seed.Viewer
			other := db.users[slices.IndexFunc(db.users, func(user domain.User) bool { return user.ID != viewer.ID })]
			_, session, err := db.repo.Login(t.Context(), viewer.Email, scalePassword)
			if err != nil {
				t.Fatal(err)
			}
			const docID, unrelatedTeam, secret = "epoch-document", "epoch-unrelated-team", "epoch-detail-test-key"
			now := time.Now().UTC()
			teams := []string{seed.Teams[0].ID}
			if err := db.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.document_detail_seed", docID, nil, func(data *domain.Bootstrap) error {
				data.Teams = append(data.Teams, domain.Team{ID: unrelatedTeam, Key: "EPOCH", Private: true})
				data.Documents = append(data.Documents, domain.Document{ID: docID, Creator: viewer, TeamIDs: teams})
				data.APIKeys = append(data.APIKeys, domain.APIKey{
					ID: "epoch-detail", CreatorID: viewer.ID, SecretHash: secretHash(secret), Scopes: []string{"read"},
					TeamRestriction: "selected", TeamIDs: teams,
				})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if phase == "reopened" {
				db.reopen(t)
			}
			reader := db.repo
			peer, err := store.OpenDatabaseContext(t.Context(), db.config)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = peer.Close() })
			service := &server{store: reader, uploadPath: t.TempDir()}
			handler := newTestHandler(t, service)
			<-service.backgroundWork().stop()

			for _, tc := range []struct {
				name, role string
				bearer     bool
				status     int
			}{
				{"session", "member", false, http.StatusOK},
				{"bearer", "owner", true, http.StatusOK},
				{"revoked-bearer", "", true, http.StatusNotFound},
			} {
				t.Run(tc.name, func(t *testing.T) {
					if err := reader.ReloadWorkspace(t.Context(), db.key); err != nil {
						t.Fatal(err)
					}
					// Leave the reader behind a committed body-only change.
					body := "Current body for " + tc.name
					if err := peer.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.document_detail_body", docID, nil, func(data *domain.Bootstrap) error {
						for i := range data.Documents {
							if data.Documents[i].ID == docID {
								data.Documents[i].Content = body
							}
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					before, err := peer.AuthzEpoch(t.Context(), db.workspaceID)
					if err != nil {
						t.Fatal(err)
					}
					changed := false
					ctx := store.WithAccessChangedReadHookForTesting(t.Context(), func(attempt int) {
						if attempt != 1 {
							return
						}
						var err error
						if tc.role != "" {
							err = peer.SetTeamMembership(t.Context(), db.workspaceID, unrelatedTeam, other.ID, tc.role, true)
						} else {
							err = peer.MutateWorkspace(workspaceFixtureContext(t.Context()), db.key, "test.document_detail_revoke", "epoch-detail", nil, func(data *domain.Bootstrap) error {
								data.APIKeys[0].RevokedAt = &now
								return nil
							})
						}
						if err != nil {
							t.Fatal(err)
						}
						after, err := peer.AuthzEpoch(t.Context(), db.workspaceID)
						if err != nil || after == before {
							t.Fatalf("authorization epoch did not change: %q -> %q, %v", before, after, err)
						}
						changed = true
					})
					path := "/api/documents/" + docID
					if !tc.bearer {
						path += "?history=summary&checkpoint=latest"
					}
					request := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
					request.Header.Set("X-Workspace-Key", db.key)
					w := httptest.NewRecorder()
					if tc.bearer {
						// Authenticate the real key without queuing its background
						// usage write. The hook owns the timing of the next commit.
						request.Header.Set("Authorization", "Bearer "+secret)
						user, key, workspace, err := service.apiKeyForRequest(request)
						if err != nil {
							t.Fatal(err)
						}
						ctx = context.WithValue(ctx, authUserContextKey{}, user)
						ctx = context.WithValue(ctx, apiKeyContextKey{}, *key)
						ctx = context.WithValue(ctx, workspaceKeyContextKey{}, workspace)
						request.SetPathValue("id", docID)
						service.getDocument(w, request.WithContext(ctx))
					} else {
						request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session})
						handler.ServeHTTP(w, request)
					}
					if !changed || w.Code != tc.status {
						t.Fatalf("detail returned %d, want %d (epoch changed: %t): %.200s", w.Code, tc.status, changed, w.Body.String())
					}
					if w.Code == http.StatusOK {
						var doc domain.Document
						if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil || doc.ID != docID || doc.Content != body {
							t.Fatalf("did not read the committed document body: %v", err)
						}
					}
				})
			}
		})
	}
}
