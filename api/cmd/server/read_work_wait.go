package main

import (
	"bytes"
	"context"
	"log/slog"
	"maps"
	"net/http"
	"time"

	"flow/api/internal/store"
)

// waitForContendedReads lets a page read wait for room in the process
// metadata work budget instead of answering 503 while concurrent reads hold
// it. Reads admit their work without waiting (they hold SQL snapshots and
// connections while they admit), so under load a read can be refused room the
// budget would give it moments later. Each attempt of a GET or HEAD records
// its work demand; when the handler answers 503 after such a contention
// refusal and has sent nothing else, the 503 is held back, the request waits
// holding no work, projection slot or connection until the budget has room
// for everything the attempt needed, and runs again. A read that still finds
// no room by the wait bound (the writers' bound, 5 s) gets the held 503.
// Refusals of work no budget admits answer at once, as before.
//
// It wraps the projection gate, so every attempt takes its own gate slot and
// authorization afresh.
func (s *server) waitForContendedReads(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.store == nil || r.Method != http.MethodGet && r.Method != http.MethodHead || r.Header.Get("Upgrade") != "" {
			next.ServeHTTP(w, r)
			return
		}
		var rate issueReadRetry
		var deadline time.Time
		header := w.Header().Clone()
		started := time.Now()
		for attempt := 1; ; attempt++ {
			ctx, demand := s.store.WithMetadataReadDemand(r.Context())
			if demand == nil {
				next.ServeHTTP(w, r)
				return
			}
			held := &contendedReadResponse{ResponseWriter: w, demand: demand}
			ctx = context.WithValue(ctx, readRateRetryKey{r.URL}, &rate)
			next.ServeHTTP(held, r.WithContext(ctx))
			if !held.refused {
				if attempt > 1 {
					slog.InfoContext(r.Context(), "read waited for metadata work", "request_id", serverRequestIDFrom(r.Context()),
						"attempts", attempt, "waited_ms", time.Since(started).Milliseconds())
				}
				return
			}
			if deadline.IsZero() {
				deadline = started.Add(store.MetadataReadWait())
			}
			if !s.store.AwaitMetadataRead(r.Context(), demand, deadline) {
				slog.WarnContext(r.Context(), "read refused after waiting for metadata work", "request_id", serverRequestIDFrom(r.Context()),
					"phase", "work_wait", "budget_scope", "process_admission", "budget_refusal", "contended",
					"attempts", attempt, "waited_ms", time.Since(started).Milliseconds())
				held.replay()
				return
			}
			clear(w.Header())
			maps.Copy(w.Header(), header)
		}
	})
}

// contendedReadResponse passes a response through unless the handler answers
// 503 after its read was refused for room: that answer is held so the read
// can run again.
type contendedReadResponse struct {
	http.ResponseWriter
	demand  *store.MetadataReadDemand
	wrote   bool
	refused bool
	body    bytes.Buffer
}

func (c *contendedReadResponse) WriteHeader(status int) {
	if c.wrote || c.refused {
		return
	}
	if status == http.StatusServiceUnavailable && c.demand.Contended() {
		c.refused = true
		return
	}
	if status >= 200 {
		c.wrote = true
	}
	c.ResponseWriter.WriteHeader(status)
}

func (c *contendedReadResponse) Write(p []byte) (int, error) {
	if !c.wrote && !c.refused {
		c.WriteHeader(http.StatusOK)
	}
	if c.refused {
		// A refusal body is a short JSON error.
		if c.body.Len() < 64<<10 {
			c.body.Write(p)
		}
		return len(p), nil
	}
	return c.ResponseWriter.Write(p)
}

func (c *contendedReadResponse) Flush() {
	if c.refused {
		return
	}
	if !c.wrote {
		c.WriteHeader(http.StatusOK)
	}
	_ = http.NewResponseController(c.ResponseWriter).Flush()
}

func (c *contendedReadResponse) Unwrap() http.ResponseWriter { return c.ResponseWriter }

func (c *contendedReadResponse) replay() {
	c.ResponseWriter.WriteHeader(http.StatusServiceUnavailable)
	_, _ = c.ResponseWriter.Write(c.body.Bytes())
}
