package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	appconfig "flow/api/internal/config"
	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestScaleCommentActionSettingStartsGenerationAfterReopen(t *testing.T) {
	for _, phase := range []string{"warm", "reopened"} {
		t.Run(phase, func(t *testing.T) {
			calls := &atomic.Int32{}
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(chatToolCallSSE("proposal", "propose_comment_action", map[string]any{"action": "priority", "arguments": map[string]any{"priority": 1}})))
			}))
			t.Cleanup(provider.Close)
			config := sqliteFixtureConfig(filepath.Join(t.TempDir(), "flow.db"))
			newFixture := func() (*store.SQLiteStore, http.Handler) {
				repo := openScaleServerTestStore(t, config)
				s := &server{store: repo, uploadPath: t.TempDir(), authDisabled: true, agent: appconfig.AgentConfig{Enabled: true, ToolsEnabled: true, WriteTools: true, BaseURL: provider.URL, Model: "scripted", MaxOutputTokens: 256}, agentClient: provider.Client()}
				return repo, newHandler(s)
			}
			repo, h := newFixture()
			data := repo.Bootstrap()
			issue := requestJSON[domain.Issue](t, h, "POST", "/api/issues", domain.IssueCreateInput{Title: "Comment actions", TeamID: data.Teams[0].ID}, 201)
			issue = ageIssueForActivityTest(t, repo, data.Workspace.URLKey, issue)
			enabled := true
			requestJSON[domain.UserSettings](t, h, "PATCH", "/api/account/settings", map[string]bool{"agentEnabled": enabled, "suggestedActionsOnComments": enabled}, 200)
			if phase == "reopened" {
				if err := repo.Close(); err != nil {
					t.Fatal(err)
				}
				repo, h = newFixture()
			}
			issuePath := "/api/issues/" + issue.ID
			comment := requestJSON[domain.Comment](t, h, "POST", issuePath+"/comments", domain.CommentCreateInput{Body: "Please make this urgent."}, 201)
			list := func(handler http.Handler) []domain.CommentAction {
				return requestJSON[[]domain.CommentAction](t, handler, "GET", issuePath+"/comment-actions", nil, 200)
			}
			deadline := time.Now().Add(10 * time.Second)
			actions := list(h)
			for len(actions) == 0 && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
				actions = list(h)
			}
			if calls.Load() != 1 || len(actions) != 1 {
				t.Fatalf("got %d provider calls and %d proposals, want one each", calls.Load(), len(actions))
			}
			action := actions[0]
			if action.ID == "" || action.CommentID != comment.ID || action.CommentVersion != comment.Version || action.IssueID != issue.ID ||
				action.TargetUserID != data.Viewer.ID || action.Status != "pending" || action.Action != "priority" || action.Arguments.Priority == nil || *action.Arguments.Priority != 1 {
				t.Fatalf("unexpected generated proposal: %+v", action)
			}
			if err := repo.Close(); err != nil {
				t.Fatal(err)
			}
			_, reopened := newFixture()
			scaleEqualJSON(t, actions, list(reopened))
		})
	}
}
