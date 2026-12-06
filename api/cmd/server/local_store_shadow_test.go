package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func enableLocalStoreShadowTest(t *testing.T) {
	t.Helper()
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	t.Setenv("FLOW_LOCAL_STORE", "")
}

func TestLocalStoreShadowAuthority(t *testing.T) {
	enableLocalStoreShadowTest(t)
	for _, repo := range scaleServerTestStores(t) {
		f := newScaleFixture(t, repo)
		workspace := f.data.Workspace.URLKey
		bounded, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		var first localStoreStamp
		for _, service := range []*server{f.service, {store: bounded}} {
			member := f.principals[2]
			r := member.request(workspace)
			r.URL.Path = "/api/bootstrap"
			r.Header.Set(localStoreHeader, localStoreShadowCapability)
			w := httptest.NewRecorder()
			service.stampLocalStoreResponse(w, r, workspace)
			var stamp localStoreStamp
			if err := json.Unmarshal([]byte(w.Header().Get(localStoreHeader)), &stamp); err != nil || stamp.ViewerID != member.user.ID || stamp.WorkspaceID != f.data.Workspace.ID || stamp.AuthzEpoch == "" || stamp.Head == "" {
				t.Fatalf("invalid shadow stamp: %+v %v", stamp, err)
			}
			if first != (localStoreStamp{}) && first != stamp {
				t.Fatalf("bounded authority differs: %+v vs %+v", first, stamp)
			}
			first = stamp

			query := r.URL.Query()
			query.Set("surface", "local-store")
			r.URL.RawQuery = query.Encode()
			w = httptest.NewRecorder()
			service.syncManifest(w, r)
			var manifest struct {
				localStoreStamp
				Capabilities []string `json:"capabilities"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &manifest); w.Code != http.StatusOK || err != nil || manifest.localStoreStamp != stamp || len(manifest.Capabilities) != 1 || manifest.Capabilities[0] != localStoreShadowCapability {
				t.Fatalf("shadow manifest disagrees: %d %+v %v", w.Code, manifest, err)
			}
			for _, denied := range []scalePrincipal{{user: domain.User{ID: "former-viewer"}}, {user: member.user, key: &domain.APIKey{TeamRestriction: "selected", TeamIDs: []string{f.data.Teams[0].ID}}}} {
				r := denied.request(workspace)
				r.URL.Path = "/api/bootstrap"
				r.Header.Set(localStoreHeader, localStoreShadowCapability)
				w := httptest.NewRecorder()
				service.stampLocalStoreResponse(w, r, workspace)
				if w.Header().Get(localStoreHeader) != "" {
					t.Fatal("issued a stamp to a revoked viewer or team-scoped key")
				}
				r.Header.Set(localStoreHeader, stamp.ViewerID)
				r.URL.Path = "/api/sync/changes"
				r.URL.RawQuery = "surface=local-store"
				w = httptest.NewRecorder()
				if !service.localStoreChanges(w, r) || w.Code != http.StatusForbidden {
					t.Fatalf("accepted a mismatched credential: %d", w.Code)
				}
			}
		}

		r := f.principals[2].request(workspace)
		r.URL.Path = "/api/bootstrap"
		r.Header.Set(localStoreHeader, localStoreShadowCapability)
		t.Run("disabled", func(t *testing.T) {
			t.Setenv("FLOW_LOCAL_STORE", "off")
			w := httptest.NewRecorder()
			f.service.setChangeCursor(w, r, workspace)
			f.service.stampLocalStoreResponse(w, r, workspace)
			if w.Header().Get(localStoreHeader) != localStoreDisabledValue || w.Header().Get(changeCursorHeader) == "" {
				t.Fatal("disabled store changed the legacy cursor or did not advertise the opt-out")
			}
			r.URL.Path = "/api/sync/manifest"
			r.URL.RawQuery = "surface=local-store&mode=issues"
			r.Header.Set(localStoreHeader, f.principals[2].user.ID)
			w = httptest.NewRecorder()
			f.service.syncManifest(w, r)
			if w.Code != http.StatusNotFound {
				t.Fatalf("disabled issue manifest returned %d", w.Code)
			}
		})
	}
}

func TestLocalStoreShadowManifestReadsMembershipWithHead(t *testing.T) {
	enableLocalStoreShadowTest(t)
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := newScaleFixture(t, repo)
			workspace, workspaceID := f.data.Workspace.URLKey, f.data.Workspace.ID
			member, guest := f.principals[2], f.principals[3]
			before, ok := f.service.localStoreAuthority(member.request(workspace), workspace)
			if !ok {
				t.Fatal("member did not get an authorized baseline")
			}
			view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
			if err != nil {
				t.Fatal(err)
			}
			service := &server{store: view}
			manifest := func(change func()) *httptest.ResponseRecorder {
				t.Helper()
				r := member.request(workspace)
				r.URL.Path = "/api/sync/manifest"
				query := r.URL.Query()
				query.Set("surface", "local-store")
				r.URL.RawQuery = query.Encode()
				if change != nil {
					r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(query string) {
						if change != nil && strings.Contains(query, "workspace_record_journal_heads") {
							change()
							change = nil
						}
					}))
				}
				w := httptest.NewRecorder()
				service.syncManifest(w, r)
				return w
			}
			w := manifest(func() {
				if err := repo.RemoveMember(t.Context(), workspaceID, guest.user.ID); err != nil {
					t.Fatal(err)
				}
			})
			var got localStoreStamp
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil {
				t.Fatalf("another member's departure broke the manifest: %d %s", w.Code, w.Body.String())
			}
			want, ok := service.localStoreAuthority(member.request(workspace), workspace)
			if !ok || got != want || got.AuthzEpoch == before.AuthzEpoch {
				t.Fatalf("manifest did not read the new journal authority: got %+v, want %+v (formerly %+v)", got, want, before)
			}
			w = manifest(func() {
				if err := repo.RemoveMember(t.Context(), workspaceID, member.user.ID); err != nil {
					t.Fatal(err)
				}
			})
			if w.Code != http.StatusNotFound {
				t.Fatalf("manifest issued authority after the caller's departure: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestLocalStoreShadowPagedBootstrapUsesReadAuthority(t *testing.T) {
	enableLocalStoreShadowTest(t)
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			f := newScaleFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			member := f.principals[2]
			view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
			if err != nil {
				t.Fatal(err)
			}
			service := &server{store: view}
			want, ok := service.localStoreAuthority(member.request(workspace), workspace)
			if !ok {
				t.Fatal("could not read expected authority")
			}
			serve := func() (*httptest.ResponseRecorder, int) {
				heads := 0
				r := member.request(workspace)
				ctx := store.WithSQLStatementObserver(r.Context(), func(query string) {
					if strings.Contains(query, "SELECT head FROM workspace_record_journal_heads") {
						heads++
					}
				})
				r = r.WithContext(ctx)
				r.URL.Path = "/api/issue-records/bootstrap"
				r.Header.Set(localStoreHeader, localStoreShadowCapability)
				r, closeOutput := beginRequestResourceReads(r)
				defer closeOutput()
				w := httptest.NewRecorder()
				service.stampLocalStoreResponse(w, r, workspace)
				if heads != 0 || w.Header().Get(localStoreHeader) != "" {
					t.Fatal("middleware resolved separate authority for the paged bootstrap")
				}
				service.issueRecordsBootstrap(w, r)
				return w, heads
			}
			w, heads := serve()
			var got localStoreStamp
			if err := json.Unmarshal([]byte(w.Header().Get(localStoreHeader)), &got); w.Code != http.StatusOK || err != nil || got != want || heads != 1 {
				t.Fatalf("paged bootstrap answered %d with stamp %+v, want %+v and one head read, got %d: %v", w.Code, got, want, heads, err)
			}
			if err := repo.RemoveMember(t.Context(), f.data.Workspace.ID, member.user.ID); err != nil {
				t.Fatal(err)
			}
			w, heads = serve()
			if w.Code != http.StatusForbidden || w.Header().Get(localStoreHeader) != "" || heads != 0 {
				t.Fatalf("revoked member got %d with %d head reads and stamp %q", w.Code, heads, w.Header().Get(localStoreHeader))
			}
		})
	}
}

func TestLocalStoreShadowChangesDifferential(t *testing.T) {
	enableLocalStoreShadowTest(t)
	for name, repo := range scaleServerTestStores(t) {
		t.Run(name, func(t *testing.T) {
			f := newScaleFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issues", map[string]string{"teamId": f.data.Teams[0].ID, "title": "Plain issue"}, workspace, http.StatusCreated)
			member, guest := f.principals[2], f.principals[3]
			stamp, ok := f.service.localStoreAuthority(member.request(workspace), workspace)
			if !ok {
				t.Fatal("member did not get an authorized baseline")
			}
			guestStamp, ok := f.service.localStoreAuthority(guest.request(workspace), workspace)
			if !ok {
				t.Fatal("guest did not get an authorized baseline")
			}
			read := func(service *server, principal scalePrincipal, baseline localStoreStamp, shadow bool) syncV2ChangesResponse {
				t.Helper()
				r := principal.request(workspace)
				r.URL.Path = "/api/sync/changes"
				query := url.Values{"workspace": {workspace}, "after": {baseline.Head}, "authzEpoch": {baseline.AuthzEpoch}}
				if shadow {
					query.Set("surface", "local-store")
					query.Set("workspaceId", baseline.WorkspaceID)
					r.Header.Set(localStoreHeader, principal.user.ID)
				}
				r.URL.RawQuery = query.Encode()
				w := httptest.NewRecorder()
				service.syncChanges(w, r)
				var page syncV2ChangesResponse
				if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || w.Code != http.StatusOK {
					t.Fatalf("changes request failed: %d %s", w.Code, w.Body.String())
				}
				return page
			}

			const title = "Local store title edit"
			authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.host.URL+"/api/issues/"+issue.ID, map[string]string{"title": title}, workspace, http.StatusOK)
			legacy := read(f.service, member, stamp, false)
			if len(legacy.Transactions) != 1 || !strings.Contains(strings.Join(legacy.Transactions[0].Invalidations, ","), "issue_field_history") {
				t.Fatalf("fixture edit did not exercise a history invalidation: %+v", legacy)
			}
			bounded, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
			if err != nil {
				t.Fatal(err)
			}
			other := &server{store: bounded}
			page := read(f.service, member, stamp, true)
			if got := read(other, member, stamp, true); !reflect.DeepEqual(page, got) {
				t.Fatalf("bounded metadata produced a different delta: %+v vs %+v", page, got)
			}
			if page.Next != legacy.Next || page.Head != legacy.Head || page.AuthzEpoch != stamp.AuthzEpoch || page.ResyncRequired || len(page.Transactions) != 1 {
				t.Fatalf("shadow changed cursor or authority: %+v", page)
			}
			tx := page.Transactions[0]
			if len(tx.Invalidations) != 0 || len(tx.Upserts) != 1 || tx.Upserts[0].Key.ID != issue.ID || !strings.Contains(string(tx.Upserts[0].Data), title) {
				t.Fatalf("shadow lost the authorized issue edit: %+v", tx)
			}
			formerWorkspace := stamp
			formerWorkspace.WorkspaceID = "former-workspace-id"
			for _, service := range []*server{f.service, other} {
				if wrong := read(service, member, formerWorkspace, true); !wrong.ResyncRequired || len(wrong.Transactions) != 0 {
					t.Fatalf("shadow reused a cursor from another workspace: %+v", wrong)
				}
			}

			authRequest[[]domain.IssuePermission](t, f.admin, http.MethodPut, f.host.URL+"/api/issues/"+f.secret.ID+"/permissions", map[string]any{"permissions": []any{}}, workspace, http.StatusOK)
			for _, service := range []*server{f.service, other} {
				page := read(service, guest, guestStamp, true)
				if !page.ResyncRequired || page.AuthzEpoch == guestStamp.AuthzEpoch || len(page.Transactions) != 0 {
					t.Fatalf("revoked issue grant was replayed: %+v", page)
				}
			}
		})
	}
}
