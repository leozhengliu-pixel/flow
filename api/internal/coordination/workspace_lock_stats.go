//go:build loadtest

package coordination

import (
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Workspace-lock statistics by route (load measurement). Every
// WithWorkspaceLock call through Redis is counted under the HTTP route that
// made it (WithRoute), or under "background" for work outside a request:
// acquisitions, the ones that found the lock held and waited, the wait, the
// hold, and the waits that ended busy (ErrWorkspaceLockBusy). The counts only
// grow; *Max values are process-wide maxima. They change no behaviour.

type workspaceLockStats struct {
	acquisitions, waited, waitNanos, waitMax, busy, holdNanos, holdMax atomic.Int64
}

var workspaceLockStatsByRoute sync.Map // route -> *workspaceLockStats

func workspaceLockStatsFor(ctx context.Context, workspace string) *workspaceLockStats {
	route := Route(ctx)
	// Attribute only this lock to the provider. Nested acquisitions
	// keep the original request route.
	if digest, ok := strings.CutPrefix(workspace, "chat-configuration-"); ok && len(digest) == sha256.Size*2 && strings.Trim(digest, "0123456789abcdef") == "" {
		route = "chat-configuration " + route
	}
	value, ok := workspaceLockStatsByRoute.Load(route)
	if !ok {
		value, _ = workspaceLockStatsByRoute.LoadOrStore(route, new(workspaceLockStats))
	}
	return value.(*workspaceLockStats)
}

func storeMax(target *atomic.Int64, value int64) {
	for {
		current := target.Load()
		if value <= current || target.CompareAndSwap(current, value) {
			return
		}
	}
}

// noteWait returns the start of the hold on success.
func (s *workspaceLockStats) noteWait(started time.Time, contended bool, err error) time.Time {
	if err != nil {
		if errors.Is(err, ErrWorkspaceLockBusy) {
			s.busy.Add(1)
		}
		return time.Time{}
	}
	acquired := time.Now()
	s.acquisitions.Add(1)
	if contended {
		waited := acquired.Sub(started)
		s.waited.Add(1)
		s.waitNanos.Add(int64(waited))
		storeMax(&s.waitMax, int64(waited))
	}
	return acquired
}

func (s *workspaceLockStats) noteHold(acquired time.Time) {
	held := time.Since(acquired)
	s.holdNanos.Add(int64(held))
	storeMax(&s.holdMax, int64(held))
}

// WorkspaceLockCounters reports the statistics as
// "workspaceLock <route> <counter>" entries: acquisitions, waited,
// waitNanos, waitMax, busy, holdNanos and holdMax.
func WorkspaceLockCounters() map[string]int64 {
	result := map[string]int64{}
	workspaceLockStatsByRoute.Range(func(key, value any) bool {
		route, stats := key.(string), value.(*workspaceLockStats)
		for name, counter := range map[string]*atomic.Int64{
			"acquisitions": &stats.acquisitions, "waited": &stats.waited, "waitNanos": &stats.waitNanos, "waitMax": &stats.waitMax,
			"busy": &stats.busy, "holdNanos": &stats.holdNanos, "holdMax": &stats.holdMax,
		} {
			result[WorkspaceLockCounterPrefix+route+" "+name] = counter.Load()
		}
		return true
	})
	return result
}

// WorkspaceLockCounterPrefix starts every WorkspaceLockCounters key.
const WorkspaceLockCounterPrefix = "workspaceLock "
