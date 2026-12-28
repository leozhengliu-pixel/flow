package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"net/http"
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

type deletionFixture struct {
	scalePlatformFixture
	db         *scaleDatabase
	path, body string
}

func deletionSeed(t *testing.T, workflow bool, n int, measure bool, customize func([]domain.Issue) []domain.Issue) deletionFixture {
	t.Helper()
	return deletionSeedWithOptions(t, workflow, n, measure, customize, deletionSeedOptions{})
}

type deletionSeedOptions struct {
	limit, extraTeams int
	splitStatuses     bool
}

func deletionSeedWithOptions(t *testing.T, workflow bool, n int, measure bool, customize func([]domain.Issue) []domain.Issue, options deletionSeedOptions) deletionFixture {
	t.Helper()
	limit := options.limit
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	cfg.MaxTransactionBytes = limit
	repo := openScaleServerTestStore(t, cfg)
	f := resourceAccessScaleFixture(t, repo)
	ws, team := f.data.Workspace, f.data.Teams[0]
	db := &scaleDatabase{key: ws.URLKey, workspaceID: ws.ID, config: cfg}
	reader := db.sqlDB(t)
	t.Cleanup(func() { reader.Close() })
	projects, people := 2, 0
	if measure {
		projects, people = 2500, 800
	}
	members, err := repo.ListMembers(t.Context(), ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if people > 0 {
		repo.SeedAgentBudgetMembersForTesting(t, ws.URLKey, ws.ID, people-len(members))
		members, err = repo.ListMembers(t.Context(), ws.ID)
		if err != nil || len(members) != people {
			t.Fatalf("directory=%d err=%v", len(members), err)
		}
	}
	now := time.Date(2026, 10, 12, 10, 0, 0, 0, time.UTC)
	child := domain.Team{ID: "inherited", Key: "INH", Name: "Inherited"}
	other := domain.Team{ID: "separate", Key: "SEP", Name: "Separate"}
	old := domain.WorkflowState{ID: "moving", TeamID: team.ID, Name: "Moving", Type: "started"}
	prefixed := domain.WorkflowState{ID: team.ID + "_" + old.ID, TeamID: team.ID, Name: "Prefixed", Type: "started"}
	ctx := workspaceFixtureContext(t.Context())
	err = repo.MutateWorkspace(ctx, ws.URLKey, "test.deletion_pages", "", nil, func(d *domain.Bootstrap) error {
		d.Users, d.Members = nil, members
		for _, m := range members {
			d.Users = append(d.Users, m.User)
		}
		d.Teams = append(d.Teams, child, other)
		d.TeamSettings[child.ID] = teamCascadeSettings(child.ID, team.ID)
		d.TeamSettings[other.ID] = teamCascadeSettings(other.ID, "")
		d.States = append(d.States, old, domain.WorkflowState{ID: "kept", TeamID: team.ID, Name: "Kept", Type: "started"}, domain.WorkflowState{ID: "finished", TeamID: team.ID, Name: "Finished", Type: "completed"})
		if workflow && limit == deletionTestLimit {
			// Unrelated statuses and team settings span more than one metadata page.
			for i := range 45 {
				id := fmt.Sprintf("backlog-%02d", i)
				d.States = append(d.States, domain.WorkflowState{ID: id, TeamID: team.ID, Name: id, Type: "backlog"})
			}
			if options.splitStatuses {
				d.States = append(d.States, prefixed)
			}
			for i := range 6 + options.extraTeams {
				id := fmt.Sprintf("extra-%d", i)
				d.Teams = append(d.Teams, domain.Team{ID: id, Key: fmt.Sprintf("EXT%d", i), Name: id})
				d.TeamSettings[id] = teamCascadeSettings(id, other.ID)
			}
		}
		d.Projects = make([]domain.Project, projects)
		for i := range d.Projects {
			id := fmt.Sprintf("proj-%04d", i)
			d.Projects[i] = domain.Project{ID: id, Name: id, TeamIDs: []string{team.ID, child.ID}, Status: d.ProjectStatuses[0], CreatedAt: now, UpdatedAt: now, Position: float64(i)}
		}
		d.Projects[0].Milestones = []domain.ProjectMilestone{{ID: "checkpoint", ProjectID: "proj-0000", Name: "Checkpoint", CreatedAt: now, UpdatedAt: now}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	issues := make([]domain.Issue, n)
	for i := range issues {
		owner := team
		if workflow && i%2 == 1 {
			owner = child
		}
		id := fmt.Sprintf("move-%05d", i)
		project := "proj-0000"
		if workflow {
			project = fmt.Sprintf("proj-%04d", i%projects)
		}
		issues[i] = domain.Issue{ID: id, Version: 3, Identifier: fmt.Sprintf("%s-%d", owner.Key, 100+i), Number: 100 + i, Title: id, SortOrder: float64(i / 2),
			Team: domain.Team{ID: owner.ID, Key: owner.Key}, State: old, Creator: domain.User{ID: f.data.Viewer.ID}, Project: &domain.ProjectSummary{ID: project, Name: project}, CreatedAt: now, UpdatedAt: now}
		// Both IDs count toward the hint. Only the first two issues (one
		// inherited) need replacement when the statuses are split.
		if options.splitStatuses && i >= 2 {
			issues[i].State = prefixed
		}
		if !workflow {
			if i%4 == 0 {
				issues[i].ArchivedAt = &now
			}
			if i%3 == 0 {
				milestone := "checkpoint"
				issues[i].ProjectMilestoneID = &milestone
			}
		}
	}
	if customize != nil {
		// Start the comparison with a checkpoint older than the current
		// version. Only an unversioned field change should reset its base.
		previous := slices.Clone(issues)
		for i := range previous {
			previous[i].Version--
			previous[i].Title += " before"
		}
		if err := repo.ImportIssues(ctx, ws.URLKey, previous); err != nil {
			t.Fatal(err)
		}
		issues = customize(issues)
	}
	chunk := 1000
	if limit != 0 {
		chunk = 100
		if customize != nil {
			chunk = 8
		}
	}
	for part := range slices.Chunk(issues, chunk) {
		if err := repo.ImportIssues(ctx, ws.URLKey, part); err != nil {
			t.Fatal(err)
		}
	}
	for {
		more, err := repo.RepairRecordJournal(ctx, ws.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !more {
			break
		}
	}
	if report, err := repo.PrepareBoundedMetadata(ctx); err != nil || !report.Ready {
		t.Fatalf("prepare: incomplete=%d err=%v", report.IncompleteCollections, err)
	}
	if err := repo.RefreshInstalledMetadataSource(ctx, ws.URLKey); err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(cfg.Driver, "postgres") {
		metadataReloadSourceExec(t, db, `ANALYZE issue_records, issue_scope_counts, workspace_metadata_records, workspace_content_records, workspace_memberships, auth_users, issue_search_documents, issue_attribute_records, issue_label_records, issue_subscriber_records, issue_permission_records, issue_attachment_records, issue_identifier_aliases`)
	}
	result := deletionFixture{f, db, "/api/projects/proj-0000", ""}
	if workflow {
		result.path = "/api/teams/" + team.ID + "/states/moving"
		result.body = `{"replacementStateId":"finished"}`
	}
	return result
}

func (f deletionFixture) request(ctx context.Context) *http.Request {
	r := httptest.NewRequestWithContext(ctx, http.MethodDelete, f.path, strings.NewReader(f.body))
	r.Header = scaleSmallReadRequest(f.scalePlatformFixture, f.path).Header
	r.Header.Set("Content-Type", "application/json")
	return r
}

var deletionGroups = []string{"previous", "history-read", "history-write", "issue-write", "issue_attachment_records", "issue_label_records", "issue_subscriber_records", "issue_permission_records", "issue_identifier_aliases", "issue_attribute_records"}

// Reads count selected source keys (including probes of empty indexes).
// Upserts count tuples. Page reads include the terminal empty result.
func deletionStatement(q string, args []any) (string, int) {
	switch {
	case strings.HasPrefix(q, "SELECT COALESCE(SUM(total),0) FROM issue_scope_counts WHERE workspace_key=? AND scope_type='project' AND scope_id=?"),
		strings.HasPrefix(q, "SELECT COALESCE(SUM(total),0) FROM issue_scope_counts WHERE workspace_key=? AND scope_type='workspace' AND scope_id='' AND state_id IN"):
		return "deletion-hint", 0
	case strings.HasPrefix(q, "SELECT field,record_key,COALESCE(") && strings.Contains(q, "ORDER BY field,record_key LIMIT ? OFFSET ?"):
		return "deletion-headers", 0
	case strings.HasPrefix(q, "SELECT SUM(") && strings.Contains(q, "LENGTH(creator_id)"):
		return "deletion-size", 0
	case strings.HasPrefix(q, "SELECT data,sort_order,id") && strings.Contains(q, " FROM issue_records ") && strings.Contains(q, "LIMIT 100"),
		strings.HasPrefix(q, "SELECT id,collection_order,data") && strings.Contains(q, " FROM issue_records ") && strings.Contains(q, "LIMIT 32"):
		return "page", 0
	case strings.HasPrefix(q, "SELECT data FROM issue_records WHERE workspace_key=? AND id=?"),
		strings.HasPrefix(q, "SELECT id,collection_order,data FROM issue_records") && strings.Contains(q, "AND id IN ("),
		strings.HasPrefix(q, "SELECT id,data FROM issue_records WHERE workspace_key=? AND id IN ("):
		return "previous", len(args) - 1
	case strings.HasPrefix(q, "SELECT resource_id,data FROM workspace_content_records") && len(args) > 1 && args[1] == "issue_field_history":
		return "history-read", len(args) - 2
	case strings.HasPrefix(q, "INSERT INTO workspace_content_records(") && len(args) > 1:
		if args[1] == "issue_field_history" {
			return "history-write", len(args) / 10
		}
		if args[1] == "activity" {
			return "activity", len(args) / 10
		}
	case strings.HasPrefix(q, "INSERT INTO issue_records("):
		return "issue-write", len(args) / 20
	case strings.HasPrefix(q, "SELECT w.issue_id FROM (VALUES ") && strings.Contains(q, "JOIN issue_search_documents"):
		return "search", (len(args) - 1) / 2
	case strings.HasPrefix(q, "SELECT issue_id,") && strings.Contains(q, "AND issue_id IN ("):
		if strings.Contains(q, " FROM issue_search_documents ") {
			return "search", len(args) - 1
		}
		for _, table := range deletionGroups[4:] {
			if strings.Contains(q, " FROM "+table+" ") {
				return table, len(args) - 1
			}
		}
	}
	switch {
	case strings.Contains(q, "record_journal"):
		return "journal", 0
	case strings.Contains(q, "issue_scope_counts"):
		return "stats", 0
	case strings.Contains(q, "FOR UPDATE") || strings.Contains(q, "FOR SHARE"):
		return "locking", 0
	case strings.Contains(q, "workspace_metadata_records"):
		return "metadata", 0
	}
	return "other", 0
}

func deletionLockStats() (int64, time.Duration) {
	var count, ns int64
	for name, s := range store.WriteLockHoldsSnapshot() {
		if strings.Contains(name, "DeleteWorkflowStateRecords") || strings.Contains(name, "mutateProjectRecordSelection") {
			count += s[0]
			ns += s[1]
		}
	}
	return count, time.Duration(ns)
}

// Only affected issues are seeded for the statement runs. Count physical
// rows separately from the number of keys bound to each index probe.
func (f deletionFixture) rowCounts(t *testing.T) map[string]int {
	t.Helper()
	result := map[string]int{}
	for _, table := range append(slices.Clone(deletionGroups[4:]), "issue_records", "issue_search_documents", "workspace_content_records") {
		query := "SELECT COUNT(*) FROM " + table + " WHERE workspace_key=?"
		if table == "workspace_content_records" {
			query += " AND kind='issue_field_history'"
		}
		rows := f.db.query(t, query, f.db.key)
		var count int
		if !rows.Next() || rows.Scan(&count) != nil || rows.Err() != nil {
			rows.Close()
			t.Fatalf("count %s", table)
		}
		rows.Close()
		result[table] = count
	}
	return result
}

const deletionRollbackSize = 20000

func (f deletionFixture) checkBudgetRefusal(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	body := decodeErrorBody(t, w)
	message, _ := body["error"].(string)
	if w.Header().Get("X-Request-ID") == "" || w.Code != http.StatusRequestEntityTooLarge || body["code"] != "INVALID_INPUT" ||
		message != "This change exceeds the configured transaction limit. Nothing was changed. If there are linked issues, move some first, including archived issues. An administrator can temporarily raise server.database.maxTransactionBytes." {
		t.Fatalf("%s: HTTP %d, error %q", f.path, w.Code, message)
	}
}

const deletionTestLimit = 1 << 20

func TestDeletionSmallStatements(t *testing.T) {
	useProductionAggregateLookups(t)
	for name, workflow := range map[string]bool{"project": false, "workflow": true} {
		for _, n := range []int{0, 1} {
			t.Run(fmt.Sprintf("%s-%d", name, n), func(t *testing.T) {
				f := deletionSeed(t, workflow, n, false, nil)
				var mu sync.Mutex
				counts := map[string]int{}
				total := 0
				ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
					group, _ := deletionStatement(q, args)
					mu.Lock()
					defer mu.Unlock()
					counts[group]++
					total++
				})
				w := httptest.NewRecorder()
				f.host.Config.Handler.ServeHTTP(w, f.request(ctx))
				mu.Lock()
				defer mu.Unlock()
				t.Logf("%s issues=%d totalStatements=%d byGroup=%v", name, n, total, counts)
				if w.Code != http.StatusNoContent || w.Body.Len() != 0 || counts["deletion-hint"] != 1 ||
					counts["deletion-size"] != 0 || counts["deletion-headers"] != 0 || counts["issue-write"] != n {
					t.Fatalf("HTTP %d, expected one hint and %d issue writes without a size scan", w.Code, n)
				}
			})
		}
	}
}

func TestDeletionHeaderLimit(t *testing.T) {
	useProductionAggregateLookups(t)
	const issues = 700
	for name, accepted := range map[string]bool{"refused": false, "accepted": true} {
		for _, extra := range []int{0, 110} {
			t.Run(fmt.Sprintf("%s-extra-%d", name, extra), func(t *testing.T) {
				f := deletionSeedWithOptions(t, true, issues, false, nil, deletionSeedOptions{
					limit: deletionTestLimit, extraTeams: extra, splitStatuses: accepted,
				})
				var before map[string][][]sql.NullString
				if !accepted {
					before = hotMutationRows(t, f.db)
				}
				work := f.repository.MetadataWorkUsedForTesting
				var start, snapshot, writer atomic.Int64
				var pages, scans atomic.Int64
				start.Store(-1)
				writer.Store(-1)
				ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
					group, _ := deletionStatement(q, nil)
					switch group {
					case "deletion-hint":
						start.Store(int64(work()))
					case "deletion-headers":
						pages.Add(1)
						snapshot.Store(int64(work()))
					case "deletion-size":
						scans.Add(1)
					}
					if pages.Load() > 0 && strings.HasPrefix(q, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='states' ORDER BY") {
						writer.CompareAndSwap(-1, int64(work()))
					}
				})
				w := httptest.NewRecorder()
				f.host.Config.Handler.ServeHTTP(w, f.request(ctx))
				t.Logf("HTTP=%d pages=%d scans=%d work start=%d snapshot=%d writer=%d", w.Code, pages.Load(), scans.Load(), start.Load(), snapshot.Load(), writer.Load())
				if extra == 0 {
					if pages.Load() < 2 || scans.Load() != 1 || (writer.Load() >= 0) != accepted {
						t.Fatal("expected a complete size check before the deletion decision")
					}
				} else if pages.Load() != 3 || scans.Load() != 0 || start.Load() < 0 || snapshot.Load() <= start.Load() || writer.Load() != start.Load() {
					t.Fatal("expected the third header page to release snapshot work before the writer")
				}
				if !accepted {
					f.checkBudgetRefusal(t, w)
					if !reflect.DeepEqual(before, hotMutationRows(t, f.db)) {
						t.Fatal("refusal changed stored rows")
					}
					return
				}
				if w.Code != http.StatusNoContent || w.Body.Len() != 0 {
					t.Fatalf("expected empty 204, got %d", w.Code)
				}
				rows := f.db.query(t, "SELECT id,state_id,version FROM issue_records WHERE workspace_key=? ORDER BY id", f.db.key)
				defer rows.Close()
				for i := range issues {
					want, version := f.data.Teams[0].ID+"_moving", 3
					if i < 2 {
						want, version = "finished", 4
					}
					var id, state string
					var got int
					if !rows.Next() || rows.Scan(&id, &state, &got) != nil || id != fmt.Sprintf("move-%05d", i) || state != want || got != version {
						t.Fatalf("issue %d: id=%q state=%q version=%d", i, id, state, got)
					}
				}
				if rows.Next() || rows.Err() != nil {
					t.Fatalf("unexpected issue rows or error: %v", rows.Err())
				}
			})
		}
	}
}

func TestDeletionTooLargeAnswer(t *testing.T) {
	useProductionAggregateLookups(t)
	for name, workflow := range map[string]bool{"project": false, "workflow": true} {
		t.Run(name, func(t *testing.T) {
			// Large description states exercise the transaction's own budget check.
			f := deletionSeedWithOptions(t, workflow, 32, false, func(issues []domain.Issue) []domain.Issue {
				for i := range issues {
					issues[i].DescriptionState = strings.Repeat("x", 40<<10)
				}
				return issues
			}, deletionSeedOptions{limit: deletionTestLimit})
			before := hotMutationRows(t, f.db)
			w := httptest.NewRecorder()
			holds, _ := deletionLockStats()
			f.host.Config.Handler.ServeHTTP(w, f.request(t.Context()))
			f.checkBudgetRefusal(t, w)
			if after, _ := deletionLockStats(); after <= holds || !reflect.DeepEqual(before, hotMutationRows(t, f.db)) {
				t.Fatal("expected a writer attempt with all changes rolled back")
			}
		})
	}
}

func deletionWriteStatement(query string) bool {
	verb, _, _ := strings.Cut(strings.TrimSpace(query), " ")
	switch strings.ToUpper(verb) {
	case "INSERT", "UPDATE", "DELETE", "REPLACE":
		return true
	}
	return false
}

func TestDeletionTooLargeRefusedEarly(t *testing.T) {
	useProductionAggregateLookups(t)
	// Keep the same issues per MiB as the 20,000-issue timing fixture.
	const n = deletionRollbackSize / 32
	for name, workflow := range map[string]bool{"project": false, "workflow": true} {
		t.Run(name, func(t *testing.T) {
			f := deletionSeedWithOptions(t, workflow, n, false, nil, deletionSeedOptions{limit: deletionTestLimit})
			var writes atomic.Int64
			ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
				if deletionWriteStatement(query) {
					writes.Add(1)
				}
			})
			for _, keyless := range []bool{false, true} {
				req, handler := f.request(ctx), f.host.Config.Handler
				if keyless {
					handler = newTestHandler(t, &server{store: f.repository, uploadPath: t.TempDir(), authDisabled: true})
					req.Header.Del("X-Workspace-Key")
					req.Header.Del("Cookie")
					if workspaceKey(req) != "" || f.repository.DefaultWorkspaceKey() != f.db.key {
						t.Fatal("expected a keyless request for the default workspace")
					}
				}
				w := httptest.NewRecorder()
				before, held := deletionLockStats()
				handler.ServeHTTP(w, req)
				after, total := deletionLockStats()
				t.Logf("keyless=%t HTTP=%d statementsWritten=%d holds=%d workspaceLock=%s", keyless, w.Code, writes.Load(), after-before, total-held)
				if writes.Load() != 0 || after != before || total != held {
					t.Error("expected refusal before writes and workspace lock acquisition")
				}
				f.checkBudgetRefusal(t, w)
			}
			deletionLargestFit(t, name, workflow, n, deletionTestLimit)
		})
	}
}

// Find the last successful size with real requests. A page can fail admission
// as a unit and commit work is charged too, so executed tuples are not a bound.
func deletionLargestFit(t *testing.T, name string, workflow bool, high, limit int) int {
	t.Helper()
	low := 0
	var firstRefusalReachedWriter bool
	for high-low > 1 {
		n := (low + high) / 2
		t.Logf("%s issues=%d probe", name, n)
		if !t.Run(fmt.Sprintf("%s-probe-%d", name, n), func(t *testing.T) {
			f := deletionSeedWithOptions(t, workflow, n, limit == 0, nil, deletionSeedOptions{limit: limit})
			holds, _ := deletionLockStats()
			w := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, f.request(t.Context()))
			t.Logf("HTTP=%d", w.Code)
			if w.Code == http.StatusNoContent && w.Body.Len() == 0 {
				low = n
			} else {
				f.checkBudgetRefusal(t, w)
				high = n
				after, _ := deletionLockStats()
				firstRefusalReachedWriter = after > holds
			}
		}) {
			t.Fatal("could not determine deletion limit")
		}
	}
	if !firstRefusalReachedWriter {
		t.Fatal("first refusal must come from the transaction budget")
	}
	if low == 0 {
		t.Fatal("no successful deletion")
	}
	t.Logf("%s largestFit=%d firstRefusal=%d", name, low, high)
	return low
}

func deletionSample(t *testing.T, f deletionFixture, rec *telemetry.Recorder, n, pageSize int) (time.Duration, time.Duration, int) {
	t.Helper()
	source := f.rowCounts(t)
	for _, table := range []string{"issue_records", "workspace_content_records", "issue_search_documents"} {
		if source[table] != n {
			t.Fatalf("seed %s=%d, expected %d", table, source[table], n)
		}
	}
	t.Logf("sourceRows=%v", source)
	var rows map[string][][]sql.NullString
	var head string
	if n == deletionRollbackSize {
		rows = hotMutationRows(t, f.db)
		head = journalHead(t, f.repository, f.db.workspaceID)
	}
	var txs atomic.Int64
	ctx := store.WithSQLTransactionCountForTesting(t.Context(), &txs)
	elapsed := func(telemetry.Stage) time.Duration { return 0 }
	if rec != nil {
		ctx = rec.BeginRequest(ctx, f.path, http.MethodDelete)
		stages := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
		elapsed = func(stage telemetry.Stage) time.Duration {
			return time.Duration(stages.Index(int(stage)).FieldByName("total").Int())
		}
	}
	var mu sync.Mutex
	var previous time.Duration
	group := "other"
	statements, keys := map[string]int{}, map[string]int{}
	byGroup := map[string]time.Duration{}
	written := map[string]int{}
	writes := 0
	// The wrapper calls the observer just before each driver timer starts.
	finish := func() {
		total := elapsed(telemetry.SQL)
		byGroup[group] += total - previous
		previous = total
	}
	ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		mu.Lock()
		defer mu.Unlock()
		finish()
		var count int
		group, count = deletionStatement(q, args)
		statements[group]++
		if deletionWriteStatement(q) {
			writes++
		}
		keys[group] += count
		if group == "issue-write" {
			for i := 1; i < len(args); i += 20 {
				written[args[i].(string)]++
			}
		}
	})
	w, r := httptest.NewRecorder(), f.request(ctx)
	before, held := deletionLockStats()
	start := time.Now()
	f.host.Config.Handler.ServeHTTP(w, r)
	wall := time.Since(start)
	after, total := deletionLockStats()
	hold := total - held
	mu.Lock()
	defer mu.Unlock()
	finish()
	if rec != nil {
		rec.EndRequest(ctx, w.Code, false, 0)
		begin, commit := elapsed(telemetry.SQLBegin), elapsed(telemetry.CommitSQL)
		wait := elapsed(telemetry.WriteLockWait) + elapsed(telemetry.WriteWorkWait) + elapsed(telemetry.ColdSlotWait)
		t.Logf("HTTP=%d request=%s workspaceLock=%s holds=%d begin=%s commit=%s admissionWait=%s remainingServer=%s", w.Code, wall, hold, after-before, begin, commit, wait, wall-previous-begin-commit-wait)
		for group, duration := range byGroup {
			t.Logf("driverSQL %s=%s", group, duration)
		}
		if n == deletionRollbackSize {
			if after != before || hold != 0 || previous <= 0 {
				t.Error("expected measured SQL without taking the deletion lock")
			}
		} else if after-before != 1 || hold <= 0 || previous <= 0 {
			t.Error("expected one timed deletion writer and measured SQL")
		}
	}
	var named int
	for _, group := range deletionGroups {
		named += statements[group]
	}
	t.Logf("transactions=%d named=%d statements=%v keysOrTuples=%v distinctIssueWrites=%d", txs.Load(), named, statements, keys, len(written))
	if n <= 200 && statements["deletion-size"] != 0 {
		t.Error("ordinary deletion scanned issue sizes")
	}
	if n == deletionRollbackSize {
		if writes != 0 || statements["deletion-size"] != 1 {
			t.Errorf("write statements=%d size queries=%d", writes, statements["deletion-size"])
		}
		f.checkBudgetRefusal(t, w)
		current := hotMutationRows(t, f.db)
		if len(rows["events"]) != len(current["events"]) || head != journalHead(t, f.repository, f.db.workspaceID) ||
			!reflect.DeepEqual(rows, current) || !reflect.DeepEqual(source, f.rowCounts(t)) {
			t.Fatal("budget rollback changed rows, events or journal head")
		}
		return wall, hold, w.Code
	}
	if w.Code != 204 || w.Body.Len() != 0 {
		t.Errorf("delete returned %d, want empty 204", w.Code)
		return wall, hold, w.Code
	}
	pages := (n + pageSize - 1) / pageSize
	if statements["page"] != pages+1 || len(written) != n {
		t.Errorf("expected %d pages plus end and %d writes", pages, n)
	}
	for i := range n {
		if written[fmt.Sprintf("move-%05d", i)] != 1 {
			t.Errorf("issue %d not written exactly once", i)
			break
		}
	}
	for _, name := range append(slices.Clone(deletionGroups), "search") {
		if statements[name] != pages || keys[name] != n {
			t.Errorf("%s: got %d statements and %d keys, want %d and %d", name, statements[name], keys[name], pages, n)
		}
	}
	return wall, hold, w.Code
}

// TestDeletionIssuePages also measures seven independent requests per size
// when selected alone with -run '^TestDeletionIssuePages$'.
func TestDeletionIssuePages(t *testing.T) {
	useProductionAggregateLookups(t)
	for _, tc := range []struct {
		name               string
		workflow           bool
		page, small, large int
	}{{"workflow", true, 100, 10, 200}, {"project", false, 32, 16, 96}} {
		for _, n := range []int{tc.small, tc.large} {
			t.Logf("%s issues=%d statement counts", tc.name, n)
			t.Run(fmt.Sprintf("%s-%d", tc.name, n), func(t *testing.T) {
				deletionSample(t, deletionSeed(t, tc.workflow, n, false, nil), nil, n, tc.page)
			})
		}
	}
	// Keep the expensive size family out of normal and dialect selections.
	if flag.Lookup("test.run").Value.String() != "^"+t.Name()+"$" {
		return
	}
	rec, err := telemetry.New(telemetry.Options{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	t.Cleanup(func() { rec.Close(context.Background()) })
	for _, workflow := range []bool{true, false} {
		name, page := "project", 32
		if workflow {
			name, page = "workflow", 100
		}
		for _, sample := range []string{"small", "rollback", "largestFit"} {
			n := 10
			switch sample {
			case "rollback":
				n = deletionRollbackSize
			case "largestFit":
				n = deletionLargestFit(t, name, workflow, deletionRollbackSize, 0)
			}
			t.Logf("%s %s issues=%d projects=2500 members=800 n=7", name, sample, n)
			var requests, locks []time.Duration
			codes := map[int]int{}
			for i := range 7 {
				t.Run(fmt.Sprintf("%s-measure-%d-%d", name, n, i+1), func(t *testing.T) {
					f := deletionSeed(t, workflow, n, true, nil)
					wall, held, code := deletionSample(t, f, rec, n, page)
					requests = append(requests, wall)
					locks = append(locks, held)
					codes[code]++
				})
			}
			if len(requests) == 7 && len(codes) == 1 {
				slices.Sort(requests)
				slices.Sort(locks)
				t.Logf("%s %s issues=%d projects=2500 members=800 n=7 HTTP=%v request_p50=%s workspace_lock_p50=%s", name, sample, n, codes, requests[3], locks[3])
			} else {
				t.Errorf("%s issues=%d incomplete samples HTTP=%v", name, n, codes)
			}
		}
	}
}
