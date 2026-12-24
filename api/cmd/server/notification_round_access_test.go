package main

import (
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// One round of mail reads the workspace's teams once for all recipients. A
// change on another server between two of its mails still counts for the rest.
func TestMailRoundFollowsAccessChanges(t *testing.T) {
	captures := []string{""}
	if os.Getenv("FLOW_TEST_DATABASE_DRIVER") == "mysql" {
		captures = []string{store.RecordJournalCaptureApplication, store.RecordJournalCaptureTriggers}
	}
	for _, capture := range captures {
		t.Run("capture "+capture, func(t *testing.T) {
			p := newNoticePeersCapturing(t, capture)
			if got := p.peers.stores[0].RecordJournalCapture(); capture != "" && got != capture {
				t.Fatalf("changes are captured by %q", got)
			}
			host, sender := p.peers.first.URL, p.peers.servers[1]
			people := make([]domain.User, 3)
			for i := range people {
				_, people[i] = resourceAccessScaleJoin(t, p.scalePlatformFixture, "Round reader", idgen.New("round-reader")+"@example.com", "member")
			}
			for _, change := range []string{"none", "team made private", "removed from the private team"} {
				for _, mode := range []string{"single", "digest"} {
					t.Run(change+"/"+mode, func(t *testing.T) {
						access := "public"
						if change == "removed from the private team" {
							access = "private"
						}
						issue := p.issue(t, noticeMarker, access, p.data.Viewer)
						for _, user := range people {
							if access == "private" {
								if err := p.peers.stores[0].SetTeamMembership(t.Context(), p.data.Workspace.ID, issue.Team.ID, user.ID, "member", true); err != nil {
									t.Fatal(err)
								}
							}
							p.queue(t, user, mode, issue)
						}
						transport, mails := sender.mailer.transport, 0
						defer func() { sender.mailer.transport = transport }()
						sender.mailer.transport = func(from string, to []string, message []byte) error {
							if mails++; mails == 1 {
								switch change {
								case "team made private":
									if status := authRequestStatus(t, p.admin, http.MethodPatch, host+"/api/workspaces/"+p.workspace+"/teams/"+issue.Team.ID, map[string]any{"private": true}, p.workspace); status != http.StatusOK {
										t.Errorf("make the team private: %d", status)
									}
								case "removed from the private team":
									for _, user := range people {
										if status := authRequestStatus(t, p.admin, http.MethodPut, host+"/api/workspaces/"+p.workspace+"/teams/"+issue.Team.ID+"/members/"+user.ID, map[string]any{"member": false}, ""); status != http.StatusNoContent {
											t.Errorf("remove the member: %d", status)
										}
									}
								}
							}
							return transport(from, to, message)
						}
						want := 1
						if change == "none" {
							want = len(people)
						}
						if sent := p.send(t, 1, mode); len(sent) != want {
							t.Errorf("%d of %d mails were sent, want %d", len(sent), len(people), want)
						}
					})
				}
			}

			// What the teams cost is paid once; a failed read is not a denial.
			issue := p.issue(t, noticeMarker, "public", p.data.Viewer)
			ctx, end := p.peers.stores[1].WithRoundPolicy(t.Context(), p.workspace)
			defer end()
			counts := []int{}
			for _, user := range people {
				count := 0
				notice := domain.Notification{ID: "notice", SourceType: "issue", SourceID: issue.ID, IssueID: issue.ID}
				deliverable, err := sender.deliverableNotifications(store.WithSQLStatementObserver(ctx, func(string) { count++ }), p.workspace, user.ID, []domain.Notification{notice})
				if err != nil || !deliverable["notice"] {
					t.Fatal(deliverable, err)
				}
				counts = append(counts, count)
			}
			t.Logf("access statements of one round: %v", counts)
			if counts[1] > 3 || counts[2] > 3 {
				t.Errorf("the later recipients took %s statements, want at most 3 each", fmt.Sprint(counts[1:]))
			}
		})
	}
}

// The team that a queued message's issue was in when it was loaded makes the
// check cheaper. Right, wrong or missing, it never changes the answer.
func TestLoadedTeamNeverDecidesIssueAccess(t *testing.T) {
	p := newNoticePeers(t)
	host, service := p.peers.first.URL, p.peers.servers[0]
	share := func(issue domain.Issue, users ...domain.User) {
		permissions := []map[string]string{}
		for _, user := range users {
			permissions = append(permissions, map[string]string{"subjectType": "user", "subjectId": user.ID, "role": "viewer"})
		}
		authRequest[[]domain.IssuePermission](t, p.admin, http.MethodPut, host+"/api/issues/"+issue.ID+"/permissions", map[string]any{"permissions": permissions}, p.workspace, http.StatusOK)
	}
	membership := func(issue domain.Issue, user domain.User, member bool) {
		authRequest[any](t, p.admin, http.MethodPut, host+"/api/workspaces/"+p.workspace+"/teams/"+issue.Team.ID+"/members/"+user.ID, map[string]any{"member": member}, "", http.StatusNoContent)
	}
	under := func(parent domain.Issue) domain.Issue {
		child := p.issue(t, "Child", "private", p.data.Viewer)
		p.seed(t, func(data *domain.Bootstrap) {
			index := slices.IndexFunc(data.Issues, func(item domain.Issue) bool { return item.ID == child.ID })
			data.Issues[index].ParentID = &parent.ID
		})
		return child
	}
	public, own, left, hidden := p.issue(t, "Public", "public", p.data.Viewer), p.issue(t, "Own", "private", p.data.Viewer), p.issue(t, "Left", "private", p.data.Viewer), p.issue(t, "Hidden", "private", p.data.Viewer)
	shared, parent, trashed := p.issue(t, "Shared", "private", p.data.Viewer), p.issue(t, "Parent", "private", p.data.Viewer), p.issue(t, "Trashed parent", "private", p.data.Viewer)
	child, orphan := under(parent), under(trashed)
	_, member := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Hint member", idgen.New("hint-member")+"@example.com", "member")
	_, guest := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Hint guest", idgen.New("hint-guest")+"@example.com", "guest", own.Team.ID)
	membership(own, member, true)
	membership(left, member, true)
	membership(left, member, false)
	for _, issue := range []domain.Issue{shared, parent, trashed} {
		membership(issue, p.data.Viewer, true)
		share(issue, member, guest)
	}
	if status := authRequestStatus(t, p.admin, http.MethodDelete, host+"/api/issues/"+trashed.ID, nil, p.workspace); status >= 300 {
		t.Fatalf("delete the parent: %d", status)
	}
	issues := []domain.Issue{public, own, left, hidden, shared, parent, child, orphan}
	ids := []string{}
	for _, issue := range issues {
		ids = append(ids, issue.ID)
	}
	ask := func(user domain.User, loaded func(int) string, ids ...string) (visible, whole map[string]bool, statements int) {
		access, err := service.store.ResolveAccess(t.Context(), p.workspace, user.ID, nil)
		if err != nil {
			t.Fatal(err)
		}
		scope, _, err := service.store.ProjectDirectoryScope(access)
		if err != nil {
			t.Fatal(err)
		}
		hints := []domain.Issue{}
		for i, issue := range issues {
			hints = append(hints, domain.Issue{ID: issue.ID, Team: domain.Team{ID: loaded(i)}})
		}
		if whole, err = service.store.VisibleIssueRecordIDs(t.Context(), store.IssueRecordQuery{Workspace: p.workspace, Access: &scope}, ids); err != nil {
			t.Fatal(err)
		}
		if visible, err = service.visibleLoadedIssues(store.WithSQLStatementObserver(t.Context(), func(string) { statements++ }), p.workspace, scope, ids, hints); err != nil {
			t.Fatal(err)
		}
		return visible, whole, statements
	}
	hints := map[string]func(int) string{
		"right":          func(i int) string { return issues[i].Team.ID },
		"missing":        func(int) string { return "" },
		"moved since":    func(i int) string { return issues[(i+1)%len(issues)].Team.ID },
		"all in one":     func(int) string { return own.Team.ID },
		"all in no team": func(int) string { return hidden.Team.ID },
	}
	for _, person := range []struct {
		user domain.User
		want []domain.Issue
	}{{member, []domain.Issue{public, own, shared, parent, child}}, {guest, []domain.Issue{own, shared, parent, child}}} {
		for name, loaded := range hints {
			visible, whole, _ := ask(person.user, loaded, ids...)
			if !maps.Equal(visible, whole) {
				t.Errorf("%s, loaded teams %s: %v, the whole question gives %v", person.user.Name, name, visible, whole)
			}
			for _, issue := range issues {
				if issue.ID != orphan.ID && whole[issue.ID] != slices.ContainsFunc(person.want, func(want domain.Issue) bool { return want.ID == issue.ID }) {
					t.Errorf("%s: %s visible=%v", person.user.Name, issue.Title, whole[issue.ID])
				}
			}
		}
	}
	if visible, _, statements := ask(member, hints["right"], own.ID); !visible[own.ID] || statements != 1 {
		t.Errorf("an issue of the loaded team: visible=%v with %d statements, want 1", visible, statements)
	}
	if visible, _, statements := ask(member, hints["right"], hidden.ID); len(visible) != 0 || statements != 1 {
		t.Errorf("an issue of a team the person cannot see: %v with %d statements, want 1", visible, statements)
	}
}
