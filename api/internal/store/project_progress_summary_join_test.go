package store

import (
	"context"
	"reflect"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestProjectProgressOutboxDuringSummary(t *testing.T) {
	for _, when := range []string{"callback", "after-commit"} {
		t.Run(when, func(t *testing.T) {
			const id = "p21-project"
			f := journalScaleDatabase(t)
			ws := f.data.Workspace.URLKey
			at := utcDay(time.Now().UTC()).AddDate(0, 0, -15)
			team := domain.Team{ID: "p21-team", Name: "Selected team", Key: "P21"}
			state := domain.WorkflowState{ID: "p21-started", Name: "Started", Type: "started", TeamID: team.ID}
			// Use a directory-backed creator and status so two full reloads
			// agree even on the timestamps of the creator's preferences.
			issue := domain.Issue{ID: "p21-issue", Identifier: "P21-1", Number: 1, Version: 1, Title: "Before", Team: team, Creator: f.data.Viewer, State: state, CreatedAt: at, UpdatedAt: at, Project: &domain.ProjectSummary{ID: id, Name: "Selected"}}
			if err := f.MutateWorkspace(WithColdWork(t.Context(), "project progress fixture"), ws, "test.progress_summary", "", nil, func(b *domain.Bootstrap) error {
				b.Teams = append(b.Teams, team)
				b.States = append(b.States, state, domain.WorkflowState{ID: "p21-completed", Name: "Completed", Type: "completed", TeamID: team.ID})
				b.Projects = append(b.Projects, domain.Project{ID: id, Name: "Selected", CreatedAt: at, Status: b.ProjectStatuses[0]})
				b.Issues = append(b.Issues, issue)
				b.Webhooks = append(b.Webhooks, domain.Webhook{ID: "p21-hook", Enabled: true, URL: "https://example.invalid"})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			view := coldIncrementalReloadedView(t, f, ws)
			coldIncrementalAssertExact(t, f, view, ws, "fixture")
			scaleIssuePersistenceUpdate(t, view, ws, issue, true)
			job := claimProjectProgressFixture(t, view, ws)
			var calls, commits, published, webhooks int
			var progress domain.Project
			view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
				if e.Type == "project.updated" && e.AggregateID == id {
					published++
				}
			})
			view.SetWebhookSink(func(_ string, e domain.DomainEvent) {
				if e.Type == "project.updated" && e.AggregateID == id {
					webhooks++
				}
			})
			run := func() {
				t.Helper()
				if err := view.RunProjectProgressJob(t.Context(), job); err != nil {
					t.Fatal(err)
				}
				progress = documentPointStoredProject(t, f, id)
				h := progress.ProgressHistory
				if len(h) == 0 || h[len(h)-1].CompletedEstimate != 7 || published != 1 || webhooks != 0 {
					t.Fatalf("worker history=%d events=%d webhooks=%d", len(h), published, webhooks)
				}
			}
			ctx, tr := startMutationTrace(summaryEditContext(context.WithValue(t.Context(), pausedCommitKey{}, true), f.data.Viewer))
			f.db.commitHooks.Store(&commitHooks{afterCommit: func(tx *sqlTx) {
				if tx.metadataCommitStamps[ws] == nil || tx.context().Value(pausedCommitKey{}) == nil {
					return
				}
				commits++
				if tr.holdsLock() {
					t.Fatal("SQL commit inside installation lock")
				}
				if when == "after-commit" {
					run()
				}
			}})
			defer f.db.commitHooks.Store(nil)
			summary := "keep both updates"
			scope := MetadataRecordScope{Write: []RecordKey{{"projects", id}}}
			handled, err := view.TryProjectSummary(ctx, ws, f.data.Workspace.ID, id, domain.ProjectMutationInput{Summary: &summary}, scope, func(b *domain.Bootstrap) error {
				calls++
				if when == "callback" && calls == 1 {
					run()
				}
				if len(b.Projects) != 1 || b.Projects[0].ID != id {
					t.Fatal("unexpected selection")
				}
				b.Projects[0].Summary = summary
				b.Projects[0].UpdatedAt = time.Now().UTC()
				return nil
			})
			if !handled || err != nil {
				t.Fatalf("handled=%t err=%v calls=%d trace=%v", handled, err, calls, tr.stages)
			}
			want := 1
			if when == "callback" {
				want = 2
			}
			var events, jobs int
			if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND aggregate_id=? AND event_type='project.updated'", f.data.Workspace.ID, id).Scan(&events); err != nil {
				t.Fatal(err)
			}
			if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM post_commit_jobs WHERE workspace_key=? AND kind='project_progress'", ws).Scan(&jobs); err != nil {
				t.Fatal(err)
			}
			t.Logf("calls=%d commits=%d events=%d published=%d webhooks=%d jobs=%d", calls, commits, events, published, webhooks, jobs)
			if calls != want || commits != 1 || events != 2 || published != 2 || jobs != 0 || webhooks != 1 {
				t.Fatal("unexpected effects")
			}
			saved := documentPointStoredProject(t, f, id)
			if saved.Summary != summary || !reflect.DeepEqual(saved.ProgressHistory, progress.ProgressHistory) ||
				!reflect.DeepEqual(saved.ScopeHistory, progress.ScopeHistory) ||
				!reflect.DeepEqual(saved.IssueCountHistory, progress.IssueCountHistory) ||
				!reflect.DeepEqual(saved.InProgressScopeHistory, progress.InProgressScopeHistory) ||
				!reflect.DeepEqual(saved.CompletedScopeHistory, progress.CompletedScopeHistory) {
				t.Fatal("lost project edit or progress")
			}
			peerState, err := view.WorkspacePeerState(t.Context(), ws)
			if err != nil {
				t.Fatal(err)
			}
			if !peerState.Current {
				if err := view.RefreshInstalledMetadataSource(t.Context(), ws); err != nil {
					t.Fatal(err)
				}
			}
			coldIncrementalAssertExact(t, f, view, ws, when)
		})
	}
}
