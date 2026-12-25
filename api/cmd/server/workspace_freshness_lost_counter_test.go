package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"

	"github.com/alicebob/miniredis/v2"
)

// Even when the Redis workspace-version counter loses an increment, resets,
// or is unreachable, a second server must ask SQL before serving an installed
// workspace copy after a finished write.
func TestPeerReadDoesNotTrustRedisCounterAlone(t *testing.T) {
	if err := os.Unsetenv("FLOW_RECORD_PEER_SYNC"); err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"lost-increment", "redis-flushed", "redis-down", "legacy-event-lost-increment"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("FLOW_RECORD_PEER_SYNC", "off")
			config := platformDatabaseFixtureScaleDatabaseConfig(t)
			writerRepo := openScaleServerTestStore(t, config)
			f := apiKeyScopeFixture(t, writerRepo)
			ws := f.data.Workspace.URLKey

			redis := miniredis.RunT(t)
			prefix := idgen.New("fresh-counter-")
			writerCoord, err := coordination.Open(t.Context(), coordination.Config{
				Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: prefix, ConnectTimeout: time.Second,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = writerCoord.Close() })
			readerCoord, err := coordination.Open(t.Context(), coordination.Config{
				Mode: "standalone", Addrs: []string{redis.Addr()}, Prefix: prefix, ConnectTimeout: time.Second,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = readerCoord.Close() })

			writer := &server{store: writerRepo, coordinator: writerCoord, uploadPath: t.TempDir()}
			writer.coordinationStarted.Store(true)
			writerHandler := newTestHandler(t, writer)
			if err := writer.stopDeliveryScheduler(t.Context()); err != nil {
				t.Fatal(err)
			}

			readerRepo := openScaleServerTestStore(t, config)
			reader := &server{store: readerRepo, coordinator: readerCoord, uploadPath: t.TempDir()}
			reader.coordinationStarted.Store(true)
			readerHandler := newTestHandler(t, reader)
			if err := reader.stopDeliveryScheduler(t.Context()); err != nil {
				t.Fatal(err)
			}

			patchPreferences := func(message string) {
				t.Helper()
				body, _ := json.Marshal(map[string]any{"welcomeMessage": message})
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, f.host.URL+"/api/workspace/preferences", strings.NewReader(string(body)))
				req.Header.Set("X-Workspace-Key", ws)
				req.Header.Set("Content-Type", "application/json")
				for _, cookie := range f.admin.Jar.Cookies(req.URL) {
					req.AddCookie(cookie)
				}
				w := httptest.NewRecorder()
				writerHandler.ServeHTTP(w, req)
				var got domain.WorkspaceSettings
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.WelcomeMessage != message {
					t.Fatalf("PATCH preferences %s status=%d body=%s", message, w.Code, w.Body.String())
				}
			}
			readPreferences := func() domain.WorkspaceSettings {
				t.Helper()
				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, f.host.URL+"/api/workspace/preferences", nil)
				req.Header.Set("X-Workspace-Key", ws)
				for _, cookie := range f.admin.Jar.Cookies(req.URL) {
					req.AddCookie(cookie)
				}
				w := httptest.NewRecorder()
				readerHandler.ServeHTTP(w, req)
				var got domain.WorkspaceSettings
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil {
					t.Fatalf("GET preferences status=%d body=%s", w.Code, w.Body.String())
				}
				return got
			}

			// First write synchronizes both servers to Redis version 1.
			patchPreferences("Initial synced welcome")
			if got := readPreferences(); got.WelcomeMessage != "Initial synced welcome" {
				t.Fatalf("initial sync read %q, want Initial synced welcome", got.WelcomeMessage)
			}
			if got := reader.workspaceVersions.current(ws); got != 1 {
				t.Fatalf("reader applied version = %d, want 1", got)
			}

			const updatedMessage = "Committed after counter loss"
			var captured domain.RealtimeEvent
			switch scenario {
			case "lost-increment":
				// Redis INCR fails during bumpWorkspaceVersion, then Redis recovers.
				writerRepo.SetRealtimeSink(func(workspace string, event domain.RealtimeEvent) {
					redis.SetError("ERR transient incr failure")
					writer.publishRealtime(workspace, event)
					redis.SetError("")
				})
				patchPreferences(updatedMessage)
				if shared, err := reader.sharedWorkspaceVersion(t.Context(), ws); err != nil || shared != 1 {
					t.Fatalf("expected counter stuck at 1 after failed INCR, got %d err=%v", shared, err)
				}
			case "redis-flushed":
				patchPreferences(updatedMessage)
				redis.FlushAll()
			case "redis-down":
				patchPreferences(updatedMessage)
				redis.Close()
			case "legacy-event-lost-increment":
				writerRepo.SetRealtimeSink(func(workspace string, event domain.RealtimeEvent) {
					if event.Type == "workspace_preferences.updated" {
						captured = event
					}
					redis.SetError("ERR transient incr failure")
					writer.publishRealtime(workspace, event)
					redis.SetError("")
				})
				patchPreferences(updatedMessage)
				if captured.ID == "" {
					t.Fatal("did not capture committed event")
				}
				reader.remoteEvents.push(ws, captured, false, func(string) {})
				reader.applyLegacyRemoteEvents(ws)
			}

			if state, err := readerRepo.WorkspacePeerState(t.Context(), ws); scenario == "legacy-event-lost-increment" && (err != nil || !state.Current) {
				t.Fatalf("legacy event with lost increment did not reload stale copy: current=%t err=%v", state.Current, err)
			}
			if got := readPreferences(); got.WelcomeMessage != updatedMessage {
				t.Fatalf("%s: second server answered from older copy: got %q, want %q", scenario, got.WelcomeMessage, updatedMessage)
			}
		})
	}
}
