package main

import (
	"encoding/json"
	"errors"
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

func TestReviewPreviewExactID(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	seedReviewAction(t, f, func(data *domain.Bootstrap) {
		data.Reviews = []domain.CodeReview{{ID: "first", SlugID: "target", Status: "open"}, {ID: "target", SlugID: "alias", Status: "open"}}
	})
	for _, ref := range []string{"target", "alias"} {
		data, err := f.repository.ReviewEditMetadata(t.Context(), f.key, ref, "", nil, true, false)
		if err != nil || len(data.Reviews) != 1 || data.Reviews[0].ID != "target" {
			t.Fatalf("local review %q did not resolve to target, err=%v", ref, err)
		}
	}
	for _, tc := range []struct{ method, suffix, body string }{
		{http.MethodGet, "", ""},
		{http.MethodPut, "/previews", `{"state":"pending"}`},
		{http.MethodPost, "/reactions", `{"emoji":"ok"}`},
		{http.MethodPatch, "", `{"favorite":true}`},
	} {
		w := f.serve(t.Context(), f.admin, "", tc.method, "/api/reviews/target"+tc.suffix, tc.body)
		var got domain.CodeReview
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.ID != "target" {
			t.Errorf("%s %s returned HTTP %d, review %q", tc.method, tc.suffix, w.Code, got.ID)
		}
	}
	data, ok := f.repository.BootstrapFor(f.key)
	if !ok || len(data.Reviews) != 2 || len(data.Reviews[0].Previews) != 0 || len(data.Reviews[1].Previews) != 1 || reviewIndex(data, "alias") != 1 {
		t.Fatal("expected the preview only on the selected review")
	}
}

func TestReviewSyncExactID(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	connectReviewFixture(t, f.scalePlatformFixture)
	seedReviewAction(t, f, func(data *domain.Bootstrap) {
		data.Reviews = append([]domain.CodeReview{{ID: "first", SlugID: "connected", Status: "open"}}, data.Reviews...)
	})
	for _, large := range []bool{false, true} {
		if large {
			seedReviewAction(t, f, func(data *domain.Bootstrap) {
				data.Reviews[1].Description = strings.Repeat("x", 300<<10)
				data.Reviews[1].Files = nil
			})
		}
		got := authRequest[domain.CodeReview](t, f.admin, http.MethodPost, f.host.URL+"/api/reviews/connected/sync", map[string]bool{"force": true}, f.key, http.StatusOK)
		data, ok := f.repository.BootstrapFor(f.key)
		if !ok || got.ID != "connected" || len(got.Files) != 3 || data.Reviews[0].SyncedAt != nil || len(data.Reviews[0].Files) != 0 || data.Reviews[1].ID != got.ID || len(data.Reviews[1].Files) != 3 {
			t.Fatalf("sync did not update only the selected review (large=%t)", large)
		}
	}
}

func TestReviewApprovalEventPageBudget(t *testing.T) {
	f, host, target := connectedDecisionFixture(t)
	target.Description = strings.Repeat("x", 220<<10)
	seedReviewAction(t, f, func(data *domain.Bootstrap) { data.Reviews = []domain.CodeReview{target} })
	scope := reviewWriteScope(target.ID)
	scope.Read = []store.RecordKey{{Kind: "userSettings", ID: f.data.Viewer.ID}, {Kind: "users", ID: f.data.Viewer.ID}}
	if _, ok, err := f.repository.WorkspaceMetadataFieldsScoped(t.Context(), f.key, scope, "workspace"); err != nil || !ok {
		t.Fatalf("preflight ok=%t err=%v", ok, err)
	}
	body := strings.Repeat("b", 48<<10)
	w := f.serve(t.Context(), f.admin, "", http.MethodPost, "/api/reviews/target/submit", `{"decision":"approve","body":"`+body+`"}`)
	if calls := host.snapshot(); len(calls) != 1 || !strings.HasPrefix(calls[0], "POST /repos/owner/repo/pulls/5/reviews ") {
		t.Fatalf("expected one approval, got %d calls", len(calls))
	}
	data, ok := f.repository.BootstrapFor(f.key)
	if w.Code != http.StatusOK || !ok || len(data.Reviews) != 1 || data.Reviews[0].Status != "approved" || len(data.Reviews[0].Events) != 1 || data.Reviews[0].Events[0].Body != body {
		t.Fatalf("expected one stored approval with its body, HTTP %d", w.Code)
	}
}

func TestReviewLargeSyncedDiscussion(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	host := connectReviewFixture(t, f.scalePlatformFixture)
	host.mu.Lock()
	for i := range 10 {
		host.files["7"] = append(host.files["7"], map[string]any{"filename": fmt.Sprintf("part-%d", i), "status": "modified", "patch": strings.Repeat("x", 30<<10)})
	}
	host.mu.Unlock()
	base := f.host.URL + "/api/reviews/connected"
	review := authRequest[domain.CodeReview](t, f.admin, http.MethodPost, base+"/sync", map[string]bool{"force": true}, f.key, http.StatusOK)
	if len(review.Files) != 10 || len(review.Files[0].Patch) != 30<<10 {
		t.Fatal("expected 300 KiB of synced patches")
	}
	root := slices.IndexFunc(review.Events, func(e domain.ReviewEvent) bool {
		return e.ParentID == "" && !e.Resolved && e.Remote != nil && e.Remote.ThreadID != "" && e.Path != ""
	})
	if root < 0 {
		t.Fatal("missing open thread")
	}
	thread := review.Events[root].ID
	for _, action := range []string{"comment", "resolve", "reopen"} {
		t.Run(action, func(t *testing.T) {
			before := len(host.writes())
			method, path, body, status := http.MethodPost, base+"/comments", map[string]any{"body": "Confirmed"}, http.StatusCreated
			if action != "comment" {
				method, path, body, status = http.MethodPatch, path+"/"+thread, map[string]any{"resolved": action == "resolve"}, http.StatusOK
			}
			got := authRequest[domain.CodeReview](t, f.admin, method, path, body, f.key, status)
			if len(host.writes()) != before+1 {
				t.Fatal("expected exactly one host write")
			}
			stored := authRequest[domain.CodeReview](t, f.admin, http.MethodGet, base, nil, f.key, http.StatusOK)
			for _, row := range []domain.CodeReview{got, stored} {
				event := findReviewEvent(t, row, thread)
				if action == "comment" {
					event = row.Events[len(row.Events)-1]
					if event.Body != "Confirmed" || len(row.Events) != len(review.Events)+1 {
						t.Fatal("expected one new comment")
					}
				} else if event.Resolved != (action == "resolve") {
					t.Fatal("unexpected thread state")
				}
				if event.Remote == nil || event.Sync != nil {
					t.Fatal("expected confirmed write-back")
				}
			}
		})
	}
	t.Run("write-back", func(t *testing.T) {
		const id = "pending-comment"
		seedReviewAction(t, f, func(data *domain.Bootstrap) {
			index := slices.IndexFunc(data.Reviews, func(row domain.CodeReview) bool { return row.ID == review.ID })
			data.Reviews[index].Events = append(data.Reviews[index].Events, domain.ReviewEvent{
				ID: id, Type: "commented", Body: "Ready", Actor: f.data.Viewer, Sync: &domain.ReviewEventSync{State: "pending", Op: "create"},
			})
		})
		data, ok := f.repository.BootstrapFor(f.key)
		remote, err := f.service.reviewRemoteFor(t.Context(), data, review, false)
		if !ok || err != nil || remote == nil {
			t.Fatal("missing connected review host")
		}
		before := len(host.writes())
		got, err := f.service.writeBackReviewChange(workspaceFixtureContext(t.Context()), f.key, remote, review.ID, id)
		if err != nil || len(host.writes()) != before+1 {
			t.Fatalf("expected one write-back, err=%v", err)
		}
		stored := authRequest[domain.CodeReview](t, f.admin, http.MethodGet, base, nil, f.key, http.StatusOK)
		for _, row := range []domain.CodeReview{got, stored} {
			if event := findReviewEvent(t, row, id); event.Sync != nil || event.Remote == nil {
				t.Fatal("missing write-back result")
			}
		}
	})
}

func TestReviewDiscussionDecodeAllowance(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	host := connectReviewFixture(t, f.scalePlatformFixture)
	ctx := store.WithScopedSelectionWrite(workspaceFixtureContext(t.Context()))
	calls := 0
	err := f.repository.MutateWorkspaceScopedWithFallback(ctx, f.key, "review.commented", "connected", nil, reviewWriteScope("connected"), func(*domain.Bootstrap) error {
		calls++
		return store.ErrMetadataWorkBudget
	})
	if !errors.Is(err, store.ErrMetadataWorkBudget) || calls != 1 {
		t.Fatalf("expected one attempt for an ordinary work refusal, got %d, err=%v", calls, err)
	}
	seedReviewAction(t, f, func(data *domain.Bootstrap) {
		index := slices.IndexFunc(data.Reviews, func(review domain.CodeReview) bool { return review.ID == "connected" })
		data.Reviews[index].Description = strings.Repeat("x", 2<<20)
	})
	base := f.host.URL + "/api/reviews/connected"
	got := authRequest[domain.CodeReview](t, f.admin, http.MethodPost, base+"/comments", map[string]string{"body": "Confirmed"}, f.key, http.StatusCreated)
	stored := authRequest[domain.CodeReview](t, f.admin, http.MethodGet, base, nil, f.key, http.StatusOK)
	if len(host.writes()) != 1 {
		t.Fatal("expected one host write")
	}
	for _, row := range []domain.CodeReview{got, stored} {
		if len(row.Events) != 1 || row.Events[0].Body != "Confirmed" || row.Events[0].Remote == nil || row.Events[0].Sync != nil {
			t.Fatal("expected one confirmed comment")
		}
	}
}
