package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestIssueSubscriberIntentAdmissionRace(t *testing.T) {
	p := newIssueUpdatePeers(t)
	join := func(name string) (*http.Client, domain.User) {
		return resourceAccessScaleJoin(t, p.scalePlatformFixture, name, idgen.New("editor-")+"@example.test", "member", "edit-private")
	}
	member, actor := join("Editor")
	_, other := join("Subscriber")
	const id = "subscriptions"
	p.seed(t, "edit-private", [2]string{id})
	var admitted, changed atomic.Bool
	body := string(mustJSON(t, map[string]any{"addedSubscriberIds": []string{actor.ID}}))
	w := p.patch(t, p.peer, member, id, body, func(query string) {
		if strings.Contains(query, "FROM workspace_states w CROSS JOIN record_journal_mode m") && strings.Contains(query, "LEFT JOIN auth_sessions s") {
			admitted.Store(true)
		} else if admitted.Load() && changed.CompareAndSwap(false, true) {
			authRequest[domain.Issue](t, p.admin, http.MethodPatch, p.host.URL+"/api/issues/"+id, map[string]any{"addedSubscriberIds": []string{other.ID}}, p.workspace, 200)
		}
	})
	var issue domain.Issue
	want := []string{p.data.Viewer.ID, other.ID, actor.ID}
	if !changed.Load() || p.refreshes.Load() != 0 || w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &issue) != nil || issue.Version != 3 || !slices.Equal(issue.SubscriberIDs, want) {
		t.Fatalf("concurrent additions status=%d version=%d subscribers=%v", w.Code, issue.Version, issue.SubscriberIDs)
	}
	var payload map[string][]string
	args, ok := p.edited.Load(id)
	if !ok || json.Unmarshal(argumentBytes(args.([]any)[3]), &payload) != nil || !reflect.DeepEqual(payload, map[string][]string{"subscriberIds": want}) {
		t.Fatalf("issue.updated payload %v", payload)
	}
}

func TestBatchSubscriberIntentAtomic(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	ids := scaleIssueBatchBulk(t, f, 5)[2:]
	viewer := f.data.Viewer
	add := map[string]any{"addedSubscriberIds": []string{viewer.ID}}
	archived := true
	f.editBaseline = func(data *domain.Bootstrap) {
		data.Webhooks = nil
		if archived {
			issue, _ := issueByID(data, ids[2])
			issue.ArchivedAt = new(time.Now().UTC())
		}
	}
	s := f.reset(t, "warm")
	send := func(input map[string]any) *httptest.ResponseRecorder {
		return f.batch(s, viewer, nil, ids, input, false)
	}
	before := f.state(t)
	if w := send(add); w.Code != 400 || !reflect.DeepEqual(before, f.state(t)) {
		t.Fatalf("archived third issue status=%d", w.Code)
	}
	archived = false
	s = f.reset(t, "warm")
	before = f.state(t)
	for _, input := range []map[string]any{
		{"subscriberIds": []string{}, "addedSubscriberIds": []string{viewer.ID}}, {"subscriberIds": nil, "clearSubscribers": true},
		{"clearSubscribers": false}, {"removedSubscriberIds": nil}, {"clearSubscribers": true, "addedSubscriberIds": []string{}},
		{"addedSubscriberIds": []string{viewer.ID}, "removedSubscriberIds": []string{viewer.ID}}, {"addedSubscriberIds": []string{" "}},
		{"addedSubscriberIds": []string{"missing"}}, {"removedSubscriberIds": []string{"missing"}}, {"addedSubscriberIds": []string{f.former.ID}},
		{"clearSubscribers": true, "clearLabels": true},
	} {
		if patch, batch := f.patch(s, viewer, nil, ids[0], input, false), send(input); patch.Code != 400 || batch.Code != 400 {
			t.Fatalf("invalid edit %v patch=%d batch=%d", input, patch.Code, batch.Code)
		}
	}
	if !reflect.DeepEqual(before, f.state(t)) {
		t.Fatal("invalid edit changed state")
	}
	check := func(input map[string]any, version int64, want ...string) {
		t.Helper()
		w := send(input)
		var rows []domain.Issue
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &rows) != nil || len(rows) != len(ids) {
			t.Fatalf("batch status %d: %.220s", w.Code, w.Body)
		}
		for i, row := range rows {
			if row.ID != ids[i] || row.Version != version || !slices.Equal(row.SubscriberIDs, want) {
				t.Fatalf("issue %s version %d subscribers %v", row.ID, row.Version, row.SubscriberIDs)
			}
		}
	}
	check(add, 2, f.principals[2].user.ID, viewer.ID)
	before = f.state(t)
	check(add, 2, f.principals[2].user.ID, viewer.ID)
	batchConflictRows(t, send(map[string]any{"clearSubscribers": true, "expectedVersion": 1}), ids...)
	if !reflect.DeepEqual(before, f.state(t)) {
		t.Fatal("repeat or stale clear changed state")
	}
	check(map[string]any{"clearSubscribers": true}, 3)
}

func TestIssueSubscriberIntentEffects(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	id := scaleIssueBatchBulk(t, f, 3)[2]
	user := f.principals[2].user.ID
	f.editBaseline = func(data *domain.Bootstrap) {
		issue, _ := issueByID(data, id)
		issue.SubscriberIDs = []string{f.data.Viewer.ID}
	}
	run := func(body map[string]any) string {
		got, started := f.run(t, "warm", func(s *server) *httptest.ResponseRecorder { return f.patch(s, f.data.Viewer, nil, id, body, false) })
		if got.Code != 200 || len(got.Webhooks) == 0 {
			t.Fatalf("status %d webhooks %d", got.Code, len(got.Webhooks))
		}
		if !scaleIssueUpdateNotifications(got)[user] {
			t.Fatal("new subscriber missing notice")
		}
		return scaleIssueUpdateNormalize(t, got, started)
	}
	want := run(map[string]any{"subscriberIds": []string{user}})
	got := run(map[string]any{"addedSubscriberIds": []string{user}, "removedSubscriberIds": []string{f.data.Viewer.ID}})
	if got != want {
		t.Fatal(policyFirstDifference(want, got))
	}
}

func TestIssueSubscriberIntentReplay(t *testing.T) { checkIssueChoiceReplay(t, true) }

func TestIssueSubscriberIntentAccess(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	id := scaleIssueBatchBulk(t, f, 3)[2]
	f.editBaseline = func(data *domain.Bootstrap) { data.Webhooks = nil }
	guest, member := f.principals[3].user.ID, f.principals[2].user.ID
	for _, test := range []struct{ actor, issue string }{
		{guest, id}, {member, f.hidden.ID},
	} {
		for _, method := range []string{http.MethodPatch, http.MethodPost} {
			status := func(update map[string]any) int {
				f.reset(t, "installed")
				path := "/api/issues/" + test.issue
				if method == http.MethodPost {
					path = "/api/issues/batch"
					update = map[string]any{"issueIds": []string{test.issue}, "update": update}
				}
				return authRequestStatus(t, f.principalClients[test.actor], method, f.host.URL+path, update, f.data.Workspace.URLKey)
			}
			full := status(map[string]any{"subscriberIds": []string{member, guest}})
			choice := status(map[string]any{"addedSubscriberIds": []string{guest}})
			if full != choice || test.issue == id && full != 200 || test.issue != id && full != 403 && full != 404 {
				t.Fatalf("%s %s replacement=%d choice=%d", method, test.issue, full, choice)
			}
		}
	}
}
