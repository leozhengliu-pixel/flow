package main

import (
	"context"
	"encoding/json"
	"flag"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

const rowAuthorizationPath = "/api/issue-records/batch"

func rowAuthorizationGroup(q string) string {
	if !strings.Contains(q, " FROM workspace_metadata_records WHERE ") {
		return "other"
	}
	var pcs [32]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, ".refreshReferences") {
			switch {
			case strings.HasPrefix(q, "SELECT COUNT(*)"):
				return "count"
			case strings.HasPrefix(q, "SELECT field,record_key,"):
				return "lengths"
			case strings.HasPrefix(q, "SELECT SUBSTR("):
				return "chunks"
			case strings.Contains(q, " THEN data ELSE NULL END"):
				return "bodies"
			}
		}
		if !more {
			return "other"
		}
	}
}

func rowAuthorizationLockTime() time.Duration {
	var total time.Duration
	for name, sample := range store.WriteLockHoldsSnapshot() {
		if strings.Contains(name, "mutateBoundedIssueBatch") {
			total += time.Duration(sample[1])
		}
	}
	return total
}

// Only -run '^TestRowAuthorizationCost$' adds the large workspace and
// seven requests per size without the statement observer.
func TestRowAuthorizationCost(t *testing.T) {
	useProductionAggregateLookups(t)
	issues, projects, runs := 1010, 2, 0
	if flag.Lookup("test.run").Value.String() == "^"+t.Name()+"$" {
		issues, projects, runs = 20_000, 2500, 7
	}
	f := seedReferenceRows(t, issues, projects, 800, referenceSeedOptions{editIssue: func(n int, issue *domain.Issue, users []domain.User) {
		// Two disjoint sets of 399 creators. Both 500-issue pages also
		// reference the same team and state. The small batch uses three creators.
		if n < 1000 {
			issue.Creator = users[n/500*399+n%500%399]
		} else {
			issue.Creator = users[n%3]
		}
	}})
	rec, err := telemetry.New(telemetry.Options{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	t.Cleanup(func() { rec.Close(context.Background()) })
	t.Logf("%s issues=%d projects=%d members=%d", f.db.driver, issues, projects, len(f.people))
	for _, size := range []struct{ start, n, distinct, rows, pages int }{{1000, 10, 5, 5, 1}, {0, 1000, 800, 802, 4}} {
		ids := make([]string, size.n)
		for i := range ids {
			ids[i] = referenceIssue(size.start + i)
		}
		var walls, holds []time.Duration
		for run := 0; run <= runs; run++ {
			priority := 2 + run%2
			r := f.request(t, http.MethodPost, rowAuthorizationPath, domain.BatchIssueUpdateInput{IssueIDs: ids, Update: domain.IssueUpdateInput{Priority: &priority}})
			ctx := rec.BeginRequest(t.Context(), r.URL.Path, r.Method)
			var tx atomic.Int64
			counts, rows := map[string]int{}, map[string]int{}
			keys := map[string]bool{}
			driver := map[string]time.Duration{}
			var mu sync.Mutex
			var multiUser bool
			stages := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
			elapsed := func(stage telemetry.Stage) time.Duration {
				return time.Duration(stages.Index(int(stage)).FieldByName("total").Int())
			}
			group, last := "other", time.Duration(0)
			split := func() {
				next := elapsed(telemetry.SQL)
				driver[group] += next - last
				last = next
			}
			if run == 0 {
				ctx = store.WithSQLTransactionCountForTesting(ctx, &tx)
				ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
					mu.Lock()
					defer mu.Unlock()
					split()
					group = rowAuthorizationGroup(q)
					counts[group]++
					switch group {
					case "count":
						rows[group]++
					case "lengths":
						// One matching physical row per fixture key.
						rows[group] += len(args) - 1
						for _, arg := range args[1:] {
							keys[arg.(string)] = true
						}
					case "bodies":
						// Every point SELECT or ordinal must return exactly
						// one body for this request to succeed.
						width := strings.Count(q, " THEN data ELSE NULL END")
						rows[group] += width
						if width > 1 && len(args) == 4*width && args[2] == "users" && args[6] == "users" {
							multiUser = true
						}
					}
				})
			}
			w := httptest.NewRecorder()
			before := rowAuthorizationLockTime()
			start := time.Now()
			f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
			wall := time.Since(start)
			held := rowAuthorizationLockTime() - before
			rec.EndRequest(ctx, w.Code, false, 0)
			var got []domain.Issue
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || len(got) != size.n {
				t.Fatalf("size=%d run=%d HTTP %d issues=%d", size.n, run, w.Code, len(got))
			}
			for i, issue := range got {
				if issue.ID != ids[i] || issue.Priority != priority || issue.Version != int64(run+2) {
					t.Fatalf("issue %d: %s priority=%d version=%d", i, issue.ID, issue.Priority, issue.Version)
				}
			}
			if held <= 0 {
				t.Fatal("batch writer lock hold missing")
			}
			if run > 0 {
				walls, holds = append(walls, wall), append(holds, held)
				continue
			}
			mu.Lock()
			split()
			wait := elapsed(telemetry.WriteLockWait) + elapsed(telemetry.WriteWorkWait) + elapsed(telemetry.ColdSlotWait) + elapsed(telemetry.MetadataReadQueue)
			t.Logf("issues=%d references=%d tx=%d statements=%v rows=%v driverSQL=%v admissionWait=%s serverLessSQLAndWait=%s wall=%s batchLockHeld=%s", size.n, len(keys), tx.Load(), counts, rows, driver, wait, wall-last-wait, wall, held)
			if tx.Load() == 0 || counts["count"] != size.pages || counts["lengths"] != size.pages || counts["bodies"] == 0 || counts["chunks"] != 0 || len(keys) != size.distinct || rows["lengths"] != size.rows || rows["bodies"] != size.rows {
				t.Errorf("want %d distinct keys, %d length pages and %d short bodies", size.distinct, size.pages, size.rows)
			}
			if size.n == 1000 && (!multiUser || counts["bodies"] >= rows["bodies"]) {
				t.Errorf("want a multi-user read and fewer body statements than bodies, got multiUser=%t statements=%d bodies=%d", multiUser, counts["bodies"], rows["bodies"])
			}
			mu.Unlock()
		}
		if runs > 0 {
			slices.Sort(walls)
			slices.Sort(holds)
			t.Logf("issues=%d references=%d n=%d request p50=%s batch lock held p50=%s", size.n, size.distinct, runs, walls[runs/2], holds[runs/2])
		}
	}
}
