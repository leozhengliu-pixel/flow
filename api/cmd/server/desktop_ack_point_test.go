package main

import (
	"context"
	"fmt"
	"net/http"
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
		{"selected", ids, 3}, {"no-match", []string{"other", "missing"}, 0}, {"empty", []string{}, 0}, {"nil", nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var want any
			for _, point := range []bool{false, true} {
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
				before := desktopAckRows(t, repo, ws)
				prior, err := repo.Events(t.Context(), viewer)
				if err != nil {
					t.Fatal(err)
				}
				var hooks []domain.DomainEvent
				var live []domain.RealtimeEvent
				repo.SetWebhookSink(func(_ string, e domain.DomainEvent) { hooks = append(hooks, e) })
				repo.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { live = append(live, e) })
				ctx := t.Context()
				if !point {
					// Use the same router and authentication with the installed fallback.
					ctx = context.WithValue(ctx, writeAdmissionKey{}, &writeAdmission{rule: routeWriteModes[desktopAckPattern], installed: true, workspaceID: f.data.Workspace.ID})
				}
				var attempted atomic.Bool
				var locked []string
				ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
					if strings.Contains(q, "FROM issue_records_migrations WHERE") && strings.Contains(q, "FROM workspace_states WHERE") {
						attempted.Store(true)
					}
					if point && strings.HasPrefix(q, "SELECT id,data,record_version FROM workspace_content_records") {
						for _, id := range args[3:] {
							locked = append(locked, id.(string))
						}
					}
				})
				start := time.Now()
				w := desktopAckRequest(t, ctx, f.scalePlatformFixture, f.host.Config.Handler, f.admin, tc.ids)
				end := time.Now()
				repo.SetWebhookSink(nil)
				repo.SetRealtimeSink(nil)
				if point && !slices.Equal(locked, []string{"ack-a", "ack-b", "ack-z"}[:tc.updated]) {
					t.Fatalf("delivery lock order %q", locked)
				}
				events, err := repo.Events(t.Context(), viewer)
				if err != nil || len(events) != len(prior)+1 || len(hooks) != 1 || len(live) != 1 || w.Code != 204 || w.Body.Len() != 0 || attempted.Load() != point {
					t.Fatalf("point=%v attempted=%v status=%d events=%d webhook=%d realtime=%d err=%v", point, attempted.Load(), w.Code, len(events)-len(prior), len(hooks), len(live), err)
				}
				saved := events[len(events)-1]
				if len(hooks[0].PreviousValues) == 0 || saved.ID != hooks[0].ID || saved.ID != live[0].ID || saved.Type != "notification.desktop_acknowledged" || saved.AggregateID != viewer {
					t.Fatal("publication does not match saved event")
				}
				after := desktopAckRows(t, repo, ws)
				changed := 0
				for i, d := range after {
					if reflect.DeepEqual(before[i], d) {
						continue
					}
					if d.RecipientID != viewer || d.Channel != "desktop" || !slices.Contains(tc.ids, d.NotificationID) || d.Status != "delivered" || d.AcknowledgedAt == nil || d.DeliveredAt == nil || !d.DeliveredAt.Equal(d.UpdatedAt) || !d.AcknowledgedAt.Equal(d.UpdatedAt) || d.UpdatedAt.Before(start) || d.UpdatedAt.After(end) {
						t.Fatal("unexpected delivery change", d.ID)
					}
					d.UpdatedAt, d.AcknowledgedAt, d.DeliveredAt = before[i].UpdatedAt, before[i].AcknowledgedAt, before[i].DeliveredAt
					after[i] = d
					before[i].Status = "delivered"
					changed++
				}
				if changed != tc.updated || !reflect.DeepEqual(before, after) {
					t.Fatal("unexpected delivery fields or count", changed)
				}
				got := []any{w.Code, w.Body.String(), after, notificationsEvents(t, append(hooks, saved), live)}
				if !point {
					want = got
				} else if !reflect.DeepEqual(want, got) {
					t.Fatal("point response, deliveries or publications differ from installed writer")
				}
			}
		})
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
