package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

type issueDeleteFixture struct {
	*issueCreateFixture
	selection                      IssueDeleteSelection
	ctx                            context.Context
	callbacks, events, coordinated int
}

func newIssueDeleteFixture(t *testing.T, hook func(*domain.Bootstrap) error) *issueDeleteFixture {
	t.Helper()
	p := newIssueCreateFixture(t)
	n, err := p.create(p.bind(t), hook)
	if err != nil {
		t.Fatal(err)
	}
	p.store.metadataResidency.requireCoverage = true
	f := &issueDeleteFixture{issueCreateFixture: p, selection: IssueDeleteSelection{ID: fmt.Sprintf("issue_%d", n), Principal: p.data.Viewer.ID}}
	ctx := WithIssueRecordMutations(ContextWithActor(t.Context(), p.data.Viewer), f.selection.ID)
	f.ctx, err = p.store.WithIssueDeleteSession(ctx, p.data.Workspace.URLKey, p.data.Workspace.ID, p.token, f.selection, allowProjectFixtureMethod)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := f.ctx.Value(issueDeleteSessionKey{}).(issueDeleteSession); !ok {
		t.Fatal("missing session")
	}
	f.store.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "issue.deleted" {
			f.events++
		}
	})
	f.store.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, workspace string, run func() error) error {
		if workspace != f.data.Workspace.URLKey {
			t.Fatal("unexpected workspace")
		}
		f.coordinated++
		return run()
	}))
	return f
}

func (f *issueDeleteFixture) remove(ctx context.Context, hook func(*domain.Bootstrap) error) error {
	var closes []func()
	defer func() {
		for i := len(closes) - 1; i >= 0; i-- {
			closes[i]()
		}
	}()
	ctx = WithMetadataOutputOwner(ctx, func(close func()) bool { closes = append(closes, close); return true })
	return f.store.DeleteIssueScoped(ctx, f.data.Workspace.URLKey, f.selection, map[string]string{"id": f.selection.ID},
		func(data domain.Bootstrap, target domain.Issue) bool {
			return data.ViewerRole == "owner" && target.ID == f.selection.ID
		},
		func(data *domain.Bootstrap, _ []string) error {
			f.callbacks++
			if hook != nil {
				if err := hook(data); err != nil {
					return err
				}
			}
			if len(data.Issues) != 1 {
				return errors.New("unexpected issue selection")
			}
			issue := data.Issues[0]
			data.Trash = []domain.TrashEntry{{ID: "trash_" + issue.ID, ResourceType: "issue", ResourceID: issue.ID, DeletedAt: issue.CreatedAt}}
			data.Issues = nil
			delete(data.Comments, issue.ID)
			delete(data.Activities, issue.ID)
			return nil
		})
}

func (f *issueDeleteFixture) check(t *testing.T, callbacks, events int) {
	t.Helper()
	var rows int
	if err := f.store.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM issue_records WHERE workspace_key=? AND id=?", f.data.Workspace.URLKey, f.selection.ID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1-events || f.callbacks != callbacks || f.events != events || f.store.MetadataWorkUsedForTesting() != 0 {
		t.Fatalf("rows=%d callbacks=%d events=%d work=%d", rows, f.callbacks, f.events, f.store.MetadataWorkUsedForTesting())
	}
}

func TestIssueDeleteCanceledBeforeWrite(t *testing.T) {
	f := newLinkedIssueDeleteFixture(t)
	// Keep the transaction alive independently of the request. Count entry
	// into the write path even when the driver would return cancellation.
	tx, err := f.store.db.BeginTx(t.Context(), f.store.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	id := f.selection.ID
	p := issueDeleteImage{deleting: map[string]bool{id: true}}
	loaded := map[string]domain.Issue{id: {ID: id}}
	ctx, cancel := context.WithCancel(f.ctx)
	cancel()
	writes := tx.metadataWrites
	_, err = p.persistDeleted(ctx, tx, f.data.Workspace.URLKey, loaded)
	if !errors.Is(err, context.Canceled) || tx.issueCounts != nil || tx.metadataWrites != writes || len(loaded) != 1 {
		t.Fatalf("canceled delete: err=%v queued counts=%t writes=%d remaining=%d", err, tx.issueCounts != nil, tx.metadataWrites-writes, len(loaded))
	}
	tx.Rollback()
	f.check(t, 0, 0)

	// Cancel the actual request after link selection and before persistence.
	request, disconnect := context.WithCancel(f.ctx)
	defer disconnect()
	deletes := 0
	request = WithSQLStatementObserver(request, func(q string) {
		if strings.HasPrefix(q, "DELETE FROM issue_") {
			deletes++
		}
	})
	err = f.remove(request, func(data *domain.Bootstrap) error {
		if len(data.SLAEvents) != 1 || data.SLAEvents[0].IssueID != id {
			return errors.New("missing associated event")
		}
		data.SLAEvents = nil
		disconnect()
		return nil
	})
	if !errors.Is(err, context.Canceled) || deletes != 0 {
		t.Fatalf("disconnected request: err=%v delete statements=%d", err, deletes)
	}
	f.check(t, 1, 0)
}

func TestIssueDeleteSessionCoordinated(t *testing.T) {
	f := newIssueDeleteFixture(t, nil)
	unlocked := func() {
		if !f.store.writeMu.TryLock() {
			t.Fatal("delete held writeMu outside installation")
		}
		f.store.writeMu.Unlock()
	}
	attempts, commits, checks := 0, 0, 0
	prior := f.store.db.commitHooks.Swap(&commitHooks{
		beforeCommit: func(tx *sqlTx) {
			if tx.metadataCommitStamps[f.data.Workspace.URLKey] == nil {
				return
			}
			unlocked()
			attempts++
			if attempts == 1 {
				tx.writeErr = ErrConcurrentWrite
			}
		},
		afterCommit: func(tx *sqlTx) {
			if tx.metadataCommitStamps[f.data.Workspace.URLKey] != nil {
				unlocked()
				commits++
			}
		},
	})
	defer f.store.db.commitHooks.Store(prior)
	ctx := WithSQLStatementObserver(f.ctx, func(query string) {
		if f.store.dialect != "sqlite" && (strings.Contains(query, " FROM auth_users ") || strings.Contains(query, " FROM auth_sessions ")) &&
			strings.Contains(query, " FOR SHARE") && !strings.HasSuffix(query, " NOWAIT") {
			t.Error("delete waited on an identity lock")
		}
		if strings.Contains(query, "SELECT 1 FROM issue_permission_records WHERE workspace_key=") {
			checks++
		}
	})
	if err := f.remove(ctx, func(*domain.Bootstrap) error { unlocked(); return nil }); err != nil {
		t.Fatal(err)
	}
	if attempts != 2 || commits != 1 || f.coordinated != 2 || checks != 2 {
		t.Fatalf("attempts=%d commits=%d coordinated=%d checks=%d", attempts, commits, f.coordinated, checks)
	}
	f.check(t, 2, 1)
}

func TestIssueDeleteSessionMetadataChange(t *testing.T) {
	f := newIssueDeleteFixture(t, nil)
	ws := f.data.Workspace.URLKey
	before, epoch, err := f.store.accessStampAndEpoch(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.MutateWorkspace(WithColdWork(t.Context(), "workspace name fixture"), ws, "test.workspace_name", "", nil, func(data *domain.Bootstrap) error {
		data.Workspace.Name += " updated"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	after, current, err := f.store.accessStampAndEpoch(t.Context(), ws)
	if err != nil || before.workspaceID != after.workspaceID || before.revision == after.revision || current != epoch {
		t.Fatalf("expected only the metadata revision to change: %v", err)
	}
	if rolloutCollectionShapes(t, f.store, ws)["trash"] != "array" {
		t.Fatal("expected record-backed trash")
	}
	// Keep the session that was bound before the unrelated write.
	coordinated := f.coordinated
	if err := f.remove(f.ctx, func(*domain.Bootstrap) error {
		if !f.store.writeMu.TryLock() {
			return errors.New("record-backed trash used the family writer")
		}
		f.store.writeMu.Unlock()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := f.coordinated - coordinated; got != 1 {
		t.Fatalf("delete attempts=%d", got)
	}
	f.check(t, 1, 1)
}

func TestIssueDeleteSessionAuthority(t *testing.T) {
	f := newIssueDeleteFixture(t, nil)
	actor := f.data.Viewer
	actor.ID += "other"
	if err := f.remove(ContextWithActor(f.ctx, actor), nil); !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("actor substitution: %v", err)
	}
	binding := f.ctx.Value(issueDeleteSessionKey{}).(issueDeleteSession)
	binding.id += "other"
	if err := f.remove(context.WithValue(f.ctx, issueDeleteSessionKey{}, binding), nil); !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("target substitution: %v", err)
	}
	if err := f.store.Logout(t.Context(), f.token); err != nil {
		t.Fatal(err)
	}
	if err := f.remove(f.ctx, nil); !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("revoked: %v", err)
	}
	f.check(t, 0, 0)
}

func TestIssueDeleteSessionRevokedDuringCallback(t *testing.T) {
	f := newIssueDeleteFixture(t, nil)
	if f.store.dialect == "sqlite" {
		t.Skip("SQLite has already reserved its writer")
	}
	err := f.remove(f.ctx, func(*domain.Bootstrap) error { return f.store.Logout(t.Context(), f.token) })
	if !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("revoked during callback: %v", err)
	}
	f.check(t, 1, 0)

	t.Run("unrelated epoch change", func(t *testing.T) {
		f := newIssueDeleteFixture(t, nil)
		err := f.remove(f.ctx, func(*domain.Bootstrap) error {
			_, err := f.store.db.ExecContext(t.Context(), "UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", f.data.Workspace.ID)
			return err
		})
		if !errors.Is(err, ErrResourceAccessChanged) || errors.Is(err, ErrAuthForbidden) {
			t.Fatalf("expected fresh access decision after callback: %v", err)
		}
		f.check(t, 1, 0)
	})
}

func newLinkedIssueDeleteFixture(t *testing.T) *issueDeleteFixture {
	t.Helper()
	return newIssueDeleteFixture(t, func(data *domain.Bootstrap) error {
		issue := data.Issues[0]
		data.SLAEvents = append(data.SLAEvents, domain.SLAEvent{ID: "sla_event_created_0", IssueID: issue.ID, Type: "started", CreatedAt: issue.CreatedAt})
		return nil
	})
}

func TestIssueDeleteSessionAssociationFallback(t *testing.T) {
	f := newLinkedIssueDeleteFixture(t)
	stop := errors.New("selected prior association")
	locks := 0
	ctx := WithSQLStatementObserver(f.ctx, func(q string) {
		order := "resource_id,id"
		if f.store.dialect == "postgres" {
			order = `resource_id COLLATE "C",id COLLATE "C"`
		}
		if strings.Contains(q, "FROM workspace_content_records") && strings.HasSuffix(q, "ORDER BY "+order+" FOR UPDATE") {
			locks++
		}
	})
	err := f.remove(ctx, func(data *domain.Bootstrap) error {
		if f.store.dialect != "sqlite" && locks != 3 {
			t.Fatalf("expected activity, comment and notification locks before the family callback, got %d", locks)
		}
		if f.coordinated != 2 {
			return errors.New("associated issue did not restart with the family writer")
		}
		if !f.store.writeMu.TryLock() {
			return errors.New("associated issue held the process lock during the callback")
		}
		f.store.writeMu.Unlock()
		if len(data.SLAEvents) != 1 || data.SLAEvents[0].IssueID != f.selection.ID {
			return errors.New("lost associated event")
		}
		return stop
	})
	if !errors.Is(err, stop) {
		t.Fatal(err)
	}
	f.check(t, 1, 0)
}

func TestIssueDeleteLinkedDuringEdit(t *testing.T) {
	f := newLinkedIssueDeleteFixture(t)
	ws := f.data.Workspace.URLKey
	n, err := f.create(f.bind(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	member, _ := rotationMember(t, scaleFixture{f.store.testViewOwner, f.data}, false)
	ctx, err := f.store.WithIssueDeleteSession(f.ctx, ws, f.data.Workspace.ID, f.token, f.selection, allowProjectFixtureMethod)
	if err != nil {
		t.Fatal(err)
	}
	ctx, trace := newMutationTrace(ctx, time.Now())
	otherID, title := fmt.Sprintf("issue_%d", n), "Another member's edit"
	before, edited, lockedSQL := f.coordinated, false, 0
	ctx = WithSQLStatementObserver(ctx, func(q string) {
		if trace.holdsLock() {
			lockedSQL++
		}
		// The family attempt checks the installed revision before opening
		// its transaction. Even SQLite's single writer is still available.
		if edited || f.coordinated-before != 2 || !strings.HasPrefix(q, "SELECT "+metadataStampColumns) {
			return
		}
		edited = true
		edit, admission := WithInteractiveWrite(ContextWithActor(t.Context(), member), time.Now())
		got, err := f.store.UpdateIssueRecord(edit, ws, otherID, nil,
			IssueMutationScope{Payload: domain.IssueUpdateInput{Title: &title}},
			func(_ *domain.Bootstrap, issue *domain.Issue) error { issue.Title = title; return nil })
		if _, waits := admission.LockWait(); err != nil || waits != 0 || got.Title != title {
			t.Errorf("edit during delete: waits=%d title=%q err=%v", waits, got.Title, err)
		}
	})
	if err := f.remove(ctx, func(data *domain.Bootstrap) error {
		if !edited || len(data.SLAEvents) != 1 || data.SLAEvents[0].IssueID != f.selection.ID {
			return errors.New("expected the concurrent edit and the selected link")
		}
		data.SLAEvents = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	locks := 0
	for i, stage := range trace.stages {
		if stage.name == "lock_wait" {
			locks++
			if i == 0 || trace.stages[i-1].name != "issue-delete-committed" {
				t.Error("process lock taken before commit")
			}
		}
	}
	if lockedSQL != 0 || locks != 1 || trace.holdsLock() {
		t.Fatalf("statements under process lock=%d lock acquisitions=%d", lockedSQL, locks)
	}
	if saved, err := f.store.IssueRecord(t.Context(), ws, otherID); err != nil || saved.Title != title {
		t.Fatalf("saved edit after delete: title=%q err=%v", saved.Title, err)
	}
	f.check(t, 1, 1)
}

func TestIssueDeleteSessionInstallFailure(t *testing.T) {
	f := newIssueDeleteFixture(t, nil)
	workspace := f.data.Workspace.URLKey
	prior := f.store.db.commitHooks.Swap(&commitHooks{afterCommit: func(tx *sqlTx) { delete(tx.metadataCommitStamps, workspace) }})
	defer f.store.db.commitHooks.Store(prior)
	if err := f.remove(f.ctx, nil); err != nil {
		t.Fatal(err)
	}
	if !conflictSignalBehind(f.store, workspace) {
		t.Fatal("failed installation left source current")
	}
	f.check(t, 1, 1)
}

func TestIssueDeleteEventAttemptRelease(t *testing.T) {
	f := newIssueDeleteFixture(t, nil)
	ctx, plan := WithPostCommitPlan(f.ctx, "issue.deleted")
	stop := errors.New("stop after preparing output")
	f.store.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, run func() error) error {
		before := f.store.MetadataWorkUsedForTesting()
		err := run()
		if held := f.store.MetadataWorkUsedForTesting(); held != before || len(plan.ExtraDeletes) != 0 {
			t.Errorf("failed attempt retained %d bytes and %d events", held-before, len(plan.ExtraDeletes))
		}
		return err
	}))
	err := f.remove(ctx, func(*domain.Bootstrap) error {
		plan.Reset()
		plan.DeleteRoot = f.selection.ID
		before := f.store.MetadataWorkUsedForTesting()
		if err := plan.AddIssueDelete("second", map[string]any{"id": "second", "issueAccess": strings.Repeat("a", 64<<10)}); err != nil {
			return err
		}
		if held := f.store.MetadataWorkUsedForTesting() - before; held < 2*(64<<10) {
			t.Fatalf("event retained only %d bytes", held)
		}
		if f.callbacks == 1 {
			return ErrConcurrentWrite
		}
		return stop
	})
	if !errors.Is(err, stop) {
		t.Fatal(err)
	}
	f.check(t, 2, 0)
}

func TestIssueDeleteScopedReleaseFailure(t *testing.T) {
	f := newIssueDeleteFixture(t, nil)
	ctx := WithIssueRecordMutations(ContextWithActor(t.Context(), f.data.Viewer), f.selection.ID)
	f.store.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, run func() error) error {
		if err := run(); err != nil {
			return err
		}
		return errors.New("release failed")
	}))
	refused := errors.New("delete refused")
	if err := f.remove(ctx, func(*domain.Bootstrap) error { return refused }); !errors.Is(err, refused) {
		t.Fatalf("delete failure = %v, want callback error", err)
	}
	f.check(t, 1, 0)
	if err := f.remove(ctx, nil); err != nil {
		t.Fatal(err)
	}
	f.check(t, 2, 1)
}

func TestIssueDeleteSessionReleaseFailure(t *testing.T) {
	f := newIssueDeleteFixture(t, nil)
	f.store.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, run func() error) error {
		if err := run(); err != nil {
			return err
		}
		return ErrConcurrentWrite
	}))
	if err := f.remove(f.ctx, nil); err != nil {
		t.Fatal(err)
	}
	f.check(t, 1, 1)
}

func TestIssueDeleteSessionRevokedOnFallback(t *testing.T) {
	f := newLinkedIssueDeleteFixture(t)
	f.store.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, run func() error) error {
		err := run()
		if errors.Is(err, errIssueDeleteComplex) {
			if logoutErr := f.store.Logout(t.Context(), f.token); logoutErr != nil {
				return logoutErr
			}
		}
		return err
	}))
	if err := f.remove(f.ctx, nil); !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("fallback used revoked credentials: %v", err)
	}
	f.check(t, 0, 0)
}

func TestIssueDeleteInlineTrashLostReply(t *testing.T) {
	f := inlineTrashDeleteFixture(t)
	ws := f.data.Workspace.URLKey
	commits := 0
	old := f.store.db.commitHooks.Swap(&commitHooks{commitAnswer: func(tx *sqlTx) error {
		if tx.metadataCommitStamps[ws] != nil {
			commits++
			return errors.New("lost commit reply")
		}
		return nil
	}})
	defer f.store.db.commitHooks.Store(old)
	err := f.remove(f.ctx, nil)
	if !errors.Is(err, ErrCommitOutcomeUnknown) || commits != 1 || f.callbacks != 1 || f.events != 0 || !f.store.WorkspaceNeedsRefresh(ws) {
		t.Fatalf("commits=%d callbacks=%d events=%d err=%v", commits, f.callbacks, f.events, err)
	}
	var count int
	if err := f.store.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND aggregate_id=? AND event_type='issue.deleted'", f.data.Workspace.ID, f.selection.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("stored deletions=%d err=%v", count, err)
	}
}

func TestIssueDeleteSessionWithoutCoordinator(t *testing.T) {
	f := newIssueDeleteFixture(t, nil)
	f.store.SetWorkspaceCoordinator(nil)
	if f.ctx.Value(issueDeleteSessionKey{}).(issueDeleteSession).rowTrashAt.workspaceID == "" {
		t.Fatal("expected a row-backed delete")
	}
	err := f.remove(f.ctx, func(*domain.Bootstrap) error {
		if f.store.writeMu.TryLock() {
			f.store.writeMu.Unlock()
			return errors.New("standalone delete did not hold the process lock")
		}
		return nil
	})
	if err != nil || f.coordinated != 0 {
		t.Fatalf("coordinated=%d err=%v", f.coordinated, err)
	}
	f.check(t, 1, 1)
	if !f.store.writeMu.TryLock() {
		t.Fatal("delete retained the process lock")
	}
	f.store.writeMu.Unlock()
}

func TestIssueDeleteDescendantScope(t *testing.T) {
	for _, tc := range []struct{ stored, missing int }{{0, 0}, {1, 0}, {1, 1000}, {998, 1}, {999, 0}, {999, 25}} {
		links := tc.stored
		t.Run(fmt.Sprintf("links=%d/missing=%d", links, tc.missing), func(t *testing.T) {
			f := journalScaleDatabase(t)
			ws := f.data.Workspace.URLKey
			issue := func(id string, n int) domain.Issue {
				return domain.Issue{ID: id, Number: n, Identifier: fmt.Sprintf("FAMILY-%d", n), Version: 1,
					Title: id, Team: f.data.Teams[0], State: f.data.States[0], Creator: f.data.Viewer}
			}
			parent := issue("parent", 1)
			if err := f.ImportIssues(t.Context(), ws, []domain.Issue{parent}); err != nil {
				t.Fatal(err)
			}
			child := issue("child", 2)
			child.ParentID = &parent.ID
			for i := range tc.missing {
				id := fmt.Sprintf("missing-%d", i)
				child.Relations = append(child.Relations, domain.IssueRelation{ID: id, IssueID: child.ID, RelatedIssueID: id, Type: "related"})
			}
			var batch []domain.Issue
			for i := range links {
				other := issue(fmt.Sprintf("a-%d", i), 3+i)
				child.Relations = append(child.Relations, domain.IssueRelation{ID: other.ID, IssueID: child.ID, RelatedIssueID: other.ID, Type: "related"})
				other.Relations = []domain.IssueRelation{{ID: other.ID, IssueID: other.ID, RelatedIssueID: child.ID, Type: "related"}}
				batch = append(batch, other)
			}
			if err := f.ImportIssues(t.Context(), ws, append(batch, child)); err != nil {
				t.Fatal(err)
			}
			ctx := WithIssueRecordMutations(ContextWithActor(t.Context(), f.data.Viewer), parent.ID)
			ctx = WithMetadataOutputOwner(ctx, func(close func()) bool { t.Cleanup(close); return true })
			var locks []string
			headers := 0
			ctx = WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
				if strings.Contains(q, ",collection_order,") && strings.Contains(q, " FROM issue_records ") {
					headers++
				}
				if strings.HasPrefix(q, "SELECT id,data FROM issue_records ") && strings.HasSuffix(q, " FOR UPDATE") {
					locks = append(locks, fmt.Sprint(args[1:]))
				}
			})
			stop := errors.New("checked family")
			err := f.DeleteIssueScoped(ctx, ws, IssueDeleteSelection{ID: parent.ID}, map[string]string{"id": parent.ID}, nil,
				func(data *domain.Bootstrap, descendants []string) error {
					if len(data.Issues) != links+2 || len(descendants) != 1 || descendants[0] != child.ID {
						t.Errorf("loaded %d issues, deleting descendants %v", len(data.Issues), descendants)
					}
					return stop
				})
			wantHeaders := 2 + (links+tc.missing+issueMutationRowsBatchSize-1)/issueMutationRowsBatchSize
			if headers != wantHeaders {
				t.Errorf("issue header reads=%d, want %d", headers, wantHeaders)
			}
			if links+2 > 1000 {
				if !errors.Is(err, errIssueDeleteScope) || len(locks) != 0 {
					t.Fatalf("implicit child: locks=%v err=%v", locks, err)
				}
				err = f.DeleteIssueScoped(WithIssueRecordMutations(ctx, parent.ID, child.ID), ws, IssueDeleteSelection{ID: parent.ID}, map[string]string{"id": parent.ID}, nil,
					func(*domain.Bootstrap, []string) error { return stop })
				if !errors.Is(err, errIssueDeleteScope) || len(locks) != 0 {
					t.Fatalf("explicit child: locks=%v err=%v", locks, err)
				}
				return
			}
			if !errors.Is(err, stop) {
				t.Fatal(err)
			}
			ids := []string{child.ID, parent.ID}
			for _, other := range batch {
				ids = append(ids, other.ID)
			}
			slices.Sort(ids)
			var want []string
			for part := range slices.Chunk(ids, recordFenceBatch) {
				want = append(want, fmt.Sprint(part))
			}
			if f.dialect != "sqlite" && !slices.Equal(locks, want) {
				t.Fatalf("issue lock passes %v, want %v", locks, want)
			}
		})
	}
}

func TestIssueDeleteDescendantEndpointBudget(t *testing.T) {
	f := newIssueDeleteFixture(t, nil)
	ws, id := f.data.Workspace.URLKey, f.selection.ID
	if err := f.store.MutateWorkspace(WithColdWork(t.Context(), "family fixture"), ws, "test.links", id, nil, func(d *domain.Bootstrap) error {
		child, other := d.Issues[0], d.Issues[0]
		child.ID, child.Identifier, child.Number, child.ParentID = "child", "CH-2", child.Number+1, &id
		other.ID, other.Identifier, other.Number = "outside", "CH-3", other.Number+2
		child.Relations = []domain.IssueRelation{{ID: "link", IssueID: child.ID, RelatedIssueID: other.ID, Type: "related"}}
		other.Relations = []domain.IssueRelation{{ID: "link", IssueID: other.ID, RelatedIssueID: child.ID, Type: "related"}}
		d.Issues = append(d.Issues, child, other)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	tx := beginFenceTx(t, f.store)
	now := time.Now().UTC()
	old := domain.ActivityEvent{ID: "old", CreatedAt: now, Metadata: domain.ActivityMetadata{"description": strings.Repeat("x", 6<<20)}}
	if err := writeContentRecord(t.Context(), tx, ws, "activity", "outside", old); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	defer f.store.SetMetadataWorkLimitForTesting(16 << 20)()
	// Confirm that selecting this history alone exceeds the deletion budget.
	read := beginFenceTx(t, f.store)
	rows := f.store.newIssueChildContentRows(read, ws)
	_, err := rows.loadMutationScope(t.Context(), []string{"outside"})
	rows.Close()
	read.Rollback()
	if !errors.Is(err, ErrMetadataWorkBudget) {
		t.Fatalf("outside history admission: %v", err)
	}
	ctx := WithIssueRecordMutations(ContextWithActor(t.Context(), f.data.Viewer), id)
	owner := &ResourceRead{store: f.store}
	defer owner.Close()
	err = f.store.DeleteIssueScoped(owner.metadataOutputContext(ctx), ws, f.selection, map[string]string{"id": id},
		func(domain.Bootstrap, domain.Issue) bool { return true },
		func(d *domain.Bootstrap, children []string) error {
			if !slices.Equal(children, []string{"child"}) || len(d.Issues) != 3 || len(d.Activities["outside"]) != 0 {
				return errors.New("unexpected deletion inputs")
			}
			for _, removed := range []string{"child", id} {
				d.Trash = append(d.Trash, domain.TrashEntry{ID: "trash_" + removed, ResourceType: "issue", ResourceID: removed, DeletedAt: now})
				delete(d.Activities, removed)
			}
			d.Issues = slices.DeleteFunc(d.Issues, func(issue domain.Issue) bool { return issue.ID != "outside" })
			d.Issues[0].Relations = nil
			d.Activities = map[string][]domain.ActivityEvent{"outside": {{ID: "new", CreatedAt: now.Add(time.Second)}}}
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	verify := beginFenceTx(t, f.store)
	history, err := scopedContent[domain.ActivityEvent](t.Context(), verify, ws, "activity", []string{"outside"})
	if got := history["outside"]; err != nil || len(got) != 2 || got[0].ID != "old" || got[1].ID != "new" {
		t.Fatalf("outside history length=%d, err=%v", len(got), err)
	}
}
