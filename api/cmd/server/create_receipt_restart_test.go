package main

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"flow/api/internal/store"
)

// A create that another change of the policy sends back stores nothing, so its
// key must not stay taken: neither for the attempt that follows at once nor for
// the caller's own.
func TestCreateReceiptAfterARestart(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	move := f.policyMoves(t)
	db := rtSQL(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	t.Cleanup(func() { _ = db.Close() })
	issue := f.issueOf(t, f.public)
	for _, create := range []struct{ name, path, body, stored string }{
		{"comment", "/api/issue-records/" + issue + "/comments", `{"body":"Once"}`, `SELECT COUNT(*) FROM workspace_content_records WHERE kind='comment' AND workspace_key='` + f.key + `'`},
		{"document", "/api/documents", `{"title":"Once"}`, `SELECT COUNT(*) FROM workspace_metadata_records WHERE field='documents' AND workspace_key='` + f.key + `'`},
	} {
		count := func(t *testing.T) (n int) {
			t.Helper()
			if err := db.QueryRowContext(t.Context(), create.stored).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		post := func(ctx context.Context, key string) *httptest.ResponseRecorder {
			return f.serve(ctx, f.admin, key, http.MethodPost, create.path, create.body)
		}
		id := func(t *testing.T, w *httptest.ResponseRecorder) string {
			t.Helper()
			var created struct{ ID string }
			if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &created) != nil || created.ID == "" {
				t.Fatalf("not created: %d %s", w.Code, w.Body)
			}
			return created.ID
		}
		t.Run(create.name+"/policy moves once", func(t *testing.T) {
			before, moved := count(t), false
			first := id(t, post(afterAdmission(t.Context(), func() {
				if !moved {
					moved = true
					move()
				}
			}), create.name+"-once"))
			if again := id(t, post(t.Context(), create.name+"-once")); !moved || again != first || count(t) != before+1 {
				t.Errorf("moved %t, created %s and then %s, stored %d", moved, first, again, count(t)-before)
			}
		})
		t.Run(create.name+"/policy keeps moving", func(t *testing.T) {
			before := count(t)
			if w := post(afterAdmission(t.Context(), move), create.name+"-moving"); w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" || count(t) != before {
				t.Fatalf("while the policy moves: %d %s, stored %d", w.Code, w.Body, count(t)-before)
			}
			first := id(t, post(t.Context(), create.name+"-moving"))
			if again := id(t, post(t.Context(), create.name+"-moving")); again != first || count(t) != before+1 {
				t.Errorf("created %s and then %s, stored %d", first, again, count(t)-before)
			}
		})
		t.Run(create.name+"/caller gone after the commit", func(t *testing.T) {
			before := count(t)
			ctx := receiptCancelAfterCommit(t, f.peers.stores[0], create.name+".created")
			_ = post(ctx, create.name+"-gone")
			f.peers.stores[0].SetRealtimeSink(nil)
			if ctx.Err() == nil || count(t) != before+1 {
				t.Fatalf("cancelled %v, stored %d", ctx.Err(), count(t)-before)
			}
			if id(t, post(t.Context(), create.name+"-gone")); count(t) != before+1 {
				t.Errorf("the repeated create stored %d", count(t)-before)
			}
		})
	}
}

// Only a write that was rolled back frees the key. A commit without an answer
// may have stored the comment.
func TestLostCommitAnswerKeepsTheCreateKey(t *testing.T) {
	for _, test := range []struct {
		err  error
		free bool
	}{
		{store.ErrConcurrentWrite, true}, {store.ErrDatabaseWriteBusy, false}, {store.ErrResourceAccessChanged, true},
		{errors.Join(store.ErrCommitOutcomeUnknown, store.ErrConcurrentWrite), false},
		{errors.Join(store.ErrCommitOutcomeUnknown, store.ErrResourceAccessChanged), false},
		{driver.ErrBadConn, false}, {store.ErrDatabaseUnavailable, false}, {errors.New("commit: connection reset"), false}, {context.Canceled, false},
	} {
		restart := &writeRestart{}
		ctx := context.WithValue(t.Context(), writeRestartKey{}, restart)
		ctx = context.WithValue(ctx, writeAdmissionKey{}, &writeAdmission{rule: discussionWriteRule})
		ctx = context.WithValue(ctx, discussionAttemptKey{}, &discussionAttempt{})
		got, again := (&server{}).settleDiscussion(httptest.NewRequest(http.MethodPost, "/", nil).WithContext(ctx), test.err)
		if store.MayHaveCommitted(test.err) && (again || !store.MayHaveCommitted(got)) {
			t.Errorf("lost commit outcome: %v, restart %t", got, again)
		}
		if restart.rolledBack != test.free {
			t.Errorf("%v: rolled back %t, want %t", test.err, restart.rolledBack, test.free)
		}
	}
}

// Exercise the claim and its immediate reuse independently of database latency.
func TestCreateReceiptAfterRefusal(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	s := f.peers.servers[0]
	for _, test := range []struct {
		name, path string
		failure    error
		want       int
	}{
		{"busy", "/api/documents", store.ErrDatabaseWriteBusy, 2},
		{"commit busy", "/api/documents", errors.Join(store.ErrCommitOutcomeUnknown, store.ErrDatabaseWriteBusy), 1},
		{"unknown", "/api/documents", driver.ErrBadConn, 1},
		{"fallback", "/api/issue-records/issue_one/comments", nil, 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			mux := http.NewServeMux()
			calls := 0
			handler := func(w http.ResponseWriter, r *http.Request) {
				calls++
				if calls > 1 {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if test.failure != nil {
					respondMutation(w, test.failure, http.StatusCreated, nil)
					return
				}
				ctx, cancel := context.WithCancel(r.Context())
				cancel()
				s.discussionRoute(func(http.ResponseWriter, *http.Request) { t.Fatal("unexpected write") }, func(w http.ResponseWriter, r *http.Request) {
					s.settleDiscussion(r, store.ErrDiscussionWriteUnsupported)
				})(w, r.WithContext(ctx))
			}
			pattern := "POST /api/documents"
			if test.failure == nil {
				pattern = "POST /api/issue-records/{id}/comments"
			}
			mux.HandleFunc(pattern, handler)
			for i := range 2 {
				ctx := context.WithValue(t.Context(), authUserContextKey{}, f.data.Viewer)
				ctx = context.WithValue(ctx, writeRestartKey{}, &writeRestart{})
				ctx = context.WithValue(ctx, writeAdmissionKey{}, &writeAdmission{rule: discussionWriteRule, workspace: f.key})
				r := httptest.NewRequestWithContext(ctx, http.MethodPost, test.path, nil)
				r.Header.Set("X-Workspace-Key", f.key)
				r.Header.Set("Idempotency-Key", test.name)
				w := httptest.NewRecorder()
				s.withHTTPCreateReceipts(mux, mux).ServeHTTP(w, r)
				if i == 0 && w.Code != http.StatusServiceUnavailable {
					t.Fatalf("first answer %d", w.Code)
				}
			}
			if calls != test.want {
				t.Errorf("calls %d, want %d", calls, test.want)
			}
		})
	}
}

func TestCreateKeyAfterCommittedStep(t *testing.T) {
	for _, test := range []struct{ name, path, body, query string }{
		{"commit", "/api/documents", `{"title":"Once"}`, "SELECT COUNT(*) FROM workspace_metadata_records WHERE field='documents' AND workspace_key="},
		{"second", "/api/scim/tokens", `{"name":"Once"}`, "SELECT COUNT(*) FROM scim_tokens WHERE workspace_id="},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newInitiativeLinkFixture(t)
			repo := f.peers.stores[0]
			db := rtSQL(t, platformDatabaseFixtureScaleDatabaseConfig(t))
			defer db.Close()
			key := f.key
			if test.name == "second" {
				key = f.data.Workspace.ID
			}
			count := func() (n int) {
				if err := db.QueryRowContext(t.Context(), test.query+"'"+key+"'").Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			before := count()
			post := func() *httptest.ResponseRecorder {
				return f.serve(t.Context(), f.admin, test.name, "POST", test.path, test.body)
			}
			var first *httptest.ResponseRecorder
			want := http.StatusServiceUnavailable
			if test.name == "commit" {
				restore := repo.LoseSaveCommitAnswerForTesting(f.key, driver.ErrBadConn)
				first = post()
				restore()
				if first.Header().Get("Retry-After") != "" || !strings.Contains(first.Body.String(), "write_unconfirmed") || !strings.Contains(first.Body.String(), writeUnconfirmedMessage) ||
					strings.Contains(first.Body.String(), driver.ErrBadConn.Error()) || strings.Contains(first.Body.String(), store.ErrCommitOutcomeUnknown.Error()) {
					t.Errorf("expected an unconfirmed write without a retry hint, got HTTP %d", first.Code)
				}
			} else {
				repo.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, run func() error) error {
					if count() > before {
						return store.ErrDatabaseWriteBusy
					}
					return run()
				}))
				first = post()
				repo.SetWorkspaceCoordinator(nil)
			}
			if first.Code != want || count() != before+1 {
				t.Fatalf("first status %d, stored %d", first.Code, count()-before)
			}
			if again := post(); again.Code != 503 || !strings.Contains(again.Body.String(), createPendingMessage) || count() != before+1 {
				t.Fatalf("repeat status %d, stored %d", again.Code, count()-before)
			}
		})
	}
}
