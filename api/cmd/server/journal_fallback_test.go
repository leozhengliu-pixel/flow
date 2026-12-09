package main

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestScaleJournalGapPreservesLiveRevocation(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	writer, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	f := newScaleFixture(t, writer)
	reader, err := store.OpenDatabase(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	workspace, id := f.data.Workspace.URLKey, f.data.Workspace.ID
	peer := &server{store: reader, realtime: newRealtimeHub()}
	request := f.principals[4].request(workspace)
	for range 2 {
		_, stop := peer.realtime.subscribe(workspace)
		t.Cleanup(stop)
	}
	event := domain.RealtimeEvent{ID: "p12-journal-gap", Type: "issue.updated", AggregateID: f.secret.ID, Payload: json.RawMessage(`{}`)}
	delivered := httptest.NewRecorder()
	if !peer.writeProjectedRealtime(delivered, request, event) || !strings.Contains(delivered.Body.String(), f.secret.ID) {
		t.Fatal("authorized delivery did not contain the private issue")
	}
	access, err := peer.resolveSyncAccess(request)
	if err != nil {
		t.Fatal(err)
	}
	after, err := reader.RecordJournalHead(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.SetTeamMembership(t.Context(), id, f.private, f.principals[4].user.ID, "member", false); err != nil {
		t.Fatal(err)
	}
	if count, err := writer.ScheduleRecordJournalResync(t.Context(), workspace); err != nil || count != 1 {
		t.Fatalf("schedule journal repair: count=%d err=%v", count, err)
	}
	page, err := reader.ReadCommittedChanges(t.Context(), id, after, 100, 4096)
	if !errors.Is(err, store.ErrRecordJournalCoverage) || !page.ResyncRequired || page.Next != after || len(page.Transactions) != 0 || page.AuthzEpoch == access.AuthzEpoch {
		t.Fatalf("uncovered replay: %+v, %v", page, err)
	}
	queued := httptest.NewRecorder()
	peer.writeProjectedRealtime(queued, request, event)
	if queued.Body.Len() != 0 {
		t.Fatal("private event replayed after revocation")
	}
}
