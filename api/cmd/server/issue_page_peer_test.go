package main

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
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
	if base.Code != http.StatusForbidden || denied.Code != base.Code || denied.Body.String() != base.Body.String() {
		t.Fatalf("hidden target: installed %d, held %d", base.Code, denied.Code)
	}
	revokeBrowserPeerRead(t, p, client, user, "/api/issue-records/{id}/similar", path, p.peer.getIssueRecordSimilar, "page-second")
}
