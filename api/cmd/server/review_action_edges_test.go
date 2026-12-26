package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func seedReviewAction(t *testing.T, f initiativeLinkFixture, seed func(*domain.Bootstrap)) {
	t.Helper()
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.review_action", "", nil, func(data *domain.Bootstrap) error {
		seed(data)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func connectedDecisionFixture(t *testing.T) (initiativeLinkFixture, *fakeGitHubReviews, domain.CodeReview) {
	t.Helper()
	host, name := reviewDecisionHost(t)
	f := newInitiativeLinkFixture(t)
	f.service.devLoopbackCodeHosts = true
	account := gitHubReviewFixture{t: t, github: host, host: name, repo: f.repository, viewer: f.data.Viewer, server: f.service}
	account.link("local-test-token")
	return f, host, domain.CodeReview{ID: "target", SlugID: "target-slug", Status: "open", Provider: domain.CodeHostGitHub,
		RepositoryOwner: "owner", RepositoryName: "repo", Number: 5, URL: host.URL + "/owner/repo/pull/5"}
}

func TestReviewLargeApprovalSavedOnce(t *testing.T) {
	f, host, target := connectedDecisionFixture(t)
	target.Description = strings.Repeat("a", 300<<10)
	seedReviewAction(t, f, func(data *domain.Bootstrap) {
		data.Reviews = []domain.CodeReview{target}
	})
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	db := openOutageVerificationDB(t, config)
	var rows int
	if err := db.QueryRowContext(t.Context(), pinnedRequestRebind(config.Driver,
		"SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='reviews'"), f.key).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("split review rows = %d, err = %v", rows, err)
	}
	w := f.serve(t.Context(), f.admin, "", http.MethodPost, "/api/reviews/target/submit", `{"decision":"approve"}`)
	if calls := host.snapshot(); len(calls) != 1 || !strings.HasPrefix(calls[0], "POST /repos/owner/repo/pulls/5/reviews ") {
		t.Fatalf("expected one approval, got %d host calls", len(calls))
	}
	var got domain.CodeReview
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.ID != target.ID || got.Status != "approved" || len(got.Events) != 1 || got.Events[0].Type != "approved" {
		t.Fatalf("approval response HTTP %d, status %q, events %d", w.Code, got.Status, len(got.Events))
	}
	data, ok := f.repository.BootstrapFor(f.key)
	if !ok || len(data.Reviews) != 1 || data.Reviews[0].Status != got.Status || len(data.Reviews[0].Events) != 1 || data.Reviews[0].Events[0].ID != got.Events[0].ID {
		t.Fatal("stored decision and event differ from the response")
	}
}

func TestReviewPatchLocksReviewBeforeIssue(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
		map[string]any{"title": "Linked issue", "teamId": f.public}, f.key, http.StatusCreated)
	seedReviewAction(t, f, func(data *domain.Bootstrap) {
		data.Reviews = []domain.CodeReview{{ID: "linked", Status: "open", IssueIDs: []string{issue.ID}}}
	})
	sqlite := platformDatabaseFixtureScaleDatabaseConfig(t).Driver == "sqlite"
	var mu sync.Mutex
	var order []string
	ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
		if !sqlite && !strings.Contains(q, "FOR UPDATE") {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasPrefix(q, "SELECT record_key FROM workspace_metadata_records") && len(args) >= 3 && args[1] == "reviews" && args[2] == "linked":
			order = append(order, "review")
		case strings.Contains(q, " FROM issue_records ") && slices.Contains(args, any(issue.ID)) && (!sqlite || strings.HasPrefix(q, "SELECT id,collection_order,data FROM ")):
			order = append(order, "issue")
		}
	})
	w := f.serve(ctx, f.admin, "", http.MethodPatch, "/api/reviews/linked", `{"title":"Edited"}`)
	mu.Lock()
	defer mu.Unlock()
	if w.Code != http.StatusOK || slices.Index(order, "review") != 0 || slices.Index(order, "issue") < 1 {
		t.Fatalf("PATCH HTTP %d, row order %v", w.Code, order)
	}
}

func TestReviewCommentWithManyConnections(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	connectReviewFixture(t, f.scalePlatformFixture)
	seedReviewAction(t, f, func(data *domain.Bootstrap) {
		var others []domain.IntegrationConnection
		for i := range 50 {
			others = append(others, domain.IntegrationConnection{ID: fmt.Sprintf("other-%d", i), Provider: domain.CodeHostGitHub, Status: "disconnected"})
		}
		data.IntegrationConnections = append(others, data.IntegrationConnections...)
	})
	got := authRequest[domain.CodeReview](t, f.admin, http.MethodPost, f.host.URL+"/api/reviews/connected/comments",
		map[string]string{"body": "Looks good"}, f.key, http.StatusCreated)
	if len(got.Events) != 1 || got.Events[0].Body != "Looks good" || got.Events[0].Remote == nil || got.Events[0].Sync != nil {
		t.Fatal("expected one comment posted through the connected account")
	}
}

func TestReviewMergeUsesCanonicalID(t *testing.T) {
	f, host, target := connectedDecisionFixture(t)
	seedReviewAction(t, f, func(data *domain.Bootstrap) {
		data.Reviews = []domain.CodeReview{{ID: "earlier", SlugID: target.ID, Status: "open"}, target}
	})
	w := f.serve(t.Context(), f.admin, "", http.MethodPatch, "/api/reviews/target", `{"status":"merged"}`)
	if calls := host.snapshot(); len(calls) != 1 || !strings.HasPrefix(calls[0], "PUT /repos/owner/repo/pulls/5/merge ") {
		t.Fatalf("expected one merge, got %d host calls", len(calls))
	}
	var got domain.CodeReview
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.ID != target.ID || got.Status != "merged" {
		t.Fatalf("merge HTTP %d, review %q, status %q", w.Code, got.ID, got.Status)
	}
	data, ok := f.repository.BootstrapFor(f.key)
	if !ok || len(data.Reviews) != 2 || data.Reviews[0].Status != "open" || len(data.Reviews[0].Events) != 0 || data.Reviews[1].ID != target.ID || data.Reviews[1].Status != "merged" || len(data.Reviews[1].Events) != 1 {
		t.Fatal("expected only the host review to have the merge and its event")
	}
}

func TestReviewDetailInlineFavorites(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	member, user := f.join(t, "Reader", "member", f.public)
	seedReviewAction(t, f, func(data *domain.Bootstrap) {
		data.Reviews = []domain.CodeReview{{ID: "first", Status: "open"}, {ID: "second", Status: "open"}}
		data.Favorites = []domain.Favorite{
			{ID: strings.Repeat("x", 192), UserID: f.data.Viewer.ID, ResourceType: "review", ResourceID: "first"},
			{ID: "own", UserID: user.ID, ResourceType: "review", ResourceID: "second"},
		}
	})
	db := rtSQL(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	defer db.Close()
	storedInline(t, f, db, "favorites")
	for _, id := range []string{"first", "second"} {
		got := authRequest[domain.CodeReview](t, member, http.MethodGet, f.host.URL+"/api/reviews/"+id, nil, f.key, http.StatusOK)
		if got.ID != id || got.Favorite != (id == "second") {
			t.Errorf("review %q, reader favorite %t", got.ID, got.Favorite)
		}
	}
}
