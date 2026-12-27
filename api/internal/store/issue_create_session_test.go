package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

type issueCreateFixture struct {
	store  *SQLiteStore
	data   domain.Bootstrap
	input  domain.IssueCreateInput
	token  string
	events atomic.Int64
}

func newIssueCreateFixture(t *testing.T) *issueCreateFixture {
	t.Helper()
	f := journalScaleDatabase(t)
	_, token, err := f.createSession(t.Context(), f.data.Viewer)
	if err != nil {
		t.Fatal(err)
	}
	view := documentPointView(t, f)
	p := &issueCreateFixture{store: view, data: f.data, token: token, input: domain.IssueCreateInput{TeamID: f.data.Teams[0].ID, Title: "Session create", Description: "plain"}}
	view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "issue.created" {
			p.events.Add(1)
		}
	})
	return p
}

func (p *issueCreateFixture) bind(t *testing.T) context.Context {
	t.Helper()
	ctx, err := p.store.WithIssueCreateSession(ContextWithActor(t.Context(), p.data.Viewer), p.data.Workspace.URLKey, p.data.Workspace.ID, p.token, p.input, allowProjectFixtureMethod)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ctx.Value(issueCreateSessionKey{}).(issueCreateSession); !ok {
		t.Fatal("session did not bind")
	}
	return ctx
}

func (p *issueCreateFixture) create(ctx context.Context, hook func(*domain.Bootstrap) error) (int, error) {
	var closes []func()
	defer func() {
		for _, close := range closes {
			close()
		}
	}()
	ctx = WithMetadataOutputOwner(ctx, func(close func()) bool { closes = append(closes, close); return true })
	var n int
	err := p.store.MutateWorkspaceWithAggregate(WithIssueRecordMutations(ctx), p.data.Workspace.URLKey, "issue.created", p.input, func(data *domain.Bootstrap) (string, error) {
		n = data.NextIssueNumber
		id := fmt.Sprintf("issue_%d", n)
		now := time.Now().UTC()
		data.Issues = append(data.Issues, domain.Issue{ID: id, Identifier: fmt.Sprintf("%s-%d", p.data.Teams[0].Key, n), Number: n, Version: 1, Team: p.data.Teams[0], State: p.data.States[0], Creator: data.Viewer, Title: p.input.Title, CreatedAt: now, UpdatedAt: now})
		if hook != nil {
			if err := hook(data); err != nil {
				return "", err
			}
		}
		return id, nil
	})
	return n, err
}

func TestIssueCreateSessionUnlocked(t *testing.T) {
	p := newIssueCreateFixture(t)
	ctx := p.bind(t)
	// The sequence, callback, index writes, commit and event delivery must
	// all finish under an unrelated holder of this store's process lock.
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	release := p.store.HoldWriteLockForTesting()
	defer release()
	_, err := p.create(ctx, nil)
	if err != nil || p.events.Load() != 1 {
		t.Fatalf("events=%d err=%v", p.events.Load(), err)
	}
	if p.store.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("leaked creation work")
	}
}

func TestIssueCreateSessionParallel(t *testing.T) {
	p := newIssueCreateFixture(t)
	first, second := p.bind(t), p.bind(t)
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 2)
	start := make(chan struct{})
	for _, ctx := range []context.Context{first, second} {
		go func() {
			<-start
			n, err := p.create(ctx, nil)
			done <- result{n, err}
		}()
	}
	close(start)
	a, b := <-done, <-done
	if a.err != nil || b.err != nil || max(a.n, b.n) != min(a.n, b.n)+1 || p.events.Load() != 2 {
		t.Fatalf("n=%d,%d events=%d err=%v,%v", a.n, b.n, p.events.Load(), a.err, b.err)
	}
	var total int
	if err := p.store.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM issue_records WHERE workspace_key=? AND id IN (?,?)", p.data.Workspace.URLKey, fmt.Sprintf("issue_%d", a.n), fmt.Sprintf("issue_%d", b.n)).Scan(&total); err != nil || total != 2 {
		t.Fatalf("total=%d err=%v", total, err)
	}
}

func TestIssueCreateSessionRollback(t *testing.T) {
	p := newIssueCreateFixture(t)
	fail := errors.New("stop callback")
	n, err := p.create(p.bind(t), func(*domain.Bootstrap) error {
		if !p.store.writeMu.TryLock() {
			return errors.New("callback holds process lock")
		}
		p.store.writeMu.Unlock()
		return fail
	})
	if !errors.Is(err, fail) || p.events.Load() != 0 {
		t.Fatalf("events=%d err=%v", p.events.Load(), err)
	}
	next, err := p.create(p.bind(t), nil)
	if err != nil || next != n || p.events.Load() != 1 {
		t.Fatalf("numbers=%d,%d events=%d err=%v", n, next, p.events.Load(), err)
	}
}

func TestIssueCreateSessionAuthority(t *testing.T) {
	p := newIssueCreateFixture(t)
	if _, err := p.store.WithIssueCreateSession(ContextWithActor(t.Context(), p.data.Viewer), p.data.Workspace.URLKey, "wrong-id", p.token, p.input, allowProjectFixtureMethod); !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("wrong identity: %v", err)
	}
	ctx := p.bind(t)
	if err := p.store.Logout(t.Context(), p.token); err != nil {
		t.Fatal(err)
	}
	n, err := p.create(ctx, nil)
	if !errors.Is(err, ErrAuthForbidden) || n != 0 || p.events.Load() != 0 {
		t.Fatalf("revoked session n=%d events=%d err=%v", n, p.events.Load(), err)
	}
}

func TestIssueCreateSessionCancelledAfterCommit(t *testing.T) {
	p := newIssueCreateFixture(t)
	ctx, cancel := context.WithCancel(p.bind(t))
	defer cancel()
	var calls, commits, attempts int
	prior := p.store.db.commitHooks.Swap(&commitHooks{
		beforeCommit: func(tx *sqlTx) {
			if tx.metadataCommitStamps[p.data.Workspace.URLKey] == nil {
				return
			}
			attempts++
			if attempts == 1 {
				tx.writeErr = ErrConcurrentWrite
			}
		},
		afterCommit: func(tx *sqlTx) {
			if tx.metadataCommitStamps[p.data.Workspace.URLKey] == nil {
				return
			}
			commits++
			cancel()
		},
	})
	defer p.store.db.commitHooks.Store(prior)
	n, err := p.create(ctx, func(data *domain.Bootstrap) error {
		calls++
		if !p.store.writeMu.TryLock() {
			return errors.New("automation held process lock")
		}
		p.store.writeMu.Unlock()
		// Trigger a real metadata publication on the successful attempt.
		data.SLAEvents = append(data.SLAEvents, domain.SLAEvent{ID: "sla_event_created_0", IssueID: data.Issues[0].ID, Type: "started", CreatedAt: data.Issues[0].CreatedAt})
		return nil
	})
	if err != nil || attempts != 2 || calls != 2 || commits != 1 || p.events.Load() != 1 {
		t.Fatalf("n=%d attempts=%d calls=%d commits=%d events=%d err=%v", n, attempts, calls, commits, p.events.Load(), err)
	}
	if p.store.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("leaked publication work")
	}
}

func TestIssueCreateSessionRevokedDuringCallback(t *testing.T) {
	p := newIssueCreateFixture(t)
	if p.store.dialect == "sqlite" {
		t.Skip("SQLite already holds its database write lock")
	}
	ctx := p.bind(t)
	calls := 0
	n, err := p.create(ctx, func(*domain.Bootstrap) error {
		calls++
		return p.store.Logout(t.Context(), p.token)
	})
	if !errors.Is(err, ErrAuthForbidden) || calls != 1 || p.events.Load() != 0 {
		t.Fatalf("calls=%d events=%d err=%v", calls, p.events.Load(), err)
	}
	var count int
	if err := p.store.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM issue_records WHERE workspace_key=? AND id=?", p.data.Workspace.URLKey, fmt.Sprintf("issue_%d", n)).Scan(&count); err != nil || count != 0 {
		t.Fatalf("count=%d err=%v", count, err)
	}
}

func TestIssueCreateSessionFailureClassification(t *testing.T) {
	p := newIssueCreateFixture(t)
	ctx := p.bind(t)
	stale := p.data.Viewer
	stale.DisplayName += " (stale)"
	n, err := p.create(ContextWithActor(ctx, stale), nil)
	if !errors.Is(err, ErrDatabaseWriteBusy) || !errors.Is(err, ErrResourceAccessChanged) || n <= 0 || p.events.Load() != 0 {
		t.Fatalf("profile conflict n=%d events=%d err=%v", n, p.events.Load(), err)
	}
	// An unresolved journal gap must remain visible as a coverage failure.
	prior := p.store.db.commitHooks.Swap(&commitHooks{beforeCommit: func(tx *sqlTx) {
		if tx.metadataCommitStamps[p.data.Workspace.URLKey] != nil {
			tx.writeErr = ErrRecordJournalCoverage
		}
	}})
	defer p.store.db.commitHooks.Store(prior)
	second, err := p.create(ctx, nil)
	if !errors.Is(err, ErrRecordJournalCoverage) || errors.Is(err, ErrDatabaseWriteBusy) || second != n || p.events.Load() != 0 {
		t.Fatalf("coverage n=%d,%d events=%d err=%v", n, second, p.events.Load(), err)
	}
	p.store.db.commitHooks.Store(prior)
	next, err := p.create(ctx, nil)
	if err != nil || next != n || p.events.Load() != 1 {
		t.Fatalf("after rollback n=%d,%d events=%d err=%v", n, next, p.events.Load(), err)
	}
}

func TestIssueCreateSessionCommitUncertain(t *testing.T) {
	p := newIssueCreateFixture(t)
	ctx := p.bind(t)
	b := ctx.Value(issueCreateSessionKey{}).(issueCreateSession)
	calls := 0
	err := mutationAttempts(ctx, fullMutationAttempts, func(ctx context.Context) error {
		calls++
		return b.commitFailure(ctx, false, errors.Join(driver.ErrBadConn, ErrConcurrentWrite))
	}, nil)
	if !errors.Is(err, errIssueCreateUncertain) || IsDatabaseConnectionError(err) || errors.Is(err, ErrDatabaseWriteBusy) ||
		calls != 1 || !conflictSignalBehind(p.store, b.workspace) {
		t.Fatalf("attempts=%d err=%v", calls, err)
	}
}

func TestIssueCreateSessionInstallFailure(t *testing.T) {
	p := newIssueCreateFixture(t)
	ctx := p.bind(t)
	key := p.data.Workspace.URLKey
	commits := 0
	prior := p.store.db.commitHooks.Swap(&commitHooks{afterCommit: func(tx *sqlTx) {
		if tx.metadataCommitStamps[key] != nil {
			// Fail candidate installation after SQL has committed by
			// withholding the ready flag from the publication.
			delete(tx.metadataCommitStamps, key)
			commits++
		}
	}})
	defer p.store.db.commitHooks.Store(prior)
	n, err := p.create(ctx, func(data *domain.Bootstrap) error {
		data.SLAEvents = append(data.SLAEvents, domain.SLAEvent{ID: "sla_event_created_0", IssueID: data.Issues[0].ID, Type: "started", CreatedAt: data.Issues[0].CreatedAt})
		return nil
	})
	if err != nil || commits != 1 || p.events.Load() != 1 || !conflictSignalBehind(p.store, key) {
		t.Fatalf("n=%d commits=%d events=%d err=%v", n, commits, p.events.Load(), err)
	}
	var count int
	if err := p.store.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM issue_records WHERE workspace_key=? AND id=?", key, fmt.Sprintf("issue_%d", n)).Scan(&count); err != nil || count != 1 {
		t.Fatalf("count=%d err=%v", count, err)
	}
}

func TestIssueCreateSessionMissingWorkspace(t *testing.T) {
	p := newIssueCreateFixture(t)
	ctx := ContextWithActor(t.Context(), p.data.Viewer)
	_, err := p.store.WithIssueCreateSession(ctx, "retired-"+p.data.Workspace.URLKey, p.data.Workspace.ID, p.token, p.input, allowProjectFixtureMethod)
	if !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("missing workspace: %v", err)
	}
	bound := p.bind(t)
	old := bound.Value(issueCreateSessionKey{}).(issueCreateSession)
	old.workspaceID = "former-workspace"
	n, err := p.create(context.WithValue(bound, issueCreateSessionKey{}, old), nil)
	if !errors.Is(err, ErrAuthForbidden) || n != 0 || p.events.Load() != 0 {
		t.Fatalf("wrong identity: n=%d events=%d err=%v", n, p.events.Load(), err)
	}
}

func TestIssueCreateSessionBeforeEpoch(t *testing.T) {
	p := newIssueCreateFixture(t)
	ctx := p.bind(t)
	// Creation already holds the issue number, so the session check must
	// refuse contention without waiting or proceeding to the epoch.
	const session = "SELECT expires_at FROM auth_sessions WHERE token_hash=? AND user_id=?"
	const epoch = "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?"
	exact := ""
	if p.store.dialect == "mysql" {
		// The collation of user_id can ignore case.
		exact = " AND CAST(user_id AS BINARY)=CAST(? AS BINARY)"
	}
	var checks, epochs int
	ctx = WithSQLStatementObserver(ctx, func(q string) {
		switch {
		case strings.HasPrefix(q, session):
			if p.store.dialect != "sqlite" && q != session+exact+" FOR SHARE NOWAIT" {
				t.Errorf("unexpected session check: %s", q)
			}
			checks++
		case strings.HasPrefix(q, epoch):
			if checks != 1 || p.store.dialect != "sqlite" && q != epoch+" FOR SHARE" {
				t.Errorf("session checks before %q = %d", q, checks)
			}
			epochs++
		}
	})
	if p.store.dialect != "sqlite" {
		peer := beginFenceTx(t, p.store)
		if err := lockRows(t.Context(), peer, "SELECT token_hash FROM auth_sessions WHERE token_hash=? FOR UPDATE", tokenHash(p.token)); err != nil {
			t.Fatal(err)
		}
		blocked, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if _, err := p.create(blocked, nil); !errors.Is(err, ErrConcurrentWrite) || checks == 0 || epochs != 0 || p.events.Load() != 0 {
			t.Fatalf("held session: checks=%d epochs=%d events=%d err=%v", checks, epochs, p.events.Load(), err)
		}
		if err := peer.Rollback(); err != nil {
			t.Fatal(err)
		}
		checks = 0
	}
	if _, err := p.create(ctx, nil); err != nil || checks != 2 || epochs == 0 {
		t.Fatalf("released session: checks=%d epochs=%d err=%v", checks, epochs, err)
	}
	if p.events.Load() != 1 {
		t.Fatalf("events = %d", p.events.Load())
	}
}

type observedCreateSession struct {
	context.Context
	reads int
}

func (c *observedCreateSession) Value(key any) any {
	if _, ok := key.(issueCreateSessionKey); ok {
		c.reads++
	}
	return c.Context.Value(key)
}

func TestIssueCreateSessionBinding(t *testing.T) {
	p := newIssueCreateFixture(t)
	bound := p.bind(t)
	for _, name := range []string{"actor", "store", "workspace", "key", "current"} {
		ctx := bound
		binding := ctx.Value(issueCreateSessionKey{}).(issueCreateSession)
		switch name {
		case "actor":
			ctx = ContextWithActor(ctx, domain.User{ID: "other"})
		case "store":
			binding.store = p.store.testViewOwner
		case "workspace":
			binding.workspace += "-other"
		case "key":
			ctx = WithIssueCreationKey(ctx, "other-key")
		}
		probe := &observedCreateSession{Context: context.WithValue(ctx, issueCreateSessionKey{}, binding)}
		n, err := p.create(probe, nil)
		if probe.reads == 0 || name == "current" && (err != nil || n == 0 || p.events.Load() != 1) || name != "current" && (!errors.Is(err, ErrAuthForbidden) || n != 0 || p.events.Load() != 0) {
			t.Fatalf("%s reads=%d number=%d events=%d err=%v", name, probe.reads, n, p.events.Load(), err)
		}
	}
}

func TestKeyedIssueCreateBeginOutage(t *testing.T) {
	repo, _ := scaleStoreAt(t, scaleConfig(t))
	f := seedJournalScaleDatabase(t, repo)
	view := documentPointView(t, f)
	view.SetWorkspaceCoordinator(retryCoordinator{})
	defer view.SetWorkspaceCoordinator(nil)
	p := issueCreateFixture{store: view, data: f.data, input: domain.IssueCreateInput{TeamID: f.data.Teams[0].ID, Title: "Keyed issue"}}
	ctx := WithIssueCreationKey(ContextWithActor(t.Context(), f.data.Viewer), "issue_new")
	interrupted := context.WithValue(ctx, beforeSessionBeginKey{}, func() error { return sql.ErrConnDone })
	n, err := p.create(interrupted, nil)
	if n != 0 || !errors.Is(err, sql.ErrConnDone) || !errors.Is(err, ErrDatabaseUnavailable) || MayHaveCommitted(err) {
		t.Fatalf("expected a pre-write connection failure, number=%d err=%v", n, err)
	}
}

func TestIssueCreatePersonalKeyRevoked(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	key := domain.APIKey{ID: "create-key", CreatorID: f.data.Viewer.ID, Actor: "user", SecretHash: strings.Repeat("c", 64), Scopes: []string{"write"}}
	put := func() {
		t.Helper()
		tx := beginFenceTx(t, f.SQLiteStore)
		journalScalePut(t, tx, ws, "apiKeys", key.ID, key)
		if err := upsertAPIKeyLookup(t.Context(), tx, ws, key.ID, key.SecretHash); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	put()
	p := issueCreateFixture{store: documentPointView(t, f), data: f.data, input: domain.IssueCreateInput{Title: "Check the live key", TeamID: f.data.Teams[0].ID}}
	ctx := WithProjectResourceCredential(ContextWithActor(t.Context(), f.data.Viewer), key, func(*domain.Bootstrap, string, []string) bool { return true })
	ctx, err := p.store.WithIssueCreateSession(ctx, ws, f.data.Workspace.ID, "", p.input, allowProjectFixtureMethod)
	if err != nil {
		t.Fatal(err)
	}
	revoke := func() {
		now := time.Now().UTC()
		key.RevokedAt = &now
		put()
	}
	// SQLite reserves its writer before the callback.
	if p.store.dialect == "sqlite" {
		revoke()
		if err := p.store.ReloadWorkspace(t.Context(), ws); err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	n, err := p.create(ctx, func(*domain.Bootstrap) error {
		calls++
		if calls != 1 || p.store.dialect == "sqlite" {
			t.Fatal("unexpected callback")
		}
		revoke()
		return nil
	})
	if p.store.dialect == "sqlite" {
		if n != 0 || !errors.Is(err, ErrAuthForbidden) {
			t.Fatalf("number=%d err=%v", n, err)
		}
		return
	}
	if calls != 1 || !errors.Is(err, ErrResourceAccessChanged) || !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	var count int
	if err := p.store.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM issue_records WHERE workspace_key=? AND id=?", ws, fmt.Sprintf("issue_%d", n)).Scan(&count); err != nil || count != 0 {
		t.Fatalf("rows=%d err=%v", count, err)
	}
}
