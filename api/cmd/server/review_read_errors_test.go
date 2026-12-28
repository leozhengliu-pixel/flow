package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func refuseQuery(ctx context.Context, method string) *settingsReadFault {
	fault := failSettingsRead(ctx, method, syscall.ECONNRESET)
	fault.operation = ".QueryContext"
	return fault
}

func TestReviewWebhookRetriesMemberRead(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := resourceAccessScaleFixture(t, repo)
		key, user := f.data.Workspace.URLKey, f.data.Viewer
		host := key + ".example.com"
		if _, err := repo.UpsertCodeHostAccount(t.Context(), domain.CodeHostAccount{ID: "cha_" + user.ID, UserID: user.ID, CodeHost: domain.CodeHostGitLab, HostName: host, BaseURL: "https://" + host, ExternalUserID: "9", Login: "linked-reviewer", AuthType: domain.CodeHostAuthPAT}); err != nil {
			t.Fatal(err)
		}
		defer repo.DeleteCodeHostAccount(t.Context(), user.ID, "cha_"+user.ID)
		var event externalCodeReviewEvent
		event.Action, event.Number, event.Title = "open", 5, "Review"
		event.ObjectAttributes.ID, event.ObjectAttributes.IID, event.ObjectAttributes.URL = 905, 5, "https://"+host+"/acme/app/-/merge_requests/5"
		event.ReviewersGitlab = []struct {
			Username string `json:"username"`
		}{{Username: "linked-reviewer"}}
		apply := func(ctx context.Context, id string) (domain.CodeReview, error) {
			return f.service.applyCodeReviewEvent(ctx, key, domain.CodeHostGitLab, id, event)
		}
		before, err := apply(t.Context(), "first")
		if err != nil || !slices.Contains(before.ReviewerIDs, user.ID) {
			t.Fatal("initial reviewer", err)
		}
		event.Title = "Updated"
		fault := refuseQuery(t.Context(), ".CodeHostAccountsByLogin")
		_, err = apply(fault, "next")
		data, ok := repo.WorkspaceMetadataFields(key, "reviews")
		current, readErr := reviewByID(data, before.ID)
		if !fault.fired.Load() || err == nil || !ok || readErr != nil || !slices.Equal(current.ReviewerIDs, before.ReviewerIDs) || len(current.Events) != len(before.Events) {
			t.Fatal("delivery should wait for reviewer lookup")
		}
		for range 2 {
			updated, err := apply(t.Context(), "next")
			if err != nil || !slices.Equal(updated.ReviewerIDs, before.ReviewerIDs) || len(updated.Events) != len(before.Events)+1 {
				t.Fatal("expected one attributed update", err)
			}
		}
	}
}

func TestReviewImportRetriesMemberRead(t *testing.T) {
	fake := newFakeImportHost(t, false)
	fake.open(21, "Review", "feature")
	handler, s, repo := newReviewImportServer(t, fake, nil)
	const key = "test-workspace"
	user := repo.Account().Viewer
	if _, err := repo.UpsertCodeHostAccount(t.Context(), domain.CodeHostAccount{ID: "cha_import", UserID: user.ID, CodeHost: domain.CodeHostGitHub, HostName: "github.com", BaseURL: "https://github.com", ExternalUserID: "9", Login: "alice", AuthType: domain.CodeHostAuthPAT}); err != nil {
		t.Fatal(err)
	}
	approveImport(t, handler, "github", "acme/store")
	fault := refuseQuery(t.Context(), ".CodeHostAccountsByLogin")
	result, err := s.runReviewImport(fault, key, "manual")
	if !fault.fired.Load() || err != nil || len(result.Errors) == 0 || len(importedReviews(repo, "github")[21]) != 0 {
		t.Fatal("import should wait for member lookup", err)
	}
	source := reviewImportRepository{Provider: domain.CodeHostGitHub, FullName: "acme/store"}
	items, err := repo.ReviewImportItems(t.Context(), key, source.key())
	if err != nil || items[source.pullKey(21)].Fingerprint != "" {
		t.Fatal("unexpected fingerprint before retry", err)
	}
	for attempt, want := range []int{1, 0} {
		result, err = s.runReviewImport(t.Context(), key, "manual")
		reviews := importedReviews(repo, "github")[21]
		if err != nil || result.Imported != want || result.SkippedUnchanged != attempt || len(reviews) != 1 || reviews[0].Author.ID != user.ID {
			t.Fatal("expected one attributed import", err)
		}
	}
}

func TestReviewCommentRetriesInstallationRead(t *testing.T) {
	f := newGitHubAppFixture(t)
	f.install()
	var posts atomic.Int32
	answer := func(body any) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, body) }
	}
	f.routes.Store("GET /repos/acme/store/installation", answer(map[string]any{"id": 42}))
	f.routes.Store("POST /app/installations/42/access_tokens", answer(map[string]any{"token": "test", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}))
	f.routes.Store("POST /repos/acme/store/issues/21/comments", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		writeJSON(w, 201, map[string]int{"id": 99})
	}))
	data := f.repo.Bootstrap()
	review := domain.CodeReview{Provider: domain.CodeHostGitHub, RepositoryOwner: "acme", RepositoryName: "store", Number: 21}
	post := func(ctx context.Context) (*domain.ReviewEventRemote, error) {
		_, ref, err := f.server.postReviewDecision(ctx, data, review, domain.User{}, "comment", "Looks good")
		return ref, err
	}
	fault := refuseQuery(t.Context(), ".CodeHostInstallations")
	if _, err := post(fault); !fault.fired.Load() || err == nil || posts.Load() != 0 {
		t.Fatal("comment should wait for installation lookup")
	}
	if ref, err := post(t.Context()); err != nil || ref == nil || ref.ID != "99" || posts.Load() != 1 {
		t.Fatal("expected one remote comment", err)
	}

	review.ID, review.Status = "review-receipt", "open"
	ws := data.Workspace.URLKey
	if err := f.repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.review", review.ID, nil, func(next *domain.Bootstrap) error {
		next.Reviews = append(next.Reviews, review)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/reviews/{id}/submit", f.server.submitReview)
	handler := f.server.withHTTPCreateReceipts(mux, mux)
	submit := func(ctx context.Context) int {
		req := httptest.NewRequestWithContext(ctx, "POST", "/api/reviews/"+review.ID+"/submit", strings.NewReader(`{"decision":"comment","body":"Ready"}`))
		req.Header.Set("X-Workspace-Key", ws)
		req.Header.Set("Idempotency-Key", "review-comment")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w.Code
	}
	ctx := context.WithValue(workspaceFixtureContext(t.Context()), authUserContextKey{}, data.Viewer)
	fault = refuseQuery(ctx, ".CodeHostInstallations")
	if code := submit(fault); !fault.fired.Load() || code < 500 || posts.Load() != 1 {
		t.Fatalf("review lookup returned %d with %d posts", code, posts.Load())
	}
	if code := submit(ctx); code != 200 || posts.Load() != 2 {
		t.Fatalf("same-key retry returned %d with %d posts", code, posts.Load())
	}
}

func TestReviewImportAdvancesPastUnreadableMembers(t *testing.T) {
	fake := newFakeImportHost(t, false)
	fake.open(33, "Review", "topic")
	handler, s, repo := newReviewImportServer(t, fake, nil)
	approveImport(t, handler, "github", "acme/store", "acme/other")
	fault := refuseQuery(t.Context(), ".CodeHostAccountsByLogin")
	fault.cause = store.ErrMetadataWorkBudget
	result, err := s.runReviewImport(fault, "test-workspace", "manual")
	if err != nil || !fault.fired.Load() || len(result.Errors) == 0 || result.Repositories != 2 || len(importedReviews(repo, "github")[33]) != 0 {
		t.Fatalf("expected both repository scans, got %d: %v", result.Repositories, err)
	}
}
