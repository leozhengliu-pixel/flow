package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func (p *noticePeers) checkInterruptedMail(t *testing.T, claim domain.NotificationDelivery) {
	t.Helper()
	s := p.peers.servers[0]
	for _, delay := range []time.Duration{time.Minute, 24 * time.Hour} {
		now := claim.UpdatedAt.Add(delay)
		if err := s.recoverNotificationMail(t.Context(), p.workspace, now); err != nil {
			t.Fatal(err)
		}
		if err := s.prepareDueNotificationDeliveries(t.Context(), p.workspace, now); err != nil {
			t.Fatal(err)
		}
		s.dispatchNotificationEmails(t.Context(), p.workspace)
		s.dispatchNotificationDigests(t.Context(), p.workspace, now)
		got := p.delivery(t, claim.NotificationID)
		if got.Status != "failed" || got.NextAttemptAt != nil || got.Attempts != claim.Attempts+1 ||
			got.Error != "Delivery was interrupted. Check whether the message arrived before retrying." || len(p.sent(0)) != 0 {
			t.Errorf("after %v, expected manual retry only, got %+v", delay, got)
		}
	}
}

// Both recovery tests reload the second server explicitly. Keep workspace
// creation from starting a catalog reload that competes with the due read.
func newMailRecoveryPeers(t *testing.T) *noticePeers {
	t.Helper()
	peers := newScalePeerServers(t)
	peers.stores[0].SetRealtimeSink(nil)
	defer peers.stores[0].SetRealtimeSink(peers.servers[0].publishRealtime)
	return newNoticePeersOn(t, peers)
}

func TestNotificationMailRecoveryAfterClaim(t *testing.T) {
	p := newMailRecoveryPeers(t)
	p.queueMailVersion(t, "notice", "First", "immediate", time.Now().UTC())
	// Persist just the claim, including the empty due time of earlier senders.
	id := p.delivery(t, "notice").ID
	if err := p.repository.MutateNotificationDeliveryWithRetry(t.Context(), p.workspace, id, func(d *domain.NotificationDelivery) error {
		d.Status, d.UpdatedAt = "delivering", time.Now().UTC()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	claim := p.delivery(t, "notice")
	if err := p.peers.stores[1].ReloadWorkspace(t.Context(), p.workspace); err != nil {
		t.Fatal(err)
	}
	if err := p.peers.servers[1].recoverNotificationMail(t.Context(), p.workspace, claim.UpdatedAt.Add(time.Minute-time.Nanosecond)); err != nil {
		t.Fatal(err)
	}
	if got := p.delivery(t, "notice"); got.Status != "delivering" || !got.UpdatedAt.Equal(claim.UpdatedAt) || got.Attempts != 0 {
		t.Fatalf("young claim changed: %+v", got)
	}

	var writes atomic.Int32
	ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
		if strings.Contains(q, "INSERT INTO workspace_content_records") {
			writes.Add(1)
		}
	})
	recoverClaim := func(s *server) error {
		return s.recoverNotificationMail(ctx, p.workspace, claim.UpdatedAt.Add(time.Minute))
	}
	start := make(chan struct{})
	var pending sync.WaitGroup
	var results [2]error
	for i, s := range p.peers.servers {
		pending.Go(func() {
			<-start
			results[i] = recoverClaim(s)
		})
	}
	close(start)
	pending.Wait()
	for i, err := range results {
		// A SQLite reader can lose its write lock to the other server.
		// Repeat that scheduler pass after both transactions have ended.
		waitForCondition(t, func() bool {
			if err == nil || store.MayHaveCommitted(err) {
				return true
			}
			switch store.DatabaseErrorCode(err) {
			case "sqlite_5", "sqlite_517": // SQLITE_BUSY, SQLITE_BUSY_SNAPSHOT
				err = recoverClaim(p.peers.servers[i])
				return err == nil
			default:
				return true
			}
		})
		if err != nil {
			t.Errorf("server %d recovery: %v", i, err)
		}
	}
	if writes.Load() != 1 {
		t.Errorf("two servers wrote %d results, want one", writes.Load())
	}
	p.checkInterruptedMail(t, claim)
	if sent := len(p.sent(1)); sent != 0 {
		t.Fatalf("peer sent %d messages before manual retry", sent)
	}
	status := authRequestStatus(t, p.admin, http.MethodPost, p.host.URL+"/api/notification-deliveries/"+id+"/retry", nil, p.workspace)
	if status != http.StatusOK {
		t.Fatalf("manual retry returned HTTP %d", status)
	}
	waitForCondition(t, func() bool { return !p.service.notificationEmailPending.Load() })
	if got := p.delivery(t, "notice"); got.Status != "delivered" || got.NextAttemptAt != nil || len(p.sent(0)) != 1 || len(p.sent(1)) != 0 {
		t.Fatalf("manual retry = %+v", got)
	}
}

// A peer commits another row after recovery reads its claim but before
// it writes the result. The claim should still close in this pass.
func TestNotificationMailRecoveryDuringWrite(t *testing.T) {
	p := newNoticePeers(t)
	at := time.Now().UTC().Add(-2 * time.Minute)
	p.seed(t, func(data *domain.Bootstrap) {
		for _, id := range []string{"claim", "other"} {
			data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{
				ID: id, NotificationID: id, RecipientID: p.data.Viewer.ID, Channel: "email", Status: "delivering", CreatedAt: at, UpdatedAt: at,
			})
		}
	})
	wrote := false
	ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
		if wrote || !strings.HasPrefix(q, "SELECT data,record_version FROM workspace_content_records") {
			return
		}
		if err := p.peers.stores[1].MutateNotificationDelivery(t.Context(), p.workspace, "other", func(d *domain.NotificationDelivery) error {
			d.Status, d.UpdatedAt = "delivered", time.Now().UTC()
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		wrote = true
	})
	if err := p.service.recoverNotificationMail(ctx, p.workspace, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	claim, other := p.delivery(t, "claim"), p.delivery(t, "other")
	if !wrote || claim.Status != "failed" || claim.Attempts != 1 || claim.NextAttemptAt != nil || other.Status != "delivered" {
		t.Fatalf("peer wrote %t, claim %+v, other %+v", wrote, claim, other)
	}
}

func TestNotificationMailDigestFinishTime(t *testing.T) {
	for _, outcome := range []string{"accepted", "retry"} {
		t.Run(outcome, func(t *testing.T) {
			p := newNoticePeers(t)
			tick := time.Now().UTC().Add(-3 * time.Minute)
			p.queueMailVersion(t, "notice", "Digest", "digest", tick.Add(-2*time.Hour))
			var handoff time.Time
			p.service.mailer.transport = func(string, []string, []byte) error {
				handoff = time.Now().UTC()
				if outcome == "retry" {
					return errors.New("try later")
				}
				return nil
			}
			p.service.dispatchNotificationDigests(t.Context(), p.workspace, tick)
			got := p.delivery(t, "notice")
			if handoff.IsZero() || got.UpdatedAt.Before(handoff) || got.UpdatedAt.After(time.Now()) {
				t.Errorf("handoff %v, updated %v", handoff, got.UpdatedAt)
			}
			if outcome == "accepted" {
				if got.Status != "delivered" || got.DeliveredAt == nil || !got.DeliveredAt.Equal(got.UpdatedAt) || got.DeliveredAt.Before(handoff) {
					t.Errorf("digest acceptance = %+v", got)
				}
			} else if got.Status != "digest" || got.NextAttemptAt == nil || got.NextAttemptAt.Sub(got.UpdatedAt) != 2*time.Minute || got.NextAttemptAt.Before(handoff.Add(2*time.Minute)) {
				t.Errorf("digest retry = %+v", got)
			}
		})
	}
}

func TestNotificationMailRecoveryAfterFailedSave(t *testing.T) {
	p := newMailRecoveryPeers(t)
	now := time.Now().UTC()
	p.queueMailVersion(t, "notice", "Digest", "digest", now.Add(-2*time.Hour))
	if err := p.peers.stores[1].ReloadWorkspace(t.Context(), p.workspace); err != nil {
		t.Fatal(err)
	}
	s := p.peers.servers[1]
	send := s.mailer.transport
	s.mailer.transport = func(from string, to []string, raw []byte) error {
		err := send(from, to, raw)
		if closeErr := s.store.CloseDatabasePoolForTesting(); closeErr != nil {
			t.Fatal(closeErr)
		}
		return err
	}
	// The scheduler started this tick before reaching the recipient.
	s.dispatchNotificationDigests(t.Context(), p.workspace, now.Add(-2*time.Minute))
	claim := p.delivery(t, "notice")
	if len(p.sent(1)) != 1 || claim.Status != "delivering" {
		t.Fatalf("digest after failed save = %+v", claim)
	}
	if claim.UpdatedAt.Before(now) {
		t.Error("digest claim predates the send round")
	}
	p.checkInterruptedMail(t, claim)
}

func TestNotificationMailRecoveryAfterRename(t *testing.T) {
	p := newNoticePeers(t)
	p.queueMailVersion(t, "notice", "First", "immediate", time.Now().UTC())
	before := p.workspace
	p.service.mailer.transport = func(string, []string, []byte) error {
		header := p.data.Workspace
		header.URLKey = idgen.New("mail-")
		if _, err := p.repository.UpdateWorkspace(workspaceFixtureContext(t.Context()), before, header); err != nil {
			t.Fatal(err)
		}
		p.workspace, p.resources.workspaces[0] = header.URLKey, header.URLKey
		return errors.New("send failed")
	}
	p.send(t, 0, "single")
	claim := p.delivery(t, "notice")
	if before == p.workspace || claim.Status != "delivering" {
		t.Fatalf("renamed claim = %+v", claim)
	}
	p.checkInterruptedMail(t, claim)
}

func TestNotificationMailRecoveryPage(t *testing.T) {
	p := newNoticePeers(t)
	now := time.Now().UTC()
	p.seed(t, func(data *domain.Bootstrap) {
		for range 65 {
			data.NotificationDeliveries = append(data.NotificationDeliveries, domain.NotificationDelivery{
				ID: idgen.New("mail-"), RecipientID: p.data.Viewer.ID, Channel: "email", Status: "delivering", CreatedAt: now, UpdatedAt: now,
			})
		}
	})
	view, err := p.repository.BoundedMetadataViewForWorkspacesForTesting(t.Context(), p.workspace)
	if err != nil {
		t.Fatal(err)
	}
	s := &server{store: view}
	for _, want := range []int{1, 0} {
		if err := s.recoverNotificationMail(t.Context(), p.workspace, now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		read, err := p.repository.BeginDueNotificationDeliveryRead(t.Context(), p.workspace, store.NotificationDeliverySelection{Channel: "email", Statuses: []string{"delivering"}}, now.Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		got := len(read.Deliveries)
		read.Close()
		if got != want {
			t.Fatalf("remaining claims = %d, want %d", got, want)
		}
	}
}

func TestNotificationMailUnconfirmedHandoff(t *testing.T) {
	for _, mode := range []string{"immediate", "digest"} {
		t.Run(mode, func(t *testing.T) {
			p := newNoticePeers(t)
			p.queueMailVersion(t, "notice", "First", mode, time.Now().UTC().Add(-2*time.Hour))
			p.service.mailer.transport = func(string, []string, []byte) error { return errMailUnconfirmed }
			p.send(t, 0, mode)
			got := p.delivery(t, "notice")
			if got.Status != "failed" || got.Error != store.InterruptedDeliveryMessage || got.NextAttemptAt != nil || got.Attempts != 1 {
				t.Fatalf("missing SMTP confirmation = %+v", got)
			}
		})
	}
}

func TestNotificationMailSilentServer(t *testing.T) {
	for _, mode := range []string{"deadline", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			p := newNoticePeers(t)
			p.queueMailVersion(t, "notice", "First", "immediate", time.Now().UTC())
			listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			m := p.service.mailer
			m.host, m.port, err = net.SplitHostPort(listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			m.transport = nil
			limit := time.Second
			if mode == "cancel" {
				limit = time.Minute
			}
			ctx, cancel := context.WithTimeout(t.Context(), limit)
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				p.service.dispatchNotificationEmails(ctx, p.workspace)
			}()
			_ = listener.SetDeadline(time.Now().Add(3 * time.Second))
			conn, err := listener.Accept()
			if err != nil {
				t.Fatal(err)
			}
			if mode == "cancel" {
				cancel()
			}
			_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
			_, err = conn.Read(make([]byte, 1))
			conn.Close()
			<-done
			if !errors.Is(err, io.EOF) || ctx.Err() == nil {
				t.Fatalf("silent SMTP peer expected client close, got %v, context %v", err, ctx.Err())
			}
			if got := p.delivery(t, "notice"); got.Status != "failed" {
				t.Fatalf("mail after silent peer = %+v", got)
			}
		})
	}
}

func notificationSMTPExchange(listener *net.TCPListener, rejectAt, rejection string) error {
	deadline := time.Now().Add(5 * time.Second)
	_ = listener.SetDeadline(deadline)
	conn, err := listener.Accept()
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(deadline)
	peer := textproto.NewConn(conn)
	if err := peer.PrintfLine("220 ready"); err != nil {
		return err
	}
	for _, step := range []struct{ command, reply string }{
		{"EHLO ", "250-localhost\r\n250 AUTH PLAIN"},
		{"AUTH PLAIN ", "235 ok"},
		{"MAIL FROM:", "250 ok"},
		{"RCPT TO:", "250 ok"},
		{"DATA", "354 ready"},
		{"body", "250 accepted"},
		{"QUIT", "221 done"},
	} {
		if step.command == "body" {
			if n, err := io.Copy(io.Discard, peer.DotReader()); err != nil || n == 0 {
				return errors.New("incomplete SMTP message")
			}
		} else if line, err := peer.ReadLine(); err != nil || !strings.HasPrefix(line, step.command) {
			return errors.New("expected SMTP " + step.command)
		}
		if step.command == rejectAt {
			return peer.PrintfLine("%s", rejection)
		}
		if err := peer.PrintfLine("%s", step.reply); err != nil {
			return err
		}
	}
	return nil
}

func TestNotificationMailManualRetryAttempts(t *testing.T) {
	p := newNoticePeers(t)
	p.queueMailVersion(t, "notice", "News", "immediate", time.Now().UTC())
	id := p.delivery(t, "notice").ID
	if err := p.repository.MutateNotificationDelivery(t.Context(), p.workspace, id, func(d *domain.NotificationDelivery) error {
		d.Attempts = 7
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	temporary := &textproto.Error{Code: 451, Msg: "try later"}
	p.service.mailer.transport = func(string, []string, []byte) error { return temporary }
	p.send(t, 0, "single")
	if got := p.delivery(t, "notice"); got.Status != "failed" || got.Attempts != 8 || got.NextAttemptAt != nil {
		t.Fatalf("last attempt before manual retry = %+v", got)
	}
	authRequest[domain.NotificationDelivery](t, p.admin, http.MethodPost, p.host.URL+"/api/notification-deliveries/"+id+"/retry", nil, p.workspace, http.StatusOK)
	waitForCondition(t, func() bool { return !p.service.notificationEmailPending.Load() })
	for attempt := 1; attempt <= 8; attempt++ {
		got := p.delivery(t, "notice")
		if got.Status != "failed" || got.Error != temporary.Error() || got.Attempts != attempt || (got.NextAttemptAt == nil) != (attempt == 8) {
			t.Fatalf("attempt %d after manual retry = %+v", attempt, got)
		}
		if attempt == 8 {
			break
		}
		if err := p.service.prepareDueNotificationDeliveries(t.Context(), p.workspace, *got.NextAttemptAt); err != nil {
			t.Fatal(err)
		}
		p.send(t, 0, "single")
	}
}

func TestNotificationMailSMTPRejection(t *testing.T) {
	for _, mode := range []string{"immediate", "digest"} {
		t.Run(mode, func(t *testing.T) {
			p := newNoticePeers(t)
			listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			m := p.service.mailer
			m.transport, m.username = nil, "sender"
			m.host, m.port, err = net.SplitHostPort(listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				id, stage, reply string
				manual           bool
			}{
				{"auth", "AUTH PLAIN ", "535 authentication failed", false},
				{"sender", "MAIL FROM:", "550 sender denied", false},
				{"login", "RCPT TO:", "530 authentication required", false},
				{"relay", "RCPT TO:", "550 relaying denied", false},
				{"temporary", "RCPT TO:", "450 mailbox unavailable", false},
				{"recipient", "RCPT TO:", "550 5.1.1 mailbox unavailable", true},
				{"first-line", "RCPT TO:", "550-5.1.1\r\n550 user unknown", true},
				{"last-line", "RCPT TO:", "550-mailbox unavailable\r\n550 status [5.1.10] unknown", true},
				{"ambiguous", "RCPT TO:", "553 5.1.4 ambiguous destination", true},
				{"transient", "RCPT TO:", "450 5.1.1 unavailable", false},
				{"system", "DATA", "550 5.3.1 system full", false},
				{"sender-policy", "body", "554 [5.7.1] sender policy", false},
				{"unverified", "body", "550 sender unverified", false},
				{"limit", "body", "552-refused\r\n552 status [5.2.3] too large", true},
				{"conversion", "body", "554 status [5.6.12] conversion failed", true},
				{"unknown", "body", "554 5.6.invalid conversion", false},
				{"data", "DATA", "554 message rejected", false},
				{"content", "body", "554 message rejected", false},
				{"policy", "DATA", "550 5.7.1 sender policy", false},
				{"address", "body", "554 5.1.7 bad sender address", false},
				{"domain", "DATA", "550 5.1.8 bad sender domain", false},
				{"quota", "body", "554 5.4.5 daily limit", false},
				{"full", "body", "552 5.2.2 mailbox full", false},
				{"multiline", "body", "554-mail refused\r\n554 5.7.26 sender policy", false},
				{"routing", "DATA", "550-5.4.1\r\n550 no route", false},
				{"format", "body", "550 5.6.0 invalid content", true},
				{"size", "DATA", "552 5.3.4 message too large", true},
				{"bare", "body", "552 rejected", false},
			} {
				t.Run(tc.id, func(t *testing.T) {
					p.queueMailVersion(t, tc.id, "News", mode, time.Now().UTC().Add(-2*time.Hour))
					result := make(chan error, 1)
					go func() { result <- notificationSMTPExchange(listener, tc.stage, tc.reply) }()
					p.send(t, 0, mode)
					if err := <-result; err != nil {
						t.Fatal(err)
					}
					got := p.delivery(t, tc.id)
					want := "failed"
					if mode == "digest" && !tc.manual {
						want = "digest"
					}
					reply := textproto.NewReader(bufio.NewReader(strings.NewReader(tc.reply + "\r\n")))
					code, msg, err := reply.ReadResponse(0)
					if err != nil {
						t.Fatal(err)
					}
					wantError := (&textproto.Error{Code: code, Msg: msg}).Error()
					if got.Error != wantError || got.Status != want || (got.NextAttemptAt == nil) != tc.manual || got.Attempts != 1 {
						t.Fatalf("SMTP %s result = %+v", tc.reply, got)
					}
					due := time.Now().UTC().Add(time.Hour)
					if err := p.service.prepareDueNotificationDeliveries(t.Context(), p.workspace, due); err != nil {
						t.Fatal(err)
					}
					go func() { result <- notificationSMTPExchange(listener, "", "") }()
					if tc.manual {
						if status := authRequestStatus(t, p.admin, http.MethodPost, p.host.URL+"/api/notification-deliveries/"+got.ID+"/retry", nil, p.workspace); status != http.StatusOK {
							t.Fatalf("manual retry returned HTTP %d", status)
						}
						waitForCondition(t, func() bool { return !p.service.notificationEmailPending.Load() })
					} else if mode == "digest" {
						p.service.dispatchNotificationDigests(t.Context(), p.workspace, due)
					} else {
						p.service.dispatchNotificationEmails(t.Context(), p.workspace)
					}
					if err := <-result; err != nil {
						t.Fatal(err)
					}
					wantAttempts := 2
					if tc.manual {
						wantAttempts = 1
					}
					if got := p.delivery(t, tc.id); got.Status != "delivered" || got.Attempts != wantAttempts || got.NextAttemptAt != nil {
						t.Fatalf("retry = %+v", got)
					}
				})
			}
		})
	}
}

func TestNotificationMailLargeReply(t *testing.T) {
	for _, mode := range []string{"single", "digest"} {
		t.Run(mode, func(t *testing.T) {
			p := newNoticePeers(t)
			user := p.data.Viewer
			first := p.queue(t, user, mode, p.issue(t, "First message", "public", user))[0]
			next := p.queue(t, user, "held", p.issue(t, "Following message", "public", user))[0]
			view, err := p.peers.stores[0].BoundedMetadataViewForWorkspacesForTesting(t.Context(), p.workspace)
			if err != nil {
				t.Fatal(err)
			}
			listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			host, port, err := net.SplitHostPort(listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			mailer, sink := newSinkMailer(t)
			send := mailer.transport
			mailer.host, mailer.port, mailer.username, mailer.transport = host, port, "sender", nil
			s := &server{store: view, mailer: mailer}
			dispatch := func(now time.Time) {
				if mode == "digest" {
					s.dispatchNotificationDigests(t.Context(), p.workspace, now)
				} else {
					s.dispatchNotificationEmails(t.Context(), p.workspace)
				}
			}
			// The opening quote puts the first byte of 界 at byte 192.
			prefix := "450 \"" + strings.Repeat("&", 186)
			reply := "450-" + strings.Repeat("&", 186) + "界" + strings.Repeat("&", 264) + "\r\n" +
				strings.Repeat("450-"+strings.Repeat("&", 450)+"\r\n", 98) + "450 " + strings.Repeat("&", 450)
			result := make(chan error, 1)
			go func() { result <- notificationSMTPExchange(listener, "RCPT TO:", reply) }()
			dispatch(time.Now().UTC())
			if err := <-result; err != nil {
				t.Fatal(err)
			}
			got := p.delivery(t, first.ID)
			if got.Attempts != 1 || got.NextAttemptAt == nil || !strings.HasPrefix(got.Error, prefix) {
				t.Fatalf("first delivery status=%s attempts=%d retry=%v error bytes=%d", got.Status, got.Attempts, got.NextAttemptAt, len(got.Error))
			}
			mailer.transport = send
			p.release(t, next, mode)
			due := *got.NextAttemptAt
			if err := s.prepareDueNotificationDeliveries(t.Context(), p.workspace, due); err != nil {
				t.Fatalf("preparing retry with %d stored error bytes: %v", len(got.Error), err)
			}
			dispatch(due)
			var text string
			for _, mail := range sink.take() {
				text += mail.text
			}
			if !strings.Contains(text, "Following message") || !strings.Contains(text, "First message") {
				t.Errorf("expected both messages, delivery states %s and %s", p.delivery(t, first.ID).Status, p.delivery(t, next.ID).Status)
			}
			if got.Error != prefix {
				t.Errorf("got %d error bytes, want the first %d", len(got.Error), len(prefix))
			}
		})
	}
}
