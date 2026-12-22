package coordination

import (
	"context"
	"errors"
	"sort"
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

type routeKey struct{}

// BackgroundRoute labels work that no HTTP route started.
const BackgroundRoute = "background"

// WithRoute labels ctx with the route pattern serving the request
// ("PATCH /api/projects/{id}"), which the workspace-lock statistics group by.
func WithRoute(ctx context.Context, pattern string) context.Context {
	if pattern == "" {
		return ctx
	}
	return context.WithValue(ctx, routeKey{}, pattern)
}

// Route reports the route WithRoute put on ctx, or BackgroundRoute.
func Route(ctx context.Context) string {
	if ctx != nil {
		if pattern, ok := ctx.Value(routeKey{}).(string); ok && pattern != "" {
			return pattern
		}
	}
	return BackgroundRoute
}

type workspaceLockStats struct {
	acquisitions, waited, waitNanos, waitMax, busy, holdNanos, holdMax atomic.Int64
}

var workspaceLockStatsByRoute sync.Map // route -> *workspaceLockStats

func workspaceLockStatsFor(ctx context.Context) *workspaceLockStats {
	route := Route(ctx)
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

// noteWorkspaceLockWait records the end of a wait for the lock: acquired, or
// refused with err. contended: the lock was held when the caller first asked.
func (s *workspaceLockStats) noteWait(waited time.Duration, contended bool, err error) {
	if err != nil {
		if errors.Is(err, ErrWorkspaceLockBusy) {
			s.busy.Add(1)
		}
		return
	}
	s.acquisitions.Add(1)
	if contended {
		s.waited.Add(1)
		s.waitNanos.Add(int64(waited))
		storeMax(&s.waitMax, int64(waited))
	}
}

func (s *workspaceLockStats) noteHold(held time.Duration) {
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

// WorkspaceLockRoutes lists the routes with statistics, sorted.
func WorkspaceLockRoutes() []string {
	routes := []string{}
	workspaceLockStatsByRoute.Range(func(key, _ any) bool {
		routes = append(routes, key.(string))
		return true
	})
	sort.Strings(routes)
	return routes
}
