//go:build !loadtest

package store

import "time"

const measureSequencing = false

func sequencingStart() time.Time { return time.Time{} }

// Sequencing measurements exist only in load-test builds
// (sequencing_metrics.go).
var sequencing struct {
	postCommit, lockCall, exclusive, postgresBatchSQL, journalHeadSQL sequencingLatency
	lockMisses, lockErrors, batchErrors                               sequencingCount
	deferred, rescues, rescueErrors                                   sequencingCount
}

type sequencingLatency struct{}

func (sequencingLatency) observe(time.Duration) {}
func (sequencingLatency) since(time.Time)       {}

type sequencingCount struct{}

func (sequencingCount) Add(int64) {}

func sequencingCounters(map[string]int64) {}
func recordSequencingBatch(int)           {}
