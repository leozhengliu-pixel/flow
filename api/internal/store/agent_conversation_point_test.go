package store

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestAgentConversationPointDifferential(t *testing.T) {
	repo, _ := scaleOwnedStore(t)
	fixture := repo.Bootstrap()
	owner := fixture.Viewer
	if owner.ID == "" {
		t.Fatal("fixture has no owner")
	}
	if role, status, err := repo.WorkspaceRole(t.Context(), fixture.Workspace.ID, owner.ID); err != nil || role != "owner" || status != "active" {
		t.Fatalf("conversation fixture owner: role=%q status=%q err=%v", role, status, err)
	}
	const id = "agent_session_point_differential"
	at := time.Date(2026, 3, 21, 12, 0, 0, 0, time.UTC)
	ctx := ContextWithActor(t.Context(), owner)
	type observation struct {
		Sessions, Activities scaleIssuePhysicalField
		Installed            string
		Journal              []CommittedChange
		Events               []any
		Realtime             []domain.RealtimeEvent
	}
	run := func(point bool) observation {
		t.Helper()
		workspace := idgen.New("agent-write-")
		created, err := repo.CreateWorkspaceWith(ctx, "Conversation differential", workspace, "us", func(data *domain.Bootstrap) error {
			// Exercise the first insert into both persisted collections.
			data.AgentSessions, data.AgentActivities = nil, nil
			data.Webhooks = append(data.Webhooks, domain.Webhook{ID: "agent-hook", Enabled: true, URL: "https://example.test/hook"})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := repo.DeleteWorkspace(context.Background(), workspace); err != nil {
				t.Error(err)
			}
		})
		before := eventIDs(t, repo, workspace)
		var head int64
		if err := repo.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq),0) FROM record_journal WHERE workspace_id=?", created.Workspace.ID).Scan(&head); err != nil {
			t.Fatal(err)
		}
		var got observation
		repo.SetWebhookSink(func(string, domain.DomainEvent) {})
		defer repo.SetWebhookSink(nil)
		repo.SetRealtimeSink(func(key string, event domain.RealtimeEvent) {
			if key == workspace {
				event.ID, event.CreatedAt = "", time.Time{}
				got.Realtime = append(got.Realtime, event)
			}
		})
		defer repo.SetRealtimeSink(nil)
		apply := func(event, ref string, input any, create bool, edit func(*domain.AgentSession) *domain.AgentActivity) {
			t.Helper()
			var err error
			if point {
				err = repo.MutateAgentConversation(ctx, workspace, owner.ID, ref, event, input, create, func(session *domain.AgentSession) (*domain.AgentActivity, error) {
					return edit(session), nil
				})
			} else {
				err = repo.MutateWorkspace(WithColdWork(ctx, "conversation differential"), workspace, event, ref, input, func(data *domain.Bootstrap) error {
					var session *domain.AgentSession
					if create {
						data.AgentSessions = append(data.AgentSessions, domain.AgentSession{ID: ref, UserID: data.Viewer.ID})
						session = &data.AgentSessions[len(data.AgentSessions)-1]
					} else {
						for i := range data.AgentSessions {
							candidate := &data.AgentSessions[i]
							if candidate.UserID == data.Viewer.ID && (candidate.ID == ref || candidate.SlugID == ref) && candidate.DeletedAt == nil {
								session = candidate
								break
							}
						}
					}
					if session == nil {
						return ErrAuthForbidden
					}
					if activity := edit(session); activity != nil {
						data.AgentActivities = append(data.AgentActivities, *activity)
					}
					return nil
				})
			}
			if err != nil {
				t.Fatalf("point=%v, %s: %v", point, event, err)
			}
		}
		apply("agent.session_created", id, map[string]string{"message": "Hello"}, true, func(session *domain.AgentSession) *domain.AgentActivity {
			session.SlugID, session.Title = "differential-slug", "Conversation"
			session.CreatedAt, session.UpdatedAt = at, at
			session.Messages = []domain.AgentMessage{{ID: "first", Role: "user", Content: "Hello", CreatedAt: at}}
			return nil
		})
		apply("agent.message_created", "differential-slug", map[string]string{"message": "Continue"}, false, func(session *domain.AgentSession) *domain.AgentActivity {
			session.Messages = append(session.Messages, domain.AgentMessage{ID: "followup", Role: "user", Content: "Continue", CreatedAt: at.Add(time.Minute)})
			session.UpdatedAt = at.Add(time.Minute)
			return &domain.AgentActivity{ID: "input", SessionID: "differential-slug", Type: "message", Body: "Continue", Status: "completed", CreatedAt: session.UpdatedAt, UpdatedAt: session.UpdatedAt}
		})
		apply("agent.message_completed", id, nil, false, func(session *domain.AgentSession) *domain.AgentActivity {
			session.UpdatedAt = at.Add(2 * time.Minute)
			session.Messages = append(session.Messages, domain.AgentMessage{ID: "reply", Role: "assistant", Content: "Finished", CreatedAt: session.UpdatedAt})
			return &domain.AgentActivity{ID: "output", SessionID: id, Type: "response", Body: "Finished", Status: "completed", CreatedAt: session.UpdatedAt, UpdatedAt: session.UpdatedAt}
		})
		got.Sessions = scaleIssuePhysical(t, repo, workspace, "agentSessions")
		got.Activities = scaleIssuePhysical(t, repo, workspace, "agentActivities")
		got.Events = newEvents(t, repo, workspace, before)
		installed, found, err := repo.BeginInstalledMetadataRead(ctx, workspace)
		if err != nil || !found {
			t.Fatalf("installed workspace: found=%v, %v", found, err)
		}
		defer installed.Close()
		var wire strings.Builder
		if err := installed.StreamFieldJSON(ctx, "agentSessions", &wire); err != nil {
			t.Fatal(err)
		}
		got.Installed = wire.String()
		rows, err := repo.db.QueryContext(ctx, "SELECT payload FROM record_journal WHERE workspace_id=? AND seq>? ORDER BY seq", created.Workspace.ID, head)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var raw []byte
			if err := rows.Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var change CommittedChange
			if err := json.Unmarshal(raw, &change); err != nil {
				t.Fatal(err)
			}
			change.TxID = ""
			got.Journal = append(got.Journal, change)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if len(got.Journal) != 3 || len(got.Events) != 3 || len(got.Realtime) != 3 {
			t.Fatalf("point=%v committed %d journal entries, %d domain events and %d realtime events", point, len(got.Journal), len(got.Events), len(got.Realtime))
		}
		return got
	}
	legacy, point := run(false), run(true)
	if !reflect.DeepEqual(legacy, point) {
		t.Errorf("conversation persistence changed\nlegacy: %+v\npoint: %+v", discussionWriterJSON(t, legacy), discussionWriterJSON(t, point))
	}
}
