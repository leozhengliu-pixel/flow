package telemetry

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"
)

const slowLogFlushInterval = 250 * time.Millisecond

const (
	slowQueueFull = iota
	slowBackoff
	slowExportFailed
	slowExportRejected
	slowExportPartial
	slowLogReasonCount
)

var slowLogReasons = [slowLogReasonCount]string{"queue_full", "backoff", "export_failed", "export_rejected", "partial_unconfirmed"}

type slowLogCounts [slowLogReasonCount]int64

type slowLogStats struct {
	selected, accepted atomic.Int64
	dropped            [slowLogReasonCount]atomic.Int64

	// Only the log exporter updates summary cursors.
	summarized, logged slowLogCounts
	lastWarning        time.Time
}

func (s *slowLogStats) counts() (counts slowLogCounts) {
	for reason := range counts {
		counts[reason] = s.dropped[reason].Load()
	}
	return counts
}

func (c slowLogCounts) since(previous slowLogCounts) slowLogCounts {
	for reason := range c {
		c[reason] -= previous[reason]
	}
	return c
}

func (s *slowLogStats) warn(at time.Time, final bool) {
	if !final && at.Sub(s.lastWarning) < 5*time.Second {
		return
	}
	counts := s.counts()
	delta := counts.since(s.logged)
	if delta == (slowLogCounts{}) {
		return
	}
	var attrs []slog.Attr
	for reason, count := range delta {
		if count != 0 {
			attrs = append(attrs, slog.Int64(slowLogReasons[reason], count))
		}
	}
	slog.LogAttrs(context.Background(), slog.LevelWarn, "flow.request.slow_summary", attrs...)
	s.logged, s.lastWarning = counts, at
}

func (r *Recorder) flushLogs(ctx context.Context, at time.Time) {
	stats, target := &r.slowLogs, &r.targets[logs]
	defer stats.warn(at, false)
	n := len(r.eventQueue)
	if at.Before(target.retryAt) {
		if n != 0 {
			var slow int64
			for range n {
				if (<-r.eventQueue).kind == slowRequest {
					slow++
				}
			}
			r.batchDrops[logs].Add(1)
			r.recordDrops[logs].Add(int64(n))
			stats.dropped[slowBackoff].Add(slow)
		}
		return
	}
	counts := stats.counts()
	delta := counts.since(stats.summarized)
	if n == 0 && delta == (slowLogCounts{}) {
		return
	}
	batch := make([]event, 0, n+1)
	var slow int64
	for range n {
		e := <-r.eventQueue
		if e.kind == slowRequest {
			slow++
		}
		batch = append(batch, e)
	}
	if delta != (slowLogCounts{}) {
		batch = append(batch, event{kind: slowRequestSummary, slowLoss: &delta})
	}
	outcome := target.send(ctx, logs, at, &r.batchDrops[logs], func() proto.Message { return r.logData(batch) })
	if outcome == exportAccepted {
		stats.accepted.Add(slow)
		stats.summarized = counts
		return
	}
	r.recordDrops[logs].Add(int64(n))
	reason := slowExportRejected
	switch outcome {
	case exportRetry:
		reason = slowExportFailed
	case exportPartial:
		// OTLP reports a count but does not identify the rejected records.
		reason = slowExportPartial
	}
	stats.dropped[reason].Add(slow)
}
