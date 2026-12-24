package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"
	"time"
)

func TestSMTPMailerConversation(t *testing.T) {
	identity := httptest.NewTLSServer(nil)
	defer identity.Close()
	roots := x509.NewCertPool()
	roots.AddCert(identity.Certificate())
	for _, mode := range []string{"plain", "starttls", "implicit", "waiting for acceptance", "waiting for quit", "rejected"} {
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
