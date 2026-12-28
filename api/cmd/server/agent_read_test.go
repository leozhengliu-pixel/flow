package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	appconfig "flow/api/internal/config"
	"flow/api/internal/domain"

	"flow/api/internal/store"
)

func TestAgentSessionReadState(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": "Agent reply"}}}})
	}))
	defer provider.Close()
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	handler := newHandler(&server{store: repository, uploadPath: t.TempDir(), authDisabled: true, agent: appconfig.AgentConfig{Enabled: true, BaseURL: provider.URL, Model: "flow-test"}, agentClient: provider.Client()})
	bootstrap := requestJSON[domain.Bootstrap](t, handler, http.MethodGet, "/api/bootstrap", nil, http.StatusOK)
	workspace := bootstrap.Workspace.URLKey

	session := requestJSON[domain.AgentSession](t, handler, http.MethodPost, "/api/agent/sessions", map[string]any{"message": "Summarize this", "location": "page"}, http.StatusCreated)
	if session.LastReadAt == nil {
		t.Fatalf("a new chat starts read by its author: %#v", session)
	}

	// A reply that lands after the owner last looked makes the chat unread.
	later := session.LastReadAt.Add(time.Minute)
	setUpdated := func(id string, at time.Time) {
		t.Helper()
		if err := repository.MutateWorkspace(workspaceFixtureContext(context.Background()), workspace, "agent.message_completed", id, nil, func(data *domain.Bootstrap) error {
			for index := range data.AgentSessions {
				if data.AgentSessions[index].ID == id {
					data.AgentSessions[index].UpdatedAt = at
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	setUpdated(session.ID, later)
	session = requestJSON[domain.AgentSession](t, handler, http.MethodGet, "/api/agent/sessions/"+session.ID, nil, http.StatusOK)
	if agentSessionRead(session) {
		t.Fatalf("a later reply must make the chat unread: lastReadAt %v updatedAt %v", session.LastReadAt, session.UpdatedAt)
	}

	// Starring it does not count as reading it.
	session = requestJSON[domain.AgentSession](t, handler, http.MethodPatch, "/api/agent/sessions/"+session.ID, map[string]any{"favorite": true}, http.StatusOK)
	if agentSessionRead(session) {
		t.Fatalf("an owner edit must keep an unread chat unread: %#v", session)
	}

	updatedAt := session.UpdatedAt
	session = requestJSON[domain.AgentSession](t, handler, http.MethodPost, "/api/agent/sessions/"+session.ID+"/read", nil, http.StatusOK)
	if !agentSessionRead(session) || !session.UpdatedAt.Equal(updatedAt) {
		t.Fatalf("marking read must cover the latest change without reordering history: %#v", session)
	}

	// The owner's own edits keep a read chat read.
	session = requestJSON[domain.AgentSession](t, handler, http.MethodPatch, "/api/agent/sessions/"+session.ID, map[string]any{"favorite": false}, http.StatusOK)
	if !agentSessionRead(session) {
		t.Fatalf("an owner edit must not make a read chat unread: %#v", session)
	}
	listed := requestJSON[[]domain.AgentSession](t, handler, http.MethodGet, "/api/agent/sessions", nil, http.StatusOK)
	if len(listed) != 1 || listed[0].LastReadAt == nil || !agentSessionRead(listed[0]) {
		t.Fatalf("read state must persist: %#v", listed)
	}

	// Another person's chat can't be marked read (or even found).
	foreignID := "agent_session_foreign"
	foreignUpdated := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	if err := repository.MutateWorkspace(workspaceFixtureContext(context.Background()), workspace, "agent.session_created", foreignID, nil, func(data *domain.Bootstrap) error {
		data.AgentSessions = append(data.AgentSessions, domain.AgentSession{ID: foreignID, SlugID: "foreign", UserID: "someone-else", Title: "Private", Location: "page", IssueIDs: []string{}, SkillIDs: []string{}, Messages: []domain.AgentMessage{}, CreatedAt: foreignUpdated, UpdatedAt: foreignUpdated})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	requestJSON[any](t, handler, http.MethodPost, "/api/agent/sessions/"+foreignID+"/read", nil, http.StatusNotFound)
	metadata, ok := repository.WorkspaceMetadata(workspace)
	if !ok {
		t.Fatal("workspace metadata missing")
	}
	for _, item := range metadata.AgentSessions {
		if item.ID == foreignID && item.LastReadAt != nil {
			t.Fatalf("another user's chat must stay untouched: %#v", item)
		}
	}
}

func TestAgentSessionsWithoutReadStampCountAsRead(t *testing.T) {
	at := time.Now().UTC()
	if !agentSessionRead(domain.AgentSession{UpdatedAt: at}) {
		t.Fatal("chats from before read tracking must not all light up as unread")
	}
	earlier := at.Add(-time.Second)
	if agentSessionRead(domain.AgentSession{UpdatedAt: at, LastReadAt: &earlier}) {
		t.Fatal("a change after the read stamp is unread")
	}
}

func TestAgentHistoryPages(t *testing.T) {
	config := metadataPrepareDatabase(t)
	config.FixtureProfile, config.FixturePassword = "test", "test-password"
	repo := openScaleServerTestStore(t, config)
	data := repo.Bootstrap()
	handler := newTestHandler(t, &server{store: repo, authDisabled: true, uploadPath: t.TempDir()})
	db := openOutageVerificationDB(t, config)
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	id := func(i int) string { return fmt.Sprintf("session_%05d", i) }
	const n = 8919
	var want []domain.AgentSession
	seed := func(lo, hi int) {
		t.Helper()
		tx, err := db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		values := "(?, 'agentSessions', ?, ?, ?)"
		if config.Driver == "postgres" {
			values = "($1, 'agentSessions', $2, $3, $4)"
		}
		stmt, err := tx.PrepareContext(t.Context(), "INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES "+values)
		if err != nil {
			t.Fatal(err)
		}
		defer stmt.Close()
		for i := lo; i <= hi; i++ {
			session := domain.AgentSession{ID: id(i), SlugID: id(i), UserID: data.Viewer.ID, UpdatedAt: at.Add(time.Duration(i/100) * time.Nanosecond), Messages: []domain.AgentMessage{{Role: "user", Content: strings.Repeat("x", 4096)}}}
			if i == n {
				session.Messages[0].Content = strings.Repeat("x", 32<<10)
				session.Feedback = []domain.AgentFeedback{{Comment: "private note"}}
			}
			if i == n-1 {
				session.Messages = append(session.Messages, domain.AgentMessage{ID: "reply", Role: "assistant", Content: "Partial", Outcome: &domain.AgentReplyOutcome{Status: "interrupted"}})
			}
			if i == n+1 {
				session.UserID = "someone-else"
			}
			if i == n+2 {
				session.DeletedAt = &at
			}
			if i <= 60 {
				want = append(want, session)
			}
			raw, err := json.Marshal(session)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := stmt.ExecContext(t.Context(), data.Workspace.URLKey, session.ID, i, raw); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	const path = "/api/agent/sessions"
	seed(1, 60)
	legacy := requestJSON[[]domain.AgentSession](t, handler, http.MethodGet, path, nil, 200)
	if !reflect.DeepEqual(legacy, want) {
		t.Fatalf("legacy history differs in content or order, got %d chats", len(legacy))
	}
	seed(61, n+2)
	defer repo.SetMetadataWorkLimitForTesting(64 << 20)()
	type page struct {
		Items      []domain.AgentSession
		NextCursor string
	}
	cursor := ""
	for i := 0; i < 2; i++ {
		got := requestJSON[page](t, handler, http.MethodGet, path+"?cursor="+cursor, nil, 200)
		if len(got.Items) != 200 || got.NextCursor == "" {
			t.Fatal("incomplete page", i)
		}
		for j, s := range got.Items {
			index := n - 200*i - j
			if s.ID != id(index) || s.MessagesOmitted != (index == n) || len(s.Feedback) != 0 {
				t.Fatalf("page %d item %d: %s omitted=%t", i, j, s.ID, s.MessagesOmitted)
			}
			switch index {
			case n:
				if len(s.Messages) != 0 {
					t.Fatal("large transcript in history")
				}
			case n - 1:
				if len(s.Messages) != 2 || s.Messages[1].Outcome == nil || s.Messages[1].Outcome.Status != "interrupted" {
					t.Fatal("short interrupted reply lost")
				}
			default:
				if len(s.Messages) != 1 || s.Messages[0].Content != strings.Repeat("x", 4096) {
					t.Fatal("short message lost", s.ID)
				}
			}
		}
		cursor = got.NextCursor
	}
	last := requestJSON[page](t, handler, http.MethodGet, path+"?cursor="+(pageKey{At: at, ID: id(3)}).cursor("updatedAt"), nil, 200)
	if len(last.Items) != 2 || last.Items[1].ID != id(1) || last.NextCursor != "" {
		t.Fatal("last page")
	}
	exact := requestJSON[page](t, handler, http.MethodGet, path+"?cursor="+(pageKey{At: at.Add(2 * time.Nanosecond), ID: id(201)}).cursor("updatedAt"), nil, 200)
	if len(exact.Items) != 200 || exact.NextCursor != "" {
		t.Fatal("full final page should end history")
	}
	const budget = 5 << 20
	defer repo.SetMetadataWorkLimitForTesting(budget)()
	repo.MetadataWorkPeakForTesting()
	first := requestJSON[page](t, handler, http.MethodGet, path+"?cursor=", nil, 200)
	if len(first.Items) == 0 || len(first.Items) >= 200 || first.NextCursor == "" {
		t.Fatal("expected an early page boundary", len(first.Items))
	}
	raw, err := json.Marshal(first)
	used := repo.MetadataWorkPeakForTesting()
	if err != nil || used < 8*len(raw)+4096*len(first.Items) || used > budget {
		t.Fatalf("history charge %d for %d response bytes and %d chats, err=%v", used, len(raw), len(first.Items), err)
	}
	next := requestJSON[page](t, handler, http.MethodGet, path+"?cursor="+first.NextCursor, nil, 200)
	if len(next.Items) == 0 || first.Items[len(first.Items)-1].ID != id(n-len(first.Items)+1) || next.Items[0].ID != id(n-len(first.Items)) {
		t.Fatal("early page boundary lost a chat")
	}
	requestJSON[any](t, handler, http.MethodGet, path+"?cursor=bad", nil, 400)
}
