package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

func TestLocalStorePageCost(t *testing.T) {
	if flag.Lookup("test.run").Value.String() != "^"+t.Name()+"$" {
		t.Skip("measure with -run '^TestLocalStorePageCost$'")
	}
	useProductionAggregateLookups(t)
	f := seedReferenceLists(t, 20_000, 2_500, 800)
	t.Logf("%s issues=20000 projects=2500 members=%d", f.db.driver, len(f.people))
	f.checkLocalStorePages(t, 7)
}

func (f referenceFixture) checkLocalStorePages(t *testing.T, runs int) {
	t.Helper()
	rec, err := telemetry.New(telemetry.Options{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	t.Cleanup(func() { rec.Close(context.Background()) })
	for _, test := range []struct {
		method string
		size   int
	}{{"GET", 5}, {"GET", 100}, {"POST", 5}, {"POST", 50}} {
		keys := make([]store.RecordKey, test.size)
		for i := range keys {
			keys[i] = store.RecordKey{Kind: "issues", ID: referenceIssue(i)}
		}
		if test.method == "POST" {
			slices.Reverse(keys)
		}
		var wall, held, sqlHeld []time.Duration
		for i := 0; i <= runs; i++ {
			var r *http.Request
			if test.method == "GET" {
				r = f.request(t, "GET", fmt.Sprintf("/api/sync/records?kind=issues&limit=%d", test.size), nil)
			} else {
				r = f.request(t, "POST", "/api/sync/batch", map[string]any{"projection": "summary", "keys": keys})
			}
			// Observe only the first request. The median excludes the observer.
			w, elapsed, lock, sql := f.measure(t, rec, r, i == 0, test.size)
			var page store.RecordPage
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Items) != test.size {
				t.Fatalf("%s %d: HTTP %d, %d items", test.method, test.size, w.Code, len(page.Items))
			}
			for j, item := range page.Items {
				if item.Key != keys[j] || item.Missing || item.Version == "" || item.Version == "0" {
					t.Fatalf("%s %d: unexpected key or version at %d", test.method, test.size, j)
				}
			}
			if i != 0 {
				wall = append(wall, elapsed)
				held = append(held, lock)
				sqlHeld = append(sqlHeld, sql)
			}
		}
		if runs > 0 {
			slices.Sort(wall)
			slices.Sort(held)
			slices.Sort(sqlHeld)
			t.Logf("%s size=%d n=%d request p50=%s workspace lock held p50=%s instrumented SQL locks held p50=%s", test.method, test.size, runs, wall[runs/2], held[runs/2], sqlHeld[runs/2])
		}
	}
}
