package main

import (
	"flow/api/internal/domain"
	"net/http"
	"testing"
)

func TestToolPublicIssueComments(t *testing.T) {
	f := newCommentToolFixture(t)
	child := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records", map[string]string{"teamId": f.data.Teams[0].ID, "parentId": f.issue, "title": "Child"}, f.key, http.StatusCreated)
	for _, id := range []string{f.issue, child.ID} {
		args := map[string]any{"issueId": id, "body": "Question"}
		if status, _ := f.send(t, "outsider", http.MethodPost, "/api/issue-records/"+id+"/comments", args); status != http.StatusCreated {
			t.Fatalf("POST %d", status)
		}
		if _, refusal := f.tool(t, "outsider", "save_comment", args); refusal != "" {
			t.Error(refusal)
		}
		if err := f.toolFor(t, "outsider", "save_comment", args); err != nil {
			t.Error(err)
		}
	}
}
