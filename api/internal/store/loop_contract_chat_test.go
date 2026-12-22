package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// The chat application commits independently of the display metadata. An
// installed stamp can still be current when another replica has changed the
// chat predicate. The old facade starts each write with a fresh chat cache.
func TestLoopContractPeerChatPreviousValues(t *testing.T) {
	for _, tc := range []struct {
		name      string
		connected bool
	}{{"connect", true}, {"disconnect", false}} {
		t.Run(tc.name, func(t *testing.T) {
			peer := journalScaleDatabase(t)
			workspace := peer.data.Workspace.URLKey
			ctx := WithColdWork(t.Context(), "loop-output-contract")
			const facadeID, directID, queuedID = "loop_facade", "loop_direct", "loop_queued"
			err := peer.MutateWorkspace(ctx, workspace, "loop.created", facadeID, nil, func(data *domain.Bootstrap) error {
				data.Webhooks, data.IntegrationConnections = nil, nil
				data.Loops = nil
				for _, id := range []string{facadeID, directID, queuedID} {
					data.Loops = append(data.Loops, domain.Loop{ID: id, Name: "Chat fallback", OutputContract: &domain.LoopOutputContract{Source: "model", InstructionsHash: "old"}})
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			scaleCompleteWorkspaceCatalog(t, peer, workspace)
			view := coldIncrementalReloadedView(t, peer, workspace)
			id := idgen.New("contract-chat-")
			chat := domain.ChatIntegrationRecord{WorkspaceKey: workspace, ConnectionID: id, Provider: "feishu", AppID: id, TenantKey: id, Connected: !tc.connected}
			if err := peer.PutChatIntegration(ctx, chat); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := peer.DeleteChatIntegration(context.Background(), workspace, id); err != nil {
					t.Error(err)
				}
			})
			if needed, err := view.boundedLegacyWebhookNeeded(ctx, workspace); err != nil || needed != chat.Connected {
				t.Fatalf("initial predicate=%v want=%v err=%v", needed, chat.Connected, err)
			}
			if cached, ok := view.chatSnapshotFlags.Load(workspace); !ok || cached != chat.Connected {
				t.Fatal("fixture did not reach the authoritative chat fallback")
			}
			chat.Connected = tc.connected
			if err := peer.PutChatIntegration(ctx, chat); err != nil {
				t.Fatal(err)
			}
			stamp, err := readMetadataStamp(ctx, view.db, workspace)
			if err != nil {
				t.Fatal(err)
			}
			if installed, _, ok := view.residentStamp(workspace); !ok || installed != stamp {
				t.Fatal("chat-only edit must not advance the metadata stamp")
			}
			var coordinated bool
			save := func(loopID string, facade bool) []byte {
				t.Helper()
				var events []domain.DomainEvent
				view.SetWebhookSink(func(_ string, event domain.DomainEvent) { events = append(events, event) })
				defer view.SetWebhookSink(nil)
				reads := 0
				run, cancel := context.WithCancel(ctx)
				defer cancel()
				observed := WithSQLStatementObserver(run, func(query string) {
					if !strings.Contains(query, "FROM chat_integrations") {
						return
					}
					reads++
					if loopID == queuedID && !coordinated {
						t.Error("chat sampled before coordination")
					}
					if !facade && view.dialect == "sqlite" && view.db.Stats().InUse != 0 {
						cancel() // avoid waiting for our own transaction
						t.Error("chat lookup holds the only database connection")
					}
				})
				mutate := func(bound context.Context) error {
					return view.MutateWorkspace(bound, workspace, "loop.output_contract", loopID, nil, func(data *domain.Bootstrap) error {
						if len(data.Loops) != 1 || data.Loops[0].ID != loopID || data.Loops[0].OutputContract == nil || data.Loops[0].OutputContract.InstructionsHash != "old" {
							t.Fatal("wrong contract preimage")
						}
						data.Loops[0].OutputContract = &domain.LoopOutputContract{Source: "model", InstructionsHash: "new"}
						return nil
					})
				}
				var err error
				if facade {
					// Borrowing an existing read keeps the legacy facade dispatch
					// even when the standalone background writer is migrated.
					err = view.withColdMetadataRead(observed, func(bound context.Context, _ *SQLiteStore) error { return mutate(bound) })
				} else {
					err = mutate(observed)
				}
				if err != nil || len(events) != 1 || events[0].AggregateID != loopID || events[0].Type != "loop.output_contract" {
					t.Fatalf("facade=%v events=%d err=%v", facade, len(events), err)
				}
				var previous sql.NullString
				if err := view.db.QueryRowContext(ctx, "SELECT previous_values FROM domain_events WHERE workspace_id=? AND id=?", peer.data.Workspace.ID, events[0].ID).Scan(&previous); err != nil {
					t.Fatal(err)
				}
				stored := []byte(previous.String)
				t.Logf("%s chatQueries=%d SQL previous=%d sink previous=%d", loopID, reads, len(stored), len(events[0].PreviousValues))
				if reads != 1 {
					t.Errorf("%s made %d chat queries, want one fresh sample", loopID, reads)
				}
				if !bytes.Equal(stored, events[0].PreviousValues) {
					t.Fatalf("facade=%v SQL and sink previous values differ", facade)
				}
				return stored
			}
			want := save(facadeID, true)
			var diff struct {
				Contract *domain.LoopOutputContract `json:"outputContract"`
			}
			if tc.connected {
				if err := json.Unmarshal(want, &diff); err != nil || diff.Contract == nil || diff.Contract.InstructionsHash != "old" {
					t.Fatalf("legacy facade did not capture the old contract: %v", err)
				}
			} else if len(want) != 0 {
				t.Fatal("legacy facade captured a diff without a recipient")
			}
			if view.dialect == "sqlite" {
				view.db.SetMaxOpenConns(1)
			}
			if got := save(directID, false); !bytes.Equal(got, want) {
				t.Fatalf("peer chat change: standalone previous values %d bytes, legacy facade %d", len(got), len(want))
			}

			// Put the application back in its initial state, then flip it
			// only after the next write has reached the coordination queue.
			chat.Connected = !tc.connected
			if err := peer.PutChatIntegration(ctx, chat); err != nil {
				t.Fatal(err)
			}
			view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error {
				chat.Connected = tc.connected
				if err := peer.PutChatIntegration(ctx, chat); err != nil {
					return err
				}
				coordinated = true
				defer func() { coordinated = false }()
				return apply()
			}))
			if got := save(queuedID, false); !bytes.Equal(got, want) {
				t.Fatalf("queued chat change: standalone previous values %d bytes, legacy facade %d", len(got), len(want))
			}
			if cached, ok := view.chatSnapshotFlags.Load(workspace); !ok || cached != !tc.connected {
				t.Fatal("contract writer changed the shared chat cache")
			}
		})
	}
}

func TestLoopContractMetadataRecipientSkipsChat(t *testing.T) {
	_, view, workspace := coldIncrementalFixture(t) // active webhooks
	view.SetWebhookSink(func(string, domain.DomainEvent) {})
	ctx := WithSQLStatementObserver(WithColdWork(t.Context(), "loop-output-contract"), func(query string) {
		if strings.Contains(query, "FROM chat_integrations") {
			t.Error("already matched an installed webhook")
		}
	})
	calls := 0
	err := view.MutateWorkspace(ctx, workspace, "loop.output_contract", "ci-loop-0", nil, func(*domain.Bootstrap) error {
		calls++
		return ErrNoMutation
	})
	if err != nil || calls != 1 {
		t.Fatalf("callbacks=%d err=%v", calls, err)
	}
}
