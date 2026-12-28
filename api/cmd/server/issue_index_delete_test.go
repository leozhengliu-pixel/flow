package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http/httptest"
	"reflect"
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

type indexDeleteSize struct{ issues, subscribers, calls int }

type indexDeleteFixture struct {
	scalePlatformFixture
	db  scaleDatabase
	rec *telemetry.Recorder
}

func indexDeleteID(i int) string { return fmt.Sprintf("index-%05d", i) }

func seedIndexDeletes(t *testing.T, sizes []indexDeleteSize, total, projects int) *indexDeleteFixture {
	t.Helper()
	useProductionAggregateLookups(t)
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	repo := openScaleServerTestStore(t, config)
	f := &indexDeleteFixture{scalePlatformFixture: resourceAccessScaleFixture(t, repo), db: scaleDatabase{config: config}}
	ctx, ws, team := t.Context(), f.data.Workspace, f.data.Teams[0]
	repo.SeedAgentBudgetMembersForTesting(t, ws.URLKey, ws.ID, 799)
	members, err := repo.ListMembers(ctx, ws.ID)
	personalCheck(t, err)
	if len(members) != 800 {
		t.Fatalf("members=%d", len(members))
	}
	repairFixtureJournal(t, repo)
	at := time.Now().UTC().Add(-time.Hour)
	var users []string
	personalCheck(t, repo.MutateWorkspace(workspaceFixtureContext(ctx), ws.URLKey, "test.index_delete", "", nil, func(d *domain.Bootstrap) error {
		d.Members, d.Users = members, nil
		for _, m := range members {
			d.Users = append(d.Users, m.User)
			if m.User.ID != f.data.Viewer.ID {
				users = append(users, m.User.ID)
			}
		}
		for i := len(d.Projects); i < projects; i++ {
			id := fmt.Sprintf("index-project-%04d", i)
			d.Projects = append(d.Projects, domain.Project{ID: id, SlugID: id, Name: id, TeamIDs: []string{team.ID}, Status: d.ProjectStatuses[0], CreatedAt: at, UpdatedAt: at})
		}
		return nil
	}))
	// Each request consumes a fresh range, including every timed repetition.
	var counts []int
	for _, s := range sizes {
		for range s.issues * s.calls {
			counts = append(counts, s.subscribers)
		}
	}
	state := statesForTeam(&f.data, team.ID)[0]
	for offset := 0; offset < total; offset += 1000 {
		rows := make([]domain.Issue, min(1000, total-offset))
		for i := range rows {
			n := offset + i
			id := indexDeleteID(n)
			subs := []string{users[n%len(users)]}
			if n < len(counts) {
				subs = users[:counts[n]]
			}
			rows[i] = domain.Issue{ID: id, Identifier: fmt.Sprintf("%s-%d", team.Key, n+1), Number: n + 1, Title: id, Team: team, State: state, Creator: f.data.Viewer, Version: 1, SubscriberIDs: slices.Clone(subs), CreatedAt: at, UpdatedAt: at}
		}
		personalCheck(t, repo.ImportIssues(store.WithColdTool(ctx), ws.URLKey, rows))
	}
	if report, err := repo.PrepareBoundedMetadata(ctx); err != nil || !report.Ready || !repo.RecordJournalReady() {
		t.Fatalf("index fixture not ready: %v", err)
	}
	personalCheck(t, repo.RefreshInstalledMetadataSource(ctx, ws.URLKey))
	db := f.db.sqlDB(t)
	t.Cleanup(func() { db.Close() })
	if strings.HasPrefix(config.Driver, "postgres") {
		for _, table := range []string{"issue_records", "issue_subscriber_records", "issue_label_records", "issue_permission_records", "issue_identifier_aliases", "issue_attribute_records", "issue_attachment_records", "issue_search_documents", "workspace_content_records", "workspace_metadata_records", "workspace_memberships"} {
			_, err := db.ExecContext(ctx, "ANALYZE "+table)
			personalCheck(t, err)
		}
	}
	f.rec, err = telemetry.New(telemetry.Options{Enabled: true})
	personalCheck(t, err)
	f.rec.Start()
	t.Cleanup(func() { f.rec.Close(context.Background()) })
	return f
}

type indexDeleteSample struct {
	wall, held, rowHeld, wait, server time.Duration
	count                             map[string]int
	sql                               map[string]time.Duration
	rows                              int
	tx                                int64
}

func indexDeleteGroup(q string) string {
	switch {
	case strings.HasPrefix(q, "DELETE FROM issue_subscriber_records "):
		return "delete"
	case strings.Contains(q, "issue_subscriber_records"):
		return "subscribers"
	case strings.Contains(q, "issue_records"):
		return "issues"
	case strings.Contains(q, "workspace_content_records"):
		return "content"
	case strings.Contains(q, "journal") || strings.Contains(q, "domain_events"):
		return "journal/events"
	case strings.Contains(q, "issue_"):
		return "otherIssue"
	}
	return "other"
}

func indexDeleteHold() time.Duration {
	var held time.Duration
	for name, stat := range store.WriteLockHoldsSnapshot() {
		if strings.Contains(name, "mutateBoundedIssueBatch") {
			held += time.Duration(stat[1])
		}
	}
	return held
}

func (f *indexDeleteFixture) measure(t *testing.T, offset int, s indexDeleteSize) indexDeleteSample {
	t.Helper()
	const path = "/api/issues/batch"
	ids := make([]string, s.issues)
	versions := domain.IssueVersions{}
	for i := range ids {
		ids[i] = indexDeleteID(offset + i)
		versions[ids[i]] = 1
	}
	body, err := json.Marshal(domain.BatchIssueUpdateInput{IssueIDs: ids, ExpectedVersions: versions, Update: domain.IssueUpdateInput{SubscriberIDs: &[]string{}}})
	personalCheck(t, err)
	r := httptest.NewRequest("POST", path, bytes.NewReader(body))
	r.Header = scaleSmallReadRequest(f.scalePlatformFixture, path).Header
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	ctx := f.rec.BeginRequest(t.Context(), path, r.Method)
	// As in the invite measurements, charge driver time at the next
	// statement boundary. SQL includes database-side waits.
	stages := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
	elapsed := func(stage telemetry.Stage) time.Duration {
		return time.Duration(stages.Index(int(stage)).FieldByName("total").Int())
	}
	out := indexDeleteSample{count: map[string]int{}, sql: map[string]time.Duration{}}
	var mu sync.Mutex
	var tx atomic.Int64
	var previous time.Duration
	group := "other"
	flush := func() {
		total := elapsed(telemetry.SQL)
		out.sql[group] += total - previous
		previous = total
	}
	// The first statement after the locking scan sees the issue rows held.
	// SQLite uses the writer mutex and has a separate commit strategy.
	var acquired time.Time
	if f.db.config.Driver != "sqlite" {
		defer f.repository.SetObservedCommitAnswerForTesting(func() error {
			mu.Lock()
			defer mu.Unlock()
			if !acquired.IsZero() && out.rowHeld == 0 {
				out.rowHeld = time.Since(acquired)
			}
			return nil
		})()
	}
	var locking bool
	ctx = store.WithSQLTransactionCountForTesting(ctx, &tx)
	ctx = store.WithSQLStatementObserver(ctx, func(q string) {
		mu.Lock()
		defer mu.Unlock()
		flush()
		if locking && acquired.IsZero() {
			acquired = time.Now()
		}
		locking = strings.Contains(q, "FROM issue_records ") && strings.Contains(q, "FOR UPDATE")
		group = indexDeleteGroup(q)
		out.count[group]++
	})
	// Check actual subscriber counts outside the measured request.
	count := func() int {
		q := pinnedRequestRebind(f.db.config.Driver, "SELECT COUNT(*) FROM issue_subscriber_records WHERE workspace_key=? AND issue_id BETWEEN ? AND ?")
		var n int
		personalCheck(t, f.db.sqlDB(t).QueryRowContext(t.Context(), q, f.data.Workspace.URLKey, ids[0], ids[len(ids)-1]).Scan(&n))
		return n
	}
	before := count()
	held := indexDeleteHold()
	start := time.Now()
	f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
	out.wall = time.Since(start)
	out.held = indexDeleteHold() - held
	flush()
	out.tx = tx.Load()
	out.wait = elapsed(telemetry.WriteLockWait) + elapsed(telemetry.WriteWorkWait) + elapsed(telemetry.ColdSlotWait)
	out.server = out.wall - previous - out.wait
	f.rec.EndRequest(ctx, w.Code, false, 0)
	out.rows = before - count()
	var got []domain.Issue
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || len(got) != len(ids) || out.rows != s.issues*s.subscribers || out.tx == 0 || out.count["delete"] == 0 {
		t.Fatalf("HTTP %d answers=%d rows=%d tx=%d SQL=%v", w.Code, len(got), out.rows, out.tx, out.count)
	}
	for _, row := range got {
		if versions[row.ID] != 1 || row.Version != 2 || len(row.SubscriberIDs) != 0 {
			t.Fatalf("unexpected issue %q v%d", row.ID, row.Version)
		}
		delete(versions, row.ID)
	}
	return out
}

func TestIssueIndexDeleteCost(t *testing.T) {
	if flag.Lookup("test.run").Value.String() != "^"+t.Name()+"$" {
		t.Skip("opt in by exact name")
	}
	sizes := []indexDeleteSize{{10, 1, 20}, {1000, 1, 7}, {1, 5, 20}, {1, 799, 7}}
	f := seedIndexDeletes(t, sizes, 20000, 2500)
	offset := 0
	for _, s := range sizes {
		var samples []indexDeleteSample
		var holds, rowHolds []time.Duration
		for range s.calls {
			call := f.measure(t, offset, s)
			samples = append(samples, call)
			holds = append(holds, call.held)
			rowHolds = append(rowHolds, call.rowHeld)
			offset += s.issues
		}
		slices.Sort(holds)
		slices.Sort(rowHolds)
		slices.SortFunc(samples, func(a, b indexDeleteSample) int { return cmp.Compare(a.wall, b.wall) })
		// Report the breakdown of the median request so its times add up.
		m := samples[(s.calls-1)/2]
		t.Logf("issues=%d drop=%d n=%d p50=%s writeLockP50=%s issueLockP50=%s rows=%d tx=%d statements=%v driverSQL=%v admissionWait=%s server=%s", s.issues, s.subscribers, s.calls, m.wall, holds[(s.calls-1)/2], rowHolds[(s.calls-1)/2], m.rows, m.tx, m.count, m.sql, m.wait, m.server)
	}
}

func TestIssueIndexDeleteStatements(t *testing.T) {
	sizes := []indexDeleteSize{{1, 1, 1}, {10, 1, 1}, {1000, 1, 1}, {1, 5, 1}, {1, 799, 1}}
	f := seedIndexDeletes(t, sizes, 1013, 5)
	offset := 0
	for _, s := range sizes {
		m := f.measure(t, offset, s)
		offset += s.issues
		t.Logf("issues=%d drop=%d rows=%d tx=%d statements=%v", s.issues, s.subscribers, m.rows, m.tx, m.count)
		if want := (m.rows + 199) / 200; m.count["delete"] != want {
			t.Errorf("issues=%d drop=%d: got %d subscriber deletes, want %d", s.issues, s.subscribers, m.count["delete"], want)
		}
	}
}
