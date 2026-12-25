package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

const summaryProjectID = "ci-project-05"

func summaryEditContext(ctx context.Context, user domain.User) context.Context {
	ctx, _ = WithPostCommitPlan(ContextWithActor(ctx, user), "project.updated")
	return WithScopedSelectionWrite(ctx)
}

func editSummary(ctx context.Context, view *SQLiteStore, workspace, summary string, prepare func(*domain.Bootstrap) error) error {
	scope := MetadataRecordScope{Write: []RecordKey{{"projects", summaryProjectID}}}
	return view.MutateWorkspaceScoped(ctx, workspace, "project.updated", summaryProjectID, domain.ProjectMutationInput{Summary: &summary}, scope, func(data *domain.Bootstrap) error {
		if len(data.Projects) != 1 || data.Projects[0].ID != summaryProjectID {
			return ErrMetadataRecordQuery
		}
		if prepare != nil {
			if err := prepare(data); err != nil {
				return err
			}
		}
		p := &data.Projects[0]
		if p.Summary == summary {
			return ErrNoMutation
		}
		p.Summary = summary
		p.UpdatedAt = time.Now().UTC()
		return nil
	})
}

func TestProjectScopedSummaryRetryAndPublication(t *testing.T) {
	for _, other := range []string{summaryProjectID, "ci-project-08"} {
		t.Run(other, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			peer := coldIncrementalReloadedView(t, f, ws)
			var callbacks, locks int
			var events []domain.RealtimeEvent
			var trace WorkspaceReloadTrace
			view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error { locks++; return apply() }))
			view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
				if !view.writeMu.TryLock() {
					t.Error("published while holding writeMu")
				} else {
					view.writeMu.Unlock()
				}
				events = append(events, e)
			})
			ctx := WithWorkspaceReloadTrace(summaryEditContext(t.Context(), f.data.Viewer), &trace)
			const summary = "summary-index-unrelated"
			if err := editSummary(ctx, view, ws, summary, func(data *domain.Bootstrap) error {
				callbacks++
				if callbacks == 1 {
					return pointProjectAdd(ContextWithActor(t.Context(), f.data.Viewer), peer, ws, other, "peer", nil)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			want := 1
			if other == summaryProjectID {
				want++
			}
			if callbacks != want || len(events) != 1 || locks != 0 || trace.DeltaAttempts != 0 || trace.FullAttempts != 0 {
				t.Fatalf("callbacks=%d want=%d events=%d locks=%d trace=%+v", callbacks, want, len(events), locks, trace)
			}
			if err := editSummary(ctx, view, ws, summary, nil); err != nil {
				t.Fatal(err)
			}
			var count int
			if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='project.updated' AND aggregate_id=?", f.data.Workspace.ID, summaryProjectID).Scan(&count); err != nil || count != 1 || len(events) != 1 || locks != 0 {
				t.Fatalf("no-op events=%d published=%d locks=%d err=%v", count, len(events), locks, err)
			}
			var e struct{ Entity domain.Project }
			if err := json.Unmarshal(events[0].Payload, &e); err != nil || e.Entity.ID != summaryProjectID || e.Entity.Summary != summary || e.Entity.Description != "R&D <notes>" {
				t.Fatalf("wrong realtime postimage: %v", err)
			}
			if other == summaryProjectID {
				requirePointResources(t, e.Entity, "peer")
			}
			requirePointResources(t, documentPointStoredProject(t, f, other), "peer")
			var indexed string
			if err := f.db.QueryRowContext(ctx, "SELECT content FROM metadata_search_documents WHERE workspace_key=? AND field='projects' AND record_key=?", ws, summaryProjectID).Scan(&indexed); err != nil || !strings.Contains(indexed, summary) {
				t.Fatalf("missing indexed summary: %v", err)
			}
			source, err := view.retainMetadataLogicalSource(t.Context(), ws)
			if err != nil {
				t.Fatal(err)
			}
			defer source.Release()
			if !source.behind.Load() {
				t.Fatal("partial publication certified as current")
			}
		})
	}
}

// A project deleted between the callback and its locks is an unknown project,
// not a busy database. Someone who lost access meanwhile learns nothing.
func TestProjectScopedSummaryDeletedProject(t *testing.T) {
	for _, revoked := range []bool{false, true} {
		t.Run(map[bool]string{false: "member", true: "signed out"}[revoked], func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			_, token, err := f.createSession(t.Context(), f.data.Viewer)
			if err != nil {
				t.Fatal(err)
			}
			ctx := WithProjectResourceSession(summaryEditContext(t.Context(), f.data.Viewer), token, allowProjectFixtureMethod)
			unknown := errors.New("unknown project")
			calls, missing := 0, 0
			summary := "deleted meanwhile"
			err = view.MutateWorkspaceScoped(ctx, ws, "project.updated", summaryProjectID, domain.ProjectMutationInput{Summary: &summary}, MetadataRecordScope{Write: []RecordKey{{"projects", summaryProjectID}}}, func(data *domain.Bootstrap) error {
				if calls++; len(data.Projects) == 0 {
					missing++
					return unknown
				}
				tx := beginFenceTx(t, f.SQLiteStore)
				if _, err := tx.ExecContext(t.Context(), "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", ws, summaryProjectID); err != nil {
					return err
				}
				if err := tx.Commit(); err != nil {
					return err
				}
				if revoked {
					if err := f.Logout(t.Context(), token); err != nil {
						return err
					}
				}
				data.Projects[0].Summary, data.Projects[0].UpdatedAt = summary, time.Now().UTC()
				return nil
			})
			want, answered := unknown, 1
			if revoked {
				want, answered = ErrAuthForbidden, 0
			}
			if !errors.Is(err, want) || errors.Is(err, ErrDatabaseWriteBusy) || calls != 1+answered || missing != answered {
				t.Fatalf("callbacks=%d without the project=%d err=%v", calls, missing, err)
			}
		})
	}
}

// Reproduce a commit during preparation, before the local write lock.
// Distinguish another user's edit on a different project from
// an update to our own project. Only the winning attempt may publish.
func TestProjectScopedSummaryStalePreparation(t *testing.T) {
	for _, mode := range []string{"root", "project", "unrelated"} {
		t.Run(mode, func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			actor, token := rotationMember(t, f, true)
			view := coldIncrementalReloadedView(t, f, ws)
			peer := coldIncrementalReloadedView(t, f, ws)
			_, ownerToken, err := f.createSession(t.Context(), f.data.Viewer)
			if err != nil {
				t.Fatal(err)
			}
			ctx, trace := startMutationTrace(WithProjectResourceSession(summaryEditContext(t.Context(), f.data.Viewer), ownerToken, allowProjectFixtureMethod))
			var callbacks, published int
			view.SetRealtimeSink(func(string, domain.RealtimeEvent) { published++ })
			err = editSummary(ctx, view, ws, "ours", func(*domain.Bootstrap) error {
				callbacks++
				if callbacks > 1 {
					return nil
				}
				const other = "ci-project-08"
				if mode == "root" {
					before := readSummaryRotation(t, f, actor, true, false)
					write := WithProjectResourceSession(summaryEditContext(t.Context(), actor), token, allowProjectFixtureMethod)
					scope := MetadataRecordScope{Write: []RecordKey{{"projects", other}}}
					summary := "peer edit"
					ok, err := peer.TryProjectSummary(write, ws, f.data.Workspace.ID, other, domain.ProjectMutationInput{Summary: &summary}, scope, func(data *domain.Bootstrap) error {
						data.Projects[0].Summary = summary
						data.Projects[0].UpdatedAt = time.Now().UTC()
						return nil
					})
					if !ok {
						t.Fatal("peer bypassed the summary writer")
					}
					after := readSummaryRotation(t, f, actor, true, false)
					if after.root != before.root || !resourceWireEqual(after.viewer, before.viewer) || documentPointStoredProject(t, f, other).Summary != summary {
						t.Fatal("peer changed the default viewer or lost its edit")
					}
					return err
				}
				id := summaryProjectID
				if mode == "unrelated" {
					id = other
				}
				return pointProjectAdd(ContextWithActor(t.Context(), f.data.Viewer), peer, ws, id, "peer", nil)
			})
			if err != nil {
				t.Fatal(err)
			}
			var stale []string
			for _, stage := range trace.stages {
				if strings.HasPrefix(stage.name, "summary-stale-") {
					stale = append(stale, stage.name)
				}
			}
			var want []string
			if mode == "project" {
				want = []string{"summary-stale-" + mode}
			}
			if !slices.Equal(stale, want) || callbacks != 1+len(want) || published != 1 {
				t.Fatalf("stale=%v want=%v callbacks=%d published=%d stages=%v", stale, want, callbacks, published, trace.stages)
			}
			if p := documentPointStoredProject(t, f, summaryProjectID); p.Summary != "ours" {
				t.Fatal("missing winning summary")
			}
		})
	}
}

func TestProjectScopedSummaryAuthority(t *testing.T) {
	for _, mode := range []string{"logout", "profile", "policy", "member", "other-field"} {
		t.Run(mode, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			actor := f.data.Viewer
			_, token, err := f.createSession(t.Context(), actor)
			if err != nil {
				t.Fatal(err)
			}
			ctx := WithProjectResourceSession(summaryEditContext(t.Context(), actor), token, allowProjectFixtureMethod)
			ctx = WithAuditRequest(ctx, AuditRequest{UserID: actor.ID, ActorType: AuditActorUser, ActorID: actor.ID})
			var callbacks, events, locks int
			view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error { locks++; return apply() }))
			view.SetRealtimeSink(func(string, domain.RealtimeEvent) { events++ })
			err = editSummary(ctx, view, ws, "forbidden", func(data *domain.Bootstrap) error {
				callbacks++
				if callbacks > 1 {
					t.Fatal("reran unauthorized callback")
				}
				switch mode {
				case "profile":
					_, err := f.UpdateProfile(t.Context(), actor.ID, "updated display", "updateduser", "")
					return err
				case "logout":
					return f.Logout(t.Context(), token)
				case "policy":
					tx := beginFenceTx(t, f.SQLiteStore)
					journalScalePut(t, tx, ws, "workspaceSettings", "requireTwoFactor", true)
					return tx.Commit()
				case "member":
					_, err := f.db.ExecContext(t.Context(), "UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?", f.data.Workspace.ID, actor.ID)
					return err
				default:
					data.Projects[0].Name = "outside contract"
					return nil
				}
			})
			want := ErrAuthForbidden
			if mode == "profile" {
				want = ErrResourceAccessChanged
			}
			if mode == "other-field" {
				want = ErrMetadataRecordQuery
			}
			if !errors.Is(err, want) || callbacks != 1 || events != 0 || locks != 0 {
				t.Fatalf("err=%v callbacks=%d events=%d locks=%d", err, callbacks, events, locks)
			}
			if p := documentPointStoredProject(t, f, summaryProjectID); p.Summary != "" || p.Name == "outside contract" {
				t.Fatal("unauthorized change persisted")
			}
		})
	}
}

func TestProjectScopedSummaryEligibility(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	ctx := summaryEditContext(t.Context(), f.data.Viewer)
	summary := "candidate"
	scope := MetadataRecordScope{Write: []RecordKey{{"projects", summaryProjectID}}}
	input := domain.ProjectMutationInput{Summary: &summary}
	check := func(name string, c context.Context, p domain.ProjectMutationInput, scope MetadataRecordScope, want bool) {
		t.Helper()
		if _, ok := view.scopedProjectSummary(c, ws, "project.updated", summaryProjectID, p, scope); ok != want {
			t.Errorf("%s eligible=%t want=%t", name, ok, want)
		}
	}
	check("single-key", ctx, input, scope, true)
	called := false
	handled, err := view.TryProjectSummary(ctx, ws, "another-workspace", summaryProjectID, input, scope, func(*domain.Bootstrap) error {
		called = true
		return nil
	})
	if called || !handled || !errors.Is(err, ErrResourceAccessChanged) {
		t.Fatalf("workspace changed: called=%v handled=%v err=%v", called, handled, err)
	}
	check("no plan", WithScopedSelectionWrite(ContextWithActor(t.Context(), f.data.Viewer)), input, scope, false)
	check("unbound session", WithAuditRequest(ctx, AuditRequest{UserID: f.data.Viewer.ID}), input, scope, false)
	check("key", WithProjectResourceCredential(ctx, domain.APIKey{}, nil), input, scope, false)
	check("additional field", ctx, domain.ProjectMutationInput{Summary: &summary, MemberIDs: []string{}}, scope, false)
	check("read scope", ctx, input, MetadataRecordScope{Write: scope.Write, Read: []RecordKey{{"users", f.data.Viewer.ID}}}, false)
	check("collection scope", ctx, input, MetadataRecordScope{Write: scope.Write, Fields: []string{"projects"}}, false)
}

func TestProjectScopedSummaryHistoryAndReferences(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	p := documentPointStoredProject(t, f, summaryProjectID)
	p.ProgressHistory = []domain.ProjectProgressHistoryPoint{{Date: p.CreatedAt, Value: 7}}
	p.IssueCount = 13
	if p.Creator == nil {
		t.Fatal("fixture must have a creator")
	}
	p.Creator.DisplayName = "obsolete display"
	tx := beginFenceTx(t, f.SQLiteStore)
	journalScalePut(t, tx, ws, "projects", p.ID, p)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var locks int
	view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error { locks++; return apply() }))
	var got domain.Project
	ctx := summaryEditContext(t.Context(), f.data.Viewer)
	if err := editSummary(ctx, view, ws, "history", func(data *domain.Bootstrap) error {
		got = data.Projects[0]
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stored := documentPointStoredProject(t, f, p.ID)
	if locks != 0 || got.Creator == nil || got.Creator.DisplayName != f.data.Viewer.DisplayName || got.Description != p.Description || len(got.ProgressHistory) != 1 || got.ProgressHistory[0].Value != 7 {
		t.Fatalf("callback failed to preserve the scoped image, locks=%d", locks)
	}
	if stored.Summary != "history" || stored.IssueCount != 13 || len(stored.ProgressHistory) != 1 || stored.ProgressHistory[0].Value != 7 || stored.Creator == nil || stored.Creator.DisplayName != p.Creator.DisplayName {
		t.Fatal("patch overwrote derived fields or stored display references")
	}
}

func TestProjectScopedSummaryActorFallback(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	actor := f.data.Viewer
	actor.DisplayName += " changed"
	ctx, trace := startMutationTrace(summaryEditContext(t.Context(), actor))
	var locks, calls int
	view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error { locks++; return apply() }))
	if err := editSummary(ctx, view, ws, "actor refresh", func(data *domain.Bootstrap) error {
		calls++
		if data.Viewer.DisplayName != actor.DisplayName {
			return errors.New("missing actor refresh")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reason := false
	for _, stage := range trace.stages {
		if stage.name == "summary-fallback-viewer" {
			reason = true
		}
	}
	if locks != 1 || calls != 1 || !reason {
		t.Fatalf("changed viewer fallback locks=%d callbacks=%d reason=%t", locks, calls, reason)
	}
}

// The callback receives the same membership set as the scoped writer,
// including teams outside the project, even if the actor is unchanged.
func TestProjectScopedSummaryViewerTeams(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	actor := f.data.Viewer
	want, err := f.actorTeamIDs(ctx, f.data.Workspace.ID, actor.ID)
	if err != nil || len(want) == 0 {
		t.Fatalf("fixture needs an active team: %v", err)
	}
	called := 0
	err = editSummary(summaryEditContext(ctx, actor), view, ws, "team context", func(data *domain.Bootstrap) error {
		called++
		if len(data.ViewerTeamIDs) != len(want) {
			t.Fatalf("callback has %d teams, expected %d", len(data.ViewerTeamIDs), len(want))
		}
		for _, team := range want {
			if !slices.Contains(data.ViewerTeamIDs, team) {
				t.Fatal("callback missing team")
			}
		}
		return nil
	})
	if err != nil || called != 1 {
		t.Fatalf("summary callbacks=%d, err=%v", called, err)
	}
}

func TestProjectAndIssueEditStatements(t *testing.T) {
	observe := func(t *testing.T) context.Context {
		t.Helper()
		seen := false
		t.Cleanup(func() {
			if !seen {
				t.Error("no SQL observed during edit")
			}
		})
		return WithSQLStatementObserver(t.Context(), func(query string) {
			seen = true
			for _, table := range []string{"project_split_state", "search_journal_checkpoints"} {
				if strings.Contains(strings.ToLower(query), table) {
					t.Errorf("edit accessed %s", table)
				}
			}
		})
	}
	t.Run("project", func(t *testing.T) {
		f, view, ws := coldIncrementalFixture(t)
		if err := editSummary(summaryEditContext(observe(t), f.data.Viewer), view, ws, "edited summary", nil); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("issue", func(t *testing.T) {
		f, issue := scaleIssuePersistenceFixture(t, []domain.Project{{ID: "p21-project", Name: "Selected"}}, nil)
		view := scaleIssuePersistenceView(t, f, true, false)
		scaleIssuePersistenceUpdate(t, view, f.data.Workspace.URLKey, issue, true, observe(t))
	})
}

func projectFixtureTx(t *testing.T, f scaleFixture) *sqlTx {
	t.Helper()
	tx, err := f.db.BeginTx(t.Context(), f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	return tx
}

func projectHistoryFixture(t *testing.T) (scaleFixture, *SQLiteStore, string) {
	t.Helper()
	f, view, ws := coldIncrementalFixture(t)
	p := documentPointStoredProject(t, f, summaryProjectID)
	p.Comments = []domain.Comment{{ID: "summary-comment", Body: "original"}}
	p.DescriptionRevisions = []domain.ProjectDescriptionRevision{{ID: "summary-revision", Description: "earlier"}}
	p.Milestones = []domain.ProjectMilestone{{ID: "summary-milestone", Name: "original"}}
	p.ProgressHistory = []domain.ProjectProgressHistoryPoint{{Date: time.Unix(86400, 0).UTC(), Value: 7}}

	writeProjectFixture(t, f, p)
	return f, view, ws
}
func projectPeerFixture(t *testing.T) (scaleFixture, *SQLiteStore, *SQLiteStore, string) {
	t.Helper()
	f, _, ws := projectHistoryFixture(t)
	return f, coldIncrementalReloadedView(t, f, ws), coldIncrementalReloadedView(t, f, ws), ws
}
func writeProjectFixture(t *testing.T, f scaleFixture, p domain.Project) {
	t.Helper()
	tx := projectFixtureTx(t, f)
	journalScalePut(t, tx, f.data.Workspace.URLKey, "projects", p.ID, p)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}
