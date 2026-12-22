package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// SQL can be perfectly stable while the local project image still predates
// the change. A replay must never certify that image with the new version.
func TestSummaryPeerProjectionGap(t *testing.T) {
	t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer := openScaleServerTestStore(t, config)
	f := apiKeyScopeFixture(t, writer)
	ws, id := f.data.Workspace.URLKey, f.data.Workspace.ID
	reader := openScaleServerTestStore(t, config)
	before, err := reader.WorkspacePeerState(t.Context(), ws)
	if err != nil || !before.Current {
		t.Fatalf("reader not current at start: %v", err)
	}
	head, err := reader.RecordJournalHead(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	cursor, err := strconv.ParseInt(head, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	const project = "scope-allowed-project"
	const name = "Renamed on writer"
	got := authRequest[domain.Project](t, f.admin, http.MethodPatch, f.host.URL+"/api/projects/"+project, map[string]string{"name": name}, ws, http.StatusOK)
	if got.ID != project || got.Name != name {
		t.Fatal("project rename did not commit")
	}
	after, err := reader.WorkspacePeerState(t.Context(), ws)
	if err != nil || after.Current || after.MetadataRevision <= before.MetadataRevision {
		t.Fatalf("rename did not leave a lagging reader: %v", err)
	}
	version, deleted, err := reader.RecordVersion(t.Context(), ws, store.RecordKey{Kind: "projects", ID: project})
	if err != nil || deleted || version == "" {
		t.Fatalf("missing committed project version: %v", err)
	}
	// A current replica must actually project this row. On a lagging replica
	// an explicit invalidation or resync is also a safe answer.
	var lagging *server
	for _, tc := range []struct {
		label string
		repo  *store.SQLiteStore
		lag   bool
	}{
		{"current", writer, false},
		{"lagging", reader, true},
		{"caught-up", reader, false},
	} {
		t.Run(tc.label, func(t *testing.T) {
			s := &server{store: tc.repo, realtime: newRealtimeHub()}
			if tc.lag {
				lagging = s
			} else if tc.repo == reader {
				if err := reader.ReloadWorkspace(t.Context(), ws); err != nil {
					t.Fatal(err)
				}
				s = lagging
			}
			r := scaleRequest(ws, f.data.Viewer)
			r.Header.Set("X-Flow-Sync", "summary")
			r = s.attachSyncStream(r, id, cursor)
			if !s.negotiatedSummaryRequest(r) {
				t.Fatal("summary journal unavailable")
			}
			w := httptest.NewRecorder()
			next, ok := s.replayChanges(w, r, id, cursor, w)
			if !ok {
				t.Fatal("replay failed")
			}
			var projected, invalidated, resync bool
			for line := range strings.SplitSeq(w.Body.String(), "\n") {
				raw, data := strings.CutPrefix(line, "data: ")
				if !data {
					continue
				}
				var event domain.RealtimeEvent
				if err := json.Unmarshal([]byte(raw), &event); err != nil {
					t.Fatal(err)
				}
				if event.Type == "workspace.resync_required" {
					resync = true
					continue
				}
				if event.Type != "sync.delta" {
					t.Fatalf("unexpected replay frame %q", event.Type)
				}
				var payload struct {
					Tx syncV2Transaction `json:"transaction"`
				}
				if err := json.Unmarshal(event.Payload, &payload); err != nil {
					t.Fatal(err)
				}
				tx := payload.Tx
				invalidated = invalidated || slices.Contains(tx.Invalidations, "projects") || slices.Contains(tx.Invalidations, "*")
				for _, upsert := range tx.Upserts {
					if upsert.Key.Kind != "projects" || upsert.Key.ID != project {
						continue
					}
					var item domain.Project
					if err := json.Unmarshal(upsert.Data, &item); err != nil {
						t.Fatal(err)
					}
					if upsert.Version != version || item.ID != project || item.Name != name {
						t.Fatalf("replayed %s version %q name %q, want %s version %q name %q", item.ID, upsert.Version, item.Name, project, version, name)
					}
					projected = true
				}
			}
			if !projected && !(tc.lag && (invalidated || resync)) || !resync && next <= cursor {
				t.Fatalf("rename lost: cursor %d -> %d projected=%t invalidated=%t resync=%t", cursor, next, projected, invalidated, resync)
			}
		})
	}
}
