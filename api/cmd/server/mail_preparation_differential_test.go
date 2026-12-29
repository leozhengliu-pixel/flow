package main

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestMailPreparationDifferential(t *testing.T) {
	useProductionAggregateLookups(t)
	for _, mode := range []string{"immediate", "digest", "overlap", "interrupted", "oversized", "hidden content"} {
		t.Run(mode, func(t *testing.T) {
			p := newMailRecoveryPeers(t)
			p.peers.deafen[1]()
			_, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Reader", idgen.New("reader-")+"@example.test", "member")
			open := p.issue(t, "Visible entry", "public", p.data.Viewer)
			hidden := p.issue(t, noticeMarker, "private", p.data.Viewer)
			status := "digest"
			if mode == "immediate" {
				status = "pending"
			}
			at := time.Now().UTC().Add(-time.Hour)
			var original []domain.NotificationDelivery
			p.seed(t, func(data *domain.Bootstrap) {
				data.WorkspaceSettings.HIPAACompliance = mode == "hidden content"
				data.Notifications, data.NotificationDeliveries = nil, nil
				for i, issue := range []string{open.ID, hidden.ID, "missing-issue", open.ID, open.ID} {
					id := fmt.Sprintf("mail-source-%d", i)
					n := domain.Notification{ID: id, IssueID: issue, RecipientID: user.ID, Type: "comment", SourceType: "issue", SourceID: issue, Actor: p.data.Viewer, CreatedAt: at, UpdatedAt: at}
					if i == 1 && mode == "oversized" {
						n.Text = strings.Repeat("x", 3<<20)
					}
					if i != 3 {
						data.Notifications = append(data.Notifications, n)
					}
					data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{ID: "delivery-" + id, NotificationID: id, RecipientID: user.ID, Channel: "email", Status: status, CreatedAt: at, UpdatedAt: at})
				}
				original = append([]domain.NotificationDelivery(nil), data.NotificationDeliveries...)
			})
			if err := p.peers.stores[1].ReloadWorkspace(t.Context(), p.workspace); err != nil {
				t.Fatal(err)
			}
			cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
			cfg.Path = p.peers.sqlitePath
			reader := &scaleDatabase{config: cfg}
			defer reader.sqlDB(t).Close()
			db := &scaleTriageWriterFixture{reader: reader}
			sources := func() [][][]any {
				return [][][]any{
					db.rows(t, "SELECT id,version,data FROM issue_records WHERE workspace_key=? ORDER BY id", p.workspace),
					db.rows(t, "SELECT kind,resource_id,id,record_version,data FROM workspace_content_records WHERE workspace_key=? AND kind<>'delivery' ORDER BY kind,resource_id,id", p.workspace),
					db.rows(t, "SELECT id,event_type,aggregate_id,payload,previous_values FROM domain_events WHERE workspace_id=? ORDER BY id", p.data.Workspace.ID),
				}
			}
			before := sources()
			var control []any
			for _, paged := range []bool{false, true} {
				ctx := t.Context()
				if !paged {
					// An empty bootstrap context keeps the point reader without
					// pinning a transaction across the scheduler's writes.
					ctx = (&store.GeneralBootstrapRead{}).Context(ctx)
				} else {
					for _, d := range original {
						if err := p.repository.MutateNotificationDelivery(ctx, p.workspace, d.ID, func(item *domain.NotificationDelivery) error { *item = d; return nil }); err != nil {
							t.Fatal(err)
						}
					}
				}
				var services [2]*server
				var sinks [2]*mailSink
				for i, repo := range p.peers.stores {
					view, err := repo.BoundedMetadataViewForWorkspacesForTesting(ctx, p.workspace)
					if err != nil {
						t.Fatal(err)
					}
					if mode == "oversized" {
						defer view.SetMetadataWorkLimitForTesting(80 << 20)()
					}
					mailer, sink := newSinkMailer(t)
					services[i], sinks[i] = &server{store: view, mailer: mailer}, sink
				}
				dispatch := func(ctx context.Context, i int) {
					if mode == "immediate" {
						services[i].dispatchNotificationEmails(ctx, p.workspace)
					} else {
						services[i].dispatchNotificationDigests(ctx, p.workspace, time.Now().UTC())
					}
				}
				var page, point int
				observation := store.WithSQLStatementObserver(ctx, func(q string) {
					if mailSQLGroup(q) == "notification-length" {
						if strings.Contains(q, "id IN (") {
							page++
						} else {
							point++
						}
					}
					// Stop at the last live claim check, after commit and before transport.
					if mode == "interrupted" && strings.HasPrefix(q, "SELECT d.id FROM workspace_content_records d") {
						panic("stop before transport")
					}
				})
				switch mode {
				case "overlap":
					// Hold the peer after it read the same due rows. Its stale
					// snapshot must still lose every claim to the first server.
					ready, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
					peer := store.WithSQLStatementObserver(ctx, func(q string) {
						if mailSQLGroup(q) == "notification-length" && ready != nil {
							ch := ready
							ready = nil
							close(ch)
							<-resume
						}
					})
					started := ready
					go func() { defer close(done); dispatch(peer, 1) }()
					select {
					case <-started:
					case <-done:
						t.Fatal("peer never prepared a notification")
					}
					dispatch(observation, 0)
					close(resume)
					<-done
				case "interrupted":
					func() {
						defer func() {
							if r := recover(); r != "stop before transport" {
								t.Fatalf("unexpected interruption: %v", r)
							}
						}()
						dispatch(observation, 0)
					}()
					claims := db.rows(t, "SELECT id FROM workspace_content_records WHERE workspace_key=? AND status='delivering' AND kind='delivery' ORDER BY id", p.workspace)
					if len(claims) != 2 {
						t.Fatalf("expected two live claims, got %v", claims)
					}
					if err := services[1].recoverNotificationMail(ctx, p.workspace, time.Now().UTC().Add(time.Minute)); err != nil {
						t.Fatal(err)
					}
					dispatch(ctx, 1)
				default:
					dispatch(observation, 0)
				}
				if paged && page == 0 || !paged && (point != len(original) || page != 0) {
					t.Fatalf("paged=%t: %d page and %d point preflights", paged, page, point)
				}
				if !reflect.DeepEqual(before, sources()) {
					t.Fatal("mail changed issue versions, history, notifications or events")
				}
				if len(sinks[1].take()) != 0 {
					t.Fatal("second server sent another message")
				}
				var messages []mailMessage
				for _, m := range sinks[0].take() {
					if strings.Contains(m.text+m.html, noticeMarker) || (mode == "hidden content") == strings.Contains(m.text, "Visible entry") {
						t.Error("unexpected display policy")
					}
					messages = append(messages, mailMessage{To: m.header.Get("To"), ReplyTo: m.header.Get("Reply-To"), Subject: mailSubject(t, m), Text: m.text, HTML: m.html, ListUnsubscribe: m.header.Get("List-Unsubscribe"), OneClick: m.header.Get("List-Unsubscribe-Post") != ""})
				}
				want := 1
				if mode == "immediate" {
					want = 2
				} else if mode == "interrupted" {
					want = 0
				}
				if len(messages) != want {
					t.Fatalf("got %d messages, want %d", len(messages), want)
				}
				effects := scaleHotDeliveryEffects(t, p.repository, p.workspace)
				if len(effects) != len(original) {
					t.Fatalf("got %d deliveries", len(effects))
				}
				for i, d := range original {
					row := effects[d.ID].([]any)
					switch {
					case mode == "oversized" && i == 1:
						if row[3] != status || row[4] != 0 {
							t.Error("deferred row changed")
						}
					case i > 0 && i < 4:
						if row[3] != "failed" || row[5] != errNotificationNoAccess || row[7] != false {
							t.Errorf("unexpected refusal for %d: %v", i, row)
						}
					case mode == "interrupted":
						if row[3] != "failed" || row[4] != 1 || row[5] != store.InterruptedDeliveryMessage || row[7] != false {
							t.Errorf("unexpected recovery: %v", row)
						}
					default:
						if row[3] != "delivered" || row[4] != 1 {
							t.Errorf("unexpected delivery: %v", row)
						}
					}
				}
				rows := coldSettingsRows(t, notificationsFixture{reader: reader}, "SELECT id,owner_id,parent_id,status,next_attempt_at,record_version,data FROM workspace_content_records WHERE workspace_key=? AND kind='delivery' ORDER BY id", p.workspace, 6)
				result := []any{messages, effects, coldSettingsNormalize(t, rows, "", at.Add(time.Minute), time.Now().UTC())}
				if !paged {
					control = result
				} else if !reflect.DeepEqual(control, result) {
					t.Fatal("messages or persisted deliveries differ from point reads")
				}
			}
		})
	}
}
