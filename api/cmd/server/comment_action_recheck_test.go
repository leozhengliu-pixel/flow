package main

import (
	"context"
	"database/sql"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestCommentActionRecheckAfterInference(t *testing.T) {
	for _, change := range []string{"unchanged", "missed-install", "lost-reply", "edited", "version", "deleted", "suspended"} {
		t.Run(change, func(t *testing.T) {
			config := platformDatabaseFixtureScaleDatabaseConfig(t)
			if config.Driver == "mysql" && change == "missed-install" {
				setFixtureCapture(t, &config, store.RecordJournalCaptureApplication)
			}
			repo := openScaleServerTestStore(t, config)
			f := resourceAccessScaleFixture(t, repo)
			ws, team := f.data.Workspace.URLKey, f.data.Teams[0].ID
			client, user := resourceAccessScaleJoin(t, f, "Writer", idgen.New("proposal-")+"@example.test", "member", team)
			authRequest[domain.UserSettings](t, client, http.MethodPatch, f.host.URL+"/api/account/settings", map[string]bool{"agentEnabled": true, "suggestedActionsOnComments": true}, ws, http.StatusOK)
			root := f.host.URL + "/api/issue-records"
			issue := authRequest[domain.Issue](t, client, http.MethodPost, root, map[string]any{"title": "Review", "teamId": team, "priority": 3}, ws, http.StatusCreated)
			path := root + "/" + issue.ID + "/comments"
			comment := authRequest[domain.Comment](t, client, http.MethodPost, path, domain.CommentCreateInput{Body: "Please make this urgent."}, ws, http.StatusCreated)
			repairFixtureJournal(t, repo)
			head, err := repo.WorkspaceChangeHead(t.Context(), ws)
			if err != nil {
				t.Fatal(err)
			}
			// Enable inference only after posting, then join the generator before
			// checking both the durable events and the reloaded action collection.
			ctx, cancel := context.WithTimeout(store.ContextWithActor(t.Context(), user), 20*time.Second)
			defer cancel()
			reached, resume, done := make(chan struct{}, 1), make(chan struct{}), make(chan struct{})
			provider := newScaleCommentActionProvider(t)
			provider.calls = []map[string]any{{"action": "priority", "arguments": map[string]any{"priority": 1}}}
			provider.before = func() {
				select {
				case reached <- struct{}{}:
				case <-ctx.Done():
					return
				}
				select {
				case <-resume:
				case <-ctx.Done():
				}
			}
			worker := &server{store: repo}
			provider.configure(worker)
			go func() { defer close(done); worker.generateCommentActions(ctx, ws, issue.ID, comment.ID, user) }()
			defer func() { cancel(); <-done }()
			select {
			case <-reached:
			case <-done:
				t.Fatal("generation ended before inference")
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			path += "/" + comment.ID
			var commits atomic.Int32
			switch change {
			case "missed-install", "lost-reply":
				repo.SetWriteCommitForTesting(t, true, nil, func(tx *sql.Tx) error {
					commits.Add(1)
					if change == "lost-reply" {
						return loseUploadReply(tx)
					}
					return tx.Commit()
				}, change == "missed-install")
			case "edited", "version":
				patch := map[string]any{"body": "No change needed."}
				if change == "version" {
					patch = map[string]any{"resolved": true}
				}
				got := authRequest[domain.Comment](t, client, http.MethodPatch, path, patch, ws, http.StatusOK)
				if got.Version == comment.Version || (got.Body == comment.Body) != (change == "version") {
					t.Fatal("unexpected edited comment")
				}
			case "deleted":
				authRequest[any](t, client, http.MethodDelete, path, nil, ws, http.StatusNoContent)
			case "suspended":
				if err := repo.SuspendMember(t.Context(), f.data.Workspace.ID, user.ID); err != nil {
					t.Fatal(err)
				}
			}
			close(resume)
			<-done
			if ctx.Err() != nil {
				t.Fatal(ctx.Err())
			}
			page, err := repo.WorkspaceChanges(ctx, f.data.Workspace.ID, head, 100)
			if err != nil || page.HasMore || page.ResyncRequired {
				t.Fatal("read generation events", err)
			}
			started, updated := 0, 0
			for _, rec := range page.Records {
				if rec.Event.AggregateID == issue.ID {
					switch rec.Event.Type {
					case "comment.actions_started":
						started++
					case "comment.actions_updated":
						updated++
					}
				}
			}
			want := 0
			switch change {
			case "missed-install", "lost-reply":
				want = 1
				if commits.Load() != 1 || f.service.coordinator != nil {
					t.Fatalf("expected one standalone append commit, got %d", commits.Load())
				}
				if err := f.service.ensureCurrentNamedWorkspace(ctx, ws); err != nil || repo.WorkspaceNeedsRefresh(ws) {
					t.Fatal("standalone refresh", err)
				}
			case "unchanged":
				want = 1
			}
			if change != "missed-install" && change != "lost-reply" {
				if err := repo.ReloadWorkspaceFromSQLForTesting(ctx, ws); err != nil {
					t.Fatal(err)
				}
			}
			read, ok, err := repo.BeginInstalledMetadataRead(ctx, ws)
			if err != nil || !ok {
				t.Fatal("read actions", err)
			}
			defer read.Close()
			exists, err := read.CommentActionExists(ctx, comment.ID)
			if err != nil || started != 1 || updated != want || exists != (want == 1) {
				t.Fatalf("started=%d updated=%d exists=%v: %v", started, updated, exists, err)
			}
		})
	}
}
