package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"flow/api/internal/domain"
)

func TestIssueBatchPeopleWork(t *testing.T) {
	useProductionAggregateLookups(t)
	for _, tc := range []struct {
		name       string
		people     int
		subscribed bool
	}{
		{"creators", 800, false},
		{"subscribers", 800, true},
		{"full-directory", 1000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const size = 1000
			// Disjoint rows per edit. Three more rows per group give single
			// edits for an ordinary subscriber, a muted one and the actor.
			const stride = size + 3
			var actor, muted, ordinary int
			count := 5
			if tc.people == size {
				count = 1
			}
			f := seedReferenceRows(t, count*stride, 1, tc.people, referenceSeedOptions{
				seedWorkspace: func(d *domain.Bootstrap, viewer domain.User, ids []string) {
					actor = slices.Index(ids, viewer.ID)
					muted, ordinary = (actor+1)%len(ids), (actor+2)%len(ids)
					p := defaultPreferences(ids[muted])
					p.Inbox.Enabled = false
					d.NotificationPreferences[p.UserID] = p
				},
				editIssue: func(n int, issue *domain.Issue, users []domain.User) {
					i := n % stride
					if i >= size {
						i = []int{ordinary, muted, actor}[i-size]
					}
					i %= len(users)
					issue.Creator = users[(i+1)%len(users)]
					if tc.subscribed {
						issue.SubscriberIDs = []string{users[i].ID}
						issue.Assignee = &users[(i+2)%len(users)]
					}
				},
			})
			assignee := f.data.Viewer.ID
			if tc.subscribed {
				assignee = "" // Change every existing assignment.
			}
			priority, project := 2, "reference-project-0000"
			labels := []string{f.data.Labels[0].ID}
			edits := []struct {
				name   string
				update domain.IssueUpdateInput
				check  func(domain.Issue) bool
			}{
				{"priority", domain.IssueUpdateInput{Priority: &priority}, func(i domain.Issue) bool { return i.Priority == priority }},
				{"status", domain.IssueUpdateInput{StateID: &f.data.States[1].ID}, func(i domain.Issue) bool { return i.State.ID == f.data.States[1].ID }},
				{"assignee", domain.IssueUpdateInput{AssigneeID: &assignee}, func(i domain.Issue) bool {
					return i.Assignee == nil && assignee == "" || i.Assignee != nil && i.Assignee.ID == assignee
				}},
				{"labels", domain.IssueUpdateInput{LabelIDs: &labels}, func(i domain.Issue) bool { return len(i.Labels) == 1 && i.Labels[0].ID == labels[0] }},
				{"project", domain.IssueUpdateInput{ProjectID: &project}, func(i domain.Issue) bool { return i.Project != nil && i.Project.ID == project }},
			}
			for group, edit := range edits[:count] {
				t.Run(edit.name, func(t *testing.T) {
					start := group * stride
					ids := make([]string, size)
					for i := range ids {
						ids[i] = referenceIssue(start + i)
					}
					r := f.request(t, http.MethodPost, rowAuthorizationPath, domain.BatchIssueUpdateInput{IssueIDs: ids, Update: edit.update})
					w := httptest.NewRecorder()
					base := f.repository.MetadataWorkUsedForTesting()
					room := f.repository.MetadataWorkLimitForTesting() - base
					f.repository.MetadataWorkPeakForTesting()
					f.host.Config.Handler.ServeHTTP(w, r)
					peak := f.repository.MetadataWorkPeakForTesting() - base
					t.Logf("%s people=%d issues=%d peak=%d free=%d", f.db.driver, tc.people, size, peak, room)
					var got []domain.Issue
					if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || len(got) != size {
						t.Fatalf("HTTP %d issues=%d", w.Code, len(got))
					}
					limit := room * 3 / 4
					if tc.subscribed {
						// Keep the complete comparison clone, including each recipient's channel maps.
						limit = room * 7 / 8
					}
					if peak <= 0 || peak > limit {
						t.Errorf("peak work %d outside 1..%d", peak, limit)
					}
					for i, issue := range got {
						if issue.ID != ids[i] || issue.Version != 2 || issue.Creator.ID != f.people[(i+1)%tc.people] || !edit.check(issue) {
							t.Fatalf("unexpected issue %d: %s version %d", i, issue.ID, issue.Version)
						}
					}
					for i := range 3 {
						path := "/api/issue-records/" + referenceIssue(start+size+i)
						single := httptest.NewRecorder()
						f.host.Config.Handler.ServeHTTP(single, f.request(t, http.MethodPatch, path, edit.update))
						if single.Code != http.StatusOK {
							t.Fatalf("single edit %d: HTTP %d", i, single.Code)
						}
					}
					rows, err := f.db.Query("SELECT resource_id,owner_id FROM workspace_content_records WHERE workspace_key=? AND kind='notification' AND resource_id BETWEEN ? AND ?", f.data.Workspace.URLKey, ids[0], referenceIssue(start+stride-1))
					if err != nil {
						t.Fatal(err)
					}
					defer rows.Close()
					notified := map[string][]string{}
					for rows.Next() {
						var issue, user string
						if err := rows.Scan(&issue, &user); err != nil {
							t.Fatal(err)
						}
						notified[issue] = append(notified[issue], user)
					}
					if err := rows.Err(); err != nil {
						t.Fatal(err)
					}
					for i, id := range ids {
						control := 0
						switch i % tc.people {
						case muted:
							control = 1
						case actor:
							control = 2
						}
						want := len(notified[referenceIssue(start+size+control)])
						recipient := assignee
						if tc.subscribed {
							recipient = f.people[i%tc.people]
						}
						expected := 0
						if tc.subscribed && control == 0 || !tc.subscribed && edit.name == "assignee" {
							expected = 1
						}
						if want != expected || want != len(notified[id]) || want == 1 && notified[id][0] != recipient {
							t.Fatalf("issue %d notified %v, single count %d", i, notified[id], want)
						}
					}
				})
			}
		})
	}
}
