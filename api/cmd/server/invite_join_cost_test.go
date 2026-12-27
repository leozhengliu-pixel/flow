package main

// Opt in by exact name or a named dialect selection.
import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http/httptest"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
	"flow/api/internal/telemetry"
)

func inviteCostFixture(t *testing.T) (context.Context, scalePlatformFixture, *telemetry.Recorder) {
	t.Helper()
	config := platformDatabaseFixtureScaleDatabaseConfig(t)
	run := flag.Lookup("test.run").Value.String()
	group := strings.TrimSuffix(strings.TrimPrefix(run, "^("), ")$")
	selected := config.Driver != "sqlite" && run == "^("+group+")$" && slices.Contains(strings.Split(group, "|"), t.Name())
	if run != "^"+t.Name()+"$" && !selected {
		t.Skip("opt in by exact name or a named dialect selection")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 260*time.Second)
	t.Cleanup(cancel)
	limit := debug.SetMemoryLimit(-1)
	debug.SetMemoryLimit(min(limit, 2<<30))
	t.Cleanup(func() { debug.SetMemoryLimit(limit) })
	f := resourceAccessScaleFixture(t, openScaleServerTestStore(t, config))
	f.repository.SeedAgentBudgetMembersForTesting(t, f.data.Workspace.URLKey, f.data.Workspace.ID, 300)
	rec, err := telemetry.New(telemetry.Options{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	t.Cleanup(func() { rec.Close(context.Background()) })
	return ctx, f, rec
}

func seedInviteCost(t *testing.T, ctx context.Context, f scalePlatformFixture, size, comments int, link string) {
	t.Helper()
	key, now := f.data.Workspace.URLKey, time.Now().UTC()
	members, err := f.repository.ListMembers(ctx, f.data.Workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	err = f.repository.MutateWorkspace(workspaceFixtureContext(ctx), key, "test.invite_cost", "", nil, func(d *domain.Bootstrap) error {
		// Restore the same baseline directory before each size so all five
		// sessions join as new members in both measurements.
		d.Members, d.Users = slices.Clone(members), nil
		for _, m := range members {
			d.Users = append(d.Users, m.User)
		}
		if size == 300 {
			d.Comments = map[string][]domain.Comment{}
		}
		d.WorkspaceSettings.InviteLinksEnabled = true
		d.WorkspaceInviteLink = &domain.WorkspaceInviteLink{Token: link, Enabled: true, CreatedBy: d.Viewer.ID, CreatedAt: now}
		for i := len(d.Issues); i < size; i++ {
			id := fmt.Sprintf("cost-%d", i)
			d.Issues = append(d.Issues, domain.Issue{ID: id, Number: 10000 + i, Identifier: fmt.Sprintf("%s-%d", d.Teams[0].Key, 10000+i), Team: d.Teams[0], State: d.States[0], Title: id, Creator: d.Viewer, CreatedAt: now, UpdatedAt: now})
			for j := range comments {
				d.Comments[id] = append(d.Comments[id], domain.Comment{ID: fmt.Sprintf("comment-%d-%s", j, id), Body: id, User: d.Viewer, CreatedAt: now})
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	data, ok := f.repository.BootstrapForContext(ctx, key)
	if !ok || len(data.Issues) != size || len(data.Comments) != size || slices.ContainsFunc(data.Issues, func(issue domain.Issue) bool { return len(data.Comments[issue.ID]) != comments }) {
		t.Fatal("unexpected issue or comment fixture")
	}
}

func inviteCostSummary(t *testing.T, name string, durations ...[]time.Duration) {
	t.Helper()
	line := name + " p50/p95/max"
	for _, d := range durations {
		slices.Sort(d)
		line += fmt.Sprintf(" %s/%s/%s", d[len(d)/2], d[(95*len(d)-1)/100], d[len(d)-1])
	}
	t.Log(line)
}

// Locking SQL includes the driver round trip. Paired excess also sees waits before SQL.
func inviteCostPatch(t *testing.T, ctx context.Context, f scalePlatformFixture, rec *telemetry.Recorder, path string, priority int, signal func()) (time.Duration, time.Duration, time.Duration) {
	r := httptest.NewRequest("PATCH", path, strings.NewReader(fmt.Sprintf(`{"priority":%d}`, priority)))
	r.Header = scaleSmallReadRequest(f, path).Header
	r.Header.Set("Content-Type", "application/json")
	c, a := store.WithInteractiveWrite(ctx, time.Time{}, f.repository)
	c = rec.BeginRequest(c, path, r.Method)
	stages := reflect.ValueOf(telemetry.Begin(c, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
	elapsed := func(s telemetry.Stage) time.Duration {
		return time.Duration(stages.Index(int(s)).FieldByName("total").Int())
	}
	var lockSQL, previous time.Duration
	locking := false
	c = store.WithSQLStatementObserver(c, func(q string) {
		total := elapsed(telemetry.SQL)
		if locking {
			lockSQL += total - previous
		}
		previous, locking = total, strings.Contains(q, "FOR UPDATE") || strings.Contains(q, "FOR SHARE")
	})
	w, start := httptest.NewRecorder(), time.Now()
	signal()
	f.host.Config.Handler.ServeHTTP(w, r.WithContext(c))
	wall := time.Since(start)
	rec.EndRequest(c, w.Code, false, 0)
	var saved struct {
		ID       string
		Priority float64
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &saved) != nil || saved.ID == "" || !strings.HasSuffix(path, "/"+saved.ID) || saved.Priority != float64(priority) {
		t.Errorf("PATCH %s HTTP %d", path, w.Code)
	}
	wait, _ := a.LockWait()
	return wall, wait, elapsed(telemetry.ColdSlotWait) + lockSQL
}

func TestInviteJoinCost(t *testing.T) {
	ctx, f, rec := inviteCostFixture(t)
	ws, link := f.data.Workspace, idgen.New("link_")
	const path = "/api/invite-links/join"
	// The owner changes the same issue first alone, then during the join.
	edit := func(priority int, signal func()) (time.Duration, time.Duration) {
		wall, workspace, queue := inviteCostPatch(t, ctx, f, rec, "/api/issue-records/cost-1", priority, signal)
		return wall, workspace + queue
	}
	var people [5]scalePlatformFixture
	var users [5]domain.User
	for i := range people {
		people[i] = f
		people[i].admin, users[i] = platformDatabaseFixtureScaleRegisteredClient(t, f.resources, f.host.URL, "Joiner", idgen.New("join-")+"@example.test")
	}
	var small time.Duration
	for _, n := range []int{300, 5000} {
		seedInviteCost(t, ctx, f, n, 2, link)
		var walls, holds, waits, excess, waitDelta []time.Duration
		var statements []int
		var expected [4]int
		for i, who := range people {
			user := users[i]
			r := inviteJoinRequest(ctx, who, link)
			alone, baseWait := edit(1, func() {})
			var during, wait time.Duration
			var group sync.WaitGroup
			var rows [4]int
			var acquired, committed time.Time
			var mu sync.Mutex
			count, events := 0, 0
			restore := func() {}
			c := rec.BeginRequest(ctx, path, r.Method)
			stages := reflect.ValueOf(telemetry.Begin(c, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
			elapsed := func(s telemetry.Stage) time.Duration {
				return time.Duration(stages.Index(int(s)).FieldByName("total").Int())
			}
			byGroup := map[string]time.Duration{}
			var previous time.Duration
			groupName := "other"
			// The statement observer runs just before BeginSQL.
			finishSQL := func() {
				total := elapsed(telemetry.SQL)
				byGroup[groupName] += total - previous
				previous = total
			}
			observe := func(q string, args []any) {
				mu.Lock()
				defer mu.Unlock()
				count++
				finishSQL()
				groupName = "other"
				for _, table := range []string{"issue_records", "issue_scope_counts", "workspace_content_records", "workspace_metadata_records", "workspace_states", "domain_events", "record_journal", "workspace_memberships", "auth_sessions"} {
					if strings.Contains(q, table) {
						groupName = table
						break
					}
				}
				event := strings.HasPrefix(q, "INSERT INTO domain_events") && slices.Contains(args, any("workspace_invite_link.joined"))
				if event {
					events++
					restore = f.repository.SetObservedCommitAnswerForTesting(sync.OnceValue(func() error { committed = time.Now(); return nil }))
				}
				// Distinct rows covered by the collection scans in record_base.go.
				if slices.Contains(args, any(ws.URLKey)) {
					switch {
					case strings.Contains(q, "LEFT JOIN issue_records i ON i.workspace_key=?"):
						rows[0] = n
					case strings.HasPrefix(q, "SELECT resource_id,id,data FROM workspace_content_records WHERE workspace_key=? AND kind=? ORDER BY") && slices.Contains(args, any("comment")):
						rows[1] = 2 * n
					case strings.HasPrefix(q, "SELECT id FROM issue_records ") && strings.Contains(q, "WHERE workspace_key=? ORDER BY") && strings.HasSuffix(q, "FOR UPDATE"):
						rows[2] = n
					case strings.HasPrefix(q, "SELECT id FROM workspace_content_records WHERE workspace_key=? AND kind IN (") && slices.Contains(args, any("comment")) && strings.HasSuffix(q, "FOR UPDATE"):
						rows[3] = 2 * n
					}
				}
				// The sequence query immediately follows draining the issue lock scan.
				if acquired.IsZero() && (rows[2] > 0 && strings.HasPrefix(q, "SELECT last_number FROM issue_number_sequences") || event) {
					acquired = time.Now()
					started := make(chan struct{})
					group.Go(func() { during, wait = edit(2, func() { close(started) }) })
					<-started
				}
			}
			w, start := httptest.NewRecorder(), time.Now()
			f.host.Config.Handler.ServeHTTP(w, r.WithContext(store.WithSQLStatementArgsObserverForTesting(c, observe)))
			wall := time.Since(start)
			finishSQL()
			rec.EndRequest(c, w.Code, false, 0)
			t.Logf("n=%d join #%d driver SQL=%v writeLockWait=%s coldWait=%s wallLessDriverSQL=%s", n, i+1, byGroup, elapsed(telemetry.WriteLockWait), elapsed(telemetry.ColdSlotWait), wall-previous)
			group.Wait()
			restore()
			var result domain.WorkspaceMembership
			valid := w.Code == 200 && json.Unmarshal(w.Body.Bytes(), &result) == nil && result.Workspace.ID == ws.ID && result.Role == "member" && result.IssueCount == n
			if !valid || events != 1 || rows != expected || acquired.IsZero() || !committed.After(acquired) || committed.Sub(start) > wall {
				t.Fatalf("n=%d join #%d HTTP=%d events=%d rows=%v edit=%s commit=%t", n, i+1, w.Code, events, rows, during, !committed.IsZero())
			}
			hold := committed.Sub(acquired)
			if rows[2] == 0 {
				hold = 0
			}
			walls, holds, statements = append(walls, wall), append(holds, hold), append(statements, count)
			waits, excess = append(waits, wait), append(excess, during-alone)
			waitDelta = append(waitDelta, wait-baseWait)
			t.Logf("n=%d join #%d total=%s statements=%d read/locked[issues comments]=%v issueLockHold=%s edit=%s editWaitInclLockSQL=%s alone=%s aloneWaitInclLockSQL=%s excess=%s", n, i+1, wall, count, rows, hold, during, wait, alone, baseWait, during-alone)
			// The complete directory exceeds MetadataRecordBatchMaxKeys. Verify outside the timer.
			saved, ok, err := f.repository.WorkspaceMetadataFieldsContext(workspaceFixtureContext(ctx), ws.URLKey, "users", "members")
			if err != nil || !ok {
				t.Fatalf("join verification read ok=%t err=%v", ok, err)
			}
			joined := func(u domain.User) bool { return u.ID == user.ID }
			idx := slices.IndexFunc(saved.Users, joined)
			if idx < 0 || slices.ContainsFunc(saved.Users[idx+1:], joined) || !slices.ContainsFunc(saved.Members, func(m domain.WorkspaceMember) bool {
				return m.User.ID == user.ID && m.Status == "active" && m.Role == result.Role
			}) {
				t.Fatalf("join #%d expected one user and active member in %d users and %d members", i+1, len(saved.Users), len(saved.Members))
			}
		}
		slices.Sort(statements)
		inviteCostSummary(t, fmt.Sprintf("join n=%d read/locked[issues comments]=%v statements p50/p95=%d/%d total/issueLockHold/editWaitInclLockSQL/excess/waitDelta", n, expected, statements[2], statements[4]), walls, holds, waits, excess, waitDelta)
		if n == 300 {
			small = walls[2]
		} else if walls[2] > max(small+5*time.Millisecond, small*6/5) {
			t.Errorf("median join grew from %s to %s", small, walls[2])
		}
		if waitDelta[2] > 10*time.Millisecond {
			t.Errorf("n=%d median additional edit wait %s", n, waitDelta[2])
		}
	}
}
