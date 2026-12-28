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
	run := func(body map[string]any) (string, map[string]bool) {
		got, started := f.run(t, "warm", func(s *server) *httptest.ResponseRecorder { return f.patch(s, f.data.Viewer, nil, id, body, false) })
		if got.Code != 200 || len(got.Webhooks) == 0 {
			t.Fatalf("status %d webhooks %d", got.Code, len(got.Webhooks))
		}
		return scaleIssueUpdateNormalize(t, got, started), scaleIssueUpdateNotifications(got)
	}
	want, fullNotices := run(map[string]any{"subscriberIds": []string{user}})
	got, choiceNotices := run(map[string]any{"addedSubscriberIds": []string{user}, "removedSubscriberIds": []string{f.data.Viewer.ID}})
	if !reflect.DeepEqual(fullNotices, choiceNotices) {
		t.Fatalf("notification recipients replacement=%v choice=%v", fullNotices, choiceNotices)
	}
	if got != want {
		t.Fatal(policyFirstDifference(want, got))
	}
}

func TestIssueSubscriberIntentReplay(t *testing.T) { checkIssueChoiceReplay(t, true) }

func TestIssueSubscriberIntentAccess(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	id := scaleIssueBatchBulk(t, f, 3)[2]
	guest, member := f.principals[3].user.ID, f.principals[2].user.ID
	privateMember, privateAdmin := f.principals[4].user.ID, f.principals[1].user.ID
	f.editBaseline = func(data *domain.Bootstrap) {
		data.Webhooks = nil
		issue, _ := issueByID(data, f.hidden.ID)
		issue.SubscriberIDs = []string{privateAdmin}
	}
	for _, test := range []struct {
		name, actor, issue, target string
		want                       int
	}{
		{"guest self", guest, id, guest, 200},
		{"guest adding private team member", guest, id, privateMember, 200},
		{"member adding guest", member, id, guest, 200},
		{"private team admin adding guest", privateAdmin, f.hidden.ID, guest, 200},
		{"private team outsider", member, f.hidden.ID, guest, 403},
		{"private issue viewer", guest, f.hidden.ID, guest, 403},
		{"guest adding suspended member", guest, id, f.former.ID, 400},
		{"member adding suspended member", member, id, f.former.ID, 400},
	} {
		kept := member
		if test.issue == f.hidden.ID {
			kept = privateAdmin
		}
		wantIDs := []string{kept, test.target}
		for _, method := range []string{http.MethodPatch, http.MethodPost} {
			status := func(update map[string]any) int {
				f.reset(t, "installed")
				path := "/api/issues/" + test.issue
				if method == http.MethodPost {
					path = "/api/issues/batch"
					update = map[string]any{"issueIds": []string{test.issue}, "update": update}
				}
				code := authRequestStatus(t, f.principalClients[test.actor], method, f.host.URL+path, update, f.data.Workspace.URLKey)
				if code == 200 {
					issue, err := f.repository.IssueRecord(t.Context(), f.data.Workspace.URLKey, test.issue)
					if err != nil || !slices.Equal(issue.SubscriberIDs, wantIDs) {
						t.Fatalf("%s %s subscribers=%v err=%v", method, test.name, issue.SubscriberIDs, err)
					}
				}
				return code
			}
			full := status(map[string]any{"subscriberIds": wantIDs})
			choice := status(map[string]any{"addedSubscriberIds": []string{test.target}})
			if full != choice || full != test.want && !(test.want == 403 && full == 404) {
				t.Fatalf("%s %s replacement=%d choice=%d", method, test.name, full, choice)
			}
		}
	}
}
