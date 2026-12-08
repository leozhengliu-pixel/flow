package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/publicapi"
	"flow/api/internal/store"
)

func TestBoundedSQLiteIssueAuthorizationPolicyRace(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	repo, err := store.OpenSQLite(filepath.Join(t.TempDir(), "issues.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	f := resourceAccessScaleFixture(t, repo)
	workspace, workspaceID := f.data.Workspace.URLKey, f.data.Workspace.ID
	team := f.data.Teams[0].ID
	_, member := resourceAccessScaleJoin(t, f, "Issue writer", "issue-policy-race@example.test", "member", team)
	issue := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
		map[string]string{"title": "Policy race", "teamId": team}, workspace, http.StatusCreated)
	if err := repo.MutateWorkspace(store.WithMetadataFields(t.Context(), "teams", "teamSettings"), workspace, "team.updated", team, nil, func(data *domain.Bootstrap) error {
		for i := range data.Teams {
			if data.Teams[i].ID == team {
				data.Teams[i].Private = true
			}
		}
		settings := data.TeamSettings[team]
		settings.Access = "private"
		data.TeamSettings[team] = settings
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	service := &server{store: view}
	for _, test := range []struct {
		name, method, tail, body string
		bearer, revoke           bool
		want                     int
	}{
		{name: "comment", method: http.MethodPost, tail: "/comments", body: `{"body":"comment"}`, want: http.StatusOK},
		{name: "update", method: http.MethodPatch, body: `{"title":"updated"}`, want: http.StatusOK},
		{name: "bearer", method: http.MethodPatch, body: `{"title":"updated"}`, bearer: true, want: http.StatusServiceUnavailable},
		{name: "revoked", method: http.MethodPost, tail: "/comments", body: `{"body":"comment"}`, revoke: true, want: http.StatusForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			var document domain.Document
			if !test.revoke {
				document = authRequest[domain.Document](t, f.admin, http.MethodPost, f.host.URL+"/api/documents",
					map[string]string{"title": "Policy race " + test.name}, workspace, http.StatusCreated)
			}
			policyChecks := 0
			pointChecks := 0
			ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
				if test.method == http.MethodPatch {
					if !strings.Contains(query, "m.generation,m.enabled FROM workspace_states CROSS JOIN record_journal_mode") {
						return
					}
					pointChecks++
					if pointChecks%2 == 1 {
						return // The first check in each point read is inside its snapshot.
					}
				} else if !strings.HasPrefix(query, "SELECT COALESCE((SELECT epoch FROM workspace_authz_epochs ") {
					return
				}
				policyChecks++
				if policyChecks != 1 {
					return
				}
				// Commit after the authorization snapshot releases its SQL
				// connection and before the live epoch check.
				if test.revoke {
					if err := repo.SetTeamMembership(t.Context(), workspaceID, team, member.ID, "member", false); err != nil {
						t.Fatal(err)
					}
					return
				}
				access := authRequest[publicapi.DocumentAccess](t, f.admin, http.MethodPatch, f.host.URL+"/api/documents/"+document.ID+"/access",
					map[string]string{"level": "restricted"}, workspace, http.StatusOK)
				if access.Level != "restricted" {
					t.Fatalf("document access = %q, want restricted", access.Level)
				}
			})
			ctx = context.WithValue(ctx, authUserContextKey{}, member)
			if test.bearer {
				ctx = context.WithValue(ctx, apiKeyContextKey{}, domain.APIKey{ID: "issue-policy-race"})
			}
			r := httptest.NewRequestWithContext(ctx, test.method, "/api/issue-records/"+issue.ID+test.tail, strings.NewReader(test.body))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Workspace-Key", workspace)
			r, closeReads := beginRequestResourceReads(r)
			defer closeReads()
			w := httptest.NewRecorder()
			if service.authorizeResourceRequest(w, r, workspace, member.ID) {
				w.WriteHeader(http.StatusOK)
			}
			wantChecks := 2
			if test.bearer {
				wantChecks = 1
			}
			if policyChecks != wantChecks || w.Code != test.want {
				t.Fatalf("authorization checked %d times and returned %d, want %d checks and status %d", policyChecks, w.Code, wantChecks, test.want)
			}
			if test.bearer && w.Header().Get("Retry-After") == "" {
				t.Fatal("stale bearer authorization omitted Retry-After")
			}
			if test.method == http.MethodPatch {
				read, _ := r.Context().Value(boundedIssueWriteAuthorizationContext{}).(*store.IssueWriteAuthorizationRead)
				if read.HasPointPolicy() == test.bearer {
					t.Fatal("request retained the wrong point policy")
				}
			} else {
				cached, ok := r.Context().Value(issueRequestAccessKey{}).(issueRequestAccess)
				if !ok || slices.Contains(cached.access.VisibleTeamIDs, team) == test.revoke {
					t.Fatal("request query retained the wrong team access")
				}
			}
			closeReads()
			if got := view.MetadataWorkUsedForTesting(); got != 0 {
				t.Fatalf("authorization retained %d bytes after close", got)
			}
		})
	}
	t.Run("metadata burst", func(t *testing.T) {
		attempts := 0
		checkedRevision := false
		ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
			if strings.HasPrefix(query, "SELECT workspace_id,(SELECT COALESCE(SUM(revision),0) FROM workspace_cache_revisions ") {
				checkedRevision = true
			}
		})
		handler := service.retryAuthorizationRead(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts++
			if attempts > 1 && !checkedRevision {
				t.Fatalf("issue patch attempt %d skipped the metadata revision check", attempts)
			}
			checkedRevision = false
			var input domain.IssueUpdateInput
			if !peekStrictRequestJSON(r, &input) || input.Title == nil || *input.Title != "after burst" {
				t.Fatal("authorization retry lost the issue patch body")
			}
			if attempts <= 3 && deferAuthorizationRetry(r, store.ErrResourceAccessChanged) {
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		r := httptest.NewRequestWithContext(ctx, http.MethodPatch, "/api/issue-records/"+issue.ID, strings.NewReader(`{"title":"after burst"}`))
		r.Header.Set("X-Workspace-Key", workspace)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if attempts != 4 || w.Code != http.StatusOK {
			t.Fatalf("issue patch returned %d after %d attempts, want 200 after 4", w.Code, attempts)
		}
	})
}
