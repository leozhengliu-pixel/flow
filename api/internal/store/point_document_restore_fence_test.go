package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// One real peer commit at the last point before the callback returns.
// Failed attempts must leave no durable audit, event or document mutation.
func TestPointDocumentRestoreDuringCallback(t *testing.T) {
	for _, action := range []string{"unrelated", "firstRename", "policy", "recipient", "revoke", "occupied", "replaced", "restored", "bad-output", "rollback"} {
		t.Run(action, func(t *testing.T) {
			peer, view, workspace := pointRestoreFixtureWithKey(t, action != "firstRename")
			actor := peer.data.Viewer
			ctx := t.Context()
			before, err := readMetadataStamp(ctx, peer.db, workspace)
			if err != nil {
				t.Fatal(err)
			}
			epoch, err := peer.AuthzEpoch(ctx, before.workspaceID)
			if err != nil {
				t.Fatal(err)
			}
			var changedPolicy bool
			var callbacks int
			var previous []byte
			var realtime []domain.RealtimeEvent
			var hooks []domain.DomainEvent
			view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { realtime = append(realtime, e) })
			view.SetWebhookSink(func(_ string, e domain.DomainEvent) { hooks = append(hooks, e) })
			var trace WorkspaceReloadTrace
			input := WithWorkspaceReloadTrace(ContextWithActor(scaleResourceOutputContext(t), actor), &trace)
			stop := errors.New("callback rollback")
			err = view.RestorePortfolioDocument(input, workspace, restorePeerEntryID, func(data *domain.Bootstrap, doc *domain.Document) error {
				callbacks++
				if doc == nil || doc.ID != restorePeerDocumentID || len(data.Trash) != 1 || data.Trash[0].ID != restorePeerEntryID {
					return errors.New("incorrect trash entry")
				}
				if callbacks == 1 {
					switch action {
					case "revoke":
						tx := beginFenceTx(t, peer.SQLiteStore)
						defer tx.Rollback()
						if _, err := tx.ExecContext(ctx, "UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?", peer.data.Workspace.ID, actor.ID); err != nil {
							return err
						}
						if err := tx.Commit(); err != nil {
							return err
						}
					case "restored":
						other := coldIncrementalReloadedView(t, peer, workspace)
						err := other.RestorePortfolioDocument(ContextWithActor(scaleResourceOutputContext(t), actor), workspace, restorePeerEntryID, func(otherData *domain.Bootstrap, item *domain.Document) error {
							item.Version++
							otherData.Documents = []domain.Document{*item}
							otherData.Trash = nil
							return nil
						})
						if err != nil {
							return err
						}
					case "bad-output":
						doc.ID = "document_wrong"
					case "rollback":
					default:
						err := peer.MutateWorkspace(WithColdWork(ctx, "restore interference"), workspace, "test.peer", "", nil, func(other *domain.Bootstrap) error {
							switch action {
							case "unrelated", "firstRename":
								other.APIKeys[0].Name = "renamed"
							case "policy":
								other.APIKeys[0].TeamRestriction = "selected"
								other.APIKeys[0].TeamIDs = []string{other.Teams[0].ID}
							case "recipient":
								other.Webhooks = nil
								other.Loops = nil
								other.IntegrationConnections = nil
							case "occupied":
								other.Documents = append(other.Documents, domain.Document{ID: restorePeerDocumentID, Title: "Peer document", Version: 6, Creator: actor})
							case "replaced":
								for i := range other.Trash {
									if other.Trash[i].ID == restorePeerEntryID {
										replacement := *doc
										replacement.Title = "Updated in trash"
										replacement.Version++
										raw, err := json.Marshal(replacement)
										if err != nil {
											return err
										}
										other.Trash[i].Payload = raw
										other.Trash[i].Title = replacement.Title
										return nil
									}
								}
								return errors.New("lost peer trash")
							}
							return nil
						})
						if err != nil {
							return err
						}
						if action == "unrelated" || action == "firstRename" || action == "policy" {
							after, err := readMetadataStamp(ctx, peer.db, workspace)
							if err != nil {
								return err
							}
							if after.revision <= before.revision {
								return errors.New("peer did not change the key")
							}
							current, err := peer.AuthzEpoch(ctx, before.workspaceID)
							if err != nil {
								return err
							}
							changedPolicy = epoch != current
							t.Logf("metadata advanced=%d policy changed=%t", after.revision-before.revision, changedPolicy)
							if action == "unrelated" && changedPolicy || action == "policy" && !changedPolicy {
								return errors.New("unexpected authorization change")
							}
						}
					}
				} else if action == "replaced" && doc.Title != "Updated in trash" {
					return errors.New("old version reused")
				}
				previous = aggregatePreviousValues(domain.Bootstrap{Trash: data.Trash}, domain.Bootstrap{}, restorePeerEntryID)
				doc.MarkUpdated(actor, time.Now().UTC())
				doc.Version++
				data.Documents = []domain.Document{*doc}
				data.Trash = nil
				data.AuditLog = []domain.AuditLogEntry{{ID: idgen.New("audit_"), ResourceType: "document", ResourceID: doc.ID, Actor: actor, Action: "restored", CreatedAt: time.Now().UTC()}}
				if action == "rollback" {
					return stop
				}
				return nil
			})
			var wantErr error
			wantCalls, wantEvents, wantPersisted := 1, 1, 1
			switch action {
			case "revoke":
				wantErr = ErrAuthForbidden
			case "occupied":
				wantErr = ErrConcurrentWrite
			case "restored":
				wantErr = sql.ErrNoRows
			case "bad-output":
				wantErr = ErrBoundedMetadataCoverage
			case "rollback":
				wantErr = stop
			case "firstRename":
				if changedPolicy {
					wantCalls = 2
				}
			case "recipient", "replaced", "policy":
				wantCalls = 2
			}
			if wantErr != nil {
				wantEvents = 0
				if action != "restored" {
					wantPersisted = 0
				}
			}
			if !errors.Is(err, wantErr) || callbacks != wantCalls || len(hooks) != wantEvents || len(realtime) != wantEvents || trace.FullAttempts+trace.DeltaAttempts != 0 {
				t.Fatalf("callbacks=%d hooks=%d realtime=%d delta=%d full=%d err=%v", callbacks, len(hooks), len(realtime), trace.DeltaAttempts, trace.FullAttempts, err)
			}
			if wantEvents != 0 {
				if hooks[0].ID != realtime[0].ID || hooks[0].Type != "trash.restored" || hooks[0].AggregateID != restorePeerEntryID || len(previous) == 0 {
					t.Fatal("wrong restored event")
				}
				if action == "recipient" {
					previous = nil
				}
				if !bytes.Equal(hooks[0].PreviousValues, previous) {
					t.Fatalf("previous bytes=%d want=%d", len(hooks[0].PreviousValues), len(previous))
				}
			}
			var count int
			if err := peer.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND aggregate_id=? AND event_type='trash.restored'", peer.data.Workspace.ID, restorePeerEntryID).Scan(&count); err != nil || count != wantPersisted {
				t.Fatalf("persisted events=%d err=%v", count, err)
			}
			if err := peer.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM audit_events WHERE workspace_id=? AND resource_id=? AND action='restored'", peer.data.Workspace.ID, restorePeerDocumentID).Scan(&count); err != nil || count != wantEvents {
				t.Fatalf("audits=%d err=%v", count, err)
			}
			if err := peer.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='trash' AND record_key=?", workspace, restorePeerEntryID).Scan(&count); err != nil || count != 1-wantPersisted {
				t.Fatalf("remaining trash entries=%d err=%v", count, err)
			}
			var title string
			err = peer.db.QueryRowContext(ctx, "SELECT "+view.jsonText("data", "title")+" FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?", workspace, restorePeerDocumentID).Scan(&title)
			if wantPersisted == 0 && action != "occupied" {
				if !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("document unexpectedly created: %v", err)
				}
				return
			}
			want := "Restore me"
			if action == "occupied" {
				want = "Peer document"
			}
			if action == "replaced" {
				want = "Updated in trash"
			}
			if err != nil || title != want {
				t.Fatalf("wrong document title: %v", err)
			}
		})
	}
}

func TestPointDocumentRestoreChatChanged(t *testing.T) {
	peer, _, workspace := pointRestoreFixture(t)
	if err := peer.MutateWorkspace(WithColdWork(t.Context(), "no receivers"), workspace, "test.recipient", "", nil, func(data *domain.Bootstrap) error {
		data.Webhooks = nil
		data.Loops = nil
		data.IntegrationConnections = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, peer, workspace)
	view.chatSnapshotFlags.Store(workspace, false)
	conn := idgen.New("restore-chat-")
	t.Cleanup(func() {
		if err := peer.DeleteChatIntegration(context.Background(), workspace, conn); err != nil {
			t.Error(err)
		}
	})
	var events []domain.DomainEvent
	view.SetWebhookSink(func(_ string, e domain.DomainEvent) { events = append(events, e) })
	var attempts int
	var want []byte
	var trace WorkspaceReloadTrace
	ctx := WithWorkspaceReloadTrace(ContextWithActor(scaleResourceOutputContext(t), peer.data.Viewer), &trace)
	err := view.RestorePortfolioDocument(ctx, workspace, restorePeerEntryID, func(data *domain.Bootstrap, doc *domain.Document) error {
		attempts++
		if attempts == 1 {
			if err := peer.PutChatIntegration(t.Context(), domain.ChatIntegrationRecord{WorkspaceKey: workspace, ConnectionID: conn, Provider: "feishu", AppID: conn, TenantKey: conn, Connected: true}); err != nil {
				return err
			}
		}
		want = aggregatePreviousValues(domain.Bootstrap{Trash: data.Trash}, domain.Bootstrap{}, restorePeerEntryID)
		doc.Version++
		data.Documents = []domain.Document{*doc}
		data.Trash = nil
		return nil
	})
	if err != nil || attempts != 2 || len(events) != 1 || len(want) == 0 || !bytes.Equal(events[0].PreviousValues, want) || trace.FullAttempts+trace.DeltaAttempts != 0 {
		t.Fatalf("callbacks=%d events=%d err=%v trace=%+v", attempts, len(events), err, trace)
	}
	var previous []byte
	if err := peer.db.QueryRowContext(t.Context(), "SELECT previous_values FROM domain_events WHERE id=?", events[0].ID).Scan(&previous); err != nil || !bytes.Equal(previous, want) {
		t.Fatalf("stored previous values bytes=%d want=%d err=%v", len(previous), len(want), err)
	}
}
