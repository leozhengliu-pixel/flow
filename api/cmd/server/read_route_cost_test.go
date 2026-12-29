package main

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

const readCostSamples = 15

type readCostFixture struct {
	referenceFixture
	ctx   context.Context
	rec   *telemetry.Recorder
	pools []*sql.DB
}

func newReadCostFixture(t *testing.T, sparse bool) readCostFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 11*time.Minute)
	t.Cleanup(cancel)
	cfg := metadataPrepareDatabase(t)
	var pools []*sql.DB
	opts := referenceSeedOptions{config: &cfg}
	opts.deadline, _ = ctx.Deadline()
	opts.beforeServe = func(repo *store.SQLiteStore) {
		_, _, pools = candidatePools(repo, cfg.Driver)
	}
	opts.afterProjects = func(d *domain.Bootstrap) {
		at := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)
		d.Documents = make([]domain.Document, 5000)
		for i := range d.Documents {
			id := fmt.Sprintf("guide-%04d", i)
			d.Documents[i] = domain.Document{
				ID: id, SlugID: id, Title: fmt.Sprintf("Orchard harvest %04d", i),
				Content: "Picking and packing instructions.", Version: 1, Creator: d.Viewer,
				TeamIDs: []string{d.Teams[0].ID}, CreatedAt: at, UpdatedAt: at.Add(time.Duration(i) * time.Minute),
			}
			if i < 5 {
				d.Documents[i].Content += " Saffron marigold."
			}
			d.Documents[i].Restricted = sparse && i%10 != 0
		}
	}
	f := seedReferenceRows(t, 20000, 2500, 800, opts)
	// The entire isolated database is dropped by metadataPrepareDatabase.
	f.resources.users, f.resources.workspaces = nil, nil
	personalCheck(t, f.service.stopDeliveryScheduler(ctx))
	ws := f.data.Workspace.URLKey
	for source, want := range map[string]int{
		"issue_records WHERE workspace_key=?":                                                                                20000,
		"workspace_metadata_records WHERE workspace_key=? AND field='projects'":                                              2500,
		"workspace_metadata_records WHERE workspace_key=? AND field='documents'":                                             5000,
		"metadata_search_documents WHERE workspace_key=? AND field='documents' AND LOWER(content) LIKE '%orchard harvest%'":  5000,
		"metadata_search_documents WHERE workspace_key=? AND field='documents' AND LOWER(content) LIKE '%saffron marigold%'": 5,
	} {
		var n int
		personalCheck(t, f.db.QueryRowContext(ctx, f.db.rebind("SELECT COUNT(*) FROM "+source), ws).Scan(&n))
		if n != want {
			t.Fatalf("%s rows=%d want=%d", source, n, want)
		}
	}
	if f.db.driver == "postgres" {
		// Autovacuum may or may not have seen the seed rows. Compare plans
		// with fresh statistics on every run.
		_, err := f.db.ExecContext(ctx, "ANALYZE")
		personalCheck(t, err)
	}
	rec, err := telemetry.New(telemetry.Options{Enabled: true, Interval: time.Hour})
	personalCheck(t, err)
	rec.Start()
	t.Cleanup(func() { rec.Close(context.Background()) })
	t.Logf("db=%s members=%d issues=20000 projects=2500 documents=5000 n=%d", f.db.driver, len(f.people), readCostSamples)
	return readCostFixture{f, ctx, rec, pools}
}

type readCostSample struct {
	wall, pool, admission time.Duration
	statements, rows      map[string]int
	driver                map[string]time.Duration
	bytes                 int
	ids                   []string
	cursor                string
	terms                 int
}

// One group per execution, including preparation and actual driver fetches.
// Include both ordering and shell projection in each page's cost.
func (s *readCostSample) observe(q string, elapsed time.Duration, count, rows int) {
	group := "other"
	switch {
	case q == "BEGIN" || q == "ROLLBACK" || q == "COMMIT":
		group = "transaction"
	case strings.Contains(q, " AS sort_value FROM metadata_catalog WHERE"):
		group = "shellsByKey"
		s.terms += count * strings.Count(q, "metadata_search_documents")
	case strings.HasSuffix(q, " LIMIT 4096") && strings.Contains(q, "metadata_catalog) matching_records"):
		group = "orderedKeys"
		s.terms += count * strings.Count(q, "metadata_search_documents")
	case strings.Contains(q, " AS sort_value") && strings.Contains(q, "metadata_catalog) matching_records"):
		group = "firstPage"
		if s.statements[group] > 0 {
			group = "laterPages"
		}
		s.terms += count * strings.Count(q, "metadata_search_documents")
	case strings.Contains(q, "record_key,SUBSTR(") && strings.Contains(q, "workspace_metadata_records"):
		group = "documentText"
	case strings.Contains(q, "auth_") || strings.Contains(q, "memberships"):
		group = "access"
	case strings.Contains(q, "record_journal") || strings.Contains(q, "record_versions"):
		group = "journal"
	case strings.Contains(q, "metadata_"):
		group = "metadata"
	case strings.Contains(q, "customer_"):
		group = "customers"
	case strings.Contains(q, "issue_records"):
		group = "issues"
	}
	s.driver[group] += elapsed
	s.statements[group] += count
	s.rows[group] += rows
}

func (f readCostFixture) get(t *testing.T, path string, want int) readCostSample {
	t.Helper()
	personalCheck(t, f.ctx.Err())
	r := f.request(t, http.MethodGet, path, nil)
	ctx := f.rec.BeginRequest(f.ctx, r.URL.Path, r.Method)
	stages := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
	elapsed := func(stage telemetry.Stage) time.Duration {
		return time.Duration(stages.Index(int(stage)).FieldByName("total").Int())
	}
	s := readCostSample{driver: map[string]time.Duration{}, statements: map[string]int{}, rows: map[string]int{}}
	var mu sync.Mutex
	done := false
	trace := &candidateTrace{observe: func(q string, d time.Duration, count, rows int) {
		mu.Lock()
		defer mu.Unlock()
		if !done {
			s.observe(q, d, count, rows)
		}
	}}
	r = r.WithContext(context.WithValue(ctx, candidateTraceKey{}, trace))
	w := httptest.NewRecorder()
	wait := candidatePoolWait(f.pools)
	start := time.Now()
	f.host.Config.Handler.ServeHTTP(w, r)
	s.wall = time.Since(start)
	s.pool = candidatePoolWait(f.pools) - wait
	mu.Lock()
	done = true
	mu.Unlock()
	f.rec.EndRequest(ctx, w.Code, false, int64(w.Body.Len()))
	s.admission = elapsed(telemetry.MetadataReadQueue) + elapsed(telemetry.ColdSlotWait) + elapsed(telemetry.ColdViewWait) + elapsed(telemetry.WriteWorkWait) + elapsed(telemetry.WriteLockWait)
	s.bytes = w.Body.Len()
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s HTTP %d bytes=%d", r.URL.Path, w.Code, s.bytes)
	}
	var page struct {
		Results    []struct{ ID string }
		NextCursor string
		Total      int
	}
	personalCheck(t, json.Unmarshal(w.Body.Bytes(), &page))
	items := page.Results
	if page.Total != s.rows["documentText"] {
		t.Fatalf("total=%d text rows=%d", page.Total, s.rows["documentText"])
	}
	if len(items) != want || want == 0 || len(s.driver) == 0 {
		t.Fatalf("%s got %d items, want %d, statements=%v", r.URL.Path, len(items), want, s.statements)
	}
	for _, item := range items {
		if item.ID == "" || slices.Contains(s.ids, item.ID) {
			t.Fatal("missing or repeated result ID")
		}
		s.ids = append(s.ids, item.ID)
	}
	s.cursor = page.NextCursor
	return s
}

func (s readCostSample) report(t *testing.T, label, group string) {
	server := s.wall - s.pool - s.admission
	var statements, rows int
	for key, d := range s.driver {
		server -= d
		statements += s.statements[key]
		rows += s.rows[key]
	}
	t.Logf("%s wall=%s sql=%v poolWait=%s admissionWait=%s serverLessSQLAndWait=%s statements=%d %v fetchedRows=%d %v responseBytes=%d results=%d termBranches=%d %s=%s share=%.2f%%",
		label, s.wall, s.driver, s.pool, s.admission, server, statements, s.statements, rows, s.rows, s.bytes, len(s.ids), s.terms, group, s.driver[group], 100*float64(s.driver[group])/float64(s.wall))
}

// Nearest ranks for 15 observations. Keep the complete breakdown from
// each wall percentile together. Report the component distribution apart.
func reportReadCost(t *testing.T, label, group string, samples []readCostSample) {
	t.Helper()
	if len(samples) != readCostSamples {
		t.Fatal("incomplete sample set")
	}
	var parts []time.Duration
	var shares []float64
	for _, s := range samples {
		if s.driver[group] <= 0 || !slices.Equal(s.ids, samples[0].ids) || s.cursor != samples[0].cursor {
			t.Fatalf("%s missing %s or changed answer: %v", label, group, s.statements)
		}
		parts = append(parts, s.driver[group])
		shares = append(shares, 100*float64(s.driver[group])/float64(s.wall))
	}
	ordered := slices.Clone(samples)
	slices.SortFunc(ordered, func(a, b readCostSample) int { return cmp.Compare(a.wall, b.wall) })
	ordered[7].report(t, label+" p50", group)
	ordered[14].report(t, label+" p95", group)
	slices.Sort(parts)
	slices.Sort(shares)
	t.Logf("%s %s p50=%s p95=%s share p50=%.2f%% p95=%.2f%%", label, group, parts[7], parts[14], shares[7], shares[14])
}

const documentCostSearch = "/api/search/semantic?types=document&sort=relevance&includeArchived=false&limit=40&q="

// Run this test alone on each revision. Check the shape independently of
// elapsed time, including the continuation after a mostly hidden prefix.
func TestDocumentSearchBatchesCost(t *testing.T) {
	if run := flag.Lookup("test.run").Value.String(); run != t.Name() && run != "^"+t.Name()+"$" {
		t.Skipf("measure with -run '^%s$'", t.Name())
	}
	useProductionAggregateLookups(t)
	enableLocalStoreShadowTest(t)
	// A broad single term distinguishes grouped continuations from the
	// earlier two-term-only first page on network databases.
	pairFirst, singleFirst := 0, 0
	measure := func(f readCostFixture, name, query string, terms, headers, accepted, newest, step int) {
		t.Helper()
		var samples []readCostSample
		for i := -1; i < readCostSamples; i++ {
			s := f.get(t, documentCostSearch+query, min(40, accepted))
			first := s.rows["firstPage"]
			if first != min(64, headers) && !(first == 192 && headers >= 192) {
				t.Fatalf("%s first page rows=%d", name, first)
			}
			if headers >= 192 {
				want := &pairFirst
				if terms == 1 {
					want = &singleFirst
				}
				if *want == 0 {
					*want = first
				}
				if first != *want || singleFirst == 192 && pairFirst != 192 || f.db.driver == "sqlite" && singleFirst == 64 && pairFirst != 64 {
					t.Fatalf("%s inconsistent first rows=%d pair=%d single=%d", name, first, pairFirst, singleFirst)
				}
			}
			later, lists, shells := (headers-first)/64, 0, 0
			if singleFirst == 192 && later > 0 {
				later, lists, shells = 0, 1, later
			}
			if s.statements["firstPage"] != 1 || s.statements["laterPages"] != later || s.rows["laterPages"] != 64*later ||
				s.statements["orderedKeys"] != lists || s.rows["orderedKeys"] != 4096*lists ||
				s.statements["shellsByKey"] != shells || s.rows["shellsByKey"] != 64*shells ||
				s.terms != terms*(1+later+lists) || s.statements["documentText"] != 1 || s.rows["documentText"] != accepted || (s.cursor != "") != (accepted > 40) {
				t.Fatalf("%s branches=%d statements=%v rows=%v cursor=%q", name, s.terms, s.statements, s.rows, s.cursor)
			}
			for j, id := range s.ids {
				if id != fmt.Sprintf("guide-%04d", newest-j*step) {
					t.Fatalf("%s result %d=%s", name, j, id)
				}
			}
			if i >= 0 {
				samples = append(samples, s)
			}
		}
		reportReadCost(t, name, "firstPage", samples)
		t.Logf("%s first=%d later=%d lists=%d byKey=%d branches=%d", name, samples[0].rows["firstPage"], samples[0].statements["laterPages"], samples[0].statements["orderedKeys"], samples[0].statements["shellsByKey"], samples[0].terms)
	}
	f := newReadCostFixture(t, false)
	measure(f, "two terms", "orchard+harvest", 2, 192, 160, 4999, 1)
	measure(f, "one term", "orchard", 1, 192, 160, 4999, 1)
	measure(f, "rare pair", "saffron+marigold", 2, 5, 5, 4, 1)
	measure(newReadCostFixture(t, true), "every tenth", "orchard+harvest", 2, 1600, 160, 4990, 10)
}
