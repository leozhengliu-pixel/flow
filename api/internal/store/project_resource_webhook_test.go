package store

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestPointProjectResourcePeerWebhook(t *testing.T) {
	for _, mode := range []string{"enable", "disable"} {
		t.Run(mode, func(t *testing.T) {
			f, _, workspace := coldIncrementalFixture(t)
			set := func(enabled bool) {
				t.Helper()
				if err := f.MutateWorkspace(WithColdWork(t.Context(), "resource recipient"), workspace, "webhook.updated", "recipient", nil, func(data *domain.Bootstrap) error {
					data.Webhooks = []domain.Webhook{{ID: "recipient", URL: "https://example.test/hook", Enabled: enabled}}
					data.Loops = nil
					data.IntegrationConnections = nil
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			set(mode == "disable")
			view := coldIncrementalReloadedView(t, f, workspace)
			view.chatSnapshotFlags.Store(workspace, false)
			set(mode == "enable")
			checkProjectResourcePrevious(t, f, view, workspace, mode == "enable")
		})
	}
}

func checkProjectResourcePrevious(t *testing.T, f scaleFixture, view *SQLiteStore, workspace string, expected bool) {
	t.Helper()
	const id = "ci-project-05"
	before := documentPointStoredProject(t, f, id)
	defer f.db.SetMaxOpenConns(f.db.Stats().MaxOpenConnections)
	f.db.SetMaxOpenConns(1)
	waits := f.db.Stats().WaitCount
	var trace WorkspaceReloadTrace
	ctx, cancel := context.WithTimeout(WithWorkspaceReloadTrace(ContextWithActor(t.Context(), f.data.Viewer), &trace), 5*time.Second)
	defer cancel()
	ctx = WithSQLStatementObserver(ctx, func(query string) {
		if strings.Contains(query, "SELECT DISTINCT field FROM workspace_metadata_records") || strings.Contains(query, "AND NOT (field IN") {
			t.Error("project recipient read audited the entire workspace")
		}
	})
	var events []domain.DomainEvent
	var realtime []domain.RealtimeEvent
	view.SetWebhookSink(func(_ string, e domain.DomainEvent) { events = append(events, e) })
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { realtime = append(realtime, e) })
	delta, full := residentReloadIncrementals.Load(), residentReloadFulls.Load()
	for i, typ := range []string{"project.resource_created", "project.resource_deleted"} {
		var err error
		if i == 0 {
			err = pointProjectAdd(ctx, view, workspace, id, "resource", nil)
		} else {
			err = pointProjectRemove(ctx, view, workspace, id, "resource")
		}
		if err != nil {
			t.Fatal(err)
		}
		if got := f.db.Stats().WaitCount - waits; got != 0 {
			t.Fatalf("%s waited for a second SQL connection %d times", typ, got)
		}
		if len(events) != i+1 || len(realtime) != i+1 || events[i].ID != realtime[i].ID || events[i].Type != typ || realtime[i].Type != typ {
			t.Fatalf("%s hooks=%d realtime=%d", typ, len(events), len(realtime))
		}
		if trace.DeltaAttempts != 0 || trace.FullAttempts != 0 || delta != residentReloadIncrementals.Load() || full != residentReloadFulls.Load() {
			t.Fatalf("resource triggered workspace reload: %+v", trace)
		}
		var count int
		var stored []byte
		if err := f.db.QueryRowContext(ctx, "SELECT previous_values,(SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type=? AND aggregate_id=?) FROM domain_events WHERE id=?", f.data.Workspace.ID, typ, id, events[i].ID).Scan(&stored, &count); err != nil || count != 1 {
			t.Fatalf("%s persisted=%d err=%v", typ, count, err)
		}
		after := documentPointStoredProject(t, f, id)
		var want []byte
		if expected {
			want = aggregatePreviousValues(domain.Bootstrap{Projects: []domain.Project{before}}, domain.Bootstrap{Projects: []domain.Project{after}}, id)
			if len(want) == 0 {
				t.Fatal("fixture produced no previous values")
			}
		}
		hookOK, storedOK := bytes.Equal(events[i].PreviousValues, want), bytes.Equal(stored, want)
		if !hookOK || !storedOK {
			t.Fatalf("%s previous values: hook bytes=%d equal=%t stored bytes=%d equal=%t want bytes=%d", typ, len(events[i].PreviousValues), hookOK, len(stored), storedOK, len(want))
		}
		before = after
	}
}

// Chat state lives outside the metadata revision. A peer can replace it
// while the installed metadata is still exact.
func TestPointProjectResourcePeerChat(t *testing.T) {
	for _, mode := range []string{"connected", "disconnected", "uncached"} {
		t.Run(mode, func(t *testing.T) {
			f, _, workspace := coldIncrementalFixture(t)
			if err := f.MutateWorkspace(WithColdWork(t.Context(), "chat only"), workspace, "webhook.deleted", "recipient", nil, func(data *domain.Bootstrap) error {
				data.Webhooks = nil
				data.Loops = nil
				data.IntegrationConnections = nil
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			view := coldIncrementalReloadedView(t, f, workspace)
			connection := idgen.New("project-chat-")
			t.Cleanup(func() {
				if err := f.DeleteChatIntegration(context.Background(), workspace, connection); err != nil {
					t.Error(err)
				}
			})
			connected := mode != "disconnected"
			if mode == "uncached" {
				view.forgetChatSnapshotFlag(workspace)
			} else {
				view.chatSnapshotFlags.Store(workspace, !connected)
			}
			if err := f.PutChatIntegration(t.Context(), domain.ChatIntegrationRecord{WorkspaceKey: workspace, Provider: "feishu", ConnectionID: connection, AppID: connection, TenantKey: connection, Connected: connected}); err != nil {
				t.Fatal(err)
			}
			stamp, err := readMetadataStamp(t.Context(), f.db, workspace)
			if err != nil || !view.residentPeerSourceCurrent(workspace, stamp) {
				t.Fatalf("chat changed metadata revision: %v", err)
			}
			checkProjectResourcePrevious(t, f, view, workspace, connected)
		})
	}
}

func TestPointProjectResourcePeerRecipients(t *testing.T) {
	for _, mode := range []string{"loop", "integration", "none"} {
		t.Run(mode, func(t *testing.T) {
			f, view, workspace := coldIncrementalFixture(t)
			if err := f.MutateWorkspace(WithColdWork(t.Context(), "peer recipients"), workspace, "webhook.updated", "recipient", nil, func(data *domain.Bootstrap) error {
				data.Webhooks = []domain.Webhook{{ID: "spaces", URL: "\u2000\u00a0", Enabled: true}}
				data.Loops = []domain.Loop{{ID: "scheduled", Enabled: true, Status: "published", TriggerType: "schedule"}, {ID: "draft", Enabled: true, Status: "draft", TriggerType: "event"}}
				data.IntegrationConnections = []domain.IntegrationConnection{{ID: "inactive", Provider: "feishu", Status: "disconnected"}}
				if mode == "loop" {
					data.Loops[0].TriggerType = "event"
				}
				if mode == "integration" {
					data.IntegrationConnections[0].Status = "connected"
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			checkProjectResourcePrevious(t, f, view, workspace, mode != "none")
		})
	}
}
