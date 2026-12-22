package store

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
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

func TestIssueCreateSessionLogoutDuringCallback(t *testing.T) {
	p := newIssueCreateFixture(t)
	raceScopedLogout(t, p.store, p.bind(t), p.token, func(ctx context.Context, hook func(*domain.Bootstrap) error) error {
		_, err := p.create(ctx, hook)
		return err
	})
	if p.events.Load() != 1 {
		t.Fatalf("events=%d", p.events.Load())
	}
}

func TestIssueCreateSessionFailureClassification(t *testing.T) {
	p := newIssueCreateFixture(t)
	ctx := p.bind(t)
	stale := p.data.Viewer
	stale.DisplayName += " (stale)"
	n, err := p.create(ContextWithActor(ctx, stale), nil)
	if !errors.Is(err, ErrDatabaseWriteBusy) || !errors.Is(err, ErrResourceAccessChanged) || n != 0 || p.events.Load() != 0 {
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
	if !errors.Is(err, ErrRecordJournalCoverage) || errors.Is(err, ErrDatabaseWriteBusy) || second <= 0 || p.events.Load() != 0 {
		t.Fatalf("coverage n=%d,%d events=%d err=%v", n, second, p.events.Load(), err)
	}
	p.store.db.commitHooks.Store(prior)
	next, err := p.create(ctx, nil)
	if err != nil || next != second || p.events.Load() != 1 {
		t.Fatalf("after rollback n=%d,%d events=%d err=%v", second, next, p.events.Load(), err)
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

// A concurrent partial publication may win between COMMIT and install.
// Its unknown revision cannot be used to infer a missed commit.
func installUnknownIssueCopy(t *testing.T, s *SQLiteStore, workspace string) {
	t.Helper()
	source, err := s.retainMetadataLogicalSource(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	next, err := source.Transform(t.Context(), func(_ string, n metadataLogicalNode) (metadataAggregateNode, bool, error) {
		return metadataAggregateStoredNode{n}, false, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	stamp := source.committedStamp()
	if err := next.setPublicationStamp(copyStamp{workspaceID: stamp.workspaceID, revision: -1}, stamp); err != nil {
		t.Fatal(err)
	}
	s.installLogicalCandidate(workspace, next, source, nil)
	if next.Stamp().revision >= 0 || s.WorkspaceUnpublished(workspace) {
		t.Fatal("expected an unmarked unknown revision")
	}
}

func readAfterIssueInstallFailure(t *testing.T, s *SQLiteStore, workspace, field string) domain.Bootstrap {
	t.Helper()
	if !s.WorkspaceUnpublished(workspace) {
		t.Fatal("missed issue publication was not marked")
	}
	if err := s.RefreshUnpublishedWorkspace(t.Context(), workspace); err != nil || s.WorkspaceUnpublished(workspace) {
		t.Fatalf("next read did not recover: %v", err)
	}
	source, err := s.retainMetadataLogicalSource(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	data, err := source.Select(t.Context(), MetadataRecordScope{Fields: []string{field}}, MetadataRecordPageMaxBytes)
	if err != nil {
		t.Fatal(err)
	}
	return data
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
			installUnknownIssueCopy(t, p.store, key)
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
	data := readAfterIssueInstallFailure(t, p.store, key, "slaEvents")
	if len(data.SLAEvents) != 1 || data.SLAEvents[0].IssueID != fmt.Sprintf("issue_%d", n) {
		t.Fatal("next read missed creation SLA event")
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
