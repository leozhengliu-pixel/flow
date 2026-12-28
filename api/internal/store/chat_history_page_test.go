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
	first := compareChatPage(t, view, ws, owner, domain.AgentSession{}, 200, true)
	if first[0].ID != "chat-202" || first[199].ID != "chat-003" || len(first[2].Feedback) != 1 || first[2].Messages[0].Content != "inline" {
		t.Fatal("unexpected tie order or inline chat")
	}
	for _, item := range first[:2] {
		if !item.MessagesOmitted || len(item.Messages) != 0 || item.Feedback != nil {
			t.Fatalf("unexpected transcript or feedback in %s", item.ID)
		}
	}
	// A fresh page must see the change to the previous lookahead.
	moved := session(2)
	moved.UpdatedAt = at.Add(time.Nanosecond)
	if _, err := f.db.ExecContext(t.Context(), "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='agentSessions' AND record_key=?",
		[]byte(mustMarshal(t, moved)), ws, moved.ID); err != nil {
		t.Fatal(err)
	}
	last := compareChatPage(t, view, ws, owner, first[199], 2, false)
	if last[0].ID != "chat-001" || last[1].ID != "chat-000" {
		t.Fatal("unexpected sessions after cursor")
	}
	compareChatPage(t, view, ws, owner, last[1], 0, false)
}

func compareChatPage(t *testing.T, view *SQLiteStore, ws, owner string, after domain.AgentSession, count int, more bool) []domain.AgentSession {
	t.Helper()
	ctx := context.WithValue(t.Context(), metadataPageWorkKey{}, true)
	want, err := oldChatHistory(ctx, view, ws, owner, &after)
	if err != nil {
		t.Fatal(err)
	}
	var starts atomic.Int64
	ctx = WithSQLTransactionCountForTesting(ctx, &starts)
	work := view.metadataResidency.work
	var calls, reserved int
	ctx = WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		calls++
		if calls == 2 {
			reserved = work.used
			if !strings.Contains(q, " IN ("+placeholders(count)+")") || strings.Contains(q, "updatedAt") || len(args) != count+2 {
				t.Errorf("payload query must select only the %d admitted keys without another timestamp search", count)
			}
		}
	})
	var got []domain.AgentSession
	err = view.ReadAgentHistory(ctx, ws, owner, &after, func(items []domain.AgentSession, hasMore bool, release func()) {
		if len(items) != count || hasMore != more || want.more != hasMore || !bytes.Equal(mustMarshal(t, want.items), mustMarshal(t, items)) {
			t.Fatalf("page differs: got %d/%t, old %d/%t, want %d/%t", len(items), hasMore, len(want.items), want.more, count, more)
		}
		if count > 0 && (reserved < 64<<10+count*4096 || work.used != reserved) {
			t.Fatalf("work before payload %d, callback %d", reserved, work.used)
		}
		got = items
		release()
		if work.used != 0 {
			t.Fatalf("callback retained %d bytes", work.used)
		}
	})
	if err != nil || got == nil || starts.Load() != 1 || calls != min(2, count+1) || work.used != 0 {
		t.Fatalf("read: %v, transactions %d, statements %d, retained %d", err, starts.Load(), calls, work.used)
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
		if !errors.Is(err, ErrMetadataWorkBudget) || calls != 1 || view.metadataResidency.work.used != 1 {
			t.Fatalf("old=%t: error %v, statements %d, held %d", old, err, calls, view.metadataResidency.work.used)
		}
	}
}
