package main

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestSyncManifestDuringPeerLag(t *testing.T) {
	scaleOptions(t)
	enableLocalStoreShadowTest(t)
	p := newSyncChangesPair(t)
	handler := newHandler(p.peer)
	if err := p.peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	workspace := p.data.Workspace
	member, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Reader", idgen.New("manifest-")+"@example.test", "member", p.data.Teams[0].ID)
	authRequest[domain.Issue](t, p.admin, http.MethodPost, p.host.URL+"/api/issue-records",
		map[string]string{"title": "Manifest count", "teamId": p.data.Teams[0].ID}, workspace.URLKey, http.StatusCreated)
	p.advanceMetadata(t)
	p.refuseRefresh(t)
	issues := "?surface=local-store&mode=issues&workspaceId=" + workspace.ID
	read := func(handler http.Handler, query string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, p.host.URL+"/api/sync/manifest"+query, nil)
		req.Header.Set("X-Workspace-Key", workspace.URLKey)
		req.Header.Set("X-Client-ID", "browser")
		if strings.HasPrefix(query, issues) {
			req.Header.Set(localStoreHeader, user.ID)
		}
		for _, cookie := range member.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}
	for _, query := range []string{"", "?surface=projects-page", "?surface=initiatives-page", "?surface=resource-window", "?surface=local-store", issues, issues + "&counts=1", issues + "&counts=1&onStale=reset"} {
		t.Run("open"+query, func(t *testing.T) {
			want := decodeRecorder[map[string]any](t, read(p.host.Config.Handler, query), http.StatusOK)
			got := decodeRecorder[map[string]any](t, read(handler, query), http.StatusOK)
			if got["workspaceId"] != workspace.ID || got["viewerId"] != user.ID || got["head"] == nil || got["authzEpoch"] == nil {
				t.Fatal("missing manifest authority")
			}
			for _, field := range []string{"schema", "authzEpoch", "head", "collections", "capabilities", "revision", "eventCursor", "issueCount"} {
				if !reflect.DeepEqual(got[field], want[field]) {
					t.Errorf("different manifest %s", field)
				}
			}
			if strings.Contains(query, "&counts=1") && got["issueCount"] == nil {
				t.Error("missing issue count")
			}
		})
	}
	p.assertBehind(t)
	if w := read(handler, "?surface=projects-page&after=1"); w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
		t.Errorf("unexpected query: status %d, want retryable refusal", w.Code)
	}
	// End membership between reading the stamp and writing the response.
	removed := false
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/sync/manifest", func(w http.ResponseWriter, r *http.Request) {
		stamp, ok := p.peer.localStoreAuthority(r, workspace.URLKey)
		if !ok {
			t.Fatal("missing initial authority")
		}
		if err := p.repository.RemoveMember(t.Context(), workspace.ID, user.ID); err != nil {
			t.Fatal(err)
		}
		removed = true
		p.peer.writeSyncJSON(w, r, stamp, 4096)
	})
	w := read(p.peer.withColdMetadataRouteMux(mux, p.peer.authenticate(mux)), "?surface=local-store")
	if !removed || w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), "authzEpoch") {
		t.Errorf("manifest after membership ended: status %d", w.Code)
	}
}
