package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Move just the issue revision after the first authority probe. Strict
// replay starts over. A live delivery can finish the same build.
func TestIssueFrameSharesActualRevision(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := newScaleFixture(t, repo)
		ws := f.data.Workspace.URLKey
		run := func(id string, replay bool) int {
			t.Helper()
			s := &server{store: repo, realtime: newRealtimeHub()}
			r := f.principals[0].request(ws)
			r.URL.Path = "/api/realtime/events"
			event := domain.RealtimeEvent{ID: id, Type: "issue.updated", AggregateID: f.secret.ID, Payload: json.RawMessage("{}")}
			before, err := s.readEventAuthority(t.Context(), ws)
			if err != nil || before.epoch == "" {
				t.Fatal("initial authority", err)
			}
			policy, err := s.sharedEventPolicy(t.Context(), ws, before.version)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.cachedEventAccess(t.Context(), policy, before, f.principals[0].user.ID, nil); err != nil {
				t.Fatal(err)
			}
			total, versions := 0, 0
			ctx := context.WithValue(r.Context(), eventDeliverySuppressKey{}, replay)
			ctx = store.WithSQLStatementObserver(ctx, func(q string) {
				total++
				if strings.Contains(q, "SUM(revision)") && strings.Contains(q, "FROM workspace_states WHERE workspace_key=") {
					versions++
					if versions == 2 {
						authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.host.URL+"/api/issue-records/"+f.secret.ID, map[string]string{"title": id}, ws, http.StatusOK)
					}
				}
			})
			frame, _, err := s.sharedEventFrame(r.WithContext(ctx), event)
			defer frame.Close()
			if err != nil || !frame.Visible() || versions < 2 {
				t.Fatalf("version probes %d, visible %t, err %v", versions, frame.Visible(), err)
			}
			now, err := s.readEventAuthority(t.Context(), ws)
			if err != nil || now.epoch != before.epoch || now.version.Issues <= before.version.Issues {
				t.Fatalf("want an issue edit only: %v", err)
			}
			reads := 0
			hit, err := s.eventSourceForAuthority(store.WithSQLStatementObserver(t.Context(), func(string) { reads++ }), ws, event, now)
			if err != nil || reads != 0 || hit.version != now.version {
				t.Fatalf("actual revision cache hit: reads=%d err=%v", reads, err)
			}
			return total
		}
		strict, live := run("strict", true), run("live", false)
		t.Logf("strict=%d live=%d", strict, live)
		if live >= strict {
			t.Errorf("live delivery did not save a retry: strict=%d live=%d", strict, live)
		}
	}
}
