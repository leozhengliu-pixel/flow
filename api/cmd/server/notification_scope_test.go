package main

import (
	"bytes"
	"context"
	"database/sql"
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
	"flow/api/internal/store"
)

const noticeUnrelated = "notice-unrelated-"
const noticeIssue = "notice-target"

type noticeRead struct {
	query string
	args  []any
}

// The fixture rows stay fixed. Replay the reads without locks after the
// writer returns. The marker is present in both the keys and the bodies.
func (r noticeRead) count(t *testing.T, db *sql.DB, driver string) (int, bool) {
	t.Helper()
	query, _, update := strings.Cut(r.query, " FOR UPDATE")
	query, _, share := strings.Cut(query, " FOR SHARE")
	if update || share {
		query = strings.Replace(query, "SELECT 1 FROM ", "SELECT id FROM ", 1)
	}
	rows, err := db.QueryContext(t.Context(), pinnedRequestRebind(driver, query), r.args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	values := make([]sql.RawBytes, len(cols))
	dest := make([]any, len(cols))
	for i := range values {
		dest[i] = &values[i]
	}
	count := 0
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			t.Fatal(err)
		}
		for _, value := range values {
			if bytes.Contains(value, []byte(noticeUnrelated)) {
				count++
				break
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return count, update || share
}

func enableWelcomeNotices(data *domain.Bootstrap) {
	data.WorkspaceSettings.WelcomeMessageEnabled = true
	data.WorkspaceSettings.WelcomeMessage = "Hello"
	data.WorkspaceSettings.WelcomeMessageEditedByID = data.Viewer.ID
	if data.Settings == nil {
		data.Settings = map[string]any{}
	}
	data.Settings["onboardingAnnouncement"] = map[string]any{"enabled": true, "title": " News ", "message": " Read this "}
}

func noticeWriteFixture(t *testing.T) (scalePlatformFixture, func(func(context.Context))) {
	t.Helper()
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := resourceAccessScaleFixture(t, repo)
	ws := f.data.Workspace.URLKey
	db := openOutageVerificationDB(t, config)
	const size = 300
	if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.notices", "", nil, func(data *domain.Bootstrap) error {
		enableWelcomeNotices(data)
		now := time.Now().UTC()
		if data.Comments == nil {
			data.Comments = map[string][]domain.Comment{}
		}
		for i := range size + 1 {
			id := fmt.Sprintf("%s%d", noticeUnrelated, i)
			if i == size {
				id = noticeIssue
			}
			number := 10000 + i
			data.Issues = append(data.Issues, domain.Issue{ID: id, Identifier: fmt.Sprintf("%s-%d", data.Teams[0].Key, number), Number: number,
				Title: id, Team: data.Teams[0], State: data.States[0], Creator: data.Viewer, Version: 1, CreatedAt: now, UpdatedAt: now})
			data.Comments[id] = []domain.Comment{{ID: id + "-comment", Body: id, User: data.Viewer, Version: 1, CreatedAt: now}}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"issue_records WHERE", "workspace_content_records WHERE kind='comment' AND"} {
		read := noticeRead{"SELECT id FROM " + table + " workspace_key=?", []any{ws}}
		if n, _ := read.count(t, db, config.Driver); n != size {
			t.Fatalf("seeded %d unrelated rows in %s, want %d", n, table, size)
		}
	}
	return f, func(write func(context.Context)) {
		t.Helper()
		var mu sync.Mutex
		var reads []noticeRead
		ctx := store.WithSQLStatementArgsObserverForTesting(workspaceFixtureContext(t.Context()), func(query string, args []any) {
			query = strings.TrimSpace(query)
			if (strings.HasPrefix(query, "SELECT ") || strings.HasPrefix(query, "WITH ")) &&
				(strings.Contains(query, " issue_records ") || strings.Contains(query, " workspace_content_records ")) {
				mu.Lock()
				reads = append(reads, noticeRead{query, slices.Clone(args)})
				mu.Unlock()
			}
		})
		write(ctx)
		mu.Lock()
		observed := slices.Clone(reads)
		mu.Unlock()
		var issues, content, locked int
		for _, read := range observed {
			n, lock := read.count(t, db, config.Driver)
			if strings.Contains(read.query, " workspace_content_records ") {
				content += n
			} else {
				issues += n
			}
			if lock {
				locked += n
			}
		}
		t.Logf("%s reads=%d unrelated issues=%d content=%d locked=%d", config.Driver, len(observed), issues, content, locked)
		if len(observed) == 0 || issues+content+locked != 0 {
			t.Error("want observed reads with zero unrelated rows read or locked")
		}
	}
}

func TestWelcomeNotificationsSkipUnrelatedIssues(t *testing.T) {
	f, check := noticeWriteFixture(t)
	ws, user := f.data.Workspace.URLKey, f.data.Viewer.ID
	check(func(ctx context.Context) { f.service.sendWelcomeMessage(ctx, ws, user) })
	check(func(ctx context.Context) {
		r := scaleSmallReadRequest(f, "/api/workspace/welcome-message/test")
		r.Method = http.MethodPost
		w := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
		if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"sent":true}` {
			t.Fatalf("welcome test returned HTTP %d without confirmation", w.Code)
		}
	})
	data, ok := f.repository.BootstrapFor(ws)
	var welcomes, announcements int
	for _, item := range data.Notifications {
		if item.RecipientID == user && item.SourceID == f.data.Workspace.ID {
			switch item.Type {
			case "welcomeMessage":
				welcomes++
			case "announcement":
				announcements++
			}
		}
	}
	if !ok || welcomes != 2 || announcements != 1 {
		t.Fatalf("stored welcomes=%d announcements=%d", welcomes, announcements)
	}
}

// Compare the same preimage with the original full callbacks. Include
// delivery rows and the search indexes alongside the publication fixture.
func TestNotificationScopeDifferential(t *testing.T) {
	f := scaleTeamCreateSetup(t)
	ws, user := f.data.Workspace.URLKey, f.principals[1].user
	f.editBaseline = enableWelcomeNotices
	compare := func(name string, write func(*server, bool) string) {
		t.Helper()
		run := func(full bool) string {
			got, started := f.coldWritersRun(t, "legacy", []string{"workspaceSettings", "settings"}, func(s *server) string {
				return write(s, full)
			})
			if len(got.State.Events) == 0 || len(got.Webhooks) == 0 || len(got.Realtime) == 0 {
				t.Fatalf("%s: missing event, webhook or realtime publication", name)
			}
			return scaleTriageNormalize(t, []any{got,
				f.rows(t, `SELECT kind,resource_id,id,owner_id,status,data FROM workspace_content_records WHERE workspace_key=? AND kind<>'notification' ORDER BY kind,resource_id,id`, ws),
				f.rows(t, `SELECT id,version,data FROM issue_records WHERE workspace_key=? ORDER BY id`, ws),
				f.rows(t, `SELECT issue_id,content FROM issue_search_documents WHERE workspace_key=? ORDER BY issue_id`, ws),
				f.rows(t, `SELECT field,record_key,content FROM metadata_search_documents WHERE workspace_key=? ORDER BY field,record_key`, ws),
			}, started)
		}
		want, got := run(true), run(false)
		if got != want {
			t.Errorf("%s changed: %s", name, policyFirstDifference(want, got))
		}
	}
	compare("welcome", func(s *server, full bool) string {
		ctx := store.ContextWithActor(workspaceFixtureContext(t.Context()), user)
		w := httptest.NewRecorder()
		if full {
			err := s.store.MutateWorkspace(ctx, ws, "notification.welcome_sent", user.ID, nil, func(data *domain.Bootstrap) error {
				now := time.Now().UTC()
				appendWelcomeNotification(data, user.ID, now)
				appendOnboardingAnnouncement(data, user.ID, now)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			sent := false
			err = s.store.MutateWorkspace(ctx, ws, "notification.welcome_test", "welcome", nil, func(data *domain.Bootstrap) error {
				sent = appendWelcomeNotification(data, data.Viewer.ID, time.Now().UTC())
				return nil
			})
			respondMutation(w, err, http.StatusOK, map[string]bool{"sent": sent})
		} else {
			s.sendWelcomeMessage(ctx, ws, user.ID)
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/workspace/welcome-message/test", nil)
			r.Header.Set("X-Workspace-Key", ws)
			s.testWelcomeMessage(w, r)
		}
		return fmt.Sprint(w.Code, w.Body.String())
	})
	compare("coding approval", func(s *server, full bool) string {
		n := &codingTriggerNotifier{s: s}
		for _, tc := range []struct{ name, issue, requested, team string }{
			{"private", f.hidden.ID, "", ""},
			{"request", "", f.visible.ID, ""},
			{"team", "", "", f.private},
			{"workspace", "", "", ""},
			{"removed", f.gone.ID, "", ""},
		} {
			session := domain.CodingSession{ID: "approval-" + tc.name, WorkspaceKey: ws, IssueID: tc.issue, AgentSessionID: "anchor-" + tc.name}
			request := coding.TriggerStartRequest{IssueID: tc.requested, TeamID: tc.team, Title: "Original", Prompt: "Review this", ExternalSource: "integration"}
			for range 2 {
				var err error
				if full {
					err = n.notifyApprovers(t.Context(), session, request, request.ExternalSource)
				} else {
					err = n.ApprovalRequested(t.Context(), session, request)
				}
				if err != nil {
					t.Fatalf("%s: %v", tc.name, err)
				}
				request.Title = "Retry"
			}
		}
		return ""
	})
}
