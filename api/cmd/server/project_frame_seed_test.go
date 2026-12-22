//go:build loadtest

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestProjectFrameSeededSummary(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := apiKeyScopeFixture(t, writer)
	ws := f.data.Workspace.URLKey
	client, actor := resourceAccessScaleJoin(t, f, "Seeded project reader", idgen.New("seed-reader-")+"@example.test", "member", "scope-public")
	spec := store.SyntheticMetadata{Projects: 3, ProjectBytes: 12000, TeamIDs: []string{"scope-public"}, UserIDs: []string{actor.ID}, Relations: true}
	if err := writer.SeedSyntheticMetadata(t.Context(), ws, spec); err != nil {
		t.Fatal(err)
	}
	reader := openScaleServerTestStore(t, config)
	s := &server{store: reader, realtime: newRealtimeHub()}
	r := scaleRequest(ws, actor)
	ctx := context.WithValue(r.Context(), realtimeSessionKey{}, &realtimeSession{workspaceID: f.data.Workspace.ID})
	prior, err := s.readEventAuthority(ctx, ws)
	if err != nil || prior.epoch == "" {
		t.Fatal("authority", err)
	}
	policy, err := s.sharedEventPolicy(ctx, ws, prior.version)
	if err != nil {
		t.Fatal(err)
	}
	access, err := s.cachedEventAccess(ctx, policy, prior, actor.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	id, dep := store.SyntheticProjectID(2), store.SyntheticProjectID(1)
	const summary = "summary with linked history"
	got := authRequest[domain.Project](t, client, http.MethodPatch, f.host.URL+"/api/projects/"+id, map[string]string{"summary": summary}, ws, http.StatusOK)
	if got.ID != id || got.Summary != summary {
		t.Fatal("seed patch")
	}
	event := domain.RealtimeEvent{ID: "seeded-update", Type: "project.updated", AggregateID: id, Payload: json.RawMessage("{}")}
	check := func(t *testing.T, frame EventFrame, err error) {
		t.Helper()
		defer frame.Close()
		if err != nil || !frame.Visible() {
			t.Fatal("projection", err)
		}
		e, err := frame.Event()
		var body struct{ Entity domain.Project }
		if err != nil || e.Type != event.Type || json.Unmarshal(e.Payload, &body) != nil || body.Entity.ID != id || body.Entity.Summary != summary || len(body.Entity.DependencyIDs) != 1 || body.Entity.DependencyIDs[0] != dep {
			t.Fatalf("wrong frame kind=%s err=%v", e.Type, err)
		}
		if len(got.ProgressHistory) != 30 || !reflect.DeepEqual(body.Entity.ProgressHistory, got.ProgressHistory) || !reflect.DeepEqual(body.Entity.ScopeHistory, got.ScopeHistory) || !reflect.DeepEqual(body.Entity.IssueCountHistory, got.IssueCountHistory) {
			t.Error("project history changed")
		}
		if err := frame.Validate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("delayed", func(t *testing.T) {
		src, err := s.eventSourceForDelivery(ctx, ws, event, prior, policy)
		if err != nil {
			t.Fatal(err)
		}
		frame, err := ProjectEvent(ctx, src, access)
		check(t, frame, err)
	})
	t.Run("current", func(t *testing.T) {
		frame, handled, err := s.sharedEventFrame(r.WithContext(ctx), event)
		if !handled {
			t.Fatal("unhandled")
		}
		check(t, frame, err)
	})
}
