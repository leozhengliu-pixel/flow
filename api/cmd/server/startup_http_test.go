package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"testing"
	"time"

	appconfig "flow/api/internal/config"
)

func TestStartupHTTPRespondsWhileApplicationIsUnpublished(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	startup, err := listenForStartup(ctx, appconfig.Config{HTTPAddr: "127.0.0.1:0"}, cancel)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = startup.server.Close()
		if err := <-startup.done; !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	})
	upstream := &url.URL{Scheme: "http", Host: startup.address}
	proxy := httptest.NewServer(httputil.NewSingleHostReverseProxy(upstream))
	defer proxy.Close()
	client := proxy.Client()
	client.Timeout = time.Second
	check := func(method, path string, want int, retry string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, proxy.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != want || res.Header.Get("Retry-After") != retry {
			t.Fatalf("%s %s: status=%d Retry-After=%q", method, path, res.StatusCode, res.Header.Get("Retry-After"))
		}
	}
	check(http.MethodGet, "/api/live", http.StatusOK, "")
	check(http.MethodGet, "/api/live%3bextra", http.StatusBadRequest, "")
	check(http.MethodGet, "/api/health", http.StatusServiceUnavailable, "3")
	check(http.MethodGet, "/api/account/bootstrap", http.StatusServiceUnavailable, "3")
	check(http.MethodPost, "/api/issues", http.StatusServiceUnavailable, "3")

	// A stalled upload must get the startup response before sending its body.
	conn, err := net.DialTimeout("tcp", startup.address, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(conn, "POST /api/issues HTTP/1.1\r\nHost: localhost\r\nContent-Length: 32\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusServiceUnavailable || res.Header.Get("Retry-After") != "3" {
		t.Fatalf("stalled upload: status=%d Retry-After=%q", res.StatusCode, res.Header.Get("Retry-After"))
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", (&server{}).health)
	mux.HandleFunc("GET /api/account/bootstrap", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) })
	var handler http.Handler = mux
	startup.serving.Store(&handler)
	check(http.MethodGet, "/api/health%3bextra", http.StatusBadRequest, "")
	check(http.MethodGet, "/api/health", http.StatusOK, "")
	check(http.MethodGet, "/api/account/bootstrap", http.StatusAccepted, "")
}
