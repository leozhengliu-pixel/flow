package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestPointDocumentDeleteDuringCallback(t *testing.T) {
	for _, action := range []string{"unrelated", "firstRename", "policy", "favorite", "draft", "subscription", "project", "attachment", "revoke"} {
		t.Run(action, func(t *testing.T) {
			peer, _, workspace := coldIncrementalFixture(t)
			const id = "document_delete_race"
			now := time.Now().UTC()
			// Seed on the writer that will make the peer edit. A second view
			// cannot update this writer's cached document list.
			actor := peer.data.Viewer
			if err := peer.MutateWorkspace(WithColdWork(t.Context(), "document delete fixture"), workspace, "test.delete_seed", "", nil, func(data *domain.Bootstrap) error {
				if action == "unrelated" || action == "policy" {
					// A first rename can also persist the default scope, changing
					// authorization. Exercise that case separately from a pure rename.
					data.APIKeys[0].Name = "initial key name"
					data.APIKeys[0].TeamRestriction = "all"
				}
				doc := domain.Document{ID: id, SlugID: id, Title: "Original document", Creator: actor, SubscriberIDs: []string{actor.ID}, TeamIDs: []string{}, ProjectIDs: []string{}, Version: 1, CreatedAt: now, UpdatedAt: now}
				data.Documents = append([]domain.Document{doc}, data.Documents...)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			before, err := readMetadataStamp(t.Context(), peer.db, workspace)
			if err != nil {
				t.Fatal(err)
			}
			epoch, err := peer.AuthzEpoch(t.Context(), before.workspaceID)
			if err != nil {
				t.Fatal(err)
			}
			var changedPolicy bool
			view := coldIncrementalReloadedView(t, peer, workspace)
			callbacks, events := 0, 0
			view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
				if event.Type == "document.deleted" && event.AggregateID == id {
					events++
				}
			})
			var trace WorkspaceReloadTrace
			ctx := WithWorkspaceReloadTrace(ContextWithActor(scaleResourceOutputContext(t), actor), &trace)
			err = view.DeletePortfolioDocument(ctx, workspace, id, nil, func(data *domain.Bootstrap, resolved string) error {
				callbacks++
				if resolved != id || len(data.Documents) != 1 || data.Documents[0].ID != id {
					return errors.New("missing document")
				}
				if callbacks == 1 {
					if action == "revoke" {
						tx := beginFenceTx(t, peer.SQLiteStore)
						defer tx.Rollback()
						if _, err := tx.ExecContext(t.Context(), "UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?", peer.data.Workspace.ID, actor.ID); err != nil {
							return err
						}
						if err := tx.Commit(); err != nil {
							return err
						}
					} else if err := peer.MutateWorkspace(WithColdWork(t.Context(), "peer mutation during delete"), workspace, "peer.updated", "", nil, func(other *domain.Bootstrap) error {
						var target *domain.Document
						for i := range other.Documents {
							if other.Documents[i].ID == id {
								if target != nil {
									return errors.New("duplicate peer document")
								}
								target = &other.Documents[i]
							}
						}
						if target == nil || target.Title != data.Documents[0].Title || target.Version != data.Documents[0].Version {
							return errors.New("peer missing document or version mismatch")
						}
						switch action {
						case "policy":
							other.APIKeys[0].TeamRestriction = "selected"
							other.APIKeys[0].TeamIDs = []string{other.Teams[0].ID}
						case "unrelated", "firstRename":
							other.APIKeys[0].Name = "new key name"
						case "favorite":
							other.Favorites = append(other.Favorites, domain.Favorite{ID: "favorite_peer", ResourceID: id, ResourceType: "document", UserID: actor.ID})
						case "draft":
							other.Drafts = append(other.Drafts, domain.Draft{ID: "draft_peer", ResourceID: id, Type: "document", UserID: actor.ID})
						case "subscription":
							other.Subscriptions = append(other.Subscriptions, domain.Subscription{ID: "subscription_peer", ResourceID: id, ResourceType: "document", UserID: actor.ID})
						case "project":
							p := &other.Projects[0]
							p.Resources = append(p.Resources, domain.ProjectResource{ID: id, ProjectID: p.ID, Type: "document", Title: "peer link"})
						case "attachment":
							target.Attachments = append(target.Attachments, domain.Attachment{ID: "attachment_peer", Title: "new attachment"})
							target.Version++
						}
						return nil
					}); err != nil {
						return err
					}
					if action != "revoke" {
						after, err := readMetadataStamp(t.Context(), peer.db, workspace)
						if err != nil || after.revision <= before.revision {
							return errors.New("peer did not advance metadata")
						}
						updated, err := peer.AuthzEpoch(t.Context(), before.workspaceID)
						if err != nil {
							return err
						}
						changedPolicy = epoch != updated
						if action == "unrelated" && changedPolicy || action == "policy" && !changedPolicy {
							return errors.New("unexpected authorization epoch")
						}
					}
				} else {
					switch action {
					case "unrelated":
						return errors.New("unrelated commit retried the callback")
					case "favorite":
						if len(data.Favorites) != 1 {
							return errors.New("favorite missing")
						}
					case "draft":
						if len(data.Drafts) != 1 {
							return errors.New("draft missing")
						}
					case "subscription":
						if len(data.Subscriptions) != 1 {
							return errors.New("subscription missing")
						}
					case "project":
						if len(data.Projects) != 1 {
							return errors.New("project link missing")
						}
					case "attachment":
						if len(data.Documents[0].Attachments) != 1 || data.Documents[0].Attachments[0].ID != "attachment_peer" || data.Documents[0].Version != 2 {
							return errors.New("attachment missing")
						}
					}
				}
				data.Favorites = nil
				data.Drafts = nil
				data.Subscriptions = nil
				for i := range data.Projects {
					data.Projects[i].Resources = nil
				}
				payload, err := json.Marshal(data.Documents[0])
				if err != nil {
					return err
				}
				data.Trash = []domain.TrashEntry{{ID: "trash-race", ResourceID: id, ResourceType: "document", Payload: payload, DeletedAt: now, DeletedBy: actor, ExpiresAt: now.Add(time.Hour)}}
				data.Documents = nil
				return nil
			})
			if action == "revoke" {
				if !errors.Is(err, ErrAuthForbidden) || events != 0 || callbacks != 1 {
					t.Fatalf("callbacks=%d events=%d err=%v", callbacks, events, err)
				}
				if _, deleted, err := view.RecordVersion(t.Context(), workspace, RecordKey{"documents", id}); err != nil || deleted {
					t.Fatalf("revocation lost the document: %v", err)
				}
				return
			}
			want := 2
			if action == "unrelated" || action == "firstRename" && !changedPolicy {
				want = 1
				if trace.DeltaAttempts+trace.FullAttempts != 0 {
					t.Fatalf("unexpected reload: %+v", trace)
				}
			}
			if err != nil || callbacks != want || events != 1 {
				t.Fatalf("callbacks=%d events=%d err=%v", callbacks, events, err)
			}
			var count int
			if err := peer.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND aggregate_id=? AND event_type='document.deleted'", peer.data.Workspace.ID, id).Scan(&count); err != nil || count != 1 {
				t.Fatalf("persisted events=%d err=%v", count, err)
			}
			if err := peer.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('drafts','favorites','subscriptions') AND record_key IN ('favorite_peer','draft_peer','subscription_peer')", workspace).Scan(&count); err != nil || count != 0 {
				t.Fatalf("remaining links=%d err=%v", count, err)
			}
		})
	}
}

func TestPointDocumentDeleteJournalWindow(t *testing.T) {
	// Zero represents a pending row. The server engines number separately
	// from commit. SQLite's own event is already numbered during the check.
	for _, tc := range []struct {
		name                      string
		head, pruned, peerCommits int64
		rows                      []int64
		own, missing              int
		valid                     bool
	}{
		{"sqlite", 12, 9, 1, []int64{12, 11}, 0, -1, true},
		{"server", 11, 10, 2, []int64{0, 11, 0}, 2, -1, true},
		{"bothPending", 10, 9, 1, []int64{0, 0}, 0, -1, true},
		{"pruned", 12, 11, 1, []int64{12, 0}, 1, -1, false},
		{"missingSequence", 13, 9, 2, []int64{11, 13, 0}, 2, -1, false},
		{"missingMarker", 10, 9, 1, []int64{0, 0}, 0, 1, false},
		{"duplicate", 12, 9, 2, []int64{11, 11, 0}, 2, -1, false},
		{"pendingFromOlderSnapshot", 11, 9, 1, []int64{0, 11, 0}, 2, -1, false},
		{"missingPeer", 11, 9, 2, []int64{11, 0}, 1, -1, false},
		{"missingOwn", 11, 9, 1, []int64{11}, -1, -1, false},
		{"rewound", 9, 8, 1, []int64{0, 0}, 0, -1, false},
		{"overflow", 29, 9, 1, []int64{0, 0}, 0, -1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			window := documentDeleteJournal{start: 10}
			ok := true
			for i, n := range tc.rows {
				if !window.add(tc.head, tc.pruned, sql.NullInt64{Int64: n, Valid: n != 0}, i == tc.missing, i == tc.own) {
					ok = false
					break
				}
			}
			if (ok && window.complete(tc.peerCommits)) != tc.valid {
				t.Fatalf("unexpected journal decision: %+v", window)
			}
		})
	}
}

const sqliteDeleteRootCheck = sqliteDocumentColumns + ",(SELECT version FROM record_versions WHERE workspace_key=? AND field='@core' AND record_key='root' AND deleted=0)"

// Capture only the work after the root lock. The callback still resolves
// negative links and the event payload on the private, unlocked image.
func TestPointDocumentDeleteLockedReadBound(t *testing.T) {
	counts := CountMetadataReadsForTesting()
	defer metadataLogicalSpoolCounting.Store(false)
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	measure := func(extra int) MetadataReadCounts {
		f, _, workspace := coldIncrementalFixture(t)
		const id = "document_locked_budget"
		if err := f.MutateWorkspace(WithColdWork(t.Context(), "document delete bounds"), workspace, "test.delete_bounds", "", nil, func(data *domain.Bootstrap) error {
			for i := range extra {
				unrelated := fmt.Sprintf("document_unrelated_%04d", i)
				data.Documents = append(data.Documents, domain.Document{ID: unrelated, SlugID: unrelated, Title: unrelated, CreatedAt: at, UpdatedAt: at, Version: 1})
				data.Trash = append(data.Trash, domain.TrashEntry{ID: "trash_" + unrelated, ResourceType: "document", ResourceID: "deleted_" + unrelated, Payload: json.RawMessage(`{"title":"unrelated"}`), DeletedAt: at, ExpiresAt: at.Add(720 * time.Hour)})
			}
			data.Documents = append(data.Documents, domain.Document{ID: id, SlugID: id, Title: id, Creator: data.Viewer, CreatedAt: at, UpdatedAt: at, Version: 1})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		view := coldIncrementalReloadedView(t, f, workspace)
		var start MetadataReadCounts
		locked := 0
		projectLinkWrite(t, func(ctx context.Context) error {
			ctx = ContextWithActor(ctx, f.data.Viewer)
			ctx = WithSQLStatementObserver(ctx, func(q string) {
				if strings.HasPrefix(q, sqliteDeleteRootCheck) || strings.HasPrefix(q, "SELECT version FROM record_versions WHERE workspace_key=? AND field='@core' AND record_key='root' AND deleted=0") {
					locked++
					start = counts()
				}
			})
			return projectLinkDelete(view, workspace, id, at.Add(time.Hour))(ctx)
		})
		end := counts()
		if locked != 1 || view.MetadataWorkUsedForTesting() != 0 {
			t.Fatalf("extra=%d lock attempts=%d work retained=%d", extra, locked, view.MetadataWorkUsedForTesting())
		}
		return MetadataReadCounts{SpoolReads: end.SpoolReads - start.SpoolReads, SpoolBytes: end.SpoolBytes - start.SpoolBytes, DecodedBytes: end.DecodedBytes - start.DecodedBytes}
	}
	small, large := measure(0), measure(128)
	t.Logf("locked delete, extra document/trash pairs 0 -> 128: %+v -> %+v", small, large)
	// IDs alone in the old before/after header maps cost >10 KiB for
	// these records. Repeated writes may differ in viewer string lengths.
	if large.DecodedBytes > small.DecodedBytes+1024 || large.SpoolReads > small.SpoolReads+32 {
		t.Fatalf("locked reads grew with unrelated documents/trash: %+v -> %+v", small, large)
	}
}

// The complete plan and point plan operate on the same snapshot. Abort
// the first write from the journal hook, after the two real row writes,
// then compare its rows (including orders) with the committed write.
func TestPointDocumentDeletePersistenceDifferential(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	const id = "document_persistence_delta"
	projectLinkWrite(t, projectLinkCreate(view, workspace, id, nil, at))
	view = coldIncrementalReloadedView(t, f, workspace)
	oldJournal, oldEvents := projectLinkJournal(t, f), projectLinkEvents(t, f)
	var events int
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
		if e.Type == "document.deleted" && e.AggregateID == id {
			events++
		}
	})
	rowsFor := func(db metadataReader) ([]string, error) {
		rows, err := db.QueryContext(t.Context(), "SELECT field,record_key,collection_order,data FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('documents','trash') ORDER BY field,record_key", workspace)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var rowsOut []string
		for rows.Next() {
			var field, key string
			var order int64
			var raw []byte
			if err := rows.Scan(&field, &key, &order, &raw); err != nil {
				return nil, err
			}
			rowsOut = append(rowsOut, fmt.Sprintf("%s/%s/%d/%s", field, key, order, raw))
		}
		return rowsOut, rows.Err()
	}
	before, err := rowsFor(f.db)
	if err != nil {
		t.Fatal(err)
	}
	var expected []string
	stop := errors.New("stop after complete delete")
	hook := recordJournalCommitHook(func(_ context.Context, tx *sqlTx, _ string, _ []RecordDelta) error {
		var err error
		expected, err = rowsFor(tx)
		if err != nil {
			return err
		}
		return stop
	})
	run := func(ctx context.Context) error {
		return projectLinkDelete(view, workspace, id, at.Add(time.Hour))(ContextWithActor(ctx, f.data.Viewer))
	}
	func() {
		prior := legacyMetadataPointPlansOff.Swap(true)
		defer legacyMetadataPointPlansOff.Store(prior)
		old := view.db.journalCommitHook.Swap(&hook)
		defer view.db.journalCommitHook.Store(old)
		if err := run(scaleResourceOutputContext(t)); !errors.Is(err, stop) {
			t.Fatalf("complete rollback: %v", err)
		}
	}()
	rolledBack, err := rowsFor(f.db)
	if err != nil || !reflect.DeepEqual(before, rolledBack) || reflect.DeepEqual(before, expected) || !reflect.DeepEqual(oldJournal, projectLinkJournal(t, f)) || !reflect.DeepEqual(oldEvents, projectLinkEvents(t, f)) || events != 0 {
		t.Fatalf("full plan did not roll back cleanly, events=%d err=%v", events, err)
	}
	projectLinkWrite(t, run)
	got, err := rowsFor(f.db)
	if err != nil || !reflect.DeepEqual(got, expected) || events != 1 || len(projectLinkEvents(t, f)) != len(oldEvents)+1 {
		t.Fatalf("point and complete rows or events differ, events=%d err=%v", events, err)
	}
	fresh := coldIncrementalReloadedView(t, f, workspace)
	for _, field := range []string{"documents", "trash"} {
		installed, err := projectLinkInstalledField(t, view, workspace, field)
		if err != nil {
			t.Fatal(err)
		}
		reloaded, err := projectLinkInstalledField(t, fresh, workspace, field)
		if err != nil || !reflect.DeepEqual(installed, reloaded) {
			t.Errorf("%s differs from fresh reload: %v", field, err)
		}
	}
}

// Exercise the SQL window (including the app-capture pending marker)
// on each engine. Keep the synthetic journal entirely inside a rollback.
func TestPointDocumentDeleteJournalSQL(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	ctx := t.Context()
	tx := beginFenceTx(t, view)
	defer tx.Rollback()
	owner := &ResourceRead{store: view}
	defer owner.Close()
	wid := f.data.Workspace.ID
	stamp := copyStamp{workspaceID: wid}
	attempt := newSmallRecordAttempt(view, tx, owner, workspace, stamp, nil)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	head, err := tx.advanceRecordJournalHead(ctx, wid, 1)
	if err != nil {
		t.Fatal(err)
	}
	fence := documentDeleteFence{stamp: stamp, generation: "fixture", epoch: sql.NullInt64{Int64: 7, Valid: true}, head: head - 1, key: RecordKey{"documents", "document_journal_range"}}
	eventID := idgen.New("evt_")
	peerID := idgen.New("rj")
	insert := func(id string, seq any, raw []byte) {
		exec("INSERT INTO record_journal(id,workspace_id,seq,authz_epoch,payload,created_at) VALUES(?,?,?,?,?,?)", id, wid, seq, "fixture:7", raw, formatStoredTime(time.Now()))
	}
	marker := func(id string) {
		exec("INSERT INTO domain_event_sequencing(workspace_id,event_id,created_ms) VALUES(?,?,?)", wid, id, time.Now().UnixMilli())
	}
	peer, err := json.Marshal(CommittedChange{TxID: peerID, AuthzEpoch: "fixture:7", Records: []RecordDelta{{Key: RecordKey{"apiKeys", "rename"}, Version: "2"}}})
	if err != nil {
		t.Fatal(err)
	}
	insert("rje:"+eventID, head, []byte("{}"))
	insert(peerID, nil, peer)
	check := func(label string, valid bool) {
		t.Helper()
		err := fence.checkJournal(ctx, attempt, eventID, 1)
		if valid && err != nil || !valid && !errors.Is(err, ErrConcurrentWrite) {
			t.Errorf("%s: %v", label, err)
		}
	}
	check("pending without marker", false)
	marker(peerID)
	check("pending with marker", true)
	// A pending row already visible at preparation cannot stand in for
	// a later revision even if it gets numbered during the callback.
	earlier := fence
	if err := earlier.readJournalStart(ctx, tx); err != nil || !earlier.unsettled {
		t.Fatalf("pending baseline: %v", err)
	}
	exec("UPDATE record_journal SET authz_epoch=? WHERE id=?", "fixture:8", peerID)
	check("column epoch", false)
	exec("UPDATE record_journal SET authz_epoch=? WHERE id=?", "fixture:7", peerID)
	for _, tc := range []struct {
		name, epoch, version string
		deleted              bool
	}{
		{"payload epoch", "previous:7", "2", false},
		{"no version", "fixture:7", "", false},
		{"invalid version", "fixture:7", "-1", false},
		{"deleted credential", "fixture:7", "2", true},
	} {
		bad, err := json.Marshal(CommittedChange{TxID: peerID, AuthzEpoch: tc.epoch, Records: []RecordDelta{{Key: RecordKey{"apiKeys", "rename"}, Version: tc.version, Deleted: tc.deleted}}})
		if err != nil {
			t.Fatal(err)
		}
		exec("UPDATE record_journal SET payload=? WHERE id=?", bad, peerID)
		check(tc.name, false)
	}
	exec("UPDATE record_journal SET payload=? WHERE id=?", peer, peerID)
	mapped := idgen.New("rj")
	exec("UPDATE record_journal SET id=? WHERE id=?", mapped, "rje:"+eventID)
	exec("INSERT INTO record_journal_events(event_id,journal_id,workspace_id) VALUES(?,?,?)", eventID, mapped, "other")
	check("other workspace mapping", false)
	exec("UPDATE record_journal_events SET workspace_id=? WHERE event_id=?", wid, eventID)
	check("matching mapping", true)

	exec("UPDATE record_journal SET payload=? WHERE id=?", []byte(strings.Repeat(" ", 8192)+string(peer)), peerID)
	check("oversize peer", false)
	if f.dialect == "sqlite" {
		// SQLite journal capture also stores JSON as TEXT. Check the SQL
		// projection itself, before the independent Go length check.
		exec("UPDATE record_journal SET payload=? WHERE id=?", strings.Repeat("界", 3000), peerID)
		var query string
		var bindings []any
		observe := WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			if strings.Contains(q, "j.body FROM") {
				query, bindings = q, append([]any(nil), args...)
			}
		})
		if err := fence.checkJournal(observe, attempt, eventID, 1); !errors.Is(err, ErrConcurrentWrite) || query == "" {
			t.Fatalf("oversize text window: %v", err)
		}
		var omitted int
		if err := tx.QueryRowContext(ctx, "SELECT body IS NULL FROM ("+query+") WHERE id=?", append(bindings, peerID)...).Scan(&omitted); err != nil || omitted != 1 {
			t.Fatalf("oversize text omitted=%d err=%v", omitted, err)
		}
	}
	exec("UPDATE record_journal SET payload=? WHERE id=?", peer, peerID)
	exec("DELETE FROM domain_event_sequencing WHERE workspace_id=? AND event_id=?", wid, peerID)
	for range 2 * (deleteJournalLimit + 2) {
		marker(idgen.New("evt_"))
	}
	marker(peerID)
	check("marker beyond queue window", false)
	if err := tx.numberRecordJournal(ctx, wid, []string{peerID}); err != nil {
		t.Fatal(err)
	}
	check("both numbered", true)
	if err := earlier.checkJournal(ctx, attempt, eventID, 1); !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("unsettled start: %v", err)
	}
	settled := fence
	if err := settled.readJournalStart(ctx, tx); err != nil || settled.unsettled || settled.head != head+1 {
		t.Fatalf("settled baseline: %v", err)
	}
	exec("UPDATE workspace_record_journal_heads SET pruned=? WHERE workspace_id=?", head, wid)
	check("pruned", false)
}

func TestPointDocumentDeleteChatChanged(t *testing.T) {
	peer, _, workspace := coldIncrementalFixture(t)
	const id = "document_delete_chat"
	now := time.Now().UTC()
	if err := peer.MutateWorkspace(WithColdWork(t.Context(), "document delete receivers"), workspace, "test.delete_chat", "", nil, func(data *domain.Bootstrap) error {
		data.Webhooks = nil
		data.Loops = nil
		data.IntegrationConnections = nil
		data.Documents = append(data.Documents, domain.Document{ID: id, SlugID: id, Title: "Before deletion", Creator: data.Viewer, Version: 1, CreatedAt: now, UpdatedAt: now})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, peer, workspace)
	view.chatSnapshotFlags.Store(workspace, false)
	conn := idgen.New("delete-chat-")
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
	err := view.DeletePortfolioDocument(ctx, workspace, id, nil, func(data *domain.Bootstrap, resolved string) error {
		attempts++
		if resolved != id || len(data.Documents) != 1 {
			return errors.New("missing document")
		}
		if attempts == 1 {
			if err := peer.PutChatIntegration(t.Context(), domain.ChatIntegrationRecord{WorkspaceKey: workspace, ConnectionID: conn, Provider: "feishu", AppID: conn, TenantKey: conn, Connected: true}); err != nil {
				return err
			}
		}
		payload, err := json.Marshal(data.Documents[0])
		if err != nil {
			return err
		}
		want = aggregatePreviousValues(domain.Bootstrap{Documents: data.Documents}, domain.Bootstrap{}, id)
		data.Trash = []domain.TrashEntry{{ID: "trash-" + id, ResourceID: id, ResourceType: "document", Payload: payload, DeletedAt: now, DeletedBy: peer.data.Viewer, ExpiresAt: now.Add(time.Hour)}}
		data.Documents = nil
		return nil
	})
	if err != nil || attempts != 2 || len(events) != 1 || len(want) == 0 || !bytes.Equal(events[0].PreviousValues, want) || trace.FullAttempts+trace.DeltaAttempts != 0 {
		t.Fatalf("callbacks=%d events=%d err=%v trace=%+v", attempts, len(events), err, trace)
	}
}

// The marker for a pending transaction can appear after source publication.
// Sampling the old head alone could then mistake it for a later commit.
func TestPointDocumentDeleteJournalBaseline(t *testing.T) {
	f, view, workspace, id := deletePeerFixture(t, 0)
	ctx := t.Context()
	source, err := view.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	original := source.fenceState.Load()
	if original == nil || original.journal == nil {
		t.Fatal("no settled baseline")
	}
	base := original.journal
	renameDeletePeerKey(t, f, workspace, "pure rename")
	tx := beginFenceTx(t, view)
	defer tx.Rollback()
	owner := &ResourceRead{store: view}
	defer owner.Close()
	stamp, err := readMetadataStampWithCoverage(ctx, tx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	a := newSmallRecordAttempt(view, tx, owner, workspace, stamp, source)
	fence := documentDeleteFence{generation: base.generation, key: RecordKey{"documents", id}, stamp: stamp}
	if fence.epoch, err = a.authorizationEpoch(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if fence.head, err = residentJournalHead(ctx, tx, stamp.workspaceID); err != nil {
		t.Fatal(err)
	}
	check := func(label string, want bool) {
		t.Helper()
		got, err := fence.canReuseDeleteInputs(ctx, a)
		if err != nil || got != want {
			t.Fatalf("%s reused=%v want=%v error=%v", label, got, want, err)
		}
	}
	check("settled", true)
	fence.head++
	check("missing number", false)
	fence.head--
	fence.generation += "changed"
	check("generation", false)
	fence.generation = base.generation
	fence.epoch.Int64++
	check("changed authority", false)
	fence.epoch.Int64--
	fence.stamp.revision += deleteJournalLimit
	fence.head += deleteJournalLimit
	check("oversize window", false)
	fence.stamp = stamp
	fence.head -= deleteJournalLimit
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	const insert = "INSERT INTO record_journal(id,workspace_id,seq,authz_epoch,payload,created_at) VALUES(?,?,?,?,?,?)"
	pending := idgen.New("rj")
	exec(insert, pending, stamp.workspaceID, nil, "0", []byte("{}"), formatStoredTime(time.Now()))
	check("pending row", false)
	state := coldPublishState{stamp: stamp, generation: base.generation}
	if err := state.readFieldVersions(ctx, tx, workspace); err != nil {
		t.Fatal(err)
	}
	if state.journal != nil {
		t.Fatal("pending baseline was accepted")
	}
	if state.observedHead != fence.head {
		t.Fatalf("publication head with pending row = %d, want %d", state.observedHead, fence.head)
	}
	exec("DELETE FROM record_journal WHERE id=?", pending)
	check("complete again", true)
	exec("UPDATE workspace_record_journal_heads SET pruned=? WHERE workspace_id=?", fence.head, stamp.workspaceID)
	check("pruned", false)
}

func TestPointDocumentDeleteLastRootOrder(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	const id = "document_last"
	at := time.Now().UTC()
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "last document fixture"), ws, "test.last_document", "", nil, func(data *domain.Bootstrap) error {
		data.Documents = []domain.Document{{ID: id, SlugID: id, Title: id, Creator: data.Viewer, CreatedAt: at, UpdatedAt: at, Version: 1}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	var order []string
	ctx := WithSQLStatementObserver(ContextWithActor(scaleResourceOutputContext(t), f.data.Viewer), func(q string) {
		switch {
		case strings.Contains(q, "FROM workspace_states WHERE workspace_key=? FOR UPDATE"):
			order = append(order, "root")
		case strings.HasPrefix(q, "SELECT 1 FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=? FOR UPDATE"):
			order = append(order, "document")
		case strings.HasPrefix(q, "SELECT version FROM record_versions WHERE workspace_key=? AND field='@core'"):
			if f.dialect != "sqlite" && !strings.HasSuffix(q, " FOR UPDATE") {
				t.Error("last document requires the exclusive root version")
			}
			order = append(order, "version")
		case strings.HasPrefix(q, "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=? FOR UPDATE"):
			order = append(order, "epoch")
		}
	})
	if err := projectLinkDelete(view, ws, id, at)(ctx); err != nil {
		t.Fatal(err)
	}
	if f.dialect != "sqlite" && !strings.HasPrefix(strings.Join(order, ","), "root,document,version,epoch") {
		t.Fatalf("last document lock order %v", order)
	}
}

func TestPointDocumentDeleteTrashVersionOrder(t *testing.T) {
	f, view, ws, id := deletePeerFixture(t, 0)
	epoch, trash := false, false
	ctx := WithSQLStatementArgsObserverForTesting(ContextWithActor(scaleResourceOutputContext(t), f.data.Viewer), func(q string, args []any) {
		if strings.HasPrefix(q, "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=? FOR UPDATE") {
			epoch = true
		}
		if strings.HasPrefix(q, "SELECT field,record_key,version,deleted FROM record_versions") && len(args) >= 3 && args[1] == "trash" && args[2] == "trash-"+id {
			trash = true
			if epoch {
				t.Error("trash version locked after the epoch")
			}
		}
	})
	if err := projectLinkDelete(view, ws, id, time.Now().UTC())(ctx); err != nil {
		t.Fatal(err)
	}
	if !trash || f.dialect != "sqlite" && !epoch {
		t.Fatalf("trash version=%t epoch=%t", trash, epoch)
	}
}

func TestPointDocumentDeleteUnversionedTrash(t *testing.T) {
	f, view, ws, id := deletePeerFixture(t, 0)
	const trash = "ci-trash-0"
	where, args := recordFencePredicate(ws, []RecordKey{{"trash", trash}}, f.dialect == "sqlite")
	if _, err := f.db.ExecContext(t.Context(), "DELETE FROM record_versions WHERE "+where, args...); err != nil {
		t.Fatal(err)
	}
	ctx := ContextWithActor(scaleResourceOutputContext(t), f.data.Viewer)
	calls := 0
	err := view.DeletePortfolioDocument(ctx, ws, id, nil, func(data *domain.Bootstrap, ref string) error {
		calls++
		body, err := json.Marshal(data.Documents[0])
		if err != nil {
			return err
		}
		at := data.Documents[0].CreatedAt
		data.Trash = []domain.TrashEntry{{ID: trash, ResourceID: ref, ResourceType: "document", Payload: body, DeletedAt: at, DeletedBy: data.Viewer, ExpiresAt: at.Add(24 * time.Hour)}}
		data.Documents = nil
		return nil
	})
	if !errors.Is(err, ErrRecordJournalCoverage) || calls != 1 {
		t.Fatalf("occupied trash key: callbacks=%d err=%v", calls, err)
	}
	if _, deleted, err := view.RecordVersion(t.Context(), ws, RecordKey{"documents", id}); err != nil || deleted {
		t.Fatalf("document deleted=%t err=%v", deleted, err)
	}
}
