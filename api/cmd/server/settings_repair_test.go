package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func settingsRepairFixture(t *testing.T, cfg store.DatabaseConfig, cycles, linked bool) scalePlatformFixture {
	t.Helper()
	useProductionAggregateLookups(t)
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, cfg))
	now := time.Now().UTC()
	err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "test.settings_cycles", "", nil, func(d *domain.Bootstrap) error {
		parent := d.Teams[0].ID
		team := domain.Team{ID: "planning", Key: "PLN", Name: "Planning"}
		d.Teams = append(d.Teams, team)
		settings := teamCascadeSettings(team.ID, parent)
		settings.InheritWorkflowStatuses = false
		d.TeamSettings[team.ID] = settings
		state := domain.WorkflowState{ID: "planning-todo", TeamID: team.ID, Name: "Todo", Type: "unstarted", Default: true}
		d.States = append(d.States, state)
		if d.CycleSettings == nil {
			d.CycleSettings = map[string]domain.CycleSettings{}
		}
		d.CycleSettings[parent] = domain.CycleSettings{DurationWeeks: 2}
		d.CycleSettings[team.ID] = domain.CycleSettings{Enabled: cycles, DurationWeeks: 1}
		upcoming, current := "planning-next", "planning-now"
		if cycles {
			d.Cycles = append(d.Cycles,
				domain.Cycle{ID: current, TeamID: team.ID, Number: 1, Status: "current", StartsAt: now.AddDate(0, 0, -1), EndsAt: now.AddDate(0, 0, 6), CreatedAt: now, UpdatedAt: now},
				domain.Cycle{ID: upcoming, TeamID: team.ID, Number: 2, Status: "upcoming", StartsAt: now.AddDate(0, 0, 6), EndsAt: now.AddDate(0, 0, 13), CreatedAt: now, UpdatedAt: now})
		}
		for i, id := range []string{"planned", "archived", "deleted", "retained", "unplanned"} {
			issue := domain.Issue{ID: id, Identifier: fmt.Sprintf("PLN-%d", 900+i), Number: 900 + i, Team: team, State: state, Title: id, Creator: f.data.Viewer, Version: 3, CreatedAt: now, UpdatedAt: now}
			if cycles {
				switch id {
				case "planned", "archived", "deleted":
					if linked {
						issue.CycleID = &upcoming
					}
				case "retained":
					issue.CycleID = &current
				}
			}
			if id == "archived" {
				issue.ArchivedAt = &now
			}
			d.Issues = append(d.Issues, issue)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func settingsRepairRequest(ctx context.Context, f scalePlatformFixture, h http.Handler, method, path, body string) int {
	r := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	r.Header = scaleSmallReadRequest(f, path).Header
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code
}

func TestCycleCapacityAndInheritanceLockOrder(t *testing.T) {
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := settingsRepairFixture(t, cfg, true, true)
	h := f.host.Config.Handler
	const path = "/api/teams/planning/"
	if code := settingsRepairRequest(t.Context(), f, h, http.MethodPatch, path+"cycle-settings", `{"upcomingCount":2}`); code != 200 {
		t.Fatal("prepare cycle settings", code)
	}
	for _, edit := range []struct{ route, body string }{
		{"cycle-settings", `{"capacity":12}`},
		{"settings", `{"inheritCycles":true}`},
	} {
		var mu sync.Mutex
		var locks []string
		ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
			if !strings.HasPrefix(q, "SELECT record_key FROM workspace_metadata_records ") || !strings.HasSuffix(q, " FOR UPDATE") || len(args) < 3 {
				return
			}
			field, _ := args[1].(string)
			if field == "cycleSettings" && slices.Contains(args[2:], any("planning")) ||
				field == "cycles" && slices.Contains(args[2:], any("planning-next")) {
				mu.Lock()
				locks = append(locks, field)
				mu.Unlock()
			}
		})
		if code := settingsRepairRequest(ctx, f, h, http.MethodPatch, path+edit.route, edit.body); code != 200 {
			t.Fatal(edit.route, code)
		}
		mu.Lock()
		got := slices.Clone(locks)
		mu.Unlock()
		if cfg.Driver != "sqlite" && (len(got) < 2 || got[0] != "cycleSettings" || got[1] != "cycles" || edit.route == "cycle-settings" && len(got) != 2) {
			t.Errorf("%s key locks %v, want settings before cycles", edit.route, got)
		}
	}
}

func TestSettingsRepairCycleLocks(t *testing.T) {
	for _, cycles := range []bool{false, true} {
		t.Run(fmt.Sprintf("cycles=%t", cycles), func(t *testing.T) {
			cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
			f := settingsRepairFixture(t, cfg, cycles, true)
			h, ws := f.host.Config.Handler, f.data.Workspace.URLKey
			if status := settingsRepairRequest(t.Context(), f, h, http.MethodDelete, "/api/issue-records/deleted", ""); status != 204 {
				t.Fatal("delete", status)
			}
			var locked []string
			var mu sync.Mutex
			ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
				if !strings.HasPrefix(q, "SELECT id,collection_order,data FROM issue_records") {
					return
				}
				mu.Lock()
				defer mu.Unlock()
				if cfg.Driver != "sqlite" && !strings.Contains(q, "FOR UPDATE") {
					t.Error("missing issue lock")
				}
				for _, id := range args[1:] {
					locked = append(locked, fmt.Sprint(id))
				}
			})
			if code := settingsRepairRequest(ctx, f, h, http.MethodPatch, "/api/teams/planning/settings", `{"inheritCycles":true}`); code != 200 {
				t.Fatal("inherit", code)
			}
			var want []string
			if cycles {
				want = []string{"archived", "planned"}
			}
			mu.Lock()
			slices.Sort(locked)
			if !slices.Equal(locked, want) {
				t.Errorf("cascade loaded %d rows %v, want %v", len(locked), locked, want)
			}
			mu.Unlock()
			for _, id := range []string{"planned", "archived", "retained", "unplanned"} {
				issue, err := f.repository.IssueRecord(t.Context(), ws, id)
				version, cycle := int64(3), ""
				if slices.Contains(want, id) {
					version++
				}
				if cycles && id == "retained" {
					cycle = "planning-now"
				}
				if err != nil || issue.Version != version || optionalID(issue.CycleID) != cycle || (issue.ArchivedAt != nil) != (id == "archived") {
					t.Errorf("%s version=%d cycle=%q archived=%t err=%v", id, issue.Version, optionalID(issue.CycleID), issue.ArchivedAt != nil, err)
				}
			}
			if cycles {
				db := &scaleDatabase{config: cfg}
				defer db.sqlDB(t).Close()
				rows := db.query(t, `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='issue_field_history' AND resource_id IN ('planned','archived') ORDER BY resource_id`, ws)
				defer rows.Close()
				for _, id := range want {
					var raw []byte
					var history struct {
						ID      string
						Version int64
						Fields  map[string]int64
					}
					if !rows.Next() || rows.Scan(&raw) != nil || json.Unmarshal(raw, &history) != nil || history.ID != id || history.Version != 4 || history.Fields["cycleId"] != 4 {
						t.Fatalf("%s cycle history: %+v, err=%v", id, history, rows.Err())
					}
				}
				if rows.Next() || rows.Err() != nil {
					t.Fatalf("unexpected cycle history rows: %v", rows.Err())
				}
			}
			if _, err := f.repository.IssueRecord(t.Context(), ws, "deleted"); !errors.Is(err, sql.ErrNoRows) {
				t.Errorf("deleted issue: %v", err)
			}
		})
	}
}

func TestSettingsRepairConcurrentCycleAssignment(t *testing.T) {
	for _, order := range []string{"edit-first", "settings-first", "embed", "recurring"} {
		t.Run(order, func(t *testing.T) {
			cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
			f := settingsRepairFixture(t, cfg, true, false)
			editor := f
			editor.admin, _ = resourceAccessScaleJoin(t, f, "Planner", fmt.Sprintf("planner-%d@example.test", time.Now().UnixNano()), "member", "planning")
			if order == "embed" || order == "recurring" {
				settingsRepairAutomatic(t, cfg, f, editor, order == "recurring")
				return
			}
			peer := &server{store: openScaleServerTestStore(t, cfg), uploadPath: t.TempDir()}
			h := newTestHandler(t, peer)
			if err := peer.stopDeliveryScheduler(t.Context()); err != nil {
				t.Fatal(err)
			}
			var assigned, code int
			edit := func(ctx context.Context) {
				assigned = settingsRepairRequest(ctx, editor, h, http.MethodPatch, "/api/issue-records/unplanned", `{"cycleId":"planning-next"}`)
			}
			inherit := func(ctx context.Context) {
				code = settingsRepairRequest(ctx, f, f.host.Config.Handler, http.MethodPatch, "/api/teams/planning/settings", `{"inheritCycles":true}`)
			}
			first, second, stale := edit, inherit, f.repository
			if order == "settings-first" {
				first, second, stale = inherit, edit, peer.store
			}
			ws := f.data.Workspace.URLKey
			if cfg.Driver == "sqlite" {
				first(t.Context())
				if err := stale.ReloadWorkspace(t.Context(), ws); err != nil {
					t.Fatal(err)
				}
				second(t.Context())
			} else {
				db := &scaleDatabase{config: cfg}
				defer db.sqlDB(t).Close()
				var shared, exclusive atomic.Bool
				observe := func(q string, args []any) {
					if strings.Contains(q, "FROM workspace_metadata_records") && len(args) > 1 && args[1] == "cycles" && slices.Contains(args, any("planning-next")) {
						if strings.Contains(q, "FOR SHARE") {
							shared.Store(true)
						}
						if strings.Contains(q, "FOR UPDATE") {
							exclusive.Store(true)
						}
					}
					if settingsRepairProbe(q) && !exclusive.Load() {
						t.Error("cycle references queried before the cycle lock")
					}
				}
				// Observers run before execution. Pause on the next statement
				// with the first request's cycle lock already held.
				pause := func(q string) bool {
					if order == "settings-first" {
						return settingsRepairProbe(q)
					}
					return shared.Load() && !strings.Contains(q, "FOR SHARE")
				}
				holdIssueReferenceWrite(t, db, first, second, pause, observe, nil)
				if !shared.Load() || !exclusive.Load() {
					t.Fatalf("cycle locks shared=%t exclusive=%t", shared.Load(), exclusive.Load())
				}
			}
			issue, err := f.repository.IssueRecord(t.Context(), ws, "unplanned")
			valid, version := assigned == 200, int64(5)
			if order == "settings-first" {
				valid, version = assigned == 400 || assigned == 403 || assigned == 409, 3
			}
			if !valid || code != 200 || err != nil || issue.Version != version || issue.CycleID != nil {
				t.Fatalf("assignment=%d inheritance=%d version=%d cycle=%q err=%v", assigned, code, issue.Version, optionalID(issue.CycleID), err)
			}
		})
	}
}

func settingsRepairProbe(q string) bool {
	return strings.HasPrefix(q, "SELECT id FROM issue_records ") && strings.Contains(q, "cycle_id") && strings.Contains(q, "LIMIT 1")
}

func TestSettingsRepairInlineCycles(t *testing.T) {
	for _, tc := range []struct{ name, child, grandchild string }{
		{"repeated", "shared", "shared"},
		{"empty", "", "next"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := store.DatabaseConfig{Driver: "sqlite", Path: filepath.Join(t.TempDir(), "inline.db")}
			f := settingsRepairFixture(t, cfg, false, false)
			ws := f.data.Workspace.URLKey
			if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.inline_cycles", "", nil, func(d *domain.Bootstrap) error {
				grandchild := domain.Team{ID: "detail", Key: "DET", Name: "Detail"}
				d.Teams = append(d.Teams, grandchild)
				settings := teamCascadeSettings(grandchild.ID, "planning")
				settings.InheritCycles = true
				d.TeamSettings[grandchild.ID] = settings
				for _, team := range []string{"planning", grandchild.ID} {
					d.CycleSettings[team] = domain.CycleSettings{Enabled: true, DurationWeeks: 1}
				}
				d.Cycles = append(d.Cycles,
					domain.Cycle{ID: tc.child, TeamID: "planning", Status: "upcoming"},
					domain.Cycle{ID: tc.grandchild, TeamID: grandchild.ID, Status: "upcoming"},
					domain.Cycle{ID: "completed", TeamID: d.Teams[0].ID, Status: "completed"})
				for i := range d.Issues {
					issue := &d.Issues[i]
					switch issue.ID {
					case "planned":
						issue.CycleID = &tc.child
					case "unplanned":
						issue.Team, issue.Identifier, issue.CycleID = grandchild, "DET-904", &tc.grandchild
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			for id, want := range map[string]string{"planned": tc.child, "unplanned": tc.grandchild} {
				issue, err := f.repository.IssueRecord(t.Context(), ws, id)
				if err != nil || issue.Version != 3 || issue.CycleID == nil || *issue.CycleID != want {
					t.Fatalf("seed %s version=%d cycle=%v err=%v", id, issue.Version, issue.CycleID, err)
				}
			}
			if code := settingsRepairRequest(t.Context(), f, f.host.Config.Handler, http.MethodPatch, "/api/teams/planning/settings", `{"inheritCycles":true}`); code != 200 {
				t.Fatal("inherit", code)
			}
			reopened := openScaleServerTestStore(t, cfg)
			for _, id := range []string{"planned", "unplanned"} {
				issue, err := reopened.IssueRecord(t.Context(), ws, id)
				if err != nil || issue.Version != 4 || issue.CycleID != nil {
					t.Errorf("%s version=%d cycle=%v err=%v", id, issue.Version, issue.CycleID, err)
				}
			}
		})
	}
}

func settingsRepairAutomatic(t *testing.T, cfg store.DatabaseConfig, f, editor scalePlatformFixture, recurring bool) {
	t.Helper()
	ws := f.data.Workspace.URLKey
	now := time.Now().UTC()
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.automatic_cycles", "", nil, func(d *domain.Bootstrap) error {
		parent := d.TeamSettings["planning"].ParentTeamID
		d.CycleSettings["planning"] = domain.CycleSettings{Enabled: true, AutoAddStarted: !recurring, AutoAddDueDate: recurring, DurationWeeks: 1}
		d.CycleSettings[parent] = domain.CycleSettings{Enabled: true, DurationWeeks: 2}
		d.Cycles = append(d.Cycles, domain.Cycle{ID: "parent-now", TeamID: parent, Status: "current", Number: 1,
			StartsAt: now.AddDate(0, 0, -2), EndsAt: now.AddDate(0, 0, 12), CreatedAt: now, UpdatedAt: now})
		state := domain.WorkflowState{ID: "planning-active", TeamID: "planning", Name: "Active", Type: "started"}
		d.States = append(d.States, state)
		for i := range d.Issues {
			switch d.Issues[i].ID {
			case "retained":
				d.Issues[i].CycleID = nil
			case "unplanned":
				d.Issues[i].State = state
				if recurring {
					past := now.AddDate(0, 0, -2)
					due := past.Format("2006-01-02")
					d.Issues[i].DueDate, d.Issues[i].Recurrence, d.Issues[i].NextOccurrenceAt = &due, "FREQ=DAILY", &past
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	peer := &server{store: openScaleServerTestStore(t, cfg), uploadPath: t.TempDir()}
	h := newTestHandler(t, peer)
	if err := peer.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !peer.store.BoundedMetadataEnabled() || !f.repository.BoundedMetadataEnabled() {
		t.Fatal("expected two bounded stores")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var occurrence *domain.Issue
	var tickErr error
	w := httptest.NewRecorder()
	assign := func(ctx context.Context) {
		occurrence, tickErr = peer.createRecurringOccurrence(ctx, ws, "unplanned", now)
	}
	if !recurring {
		const path = "/api/issue-records/unplanned/attachments"
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, path, nil)
		r.Header = scaleSmallReadRequest(editor, path).Header
		issueAttachmentRoutesMultipart(t, r, false)
		assign = func(ctx context.Context) { h.ServeHTTP(w, r.WithContext(ctx)) }
	}
	inherit := func(ctx context.Context) int {
		return settingsRepairRequest(ctx, f, f.host.Config.Handler, http.MethodPatch, "/api/teams/planning/settings", `{"inheritCycles":true}`)
	}
	id := "unplanned"
	var code int
	if cfg.Driver == "sqlite" {
		assign(ctx)
		if recurring {
			if tickErr != nil || occurrence == nil {
				t.Fatalf("occurrence not created: %v", tickErr)
			}
			id = occurrence.ID
		} else if w.Code != http.StatusCreated {
			t.Fatal("embed", w.Code)
		}
		issue, err := peer.store.IssueRecord(ctx, ws, id)
		if err != nil || optionalID(issue.CycleID) != "planning-now" {
			t.Fatalf("assigned cycle=%q err=%v", optionalID(issue.CycleID), err)
		}
		if err := f.repository.ReloadWorkspace(ctx, ws); err != nil {
			t.Fatal(err)
		}
		code = inherit(ctx)
	} else {
		code = settingsRepairAfterProbe(t, ctx, assign, inherit)
		if recurring {
			if !errors.Is(tickErr, store.ErrConcurrentWrite) || occurrence != nil {
				t.Fatalf("occurrence refused: %v", tickErr)
			}
		} else if w.Code != http.StatusConflict {
			t.Fatal("embed", w.Code)
		}
	}
	issue, err := f.repository.IssueRecord(ctx, ws, id)
	if code != 200 || err != nil || issue.CycleID != nil {
		t.Fatalf("inherit=%d cycle=%q err=%v", code, optionalID(issue.CycleID), err)
	}
	if cfg.Driver != "sqlite" && (len(issue.Attachments) != 0 || issue.Description != "" || issue.Version != 3 || recurring && issue.Recurrence == "") {
		t.Fatalf("refused write changed source: attachments=%d version=%d", len(issue.Attachments), issue.Version)
	}
}

func settingsRepairAfterProbe(t *testing.T, ctx context.Context, assign func(context.Context), inherit func(context.Context) int) int {
	t.Helper()
	held, proceed, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(proceed) })
	var paused, checked, probe, resumed atomic.Bool
	writer := store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		check := strings.Contains(q, "field='cycles' AND record_key=? FOR SHARE NOWAIT") && len(args) == 2 && args[1] == "planning-now"
		if check {
			checked.Store(true)
		}
		if (check || strings.HasPrefix(q, "INSERT INTO issue_records(")) && paused.CompareAndSwap(false, true) {
			close(held)
			select {
			case <-proceed:
			case <-ctx.Done():
			}
		}
	})
	go func() { defer close(done); assign(writer) }()
	defer func() { release(); <-done }()
	select {
	case <-held:
	case <-done:
		t.Fatal("assignment returned before the issue write")
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// Observers run before execution. Let the assignment finish on the
	// statement following the empty probe, before inheritance commits.
	settings := store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		if probe.Load() && resumed.CompareAndSwap(false, true) {
			release()
			<-done
		}
		if settingsRepairProbe(q) && slices.Contains(args, any("planning-now")) {
			probe.Store(true)
		}
	})
	code := inherit(settings)
	if !resumed.Load() || !checked.Load() {
		t.Errorf("probe followed by assignment=%t NOWAIT=%t", resumed.Load(), checked.Load())
	}
	return code
}

func TestSettingsRepairRollover(t *testing.T) {
	for _, full := range []bool{false, true} {
		for _, remove := range []bool{true, false} {
			t.Run(fmt.Sprintf("full=%t/remove=%t", full, remove), func(t *testing.T) {
				cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
				f := settingsRepairFixture(t, cfg, true, false)
				ws := f.data.Workspace.URLKey
				now := cycleDay(time.Now().UTC())
				if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.rollover", "", nil, func(d *domain.Bootstrap) error {
					parent := d.TeamSettings["planning"].ParentTeamID
					settings := domain.CycleSettings{Enabled: true, AutoCreate: true, AutoMigrate: true, DurationWeeks: 1, CooldownWeeks: 1, UpcomingCount: 1}
					d.CycleSettings[parent], d.CycleSettings["planning"] = settings, settings
					a := domain.Cycle{TeamID: "planning", ID: "planning-now", Status: "current", Number: 1,
						StartsAt: now.AddDate(0, 0, -7), EndsAt: now.AddDate(0, 0, -1), CreatedAt: now, UpdatedAt: now}
					match := a
					match.ID, match.TeamID = "parent-now", parent
					d.Cycles = []domain.Cycle{{ID: "first", TeamID: parent, Status: "completed"}, match, a}
					if remove {
						d.Cycles = append(d.Cycles, domain.Cycle{TeamID: "planning", ID: "planning-next", Status: "upcoming", Number: 2,
							StartsAt: now.AddDate(0, 0, 7), EndsAt: now.AddDate(0, 0, 13), CreatedAt: now, UpdatedAt: now})
					}
					d.Cycles = append(d.Cycles, domain.Cycle{ID: "last", TeamID: parent, Status: "completed"})
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				ticker := &server{store: openScaleServerTestStore(t, cfg)}
				inherit := func() {
					if code := settingsRepairRequest(t.Context(), f, f.host.Config.Handler, http.MethodPatch, "/api/teams/planning/settings", `{"inheritCycles":true}`); code != 200 {
						t.Fatal("inherit", code)
					}
				}
				if remove && cfg.Driver == "sqlite" {
					inherit()
					if err := ticker.store.ReloadWorkspace(t.Context(), ws); err != nil {
						t.Fatal(err)
					}
				}
				var interleaved atomic.Bool
				var transactions, missing atomic.Int64
				ctx := store.WithSQLTransactionCountForTesting(t.Context(), &transactions)
				ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
					lock := settingsRepairCycleBatch(q, args) && slices.Contains(args, any("planning-next"))
					if full && interleaved.Load() && transactions.Load() == missing.Load() && strings.Contains(q, "FROM issue_records ") && strings.Contains(q, "FOR UPDATE") {
						t.Error("missing target attempt reached issue locks")
					}
					if remove && cfg.Driver != "sqlite" && lock && interleaved.CompareAndSwap(false, true) {
						missing.Store(transactions.Load())
						inherit()
					}
				})
				if full {
					settingsRepairFullRollover(t, ctx, ticker, ws, now)
				} else if err := ticker.maintainCycleSchedule(ctx, ws, now); err != nil {
					t.Fatal(err)
				}
				if remove && cfg.Driver != "sqlite" && !interleaved.Load() {
					t.Fatal("rollover did not reach the lock barrier")
				}
				reopened := openScaleServerTestStore(t, cfg)
				data, ok := reopened.BootstrapForContext(workspaceFixtureContext(t.Context()), ws)
				issue, err := reopened.IssueRecord(t.Context(), ws, "retained")
				next := earliestUpcomingCycle(&data, "planning")
				if !ok || err != nil || next == nil || next.ID == "" || next.ID == "planning-next" || optionalID(issue.CycleID) != next.ID || next.Number != 2 {
					t.Fatalf("rollover found=%t issue cycle=%q next=%v err=%v", ok, optionalID(issue.CycleID), next, err)
				}
			})
		}
	}
}

func settingsRepairCycleBatch(q string, args []any) bool {
	return strings.HasPrefix(q, "SELECT record_key FROM workspace_metadata_records ") && strings.Contains(q, "record_key IN (") && strings.HasSuffix(q, " FOR UPDATE") && len(args) > 2 && args[1] == "cycles"
}

func settingsRepairFullRollover(t *testing.T, ctx context.Context, ticker *server, ws string, now time.Time, teams ...string) {
	t.Helper()
	ctx, closeOutputs := beginIndependentMetadataOutputReads(ctx)
	defer closeOutputs()
	ctx = store.ContextWithCycleScheduleMaintenance(ctx, now)
	ctx = store.WithMutationScope(ctx, store.MutationScope{Resolve: func(data domain.Bootstrap) store.MutationScope {
		scope, _ := cycleScheduleScope(data, now)
		scope.AllIssues = true
		return scope
	}})
	if err := ticker.store.MutateWorkspace(ctx, ws, "cycles.automatically_maintained", "cycles", nil, func(data *domain.Bootstrap) error {
		if len(teams) == 0 {
			teams = []string{"planning"}
		}
		for _, team := range teams {
			advanceCycleSchedule(data, team, now)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSettingsRepairRolloverStatements(t *testing.T) {
	for _, inline := range []bool{false, true} {
		t.Run(fmt.Sprintf("inline=%t", inline), func(t *testing.T) {
			// Subtract the appended case to cancel the ordinary issue and
			// activity batches. Both runs persist the same number of rows.
			var deltas []int64
			for _, n := range []int{100, 300} {
				t.Run(fmt.Sprintf("issues=%d", n), func(t *testing.T) {
					added := settingsRepairRolloverSQL(t, n, inline, false)
					existing := settingsRepairRolloverSQL(t, n, inline, true)
					deltas = append(deltas, existing-added)
				})
			}
			if len(deltas) == 2 && deltas[0] != deltas[1] {
				t.Errorf("existing minus appended SQL at 100 and 300 issues = %v", deltas)
			}
		})
	}
}

func settingsRepairRolloverSQL(t *testing.T, n int, inline, existing bool) int64 {
	t.Helper()
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := settingsRepairFixture(t, cfg, true, false)
	ws, now := f.data.Workspace.URLKey, cycleDay(time.Now().UTC())
	var target string
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.rollover", "", nil, func(d *domain.Bootstrap) error {
		d.CycleSettings["planning"] = domain.CycleSettings{Enabled: true, AutoCreate: true, AutoMigrate: true, DurationWeeks: 1, CooldownWeeks: 1, UpcomingCount: 1}
		current := domain.Cycle{TeamID: "planning", ID: "planning-now", Status: "current", Number: 1,
			StartsAt: now.AddDate(0, 0, -7), EndsAt: now.AddDate(0, 0, -1), CreatedAt: now, UpdatedAt: now}
		d.Cycles = []domain.Cycle{current}
		if existing {
			target = appendFutureCycle(d, "planning", &current, now).ID
		}
		if inline {
			past := domain.Cycle{ID: "past", TeamID: d.TeamSettings["planning"].ParentTeamID, Status: "completed"}
			d.Cycles = append(d.Cycles, past, past)
		}
		i := slices.IndexFunc(d.Issues, func(issue domain.Issue) bool { return issue.ID == "retained" })
		if i < 0 {
			return errors.New("missing rollover fixture issue")
		}
		template := d.Issues[i]
		template.CreatedAt, template.UpdatedAt = current.StartsAt, current.StartsAt
		d.Issues = make([]domain.Issue, n)
		for j := range d.Issues {
			issue := template
			issue.ID, issue.Identifier, issue.Number = fmt.Sprintf("move-%04d", j), fmt.Sprintf("PLN-%d", 10000+j), 10000+j
			d.Issues[j] = issue
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	db := &scaleDatabase{config: cfg}
	defer db.sqlDB(t).Close()
	rows := db.query(t, "SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='cycles'", ws)
	split := rows.Next()
	rows.Close()
	if rows.Err() != nil || split == inline {
		t.Fatalf("split cycles=%t, inline requested=%t, err=%v", split, inline, rows.Err())
	}
	ticker := &server{store: f.repository}
	var total, locks, shapes atomic.Int64
	var afterLock atomic.Bool
	ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
		total.Add(1)
		if strings.Contains(q, "field='cycles' AND record_key=?") {
			t.Error("individual query for a covered cycle")
		}
		lock := settingsRepairCycleBatch(q, args)
		if afterLock.Swap(lock) && strings.HasPrefix(q, "SELECT workspace_id,") && strings.Contains(q, "cycles") {
			shapes.Add(1)
		}
		if lock {
			locks.Add(1)
			want := []string{"planning-now"}
			if existing {
				want = append(want, target)
				slices.Sort(want)
			}
			if !slices.EqualFunc(args[2:], want, func(got any, id string) bool { return got == id }) {
				t.Error("unexpected cycle batch")
			}
		}
	})
	settingsRepairFullRollover(t, ctx, ticker, ws, now)
	var wantLocks, wantShapes int64
	if cfg.Driver != "sqlite" {
		wantLocks = 1
		if inline {
			wantShapes = 1
		}
	}
	t.Logf("issues=%d existing=%t SQL=%d target locks=%d inline probes=%d", n, existing, total.Load(), locks.Load(), shapes.Load())
	if total.Load() == 0 || locks.Load() != wantLocks || shapes.Load() != wantShapes {
		t.Errorf("want %d target locks and %d inline probes", wantLocks, wantShapes)
	}
	rows = db.query(t, "SELECT cycle_id,COUNT(*) FROM issue_records WHERE workspace_key=? GROUP BY cycle_id", ws)
	defer rows.Close()
	var id string
	var moved int
	if !rows.Next() || rows.Scan(&id, &moved) != nil || rows.Next() || rows.Err() != nil || moved != n || id == "" || id == "planning-now" || existing && id != target {
		t.Fatalf("moved=%d target=%q err=%v", moved, id, rows.Err())
	}
	return total.Load()
}

func TestSettingsRepairRolloverBatches(t *testing.T) {
	for _, perTeam := range []int{1, 65} {
		t.Run(fmt.Sprintf("perTeam=%d", perTeam), func(t *testing.T) {
			cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
			f := settingsRepairFixture(t, cfg, true, false)
			ws, now := f.data.Workspace.URLKey, cycleDay(time.Now().UTC())
			var teams, want []string
			if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.rollover", "", nil, func(d *domain.Bootstrap) error {
				d.Cycles, d.Issues, teams, want = nil, nil, nil, nil
				// Reverse team order. Source and destination pairs span two 200-key batches.
				for i := 4; i >= 0; i-- {
					id := fmt.Sprintf("R%d", i)
					team := domain.Team{ID: id, Key: id, Name: id}
					teams = append(teams, id)
					d.Teams = append(d.Teams, team)
					d.TeamSettings[id] = teamCascadeSettings(id, "")
					d.CycleSettings[id] = domain.CycleSettings{Enabled: true, AutoCreate: true, AutoMigrate: true, DurationWeeks: 1, CooldownWeeks: 1, UpcomingCount: 1}
					state := domain.WorkflowState{ID: id + "-open", TeamID: id, Type: "unstarted", Default: true}
					d.States = append(d.States, state)
					for j := range 51 {
						status := "upcoming"
						if j == 0 {
							status = "current"
						}
						key := fmt.Sprintf("%s-%02d", id, j)
						start := now.AddDate(0, 0, 14*j-7)
						d.Cycles = append(d.Cycles, domain.Cycle{ID: key, TeamID: id, Number: j + 1, Status: status, StartsAt: start, EndsAt: start.AddDate(0, 0, 6), CreatedAt: now, UpdatedAt: now})
						want = append(want, key)
					}
					from := id + "-00"
					for j := range perTeam {
						key := fmt.Sprintf("%s-%d", id, j+1)
						d.Issues = append(d.Issues, domain.Issue{ID: key, Identifier: key, Number: 1 + len(d.Issues), Version: 1, Title: key, Team: team, State: state, CycleID: &from, Creator: d.Viewer, CreatedAt: now.AddDate(0, 0, -10), UpdatedAt: now})
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			slices.Sort(want)
			var got []string
			var batches, issueLocks int
			ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
				if strings.Contains(q, "field='cycles' AND record_key=?") {
					t.Error("unexpected individual cycle query")
				}
				if settingsRepairCycleBatch(q, args) {
					if issueLocks != 0 || !strings.Contains(q, "ORDER BY record_key") || len(args)-2 > 200 {
						t.Error("late, unordered or oversized cycle batch")
					}
					batches++
					for _, id := range args[2:] {
						got = append(got, id.(string))
					}
				}
				if strings.Contains(q, "FROM issue_records ") && strings.Contains(q, "FOR UPDATE") {
					if !slices.Equal(got, want) {
						t.Errorf("issue lock after %d of %d sorted cycles", len(got), len(want))
					}
					issueLocks++
				}
			})
			settingsRepairFullRollover(t, ctx, &server{store: f.repository}, ws, now, teams...)
			if cfg.Driver != "sqlite" && (batches != 2 || issueLocks == 0 || !slices.Equal(got, want)) {
				t.Fatalf("batches=%d cycles=%d issue locks=%d", batches, len(got), issueLocks)
			}
			db := &scaleDatabase{config: cfg}
			defer db.sqlDB(t).Close()
			rows := db.query(t, "SELECT team_id,cycle_id,COUNT(*) FROM issue_records WHERE workspace_key=? GROUP BY team_id,cycle_id ORDER BY team_id", ws)
			defer rows.Close()
			slices.Sort(teams)
			for _, team := range teams {
				var id, cycle string
				var count int
				if !rows.Next() || rows.Scan(&id, &cycle, &count) != nil || team != id || cycle != team+"-01" || count != perTeam {
					t.Fatalf("team=%s cycle=%s issues=%d err=%v", id, cycle, count, rows.Err())
				}
			}
			if rows.Next() || rows.Err() != nil {
				t.Fatal("unexpected rollover rows", rows.Err())
			}
		})
	}
}
