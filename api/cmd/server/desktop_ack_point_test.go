package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func desktopAckSeed(t *testing.T, f scalePlatformFixture, viewer string) {
	t.Helper()
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "desktop.seed", "", nil, func(data *domain.Bootstrap) error {
		data.NotificationDeliveries = []domain.NotificationDelivery{
			{ID: "ack-z", RecipientID: viewer, Channel: "desktop", NotificationID: "a", Status: "pending", Error: "keep", Attempts: 2, CreatedAt: at, UpdatedAt: at},
			{ID: "ack-a", RecipientID: viewer, Channel: "desktop", NotificationID: "z", Status: "delivered", AcknowledgedAt: &at, DeliveredAt: &at, CreatedAt: at, UpdatedAt: at},
			{ID: "ack-b", RecipientID: viewer, Channel: "desktop", NotificationID: "z", Status: "failed", CreatedAt: at, UpdatedAt: at},
			{ID: "ack-other", RecipientID: "other", Channel: "desktop", NotificationID: "other", Status: "pending", CreatedAt: at, UpdatedAt: at},
			{ID: "ack-foreign", RecipientID: "other", Channel: "desktop", NotificationID: "a", Status: "pending", CreatedAt: at, UpdatedAt: at},
			{ID: "ack-chat", RecipientID: viewer, Channel: "chat", NotificationID: "a", Status: "pending", CreatedAt: at, UpdatedAt: at},
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func desktopAckRows(t *testing.T, repo *store.SQLiteStore, workspace string) []domain.NotificationDelivery {
	t.Helper()
	data, ok := repo.BootstrapFor(workspace)
	if !ok || len(data.NotificationDeliveries) != 6 {
		t.Fatal("missing deliveries")
	}
	return data.NotificationDeliveries
}

func desktopAckContext(t *testing.T, f scalePlatformFixture, legacy bool) context.Context {
	t.Helper()
	if legacy {
		// Use the same router and authentication with the installed fallback.
		return context.WithValue(t.Context(), writeAdmissionKey{}, &writeAdmission{rule: routeWriteModes[desktopAckPattern], installed: true, workspaceID: f.data.Workspace.ID})
	}
	return t.Context()
}

func TestDesktopAcknowledgementDifferential(t *testing.T) {
	f := notificationsSetup(t)
	if err := f.service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	repo, ws, viewer := f.repository, f.data.Workspace.URLKey, f.data.Viewer.ID
	ids := []string{"z", "a", "a", "missing", "other"}
	for i := range 210 {
		ids = append(ids, fmt.Sprintf("middle-%d", i))
	}
	for _, tc := range []struct {
		name    string
		ids     []string
		updated int
	}{
		{"selected", ids[:5], 3}, {"one-batch", ids[:200], 3}, {"over-limit", ids[:201], 3}, {"multiple-batches", ids, 3},
		{"no-match", []string{"other", "missing"}, 0}, {"empty", []string{}, 0}, {"nil", nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var want [2]any
			for _, legacy := range []bool{true, false} {
				desktopAckSeed(t, f.scalePlatformFixture, viewer)
				// Exercise a nonempty webhook diff against the signed-in account.
				if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "desktop.display", "", nil, func(data *domain.Bootstrap) error {
					for i := range data.Users {
						if data.Users[i].ID == viewer {
							data.Users[i].DisplayName = "Earlier display"
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				// Only the first acknowledgement should refresh the directory.
				for i := range want {
					got := desktopAckStep(t, f, tc.ids, tc.updated, legacy, i == 0)
					if legacy {
						want[i] = got
					} else if !reflect.DeepEqual(want[i], got) {
						t.Fatalf("acknowledgement %d differs in response, rows, journal or publications", i+1)
					}
				}
			}
		})
	}
}

func desktopAckStep(t *testing.T, f notificationsFixture, ids []string, updated int, legacy, stale bool) any {
	t.Helper()
	repo, ws, viewer := f.repository, f.data.Workspace.URLKey, f.data.Viewer.ID
	before := desktopAckRows(t, repo, ws)
	prior, err := repo.Events(t.Context(), viewer)
	if err != nil {
		t.Fatal(err)
	}
	head := journalHead(t, repo, f.data.Workspace.ID)
	versions := map[store.RecordKey]int{}
	rows := f.reader.query(t, "SELECT field,record_key,version FROM record_versions WHERE workspace_key=?", ws)
	for rows.Next() {
		var key store.RecordKey
		var version int
		if err := rows.Scan(&key.Kind, &key.ID, &version); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		versions[key] = version
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	var hooks []domain.DomainEvent
	var live []domain.RealtimeEvent
	repo.SetWebhookSink(func(_ string, e domain.DomainEvent) { hooks = append(hooks, e) })
	repo.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { live = append(live, e) })
	ctx := desktopAckContext(t, f.scalePlatformFixture, legacy)
	var attempted, full atomic.Bool
	var selected, locks int
	var locked []string
	ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		if strings.Contains(q, "FROM issue_records_migrations WHERE") && strings.Contains(q, "FROM workspace_states WHERE") {
			attempted.Store(true)
		}
		if strings.Contains(q, "FROM issue_records WHERE") {
			full.Store(true)
		}
		if strings.Contains(q, "FROM workspace_content_records") && strings.Contains(q, "parent_id IN") {
			selected++
		}
		if strings.HasPrefix(q, "SELECT id,data,record_version FROM workspace_content_records") {
			locks++
			for _, id := range args[3:] {
				locked = append(locked, id.(string))
			}
		}
	})
	start := time.Now()
	w := desktopAckRequest(t, ctx, f.scalePlatformFixture, f.host.Config.Handler, f.admin, ids)
	end := time.Now()
	repo.SetWebhookSink(nil)
	repo.SetRealtimeSink(nil)
	fallback := legacy || stale || len(ids) > 200
	if attempted.Load() != (!legacy && len(ids) <= 200) {
		t.Fatalf("legacy=%v request IDs=%d point attempt=%v", legacy, len(ids), attempted.Load())
	}
	if full.Load() != fallback || fallback && (selected != 0 || locks != 0) {
		t.Fatalf("legacy=%v stale=%v full=%v selections=%d locks=%d", legacy, stale, full.Load(), selected, locks)
	}
	if !fallback && (selected > 1 || len(ids) > 0 && selected != 1 || locks > 1 || !slices.Equal(locked, []string{"ack-a", "ack-b", "ack-z"}[:updated])) {
		t.Fatalf("selections=%d locks=%d delivery order=%q", selected, locks, locked)
	}
	events, err := repo.Events(t.Context(), viewer)
	if err != nil || len(events) != len(prior)+1 || len(hooks) != 1 || len(live) != 1 || w.Code != 204 || w.Body.Len() != 0 {
		t.Fatalf("status=%d events=%d webhook=%d realtime=%d err=%v", w.Code, len(events)-len(prior), len(hooks), len(live), err)
	}
	saved := events[len(events)-1]
	if (len(hooks[0].PreviousValues) != 0) != stale || saved.ID != hooks[0].ID || saved.ID != live[0].ID || saved.Type != "notification.desktop_acknowledged" || saved.AggregateID != viewer {
		t.Fatal("unexpected profile change or publication")
	}
	after := desktopAckRows(t, repo, ws)
	changed := 0
	for i, d := range after {
		if reflect.DeepEqual(before[i], d) {
			continue
		}
		if d.RecipientID != viewer || d.Channel != "desktop" || !slices.Contains(ids, d.NotificationID) || d.Status != "delivered" || d.AcknowledgedAt == nil || d.DeliveredAt == nil || !d.DeliveredAt.Equal(d.UpdatedAt) || !d.AcknowledgedAt.Equal(d.UpdatedAt) || d.UpdatedAt.Before(start) || d.UpdatedAt.After(end) {
			t.Fatal("unexpected delivery change", d.ID)
		}
		d.UpdatedAt, d.AcknowledgedAt, d.DeliveredAt = before[i].UpdatedAt, before[i].AcknowledgedAt, before[i].DeliveredAt
		after[i] = d
		before[i].Status = "delivered"
		changed++
	}
	if changed != updated || !reflect.DeepEqual(before, after) {
		t.Fatal("unexpected delivery fields or count", changed)
	}
	// The two runs start at different record versions. Compare each increment.
	seq, err := repo.RecordJournalEventSeq(t.Context(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	page, err := repo.ReadCommittedChanges(t.Context(), f.data.Workspace.ID, head, 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(page.Transactions, func(c store.CommittedChange) bool { return c.Seq == seq })
	if index < 0 {
		t.Fatal("missing acknowledgement journal entry")
	}
	change := page.Transactions[index]
	user := store.RecordKey{Kind: "users", ID: viewer}
	var refreshed bool
	for i, delta := range change.Records {
		version, err := strconv.Atoi(delta.Version)
		if err != nil || version != versions[delta.Key]+1 || delta.Deleted {
			t.Fatal("unexpected journal delta", delta)
		}
		change.Records[i].Version = "1"
		refreshed = refreshed || delta.Key == user
	}
	if refreshed != stale {
		t.Fatalf("profile refresh=%v stale=%v", refreshed, stale)
	}
	for i, d := range after {
		if d.RecipientID == viewer && d.Channel == "desktop" && slices.Contains(ids, d.NotificationID) {
			after[i].AcknowledgedAt, after[i].DeliveredAt, after[i].UpdatedAt = nil, nil, time.Time{}
		}
	}
	return []any{w.Code, w.Body.String(), after, notificationsRows(t, repo, ws, user), change.Records, change.Invalidations, notificationsEvents(t, append(hooks, saved), live)}
}

func TestDesktopAcknowledgementConflict(t *testing.T) {
	f := notificationsSetup(t)
	ws := f.data.Workspace.URLKey
	desktopAckSeed(t, f.scalePlatformFixture, f.data.Viewer.ID)
	before := desktopAckRows(t, f.repository, ws)
	var want map[string]any
	for _, legacy := range []bool{true, false} {
		t.Run(fmt.Sprintf("legacy=%v", legacy), func(t *testing.T) {
			var commits, selections atomic.Int32
			ctx := store.WithSQLStatementObserver(desktopAckContext(t, f.scalePlatformFixture, legacy), func(q string) {
				if strings.Contains(q, "FROM workspace_content_records") && strings.Contains(q, "parent_id IN") {
					selections.Add(1)
				}
			})
			f.repository.SetWriteCommitForTesting(t, false, func() error {
				commits.Add(1)
				return store.ErrConcurrentWrite
			}, nil, false)
			w := desktopAckRequest(t, ctx, f.scalePlatformFixture, f.host.Config.Handler, f.admin, []string{"a"})
			if commits.Load() < 2 || !legacy && selections.Load() < 2 || w.Code != http.StatusConflict || w.Header().Get("Retry-After") != "" {
				t.Fatalf("commits=%d selections=%d status=%d retry=%q", commits.Load(), selections.Load(), w.Code, w.Header().Get("Retry-After"))
			}
			var answer map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil {
				t.Fatal(err)
			}
			// Every request has its own ID.
			delete(answer, "requestId")
			if legacy {
				want = answer
			} else if !reflect.DeepEqual(answer, want) {
				t.Fatalf("conflict response = %v, installed writer = %v", answer, want)
			}
			if !reflect.DeepEqual(before, desktopAckRows(t, f.repository, ws)) {
				t.Fatal("conflicting acknowledgement changed rows")
			}
		})
	}
}

func TestDesktopAcknowledgementDeliveryIDMismatch(t *testing.T) {
	f := notificationsSetup(t)
	if err := f.service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	repo, ws, viewer := f.repository, f.data.Workspace.URLKey, f.data.Viewer.ID
	desktopAckSeed(t, f.scalePlatformFixture, viewer)
	// Both deliveries belong to z. The matching row sorts before the migrated row.
	f.reader.key = ws
	metadataReloadSourceExec(t, f.reader, "UPDATE workspace_content_records SET id='ack-migrated' WHERE workspace_key=? AND kind='delivery' AND id='ack-b'", ws)
	before := desktopAckRows(t, repo, ws)
	head := journalHead(t, repo, f.data.Workspace.ID)
	prior, err := repo.Events(t.Context(), viewer)
	if err != nil {
		t.Fatal(err)
	}
	var locks, fallbacks atomic.Int32
	ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
		if strings.HasPrefix(q, "SELECT id,data,record_version FROM workspace_content_records") && len(args) == 5 && args[3] == "ack-a" && args[4] == "ack-migrated" {
			locks.Add(1)
		}
	})
	repo.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, apply func() error) error {
		fallbacks.Add(1)
		if locks.Load() != 1 {
			t.Fatalf("point locks before fallback = %d, want 1", locks.Load())
		}
		if journalHead(t, repo, f.data.Workspace.ID) != head || !reflect.DeepEqual(before, desktopAckRows(t, repo, ws)) {
			t.Fatal("journal or deliveries changed before the installed writer")
		}
		return apply()
	}))
	defer repo.SetWorkspaceCoordinator(nil)
	w := desktopAckRequest(t, ctx, f.scalePlatformFixture, f.host.Config.Handler, f.admin, []string{"z"})
	events, err := repo.Events(t.Context(), viewer)
	if err != nil || w.Code != http.StatusNoContent || fallbacks.Load() != 1 || len(events) != len(prior)+1 || events[len(prior)].Type != "notification.desktop_acknowledged" {
		t.Fatalf("status=%d fallbacks=%d events=%d err=%v", w.Code, fallbacks.Load(), len(events)-len(prior), err)
	}
	after := desktopAckRows(t, repo, ws)
	for _, id := range []string{"ack-a", "ack-b"} {
		if !slices.ContainsFunc(after, func(d domain.NotificationDelivery) bool {
			return d.ID == id && d.Status == "delivered" && d.AcknowledgedAt != nil && d.DeliveredAt != nil &&
				d.AcknowledgedAt.Equal(d.UpdatedAt) && d.DeliveredAt.Equal(d.UpdatedAt) && d.UpdatedAt.After(d.CreatedAt)
		}) {
			t.Fatal("missing acknowledgement", id)
		}
	}
}

func TestDesktopDeliveryRetryIDMismatch(t *testing.T) {
	f := notificationsSetup(t)
	if err := f.service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	repo, ws := f.repository, f.data.Workspace.URLKey
	desktopAckSeed(t, f.scalePlatformFixture, f.data.Viewer.ID)
	f.reader.key = ws
	metadataReloadSourceExec(t, f.reader, "UPDATE workspace_content_records SET id='ack-migrated' WHERE workspace_key=? AND kind='delivery' AND id='ack-b'", ws)

	for _, tc := range []struct {
		id       string
		status   int
		full     bool
		attempts int
	}{
		{"ack-b", http.StatusOK, true, 0},
		{"ack-z", http.StatusOK, false, 2},
		{"ack-unknown", http.StatusNotFound, true, 0},
	} {
		prior, err := repo.Events(t.Context(), tc.id)
		if err != nil {
			t.Fatal(err)
		}
		var direct, full atomic.Bool
		ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
			if strings.Contains(q, "kind='delivery' AND resource_id='' AND id IN") {
				direct.Store(true)
			}
			if strings.Contains(q, "FROM workspace_content_records WHERE workspace_key=? AND kind=? ORDER BY") && len(args) == 2 && args[1] == "delivery" {
				full.Store(true)
			}
		})
		r := scaleSmallReadRequest(f.scalePlatformFixture, "/api/notification-deliveries/"+tc.id+"/retry")
		r.Method = http.MethodPost
		w := httptest.NewRecorder()
		f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
		if w.Code != tc.status || !direct.Load() || full.Load() != tc.full {
			t.Fatalf("retry %s: status=%d direct=%v full=%v", tc.id, w.Code, direct.Load(), full.Load())
		}
		events, err := repo.Events(t.Context(), tc.id)
		if err != nil {
			t.Fatal(err)
		}
		if tc.status == http.StatusNotFound {
			if len(events) != len(prior) {
				t.Fatal("unexpected event for unknown delivery")
			}
			continue
		}
		if len(events) != len(prior)+1 || events[len(prior)].Type != "notification.delivery_retried" {
			t.Fatal("expected one retry event for", tc.id)
		}
		var result domain.NotificationDelivery
		if json.Unmarshal(w.Body.Bytes(), &result) != nil || result.ID != tc.id || result.Status != "pending" || result.Error != "" || result.Attempts != tc.attempts {
			t.Fatal("unexpected retry response for", tc.id)
		}
		if !slices.ContainsFunc(desktopAckRows(t, repo, ws), func(d domain.NotificationDelivery) bool {
			return d.ID == tc.id && d.Status == "pending" && d.Error == "" && d.Attempts == tc.attempts
		}) {
			t.Fatal("missing requeued delivery", tc.id)
		}
	}
}

func TestDesktopAcknowledgementManyDeliveries(t *testing.T) {
	f := notificationsSetup(t)
	ws, viewer := f.data.Workspace.URLKey, f.data.Viewer.ID
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "desktop.seed", "", nil, func(data *domain.Bootstrap) error {
		data.NotificationDeliveries = nil
		at := time.Now().UTC()
		for i := range 201 {
			data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{ID: fmt.Sprintf("ack-%03d", i), RecipientID: viewer, Channel: "desktop", NotificationID: "a", Status: "pending", CreatedAt: at, UpdatedAt: at})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var legacy, selected, locked atomic.Bool
	ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.Contains(q, "FROM issue_records WHERE") {
			legacy.Store(true)
		}
		if strings.Contains(q, "FROM workspace_content_records") && strings.Contains(q, "parent_id IN") {
			selected.Store(true)
		}
		if strings.HasPrefix(q, "SELECT id,data,record_version FROM workspace_content_records") {
			locked.Store(true)
		}
	})
	w := desktopAckRequest(t, ctx, f.scalePlatformFixture, f.host.Config.Handler, f.admin, []string{"a"})
	data, ok := f.repository.BootstrapFor(ws)
	if w.Code != 204 || !selected.Load() || !legacy.Load() || locked.Load() || !ok || len(data.NotificationDeliveries) != 201 {
		t.Fatalf("status=%d selected=%v legacy=%v point lock=%v rows=%d", w.Code, selected.Load(), legacy.Load(), locked.Load(), len(data.NotificationDeliveries))
	}
	for _, d := range data.NotificationDeliveries {
		if d.AcknowledgedAt == nil || d.Status != "delivered" {
			t.Fatal("missing acknowledgement", d.ID)
		}
	}
}

func TestDesktopAcknowledgementPeerRetry(t *testing.T) {
	p := newIssueUpdatePeers(t)
	if err := p.service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	desktopAckSeed(t, p.scalePlatformFixture, p.data.Viewer.ID)
	key := store.RecordKey{Kind: "notificationDeliveries", ID: `["","ack-z"]`}
	version := func(repo *store.SQLiteStore) int {
		v, deleted, err := repo.RecordVersion(t.Context(), p.workspace, key)
		n, parseErr := strconv.Atoi(v)
		if err != nil || deleted || parseErr != nil {
			t.Fatal("delivery version", v, deleted, err, parseErr)
		}
		return n
	}
	db := &scaleDatabase{config: p.config, key: p.workspace}
	t.Cleanup(func() {
		if db.reader != nil {
			_ = db.reader.Close()
		}
	})
	revision := func() int64 {
		rows := db.query(t, "SELECT COALESCE(SUM(revision),0) FROM workspace_cache_revisions WHERE workspace_key=? AND kind='issues'", p.workspace)
		defer rows.Close()
		var n int64
		if !rows.Next() || rows.Scan(&n) != nil {
			t.Fatal("content revision missing")
		}
		return n
	}
	head := journalHead(t, p.writer, p.data.Workspace.ID)
	prior, rev := version(p.writer), revision()
	var selected, commits, locks atomic.Int32
	p.installed.SetWorkspaceCoordinator(integrationOwnershipCoordinator(func(_ context.Context, _ string, apply func() error) error {
		locks.Add(1)
		return apply()
	}))
	defer p.installed.SetWorkspaceCoordinator(nil)
	p.installed.SetWriteCommitForTesting(t, false, func() error {
		if selected.Load() != 0 && commits.Add(1) == 1 {
			return store.ErrConcurrentWrite
		}
		return nil
	}, nil, false)
	var publications []domain.RealtimeEvent
	p.installed.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { publications = append(publications, e) })
	defer p.installed.SetRealtimeSink(nil)
	ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.Contains(q, "FROM workspace_content_records") && strings.Contains(q, "parent_id IN") {
			selected.Add(1)
		}
	})
	w := desktopAckRequest(t, ctx, p.scalePlatformFixture, p.peer, p.admin, []string{"a"})
	if w.Code != http.StatusNoContent || selected.Load() != 2 || commits.Load() < 2 || locks.Load() != 0 || len(publications) != 1 || p.refreshes.Load() != 0 {
		t.Fatalf("status=%d selections=%d commits=%d locks=%d publications=%d refreshes=%d", w.Code, selected.Load(), commits.Load(), locks.Load(), len(publications), p.refreshes.Load())
	}
	for _, repo := range []*store.SQLiteStore{p.installed, p.writer} {
		rows := desktopAckRows(t, repo, p.workspace)
		if version(repo) != prior+1 || !slices.ContainsFunc(rows, func(d domain.NotificationDelivery) bool {
			return d.ID == "ack-z" && d.Status == "delivered" && d.AcknowledgedAt != nil
		}) {
			t.Fatal("acknowledgement missing on replica")
		}
	}
	if revision() != rev+1 {
		t.Fatal("expected one committed content revision")
	}
	seq, err := p.writer.RecordJournalEventSeq(t.Context(), publications[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	page, err := p.writer.ReadCommittedChanges(t.Context(), p.data.Workspace.ID, head, 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := []store.RecordDelta{{Key: key, Version: strconv.Itoa(prior + 1)}}
	if !slices.ContainsFunc(page.Transactions, func(change store.CommittedChange) bool {
		return change.Seq == seq && reflect.DeepEqual(change.Records, want)
	}) {
		t.Fatal("journal does not pair event with the changed delivery")
	}
	w = desktopAckRequest(t, t.Context(), p.scalePlatformFixture, p.peer, p.admin, []string{"other"})
	if w.Code != 204 || len(publications) != 2 || revision() != rev+1 || version(p.writer) != prior+1 {
		t.Fatal("an unmatched acknowledgement should publish without changing content")
	}
}

func TestDesktopAcknowledgementAccess(t *testing.T) {
	p := newIssueUpdatePeers(t)
	if err := p.service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"logout", "removed", "suspended", "policy-change", "erased", "workspace-deleted"} {
		t.Run(mode, func(t *testing.T) {
			client, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Member", idgen.New("ack-")+"@example.test", "member", "edit-team")
			desktopAckSeed(t, p.scalePlatformFixture, user.ID)
			var checked, changed atomic.Bool
			ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
				if strings.Contains(q, "FROM workspace_states w CROSS JOIN record_journal_mode m") && strings.Contains(q, "LEFT JOIN auth_sessions s") {
					checked.Store(true)
					return
				}
				if !checked.Load() || !changed.CompareAndSwap(false, true) {
					return
				}
				var err error
				switch mode {
				case "logout":
					err = p.writer.Logout(t.Context(), sessionTokenOf(t, client, p.host.URL))
				case "removed":
					err = p.writer.RemoveMember(t.Context(), p.data.Workspace.ID, user.ID)
				case "suspended":
					err = p.writer.SuspendMember(t.Context(), p.data.Workspace.ID, user.ID)
				case "erased":
					err = p.writer.ErasePersonFromWorkspace(t.Context(), p.workspace, user.ID)
				case "workspace-deleted":
					err = p.writer.DeleteWorkspace(workspaceFixtureContext(t.Context()), p.workspace)
					if err == nil {
						p.resources.workspaces = slices.DeleteFunc(p.resources.workspaces, func(ws string) bool { return ws == p.workspace })
					}
				case "policy-change":
					err = p.writer.UpdateMemberRole(t.Context(), p.data.Workspace.ID, user.ID, "admin")
				}
				if err != nil {
					t.Error(err)
				}
			})
			w := desktopAckRequest(t, ctx, p.scalePlatformFixture, p.peer, client, []string{"a"})
			events, err := p.writer.Events(t.Context(), user.ID)
			if err != nil {
				t.Fatal(err)
			}
			wrote := slices.ContainsFunc(events, func(event domain.DomainEvent) bool { return event.Type == "notification.desktop_acknowledged" })
			allowed := mode == "policy-change"
			want := map[string]int{"logout": 401, "removed": 403, "suspended": 403, "erased": 403, "policy-change": 204, "workspace-deleted": 404}
			if !changed.Load() || wrote != allowed || w.Code != want[mode] {
				t.Fatalf("changed=%v status=%d wrote=%v", changed.Load(), w.Code, wrote)
			}
			if mode != "erased" && mode != "workspace-deleted" {
				rows := desktopAckRows(t, p.writer, p.workspace)
				if slices.ContainsFunc(rows, func(d domain.NotificationDelivery) bool { return d.ID == "ack-z" && d.AcknowledgedAt != nil }) != allowed {
					t.Fatal("delivery does not match access decision")
				}
			}
		})
	}
}

func TestDesktopAcknowledgementFallback(t *testing.T) {
	for _, shape := range []string{"unmigrated", "inline-users"} {
		t.Run(shape, func(t *testing.T) {
			f := notificationsSetup(t)
			ws := f.data.Workspace.URLKey
			f.reader.key = ws
			desktopAckSeed(t, f.scalePlatformFixture, f.data.Viewer.ID)
			if shape == "unmigrated" {
				metadataReloadSourceExec(t, f.reader, "DELETE FROM issue_records_migrations WHERE workspace_key=?", ws)
			} else if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "desktop.inline", "", nil, func(data *domain.Bootstrap) error {
				data.Users = append(data.Users, domain.User{ID: strings.Repeat("é", 96), Name: "Inline"})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			var legacy, point atomic.Bool
			ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
				if strings.Contains(q, "FROM issue_records WHERE") {
					legacy.Store(true)
				}
				if strings.Contains(q, "FROM workspace_content_records") && strings.Contains(q, "parent_id IN") {
					point.Store(true)
				}
			})
			w := desktopAckRequest(t, ctx, f.scalePlatformFixture, f.host.Config.Handler, f.admin, []string{"a"})
			if w.Code != 204 || !legacy.Load() || point.Load() || !slices.ContainsFunc(desktopAckRows(t, f.repository, ws), func(d domain.NotificationDelivery) bool {
				return d.ID == "ack-z" && d.Status == "delivered" && d.AcknowledgedAt != nil
			}) {
				t.Fatalf("status=%d legacy=%v point=%v", w.Code, legacy.Load(), point.Load())
			}
		})
	}
}
