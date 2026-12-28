package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func issuePagePeer(t *testing.T, seed func(*domain.Bootstrap)) (syncChangesPair, *http.Client, domain.User) {
	t.Helper()
	p := newBrowserPeer(t)
	team := p.data.Teams[0]
	client, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Reader", idgen.New("pages-")+"@example.test", "member", team.ID)
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), p.data.Workspace.URLKey, "test.pages", "", nil, func(data *domain.Bootstrap) error {
		private := data.Teams[slices.IndexFunc(data.Teams, func(team domain.Team) bool { return team.ID == p.private })]
		now := time.Now().UTC()
		target := domain.Issue{ID: "page-first", Identifier: team.Key + "-901", Number: 901, Title: "Orchard harvest forecast", Team: team, Creator: data.Viewer, State: data.States[0], CreatedAt: now, UpdatedAt: now}
		match, other, hidden := target, target, target
		match.ID, match.Identifier, match.Number = "page-second", team.Key+"-902", 902
		other.ID, other.Identifier, other.Number, other.Title = "page-third", team.Key+"-903", 903, "Orchard harvest calendar"
		hidden.ID, hidden.Identifier, hidden.Number, hidden.Team = "page-hidden", private.Key+"-904", 904, private
		data.Issues = append(data.Issues, target, match, other, hidden)
		if seed != nil {
			seed(data)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return p, client, user
}

func compareIssuePeerPage(t *testing.T, p syncChangesPair, handler http.Handler, client *http.Client, path, want string, hidden ...string) *httptest.ResponseRecorder {
	t.Helper()
	base := browserPeerGET(t, p, p.host.Config.Handler, client, path)
	held := checkBrowserPeerPage(t, p, handler, client, path, want, hidden...)
	if base.Code != http.StatusOK || base.Body.String() != held.Body.String() {
		t.Fatalf("%s differs from installed response (status %d)", path, base.Code)
	}
	return held
}

func TestIssueSimilarDuringPeerLag(t *testing.T) {
	p, client, user := issuePagePeer(t, nil)
	handler := holdBrowserPeer(t, p)
	const path = "/api/issue-records/page-first/similar?limit=5"
	w := compareIssuePeerPage(t, p, handler, client, path, "page-second", "page-hidden", "page-first")
	got := decodeRecorder[struct{ Results []similarIssueResult }](t, w, http.StatusOK)
	if len(got.Results) < 2 || got.Results[0].Issue.ID != "page-second" || got.Results[1].Issue.ID != "page-third" {
		t.Fatal("unexpected similar issue order")
	}
	const hidden = "/api/issue-records/page-hidden/similar?limit=5"
	base := browserPeerGET(t, p, p.host.Config.Handler, client, hidden)
	denied := browserPeerGET(t, p, handler, client, hidden)
	if base.Code != http.StatusForbidden || denied.Code != base.Code || !sameBrowserPeerBody(t, base, denied) {
		t.Fatalf("hidden target: installed %d, held %d", base.Code, denied.Code)
	}
	revokeBrowserPeerRead(t, p, client, user, "/api/issue-records/{id}/similar", path, p.peer.getIssueRecordSimilar, "page-second")
}

func TestIssueStatusHistoryDuringPeerLag(t *testing.T) {
	p, client, user := issuePagePeer(t, func(data *domain.Bootstrap) {
		if data.Activities == nil {
			data.Activities = map[string][]domain.ActivityEvent{}
		}
		first := &data.Issues[slices.IndexFunc(data.Issues, func(issue domain.Issue) bool { return issue.ID == "page-first" })]
		hidden := data.Issues[slices.IndexFunc(data.Issues, func(issue domain.Issue) bool { return issue.ID == "page-hidden" })]
		first.State = domain.WorkflowState{ID: "page-active", Name: "Active", Type: "started", TeamID: first.Team.ID}
		data.States = append(data.States, first.State, domain.WorkflowState{ID: "page-previous", Name: "Previous", Type: "backlog", TeamID: hidden.Team.ID})
		now := time.Now().UTC()
		data.Activities["page-first"] = []domain.ActivityEvent{{
			ID: "page-change", Type: "issue.updated", Actor: data.Viewer, CreatedAt: now,
			Metadata: domain.ActivityMetadata{"stateBeforeId": "page-previous", "stateId": first.State.ID},
		}}
		second := &data.Issues[slices.IndexFunc(data.Issues, func(issue domain.Issue) bool { return issue.ID == "page-second" })]
		second.State = first.State
		data.Activities[second.ID] = []domain.ActivityEvent{{
			ID: "page-created", Type: "issue.created", Actor: data.Viewer, CreatedAt: now,
			Metadata: domain.ActivityMetadata{"stateId": second.State.ID},
		}, {
			ID: "page-leave", Type: "issue.updated", Actor: data.Viewer, CreatedAt: now.Add(time.Minute),
			Metadata: domain.ActivityMetadata{"stateBeforeId": second.State.ID, "stateBeforeType": "backlog", "stateId": "page-wait", "stateType": "unstarted"},
		}, {
			ID: "page-return", Type: "issue.updated", Actor: data.Viewer, CreatedAt: now.Add(2 * time.Minute),
			Metadata: domain.ActivityMetadata{"stateBeforeId": "page-wait", "stateBeforeType": "started", "stateId": second.State.ID},
		}}
		data.Activities["page-third"] = []domain.ActivityEvent{{
			ID: "page-earlier-change", Type: "issue.updated", Actor: data.Viewer, CreatedAt: now,
			Metadata: domain.ActivityMetadata{"stateBeforeId": "page-planned", "stateBeforeType": "unstarted", "stateId": "page-review", "stateType": "started"},
		}, {
			ID: "page-later-change", Type: "issue.updated", Actor: data.Viewer, CreatedAt: now.Add(time.Minute),
			Metadata: domain.ActivityMetadata{"stateBeforeId": "page-review", "stateId": data.States[0].ID, "stateType": data.States[0].Type},
		}}
	})
	groupClient, groupUser := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Group reader", idgen.New("groups-")+"@example.test", "member", p.data.Teams[0].ID)
	handler := holdBrowserPeer(t, p)
	const path = "/api/issue-records?projection=list&includeStatusHistory=true&q=Orchard&sort=title&limit=2&includeTotal=true"
	w := compareIssuePeerPage(t, p, handler, client, path, "page-previous", "page-hidden", "page-second")
	got := decodeRecorder[struct {
		store.IssueRecordPage
		StatusIntervals map[string][]store.IssueStatusInterval
	}](t, w, http.StatusOK)
	intervals := got.StatusIntervals["page-first"]
	if got.Total != 3 || got.NextCursor == "" || len(got.StatusIntervals) != 2 || len(intervals) != 2 || intervals[0].StateID != "page-previous" ||
		intervals[0].StateType != "" || intervals[1].StateType != "started" ||
		intervals[0].ExitedAt == nil || !intervals[0].ExitedAt.Equal(intervals[1].EnteredAt) {
		t.Fatal("expected a paged status transition")
	}
	recorded := got.StatusIntervals["page-third"]
	if len(recorded) != 3 || recorded[0].StateType != "unstarted" || recorded[1].StateType != "started" {
		t.Fatal("expected the recorded types of both earlier states")
	}
	next := compareIssuePeerPage(t, p, handler, client, path+"&cursor="+url.QueryEscape(got.NextCursor), "page-second", "page-first", "page-hidden", "page-third")
	t.Run("ReenteredState", func(t *testing.T) {
		page := decodeRecorder[struct {
			StatusIntervals map[string][]store.IssueStatusInterval
		}](t, next, http.StatusOK)
		history := page.StatusIntervals["page-second"]
		if len(history) != 3 || history[0].StateType != "backlog" || history[1].StateType != "unstarted" ||
			history[2].StateType != "started" || history[2].StateID != history[0].StateID || history[2].ExitedAt != nil {
			t.Fatalf("reentered state intervals: %+v", history)
		}
	})
	const groups = "/api/issue-records/groups?includeStatusHistory=true&q=Orchard&groupBy=team"
	compareIssuePeerPage(t, p, handler, groupClient, groups, `"count":3`, p.private)
	revokeBrowserPeerRead(t, p, groupClient, groupUser, "/api/issue-records/groups", groups, p.peer.listIssueRecordGroups, p.data.Teams[0].ID)
	revokeBrowserPeerRead(t, p, client, user, "/api/issue-records", path, p.peer.listIssueRecords, "page-previous")
}

func TestIssueReleasePagesDuringPeerLag(t *testing.T) {
	p, client, user := issuePagePeer(t, func(data *domain.Bootstrap) {
		data.Releases = append(data.Releases,
			domain.Release{ID: "page-release", SlugID: "orchard", Name: "Orchard", IssueIDs: []string{"page-second", "page-hidden", "page-first"}},
			domain.Release{ID: "other-release", SlugID: "calendar", Name: "Calendar", IssueIDs: []string{"page-third", "page-first"}})
	})
	groupClient, groupUser := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Group reader", idgen.New("groups-")+"@example.test", "member", p.data.Teams[0].ID)
	handler := holdBrowserPeer(t, p)
	const path = "/api/issue-records?projection=list&releaseId=page-release&limit=1&sort=title&includeTotal=true"
	w := compareIssuePeerPage(t, p, handler, client, path, "page-first", "page-hidden", "page-second", "page-third")
	page := decodeRecorder[store.IssueRecordPage](t, w, http.StatusOK)
	if page.Total != 2 || len(page.Items) != 1 || page.NextCursor == "" {
		t.Fatal("expected two visible release issues across two pages")
	}
	next := path + "&cursor=" + url.QueryEscape(page.NextCursor)
	compareIssuePeerPage(t, p, handler, client, next, "page-second", "page-first", "page-third", "page-hidden")
	compareIssuePeerPage(t, p, handler, client, "/api/issue-records?projection=list&releaseId=orchard&includeStatusHistory=true", "statusIntervals", "page-third", "page-hidden")
	compareIssuePeerPage(t, p, handler, client, "/api/issue-records?projection=list&releaseId=unknown&includeTotal=true", `"total":0`, "page-first")
	const groups = "/api/issue-records/groups?groupBy=team&releaseId=orchard,other-release&aggregate=estimatePoints"
	compareIssuePeerPage(t, p, handler, groupClient, groups, `"count":3`, p.private)
	if err := p.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), p.data.Workspace.URLKey, "test.release", "", nil, func(data *domain.Bootstrap) error {
		for i := range data.Releases {
			if data.Releases[i].ID == "page-release" {
				data.Releases[i].IssueIDs = []string{"page-third"}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, h := range []http.Handler{p.host.Config.Handler, handler} {
		if changed := browserPeerGET(t, p, h, client, next); changed.Code != http.StatusBadRequest {
			t.Fatalf("cursor after release membership changed: %d", changed.Code)
		}
	}
	compareIssuePeerPage(t, p, handler, client, path, "page-third", "page-first", "page-second")
	compareIssuePeerPage(t, p, handler, groupClient, groups, `"count":2`, p.private)
	revokeBrowserPeerRead(t, p, groupClient, groupUser, "/api/issue-records/groups", groups, p.peer.listIssueRecordGroups, p.data.Teams[0].ID)
	revokeBrowserPeerRead(t, p, client, user, "/api/issue-records", path, p.peer.listIssueRecords, "page-third")
}

func TestIssueStatusHistoryMemberStateTypes(t *testing.T) {
	p, client, _ := issuePagePeer(t, func(data *domain.Bootstrap) {
		issue := data.Issues[slices.IndexFunc(data.Issues, func(i domain.Issue) bool { return i.ID == "page-first" })]
		data.States = append(data.States,
			domain.WorkflowState{ID: "early", TeamID: issue.Team.ID, Name: "Early", Type: "backlog"},
			domain.WorkflowState{ID: "middle", TeamID: issue.Team.ID, Name: "Middle", Type: "started"})
		if data.Activities == nil {
			data.Activities = map[string][]domain.ActivityEvent{}
		}
		data.Activities[issue.ID] = []domain.ActivityEvent{
			{ID: "start", Type: "issue.updated", Actor: data.Viewer, CreatedAt: issue.CreatedAt.Add(time.Minute),
				Metadata: domain.ActivityMetadata{"stateBeforeId": "early", "stateId": "middle"}},
			{ID: "finish", Type: "issue.updated", Actor: data.Viewer, CreatedAt: issue.CreatedAt.Add(2 * time.Minute),
				Metadata: domain.ActivityMetadata{"stateBeforeId": "middle", "stateId": issue.State.ID}},
		}
	})
	const path = "/api/issue-records?projection=list&includeStatusHistory=true&q=Orchard"
	w := compareIssuePeerPage(t, p, holdBrowserPeer(t, p), client, path, "page-first", "page-hidden")
	page := decodeRecorder[struct {
		StatusIntervals map[string][]store.IssueStatusInterval
	}](t, w, http.StatusOK)
	if got := page.StatusIntervals["page-first"]; len(got) != 3 || got[0].StateType != "backlog" || got[1].StateType != "started" {
		t.Fatalf("member status history: %+v", got)
	}
}

func TestIssueStatusHistorySharedIssue(t *testing.T) {
	p, client, user := issuePagePeer(t, func(data *domain.Bootstrap) {
		issue := data.Issues[slices.IndexFunc(data.Issues, func(i domain.Issue) bool { return i.ID == "page-hidden" })]
		data.States = append(data.States,
			domain.WorkflowState{ID: "team-early", TeamID: issue.Team.ID, Name: "Early", Type: "backlog"},
			domain.WorkflowState{ID: "team-mid", TeamID: issue.Team.ID, Name: "Middle", Type: "started"},
			domain.WorkflowState{ID: "common", Name: "Common", Type: "unstarted"})
		if data.Activities == nil {
			data.Activities = map[string][]domain.ActivityEvent{}
		}
		data.Activities[issue.ID] = []domain.ActivityEvent{
			{ID: "first", Type: "issue.updated", Actor: data.Viewer, CreatedAt: issue.CreatedAt.Add(time.Minute),
				Metadata: domain.ActivityMetadata{"stateBeforeId": "team-early", "stateId": "team-mid"}},
			{ID: "second", Type: "issue.updated", Actor: data.Viewer, CreatedAt: issue.CreatedAt.Add(2 * time.Minute),
				Metadata: domain.ActivityMetadata{"stateBeforeId": "team-mid", "stateId": "common"}},
		}
	})
	f := parentRelationFixture{initiativeLinkFixture: initiativeLinkFixture{scalePlatformFixture: p.scalePlatformFixture, key: p.data.Workspace.URLKey}, user: user}
	f.share(t, "page-hidden", "viewer")
	const path = "/api/issue-records?projection=list&includeStatusHistory=true&q=Orchard"
	w := compareIssuePeerPage(t, p, holdBrowserPeer(t, p), client, path, "page-hidden")
	page := decodeRecorder[struct {
		StatusIntervals map[string][]store.IssueStatusInterval
	}](t, w, http.StatusOK)
	if got := page.StatusIntervals["page-hidden"]; len(got) != 3 || got[0].StateType != "" || got[1].StateType != "" || got[2].StateType != "unstarted" {
		t.Fatalf("shared issue status history: %+v", got)
	}
}
