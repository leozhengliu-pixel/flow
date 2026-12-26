package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"flow/api/internal/coordination"
	"flow/api/internal/domain"
	"flow/api/internal/idgen"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestDeadlockAndWorkspaceUnlockFailure(t *testing.T) {
	server := miniredis.RunT(t)
	client, err := coordination.Open(t.Context(), coordination.Config{Mode: "standalone", Addrs: []string{server.Addr()}, Prefix: "unlock", ConnectTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	deadlock := &pgconn.PgError{Code: "40P01"}
	attempts := 0
	err = mutationAttempts(t.Context(), fullMutationAttempts, func(ctx context.Context) error {
		attempts++
		return client.WithWorkspaceLock(ctx, "workspace", func() error {
			if err := client.Close(); err != nil {
				t.Fatal(err)
			}
			return deadlock
		})
	}, nil)
	closed := client.Ping(t.Context())
	if attempts != 1 || !errors.Is(err, deadlock) || closed == nil || !errors.Is(err, closed) {
		t.Fatalf("attempts=%d error=%v, want deadlock and %v", attempts, err, closed)
	}
}

// A mutation attempt the database rolled back to break a deadlock (MySQL
// 1213, PostgreSQL 40P01 or 40001) runs again; other database errors do
// not, and the attempts stay bounded.
func TestMutationAttemptsRetryDatabaseDeadlocks(t *testing.T) {
	for _, deadlock := range []error{
		&mysql.MySQLError{Number: 1213, Message: "Deadlock found when trying to get lock"},
		&pgconn.PgError{Code: "40P01"},
		&pgconn.PgError{Code: "40001"},
	} {
		wrapped := fmt.Errorf("scoped metadata: %w", deadlock)
		if !databaseDeadlock(wrapped) {
			t.Fatalf("%v is not a deadlock", wrapped)
		}
		pointErr := residentDeadlockFallback(wrapped, &residentWriteOutcome{})
		if reason, ok := residentFallbackReason(pointErr); !ok || reason != "concurrent commit" {
			t.Fatalf("document point write classified %v as %v", wrapped, pointErr)
		}
		if err := residentDeadlockFallback(wrapped, &residentWriteOutcome{written: true}); !errors.Is(err, wrapped) {
			t.Fatalf("document point write lost a committed outcome: %v", err)
		}
		calls := 0
		err := mutationAttempts(context.Background(), 3, func(context.Context) error {
			calls++
			if calls < 3 {
				return wrapped
			}
			return nil
		}, nil)
		if err != nil || calls != 3 {
			t.Fatalf("%v: err %v after %d attempts", deadlock, err, calls)
		}
		calls = 0
		err = mutationAttempts(context.Background(), 2, func(context.Context) error { calls++; return wrapped }, nil)
		if !errors.Is(err, deadlock) || !errors.Is(err, ErrDatabaseWriteBusy) || calls != 2 {
			t.Fatalf("%v: bounded attempts: err %v after %d", deadlock, err, calls)
		}
	}
	for _, lock := range []error{&mysql.MySQLError{Number: 1205}, &pgconn.PgError{Code: "55P03"}} {
		if err := residentDeadlockFallback(lock, &residentWriteOutcome{}); !errors.Is(err, ErrDatabaseWriteBusy) {
			t.Fatalf("document point write classified %v as %v", lock, err)
		}
		calls := 0
		err := mutationAttempts(t.Context(), 3, func(context.Context) error { calls++; return lock }, nil)
		if !errors.Is(err, lock) || !errors.Is(err, ErrDatabaseWriteBusy) || calls != 1 {
			t.Fatal("a rolled back lock wait must return a classified refusal")
		}
	}
	other := &mysql.MySQLError{Number: 1062, Message: "Duplicate entry"}
	if databaseDeadlock(other) {
		t.Fatal("a duplicate key is not a deadlock")
	}
	calls := 0
	if err := mutationAttempts(context.Background(), 3, func(context.Context) error { calls++; return other }, nil); !errors.Is(err, other) || errors.Is(err, ErrDatabaseWriteBusy) || calls != 1 {
		t.Fatalf("other errors run once: err %v after %d", err, calls)
	}
}

func TestDocumentSaveDeadlockReturnsBusy(t *testing.T) {
	f := newKeptIndexFixture(t)
	attempts := 0
	f.view.db.commitHooks.Store(&commitHooks{beforeCommit: func(tx *sqlTx) {
		if mutationAggregateID(tx.context()) == "ci-doc-2" && tx.journalToken != "" {
			attempts++
			tx.writeErr = &pgconn.PgError{Code: "40P01"}
		}
	}})
	defer f.view.db.commitHooks.Store(nil)
	err := f.trySave(t, t.Context(), f.view, "ci-doc-2", 1, false, nil, nil)
	if !errors.Is(err, ErrDatabaseWriteBusy) || errors.Is(err, ErrConcurrentWrite) || attempts < 2 || attempts > documentSaveAttempts {
		t.Fatalf("attempts=%d err=%v", attempts, err)
	}
}

func TestCatalogRemovalRetriesOutsideWorkspaceLocks(t *testing.T) {
	config := journalScaleDatabaseConfig(t)
	f := openJournalScaleDatabase(t, config)
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	key := idgen.New("depart-")
	data, err := f.CreateWorkspace(ctx, "Leaving", key, "us")
	if err != nil {
		t.Fatal(err)
	}
	target := WorkspacePurgeTarget{Key: key, ID: data.Workspace.ID}
	peer, err := OpenDatabaseContext(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	var attempts int
	var locks []string
	observed := WithSQLStatementObserver(ctx, func(q string) {
		if strings.Contains(q, "memberships WHERE workspace_id=? ORDER BY") && strings.Contains(q, "FOR UPDATE") {
			locks = append(locks, q)
		}
		if strings.HasPrefix(q, "DELETE FROM workspace_states") {
			if !f.writeMu.TryLock() {
				t.Error("workspace writer held during SQL")
			} else {
				f.writeMu.Unlock()
			}
			if !f.mu.TryRLock() {
				t.Error("catalog locked during SQL")
			} else {
				f.mu.RUnlock()
			}
		}
	})
	f.db.commitHooks.Store(&commitHooks{beforeCommit: func(tx *sqlTx) {
		if tx.ctx.Value(sqlStatementObserverKey{}) == nil {
			return
		}
		attempts++
		if attempts == 1 {
			tx.writeErr = &pgconn.PgError{Code: "40P01"}
		}
	}})
	defer f.db.commitHooks.Store(nil)
	counts := map[string]int64{}
	err = f.RemoveWorkspaceFromCatalog(observed, target, counts)
	f.db.commitHooks.Store(nil)
	if err != nil || attempts != 2 || counts["workspace_states"] != 1 {
		t.Fatal("catalog retry", attempts, counts, err)
	}
	if f.dialect != "sqlite" && (len(locks) != 4 || !strings.Contains(locks[0], "workspace_memberships WHERE workspace_id=? ORDER BY "+rowLockOrder(f.dialect, "user_id")+" FOR UPDATE") || !strings.Contains(locks[1], "team_memberships WHERE workspace_id=? ORDER BY "+rowLockOrder(f.dialect, "team_id,user_id")+" FOR UPDATE")) {
		t.Errorf("membership lock order %v", locks)
	}
	if err := peer.RemoveWorkspaceFromCatalog(ctx, target, counts); err != nil || peer.HasWorkspace(key) || counts["workspace_states"] != 1 {
		t.Fatal("peer removal", counts, err)
	}
	peer.coordinator = deletionCoordinator{}
	if err := peer.RemoveWorkspaceFromCatalog(ctx, target, nil); err != nil {
		t.Fatal("reloaded peer", err)
	}
	if err := f.PurgeWorkspaceRows(ctx, target, counts); err != nil {
		t.Fatal(err)
	}
}

func TestSCIMUserUnknownCommitOutcome(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.ID
	input := SCIMUserInput{UserName: ws + "-commit@example.test", Active: true}
	ctx := WithSQLStatementObserver(t.Context(), func(string) {})
	commits := 0
	prior := f.db.commitHooks.Swap(&commitHooks{commitAnswer: func(tx *sqlTx) error {
		if tx.ctx.Value(sqlStatementObserverKey{}) == nil || tx.readOnly {
			return nil
		}
		commits++
		return &mysql.MySQLError{Number: 1062}
	}})
	defer f.db.commitHooks.Store(prior)
	_, err := f.CreateSCIMUser(ctx, ws, input)
	if commits != 1 || !errors.Is(err, ErrCommitOutcomeUnknown) || errors.Is(err, ErrSCIMUniqueness) {
		t.Fatalf("commits=%d err=%v", commits, err)
	}
	if _, err := f.SCIMUser(t.Context(), ws, input.UserName); err != nil {
		t.Fatalf("read committed user: %v", err)
	}
}

func TestEraseAccountRetriesInCatalogOrder(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	user, _, err := f.Register(ctx, "Leaving", idgen.New("leaving-")+"@example.test", "fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	var attempts, notices int
	f.SetAccountAccessSink(func(id string) {
		if id == user.ID {
			notices++
		}
	})
	defer f.SetAccountAccessSink(nil)
	f.db.commitHooks.Store(&commitHooks{beforeCommit: func(tx *sqlTx) {
		if tx.ctx.Value(sqlStatementObserverKey{}) == nil {
			return
		}
		attempts++
		if attempts == 1 {
			tx.writeErr = &pgconn.PgError{Code: "40P01"}
		}
	}})
	defer f.db.commitHooks.Store(nil)
	var order []string
	observed := WithSQLStatementObserver(ctx, func(q string) {
		for _, prefix := range []string{"DELETE FROM personal_data_exports", "UPDATE workspace_departures", "DELETE FROM workspace_invitations", "DELETE FROM auth_account_state"} {
			if strings.HasPrefix(q, prefix) {
				order = append(order, prefix)
			}
		}
	})
	if err := f.EraseAccount(observed, user.ID); err != nil {
		t.Fatal(err)
	}
	const want = "DELETE FROM personal_data_exports,UPDATE workspace_departures,DELETE FROM workspace_invitations,DELETE FROM auth_account_state"
	if attempts != 2 || notices != 1 || strings.Join(order, ",") != want+","+want {
		t.Fatalf("attempts %d notices %d order %v", attempts, notices, order)
	}
	if got, err := f.UserByID(ctx, user.ID); err != nil || !got.Deleted {
		t.Fatal("account still active", err)
	}
}

func TestOAuthLockOrderRetry(t *testing.T) {
	f, view, ws := lockOrderFixture(t)
	legacy := &SQLiteStore{db: f.db, dialect: f.dialect, workspaces: map[string]domain.Bootstrap{ws: scaleColdTeamNative(t, f.SQLiteStore, ws)}}
	for _, repo := range []*SQLiteStore{legacy, view} {
		for _, mode := range []string{"retry", "callback", "exhausted", "unknown", "commit"} {
			var calls int
			prior := repo.db.commitHooks.Swap(&commitHooks{commitAnswer: func(*sqlTx) error {
				if mode == "commit" {
					return errors.New("no commit answer")
				}
				return nil
			}})
			err := repo.oauthMetadataTransaction(t.Context(), ws, func(tx *sqlTx, _ string, current domain.Bootstrap) (domain.Bootstrap, error) {
				calls++
				deadlock := &pgconn.PgError{Code: "40P01"}
				switch mode {
				case "retry":
					if calls == 1 {
						tx.writeErr = deadlock
					}
				case "callback":
					if calls == 1 {
						return current, deadlock
					}
				case "exhausted":
					return current, deadlock
				case "unknown":
					return current, errors.Join(ErrCommitOutcomeUnknown, deadlock)
				}
				return current, nil
			})
			repo.db.commitHooks.Store(prior)
			want, expected := 1, ErrCommitOutcomeUnknown
			switch mode {
			case "retry", "callback":
				want, expected = 2, nil
			case "exhausted":
				want, expected = fullMutationAttempts, ErrDatabaseWriteBusy
			}
			if calls != want || !errors.Is(err, expected) {
				t.Errorf("bounded=%t %s calls=%d: %v", repo.BoundedMetadataEnabled(), mode, calls, err)
			}
		}
	}
}

func TestStandaloneFavoriteTransactionConflicts(t *testing.T) {
	f := journalScaleDatabase(t)
	key := f.data.Workspace.URLKey
	for _, tc := range []struct {
		name     string
		failure  error
		attempts int
		want     error
	}{
		{"retry", &mysql.MySQLError{Number: 1213}, 2, nil},
		{"exhausted", &pgconn.PgError{Code: "40P01"}, fullMutationAttempts, ErrDatabaseWriteBusy},
		{"wait", &pgconn.PgError{Code: "55P03"}, 1, ErrDatabaseWriteBusy},
		{"unknown", errors.Join(ErrCommitOutcomeUnknown, &pgconn.PgError{Code: "40001"}), 1, ErrCommitOutcomeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var locks, reads, callbacks, commits, published int
			f.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error {
				locks++
				return apply()
			}))
			defer f.SetWorkspaceCoordinator(nil)
			f.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
				if event.Type == "favorite.added" {
					published++
				}
			})
			defer f.SetRealtimeSink(nil)
			f.db.commitHooks.Store(&commitHooks{beforeCommit: func(tx *sqlTx) {
				if tx.ctx.Value(sqlStatementObserverKey{}) == nil || tx.writtenBytes == 0 {
					return
				}
				commits++
				if commits == 1 || tc.want != nil {
					tx.writeErr = tc.failure
				}
			}})
			defer f.db.commitHooks.Store(nil)
			ctx := WithSQLStatementObserver(WithColdWork(t.Context(), "favorite write"), func(q string) {
				if strings.Contains(q, "field='favorites' ORDER BY collection_order") {
					reads++
				}
			})
			item := domain.Favorite{ID: idgen.New("fav_"), UserID: f.data.Viewer.ID, ResourceType: "release", ResourceID: tc.name}
			err := f.MutateWorkspace(ctx, key, "favorite.added", item.ResourceID, map[string]string{"type": item.ResourceType}, func(data *domain.Bootstrap) error {
				callbacks++
				data.Favorites = append(data.Favorites, item)
				return nil
			})
			if !errors.Is(err, tc.want) || locks != tc.attempts || reads != locks || callbacks != locks || commits != locks {
				t.Fatalf("locks=%d reads=%d callbacks=%d commits=%d err=%v", locks, reads, callbacks, commits, err)
			}
			want := 0
			if tc.want == nil {
				want = 1
			}
			var rows int
			if err := f.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='favorites' AND record_key=?", key, item.ID).Scan(&rows); err != nil || rows != want || published != want {
				t.Fatalf("rows=%d published=%d err=%v", rows, published, err)
			}
		})
	}
}

// Refuse the first transaction after it has written its rows. A successful
// retry must reach a second commit with the complete change.
func checkDeadlockRetry(t *testing.T, s *SQLiteStore, write func() error) {
	t.Helper()
	attempts := 0
	s.SetWriteCommitForTesting(t, false, func() error {
		attempts++
		if attempts == 1 {
			return &pgconn.PgError{Code: "40P01"}
		}
		return nil
	}, nil, false)
	if err := write(); err != nil || attempts != 2 {
		t.Fatalf("commit attempts=%d err=%v", attempts, err)
	}
}

func TestWorkspaceTransactionDeadlockRetry(t *testing.T) {
	f := journalScaleDatabase(t)
	key := f.data.Workspace.URLKey
	t.Run("feature flags", func(t *testing.T) {
		ctx := WithColdWork(t.Context(), "feature flags")
		flags := map[string]bool{"pulse": true}
		checkDeadlockRetry(t, f.SQLiteStore, func() error {
			return f.MutateWorkspace(ctx, key, "workspace_preferences.updated", "workspace", map[string]any{"featureFlags": flags}, func(data *domain.Bootstrap) error {
				data.WorkspaceSettings.FeatureFlags = flags
				return nil
			})
		})
	})
	t.Run("label", func(t *testing.T) {
		ctx := WithColdWork(t.Context(), "label")
		label := domain.IssueLabel{ID: idgen.New("label_"), Name: "Unused", ResourceType: "project", Scope: "Workspace"}
		if err := f.MutateWorkspace(ctx, key, "label.created", label.ID, nil, func(data *domain.Bootstrap) error {
			data.Labels = append(data.Labels, label)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		checkDeadlockRetry(t, f.SQLiteStore, func() error {
			return f.MutateLabelDeletion(ctx, key, "label.deleted", label.ID, false, removeTestLabel(label.ID))
		})
	})
	t.Run("workflow state", func(t *testing.T) {
		_, view, workspace := coldIncrementalFixture(t)
		team := scaleColdTeamNative(t, view, workspace).Teams[0].ID
		checkDeadlockRetry(t, view, func() error {
			return view.DeleteWorkflowStateRecords(t.Context(), workspace, team, func(data *domain.Bootstrap, _ bool) (domain.WorkflowState, *domain.WorkflowState, error) {
				for _, state := range data.States {
					if state.ID == "ci-state-1" {
						return state, nil, nil
					}
				}
				return domain.WorkflowState{}, nil, errors.New("missing state")
			})
		})
	})
}

func TestStandaloneTransactionDeadlockRetry(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace, user := f.data.Workspace.URLKey, f.data.Viewer.ID
	t.Run("team defaults", func(t *testing.T) {
		items := []domain.TeamDefaultFavorite{{ResourceType: "team", ResourceID: "team"}}
		checkDeadlockRetry(t, f.SQLiteStore, func() error {
			saved, err := f.ReplaceTeamDefaultFavorites(t.Context(), workspace, "team", items)
			if err == nil && (len(saved) != 1 || saved[0].ID == "") {
				t.Fatal("missing saved favorite")
			}
			return err
		})
	})
	t.Run("data export", func(t *testing.T) {
		checkDeadlockRetry(t, f.SQLiteStore, func() error {
			item, created, err := f.CreatePersonalDataExport(t.Context(), user, time.Now(), time.Hour, 1)
			if err == nil && (!created || item.ID == "") {
				t.Fatal("missing queued export")
			}
			return err
		})
	})
	t.Run("task archive", func(t *testing.T) {
		r := archiveTestRepo{SQLiteStore: f.SQLiteStore, workspace: workspace}
		task := r.session(t, idgen.New("mention_"))
		events := 0
		f.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
			if event.Type == "agent_task.updated" {
				events++
			}
		})
		defer f.SetRealtimeSink(nil)
		checkDeadlockRetry(t, f.SQLiteStore, func() error {
			outcome, err := f.ArchiveAgentTask(t.Context(), workspace, task.ID, user)
			if err == nil && (!outcome.Archived || !outcome.Stopped || events != 1) {
				t.Fatalf("archive=%t stop=%t events=%d", outcome.Archived, outcome.Stopped, events)
			}
			return err
		})
	})
}

func TestLabelDeletionReleasesSlotBeforeRetry(t *testing.T) {
	for _, mode := range []string{"legacy", "bounded"} {
		t.Run(mode, func(t *testing.T) {
			f, labels := labelBurstFixture(t, 1)
			s := f.SQLiteStore
			if mode == "bounded" {
				s = prepareLabelBurstView(t, f)
			}
			resume := make(chan struct{})
			ctx := &refreshWaitProbe{Context: WithColdWork(t.Context(), "label"), match: ".concurrentWriteBackoff", ready: make(chan struct{}), resume: resume}
			done := make(chan error, 1)
			attempts := 0
			s.SetWriteCommitForTesting(t, false, func() error {
				attempts++
				if attempts == 1 {
					return &pgconn.PgError{Code: "40P01"}
				}
				return nil
			}, nil, false)
			go func() {
				id := labels[0].ID
				done <- s.MutateLabelDeletion(ctx, f.data.Workspace.URLKey, "label.deleted", id, false, removeTestLabel(id))
			}()
			select {
			case err := <-done:
				t.Fatalf("expected backoff, got %v", err)
			case <-ctx.ready:
				free := s.db.labelDeleteSlots.TryAcquire(s.db.labelDeleteLimit)
				if free {
					s.db.labelDeleteSlots.Release(s.db.labelDeleteLimit)
				}
				close(resume)
				if err := <-done; !free || attempts != 2 || err != nil {
					t.Fatalf("slots free=%t attempts=%d err=%v", free, attempts, err)
				}
			}
		})
	}
}

func TestColdPreferenceImmediateRetry(t *testing.T) {
	f, view, workspace := scaleColdPreferenceFixture(t)
	for _, tc := range scaleColdPreferenceCases(f.data.Viewer.ID) {
		if tc.name == "user-settings" {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			attempts := 0
			view.SetWriteCommitForTesting(t, false, func() error {
				attempts++
				return &pgconn.PgError{Code: "40P01"}
			}, nil, false)
			ctx := withMutationAggregateID(ContextWithActor(t.Context(), f.data.Viewer), tc.aggregate)
			probe := &refreshWaitProbe{Context: ctx, match: ".concurrentWriteBackoff", ready: make(chan struct{})}
			err := view.withColdMutation(probe, workspace, tc.event, tc.payload, func(data *domain.Bootstrap) (string, error) {
				tc.change(data)
				return tc.aggregate, nil
			})
			select {
			case <-probe.ready:
				t.Error("waited while holding cold slot")
			default:
			}
			if attempts != 2 || !errors.Is(err, ErrDatabaseWriteBusy) {
				t.Fatalf("attempts=%d err=%v", attempts, err)
			}
		})
	}
}
