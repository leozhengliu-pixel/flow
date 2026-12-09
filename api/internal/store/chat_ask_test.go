package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func askCallback(input ChatRequestAskInput, fallback domain.User, clock time.Time) func(*domain.Bootstrap) (string, error) {
	return func(data *domain.Bootstrap) (string, error) {
		if slices.ContainsFunc(data.Asks, func(ask domain.Ask) bool { return ask.ID == input.ID || ask.IssueID == input.IssueID }) {
			return input.ID, ErrNoMutation
		}
		requester := fallback
		if index := slices.IndexFunc(data.Users, func(user domain.User) bool { return user.ID == fallback.ID }); index >= 0 {
			requester = data.Users[index]
		}
		data.Asks = append([]domain.Ask{{
			ID: input.ID, Title: input.Title, Body: input.Body, Source: input.Source, Requester: requester,
			TeamID: input.TeamID, TemplateID: input.TemplateID, Status: "approved", IssueID: input.IssueID,
			Approvals: []domain.AskApproval{}, CreatedAt: clock, UpdatedAt: clock,
		}}, data.Asks...)
		var bot *domain.ActorBot
		if data.Viewer.Via != nil && data.Viewer.ID != "" {
			value := *data.Viewer.Via
			bot = &value
		}
		data.AuditLog = append([]domain.AuditLogEntry{{
			ID: idgen.New("audit_"), Actor: data.Viewer, BotActor: bot, Action: "created",
			ResourceType: "ask", ResourceID: input.ID,
			Metadata: map[string]any{"source": input.Source, "issueId": input.IssueID}, CreatedAt: clock,
		}}, data.AuditLog...)
		return input.ID, nil
	}
}

func chatAskStoredMetadata(t *testing.T, repo *SQLiteStore, workspace string) any {
	t.Helper()
	var root json.RawMessage
	if err := repo.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&root); err != nil {
		t.Fatal(err)
	}
	rows, err := repo.db.QueryContext(t.Context(), `SELECT field,record_key,collection_order,data FROM workspace_metadata_records WHERE workspace_key=? ORDER BY field,collection_order,record_key`, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	records := []any{}
	for rows.Next() {
		var field, key string
		var ordinal int
		var raw json.RawMessage
		if err := rows.Scan(&field, &key, &ordinal, &raw); err != nil {
			t.Fatal(err)
		}
		records = append(records, []any{field, key, ordinal, raw})
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal([]any{root, records})
	if err != nil {
		t.Fatal(err)
	}
	var result any
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestChatAskWarmReload(t *testing.T) {
	clock := time.Date(2026, 11, 16, 2, 3, 4, 0, time.UTC)
	for _, shape := range []string{"nil", "empty", "1001-split", "1001-inline", "large-inline", "existing-id", "existing-issue", "nested-aggregate-collision"} {
		t.Run(shape, func(t *testing.T) {
			for _, mode := range []string{"warm", "reloaded"} {
				t.Run(mode, func(t *testing.T) {
					f := journalScaleDatabase(t)
					workspace, prefix := f.data.Workspace.URLKey, idgen.New("sw197-")
					input := ChatRequestAskInput{
						ID: prefix + "ask", IssueID: prefix + "issue", TeamID: f.data.Teams[0].ID,
						Title: "Exact chat request", Body: "Body <>& \x00 中文", Source: "feishu", TemplateID: prefix + "template",
					}
					actor := f.data.Viewer
					actor.Name = "Fresh authenticated actor"
					actor.Via = &domain.ActorBot{ID: prefix + "bot", Name: "Chat request actor"}
					collision := domain.CustomEmoji{ID: input.ID, Name: "Earlier aggregate family", CreatedAt: clock, UpdatedAt: clock}
					metadataEdit(t, f.SQLiteStore, workspace, "scale_p21.sw197_seed", "", func(data *domain.Bootstrap) error {
						for index := range data.Users {
							if data.Users[index].ID == actor.ID {
								data.Users[index].Name = "Stale first stored actor"
								break
							}
						}
						switch shape {
						case "nil":
							data.Asks = nil
						case "empty":
							data.Asks = []domain.Ask{}
						case "1001-split", "1001-inline", "large-inline":
							data.Asks = make([]domain.Ask, 1001)
							for index := range data.Asks {
								data.Asks[index] = domain.Ask{ID: fmt.Sprintf("%solder-%04d", prefix, index), Title: "Retained title", Body: "Retained body", CreatedAt: clock}
							}
							if shape != "1001-split" {
								data.Asks[0].ID = ""
								data.Asks[1].ID = strings.Repeat("long", 60)
								data.Asks[2].ID = data.Asks[3].ID
							}
							if shape == "large-inline" {
								data.Asks[500].Body = strings.Repeat("legal existing Ask body ", 240<<10)
							}
						case "existing-id":
							data.Asks = []domain.Ask{{ID: input.ID, IssueID: "other-issue", Title: "Unchanged existing Ask", CreatedAt: clock}}
						case "existing-issue":
							data.Asks = []domain.Ask{{ID: "different-ask", IssueID: input.IssueID, Title: "Keep the existing Ask ID", CreatedAt: clock}}
						case "nested-aggregate-collision":
							data.Asks = []domain.Ask{}
							data.CustomEmojis = append([]domain.CustomEmoji{collision}, data.CustomEmojis...)
						}
						return nil
					})
					source := scaleIssuePersistenceView(t, f, true, mode == "reloaded")
					noMutation := shape == "existing-id" || shape == "existing-issue"
					var before any
					if noMutation {
						before = chatAskStoredMetadata(t, f.SQLiteStore, workspace)
					}
					var retained []json.RawMessage
					if err := json.Unmarshal(inlineWriterField(t, f.SQLiteStore, workspace, "asks"), &retained); err != nil {
						t.Fatal(err)
					}
					var webhooks []domain.DomainEvent
					var realtime []domain.RealtimeEvent
					source.SetWebhookSink(func(_ string, event domain.DomainEvent) { webhooks = append(webhooks, event) })
					source.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) { realtime = append(realtime, event) })
					defer source.SetWebhookSink(nil)
					defer source.SetRealtimeSink(nil)
					ctx := ContextWithActor(t.Context(), actor)
					var statements int
					ctx = WithSQLStatementObserver(ctx, func(string) { statements++ })
					priorEvents := eventIDs(t, source, workspace)
					if err := source.CreateChatRequestAsk(ctx, workspace, input, askCallback(input, actor, clock)); err != nil {
						t.Fatal("Ask callback refused", err)
					}
					if source.MetadataWorkUsedForTesting() != 0 || source.WorkspaceMetadataDecodes() != 0 {
						t.Fatal("Ask mutation leaked work or hydrated full metadata", source.MetadataWorkUsedForTesting(), source.WorkspaceMetadataDecodes())
					}
					want := domain.Ask{
						ID: input.ID, Title: input.Title, Body: input.Body, Source: input.Source, Requester: actor,
						TeamID: input.TeamID, TemplateID: input.TemplateID, Status: "approved", IssueID: input.IssueID,
						Approvals: []domain.AskApproval{}, CreatedAt: clock, UpdatedAt: clock,
					}
					if !noMutation {
						image, err := source.retainMetadataLogicalSource(t.Context(), workspace)
						if err != nil {
							t.Fatal(err)
						}
						var first domain.Ask
						index, _, _ := metadataLogicalField("asks")
						err = image.fields[index].Children(t.Context(), func(_ reflect.Value, node metadataLogicalNode) error {
							value, err := node.Value(t.Context(), 1<<20)
							if err != nil {
								return err
							}
							first = value.Interface().(domain.Ask)
							return ErrMetadataIterationDone
						})
						image.Release()
						if !errors.Is(err, ErrMetadataIterationDone) {
							t.Fatal("Ask was not installed", err)
						}
						if diff := firstDiff(discussionWriterJSON(t, want), discussionWriterJSON(t, first), "installed Ask"); diff != "" {
							t.Fatal(diff)
						}
						var persisted []json.RawMessage
						if err := json.Unmarshal(inlineWriterField(t, f.SQLiteStore, workspace, "asks"), &persisted); err != nil {
							t.Fatal(err)
						}
						if len(persisted) != len(retained)+1 {
							t.Fatalf("Ask count = %d, want %d", len(persisted), len(retained)+1)
						}
						canonical := want
						canonical.Body = "Body <>&  中文"
						if diff := firstDiff(discussionWriterJSON(t, canonical), discussionWriterJSON(t, persisted[0]), "persisted Ask"); diff != "" {
							t.Fatal(diff)
						}
						if !slices.EqualFunc(retained, persisted[1:], func(before, after json.RawMessage) bool {
							return reflect.DeepEqual(discussionWriterJSON(t, before), discussionWriterJSON(t, after))
						}) {
							t.Fatal("Ask write changed retained rows or their order")
						}
					}
					audits, err := f.ListAuditEntries(t.Context(), f.data.Workspace.ID, AuditQuery{ResourceID: input.ID})
					if err != nil {
						t.Fatal(err)
					}
					chain, err := f.VerifyAuditChain(t.Context(), f.data.Workspace.ID)
					if err != nil || !chain.Valid {
						t.Fatal("Ask audit chain invalid", err, chain)
					}
					events := newEvents(t, source, workspace, priorEvents)
					if noMutation {
						if len(audits) != 0 || len(events) != 0 || len(webhooks) != 0 || len(realtime) != 0 ||
							!reflect.DeepEqual(before, chatAskStoredMetadata(t, f.SQLiteStore, workspace)) {
							t.Fatal("existing Ask changed persisted metadata or emitted an event")
						}
						return
					}
					if len(audits) != 1 || len(events) != 1 || len(webhooks) != 1 || len(realtime) != 1 ||
						audits[0].Action != "created" || audits[0].Actor.ID != actor.ID || !reflect.DeepEqual(audits[0].BotActor, actor.Via) {
						t.Fatal("Ask lost audit attribution or event publication", len(audits), len(events), len(webhooks), len(realtime))
					}
					payload := map[string]string{"source": input.Source, "issueId": input.IssueID}
					if diff := firstDiff(discussionWriterJSON(t, []any{"ask.created", input.ID, payload, nil}), discussionWriterJSON(t, events[0]), "event"); diff != "" {
						t.Fatal(diff)
					}
					if webhooks[0].Type != "ask.created" || webhooks[0].AggregateID != input.ID || webhooks[0].ActorID != actor.ID ||
						realtime[0].ID != webhooks[0].ID || realtime[0].Type != webhooks[0].Type || realtime[0].ActorID != actor.ID {
						t.Fatal("Ask event identity changed between publication sinks")
					}
					if seq, err := source.RecordJournalEventSeq(t.Context(), webhooks[0].ID); err != nil || seq == "" {
						t.Fatal("Ask event has no journal cursor", err)
					}
					var live struct{ Entity json.RawMessage }
					if err := json.Unmarshal(realtime[0].Payload, &live); err != nil {
						t.Fatal(err)
					}
					if shape == "nested-aggregate-collision" {
						if diff := firstDiff(discussionWriterJSON(t, collision), discussionWriterJSON(t, live.Entity), "earlier aggregate"); diff != "" {
							t.Fatal(diff)
						}
					} else if diff := firstDiff(discussionWriterJSON(t, want), discussionWriterJSON(t, live.Entity), "published Ask"); diff != "" {
						t.Fatal(diff)
					}
					t.Logf("Ask shape=%s mode=%s SQL=%d", shape, mode, statements)
				})
			}
		})
	}
}

func TestChatAskCancellationAndBudget(t *testing.T) {
	f := journalScaleDatabase(t)
	view, err := f.BoundedMetadataViewForWorkspacesForTesting(t.Context(), f.data.Workspace.URLKey)
	if err != nil {
		t.Fatal(err)
	}
	defer view.releaseMetadataLogicalSources()
	input := ChatRequestAskInput{ID: idgen.New("sw197-ask-"), IssueID: idgen.New("sw197-issue-"), Source: "lark"}
	before := chatAskStoredMetadata(t, f.SQLiteStore, f.data.Workspace.URLKey)
	callback := askCallback(input, f.data.Viewer, time.Now().UTC())
	cancelled, cancel := context.WithCancel(ContextWithActor(t.Context(), f.data.Viewer))
	cancel()
	if err := view.CreateChatRequestAsk(cancelled, f.data.Workspace.URLKey, input, callback); !errors.Is(err, context.Canceled) {
		t.Fatal("Ask ignored cancellation", err)
	}
	_, release, err := view.tryAdmitAdditionalMetadataWork(t.Context(), metadataWorkBytes())
	if err != nil {
		t.Fatal(err)
	}
	err = view.CreateChatRequestAsk(ContextWithActor(t.Context(), f.data.Viewer), f.data.Workspace.URLKey, input, callback)
	release()
	if !errors.Is(err, ErrMetadataWorkBudget) || view.MetadataWorkUsedForTesting() != 0 {
		t.Fatal("Ask budget refusal leaked work", err, view.MetadataWorkUsedForTesting())
	}
	if !reflect.DeepEqual(before, chatAskStoredMetadata(t, f.SQLiteStore, f.data.Workspace.URLKey)) {
		t.Fatal("refused Ask changed persistent metadata")
	}
	sentinel := errors.New("rolled back Ask callback")
	err = view.CreateChatRequestAsk(ContextWithActor(t.Context(), f.data.Viewer), f.data.Workspace.URLKey, input, func(data *domain.Bootstrap) (string, error) {
		_, _ = callback(data)
		return "", sentinel
	})
	if !errors.Is(err, sentinel) || view.MetadataWorkUsedForTesting() != 0 ||
		!reflect.DeepEqual(before, chatAskStoredMetadata(t, f.SQLiteStore, f.data.Workspace.URLKey)) {
		t.Fatal("failed callback escaped rollback or leaked", err, view.MetadataWorkUsedForTesting())
	}
	t.Run("cancel-during-persistence", func(t *testing.T) {
		ctx, cancel := context.WithCancel(ContextWithActor(t.Context(), f.data.Viewer))
		defer cancel()
		writes := 0
		ctx = WithSQLStatementObserver(ctx, func(query string) {
			if strings.HasPrefix(query, "INSERT INTO workspace_metadata_records") {
				writes++
				cancel()
			}
		})
		err := view.CreateChatRequestAsk(ctx, f.data.Workspace.URLKey, input, callback)
		if !errors.Is(err, context.Canceled) || writes == 0 || view.MetadataWorkUsedForTesting() != 0 ||
			!reflect.DeepEqual(before, chatAskStoredMetadata(t, f.SQLiteStore, f.data.Workspace.URLKey)) {
			t.Fatal("cancellation during metadata persistence escaped rollback", err, writes, view.MetadataWorkUsedForTesting())
		}
	})
	t.Run("same-replica-retry", func(t *testing.T) {
		var workers sync.WaitGroup
		for range 4 {
			workers.Go(func() {
				if err := view.CreateChatRequestAsk(ContextWithActor(t.Context(), f.data.Viewer), f.data.Workspace.URLKey, input, callback); err != nil {
					t.Error(err)
				}
			})
		}
		workers.Wait()
		if view.MetadataWorkUsedForTesting() != 0 {
			t.Fatal("concurrent retries retained work", view.MetadataWorkUsedForTesting())
		}
		events, err := f.Events(t.Context(), input.ID)
		if err != nil || len(events) != 1 {
			t.Fatal("concurrent same-replica retries duplicated creation", err, len(events))
		}
		audits, err := f.ListAuditEntries(t.Context(), f.data.Workspace.ID, AuditQuery{ResourceID: input.ID})
		if err != nil || len(audits) != 1 {
			t.Fatal("concurrent same-replica retries duplicated audit", err, len(audits))
		}
	})
}
