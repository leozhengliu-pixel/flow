package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"flow/api/internal/domain"
)

// Every admitted write starts again when the policy epoch moves. Issue and
// comment writes that change nobody's access must leave it alone, or they
// restart each other.
func TestIssueWritesKeepPolicyEpoch(t *testing.T) {
	p := newIssueUpdatePeers(t)
	p.seed(t, "edit-team", [2]string{"steady"}, [2]string{"steady-child", "steady"})
	epoch := func() string {
		value, err := p.writer.AuthzEpoch(t.Context(), p.data.Workspace.ID)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	send := func(handler http.Handler, method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), method, p.host.URL+path, bytes.NewBufferString(body))
		r.Header.Set("X-Workspace-Key", p.workspace)
		r.Header.Set("Content-Type", "application/json")
		for _, cookie := range p.admin.Jar.Cookies(r.URL) {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	const issue = "/api/issue-records/steady"
	comment := ""
	for _, write := range []struct{ name, method, path, body string }{
		{"title", http.MethodPatch, issue, `{"title":"Renamed"}`},
		{"title again", http.MethodPatch, issue, `{"title":"Renamed again"}`},
		{"description", http.MethodPatch, issue, `{"description":"Text"}`},
		{"started", http.MethodPatch, issue, `{"stateId":"edit-team-doing"}`},
		{"child done", http.MethodPatch, issue + "-child", `{"stateId":"edit-team-done"}`},
		{"assignee", http.MethodPatch, issue, `{"assigneeId":"` + p.data.Viewer.ID + `"}`},
		{"delegate", http.MethodPatch, issue, `{"delegateId":"` + p.agent + `"}`},
		{"labels", http.MethodPatch, issue, `{"labelIds":["edit-label"]}`},
		{"project", http.MethodPatch, issue, `{"projectId":"edit-other-project"}`},
		{"cycle", http.MethodPatch, issue, `{"cycleId":"edit-cycle"}`},
		{"comment", http.MethodPost, issue + "/comments", `{"body":"Note"}`},
		{"comment edit", http.MethodPatch, issue + "/comments/COMMENT", `{"body":"Changed"}`},
		{"comment reaction", http.MethodPost, issue + "/comments/COMMENT/reactions", `{"emoji":"👍"}`},
		{"comment delete", http.MethodDelete, issue + "/comments/COMMENT", ``},
	} {
		before := epoch()
		w := send(p.peer, write.method, string(bytes.ReplaceAll([]byte(write.path), []byte("COMMENT"), []byte(comment))), write.body)
		if w.Code/100 != 2 {
			t.Errorf("%s: %d %.300s", write.name, w.Code, w.Body)
			continue
		}
		if write.name == "comment" {
			var created domain.Comment
			if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || created.ID == "" {
				t.Fatalf("comment: %v %s", err, w.Body)
			}
			comment = created.ID
		}
		if after := epoch(); after != before {
			t.Errorf("%s moved the policy epoch from %s to %s", write.name, before, after)
		}
	}
	before := epoch()
	authRequest[domain.Issue](t, p.admin, http.MethodPost, p.host.URL+"/api/issue-records",
		map[string]any{"title": "Another", "teamId": "edit-team"}, p.workspace, http.StatusCreated)
	if after := epoch(); after != before {
		t.Errorf("creating an issue moved the policy epoch from %s to %s", before, after)
	}
}
