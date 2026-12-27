package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"flow/api/internal/domain"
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
