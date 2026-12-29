package store

import (
	"strings"
	"testing"
	"time"
)

// MeasureWriterHoldsForTesting isolates the maximum for one interval in a
// sequential test. Keep the lifetime counters and restore prior high water
// marks when the caller finishes. Only the named writer may run in the window
// under that name.
func MeasureWriterHoldsForTesting(writer string) func() (int64, time.Duration, time.Duration) {
	if !testing.Testing() || writer == "" {
		panic("writer measurement requires a test and a writer")
	}
	visit := func(fn func(*writeLockHoldStats)) {
		writeLockHolds.Range(func(key, value any) bool {
			if strings.Contains(writeLockHolderName(key.(writeLockHolder)), writer) {
				fn(value.(*writeLockHoldStats))
			}
			return true
		})
	}
	previous := map[*writeLockHoldStats]int64{}
	var holds, total int64
	visit(func(s *writeLockHoldStats) {
		holds -= s.holds.Load()
		total -= s.nanos.Load()
		previous[s] = s.longest.Swap(0)
	})
	return func() (int64, time.Duration, time.Duration) {
		var longest int64
		visit(func(s *writeLockHoldStats) {
			holds += s.holds.Load()
			total += s.nanos.Load()
			longest = max(longest, s.longest.Load())
			storeMaxInt64(&s.longest, previous[s])
		})
		return holds, time.Duration(total), time.Duration(longest)
	}
}
