package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func connectReviewFixture(t *testing.T, f scalePlatformFixture, links ...string) *fakeReviewGitHub {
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
	return host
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

// Use the original viewer and stored workspace reads with the same writers.
func fullReviewRequest(t *testing.T, s *server, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	data, err := s.workspaceDataWithError(r)
	if err != nil {
		t.Fatal(err)
	}
	if !reviewMemberCanAct(w, data) {
		return
	}
	review, err := reviewByID(data, r.PathValue("id"))
	if err != nil {
		respondMutation(w, err, http.StatusOK, nil)
		return
	}
	if r.Method == http.MethodPut {
		var input domain.DeployPreviewInput
		if decodeJSON(w, r, &input) {
			s.saveReviewPreview(w, r, review.ID, input)
		}
		return
	}
	var input struct {
		Force *bool `json:"force"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	stored, ok := s.store.WorkspaceMetadata(data.Workspace.URLKey)
	if !ok {
		t.Fatal("missing workspace")
	}
	updated, err := s.syncStoredReview(r.Context(), data.Workspace.URLKey, stored, review.ID, input.Force == nil || *input.Force)
	if errors.Is(err, errReviewNotSynced) {
		writeJSON(w, http.StatusOK, review)
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	writeJSON(w, http.StatusOK, updated)
}

func TestReviewSyncAndPreviewDifferential(t *testing.T) {
	f := notificationsSetup(t)
	repo, ws := f.repository, f.data.Workspace.URLKey
	member, guest := f.principals[2].user, f.principals[3].user
	key := &domain.APIKey{Scopes: []string{"read", "write"}, TeamRestriction: "selected", TeamIDs: []string{f.public}}
	public := authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
		map[string]any{"title": "Review target", "teamId": f.public}, ws, 201)
	data, ok := repo.BootstrapFor(ws)
	if !ok {
		t.Fatal("missing workspace")
	}
	index := slices.IndexFunc(data.Issues, func(issue domain.Issue) bool { return issue.Title == "M2 private grant" })
	if index < 0 {
		t.Fatal("missing private issue")
	}
	private := data.Issues[index]
	connectReviewFixture(t, f.scalePlatformFixture, private.ID, public.ID)
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.review_access", "", nil, func(data *domain.Bootstrap) error {
		data.Reviews = append(data.Reviews, domain.CodeReview{ID: "hidden", IssueIDs: []string{private.ID}},
			domain.CodeReview{ID: "local", IssueIDs: []string{private.ID, public.ID}, TeamReviewers: []string{private.Team.ID, f.public}})
		data.Favorites = append(data.Favorites, domain.Favorite{ID: "star", UserID: member.ID, ResourceType: "review", ResourceID: "local"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	baseline, ok := repo.BootstrapFor(ws)
	if !ok {
		t.Fatal("missing review baseline")
	}
	ready := domain.DeployPreviewInput{State: "ready", URL: "https://example.test/build"}
	auto := map[string]bool{"force": false}
	type step struct {
		ref    string
		user   domain.User
		key    *domain.APIKey
		body   any
		status int
		event  string
	}
	steps := []step{
		{"missing", member, nil, auto, 404, ""},
		{"missing", member, nil, ready, 404, ""},
		{"hidden", member, nil, auto, 404, ""},
		{"hidden", f.data.Viewer, key, ready, 404, ""},
		{"connected", guest, nil, auto, 403, ""},
		{"connected", guest, nil, ready, 403, ""},
		{"local", member, nil, auto, 200, ""},
		{"local", f.data.Viewer, key, auto, 200, ""},
		{"connected", member, nil, auto, 200, "review.synced"},
		{"connected-slug", member, nil, auto, 200, ""},
		{"connected", f.data.Viewer, key, map[string]bool{}, 200, "review.synced"},
		{"connected", member, nil, domain.DeployPreviewInput{State: "building"}, 200, "code_review.preview"},
		{"connected", f.data.Viewer, key, ready, 200, "code_review.preview"},
		{"connected", member, nil, ready, 200, ""},
	}
	var want []string
	for _, legacy := range []bool{true, false} {
		if !legacy {
			if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.review_restore", "", nil, func(data *domain.Bootstrap) error {
				data.Reviews, data.Activities = baseline.Reviews, baseline.Activities
				data.Notifications, data.NotificationDeliveries = baseline.Notifications, baseline.NotificationDeliveries
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		started := time.Now().UTC()
		for i, tc := range steps {
			r := f.literalRequest(tc.user, tc.key, tc.body)
			r = r.WithContext(workspaceFixtureContext(r.Context()))
			r.SetPathValue("id", tc.ref)
			r.URL.Path = "/api/reviews/" + tc.ref + "/sync"
			if _, preview := tc.body.(domain.DeployPreviewInput); preview {
				r.Method, r.URL.Path = http.MethodPut, "/api/reviews/"+tc.ref+"/previews"
			}
			head, err := repo.WorkspaceChangeHead(t.Context(), ws)
			if err != nil {
				t.Fatal(err)
			}
			var hooks []domain.DomainEvent
			var live []domain.RealtimeEvent
			repo.SetWebhookSink(func(_ string, e domain.DomainEvent) { hooks = append(hooks, e) })
			repo.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { live = append(live, e) })
			w := httptest.NewRecorder()
			switch {
			case legacy:
				fullReviewRequest(t, f.service, w, r)
			case r.Method == http.MethodPut:
				f.service.putReviewPreview(w, r)
			default:
				f.service.syncReviewFromCodeHost(w, r)
			}
			repo.SetWebhookSink(nil)
			repo.SetRealtimeSink(nil)
			if w.Code != tc.status {
				t.Fatalf("step %d legacy=%v: HTTP %d, want %d", i, legacy, w.Code, tc.status)
			}
			changes, err := repo.WorkspaceChanges(t.Context(), f.data.Workspace.ID, head, 100)
			if err != nil || changes.ResyncRequired || changes.HasMore {
				t.Fatalf("reading changes: %v", err)
			}
			var events []any
			for _, item := range changes.Records {
				e := item.Event
				events = append(events, []any{e.Type, e.AggregateID, item.ActorID, e.Payload})
			}
			n := 0
			if tc.event != "" {
				n = 1
			}
			if len(events) != n || len(hooks) != n || len(live) != n || n == 1 && changes.Records[0].Event.Type != tc.event {
				t.Fatalf("step %d: events=%d webhooks=%d realtime=%d, want %q", i, len(events), len(hooks), len(live), tc.event)
			}
			audit, err := repo.ListAuditEntries(t.Context(), f.data.Workspace.ID, store.AuditQuery{Since: started})
			if err != nil {
				t.Fatal(err)
			}
			for j := range audit {
				audit[j].ID, audit[j].Seq, audit[j].Hash = "", 0, ""
			}
			rows := scaleTriageWriterFixture{reader: f.reader}
			search := rows.rows(t, "SELECT issue_id,content FROM issue_search_documents WHERE workspace_key=? ORDER BY issue_id", ws)
			reviews := rows.rows(t, "SELECT record_key,data FROM workspace_metadata_records WHERE workspace_key=? AND field='reviews' ORDER BY record_key", ws)
			got := scaleTriageNormalize(t, []any{w.Code, json.RawMessage(w.Body.Bytes()), reviews, discussionWriteSql(t, f), search,
				audit, events, webhooksEffects(t, hooks, live)}, started)
			if legacy {
				want = append(want, got)
			} else if got != want[i] {
				t.Errorf("step %d %s: %s", i, r.URL.Path, policyFirstDifference(want[i], got))
			}
		}
	}
}
