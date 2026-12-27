package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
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

func removePreparedLinks(f *issueDeleteFixture) func(*domain.Bootstrap) error {
	return func(d *domain.Bootstrap) error {
		if len(d.SLAEvents) != 1 || len(d.Documents) != 1 || d.Documents[0].IssueID != f.selection.ID {
			return errors.New("incomplete deletion preimage")
		}
		d.SLAEvents = nil
		d.Documents[0].IssueID = ""
		return nil
	}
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
	var prepared, locked, crossed bool
	var plans int64
	f.store.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, workspace string, run func() error) error {
		if workspace != ws {
			t.Fatal("unexpected workspace")
		}
		f.coordinated++
		prepared, locked = false, false
		callbacks := f.callbacks
		plans = legacyMetadataPointPlans.Load()
		err := run()
		if f.callbacks != callbacks && (!prepared || err == nil && !locked) {
			t.Fatalf("attempt %d prepared=%t locked=%t err=%v", f.callbacks, prepared, locked, err)
		}
		return err
	}))
	ctx = WithSQLStatementObserver(ctx, func(q string) {
		observeSQLStatement(f.ctx, q)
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
		if prepared || !strings.Contains(q, "THEN record_key ELSE NULL END,collection_order FROM workspace_metadata_records WHERE") {
			return
		}
		prepared = true
		if legacyMetadataPointPlans.Load()-plans != 2 {
			t.Fatal("expected document and SLA point plans before the order check")
		}
		if peer != nil && !crossed {
			crossed = true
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
	err = f.remove(ctx, removePreparedLinks(f))
	if f.callbacks == before || peer != nil && !crossed || legacyMetadataPointPlans.Load()-start != int64(2*(f.callbacks-before)) {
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

func checkPreparedOutcome(t *testing.T, f *issueDeleteFixture, callbacks, committed int) {
	t.Helper()
	f.check(t, callbacks, committed)
	ws, id := f.data.Workspace.URLKey, f.selection.ID
	var events, trash int
	if err := f.store.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='issue.deleted' AND aggregate_id=?", f.data.Workspace.ID, id).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if err := f.store.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='trash' AND record_key=?", ws, "trash_"+id).Scan(&trash); err != nil {
		t.Fatal(err)
	}
	if events != committed || trash != committed {
		t.Fatalf("events=%d trash=%d want %d", events, trash, committed)
	}
}

func TestIssueDeletePreparedAuthority(t *testing.T) {
	for _, action := range []string{"logout", "membership"} {
		t.Run(action, func(t *testing.T) {
			f := preparedDeleteFixture(t)
			wid, actor := f.data.Workspace.ID, f.data.Viewer.ID
			err := runPreparedDelete(t, f, func(ctx context.Context) error {
				if action == "logout" {
					return f.store.Logout(ctx, f.token)
				}
				_, err := f.store.db.ExecContext(ctx, "DELETE FROM workspace_memberships WHERE workspace_id=? AND user_id=?", wid, actor)
				return err
			})
			if action == "membership" {
				if _, restoreErr := f.store.db.ExecContext(t.Context(), "INSERT INTO workspace_memberships(workspace_id,user_id,role,status,joined_at) VALUES(?,?,'owner','active',?)", wid, actor, formatStoredTime(time.Now())); restoreErr != nil {
					t.Fatal(restoreErr)
				}
			}
			if !errors.Is(err, ErrAuthForbidden) && !errors.Is(err, ErrResourceAccessChanged) {
				t.Fatalf("expected authorization refusal, got %v", err)
			}
			checkPreparedOutcome(t, f, 1, 0)
		})
	}
}

func TestIssueDeletePreparedCollision(t *testing.T) {
	f := preparedDeleteFixture(t)
	ws := f.data.Workspace.URLKey
	err := runPreparedDelete(t, f, func(ctx context.Context) error {
		raw, err := json.Marshal(domain.SLAEvent{ID: "survivor", IssueID: "other", Type: "ended"})
		if err != nil {
			return err
		}
		_, err = f.store.db.ExecContext(ctx, "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='slaEvents' AND record_key='survivor'", raw, ws)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	checkPreparedOutcome(t, f, 2, 1)
	var stored []domain.SLAEvent
	raw := inlineWriterField(t, f.store, ws, "slaEvents")
	if err := json.Unmarshal(raw, &stored); err != nil || len(stored) != 1 || stored[0].ID != "survivor" || stored[0].Type != "ended" {
		t.Fatalf("unexpected surviving event: %+v err=%v", stored, err)
	}
	installed, err := projectLinkInstalledField(t, f.store, ws, "slaEvents")
	var sqlImage any
	if err != nil || json.Unmarshal(raw, &sqlImage) != nil || !reflect.DeepEqual(installed, sqlImage) {
		t.Fatalf("installed survivor differs from SQL: %v", err)
	}
}

func TestIssueDeletePreparedRollback(t *testing.T) {
	f := preparedDeleteFixture(t)
	ws := f.data.Workspace.URLKey
	head := scaleHeadOf(t, f.store, f.data.Workspace.ID)
	snapshot := func() []any {
		var out []any
		for _, name := range []string{"slaEvents", "documents", "trash"} {
			value, err := projectLinkInstalledField(t, f.store, ws, name)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, value, inlineWriterField(t, f.store, ws, name))
		}
		tx := beginFenceTx(t, f.store)
		defer tx.Rollback()
		return append(out, noticeResultRows(t, tx, ws, "SELECT issue_id FROM issue_actor_records WHERE workspace_key=? ORDER BY issue_id"))
	}
	before := snapshot()
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	stopped := false
	f.ctx = WithSQLStatementObserver(ctx, func(q string) {
		if strings.HasPrefix(q, "DELETE FROM issue_records WHERE") {
			stopped = true
			cancel()
		}
	})
	err := runPreparedDelete(t, f, nil)
	if !stopped || err == nil {
		t.Fatalf("expected interrupted issue removal: %v", err)
	}
	checkPreparedOutcome(t, f, 1, 0)
	if !reflect.DeepEqual(before, snapshot()) || head != scaleHeadOf(t, f.store, f.data.Workspace.ID) {
		t.Fatal("aborted deletion changed linked records, installation or journal")
	}
}

// A retried deletion must reserve SQLite's writer before even the session
// lifetime query or the key path's journal coverage read.
func TestIssueDeleteFamilyRetryReservation(t *testing.T) {
	for _, access := range []string{"key", "keep"} {
		t.Run(access, func(t *testing.T) {
			f := preparedDeleteFixture(t)
			ws := f.data.Workspace.URLKey
			ctx := WithIssueRecordMutations(ContextWithActor(t.Context(), f.data.Viewer), f.selection.ID)
			var key *domain.APIKey
			first := "SELECT created_at,expires_at FROM auth_sessions WHERE"
			if access == "key" {
				key = &domain.APIKey{}
				f.selection.Key = key
				first = "SELECT CASE WHEN EXISTS(SELECT 1 FROM record_journal_coverage WHERE"
			} else {
				f.selection.KeepChildren = true
			}
			view, err := f.store.ResolveAccess(ctx, ws, f.data.Viewer.ID, nil)
			if err != nil || view.AuthzEpoch == "" {
				t.Fatalf("family policy: %v", err)
			}
			ctx = WithIssueFamilyAccess(ctx, view, f.token, key)
			before, want := f.coordinated, 1
			touched, probed := false, false
			if f.store.dialect == "sqlite" {
				conn, err := f.store.db.DB.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				var timeout int
				if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&timeout); err != nil {
					t.Fatal(err)
				}
				if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout=0"); err != nil {
					t.Fatal(err)
				}
				defer conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout=%d", timeout))
				want++
				ctx = WithSQLStatementObserver(ctx, func(q string) {
					if !touched && f.callbacks == 1 && strings.Contains(q, "THEN record_key ELSE NULL END,collection_order FROM workspace_metadata_records WHERE") {
						// Commit unrelated activity to force the first snapshot to retry.
						touched = true
						if _, err := conn.ExecContext(t.Context(), "UPDATE workspace_memberships SET last_seen_at=? WHERE workspace_id=? AND user_id=?", formatStoredTime(time.Now().Add(time.Minute)), f.data.Workspace.ID, f.data.Viewer.ID); err != nil {
							t.Fatal(err)
						}
					}
					if probed || f.coordinated != before+2 || !strings.HasPrefix(q, first) {
						return
					}
					probed = true
					_, err := conn.ExecContext(t.Context(), "BEGIN IMMEDIATE")
					if err == nil {
						_, _ = conn.ExecContext(t.Context(), "ROLLBACK")
					}
					if !sqliteBusy(err) {
						t.Fatalf("writer not reserved before first read: %v", err)
					}
				})
			}
			if err := f.remove(ctx, removePreparedLinks(f)); err != nil {
				t.Fatal(err)
			}
			if f.store.dialect == "sqlite" && (!touched || !probed) {
				t.Fatal("missed retry read")
			}
			checkPreparedOutcome(t, f, want, 1)
		})
	}
}

func TestIssueDeletePreparedProgress(t *testing.T) {
	base, p := projectIssueFixture(t)
	n, err := p.create(p.bind(t), projectIssueCallback)
	if err != nil {
		t.Fatal(err)
	}
	ws := base.data.Workspace.URLKey
	// Two other projects sharing a key keep the collection inline. The
	// selected project has no start date, so progress reads its first issue.
	if err := p.store.MutateWorkspace(WithColdWork(t.Context(), "inline project fixture"), ws, "test.projects", "", nil, func(data *domain.Bootstrap) error {
		data.Projects = append(data.Projects, domain.Project{ID: "duplicate"}, domain.Project{ID: "duplicate"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	id := fmt.Sprintf("issue_%d", n)
	f := &issueDeleteFixture{issueCreateFixture: p, selection: IssueDeleteSelection{ID: id, Principal: p.data.Viewer.ID, KeepChildren: true}}
	p.store.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "issue.deleted" {
			f.events++
		}
	})
	ctx := WithIssueRecordMutations(ContextWithActor(t.Context(), p.data.Viewer), id)
	access, err := p.store.ResolveAccess(ctx, ws, p.data.Viewer.ID, nil)
	if err != nil || access.AuthzEpoch == "" {
		t.Fatalf("family policy: %v", err)
	}
	ctx = WithIssueFamilyAccess(ctx, access, p.token, nil)
	deletes, reads := 0, 0
	ctx = WithSQLStatementObserver(ctx, func(q string) {
		if strings.HasPrefix(q, "DELETE FROM issue_records WHERE") {
			deletes++
		}
		if strings.HasPrefix(q, "SELECT MIN(created_at) FROM issue_records WHERE workspace_key=? AND project_id=?") {
			if deletes != 1 {
				t.Fatal("progress read before deletion")
			}
			reads++
		}
	})
	if err := f.remove(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if deletes != 1 || reads == 0 {
		t.Fatalf("issue deletes=%d synchronous progress reads=%d", deletes, reads)
	}
	checkPreparedOutcome(t, f, 1, 1)
}

func TestIssueDeletePreparedBudget(t *testing.T) {
	// Repeat the same family with just the peak of the reference run
	// plus room for small differences in the two workspaces' headers.
	limit := 96 << 20
	for range 2 {
		f := preparedDeleteFixture(t)
		budget := f.store.metadataResidency.work
		var planned, locked bool
		var encoding int
		observe := func(_ context.Context, bytes int, refused bool) {
			if planned && !locked && !refused && bytes == 64<<10 {
				encoding = budget.used + bytes
			}
		}
		f.ctx = WithSQLStatementObserver(f.ctx, func(q string) {
			if strings.Contains(q, "THEN record_key ELSE NULL END,collection_order FROM workspace_metadata_records WHERE") {
				planned = true
			}
			if strings.HasPrefix(q, "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=?") {
				locked = true
				if encoding == 0 || encoding != f.store.MetadataWorkUsedForTesting() {
					t.Error("expected content encoding as the last reservation before policy lock")
				}
			}
		})
		f.store.MetadataWorkPeakForTesting()
		budget.mu.Lock()
		old := budget.limit
		budget.limit = min(limit, old)
		budget.observeAdmission = &observe
		budget.mu.Unlock()
		err := runPreparedDelete(t, f, nil)
		peak := f.store.MetadataWorkPeakForTesting()
		budget.mu.Lock()
		budget.limit, budget.observeAdmission = old, nil
		budget.mu.Unlock()
		if err != nil || !locked || peak > limit {
			t.Fatalf("delete with budget %d peak=%d locked=%t: %v", limit, peak, locked, err)
		}
		checkPreparedOutcome(t, f, 1, 1)
		limit = min(limit, peak+(16<<10))
	}
}
