package main

import (
	"context"
	"log/slog"
	"net/http"
	"time"
)

func live(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// health is the readiness probe. The startup listener intercepts it until
// the store and serving router are ready. Coordinator errors stay in the log.
func (s *server) health(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.coordinator != nil {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if err := s.coordinator.Ping(ctx); err != nil {
			if !s.healthDegraded.Swap(true) {
				slog.ErrorContext(r.Context(), "health check degraded: redis coordinator unreachable", "redis_mode", s.coordinator.Mode(), "error", err.Error())
			}
			w.Header().Set("Retry-After", "3")
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "degraded"})
			return
		}
		if s.healthDegraded.Swap(false) {
			slog.InfoContext(r.Context(), "health check recovered: redis coordinator reachable", "redis_mode", s.coordinator.Mode())
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}
