package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// The change is already committed when the notification arrives. The reader
// and writer see the same SQL head, but only one has installed the new name.
func TestProjectFramePeerImage(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := apiKeyScopeFixture(t, writer)
	reader := openScaleServerTestStore(t, config)
	ws := f.data.Workspace.URLKey
	const id = "scope-allowed-project"
	const name = "Installed on one replica only"
	before, err := reader.WorkspacePeerState(t.Context(), ws)
	if err != nil || !before.Current {
		t.Fatalf("initial peer state: %v", err)
	}
	got := authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/"+id, map[string]string{"name": name}, ws, http.StatusOK)
	if got.ID != id || got.Name != name {
		t.Fatal("rename failed")
	}
	lag, err := reader.WorkspacePeerState(t.Context(), ws)
	if err != nil || lag.Current || lag.MetadataRevision <= before.MetadataRevision {
		t.Fatalf("missing peer lag: %v", err)
	}
	key := store.RecordKey{Kind: "projects", ID: id}
	v, deleted, err := reader.RecordVersion(t.Context(), ws, key)
	if err != nil || deleted || v == "" {
		t.Fatalf("missing version: %v", err)
	}
	srv := &server{store: reader, realtime: newRealtimeHub()}
	authority, err := srv.readEventAuthority(t.Context(), ws)
	if err != nil || authority.epoch == "" {
		t.Fatalf("initial authority: %v", err)
	}
	event := domain.RealtimeEvent{ID: "live-peer-image", Type: "project.updated", AggregateID: id, Payload: json.RawMessage("{}")}
	check := func(t *testing.T, s *server, wantReads int) {
		t.Helper()
		r := scaleRequest(ws, f.data.Viewer)
		if s.negotiatedSummaryRequest(r) {
			t.Fatal("expected ordinary stream")
		}
		bodyReads := 0
		r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(q string) {
			if strings.Contains(q, "JOIN workspace_metadata_records p ON") && strings.Contains(q, "JOIN record_versions v ON") {
				bodyReads++
			}
		}))
		frame, handled, err := s.sharedEventFrame(r, event)
		defer frame.Close()
		if !handled {
			t.Fatal("ordinary frame not handled")
		}
		if err != nil {
			t.Fatalf("project frame: %v", err)
		}
		sent, err := frame.Event()
		if err != nil || !frame.Visible() {
			t.Fatalf("invisible project frame: %v", err)
		}
		if sent.Type == "workspace.resync_required" {
			t.Fatal("canonical rename should not need a resync")
		}
		var body struct {
			Entity domain.Project `json:"entity"`
		}
		if sent.Type != event.Type || sent.ID != event.ID || sent.AggregateID != id || json.Unmarshal(sent.Payload, &body) != nil || body.Entity.ID != id {
			t.Fatal("project event shape changed")
		}
		if bodyReads != wantReads {
			t.Fatalf("canonical reads=%d want=%d", bodyReads, wantReads)
		}
		if body.Entity.Name != name {
			t.Errorf("outdated project image: got %q want %q", body.Entity.Name, name)
		}
	}
	// Live SQL snapshot delivery always reads the canonical SQL row on cache
	// miss, independent of whether the installed image has caught up.
	t.Run("writer", func(t *testing.T) {
		check(t, &server{store: writer, realtime: newRealtimeHub()}, 1)
	})
	t.Run("lagging", func(t *testing.T) { check(t, srv, 1) })
	if err := reader.ReloadWorkspace(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	after, err := reader.WorkspacePeerState(t.Context(), ws)
	if err != nil || !after.Current || after.MetadataRevision != lag.MetadataRevision {
		t.Fatalf("peer failed to catch up: %v", err)
	}
	t.Run("same-event-after-install", func(t *testing.T) { check(t, srv, 0) })
	t.Run("fresh-cache-control", func(t *testing.T) { check(t, &server{store: reader, realtime: newRealtimeHub()}, 1) })
	end, err := srv.readEventAuthority(t.Context(), ws)
	if err != nil || end.epoch != authority.epoch || end.version != authority.version {
		t.Fatalf("authority changed: %v", err)
	}
	last, gone, err := reader.RecordVersion(t.Context(), ws, key)
	if err != nil || gone || last != v {
		t.Fatalf("project changed: %v", err)
	}
}
