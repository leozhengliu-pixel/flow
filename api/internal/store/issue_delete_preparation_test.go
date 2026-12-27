package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func preparedDeleteFixture(t *testing.T) *issueDeleteFixture {
	t.Helper()
	f := newLinkedIssueDeleteFixture(t)
	if err := f.store.MutateWorkspace(WithColdWork(t.Context(), "linked deletion fixture"), f.data.Workspace.URLKey, "test.links", "", nil, func(d *domain.Bootstrap) error {
		d.SLAEvents = append(d.SLAEvents, domain.SLAEvent{ID: "survivor", IssueID: "other"})
		d.Documents = []domain.Document{{ID: "linked-doc", SlugID: "linked-doc", Title: "Linked", IssueID: f.selection.ID, Version: 1, Creator: d.Viewer}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return f
}

// The order lookup follows both point plans. Hold this attempt there until
// the competing transaction commits. An earlier epoch lock fails immediately.
func runPreparedDelete(t *testing.T, f *issueDeleteFixture, peer func(context.Context) error) error {
	t.Helper()
	ws := f.data.Workspace.URLKey
	ctx, cancel := context.WithTimeout(f.ctx, 15*time.Second)
	defer cancel()
	ctx, err := f.store.WithIssueDeleteSession(ctx, ws, f.data.Workspace.ID, f.token, f.selection, allowProjectFixtureMethod)
	if err != nil {
		t.Fatal(err)
	}
	ctx, trace := newMutationTrace(ctx, time.Now())
	before, start := f.callbacks, legacyMetadataPointPlans.Load()
	prepared, locked := false, false
	ctx = WithSQLStatementObserver(ctx, func(q string) {
		if f.callbacks == before {
			return
		}
		if strings.HasPrefix(q, "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?") {
			if !prepared || f.store.dialect != "sqlite" && !strings.HasSuffix(q, " FOR UPDATE") {
				t.Fatal("expected exclusive epoch check after preparation")
			}
			locked = true
		}
		if strings.HasPrefix(q, "DELETE FROM issue_") && !locked {
			t.Fatal("deletion before policy check")
		}
		if prepared || strings.Contains(q, "THEN data") || !strings.Contains(q, ",collection_order FROM workspace_metadata_records WHERE") {
			return
		}
		prepared = true
		if legacyMetadataPointPlans.Load()-start != 2 {
			t.Fatal("expected document and SLA point plans before the order check")
		}
		if peer != nil {
			deadline, _ := ctx.Deadline()
			peerCtx, stop := context.WithDeadline(t.Context(), deadline)
			defer stop()
			done := make(chan error, 1)
			go func() { done <- peer(peerCtx) }()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("peer did not finish during deletion preparation")
			}
		}
	})
	err = f.remove(ctx, func(d *domain.Bootstrap) error {
		if len(d.SLAEvents) != 1 || len(d.Documents) != 1 || d.Documents[0].IssueID != f.selection.ID {
			return errors.New("incomplete deletion preimage")
		}
		d.SLAEvents = nil
		d.Documents[0].IssueID = ""
		return nil
	})
	if !prepared || err == nil && !locked || legacyMetadataPointPlans.Load()-start != int64(2*(f.callbacks-before)) {
		t.Fatalf("prepared=%t locked=%t callbacks=%d plans=%d error=%v", prepared, locked, f.callbacks-before, legacyMetadataPointPlans.Load()-start, err)
	}
	for _, stage := range trace.stages {
		if stage.name == "deadlock-retry" {
			t.Fatal("deletion retried a deadlock")
		}
	}
	return err
}

func TestIssueDeletePreparedEdit(t *testing.T) {
	f := preparedDeleteFixture(t)
	n, err := f.create(f.bind(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	ws, other := f.data.Workspace.URLKey, fmt.Sprintf("issue_%d", n)
	member, token := rotationMember(t, scaleFixture{f.store.testViewOwner, f.data}, false)
	authority := admittedAuthority(t, f.store, ws, member.ID, token, 30*24*time.Hour, nil)
	const title = "Committed during preparation"
	err = runPreparedDelete(t, f, func(ctx context.Context) error {
		edit := WithWriteAuthority(ContextWithActor(ctx, member), authority)
		value := title
		_, err := f.store.UpdateIssueRecord(edit, ws, other, nil, IssueMutationScope{Payload: domain.IssueUpdateInput{Title: &value}}, func(_ *domain.Bootstrap, issue *domain.Issue) error {
			issue.Title = value
			return nil
		})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if saved, err := f.store.IssueRecord(t.Context(), ws, other); err != nil || saved.Title != title {
		t.Fatalf("surviving edit: %q %v", saved.Title, err)
	}
	want := 1
	if f.store.dialect == "sqlite" {
		want++ // Repeat the snapshot after the peer committed.
	}
	f.check(t, want, 1)
}

func TestIssueDeletePreparedRevocation(t *testing.T) {
	f := preparedDeleteFixture(t)
	change := func(ctx context.Context, status string) error {
		_, err := f.store.db.ExecContext(ctx, "UPDATE workspace_memberships SET status=? WHERE workspace_id=? AND user_id=?", status, f.data.Workspace.ID, f.data.Viewer.ID)
		return err
	}
	defer func() {
		if err := change(t.Context(), "active"); err != nil {
			t.Error(err)
		}
	}()
	err := runPreparedDelete(t, f, func(ctx context.Context) error { return change(ctx, "suspended") })
	if !errors.Is(err, ErrResourceAccessChanged) && !errors.Is(err, ErrAuthForbidden) {
		t.Fatalf("expected a fresh authorization decision: %v", err)
	}
	f.check(t, 1, 0)
	ws := f.data.Workspace.URLKey
	var trash int
	if err := f.store.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='trash' AND record_key=?", ws, "trash_"+f.selection.ID).Scan(&trash); err != nil || trash != 0 {
		t.Fatalf("trash entries=%d err=%v", trash, err)
	}
}

func TestIssueDeletePreparedRetry(t *testing.T) {
	f := preparedDeleteFixture(t)
	member, _ := rotationMember(t, scaleFixture{f.store.testViewOwner, f.data}, false)
	err := runPreparedDelete(t, f, func(ctx context.Context) error {
		_, err := f.store.db.ExecContext(ctx, "UPDATE workspace_memberships SET role='admin' WHERE workspace_id=? AND user_id=?", f.data.Workspace.ID, member.ID)
		return err
	})
	if !errors.Is(err, ErrResourceAccessChanged) {
		t.Fatalf("expected a new editor snapshot: %v", err)
	}
	f.check(t, 1, 0)
	// Repeat with a freshly bound session, as the family route does.
	if err := runPreparedDelete(t, f, nil); err != nil {
		t.Fatal(err)
	}
	f.check(t, 2, 1)
}
