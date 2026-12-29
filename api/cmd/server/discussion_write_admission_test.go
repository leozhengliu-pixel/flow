package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"

	"github.com/alicebob/miniredis/v2"
)

type refusedWorkspaceLock struct{ calls atomic.Int64 }

func (l *refusedWorkspaceLock) WithWorkspaceLock(context.Context, string, func() error) error {
	l.calls.Add(1)
	return errors.New("the write asked for the workspace lock")
}

// discussionLagFixture serves requests from a replica whose installed copy is
// behind and cannot catch up, and whose workspace lock is never granted.
type discussionLagFixture struct {
	scalePlatformFixture
	workspace, workspaceID, issue string
	driver                        string
	writer, reader                *store.SQLiteStore
	member                        *http.Client
	actor, other                  domain.User
	peer                          *server
	handler                       http.Handler
	reloads                       atomic.Int64
	lock                          refusedWorkspaceLock
}

// Keep SQL write admission enabled without a background peer polling the fixture.
func newDiscussionServer(t *testing.T, config store.DatabaseConfig) *server {
	t.Helper()
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{
		Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: idgen.New("discussion-lag"), ConnectTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	peer := &server{store: openScaleServerTestStore(t, config), coordinator: coordinator, uploadPath: t.TempDir()}
	peer.coordinationStarted.Store(true)
	return peer
}

func newDiscussionLagFixture(t *testing.T) *discussionLagFixture {
	t.Helper()
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := &discussionLagFixture{driver: config.Driver, writer: openScaleServerTestStore(t, config)}
	f.scalePlatformFixture = apiKeyScopeFixture(t, f.writer)
	f.workspace, f.workspaceID = f.data.Workspace.URLKey, f.data.Workspace.ID
	f.member, f.actor = resourceAccessScaleJoin(t, f.scalePlatformFixture, "Commenter", idgen.New("commenter-")+"@example.test", "member", "scope-public")
	_, f.other = resourceAccessScaleJoin(t, f.scalePlatformFixture, "Other", idgen.New("other-")+"@example.test", "member", "scope-public")
	f.issue = authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
		map[string]string{"title": "Discussed issue", "teamId": "scope-public"}, f.workspace, http.StatusCreated).ID
	peer := newDiscussionServer(t, config)
	f.reader = peer.store
	peer.reloadWorkspaceFn = func(context.Context, string) error {
		f.reloads.Add(1)
		return errors.New("the write waited for a workspace reload")
	}
	f.peer, f.handler = peer, newTestHandler(t, peer)
	if err := peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.reader.SetWorkspaceCoordinator(&f.lock)
	authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/scope-allowed-project",
		map[string]string{"name": "Peer title"}, f.workspace, http.StatusOK)
	if _, err := peer.coordinator.CacheIncr(t.Context(), peer.workspaceVersionKey(f.workspace)); err != nil {
		t.Fatal(err)
	}
	f.checkBehind(t)
	return f
}

func (f *discussionLagFixture) checkBehind(t *testing.T) {
	t.Helper()
	if state, err := f.reader.WorkspacePeerState(t.Context(), f.workspace); err != nil || state.Current {
		t.Fatalf("the replica is not behind: current=%t err=%v", state.Current, err)
	}
}

func (f *discussionLagFixture) send(ctx context.Context, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequestWithContext(ctx, method, f.host.URL+path, strings.NewReader(body))
	r.Header.Set("X-Workspace-Key", f.workspace)
	r.Header.Set("Content-Type", "application/json")
	for _, cookie := range f.member.Jar.Cookies(r.URL) {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w
}

// Every discussion write is served by a replica that is behind, and stays
// behind, without a reload or the workspace lock.
func TestDiscussionHTTPOnReplicaBehind(t *testing.T) {
	f := newDiscussionLagFixture(t)
	// Peer sync is off, but a missed subscription install also wakes local
	// repair. Keep the replica behind until the ordinary path reads it.
	f.reader.SetSaveCatchUpSink(nil, nil)
	for _, family := range []string{"issue-records", "issues"} {
		t.Run(family, func(t *testing.T) {
			root := "/api/" + family + "/" + f.issue
			send := func(method, path, body string, status int, target any) {
				t.Helper()
				w := f.send(t.Context(), method, root+path, body)
				if w.Code != status || f.reloads.Load() != 0 || f.lock.calls.Load() != 0 {
					t.Fatalf("%s %s: status=%d want=%d reloads=%d locks=%d body=%s", method, path, w.Code, status, f.reloads.Load(), f.lock.calls.Load(), w.Body)
				}
				if target != nil {
					if err := json.Unmarshal(w.Body.Bytes(), target); err != nil {
						t.Fatal(err)
					}
				}
			}
			var comment, reply, updated domain.Comment
			send(http.MethodPost, "/comments", `{"body":"First"}`, http.StatusCreated, &comment)
			if comment.ID == "" || comment.Body != "First" || comment.User.ID != f.actor.ID {
				t.Fatalf("created %+v", comment)
			}
			thread := "/comments/" + comment.ID
			send(http.MethodPost, "/comments", `{"body":"Reply","parentId":"`+comment.ID+`"}`, http.StatusCreated, &reply)
			send(http.MethodPatch, thread, `{"body":"Edited"}`, http.StatusOK, &updated)
			if updated.Body != "Edited" {
				t.Fatalf("edited %+v", updated)
			}
			send(http.MethodPatch, thread, `{"resolved":true}`, http.StatusOK, &updated)
			if !updated.Resolved {
				t.Fatalf("resolved %+v", updated)
			}
			send(http.MethodPost, thread+"/reactions", `{"emoji":"👍"}`, http.StatusOK, &updated)
			if len(updated.Reactions) != 1 {
				t.Fatalf("reacted %+v", updated)
			}
			send(http.MethodPost, "/reactions", `{"emoji":"👍"}`, http.StatusOK, nil)
			send(http.MethodPut, thread+"/subscription", `{"state":"muted"}`, http.StatusOK, nil)
			send(http.MethodDelete, thread+"/subscription", "", http.StatusNoContent, nil)
			send(http.MethodDelete, "/comments/"+reply.ID, "", http.StatusNoContent, nil)
			f.checkBehind(t)
			stored := authRequest[struct {
				Comments map[string][]domain.Comment `json:"comments"`
			}](t, f.admin, http.MethodGet, f.host.URL+"/api/bootstrap", nil, f.workspace, http.StatusOK).Comments[f.issue]
			found := false
			for _, item := range stored {
				if item.ID == reply.ID {
					t.Fatal("the deleted reply is still stored")
				}
				found = found || item.ID == comment.ID && item.Body == "Edited" && item.Resolved && len(item.Reactions) == 1
			}
			if !found {
				t.Fatalf("another server does not have the comment: %+v", stored)
			}
		})
	}
	t.Run("other team", func(t *testing.T) {
		if w := f.send(t.Context(), http.MethodPost, "/api/issue-records/scope-hidden-issue/comments", `{"body":"No"}`); w.Code != http.StatusForbidden {
			t.Fatalf("status=%d", w.Code)
		}
	})
	t.Run("fallback", func(t *testing.T) {
		path := "/api/issue-records/" + f.issue + "/comments"
		// A malformed body is refused after the access check. It needs no
		// newer copy.
		if w := f.send(t.Context(), http.MethodPost, path, `{"body":`); w.Code != http.StatusBadRequest || f.reloads.Load() != 0 {
			t.Fatalf("malformed: status=%d reloads=%d", w.Code, f.reloads.Load())
		}
		// A request with a query takes the ordinary path, which updates the
		// copy itself instead of asking for a workspace reload.
		if w := f.send(t.Context(), http.MethodPost, path+"?source=link", `{"body":"Linked"}`); w.Code != http.StatusCreated || f.reloads.Load() != 0 {
			t.Fatalf("ordinary path: status=%d reloads=%d body=%s", w.Code, f.reloads.Load(), w.Body)
		}
		if w := f.send(t.Context(), http.MethodPost, "/api/issue-records/scope-hidden-issue/comments?source=link", `{"body":"No"}`); w.Code != http.StatusForbidden {
			t.Fatalf("ordinary path, other team: status=%d", w.Code)
		}
	})
}

// Only a changed comment is a conflict for the client to resolve.
func TestDiscussionWriteConflictStatus(t *testing.T) {
	for _, test := range []struct {
		err    error
		status int
	}{{errConflict, http.StatusConflict}, {store.ErrConcurrentWrite, http.StatusServiceUnavailable}, {store.ErrResourceAccessChanged, http.StatusServiceUnavailable}} {
		r := httptest.NewRequest(http.MethodPut, "/", nil)
		r = r.WithContext(context.WithValue(r.Context(), discussionAttemptKey{}, &discussionAttempt{}))
		w := httptest.NewRecorder()
		err, moved := (&server{}).settleDiscussion(r, test.err)
		respondMutation(w, err, http.StatusOK, nil)
		if moved || w.Code != test.status || (w.Header().Get("Retry-After") != "") != (test.status == http.StatusServiceUnavailable) {
			t.Errorf("%v: moved=%t status=%d retry=%q", test.err, moved, w.Code, w.Header().Get("Retry-After"))
		}
	}
}

// A policy change elsewhere in the workspace never denies a comment, and a
// revocation always does, whether it lands before the live check of the
// admission or between that check and the write.
func TestDiscussionHTTPPolicyRace(t *testing.T) {
	for _, stage := range []string{"admission", "writer"} {
		for _, test := range []struct {
			name           string
			status, events int
		}{{"unrelated", http.StatusCreated, 1}, {"continuous", http.StatusServiceUnavailable, 0}, {"removed", http.StatusForbidden, 0}, {"edit-removed", http.StatusForbidden, 0}, {"logout", 0, 0}} {
			t.Run(stage+"/"+test.name, func(t *testing.T) {
				f := newDiscussionLagFixture(t)
				if stage == "writer" && f.driver == "sqlite" {
					t.Skip("the write already holds the only write lock at its first statement; the store tests cover this order")
				}
				method, path, event := http.MethodPost, "/api/issue-records/"+f.issue+"/comments", "comment.created"
				if test.name == "edit-removed" {
					w := f.send(t.Context(), method, path, `{"body":"Original"}`)
					var comment domain.Comment
					if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &comment) != nil || comment.ID == "" {
						t.Fatal("missing comment for access check")
					}
					method, path, event = http.MethodPatch, path+"/"+comment.ID, "comment.updated"
				}
				var changes, events int
				armed, busy := false, false
				change := func() {
					busy = true
					defer func() { busy = false }()
					changes++
					var err error
					switch {
					case test.name == "continuous" || test.name == "unrelated" && changes == 1:
						role := "admin"
						if changes%2 == 0 {
							role = "member"
						}
						err = f.writer.UpdateMemberRole(t.Context(), f.workspaceID, f.other.ID, role)
					case (test.name == "removed" || test.name == "edit-removed") && changes == 1:
						err = f.writer.RemoveMember(t.Context(), f.workspaceID, f.actor.ID)
					case test.name == "logout" && changes == 1:
						for _, cookie := range f.member.Jar.Cookies(httptest.NewRequest(http.MethodGet, f.host.URL, nil).URL) {
							if cookie.Name == sessionCookieName {
								err = f.writer.Logout(t.Context(), cookie.Value)
							}
						}
					}
					if err != nil {
						t.Error(err)
					}
				}
				ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
					if busy {
						return
					}
					if strings.Contains(q, "INSERT INTO domain_events(") && len(args) >= 2 && args[1] == event {
						events++
					}
					if armed {
						armed = false
						change()
					}
					// The live check of the admission: its snapshot has ended.
					if strings.Contains(q, "FROM workspace_states w CROSS JOIN record_journal_mode m") && strings.Contains(q, "LEFT JOIN auth_sessions s") {
						if stage == "admission" {
							change()
						} else {
							armed = true
						}
					}
				})
				w := f.send(ctx, method, path, `{"body":"Raced"}`)
				if test.name == "continuous" && w.Header().Get("Retry-After") == "" {
					t.Error("the refusal does not say when to retry")
				}
				denied := test.status == 0 && (w.Code == http.StatusUnauthorized || w.Code == http.StatusForbidden)
				if w.Code != test.status && !denied || events != test.events || changes == 0 || f.reloads.Load() != 0 || f.lock.calls.Load() != 0 {
					t.Fatalf("status=%d want=%d events=%d changes=%d reloads=%d locks=%d body=%s", w.Code, test.status, events, changes, f.reloads.Load(), f.lock.calls.Load(), w.Body)
				}
			})
		}
	}
}

func TestDiscussionPlainEditRecipient(t *testing.T) {
	requested := false
	data := domain.Bootstrap{HasAudience: &requested}
	activity := domain.ActivityEvent{Type: "comment.updated", ID: "edit"}
	comment := domain.Comment{BodyData: map[string]any{"type": "userMention", "userId": "recipient"}}
	appendIssueNotifications(&data, domain.Issue{}, activity, &comment)
	if !requested || len(data.Notifications)+len(data.NotificationDeliveries) != 0 {
		t.Fatal("recipient must request full inputs before looking up users")
	}
}
