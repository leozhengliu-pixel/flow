package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/coding"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func codingStartFixture(t *testing.T, config store.DatabaseConfig) scalePlatformFixture {
	t.Helper()
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
	f.service.coding = &codingServices{}
	f.service.coding.config.Enabled = true
	previous := codingTriggerStore
	fake := newFakeCodingStore(githubEnvironment("web", "acme/web"))
	codingTriggerStore = func(*server) any { return fake }
	t.Cleanup(func() { codingTriggerStore = previous })
	return f
}

const codingUnrelated = "coding-unrelated-"

type codingStartRead struct {
	query string
	args  []any
}

// Replay after the response. The unrelated issues and comments are immutable
// and carry the marker in both the row ID and the stored body.
func (read codingStartRead) count(t *testing.T, db *sql.DB, driver string) int {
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
	dest := make([]any, len(values))
	for i := range values {
		dest[i] = &values[i]
	}
	n := 0
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(values, func(v sql.RawBytes) bool { return bytes.Contains(v, []byte(codingUnrelated)) }) {
			n++
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestCodingStartSkipsUnrelatedIssues(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := codingStartFixture(t, config)
	ws, owner := f.data.Workspace.URLKey, f.data.Viewer
	const size = 300
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.coding_start", "", nil, func(data *domain.Bootstrap) error {
		now := time.Now().UTC()
		if data.Comments == nil {
			data.Comments = map[string][]domain.Comment{}
		}
		for i := range size + 1 {
			id := fmt.Sprintf("%s%d", codingUnrelated, i)
			if i == size {
				id = "coding-anchor"
			}
			data.Issues = append(data.Issues, domain.Issue{ID: id, Identifier: fmt.Sprintf("CODE-%d", i+1), Number: i + 1,
				Title: id, Team: data.Teams[0], State: data.States[0], Creator: owner, Version: 1, CreatedAt: now, UpdatedAt: now})
			data.Comments[id] = []domain.Comment{{ID: id + "-comment", Body: id, User: owner, Version: 1, CreatedAt: now}}
		}
		data.Reviews = append(data.Reviews, domain.CodeReview{ID: "coding-review", Title: "Fix", Status: "open", IssueIDs: []string{"coding-anchor"},
			Provider: domain.CodeHostGitHub, RepositoryOwner: "acme", RepositoryName: "web", Number: 12, HeadBranch: "feature", BaseBranch: "main"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	db := openOutageVerificationDB(t, config)
	for _, table := range []string{"issue_records WHERE", "workspace_content_records WHERE kind='comment' AND"} {
		control := codingStartRead{"SELECT id FROM " + table + " workspace_key=?", []any{ws}}
		if got := control.count(t, db, config.Driver); got != size {
			t.Fatalf("%s: seeded %d unrelated rows, want %d", table, got, size)
		}
	}
	cookie := outageCookie(ws, sessionTokenOf(t, f.admin, f.host.URL))
	for _, tc := range []struct {
		name, path, body string
		enabled          bool
	}{
		{"issue disabled", "/api/issues/coding-anchor/coding-session", "{}", false},
		{"review disabled", "/api/reviews/coding-review/coding-session", "{}", false},
		{"issue", "/api/issues/coding-anchor/coding-session", "{}", true},
		{"review", "/api/reviews/coding-review/coding-session", `{"kind":"fix"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.service.coding.config.Enabled = tc.enabled
			var mu sync.Mutex
			var reads []codingStartRead
			var statements int
			ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(query string, args []any) {
				mu.Lock()
				defer mu.Unlock()
				statements++
				query = strings.TrimSpace(query)
				if (strings.HasPrefix(query, "SELECT ") || strings.HasPrefix(query, "WITH ")) &&
					(strings.Contains(query, " issue_records ") || strings.Contains(query, " workspace_content_records ")) {
					reads = append(reads, codingStartRead{query, slices.Clone(args)})
				}
			})
			w := (outageRequest{http.MethodPost, tc.path, tc.body, cookie}).serve(ctx, f.host.Config.Handler)
			mu.Lock()
			total, observed := statements, slices.Clone(reads)
			mu.Unlock()
			var result coding.TriggerResult
			if tc.enabled {
				if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Session == nil || result.Session.IssueID != "coding-anchor" {
					t.Fatalf("expected a session linked to the issue, status %d", w.Code)
				}
			} else if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "sandboxDisabled") {
				t.Fatalf("expected disabled response, status %d", w.Code)
			}
			var issues, content, locked int
			for _, read := range observed {
				n := read.count(t, db, config.Driver)
				if strings.Contains(read.query, " workspace_content_records ") {
					content += n
				} else {
					issues += n
				}
				if strings.Contains(read.query, " FOR UPDATE") || strings.Contains(read.query, " FOR SHARE") {
					locked += n
				}
			}
			t.Logf("%s statements=%d issue/content selects=%d unrelated issues=%d content=%d locked=%d", config.Driver, total, len(observed), issues, content, locked)
			if len(observed) == 0 || issues+content != 0 || locked != 0 {
				t.Error("want observed reads with zero unrelated rows read or locked")
			}
		})
	}
}

// Compare route decisions and the chosen issue with the original viewer
// projection. Give each request its own session store so it starts afresh.
func TestCodingStartVisibilityDifferential(t *testing.T) {
	f := codingStartFixture(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	ws, public := f.data.Workspace.URLKey, f.data.Teams[0].ID
	private := setupCreate[domain.Team](t, f.admin, f.host.URL+"/api/workspaces/"+ws+"/teams",
		map[string]any{"name": "Private", "key": "PRV", "private": true}, "")
	join := func(role string) (*http.Client, domain.User) {
		return resourceAccessScaleJoin(t, f, role, idgen.New("coding-")+"@example.test", role, public)
	}
	member, user := join("member")
	guest, visitor := join("guest")
	admin, outsider := join("admin")
	key := domain.APIKey{CreatorID: f.data.Viewer.ID, Scopes: []string{"read", "write"}, TeamRestriction: "selected", TeamIDs: []string{public}}
	token := createAPIKey(t, f.host, f.admin, ws, map[string]any{"name": "Start sessions", "scopes": key.Scopes, "teamRestriction": key.TeamRestriction, "teamIds": key.TeamIDs})
	create := func(team, parent string) domain.Issue {
		input := map[string]any{"teamId": team, "title": "Fix checkout"}
		if parent != "" {
			input["parentId"] = parent
		}
		return authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issues", input, ws, http.StatusCreated)
	}
	open, hidden := create(public, ""), create(private.ID, "")
	parent := create(public, "")
	child := create(public, parent.ID)
	authRequest[[]domain.IssuePermission](t, f.admin, http.MethodPut, f.host.URL+"/api/issues/"+parent.ID+"/permissions",
		map[string]any{"permissions": []map[string]string{{"subjectType": "user", "subjectId": user.ID, "role": "viewer"}}}, ws, http.StatusOK)
	deep := child
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.coding_visibility", "", nil, func(data *domain.Bootstrap) error {
		// Keep the member's inherited viewer grant beyond the authorization header limit.
		for i := range 64 {
			parentID := deep.ID
			deep.ParentID, deep.ID = &parentID, fmt.Sprintf("coding-descendant-%d", i)
			deep.Number, deep.Identifier = 1000+i, fmt.Sprintf("DEEP-%d", 1000+i)
			data.Issues = append(data.Issues, deep)
		}
		for i, ids := range [][]string{{hidden.ID, open.ID}, {hidden.ID}, nil} {
			id := []string{"mixed", "private", "unlinked"}[i]
			data.Reviews = append(data.Reviews, domain.CodeReview{ID: id, SlugID: id + "-slug", IssueIDs: ids, Title: id, Status: "open",
				Provider: domain.CodeHostGitHub, RepositoryOwner: "acme", RepositoryName: "web", Number: i + 1, HeadBranch: id, BaseBranch: "main"})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		client *http.Client
		user   domain.User
	}{
		{"member", member, user}, {"guest", guest, visitor}, {"admin outside private team", admin, outsider},
		{"selected team", nil, f.data.Viewer}, {"owner", f.admin, f.data.Viewer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, ok, err := f.repository.BootstrapForUser(t.Context(), ws, tc.user.ID)
			if err != nil || !ok {
				t.Fatalf("viewer projection: %v", err)
			}
			ctx := context.WithValue(t.Context(), authUserContextKey{}, tc.user)
			var headers func(*http.Request)
			if tc.client != nil {
				headers = outageCookie(ws, sessionTokenOf(t, tc.client, f.host.URL))
			} else {
				ctx = context.WithValue(ctx, apiKeyContextKey{}, key)
				filterBootstrapForAPIKey(&data, scaleRequest(ws, tc.user).WithContext(ctx))
				headers = func(r *http.Request) {
					r.Header.Set("X-Workspace-Key", ws)
					r.Header.Set("Authorization", "Bearer "+token)
				}
			}
			check := func(path, body, sourceID, issueID string, allowed bool) {
				t.Helper()
				fake := newFakeCodingStore(githubEnvironment("web", "acme/web"))
				codingTriggerStore = func(*server) any { return fake }
				w := (outageRequest{http.MethodPost, path, body, headers}).serve(t.Context(), f.host.Config.Handler)
				if data.ViewerRole == "guest" || !allowed {
					if w.Code != http.StatusForbidden || len(fake.sessions) != 0 {
						t.Fatalf("%s: expected refusal without a session, status %d", path, w.Code)
					}
					return
				}
				var result coding.TriggerResult
				if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Session == nil ||
					result.Session.IssueID != issueID || result.Session.SourceID != sourceID || result.Session.CreatorID != tc.user.ID {
					t.Fatalf("%s: expected a new session matching the viewer projection, status %d", path, w.Code)
				}
			}
			for _, issue := range []domain.Issue{open, hidden, child, deep} {
				visible := slices.ContainsFunc(data.Issues, func(i domain.Issue) bool { return i.ID == issue.ID })
				editor := issuePermissionRank(issueRole(f.service, data, issue)) >= issuePermissionRank("editor")
				check("/api/issue-records/"+issue.ID+"/coding-session", "{}", issue.ID, issue.ID, visible && editor)
			}
			for _, ref := range []string{"mixed", "private", "unlinked", "mixed-slug", "missing"} {
				review, err := reviewByID(data, ref)
				if ref != "mixed-slug" && ref != "missing" {
					var linked string
					for _, id := range review.IssueIDs {
						if issue, readErr := f.service.codingIssueReadable(ctx, ws, tc.user.ID, id); readErr == nil {
							linked = issue.ID
							break
						}
					}
					check("/api/reviews/"+ref+"/coding-session", `{"kind":"fix"}`, ref, linked, err == nil)
				}
				// Check the handler's own lookup independently of the router's team refusal.
				r := (outageRequest{http.MethodPost, "/api/reviews/" + ref + "/coding-session", `{"kind":"unknown"}`, nil}).request(ctx)
				r.Header.Set("X-Workspace-Key", ws)
				r.SetPathValue("id", ref)
				w := httptest.NewRecorder()
				scaleCallWithOutputOwner(f.service, w, r, (*server).startReviewCodingSession)
				want := http.StatusBadRequest
				if data.ViewerRole == "guest" {
					want = http.StatusForbidden
				} else if err != nil {
					want = http.StatusNotFound
				}
				if w.Code != want {
					t.Fatalf("review %s lookup returned %d, want %d", ref, w.Code, want)
				}
			}
		})
	}
}

func TestCodingStartReadFailures(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := codingStartFixture(t, config)
	ws, user := f.data.Workspace.URLKey, f.data.Viewer
	issue := setupCreate[domain.Issue](t, f.admin, f.host.URL+"/api/issues", map[string]any{"teamId": f.data.Teams[0].ID, "title": "Checkout"}, ws)
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.coding_reads", "", nil, func(data *domain.Bootstrap) error {
		data.Reviews = append(data.Reviews, domain.CodeReview{ID: "linked", IssueIDs: []string{issue.ID}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	repo := openScaleServerTestStore(t, config)
	s := &server{store: repo, coding: f.service.coding}
	// Admit the viewer before the failure so each handler reaches its own read.
	policy, access, err := repo.IssueQueryAccess(t.Context(), ws, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(t.Context(), authUserContextKey{}, user)
	ctx = context.WithValue(ctx, issueRequestAccessKey{}, issueRequestAccess{workspace: ws, userID: user.ID, metadata: policy, access: access})
	call := func(review bool) *httptest.ResponseRecorder {
		id, kind, handler := issue.ID, "issues", (*server).startIssueCodingSession
		if review {
			id, kind, handler = "linked", "reviews", (*server).startReviewCodingSession
		}
		w := httptest.NewRecorder()
		live, writer, end := withLegacyViewBusy(ctx, w)
		defer end()
		r := (outageRequest{http.MethodPost, "/api/" + kind + "/" + id + "/coding-session", "{}", nil}).request(live)
		r.Header.Set("X-Workspace-Key", ws)
		r.SetPathValue("id", id)
		scaleCallWithOutputOwner(s, writer, r, handler)
		return w
	}
	repo.SetLegacyViewQueueForTesting(0, time.Second)
	func() {
		defer repo.HoldLegacyViewLaneForTesting()()
		assertRetryableOutage(t, call(false))
	}()
	func() {
		defer repo.SetMetadataWorkLimitForTesting(1 << 20)()
		assertRetryableOutage(t, call(true))
	}()
	if err := repo.CloseDatabasePoolForTesting(); err != nil {
		t.Fatal(err)
	}
	assertDatabaseOutage(t, call(false))
	assertDatabaseOutage(t, call(true))
	s.authDisabled = true
	assertDatabaseOutage(t, call(false))
	assertDatabaseOutage(t, call(true))
	s.coding.service = coding.NewService(coding.Options{Directory: codingDirectory{s}})
	t.Run("creator", func(t *testing.T) {
		session := domain.CodingSession{WorkspaceKey: ws, CreatorID: user.ID, IssueID: issue.ID}
		if err := s.coding.service.CreatorAllowed(ctx, session); !errors.Is(err, coding.ErrForbidden) {
			t.Fatal("expected creator refusal")
		}
	})
	t.Run("direct creation", func(t *testing.T) {
		r := (outageRequest{http.MethodPost, "/api/coding/sessions", fmt.Sprintf(`{"issueId":%q}`, issue.ID), nil}).request(ctx)
		r.Header.Set("X-Workspace-Key", ws)
		w := httptest.NewRecorder()
		scaleCallWithOutputOwner(s, w, r, (*server).createCodingSession)
		if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "notFound") {
			t.Fatalf("direct creation: got %d, want 404 notFound", w.Code)
		}
	})
	if fake := codingTriggerStore(s).(*fakeCodingStore); len(fake.sessions) != 0 {
		t.Fatal("a refused read started a session")
	}
}

// Exercise the real alias handoff, with a committed policy change before the
// handler runs. Review authorization also leaves a request-local viewer cache.
func TestCodingStartFreshAuthorization(t *testing.T) {
	f := codingStartFixture(t, platformDatabaseFixtureScaleDatabaseConfig(t))
	ws, team := f.data.Workspace, f.data.Teams[0].ID
	parent := setupCreate[domain.Issue](t, f.admin, f.host.URL+"/api/issues", map[string]any{"teamId": team, "title": "Parent"}, ws.URLKey)
	child := setupCreate[domain.Issue](t, f.admin, f.host.URL+"/api/issues", map[string]any{"teamId": team, "title": "Child", "parentId": parent.ID}, ws.URLKey)
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws.URLKey, "test.coding_role", "", nil, func(data *domain.Bootstrap) error {
		data.Reviews = append(data.Reviews, domain.CodeReview{ID: "role-review", Provider: domain.CodeHostGitHub, RepositoryOwner: "acme", RepositoryName: "web", Number: 1, HeadBranch: "feature", BaseBranch: "main"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, before, after string
		want                int
	}{
		{"team removal", "", "remove", 403},
		{"editor to viewer", "editor", "viewer", 403},
		{"viewer to editor", "viewer", "editor", 201},
		{"issue guest", "", "guest", 403},
		{"review guest", "", "guest", 403},
		{"parent unavailable", "viewer", "fail", 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, user := resourceAccessScaleJoin(t, f, "Member", idgen.New("member-")+"@example.test", "member", team)
			fake := newFakeCodingStore(githubEnvironment("web", "acme/web"))
			codingTriggerStore = func(*server) any { return fake }
			grant := func(role string) {
				authRequest[[]domain.IssuePermission](t, f.admin, http.MethodPut, f.host.URL+"/api/issues/"+parent.ID+"/permissions",
					map[string]any{"permissions": []map[string]string{{"subjectType": "user", "subjectId": user.ID, "role": role}}}, ws.URLKey, http.StatusOK)
			}
			if tc.before != "" {
				grant(tc.before)
			}
			ctx := context.WithValue(t.Context(), authUserContextKey{}, user)
			failed := false
			if tc.after == "fail" {
				// Refuse the parent header's allocation after the child has loaded.
				ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(query string, args []any) {
					if !failed && len(args) == 2 && args[1] == parent.ID && strings.Contains(query, "FROM issue_records i WHERE i.workspace_key=") {
						failed = true
						t.Cleanup(f.repository.SetMetadataWorkLimitForTesting(1))
					}
				})
			}
			id, kind, body := child.ID, "issue-records", "{}"
			if tc.name == "review guest" {
				id, kind, body = "role-review", "reviews", `{"kind":"fix"}`
			}
			r := (outageRequest{http.MethodPost, "/api/" + kind + "/" + id + "/coding-session", body, nil}).request(ctx)
			r.Header.Set("X-Workspace-Key", ws.URLKey)
			r.SetPathValue("id", id)
			r, closeReads := beginRequestResourceReads(r)
			defer closeReads()
			if _, _, err := f.service.requestIssueQueryAccess(r); err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			start := func(w http.ResponseWriter, r *http.Request) {
				var err error
				switch tc.after {
				case "fail":
					t.Fatal("parent read refusal reached the session handler")
				case "guest":
					err = f.repository.UpdateMemberRole(t.Context(), ws.ID, user.ID, "guest")
				case "remove":
					err = f.repository.SetTeamMembership(t.Context(), ws.ID, team, user.ID, "member", false)
				case "editor", "viewer":
					grant(tc.after)
				}
				if err != nil {
					t.Fatal(err)
				}
				if kind == "reviews" {
					f.service.startReviewCodingSession(w, r)
				} else {
					f.service.startIssueCodingSession(w, r)
				}
			}
			if kind == "reviews" {
				start(w, r)
			} else {
				f.service.issueRecordAlias(start)(w, r)
			}
			if tc.after == "fail" && !failed {
				t.Fatal("parent read was not reached")
			}
			if w.Code != tc.want {
				t.Fatalf("%s: got %d, want %d", tc.name, w.Code, tc.want)
			}
			wantSessions := 0
			if tc.want == http.StatusCreated {
				wantSessions = 1
			}
			if len(fake.sessions) != wantSessions {
				t.Fatalf("got %d sessions, want %d", len(fake.sessions), wantSessions)
			}
			if failed {
				assertRetryableOutage(t, w)
			}
		})
	}
}
