package store

import (
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// The ordinary member and account checks precede a stale epoch error,
// including on the last attempt, when another retry is impossible.
func TestProjectScopedSummaryEpoch(t *testing.T) {
	for _, mode := range []string{"joining", "existing", "suspended", "profile"} {
		t.Run(mode, func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			ctx := t.Context()
			// A negative metadata predicate must consult the chat directory.
			// Count those SQL calls independently of the early-exit trace.
			if err := f.MutateWorkspace(WithColdWork(ctx, "empty recipients"), ws, "webhook.updated", "recipient", nil, func(b *domain.Bootstrap) error {
				b.Webhooks = nil
				b.Loops = nil
				b.IntegrationConnections = nil
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			member, token := rotationMember(t, f, mode != "joining")
			view := coldIncrementalReloadedView(t, f, ws)
			write, trace := startMutationTrace(WithProjectResourceSession(summaryEditContext(ctx, member), token, allowProjectFixtureMethod))
			var calls, published, recipientReads int
			view.SetWebhookSink(func(string, domain.DomainEvent) { published++ })
			write = WithSQLStatementObserver(write, func(q string) {
				if strings.Contains(q, "FROM chat_integrations WHERE workspace_key=") {
					recipientReads++
				}
			})
			stop := mode == "suspended" || mode == "profile"
			err := editSummary(write, view, ws, "epoch retry", func(*domain.Bootstrap) error {
				calls++
				if !stop && calls > 1 {
					return nil
				}
				res, err := f.db.ExecContext(ctx, "UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", f.data.Workspace.ID)
				if err != nil {
					return err
				}
				if n, err := res.RowsAffected(); err != nil || n != 1 {
					t.Fatalf("epoch rows=%d err=%v", n, err)
				}
				if calls == fullMutationAttempts {
					switch mode {
					case "suspended":
						_, err = f.db.ExecContext(ctx, "UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?", f.data.Workspace.ID, member.ID)
					case "profile":
						_, err = f.db.ExecContext(ctx, "UPDATE auth_users SET display_name=? WHERE id=?", "updated member", member.ID)
					}
				}
				return err
			})
			var stale int
			for _, stage := range trace.stages {
				if stage.name == "summary-stale-epoch" {
					stale++
				}
			}
			t.Logf("calls=%d early=%d chat reads=%d", calls, stale, recipientReads)
			if stop {
				want := ErrAuthForbidden
				if mode == "profile" {
					want = ErrResourceAccessChanged
				}
				if !errors.Is(err, want) || errors.Is(err, ErrDatabaseWriteBusy) || published != 0 || calls != fullMutationAttempts || documentPointStoredProject(t, f, summaryProjectID).Summary == "epoch retry" {
					t.Fatalf("err=%v callbacks=%d published=%d", err, calls, published)
				}
				if stale != calls-1 || recipientReads != 0 {
					t.Errorf("stale preparation reached event work or lost error precedence")
				}
				return
			}
			if err != nil || calls != 2 || published != 1 || stale != 1 || recipientReads != 2 || documentPointStoredProject(t, f, summaryProjectID).Summary != "epoch retry" {
				t.Fatalf("err=%v callbacks=%d published=%d early=%d", err, calls, published, stale)
			}
		})
	}
}

// A new revision after the nonlocking sample must still invalidate
// preparation. A second connection commits before the member is locked.
func TestProjectScopedSummaryEpochAfterSample(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	if f.dialect == "sqlite" {
		t.Skip("requires concurrent SQL commits")
	}
	ctx := t.Context()
	if err := f.MutateWorkspace(WithColdWork(ctx, "empty recipients"), ws, "webhook.updated", "recipient", nil, func(b *domain.Bootstrap) error {
		b.Webhooks = nil
		b.Loops = nil
		b.IntegrationConnections = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	member, token := rotationMember(t, f, true)
	view := coldIncrementalReloadedView(t, f, ws)
	view.SetWebhookSink(func(string, domain.DomainEvent) {})
	var calls, published int
	var advanced bool
	view.SetRealtimeSink(func(string, domain.RealtimeEvent) { published++ })
	write := WithProjectResourceSession(summaryEditContext(ctx, member), token, allowProjectFixtureMethod)
	write = WithSQLStatementObserver(write, func(q string) {
		if advanced || calls != 1 || !strings.Contains(q, "FROM chat_integrations WHERE workspace_key=") {
			return
		}
		advanced = true
		res, err := f.db.ExecContext(ctx, "UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", f.data.Workspace.ID)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			t.Fatalf("epoch rows=%d err=%v", n, err)
		}
	})
	err := editSummary(write, view, ws, "late epoch", func(*domain.Bootstrap) error { calls++; return nil })
	if err != nil || !advanced || calls != 2 || published != 1 || documentPointStoredProject(t, f, summaryProjectID).Summary != "late epoch" {
		t.Fatalf("err=%v advanced=%t calls=%d published=%d", err, advanced, calls, published)
	}
}
