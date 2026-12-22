package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestResyncFrameProgress(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := apiKeyScopeFixture(t, repo)
	ws := f.data.Workspace.URLKey
	const p = "scope-allowed-project"
	const q = "scope-hidden-project"
	for _, n := range []int{0, 1, 8, -1} {
		t.Run(fmt.Sprintf("changes-%d", n), func(t *testing.T) {
			s := &server{store: repo, realtime: newRealtimeHub()}
			r := scaleRequest(ws, f.data.Viewer)
			ctx := r.Context()
			before, epoch, err := repo.RealtimeSourceVersionAndEpoch(ctx, ws)
			if err != nil || epoch == "" {
				t.Fatalf("missing epoch: %v", err)
			}
			key := store.RecordKey{Kind: "projects", ID: p}
			v, deleted, err := repo.RecordVersion(ctx, ws, key)
			if err != nil || deleted || v == "" {
				t.Fatalf("missing project: %v", err)
			}
			sid := before.WorkspaceID
			if n < 0 {
				sid += "-other"
			}
			ctx = context.WithValue(ctx, realtimeSessionKey{}, &realtimeSession{workspaceID: sid})
			reads, changes, total, finalReads := 0, 0, 0, 0
			inject := store.WithSQLStatementObserver(ctx, func(sql string) {
				total++
				if !strings.Contains(sql, "workspace_authz_epochs") || !strings.Contains(sql, "FROM workspace_states") {
					return
				}
				reads++
				// Access resolution and frame validation issue the same SQL.
				// Only inject edits in the latter, after the subscriber is resolved.
				if !inResyncFrameValidation() {
					return
				}
				finalReads++
				if changes >= n {
					return
				}
				for changes < n {
					changes++
					name := fmt.Sprintf("Q-%d-%d", n, changes)
					got := authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/"+q, map[string]string{"name": name}, ws, http.StatusOK)
					if got.ID != q || got.Name != name {
						t.Fatal("missing concurrent write")
					}
				}
			})
			out := httptest.NewRecorder()
			marker := domain.RealtimeEvent{ID: fmt.Sprintf("resync_%d", n), Type: "workspace.resync_required"}
			handled, ok := s.writeSharedEventFrame(out, r.WithContext(inject), marker)
			after, current, err := repo.RealtimeSourceVersionAndEpoch(ctx, ws)
			if err != nil || epoch != current || after.WorkspaceID != before.WorkspaceID || after.Metadata-before.Metadata < int64(changes) {
				t.Fatalf("inconsistent changes %d, %v", changes, err)
			}
			if next, gone, e := repo.RecordVersion(ctx, ws, key); e != nil || gone || next != v {
				t.Fatal("unrelated write changed target")
			}
			t.Logf("marker handled=%t ok=%t version reads=%d changes=%d final=%d SQL=%d", handled, ok, reads, changes, finalReads, total)
			if n < 0 {
				if !handled || ok || out.Body.Len() != 0 {
					t.Fatal("wrong workspace accepted")
				}
				return
			}
			if changes != n || finalReads != 1 {
				t.Fatalf("writes=%d final authority reads=%d", changes, finalReads)
			}
			if !handled || !ok || !strings.Contains(out.Body.String(), "workspace.resync_required") {
				t.Fatal("marker stopped stream")
			}
			event := domain.RealtimeEvent{ID: "project-after-marker", Type: "project.updated", AggregateID: p, Payload: json.RawMessage("{}")}
			handled, ok = s.writeSharedEventFrame(out, r.WithContext(ctx), event)
			body := out.Body.String()
			if !handled || !ok || strings.Index(body, "project.updated") <= strings.Index(body, "workspace.resync_required") {
				t.Fatal("missing subsequent project")
			}
		})
	}
}

func TestResyncFrameAdmission(t *testing.T) {
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, cfg)
	f := apiKeyScopeFixture(t, writer)
	ws := f.data.Workspace.URLKey
	_, actor := resourceAccessScaleJoin(t, f, "Live marker", idgen.New("marker-")+"@example.test", "member", "scope-public")
	s := &server{store: openScaleServerTestStore(t, cfg), realtime: newRealtimeHub()}
	r := scaleRequest(ws, actor)
	start, err := s.readEventProjectionAuthority(r.Context(), ws)
	if err != nil || start.epoch == "" {
		t.Fatal("missing initial authority", err)
	}
	ctx := context.WithValue(r.Context(), realtimeSessionKey{}, &realtimeSession{workspaceID: start.version.WorkspaceID})
	policy, err := s.sharedEventPolicy(ctx, ws, start.version)
	if err != nil {
		t.Fatal(err)
	}
	// Freeze only the initial read to reproduce an edit between selecting
	// the policy and resolving a cold principal. Validation still reads SQL.
	done := make(chan struct{})
	close(done)
	s.realtime.rules.authority.pending = map[string]*eventAuthorityRead{
		eventAuthorityKey(ctx, ws, "source"):  {done: done, value: eventAuthority{version: start.version}},
		eventAuthorityKey(ctx, ws, "refresh"): {done: done, value: start},
	}
	authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/scope-hidden-project", map[string]string{"name": "Concurrent edit"}, ws, http.StatusOK)
	now, err := s.readEventAuthority(ctx, ws)
	if err != nil || now.epoch != start.epoch || now.version.Metadata <= start.version.Metadata {
		t.Fatal("expected unrelated edit", err)
	}
	principals, checks := 0, 0
	ctx = store.WithSQLStatementObserver(ctx, func(q string) {
		if strings.Contains(q, "FROM workspace_memberships m JOIN auth_users u") {
			principals++
		}
		if strings.Contains(q, "SUM(revision)") && strings.Contains(q, "FROM workspace_states") && inResyncFrameValidation() {
			checks++
		}
	})
	marker := domain.RealtimeEvent{Type: "workspace.resync_required", ID: "resync_admission"}
	for i := 1; i <= 2; i++ {
		frame, handled, err := s.sharedEventFrameOnce(r.WithContext(ctx), marker)
		if err != nil || !handled || !frame.Visible() || principals != 1 || checks != i {
			frame.Close()
			t.Fatalf("attempt %d: handled=%t principals=%d checks=%d err=%v", i, handled, principals, checks, err)
		}
		event, err := frame.Event()
		retained := s.realtime.budget.used.Load()
		frame.Close()
		if err != nil || event.ID != marker.ID || event.Type != marker.Type || len(event.Payload) != 0 || retained == 0 || s.realtime.budget.used.Load() != 0 {
			t.Fatal("incorrect control frame or byte accounting", err)
		}
	}
	cache := &s.realtime.rules.accesses
	if len(cache.entries) != 1 || cache.bytes <= policy.Bytes() || cache.sources[policy] != 1 {
		t.Fatal("missing principal or shared policy charge")
	}
	data := marker
	data.Payload = json.RawMessage("{}")
	replay := context.WithValue(ctx, eventDeliverySuppressKey{}, true)
	for _, tc := range []struct {
		ctx   context.Context
		event domain.RealtimeEvent
	}{{ctx, data}, {replay, marker}} {
		frame, handled, err := s.sharedEventFrameOnce(r.WithContext(tc.ctx), tc.event)
		frame.Close()
		if !handled || frame.Visible() || !errors.Is(err, store.ErrEventAccessStale) {
			t.Fatal("strict delivery borrowed marker access", err)
		}
	}
	if err := writer.RemoveMember(t.Context(), start.version.WorkspaceID, actor.ID); err != nil {
		t.Fatal(err)
	}
	frame, handled, err := s.sharedEventFrameOnce(r.WithContext(ctx), marker)
	frame.Close()
	if !handled || !errors.Is(err, errRealtimeProjectionStale) || checks != 3 || s.realtime.budget.used.Load() != 0 {
		t.Fatal("stale initial authority survived revocation", checks, err)
	}
}

func TestResyncFrameLifetime(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := newScaleFixture(t, writer)
	s := &server{store: openScaleServerTestStore(t, config), realtime: newRealtimeHub()}
	r := f.principals[4].request(f.data.Workspace.URLKey)
	r.URL.Path = "/api/realtime/events"
	r = r.WithContext(context.WithValue(r.Context(), realtimeSessionKey{}, &realtimeSession{workspaceID: f.data.Workspace.ID}))
	marker := domain.RealtimeEvent{Type: "workspace.resync_required", ID: "resync_epoch"}
	if !liveResyncMarker(r, marker) {
		t.Fatal("expected live marker")
	}
	replay := r.WithContext(context.WithValue(r.Context(), eventDeliverySuppressKey{}, true))
	if liveResyncMarker(replay, marker) {
		t.Fatal("replay needs its durable source")
	}
	for _, edit := range []func(*domain.RealtimeEvent){
		func(e *domain.RealtimeEvent) { e.Payload = json.RawMessage("{}") },
		func(e *domain.RealtimeEvent) { e.AggregateID = "record" },
		func(e *domain.RealtimeEvent) { e.ActorID = "actor" },
		func(e *domain.RealtimeEvent) { e.ClientID = "client" },
		func(e *domain.RealtimeEvent) { e.Seq = 1 },
		func(e *domain.RealtimeEvent) { e.Type = "project.updated" },
	} {
		other := marker
		edit(&other)
		if liveResyncMarker(r, other) {
			t.Fatal("expected regular event handling")
		}
	}
	frame, handled, err := s.sharedEventFrame(r, marker)
	defer frame.Close()
	if err != nil || !handled || !frame.Visible() {
		t.Fatalf("missing marker: %v", err)
	}
	canceled, cancel := context.WithCancel(r.Context())
	cancel()
	if frame.Validate(canceled) == nil {
		t.Fatal("accepted canceled validation")
	}
	if err := writer.SetTeamMembership(t.Context(), f.data.Workspace.ID, f.private, f.principals[4].user.ID, "member", false); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	if frame.WriteSSE(w, "") || w.Body.Len() != 0 {
		t.Fatal("retained marker survived a change of authority")
	}
}

func inResyncFrameValidation() bool {
	var pcs [64]uintptr
	n := runtime.Callers(2, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, ".validateEventProjection") {
			return true
		}
		if !more {
			return false
		}
	}
}
