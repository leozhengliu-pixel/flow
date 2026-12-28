package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func checkIntentIssue(t *testing.T, w *httptest.ResponseRecorder, version int64, labels ...string) domain.Issue {
	t.Helper()
	var issue domain.Issue
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &issue) != nil || issue.Version != version || !sameStringSet(issueLabelIDs(issue.Labels), labels) {
		t.Fatalf("status %d, want version %d with %v: %.300s", w.Code, version, labels, w.Body.String())
	}
	return issue
}

// A supported choice must reach the writer. Neither endpoint may accept a partial or ambiguous edit.
func TestIssueLabelIntentValidation(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	ids := scaleIssueBatchBulk(t, f, 3)[2:]
	f.editBaseline = func(data *domain.Bootstrap) { data.Webhooks = nil }
	s := f.reset(t, "warm")
	const id = "triage-l-public"
	add := []string{id}
	checkIntentIssue(t, f.patch(s, f.data.Viewer, nil, ids[0], map[string]any{"addedLabelIds": add}, false), 2, id)
	before := f.state(t)
	for _, input := range []map[string]any{
		{"addedLabelIds": nil}, {"removedLabelIds": nil}, {"clearLabels": nil}, {"clearLabels": false},
		{"addedLabelIds": []any{nil}}, {"removedLabelIds": []string{" "}}, {"addedLabelIds": []string{id, id}}, {"removedLabelIds": []string{id, id}},
		{"addedLabelIds": add, "removedLabelIds": add}, {"clearLabels": true, "removedLabelIds": []string{}}, {"clearLabels": true, "addedLabelIds": add},
		{"addedLabelIds": add, "labelIds": []string{}}, {"labelIds": nil, "clearLabels": true}, {"title": "Change", "addedLabelIds": add},
		{"priority": nil, "removedLabelIds": add}, {"clearLabels": true, "expectedVersion": nil}, {"clearLabels": true, "unknown": 1},
	} {
		if w := f.patch(s, f.data.Viewer, nil, ids[0], input, false); w.Code != 400 {
			t.Errorf("patch %v status=%d", input, w.Code)
		}
		if w := f.batch(s, f.data.Viewer, nil, ids, input, false); w.Code != 400 {
			t.Errorf("batch %v status=%d", input, w.Code)
		}
	}
	body := map[string]any{"issueIds": ids, "update": map[string]any{"clearLabels": true}, "labelIdsByIssue": map[string][]string{ids[0]: {}}}
	if code := authRequestStatus(t, f.admin, http.MethodPost, f.host.URL+"/api/issues/batch", body, f.data.Workspace.URLKey); code != 400 {
		t.Errorf("mixed batch status=%d", code)
	}
	for _, raw := range []string{`{"update":{"title":"Change"},"update":{"clearLabels":true}}`, `{"update":{"addedLabelId\u0073":null}}`} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/api/issues/batch", strings.NewReader(raw))
		s.batchUpdate(w, r)
		if w.Code != 400 || strings.Contains(w.Body.String(), "issueIds are required") {
			t.Fatalf("expected malformed edit refusal: %d %s", w.Code, w.Body)
		}
	}
	if !reflect.DeepEqual(before, f.state(t)) {
		t.Fatal("invalid input changed stored state")
	}
}

// The older decoder must identify the unsupported field, so clients can distinguish it from other errors.
func TestIssueLabelIntentOldPeer(t *testing.T) {
	var old struct {
		LabelIDs *[]string `json:"labelIds"`
	}
	for _, field := range []string{"addedLabelIds", "removedLabelIds", "clearLabels", "addedSubscriberIds", "removedSubscriberIds", "clearSubscribers"} {
		w := httptest.NewRecorder()
		var value any = []string{"a"}
		if field == "clearLabels" || field == "clearSubscribers" {
			value = true
		}
		raw := string(mustJSON(t, map[string]any{field: value}))
		r := httptest.NewRequest(http.MethodPatch, "/api/issues/a", strings.NewReader(raw))
		if decodeStrictJSON(w, r, &old) || w.Code != 400 || !strings.Contains(w.Body.String(), "Unsupported field") || !strings.Contains(w.Body.String(), field) {
			t.Fatalf("old peer: %s", w.Body)
		}
		var current domain.IssueUpdateInput
		w = httptest.NewRecorder()
		r = httptest.NewRequest(http.MethodPatch, "/api/issues/a", strings.NewReader(raw))
		if !peekStrictRequestJSON(r, &current) || !checkIssueSetEdit(w, r, &current) || issueUpdateIsNoop(domain.Issue{}, current) {
			t.Fatalf("current decoder skipped %s: %s", field, w.Body)
		}
	}
}

// A moved sibling uses today's group, archived labels survive unrelated edits,
// and each explicit version compares the label field even when a pick repeats.
func TestIssueLabelIntentHistory(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	id := scaleIssueBatchBulk(t, f, 3)[2]
	now := time.Now().UTC()
	f.editBaseline = func(data *domain.Bootstrap) {
		data.LabelGroups = append(data.LabelGroups, domain.LabelGroup{ID: "one", ResourceType: "issue"}, domain.LabelGroup{ID: "many", ResourceType: "issue", MultiSelect: true}, domain.LabelGroup{ID: "old", ResourceType: "issue", ArchivedAt: &now})
		labels := []domain.IssueLabel{{ID: "red", Name: "Red", GroupID: "one"}, {ID: "blue", Name: "Blue", GroupID: "one"}, {ID: "frozen", Name: "Frozen", ArchivedAt: &now}, {ID: "former", Name: "Former", GroupID: "old"}, {ID: "a", Name: "A", GroupID: "many"}, {ID: "b", Name: "B", GroupID: "many"}, {ID: "project", Name: "Project", ResourceType: "project"}}
		data.Labels = append(data.Labels, labels...)
		issue, _ := issueByID(data, id)
		issue.Labels = []domain.IssueLabel{labels[2], labels[0], labels[3]}
		issue.Labels[1].GroupID = ""
	}
	for _, source := range []string{"installed", "warm"} {
		t.Run(source, func(t *testing.T) {
			s := f.reset(t, source)
			patch := func(body map[string]any) *httptest.ResponseRecorder {
				return f.patch(s, f.data.Viewer, nil, id, body, false)
			}
			checkIntentIssue(t, patch(map[string]any{"title": "Other field"}), 2, "red", "frozen", "former")
			for _, bad := range [][]string{{"red", "blue"}, {"frozen"}, {"former"}, {"unknown"}, {"project"}, {"triage-l-private"}} {
				if w := patch(map[string]any{"addedLabelIds": bad}); w.Code != 400 {
					t.Fatalf("add %v status=%d", bad, w.Code)
				}
			}
			for _, bad := range []string{"unknown", "project", "triage-l-private"} {
				if w := patch(map[string]any{"removedLabelIds": []string{bad}}); w.Code != 400 {
					t.Fatalf("remove %s status=%d", bad, w.Code)
				}
			}
			choices := []string{"blue", "b", "a"}
			changed := checkIntentIssue(t, patch(map[string]any{"addedLabelIds": choices, "expectedVersion": 1}), 3, "blue", "a", "b", "former", "frozen")
			for _, key := range []string{"addedLabelIds", "removedLabelIds", "clearLabels", "labelIds"} {
				var value any = choices
				if key == "clearLabels" {
					value = true
				}
				if w := patch(map[string]any{key: value, "expectedVersion": 2}); w.Code != 409 {
					t.Fatalf("stale %s status=%d", key, w.Code)
				}
			}
			before := f.state(t)
			same := checkIntentIssue(t, patch(map[string]any{"addedLabelIds": []string{"a", "b", "blue"}, "removedLabelIds": []string{"red"}}), 3, "a", "b", "blue", "frozen", "former")
			if !slices.Equal(issueLabelIDs(changed.Labels), issueLabelIDs(same.Labels)) || !reflect.DeepEqual(before, f.state(t)) {
				t.Fatal("repeat reordered or wrote state")
			}
			checkIntentIssue(t, patch(map[string]any{"removedLabelIds": []string{"former", "frozen"}, "addedLabelIds": []string{"red"}}), 4, "a", "b", "red")
			checkIntentIssue(t, patch(map[string]any{"clearLabels": true}), 5)
			checkIntentIssue(t, patch(map[string]any{"labelIds": []string{"a"}}), 6, "a")
			checkIntentIssue(t, patch(map[string]any{"title": "Another title"}), 7, "a")
			repeat := map[string]any{"expectedVersion": 6, "addedLabelIds": []string{"a"}}
			checkIntentIssue(t, patch(repeat), 7, "a")
			f.exec(t, "DELETE FROM workspace_content_records WHERE workspace_key=? AND kind='issue_field_history' AND id=?", f.data.Workspace.URLKey, id)
			repairFixtureJournal(t, f.repository)
			if w := patch(repeat); w.Code != 409 {
				t.Fatalf("repeat without field history status=%d", w.Code)
			}
			if w := patch(map[string]any{"expectedVersion": 5, "clearLabels": true}); w.Code != 409 {
				t.Fatalf("missing history status=%d", w.Code)
			}
		})
	}
}

// Commit a second choice or revoke membership after admission on a permanently lagging server.
func TestIssueLabelIntentAdmissionRace(t *testing.T) {
	p := newIssueUpdatePeers(t)
	member, actor := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Editor", idgen.New("label-editor-")+"@example.test", "member", "edit-private")
	if err := p.writer.MutateWorkspace(workspaceFixtureContext(t.Context()), p.workspace, "test.label_added", "", nil, func(data *domain.Bootstrap) error {
		data.Labels = append(data.Labels, domain.IssueLabel{ID: "peer-pick", Name: "Peer pick", Scope: "workspace"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	p.seed(t, "edit-private", [2]string{"choices"}, [2]string{"revoked"})
	for _, id := range []string{"choices", "revoked"} {
		var checked, changed atomic.Bool
		w := p.patch(t, p.peer, member, id, `{"addedLabelIds":["edit-label"]}`, func(query string) {
			if strings.Contains(query, "FROM workspace_states w CROSS JOIN record_journal_mode m") && strings.Contains(query, "LEFT JOIN auth_sessions s") {
				checked.Store(true)
			} else if checked.Load() && changed.CompareAndSwap(false, true) {
				if id == "revoked" {
					if err := p.writer.SetTeamMembership(t.Context(), p.data.Workspace.ID, "edit-private", actor.ID, "", false); err != nil {
						t.Error(err)
					}
				} else {
					authRequest[domain.Issue](t, p.admin, http.MethodPatch, p.host.URL+"/api/issues/"+id, map[string]any{"addedLabelIds": []string{"peer-pick"}}, p.workspace, 200)
				}
			}
		})
		if !changed.Load() || p.refreshes.Load() != 0 {
			t.Fatalf("race %s not exercised or waited for refresh (%d)", id, w.Code)
		}
		if id == "revoked" {
			if _, written := p.edited.Load(id); written || w.Code != 403 {
				t.Fatalf("revoked status=%d written=%t", w.Code, written)
			}
		} else {
			checkIntentIssue(t, w, 3, "edit-label", "edit-private-label", "peer-pick")
		}
	}
}

// Receipts for both changes and no-ops must survive an opposite choice.
func TestIssueLabelIntentReplay(t *testing.T) {
	checkIssueChoiceReplay(t, false)
}

func checkIssueChoiceReplay(t *testing.T, subscribers bool) {
	enableLocalStoreShadowTest(t)
	f := scaleIssueUpdateSetup(t)
	id := scaleIssueBatchBulk(t, f, 3)[2]
	f.reset(t, "installed")
	path := "/api/issues/" + id
	ws := f.data.Workspace.URLKey
	view, err := f.repository.ResolveAccess(t.Context(), ws, f.data.Viewer.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	body, clear := `{"addedLabelIds":["triage-l-public"]}`, "clearLabels"
	if subscribers {
		body, clear = string(mustJSON(t, map[string]any{"addedSubscriberIds": []string{f.data.Viewer.ID}})), "clearSubscribers"
	}
	send := func(key string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPatch, path, strings.NewReader(body))
		r.Header = scaleSmallReadRequest(f.scalePlatformFixture, path).Header
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set(localStoreHeader, f.data.Viewer.ID)
		r.Header.Set("X-Flow-Local-Mutation", key)
		r.Header.Set("X-Flow-Local-Authz-Epoch", view.AuthzEpoch)
		w := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(w, r)
		return w
	}
	keys := []string{"667e3c46-1d81-4fc8-a556-776cdb6a906b", "667e3c46-1d81-4fc8-a556-776cdb6a906c"}
	for _, key := range keys {
		if subscribers {
			if got := checkIntentIssue(t, send(key), 2); !slices.Equal(got.SubscriberIDs, []string{f.principals[2].user.ID, f.data.Viewer.ID}) {
				t.Fatalf("added subscribers %v", got.SubscriberIDs)
			}
		} else {
			checkIntentIssue(t, send(key), 2, "triage-l-public")
		}
	}
	authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.host.URL+path, map[string]any{clear: true}, ws, 200)
	for _, key := range keys {
		if got := checkIntentIssue(t, send(key), 3); subscribers && len(got.SubscriberIDs) != 0 {
			t.Fatal("replay changed subscribers")
		}
	}
}

func checkBatchLabels(t *testing.T, w *httptest.ResponseRecorder, want map[string][]string, version int64) {
	t.Helper()
	var rows []domain.Issue
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &rows) != nil || len(rows) != len(want) {
		t.Fatalf("status %d, want %d rows: %.220s", w.Code, len(want), w.Body.String())
	}
	seen := map[string]bool{}
	for _, row := range rows {
		expected, ok := want[row.ID]
		if !ok || seen[row.ID] || row.Version != version || len(row.Labels) != len(expected) {
			t.Fatalf("unexpected issue %s version %d labels %v", row.ID, row.Version, row.Labels)
		}
		seen[row.ID] = true
		for _, label := range row.Labels {
			if !slices.Contains(expected, label.ID) {
				t.Fatalf("unexpected label %s on %s", label.ID, row.ID)
			}
		}
	}
}

// Only new matches count. At 26 the entire loop skips once and each subscriber still gets one notice.
func TestBatchLabelIntentEffects(t *testing.T) {
	for _, n := range []int{25, 26} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			var subscriber string
			f, s, ids, all, priority := bulkLoopFixture(t, n, func(data *domain.Bootstrap, ids []string) {
				data.Webhooks = nil
				data.Loops[0].TriggerConfig = map[string]any{"event": "labels", "value": "triage-l-public"}
				subscriber = data.Loops[0].OwnerID
				data.Notifications = []domain.Notification{}
				data.NotificationDeliveries = []domain.NotificationDelivery{}
				for i := range data.Issues {
					if slices.Contains(ids, data.Issues[i].ID) {
						data.Issues[i].SubscriberIDs = []string{subscriber}
					}
				}
			})
			var hooks atomic.Int32
			s.store.SetWebhookSink(func(_ string, e domain.DomainEvent) {
				if e.Type == "issue.batch_updated" {
					hooks.Add(1)
				}
			})
			sets := map[string][]string{}
			for _, id := range ids {
				sets[id] = []string{"triage-l-public"}
			}
			send := func() *httptest.ResponseRecorder {
				return f.batch(s, f.data.Viewer, nil, ids, map[string]any{"addedLabelIds": sets[ids[0]]}, false)
			}
			checkBatchLabels(t, send(), sets, 2)
			ws := f.data.Workspace.URLKey
			if n == 25 {
				bulkLoopRuns(t, s, ws, all, 25)
			} else if skip := bulkLoopRuns(t, s, ws, all, 1)[0]; skip.TriggerReason != "bulk_limit" || skip.TriggerValue != "26" {
				t.Fatalf("unexpected limit decision: %s", skip.TriggerReason)
			}
			bulkLoopRuns(t, s, ws, priority, 0)
			checkBatchLabels(t, send(), sets, 2)
			bulkLoopRuns(t, s, ws, all, map[bool]int{true: 25, false: 1}[n == 25])
			waitBulkDispatch(t, s)
			if hooks.Load() != 1 {
				t.Fatalf("webhooks=%d", hooks.Load())
			}
			seen := map[string]int{}
			for _, row := range f.rows(t, "SELECT owner_id,resource_id FROM workspace_content_records WHERE workspace_key=? AND kind='notification'", ws) {
				if row[0] == subscriber {
					seen[row[1].(string)]++
				}
			}
			for _, id := range ids {
				if seen[id] != 1 {
					t.Fatalf("%s notices=%d", id, seen[id])
				}
			}
		})
	}
}

// Team scope and archive failures must roll back earlier targets, including activity and history.
func TestBatchLabelIntentAtomic(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	ids := []string{f.visible.ID, f.hidden.ID}
	now := time.Now().UTC()
	archived := false
	f.editBaseline = func(data *domain.Bootstrap) {
		pinIssueFixtureAges(false, ids...)(data)
		data.Webhooks = nil
		data.Labels = append(data.Labels, domain.IssueLabel{ID: "local", Name: "Only public", Scope: f.public}, domain.IssueLabel{ID: "inherited", Name: "Parent", Scope: "tm-parent"})
		for i, id := range ids {
			issue, _ := issueByID(data, id)
			issue.Version = 1
			issue.Labels = []domain.IssueLabel{}
			settings := data.TeamSettings[issue.Team.ID]
			settings.ParentTeamID = "tm-parent"
			data.TeamSettings[issue.Team.ID] = settings
			if i == 0 || archived {
				issue.Labels = []domain.IssueLabel{*labelByID(data, "inherited")}
			}
			if i == 1 && archived {
				issue.ArchivedAt = &now
			}
		}
	}
	for _, source := range []string{"installed", "warm"} {
		t.Run(source, func(t *testing.T) {
			archived = true
			s := f.reset(t, source)
			send := func(input map[string]any) *httptest.ResponseRecorder {
				return f.batch(s, f.principals[1].user, nil, ids, input, false)
			}
			before := f.state(t)
			if w := send(map[string]any{"clearLabels": true}); w.Code != 400 || !reflect.DeepEqual(before, f.state(t)) {
				t.Fatalf("archived status=%d", w.Code)
			}
			archived = false
			s = f.reset(t, source)
			before = f.state(t)
			for _, key := range []string{"addedLabelIds", "removedLabelIds"} {
				if w := send(map[string]any{key: []string{"local"}}); w.Code != 400 || !reflect.DeepEqual(before, f.state(t)) {
					t.Fatalf("scope %s status=%d", key, w.Code)
				}
			}
			add := map[string]any{"addedLabelIds": []string{"inherited"}}
			var got []domain.Issue
			w := send(add)
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || len(got) != 2 || got[0].Version != 1 || got[1].Version != 2 || !slicesContainsIssueLabel(got[1].Labels, "inherited") {
				t.Fatalf("mixed change status=%d: %.240s", w.Code, w.Body)
			}
			before = f.state(t)
			if w := send(add); w.Code != 200 || !reflect.DeepEqual(before, f.state(t)) {
				t.Fatalf("repeat status=%d", w.Code)
			}
			clear := map[string]any{"clearLabels": true}
			batchConflictRows(t, send(map[string]any{"clearLabels": true, "expectedVersion": 1}), ids[1])
			if w := f.batchRequest(t.Context(), s, f.principals[1].user, nil, ids, map[string]any{"clearLabels": true, "expectedVersion": 1}, map[string]int64{ids[0]: 1, ids[1]: 2}, false); w.Code != 400 {
				t.Fatalf("two version checks status=%d", w.Code)
			}
			sendVersion := func(v map[string]int64) *httptest.ResponseRecorder {
				return f.batchRequest(t.Context(), s, f.principals[1].user, nil, ids, clear, v, false)
			}
			if w := sendVersion(map[string]int64{ids[0]: 1}); w.Code != 400 {
				t.Fatalf("partial version map status=%d", w.Code)
			}
			batchConflictRows(t, sendVersion(map[string]int64{ids[0]: 1, ids[1]: 1}), ids[1])
			if !reflect.DeepEqual(before, f.state(t)) {
				t.Fatal("stale clear changed stored state")
			}
			var cleared []domain.Issue
			w = sendVersion(map[string]int64{ids[0]: 1, ids[1]: 2})
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &cleared) != nil || len(cleared) != 2 || cleared[0].Version != 2 || cleared[1].Version != 3 || len(cleared[0].Labels)+len(cleared[1].Labels) != 0 {
				t.Fatalf("clear status=%d", w.Code)
			}
		})
	}
}

// An unselected ancestor's grants still decide the child's role, without editing the parent.
func TestBatchLabelIntentInheritedRole(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	ids := scaleIssueBatchBulk(t, f, 4)[2:]
	viewer := f.principals[2].user
	for _, role := range []string{"viewer", "editor"} {
		f.editBaseline = func(data *domain.Bootstrap) {
			data.Webhooks = nil
			parent, _ := issueByID(data, ids[0])
			parent.Permissions = []domain.IssuePermission{{SubjectType: "user", SubjectID: viewer.ID, Role: role}}
			child, _ := issueByID(data, ids[1])
			child.ParentID = &ids[0]
		}
		s := f.reset(t, "installed")
		before := f.state(t)
		w := f.batch(s, viewer, nil, ids[1:], map[string]any{"addedLabelIds": []string{"triage-l-public"}}, false)
		if role == "viewer" {
			if w.Code != 403 || !reflect.DeepEqual(before, f.state(t)) {
				t.Fatalf("inherited viewer status=%d", w.Code)
			}
			continue
		}
		checkBatchLabels(t, w, map[string][]string{ids[1]: {"triage-l-public"}}, 2)
		checkIntentIssue(t, f.patch(s, f.data.Viewer, nil, ids[0], map[string]any{"clearLabels": true}, false), 1)
	}
}

// The write must recheck a private team even when the request was already admitted.
func TestBatchLabelIntentRevoked(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	f.editBaseline = func(data *domain.Bootstrap) { data.Webhooks = nil }
	s := f.reset(t, "warm")
	viewer := f.principals[4].user
	ids := []string{f.hidden.ID}
	r := f.literalRequest(viewer, nil, nil)
	_, query, err := s.issueRecordsQuery(r)
	if err != nil {
		t.Fatal(err)
	}
	if visible, err := s.store.VisibleIssueRecordIDs(r.Context(), query, ids); err != nil || !visible[ids[0]] {
		t.Fatalf("admission: %v", err)
	}
	f.triageMemberSnapshotsTeamMember(t, f.private, viewer.ID, false)
	repairFixtureJournal(t, f.repository)
	before := f.state(t)
	w := f.batchRequest(r.Context(), s, viewer, nil, ids, map[string]any{"addedLabelIds": []string{"triage-l-public"}}, nil, false)
	if w.Code != 403 || !reflect.DeepEqual(before, f.state(t)) {
		t.Fatalf("revoked edit status=%d: %.200s", w.Code, w.Body)
	}
}

// The fallback PATCH path must re-evaluate a group move, including with an empty inbox.
func TestIssueLabelIntentFallbackPeer(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	id := scaleIssueBatchBulk(t, f, 3)[2]
	f.editBaseline = func(data *domain.Bootstrap) {
		data.Notifications, data.NotificationDeliveries = nil, nil
		data.LabelGroups = append(data.LabelGroups, domain.LabelGroup{ID: "color", ResourceType: "issue", Name: "Color"})
		old := domain.IssueLabel{ID: "first-color", Name: "First", GroupID: "color", Scope: "workspace"}
		data.Labels = append(data.Labels, old, domain.IssueLabel{ID: "next-color", Name: "Next", Scope: "workspace"})
		issue, _ := issueByID(data, id)
		issue.Labels = []domain.IssueLabel{old}
	}
	s := f.reset(t, "warm")
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "test.regroup", "", nil, func(data *domain.Bootstrap) error {
		for i := range data.Labels {
			if data.Labels[i].ID == "next-color" {
				data.Labels[i].GroupID = "color"
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	checkIntentIssue(t, f.patch(s, f.data.Viewer, nil, id, map[string]any{"addedLabelIds": []string{"next-color"}}, false), 2, "next-color")
}

// A stale replica must match the current name or ID and evict only the live sibling.
func TestBatchLabelIntentPeerSLA(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	ids := scaleIssueBatchBulk(t, f, 4)[2:]
	ws := f.data.Workspace.URLKey
	for _, filter := range []string{"new-blue", "New blue"} {
		t.Run(filter, func(t *testing.T) {
			f.editBaseline = func(data *domain.Bootstrap) {
				data.Webhooks = nil
				data.LabelGroups = append(data.LabelGroups, domain.LabelGroup{ID: "color", ResourceType: "issue", Name: "Color"})
				red := domain.IssueLabel{ID: "old-red", Name: "Red", GroupID: "color"}
				data.Labels = append(data.Labels, red, domain.IssueLabel{ID: "new-blue", Name: "Blue"}, domain.IssueLabel{ID: "former-choice", Name: "Former choice"})
				data.Settings["sla"] = map[string]any{"enabled": true}
				data.SLARules = []domain.SLARule{{ID: "blue-clock", Name: "Blue", Enabled: true, TargetMinutes: 60, Filters: map[string]any{"label": filter}}}
				for _, id := range ids {
					issue, _ := issueByID(data, id)
					issue.Labels = []domain.IssueLabel{red}
				}
			}
			s := f.reset(t, "reopened")
			if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.regroup", "", nil, func(data *domain.Bootstrap) error {
				data.Labels = slices.DeleteFunc(data.Labels, func(l domain.IssueLabel) bool { return l.ID == "former-choice" })
				for i, l := range data.Labels {
					if l.ID == "new-blue" {
						data.Labels[i].GroupID = "color"
						data.Labels[i].Name = "New blue"
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			before := f.state(t)
			for _, field := range []string{"addedLabelIds", "removedLabelIds"} {
				if w := f.batch(s, f.data.Viewer, nil, ids, map[string]any{field: []string{"former-choice"}}, false); w.Code != 400 || !reflect.DeepEqual(before, f.state(t)) {
					t.Fatalf("deleted label %s status=%d", field, w.Code)
				}
			}
			input := map[string]any{"addedLabelIds": []string{"new-blue"}}
			checkBatchLabels(t, f.batch(s, f.data.Viewer, nil, ids, input, false), map[string][]string{ids[0]: {"new-blue"}, ids[1]: {"new-blue"}}, 2)
			if err := f.repository.ReloadWorkspace(t.Context(), ws); err != nil {
				t.Fatal(err)
			}
			data, ok := f.repository.BootstrapFor(ws)
			for _, id := range ids {
				if !ok || !slices.ContainsFunc(data.IssueSLAs, func(sla domain.IssueSLA) bool {
					return sla.IssueID == id && sla.RuleID == "blue-clock" && sla.Status == "active"
				}) {
					t.Fatalf("missing clock for %s", id)
				}
				if !slices.ContainsFunc(data.Activities[id], func(a domain.ActivityEvent) bool {
					return a.Metadata["removedLabelIds"] == `["old-red"]` && a.Metadata["addedLabelIds"] == `["new-blue"]`
				}) {
					t.Fatalf("missing group activity for %s", id)
				}
			}
		})
	}
}

// Count the plan's issue, history and membership statements separately from authorization,
// index reads, activity, publication and transaction work. Keep the complete count for comparison.
func TestIssueLabelIntentStatements(t *testing.T) {
	for _, n := range []int{1, 60, 300} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			f := scaleIssueUpdateSetup(t)
			ids := scaleIssueBatchBulk(t, f, n+2)[2:]
			f.editBaseline = func(data *domain.Bootstrap) {
				data.Webhooks = nil
				for i := range data.Issues {
					data.Issues[i].SubscriberIDs = nil
				}
			}
			count := func(field string) (int, int) {
				s := f.reset(t, "installed")
				table, value, reads := "issue_label_records", "triage-l-public", 2
				subscribers := field == "subscriberIds" || field == "addedSubscriberIds"
				if subscribers {
					table, value, reads = "issue_subscriber_records", f.data.Viewer.ID, 1
				}
				var mu sync.Mutex
				var total, selected int
				groups := map[string]int{}
				ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
					mu.Lock()
					defer mu.Unlock()
					total++
					switch {
					case strings.HasPrefix(q, "SELECT") && strings.Contains(q, " FROM issue_records ") && (strings.Contains(q, " AS row_bytes") || strings.HasPrefix(q, "SELECT CASE WHEN ") || strings.HasPrefix(q, "SELECT COUNT(*),COALESCE(MAX(") || strings.HasPrefix(q, "SELECT id,collection_order,data FROM") || strings.HasPrefix(q, "SELECT id,data FROM") || strings.HasPrefix(q, "SELECT data FROM")):
						groups["issue reads"]++
					case len(args) > 1 && args[1] == "issue_field_history" && strings.Contains(q, "workspace_content_records"):
						groups["history"]++
					case strings.HasPrefix(q, "INSERT INTO issue_records("):
						groups["issue writes"]++
					case strings.HasPrefix(q, "INSERT INTO "+table+"("):
						groups["membership writes"]++
					default:
						return
					}
					selected++
				})
				update := map[string]any{field: []string{value}}
				if n == 1 {
					path := "/api/issues/" + ids[0]
					r := httptest.NewRequestWithContext(ctx, http.MethodPatch, path, strings.NewReader(string(mustJSON(t, update))))
					r.Header = scaleSmallReadRequest(f.scalePlatformFixture, path).Header
					r.Header.Set("Content-Type", "application/json")
					w := httptest.NewRecorder()
					f.host.Config.Handler.ServeHTTP(w, r)
					if subscribers {
						if got := checkIntentIssue(t, w, 2); !slices.Equal(got.SubscriberIDs, []string{value}) {
							t.Fatalf("subscribers %v", got.SubscriberIDs)
						}
					} else {
						checkIntentIssue(t, w, 2, "triage-l-public")
					}
				} else {
					want := map[string][]string{}
					for _, id := range ids {
						want[id] = []string{"triage-l-public"}
					}
					checkBatchLabels(t, f.batchRequest(ctx, s, f.data.Viewer, nil, ids, update, nil, false), want, 2)
				}
				mu.Lock()
				defer mu.Unlock()
				t.Logf("%s selected=%d total=%d groups=%v", field, selected, total, groups)
				if len(groups) != 4 || groups["history"] < 2 || groups["issue reads"] < reads {
					t.Fatalf("incomplete count %v", groups)
				}
				return selected, total
			}
			if n == 1 {
				// A subscriber uses the same direct issue lock as a replacement.
				base, total := count("subscriberIds")
				if actual, all := count("addedSubscriberIds"); actual > base || all > total {
					t.Fatalf("subscriber choice %d/%d, replacement %d/%d", actual, all, base, total)
				}
				base, total = count("labelIds")
				if actual, all := count("addedLabelIds"); actual > base || all > total {
					t.Fatalf("one choice %d/%d, replacement %d/%d", actual, all, base, total)
				}
			} else if got, _ := count("addedLabelIds"); got > map[int]int{60: 11, 300: 40}[n] {
				t.Fatalf("%d issues took %d selected statements", n, got)
			}
		})
	}
}

func requireSeparateLabelEdits(t *testing.T, f scaleIssueUpdateFixture, s *server, ids []string, body map[string]any) {
	t.Helper()
	before := f.state(t)
	var events atomic.Int32
	s.store.SetWebhookSink(func(string, domain.DomainEvent) { events.Add(1) })
	defer s.store.SetWebhookSink(nil)
	w := f.batch(s, f.data.Viewer, nil, ids, body, false)
	var reply struct{ Code, Error string }
	if w.Code != http.StatusConflict || json.Unmarshal(w.Body.Bytes(), &reply) != nil || reply.Code != "SEPARATE_EDITS_REQUIRED" || reply.Error == "" {
		t.Fatalf("status %d, expected separate edits: %.200s", w.Code, w.Body.String())
	}
	if !reflect.DeepEqual(before, f.state(t)) || events.Load() != 0 {
		t.Fatal("refused label edits changed stored state or published an event")
	}
}

// Receiver routing must run after validation, including for no-ops and versionless clear.
func TestBatchLabelIntentReceivers(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	ids := scaleIssueBatchBulk(t, f, 4)[2:]
	sets := map[string][]string{ids[0]: {"triage-l-public"}, ids[1]: {"triage-l-public"}}
	body := map[string]any{"addedLabelIds": sets[ids[0]]}
	hook := domain.Webhook{ID: "label-hook", URL: "https://example.test/issues", Enabled: true, ResourceTypes: []string{"issues"}, PayloadVersion: 2}
	for _, source := range []string{"installed", "warm"} {
		for _, name := range []string{"none", "disabled", "other", "audit", "issues", "all", "application"} {
			t.Run(source+"/"+name, func(t *testing.T) {
				h := hook
				switch name {
				case "disabled":
					h.Enabled = false
				case "other":
					h.ResourceTypes = []string{"labels"}
				case "audit":
					h.AuditLog = true
				case "all":
					h.ResourceTypes, h.PayloadVersion = nil, 1
				case "application":
					h.ManagedBy, h.ApplicationClientID = "application", "label-app"
					h.TeamRestriction, h.TeamIDs = "selected", []string{f.public}
				}
				f.editBaseline = func(data *domain.Bootstrap) {
					data.Webhooks = nil
					if name != "none" {
						data.Webhooks = []domain.Webhook{h}
					}
				}
				s := f.reset(t, source)
				if name == "issues" || name == "all" || name == "application" {
					bad := map[string]any{"removedLabelIds": []string{"missing"}}
					if w := f.batch(s, f.data.Viewer, nil, ids, bad, false); w.Code != 400 {
						t.Fatalf("invalid label status %d", w.Code)
					}
					requireSeparateLabelEdits(t, f, s, ids, body)
					requireSeparateLabelEdits(t, f, s, ids, map[string]any{"removedLabelIds": sets[ids[0]]})
					requireSeparateLabelEdits(t, f, s, ids, map[string]any{"clearLabels": true})
					requireSeparateLabelEdits(t, f, s, ids, map[string]any{"clearSubscribers": true})
					if w := f.batch(s, f.data.Viewer, nil, ids, map[string]any{"priority": 2}, false); w.Code != 200 {
						t.Fatalf("priority status %d", w.Code)
					}
					return
				}
				checkBatchLabels(t, f.batch(s, f.data.Viewer, nil, ids, body, false), sets, 2)
			})
		}
	}
}

// Neither a stale receiver directory nor a failed chat probe may allow a batch.
func TestBatchLabelIntentReceiversOnPeer(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	ids := scaleIssueBatchBulk(t, f, 3)[2:]
	sets := map[string][]string{ids[0]: {"triage-l-public"}}
	ws := f.data.Workspace.URLKey
	f.editBaseline = func(data *domain.Bootstrap) { data.Webhooks = nil }
	for _, name := range []string{"webhook", "chat", "disconnected", "unavailable"} {
		t.Run(name, func(t *testing.T) {
			s := f.reset(t, "reopened")
			if name == "webhook" {
				if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.webhook_added", "", nil, func(data *domain.Bootstrap) error {
					data.Webhooks = []domain.Webhook{{ID: "peer-label", Enabled: true, URL: "https://example.test/issues", ResourceTypes: []string{"issues"}}}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			} else {
				record := domain.ChatIntegrationRecord{WorkspaceKey: ws, Provider: chatPersonalProviders()[0], AppID: idgen.New("app_"), ConnectionID: idgen.New("chat_"), TenantKey: ws, Connected: name != "disconnected"}
				if err := f.repository.PutChatIntegration(t.Context(), record); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := f.repository.DeleteChatIntegration(t.Context(), ws, record.ConnectionID); err != nil {
						t.Error(err)
					}
				}()
				if name == "unavailable" {
					f.exec(t, "UPDATE chat_integrations SET payload=? WHERE connection_id=?", []byte("{"), record.ConnectionID)
				}
			}
			body := map[string]any{"addedLabelIds": sets[ids[0]]}
			if name == "disconnected" {
				checkBatchLabels(t, f.batch(s, f.data.Viewer, nil, ids, body, false), sets, 2)
				return
			}
			if name == "unavailable" {
				before := f.state(t)
				w := f.batch(s, f.data.Viewer, nil, ids, body, false)
				if w.Code != http.StatusServiceUnavailable || !reflect.DeepEqual(before, f.state(t)) {
					t.Fatalf("unavailable receiver check returned %d or changed rows", w.Code)
				}
				return
			}
			requireSeparateLabelEdits(t, f, s, ids, body)
		})
	}
}

// Each fallback PATCH delivers the full resolved set and its preimage once in both payload versions.
func TestIssueLabelIntentDeliveries(t *testing.T) {
	enableConnectorSecrets(t)
	f := scaleIssueUpdateSetup(t)
	ids := scaleIssueBatchBulk(t, f, 4)[2:]
	ws := f.data.Workspace.URLKey
	hooks := []string{idgen.New("hook_"), idgen.New("hook_")}
	receivers := []*webhookReceiver{newWebhookReceiver(t, 200), newWebhookReceiver(t, 200)}
	f.editBaseline = func(data *domain.Bootstrap) {
		data.Webhooks = nil
		kept := domain.IssueLabel{ID: "kept", Name: "Kept", Scope: "workspace"}
		data.Labels = append(data.Labels, kept)
		for _, id := range ids {
			issue, _ := issueByID(data, id)
			issue.Labels = []domain.IssueLabel{kept}
		}
		for i, receiver := range receivers {
			data.Webhooks = append(data.Webhooks, domain.Webhook{ID: hooks[i], URL: receiver.server.URL, PayloadVersion: i + 1, Enabled: true, ResourceTypes: []string{"issues"}})
		}
	}
	s := f.reset(t, "warm")
	s.authDisabled = true
	cleanupTestServer(t, s)
	sets := map[string][]string{ids[0]: {"kept", "triage-l-public"}, ids[1]: {"kept", "triage-l-public"}}
	requireSeparateLabelEdits(t, f, s, ids, map[string]any{"addedLabelIds": []string{"triage-l-public"}})
	for i := range receivers {
		if err := f.repository.SetWebhookSigningSecret(t.Context(), store.WebhookSecretRef(hooks[i]), ws, "test signing key"); err != nil {
			t.Fatal(err)
		}
	}
	s.store.SetWebhookSink(s.dispatchDomainEvent)
	defer s.store.SetWebhookSink(nil)
	for _, id := range ids {
		if w := f.patch(s, f.data.Viewer, nil, id, map[string]any{"addedLabelIds": []string{"triage-l-public"}}, false); w.Code != 200 {
			t.Fatalf("patch status %d: %.200s", w.Code, w.Body.String())
		}
		var eventID string
		for _, event := range f.events(t) {
			if event[1] == "issue.updated" && event[2] == id {
				eventID = event[0].(string)
			}
		}
		if eventID == "" {
			t.Fatalf("no update recorded for %s", id)
		}
		for i, receiver := range receivers {
			eventField := []string{"id", "eventId"}[i]
			_, delivery := receiver.waitFor(t, func(body map[string]any, _ http.Header) bool {
				return body[eventField] == eventID && body["eventType"] == "issue.updated"
			})
			var body struct {
				Type, Action string
				Data         struct {
					ID       string
					Labels   []domain.IssueLabel
					LabelIDs []string
				}
				UpdatedFrom, PreviousValues map[string]json.RawMessage
			}
			if json.Unmarshal(delivery.body, &body) != nil || !strings.Contains(string(body.UpdatedFrom["labels"]), "kept") {
				t.Fatal("missing previous labels")
			}
			if i == 0 && (body.Type != "issues" || body.Action != "updated" || !slices.Equal(body.Data.LabelIDs, sets[id]) || body.PreviousValues["labels"] == nil) {
				t.Fatal("unexpected legacy label delivery")
			}
			if i == 1 && (body.Type != "Issue" || body.Action != "update" || body.Data.ID != id || !sameStringSet(issueLabelIDs(body.Data.Labels), sets[id])) {
				t.Fatal("unexpected issue delivery")
			}
		}
	}
	waitBulkDispatch(t, s)
	for _, receiver := range receivers {
		if got := receiver.count(); got != len(ids) {
			t.Fatalf("got %d deliveries for %d edits", got, len(ids))
		}
	}
}

// Child routes read their own payload after a permissive issue authorization read.
func TestIssueLabelIntentPermissionRoute(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	id := scaleIssueBatchBulk(t, f, 3)[2]
	f.editBaseline = func(data *domain.Bootstrap) {
		issue, _ := issueByID(data, id)
		issue.Permissions = []domain.IssuePermission{{ID: "grant", IssueID: id, SubjectType: "user", SubjectID: f.principals[2].user.ID, Role: "viewer"}}
		settings := data.TeamSettings[issue.Team.ID]
		settings.IssueSharingEnabled = true
		data.TeamSettings[issue.Team.ID] = settings
	}
	f.reset(t, "installed")
	got := authRequest[domain.IssuePermission](t, f.admin, http.MethodPatch, f.host.URL+"/api/issues/"+id+"/permissions/grant", map[string]any{"role": "commenter"}, f.data.Workspace.URLKey, 200)
	if got.ID != "grant" || got.Role != "commenter" {
		t.Fatalf("permission %s role %s", got.ID, got.Role)
	}
}

// The ordinary decoder must allocate exactly like the plain struct even for long prose containing null.
func TestIssueLabelIntentDecodeAllocations(t *testing.T) {
	type plain domain.IssueUpdateInput
	for _, raw := range [][]byte{[]byte(`{"priority":2}`), mustJSON(t, map[string]any{"description": strings.Repeat("null addedLabelIds ", 4096)})} {
		count := func(makeTarget func() any) float64 {
			return testing.AllocsPerRun(30, func() {
				b := authorizationBody{raw: raw}
				if err := b.decode(makeTarget(), true); err != nil {
					t.Fatal(err)
				}
			})
		}
		base := count(func() any { return new(plain) })
		if got := count(func() any { return new(domain.IssueUpdateInput) }); got != base {
			t.Fatalf("body bytes=%d allocations=%v, plain=%v", len(raw), got, base)
		}
	}
}

func sharedLabelIssue(t *testing.T) (scaleIssueUpdateFixture, *server, domain.User, string) {
	t.Helper()
	f := scaleIssueUpdateSetup(t)
	viewer, id := f.principals[4].user, f.hidden.ID
	f.editBaseline = func(data *domain.Bootstrap) {
		data.Webhooks = nil
		issue, _ := issueByID(data, id)
		issue.Version = 1
		issue.Permissions = []domain.IssuePermission{{ID: "share", IssueID: id, SubjectType: "user", SubjectID: viewer.ID, Role: "editor"}}
		issue.Labels = []domain.IssueLabel{*labelByID(data, "triage-l-private")}
	}
	return f, f.reset(t, "installed"), viewer, id
}

// A direct grant keeps the issue editable, but replies must use the editor's current team visibility.
func TestBatchLabelIntentReplyAccess(t *testing.T) {
	f, s, viewer, id := sharedLabelIssue(t)
	r := f.literalRequest(viewer, nil, nil)
	_, query, err := s.issueRecordsQuery(r)
	if err != nil || !slices.Contains(query.Access.VisibleTeamIDs, f.private) {
		t.Fatalf("initial visibility: %v", err)
	}
	f.triageMemberSnapshotsTeamMember(t, f.private, viewer.ID, false)
	repairFixtureJournal(t, f.repository)
	add := map[string]any{"addedLabelIds": []string{"triage-l-public"}}
	for range 2 {
		w := f.batchRequest(r.Context(), s, viewer, nil, []string{id}, add, nil, false)
		checkBatchLabels(t, w, map[string][]string{id: {"triage-l-public"}}, 2)
	}
	w := f.batchRequest(r.Context(), s, viewer, nil, []string{id}, add, map[string]int64{id: 1}, false)
	if row := batchConflictRows(t, w, id)[0]; !slices.Equal(issueLabelIDs(row.Labels), []string{"triage-l-public"}) {
		t.Fatal("conflict projection differs")
	}
}

// Naming a label outside the editor's directory must give the unknown-ID response on both paths.
func TestIssueLabelIntentHiddenNames(t *testing.T) {
	f, s, viewer, id := sharedLabelIssue(t)
	f.triageMemberSnapshotsTeamMember(t, f.private, viewer.ID, false)
	repairFixtureJournal(t, f.repository)
	before := f.state(t)
	for _, batch := range []bool{false, true} {
		for _, key := range []string{"addedLabelIds", "removedLabelIds"} {
			send := func(label string) *httptest.ResponseRecorder {
				input := map[string]any{key: []string{label}}
				if batch {
					return f.batch(s, viewer, nil, []string{id}, input, false)
				}
				return f.patch(s, viewer, nil, id, input, false)
			}
			want, got := send("absent"), send("triage-l-private")
			if want.Code != 400 || got.Code != 400 || got.Body.String() != want.Body.String() || !reflect.DeepEqual(before, f.state(t)) {
				t.Fatalf("batch=%t %s unknown %d %s hidden %d %s", batch, key, want.Code, want.Body, got.Code, got.Body)
			}
		}
	}
	checkIntentIssue(t, f.patch(s, viewer, nil, id, map[string]any{"addedLabelIds": []string{"triage-l-public"}}, false), 2, "triage-l-public")
	if row, err := f.repository.IssueRecord(t.Context(), f.data.Workspace.URLKey, id); err != nil || !sameStringSet(issueLabelIDs(row.Labels), []string{"triage-l-private", "triage-l-public"}) {
		t.Fatalf("stored labels %v: %v", row.Labels, err)
	}
	checkIntentIssue(t, f.patch(s, viewer, nil, id, map[string]any{"clearLabels": true}, false), 3)
	if row, err := f.repository.IssueRecord(t.Context(), f.data.Workspace.URLKey, id); err != nil || row.Version != 3 || len(row.Labels) != 0 {
		t.Fatalf("stored clear result %v: %v", row.Labels, err)
	}
	if w := f.batch(s, viewer, nil, []string{id}, map[string]any{"removedLabelIds": []string{"triage-l-private"}}, false); w.Code != 400 {
		t.Fatalf("unattached hidden removal status=%d", w.Code)
	}
}

// Deferred cleanup and renamed labels must not turn a repeat edit into a write or a stale reply.
func TestIssueLabelIntentLiveSet(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	ids := scaleIssueBatchBulk(t, f, 5)[2:]
	ws := f.data.Workspace.URLKey
	f.editBaseline = func(data *domain.Bootstrap) {
		data.Webhooks = nil
		labels := []domain.IssueLabel{{ID: "retiring", Name: "Retiring"}, {ID: "kept", Name: "Earlier name"}}
		data.Labels = append(data.Labels, labels...)
		for i, label := range labels {
			issue, _ := issueByID(data, ids[i])
			issue.Labels = []domain.IssueLabel{label}
		}
	}
	s := f.reset(t, "installed")
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.label_directory", "", nil, func(data *domain.Bootstrap) error {
		data.Labels = slices.DeleteFunc(data.Labels, func(l domain.IssueLabel) bool { return l.ID == "retiring" })
		for i := range data.Labels {
			if data.Labels[i].ID == "kept" {
				data.Labels[i].Name = "Current name"
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.exec(t, "INSERT INTO issue_label_tombstones(workspace_key,label_id,first_label_value,suggested_field) VALUES(?,'retiring','retiring','suggestedLabel:retiring')", ws)
	before := f.state(t)
	for i, name := range []string{"Retiring", "Earlier name"} {
		if !slices.ContainsFunc(before.Issues, func(row []any) bool { return row[0] == ids[i] && strings.Contains(row[3].(string), name) }) {
			t.Fatalf("missing stored copy of %q", name)
		}
	}
	add := map[string]any{"addedLabelIds": []string{"kept"}}
	for i, body := range []map[string]any{{"clearLabels": true}, add} {
		check := func(row domain.Issue) {
			t.Helper()
			if row.ID != ids[i] || row.Version != 1 || len(row.Labels) != i || i == 1 && row.Labels[0].Name != "Current name" {
				t.Fatalf("issue %s version %d labels %v", row.ID, row.Version, row.Labels)
			}
		}
		check(authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.host.URL+"/api/issues/"+ids[i], body, ws, 200))
		var want []string
		if i == 1 {
			want = []string{"kept"}
		}
		check(checkIntentIssue(t, f.patch(s, f.data.Viewer, nil, ids[i], body, false), 1, want...))
		batch := func(selection []string) []domain.Issue {
			w := f.batch(s, f.data.Viewer, nil, selection, body, false)
			var rows []domain.Issue
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &rows) != nil || len(rows) != len(selection) {
				t.Fatalf("batch status %d: %.240s", w.Code, w.Body.String())
			}
			check(rows[0])
			return rows
		}
		batch(ids[i : i+1])
		if !reflect.DeepEqual(before, f.state(t)) {
			t.Fatal("unchanged labels wrote issue data, activity or events")
		}
		if i == 1 {
			if changed := batch(ids[1:])[1]; changed.Version != 2 || len(changed.Labels) != 1 || changed.Labels[0].Name != "Current name" {
				t.Fatalf("mixed batch version %d labels %v", changed.Version, changed.Labels)
			}
		}
	}
}
