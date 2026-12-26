package store

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestWebhookHealthPeerProgress(t *testing.T) {
	for _, same := range []bool{false, true} {
		t.Run(map[bool]string{false: "project", true: "same-hook"}[same], func(t *testing.T) {
			f, view, ws := coldIncrementalFixture(t)
			ctx := t.Context()
			const key = "webhook_delivery_health"
			target := domain.Webhook{ID: key, Enabled: true, URL: "https://example.test/event", TeamRestriction: "all"}
			if err := f.MutateWorkspace(WithColdWork(ctx, "health test fixture"), ws, "test.health", key, nil, func(b *domain.Bootstrap) error {
				b.Webhooks = []domain.Webhook{target}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			scaleCompleteWorkspaceCatalog(t, f, ws)
			peer := coldIncrementalReloadedView(t, f, ws)
			now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
			earlier := now.Add(-time.Minute)
			var events []domain.DomainEvent
			var realtime []domain.RealtimeEvent
			var locks, reads int
			for _, s := range []*SQLiteStore{view, peer} {
				s.SetWebhookSink(func(_ string, e domain.DomainEvent) {
					if e.Type == "webhook.updated" {
						events = append(events, e)
					}
				})
				s.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
					if e.Type == "webhook.updated" {
						realtime = append(realtime, e)
					}
				})
			}
			view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error { locks++; return apply() }))
			var trace WorkspaceReloadTrace
			write := WithSQLStatementObserver(WithWorkspaceReloadTrace(ctx, &trace), func(q string) {
				if strings.Contains(q, "SELECT DISTINCT field FROM workspace_metadata_records") {
					t.Error("unexpected full scan")
				}
				if !strings.HasPrefix(q, "SELECT record_key,") || !strings.Contains(q, "FROM workspace_metadata_records WHERE") {
					return
				}
				// The read transaction already saw the header vector. Commit on
				// another connection before this snapshot fetches the corresponding bodies.
				reads++
				if same {
					if reads == 1 {
						if handled, err := peer.TryWebhookHealth(ctx, ws, key, &earlier); !handled || err != nil {
							t.Fatalf("peer handled=%v err=%v", handled, err)
						}
					}
				} else if err := editSummary(summaryEditContext(ctx, f.data.Viewer), peer, ws, fmt.Sprintf("peer-%d", reads), nil); err != nil {
					t.Fatal(err)
				}
			})
			if handled, err := view.TryWebhookHealth(write, ws, key, &now); !handled || err != nil {
				t.Fatalf("handled=%v err=%v", handled, err)
			}
			want := target
			want.FailingSince = &now
			attempts := 1
			if same {
				attempts = 2
				want.FailingSince = &earlier
			}
			if locks != 0 || reads != attempts || trace.DeltaAttempts != 0 || trace.FullAttempts != 0 {
				t.Fatalf("locks=%d reads=%d want=%d trace=%+v", locks, reads, attempts, trace)
			}
			if len(events) != 1 || len(realtime) != 1 || events[0].ID != realtime[0].ID {
				t.Fatalf("webhook=%d realtime=%d", len(events), len(realtime))
			}
			var field string
			var prior []byte
			var count int
			if err := f.db.QueryRowContext(ctx, "SELECT aggregate_field,previous_values,(SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='webhook.updated' AND aggregate_id=?) FROM domain_events WHERE id=?", f.data.Workspace.ID, key, events[0].ID).Scan(&field, &prior, &count); err != nil {
				t.Fatal(err)
			}
			expected := aggregatePreviousValues(domain.Bootstrap{Webhooks: []domain.Webhook{target}}, domain.Bootstrap{Webhooks: []domain.Webhook{want}}, key)
			if field != "webhooks" || count != 1 || !bytes.Equal(prior, expected) || !bytes.Equal(events[0].PreviousValues, expected) {
				t.Fatalf("field=%s count=%d previous bytes=%d/%d expected=%d", field, count, len(prior), len(events[0].PreviousValues), len(expected))
			}
			if got, err := view.WebhookForDelivery(ctx, ws, key); err != nil || !resourceWireEqual(got, want) {
				t.Fatalf("unexpected canonical health, err=%v", err)
			}
			if err := view.RefreshInstalledMetadataSource(ctx, ws); err != nil {
				t.Fatal(err)
			}
			coldIncrementalAssertExact(t, f, view, ws, "peer write")
			if handled, err := view.TryWebhookHealth(ctx, ws, key, nil); !handled || err != nil {
				t.Fatalf("clear handled=%v err=%v", handled, err)
			}
			if len(events) != 2 || len(realtime) != 2 || events[1].ID != realtime[1].ID {
				t.Fatal("missing recovery event")
			}
			coldIncrementalAssertExact(t, f, view, ws, "clear")
		})
	}
}

// Inspect malformed imports inside a transaction that is never committed.
// Re-encoding an ambiguous target must never replace any of its other fields.
func TestWebhookHealthImportedRows(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	const key = "webhook_imported"
	target := domain.Webhook{ID: key, Enabled: true, URL: "https://example.test/imported", TeamRestriction: "all"}
	if err := f.MutateWorkspace(WithColdWork(ctx, "health imported fixture"), ws, "test.health", key, nil, func(b *domain.Bootstrap) error {
		b.Webhooks = []domain.Webhook{target}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	canonical, err := marshalMetadataRecord(target)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, extra       string
		eligible, invalid bool
	}{
		{"negative-order", "", true, false},
		{"duplicate-id", `,"id":"webhook_imported"`, false, false},
		{"aliased-time", `,"FailingSince":null`, false, false},
		{"unknown-field", `,"oldExtension":{"value":7}`, false, false},
		{"wrong-identity", `,"ID":"webhook_other"`, false, true},
		{"oversized", `,"extra":"` + strings.Repeat("x", MetadataRecordPageMaxBytes) + `"`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := view.db.BeginTx(ctx, view.recordTxOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			stamp, err := readMetadataStamp(ctx, tx, ws)
			if err != nil {
				t.Fatal(err)
			}
			source, err := view.retainMetadataLogicalSource(ctx, ws)
			if err != nil {
				t.Fatal(err)
			}
			owner := &ResourceRead{store: view, source: source}
			defer owner.Close()
			raw := append(append([]byte(nil), canonical[:len(canonical)-1]...), tc.extra+"}"...)
			if _, err := tx.ExecContext(ctx, "UPDATE workspace_metadata_records SET data=?,collection_order=-1 WHERE workspace_key=? AND field='webhooks' AND record_key=?", raw, ws, key); err != nil {
				t.Fatal(err)
			}
			a := newSmallRecordAttempt(view, tx, owner, ws, stamp, source)
			bodies := 0
			probe := WithSQLStatementObserver(ctx, func(q string) {
				if strings.HasPrefix(q, "SELECT record_key,") {
					bodies++
				}
			})
			h, err := a.webhookHealthSnapshot(probe, key)
			if tc.name == "oversized" && bodies != 0 {
				t.Fatal("oversized batch fetched before rejection")
			}
			if tc.invalid {
				if err != errWebhookHealthLayout {
					t.Fatalf("unexpected result: %v", err)
				}
				return
			}
			if err != nil || h.target < 0 || h.canonical != tc.eligible {
				t.Fatalf("target=%d canonical=%t err=%v", h.target, h.canonical, err)
			}
		})
	}
}

func TestWebhookHealthJournalCompletion(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	const id = "webhook_journal"
	seedWebhookHealthForBounds(t, f, ws, domain.Webhook{ID: id, Enabled: true, URL: "https://example.test/event", TeamRestriction: "all"})
	view := coldIncrementalReloadedView(t, f, ws)
	before := webhookHealthCounts(t, f, ws, id)
	now := time.Now().UTC()
	inserted, checked := 0, 0
	ctx := WithSQLStatementObserver(t.Context(), func(q string) {
		if inserted > 0 && strings.Contains(q, "FROM metadata_catalog_collections WHERE workspace_key=? AND field='webhooks'") {
			checked++
		}
	})
	old := f.db.commitHooks.Swap(&commitHooks{beforeCommit: func(tx *sqlTx) {
		if tx.metadataCommitStamps[ws] == nil {
			return
		}
		// The journal flush has finished. Leave one mark for this transaction.
		if _, err := tx.ExecContext(t.Context(), "INSERT INTO record_journal_dirty(tx_id,workspace_key,field,record_key,source) VALUES(?,?,'webhooks',?,'workspace_metadata_records')", tx.journalToken, ws, id); err != nil {
			t.Fatal(err)
		}
		inserted++
	}})
	defer f.db.commitHooks.Store(old)
	handled, err := view.TryWebhookHealth(ctx, ws, id, &now)
	f.db.commitHooks.Store(old)
	if err != nil || handled || inserted != 1 || checked != 1 || webhookHealthCounts(t, f, ws, id) != before {
		t.Fatalf("inserted=%d checked=%d handled=%t err=%v", inserted, checked, handled, err)
	}
	coldIncrementalAssertExact(t, f, view, ws, "declined health update")
	if handled, err := view.TryWebhookHealth(t.Context(), ws, id, &now); err != nil || !handled || webhookHealthCounts(t, f, ws, id).updates != before.updates+1 {
		t.Fatalf("clean update handled=%t err=%v", handled, err)
	}
}
