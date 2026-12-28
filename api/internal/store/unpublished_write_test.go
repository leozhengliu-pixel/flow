package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"flow/api/internal/domain"
)

// The work budget can refuse both the publication and the reload of a write
// that already committed. The installed copy is then older than this server's
// own write, and stays marked until a refresh reaches SQL.
func TestUnpublishedWriteStaysMarkedUntilRefreshed(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	status := domain.ProjectStatus{ID: "unpublished-status", Name: "Unpublished", Type: "planned", Position: 90}
	restore := view.SetMetadataWorkLimitForTesting(1)
	defer restore()
	err := view.WithColdMetadataMutation(t.Context(), coldDispatchWrite, workspace, "project_status.created", nil, func(ctx context.Context, facade *SQLiteStore) error {
		return facade.MutateWorkspace(ctx, workspace, "project_status.created", status.ID, nil, func(data *domain.Bootstrap) error {
			data.ProjectStatuses = append(data.ProjectStatuses, status)
			return nil
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := view.checkResidentMutationCopy(t.Context(), workspace); !errors.Is(err, errMutationCopyStale) {
		t.Fatal("the write must commit without reaching the installed copy", err)
	}
	if !view.WorkspaceUnpublished(workspace) {
		t.Fatal("the copy lacks a committed write but is not marked")
	}
	if err := view.RefreshUnpublishedWorkspace(t.Context(), workspace); err == nil || !view.WorkspaceUnpublished(workspace) {
		t.Fatalf("a refused refresh cleared the mark: %v", err)
	}
	restore()
	if err := view.RefreshUnpublishedWorkspace(t.Context(), workspace); err != nil || view.WorkspaceUnpublished(workspace) {
		t.Fatalf("refresh left the copy marked: %v", err)
	}
	coldIncrementalAssertExact(t, f, view, workspace, "after the refresh")
}

// During a rolling restart a server that predates the journal can write between
// this server's commit and its publication. The journal gap refuses the
// publication, so the refresh must repair it: every request is refused until
// the mark is gone, and no writer gets far enough to do it.
func TestUnpublishedWriteRefreshRepairsJournalGap(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	view.startupLock, view.startupLockTimeout = f.startupLock, f.startupLockTimeout
	oldServerWrites := func() error {
		if _, err := f.db.DB.ExecContext(t.Context(), rewriteSQL(`UPDATE workspace_memberships SET role='member' WHERE workspace_id=? AND user_id=?`, f.dialect), f.data.Workspace.ID, f.data.Viewer.ID); err != nil {
			return err
		}
		if f.RecordJournalCapture() == RecordJournalCaptureApplication {
			_, err := f.ScheduleRecordJournalResync(t.Context(), workspace)
			return err
		}
		return nil
	}
	var once sync.Once
	var oldErr error
	view.db.commitHooks.Store(&commitHooks{afterCommit: func(*sqlTx) { once.Do(func() { oldErr = oldServerWrites() }) }})
	defer view.db.commitHooks.Store(nil)
	const event = "project_status.created"
	err := view.WithColdMetadataMutation(t.Context(), coldDispatchWrite, workspace, event, nil, func(ctx context.Context, facade *SQLiteStore) error {
		return facade.MutateWorkspace(ctx, workspace, event, "gap-status", nil, func(data *domain.Bootstrap) error {
			data.ProjectStatuses = append(data.ProjectStatuses, domain.ProjectStatus{ID: "gap-status", Name: "Gap", Type: "planned", Position: 90})
			return nil
		})
	})
	view.db.commitHooks.Store(nil)
	if err != nil || oldErr != nil {
		t.Fatal(err, oldErr)
	}
	if err := checkRecordJournalCoverage(t.Context(), view.db, workspace); !errors.Is(err, ErrRecordJournalCoverage) {
		t.Fatalf("the old server left no journal gap: %v", err)
	}
	assertUnpublishedThenRefreshed(t, f, view, workspace)
	if err := checkRecordJournalCoverage(t.Context(), view.db, workspace); err != nil {
		t.Fatalf("the refresh left the journal gap: %v", err)
	}
}

// The client can leave right after the commit, which cancels the reload that
// would install a record edit.
func TestDeferredRecordRefreshMarksWorkspace(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx = WithMetadataRecords(ctx, MetadataRecordScope{Write: []RecordKey{{Kind: "projects", ID: "ci-project-01"}}})
	view.db.commitHooks.Store(&commitHooks{afterCommit: func(*sqlTx) { cancel() }})
	defer view.db.commitHooks.Store(nil)
	err := view.mutateResidentRecords(ctx, workspace, "project.updated", nil, func(data *domain.Bootstrap) (string, error) {
		for i := range data.Projects {
			if data.Projects[i].ID == "ci-project-01" {
				data.Projects[i].Name = "Renamed before leaving"
			}
		}
		return "ci-project-01", nil
	})
	view.db.commitHooks.Store(nil)
	if err != nil {
		t.Fatal(err)
	}
	assertUnpublishedThenRefreshed(t, f, view, workspace)
}

// Issue creation and deletion keep their success response when only the
// installation failed. They leave the installed source behind.
func TestSourceLeftBehindIsUnpublished(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	if view.WorkspaceUnpublished(workspace) {
		t.Fatal("a current copy is marked")
	}
	cause := errors.New("installation failed")
	created := issueCreateSession{store: view, workspace: workspace, workspaceID: f.data.Workspace.ID}
	if err := created.commitFailure(t.Context(), true, cause); err != nil {
		t.Fatal(err)
	}
	assertUnpublishedThenRefreshed(t, f, view, workspace)
	deleted := issueDeleteSession{issueCreateSession: created}
	if err := deleted.commitFailure(t.Context(), true, cause); err != nil {
		t.Fatal(err)
	}
	assertUnpublishedThenRefreshed(t, f, view, workspace)
}

// An attachment from the same base can install after the failed one. Its copy
// is exact at its own commit, but the missed commit still needs a refresh.
func TestMissedIssueInstallSurvivesRecordWrite(t *testing.T) {
	for _, writer := range []string{"create", "delete"} {
		t.Run(writer, func(t *testing.T) {
			f, view, workspace, ctx := attachmentFenceFixture(t)
			base := view.metadataResidency.logical[workspace]
			created := issueCreateSession{store: view, workspace: workspace, workspaceID: base.Stamp().workspaceID}
			fail := created.commitFailure
			if writer == "delete" {
				fail = issueDeleteSession{issueCreateSession: created}.commitFailure
			}
			// An overlapping commit makes the attachment confirm its revision
			// on every dialect before the next commit moves it.
			slots := &f.db.metadataCommits
			slot := &slots[uint32(sequencingLockKey(workspace))%uint32(len(slots))]
			interval := metadataCommitInterval{workspace, slot, slot.Add(1)}
			defer interval.finish()
			missed := false
			prior := f.db.commitHooks.Swap(&commitHooks{afterCommit: func(tx *sqlTx) {
				if missed || tx.metadataCommitStamps[workspace] == nil {
					return
				}
				missed = true
				writerPeerChange(t, f, workspace, 1)
				if err := fail(ctx, true, errors.New("installation failed")); err != nil {
					t.Fatal(err)
				}
			}})
			defer f.db.commitHooks.Store(prior)
			err := view.AppendDocumentAttachment(ctx, workspace, fencedAttachmentID, "later", func(data *domain.Bootstrap) error {
				return appendFencedFile(t, data, "later")
			})
			f.db.commitHooks.Store(prior)
			if err != nil || !missed {
				t.Fatal("attachment", missed, err)
			}
			source := view.metadataResidency.logical[workspace]
			stored, err := readMetadataStamp(ctx, f.db, workspace)
			if err != nil || source == base || !metadataStampPrecedes(source.Stamp(), stored) {
				t.Fatal("expected an exact copy without the later commit", source.Stamp(), stored, err)
			}
			if !view.WorkspaceNeedsRefresh(workspace) {
				t.Errorf("no request refreshes the copy at %v, SQL is at %v", source.Stamp(), stored)
			}
			assertUnpublishedThenRefreshed(t, f, view, workspace)
		})
	}
}

// A commit that loses the installation to another write is in neither copy.
func TestDroppedCommitIsUnpublished(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	patch := func(base *metadataLogicalSource, committed int64) *metadataLogicalSource {
		t.Helper()
		next, err := base.Transform(t.Context(), func(_ string, n metadataLogicalNode) (metadataAggregateNode, bool, error) {
			return metadataAggregateStoredNode{n}, false, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		stamp := base.committedStamp()
		if err := next.setPublicationStamp(copyStamp{workspaceID: stamp.workspaceID, revision: -1}, copyStamp{workspaceID: stamp.workspaceID, revision: stamp.revision + committed}, false, false); err != nil {
			t.Fatal(err)
		}
		return next
	}
	commit := func(version int) { writerPeerChange(t, f, workspace, version) }
	installed := func() *metadataLogicalSource {
		t.Helper()
		source, err := view.retainMetadataLogicalSource(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		return source
	}
	t.Run("another write installed first", func(t *testing.T) {
		base := installed()
		defer base.Release()
		commit(1)
		view.installLogicalCandidate(workspace, patch(base, 1), base, nil)
		if view.WorkspaceUnpublished(workspace) {
			t.Fatal("a source that contains its own write is marked")
		}
		commit(2)
		view.installLogicalCandidate(workspace, patch(base, 2), base, nil)
		assertUnpublishedThenRefreshed(t, f, view, workspace)
	})
	t.Run("a later commit installed first", func(t *testing.T) {
		base := installed()
		defer base.Release()
		commit(3)
		commit(4)
		view.installLogicalCandidate(workspace, patch(base, 2), base, nil)
		view.installLogicalCandidate(workspace, patch(base, 1), base, nil)
		assertUnpublishedThenRefreshed(t, f, view, workspace)
	})
	t.Run("a patch of a copy whose installation failed", func(t *testing.T) {
		base := installed()
		defer base.Release()
		commit(5)
		session := issueCreateSession{store: view, workspace: workspace, workspaceID: f.data.Workspace.ID}
		if err := session.commitFailure(t.Context(), true, errors.New("installation failed")); err != nil {
			t.Fatal(err)
		}
		view.installLogicalCandidate(workspace, patch(base, 1), base, nil)
		assertUnpublishedThenRefreshed(t, f, view, workspace)
	})
}

// Marks that gather before a refresh cost one reload. A write that commits
// and marks while the reload runs keeps its own mark.
func TestUnpublishedMarksShareOneReload(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	reloads := func() int64 {
		return residentReloadIncrementals.Load() + residentReloadFulls.Load()
	}
	refresh := func() int64 {
		t.Helper()
		before := reloads()
		if err := view.RefreshUnpublishedWorkspace(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}
		return reloads() - before
	}
	writerPeerChange(t, f, workspace, 1)
	for range 10 {
		view.markUnpublished(workspace)
	}
	if n := refresh(); n != 1 || view.WorkspaceUnpublished(workspace) {
		t.Fatalf("ten marks ran %d reloads, marked=%t", n, view.WorkspaceUnpublished(workspace))
	}
	coldIncrementalAssertExact(t, f, view, workspace, "ten marks")

	writerPeerChange(t, f, workspace, 2)
	view.markUnpublished(workspace)
	raced := false
	hook := func() {
		if !raced {
			raced = true
			writerPeerChange(t, f, workspace, 3)
			view.markUnpublished(workspace)
		}
	}
	residentReloadBeforeInstall.Store(&hook)
	defer residentReloadBeforeInstall.Store(nil)
	refresh()
	residentReloadBeforeInstall.Store(nil)
	if !raced || !view.WorkspaceUnpublished(workspace) {
		t.Fatalf("a mark set during the reload was lost, raced=%t", raced)
	}
	refresh()
	if view.WorkspaceUnpublished(workspace) {
		t.Fatal("the second refresh left the mark")
	}
	coldIncrementalAssertExact(t, f, view, workspace, "a mark during the reload")
	view.markUnpublished(workspace)
	if n := refresh(); n != 0 || view.WorkspaceUnpublished(workspace) {
		t.Fatalf("a mark on a current copy ran %d reloads", n)
	}
}

func assertUnpublishedThenRefreshed(t *testing.T, f scaleFixture, view *SQLiteStore, workspace string) {
	t.Helper()
	if !view.WorkspaceUnpublished(workspace) {
		t.Fatal("the copy lacks a committed write but is not marked")
	}
	if err := view.RefreshUnpublishedWorkspace(t.Context(), workspace); err != nil || view.WorkspaceUnpublished(workspace) {
		t.Fatalf("refresh left the copy marked: %v", err)
	}
	coldIncrementalAssertExact(t, f, view, workspace, "after the refresh")
}

func TestScopedCommitOutcomeMarksWorkspace(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	refused := errors.New("refused before COMMIT")
	for _, item := range []struct {
		name    string
		prepare func(*sqlTx) error
		err     error
		marked  bool
	}{
		{"stored", func(*sqlTx) error { return nil }, nil, false},
		{"known failure", func(tx *sqlTx) error { tx.writeErr = refused; return nil }, refused, false},
		// The transaction ends out of sight, so COMMIT cannot tell its outcome.
		{"unknown outcome", func(tx *sqlTx) error { return tx.Tx.Commit() }, sql.ErrTxDone, true},
	} {
		t.Run(item.name, func(t *testing.T) {
			tx, err := f.db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if err := item.prepare(tx); err != nil {
				t.Fatal(err)
			}
			if err := view.commitOrMark(tx, workspace); !errors.Is(err, item.err) {
				t.Fatalf("COMMIT returned %v, want %v", err, item.err)
			}
			if view.WorkspaceUnpublished(workspace) != item.marked {
				t.Fatalf("unpublished=%t, want %t", !item.marked, item.marked)
			}
			if err := view.RefreshUnpublishedWorkspace(t.Context(), workspace); err != nil || view.WorkspaceUnpublished(workspace) {
				t.Fatal("the workspace stayed unpublished", err)
			}
		})
	}
}

// lostCommitAnswer commits tx when Commit makes its last check, so that its
// own COMMIT cannot tell the outcome of a write that is stored.
type lostCommitAnswer struct {
	context.Context
	tx *sqlTx
}

func (c *lostCommitAnswer) Err() error {
	// Row readers call Err from their own goroutine; only the committing one may look at tx.
	caller, _, _, _ := runtime.Caller(1)
	if !strings.HasSuffix(runtime.FuncForPC(caller).Name(), "(*sqlTx).commitChecked") || c.tx == nil {
		return c.Context.Err()
	}
	tx := c.tx
	c.tx = nil
	return tx.Tx.Commit()
}

// Both COMMITs of the scoped writer mark the workspace when they get no answer.
func TestScopedWriteWithLostCommitAnswer(t *testing.T) {
	f, _, workspace := coldIncrementalFixture(t)
	const project, delivery = "ci-project-05", "lost-delivery"
	at := time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC)
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "test.delivery_seed", "", nil, func(data *domain.Bootstrap) error {
		*data = integrationDeliveryData(*data, delivery, "lost-connection", at)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view := scaleIssuePersistenceView(t, f, true, false)
	ctx := WithMetadataOutputOwner(t.Context(), func(close func()) bool { t.Cleanup(close); return true })
	for name, write := range map[string]func() error{
		"records": func() error {
			return view.MutateWorkspaceScoped(ctx, workspace, "project.updated", project, nil, MetadataRecordScope{Write: []RecordKey{{"projects", project}}}, func(data *domain.Bootstrap) error {
				data.Projects[0].Name = "Stored without an answer"
				return nil
			})
		},
		"profile": func() error {
			return view.MutateIntegrationDelivery(ctx, workspace, delivery, "integration_delivery.claimed", integrationDeliveryMutation(delivery, "integration_delivery.claimed", at.Add(time.Hour)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			var lost *lostCommitAnswer
			view.db.commitHooks.Store(&commitHooks{beforeCommit: func(tx *sqlTx) {
				if lost == nil && tx.metadataCommitStamps[workspace] != nil {
					lost = &lostCommitAnswer{tx.context(), tx}
					tx.ctx = lost
				}
			}})
			defer view.db.commitHooks.Store(nil)
			err := write()
			view.db.commitHooks.Store(nil)
			if lost == nil || lost.tx != nil || !errors.Is(err, sql.ErrTxDone) {
				t.Fatalf("the write did not lose its answer: %v", err)
			}
			assertUnpublishedThenRefreshed(t, f, view, workspace)
		})
	}
}

// A comment whose COMMIT got no answer may be stored: the writer says so
// instead of calling it rolled back, and does not write it a second time.
func TestDiscussionWriteWithLostCommitAnswer(t *testing.T) {
	f := newDiscussionWriteFixture(t)
	issue := f.issues[0]
	var lost *lostCommitAnswer
	f.view.db.commitHooks.Store(&commitHooks{beforeCommit: func(tx *sqlTx) {
		if lost == nil {
			lost = &lostCommitAnswer{tx.context(), tx}
			tx.ctx = lost
		}
	}})
	defer f.view.db.commitHooks.Store(nil)
	err := f.run(t, scaleResourceOutputContext(t), issue, f.operations(issue)[0], true)
	if lost == nil || lost.tx != nil || err == nil {
		t.Fatalf("the write did not lose its answer: %v", err)
	}
	for _, rolledBack := range []error{ErrConcurrentWrite, ErrDatabaseWriteBusy, ErrResourceAccessChanged, ErrDiscussionWriteUnsupported} {
		if errors.Is(err, rolledBack) {
			t.Errorf("reported as rolled back: %v", err)
		}
	}
	var stored int
	if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind='comment' AND resource_id=?`, f.ws, issue.ID).Scan(&stored); err != nil || stored != 3 {
		t.Errorf("stored comments=%d: %v", stored, err)
	}
}

func TestUnpublishedRename(t *testing.T) {
	f := journalScaleDatabase(t)
	old := f.data.Workspace
	next := old
	next.URLKey += "-new"
	view := f.SQLiteStore
	moving := false
	var restore func()
	ctx := WithSQLStatementObserver(WithColdWork(t.Context(), "rename fixture"), func(q string) {
		if strings.HasPrefix(q, "UPDATE workspace_states SET workspace_key=") {
			moving = true
		}
	})
	hooks := f.db.commitHooks.Swap(&commitHooks{afterCommit: func(*sqlTx) {
		if moving && restore == nil {
			restore = view.SetMetadataWorkLimitForTesting(1)
		}
	}})
	defer f.db.commitHooks.Store(hooks)
	_, err := view.UpdateWorkspace(ctx, old.URLKey, next)
	f.db.commitHooks.Store(hooks)
	if restore != nil {
		restore()
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if !view.HasWorkspace(next.URLKey) {
			if err := view.ReloadWorkspace(t.Context(), next.URLKey); err != nil {
				t.Error(err)
				return
			}
		}
		if _, err := view.UpdateWorkspace(WithColdWork(t.Context(), "rename fixture"), next.URLKey, old); err != nil {
			t.Error(err)
		}
	}()
	if restore == nil || view.InstalledWorkspaceForTesting(next.URLKey) || !view.WorkspaceUnpublished(next.URLKey) {
		t.Fatal("rename must mark the uninstalled new key")
	}
	assertUnpublishedThenRefreshed(t, f, view, next.URLKey)
}

// Run at the cancellation check immediately after the final publication probe.
type firstLoadWindow struct {
	context.Context
	armed bool
	run   func()
}

func (c *firstLoadWindow) Err() error {
	// Row readers call Err from their own goroutine; only the loading one may look at the fields.
	var stack [12]uintptr
	frames := runtime.CallersFrames(stack[:runtime.Callers(2, stack[:])])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, ".(*SQLiteStore).reloadResidentWorkspaceLogical") {
			if run := c.run; c.armed && run != nil {
				c.run = nil
				run()
			}
			break
		}
		if !more || !strings.HasPrefix(frame.Function, "context.") {
			break
		}
	}
	return c.Context.Err()
}

func TestUnpublishedFirstLoad(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	view.writeMu.Lock()
	view.dropResidentWorkspace(ws)
	view.writeMu.Unlock()
	c := &firstLoadWindow{Context: t.Context(), run: func() {
		writerPeerChange(t, f, ws, 1)
		view.markUnpublished(ws)
	}}
	ctx := WithSQLStatementObserver(c, func(q string) {
		if strings.HasPrefix(q, "SELECT "+metadataStampColumns+",COALESCE((SELECT MAX(head)") {
			c.armed = true
		}
	})
	if err := view.ReloadWorkspace(ctx, ws); err != nil {
		t.Fatal(err)
	}
	if c.run != nil || !view.InstalledWorkspaceForTesting(ws) || !errors.Is(view.checkResidentMutationCopy(t.Context(), ws), errMutationCopyStale) {
		t.Fatal("expected the first image to precede the commit")
	}
	assertUnpublishedThenRefreshed(t, f, view, ws)
}

// A settings write can displace each prepared refresh on a standalone
// server. The first refresh with a quiet install window must catch up.
func TestUnpublishedPolicyWriteStream(t *testing.T) {
	const totalWrites, peerAttempts = 8, 3
	for _, mode := range []string{"between writes", "during writes"} {
		t.Run(mode, func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			writerPeerChange(t, f, ws, 1)
			lost := issueCreateSession{store: view, workspace: ws, workspaceID: f.data.Workspace.ID}
			if err := lost.commitFailure(t.Context(), true, errors.New("missed installation")); err != nil || !view.WorkspaceUnpublished(ws) {
				t.Fatal("missing initial mark", err)
			}
			var trace WorkspaceReloadTrace
			ctx := WithWorkspaceReloadTrace(WithPeerInstall(t.Context()), &trace)
			deltas, fulls := residentReloadIncrementals.Load(), residentReloadFulls.Load()
			writes, refreshes := 0, 0
			counts := sync.OnceFunc(func() {
				t.Logf("losses=1 writes=%d refreshes=%d delta attempts=%d races=%d full attempts=%d installed delta=%d full=%d", writes, refreshes, trace.DeltaAttempts, trace.DeltaRaces, trace.FullAttempts, residentReloadIncrementals.Load()-deltas, residentReloadFulls.Load()-fulls)
			})
			defer counts()
			write := func() {
				t.Helper()
				id := f.data.Viewer.ID
				language := []string{"fr", "en"}[writes%2]
				if err := view.MutateUserSettings(t.Context(), ws, id, map[string]string{"language": language}, func(data *domain.Bootstrap) error {
					v := data.UserSettings[id]
					v.UserID, v.Language = id, language
					data.UserSettings[id] = v
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				writes++
				// Check each commit before the next write replaces its value.
				var stored domain.UserSettings
				if err := json.Unmarshal(storedRecord(t, view, ws, "userSettings", id), &stored); err != nil {
					t.Fatal(err)
				}
				if stored.UserID != id || stored.Language != language {
					t.Fatalf("settings write %d missing from SQL, want language %q, got %q", writes, language, stored.Language)
				}
			}
			write()
			if mode == "during writes" {
				// Land the last write inside the last normal peer attempt.
				for writes < totalWrites-peerAttempts {
					write()
				}
				func() {
					prior := residentReloadBeforeInstall.Swap(&write)
					defer residentReloadBeforeInstall.Store(prior)
					refreshes++
					if err := view.RefreshUnpublishedWorkspace(ctx, ws); !errors.Is(err, errResidentReloadRace) {
						t.Fatalf("expected a raced refresh, got %v", err)
					}
				}()
				if writes != totalWrites || trace.DeltaAttempts != peerAttempts || trace.DeltaRaces != peerAttempts ||
					trace.FullAttempts != 0 || residentReloadFulls.Load() != fulls || residentReloadIncrementals.Load() != deltas {
					t.Fatal("expected each peer attempt to race without an installation or full build")
				}
			}
			if !view.WorkspaceUnpublished(ws) || !view.WorkspaceNeedsRefresh(ws) {
				t.Fatal("missing refresh mark before recovery")
			}
			attempts := trace.DeltaAttempts
			refreshes++
			if err := view.RefreshUnpublishedWorkspace(ctx, ws); err != nil {
				t.Fatal(err)
			}
			if trace.DeltaAttempts != attempts+1 || view.WorkspaceUnpublished(ws) || view.WorkspaceNeedsRefresh(ws) {
				t.Fatal("one incremental attempt must clear the mark")
			}
			for writes < totalWrites {
				write()
				if view.WorkspaceUnpublished(ws) {
					t.Fatal("a later settings write needed another refresh")
				}
			}
			if err := view.checkResidentMutationCopy(t.Context(), ws); err != nil || view.WorkspaceUnpublished(ws) {
				t.Fatal("uncertified after policy writes", err)
			}
			if trace.FullAttempts != 0 || residentReloadFulls.Load() != fulls || residentReloadIncrementals.Load()-deltas != 1 {
				t.Fatal("expected one incremental installation and no full build")
			}
			counts()
			coldIncrementalAssertExact(t, f, view, ws, "policy stream")
		})
	}
}

func TestJournalRepairForgetsRemovedWorkspace(t *testing.T) {
	for _, action := range []string{"rename", "purge"} {
		t.Run(action, func(t *testing.T) {
			_, view, ws := coldIncrementalFixture(t)
			failed := &view.metadataResidency.journalRepairFailed
			failed.Store(ws, time.Now())
			failed.Store("other", time.Now())
			view.writeMu.Lock()
			defer view.writeMu.Unlock()
			if action == "rename" {
				view.dropResidentWorkspace(ws)
			} else {
				view.mu.Lock()
				view.forgetCatalogWorkspaceLocked(ws, map[string]domain.Bootstrap{}, "")
				view.mu.Unlock()
			}
			_, retained := failed.Load(ws)
			if _, other := failed.Load("other"); retained || !other {
				t.Fatalf("removed key retained=%t other retained=%t", retained, other)
			}
		})
	}
}

func TestUnpublishedRepairRetirement(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	r := view.metadataResidency
	r.journalRepairFailed.Store(ws, time.Now())
	view.markUnpublished(ws)
	if err := view.RefreshUnpublishedWorkspace(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.journalRepairFailed.Load(ws); ok {
		t.Error("current copy kept the repair pause")
	}
	r.journalRepairFailed.Store(ws, time.Now().Add(-2*journalRepairPause))
	if r.journalRepairPaused(ws) {
		t.Fatal("expired repair still paused")
	}
	if _, ok := r.journalRepairFailed.Load(ws); ok {
		t.Error("expired repair retained")
	}
	r.journalRepairFailed.Store(ws, time.Now())
	view.markUnpublished(ws)
	ctx := WithColdWork(t.Context(), "rename fixture")
	old := f.data.Workspace
	next := old
	next.URLKey += "-moved"
	if _, err := f.UpdateWorkspace(ctx, ws, next); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := f.UpdateWorkspace(ctx, next.URLKey, old); err != nil {
			t.Error(err)
		}
	}()
	if err := view.ReloadAllWorkspaces(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.journalRepairFailed.Load(ws); ok || view.WorkspaceUnpublished(ws) {
		t.Error("catalog kept retry state for the previous key")
	}
}

func TestUnpublishedMetadataAfterJournalFlush(t *testing.T) {
	for _, outcome := range []string{"install failure", "unknown commit"} {
		t.Run(outcome, func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			if err := f.RefreshUnpublishedWorkspace(t.Context(), ws); err != nil || f.WorkspaceUnpublished(ws) {
				t.Fatal("expected a current workspace", err)
			}
			tx, err := f.db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			journalScalePut(t, tx, ws, "savedViews", "ci-view-0", domain.SavedView{ID: "ci-view-0", Name: "Updated", Resource: "issues", Scope: "workspace"})
			if !tx.cacheRevisions[cacheRevisionKey{ws, cacheKindMetadata}] || tx.metadataCommitStamps[ws] != nil {
				t.Fatal("expected a queued metadata revision without a publication stamp")
			}
			if outcome == "unknown commit" {
				tx.ctx = &lostCommitAnswer{tx.context(), tx}
				if err := tx.Commit(); !errors.Is(err, sql.ErrTxDone) {
					t.Fatal("commit answer", err)
				}
			} else if err := tx.commitChecked(func() error { return ErrMetadataWorkBudget }, nil); err != nil {
				t.Fatal(err)
			}
			if f.dialect == "sqlite" && !tx.journalFinal {
				t.Fatal("expected SQLite to flush revisions with the journal")
			}
			assertUnpublishedThenRefreshed(t, f, f.SQLiteStore, ws)
		})
	}
}

// Late publications can name the same removed workspace while its stamp is
// being checked. Only the newest mark can settle that workspace.
func TestAbsentMarksShareWorkers(t *testing.T) {
	f := journalScaleDatabase(t)
	first := f.data.Workspace.URLKey + "-removed"
	keys := []string{first}
	for i := range 24 {
		keys = append(keys, fmt.Sprintf("%s-%d", first, i))
	}
	gate := make(chan struct{})
	open := sync.OnceFunc(func() { close(gate) })
	entered := make(chan string, 128)
	var mu sync.Mutex
	reads := map[string]int{}
	ctx := WithSQLStatementArgsObserverForTesting(t.Context(), func(query string, args []any) {
		if !strings.Contains(query, "FROM workspace_cache_revisions") {
			return
		}
		key := args[0].(string)
		mu.Lock()
		reads[key]++
		mu.Unlock()
		entered <- key
		<-gate
	})
	view := &SQLiteStore{db: f.db, dialect: f.dialect, metadataResidency: newMetadataResidency(), lifecycle: ctx}
	defer view.workers.Wait()
	defer open()
	view.markUnpublished(first)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first stamp read did not start")
	}
	for range 32 {
		view.markSaveUnpublished(first, "", false)
	}
	for _, key := range keys[1:] {
		view.markUnpublished(key)
	}
	select {
	case key := <-entered:
		if key == first {
			t.Fatal("concurrent checks for the same workspace")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second workspace made no progress")
	}
	select {
	case <-entered:
		t.Fatal("more than two concurrent stamp reads")
	case <-time.After(100 * time.Millisecond):
	}
	open()
	view.workers.Wait()
	for _, key := range keys {
		want := 1
		if key == first {
			want = 2
		}
		if reads[key] != want || view.WorkspaceUnpublished(key) {
			t.Fatalf("%s: stamp reads=%d want=%d, still marked=%t", key, reads[key], want, view.WorkspaceUnpublished(key))
		}
	}
}

func TestAbsentMarkRetriesStamp(t *testing.T) {
	t.Run("per key backoff", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// A closed pool fails every stamp immediately.
			db := sql.OpenDB(commitErrorConnector{})
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			ctx, stop := context.WithCancel(t.Context())
			start := time.Now()
			var mu sync.Mutex
			at := map[string][]int64{}
			ctx = WithSQLStatementArgsObserverForTesting(ctx, func(_ string, args []any) {
				key := args[0].(string)
				mu.Lock()
				defer mu.Unlock()
				at[key] = append(at[key], time.Since(start).Milliseconds())
			})
			view := &SQLiteStore{db: &sqlDatabase{DB: db, dialect: "sqlite"}, metadataResidency: newMetadataResidency(), lifecycle: ctx}
			defer view.workers.Wait()
			defer stop()
			view.markUnpublished("a")
			view.markUnpublished("b")
			synctest.Wait()
			<-time.After(500 * time.Millisecond)
			view.markUnpublished("c")
			synctest.Wait()
			<-time.After(3 * time.Second)
			view.markUnpublished("b")
			synctest.Wait()
			<-time.After(180 * time.Second)
			synctest.Wait()
			if !slices.Equal(at["a"], []int64{0, 1000, 3000, 7000, 15000, 31000, 63000, 123000, 183000}) ||
				len(at["b"]) < 5 || !slices.Equal(at["b"][:5], []int64{0, 1000, 3000, 3500, 4500}) ||
				len(at["c"]) == 0 || at["c"][0] != 500 {
				t.Fatalf("stamp attempts in ms: %v", at)
			}
		})
	})

	f := journalScaleDatabase(t)
	key := f.data.Workspace.URLKey + "-absent"
	ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	var attempts int
	var first time.Time
	ctx = WithSQLStatementObserver(ctx, func(query string) {
		if !strings.Contains(query, "FROM workspace_cache_revisions") {
			return
		}
		attempts++
		if attempts == 1 {
			// Outlast the stamp deadline without ending the worker lifetime.
			<-time.After(2100 * time.Millisecond)
			first = time.Now()
		} else if time.Since(first) < journalRepairPause {
			t.Error("stamp retry missed the repair pause")
		}
	})
	view := &SQLiteStore{db: f.db, dialect: f.dialect, metadataResidency: newMetadataResidency(), lifecycle: ctx}
	view.markUnpublished(key)
	view.workers.Wait()
	if attempts != 2 || view.WorkspaceUnpublished(key) {
		t.Fatalf("stamp attempts=%d marked=%t", attempts, view.WorkspaceUnpublished(key))
	}
}

func TestDiscussionPublishesOnlyCommittedEventID(t *testing.T) {
	for _, outcome := range []string{"ordinary committed", "ordinary rolled back", "admitted committed", "admitted rolled back"} {
		t.Run(outcome, func(t *testing.T) {
			admitted := strings.HasPrefix(outcome, "admitted")
			rollback := strings.HasSuffix(outcome, "rolled back")
			f := newDiscussionWriteFixture(t)
			issue := f.issues[0]
			ops := f.operations(issue)
			var hooks, live []string
			f.view.SetWebhookSink(func(_ string, e domain.DomainEvent) { hooks = append(hooks, e.ID) })
			f.view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { live = append(live, e.ID) })
			var inserted string
			var probes []string
			run := func(op discussionOperation) error {
				inserted = ""
				ctx := WithSQLStatementArgsObserverForTesting(scaleResourceOutputContext(t), func(q string, args []any) {
					if q == insertDomainEventSQL {
						inserted = args[0].(string)
					}
					if strings.Contains(q, "FROM domain_events WHERE id=?") {
						probes = append(probes, args[0].(string))
					}
				})
				return f.run(t, ctx, issue, op, admitted)
			}
			// Leave a committed event of the same type on the same issue.
			if err := run(ops[0]); err != nil || inserted == "" || len(probes) != 0 {
				t.Fatalf("ordinary commit: event=%q probes=%v err=%v", inserted, probes, err)
			}
			want := []string{inserted}
			fired := 0
			lost := errors.New("missing commit reply")
			prior := f.view.db.commitHooks.Swap(&commitHooks{commitSQL: func(tx *sqlTx) error {
				if tx.readOnly || tx.context().Value(sqlStatementObserverKey{}) == nil || inserted == "" {
					return tx.Tx.Commit()
				}
				finish := tx.Tx.Commit
				if rollback {
					finish = tx.Tx.Rollback
				}
				if err := finish(); err != nil {
					return err
				}
				fired++
				return lost
			}})
			defer f.view.db.commitHooks.Store(prior)
			if err := run(ops[1]); fired != 1 || !errors.Is(err, lost) || !errors.Is(err, ErrCommitOutcomeUnknown) {
				t.Fatalf("lost replies=%d err=%v", fired, err)
			}
			if !rollback {
				want = append(want, inserted)
			}
			if !slices.Equal(hooks, want) || !slices.Equal(live, want) || !slices.Equal(probes, []string{inserted}) {
				t.Fatalf("webhooks=%v realtime=%v want=%v probes=%v attempted=%s", hooks, live, want, probes, inserted)
			}
		})
	}
}
