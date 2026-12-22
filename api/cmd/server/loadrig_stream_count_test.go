//go:build loadtest

package main

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
)

func loadRigStreamCounts(ctx context.Context, client *http.Client, endpoints []string, on bool) []map[string]int64 {
	counts := make([]map[string]int64, len(endpoints))
	for i, endpoint := range endpoints {
		if on {
			_, _ = loadRigCall(ctx, client, http.MethodGet, endpoint+"/stream-counts", "", nil, &counts[i])
		}
	}
	return counts
}

// The benchmark prints the codes of every operation in full, so each
// replica's counters travel as one operation without requests.
func loadRigStreamReport(report map[string]any, before, after []map[string]int64) {
	ops, _ := report["ops"].(map[string]loadRigSummary)
	for i := range after {
		if ops == nil || before[i] == nil || after[i] == nil {
			continue
		}
		codes := map[string]int64{}
		for name, value := range after[i] {
			if strings.HasPrefix(name, "now.") {
				codes[name+".start"], codes[name+".end"] = before[i][name], value
				continue
			}
			if n := value - before[i][name]; n != 0 {
				codes[name] = n
			}
		}
		ops["stream.replica"+strconv.Itoa(i)] = loadRigSummary{Codes: codes}
	}
}

// loadRigAnswer is one kind of answer of one replica, as the client got it.
type loadRigAnswer struct {
	replica, code int
	op, cause     string
}

func (d *loadRigDriver) countAnswer(replica int, op string, code int, cause string) {
	n, _ := d.answers.LoadOrStore(loadRigAnswer{replica, code, op, cause}, new(atomic.Int64))
	n.(*atomic.Int64).Add(1)
}

func (d *loadRigDriver) reportAnswers(report map[string]any) {
	ops, _ := report["ops"].(map[string]loadRigSummary)
	d.answers.Range(func(key, value any) bool {
		answer := key.(loadRigAnswer)
		summary, ok := ops["stream.replica"+strconv.Itoa(answer.replica)]
		if !ok {
			return true
		}
		name := "answer." + answer.op + "." + strconv.Itoa(answer.code)
		if answer.cause != "" {
			name += "." + answer.cause
		}
		summary.Codes[name] = value.(*atomic.Int64).Load()
		return true
	})
}
