package store

import (
	"math"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Write-lock holds by writer (load measurement). A live store's write lock
// (coldWriteMutex.local) records, when it is taken, the calling frames; when
// it is returned, the hold is added to the writer those frames name. HOT
// writers wait for whichever writer holds the lock, so the holders with the
// largest total explain the HOT lock waits. The cost is one runtime.Callers
// per acquisition.

// writeLockHoldFrames is how many caller frames identify a holder.
const writeLockHoldFrames = 12

type writeLockHolder [writeLockHoldFrames]uintptr

type writeLockHoldStats struct{ holds, nanos, longest atomic.Int64 }

var writeLockHolds sync.Map // writeLockHolder -> *writeLockHoldStats

func noteWriteLockHold(holder *writeLockHolder, started time.Time) {
	held := int64(time.Since(started))
	value, ok := writeLockHolds.Load(*holder)
	if !ok {
		value, _ = writeLockHolds.LoadOrStore(*holder, new(writeLockHoldStats))
	}
	stats := value.(*writeLockHoldStats)
	stats.holds.Add(1)
	stats.nanos.Add(held)
	storeMaxInt64(&stats.longest, held)
	if collectColdGateMetrics() {
		writeLockHoldBuckets[writeLockHoldBucket(held)].Add(1)
	}
}

// Write-lock hold distribution (load measurement): every hold of a live
// store's write lock counts in one bucket. Bucket i counts holds up to
// writeLockHoldBucketBound(i), bounds growing by 2^(1/4) with exact
// boundaries at the gate's 250 ms and 1 s thresholds.
const writeLockHoldBucketCount = 96
const writeLockFirstBound = 1e9 / (1 << 14)

var writeLockHoldBuckets [writeLockHoldBucketCount]atomic.Int64

// writeLockHoldBucketBound is bucket i's upper bound in nanoseconds.
func writeLockHoldBucketBound(i int) int64 {
	return int64(writeLockFirstBound * math.Exp2(float64(i)/4))
}

func writeLockHoldBucket(nanos int64) int {
	if nanos <= writeLockHoldBucketBound(0) {
		return 0
	}
	i := int(math.Ceil(4 * math.Log2(float64(nanos)/writeLockFirstBound)))
	for i > 0 && writeLockHoldBucketBound(i-1) >= nanos {
		i-- // float rounding at a bound
	}
	return min(i, writeLockHoldBucketCount-1)
}

// WriteLockHoldBucketKey names bucket i in ColdMetricsSnapshot; its value
// counts holds up to WriteLockHoldBucketBoundNanos(i).
func WriteLockHoldBucketKey(i int) string { return "writeLockHoldBucket " + strconv.Itoa(i) }

// WriteLockHoldBucketBoundNanos is the upper bound of hold bucket i.
func WriteLockHoldBucketBoundNanos(i int) int64 { return writeLockHoldBucketBound(i) }

// WriteLockHoldBuckets is the number of hold buckets.
const WriteLockHoldBuckets = writeLockHoldBucketCount

// writeLockHoldSkipped are frames of the lock and of the shared mutation
// plumbing, which name no writer.
var writeLockHoldSkipped = []string{
	"store.(*coldWriteMutex).", "sync.(*Mutex).", "store.mutationAttempts", "store.(*SQLiteStore).mutationAttempt",
	"store.(*SQLiteStore).withWorkspaceLock", "runtime.",
}

// writeLockHolderName names a holder by its first three frames outside the
// lock plumbing (innermost first, package prefixes dropped).
func writeLockHolderName(holder writeLockHolder) string {
	pcs := holder[:]
	if i := slices.Index(pcs, 0); i >= 0 {
		pcs = pcs[:i]
	}
	frames := runtime.CallersFrames(pcs)
	names := []string{}
	prefix := ""
	if first, _ := runtime.CallersFrames(pcs).Next(); strings.Contains(first.Function, "(*coldWriteMutex).") {
		prefix = "COLD " // a COLD facade took the shared lock
	}
	for len(names) < 3 {
		frame, more := frames.Next()
		name := frame.Function
		if i := strings.LastIndexByte(name, '/'); i >= 0 {
			name = name[i+1:]
		}
		if i := strings.Index(name, ".func"); i >= 0 {
			name = name[:i] // a closure is named by its function
		}
		skip := name == ""
		for _, prefix := range writeLockHoldSkipped {
			if strings.HasPrefix(name, prefix) {
				skip = true
			}
		}
		if !skip {
			name = strings.TrimPrefix(strings.TrimPrefix(name, "store."), "(*SQLiteStore).")
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
		if !more {
			break
		}
	}
	if len(names) == 0 {
		return prefix + "unknown"
	}
	return prefix + strings.Join(names, "<")
}

// WriteLockHoldsSnapshot reports the write-lock holds by writer name: count,
// total nanoseconds and the longest hold.
func WriteLockHoldsSnapshot() map[string][3]int64 {
	result := map[string][3]int64{}
	writeLockHolds.Range(func(key, value any) bool {
		stats := value.(*writeLockHoldStats)
		name := writeLockHolderName(key.(writeLockHolder))
		previous := result[name]
		result[name] = [3]int64{previous[0] + stats.holds.Load(), previous[1] + stats.nanos.Load(), max(previous[2], stats.longest.Load())}
		return true
	})
	return result
}
