package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestProjectRecipientFence(t *testing.T) {

	t.Run("peer_enable_chat_and_inline_fallback", func(t *testing.T) {

		// (a) Concurrent webhook enabled and disabled mid-edit must never be missed.
		for _, mode := range []string{"enable", "disable"} {
			t.Run("webhook_"+mode, func(t *testing.T) {
				f, _, ws := coldIncrementalFixture(t)
				const id = "ci-project-05"
				hook := domain.Webhook{ID: "light-recipient", URL: "https://example.test/hook", Enabled: mode == "disable"}
				if err := f.MutateWorkspace(WithColdWork(t.Context(), "recipient fixture"), ws, "webhook.updated", hook.ID, nil, func(data *domain.Bootstrap) error {
					data.Webhooks = []domain.Webhook{hook}
					data.Loops = nil
					data.IntegrationConnections = nil
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				view := coldIncrementalReloadedView(t, f, ws)
				before := documentPointStoredProject(t, f, id)
				var events []domain.DomainEvent
				view.SetWebhookSink(func(_ string, e domain.DomainEvent) { events = append(events, e) })
				callbacks := 0
				err := pointProjectAdd(ContextWithActor(t.Context(), f.data.Viewer), view, ws, id, "light-local", func() error {
					callbacks++
					if callbacks != 1 {
						return nil
					}
					tx := beginFenceTx(t, f.SQLiteStore)
					defer tx.Rollback()
					hook.Enabled = mode == "enable"
					journalScalePut(t, tx, ws, "webhooks", hook.ID, hook)
					return tx.Commit()
				})
				if err != nil || len(events) != 1 || callbacks != 2 {
					t.Fatalf("mode=%s err=%v callbacks=%d events=%d", mode, err, callbacks, len(events))
				}
				var stored []byte
				if err := f.db.QueryRowContext(t.Context(), "SELECT previous_values FROM domain_events WHERE id=?", events[0].ID).Scan(&stored); err != nil {
					t.Fatal(err)
				}
				var want []byte
				if hook.Enabled {
					after := documentPointStoredProject(t, f, id)
					want = aggregatePreviousValues(domain.Bootstrap{Projects: []domain.Project{before}}, domain.Bootstrap{Projects: []domain.Project{after}}, id)
					if len(want) == 0 {
						t.Fatal("expected non-empty preimage")
					}
				}
				if !bytes.Equal(stored, want) || !bytes.Equal(events[0].PreviousValues, want) {
					t.Fatalf("mode=%s previous mismatch: stored=%d sink=%d want=%d", mode, len(stored), len(events[0].PreviousValues), len(want))
				}
			})
		}

		// (b) Inline webhooks in workspace_states.data cannot be proved by the
		// light path and must fall back to readReceiverSource cleanly.
		t.Run("inline_fallback", func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			const id = "ci-project-05"
			ctx := t.Context()
			if err := f.MutateWorkspace(WithColdWork(ctx, "clear hooks"), ws, "webhook.deleted", "clear", nil, func(data *domain.Bootstrap) error {
				data.Webhooks = nil
				data.Loops = nil
				data.IntegrationConnections = nil
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			view := coldIncrementalReloadedView(t, f, ws)
			var events []domain.DomainEvent
			view.SetWebhookSink(func(_ string, e domain.DomainEvent) { events = append(events, e) })
			before := documentPointStoredProject(t, f, id)
			callbacks := 0
			err := pointProjectAdd(ContextWithActor(ctx, f.data.Viewer), view, ws, id, "inline-local", func() error {
				callbacks++
				if callbacks != 1 {
					return nil
				}
				// Simulate an older server writing an enabled webhook inline into workspace_states.data.
				tx := beginFenceTx(t, f.SQLiteStore)
				defer tx.Rollback()
				var raw []byte
				if err := tx.QueryRowContext(ctx, "SELECT data FROM workspace_states WHERE workspace_key=?", ws).Scan(&raw); err != nil {
					return err
				}
				var root map[string]json.RawMessage
				if err := json.Unmarshal(raw, &root); err != nil {
					return err
				}
				inlineHooks, err := json.Marshal([]domain.Webhook{{ID: "inline-wh", URL: "https://example.test/inline", Enabled: true}})
				if err != nil {
					return err
				}
				root["webhooks"] = inlineHooks
				if manifestRaw, ok := root[metadataCollectionsKey]; ok {
					var manifest map[string]string
					if err := json.Unmarshal(manifestRaw, &manifest); err == nil {
						delete(manifest, "webhooks")
						root[metadataCollectionsKey], _ = json.Marshal(manifest)
					}
				}
				updated, err := json.Marshal(root)
				if err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, "UPDATE workspace_states SET data=? WHERE workspace_key=?", updated, ws); err != nil {
					return err
				}
				tx.queueCacheRevision(ws, cacheKindMetadata)
				return tx.Commit()
			})
			if err != nil || len(events) != 1 {
				t.Fatalf("inline fallback failed: err=%v events=%d", err, len(events))
			}
			after := documentPointStoredProject(t, f, id)
			want := aggregatePreviousValues(domain.Bootstrap{Projects: []domain.Project{before}}, domain.Bootstrap{Projects: []domain.Project{after}}, id)
			if !bytes.Equal(events[0].PreviousValues, want) {
				t.Fatalf("inline webhook previous_values mismatch: got=%d want=%d", len(events[0].PreviousValues), len(want))
			}
			// Also directly verify lightRecipientsCheck declines inline webhooks
			// and checkRecipients falls back to readReceiverSource.
			checkTx, err := f.db.BeginTx(ctx, f.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer checkTx.Rollback()
			curStamp, err := readMetadataStamp(ctx, checkTx, ws)
			if err != nil {
				t.Fatal(err)
			}
			staleBase := curStamp
			staleBase.revision--
			owner := &ResourceRead{store: view}
			defer owner.Close()
			attempt := newSmallRecordAttempt(view, checkTx, owner, ws, staleBase, nil)
			if _, proved, err := attempt.lightRecipientsCheck(ctx); err != nil || proved {
				t.Fatalf("lightRecipientsCheck on inline webhooks: proved=%t err=%v, want false/nil", proved, err)
			}
			if err := attempt.checkRecipients(ctx, false); !errors.Is(err, ErrConcurrentWrite) {
				t.Fatalf("checkRecipients fallback on inline webhook err=%v, want ErrConcurrentWrite", err)
			}
		})

		// A receiver row that stays locked costs one retry, never the edit.
		t.Run("receiver_row_held", func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			ctx := t.Context()
			hook := domain.Webhook{ID: "held-recipient", URL: "https://example.test/hook", Enabled: true}
			if err := f.MutateWorkspace(WithColdWork(ctx, "recipient fixture"), ws, "webhook.updated", hook.ID, nil, func(data *domain.Bootstrap) error {
				data.Webhooks, data.Loops, data.IntegrationConnections = []domain.Webhook{hook}, nil, nil
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			view := coldIncrementalReloadedView(t, f, ws)
			var events []domain.DomainEvent
			view.SetWebhookSink(func(_ string, e domain.DomainEvent) { events = append(events, e) })
			want := 1
			if view.dialect != "sqlite" {
				want = 2
				held := beginFenceTx(t, f.SQLiteStore)
				defer held.Rollback()
				var id string
				if err := held.QueryRowContext(ctx, "SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='webhooks' AND record_key=? FOR UPDATE", ws, hook.ID).Scan(&id); err != nil {
					t.Fatal(err)
				}
			}
			callbacks := 0
			err := pointProjectAdd(ContextWithActor(ctx, f.data.Viewer), view, ws, "ci-project-05", "held-local", func() error {
				callbacks++
				tx := beginFenceTx(t, f.SQLiteStore)
				defer tx.Rollback()
				tx.queueCacheRevision(ws, cacheKindMetadata)
				return tx.Commit()
			})
			if err != nil || callbacks != want || len(events) != 1 || len(events[0].PreviousValues) == 0 {
				t.Fatalf("held receiver: err=%v callbacks=%d want=%d events=%d", err, callbacks, want, len(events))
			}
		})

		t.Run("row_budget_released", func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			ctx := t.Context()
			hooks := []domain.Webhook{{ID: "budget-a", URL: "https://example.test/a", Enabled: true}, {ID: "budget-b", URL: "https://example.test/b"}}
			if err := f.MutateWorkspace(WithColdWork(ctx, "recipient fixture"), ws, "webhook.updated", hooks[0].ID, nil, func(data *domain.Bootstrap) error {
				data.Webhooks = hooks
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			view := coldIncrementalReloadedView(t, f, ws)
			tx := beginFenceTx(t, view)
			defer tx.Rollback()
			stamp, err := readMetadataStamp(ctx, tx, ws)
			if err != nil {
				t.Fatal(err)
			}
			owner := &ResourceRead{store: view}
			defer owner.Close()
			needed, proved, err := newSmallRecordAttempt(view, tx, owner, ws, stamp, nil).lightRecipientsCheck(ctx)
			if err != nil || !proved || !needed || len(owner.release) != 0 {
				t.Fatalf("needed=%t proved=%t held reservations=%d err=%v", needed, proved, len(owner.release), err)
			}
		})

		// (c) Separate chat check stays active when metadata recipients are empty.
		t.Run("chat_connected_mid_edit", func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			const id = "ci-project-05"
			ctx := t.Context()
			if err := f.MutateWorkspace(WithColdWork(ctx, "clear hooks"), ws, "webhook.deleted", "clear", nil, func(data *domain.Bootstrap) error {
				data.Webhooks = nil
				data.Loops = nil
				data.IntegrationConnections = nil
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			view := coldIncrementalReloadedView(t, f, ws)
			connID := idgen.New("light-chat-")
			t.Cleanup(func() { _ = f.DeleteChatIntegration(context.Background(), ws, connID) })
			var events []domain.DomainEvent
			view.SetWebhookSink(func(_ string, e domain.DomainEvent) { events = append(events, e) })
			before := documentPointStoredProject(t, f, id)
			callbacks := 0
			err := pointProjectAdd(ContextWithActor(ctx, f.data.Viewer), view, ws, id, "chat-local", func() error {
				callbacks++
				if callbacks != 1 {
					return nil
				}
				// Move metadata revision with an unrelated record AND connect chat.
				tx := beginFenceTx(t, f.SQLiteStore)
				defer tx.Rollback()
				tx.queueCacheRevision(ws, cacheKindMetadata)
				if err := tx.Commit(); err != nil {
					return err
				}
				return f.PutChatIntegration(ctx, domain.ChatIntegrationRecord{
					WorkspaceKey: ws, Provider: "feishu", ConnectionID: connID, AppID: connID, TenantKey: connID, Connected: true,
				})
			})
			if err != nil || len(events) != 1 || callbacks == 0 {
				t.Fatalf("chat mid-edit err=%v callbacks=%d events=%d", err, callbacks, len(events))
			}
			after := documentPointStoredProject(t, f, id)
			want := aggregatePreviousValues(domain.Bootstrap{Projects: []domain.Project{before}}, domain.Bootstrap{Projects: []domain.Project{after}}, id)
			if !bytes.Equal(events[0].PreviousValues, want) {
				t.Fatalf("chat previous_values mismatch: got=%d want=%d", len(events[0].PreviousValues), len(want))
			}
		})
	})
}
