package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// queueMailVersion gives the same Inbox notice new content and queues its mail.
func (p *noticePeers) queueMailVersion(t *testing.T, id, title, format string, at time.Time) {
	t.Helper()
	p.seed(t, func(data *domain.Bootstrap) {
		i := slices.IndexFunc(data.Notifications, func(n domain.Notification) bool { return n.ID == id })
		if i < 0 {
			i = len(data.Notifications)
			data.Notifications = append(data.Notifications, domain.Notification{
				ID: id, RecipientID: p.data.Viewer.ID, Type: "announcement", Actor: p.data.Viewer, CreatedAt: at,
			})
		}
		n := &data.Notifications[i]
		n.Title, n.UpdatedAt = title, at
		n.OccurrenceCount++
		enqueueNotificationDeliveries(data, *n, domain.NotificationPreferences{
			Email: domain.NotificationChannelPreferences{Enabled: true}, EmailFormat: format,
		})
	})
}

func TestNotificationMailChecksContentSettingPerMessage(t *testing.T) {
	for _, mode := range []string{"single", "digest"} {
		t.Run(mode, func(t *testing.T) {
			p := newNoticePeers(t)
			p.peers.deafen[1]()
			_, reader := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Mail reader", idgen.New("mail-reader")+"@example.com", "member")
			issue := p.issue(t, noticeMarker, "public", p.data.Viewer)
			p.queue(t, reader, mode, issue)
			p.queue(t, p.data.Viewer, mode, issue)
			if err := p.peers.stores[1].ReloadWorkspace(t.Context(), p.workspace); err != nil {
				t.Fatal(err)
			}
			// Both recipients have the same content, in either dispatch order.
			mailer := p.peers.servers[1].mailer
			send := mailer.transport
			mailer.transport = func(from string, to []string, raw []byte) error {
				mailer.transport = send
				p.seed(t, func(data *domain.Bootstrap) { data.WorkspaceSettings.HIPAACompliance = true })
				return send(from, to, raw)
			}
			mail := p.send(t, 1, mode)
			if len(mail) != 2 || !strings.Contains(mail[0].text, noticeMarker) {
				t.Fatalf("expected two messages with details in the first, got %d", len(mail))
			}
			if mailSubject(t, mail[1]) != "Flow notification" || strings.Contains(mail[1].text+mail[1].html, noticeMarker) {
				t.Error("second message did not follow the updated content setting")
			}
		})
	}
}

func TestNotificationMailStoredContentSetting(t *testing.T) {
	for _, tc := range []struct {
		name, mode, stored string
		installed, hidden  bool
	}{
		{"missing with details", "single", "", false, false},
		{"missing with hidden details", "digest", "", true, true},
		{"changed to hidden", "single", " \ttrue\r\n", false, true},
		{"changed to visible", "digest", "\n false ", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newNoticePeers(t)
			p.peers.deafen[1]()
			p.seed(t, func(data *domain.Bootstrap) { data.WorkspaceSettings.HIPAACompliance = tc.installed })
			issue := p.issue(t, noticeMarker, "public", p.data.Viewer)
			notice := p.queue(t, p.data.Viewer, tc.mode, issue)[0]
			if err := p.peers.stores[1].ReloadWorkspace(t.Context(), p.workspace); err != nil {
				t.Fatal(err)
			}
			config := platformDatabaseFixtureScaleDatabaseConfig(t)
			config.Path = p.peers.sqlitePath
			if config.Driver == "postgresql" {
				config.Driver = "postgres"
			}
			db := scaleDB{DB: rtSQL(t, config), driver: config.Driver}
			defer db.Close()
			const where = " WHERE workspace_key=? AND field='workspaceSettings' AND record_key='hipaaCompliance'"
			query, args := "DELETE FROM workspace_metadata_records"+where, []any{p.workspace}
			if tc.stored != "" {
				query, args = "UPDATE workspace_metadata_records SET data=?"+where, []any{[]byte(tc.stored), p.workspace}
			}
			result, err := db.Exec(query, args...)
			if err != nil {
				t.Fatal(err)
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				t.Fatalf("changed %d settings rows: %v", n, err)
			}
			// Finish the direct SQL edit without refreshing the sender's settings.
			repairFixtureJournal(t, p.peers.stores[0])
			mail := p.send(t, 1, tc.mode)
			if len(mail) != 1 || (mailSubject(t, mail[0]) == "Flow notification") != tc.hidden ||
				strings.Contains(mail[0].text, noticeMarker) == tc.hidden || strings.Contains(mail[0].html, noticeMarker) == tc.hidden {
				delivery := p.delivery(t, notice.ID)
				t.Errorf("got %d messages, want one with hidden=%t, delivery status=%q error=%q", len(mail), tc.hidden, delivery.Status, delivery.Error)
			}
		})
	}
}

func TestNotificationDigestLiveIDVisits(t *testing.T) {
	const count = 1000
	deliveries := make([]domain.NotificationDelivery, count+1)
	items := make([]notificationEmailItem, len(deliveries))
	for i := range deliveries {
		id := fmt.Sprint(i)
		deliveries[i] = domain.NotificationDelivery{ID: id, Status: "delivering"}
		items[i].Title = id
	}
	visits := 0
	kept := liveDigestItems(deliveries, items, func(yield func(string) bool) {
		for i := count; i > 0; i-- {
			visits++
			if !yield(deliveries[i].ID) {
				return
			}
		}
	})
	if visits != count || len(kept) != count || deliveries[0].Status != "failed" {
		t.Fatalf("%d visits, %d items, stale status %q", visits, len(kept), deliveries[0].Status)
	}
	for i, item := range kept {
		if d := deliveries[i+1]; item.Title != d.ID || d.Status != "delivering" {
			t.Fatalf("unexpected item or status at %d", i)
		}
	}
}

func TestNotificationDigestChecksClaimsBeforeSend(t *testing.T) {
	for _, mode := range []string{"removed", "deleted notice", "refreshed", "reclaimed", "none left"} {
		t.Run(mode, func(t *testing.T) {
			p := newNoticePeers(t)
			p.peers.deafen[1]()
			viewer := p.data.Viewer
			first := p.issue(t, "Earlier entry", "public", viewer)
			second := p.issue(t, "Remaining entry", "public", viewer)
			notices := p.queue(t, viewer, "digest", first, second)
			if err := p.peers.stores[1].ReloadWorkspace(t.Context(), p.workspace); err != nil {
				t.Fatal(err)
			}
			// Change one entry on the other server during the recipient check,
			// when both claims have committed and the page has been collected.
			changed := false
			ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
				if changed || !strings.Contains(q, "FROM workspace_memberships m JOIN auth_users") {
					return
				}
				changed = true
				p.seed(t, func(data *domain.Bootstrap) {
					for _, notice := range notices {
						i := slices.IndexFunc(data.NotificationDeliveries, func(d domain.NotificationDelivery) bool { return d.NotificationID == notice.ID })
						if i < 0 || data.NotificationDeliveries[i].Status != "delivering" {
							t.Fatal("expected both digest claims")
						}
						if notice.ID == notices[1].ID && mode != "none left" {
							continue
						}
						d := &data.NotificationDeliveries[i]
						switch mode {
						case "removed", "none left":
							data.NotificationDeliveries = slices.Delete(data.NotificationDeliveries, i, i+1)
						case "deleted notice":
							data.Notifications = slices.DeleteFunc(data.Notifications, func(n domain.Notification) bool { return n.ID == notice.ID })
						case "refreshed":
							store.RequeueIssueDelivery(d, "digest", d.UpdatedAt.Add(time.Second))
						case "reclaimed":
							d.UpdatedAt = d.UpdatedAt.Add(time.Second)
						}
					}
				})
			})
			p.peers.servers[1].dispatchNotificationDigests(ctx, p.workspace, time.Now().UTC())
			mail := p.sent(1)
			if !changed {
				t.Fatal("recipient check did not run")
			}
			if mode == "none left" {
				if len(mail) != 0 {
					t.Fatal("expected no mail")
				}
				return
			}
			if len(mail) != 1 || mailSubject(t, mail[0]) != "Flow: 1 notifications" || !strings.Contains(mail[0].text, second.Title) || strings.Contains(mail[0].text+mail[0].html, first.Title) {
				t.Fatalf("expected just the remaining entry, got %d messages", len(mail))
			}
			if d := p.delivery(t, notices[1].ID); d.Status != "delivered" || d.Attempts != 1 {
				t.Errorf("remaining entry = %+v", d)
			}
			want := map[string]string{"removed": "", "deleted notice": "failed", "refreshed": "digest", "reclaimed": "delivering"}
			if d := p.delivery(t, notices[0].ID); d.Status != want[mode] || d.Attempts != 0 {
				t.Errorf("changed entry = %+v", d)
			}
		})
	}
}

func TestNotificationDigestEndsMissingReview(t *testing.T) {
	p := newNoticePeers(t)
	issue := p.issue(t, noticeMarker, "public", p.data.Viewer)
	notice := p.queueNotice(t, p.data.Viewer, "digest", domain.Notification{Type: "codeReview", IssueID: issue.ID, ReviewID: idgen.New("review_")})
	if err := p.peers.stores[0].MutateNotificationDelivery(t.Context(), p.workspace, "delivery_"+notice.ID, func(item *domain.NotificationDelivery) error {
		item.Attempts = notificationAccessAttempts - 1
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if mail := p.send(t, 0, "digest"); len(mail) != 0 {
		t.Fatalf("sent %d messages for a missing review", len(mail))
	}
	got := p.delivery(t, notice.ID)
	if got.Status != "failed" || got.Error != "review is unavailable" || got.Attempts != notificationAccessAttempts || got.NextAttemptAt != nil {
		t.Fatalf("last review attempt = %+v", got)
	}
}

func TestNotificationDigestWaitsForReviewDetails(t *testing.T) {
	p := newNoticePeers(t)
	user := p.data.Viewer
	issue := p.issue(t, noticeMarker, "public", user)
	p.queue(t, user, "digest", issue)
	// The issue grants access, but the review supplies the title and link.
	review := domain.CodeReview{ID: idgen.New("review_"), SlugID: "review-details", Title: "Review details", IssueIDs: []string{issue.ID}}
	notice := p.queueNotice(t, user, "digest", domain.Notification{Type: "codeReview", IssueID: issue.ID, ReviewID: review.ID})
	mail := p.send(t, 0, "digest")
	if len(mail) != 1 || mailSubject(t, mail[0]) != "Flow: 1 notifications" || !strings.Contains(mail[0].text, noticeMarker) || strings.Contains(mail[0].text, notice.Type) {
		t.Errorf("expected just the issue in one digest, got %d messages", len(mail))
	}
	got := p.delivery(t, notice.ID)
	if got.Status != "digest" || got.Error != "review is unavailable" || got.NextAttemptAt == nil {
		t.Fatalf("review delivery = %+v", got)
	}
	p.seed(t, func(data *domain.Bootstrap) { data.Reviews = append(data.Reviews, review) })
	p.peers.servers[0].dispatchNotificationDigests(t.Context(), p.workspace, *got.NextAttemptAt)
	mail = p.sent(0)
	if len(mail) != 1 || !strings.Contains(mail[0].text, review.Title) || !strings.Contains(mail[0].text, "/review/"+review.SlugID) || strings.Contains(mail[0].text, noticeMarker) {
		t.Errorf("expected just the review on retry, got %d messages", len(mail))
	}
	if got := p.delivery(t, notice.ID); got.Status != "delivered" || got.Attempts != 2 {
		t.Errorf("retried review delivery = %+v", got)
	}
}

func TestNotificationMailRefreshIsDue(t *testing.T) {
	for _, initial := range []string{"digest", "failed"} {
		t.Run(initial, func(t *testing.T) {
			p := newNoticePeers(t)
			s := p.peers.servers[0]
			at := time.Now().UTC().Add(-time.Minute)
			if initial == "digest" {
				p.queueMailVersion(t, "notice", "First", "digest", at)
			} else {
				p.queueMailVersion(t, "notice", "First", "immediate", at)
				send := s.mailer.transport
				s.mailer.transport = func(string, []string, []byte) error { return errors.New("try later") }
				p.send(t, 0, "single")
				s.mailer.transport = send
			}
			before := p.delivery(t, "notice")
			if before.Status != initial || before.NextAttemptAt == nil || !before.NextAttemptAt.After(time.Now()) {
				t.Fatalf("waiting mail = %+v", before)
			}
			p.queueMailVersion(t, "notice", "Latest", "immediate", time.Now().UTC())
			mail := p.send(t, 0, "single")
			got := p.delivery(t, "notice")
			if len(mail) != 1 || !strings.Contains(mail[0].text, "Latest") || got.Status != "delivered" || got.NextAttemptAt != nil || got.Attempts != 1 {
				t.Fatalf("immediate refresh sent %d messages, delivery = %+v", len(mail), got)
			}
		})
	}
}

// Updates that arrive while the access check fails do not use up its attempts.
func TestNotificationMailRefreshKeepsRetrying(t *testing.T) {
	p := newNoticePeers(t)
	s := p.peers.servers[0]
	at := time.Now().UTC().Add(-time.Minute)
	for i := range notificationAccessAttempts + 1 {
		p.queueMailVersion(t, "notice", fmt.Sprintf("Version %d", i), "immediate", at.Add(time.Duration(i)*time.Second))
		var claim domain.NotificationDelivery
		if err := s.store.MutateNotificationDelivery(t.Context(), p.workspace, p.delivery(t, "notice").ID, func(item *domain.NotificationDelivery) error {
			item.Status = "delivering"
			claim = *item
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		failure := &notificationAccessError{errors.New("busy")}
		s.finishNotificationEmail(t.Context(), p.workspace, claim, "failed", failure.Error(), failure)
	}
	if got := p.delivery(t, "notice"); got.Status != "failed" || got.Attempts != 1 || got.NextAttemptAt == nil {
		t.Fatalf("mail after repeated updates = %+v", got)
	}
}

func TestNotificationMailChecksClaimBeforeSend(t *testing.T) {
	p := newNoticePeers(t)
	p.peers.deafen[1]()
	p.queueMailVersion(t, "notice", "Earlier", "immediate", time.Now().UTC().Add(-time.Minute))
	if err := p.peers.stores[1].ReloadWorkspace(t.Context(), p.workspace); err != nil {
		t.Fatal(err)
	}
	// Replace the notice on the first server while the second checks its recipient.
	changed := false
	ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
		if changed || !strings.Contains(q, "FROM workspace_memberships m JOIN auth_users") {
			return
		}
		changed = true
		claim := p.delivery(t, "notice")
		if claim.Status != "delivering" {
			t.Fatalf("expected a claim, got %q", claim.Status)
		}
		p.queueMailVersion(t, "notice", "Latest", "immediate", claim.UpdatedAt.Add(time.Second))
	})
	p.peers.servers[1].dispatchNotificationEmails(ctx, p.workspace)
	if !changed {
		t.Fatal("recipient check did not run")
	}
	if mail := p.sent(1); len(mail) != 0 {
		t.Fatalf("sent %d messages for the replaced claim", len(mail))
	}
	if d := p.delivery(t, "notice"); d.Status != "pending" || d.Attempts != 0 {
		t.Fatalf("replacement = %+v", d)
	}
	if mail := p.send(t, 0, "single"); len(mail) != 1 || !strings.Contains(mail[0].text, "Latest") {
		t.Fatalf("expected just the latest message, got %v", mail)
	}
}

func TestNotificationMailChecksContentBeforeClaim(t *testing.T) {
	p := newNoticePeers(t)
	at := time.Now().UTC().Add(-time.Minute)
	p.queueMailVersion(t, "a", "First", "immediate", at)
	p.queueMailVersion(t, "b", "Earlier", "immediate", at)
	// Both rows are selected in ID order before the first mail goes out.
	mailer := p.peers.servers[0].mailer
	send := mailer.transport
	mailer.transport = func(from string, to []string, raw []byte) error {
		mailer.transport = send
		p.queueMailVersion(t, "b", "Latest", "immediate", time.Now().UTC())
		return send(from, to, raw)
	}
	mail := append(p.send(t, 0, "single"), p.send(t, 0, "single")...)
	if len(mail) != 2 || !strings.Contains(mail[0].text, "First") || !strings.Contains(mail[1].text, "Latest") {
		t.Fatalf("messages = %v", mail)
	}
}

// Hold the first handoff until the second server has claimed the newer mail.
// The first succeeds. Only the second needs another attempt.
func TestNotificationMailFinishesItsOwnClaim(t *testing.T) {
	for _, mode := range []string{"immediate", "digest"} {
		t.Run(mode, func(t *testing.T) {
			p := newNoticePeers(t)
			p.queueMailVersion(t, "notice", "Earlier", mode, time.Now().UTC().Add(-2*time.Hour))
			if err := p.peers.stores[1].ReloadWorkspace(t.Context(), p.workspace); err != nil {
				t.Fatal(err)
			}
			first, second := p.peers.servers[0], p.peers.servers[1]
			started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			send := first.mailer.transport
			first.mailer.transport = func(from string, to []string, raw []byte) error {
				close(started)
				<-release
				return send(from, to, raw)
			}
			go func() {
				defer close(done)
				if mode == "digest" {
					first.dispatchNotificationDigests(t.Context(), p.workspace, time.Now().UTC())
				} else {
					first.dispatchNotificationEmails(t.Context(), p.workspace)
				}
			}()
			finish := sync.OnceFunc(func() {
				close(release)
				<-done
			})
			defer finish()
			select {
			case <-started:
			case <-done:
				t.Fatal("first mail did not reach the transport")
			}
			p.queueMailVersion(t, "notice", "Latest", "immediate", time.Now().UTC())
			second.mailer.transport = func(_ string, _ []string, raw []byte) error {
				if !strings.Contains(parseComposedMail(t, raw).text, "Latest") {
					t.Error("second sender did not receive the new content")
				}
				finish()
				return errors.New("try later")
			}
			p.send(t, 1, "single")
			finish()
			got := p.delivery(t, "notice")
			if got.Status != "failed" || got.Error != "try later" || got.Attempts != 1 || got.NextAttemptAt == nil || got.NextAttemptAt.Sub(got.UpdatedAt) != 2*time.Minute {
				t.Fatalf("second delivery = %+v", got)
			}
			if mail := p.sent(0); len(mail) != 1 || !strings.Contains(mail[0].text, "Earlier") {
				t.Fatalf("first mail = %v", mail)
			}
			first.mailer.transport = send
			if err := first.prepareDueNotificationDeliveries(t.Context(), p.workspace, *got.NextAttemptAt); err != nil {
				t.Fatal(err)
			}
			if mail := p.send(t, 0, "single"); len(mail) != 1 || !strings.Contains(mail[0].text, "Latest") {
				t.Fatalf("retry = %v", mail)
			}
			if mail := p.send(t, 1, "single"); len(mail) != 0 {
				t.Fatalf("additional messages = %v", mail)
			}
		})
	}
}

func TestNotificationMailWakesAnotherWorkspace(t *testing.T) {
	p := newNoticePeers(t)
	s := p.peers.servers[0]
	other, err := p.peers.stores[0].CreateWorkspace(store.ContextWithActor(t.Context(), p.data.Viewer), "Other", idgen.New("mail-"), "us")
	if err != nil {
		t.Fatal(err)
	}
	key := other.Workspace.URLKey
	p.resources.workspaces = append(p.resources.workspaces, key)
	q := *p
	q.workspace = key
	p.queueMailVersion(t, "first", "First workspace", "immediate", time.Now().UTC())
	q.queueMailVersion(t, "second", "Second workspace", "immediate", time.Now().UTC())
	send := s.mailer.transport
	wake := sync.OnceFunc(func() {
		s.queueNotificationEmails(key)
		s.queueNotificationEmails(key)
	})
	s.mailer.transport = func(from string, to []string, raw []byte) error {
		err := send(from, to, raw)
		wake()
		return err
	}
	s.queueNotificationEmails(p.workspace)
	waitForCondition(t, func() bool { return !s.notificationEmailPending.Load() })
	mail := p.sent(0)
	if len(mail) != 2 || !strings.Contains(mail[0].text, "First workspace") || !strings.Contains(mail[1].text, "Second workspace") {
		t.Fatalf("immediate mail without a scheduler tick = %v", mail)
	}
}

func TestNotificationMailNewOccurrenceAttempts(t *testing.T) {
	for _, mode := range []string{"immediate", "digest"} {
		t.Run(mode, func(t *testing.T) {
			p := newNoticePeers(t)
			at := time.Now().UTC().Add(-2 * time.Hour)
			p.queueMailVersion(t, "notice", "Earlier", mode, at)
			if err := p.repository.MutateNotificationDelivery(t.Context(), p.workspace, p.delivery(t, "notice").ID, func(d *domain.NotificationDelivery) error {
				d.Attempts = notificationAccessAttempts - 1
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			p.queueMailVersion(t, "notice", "Latest", mode, at.Add(time.Minute))
			if got := p.delivery(t, "notice"); got.Attempts != 0 {
				t.Fatalf("new occurrence inherited %d attempts", got.Attempts)
			}
			p.service.mailer.transport = func(string, []string, []byte) error { return errors.New("try later") }
			p.send(t, 0, mode)
			if got := p.delivery(t, "notice"); got.Attempts != 1 || got.NextAttemptAt == nil || got.NextAttemptAt.Sub(got.UpdatedAt) != 2*time.Minute {
				t.Fatalf("first failure of new occurrence = %+v", got)
			}
		})
	}
}
