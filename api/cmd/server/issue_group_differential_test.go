package main

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// Compare the response, events and persisted rows on warm and reloaded stores.
// A refusal must also leave the preimage intact on each store independently.
func checkIssueGroupRefusal(t *testing.T, f scaleIssueUpdateFixture, want int, call func(*server) *httptest.ResponseRecorder) {
	t.Helper()
	f.differential(t, t.Name(), func(s *server) *httptest.ResponseRecorder {
		before := f.state(t)
		w := call(s)
		if w.Code != want || !reflect.DeepEqual(before, f.state(t)) {
			t.Fatalf("expected HTTP %d and unchanged rows, got HTTP %d", want, w.Code)
		}
		return w
	})
}

func TestBulkStatusReadDifferential(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	ids := scaleIssueBatchBulk(t, f, 12)[2:]
	f.editBaseline = func(d *domain.Bootstrap) {
		for i := range d.Issues {
			row := &d.Issues[i]
			row.SubscriberIDs = nil
			if row.ID == ids[2] || row.ID == ids[3] {
				row.ParentID = &ids[0]
			}
			if row.ID == ids[0] {
				row.SubIssueIDs = []string{ids[2], ids[3]}
			}
		}
	}
	update := map[string]any{"stateId": "state_todo"}
	member := f.principals[2].user
	for _, id := range []string{f.hidden.ID, "missing-status-row"} {
		body := map[string]any{"issueIds": []string{ids[0], id}, "update": update}
		before := f.state(t)
		status := authRequestStatus(t, f.principalClients[member.ID], http.MethodPost, f.host.URL+"/api/issue-records/batch", body, f.data.Workspace.URLKey)
		if status != http.StatusForbidden || !reflect.DeepEqual(before, f.state(t)) {
			t.Fatalf("mixed selection HTTP %d", status)
		}
	}
	versions := map[string]int64{}
	for _, id := range ids {
		versions[id] = 1
	}
	versions[ids[4]] = 99
	checkIssueGroupRefusal(t, f, http.StatusConflict, func(s *server) *httptest.ResponseRecorder {
		w := f.batchRequest(t.Context(), s, member, nil, ids, update, versions, false)
		batchConflictRows(t, w, ids[4])
		return w
	})
	checkIssueGroupRefusal(t, f, http.StatusRequestTimeout, func(s *server) *httptest.ResponseRecorder {
		return f.batch(s, member, nil, ids, update, true)
	})
	f.differential(t, "status with siblings", func(s *server) *httptest.ResponseRecorder {
		trace := &issueGroupTrace{counts: map[string]int{}}
		ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), trace.observe)
		w := f.batchRequest(ctx, s, member, nil, ids, update, nil, false)
		if w.Code != http.StatusOK || trace.counts["recheck"] != 1 {
			t.Fatalf("status HTTP %d, want one family recheck, got %v", w.Code, trace.counts)
		}
		return w
	})
}
