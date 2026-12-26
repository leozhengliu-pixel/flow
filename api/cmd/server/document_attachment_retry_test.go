package main

import (
	"database/sql/driver"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/store"
)

func TestDocumentAttachmentRetryDeadline(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	doc := f.document(t, map[string]any{})
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	// Keep the peer and its SQL connections on the fixture's clock.
	move := f.policyMoves(t)
	request, moved := make(chan struct{}), make(chan struct{})
	defer close(request)
	go func() {
		for range request {
			move()
			moved <- struct{}{}
		}
	}()
	key, _ := apiKeyScopeCredential(t, f.scalePlatformFixture, "user", "all", nil, []string{"read", "write"})
	for _, mode := range []string{"session", "key", "commit reply"} {
		upload := func(t *testing.T, s *server, handler http.Handler) {
			// Preserve coordinated admission without a listener on the test clock.
			s.store.SetWorkspaceCoordinator(scaleTeamCreateCoordinator{mu: &sync.Mutex{}})
			storage := &cancelAfterAttachmentPut{}
			s.objectStore = storage
			body, contentType := agentUploadFormType(t, "small.txt", "text/plain", []byte("hello"))
			ctx, admission := store.WithInteractiveWrite(t.Context(), time.Now().Add(250*time.Millisecond))
			changed := false
			change := func() {
				request <- struct{}{}
				<-moved
				changed = true
			}
			storage.cancel = func() {
				if mode == "commit reply" {
					return
				}
				if mode == "session" {
					change()
				}
				// Spend the remaining admission budget during the transfer.
				if !time.Now().Before(admission.Deadline()) {
					t.Fatal("admission expired before the upload checkpoint")
				}
				time.Sleep(time.Until(admission.Deadline()))
			}
			ctx = store.WithSQLStatementObserver(ctx, func(q string) {
				if mode == "key" && storage.put != "" && !changed && strings.Contains(q, "FROM api_key_lookup locator") {
					change()
				}
			})
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, f.host.URL+"/api/documents/"+doc+"/attachments", body)
			r.Header.Set("Content-Type", contentType)
			r.Header.Set("X-Workspace-Key", f.key)
			if mode != "key" {
				for _, cookie := range f.admin.Jar.Cookies(r.URL) {
					r.AddCookie(cookie)
				}
			} else {
				r.Header.Set("Authorization", "Bearer "+key)
			}
			lost := false
			if mode == "commit reply" {
				defer s.store.SetObservedCommitAnswerForTesting(func() error {
					if storage.put != "" {
						lost = true
						return driver.ErrBadConn
					}
					return nil
				})()
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if mode == "commit reply" {
				if !lost || w.Code < 400 || storage.deleted != "" {
					t.Fatalf("lost=%t status=%d deleted=%t", lost, w.Code, storage.deleted != "")
				}
				return
			}
			if !changed || w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" || storage.deleted != storage.put || storage.put == "" {
				t.Fatalf("changed=%t status=%d retry=%q deleted=%t body=%s", changed, w.Code, w.Header().Get("Retry-After"), storage.deleted != "", w.Body)
			}
		}
		t.Run(mode, func(t *testing.T) {
			withSessionServer(t, config, upload)
			if mode == "commit reply" {
				return
			}
			if n := len(f.storedDocument(t, doc).Attachments); n != 0 {
				t.Fatalf("attachments=%d", n)
			}
		})
	}
}
