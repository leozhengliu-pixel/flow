package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

const unrelatedReviewPrefix = "review-unrelated-"

type reviewEditRead struct {
	query string
	args  []any
}

// The observer runs before execution. Replay the observed selects outside
// the timed request without row locks. Unrelated rows never change during
// the test and carry the marker in both the primary key and the JSON.
func (read reviewEditRead) unrelatedRows(t *testing.T, db *sql.DB, driver string) int {
	t.Helper()
	query := strings.TrimSuffix(strings.TrimSuffix(read.query, " FOR UPDATE"), " FOR SHARE")
	rows, err := db.QueryContext(t.Context(), pinnedRequestRebind(driver, query), read.args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	values := make([]sql.RawBytes, len(columns))
	dest := make([]any, len(columns))
	for i := range values {
		dest[i] = &values[i]
	}
	count := 0
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			t.Fatal(err)
		}
		for _, value := range values {
			if bytes.Contains(value, []byte(unrelatedReviewPrefix)) {
				count++
				break
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return count
}

const reviewAnchor = "review-anchor"
const reviewExtra = "review-extra"

func reviewReadFixture(t *testing.T, samples int) (scalePlatformFixture, func(*testing.T, int, func(context.Context)) (time.Duration, []any)) {
	t.Helper()
	const large = false
	size := 300
	if large {
		size = 5_000
	}
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	db := openOutageVerificationDB(t, config)
	ws, owner := f.data.Workspace.URLKey, f.data.Viewer
	const anchor, extra = reviewAnchor, reviewExtra
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.review_edits", "", nil, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		for i := range size + 2 {
			id := fmt.Sprintf("%s%d", unrelatedReviewPrefix, i)
			switch i {
			case size:
				id = anchor
			case size + 1:
				id = extra
			}
			data.Issues = append(data.Issues, domain.Issue{ID: id, Identifier: fmt.Sprintf("REV-%d", i+1),
				Title: id, Team: data.Teams[0], State: data.States[0], Creator: owner, Version: 1, CreatedAt: now, UpdatedAt: now})
			data.Comments[id] = []domain.Comment{{ID: id + "-comment", Body: id, User: owner, Version: 1, CreatedAt: now}}
		}
		for i := range samples {
			data.Reviews = append(data.Reviews, domain.CodeReview{ID: fmt.Sprintf("edit-%d", i), Title: "Original", Status: "open", IssueIDs: []string{anchor}})
		}
		data.Reviews = append(data.Reviews, domain.CodeReview{ID: "discussion", Status: "open", IssueIDs: []string{anchor},
			Events: []domain.ReviewEvent{{ID: "root", Type: "commented", Actor: owner, CreatedAt: now}}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Each issue also gets history rows, so count only its seeded comment.
	for _, rows := range []string{"issue_records WHERE", "workspace_content_records WHERE kind='comment' AND"} {
		read := reviewEditRead{"SELECT id FROM " + rows + " workspace_key=?", []any{ws}}
		if n := read.unrelatedRows(t, db, config.Driver); n != size {
			t.Fatalf("seeded %d unrelated rows in %s, want %d", n, rows, size)
		}
	}

	observe := func(t *testing.T, sample int, action func(context.Context)) (time.Duration, []any) {
		t.Helper()
		var mu sync.Mutex
		var statements int
		var reads []reviewEditRead
		var sessionArgs []any
		ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
			mu.Lock()
			defer mu.Unlock()
			statements++
			q = strings.TrimSpace(q)
			if strings.HasPrefix(q, "SELECT value FROM issue_attribute_records ") && strings.Contains(q, "field='agentSessionId'") {
				sessionArgs = append(sessionArgs, args...)
			}
			if (strings.HasPrefix(q, "SELECT ") || strings.HasPrefix(q, "WITH ")) &&
				(strings.Contains(q, " issue_records ") || strings.Contains(q, " workspace_content_records ")) {
				reads = append(reads, reviewEditRead{q, slices.Clone(args)})
			}
		})
		start := time.Now()
		action(ctx)
		elapsed := time.Since(start)
		mu.Lock()
		total, observed, sessions := statements, slices.Clone(reads), slices.Clone(sessionArgs)
		mu.Unlock()
		var issues, content, locked int
		for _, read := range observed {
			n := read.unrelatedRows(t, db, config.Driver)
			if strings.Contains(read.query, " workspace_content_records ") {
				content += n
			} else {
				issues += n
			}
			if strings.Contains(read.query, " FOR UPDATE") || strings.Contains(read.query, " FOR SHARE") {
				locked += n
			}
		}
		t.Logf("%s size=%d sample=%d statements=%d issue/content selects=%d unrelated issue rows=%d content rows=%d locked=%d wall=%v",
			config.Driver, size, sample, total, len(observed), issues, content, locked, elapsed)
		if len(observed) == 0 || issues+content != 0 || locked != 0 {
			t.Errorf("sample %d: want observed reads with zero unrelated rows", sample)
		}
		return elapsed, sessions
	}
	return f, observe
}

func TestReviewEditSkipsUnrelatedIssues(t *testing.T) {
	const samples = 5
	const anchor, extra = reviewAnchor, reviewExtra
	f, observe := reviewReadFixture(t, samples)
	repo, ws, owner := f.repository, f.data.Workspace.URLKey, f.data.Viewer
	cookie := outageCookie(ws, sessionTokenOf(t, f.admin, f.host.URL))
	for _, action := range []struct {
		name, method, suffix, body string
		status                     int
	}{
		{"open", http.MethodGet, "", "", 200},
		{"submit", http.MethodPost, "/submit", `{"decision":"approve"}`, 200},
		{"comment", http.MethodPost, "/comments", `{"body":"Reply","parentId":"root"}`, 201},
		{"resolve", http.MethodPatch, "/comments/root", `{"resolved":true}`, 200},
	} {
		t.Run(action.name, func(t *testing.T) {
			r := outageRequest{action.method, "/api/reviews/discussion" + action.suffix, action.body, cookie}
			if action.method == http.MethodPost {
				r.headers = func(req *http.Request) {
					cookie(req)
					req.Header.Set("Idempotency-Key", "discussion-"+action.name)
				}
			}
			var w *httptest.ResponseRecorder
			observe(t, 0, func(ctx context.Context) { w = r.serve(ctx, f.host.Config.Handler) })
			var got domain.CodeReview
			if w.Code != action.status || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.ID != "discussion" ||
				!slices.Equal(got.IssueIDs, []string{anchor}) || len(got.Events) == 0 {
				t.Fatalf("unexpected review response (HTTP %d)", w.Code)
			}
			last := got.Events[len(got.Events)-1]
			if action.method == http.MethodPost {
				replay := r.serve(t.Context(), f.host.Config.Handler)
				if replay.Code != w.Code || !bytes.Equal(replay.Body.Bytes(), w.Body.Bytes()) {
					t.Error("replaying the receipt changed the response")
				}
			}
			switch action.name {
			case "submit":
				if got.Status != "approved" || last.Type != "approved" {
					t.Error("missing approval")
				}
			case "comment":
				if last.ParentID != "root" || last.Body != "Reply" {
					t.Error("missing reply")
				}
			case "resolve":
				if !got.Events[0].Resolved || !last.Resolved {
					t.Error("thread not resolved")
				}
			}
		})
	}

	for _, edit := range []struct {
		name, body string
	}{
		{"title", `{"title":"Edited"}`},
		{"reviewer", fmt.Sprintf(`{"reviewerIds":[%q]}`, owner.ID)},
		{"link", fmt.Sprintf(`{"issueIds":[%q,%q]}`, anchor, extra)},
		{"unlink", fmt.Sprintf(`{"issueIds":[%q]}`, anchor)},
	} {
		t.Run(edit.name, func(t *testing.T) {
			var elapsed [samples]time.Duration
			for i := range samples {
				id := fmt.Sprintf("edit-%d", i)
				r := outageRequest{http.MethodPatch, "/api/reviews/" + id, edit.body, cookie}
				var w *httptest.ResponseRecorder
				elapsed[i], _ = observe(t, i, func(ctx context.Context) {
					w = r.serve(ctx, f.host.Config.Handler)
				})
				var got domain.CodeReview
				want := []string{anchor}
				if edit.name == "link" {
					want = append(want, extra)
				}
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.ID != id || got.Title != "Edited" ||
					!slices.Equal(got.IssueIDs, want) || edit.name != "title" && !slices.Equal(got.ReviewerIDs, []string{owner.ID}) {
					t.Fatalf("sample %d: unexpected review response (HTTP %d)", i, w.Code)
				}
			}
			slices.Sort(elapsed[:])
			t.Logf("median of %d requests: %v", samples, elapsed[samples/2])
		})
	}
	t.Run("activity order", func(t *testing.T) {
		data, ok := repo.BootstrapFor(ws)
		history := data.Activities[extra]
		if !ok || len(history) != 2*samples {
			t.Fatalf("got %d link activities, want %d", len(history), 2*samples)
		}
		for i, event := range history {
			want := "issue.review_linked"
			if i >= samples {
				want = "issue.review_unlinked"
			}
			if event.Type != want || event.Metadata["reviewId"] != fmt.Sprintf("edit-%d", i%samples) {
				t.Errorf("unexpected activity at %d", i)
			}
		}
	})
	t.Run("merge", func(t *testing.T) {
		// Status ordering reads the team's first and last issue in each state.
		// Give this family its own workflow so only its two rows are in scope.
		team := setupCreate[domain.Team](t, f.admin, f.host.URL+"/api/workspaces/"+ws+"/teams", map[string]any{"name": "Merge", "key": "MRG"}, "")
		// Edits by the creator in the first three minutes fold into creation.
		created := time.Now().UTC().Add(-time.Hour)
		parent := domain.Issue{ID: "merge-parent", Identifier: "MRG-1", Title: "Parent", Team: team, Creator: owner, Version: 1, CreatedAt: created, UpdatedAt: created}
		child := domain.Issue{ID: "merge-child", Identifier: "MRG-2", Title: "Child", Team: team, Creator: owner, ParentID: &parent.ID, Version: 1, CreatedAt: created, UpdatedAt: created}
		event := externalCodeReviewEvent{Action: "closed", Number: 77}
		event.PullRequest.ID, event.PullRequest.Title, event.PullRequest.Merged = 77, "Completed work", true
		review := domain.CodeReview{ID: "merge-review", ExternalID: event.ExternalID(), Provider: "local", Title: event.PullRequest.Title, Status: "open", IssueIDs: []string{child.ID}}
		var done *domain.WorkflowState
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.review_merge", "", nil, func(data *domain.Bootstrap) error {
			open := firstStateOfType(data, team.ID, "unstarted")
			done = firstStateOfType(data, team.ID, "completed")
			if open == nil || done == nil {
				return fmt.Errorf("missing merge workflow states")
			}
			parent.State, child.State = *open, *open
			data.Issues = append(data.Issues, parent, child)
			settings := teamSettings(data, team.ID)
			settings.AutoCloseParents = true
			settings.PRAutomations = map[string]string{"merged": done.ID}
			data.TeamSettings[team.ID] = settings
			data.Reviews = append(data.Reviews, review)
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// PATCH commits the merge. The host event applies the team's workflow.
		_, sessions := observe(t, 0, func(ctx context.Context) {
			r := outageRequest{http.MethodPatch, "/api/reviews/" + review.ID, `{"status":"merged"}`, cookie}
			w := r.serve(ctx, f.host.Config.Handler)
			var got domain.CodeReview
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Status != "merged" || got.MergedAt == nil || !slices.Equal(got.IssueIDs, review.IssueIDs) {
				t.Fatalf("merge PATCH: %d %s", w.Code, w.Body)
			}
		})
		if !slices.Equal(sessions, []any{ws, child.ID}) {
			t.Fatalf("merge session lookup must target only the linked child, got %v", sessions)
		}
		before, ok := repo.BootstrapFor(ws)
		stored, err := reviewByID(before, review.ID)
		if !ok || err != nil || stored.Status != "merged" || !slices.Equal(stored.IssueIDs, review.IssueIDs) {
			t.Fatal("merge and issue link must be committed before the event")
		}
		if findIssue(t, before.Issues, child.ID).State.ID != child.State.ID || findIssue(t, before.Issues, parent.ID).State.ID != parent.State.ID {
			t.Fatal("issue states changed before the merge event")
		}
		_, repeated := observe(t, 1, func(ctx context.Context) {
			got, err := f.service.applyCodeReviewEvent(ctx, ws, review.Provider, "merge-delivery", event)
			if err != nil || got.ID != review.ID || got.Status != "merged" {
				t.Fatalf("merge event for %q: %v", got.ID, err)
			}
		})
		if len(repeated) != 0 {
			t.Error("the event repeated the session lookup for an already merged review")
		}
		after, ok := repo.BootstrapFor(ws)
		if !ok {
			t.Fatal("missing workspace after merge event")
		}
		for _, want := range []struct {
			issue  domain.Issue
			reason string
		}{{child, "merged"}, {parent, "sub-issues completed"}} {
			got := findIssue(t, after.Issues, want.issue.ID)
			transition := slices.ContainsFunc(after.Activities[got.ID], func(activity domain.ActivityEvent) bool {
				return activity.Type == "issue.updated" && activity.Metadata["automation"] == want.reason &&
					activity.Metadata["stateBeforeId"] == want.issue.State.ID && activity.Metadata["stateId"] == done.ID
			})
			if got.State.ID != done.ID || got.CompletedAt == nil || !transition {
				t.Errorf("missing %s transition for %s", want.reason, got.ID)
			}
		}
	})
}

func TestReviewEditVisibilityDifferential(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	member, user := f.join(t, "Member", "member", f.public)
	guest, visitor := f.join(t, "Guest", "guest", f.public)
	outside, outsider := f.join(t, "Outside", "member", f.public)
	public, private := f.issueOf(t, f.public), f.issueOf(t, f.private)
	key := &domain.APIKey{Scopes: []string{"read", "write"}, TeamRestriction: "selected", TeamIDs: []string{f.public}}
	token := createAPIKey(t, f.host, f.admin, f.key, map[string]any{
		"name": "Review editor", "scopes": key.Scopes, "teamRestriction": key.TeamRestriction, "teamIds": key.TeamIDs,
	})
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.review_visibility", "", nil, func(data *domain.Bootstrap) error {
		data.Reviews = []domain.CodeReview{
			{ID: "mixed", SlugID: "mixed-slug", IssueIDs: []string{private, public}, TeamReviewers: []string{f.private, f.public}},
			{ID: "hidden", IssueIDs: []string{private}},
			{ID: "unlinked"},
			{ID: "repeated"}, {ID: "repeated"},
		}
		data.Favorites = append(data.Favorites,
			domain.Favorite{ID: "star", UserID: user.ID, ResourceType: "review", ResourceID: "mixed-slug"},
			domain.Favorite{ID: "old-star", UserID: user.ID, ResourceType: "review", ResourceID: "hidden"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	db := rtSQL(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	defer db.Close()
	storedInline(t, f, db, "reviews")
	for _, tc := range []struct {
		name, ref string
		client    *http.Client
		user      domain.User
		key       *domain.APIKey
		status    int
	}{
		{"member", "mixed", member, user, nil, 200},
		{"guest", "mixed", guest, visitor, nil, 403},
		{"private team outsider", "hidden", outside, outsider, nil, 403},
		{"favorite only", "hidden", member, user, nil, 403},
		{"selected team", "mixed", f.admin, f.data.Viewer, key, 200},
		{"other team", "hidden", f.admin, f.data.Viewer, key, 403},
		{"no links", "unlinked", member, user, nil, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			legacy, ok, err := f.repository.BootstrapForUser(t.Context(), f.key, tc.user.ID)
			if err != nil || !ok {
				t.Fatalf("workspace projection: %v", err)
			}
			bearer := ""
			if tc.key != nil {
				r := scaleRequest(f.key, tc.user)
				filterBootstrapForAPIKey(&legacy, r.WithContext(context.WithValue(r.Context(), apiKeyContextKey{}, *tc.key)))
				bearer = token
			}
			got, err := f.repository.ReviewEditMetadata(t.Context(), f.key, tc.ref, tc.user.ID, tc.key, false, false)
			if err != nil {
				t.Fatal(err)
			}
			want, wantErr := reviewByID(legacy, tc.ref)
			review, gotErr := reviewByID(got, tc.ref)
			if gotErr != wantErr || got.ViewerRole != legacy.ViewerRole || review.ID != want.ID || review.Favorite != want.Favorite ||
				!slices.Equal(review.IssueIDs, want.IssueIDs) || !slices.Equal(review.TeamReviewers, want.TeamReviewers) {
				t.Fatal("review visibility differs from full projection")
			}
			status, body := f.request(t, tc.client, bearer, http.MethodPatch, f.host.URL+"/api/reviews/"+tc.ref, fmt.Sprintf(`{"title":%q}`, tc.name))
			if status != tc.status {
				t.Fatalf("PATCH status = %d, want %d", status, tc.status)
			}
			var answer struct{ Error string }
			if tc.ref == "hidden" && (json.Unmarshal([]byte(body), &answer) != nil || answer.Error != "This resource is outside your teams") {
				t.Errorf("unexpected resource refusal: %s", body)
			}
		})
	}
	// The handler itself looks up a merge target in the viewer's projection.
	// A missing target here has a different answer from the router's refusal.
	r := httptest.NewRequestWithContext(workspaceFixtureContext(t.Context()), http.MethodPatch, "/api/reviews/hidden", strings.NewReader(`{"status":"merged"}`))
	r.Header.Set("X-Workspace-Key", f.key)
	r.SetPathValue("id", "hidden")
	w := httptest.NewRecorder()
	f.service.updateReview(w, r.WithContext(context.WithValue(r.Context(), authUserContextKey{}, outsider)))
	if w.Code != http.StatusNotFound || strings.TrimSpace(w.Body.String()) != `{"error":"resource not found"}` {
		t.Errorf("handler lookup: %d %s", w.Code, w.Body)
	}
	if w := f.serve(t.Context(), guest, "", http.MethodPatch, "/api/reviews/mixed-slug", `{"favorite":true}`); w.Code != http.StatusOK {
		t.Errorf("guest favorite status = %d", w.Code)
	}
	peer := authRequest[domain.CodeReview](t, f.admin, http.MethodGet, f.peers.second.URL+"/api/reviews/mixed", nil, f.key, http.StatusOK)
	if peer.Title != "selected team" || !slices.Equal(peer.IssueIDs, []string{private, public}) {
		t.Error("the second server did not retain the edit and both issue links")
	}
	storedInline(t, f, db, "reviews")
}

func TestReviewOpenVisibility(t *testing.T) {
	f := newInitiativeLinkFixture(t)
	member, user := f.join(t, "Member", "member", f.public)
	guest, visitor := f.join(t, "Guest", "guest", f.public)
	archived, private := f.issueOf(t, f.public), f.issueOf(t, f.private)
	token := createAPIKey(t, f.host, f.admin, f.key, map[string]any{
		"name": "Reviews", "scopes": []string{"read", "write"}, "teamRestriction": "selected", "teamIds": []string{f.public},
	})
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.key, "test.review_open", "", nil, func(data *domain.Bootstrap) error {
		issue, err := issueByID(data, archived)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		issue.ArchivedAt = &now
		data.Reviews = []domain.CodeReview{
			{ID: "mixed", SlugID: "mixed-slug", Status: "open", IssueIDs: []string{private, archived},
				IssueLinkTypes: map[string]string{private: "related", archived: "resolves"}, TeamReviewers: []string{f.private, f.public},
				Events: []domain.ReviewEvent{{ID: "root", Type: "commented", Actor: user, CreatedAt: now}}},
			{ID: "hidden", IssueIDs: []string{private}},
			{ID: "default", IssueIDs: []string{archived}},
			{ID: "duplicate"}, {ID: "duplicate"},
		}
		data.Favorites = append(data.Favorites, domain.Favorite{ID: "star", UserID: user.ID, ResourceType: "review", ResourceID: "mixed-slug"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.repository.ReplaceTeamDefaultFavorites(t.Context(), f.key, f.public,
		[]domain.TeamDefaultFavorite{{ResourceType: "review", ResourceID: "default"}}); err != nil {
		t.Fatal(err)
	}
	if err := f.repository.SetTeamDefaultFavoriteOverride(t.Context(), f.key, visitor.ID, "review", "default", true); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, ref, token string
		client           *http.Client
		favorite         bool
	}{
		{"member", "mixed", "", member, true},
		{"guest", "mixed", "", guest, false},
		{"selected team", "mixed", token, f.admin, false},
		{"team default", "default", "", member, true},
		{"hidden default", "default", "", guest, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, body := f.request(t, tc.client, tc.token, http.MethodGet, f.host.URL+"/api/reviews/"+tc.ref, "")
			var got domain.CodeReview
			if status != 200 || json.Unmarshal([]byte(body), &got) != nil || got.ID != tc.ref ||
				got.Favorite != tc.favorite || !slices.Equal(got.IssueIDs, []string{archived}) {
				t.Fatalf("unexpected review projection (HTTP %d)", status)
			}
			if tc.ref == "mixed" && (!slices.Equal(got.TeamReviewers, []string{f.public}) ||
				len(got.IssueLinkTypes) != 1 || got.IssueLinkTypes[archived] != "resolves") {
				t.Error("unexpected linked issues or team reviewers")
			}
		})
	}

	// The router checks IDs. The handler also accepts the review's slug.
	ctx := context.WithValue(workspaceFixtureContext(t.Context()), authUserContextKey{}, user)
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/reviews/mixed-slug", nil)
	r.Header.Set("X-Workspace-Key", f.key)
	r.SetPathValue("id", "mixed-slug")
	w := httptest.NewRecorder()
	f.service.getReview(w, r)
	var got domain.CodeReview
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.ID != "mixed" || !got.Favorite || !slices.Equal(got.IssueIDs, []string{archived}) {
		t.Errorf("unexpected slug lookup (HTTP %d)", w.Code)
	}

	for _, action := range []struct {
		method, suffix, body string
		member, guest        int
	}{
		{http.MethodGet, "", "", 200, 200},
		{http.MethodPost, "/sync", `{"force":false}`, 200, 403},
		{http.MethodPut, "/previews", `{"state":"building"}`, 200, 403},
		{http.MethodPost, "/submit", `{"decision":"approve"}`, 200, 403},
		{http.MethodPost, "/comments", `{"body":"Comment"}`, 201, 201},
		{http.MethodPatch, "/comments/root", `{"resolved":true}`, 200, 403},
	} {
		for _, tc := range []struct {
			client     *http.Client
			token, ref string
			status     int
		}{
			{member, "", "hidden", 403}, {f.admin, token, "hidden", 403},
			{guest, "", "mixed", action.guest}, {member, "", "mixed", action.member}, {f.admin, token, "mixed", action.member},
		} {
			status, _ := f.request(t, tc.client, tc.token, action.method, f.host.URL+"/api/reviews/"+tc.ref+action.suffix, action.body)
			if status != tc.status {
				t.Errorf("%s %s%s: got %d, want %d", action.method, tc.ref, action.suffix, status, tc.status)
			}
		}
	}
	peer := authRequest[domain.CodeReview](t, f.admin, http.MethodGet, f.peers.second.URL+"/api/reviews/mixed", nil, f.key, 200)
	if !slices.Equal(peer.IssueIDs, []string{private, archived}) || len(peer.IssueLinkTypes) != 2 || peer.Status != "approved" ||
		len(peer.Events) != 6 || !peer.Events[0].Resolved {
		t.Error("peer lost stored links, decisions, comments or thread state")
	}
}

func TestReviewEditCountsLinksOnce(t *testing.T) {
	repo, err := store.OpenSQLiteTestFixture(t.TempDir() + "/reviews.db")
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	data := repo.Bootstrap()
	links := []string{data.Issues[0].ID}
	for i := range 10000 {
		links = append(links, fmt.Sprintf("retired-link-%d", i))
	}
	if err := mutateTestWorkspace(t, repo, func(data *domain.Bootstrap) {
		data.Reviews = []domain.CodeReview{{ID: "linked", IssueIDs: links}}
	}); err != nil {
		t.Fatal(err)
	}
	input := reviewInput{IssueIDs: &links}
	ctx := reviewActivityScope(workspaceFixtureContext(t.Context()), &input, func(r domain.CodeReview) bool { return r.ID == "linked" })
	seen := -1
	err = repo.MutateWorkspace(ctx, data.Workspace.URLKey, "review.updated", "linked", input, func(data *domain.Bootstrap) error {
		seen = len(data.Issues)
		return store.ErrNoMutation
	})
	if err != nil || seen != 1 {
		t.Fatalf("expected one linked issue, saw %d: %v", seen, err)
	}
}
