package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestInheritedCyclesIssueReads(t *testing.T) {
	useProductionAggregateLookups(t)
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, cfg))
	ws := f.data.Workspace.URLKey
	cases := []string{"empty", "unlinked", "linked", "retained"}
	now := time.Now().UTC()
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "test.cycle_settings", "", nil, func(d *domain.Bootstrap) error {
		parent := d.Teams[0].ID
		if d.CycleSettings == nil {
			d.CycleSettings = map[string]domain.CycleSettings{}
		}
		d.CycleSettings[parent] = domain.CycleSettings{DurationWeeks: 2}
		for i, id := range cases {
			child := domain.Team{ID: id, Key: fmt.Sprintf("PL%d", i), Name: id}
			d.Teams = append(d.Teams, child)
			d.TeamSettings[id] = teamCascadeSettings(id, parent)
			d.CycleSettings[id] = domain.CycleSettings{Enabled: true, DurationWeeks: 1}
			issue := domain.Issue{ID: "issue-" + id, Identifier: fmt.Sprintf("%s-%d", child.Key, 900+i), Number: 900 + i, Title: id, Team: child, State: d.States[0], Creator: f.data.Viewer, CreatedAt: now, UpdatedAt: now, Version: 3}
			if id != "empty" {
				cycle := domain.Cycle{ID: "future-" + id, Number: 2, TeamID: id, Status: "upcoming", StartsAt: now.AddDate(0, 0, 7), EndsAt: now.AddDate(0, 0, 14), CreatedAt: now, UpdatedAt: now}
				d.Cycles = append(d.Cycles, cycle)
				if id == "linked" {
					issue.CycleID = &cycle.ID
				}
				if id == "retained" {
					current := domain.Cycle{ID: "active-" + id, Number: 1, TeamID: id, Status: "current", StartsAt: now.AddDate(0, 0, -1), EndsAt: cycle.StartsAt, CreatedAt: now, UpdatedAt: now}
					d.Cycles = append(d.Cycles, current)
					issue.CycleID = &current.ID
				}
			}
			d.Issues = append(d.Issues, issue)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, id := range cases {
		t.Run(id, func(t *testing.T) {
			path := "/api/teams/" + id + "/settings"
			patch := func(body string, inherit bool) {
				var issueReads, probes, locks, seq atomic.Int32
				ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
					if strings.Contains(q, "issue_number_sequences") {
						seq.Add(1)
					}
					if !strings.Contains(q, "FROM issue_records ") {
						return
					}
					if strings.Contains(q, "FOR UPDATE") || strings.Contains(q, "FOR SHARE") {
						locks.Add(1)
					}
					if strings.Contains(q, "cycle_id") && (strings.Contains(q, "LIMIT 1") || strings.Contains(q, "EXISTS")) {
						probes.Add(1)
					} else {
						issueReads.Add(1)
					}
				})
				r := httptest.NewRequestWithContext(ctx, http.MethodPatch, path, strings.NewReader(body))
				r.Header = scaleSmallReadRequest(f, path).Header
				r.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				f.host.Config.Handler.ServeHTTP(w, r)
				var got domain.TeamSettings
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.TeamID != id || got.InheritCycles != inherit {
					t.Fatalf("settings status=%d team=%q inherit=%t", w.Code, got.TeamID, got.InheritCycles)
				}
				if probes.Load() > 1 || (!inherit || id == "empty") && probes.Load() != 0 {
					t.Errorf("cycle probes=%d", probes.Load())
				}
				if (!inherit || id != "linked") && (issueReads.Load() != 0 || locks.Load() != 0 || seq.Load() != 0) {
					t.Errorf("issue reads=%d locks=%d sequence=%d", issueReads.Load(), locks.Load(), seq.Load())
				}
			}
			patch(`{"description":"Planning"}`, false)
			patch(`{"inheritCycles":true}`, true)
			issue, err := f.repository.IssueRecord(t.Context(), ws, "issue-"+id)
			wantVersion := int64(3)
			if id == "linked" {
				wantVersion++
			}
			wantCycle, gotCycle := "", ""
			if id == "retained" {
				wantCycle = "active-" + id
			}
			if issue.CycleID != nil {
				gotCycle = *issue.CycleID
			}
			if err != nil || issue.Version != wantVersion || gotCycle != wantCycle || issue.CycleID != nil && wantCycle == "" {
				t.Fatalf("issue version=%d cycle=%q err=%v, want %d %q", issue.Version, gotCycle, err, wantVersion, wantCycle)
			}
		})
	}
	data, ok := f.repository.BootstrapForContext(workspaceFixtureContext(t.Context()), ws)
	if !ok {
		t.Fatal("missing workspace")
	}
	found := false
	for _, cycle := range data.Cycles {
		found = found || cycle.ID == "active-retained"
		if strings.HasPrefix(cycle.ID, "future-") || cycle.ID == "active-retained" && cycle.Status != "completed" {
			t.Errorf("unexpected cycle %s (%s)", cycle.ID, cycle.Status)
		}
	}
	if !found {
		t.Fatal("missing completed cycle")
	}
}
