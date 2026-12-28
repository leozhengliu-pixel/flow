package store

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

type chatCostPage struct {
	items []domain.AgentSession
	more  bool
}

func TestChatHistoryCost(t *testing.T) {
	f, view := historyCostStore(t)
	ws, owner := f.data.Workspace.URLKey, f.data.Viewer.ID
	const sessions = 9000
	long := strings.Repeat("x", 200_000)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	session := func(rank int) domain.AgentSession {
		id := fmt.Sprintf("chat-%05d", sessions-rank)
		// Ties span page boundaries. Rank zero is the newest session.
		at := base.Add(-time.Duration((rank+1)/2) * time.Second)
		content := "A short question"
		if rank%100 == 0 {
			content = long
		}
		return domain.AgentSession{ID: id, SlugID: id, UserID: owner, Title: id, CreatedAt: at, UpdatedAt: at,
			Messages: []domain.AgentMessage{{ID: id, Role: "user", Content: content, CreatedAt: at}}}
	}
	const insert = "INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES "
	const batch = 100
	for start := 0; start < sessions; start += batch {
		var args []any
		for rank := start; rank < start+batch; rank++ {
			item := session(rank)
			raw, err := json.Marshal(item)
			if err != nil {
				t.Fatal(err)
			}
			args = append(args, ws, agentSessionField, item.ID, rank, raw)
		}
		if _, err := f.db.ExecContext(t.Context(), insert+strings.Repeat("(?,?,?,?,?),", batch-1)+"(?,?,?,?,?)", args...); err != nil {
			t.Fatal(err)
		}
	}
	analyzeHistory(t, f, "workspace_metadata_records")
	for _, page := range []int{1, 10, 1 + (sessions-1)/AgentHistoryPageSize} {
		first := (page - 1) * AgentHistoryPageSize
		after := domain.AgentSession{}
		if first > 0 {
			after = session(first - 1)
		}
		read := func(ctx context.Context, old bool) (chatCostPage, error) {
			if old {
				return oldChatHistory(ctx, view, ws, owner, &after)
			}
			var got chatCostPage
			err := view.ReadAgentHistory(ctx, ws, owner, &after, func(items []domain.AgentSession, more bool, _ func()) {
				got = chatCostPage{items, more}
			})
			return got, err
		}
		compareHistoryCost(t, view, fmt.Sprintf("chat/page-%d", page), []string{"sizes", "sessions"}, read, func(old, current chatCostPage) {
			want := min(AgentHistoryPageSize, sessions-first)
			if len(old.items) != want || len(current.items) != want || old.more != current.more || current.more != (first+want < sessions) {
				t.Fatalf("page %d: old %d/%t, new %d/%t", page, len(old.items), old.more, len(current.items), current.more)
			}
			for i, item := range current.items {
				expected := session(first + i)
				if (first+i)%100 == 0 {
					expected.Messages, expected.MessagesOmitted = []domain.AgentMessage{}, true
				}
				if !reflect.DeepEqual(item, expected) {
					t.Fatalf("page %d item %d: unexpected session %q or message projection", page, i, item.ID)
				}
				// The previous page omitted messages even for inline chats.
				item.Messages, item.MessagesOmitted = []domain.AgentMessage{}, true
				if !reflect.DeepEqual(old.items[i], item) {
					t.Fatalf("page %d item %d: summaries differ", page, i)
				}
			}
		})
	}
}

// Paged ReadAgentHistory from f4f6633b4 with the same web page size as
// the current reader. Its caller used the extra session as lookahead.
func oldChatHistory(ctx context.Context, s *SQLiteStore, workspace, ownerID string, after *domain.AgentSession) (chatCostPage, error) {
	work := &ResourceRead{store: s}
	defer work.Close()
	tx, err := s.db.BeginTx(ctx, metadataReadOptions(s.dialect))
	if err != nil {
		return chatCostPage{}, err
	}
	defer tx.Rollback()
	where := ` FROM workspace_metadata_records WHERE workspace_key=? AND field='agentSessions' AND ` +
		s.metadataRecordKeyEquals("COALESCE("+s.jsonText("data", "userId")+",'')", "?") + ` AND ` + s.jsonText("data", "deletedAt") + ` IS NULL`
	args := []any{workspace, ownerID}
	projection, order := "data", " ORDER BY collection_order,record_key"
	if after != nil {
		projection = recordWithoutFieldsSQL(s.dialect, []string{"messages", "feedback"})
		stamp := s.timestampTextKey(s.jsonText("data", "updatedAt"))
		if after.ID != "" {
			where += " AND (" + stamp + ",record_key)<(?,?)"
			args = append(args, formatStoredTime(after.UpdatedAt), after.ID)
		}
		where += " ORDER BY " + stamp + " DESC,record_key DESC LIMIT ?"
		args = append(args, AgentHistoryPageSize+1)
		order = ""
	}
	var size, count int
	sizes := "SELECT " + work.byteLength(projection) + " AS bytes_used" + where
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(SUM(bytes_used),0),COUNT(*) FROM ("+sizes+") page_sizes", args...).Scan(&size, &count); err != nil {
		return chatCostPage{}, err
	}
	if count == 0 {
		if err := tx.Commit(); err != nil {
			return chatCostPage{}, err
		}
		return chatCostPage{}, nil
	}
	if count > metadataWorkBytes()/4096 {
		return chatCostPage{}, ErrMetadataWorkBudget
	}
	if err := reserveAgentRecord(ctx, work, size); err != nil {
		return chatCostPage{}, err
	}
	if err := work.reserve(ctx, uint64(count)*4096); err != nil {
		return chatCostPage{}, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT "+projection+where+order, args...)
	if err != nil {
		return chatCostPage{}, err
	}
	defer rows.Close()
	sessions := make([]domain.AgentSession, 0, count)
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return chatCostPage{}, err
		}
		var session domain.AgentSession
		if err := json.Unmarshal(raw, &session); err != nil {
			return chatCostPage{}, err
		}
		if after != nil {
			session.Messages, session.MessagesOmitted = []domain.AgentMessage{}, true
		}
		if session.UserID == ownerID && session.DeletedAt == nil {
			sessions = append(sessions, session)
		}
	}
	if err := rows.Err(); err != nil {
		return chatCostPage{}, err
	}
	if err := tx.Commit(); err != nil {
		return chatCostPage{}, err
	}
	return chatCostPage{sessions[:min(len(sessions), AgentHistoryPageSize)], len(sessions) > AgentHistoryPageSize}, nil
}
