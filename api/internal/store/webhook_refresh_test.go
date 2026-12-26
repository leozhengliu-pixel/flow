package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Every try meets another replica's commit, and this replica never installs
// one: neither may refuse a failure or make it wait for the workspace.
func TestWebhookFailureIgnoresOtherWriters(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	hook := domain.Webhook{ID: "webhook_busy", Enabled: true, URL: "https://example.test/event", TeamRestriction: "all", CreatorID: f.data.Viewer.ID}
	seedWebhookHealthForBounds(t, f, ws, hook)
	view := coldIncrementalReloadedView(t, f, ws)
	writerPeerChange(t, f, ws, 1)
	stale, _, ok := view.residentStamp(ws)
	if !ok {
		t.Fatal("fixture missing installed stamp")
	}
	var locks, commits int
	view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error {
		locks++
		writerPeerChange(t, f, ws, 100+locks)
		return apply()
	}))
	ctx := WithSQLStatementObserver(t.Context(), func(q string) {
		// The webhook is read from a snapshot, before any lock.
		if strings.HasPrefix(q, "SELECT record_key,") && strings.HasSuffix(q, "ORDER BY record_key LIMIT ?") {
			commits++
			writerPeerChange(t, f, ws, 200+commits)
		}
	})
	const failures = webhookFailureWriteRetention + 2
	for i := range failures {
		failure := domain.WebhookFailureEvent{ID: fmt.Sprintf("busy-failure-%03d", i), WebhookID: hook.ID, CreatedAt: now.Add(time.Duration(i) * time.Second)}
		if err := view.RecordWebhookDeliveryFailure(ctx, ws, failure, 503); err != nil {
			t.Fatalf("failure %d: %v", i, err)
		}
	}
	if locks != 0 || commits < failures || view.metadataResidency.work.used != 0 {
		t.Fatalf("workspace locks=%d peer commits=%d work=%d", locks, commits, view.metadataResidency.work.used)
	}
	if stamp, _, ok := view.residentStamp(ws); !ok || stamp != stale {
		t.Fatalf("a replica that is behind installed %+v over %+v", stamp, stale)
	}
	rows := scaleWebhookFailureRows(t, view, ws, "webhookFailureEvents")
	if len(rows) != webhookFailureWriteRetention {
		t.Fatalf("kept %d failures, want %d", len(rows), webhookFailureWriteRetention)
	}
	for i, row := range rows {
		if want := fmt.Sprintf("busy-failure-%03d", i+2); !strings.Contains(fmt.Sprintf("%s", row), want) {
			t.Fatalf("row %d is %s, want %s", i, row, want)
		}
	}
	var events int
	if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='webhook.delivery_failed' AND aggregate_id=?", f.data.Workspace.ID, hook.ID).Scan(&events); err != nil || events != failures {
		t.Fatalf("events=%d err=%v", events, err)
	}
}

// deleteWebhookRows deletes a webhook with its failures, as its route does or,
// scoped, as the audit stream's route does.
func deleteWebhookRows(ctx context.Context, repo *SQLiteStore, ws, id string, scoped bool, read func()) error {
	remove := func(data *domain.Bootstrap) error {
		read()
		data.Webhooks = slices.DeleteFunc(data.Webhooks, func(item domain.Webhook) bool { return item.ID == id })
		data.WebhookFailureEvents = slices.DeleteFunc(data.WebhookFailureEvents, func(item domain.WebhookFailureEvent) bool { return item.WebhookID == id })
		return nil
	}
	if scoped {
		return repo.MutateWorkspaceScoped(ctx, ws, "webhook.deleted", "audit_log_stream", nil, MetadataRecordScope{Fields: []string{"webhooks", "webhookFailureEvents"}}, remove)
	}
	return repo.MutateWorkspace(WithColdWork(ctx, "webhook settings"), ws, "webhook.deleted", id, nil, remove)
}

// webhookServers are two servers of one workspace, or the only one a SQLite
// database has. Only writers that take the workspace lock wait for each other.
func webhookServers(t *testing.T, f scaleFixture, ws string) []*SQLiteStore {
	servers := []*SQLiteStore{coldIncrementalReloadedView(t, f, ws)}
	if f.dialect == "sqlite" {
		return servers
	}
	servers = append(servers, coldIncrementalReloadedView(t, f, ws))
	var lock sync.Mutex
	for _, server := range servers {
		server.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error {
			lock.Lock()
			defer lock.Unlock()
			return apply()
		}))
	}
	return servers
}

// Two servers record failures at the retention limit while the webhook is
// edited and then deleted.
func TestWebhookFailuresShareRetention(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	hook := domain.Webhook{ID: "webhook_shared", Enabled: true, URL: "https://example.test/event", TeamRestriction: "all", CreatorID: f.data.Viewer.ID}
	seedWebhookHealthForBounds(t, f, ws, hook)
	servers := webhookServers(t, f, ws)
	record := func(repo *SQLiteStore, id string) error {
		return repo.RecordWebhookDeliveryFailure(t.Context(), ws, domain.WebhookFailureEvent{ID: id, WebhookID: hook.ID, CreatedAt: time.Now().UTC()}, 503)
	}
	// IDs grow with time, as generated ones do.
	for i := range webhookFailureWriteRetention {
		if err := record(servers[0], fmt.Sprintf("1-first-%03d", i)); err != nil {
			t.Fatal(err)
		}
	}
	const writers, each = 6, 8
	concurrently := func(prefix string, between func() error) {
		t.Helper()
		var group sync.WaitGroup
		errs := make(chan error, writers*each+1)
		for w := range writers {
			group.Go(func() {
				for i := range each {
					if err := record(servers[w%len(servers)], fmt.Sprintf("%s-%d-%d", prefix, w, i)); err != nil {
						errs <- fmt.Errorf("%s failure %d of writer %d: %w", prefix, i, w, err)
					}
				}
			})
		}
		group.Go(func() {
			if err := between(); err != nil {
				errs <- fmt.Errorf("%s: %w", prefix, err)
			}
		})
		group.Wait()
		close(errs)
		for err := range errs {
			t.Error(err)
		}
	}
	concurrently("2-edited", func() error {
		return servers[0].MutateWorkspace(WithColdWork(t.Context(), "webhook settings"), ws, "webhook.updated", hook.ID, nil, func(data *domain.Bootstrap) error {
			data.Webhooks[slices.IndexFunc(data.Webhooks, func(item domain.Webhook) bool { return item.ID == hook.ID })].Name = "Edited"
			return nil
		})
	})
	if rows := scaleWebhookFailureRows(t, servers[0], ws, "webhookFailureEvents"); len(rows) != webhookFailureWriteRetention {
		t.Fatalf("kept %d failures, want %d", len(rows), webhookFailureWriteRetention)
	}
	concurrently("3-deleted", func() error { return deleteWebhookRows(t.Context(), servers[0], ws, hook.ID, false, func() {}) })
	if rows := scaleWebhookFailureRows(t, servers[0], ws, "webhookFailureEvents"); len(rows) != 0 {
		t.Fatalf("the deleted webhook kept %d failures", len(rows))
	}
}

func TestWebhookEditReservesSQLiteWriterOnRetry(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "sqlite" {
		t.Skip("SQLite writer promotion")
	}
	f, _, ws := coldIncrementalFixture(t)
	hook := domain.Webhook{ID: "webhook_retry", Enabled: true, URL: "https://example.test/event", TeamRestriction: "all", CreatorID: f.data.Viewer.ID}
	seedWebhookHealthForBounds(t, f, ws, hook)
	editor := coldIncrementalReloadedView(t, f, ws)
	ctx := t.Context()
	probe, err := f.db.DB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if _, err := probe.ExecContext(ctx, `PRAGMA busy_timeout=0`); err != nil {
		t.Fatal(err)
	}
	defer probe.ExecContext(ctx, `PRAGMA busy_timeout=5000`)

	// The edit has read its metadata rows before it reads the root.
	// Commit a failure at that point, then check who owns the next write.
	failure := domain.WebhookFailureEvent{ID: "failed-once", WebhookID: hook.ID, CreatedAt: time.Now().UTC()}
	var attempts int
	var probeErr error
	var done chan error
	publish := make(chan struct{})
	edit := WithSQLStatementObserver(WithColdWork(ctx, "webhook settings"), func(query string) {
		if query != "SELECT workspace_id,data FROM workspace_states WHERE workspace_key=?" {
			return
		}
		attempts++
		switch attempts {
		case 1:
			// The worker commits before taking writeMu for publication.
			// Hold it there so event numbering cannot race the probe.
			committed := make(chan struct{})
			prior := f.db.commitHooks.Swap(&commitHooks{afterCommit: func(tx *sqlTx) {
				if tx.metadataWritten {
					close(committed)
					<-publish
				}
			}})
			defer f.db.commitHooks.Store(prior)
			done = make(chan error, 1)
			go func() {
				handled, err := editor.tryWebhookFailure(ctx, ws, failure, 503)
				if !handled {
					err = fmt.Errorf("failure writer declined: %v", err)
				}
				done <- err
			}()
			select {
			case <-committed:
			case err := <-done:
				t.Fatalf("failure writer returned before commit: %v", err)
			}
		case 2:
			_, probeErr = probe.ExecContext(ctx, `UPDATE workspace_memberships SET last_seen_at=? WHERE workspace_id=? AND user_id=?`,
				formatStoredTime(failure.CreatedAt), f.data.Workspace.ID, f.data.Viewer.ID)
		}
	})
	err = editor.MutateWorkspace(edit, ws, "webhook.updated", hook.ID, nil, func(data *domain.Bootstrap) error {
		data.Webhooks[0].Name = "Edited"
		return nil
	})
	close(publish)
	if done != nil {
		if workerErr := <-done; workerErr != nil {
			t.Fatal(workerErr)
		}
	}
	if err != nil || attempts != 2 || !sqliteBusy(probeErr) {
		t.Fatalf("edit after %d attempts: %v, competing writer: %v", attempts, err, probeErr)
	}
	if updated, err := editor.WebhookForDelivery(ctx, ws, hook.ID); err != nil || updated.Name != "Edited" {
		t.Fatalf("stored webhook name=%q: %v", updated.Name, err)
	}
	if rows := scaleWebhookFailureRows(t, editor, ws, "webhookFailureEvents"); len(rows) != 1 || rows[0][0] != failure.ID {
		t.Fatal("expected the concurrent failure to be retained once")
	}
	if got := webhookHealthCounts(t, f, ws, hook.ID).updates; got != 1 {
		t.Fatalf("stored webhook edits=%d, want 1", got)
	}
}

// A failure recorded after the deletion has read the workspace is deleted
// with its webhook too, or not recorded.
func TestWebhookDeletionTakesConcurrentFailure(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	hook := domain.Webhook{ID: "webhook_gone", Enabled: true, URL: "https://example.test/event", TeamRestriction: "all", CreatorID: f.data.Viewer.ID}
	seedWebhookHealthForBounds(t, f, ws, hook)
	servers := webhookServers(t, f, ws)
	view := servers[len(servers)-1]
	record := func(id string) error {
		return view.RecordWebhookDeliveryFailure(t.Context(), ws, domain.WebhookFailureEvent{ID: id, WebhookID: hook.ID, CreatedAt: time.Now().UTC()}, 503)
	}
	if err := record("before"); err != nil {
		t.Fatal(err)
	}
	done, once := make(chan error, 1), sync.Once{}
	err := deleteWebhookRows(t.Context(), servers[0], ws, hook.ID, false, func() {
		once.Do(func() {
			go func() { done <- record("during") }()
			select {
			case err := <-done:
				done <- err
			case <-time.After(2 * time.Second):
				// It is recorded, or waits for the deletion's locks.
			}
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if rows := scaleWebhookFailureRows(t, view, ws, "webhookFailureEvents"); len(rows) != 0 {
		t.Fatalf("the deleted webhook kept %d failures", len(rows))
	}
}

// The deletion waits for a failure that holds the webhook, then finds it.
func TestWebhookDeletionWaitsForFailure(t *testing.T) {
	for _, scoped := range []bool{false, true} {
		t.Run(fmt.Sprintf("scoped=%t", scoped), func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			if f.dialect == "sqlite" {
				t.Skip("one transaction writes at a time")
			}
			hook := domain.Webhook{ID: "webhook_waited", Enabled: true, URL: "https://example.test/event", TeamRestriction: "all", CreatorID: f.data.Viewer.ID}
			seedWebhookHealthForBounds(t, f, ws, hook)
			servers := webhookServers(t, f, ws)
			record := func(ctx context.Context, id string) error {
				return servers[1].RecordWebhookDeliveryFailure(ctx, ws, domain.WebhookFailureEvent{ID: id, WebhookID: hook.ID, CreatedAt: time.Now().UTC()}, 503)
			}
			if err := record(t.Context(), "1-before"); err != nil {
				t.Fatal(err)
			}
			held, release, once := make(chan struct{}), make(chan struct{}), sync.Once{}
			recorded, deleted := make(chan error, 1), make(chan error, 1)
			go func() {
				// Its locks precede its first write.
				recorded <- record(WithSQLStatementObserver(t.Context(), func(q string) {
					if strings.Contains(q, "INSERT INTO workspace_metadata_records") {
						once.Do(func() { close(held); <-release })
					}
				}), "2-during")
			}()
			select {
			case <-held:
			case err := <-recorded:
				t.Fatalf("the failure was not held: %v", err)
			}
			finished := make(chan struct{})
			go func() {
				deleted <- deleteWebhookRows(t.Context(), servers[0], ws, hook.ID, scoped, func() {})
				close(finished)
			}()
			waited := awaitRowLockWait(t, f.SQLiteStore, finished)
			close(release)
			if err := errors.Join(<-recorded, <-deleted); err != nil || !waited {
				t.Fatalf("deletion waited=%t: %v", waited, err)
			}
			if rows := scaleWebhookFailureRows(t, f.SQLiteStore, ws, "webhookFailureEvents"); len(rows) != 0 {
				t.Fatalf("the deleted webhook kept %d failures", len(rows))
			}
		})
	}
}

func TestWebhookRefreshOutsideLocks(t *testing.T) {
	for _, operation := range []string{"failure", "disable"} {
		for _, mode := range []string{"current", "delta", "no-base", "coordinator-race", "cancel"} {
			t.Run(operation+"/"+mode, func(t *testing.T) {
				f, _, ws := coldIncrementalFixture(t)
				now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
				since := now.Add(-24 * time.Hour)
				hook := domain.Webhook{ID: "webhook_refresh", Enabled: true, URL: "https://example.test/event", TeamRestriction: "all", FailingSince: &since, CreatorID: f.data.Viewer.ID}
				seedWebhookHealthForBounds(t, f, ws, hook)
				view := coldIncrementalReloadedView(t, f, ws)
				if mode == "delta" || mode == "no-base" || mode == "cancel" {
					writerPeerChange(t, f, ws, 1)
				}
				if mode == "current" || mode == "no-base" || mode == "cancel" {
					forgetColdPublications(view.metadataResidency, ws)
				}

				var coordinated bool
				var attempts, callbacks, scans int
				view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, key string, apply func() error) error {
					attempts++
					if key != ws {
						t.Fatal("changed workspace")
					}
					if mode == "coordinator-race" && attempts == 1 {
						// A recovery commits between preflight and lock acquisition.
						peer := coldIncrementalReloadedView(t, f, ws)
						if handled, err := peer.TryWebhookHealth(t.Context(), ws, hook.ID, nil); err != nil || !handled {
							t.Fatalf("peer recovery handled=%v err=%v", handled, err)
						}
					}
					coordinated = true
					defer func() { coordinated = false }()
					return apply()
				}))
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				ctx = WithSQLStatementObserver(ctx, func(q string) {
					if !strings.Contains(q, "FROM workspace_metadata_records r LEFT JOIN record_versions v") {
						return
					}
					scans++
					if coordinated || !view.writeMu.TryLock() {
						t.Error("version directory scanned under coordinator or write lock")
					} else {
						view.writeMu.Unlock()
					}
					if mode == "cancel" {
						cancel()
					}
				})
				var events, realtime []string
				view.SetWebhookSink(func(_ string, e domain.DomainEvent) {
					if coordinated {
						t.Error("published under coordinator")
					}
					events = append(events, e.ID)
				})
				view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { realtime = append(realtime, e.ID) })
				var err error
				// The network databases share a global audit primary key across
				// these otherwise independent workspace fixtures.
				notificationID := idgen.New("refresh-disable-")
				eventType := "webhook.delivery_failed"
				if operation == "failure" {
					err = view.RecordWebhookDeliveryFailure(ctx, ws, domain.WebhookFailureEvent{ID: "refresh-failure", WebhookID: hook.ID, CreatedAt: now}, 503)
				} else {
					eventType = "webhook.auto_disabled"
					disable := scaleDisableMutation(hook.ID, notificationID, now, nil)
					err = view.MutateFailingWebhookDisable(ctx, ws, hook.ID, func(b *domain.Bootstrap) error {
						callbacks++
						if !coordinated || len(b.Webhooks) != 1 || b.Webhooks[0].ID != hook.ID {
							t.Fatal("unexpected callback context")
						}
						if b.Webhooks[0].FailingSince == nil {
							return ErrNoMutation
						}
						return disable(b)
					})
				}
				wantAttempts, wantCallbacks, wantEvents := 1, 0, 1
				if operation == "disable" {
					wantCallbacks = 1
				} else {
					// A failure takes no workspace lock, so nothing races it there.
					wantAttempts = 0
				}
				switch mode {
				case "cancel":
					if operation == "failure" {
						break
					}
					wantAttempts, wantCallbacks, wantEvents = 0, 0, 0
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("expected cancellation, got %v", err)
					}
				case "coordinator-race":
					if operation == "disable" {
						wantAttempts, wantEvents = 2, 0
					}
				}
				if (operation == "failure" || mode != "cancel") && err != nil {
					t.Fatal(err)
				}
				if (scans == 0) != (mode == "current" || operation == "failure") || attempts != wantAttempts || callbacks != wantCallbacks {
					t.Fatalf("scans=%d attempts=%d callbacks=%d", scans, attempts, callbacks)
				}
				var count int
				var id string
				if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*), COALESCE(MAX(id),'') FROM domain_events WHERE workspace_id=? AND event_type=? AND aggregate_id=?", f.data.Workspace.ID, eventType, hook.ID).Scan(&count, &id); err != nil {
					t.Fatal(err)
				}
				if count != wantEvents || len(events) != count || len(realtime) != count || count == 1 && (events[0] != id || realtime[0] != id) {
					t.Fatalf("stored=%d id=%q events=%v realtime=%v", count, id, events, realtime)
				}
				if operation == "disable" {
					var auditCount int
					if err := f.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM audit_events WHERE workspace_id=? AND id=?", f.data.Workspace.ID, notificationID+"-audit").Scan(&auditCount); err != nil || auditCount != wantEvents {
						t.Fatalf("stored audits=%d, want %d: %v", auditCount, wantEvents, err)
					}
				}
				got, err := view.WebhookForDelivery(t.Context(), ws, hook.ID)
				if err != nil || got.Enabled != (operation == "failure" || wantEvents == 0) || (got.FailingSince == nil) != (operation == "disable" && mode == "coordinator-race") {
					t.Fatalf("unexpected webhook state enabled=%v since=%v err=%v", got.Enabled, got.FailingSince, err)
				}
				if operation == "failure" {
					rows := scaleWebhookFailureRows(t, view, ws, "webhookFailureEvents")
					if len(rows) != 1 || !strings.Contains(fmt.Sprintf("%s", rows[0]), "refresh-failure") {
						t.Fatalf("unexpected failures %s", rows)
					}
				}
			})
		}
	}
}
