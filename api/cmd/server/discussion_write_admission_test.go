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
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{
		Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: idgen.New("discussion-lag"), ConnectTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	f.reader = openScaleServerTestStore(t, config)
	peer := &server{store: f.reader, coordinator: coordinator, uploadPath: t.TempDir(),
		reloadWorkspaceFn: func(context.Context, string) error {
			f.reloads.Add(1)
			return errors.New("the write waited for a workspace reload")
		},
	}
	peer.coordinationStarted.Store(true)
	f.peer, f.handler = peer, newTestHandler(t, peer)
	if err := peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.reader.SetWorkspaceCoordinator(&f.lock)
	authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/scope-allowed-project",
		map[string]string{"name": "Peer title"}, f.workspace, http.StatusOK)
	if _, err := coordinator.CacheIncr(t.Context(), peer.workspaceVersionKey(f.workspace)); err != nil {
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
		// A malformed body belongs to the ordinary path, which waits.
		if w := f.send(t.Context(), http.MethodPost, "/api/issue-records/"+f.issue+"/comments", `{"body":`); w.Code != http.StatusServiceUnavailable || f.reloads.Load() == 0 {
			t.Fatalf("status=%d reloads=%d", w.Code, f.reloads.Load())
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
		}{{"unrelated", http.StatusCreated, 1}, {"continuous", http.StatusServiceUnavailable, 0}, {"removed", http.StatusForbidden, 0}, {"logout", 0, 0},
			// The last attempt has no restart left, and still tells a removal from other people's changes.
			{"removed last", http.StatusForbidden, 0}} {
			t.Run(stage+"/"+test.name, func(t *testing.T) {
				f := newDiscussionLagFixture(t)
				if stage == "writer" && f.driver == "sqlite" {
					t.Skip("the write already holds the only write lock at its first statement; the store tests cover this order")
				}
				var changes, events int
				armed, busy := false, false
				change := func() {
					busy = true
					defer func() { busy = false }()
					changes++
					var err error
					switch {
					case test.name == "continuous" || test.name == "unrelated" && changes == 1 || test.name == "removed last" && changes <= discussionWriteRule.restarts:
						role := "admin"
						if changes%2 == 0 {
							role = "member"
						}
						err = f.writer.UpdateMemberRole(t.Context(), f.workspaceID, f.other.ID, role)
					case test.name == "removed" && changes == 1 || test.name == "removed last" && changes == discussionWriteRule.restarts+1:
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
					if strings.Contains(q, "INSERT INTO domain_events(") && len(args) >= 2 && args[1] == "comment.created" {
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
				w := f.send(ctx, http.MethodPost, "/api/issue-records/"+f.issue+"/comments", `{"body":"Raced"}`)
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

// handlerStartContext reports each time the comment handler starts, which is
// after the authorization and before the write.
type handlerStartContext struct {
	context.Context
	started func()
}

func (c handlerStartContext) Value(key any) any {
	if key == (chatCommentContextKey{}) {
		c.started()
	}
	return c.Context.Value(key)
}

// These comments take the ordinary writer, which refuses a policy older than
// the current one. Another person's change is no reason to tell the author
// that access is gone; the author's own removal is.
func TestCommentWhenEpochMovesBeforeWrite(t *testing.T) {
	f := newEpochMoveFixture(t)
	issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]string{"title": "Raced", "teamId": "scope-public"}, f.workspace, http.StatusCreated)
	app := authRequest[domain.OAuthApplication](t, f.admin, http.MethodPost, f.host.URL+"/api/oauth-applications",
		map[string]any{"name": "Epoch client", "scopes": []string{"read", "write"}, "redirectUris": []string{oauthTestRedirect}}, f.workspace, http.StatusCreated)
	comments := func() int {
		t.Helper()
		return len(authRequest[struct {
			Comments map[string][]domain.Comment `json:"comments"`
		}](t, f.admin, http.MethodGet, f.host.URL+"/api/bootstrap", nil, f.workspace, http.StatusOK).Comments[issue.ID])
	}
	for _, credential := range []struct {
		name, issue string
		handler     http.Handler
		// once is the answer when the policy moves a single time.
		once int
	}{
		{"session by identifier", issue.Identifier, f.handler, http.StatusServiceUnavailable},
		{"session on a single server", issue.ID, f.host.Config.Handler, http.StatusCreated},
		{"api key", issue.ID, f.handler, http.StatusServiceUnavailable},
		{"oauth token", issue.ID, f.handler, http.StatusServiceUnavailable},
	} {
		t.Run(credential.name, func(t *testing.T) {
			member, author := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Epoch author", idgen.New("epoch-author")+"@example.com", "member", "scope-public")
			cookie := func(r *http.Request) {
				r.Header.Set("X-Workspace-Key", f.workspace)
				for _, cookie := range member.Jar.Cookies(httptest.NewRequest(http.MethodGet, f.host.URL, nil).URL) {
					r.AddCookie(cookie)
				}
			}
			headers := cookie
			switch credential.name {
			case "api key":
				headers = outageBearer(authRequest[struct{ Secret string }](t, member, http.MethodPost, f.host.URL+"/api/api-keys", map[string]any{"name": "Epoch key", "scopes": []string{"write"}}, f.workspace, http.StatusCreated).Secret)
			case "oauth token":
				headers = outageBearer(issueOutageOAuthToken(t, f.handler, cookie, f.workspace, app))
			}
			for _, test := range []struct {
				name   string
				status int
				change func(start int)
			}{
				{"undisturbed", http.StatusCreated, func(int) {}},
				{"moved once", credential.once, func(start int) {
					if start == 1 {
						f.changeOtherAccess(t)
					}
				}},
				{"moving", http.StatusServiceUnavailable, func(int) { f.changeOtherAccess(t) }},
				{"after the changes", http.StatusCreated, func(int) {}},
				{"removed", http.StatusForbidden, func(start int) {
					if start == 1 {
						if err := f.repo.RemoveMember(t.Context(), f.data.Workspace.ID, author.ID); err != nil {
							t.Error(err)
						}
					}
				}},
			} {
				before, starts, changing := comments(), 0, false
				ctx := handlerStartContext{t.Context(), func() {
					if !changing {
						starts++
						changing = true
						test.change(starts)
						changing = false
					}
				}}
				w := outageComment("issue-records", credential.issue, headers).serve(ctx, credential.handler)
				stored := 0
				if test.status == http.StatusCreated {
					stored = 1
				}
				if w.Code != test.status || (w.Header().Get("Retry-After") != "") != (test.status == http.StatusServiceUnavailable) || starts == 0 || comments()-before != stored {
					t.Errorf("%s: status %d, want %d, Retry-After %q, %d comments stored, handler started %d times: %.200s",
						test.name, w.Code, test.status, w.Header().Get("Retry-After"), comments()-before, starts, w.Body)
				}
			}
		})
	}
	if used := f.repo.MetadataWorkUsedForTesting(); used != 0 {
		t.Fatal("a refused comment kept its work reservation", used)
	}
}
