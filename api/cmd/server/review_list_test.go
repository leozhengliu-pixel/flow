package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestScaleReviewListPages(t *testing.T) {
	t.Setenv("FLOW_DEV_AUTH_TOKENS", "true")
	for driver, config := range scalePermissionConfigs(t) {
		t.Run(driver, func(t *testing.T) {
			repo, err := store.OpenDatabase(config)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { repo.Close() })
			_, host, owner, data, owned := databaseScaleOwnedWorkspace(t, repo)
			workspace := data.Workspace.URLKey
			public := data.Teams[0]
			private := authRequest[domain.Team](t, owner, http.MethodPost,
				host.URL+"/api/workspaces/"+workspace+"/teams", map[string]any{"name": "Private reviews", "key": "PRV", "private": true}, "", http.StatusCreated)
			retired := authRequest[domain.Team](t, owner, http.MethodPost,
				host.URL+"/api/workspaces/"+workspace+"/teams", map[string]any{"name": "Retired reviews", "key": "RET"}, "", http.StatusCreated)
			member, viewer := databaseScaleJoin(t, owned, host.URL, workspace, owner, "Review reader", "member", public.ID)
			admin, adminViewer := databaseScaleJoin(t, owned, host.URL, workspace, owner, "Review admin", "admin", public.ID)
			allowed := authRequest[domain.Issue](t, owner, http.MethodPost, host.URL+"/api/issues",
				map[string]any{"title": "Public review link", "teamId": public.ID}, workspace, http.StatusCreated)
			hidden := authRequest[domain.Issue](t, owner, http.MethodPost, host.URL+"/api/issues",
				map[string]any{"title": "Private review link", "teamId": private.ID}, workspace, http.StatusCreated)
			retiredIssue := authRequest[domain.Issue](t, owner, http.MethodPost, host.URL+"/api/issues",
				map[string]any{"title": "Retired review link", "teamId": retired.ID}, workspace, http.StatusCreated)
			parent := authRequest[domain.Issue](t, owner, http.MethodPost, host.URL+"/api/issues",
				map[string]any{"title": "Shared parent", "teamId": private.ID}, workspace, http.StatusCreated)
			child := authRequest[domain.Issue](t, owner, http.MethodPost, host.URL+"/api/issues",
				map[string]any{"title": "Inherited review link", "teamId": private.ID, "parentId": parent.ID}, workspace, http.StatusCreated)
			authRequest[[]domain.IssuePermission](t, owner, http.MethodPut, host.URL+"/api/issues/"+parent.ID+"/permissions",
				map[string]any{"permissions": []map[string]string{{"subjectType": "user", "subjectId": viewer.ID, "role": "viewer"}}}, workspace, http.StatusOK)

			ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), data.Viewer))
			if err := repo.MutateWorkspace(ctx, workspace, "test.review_list", "", nil, func(data *domain.Bootstrap) error {
				for i := range data.Teams {
					if data.Teams[i].ID == retired.ID {
						when := time.Now().UTC()
						data.Teams[i].RetiredAt = &when
					}
				}
				data.Reviews = []domain.CodeReview{
					{ID: "hidden-review", IssueIDs: []string{hidden.ID}},
					{ID: "mixed", SlugID: "mixed-slug", IssueIDs: []string{allowed.ID, hidden.ID, retiredIssue.ID, "missing"},
						IssueLinkTypes: map[string]string{allowed.ID: "resolves", hidden.ID: "related", retiredIssue.ID: "related", child.ID: "related", "missing": "related"},
						TeamReviewers:  []string{public.ID, private.ID}},
					{ID: "inherited", IssueIDs: []string{child.ID}},
					{ID: "unlinked", Favorite: true},
				}
				data.Favorites = append(data.Favorites, domain.Favorite{ID: "review-page-favorite", UserID: viewer.ID, ResourceType: "review", ResourceID: "mixed-slug"})
				for i := range 160 {
					id := fmt.Sprintf("later-%03d", i)
					data.Reviews = append(data.Reviews, domain.CodeReview{ID: id, IssueIDs: []string{id}})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := repo.ReplaceTeamDefaultFavorites(t.Context(), workspace, public.ID,
				[]domain.TeamDefaultFavorite{{ResourceType: "review", ResourceID: "inherited"}}); err != nil {
				t.Fatal(err)
			}

			get := func(path, bearer string, status int) ([]domain.CodeReview, string) {
				t.Helper()
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, host.URL+path, nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("X-Workspace-Key", workspace)
				if bearer != "" {
					req.Header.Set("Authorization", "Bearer "+bearer)
				}
				res, err := member.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				if res.StatusCode != status {
					t.Fatalf("GET review list status = %d, want %d", res.StatusCode, status)
				}
				var items []domain.CodeReview
				if status == http.StatusOK {
					if err := json.NewDecoder(res.Body).Decode(&items); err != nil {
						t.Fatal(err)
					}
				}
				return items, res.Header.Get("X-Next-Cursor")
			}
			first, cursor := get("/api/reviews?limit=1", "", http.StatusOK)
			if first == nil || len(first) != 0 || cursor == "" || strings.Contains(cursor, "hidden") {
				t.Fatalf("hidden first candidate must yield an empty, continuable page, got %d items", len(first))
			}
			items, next := get("/api/reviews?limit=3&cursor="+cursor, "", http.StatusOK)
			want := []string{"mixed", "inherited", "unlinked"}
			if len(items) != len(want) || next == "" {
				t.Fatalf("second page returned %d items, want %d and a continuation", len(items), len(want))
			}
			for i, id := range want {
				if items[i].ID != id {
					t.Fatalf("review %d = %s, want %s", i, items[i].ID, id)
				}
			}
			if !slices.Equal(items[0].IssueIDs, []string{allowed.ID}) || len(items[0].IssueLinkTypes) != 2 ||
				items[0].IssueLinkTypes[allowed.ID] != "resolves" || items[0].IssueLinkTypes[child.ID] != "related" ||
				!slices.Equal(items[0].TeamReviewers, []string{public.ID}) {
				t.Fatal("mixed review retained a hidden reference or lost a visible reference")
			}
			if !slices.Equal(items[1].IssueIDs, []string{child.ID}) || !items[0].Favorite || !items[1].Favorite || items[2].Favorite {
				t.Fatal("inherited access or viewer-specific favorites differ from the workspace projection")
			}
			legacy, found, err := repo.BootstrapForUser(t.Context(), workspace, viewer.ID)
			if err != nil || !found || !reflect.DeepEqual(items, legacy.Reviews) {
				t.Fatalf("member page differs from the workspace projection, legacy items = %d, err = %v", len(legacy.Reviews), err)
			}
			adminItems := authRequest[[]domain.CodeReview](t, admin, http.MethodGet, host.URL+"/api/reviews?limit=4", nil, workspace, http.StatusOK)
			adminLegacy, found, err := repo.BootstrapForUser(t.Context(), workspace, adminViewer.ID)
			if err != nil || !found || !reflect.DeepEqual(adminItems, adminLegacy.Reviews) {
				t.Fatalf("admin page differs from the workspace projection, legacy items = %d, err = %v", len(adminLegacy.Reviews), err)
			}
			if len(adminItems) != 2 || adminItems[0].ID != "mixed" || !slices.Equal(adminItems[0].IssueIDs, []string{allowed.ID, retiredIssue.ID}) {
				t.Fatal("admin page lost a retired team's link or admitted a closed team's link")
			}
			get("/api/reviews?cursor=bad", "", http.StatusBadRequest)

			bearer := createAPIKey(t, host, member, workspace, map[string]any{
				"name": "Review reader key", "scopes": []string{"read"}, "teamRestriction": "selected", "teamIds": []string{public.ID},
			})
			restricted, _ := get("/api/reviews?limit=4", bearer, http.StatusOK)
			if len(restricted) != 2 || restricted[0].ID != "mixed" || restricted[1].ID != "unlinked" ||
				!slices.Equal(restricted[0].IssueIDs, []string{allowed.ID}) || len(restricted[0].IssueLinkTypes) != 1 ||
				restricted[0].IssueLinkTypes[allowed.ID] != "resolves" || !slices.Equal(restricted[0].TeamReviewers, []string{public.ID}) {
				t.Fatal("review page escaped the API key's selected teams")
			}

			readReviewListBudget(t, repo, workspace, viewer.ID, allowed.ID, hidden.ID, cursor)
			if repo.RecordJournalReady() {
				revoked := false
				ctx := store.WithSQLStatementObserver(t.Context(), func(statement string) {
					if !revoked && strings.HasPrefix(statement, "SELECT COALESCE((SELECT epoch FROM workspace_authz_epochs") {
						revoked = true
						if err := repo.SuspendMember(t.Context(), data.Workspace.ID, viewer.ID); err != nil {
							t.Fatal(err)
						}
					}
				})
				page, err := repo.ReviewListPage(ctx, workspace, viewer.ID, nil, false, 1, cursor)
				if !revoked || !errors.Is(err, store.ErrAuthForbidden) || len(page.Items) != 0 {
					t.Fatalf("delivered a page after revocation, items = %d, err = %v", len(page.Items), err)
				}
				get("/api/reviews", "", http.StatusForbidden)
			}
		})
	}
}

func readReviewListBudget(t *testing.T, repo *store.SQLiteStore, workspace, viewer, allowed, hidden, cursor string) {
	t.Helper()
	if repo.BoundedMetadataEnabled() {
		release, err := repo.HoldMetadataReadWorkForTesting(repo.MetadataWorkLimitForTesting() - repo.MetadataWriteReserveForTesting())
		if err != nil {
			t.Fatal(err)
		}
		defer release()
	}
	reviewReads, issueReads, statements := 0, 0, 0
	ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(query string, args []any) {
		statements++
		switch {
		case strings.Contains(query, "field='reviews'"):
			reviewReads++
			if args[len(args)-1] != 2 {
				t.Errorf("review query must request one record and one lookahead, got %v", args[len(args)-1])
			}
		case strings.Contains(query, "SELECT i.id FROM issue_records"):
			issueReads++
			if !slices.Contains(args, any(allowed)) || !slices.Contains(args, any(hidden)) || !slices.Contains(args, any("missing")) {
				t.Error("visibility query did not include every linked issue on the page")
			}
			for _, arg := range args {
				if id, ok := arg.(string); ok && strings.HasPrefix(id, "later-") {
					t.Error("visibility query swept a later page")
				}
			}
		case strings.Contains(query, "SELECT field,record_key"), strings.Contains(query, " SELECT data FROM workspace_states"):
			t.Error("review page loaded a workspace image")
		}
	})
	page, err := repo.ReviewListPage(ctx, workspace, viewer, nil, false, 1, cursor)
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("review page items = %d, err = %v", len(page.Items), err)
	}
	if reviewReads != 1 || issueReads != 1 || statements > 16 {
		t.Fatalf("review reads = %d, issue reads = %d, total statements = %d", reviewReads, issueReads, statements)
	}
}
