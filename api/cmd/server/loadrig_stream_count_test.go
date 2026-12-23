//go:build loadtest

package main

import (
	"context"
	"net/http"
	"strconv"
	"strings"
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
