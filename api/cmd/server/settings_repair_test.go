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
	for _, order := range []string{"edit-first", "settings-first"} {
		t.Run(order, func(t *testing.T) {
			cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
			f := settingsRepairFixture(t, cfg, true, false)
			editor := f
			editor.admin, _ = resourceAccessScaleJoin(t, f, "Planner", fmt.Sprintf("planner-%d@example.test", time.Now().UnixNano()), "member", "planning")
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
