package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestProjectFramePeerAccess(t *testing.T) {
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, cfg)
	f := apiKeyScopeFixture(t, writer)
	ws := f.data.Workspace.URLKey
	_, actor := resourceAccessScaleJoin(t, f, "Live peer", idgen.New("live-peer-")+"@example.test", "member", "scope-public")
	reader := openScaleServerTestStore(t, cfg)
	s := &server{store: reader, realtime: newRealtimeHub()}
	r := scaleRequest(ws, actor)
	const id = "scope-allowed-project"
	event := domain.RealtimeEvent{ID: "peer-access", Type: "project.updated", AggregateID: id, Payload: json.RawMessage("{}")}
	ctx := t.Context()
	warm := func(viewer domain.User) {
		t.Helper()
		start, err := s.readEventAuthority(ctx, ws)
		if err != nil || start.epoch == "" {
			t.Fatal("initial authority", err)
		}
		policy, err := s.sharedEventPolicy(ctx, ws, start.version)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = s.cachedDeliveryAccess(ctx, policy, start, viewer.ID, nil, liveProjectAccess); err != nil {
			t.Fatal("warm project access", err)
		}
	}
	patch := func(project, name string) {
		t.Helper()
		got := authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/"+project, map[string]string{"name": name}, ws, http.StatusOK)
		if got.ID != project || got.Name != name {
			t.Fatal("patch failed")
		}
	}
	deliver := func(viewer domain.User, want string, n int) EventFrame {
		t.Helper()
		r := scaleRequest(ws, viewer)
		sql, bodies, checks := 0, 0, 0
		observed := store.WithSQLStatementObserver(r.Context(), func(q string) {
			sql++
			if strings.Contains(q, "JOIN record_versions v ON") {
				if strings.Contains(q, "JOIN workspace_metadata_records p ON") {
					bodies++
				} else {
					checks++
				}
			}
		})
		frame, handled, err := s.sharedEventFrame(r.WithContext(observed), event)
		t.Cleanup(frame.Close)
		if err != nil || !handled || !frame.Visible() {
			t.Fatal("project delivery", err)
		}
		got, err := frame.Event()
		var body struct{ Entity domain.Project }
		if err != nil || got.ID != event.ID || json.Unmarshal(got.Payload, &body) != nil || body.Entity.ID != id || body.Entity.Name != want {
			t.Fatal("wrong project image", err)
		}
		if bodies != n || checks < 1 || checks > 2 || sql > n+4 {
			t.Errorf("SQL=%d body=%d checks=%d, want %d body + bounded live validation", sql, bodies, checks, n)
		}
		return frame
	}
	// Both policies come from a lagging peer, at different revisions.
	patch("scope-hidden-project", "Earlier edit")
	warm(actor)
	patch("scope-hidden-project", "Another edit")
	warm(f.data.Viewer)
	patch("scope-hidden-project", "Other project")
	first := deliver(actor, "Allowed project", 1)
	deliver(f.data.Viewer, "Allowed project", 0)
	patch(id, "Updated on peer")
	if err := first.Validate(ctx); !errors.Is(err, errRealtimeProjectionStale) {
		t.Fatal("stale project accepted", err)
	}
	current := deliver(actor, "Updated on peer", 1)

	// The live proof does not satisfy a replay. Even at this head the
	// project-only grant cannot populate a general access entry.
	replay := context.WithValue(r.Context(), eventDeliverySuppressKey{}, true)
	principals := 0
	replay = store.WithSQLStatementObserver(replay, func(q string) {
		if strings.Contains(q, "FROM workspace_memberships m JOIN auth_users u") {
			principals++
		}
	})
	played, handled, err := s.sharedEventFrame(r.WithContext(replay), event)
	defer played.Close()
	if err != nil || !handled || !played.Visible() || principals != 1 {
		t.Fatal("replay did not independently resolve access", principals, err)
	}
	if err := writer.RemoveMember(ctx, f.data.Workspace.ID, actor.ID); err != nil {
		t.Fatal(err)
	}
	if err := current.Validate(ctx); !errors.Is(err, errRealtimeProjectionStale) {
		t.Fatal("revoked member retained project access", err)
	}
}
