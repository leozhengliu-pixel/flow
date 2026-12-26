package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestStreamOpeningUnavailableSessionRead(t *testing.T) {
	f := newStreamCredentialFixture(t)
	client, signOut := credentialEndings[0].start(f, t)
	s := f.peers.servers[0]
	var checked atomic.Bool
	s.realtime.credentials.readContext = func(ctx context.Context) context.Context {
		checked.Store(true)
		expired, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
		cancel()
		return expired
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/realtime/events", func(w http.ResponseWriter, r *http.Request) {
		// Model a wait past the opening credential's freshness interval.
		signOut(1)
		credential := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
		credential.checkedAt = time.Now().Add(-2 * streamCredentialAge)
		s.realtimeEvents(w, r.WithContext(context.WithValue(r.Context(), authenticatedCredentialKey{}, credential)))
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, f.peers.first.URL+"/api/realtime/events", nil)
	req.Header.Set("X-Workspace-Key", f.workspace)
	for _, cookie := range client.Jar.Cookies(req.URL) {
		req.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	s.withColdMetadataRouteMux(mux, s.authenticate(mux)).ServeHTTP(w, req)
	if !checked.Load() || w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
		t.Fatalf("session checked=%t status=%d Retry-After=%q", checked.Load(), w.Code, w.Header().Get("Retry-After"))
	}
}
