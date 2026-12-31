package main

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestStandaloneCommentActionsConcurrentPATCH(t *testing.T) {
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	provider := newScaleCommentActionProvider(t)
	provider.calls = []map[string]any{{"action": "priority", "arguments": map[string]any{"priority": 1}}}
	f := resourceAccessScaleFixture(t, repo)
	if f.service.coordinator != nil || !repo.SmallRecordWritesEnabled() || !repo.RecordJournalReady() {
		t.Fatal("expected a standalone server with bounded metadata and a ready journal")
	}
	provider.configure(f.service)
	ws := f.data.Workspace.URLKey
	authRequest[domain.UserSettings](t, f.admin, http.MethodPatch, f.host.URL+"/api/account/settings",
		map[string]bool{"agentEnabled": true, "suggestedActionsOnComments": true}, ws, http.StatusOK)
	const root = "/api/issue-records/"
	create := func(title string) string {
		t.Helper()
		return authRequest[domain.Issue](t, f.admin, http.MethodPost, f.host.URL+"/api/issue-records",
			map[string]any{"title": title, "teamId": f.data.Teams[0].ID, "priority": 3}, ws, http.StatusCreated).ID
	}
	source, other, first, second := create("Source"), create("Discussion"), create("First"), create("Second")
	repairFixtureJournal(t, repo)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	// Select the first claim by its event. At this point the commit has
	// returned the connection and SQLite writer turn, even on a small pool.
	paused, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	match := pinnedRequestRebind(config.Driver, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND aggregate_id=? AND event_type='comment.actions_started'")
	repo.PauseAfterCommitForTesting(t, func(tx *sql.Tx) (bool, error) {
		var n int
		err := tx.QueryRowContext(ctx, match, f.data.Workspace.ID, source).Scan(&n)
		return n == 1, err
	}, func() {
		close(paused)
		select {
		case <-resume:
		case <-ctx.Done():
		}
	})
	updated := make(chan struct{})
	published := sync.OnceFunc(func() { close(updated) })
	repo.SetRealtimeSink(func(workspace string, event domain.RealtimeEvent) {
		if workspace == ws && event.Type == "comment.actions_updated" && event.AggregateID == source {
			published()
		}
	})
	authRequest[domain.Comment](t, f.admin, http.MethodPost, f.host.URL+root+source+"/comments",
		domain.CommentCreateInput{Body: "Please make this urgent."}, ws, http.StatusCreated)
	select {
	case <-paused:
	case <-ctx.Done():
		t.Fatal("background comment action claim did not reach commit")
	}

	defer store.SetInteractiveWriteAdmissionBudgetForTesting(time.Second)()
	request := discussionLagFixture{scalePlatformFixture: f, workspace: ws, member: f.admin, handler: f.host.Config.Handler}
	var group sync.WaitGroup
	for _, call := range []struct {
		method, path, body string
		want               int
	}{
		{http.MethodPost, root + other + "/comments", `{"body":"Please review this."}`, http.StatusCreated},
		{http.MethodPatch, root + first, `{"title":"Edited first"}`, http.StatusOK},
		{http.MethodPatch, root + second, `{"title":"Edited second"}`, http.StatusOK},
	} {
		group.Go(func() {
			w := request.send(ctx, call.method, call.path, call.body)
			if w.Code != call.want {
				t.Errorf("%s %s returned %d, want %d, Server-Timing=%s", call.method, call.path, w.Code, call.want, strings.Join(w.Header().Values("Server-Timing"), ", "))
			}
		})
	}
	group.Wait()
	release()
	select {
	case <-updated:
	case <-ctx.Done():
		t.Fatal("missing proposal after resuming the comment action claim")
	}
}
