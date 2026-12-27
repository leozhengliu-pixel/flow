package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

type bulkChannelFixture struct {
	scaleIssueUpdateFixture
	service *server
	ids     []string
	posts   chan map[string]string
}

func newBulkChannels(t *testing.T, connected bool, private int, closed bool) bulkChannelFixture {
	t.Helper()
	t.Setenv("FLOW_CONNECTOR_SECRET_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	f := bulkChannelFixture{scaleIssueUpdateFixture: scaleIssueUpdateSetup(t), posts: make(chan map[string]string, 64)}
	f.ids = scaleIssueBatchBulk(t, f.scaleIssueUpdateFixture, 13+private)[2:]
	connection := idgen.New("connection-")
	f.editBaseline = func(data *domain.Bootstrap) {
		data.Loops, data.IntegrationConnections = nil, nil
		if connected {
			data.IntegrationConnections = []domain.IntegrationConnection{{ID: connection, Provider: "slack", Status: "connected", OAuthAuthorized: true}}
		}
		for team, channel := range map[string]string{f.public: "open", f.private: "restricted"} {
			settings := data.TeamSettings[team]
			settings.SlackChannelID = channel
			settings.SlackNotifications = map[string]bool{slackTeamIssueStatus: true, slackTeamIssueClosed: closed}
			data.TeamSettings[team] = settings
		}
		for i, id := range f.ids {
			issue, err := issueByID(data, id)
			if err != nil {
				t.Fatal(err)
			}
			issue.SubscriberIDs = nil
			issue.Identifier = fmt.Sprintf("PUB-%d", i+1)
			if i >= 11 {
				for _, team := range data.Teams {
					if team.ID == f.private {
						issue.Team = team
					}
				}
				issue.Identifier = fmt.Sprintf("PRIVATE-%d", i-10)
			}
		}
	}
	f.service = f.reset(t, "installed")
	cleanupTestServer(t, f.service)
	if connected {
		ws := f.data.Workspace.URLKey
		if err := f.repository.PutIntegrationOAuthTokens(t.Context(), ws, connection, store.IntegrationOAuthTokens{AccessToken: "test"}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.repository.DeleteIntegrationOAuthTokens(context.Background(), ws, connection) })
	}
	mockChatTransport(t, func(r *http.Request) (*http.Response, error) {
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return nil, err
		}
		f.posts <- body
		return chatTestResponse(http.StatusOK, `{"ok":true}`), nil
	})
	return f
}

func (f bulkChannelFixture) sent(t *testing.T) map[string][]string {
	t.Helper()
	waitBulkDispatch(t, f.service)
	got := map[string][]string{}
	for len(f.posts) > 0 {
		post := <-f.posts
		got[post["channel"]] = append(got[post["channel"]], post["text"])
	}
	return got
}

func TestBulkChannelsTen(t *testing.T) {
	f := newBulkChannels(t, true, 0, false)
	ids := append([]string{f.ids[0]}, f.ids[:10]...)
	for range 2 {
		w := f.batch(f.service, f.data.Viewer, nil, ids, map[string]any{"stateId": "state_todo"}, false)
		if w.Code != 200 {
			t.Fatalf("batch %d: %.240s", w.Code, w.Body.String())
		}
	}
	got := f.sent(t)
	if len(got) != 1 || len(got["open"]) != 10 {
		t.Fatalf("expected ten messages, got %v", got)
	}
	texts := strings.Join(got["open"], "\n")
	for i := range 10 {
		if strings.Count(texts, fmt.Sprintf("/issue/PUB-%d|PUB-%d Bulk %s>", i+1, i+1, f.ids[i])) != 1 {
			t.Fatalf("unexpected individual posts: %s", texts)
		}
	}
}

func TestBulkChannelsElevenAndPrivate(t *testing.T) {
	f := newBulkChannels(t, true, 1, false)
	w := f.batch(f.service, f.principals[1].user, nil, f.ids, map[string]any{"stateId": "state_todo"}, false)
	if w.Code != 200 {
		t.Fatalf("batch %d: %.240s", w.Code, w.Body.String())
	}
	got := f.sent(t)
	if len(got) != 2 || len(got["open"]) != 1 || len(got["restricted"]) != 1 {
		t.Fatalf("posts by channel: %v", got)
	}
	open, restricted := got["open"][0], got["restricted"][0]
	if !strings.Contains(open, "11 issues moved to ") || strings.Count(open, "/issue/PUB-") != 3 || strings.Contains(open, "PRIVATE") || !strings.Contains(restricted, "/issue/PRIVATE-1|") || strings.Contains(restricted, "PUB-") {
		t.Fatalf("posts by channel: %v", got)
	}
}

func TestBulkChannelsChineseSummary(t *testing.T) {
	f := newBulkChannels(t, true, 0, true)
	// Six issues each qualify for two notification types.
	ids := f.ids[:6]
	raw, _ := json.Marshal(map[string]any{"issueIds": ids, "update": map[string]string{"stateId": "state_done"}})
	r := httptest.NewRequest(http.MethodPost, "/api/issue-records/batch", bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept-Language", "zh-CN")
	r.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
	r.SetPathValue("workspaceKey", f.data.Workspace.URLKey)
	ctx := context.WithValue(t.Context(), authUserContextKey{}, f.data.Viewer)
	r, closeOutput := beginRequestResourceReads(r.WithContext(store.WithIssueRecordMutations(store.ContextWithActor(ctx, f.data.Viewer), ids...)))
	defer closeOutput()
	w := httptest.NewRecorder()
	f.service.batchUpdate(w, r)
	if w.Code != 200 {
		t.Fatalf("batch %d: %.240s", w.Code, w.Body.String())
	}
	got := f.sent(t)["open"]
	if len(got) != 1 || !strings.Contains(got[0], "6 个事项") || strings.Contains(got[0], "issues") || strings.Count(got[0], "/issue/") != 3 {
		t.Fatalf("Chinese summary: %v", got)
	}
}

func TestBulkChannelsRetryMixed(t *testing.T) {
	f := newBulkChannels(t, true, 0, false)
	ws := f.data.Workspace.URLKey
	e := &routedEvent{workspace: ws, workspaceID: f.data.Workspace.ID, step: 2, event: domain.DomainEvent{ID: idgen.New("evt_"), Type: "issue.updated", AggregateID: "batch"}}
	for i, id := range f.ids {
		issue, err := f.repository.IssueRecord(t.Context(), ws, id)
		if err != nil {
			t.Fatal(err)
		}
		issue.State.Name = fmt.Sprintf("Destination %d", i)
		raw, _ := json.Marshal(issue)
		e.bulk = append(e.bulk, domain.DomainEvent{Snapshot: raw, PreviousValues: json.RawMessage(`{"state":{"id":"before"}}`)})
	}
	ctx, _ := f.repository.WithMetadataReadDemand(t.Context())
	release, err := f.repository.HoldMetadataReadWorkForTesting(f.repository.MetadataWorkReadRoomForTesting())
	if err != nil {
		t.Fatal(err)
	}
	err = f.service.routeEvent(ctx, e, false)
	release()
	if !store.MetadataWorkContended(err) || e.step != 2 || len(f.posts) != 0 {
		t.Fatalf("before retry: step %d err %v", e.step, err)
	}
	for range 2 {
		if err := f.service.routeEvent(t.Context(), e, false); err != nil {
			t.Fatal(err)
		}
	}
	got := f.sent(t)["open"]
	if len(got) != 1 || !strings.Contains(got[0], "11 issues") || strings.Contains(got[0], "Destination") {
		t.Fatalf("mixed changes: %v", got)
	}
}

func TestBulkChannelsFailedCommit(t *testing.T) {
	f := newBulkChannels(t, true, 0, false)
	var failed atomic.Bool
	f.repository.SetWriteCommitForTesting(t, false, nil, func(tx *sql.Tx) error {
		failed.Store(true)
		_ = tx.Rollback()
		return errors.New("test commit refused")
	}, false)
	w := f.batch(f.service, f.data.Viewer, nil, f.ids, map[string]any{"stateId": "state_todo"}, false)
	if !failed.Load() || w.Code == 200 || len(f.sent(t)) != 0 {
		t.Fatalf("commit failure: %d", w.Code)
	}
}

func TestBulkChannelsDisconnected(t *testing.T) {
	f := newBulkChannels(t, false, 0, false)
	var background, extra atomic.Int64
	b := f.service.backgroundWork()
	b.ctx = store.WithSQLStatementObserver(b.ctx, func(string) { background.Add(1) })
	ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
		if (strings.Contains(q, "'integrationConnections'") || strings.Contains(q, "oauthAuthorized")) && !strings.Contains(q, "workspace_cache_revisions") {
			extra.Add(1)
		}
	})
	w := f.batchRequest(ctx, f.service, f.data.Viewer, nil, f.ids, map[string]any{"stateId": "state_todo"}, nil, false)
	if w.Code != 200 || len(f.sent(t)) != 0 || extra.Load() != 0 || background.Load() != 0 {
		t.Fatalf("status=%d extra=%d background=%d", w.Code, extra.Load(), background.Load())
	}
}

func TestBulkChannelsCommittedFlags(t *testing.T) {
	f := newBulkChannels(t, true, 0, false)
	ws := f.data.Workspace.URLKey
	var edited bool
	f.repository.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		if event.Type == "issue.batch_updated" && !edited {
			edited = true
			w := f.patch(f.service, f.data.Viewer, nil, f.ids[0], map[string]any{"stateId": "state_todo", "title": "Later title"}, false)
			if w.Code != 200 {
				t.Errorf("later edit: %d", w.Code)
			}
		}
	})
	w := f.batch(f.service, f.data.Viewer, nil, f.ids[:1], map[string]any{"stateId": "state_done", "title": "Committed title"}, false)
	if w.Code != 200 || !edited {
		t.Fatalf("batch %d, second edit %v", w.Code, edited)
	}
	// Completion messages are off. Only the opted-in status message should be sent.
	got := f.sent(t)["open"]
	if len(got) != 1 || !strings.Contains(got[0], "Committed title> moved to Done") {
		t.Fatalf("expected the committed notification: %v", got)
	}
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.channel_flags", "", nil, func(data *domain.Bootstrap) error {
		data.TeamSettings[f.public].SlackNotifications[slackTeamIssueStatus] = false
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w = f.batch(f.service, f.data.Viewer, nil, f.ids, map[string]any{"stateId": "state_done"}, false)
	if w.Code != 200 || len(f.sent(t)) != 0 {
		t.Fatal("disabled notifications should produce no summary")
	}
}
