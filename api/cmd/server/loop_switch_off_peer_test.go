package main

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Loops switched off on another server start no run from an event that this
// server routes before its installed copy has the change.
func TestEventStartsNoLoopAfterLoopsSwitchedOffOnAnotherServer(t *testing.T) {
	id := idgen.New("loop-off-")
	f := newEventLoopFixture(t, false, id)
	installEventLoops(t, f)
	editEventLoops(t, f, func(data *domain.Bootstrap) {
		if data.WorkspaceSettings.FeatureFlags == nil {
			data.WorkspaceSettings.FeatureFlags = map[string]bool{}
		}
		data.WorkspaceSettings.FeatureFlags["loops"] = false
	})
	ctx := t.Context()
	if state, err := f.reader.WorkspacePeerState(ctx, f.workspace); err != nil || state.Current {
		t.Fatal("expected the serving copy to lack the change", err)
	}
	event := domain.DomainEvent{ID: idgen.New("evt_"), Type: "project.updated", AggregateID: "scope-allowed-project",
		Payload: json.RawMessage(`{}`), CreatedAt: time.Now().UTC()}
	if err := f.service.dispatchLoopTriggers(ctx, &routedEvent{workspace: f.workspace, event: event}); err != nil {
		t.Fatal(err)
	}
	events, err := f.writer.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if runs := f.runs(t, id); runs != 0 || slices.ContainsFunc(events, func(e domain.DomainEvent) bool { return e.Type == "loop.run_started" }) {
		t.Fatalf("switched-off loops started %d runs", runs)
	}
}
