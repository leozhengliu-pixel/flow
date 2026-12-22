package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func (p *issueCreateFixture) lifecycle(t *testing.T, event string) context.Context {
	t.Helper()
	ws := p.data.Workspace.URLKey
	authority := admittedAuthority(t, p.store, ws, p.data.Viewer.ID, p.token, 30*24*time.Hour, nil)
	ctx := WithWriteAuthority(ContextWithActor(t.Context(), p.data.Viewer), authority)
	ctx, err := p.store.WithIssueLifecycleWrite(ctx, ws, event, p.token)
	if err != nil {
		t.Fatal(err)
	}
	return ctx
}

func TestIssueLifecycleSQLBehind(t *testing.T) {
	p := newIssueCreateFixture(t)
	ws := p.data.Workspace.URLKey
	ctx := p.lifecycle(t, "issue.created")
	// The view has no peer refresh. Make its team directory unusable.
	if err := p.store.EditInstalledMetadataFixtureForTesting(ctx, ws, []string{"teams"}, func(data *domain.Bootstrap) {
		data.Teams = nil
	}); err != nil {
		t.Fatal(err)
	}
	prior, err := p.store.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer prior.Release()
	prior.behind.Store(true)
	_, err = p.create(ctx, func(data *domain.Bootstrap) error {
		if !p.store.writeMu.TryLock() {
			return errors.New("callback under process lock")
		}
		p.store.writeMu.Unlock()
		if len(data.Teams) == 0 || data.Teams[0].ID != p.input.TeamID {
			return errors.New("missing SQL team")
		}
		return nil
	})
	if err != nil || p.events.Load() != 1 {
		t.Fatalf("events=%d err=%v", p.events.Load(), err)
	}
	current, err := p.store.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer current.Release()
	if current != prior || !current.behind.Load() {
		t.Fatal("write replaced or certified a stale installation")
	}
}

func TestIssueLifecycleSQLRevoked(t *testing.T) {
	p := newIssueCreateFixture(t)
	ctx := p.lifecycle(t, "issue.created")
	// The writer takes the session lock before any issue row. A logout
	// after that point is serialized after this transaction.
	if err := p.store.Logout(t.Context(), p.token); err != nil {
		t.Fatal(err)
	}
	_, err := p.create(ctx, nil)
	if (!errors.Is(err, ErrAuthForbidden) && !errors.Is(err, ErrResourceAccessChanged)) || p.events.Load() != 0 {
		t.Fatalf("events=%d err=%v", p.events.Load(), err)
	}
}

func TestIssueLifecycleSQLDelete(t *testing.T) {
	f := newIssueDeleteFixture(t, nil)
	ctx := WithIssueRecordMutations(f.lifecycle(t, "issue.deleted"), f.selection.ID)
	if err := f.remove(ctx, func(*domain.Bootstrap) error {
		if !f.store.writeMu.TryLock() {
			return errors.New("delete under process lock")
		}
		f.store.writeMu.Unlock()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if f.coordinated != 0 {
		t.Fatalf("coordinator acquired %d times", f.coordinated)
	}
	f.check(t, 1, 1)
}

func TestIssueLifecycleSQLRowChanges(t *testing.T) {
	p := newIssueCreateFixture(t)
	ws := p.data.Workspace.URLKey
	var ids []string
	for range 2 {
		if _, err := p.create(p.lifecycle(t, "issue.created"), func(data *domain.Bootstrap) error {
			ids = append(ids, data.Issues[0].ID)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	s := p.store
	s.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(context.Context, string, func() error) error {
		return errors.New("unexpected workspace coordinator")
	}))
	current, err := s.retainMetadataLogicalSource(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	defer current.Release()
	current.behind.Store(true)
	run := func(event string, payload any, update func(*domain.Bootstrap)) {
		t.Helper()
		ctx := WithMetadataOutputOwner(p.lifecycle(t, event), func(close func()) bool { t.Cleanup(close); return true })
		callback := func(data *domain.Bootstrap) error {
			if !s.writeMu.TryLock() {
				return errors.New("callback under process lock")
			}
			s.writeMu.Unlock()
			update(data)
			return nil
		}
		var err error
		if batch, ok := payload.(domain.BatchIssueUpdateInput); ok {
			ctx = ContextWithIssueBatchUpdate(WithIssueRecordMutations(ctx, ids...), batch.Update)
			err = s.MutateWorkspace(ctx, ws, event, "issue_batch_archive", payload, callback)
		} else {
			err = s.MutateWorkspace(ctx, ws, event, ids[0], payload, callback)
		}
		if err != nil {
			t.Fatalf("%s: %v", event, err)
		}
		if !conflictSignalBehind(s, ws) {
			t.Fatalf("%s installed metadata", event)
		}
	}
	for _, archived := range []bool{true, false} {
		run("issue.batch_updated", domain.BatchIssueUpdateInput{IssueIDs: ids, Update: domain.IssueUpdateInput{Archived: &archived}}, func(data *domain.Bootstrap) {
			if len(data.Issues) != 2 {
				t.Fatal("missing batch targets")
			}
			for i := range data.Issues {
				issue := &data.Issues[i]
				if (issue.ArchivedAt != nil) == archived {
					t.Fatal("stale archive status")
				}
				issue.ArchivedAt = nil
				if archived {
					at := issue.CreatedAt
					issue.ArchivedAt = &at
				}
				issue.Version++
			}
		})
	}
	run("issue.relation_added", domain.RelationCreateInput{RelatedIssueID: ids[1], Type: "blocks"}, func(data *domain.Bootstrap) {
		for i := range data.Issues {
			issue := &data.Issues[i]
			issue.Relations = []domain.IssueRelation{{ID: "relation_test", IssueID: issue.ID, RelatedIssueID: data.Issues[1-i].ID, Type: "blocks"}}
		}
	})
	run("issue.relation_removed", map[string]string{"relationId": "relation_test"}, func(data *domain.Bootstrap) {
		if len(data.Issues) != 2 {
			t.Fatal("inverse relation not locked")
		}
		for i := range data.Issues {
			if len(data.Issues[i].Relations) != 1 {
				t.Fatal("missing relation")
			}
			data.Issues[i].Relations = nil
		}
	})
	ids[0], ids[1] = ids[1], ids[0]
	run("subscription.added", map[string]string{"type": "issue"}, func(data *domain.Bootstrap) {
		data.Subscriptions = append(data.Subscriptions, domain.Subscription{ID: "subscription_other", ResourceType: "issue", ResourceID: ids[0], UserID: data.Viewer.ID})
	})
	ids[0], ids[1] = ids[1], ids[0]
	run("subscription.added", map[string]string{"type": "issue"}, func(data *domain.Bootstrap) {
		data.Subscriptions = append(data.Subscriptions, domain.Subscription{ID: "subscription_test", ResourceType: "issue", ResourceID: ids[0], UserID: data.Viewer.ID})
	})
	run("subscription.removed", map[string]string{"type": "issue"}, func(data *domain.Bootstrap) {
		if len(data.Subscriptions) != 1 || data.Subscriptions[0].ID != "subscription_test" {
			t.Fatal("missing subscription")
		}
		data.Subscriptions = data.Subscriptions[:0]
	})
	ids[0], ids[1] = ids[1], ids[0]
	run("subscription.removed", map[string]string{"type": "issue"}, func(data *domain.Bootstrap) {
		if len(data.Subscriptions) != 1 || data.Subscriptions[0].ID != "subscription_other" {
			t.Fatal("deleting the last selected row affected another issue")
		}
		data.Subscriptions = data.Subscriptions[:0]
	})
}

func TestIssueLifecycleSQLAccess(t *testing.T) {
	p := newIssueCreateFixture(t)
	s, ws, user := p.store, p.data.Workspace.URLKey, p.data.Viewer.ID
	var created domain.Issue
	_, err := p.create(p.lifecycle(t, "issue.created"), func(data *domain.Bootstrap) error {
		created = data.Issues[len(data.Issues)-1]
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := s.BeginIssueReadSnapshot(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	ctx := snapshot.Context()
	_, access, err := s.IssueQueryAccess(ctx, ws, user)
	if err != nil {
		t.Fatal(err)
	}
	query := IssueRecordQuery{Workspace: ws, Archived: "all", Access: &access, Filter: IssueFilter{Field: "id", Values: []string{created.ID}}}
	read, err := s.IssueLifecycleAccess(ctx, user, nil, query, IssueLifecycleTargets{Project: summaryProjectID, Cycle: "unused", Assignee: user})
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if len(read.Data.Issues) != 1 || read.Data.Issues[0].ID != created.ID || len(read.Data.Users) == 0 {
		t.Fatal("admission missed committed issue or directory")
	}
}

func TestIssueLifecycleSQLRestore(t *testing.T) {
	f := newIssueDeleteFixture(t, nil)
	ws := f.data.Workspace.URLKey
	var deleted domain.Issue
	if err := f.remove(WithIssueRecordMutations(f.lifecycle(t, "issue.deleted"), f.selection.ID), func(data *domain.Bootstrap) error {
		deleted = data.Issues[0]
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ctx := WithMetadataOutputOwner(f.lifecycle(t, "trash.restored"), func(close func()) bool { t.Cleanup(close); return true })
	ctx = WithMutationScope(ctx, MutationScope{Resolve: func(data domain.Bootstrap) MutationScope {
		return MutationScope{Resources: []string{deleted.ID}, IssueIDs: []string{deleted.ID}, CreateIssues: true}
	}})
	err := f.store.MutateWorkspace(ctx, ws, "trash.restored", "trash_"+deleted.ID, nil, func(data *domain.Bootstrap) error {
		if len(data.Trash) == 0 || data.Trash[0].ResourceID != deleted.ID || len(data.Issues) != 0 {
			return errors.New("stale trash or issue selection")
		}
		data.Trash = data.Trash[1:]
		data.Issues = []domain.Issue{deleted}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := f.store.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM issue_records WHERE workspace_key=? AND id=?", ws, deleted.ID).Scan(&rows); err != nil || rows != 1 || f.coordinated != 0 {
		t.Fatalf("rows=%d coordinator=%d err=%v", rows, f.coordinated, err)
	}
}

func TestIssueLifecycleSQLEpochChangedDuringCallback(t *testing.T) {
	p := newIssueCreateFixture(t)
	if p.store.dialect == "sqlite" {
		t.Skip("SQLite serializes writers before the callback")
	}
	ctx := p.lifecycle(t, "issue.created")
	called := false
	_, err := p.create(ctx, func(*domain.Bootstrap) error {
		called = true
		_, err := p.store.db.ExecContext(ctx, "UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", p.data.Workspace.ID)
		return err
	})
	if !called || !errors.Is(err, ErrResourceAccessChanged) || p.events.Load() != 0 {
		t.Fatalf("callback=%t events=%d err=%v", called, p.events.Load(), err)
	}
}

func TestIssueLifecycleSQLConcurrentNumbers(t *testing.T) {
	p := newIssueCreateFixture(t)
	if p.store.dialect == "sqlite" {
		t.Skip("requires independent row locks")
	}
	ctx := p.lifecycle(t, "issue.created")
	type result struct {
		number int
		err    error
	}
	done := make(chan result, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			<-start
			n, err := p.create(ctx, nil)
			done <- result{n, err}
		}()
	}
	close(start)
	left, right := <-done, <-done
	if left.err != nil || right.err != nil || max(left.number, right.number)-min(left.number, right.number) != 1 || p.events.Load() != 2 {
		t.Fatalf("numbers %d %d events=%d errors=%v %v", left.number, right.number, p.events.Load(), left.err, right.err)
	}
}

func TestIssueLifecycleSQLDelivery(t *testing.T) {
	f := journalScaleDatabase(t)
	view := documentPointView(t, f)
	ws := f.data.Workspace.URLKey
	err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), ws, "test.issue_routes", "", nil, func(data *domain.Bootstrap) error {
		data.Webhooks = []domain.Webhook{{ID: "issue-hook", URL: "https://example.test/issues", Enabled: true}}
		data.IntegrationConnections = []domain.IntegrationConnection{{ID: "issue-slack", Provider: "slack", Status: "connected", OAuthAuthorized: true}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if needed, err := view.issueMetadataWebhookNeeded(t.Context(), ws); err != nil || !needed {
		t.Fatalf("missing previous-value recipients, needed=%v err=%v", needed, err)
	}
	ctx := t.Context()
	hooks, found, err := view.BeginWebhookDeliveryRead(ctx, ws, true)
	if err != nil || !found {
		t.Fatalf("webhook routing found=%v err=%v", found, err)
	}
	defer hooks.Close()
	if len(hooks.Data.Webhooks) != 1 || hooks.Data.Webhooks[0].ID != "issue-hook" {
		t.Fatal("missing SQL webhook")
	}
	slack, found, err := view.BeginSlackNotificationRead(ctx, ws)
	if err != nil || !found {
		t.Fatalf("Slack routing found=%v err=%v", found, err)
	}
	defer slack.Close()
	if len(slack.Data.IntegrationConnections) != 1 || slack.Data.IntegrationConnections[0].ID != "issue-slack" {
		t.Fatal("missing SQL Slack connection")
	}
}

func TestIssueLifecycleSQLCommitOutage(t *testing.T) {
	f := newIssueDeleteFixture(t, nil)
	ctx := WithIssueRecordMutations(f.lifecycle(t, "issue.deleted"), f.selection.ID)
	var reached bool
	prior := f.store.db.commitHooks.Swap(&commitHooks{beforeCommit: func(tx *sqlTx) {
		if issueLifecycleWrite(tx.context(), "issue.deleted") != nil {
			reached = true
			tx.writeErr = context.DeadlineExceeded
		}
	}})
	defer f.store.db.commitHooks.Store(prior)
	err := f.remove(ctx, nil)
	if !reached || !errors.Is(err, ErrDatabaseUnavailable) {
		t.Fatalf("reached=%t err=%v", reached, err)
	}
	f.check(t, 1, 0)
	if errors.Is(issueLifecycleAttemptError(ctx, &sqlTx{commitStarted: true}, context.DeadlineExceeded), ErrDatabaseUnavailable) ||
		errors.Is(issueLifecycleAttemptError(ctx, nil, context.Canceled), ErrDatabaseUnavailable) {
		t.Fatal("ambiguous commit or client cancellation advertised a safe retry")
	}
}

func TestIssueLifecycleSQLLockedSuccessor(t *testing.T) {
	f, p := projectIssueFixture(t)
	ctx, ws := t.Context(), p.data.Workspace.URLKey
	locks := 0
	p.store.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error {
		locks++
		return apply()
	}))
	// No peer refresh and no certified base for a delta.
	writerPeerChange(t, f, ws, 1)
	forgetColdPublications(p.store.metadataResidency, ws)
	if _, err := p.create(p.lifecycle(t, "issue.created"), projectIssueCallback); err != nil {
		t.Fatal(err)
	}
	if locks != 0 || !errors.Is(p.store.checkResidentMutationCopy(ctx, ws), errMutationCopyStale) {
		t.Fatal("project issue creation must leave the stale copy for the next writer")
	}
	var trace WorkspaceReloadTrace
	if err := lockedWrite(WithWorkspaceReloadTrace(ctx, &trace), p.store, ws, "after-issue", p.data.Viewer); err != nil {
		t.Fatalf("locked metadata write: %v, reloads=%+v", err, trace)
	}
	if locks != 1 || trace.FullAttempts != 1 {
		t.Fatalf("metadata locks=%d reloads=%+v", locks, trace)
	}
	coldIncrementalAssertExact(t, f, p.store, ws, "after project issue and locked write")
}
