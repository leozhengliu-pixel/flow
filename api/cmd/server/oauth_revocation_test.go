package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestOAuthAuthorizationRevocationOnReplicaBehind(t *testing.T) {
	for _, tc := range []struct {
		name string
		want int
	}{
		{"own", http.StatusNoContent},
		{"other-member", http.StatusNotFound},
		{"admin", http.StatusNoContent},
		{"ended-session", http.StatusUnauthorized},
		{"suspended", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDiscussionLagFixture(t)
			f.reader.SetSaveCatchUpSink(nil, nil)
			ctx := t.Context()
			userID := f.actor.ID
			if tc.name == "other-member" {
				userID = f.other.ID
			}
			if tc.name == "admin" {
				f.member = f.admin
			}
			code, client := idgen.New("code_"), idgen.New("client_")
			expires := time.Now().UTC().Add(time.Hour)
			grant, err := f.writer.CreateOAuthAuthorizationGrant(ctx, code, domain.OAuthAuthorizationCode{
				ClientID: client, UserID: userID, WorkspaceKey: f.workspace, Actor: "user", Scopes: []string{"read"}, ExpiresAt: expires,
			}, domain.OAuthAuthorization{ID: idgen.New("grant_"), ClientName: "Test app"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			access, refresh := idgen.New("flow_oauth_"), idgen.New("flow_refresh_")
			key := domain.APIKey{ID: idgen.New("oauth_token_"), SecretHash: secretHash(access), CreatedAt: time.Now().UTC(), ExpiresAt: &expires}
			if _, err := f.writer.ExchangeOAuthGrant(ctx, "authorization_code", code, client, refresh, key, func(domain.OAuthAuthorizationCode) bool { return true }, nil); err != nil {
				t.Fatal(err)
			}
			scaleWarmCredential(t, f.writer, f.workspace, access)
			if status, _ := mcpWithToken(t, f.handler, access, "initialize", nil, nil); status != http.StatusOK {
				t.Fatalf("before revocation got %d", status)
			}
			epoch := func() string {
				epochs, err := f.reader.AccessEpochs(ctx, []string{f.workspaceID})
				if err != nil || epochs[f.workspaceID].Epoch == "" {
					t.Fatalf("read access epoch: %v", err)
				}
				return epochs[f.workspaceID].Epoch
			}
			_, live, found, err := f.reader.LookupAPIKey(ctx, secretHash(access))
			if err != nil || !found || live.ID != key.ID {
				t.Fatalf("read granted key: found=%t err=%v", found, err)
			}
			admitted := authenticatedCredential{userID: userID, apiKey: &live}
			streamCtx, end := context.WithCancel(context.WithValue(ctx, authenticatedCredentialKey{}, admitted))
			defer end()
			r := httptest.NewRequestWithContext(streamCtx, http.MethodGet, "/api/realtime/events", nil)
			stream, release := f.peer.trackStreamCredential(r, f.data.Workspace, end)
			defer release()
			if err := f.peer.streamCredentialError(stream.Context()); err != nil {
				t.Fatalf("stream before revocation: %v", err)
			}
			before := epoch()
			if tc.name == "ended-session" || tc.name == "suspended" {
				// Change access after middleware has checked the browser and workspace.
				mux := http.NewServeMux()
				mux.HandleFunc("DELETE /api/oauth/authorizations/{id}", func(w http.ResponseWriter, r *http.Request) {
					if tc.name == "ended-session" {
						err = f.writer.Logout(ctx, sessionTokenOf(t, f.member, f.host.URL))
					} else {
						err = f.writer.SuspendMember(ctx, f.workspaceID, f.actor.ID)
					}
					if err != nil {
						t.Fatal(err)
					}
					f.peer.revokeOAuthAuthorization(w, r)
				})
				f.handler = f.peer.authenticate(mux)
			}
			// Count the replica's copy as current: only its own write may miss.
			shared := func() int64 {
				version, err := f.peer.sharedWorkspaceVersion(ctx, f.workspace)
				if err != nil {
					t.Fatal(err)
				}
				return version
			}
			covered := shared()
			f.peer.workspaceVersions.record(f.workspace, covered)
			w := f.send(ctx, http.MethodDelete, "/api/oauth/authorizations/"+grant.AuthorizationID, "")
			if w.Code != tc.want || f.reloads.Load() != 0 || f.lock.calls.Load() != 0 {
				t.Fatalf("revoke status=%d want=%d reloads=%d locks=%d", w.Code, tc.want, f.reloads.Load(), f.lock.calls.Load())
			}
			f.checkBehind(t)
			entries, err := f.writer.ListAuditEntries(ctx, f.workspaceID, store.AuditQuery{ResourceID: grant.AuthorizationID})
			if err != nil {
				t.Fatal(err)
			}
			_, stored, found, err := f.writer.LookupAPIKey(ctx, secretHash(access))
			if err != nil {
				t.Fatalf("read access key: found=%t err=%v", found, err)
			}
			if tc.want != http.StatusNoContent {
				if !found || stored.ID != key.ID || len(entries) != 0 {
					t.Fatal("denied request revoked access or recorded an audit")
				}
				return
			}
			if found || epoch() == before || !f.reader.WorkspaceNeedsRefresh(f.workspace) {
				t.Fatal("expected revoked key, changed stream epoch and pending workspace refresh")
			}
			if now, applied := shared(), f.peer.workspaceVersions.current(f.workspace); now <= covered || applied != covered {
				t.Fatalf("shared version %d, applied %d, want a newer one than %d that is not applied", now, applied, covered)
			}
			if err := f.peer.streamCredentialError(stream.Context()); !errors.Is(err, errStreamCredentialEnded) {
				t.Fatalf("stream after revocation: %v", err)
			}
			if len(entries) != 1 || entries[0].Action != "revoked" || entries[0].Metadata["clientId"] != client || entries[0].Metadata["userId"] != userID {
				t.Fatal("missing revocation audit for the live authorization")
			}
			if status, _ := mcpWithToken(t, f.handler, access, "initialize", nil, nil); status != http.StatusUnauthorized {
				t.Fatalf("revoked access token got %d", status)
			}
			next := domain.APIKey{ID: idgen.New("oauth_token_"), SecretHash: secretHash(idgen.New("flow_oauth_"))}
			if _, err := f.writer.ExchangeOAuthGrant(ctx, "refresh_token", refresh, client, idgen.New("flow_refresh_"), next, nil, nil); !errors.Is(err, store.ErrAuthForbidden) {
				t.Fatalf("refresh after revocation: %v", err)
			}
		})
	}
}

// A workspace that is gone is a missing one, whenever it went. It ends neither
// the session nor the person's access elsewhere.
func TestOAuthAuthorizationRevocationWorkspaceGone(t *testing.T) {
	f := newDiscussionLagFixture(t)
	f.reader.SetSaveCatchUpSink(nil, nil)
	ctx := t.Context()
	create := func() domain.Workspace {
		return authRequest[domain.Bootstrap](t, f.admin, http.MethodPost, f.host.URL+"/api/workspaces",
			map[string]string{"name": "Short lived", "urlKey": idgen.New("gone-")}, "", http.StatusCreated).Workspace
	}
	other := create()
	revoke := func(ctx context.Context, name string, want int, message string) {
		t.Helper()
		w := f.send(ctx, http.MethodDelete, "/api/oauth/authorizations/absent", "")
		if w.Code != want || !strings.Contains(w.Body.String(), message) {
			t.Errorf("%s: status=%d want=%d body=%s", name, w.Code, want, w.Body)
		}
		for _, cookie := range w.Result().Cookies() {
			if cookie.Name == sessionCookieName && cookie.MaxAge < 0 {
				t.Errorf("%s: the session was ended", name)
			}
		}
	}
	f.workspace = other.URLKey
	revoke(ctx, "a workspace of others", http.StatusForbidden, "access_denied")
	f.workspace = idgen.New("absent-")
	revoke(ctx, "before the request", http.StatusNotFound, "workspace not found")
	if err := f.writer.DeleteWorkspace(ctx, other.URLKey); err != nil {
		t.Fatal(err)
	}

	f.member = f.admin
	mux := http.NewServeMux()
	remove := func() {}
	mux.HandleFunc("DELETE /api/oauth/authorizations/{id}", func(w http.ResponseWriter, r *http.Request) {
		remove()
		f.peer.revokeOAuthAuthorization(w, r)
	})
	f.handler = f.peer.authenticate(mux)
	created := create()
	f.workspace = created.URLKey
	removed := false
	remove = func() {
		if err := f.writer.DeleteWorkspace(ctx, created.URLKey); err != nil {
			t.Fatal(err)
		}
		removed = true
	}
	revoke(ctx, "after the admission", http.StatusNotFound, "")
	if !removed {
		t.Fatal("the request did not reach the revocation")
	}
	if f.driver != "" && f.driver != "sqlite" { // SQLite has one writer at a time.
		created = create()
		f.workspace, removed = created.URLKey, false
		inside := false
		remove = func() { inside = true }
		target := store.WorkspacePurgeTarget{Key: created.URLKey, ID: created.ID}
		observed := store.WithSQLStatementObserver(ctx, func(query string) {
			if inside && !removed && strings.Contains(query, "FROM auth_sessions WHERE token_hash=? AND user_id=? FOR SHARE") {
				removed = true
				if err := f.writer.RemoveWorkspaceFromCatalog(t.Context(), target, nil); err != nil {
					t.Error(err)
				}
			}
		})
		revoke(observed, "inside the transaction", http.StatusNotFound, "")
		if !removed {
			t.Fatal("the transaction did not check the session")
		}
		if err := f.writer.PurgeWorkspaceRows(ctx, target, map[string]int64{}); err != nil {
			t.Fatal(err)
		}
	}
}
