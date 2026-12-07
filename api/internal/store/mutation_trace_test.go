package store

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestSlowMutationTraceLogsStages(t *testing.T) {
	var buffer bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buffer, nil)))
	defer slog.SetDefault(previous)
	ctx, trace := startMutationTrace(context.Background())
	traceStart(ctx, "full")
	traceLocked(ctx)
	traceMark(ctx, "clone")
	traceLoadMark(ctx, "issue")
	traceLoadMark(ctx, "discussion")
	traceMark(ctx, "load")
	traceUnlocked(ctx)
	trace.report("acme", "team.archived", nil)
	if buffer.Len() != 0 {
		t.Fatalf("fast mutation was logged: %s", buffer.String())
	}
	trace.start = trace.start.Add(-2 * slowMutationThreshold())
	trace.report("acme", "team.archived", nil)
	line := buffer.String()
	for _, want := range []string{"slow workspace mutation", "event=team.archived", "workspace=acme", "path=full", "lock_wait=", "clone=", "load=", "load_detail=", "issue=", "discussion="} {
		if !strings.Contains(line, want) {
			t.Fatalf("log line %q misses %q", line, want)
		}
	}
}

// A write inside a request's trace marks its stages there: the request is
// logged once, with its own stages around the write's, timed from arrival.
func TestSlowMutationRequestTraceNestsWrites(t *testing.T) {
	var buffer bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buffer, nil)))
	defer slog.SetDefault(previous)
	ctx, report := StartMutationTrace(context.Background(), time.Now().Add(-2*slowMutationThreshold()), "request_id", "req-1")
	TraceMutationStage(ctx, "authorize")
	writeCtx, write := startMutationTrace(ctx)
	traceStart(writeCtx, "resident")
	traceMark(writeCtx, "point_read")
	traceLocked(writeCtx)
	traceMark(writeCtx, "commit")
	traceUnlocked(writeCtx)
	write.report("acme", "document.updated", nil)
	if buffer.Len() != 0 {
		t.Fatalf("the nested write logged itself: %s", buffer.String())
	}
	TraceMutationStage(ctx, "respond")
	report("acme", "document.updated", nil)
	line := buffer.String()
	if strings.Count(line, "slow workspace mutation") != 1 {
		t.Fatalf("log %q", line)
	}
	for _, want := range []string{"path=resident", "request_id=req-1", "authorize=", "point_read=", "lock_wait=", "commit=", "respond="} {
		if !strings.Contains(line, want) {
			t.Fatalf("log line %q misses %q", line, want)
		}
	}
	if strings.Index(line, "authorize=") > strings.Index(line, "point_read=") || strings.Index(line, "commit=") > strings.Index(line, "respond=") {
		t.Fatalf("stages out of order: %q", line)
	}
}
