//go:build loadtest

package store

import (
	"math/bits"
	"strconv"
	"sync/atomic"
	"time"
)

const measureSequencing = true

func sequencingStart() time.Time { return time.Now() }

// Fixed-size process counters for the post-commit sequencer. Keep identities
// and SQL text out of the keys. Clock intervals overlap: a post-commit call
// may contain several batches, each of which may include head updates.
var sequencing struct {
	postCommit, lockCall, exclusive, postgresBatchSQL, journalHeadSQL sequencingLatency
	lockMisses, lockErrors, batchErrors, batchRows                    atomic.Int64
	deferred, rescues, rescueErrors                                   atomic.Int64
	// Successful exclusive batches retiring 0, 1, 2, 3–4, ... 257–500 rows.
	batchSizes [11]atomic.Int64
}

// Each sample contributes to just one bucket. Upper bounds start at 1 µs,
// double through 67.1 s and end with a separate overflow bucket.
const sequencingOverflow = 27

type sequencingLatency struct {
	buckets [sequencingOverflow + 1]atomic.Int64
	nanos   atomic.Int64
}

func (h *sequencingLatency) observe(d time.Duration) {
	i := bits.Len64(uint64(max(d-1, 0) / time.Microsecond))
	h.buckets[min(i, sequencingOverflow)].Add(1)
	h.nanos.Add(int64(d))
}

func (h *sequencingLatency) since(start time.Time) {
	h.observe(time.Since(start))
}

func (h *sequencingLatency) snapshot(dst map[string]int64, stage string) {
	prefix := "sequencing." + stage + "."
	var count int64
	for i := range h.buckets {
		n := h.buckets[i].Load()
		dst[prefix+"bucket"+strconv.Itoa(i)] = n
		count += n
	}
	dst[prefix+"count"] = count
	dst[prefix+"nanos"] = h.nanos.Load()
}

// SequencingPercentile returns a nearest-rank upper bound from per-process
// deltas (sum matching buckets across replicas first). Missing data, counter
// resets, an empty interval and unbounded percentiles have no finite result.
func SequencingPercentile(delta map[string]int64, stage string, percentile int) (time.Duration, bool) {
	prefix := "sequencing." + stage + "."
	count := delta[prefix+"count"]
	if count <= 0 || percentile < 1 || percentile > 100 {
		return 0, false
	}
	rank := count/100*int64(percentile) + (count%100*int64(percentile)+99)/100
	var seen int64
	var upper time.Duration
	for i := 0; i <= sequencingOverflow; i++ {
		n, ok := delta[prefix+"bucket"+strconv.Itoa(i)]
		if !ok || n < 0 || n > count-seen {
			return 0, false
		}
		seen += n
		if upper == 0 && seen >= rank && i < sequencingOverflow {
			upper = time.Microsecond << i
		}
	}
	if seen != count || upper == 0 {
		return 0, false
	}
	return upper, true
}

func sequencingCounters(dst map[string]int64) {
	sequencing.postCommit.snapshot(dst, "postCommit")
	sequencing.lockCall.snapshot(dst, "lockCall")
	sequencing.exclusive.snapshot(dst, "exclusive")
	sequencing.postgresBatchSQL.snapshot(dst, "postgresBatchSQL")
	sequencing.journalHeadSQL.snapshot(dst, "journalHeadSQL")
	dst["sequencing.lockMisses"] = sequencing.lockMisses.Load()
	dst["sequencing.lockErrors"] = sequencing.lockErrors.Load()
	dst["sequencing.batchErrors"] = sequencing.batchErrors.Load()
	dst["sequencing.batchRows"] = sequencing.batchRows.Load()
	dst["sequencing.deferred"] = sequencing.deferred.Load()
	dst["sequencing.rescues"] = sequencing.rescues.Load()
	dst["sequencing.rescueErrors"] = sequencing.rescueErrors.Load()
	var commits int64
	for i := range sequencing.batchSizes {
		n := sequencing.batchSizes[i].Load()
		dst["sequencing.batchSize.bucket"+strconv.Itoa(i)] = n
		commits += n
	}
	dst["sequencing.batchCommits"] = commits
}

func recordSequencingBatch(rows int) {
	i := 0
	if rows > 0 {
		i = 1 + bits.Len(uint(rows-1))
	}
	sequencing.batchSizes[min(i, len(sequencing.batchSizes)-1)].Add(1)
	sequencing.batchRows.Add(int64(rows))
}
