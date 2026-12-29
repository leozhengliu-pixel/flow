package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	appconfig "flow/api/internal/config"
	"flow/api/internal/telemetry"
)

type startupHTTP struct {
	ctx      context.Context
	server   *http.Server
	address  string
	done     chan error
	serving  atomic.Pointer[http.Handler]
	fallback http.Handler
}

// The public listener depends only on config until the full router is ready.
// A single publication also releases the optional coding runtime listener.
func listenForStartup(ctx context.Context, cfg appconfig.Config, cancel context.CancelCauseFunc) (*startupHTTP, error) {
	h := &startupHTTP{ctx: ctx, done: make(chan error, 1)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/live", live)
	mux.HandleFunc("/", startupUnavailable)
	policy := newSecurityHeaderPolicy(cfg.SecurityHeaders, cfg.AppURL, "")
	h.fallback = pathGuard{next: withSecurityHeaders(policy, apiErrorEnvelope(mux)), policy: policy}
	h.server = &http.Server{Addr: cfg.HTTPAddr, Handler: h, ReadHeaderTimeout: 5 * time.Second}
	err := telemetry.RunStartupPhase(ctx, telemetry.StartupListener, func() error {
		listener, err := net.Listen("tcp", cfg.HTTPAddr)
		if err != nil {
			return err
		}
		h.address = listener.Addr().String()
		go func() {
			err := h.server.Serve(listener)
			if !errors.Is(err, http.ErrServerClosed) {
				cancel(err)
			}
			h.done <- err
		}()
		return nil
	})
	return h, err
}

func (h *startupHTTP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/live" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		h.fallback.ServeHTTP(w, r)
		return
	}
	if next := h.serving.Load(); next != nil && h.ctx.Err() == nil {
		(*next).ServeHTTP(w, r)
		return
	}
	h.fallback.ServeHTTP(w, r)
}

func (h *startupHTTP) runtimeHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.serving.Load() == nil || h.ctx.Err() != nil {
			h.fallback.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func startupUnavailable(w http.ResponseWriter, r *http.Request) {
	if r.ProtoMajor == 1 && r.ContentLength != 0 {
		// A client sending a request body should receive the refusal before EOF.
		w.Header().Set("Connection", "close")
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Retry-After", "3")
	writeError(w, http.StatusServiceUnavailable, "Server is starting")
}
