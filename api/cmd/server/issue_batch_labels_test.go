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
	if !reflect.DeepEqual(before, f.state(t)) {
		t.Fatal("invalid input changed stored state")
	}
}

// The older decoder must identify the unsupported field, so clients can distinguish it from other errors.
func TestIssueLabelIntentOldPeer(t *testing.T) {
	var old struct {
		LabelIDs *[]string `json:"labelIds"`
	}
	for _, field := range []string{"addedLabelIds", "removedLabelIds", "clearLabels"} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPatch, "/api/issues/a", strings.NewReader(`{"`+field+`":true}`))
		if decodeStrictJSON(w, r, &old) || w.Code != 400 || !strings.Contains(w.Body.String(), "Unsupported field") || !strings.Contains(w.Body.String(), field) {
			t.Fatalf("old peer: %s", w.Body)
		}
		var current domain.IssueUpdateInput
		if err := json.Unmarshal([]byte(`{"addedLabelIds":["a"],"removedLabelIds":["b"]}`), &current); err != nil {
			t.Fatal(err)
		}
		if issueUpdateIsNoop(domain.Issue{}, current) {
			t.Fatal("current decoder skipped a valid edit")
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
			f.exec(t, "DELETE FROM workspace_content_records WHERE workspace_key=? AND kind='issue_field_history' AND id=?", f.data.Workspace.URLKey, id)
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
	send := func(key string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPatch, path, strings.NewReader(`{"addedLabelIds":["triage-l-public"]}`))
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
		checkIntentIssue(t, send(key), 2, "triage-l-public")
	}
	authRequest[domain.Issue](t, f.admin, http.MethodPatch, f.host.URL+path, map[string]any{"clearLabels": true}, ws, 200)
	for _, key := range keys {
		checkIntentIssue(t, send(key), 3)
	}
}
