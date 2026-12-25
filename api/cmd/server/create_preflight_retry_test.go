package main

import (
	"database/sql/driver"
	"net/http"
	"strings"
	"testing"
	"time"

	"flow/api/internal/store"
)

func TestCreateReceiptAfterBusyPreflight(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	initiative := f.initiative(t, map[string]any{"name": "Linked"})
	for _, tc := range []struct{ path, body string }{
		{"/api/issue-records", `{"title":"Once","teamId":"` + f.public + `","assigneeId":"` + f.data.Viewer.ID + `"}`},
		{"/api/projects", `{"name":"Once","teamIds":["` + f.public + `"],"initiatives":["` + initiative + `"]}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			ctx, _ := store.WithInteractiveWrite(t.Context(), time.Now().Add(time.Second))
			ctx, _ = f.repository.WithMetadataReadDemand(ctx)
			var release func()
			ctx = store.WithSQLStatementObserver(ctx, func(q string) {
				if release == nil && strings.Contains(q, "INSERT INTO agent_run_keys") {
					var err error
					release, err = f.repository.HoldMetadataWorkForTesting(f.repository.MetadataWorkLimitForTesting() - f.repository.MetadataWorkUsedForTesting())
					if err != nil {
						t.Fatal(err)
					}
				}
			})
			w := f.serve(ctx, f.admin, tc.path, http.MethodPost, tc.path, tc.body)
			if release == nil {
				t.Fatalf("no claim: %d %s", w.Code, w.Body)
			}
			release()
			if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" || strings.Contains(w.Body.String(), createPendingMessage) {
				t.Fatalf("first response: %d %s", w.Code, w.Body)
			}
			w = f.serve(t.Context(), f.admin, tc.path, http.MethodPost, tc.path, tc.body)
			if w.Code != http.StatusCreated {
				t.Fatalf("retry: %d %s", w.Code, w.Body)
			}
			replay := f.serve(t.Context(), f.admin, tc.path, http.MethodPost, tc.path, tc.body)
			if replay.Code != http.StatusCreated || replay.Body.String() != w.Body.String() {
				t.Fatalf("replay status=%d same=%t", replay.Code, replay.Body.String() == w.Body.String())
			}
		})
		t.Run(tc.path+"/commit reply", func(t *testing.T) {
			inserted, lost := false, false
			ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
				if strings.Contains(q, "INSERT INTO domain_events(") {
					inserted = true
				}
			})
			defer f.repository.SetObservedCommitAnswerForTesting(func() error {
				if inserted {
					lost = true
					return driver.ErrBadConn
				}
				return nil
			})()
			key := tc.path + "-committed"
			w := f.serve(ctx, f.admin, key, http.MethodPost, tc.path, tc.body)
			if !lost || w.Code < 400 {
				t.Fatalf("lost=%t status=%d", lost, w.Code)
			}
			replay := f.serve(t.Context(), f.admin, key, http.MethodPost, tc.path, tc.body)
			if replay.Code != http.StatusServiceUnavailable || !strings.Contains(replay.Body.String(), createPendingMessage) {
				t.Fatalf("pending: %d %s", replay.Code, replay.Body)
			}
		})
	}
}
