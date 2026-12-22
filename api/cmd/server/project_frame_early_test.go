package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestProjectFrameBeforeBuild(t *testing.T) {
	repo := openScaleServerTestStore(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	f := apiKeyScopeFixture(t, repo)
	ws := f.data.Workspace.URLKey
	_, member := resourceAccessScaleJoin(t, f, "Builder", idgen.New("builder-")+"@example.test", "member", "scope-public")
	srv := &server{store: repo, realtime: newRealtimeHub()}
	ctx := t.Context()
	a, err := srv.readEventAuthority(ctx, ws)
	if err != nil || a.epoch == "" {
		t.Fatalf("missing authority: %v", err)
	}
	policy, err := srv.sharedEventPolicy(ctx, ws, a.version)
	if err != nil {
		t.Fatal(err)
	}
	access, err := srv.cachedEventAccess(ctx, policy, a, member.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	const p = "scope-allowed-project"
	event := domain.RealtimeEvent{ID: "before-build", Type: "project.updated", AggregateID: p, Payload: json.RawMessage("{}")}
	r := scaleRequest(ws, member)
	replay := r.WithContext(context.WithValue(r.Context(), eventDeliverySuppressKey{}, true))
	if !ordinaryProjectDelivery(r, event, false) || ordinaryProjectDelivery(r, event, true) || ordinaryProjectDelivery(httptest.NewRequest("GET", "/api/sync", nil), event, false) {
		t.Fatal("project proof selected for an incompatible request")
	}
	rename := func(id, name string) {
		t.Helper()
		got := authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/"+id, map[string]string{"name": name}, ws, http.StatusOK)
		if got.ID != id || got.Name != name {
			t.Fatal("rename failed")
		}
	}
	rename("scope-hidden-project", "Other project at build")
	now, err := srv.readEventAuthority(ctx, ws)
	if err != nil || a.epoch != now.epoch || a.version.WorkspaceID != now.version.WorkspaceID || now.version.Metadata <= a.version.Metadata {
		t.Fatalf("expected non-policy change: %v", err)
	}
	if _, err := srv.eventSourceForAuthority(ctx, ws, event, a); !errors.Is(err, errRealtimeProjectionStale) {
		t.Fatalf("old replay accepted: %v", err)
	}
	source, err := srv.eventSourceForDelivery(ctx, ws, event, a, policy)
	if err != nil {
		t.Fatalf("unrelated commit before project source build: %v", err)
	}
	if _, err := srv.eventSourceForDelivery(replay.Context(), ws, event, a, policy); !errors.Is(err, errRealtimeProjectionStale) {
		t.Fatalf("live source served during durable replay: %v", err)
	}
	frame, err := ProjectEvent(ctx, source, access)
	defer frame.Close()
	if err != nil || !frame.Visible() {
		t.Fatalf("missing frame: %v", err)
	}
	if err := frame.Validate(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := frame.Event()
	if err != nil || got.AggregateID != p || !strings.Contains(string(got.Payload), "Allowed project") {
		t.Fatalf("incorrect frame: %v", err)
	}
	rename(p, "Newer target")
	if err := frame.Validate(ctx); err == nil {
		t.Fatal("stale frame remained valid after target change")
	}

	if _, err := srv.eventSourceForAuthority(ctx, ws, event, a); !errors.Is(err, errRealtimeProjectionStale) {
		t.Fatalf("live source leaked into replay: %v", err)
	}
	// A second delivery at the same authority must not alias the earlier
	// projected value when the project itself changed before the build.
	event.ID = "second-before-build"
	next, err := srv.eventSourceForDelivery(ctx, ws, event, a, policy)
	if err != nil {
		t.Fatal(err)
	}
	updated, err := ProjectEvent(ctx, next, access)
	defer updated.Close()
	if err != nil || !updated.Visible() {
		t.Fatal("new frame missing", err)
	}
	if err := updated.Validate(ctx); err != nil {
		t.Fatal(err)
	}
	got, err = updated.Event()
	if err != nil || got.ID != event.ID || !strings.Contains(string(got.Payload), "Newer target") {
		t.Fatalf("wrong project version: %s %v", got.Payload, err)
	}
	if err := repo.RemoveMember(ctx, f.data.Workspace.ID, member.ID); err != nil {
		t.Fatal(err)
	}
	if err := updated.Validate(ctx); !errors.Is(err, errRealtimeProjectionStale) {
		t.Fatal("removed member retained project access", err)
	}
	w := httptest.NewRecorder()
	if updated.WriteSSE(w, "") || w.Body.Len() != 0 {
		t.Fatal("wrote project after removal")
	}
	event.ID = "after-remove"
	if _, err := srv.eventSourceForDelivery(ctx, ws, event, a, policy); !errors.Is(err, errRealtimeProjectionStale) {
		t.Fatal("stale policy accepted after removal", err)
	}
}

func TestProjectFrameReplayLag(t *testing.T) {
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, cfg)
	f := apiKeyScopeFixture(t, writer)
	reader := openScaleServerTestStore(t, cfg)
	ws := f.data.Workspace.URLKey
	const id = "scope-allowed-project"
	const name = "Current during replay"
	item := authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/"+id, map[string]string{"name": name}, ws, http.StatusOK)
	if item.Name != name {
		t.Fatal("failed to rename project")
	}
	if state, err := reader.WorkspacePeerState(t.Context(), ws); err != nil || state.Current {
		t.Fatal("reader must still be behind", err)
	}
	srv := &server{store: reader, realtime: newRealtimeHub()}
	r := scaleRequest(ws, f.data.Viewer)
	replay := r.WithContext(context.WithValue(r.Context(), eventDeliverySuppressKey{}, true))
	event := domain.RealtimeEvent{ID: "lagging-replay", Type: "project.updated", AggregateID: id, Payload: json.RawMessage("{}")}
	for _, req := range []*http.Request{replay, r, replay} {
		frame, handled, err := srv.sharedEventFrame(req, event)
		defer frame.Close()
		if err != nil || !handled || !frame.Visible() {
			t.Fatalf("project frame missing: %v", err)
		}
		got, err := frame.Event()
		if err != nil || got.ID != event.ID || !strings.Contains(string(got.Payload), name) {
			t.Fatal("lagging replica returned stale project during replay", err)
		}
	}
}
