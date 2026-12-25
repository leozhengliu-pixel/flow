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
	peer.coordinationStarted.Store(true)
	handler := newTestHandler(t, peer)
	// Keep local publication repair from closing the peer lag between edits.
	// Foreground refreshes still go through the failing loader above.
	reader.SetSaveCatchUpSink(func(string) {}, peer.copyFollowsPeers)
	defer reader.SetSaveCatchUpSink(peer.startSaveCatchUp, peer.copyFollowsPeers)
	if err := peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	const project = "scope-allowed-project"
	title := "Committed peer title"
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
		if !read.Load() || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.ID != project || got.Summary != want || got.Name != title {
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
			current, _, refs, ok, err := side.repo.ReadLinkedProjectEvent(ctx, ws, id, after.epoch, project, version)
			if err != nil || !ok || len(refs) != 0 || current.Summary != "from second replica" {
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
					proof, err := side.repo.ProveLiveProject(ctx, ws, id, after.epoch, project, version, encoded)
					want := ""
					if same {
						want = version
					}
					if err != nil || proof != want {
						t.Fatalf("summary comparison same=%t proof=%q err=%v", same, proof, err)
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
		database := &scaleDatabase{config: config}
		t.Cleanup(func() { _ = database.sqlDB(t).Close() })
		rename := func(name string) (stored bool) {
			t.Helper()
			if _, err := writer.UpdateProfile(t.Context(), actor.ID, name, "new username", ""); err != nil {
				t.Fatal(err)
			}
			rows := database.query(t, "SELECT data FROM workspace_metadata_records WHERE field='users' AND workspace_key=?", ws)
			defer rows.Close()
			found := false
			for rows.Next() {
				var raw []byte
				var user domain.User
				if err := rows.Scan(&raw); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(raw, &user); err != nil {
					t.Fatal(err)
				}
				if user.ID == actor.ID {
					found, stored = true, user.DisplayName == name
				}
			}
			if err := rows.Err(); err != nil || !found {
				t.Fatalf("directory entry found=%t err=%v", found, err)
			}
			return stored
		}
		// A renamed editor leaves the direct edit to the general writer,
		// which reads its records from SQL. It stores the new name and keeps
		// the peer's title although this server is still behind.
		if rename("new editor") {
			t.Fatal("a profile change alone updated the directory")
		}
		if state, err := reader.WorkspacePeerState(t.Context(), ws); err != nil || state.Current {
			t.Fatalf("server is not behind: current=%t err=%v", state.Current, err)
		}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, f.host.URL+"/api/projects/"+project, strings.NewReader(`{"summary":"renamed editor"}`))
		req.Header.Set("X-Workspace-Key", ws)
		req.Header.Set("Content-Type", "application/json")
		for _, cookie := range member.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		check := func(source string, raw []byte) {
			t.Helper()
			var got domain.Project
			if err := json.Unmarshal(raw, &got); err != nil || got.ID != project || got.Name != title || got.Summary != "renamed editor" {
				t.Fatalf("%s: name=%q summary=%q err=%v", source, got.Name, got.Summary, err)
			}
		}
		if w.Code != http.StatusOK {
			t.Fatalf("PATCH status=%d body=%s", w.Code, w.Body)
		}
		check("answer", w.Body.Bytes())
		rows := database.query(t, "SELECT data FROM workspace_metadata_records WHERE field='projects' AND record_key='"+project+"' AND workspace_key=?", ws)
		defer rows.Close()
		var raw []byte
		if !rows.Next() || rows.Scan(&raw) != nil {
			t.Fatalf("stored project missing: %v", rows.Err())
		}
		check("database", raw)
		_ = rows.Close()
		if !rename("new editor") {
			t.Fatal("the edit left the directory entry behind")
		}
		// With the name stored, the direct edit works again, however far
		// this server is behind.
		title = "Later peer title"
		authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/"+project, map[string]string{"name": title}, ws, http.StatusOK)
		if _, err := coordinator.CacheIncr(t.Context(), peer.workspaceVersionKey(ws)); err != nil {
			t.Fatal(err)
		}
		patch(t, project, `{"summary":"after rename"}`, http.StatusOK, "after rename", true)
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
