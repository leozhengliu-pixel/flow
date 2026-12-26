package main

import (
	"database/sql/driver"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"flow/api/internal/store"
)

func TestDocumentAttachmentRetryDeadline(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	doc := f.document(t, map[string]any{})
	move := f.policyMoves(t)
	key, _ := apiKeyScopeCredential(t, f.scalePlatformFixture, "user", "all", nil, []string{"read", "write"})
	for _, mode := range []string{"session", "key", "commit reply"} {
		t.Run(mode, func(t *testing.T) {
			storage := &cancelAfterAttachmentPut{}
			f.service.objectStore = storage
			body, contentType := agentUploadFormType(t, "small.txt", "text/plain", []byte("hello"))
			ctx, admission := store.WithInteractiveWrite(t.Context(), time.Now().Add(250*time.Millisecond))
			changed := false
			change := func() { move(); changed = true }
			storage.cancel = func() {
				if mode == "commit reply" {
					return
				}
				if mode == "session" {
					change()
				}
				// The transfer spent the remaining admission budget.
				<-time.After(time.Until(admission.Deadline()))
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
				defer f.repository.SetObservedCommitAnswerForTesting(func() error {
					if storage.put != "" {
						lost = true
						return driver.ErrBadConn
					}
					return nil
				})()
			}
			w := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, r)
			if mode == "commit reply" {
				if !lost || w.Code < 400 || storage.deleted != "" {
					t.Fatalf("lost=%t status=%d deleted=%t", lost, w.Code, storage.deleted != "")
				}
				return
			}
			if !changed || w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" || storage.deleted != storage.put || storage.put == "" {
				t.Fatalf("changed=%t status=%d retry=%q deleted=%t body=%s", changed, w.Code, w.Header().Get("Retry-After"), storage.deleted != "", w.Body)
			}
			if n := len(f.storedDocument(t, doc).Attachments); n != 0 {
				t.Fatalf("attachments=%d", n)
			}
		})
	}
}
