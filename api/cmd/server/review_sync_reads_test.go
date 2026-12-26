package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func connectReviewFixture(t *testing.T, f scalePlatformFixture, links ...string) {
	t.Helper()
	host := newFakeReviewGitHub(t)
	t.Setenv("FLOW_INTEGRATION_GITHUB_API_URL", host.server.URL)
	f.service.devLoopbackCodeHosts = true
	ws := f.data.Workspace.URLKey
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.review_connection", "", nil, func(data *domain.Bootstrap) error {
		data.IntegrationConnections = []domain.IntegrationConnection{{ID: "review-host", Provider: domain.CodeHostGitHub,
			Status: "connected", OAuthAuthorized: true, Config: map[string]string{"apiUrl": host.server.URL}}}
		data.Reviews = append(data.Reviews, domain.CodeReview{ID: "connected", SlugID: "connected-slug", Status: "open",
			Provider: domain.CodeHostGitHub, RepositoryOwner: "jiaozongben", RepositoryName: "flow-coding-test", Number: 7, IssueIDs: links})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	seedIntegrationOAuthTokens(t, f.repository, ws, "review-host", "local-test-token", "")
}

func TestReviewSyncAndPreviewSkipUnrelatedIssues(t *testing.T) {
	f, observe := reviewReadFixture(t, 0)
	connectReviewFixture(t, f, reviewAnchor)
	cookie := outageCookie(f.data.Workspace.URLKey, sessionTokenOf(t, f.admin, f.host.URL))
	call := func(method, suffix, body string) domain.CodeReview {
		t.Helper()
		r := outageRequest{method, "/api/reviews/connected" + suffix, body, cookie}
		var w *httptest.ResponseRecorder
		t.Log(method, suffix, body)
		observe(t, 0, func(ctx context.Context) { w = r.serve(ctx, f.host.Config.Handler) })
		var got domain.CodeReview
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.ID != "connected" ||
			!slices.Equal(got.IssueIDs, []string{reviewAnchor}) || got.SyncError != "" {
			t.Fatalf("unexpected connected review response (HTTP %d)", w.Code)
		}
		return got
	}

	// The client opens the detail and requests a non-forced sync even on a fresh review.
	call(http.MethodGet, "", "")
	first := call(http.MethodPost, "/sync", `{"force":false}`)
	if first.SyncedAt == nil || len(first.Files) != 3 {
		t.Fatal("opening the unsynced review did not fetch its files")
	}
	call(http.MethodGet, "", "")
	clones := store.WorkspaceMetadataClonesForTesting()
	fresh := call(http.MethodPost, "/sync", `{"force":false}`)
	if fresh.SyncedAt == nil || !fresh.SyncedAt.Equal(*first.SyncedAt) || store.WorkspaceMetadataClonesForTesting() != clones {
		t.Error("fresh sync refreshed the review or cloned workspace metadata")
	}
	forced := call(http.MethodPost, "/sync", `{"force":true}`)
	if forced.SyncedAt == nil || !forced.SyncedAt.After(*first.SyncedAt) {
		t.Error("forced sync did not refresh the review")
	}
	preview := call(http.MethodPut, "/previews", `{"state":"ready","url":"https://example.test/build"}`)
	if len(preview.Previews) != 1 || preview.Previews[0].State != "ready" {
		t.Error("missing ready preview")
	}
}
