package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"flow/api/internal/store"
)

func TestSettingsStatements(t *testing.T) {
	peers := newScalePeerServers(t)
	f := scaleCreateFixture(t, peers.stores[0], peers.servers[0], peers.first)
	for _, lang := range []string{"en", "fr", "de"} {
		var n atomic.Int64
		ctx := store.WithSQLStatementObserver(t.Context(), func(string) { n.Add(1) })
		r := httptest.NewRequestWithContext(ctx, http.MethodPatch, f.host.URL+"/api/account/settings", strings.NewReader(`{"language":"`+lang+`"}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
		for _, cookie := range f.admin.Jar.Cookies(r.URL) {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(w, r)
		if w.Code != http.StatusOK || n.Load() == 0 {
			t.Fatalf("status %d, statements %d", w.Code, n.Load())
		}
		t.Logf("settings statements %s %d", lang, n.Load())
	}
}
