package main

import (
	"context"
	"testing"

	"flow/api/internal/coding"
	"flow/api/internal/domain"
)

func TestCodingApprovalSkipsUnrelatedIssues(t *testing.T) {
	f, check := noticeWriteFixture(t)
	ws := f.data.Workspace.URLKey
	n := &codingTriggerNotifier{s: f.service}
	for _, tc := range []struct{ name, issue, requested string }{
		{"issue", noticeIssue, ""}, {"request", "", noticeIssue}, {"anchor", "", ""},
	} {
		session := domain.CodingSession{ID: "approval-" + tc.name, WorkspaceKey: ws, IssueID: tc.issue, AgentSessionID: "anchor-" + tc.name}
		request := coding.TriggerStartRequest{IssueID: tc.requested, Title: "Original", Prompt: "Review this"}
		for range 2 {
			check(func(ctx context.Context) {
				if err := n.ApprovalRequested(ctx, session, request); err != nil {
					t.Fatal(err)
				}
			})
			request.Title = "Retry"
		}
		data, ok := f.repository.BootstrapFor(ws)
		var count int
		for _, item := range data.Notifications {
			if item.SourceID == session.AgentSessionID && item.RecipientID == f.data.Viewer.ID {
				count++
				if item.Type != notificationCodingApproval || item.Title != "Original" || item.IssueID != tc.issue {
					t.Errorf("%s: approval changed on retry", tc.name)
				}
			}
		}
		if !ok || count != 1 {
			t.Fatalf("%s: got %d approval notifications for owner", tc.name, count)
		}
	}
}
