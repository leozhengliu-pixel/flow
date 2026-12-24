package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestSMTPMailerConversation(t *testing.T) {
	identity := httptest.NewTLSServer(nil)
	defer identity.Close()
	roots := x509.NewCertPool()
	roots.AddCert(identity.Certificate())
	for _, mode := range []string{"plain", "starttls", "implicit", "waiting for acceptance", "waiting for quit", "rejected", "greeting rejected", "silent quit"} {
		t.Run(mode, func(t *testing.T) {
			listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			m := &smtpMailer{host: "127.0.0.1", port: "587", username: "sender"}
			if mode == "implicit" {
				m.port = "465"
			}
			ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(5*time.Second))
			defer cancel()
			result := make(chan error, 1)
			go func() {
				result <- m.sendSMTP(ctx, listener.Addr().String(), &tls.Config{ServerName: m.host, RootCAs: roots}, "from@example.test", "to@example.test", []byte("Body\r\n"))
			}()
			deadline, _ := ctx.Deadline()
			_ = listener.SetDeadline(deadline)
			conn, err := listener.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(deadline)
			peer := textproto.NewConn(conn)
			upgrade := func() { peer = textproto.NewConn(tls.Server(conn, identity.TLS)) }
			reply := func(line string) {
				t.Helper()
				if err := peer.PrintfLine("%s", line); err != nil {
					t.Fatal(err)
				}
			}
			expect := func(prefix string) {
				t.Helper()
				if line, err := peer.ReadLine(); err != nil || !strings.HasPrefix(line, prefix) {
					t.Fatalf("expected %q, read error %v", prefix, err)
				}
			}
			if mode == "implicit" {
				upgrade()
			}
			reply("220 ready")
			expect("EHLO ")
			if mode == "greeting rejected" {
				reply("421 try later")
				expect("HELO ")
				reply("421 try later")
				var rejection *textproto.Error
				if err := <-result; !errors.As(err, &rejection) || rejection.Code != 421 {
					t.Fatalf("greeting error = %v, want SMTP 421", err)
				}
				return
			}
			if mode == "starttls" {
				reply("250-localhost")
				reply("250 STARTTLS")
				expect("STARTTLS")
				reply("220 ready")
				upgrade()
				expect("EHLO ")
			}
			reply("250-localhost")
			reply("250 AUTH PLAIN")
			expect("AUTH PLAIN ")
			reply("235 ok")
			expect("MAIL FROM:<from@example.test>")
			reply("250 ok")
			expect("RCPT TO:<to@example.test>")
			reply("250 ok")
			expect("DATA")
			reply("354 ready")
			expect("Body")
			expect(".")
			if mode == "waiting for acceptance" {
				cancel()
				if err := <-result; err != errMailUnconfirmed {
					t.Fatalf("missing acceptance = %v", err)
				}
				return
			}
			if mode == "rejected" {
				reply("450 try later")
				if err := <-result; err == nil || err == errMailUnconfirmed {
					t.Fatalf("expected rejection, got %v", err)
				}
				return
			}
			reply("250 ok")
			expect("QUIT")
			if mode == "silent quit" {
				// Leave the connection open beyond the two-second QUIT limit.
				select {
				case err := <-result:
					if err != nil {
						t.Fatalf("accepted message = %v", err)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("still waiting for QUIT after acceptance")
				}
				return
			}
			if mode == "waiting for quit" {
				cancel()
			} else {
				reply("221 done")
			}
			if err := <-result; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSMTPMailerFinishesRequestMailAfterDisconnect(t *testing.T) {
	t.Setenv("FLOW_ONBOARDING_EMAILS", "false")
	p := newNoticePeers(t)
	user := p.data.Viewer
	for _, tc := range []struct{ path, subject string }{
		{"/api/auth/login", "New login to Flow"},
		{"/api/auth/forgot-password", "Reset your password"},
	} {
		t.Run(tc.subject, func(t *testing.T) {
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
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, tc.path, strings.NewReader(`{"email":"`+user.Email+`"}`))
			w := httptest.NewRecorder()
			done := make(chan struct{})
			go func() {
				defer close(done)
				if tc.path == "/api/auth/login" {
					p.service.afterSignIn(w, r, domain.AuthSession{User: user})
				} else {
					p.service.forgotPassword(w, r)
				}
			}()
			t.Cleanup(func() { <-done })
			deadline := time.Now().Add(5 * time.Second)
			_ = listener.SetDeadline(deadline)
			conn, err := listener.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(deadline)
			peer := textproto.NewConn(conn)
			exchange := func(reply, want string) {
				t.Helper()
				if err := peer.PrintfLine("%s", reply); err != nil {
					t.Fatal(err)
				}
				if line, err := peer.ReadLine(); err != nil || !strings.HasPrefix(line, want) {
					t.Fatalf("expected %q, read error %v", want, err)
				}
			}
			exchange("220 ready", "EHLO ")
			cancel()
			exchange("250 ok", "MAIL FROM:")
			exchange("250 ok", "RCPT TO:<"+user.Email+">")
			exchange("250 ok", "DATA")
			if err := peer.PrintfLine("354 ready"); err != nil {
				t.Fatal(err)
			}
			header, err := peer.ReadMIMEHeader()
			if err != nil || header.Get("Subject") != tc.subject {
				t.Fatalf("expected %q, header error %v", tc.subject, err)
			}
			if n, err := io.Copy(io.Discard, peer.DotReader()); err != nil || n == 0 {
				t.Fatalf("incomplete body (%d bytes): %v", n, err)
			}
			exchange("250 accepted", "QUIT")
			if err := peer.PrintfLine("221 done"); err != nil {
				t.Fatal(err)
			}
			<-done
			if w.Code != http.StatusOK {
				t.Fatalf("request returned HTTP %d", w.Code)
			}
		})
	}
}
