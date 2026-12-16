package main

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// webIssueListKinds reads a kind list from web/src/lib/local-store-model.ts.
// The issue list keeps its rows through a same-epoch refresh only for the
// kinds in ISSUE_LIST_KEEP_ROWS_KINDS and skips ISSUE_LIST_SKIPPED_KINDS.
func webIssueListKinds(t *testing.T, name string) map[string]bool {
	t.Helper()
	source, err := os.ReadFile(filepath.Join(webSourceDir, "lib", "local-store-model.ts"))
	if err != nil {
		t.Fatal(err)
	}
	list := regexp.MustCompile(`(?s)export const ` + name + ` = \[(.*?)\] as const`).FindSubmatch(source)
	if list == nil {
		t.Fatalf("%s not found in web/src/lib/local-store-model.ts", name)
	}
	kinds := map[string]bool{}
	for _, match := range regexp.MustCompile(`'([^']*)'`).FindAllSubmatch(list[1], -1) {
		kinds[string(match[1])] = true
	}
	if len(kinds) == 0 {
		t.Fatalf("%s is empty", name)
	}
	return kinds
}

// The web issue list decides from the journal's invalidation kinds whether a
// refresh may keep the mounted rows. Pin those names to what the issue journal
// emits for ordinary directory writes, and keep "issues" on the reset path.
func TestLocalStoreIssueChangesNameDirectoryKinds(t *testing.T) {
	keep := webIssueListKinds(t, "ISSUE_LIST_KEEP_ROWS_KINDS")
	skip := webIssueListKinds(t, "ISSUE_LIST_SKIPPED_KINDS")
	if !maps.Equal(skip, map[string]bool{"documents": true, localStorePulseCursor: true}) {
		t.Fatalf("the issue list skips only documents and the Pulse delivery cursor: %v", skip)
	}
	for _, kind := range []string{localStoreIssueKind, "*", "teamMembers", "members", "teamSettings", "workspaceSettings"} {
		if keep[kind] {
			t.Fatalf("%q can hide a visible issue and must reset the list", kind)
		}
	}
	for driver, repo := range scaleServerTestStores(t) {
		t.Run(driver, func(t *testing.T) {
			fixture := resourceAccessScaleFixture(t, repo)
			workspace, team := fixture.data.Workspace.URLKey, fixture.data.Teams[0].ID
			principal := scalePrincipal{user: fixture.data.Viewer}
			base := fixture.host.URL
			issue := authRequest[domain.Issue](t, fixture.admin, http.MethodPost, base+"/api/issues", map[string]any{"title": "Listed issue", "teamId": team}, workspace, http.StatusCreated)
			state := issue.State
			var project domain.Project
			var label domain.IssueLabel

			// read returns the issue journal page after head, as the web issue list reads it.
			read := func(t *testing.T, access store.EventAccess, head string) localStoreIssueDelta {
				t.Helper()
				r := principal.request(workspace)
				query := r.URL.Query()
				query.Set("surface", "local-store")
				query.Set("mode", "issues")
				query.Set("workspaceId", access.WorkspaceID)
				query.Set("authzEpoch", access.AuthzEpoch)
				query.Set("after", head)
				r.URL.Path, r.URL.RawQuery = "/api/sync/changes", query.Encode()
				r.Header.Set(localStoreHeader, principal.user.ID)
				w := httptest.NewRecorder()
				fixture.service.syncChanges(w, r)
				var delta localStoreIssueDelta
				if err := json.Unmarshal(w.Body.Bytes(), &delta); w.Code != http.StatusOK || err != nil || delta.ResyncRequired || delta.HasMore {
					t.Fatalf("expected one complete journal page: %d %s", w.Code, w.Body.String())
				}
				return delta
			}
			observe := func(t *testing.T, write func()) (localStoreIssueDelta, store.EventAccess, store.EventAccess) {
				t.Helper()
				before, err := fixture.service.resolveSyncAccess(principal.request(workspace))
				if err != nil {
					t.Fatal(err)
				}
				head, err := repo.RecordJournalHead(t.Context(), before.WorkspaceID)
				if err != nil {
					t.Fatal(err)
				}
				write()
				after, err := fixture.service.resolveSyncAccess(principal.request(workspace))
				if err != nil {
					t.Fatal(err)
				}
				if after.AuthzEpoch != before.AuthzEpoch {
					// The journal answers a stale epoch with a resync: the list resets.
					return localStoreIssueDelta{}, before, after
				}
				return read(t, before, head), before, after
			}

			// How the web issue list answers each write:
			// - keep: same epoch, every kind on the keep list: the rows stay on screen;
			// - epoch: a new authorization epoch (a new project is an access policy row,
			//   its teams), which always resets the list;
			// - reset: same epoch, but a kind off the keep list. A team rename also
			//   writes the workspace root ("@core"), so it resets the list.
			// A workflow state rename advances the epoch on all three databases.
			const keepRows, newEpoch, resetList = "keep", "epoch", "reset"
			writes := []struct {
				name, kind, outcome string
				write               func()
			}{
				{"create a project", "projects", newEpoch, func() {
					project = authRequest[domain.Project](t, fixture.admin, http.MethodPost, base+"/api/projects", map[string]any{"name": "Kind project", "teamIds": []string{team}}, workspace, http.StatusCreated)
				}},
				{"rename a project", "projects", keepRows, func() {
					authRequest[domain.Project](t, fixture.admin, http.MethodPatch, base+"/api/projects/"+project.ID, map[string]any{"name": "Renamed kind project"}, workspace, http.StatusOK)
				}},
				{"create a label", "labels", keepRows, func() {
					label = authRequest[domain.IssueLabel](t, fixture.admin, http.MethodPost, base+"/api/labels", map[string]string{"name": "Kind label", "color": "#676f88"}, workspace, http.StatusCreated)
				}},
				{"rename a label", "labels", keepRows, func() {
					authRequest[domain.IssueLabel](t, fixture.admin, http.MethodPatch, base+"/api/labels/"+label.ID, map[string]string{"name": "Renamed kind label"}, workspace, http.StatusOK)
				}},
				{"rename a team", "teams", resetList, func() {
					authRequest[domain.Team](t, fixture.admin, http.MethodPatch, base+"/api/workspaces/"+workspace+"/teams/"+team, map[string]any{"name": "Renamed kind team"}, "", http.StatusOK)
				}},
				{"rename a workflow state", "states", newEpoch, func() {
					authRequest[domain.WorkflowState](t, fixture.admin, http.MethodPatch, base+"/api/teams/"+team+"/states/"+state.ID, map[string]any{"name": "Renamed kind state"}, workspace, http.StatusOK)
				}},
				{"favorite a project", "favorites", keepRows, func() {
					authRequest[domain.Favorite](t, fixture.admin, http.MethodPut, base+"/api/favorites/project/"+project.ID, nil, workspace, http.StatusOK)
				}},
				{"create a saved view", "savedViews", keepRows, func() {
					authRequest[domain.SavedView](t, fixture.admin, http.MethodPost, base+"/api/views", map[string]any{"name": "Kind view", "scope": "personal", "resource": "issues"}, workspace, http.StatusCreated)
				}},
				{"create a customer", "customers", keepRows, func() {
					authRequest[domain.Customer](t, fixture.admin, http.MethodPost, base+"/api/customers", map[string]any{"name": "Kind customer"}, workspace, http.StatusCreated)
				}},
				{"create a document", "documents", keepRows, func() {
					authRequest[domain.Document](t, fixture.admin, http.MethodPost, base+"/api/documents", map[string]any{"title": "Kind notes", "teamIds": []string{team}}, workspace, http.StatusCreated)
				}},
			}
			for _, write := range writes {
				delta, before, after := observe(t, write.write)
				if after.AuthzEpoch != before.AuthzEpoch {
					if write.outcome != newEpoch {
						t.Errorf("%s advanced the authorization epoch: %s -> %s", write.name, before.AuthzEpoch, after.AuthzEpoch)
					}
					continue
				}
				if write.outcome == newEpoch {
					t.Errorf("%s should advance the authorization epoch", write.name)
					continue
				}
				var kinds []string
				for _, tx := range delta.Transactions {
					if len(tx.Removals) != 0 {
						t.Errorf("%s removed an issue row: %+v", write.name, tx)
					}
					kinds = append(kinds, tx.Invalidations...)
				}
				t.Logf("%s: %d transactions, invalidations %v, revision %s -> %s", write.name, len(delta.Transactions), kinds, localStoreIssueRevision(before), localStoreIssueRevision(after))
				if !slices.Contains(kinds, write.kind) {
					t.Errorf("%s: expected the %q invalidation, got %v", write.name, write.kind, kinds)
				}
				kept := !slices.ContainsFunc(kinds, func(kind string) bool { return !keep[kind] })
				if kept != (write.outcome == keepRows) {
					t.Errorf("%s emits %v: web/src/lib/local-store-model.ts keeps the rows=%t, want %s", write.name, kinds, kept, write.outcome)
				}
				// The web list keeps its rows only if each part of the revision
				// advances at most once per journal transaction.
				n := int64(len(delta.Transactions))
				metadata := after.SourceVersion().Metadata - before.SourceVersion().Metadata
				issues := after.SourceVersion().Issues - before.SourceVersion().Issues
				if kept && (metadata < 0 || issues < 0 || metadata > n || issues > n) {
					t.Errorf("%s advanced the revision by %d:%d over %d transactions", write.name, metadata, issues, n)
				}
			}

			// Deleting an issue names the issue collection, which resets the list.
			delta, before, after := observe(t, func() {
				authRequest[any](t, fixture.admin, http.MethodDelete, base+"/api/issues/"+issue.ID, nil, workspace, http.StatusNoContent)
			})
			resets := after.AuthzEpoch != before.AuthzEpoch
			for _, tx := range delta.Transactions {
				resets = resets || len(tx.Removals) != 0 || slices.ContainsFunc(tx.Invalidations, func(kind string) bool { return !keep[kind] })
			}
			if !resets {
				t.Fatalf("deleting an issue must reset the issue list: %+v", delta.Transactions)
			}
		})
	}
}
