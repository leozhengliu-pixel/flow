package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestAgentSessionReadPointEvent(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, workspace, viewer := t.Context(), f.data.Workspace.URLKey, f.data.Viewer
	at := time.Date(2026, 11, 10, 6, 0, 0, 0, time.UTC)
	session := domain.AgentSession{
		ID: "agent_session_owned", SlugID: "owned", UserID: viewer.ID, CreatedAt: at, UpdatedAt: at, LastReadAt: &at,
		Messages: []domain.AgentMessage{{ID: "agent_message_one", Role: "user", Content: "<hello>", CreatedAt: at}},
	}
	if err := f.MutateWorkspace(WithColdWork(ctx, "read fixture"), workspace, "test.seed", "", nil, func(data *domain.Bootstrap) error {
		data.AgentSessions = []domain.AgentSession{{ID: "agent_session_foreign", UserID: "other"}, session}
		data.Webhooks = []domain.Webhook{{ID: "webhook_test", Enabled: true, URL: "https://example.test/"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	scaleCompleteWorkspaceCatalog(t, f, workspace)
	f.db.boundedCatalog.Store(true)
	t.Cleanup(func() { f.db.boundedCatalog.Store(false) })
	view := coldIncrementalReloadedView(t, f, workspace)
	output := &ResourceRead{store: view}
	defer output.Close()
	ctx = output.metadataOutputContext(ContextWithActor(ctx, viewer))
	var events []domain.RealtimeEvent
	var previous json.RawMessage
	view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		event.Payload = bytes.Clone(event.Payload)
		events = append(events, event)
	})
	view.SetWebhookSink(func(_ string, event domain.DomainEvent) { previous = bytes.Clone(event.PreviousValues) })
	mark := at.Add(time.Hour)
	read := func(data *domain.Bootstrap) error {
		if len(data.AgentSessions) == 0 {
			return ErrAuthForbidden
		}
		if len(data.AgentSessions) != 1 || data.AgentSessions[0].ID != session.ID || !data.AgentSessions[0].UpdatedAt.Equal(at) {
			t.Fatal("unexpected session selected")
		}
		data.AgentSessions[0].LastReadAt = &mark
		return nil
	}
	if err := view.MarkAgentSessionRead(ctx, workspace, "agent_session_foreign", read); !errors.Is(err, ErrAuthForbidden) || len(events) != 0 {
		t.Fatal("foreign session read", err)
	}
	if err := view.MarkAgentSessionRead(ctx, workspace, session.ID, read); err != nil {
		t.Fatal(err)
	}
	installedReplyFrame(t, view, workspace, func(frame metadataLogicalNode) {
		layout := frame.sessionLayout()
		if layout == nil || layout.ids[session.ID] != 1 {
			t.Fatal("read marker dropped session layout")
		}
	})
	session.LastReadAt = &mark
	want := enrichRealtimePayload(json.RawMessage("null"), realtimeJSONValue(session), "agent.session_read")
	if len(events) != 1 || events[0].Type != "agent.session_read" || events[0].AggregateID != session.ID || events[0].ActorID != viewer.ID || !bytes.Equal(events[0].Payload, want) || string(previous) != `{"lastReadAt":"2026-11-10T06:00:00Z"}` {
		t.Fatalf("unexpected read publication: events=%d previous=%s", len(events), previous)
	}
	stored := coldIncrementalAssertExact(t, f, view, workspace, "read marker").AgentSessions
	if len(stored) != 2 || stored[0].LastReadAt != nil || stored[1].LastReadAt == nil || !stored[1].LastReadAt.Equal(mark) || !stored[1].UpdatedAt.Equal(at) {
		t.Fatal("read marker changed the wrong session or its update time")
	}
}
