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

func TestProjectSummaryHTTPDuringPeerLag(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := apiKeyScopeFixture(t, writer)
	ws, id := f.data.Workspace.URLKey, f.data.Workspace.ID
	member, actor := resourceAccessScaleJoin(t, f, "Summary editor", idgen.New("summary-member-")+"@example.test", "member", "scope-public")
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{
		Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: idgen.New("summary-lag"), ConnectTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	reader := openScaleServerTestStore(t, config)
	var refreshes atomic.Int64
	peer := &server{store: reader, coordinator: coordinator, uploadPath: t.TempDir(),
		reloadWorkspaceFn: func(context.Context, string) error {
			refreshes.Add(1)
			return errors.New("summary waited for a workspace refresh")
		},
	}
	// The edits are judged on a copy that stays behind, so the refresh that follows a request is held back.
	peer.workspaceCatchUps.grace = time.Hour
	peer.coordinationStarted.Store(true)
	handler := newTestHandler(t, peer)
	if err := peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	const project = "scope-allowed-project"
	patch := func(t *testing.T, key, body string, status int, want string, expectPoint bool) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		var read, locked, prepared atomic.Bool
		var joint, separate atomic.Int64
		var event atomic.Pointer[string]
		ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if strings.Contains(q, "workspace_authz_epochs") && strings.Contains(q, "auth_sessions") {
				joint.Add(1)
			}
			// The write preparation and commit fence have their own session
			// checks. Count standalone session reads only before the writer.
			if !read.Load() && strings.Contains(q, "SELECT s.user_id,s.expires_at,u.active FROM auth_sessions") {
				separate.Add(1)
			}
			if strings.Contains(q, "SELECT b.version,p.version,e.epoch FROM record_versions b") {
				prepared.Store(true)
			}
			if strings.Contains(q, "INSERT INTO domain_events(") && len(args) >= 3 && args[1] == "project.updated" && args[2] == project {
				if key, ok := args[0].(string); ok {
					event.Store(&key)
				}
			}
			if strings.Contains(q, "SELECT m.generation,b.version,e.epoch,") {
				read.Store(true)
			}
			if strings.Contains(q, "SELECT expires_at FROM auth_sessions WHERE token_hash=? AND user_id=?") {
				locked.Store(true)
			}
		})
		req := httptest.NewRequestWithContext(ctx, http.MethodPatch, f.host.URL+"/api/projects/"+key, strings.NewReader(body))
		req.Header.Set("X-Workspace-Key", ws)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(journalBarrierHeader, "request")
		for _, cookie := range member.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
		before := refreshes.Load()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		expectedRefresh := int64(0)
		if status == http.StatusServiceUnavailable {
			expectedRefresh = 1
		}
		if w.Code != status || refreshes.Load()-before != expectedRefresh || locked.Load() != expectPoint {
			t.Fatalf("PATCH status=%d want=%d refresh=%d point=%t sessionLocked=%t", w.Code, status, refreshes.Load()-before, read.Load(), locked.Load())
		}
		if status != http.StatusOK {
			if w.Header().Get(journalBarrierHeader) != "" {
				t.Error("unsuccessful edit returned a journal position")
			}
			if strings.Contains(w.Body.String(), "Committed peer title") {
				t.Error("denied edit returned project data")
			}
			return
		}
		if joint.Load() != 1 || separate.Load() != 0 {
			t.Fatalf("summary live checks: joint=%d separate session=%d", joint.Load(), separate.Load())
		}
		if !prepared.Load() || event.Load() == nil {
			t.Fatal("expected a committed direct summary write")
		}
		proof, err := reader.ReadJournalBarrier(ctx, ws, id, actor.ID, *event.Load())
		if err != nil || w.Header().Get(journalBarrierHeader) != journalBarrierTag(id, actor.ID, proof.AuthzEpoch)+"."+proof.Head {
			t.Fatalf("wrong direct write acknowledgement: %v", err)
		}
		var got domain.Project
		if !read.Load() || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.ID != project || got.Summary != want || got.Name != "Committed peer title" {
			t.Fatalf("wrong project or summary, point=%t", read.Load())
		}
	}
	before, err := reader.WorkspacePeerState(t.Context(), ws)
	if err != nil || !before.Current {
		t.Fatalf("control not current: %v", err)
	}
	authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/"+project, map[string]string{"name": "Committed peer title"}, ws, http.StatusOK)
	if _, err := coordinator.CacheIncr(t.Context(), peer.workspaceVersionKey(ws)); err != nil {
		t.Fatal(err)
	}
	behind, err := reader.WorkspacePeerState(t.Context(), ws)
	if err != nil || behind.Current || behind.MetadataRevision <= before.MetadataRevision {
		t.Fatalf("peer edit did not leave the reader behind: %v", err)
	}
	// Only pure, well-formed summary edits with an explicit session may
	// skip installation. These controls intentionally hit the failed reload.
	t.Run("mixed", func(t *testing.T) {
		patch(t, project, `{"summary":"mixed","name":"not applied"}`, http.StatusServiceUnavailable, "", false)
	})
	t.Run("malformed", func(t *testing.T) {
		patch(t, project, `{"summary":`, http.StatusServiceUnavailable, "", false)
	})
	t.Run("query", func(t *testing.T) {
		patch(t, project+"?other=1", `{"summary":"ignored"}`, http.StatusServiceUnavailable, "", false)
	})
	t.Run("missing", func(t *testing.T) {
		patch(t, "absent-project", `{"summary":"denied"}`, http.StatusForbidden, "", false)
	})
	beforePatch, err := peer.readEventAuthority(t.Context(), ws)
	if err != nil || beforePatch.epoch == "" {
		t.Fatalf("missing authority before summary edit: %v", err)
	}
	priorPolicy, err := peer.sharedEventPolicy(t.Context(), ws, beforePatch.version)
	if err != nil {
		t.Fatal(err)
	}
	priorAccess, err := peer.cachedEventAccess(t.Context(), priorPolicy, beforePatch, actor.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("member", func(t *testing.T) {
		patch(t, project, `{"summary":"from second replica"}`, http.StatusOK, "from second replica", true)
	})
	for _, side := range []struct {
		name string
		repo *store.SQLiteStore
	}{{"writer", reader}, {"other", writer}} {
		t.Run("projection-"+side.name, func(t *testing.T) {
			srv := &server{store: side.repo, realtime: newRealtimeHub()}
			r := scaleRequest(ws, actor)
			ctx := context.WithValue(r.Context(), realtimeSessionKey{}, &realtimeSession{workspaceID: id})
			after, err := srv.readEventAuthority(ctx, ws)
			if err != nil || after.epoch != beforePatch.epoch || after.version.Metadata <= beforePatch.version.Metadata {
				t.Fatalf("summary did not advance independently: %v", err)
			}
			key := store.RecordKey{Kind: "projects", ID: project}
			version, deleted, err := side.repo.RecordVersion(ctx, ws, key)
			if err != nil || version == "" || deleted {
				t.Fatalf("missing version: %v", err)
			}
			current, ok, err := side.repo.ReadProjectEvent(ctx, ws, id, after.epoch, project, version)
			if err != nil || !ok || current.Summary != "from second replica" {
				t.Errorf("canonical summary current=%t err=%v", ok, err)
			}
			if ok {
				for _, same := range []bool{true, false} {
					expected := current
					if !same {
						expected.Summary += " stale"
					}
					encoded, err := json.Marshal(expected)
					if err != nil {
						t.Fatal(err)
					}
					valid, err := side.repo.ProjectEventCurrent(ctx, ws, id, after.epoch, project, version, encoded)
					if err != nil || valid != same {
						t.Fatalf("summary comparison same=%t valid=%t err=%v", same, valid, err)
					}
				}
			}
			event := domain.RealtimeEvent{ID: "summary-lag", Type: "project.updated", AggregateID: project, Payload: json.RawMessage("{}")}
			check := func(t *testing.T, frame EventFrame, err error) {
				t.Helper()
				defer frame.Close()
				if err != nil || !frame.Visible() {
					t.Fatalf("summary frame visible=%t err=%v", frame.Visible(), err)
				}
				var body struct {
					Entity domain.Project `json:"entity"`
				}
				e, err := frame.Event()
				if err != nil || e.Type != event.Type || e.AggregateID != project || json.Unmarshal(e.Payload, &body) != nil ||
					body.Entity.Name != "Committed peer title" || body.Entity.Summary != "from second replica" {
					t.Fatalf("wrong summary frame type=%s err=%v", e.Type, err)
				}
				if err := frame.Validate(ctx); err != nil {
					t.Fatal(err)
				}
			}
			t.Run("current", func(t *testing.T) {
				frame, handled, err := srv.sharedEventFrame(r.WithContext(ctx), event)
				if !handled {
					t.Fatal("frame not handled")
				}
				check(t, frame, err)
			})
			t.Run("delayed", func(t *testing.T) {
				src, err := srv.eventSourceForDelivery(ctx, ws, event, beforePatch, priorPolicy)
				if err != nil {
					t.Fatal(err)
				}
				frame, err := ProjectEvent(ctx, src, priorAccess)
				check(t, frame, err)
			})
		})
	}
	t.Run("private", func(t *testing.T) {
		patch(t, "scope-hidden-project", `{"summary":"denied"}`, http.StatusForbidden, "", false)
	})
	t.Run("fallback", func(t *testing.T) {
		// A renamed actor requires the ordinary writer to update the directory.
		// Make the reader stale again and require reauthorization before editing.
		if _, err := writer.UpdateProfile(t.Context(), actor.ID, "new editor", "new username", ""); err != nil {
			t.Fatal(err)
		}
		authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/"+project, map[string]string{"name": "Later peer title"}, ws, http.StatusOK)
		if _, err := coordinator.CacheIncr(t.Context(), peer.workspaceVersionKey(ws)); err != nil {
			t.Fatal(err)
		}
		patch(t, project, `{"summary":"should not run"}`, http.StatusServiceUnavailable, "", false)
	})
	if err := writer.SuspendMember(t.Context(), id, actor.ID); err != nil {
		t.Fatal(err)
	}
	t.Run("suspended", func(t *testing.T) { patch(t, project, `{"summary":"denied"}`, http.StatusForbidden, "", false) })
	t.Run("logout", func(t *testing.T) {
		for _, cookie := range member.Jar.Cookies(httptest.NewRequest(http.MethodGet, f.host.URL, nil).URL) {
			if cookie.Name == sessionCookieName {
				if err := writer.Logout(t.Context(), cookie.Value); err != nil {
					t.Fatal(err)
				}
				patch(t, project, `{"summary":"denied"}`, http.StatusUnauthorized, "", false)
				return
			}
		}
		t.Fatal("missing session")
	})
}

// The other half of the rule above: a copy that is current needs no refresh,
// so the ordinary writer stores the edit it would refuse on a copy that is
// behind. It decides with the access of the last change.
func TestProjectSummaryHTTPOnCurrentCopy(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := apiKeyScopeFixture(t, writer)
	ws := f.data.Workspace.URLKey
	member, actor := resourceAccessScaleJoin(t, f, "Summary editor", idgen.New("summary-member-")+"@example.test", "member", "scope-public")
	redis := miniredis.RunT(t)
	coordinator, err := coordination.Open(t.Context(), coordination.Config{
		Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: idgen.New("summary-current"), ConnectTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	reader := openScaleServerTestStore(t, config)
	peer := &server{store: reader, coordinator: coordinator, uploadPath: t.TempDir(),
		reloadWorkspaceFn: func(context.Context, string) error {
			t.Error("an edit on a current copy asked for a refresh")
			return errors.New("unexpected workspace refresh")
		},
	}
	peer.coordinationStarted.Store(true)
	handler := newTestHandler(t, peer)
	if err := peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	path := f.host.URL + "/api/projects/scope-allowed-project"
	// edit changes the project on the first server, brings the second one's
	// copy up to date without any request, and edits the summary there.
	edit := func(change map[string]any, summary string) int {
		t.Helper()
		authRequest[domain.Project](t, f.admin, http.MethodPatch, path, change, ws, http.StatusOK)
		if _, err := coordinator.CacheIncr(t.Context(), peer.workspaceVersionKey(ws)); err != nil {
			t.Fatal(err)
		}
		if err := reader.ReloadWorkspace(t.Context(), ws); err != nil {
			t.Fatal(err)
		}
		if state, err := reader.WorkspacePeerState(t.Context(), ws); err != nil || !state.Current {
			t.Fatalf("copy not current: %v", err)
		}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, path, strings.NewReader(`{"summary":"`+summary+`"}`))
		req.Header.Set("X-Workspace-Key", ws)
		req.Header.Set("Content-Type", "application/json")
		for _, cookie := range member.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if err := writer.ReloadWorkspace(t.Context(), ws); err != nil {
			t.Fatal(err)
		}
		return w.Code
	}
	stored := func() string {
		t.Helper()
		project, ok := writer.ProjectByID(ws, "scope-allowed-project")
		if !ok {
			t.Fatal("project not stored")
		}
		return project.Summary
	}

	// A renamed editor needs the ordinary writer.
	if _, err := writer.UpdateProfile(t.Context(), actor.ID, "new editor", "new username", ""); err != nil {
		t.Fatal(err)
	}
	if status := edit(map[string]any{"name": "Later peer title"}, "stored"); status != http.StatusOK || stored() != "stored" {
		t.Errorf("edit on a current copy: status=%d summary=%q", status, stored())
	}
	// The last change takes the project out of the editor's reach.
	if status := edit(map[string]any{"teamIds": []string{"scope-private"}}, "denied"); status != http.StatusForbidden || stored() != "stored" {
		t.Errorf("edit after access was withdrawn: status=%d summary=%q", status, stored())
	}
}
