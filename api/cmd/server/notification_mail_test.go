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
