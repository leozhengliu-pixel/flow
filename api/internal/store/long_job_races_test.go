package store

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestFullMutationRechecksIssueNumber(t *testing.T) {
	for name, pair := range peerStoreSets(t) {
		t.Run(name, func(t *testing.T) {
			first, second := pair[0], pair[1]
			ws, template := peerWorkspace(t, second)
			id := "bulk-" + raceStamp()
			template = createPeerIssue(t, second, ws, "start-"+id, template)
			ctx := WithColdWork(scaleResourceOutputContext(t), "full callback")
			var published int
			first.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
				if e.AggregateID == id {
					published++
				}
			})
			release, wait := pausedMutation(t, func(callback func(*domain.Bootstrap) error) error {
				return first.MutateWorkspace(ctx, ws, "test.bulk", id, nil, callback)
			}, func(data *domain.Bootstrap) error {
				next := 1
				for _, issue := range data.Issues {
					next = max(next, issue.Number+1)
				}
				added := template
				added.ID, added.Identifier, added.Number = id, fmt.Sprintf("BULK-%d", next), next
				data.Issues = append([]domain.Issue{added}, data.Issues...)
				return nil
			})
			peer := createPeerIssue(t, second, ws, "other-"+id, template)
			release()
			calls, err := wait()
			if err != nil {
				t.Fatal(err)
			}
			got, err := first.IssueRecord(ctx, ws, id)
			if err != nil || calls != 2 || published != 1 || got.Number != peer.Number+1 {
				t.Fatalf("callbacks=%d publications=%d number=%d after %d: %v", calls, published, got.Number, peer.Number, err)
			}
		})
	}
}

func TestWorkflowIssueNumberSelection(t *testing.T) {
	for _, mode := range []string{"create", "notify", "full"} {
		t.Run(mode, func(t *testing.T) {
			f, issue := scaleIssuePersistenceFixture(t, nil, nil)
			ws, id, action := f.data.Workspace.URLKey, "number-workflow", "createIssue"
			if mode == "notify" {
				action = "notify"
			}
			if mode == "full" {
				id = issue.ID // The entity lookup needs the full image.
			}
			if err := f.MutateWorkspace(WithColdWork(t.Context(), "workflow fixture"), ws, "test.workflow", "", nil, func(data *domain.Bootstrap) error {
				data.WorkflowDefinitions = []domain.WorkflowDefinition{{ID: id, Enabled: true, CreatorID: data.Viewer.ID,
					Actions: []domain.WorkflowAction{{Type: action, Config: map[string]string{"teamId": issue.Team.ID}}}}}
				data.WorkflowRuns = []domain.WorkflowRun{}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if mode == "create" {
				if _, err := f.db.ExecContext(t.Context(), "UPDATE issue_number_sequences SET last_number=100 WHERE workspace_key=?", ws); err != nil {
					t.Fatal(err)
				}
			}
			view := coldIncrementalReloadedView(t, f, ws)
			locked, folded := false, false
			ctx := WithSQLStatementObserver(scaleResourceOutputContext(t), func(q string) {
				if strings.Contains(q, "issue_number_sequences") && (strings.Contains(q, "FOR UPDATE") || strings.Contains(q, "INSERT INTO")) {
					locked = true
				}
				if strings.HasPrefix(q, "SELECT MAX(") && strings.Contains(q, "FROM issue_records") && strings.Contains(q, "number") {
					folded = true
					if !locked {
						t.Error("issue number read before sequence reservation")
					}
				}
			})
			calls := 0
			err := view.MutateWorkflowRun(ctx, ws, id, "", "", nil, func(data *domain.Bootstrap) error {
				calls++
				if mode == "create" && workflowInputsNextIssueNumber(data.Issues) != 101 {
					t.Fatal("creation did not use the reserved sequence")
				}
				if mode != "full" {
					return ErrNoMutation
				}
				next := 1
				for _, row := range data.Issues {
					next = max(next, row.Number+1)
				}
				if calls == 1 {
					peer := issue
					peer.ID, peer.Identifier, peer.Number = "peer", "OTHER-2", 2
					tx := beginFenceTx(t, f.SQLiteStore)
					if err := writeIssueNumber(t.Context(), tx, ws, peer.Number); err != nil {
						return err
					}
					if err := f.importIssueRecordBatch(t.Context(), tx, ws, []domain.Issue{peer}); err != nil {
						return err
					}
					if err := tx.Commit(); err != nil {
						return err
					}
				}
				added := issue
				added.ID, added.Identifier, added.Number = "created", fmt.Sprintf("NEW-%d", next), next
				data.Issues = append([]domain.Issue{added}, data.Issues...)
				data.WorkflowRuns = append(data.WorkflowRuns, domain.WorkflowRun{ID: "run", WorkflowID: id, Status: "succeeded"})
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if mode == "full" {
				got, err := f.IssueRecord(t.Context(), ws, "created")
				if err != nil || got.Number != 3 || calls != 2 {
					t.Fatalf("number=%d callbacks=%d: %v", got.Number, calls, err)
				}
			} else if calls != 1 || locked != (mode == "create") || folded {
				t.Fatalf("callbacks=%d locked=%t folded=%t", calls, locked, folded)
			}
		})
	}
}

func TestPulseSummaryStandalonePolicy(t *testing.T) {
	for _, marked := range []bool{false, true} {
		t.Run(fmt.Sprint(marked), func(t *testing.T) {
			f, view, ws, candidates := pulseRefreshFixture(t)
			if err := f.MutateWorkspace(WithColdWork(t.Context(), "disable Pulse"), ws, "workspace.updated", "", nil, func(data *domain.Bootstrap) error {
				data.WorkspaceSettings.FeatureFlags["pulse"] = false
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if marked {
				view.metadataResidency.logical[ws].behind.Store(true)
			}
			prepares := 0
			err := view.CommitPulseSummaries(t.Context(), ws, candidates, func(in PulseSummaryDispatchInput) (PulseSummaryDispatch, error) {
				prepares++
				return scalePulseSummaryPrepare(in)
			})
			if err != nil || prepares != 0 {
				t.Fatalf("disabled schedule prepared %d summaries: %v", prepares, err)
			}
		})
	}
}

func TestStandaloneJobSource(t *testing.T) {
	for _, mode := range []string{"workflow", "cycle", "full", "session"} {
		t.Run(mode, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			if mode == "workflow" {
				writerPeerChange(t, f, ws, 1)
			} else {
				view.metadataResidency.logical[ws].behind.Store(true)
			}
			want, readErr := readMetadataStamp(t.Context(), f.db, ws)
			if readErr != nil {
				t.Fatal(readErr)
			}
			ctx := scaleResourceOutputContext(t)
			calls := 0
			callback := func(*domain.Bootstrap) error {
				calls++
				if source := view.metadataResidency.logical[ws]; source.Stamp() != want || source.behind.Load() {
					t.Error("callback used a stale source")
				}
				return ErrNoMutation
			}
			var err error
			switch mode {
			case "workflow":
				err = view.MutateWorkflowRun(ctx, ws, "ci-flow-0", "", "", nil, callback)
			case "session":
				scope := AgentSessionLifecycleScope{ID: "session", OwnerID: &f.data.Viewer.ID, FirstSession: true, HeaderOnly: true, PersistActor: true}
				err = view.MutateAgentSessionLifecycle(ctx, ws, "agent.session_read", "session", scope, callback)
			default:
				ctx = ContextWithCycleScheduleMaintenance(ctx, time.Now().UTC())
				ctx = WithMutationScope(ctx, MutationScope{Resolve: func(domain.Bootstrap) MutationScope { return MutationScope{} }})
				write := view.mutateBoundedScopedImage
				if mode == "full" {
					write = view.mutateBoundedScopedImageFull
				}
				err = write(ctx, ws, "cycle.updated", nil, cycleScheduleImageProfile{}, func(data *domain.Bootstrap) (string, error) { return "", callback(data) })
			}
			if err != nil || calls != 1 {
				t.Fatalf("callbacks=%d: %v", calls, err)
			}
		})
	}
}

func TestWorkspaceRenameLocksRecordSources(t *testing.T) {
	f, issue := scaleIssuePersistenceFixture(t, nil, nil)
	ctx, ws := t.Context(), f.data.Workspace.URLKey
	tx := beginFenceTx(t, f.SQLiteStore)
	if err := writeContentRecord(ctx, tx, ws, "activity", issue.ID, domain.ActivityEvent{ID: "activity", Type: "issue.created", CreatedAt: issue.CreatedAt}); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO issue_subscriber_records(workspace_key,issue_id,user_id) VALUES(?,?,?)", ws, issue.ID, "reader"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	next := f.data.Workspace
	next.URLKey = ws + "-moved"
	rename := func() error { _, err := f.UpdateWorkspace(ctx, ws, next); return err }
	for _, table := range []string{"issue_records", "issue_number_sequences", "workspace_content_records"} {
		if f.dialect == "sqlite" {
			if err := rename(); err != nil {
				t.Fatal(err)
			}
		} else {
			requireLockOrder(t, f, rowLock{"SELECT 1 FROM " + table + " WHERE workspace_key=?", []any{ws}},
				rowLock{"SELECT user_id FROM issue_subscriber_records WHERE workspace_key=?", []any{ws}}, rename)
		}
		var key string
		if err := f.db.QueryRowContext(ctx, "SELECT workspace_key FROM issue_subscriber_records WHERE workspace_key=? AND user_id='reader'", next.URLKey).Scan(&key); err != nil {
			t.Fatal(table, err)
		}
		if _, err := f.UpdateWorkspace(ctx, next.URLKey, f.data.Workspace); err != nil {
			t.Fatal(err)
		}
	}
}

func TestImportIssueSequenceOrder(t *testing.T) {
	f, existing := scaleIssuePersistenceFixture(t, nil, nil)
	added := existing
	added.ID, added.Identifier, added.Number = "imported", "P21-2", 2
	existing.Title = "Updated"
	locked, grants, sequence, inserted := false, false, false, false
	ctx := WithSQLStatementObserver(t.Context(), func(q string) {
		switch {
		case strings.Contains(q, "FROM issue_records ") && strings.Contains(q, "FOR UPDATE"):
			locked = strings.Contains(q, "ORDER BY")
		case strings.Contains(q, "FROM issue_permission_records") && strings.Contains(q, "FOR UPDATE"):
			grants = locked
		case strings.HasPrefix(q, "INSERT INTO issue_number_sequences"):
			sequence = f.dialect == "sqlite" || grants
		case strings.HasPrefix(q, "INSERT INTO issue_records("):
			inserted = sequence
		}
	})
	if err := f.ImportIssues(ctx, f.data.Workspace.URLKey, []domain.Issue{added, existing}); err != nil {
		t.Fatal(err)
	}
	if !inserted {
		t.Fatalf("expected issues, permissions and sequence before insert: locks=%t grants=%t sequence=%t", locked, grants, sequence)
	}
}
