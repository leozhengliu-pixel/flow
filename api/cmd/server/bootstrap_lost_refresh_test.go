package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"flow/api/internal/coordination"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// The caller's access changes on another server during a bootstrap read, and
// this server's refresh loses its installation. The request is then busy: it
// gets a retryable answer and nothing of the older read.
func TestBootstrapAccessChangeWithLostRefresh(t *testing.T) {
	for _, tc := range []struct {
		name          string
		token, direct bool
	}{{name: "session projection"}, {name: "personal key", token: true}, {name: "handler alone", direct: true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
			config := platformDatabaseFixtureScaleDatabaseConfig(t)
			writer := openScaleServerTestStore(t, config)
			f := resourceAccessScaleFixture(t, writer)
			workspace, workspaceID := f.data.Workspace.URLKey, f.data.Workspace.ID
			client, viewer := resourceAccessScaleJoin(t, f, "Bootstrap member", idgen.New("bootstrap-lost-")+"@example.test", "member", f.data.Teams[0].ID)
			secret := authRequest[struct{ Secret string }](t, client, http.MethodPost, f.host.URL+"/api/api-keys", map[string]any{"name": "Bootstrap key", "scopes": []string{"read"}}, workspace, http.StatusCreated).Secret
			coordinator, err := coordination.Open(t.Context(), coordination.Config{
				Mode: "standalone", Addrs: []string{miniredis.RunT(t).Addr()}, Prefix: idgen.New("bootstrap-lost-"), ConnectTimeout: time.Second,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = coordinator.Close() })
			var lost, changes atomic.Int64
			peer := &server{store: openScaleServerTestStore(t, config), coordinator: coordinator, uploadPath: t.TempDir(),
				reloadWorkspaceFn: func(context.Context, string) error { lost.Add(1); return store.ErrWorkspaceReloadRace }}
			peer.coordinationStarted.Store(true)
			handler := newTestHandler(t, peer)
			if err := peer.stopDeliveryScheduler(t.Context()); err != nil {
				t.Fatal(err)
			}
			var changing atomic.Bool
			ctx := store.WithSQLStatementObserver(t.Context(), func(string) {
				if !insideBootstrapAccessCheck() || !changing.CompareAndSwap(false, true) {
					return
				}
				defer changing.Store(false)
				role := []string{"member", "admin"}[changes.Add(1)%2]
				if err := writer.UpdateMemberRole(context.Background(), workspaceID, viewer.ID, role); err != nil {
					t.Error(err)
				}
				// The role is not part of the metadata; the label makes this
				// server's copy old.
				if status := authRequestStatus(t, f.admin, http.MethodPost, f.host.URL+"/api/labels", map[string]any{"name": idgen.New("steady"), "color": "#5e6ad2"}, workspace); status != http.StatusCreated {
					t.Errorf("label: %d", status)
				}
				if _, err := coordinator.CacheIncr(context.Background(), peer.workspaceVersionKey(workspace)); err != nil {
					t.Error(err)
				}
			})
			r := httptest.NewRequestWithContext(ctx, http.MethodGet, f.host.URL+"/api/issue-records/bootstrap", nil)
			r.Header.Set("X-Workspace-Key", workspace)
			if tc.token {
				r.Header.Set("Authorization", "Bearer "+secret)
			} else {
				r.Header.Set("X-Flow-Projection", "issue-detail")
				for _, cookie := range client.Jar.Cookies(r.URL) {
					r.AddCookie(cookie)
				}
			}
			w := httptest.NewRecorder()
			if tc.direct {
				ctx := context.WithValue(r.Context(), authUserContextKey{}, viewer)
				direct, done := beginRequestResourceReads(r.WithContext(context.WithValue(ctx, workspaceKeyContextKey{}, workspace)))
				defer done()
				peer.issueRecordsBootstrap(w, direct)
			} else {
				handler.ServeHTTP(w, r)
			}
			t.Logf("changes=%d lost=%d status=%d retry=%q", changes.Load(), lost.Load(), w.Code, w.Header().Get("Retry-After"))
			if changes.Load() == 0 || lost.Load() == 0 {
				t.Error("no access change or no lost refresh")
			}
			if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" || strings.Contains(w.Body.String(), viewer.ID) {
				t.Errorf("status=%d retry=%q body=%.200s", w.Code, w.Header().Get("Retry-After"), w.Body.String())
			}
		})
	}
}

func insideBootstrapAccessCheck() bool {
	var callers [48]uintptr
	frames := runtime.CallersFrames(callers[:runtime.Callers(2, callers[:])])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, "(*IssueBootstrapRead).validateAccess") {
			return true
		}
		if !more {
			return false
		}
	}
}
