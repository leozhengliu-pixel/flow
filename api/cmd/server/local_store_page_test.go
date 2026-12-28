package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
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

func TestLocalStorePageStatements(t *testing.T) {
	useProductionAggregateLookups(t)
	t.Run("requests", func(t *testing.T) {
		f := seedReferenceLists(t, 101, 2, 4)
		f.checkLocalStorePages(t, 0)

		// Exercise the reader's own count bound independently of the HTTP cap.
		issues := make([]domain.Issue, 101)
		for i := range issues {
			issues[i].ID = referenceIssue(i)
		}
		ctx, check := observeLocalStoreVersions(t, 100, 1)
		items, err := f.service.localStoreIssueRecords(ctx, f.data.Workspace.URLKey, issues)
		if err != nil || len(items) != len(issues) || items[100].Version == "0" {
			t.Fatalf("version pages returned %d items: %v", len(items), err)
		}
		check()

		// An indivisible key uses the existing point lookup between sets.
		issues = issues[:5]
		issues[2].ID = strings.Repeat("x", (16<<10)+1)
		old, err := individualIssueRecords(t.Context(), f.repository, f.data.Workspace.URLKey, issues)
		if err != nil {
			t.Fatal(err)
		}
		ctx, check = observeLocalStoreVersions(t, 2, 1, 2)
		items, err = f.service.localStoreIssueRecords(ctx, f.data.Workspace.URLKey, issues)
		if err != nil || !bytes.Equal(mustJSON(t, items), mustJSON(t, old)) {
			t.Fatalf("individual key: %v", err)
		}
		check()
	})
	t.Run("key bytes", func(t *testing.T) {
		// The first 86 keys fill exactly 16 KiB. Count UTF-8 bytes.
		f := seedReferenceRows(t, 101, 2, 4, referenceSeedOptions{issueID: func(i int) string {
			if i < 85 {
				return fmt.Sprintf("%03d", i) + strings.Repeat("é", 94)
			}
			if i == 85 {
				return strings.Repeat("z", 149)
			}
			return referenceIssue(i)
		}})
		want := f.originalPage(t, 100)
		ctx, check := observeLocalStoreVersions(t, 86, 14)
		r := f.request(t, "GET", "/api/sync/records?kind=issues&limit=100", nil)
		w := f.serveSync(t, r.WithContext(ctx), 200)
		check()
		if len(want.Items) != 100 || !want.HasMore || !bytes.Equal(w.Body.Bytes(), append(mustJSON(t, want), '\n')) {
			t.Fatal("version query boundary changed the response or cursor")
		}

		// A tombstone in the second set refuses the whole page.
		f.versionSQL(t, "UPDATE record_versions SET deleted=1 WHERE workspace_key=? AND field='issues' AND record_key=?", f.data.Workspace.URLKey, referenceIssue(99))
		r = f.request(t, "GET", "/api/sync/records?kind=issues&limit=100", nil)
		checkLocalStoreRefusal(t, f.host.Config.Handler, r, store.ErrMetadataCursor)
	})
}

func observeLocalStoreVersions(t *testing.T, widths ...int) (context.Context, func()) {
	t.Helper()
	var coverage int
	var got []int
	ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
		switch referenceSQLGroup(q) {
		case "coverage":
			coverage++
			if len(got) != 0 {
				t.Error("late coverage check")
			}
		case "versions":
			point := strings.HasPrefix(q, "SELECT version,deleted FROM record_versions")
			keys := args[1:]
			if point {
				keys = args[2:]
			}
			n, size := len(keys), 0
			for _, arg := range keys {
				size += len(arg.(string))
			}
			if coverage != 1 || n > 100 || size > 16<<10 && !point {
				t.Errorf("coverage=%d keys=%d bytes=%d", coverage, n, size)
			}
			got = append(got, n)
		}
	})
	return ctx, func() {
		t.Helper()
		if coverage != 1 || !slices.Equal(got, widths) {
			t.Fatalf("coverage=%d version widths=%v, want one check and %v", coverage, got, widths)
		}
	}
}
