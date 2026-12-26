//go:build loadtest

package main

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"os"

	"flow/api/internal/store"
)

const traceSSEExits = true

// The stream's single writer records only the first terminal failure. Logging
// is deferred until projection and its leases have unwound. No error, event
// payload, cursor, identity or arbitrary label is retained.
type sseExitTrace struct {
	logger              *slog.Logger
	stage, kind, reason string
	retry               bool
	projection          sseProjection
}

// A retry can replace the previous attempt until the stream records an exit.
// Keep only fixed labels even when the last error wraps request-specific data.
type sseProjection struct {
	step, reason string
	attempt      int
	replay       bool
}

func sseProjectionTrace(w http.ResponseWriter) *sseExitTrace {
	writer, ok := w.(*realtimeBudgetWriter)
	if !ok || writer.exit.logger == nil || writer.exit.stage != "" {
		return nil
	}
	// A new frame may fail before it even reaches the retry loop.
	writer.exit.projection = sseProjection{}
	return &writer.exit
}

func (t *sseExitTrace) beginProjection(attempt int, replay bool) {
	if t.stage == "" {
		t.projection = sseProjection{step: "other", attempt: attempt, replay: replay}
	}
}

func (t *sseExitTrace) projectionStep(stage string) {
	if t.stage != "" || t.projection.reason != "" {
		return
	}
	switch stage {
	case "authority", "session", "cached", "policy", "access", "source", "project", "fallback", "summary", "validate":
		t.projection.step = stage
	default:
		t.projection.step = "other"
	}
}

func (t *sseExitTrace) projectionFailed(err error) {
	if t.stage == "" && t.projection.reason == "" && err != nil {
		t.projection.reason = sseExitReason("shared", err)
	}
}

func (t *sseExitTrace) start() bool {
	if os.Getenv("FLOW_LOADRIG_DIAGNOSE_REALTIME") != "1" {
		return false
	}
	t.logger = slog.Default()
	return true
}

func (t *sseExitTrace) report() {
	if t.logger == nil {
		return
	}
	if t.stage == "" {
		t.stage, t.kind, t.reason = "other", "none", "other"
	}
	attrs := []any{"stage", t.stage, "kind", t.kind, "reason", t.reason, "retry", t.retry}
	if p := t.projection; t.stage == "shared" && p.reason != "" {
		attrs = append(attrs, "projection_step", p.step, "projection_reason", p.reason,
			"projection_attempt", p.attempt, "projection_replay", p.replay)
	}
	t.logger.Warn("loadrig sse exit", attrs...)
	t.logger = nil
}

func noteSSEExit(w http.ResponseWriter, stage, kind string, err error, retry bool) {
	writer, ok := w.(*realtimeBudgetWriter)
	if !ok || writer.exit.logger == nil || writer.exit.stage != "" {
		return
	}
	t := &writer.exit
	switch stage {
	case "context", "channel", "resync", "replay", "batch", "heartbeat", "heartbeat_write", "heartbeat_flush",
		"shared", "frame_validate", "frame_budget", "admission", "session", "paged", "encoding", "write", "flush":
		t.stage = stage
	default:
		t.stage = "other"
	}
	switch kind {
	case "":
		t.kind = "none"
	case "notification.created", "notification.updated", "presence.updated", "project.updated",
		"issue.created", "issue.updated", "comment.created", "document.updated", "sync.delta", "workspace.resync_required":
		t.kind = kind
	default:
		t.kind = "other"
	}
	t.reason, t.retry = sseExitReason(t.stage, err), retry
}

func sseExitReason(stage string, err error) string {
	if err == nil {
		switch stage {
		case "channel":
			return "closed"
		case "encoding":
			return "encoding"
		case "resync":
			return "resync"
		case "write", "heartbeat_write":
			return "write"
		case "flush", "heartbeat_flush":
			return "flush"
		}
		return "other"
	}
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, errRealtimeProjectionStale):
		return "projection_stale"
	case errors.Is(err, store.ErrEventAccessStale):
		return "access_stale"
	case errors.Is(err, store.ErrResourceAccessChanged):
		return "access_changed"
	case errors.Is(err, errRealtimeBudget):
		return "transport_budget"
	case errors.Is(err, store.ErrEventSourceBudget):
		return "source_budget"
	case errors.Is(err, store.ErrMetadataWorkBudget), errors.Is(err, store.ErrMetadataPageBudget):
		return "metadata_budget"
	case errors.Is(err, store.ErrAuthForbidden), errors.Is(err, errStreamAccessRefused):
		return "denied"
	case errors.Is(err, sql.ErrNoRows):
		return "missing"
	case databaseReadUnavailable(err):
		return "database"
	default:
		return "other"
	}
}
