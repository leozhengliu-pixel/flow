package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func draftIDs(drafts []domain.Draft) []string {
	ids := make([]string, 0, len(drafts))
	for _, draft := range drafts {
		ids = append(ids, draft.ID)
	}
	slices.Sort(ids)
	return ids
}

// GET /api/drafts serves the sidebar's Drafts row on routes whose sync
// surface carries no drafts. It returns the caller's full draft records, the
// same ones the bootstrap carries, and never another member's.
func TestListDraftsReturnsOnlyTheCallersDrafts(t *testing.T) {
	for name, repo := range scaleServerTestStores(t) {
		t.Run(name, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace, drafts := f.data.Workspace.URLKey, f.host.URL+"/api/drafts"
			suffix := fmt.Sprint(time.Now().UnixNano())
			member, memberUser := resourceAccessScaleJoin(t, f, "Draft member", "draft-member-"+suffix+"@example.test", "member")

			mine := authRequest[domain.Draft](t, f.admin, http.MethodPost, drafts, map[string]any{"type": "issue", "title": "Owner draft", "body": "owner body", "metadata": map[string]any{"priority": 2}}, workspace, http.StatusCreated)
			theirs := authRequest[domain.Draft](t, member, http.MethodPost, drafts, map[string]any{"type": "issue", "title": "Member draft", "body": "member body"}, workspace, http.StatusCreated)

			listed := authRequest[[]domain.Draft](t, f.admin, http.MethodGet, drafts, nil, workspace, http.StatusOK)
			if len(listed) != 1 || listed[0].ID != mine.ID || listed[0].UserID != f.data.Viewer.ID || listed[0].Title != "Owner draft" || listed[0].Body != "owner body" || listed[0].Metadata["priority"] != float64(2) {
				t.Fatalf("owner drafts = %#v", listed)
			}
			bootstrap := authRequest[domain.Bootstrap](t, f.admin, http.MethodGet, f.host.URL+"/api/bootstrap", nil, workspace, http.StatusOK)
			if got, want := draftIDs(listed), draftIDs(bootstrap.Drafts); !slices.Equal(got, want) {
				t.Fatalf("listed drafts %v, bootstrap drafts %v", got, want)
			}
			listed = authRequest[[]domain.Draft](t, member, http.MethodGet, drafts, nil, workspace, http.StatusOK)
			if len(listed) != 1 || listed[0].ID != theirs.ID || listed[0].UserID != memberUser.ID || listed[0].Body != "member body" {
				t.Fatalf("member drafts = %#v", listed)
			}

			// Deleting a draft removes it from the next read.
			authRequest[json.RawMessage](t, member, http.MethodDelete, drafts+"/"+theirs.ID, nil, workspace, http.StatusNoContent)
			if listed := authRequest[[]domain.Draft](t, member, http.MethodGet, drafts, nil, workspace, http.StatusOK); len(listed) != 0 {
				t.Fatalf("member drafts after delete = %#v", listed)
			}

			// No session, or a session outside the workspace, reads nothing.
			authRequest[json.RawMessage](t, authClient(t), http.MethodGet, drafts, nil, workspace, http.StatusUnauthorized)
			outsider, _ := platformDatabaseFixtureScaleRegisteredClient(t, f.resources, f.host.URL, "Draft outsider", "draft-outsider-"+suffix+"@example.test")
			authRequest[json.RawMessage](t, outsider, http.MethodGet, drafts, nil, workspace, http.StatusForbidden)
		})
	}
}

// The read selects the caller's rows in SQL: other members' drafts add no
// statements and no snapshot decoding.
func TestListDraftsWorkIsIndependentOfOtherMembersDrafts(t *testing.T) {
	for name, repo := range scaleServerTestStores(t) {
		t.Run(name, func(t *testing.T) {
			f := resourceAccessScaleFixture(t, repo)
			workspace := f.data.Workspace.URLKey
			authRequest[domain.Draft](t, f.admin, http.MethodPost, f.host.URL+"/api/drafts", map[string]any{"type": "issue", "title": "Owner draft", "body": "owner body"}, workspace, http.StatusCreated)
			counts := store.CountMetadataReadsForTesting()
			measure := func() (int, int64) {
				t.Helper()
				r := httptest.NewRequest(http.MethodGet, "/api/drafts", nil)
				r.Header.Set("X-Workspace-Key", workspace)
				origin, _ := url.Parse(f.host.URL)
				for _, cookie := range f.admin.Jar.Cookies(origin) {
					r.AddCookie(cookie)
				}
				statements := 0
				r = r.WithContext(store.WithSQLStatementObserver(r.Context(), func(string) { statements++ }))
				before := counts().DecodedBytes
				w := httptest.NewRecorder()
				f.host.Config.Handler.ServeHTTP(w, r)
				var listed []domain.Draft
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &listed) != nil || len(listed) != 1 || listed[0].UserID != f.data.Viewer.ID {
					t.Fatalf("GET /api/drafts = %d %s", w.Code, w.Body.String())
				}
				return statements, counts().DecodedBytes - before
			}
			measure() // Warm the session and workspace caches.
			smallStatements, smallDecoded := measure()

			now := time.Now().UTC()
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "draft.list_budget_seed", "", nil, func(data *domain.Bootstrap) error {
				for index := range 300 {
					data.Drafts = append(data.Drafts, domain.Draft{ID: fmt.Sprintf("foreign-draft-%d", index), UserID: fmt.Sprintf("foreign-user-%d", index%7), Type: "issue", Title: "Foreign", Body: "foreign body", CreatedAt: now, UpdatedAt: now})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			measure()
			largeStatements, largeDecoded := measure()
			if largeStatements != smallStatements || largeDecoded > smallDecoded {
				t.Fatalf("GET /api/drafts with 300 foreign drafts: %d statements, %d decoded bytes; with none: %d statements, %d decoded bytes", largeStatements, largeDecoded, smallStatements, smallDecoded)
			}
		})
	}
}
