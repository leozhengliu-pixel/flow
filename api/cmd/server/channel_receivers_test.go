package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// A team channel gets status notifications even when it is the only receiver
// of issue events in the workspace.
func TestTeamChannelOnlyReceiver(t *testing.T) {
	t.Setenv("FLOW_CONNECTOR_SECRET_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	f := scaleIssueUpdateSetup(t)
	id := scaleIssueBatchBulk(t, f, 3)[2]
	connection := idgen.New("connection-")
	f.editBaseline = func(data *domain.Bootstrap) {
		data.Loops, data.Webhooks = nil, nil
		data.IntegrationConnections = []domain.IntegrationConnection{{ID: connection, Provider: "slack", Status: "connected", OAuthAuthorized: true}}
		settings := data.TeamSettings[f.public]
		settings.SlackChannelID, settings.SlackNotifications = "open", map[string]bool{slackTeamIssueStatus: true}
		data.TeamSettings[f.public] = settings
	}
	posts := make(chan map[string]string, 4)
	mockChatTransport(t, func(r *http.Request) (*http.Response, error) {
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return nil, err
		}
		posts <- body
		return chatTestResponse(http.StatusOK, `{"ok":true}`), nil
	})
	for _, source := range []string{"installed", "reopened"} {
		t.Run(source, func(t *testing.T) {
			s := f.reset(t, source)
			cleanupTestServer(t, s)
			s.store.SetWebhookSink(func(workspace string, event domain.DomainEvent) { go s.dispatchDomainEvent(workspace, event) })
			defer s.store.SetWebhookSink(nil)
			ws := f.data.Workspace.URLKey
			if err := f.repository.PutIntegrationOAuthTokens(t.Context(), ws, connection, store.IntegrationOAuthTokens{AccessToken: "test"}); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = f.repository.DeleteIntegrationOAuthTokens(context.Background(), ws, connection) }()
			if w := f.patch(s, f.data.Viewer, nil, id, map[string]any{"stateId": "state_todo"}, false); w.Code != http.StatusOK {
				t.Fatalf("patch %d: %.240s", w.Code, w.Body.String())
			}
			select {
			case post := <-posts:
				if post["channel"] != "open" || !strings.Contains(post["text"], "/issue/") {
					t.Fatalf("unexpected post: %v", post)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("the team channel got no status notification")
			}
		})
	}
}

func TestTeamChannelAdmittedPatch(t *testing.T) {
	p := newIssueUpdatePeers(t)
	const team, id = "edit-team", "channel-issue"
	p.seed(t, team, [2]string{id})
	ctx := workspaceFixtureContext(store.ContextWithActor(t.Context(), p.data.Viewer))
	if err := p.writer.MutateWorkspace(ctx, p.workspace, "test.channel", "", nil, func(data *domain.Bootstrap) error {
		data.Loops, data.Webhooks = nil, nil
		data.IntegrationConnections = []domain.IntegrationConnection{{ID: idgen.New("connection-"), Provider: "slack", Status: "connected", OAuthAuthorized: true}}
		settings := data.TeamSettings[team]
		settings.SlackChannelID, settings.SlackNotifications = "open", map[string]bool{slackTeamIssueStatus: true}
		data.TeamSettings[team] = settings
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var queried, eligible atomic.Bool
	p.installed.SetWebhookSink(func(_ string, event domain.DomainEvent) {
		if event.Type == "issue.updated" && event.AggregateID == id {
			eligible.Store(teamSlackEvent(event))
		}
	})
	defer p.installed.SetWebhookSink(nil)
	w := p.patch(t, p.peer, p.admin, id, `{"stateId":"edit-team-done"}`, func(query string) {
		if strings.Contains(query, "FROM workspace_metadata_records") && calledFrom(".recipientsConfigured") {
			queried.Store(true)
		}
	})
	if w.Code != http.StatusOK || p.refreshes.Load() != 0 || !queried.Load() || !eligible.Load() {
		t.Fatalf("patch %d, refreshes=%d, SQL receivers=%t, channel event=%t", w.Code, p.refreshes.Load(), queried.Load(), eligible.Load())
	}
}
