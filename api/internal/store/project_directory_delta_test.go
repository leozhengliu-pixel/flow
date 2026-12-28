package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func projectDeltaFixture(t *testing.T, cfg DatabaseConfig, size int) (scaleFixture, *SQLiteStore, []domain.Project) {
	t.Helper()
	f := openJournalScaleDatabase(t, cfg)
	ws, public := f.data.Workspace.URLKey, f.data.Teams[0]
	private := domain.Team{ID: "hidden", Key: "HID", Private: true}
	projects := make([]domain.Project, size)
	for i := range projects {
		projects[i] = domain.Project{ID: fmt.Sprintf("delta-%04d", i), Name: "Original", TeamIDs: []string{public.ID}}
	}
	projects[1].TeamIDs = []string{private.ID}
	projects[2].TeamIDs = []string{private.ID, public.ID}
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), ws, "test.project_delta", "", nil, func(d *domain.Bootstrap) error {
		d.Teams = append(d.Teams, private)
		d.TeamSettings[private.ID] = domain.TeamSettings{TeamID: private.ID, Access: "private"}
		d.Projects = slices.Clone(projects)
		ref := &domain.ProjectSummary{ID: projects[0].ID}
		d.Issues = []domain.Issue{
			{ID: "visible", Number: 1, Identifier: public.Key + "-1", Team: public, Project: ref},
			{ID: "hidden", Number: 2, Identifier: "HID-2", Team: private, Project: ref},
		}
		d.Customers = []domain.Customer{{ID: "buyer", Name: "Buyer"}}
		d.CustomerRequests = []domain.CustomerRequest{
			{ID: "direct", CustomerID: "buyer", ProjectID: ref.ID},
			{ID: "private", CustomerID: "buyer", IssueID: "hidden", Priority: 1},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return f, coldIncrementalReloadedView(t, f, ws), projects
}

func projectDeltaAccess(t *testing.T, ctx context.Context, view *SQLiteStore, workspace, viewer string) (*IssueReadSnapshot, AccessContext, ProjectRecordQuery) {
	t.Helper()
	snap, err := view.BeginIssueReadSnapshot(ctx, workspace, &WriteCollections{})
	if err != nil {
		t.Fatal(err)
	}
	access, err := view.ResolveProjectDirectoryAccess(snap.Context(), workspace, viewer, nil)
	if err != nil {
		snap.Close()
		t.Fatal(err)
	}
	scope, _, err := view.ProjectDirectoryScope(access)
	if err != nil {
		snap.Close()
		t.Fatal(err)
	}
	return snap, access, ProjectRecordQuery{Workspace: workspace, Admin: scope.Admin, AllowedTeamIDs: scope.VisibleTeamIDs, IncludeTotal: true, Limit: 7}
}

func TestProjectDirectoryDeltaFields(t *testing.T) {
	f, view, projects := projectDeltaFixture(t, journalScaleDatabaseConfig(t), 12)
	ws := f.data.Workspace.URLKey
	projects[0].Name = "New name"
	writeProjectFixture(t, f, projects[0])
	snap, access, query := projectDeltaAccess(t, t.Context(), view, ws, f.data.Viewer.ID)
	defer snap.Close()
	var scans int
	ctx := WithSQLStatementArgsObserverForTesting(snap.Context(), func(q string, args []any) {
		if strings.Contains(q, "r.collection_order") && strings.Contains(q, "record_versions") {
			scans++
			if !strings.Contains(q, "r.field IN (") || !reflect.DeepEqual(args, []any{ws, "workspace", "projects", "users", "projectStatuses", "issues"}) {
				t.Error("expected only the project page inputs in the version scan")
			}
		}
	})
	read, err := view.BeginProjectDirectoryQueryWithAccess(ctx, access, query)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if scans != 1 || len(read.Page.Items) != query.Limit || read.Page.Items[0].Name != projects[0].Name {
		t.Fatalf("expected one scoped scan and the updated project, got %d scans and %d items", scans, len(read.Page.Items))
	}
}

func TestProjectDirectoryDeltaTransfer(t *testing.T) {
	cfg := journalScaleDatabaseConfig(t)
	f, view, projects := projectDeltaFixture(t, cfg, 2500)
	projects[0].Name = "Changed"
	writeProjectFixture(t, f, projects[0])
	view.db = taskCostDatabase(t, cfg, f.db)
	var bodies taskCostSQL
	cost := &taskCostSample{projectBodies: &bodies}
	ctx := context.WithValue(t.Context(), taskCostKey{}, cost)
	snap, access, query := projectDeltaAccess(t, ctx, view, f.data.Workspace.URLKey, f.data.Viewer.ID)
	defer snap.Close()
	read, err := view.BeginProjectDirectoryQueryWithAccess(snap.Context(), access, query)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if read.Page.Total != 2499 || len(read.Page.Items) != query.Limit || read.Page.Items[0].Name != "Changed" {
		t.Fatal("expected the single edit and all visible projects")
	}
	// Include the key, order and version scan in the total transport.
	total := cost.sql()
	t.Logf("driver rows=%d bytes=%d, project bodies=%d bytes=%d", total.rows+bodies.rows, total.bytes+bodies.bytes, bodies.rows, bodies.bytes)
	if bodies.rows != 1 || bodies.bytes == 0 || bodies.bytes > 8<<10 || total.bytes+bodies.bytes > 512<<10 {
		t.Fatalf("expected one small project body, got %+v and %d other bytes", bodies, total.bytes)
	}
}

func TestProjectDirectoryDeltaAdmission(t *testing.T) {
	f, view, ws := projectHistoryFixture(t)
	snap, access, query := projectDeltaAccess(t, trackMetadataWorkDemand(t.Context()), view, ws, f.data.Viewer.ID)
	defer snap.Close()
	ctx, cancel := context.WithCancel(snap.Context())
	defer cancel()
	probe := &refreshWaitProbe{Context: ctx, match: "metadataWorkBudget).acquire", ready: make(chan struct{})}
	var release func()
	hold := func() {
		var err error
		release, err = view.HoldMetadataWorkForTesting(view.MetadataWorkLimitForTesting() - view.MetadataWorkUsedForTesting())
		if err != nil {
			t.Error(err)
		}
	}
	coldBeforeNormalize.Store(&hold)
	defer coldBeforeNormalize.Store(nil)
	done := make(chan error, 1)
	go func() {
		read, err := view.BeginProjectDirectoryQueryWithAccess(probe, access, query)
		read.Close()
		done <- err
	}()
	select {
	case <-probe.ready:
		cancel()
		t.Errorf("normalization queued with a pinned snapshot: %v", <-done)
	case err := <-done:
		if !MetadataWorkContended(err) {
			t.Errorf("expected retryable refusal, got %v", err)
		}
	}
	if release == nil {
		t.Fatal("did not reach normalization")
	}
	release()
}

func TestProjectDirectorySourceLifetime(t *testing.T) {
	f, view, projects := projectDeltaFixture(t, journalScaleDatabaseConfig(t), 12)
	ws := f.data.Workspace.URLKey
	source, err := view.retainMetadataLogicalSource(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	for _, mode := range []string{"success", "error", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			snap, access, query := projectDeltaAccess(t, t.Context(), view, ws, f.data.Viewer.ID)
			defer snap.Close()
			before, work := sourceRefs(source), view.MetadataWorkUsedForTesting()
			ctx, cancel := context.WithCancel(snap.Context())
			defer cancel()
			counts := false
			ctx = WithSQLStatementObserver(ctx, func(q string) {
				if !strings.Contains(q, "FROM issue_records i WHERE") {
					return
				}
				counts = true
				if sourceRefs(source) != before {
					t.Error("page retained the source through issue counts")
				}
				switch mode {
				case "cancel":
					cancel()
				case "error":
					if err := snap.tx.Rollback(); err != nil {
						t.Fatal(err)
					}
				}
			})
			read, err := view.BeginProjectDirectoryQueryWithAccess(ctx, access, query)
			defer read.Close()
			want := map[string]error{"error": sql.ErrTxDone, "cancel": context.Canceled}[mode]
			if !counts || !errors.Is(err, want) || sourceRefs(source) != before {
				t.Fatalf("counts=%t refs=%d want=%d error=%v", counts, sourceRefs(source), before, err)
			}
			if mode == "success" {
				if read.owner.source != nil || len(read.Page.Items) != query.Limit || read.Page.Items[0].ID != projects[0].ID {
					t.Fatal("expected independent page output")
				}
			} else if read != nil || view.MetadataWorkUsedForTesting() != work {
				t.Fatal("failed page retained work")
			}
		})
	}
}

func TestProjectDirectoryIdleStatements(t *testing.T) {
	f, view, _ := projectDeltaFixture(t, journalScaleDatabaseConfig(t), 12)
	snap, access, query := projectDeltaAccess(t, t.Context(), view, f.data.Workspace.URLKey, f.data.Viewer.ID)
	defer snap.Close()
	var statements []string
	ctx := WithSQLStatementObserver(snap.Context(), func(q string) { statements = append(statements, q) })
	read, err := view.BeginProjectDirectoryQueryWithAccess(ctx, access, query)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if len(statements) != 1 || !strings.Contains(statements[0], "FROM issue_records i WHERE") {
		t.Fatalf("expected only the issue count query, got %v", statements)
	}
}

// Read every cursor and the customer filter in one policy snapshot. Compare
// the entire result with an independent SQL installation of that revision.
func TestProjectDirectoryDeltaPages(t *testing.T) {
	f, view, projects := projectDeltaFixture(t, journalScaleDatabaseConfig(t), 2*recordFenceBatch+2)
	ws, viewer := f.data.Workspace.URLKey, f.data.Viewer.ID
	pages := func(t *testing.T, key string, path string) []ProjectRecordPage {
		t.Helper()
		snap, access, query := projectDeltaAccess(t, t.Context(), view, key, viewer)
		defer snap.Close()
		scope, _, err := view.ProjectDirectoryScope(access)
		if err != nil || slices.Contains(scope.VisibleTeamIDs, "hidden") {
			t.Fatalf("unexpected team scope: %v", err)
		}
		ctx := snap.Context()
		summaries, err := view.ScopedProjectCustomerSummaries(ctx, IssueRecordQuery{Workspace: key, Access: &scope})
		if err != nil {
			t.Fatal(err)
		}
		customer := summaries[projects[0].ID]
		if customer == nil || len(customer.Customers) != 1 || customer.Customers[0].Important {
			t.Fatal("expected only the public customer request")
		}
		query.Limit = 100
		var result []ProjectRecordPage
		for {
			before := SnapshotRecoveryStatsForTesting()
			full := false
			observed := WithSQLStatementObserver(ctx, func(q string) {
				full = full || strings.Contains(q, "field='projects'"+expectedProjectPageOrder(view.dialect)+" LIMIT")
			})
			read, err := view.BeginProjectDirectoryQueryWithAccess(observed, access, query)
			if err != nil {
				t.Fatal(err)
			}
			page := cloneSnapshotValue(reflect.ValueOf(read.Page)).Interface().(ProjectRecordPage)
			if read.owner.source != nil {
				t.Error("page retained its input")
			}
			read.Close()
			derived := SnapshotRecoveryStatsForTesting()["derived"] - before["derived"]
			if derived > 1 || (path == "derived") != (derived == 1) || (path == "full") != full {
				t.Fatalf("want %s, derived=%d full=%t", path, derived, full)
			}
			result = append(result, page)
			if query.Filters != nil {
				if page.Total != 1 || len(page.Items) != 1 || page.Items[0].ID != projects[0].ID || page.Items[0].IssueCount != 1 {
					t.Fatal("customer filter or issue visibility changed")
				}
				return result
			}
			if page.HasMore {
				if page.NextCursor == "" || len(result) > len(projects)/query.Limit+1 {
					t.Fatal("invalid directory cursor")
				}
				query.Cursor = page.NextCursor
				continue
			}
			query.Cursor = ""
			query.Filters = []ProjectDirectoryFilter{{Field: "customers", Operator: "is", Values: []string{"customer:buyer"}}}
			query.CustomerSummaries = summaries
		}
	}
	compare := func(t *testing.T, key, path string, total int) {
		t.Helper()
		held := pages(t, key, path)
		if err := view.ReloadWorkspaceFromSQLForTesting(t.Context(), key); err != nil {
			t.Fatal(err)
		}
		installed := pages(t, key, "installed")
		if !reflect.DeepEqual(held, installed) || held[0].Total != int64(total) || held[len(held)-1].Items[0].Name != projects[0].Name {
			t.Fatalf("held and installed pages differ or unexpected total %d, want %d", held[0].Total, total)
		}
	}
	for _, count := range []int{1, 50, recordFenceBatch + 1} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			projects[0].Name = "Intermediate"
			writeProjectFixture(t, f, projects[0])
			tx := projectFixtureTx(t, f)
			for i := range count {
				projects[i].Name = fmt.Sprintf("Changed %d/%d", count, i)
				journalScalePut(t, tx, ws, "projects", projects[i].ID, projects[i])
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			path := "derived"
			if count > recordFenceBatch {
				path = "full"
			}
			compare(t, ws, path, len(projects)-1)
		})
	}
	t.Run("delete and restore", func(t *testing.T) {
		last := projects[len(projects)-1]
		tx := projectFixtureTx(t, f)
		if _, err := tx.ExecContext(t.Context(), "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", ws, last.ID); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		compare(t, ws, "derived", len(projects)-2)
		writeProjectFixture(t, f, last)
		compare(t, ws, "derived", len(projects)-1)
	})
	t.Run("access", func(t *testing.T) {
		team := domain.Team{ID: "closing", Key: "CLOSE"}
		tx := projectFixtureTx(t, f)
		journalScalePut(t, tx, ws, "teams", team.ID, team)
		projects[3].TeamIDs = []string{team.ID}
		journalScalePut(t, tx, ws, "projects", projects[3].ID, projects[3])
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		compare(t, ws, "derived", len(projects)-1)
		projects[0].Name = "Pinned policy"
		writeProjectFixture(t, f, projects[0])
		snap, access, query := projectDeltaAccess(t, t.Context(), view, ws, viewer)
		defer snap.Close()
		tx = projectFixtureTx(t, f)
		team.Private = true
		journalScalePut(t, tx, ws, "teams", team.ID, team)
		projects[0].Name = "New policy"
		journalScalePut(t, tx, ws, "projects", projects[0].ID, projects[0])
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		// The earlier snapshot still includes the closing team. The live
		// delivery check must reject its page before the next read.
		read, err := view.BeginProjectDirectoryQueryWithAccess(snap.Context(), access, query)
		if err != nil {
			t.Fatal(err)
		}
		if read.Page.Total != int64(len(projects)-1) ||
			!slices.ContainsFunc(read.Page.Items, func(p domain.Project) bool { return p.Name == "Pinned policy" }) ||
			!slices.ContainsFunc(read.Page.Items, func(p domain.Project) bool { return p.ID == projects[3].ID }) {
			t.Error("page changed policy or project revision during the pinned read")
		}
		read.Close()
		if _, err := snap.End(); err != nil {
			t.Fatal(err)
		}
		if err := snap.Validate(); !errors.Is(err, ErrResourceAccessChanged) {
			t.Fatalf("expected a live policy change, got %v", err)
		}
		compare(t, ws, "derived", len(projects)-2)
	})
	t.Run("rename", func(t *testing.T) {
		ctx := WithColdWork(ContextWithActor(t.Context(), f.data.Viewer), "workspace fixture")
		next := f.data.Workspace
		next.URLKey += "-moved"
		if _, err := f.UpdateWorkspace(ctx, ws, next); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if _, err := f.UpdateWorkspace(ctx, next.URLKey, f.data.Workspace); err != nil {
				t.Error(err)
			}
		}()
		total := len(projects) - 1
		if projects[3].TeamIDs[0] == "closing" {
			total--
		}
		compare(t, next.URLKey, "full", total)
	})
}

// An empty journal generation permits a stored read even when the delta
// reader needs another snapshot. Capture the keys at actual flight admission.
func TestProjectDirectoryRecoveryModes(t *testing.T) {
	f, view, ws := projectHistoryFixture(t)
	snap, _, _ := projectDeltaAccess(t, t.Context(), view, ws, f.data.Viewer.ID)
	defer snap.Close()
	ctx := snap.Context()
	stamp, _, ok := view.pinnedSnapshotStamp(ctx, snap.tx, ws)
	if !ok {
		t.Fatal("missing pinned stamp")
	}
	var keys []snapshotRecoveryKey
	hook := func(context.Context) {
		flights := &view.metadataResidency.snapshotRecoveries
		flights.mu.Lock()
		defer flights.mu.Unlock()
		for key := range flights.flights {
			if key.workspace == ws {
				keys = append(keys, key)
			}
		}
	}
	snapshotRecoveryLeading.Store(&hook)
	defer snapshotRecoveryLeading.Store(nil)
	for _, delta := range []bool{true, false} {
		owner := &ResourceRead{store: view, deltaOnly: delta}
		err := owner.recoverDirectorySource(ctx, snap.tx, ws, stamp, []string{"workspace", "projects"}, false)
		owner.Close()
		if delta && !errors.Is(err, ErrPeerSnapshotRequired) || !delta && err != nil {
			t.Fatalf("delta=%t: %v", delta, err)
		}
	}
	if len(keys) != 2 || keys[0] == keys[1] {
		t.Fatalf("expected separate flights, got %+v", keys)
	}
}

func TestProjectDirectoryDeltaCapacity(t *testing.T) {
	f, view, projects := projectDeltaFixture(t, journalScaleDatabaseConfig(t), 150)
	ws := f.data.Workspace.URLKey
	last := projects[len(projects)-1]
	for _, scenario := range []string{"page", "record"} {
		t.Run(scenario, func(t *testing.T) {
			LowerMetadataOperationWorkForTesting(t, 32<<20)
			row := map[string]any{"id": last.ID, "name": last.Name, "teamIds": last.TeamIDs}
			if scenario == "page" {
				row["progressHistory"] = make([]struct{}, 36000)
			} else {
				row["description"] = strings.Repeat("x", int(metadataRecoveryRecordBytes())+1)
			}
			tx := projectFixtureTx(t, f)
			journalScalePut(t, tx, ws, "projects", last.ID, row)
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			checkProjectDeltaFallback(t, view, ws, f.data.Viewer.ID, projects[0].ID)
		})
	}
}

func TestProjectDirectoryDeltaCumulativeWork(t *testing.T) {
	// Keep the changed set patchable and each row below the directory page threshold.
	const changed = 128
	f, view, projects := projectDeltaFixture(t, journalScaleDatabaseConfig(t), 2*changed)
	ws := f.data.Workspace.URLKey
	tx := projectFixtureTx(t, f)
	for _, project := range projects[changed:] {
		project.Description = project.ID + strings.Repeat("x", 40<<10)
		raw, err := json.Marshal(project)
		if err != nil || len(raw) > projectDirectoryBatchRowBytes {
			t.Fatalf("cumulative work requires individually readable rows, got %d bytes: %v", len(raw), err)
		}
		journalScalePut(t, tx, ws, "projects", project.ID, project)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// Each item fits separately. Together their strings alone cost 40 MiB.
	LowerMetadataOperationWorkForTesting(t, 32<<20)
	checkProjectDeltaFallback(t, view, ws, f.data.Viewer.ID, projects[0].ID)

	// Browser reads have no page of their own and wait for the installation.
	snap, _, _ := projectDeltaAccess(t, t.Context(), view, ws, f.data.Viewer.ID)
	defer snap.Close()
	stamp, _, ok := view.pinnedSnapshotStamp(snap.Context(), snap.tx, ws)
	if !ok {
		t.Fatal("missing pinned stamp")
	}
	owner := &ResourceRead{store: view, deltaOnly: true}
	defer owner.Close()
	if err := owner.recoverDirectorySource(snap.Context(), snap.tx, ws, stamp, []string{"workspace", "projects"}, true); !errors.Is(err, ErrPeerSnapshotRequired) {
		t.Fatalf("large delta returned %v", err)
	}
}

func checkProjectDeltaFallback(t *testing.T, view *SQLiteStore, ws, viewer, first string) {
	t.Helper()
	before := view.MetadataWorkUsedForTesting()
	snap, access, query := projectDeltaAccess(t, trackMetadataWorkDemand(t.Context()), view, ws, viewer)
	defer snap.Close()
	query.Limit, query.IncludeTotal = 1, false
	var attempted, fallback bool
	ctx := WithSQLStatementObserver(snap.Context(), func(q string) {
		attempted = attempted || strings.Contains(q, "FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?") && strings.Contains(q, "ELSE NULL END")
		fallback = fallback || strings.Contains(q, "field='projects'"+expectedProjectPageOrder(view.dialect)+" LIMIT")
	})
	read, err := view.BeginProjectDirectoryQueryWithAccess(ctx, access, query)
	if err != nil {
		t.Fatal(err)
	}
	if !attempted || !fallback || len(read.Page.Items) != 1 || read.Page.Items[0].ID != first || !read.Page.HasMore {
		t.Errorf("attempted=%t fallback=%t items=%d more=%t", attempted, fallback, len(read.Page.Items), read.Page.HasMore)
	}
	read.Close()
	snap.Close()
	if got := view.MetadataWorkUsedForTesting(); got != before {
		t.Fatalf("work before=%d after=%d", before, got)
	}
}

func TestProjectDirectoryTiedPages(t *testing.T) {
	cfg := journalScaleDatabaseConfig(t)
	if cfg.Driver == "postgres" || cfg.Driver == "postgresql" {
		cfg = preparationDatabase(t)
	}
	f, view, projects := projectDeltaFixture(t, cfg, 2500)
	ws, user := f.data.Workspace.URLKey, f.data.Viewer
	tx := projectFixtureTx(t, f)
	user.DisplayName = "Updated"
	journalScalePut(t, tx, ws, "users", user.ID, user)
	for _, id := range []string{"Z", "a"} {
		p := domain.Project{ID: id, Name: id, TeamIDs: projects[0].TeamIDs}
		journalScalePut(t, tx, ws, "projects", id, p)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if f.dialect == "sqlite" {
		tx := projectFixtureTx(t, f)
		dropHistoricalSQLiteMetadataTriggers(t, tx)
		if _, err := tx.ExecContext(t.Context(), "UPDATE workspace_metadata_records SET record_key=CAST(record_key AS BLOB) WHERE workspace_key=? AND field='projects' AND record_key='Z'", ws); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}

	var statement string
	var args []any
	page := func(cursor, want string) string {
		t.Helper()
		snap, access, query := projectDeltaAccess(t, t.Context(), view, ws, user.ID)
		defer snap.Close()
		query.Cursor, query.Limit, query.IncludeTotal = cursor, 1, false
		ctx := WithSQLStatementArgsObserverForTesting(snap.Context(), func(q string, values []any) {
			if strings.Contains(q, "field='projects' ORDER BY collection_order,") {
				if cursor != "" {
					t.Error("expected installed second page")
				}
				statement, args = q, slices.Clone(values)
			}
		})
		read, err := view.BeginProjectDirectoryQueryWithAccess(ctx, access, query)
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		if len(read.Page.Items) != 1 || read.Page.Items[0].ID != want || read.Page.NextCursor == "" {
			t.Fatalf("expected %s and a next cursor, got %+v", want, read.Page)
		}
		return read.Page.NextCursor
	}
	cursor := page("", "Z")
	requireProjectDirectoryOrderPlan(t, view, statement, args)
	if err := view.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	page(cursor, "a")
}

func TestProjectDirectoryRecoveryStatus(t *testing.T) {
	f, view, projects := projectDeltaFixture(t, journalScaleDatabaseConfig(t), 5)
	ws, user := f.data.Workspace.URLKey, f.data.Viewer
	tx := projectFixtureTx(t, f)
	user.DisplayName = "Updated"
	journalScalePut(t, tx, ws, "users", user.ID, user)
	current := domain.ProjectStatus{ID: "edited", Name: "Current", Type: "started", Color: "#225588", Position: 3}
	journalScalePut(t, tx, ws, "projectStatuses", current.ID, current)
	for _, i := range []int{0, 1, 3, 4} {
		projects[i].Status = domain.ProjectStatus{ID: current.ID, Name: "Former", Type: "planned"}
		if i == 4 {
			projects[i].Status.ID = "missing"
		}
		journalScalePut(t, tx, ws, "projects", projects[i].ID, projects[i])
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	check := func(recovering bool) {
		t.Helper()
		snap, access, query := projectDeltaAccess(t, t.Context(), view, ws, user.ID)
		defer snap.Close()
		query.Limit = 1
		for _, test := range []struct {
			filter string
			total  int64
			first  int
			status domain.ProjectStatus
		}{{"Current", 2, 0, current}, {"started", 2, 0, current}, {"Former", 1, 4, projects[4].Status}, {"", 4, 0, current}} {
			query.Filters = nil
			if test.filter != "" {
				query.Filters = []ProjectDirectoryFilter{{Field: "status", Operator: "is", Values: []string{test.filter}}}
			}
			raw := false
			ctx := WithSQLStatementObserver(snap.Context(), func(q string) {
				raw = raw || strings.Contains(q, "field='projects' ORDER BY collection_order,")
			})
			read, err := view.BeginProjectDirectoryQueryWithAccess(ctx, access, query)
			if err != nil {
				t.Fatal(err)
			}
			page := read.Page
			if raw != recovering || page.Total != test.total || page.HasMore != (test.total > 1) || len(page.Items) != 1 ||
				page.Items[0].ID != projects[test.first].ID || page.Items[0].Status != test.status {
				t.Errorf("filter %q recovery=%t: raw=%t page=%+v", test.filter, recovering, raw, page)
			}
			read.Close()
		}
	}
	check(true)
	if err := view.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	check(false)
}
