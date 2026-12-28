package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

func TestDirectoryGroupsCost(t *testing.T) { directoryCosts(t, true, nil) }
func TestDocumentTrashCost(t *testing.T)   { directoryCosts(t, false, nil) }

type directoryCounts struct {
	statements, rows map[string]int
}

func directoryGroupRequest(t *testing.T, f scalePlatformFixture) func(string) *http.Request {
	t.Helper()
	ws := f.data.Workspace
	token, err := f.repository.CreateSCIMToken(t.Context(), ws.ID, "Directory list")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.repository.RevokeSCIMToken(context.Background(), ws.ID, token.ID); err != nil {
			t.Error(err)
		}
	})
	return func(query string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/scim/v2/"+ws.URLKey+"/Groups?"+query, nil)
		r.Header.Set("Authorization", "Bearer "+token.Secret)
		return r
	}
}

func directoryTeams(d *domain.Bootstrap, n int) {
	d.WorkspaceSettings.SCIMEnabled = true
	d.Teams = d.Teams[:1]
	for i := 1; i < n; i++ {
		id := fmt.Sprintf("directory-%03d", i)
		d.Teams = append(d.Teams, domain.Team{ID: id, Name: id, Key: fmt.Sprintf("K%03d", i)})
	}
}

func directoryCosts(t *testing.T, groups bool, check func(*testing.T, int, directoryCounts)) {
	useProductionAggregateLookups(t)
	issues, projects, runs, large := 10, 2, 0, 799
	if groups {
		large = 500
	}
	if check == nil && flag.Lookup("test.run").Value.String() == "^"+t.Name()+"$" {
		issues, projects, runs = 20_000, 2_500, 7
	}
	rec, err := telemetry.New(telemetry.Options{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	t.Cleanup(func() { rec.Close(context.Background()) })
	for _, n := range []int{5, large} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			f := seedReferenceRows(t, issues, projects, 800, referenceSeedOptions{seedWorkspace: func(d *domain.Bootstrap, viewer domain.User, ids []string) {
				if groups {
					directoryTeams(d, n)
					return
				}
				subscribers := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == viewer.ID })[:n]
				at := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
				for i := 0; i <= runs; i++ {
					id := fmt.Sprintf("directory-doc-%d", i)
					d.Documents = append(d.Documents, domain.Document{ID: id, SlugID: id, Title: id, Creator: viewer, Version: 1, CreatedAt: at, UpdatedAt: at, SubscriberIDs: subscribers, TeamIDs: []string{d.Teams[0].ID}})
				}
			}})
			t.Logf("%s issues=%d projects=%d members=%d size=%d", f.db.driver, issues, projects, len(f.people), n)
			var request func(string) *http.Request
			if groups {
				ws := f.data.Workspace.ID
				g, err := f.repository.CreateSCIMGroup(t.Context(), ws, "unresolved", "Directory group", "")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := f.repository.DeleteSCIMGroup(context.Background(), ws, g.ID); err != nil {
						t.Error(err)
					}
				})
				request = directoryGroupRequest(t, f.scalePlatformFixture)
			}
			var walls, locks, sqlLocks []time.Duration
			for i := 0; i <= runs; i++ {
				var r *http.Request
				if groups {
					r = request("startIndex=1&count=50")
				} else {
					r = f.request(t, http.MethodDelete, fmt.Sprintf("/api/documents/directory-doc-%d", i), nil)
				}
				w, c, wall, held, sqlHeld := directoryMeasure(t, rec, f, r, i == 0)
				if groups {
					var list struct {
						TotalResults int
						Resources    []json.RawMessage
					}
					if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &list) != nil || list.TotalResults != n+1 || len(list.Resources) != min(n+1, 50) {
						t.Fatalf("group list HTTP %d total=%d returned=%d", w.Code, list.TotalResults, len(list.Resources))
					}
				} else if w.Code != 204 {
					t.Fatalf("delete HTTP %d", w.Code)
				}
				if i == 0 {
					if groups {
						if c.rows["keys"] != n || c.rows["bodies"] != n || c.rows["headers"] == 0 {
							t.Errorf("unexpected team rows %v", c.rows)
						}
					} else if c.rows["recipients"] != n {
						t.Errorf("unexpected subscriber rows %v", c.rows)
					}
					if check != nil {
						check(t, n, c)
					}
					continue
				}
				walls = append(walls, wall)
				locks = append(locks, held)
				sqlLocks = append(sqlLocks, sqlHeld)
			}
			if runs > 0 {
				slices.Sort(walls)
				slices.Sort(locks)
				slices.Sort(sqlLocks)
				t.Logf("size=%d n=%d request p50=%s workspace lock held p50=%s instrumented SQL locks held p50=%s", n, runs, walls[runs/2], locks[runs/2], sqlLocks[runs/2])
			}
		})
	}
}

func directorySQLGroup(q string, args []any) string {
	switch {
	case strings.Contains(q, "FROM workspace_metadata_records") && strings.Contains(q, "field='teams'"):
		switch {
		case strings.HasPrefix(q, "SELECT MAX("):
			return "maxKey"
		case strings.Contains(q, "COALESCE("):
			return "keys"
		case strings.Contains(q, "THEN data END"):
			return "bodies"
		case strings.Contains(q, "collection_order"):
			return "headers"
		}
	case strings.HasPrefix(q, "SELECT SUBSTR(") && strings.Contains(q, "FROM workspace_metadata_records") && len(args) == 5 && args[3] == "teams":
		return "bodies"
	case strings.Contains(q, "FROM workspace_memberships m JOIN auth_users u") && strings.Contains(q, "LEFT JOIN team_memberships"):
		var pcs [48]uintptr
		frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
		for {
			frame, more := frames.Next()
			if strings.HasSuffix(frame.Function, ".documentTrashRecipients") {
				return "recipients"
			}
			if !more {
				break
			}
		}
	}
	return "other"
}

func directoryMeasure(t *testing.T, rec *telemetry.Recorder, f referenceFixture, r *http.Request, observe bool) (*httptest.ResponseRecorder, directoryCounts, time.Duration, time.Duration, time.Duration) {
	t.Helper()
	ctx := rec.BeginRequest(t.Context(), r.URL.Path, r.Method)
	stages := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
	elapsed := func(stage telemetry.Stage) time.Duration {
		return time.Duration(stages.Index(int(stage)).FieldByName("total").Int())
	}
	ctx, _ = store.StartMutationTrace(ctx, time.Now())
	trace := reflect.ValueOf(ctx).Elem().FieldByName("val").Elem().Elem()
	c := directoryCounts{map[string]int{}, map[string]int{}}
	type read struct {
		group, q string
		args     []any
	}
	var reads []read
	var mu sync.Mutex
	group := "other"
	driver := map[string]time.Duration{}
	var last time.Duration
	split := func() { next := elapsed(telemetry.SQL); driver[group] += next - last; last = next }
	if observe {
		ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			mu.Lock()
			defer mu.Unlock()
			split()
			group = directorySQLGroup(q, args)
			c.statements[group]++
			if group != "other" {
				reads = append(reads, read{group, q, slices.Clone(args)})
			}
		})
	}
	w := httptest.NewRecorder()
	start := time.Now()
	f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
	wall := time.Since(start)
	rec.EndRequest(ctx, w.Code, false, 0)
	if observe {
		mu.Lock()
		defer mu.Unlock()
		split()
		// Count the actual result rows outside the request. Neither request
		// changes team records, user accounts or membership rows.
		for _, call := range reads {
			rows, err := f.db.Query(call.q, call.args...)
			if err != nil {
				t.Fatal(call.group, err)
			}
			for rows.Next() {
				c.rows[call.group]++
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
		}
		wait := elapsed(telemetry.WriteLockWait) + elapsed(telemetry.WriteWorkWait) + elapsed(telemetry.ColdSlotWait) + elapsed(telemetry.MetadataReadQueue)
		t.Logf("statements=%v rows=%v driverSQL=%v admissionWait=%s serverLessSQLAndWait=%s observedWall=%s", c.statements, c.rows, driver, wait, wall-last-wait, wall)
	}
	return w, c, wall, time.Duration(trace.FieldByName("lockHeld").Int()), elapsed(telemetry.SQLWriteLockHold)
}
