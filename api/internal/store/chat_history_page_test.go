package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestChatHistoryPageDifferential(t *testing.T) {
	f := journalScaleDatabase(t)
	view := scaleIssueAuthorizationView(t, f, false)
	ws, owner := f.data.Workspace.URLKey, f.data.Viewer.ID
	at := time.Date(2026, 1, 1, 0, 0, 0, 123, time.UTC)
	session := func(i int) domain.AgentSession {
		item := domain.AgentSession{ID: fmt.Sprintf("chat-%03d", i), UserID: owner, UpdatedAt: at,
			Messages: []domain.AgentMessage{{Role: "user", Content: "inline"}},
			Feedback: []domain.AgentFeedback{{Comment: "note", UpdatedAt: at}}}
		switch i {
		case 204:
			item.UserID = "other"
		case 203:
			item.DeletedAt = &at
		case 202:
			item.Messages[0].Content = strings.Repeat("x", 200_000)
		case 201:
			item.Messages[0] = domain.AgentMessage{Role: "assistant", Offloaded: domain.OffloadedContent{
				"content": {Key: "reply", Size: 10000},
			}}
		}
		return item
	}
	insertChatHistory(t, f, 205, session)
	first := compareChatPage(t, view, ws, owner, domain.AgentSession{}, 100, true)
	if first[0].ID != "chat-202" || first[99].ID != "chat-103" || len(first[2].Feedback) != 1 || first[2].Messages[0].Content != "inline" {
		t.Fatal("unexpected tie order or inline chat")
	}
	for _, item := range first[:2] {
		if !item.MessagesOmitted || len(item.Messages) != 0 || item.Feedback != nil {
			t.Fatalf("unexpected transcript or feedback in %s", item.ID)
		}
	}
	second := compareChatPage(t, view, ws, owner, first[99], 100, true)
	if second[0].ID != "chat-102" || second[99].ID != "chat-003" {
		t.Fatal("unexpected tie order across pages")
	}
	// A fresh page must see the change to the previous lookahead.
	moved := session(2)
	moved.UpdatedAt = at.Add(time.Nanosecond)
	if _, err := f.db.ExecContext(t.Context(), "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='agentSessions' AND record_key=?",
		[]byte(mustMarshal(t, moved)), ws, moved.ID); err != nil {
		t.Fatal(err)
	}
	last := compareChatPage(t, view, ws, owner, second[99], 2, false)
	if last[0].ID != "chat-001" || last[1].ID != "chat-000" {
		t.Fatal("unexpected sessions after cursor")
	}
	compareChatPage(t, view, ws, owner, last[1], 0, false)

	t.Run("timestamps", func(t *testing.T) {
		const user = "time-owner"
		put := func(id, who string, stamp, deleted any) {
			catalogScalePut(t, f.SQLiteStore, ws, agentSessionField, id, 0, map[string]any{
				"id": id, "userId": who, "updatedAt": stamp, "deletedAt": deleted,
			})
		}
		put("time-a", user, "2026-01-01T00:00:00.371Z", nil)
		put("time-b", user, "2025-12-31T19:00:00.371000000-05:00", nil)
		put("time-c", user, "2026-01-01T05:30:00.371000001+05:30", nil)
		put("time-d", user, nil, nil)
		put("time-e", user, "0001-01-01T00:00:00Z", nil)
		put("foreign", strings.ToUpper(user), at, nil)
		put("deleted", user, at, at)
		all := compareChatPage(t, view, ws, user, domain.AgentSession{}, 5, false)
		// The default placement of nulls in descending order varies by dialect.
		if view.dialect == "postgres" {
			all = all[1:]
		}
		if all[0].ID != "time-c" || all[1].ID != "time-b" || all[2].ID != "time-a" {
			t.Fatal("fractional seconds or tie order changed")
		}
		tail := compareChatPage(t, view, ws, user, all[1], 2, false)
		if tail[0].ID != "time-a" || tail[1].ID != "time-e" {
			t.Fatal("offset cursor changed the tie boundary")
		}

		// A non-time can occur in legacy data. Keep it in a caller-owned
		// transaction so it never enters the catalog.
		tx, err := f.db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		journalScalePut(t, tx, ws, agentSessionField, "odd", map[string]string{"id": "odd", "userId": user, "updatedAt": "odd"})
		ctx := context.WithValue(t.Context(), workspaceReadKey{}, workspaceRead{database: f.db, workspace: ws, reader: tx})
		ctx = context.WithValue(ctx, issueRecordSQLSnapshotKey{}, issueReadBinding{reader: tx, workspace: ws})
		_, oldErr := oldChatHistoryTx(ctx, view, tx, ws, user, &domain.AgentSession{})
		err = view.ReadAgentHistory(ctx, ws, user, &domain.AgentSession{}, func([]domain.AgentSession, bool, func()) {
			t.Fatal("unexpected page with invalid time")
		})
		var parse *time.ParseError
		if !errors.As(oldErr, &parse) || err == nil || err.Error() != oldErr.Error() || view.MetadataWorkUsedForTesting() != 0 {
			t.Fatalf("odd time: old %v, new %v", oldErr, err)
		}
	})
	t.Run("many-owners", func(t *testing.T) {
		f := journalScaleDatabase(t)
		view := scaleIssueAuthorizationView(t, f, false)
		ws, owner := f.data.Workspace.URLKey, f.data.Viewer.ID
		session := chatHistoryFixture(owner, 9000, 12)
		insertChatHistory(t, f, 9000, session)
		items := compareChatPage(t, view, ws, owner, domain.AgentSession{}, 12, false)
		for i, item := range items {
			if item.ID != session(i*750).ID || item.UserID != owner {
				t.Fatalf("unexpected chat at rank %d", i)
			}
		}
		compareChatPage(t, view, ws, owner, items[5], 6, false)
	})
}

func compareChatPage(t *testing.T, view *SQLiteStore, ws, owner string, after domain.AgentSession, count int, more bool) []domain.AgentSession {
	t.Helper()
	ctx := context.WithValue(t.Context(), metadataPageWorkKey{}, true)
	used := view.MetadataWorkUsedForTesting
	var oldReserved int
	oldCtx := WithSQLStatementObserver(ctx, func(string) { oldReserved = used() })
	want, err := oldChatHistory(oldCtx, view, ws, owner, &after)
	if err != nil {
		t.Fatal(err)
	}
	var starts atomic.Int64
	ctx = WithSQLTransactionCountForTesting(ctx, &starts)
	var calls, reserved int
	ctx = WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		calls++
		if calls == 1 && view.dialect == "sqlite" && q != chatHistoryKeyBaseline(view, after) {
			t.Error("SQLite key query changed")
		}
		if calls == 1 && view.dialect != "sqlite" {
			if view.dialect == "postgres" && strings.Count(q, "flow_utf8(data)::jsonb") != 1 {
				t.Error("expected one PostgreSQL session decode")
			}
			for _, field := range []string{"userId", "deletedAt", "updatedAt"} {
				if n := strings.Count(q, field+"'"); n != 1 {
					t.Errorf("key search reads %s %d times, want once", field, n)
				}
			}
		}
		if calls == 2 {
			reserved = used()
			key := "record_key"
			if view.dialect == "sqlite" {
				key = "rowid"
				if !strings.Contains(q, "NOT INDEXED") {
					t.Error("expected SQLite integer primary key lookup")
				}
			}
			if !strings.Contains(q, key+" IN ("+placeholders(count)+")") || strings.Contains(q, "updatedAt") || len(args) != count+2 {
				t.Errorf("payload query must select only the %d admitted keys without another timestamp search", count)
			}
		}
	})
	var got []domain.AgentSession
	err = view.ReadAgentHistory(ctx, ws, owner, &after, func(items []domain.AgentSession, hasMore bool, release func()) {
		if len(items) != count || hasMore != more || want.more != hasMore || !bytes.Equal(mustMarshal(t, want.items), mustMarshal(t, items)) {
			t.Fatalf("page differs: got %d/%t, old %d/%t, want %d/%t", len(items), hasMore, len(want.items), want.more, count, more)
		}
		if reserved != oldReserved || used() != reserved || count > 0 && reserved < 64<<10+count*4096 {
			t.Fatalf("work before payload %d, old %d, callback %d", reserved, oldReserved, used())
		}
		got = items
		release()
		if used() != 0 {
			t.Fatalf("callback retained %d bytes", used())
		}
	})
	if err != nil || got == nil || starts.Load() != 1 || calls != 1+min(count, 1) || used() != 0 {
		t.Fatalf("read: %v, transactions %d, statements %d, retained %d", err, starts.Load(), calls, used())
	}
	return got
}

func TestChatHistoryPageBudget(t *testing.T) {
	f := journalScaleDatabase(t)
	view := scaleIssueAuthorizationView(t, f, false)
	ws, owner := f.data.Workspace.URLKey, f.data.Viewer.ID
	session := func(i int) domain.AgentSession {
		return domain.AgentSession{ID: fmt.Sprint(i), UserID: owner, UpdatedAt: time.Unix(1, 0).UTC(),
			Messages: []domain.AgentMessage{{Content: "short"}}}
	}
	insertChatHistory(t, f, 3, session)
	rowCost := 4096 + 8*len(mustMarshal(t, session(2)))
	restore := view.SetMetadataWorkLimitForTesting(64<<10 + 2*rowCost)
	page := compareChatPage(t, view, ws, owner, domain.AgentSession{}, 2, true)
	compareChatPage(t, view, ws, owner, page[1], 1, false)
	restore()

	defer view.SetMetadataWorkLimitForTesting(64<<10 + rowCost)()
	ctx := context.WithValue(t.Context(), metadataPageWorkKey{}, true)
	// Leave the window room for one row but hold one byte of its allowance.
	_, release, err := view.tryAdmitAdditionalMetadataWork(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for _, old := range []bool{true, false} {
		calls := 0
		read := WithSQLStatementObserver(ctx, func(string) { calls++ })
		if old {
			_, err = oldChatHistory(read, view, ws, owner, &domain.AgentSession{})
		} else {
			err = view.ReadAgentHistory(read, ws, owner, &domain.AgentSession{}, func([]domain.AgentSession, bool, func()) {
				t.Fatal("callback after refusal")
			})
		}
		if !errors.Is(err, ErrMetadataWorkBudget) || calls != 1 || view.MetadataWorkUsedForTesting() != 1 {
			t.Fatalf("old=%t: error %v, statements %d, held %d", old, err, calls, view.MetadataWorkUsedForTesting())
		}
	}
}

func TestChatHistoryPageSnapshot(t *testing.T) {
	f := journalScaleDatabase(t)
	view := scaleIssueAuthorizationView(t, f, false)
	ws, owner := f.data.Workspace.URLKey, f.data.Viewer.ID
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := tx.Rollback(); err != nil {
			t.Errorf("reader ended caller's transaction: %v", err)
		}
	}()
	// Only the caller's transaction sees these rows. Their physical keys
	// determine the tie order even when the IDs inside the JSON agree.
	for _, key := range []string{"chat-a", "chat-b"} {
		journalScalePut(t, tx, ws, agentSessionField, key, domain.AgentSession{
			ID: "same", UserID: owner, Title: key, UpdatedAt: time.Unix(1, 0).UTC(),
		})
	}
	ctx := context.WithValue(t.Context(), workspaceReadKey{}, workspaceRead{database: f.db, workspace: ws, reader: tx})
	ctx = context.WithValue(ctx, issueRecordSQLSnapshotKey{}, issueReadBinding{reader: tx, workspace: ws})
	var calls int
	ctx = WithSQLStatementObserver(ctx, func(string) { calls++ })
	var called bool
	err = view.ReadAgentHistory(ctx, ws, owner, &domain.AgentSession{}, func(items []domain.AgentSession, more bool, _ func()) {
		called = true
		if more || len(items) != 2 || items[0].Title != "chat-b" || items[1].Title != "chat-a" {
			t.Fatal("wrong snapshot or physical key order")
		}
	})
	if err != nil || !called || calls != 2 || view.MetadataWorkUsedForTesting() != 0 {
		t.Fatalf("snapshot: %v, called %t, statements %d, work %d", err, called, calls, view.MetadataWorkUsedForTesting())
	}
}
