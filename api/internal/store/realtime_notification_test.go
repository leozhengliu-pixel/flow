package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestRealtimeNotificationDelivery(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	member, token := rotationMember(t, f, true)
	view := coldIncrementalReloadedView(t, f, ws)
	ctx := t.Context()
	workspaceID := f.data.Workspace.ID
	readable := func(context.Context, string, string, string) (bool, error) { return true, nil }
	const id = "realtime-notice"
	now := time.Now().UTC()
	item := domain.Notification{ID: id, RecipientID: member.ID, Actor: member, Title: "original", CreatedAt: now, UpdatedAt: now}
	item.Actor.Name = "old-actor"
	write := func(value domain.Notification) {
		t.Helper()
		tx, err := f.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := writeContentRecord(ctx, tx, ws, "notification", "", value); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := f.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	used := func() int {
		work := view.metadataResidency.work
		work.mu.Lock()
		defer work.mu.Unlock()
		return work.used
	}
	check := func(t *testing.T, change func(int), calls int, title string, want error) {
		t.Helper()
		start := used()
		statements := 0
		read := WithSQLStatementObserver(ctx, func(q string) {
			statements++
			if !strings.Contains(q, "workspace_content_records") || !strings.Contains(q, "auth_sessions") || !strings.Contains(q, "workspace_memberships") {
				t.Errorf("unexpected read")
			}
			if change != nil {
				change(statements)
			}
		})
		raw, release, err := view.RealtimeNotificationPayload(read, ws, workspaceID, token, member.ID, id, readable)
		held := used()
		defer func() {
			if release != nil {
				release()
			}
			if used() != start {
				t.Errorf("work not released: %d -> %d", start, used())
			}
		}()
		if !errors.Is(err, want) || statements != calls {
			t.Fatalf("work %d -> %d, err=%v want=%v, statements=%d want=%d", start, used(), err, want, statements, calls)
		}
		if title == "" {
			if raw != nil || release != nil {
				t.Fatal("unexpected payload")
			}
			return
		}
		var payload struct {
			Entity domain.Notification `json:"entity"`
		}
		if held < start+len(raw) || release == nil || json.Unmarshal(raw, &payload) != nil || payload.Entity.Title != title ||
			payload.Entity.Actor.ID != member.ID || payload.Entity.Actor.Name != member.Name || payload.Entity.RecipientID != member.ID {
			t.Fatal("expected charged, current notification")
		}
	}
	check(t, nil, 1, "", nil)
	write(item)
	check(t, nil, 2, item.Title, nil)
	t.Run("reassigned", func(t *testing.T) {
		other := item
		other.RecipientID = f.data.Viewer.ID
		check(t, func(n int) {
			if n == 2 {
				write(other)
			}
		}, 2, "", nil)
		check(t, nil, 1, "", nil)
		write(item)
	})
	t.Run("growing", func(t *testing.T) {
		next := item
		next.Title = strings.Repeat("g", 8192)
		check(t, func(n int) {
			if n == 2 {
				write(next)
			}
		}, 3, next.Title, nil)
		write(item)
		check(t, func(n int) {
			if n >= 2 {
				next.Title = strings.Repeat("g", 8192*(n-1))
				write(next)
			}
		}, 3, "", ErrMetadataWorkBudget)
		write(item)
	})
	t.Run("index mismatch", func(t *testing.T) {
		other := item
		other.RecipientID = f.data.Viewer.ID
		write(other)
		exec("UPDATE workspace_content_records SET owner_id=? WHERE workspace_key=? AND kind='notification' AND id=?", member.ID, ws, id)
		check(t, nil, 2, "", ErrAuthForbidden)
		write(item)
	})
	t.Run("revoked", func(t *testing.T) {
		check(t, func(n int) {
			if n == 2 {
				exec("UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?", workspaceID, member.ID)
			}
		}, 2, "", ErrAuthForbidden)
		exec("UPDATE workspace_memberships SET status='active' WHERE workspace_id=? AND user_id=?", workspaceID, member.ID)
		check(t, nil, 2, item.Title, nil)
	})
	for _, args := range [][3]string{{"wrong", token, member.ID}, {workspaceID, token, f.data.Viewer.ID}, {workspaceID, "", member.ID}, {workspaceID, token, "app_user"}} {
		if raw, release, err := view.RealtimeNotificationPayload(ctx, ws, args[0], args[1], args[2], id, readable); raw != nil || release != nil || !errors.Is(err, ErrAuthForbidden) {
			t.Fatal("invalid identity accepted")
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := view.RealtimeNotificationPayload(cancelled, ws, workspaceID, token, member.ID, id, readable); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	check(t, func(n int) {
		if n == 2 {
			if err := f.Logout(ctx, token); err != nil {
				t.Fatal(err)
			}
		}
	}, 2, "", ErrAuthForbidden)
}
