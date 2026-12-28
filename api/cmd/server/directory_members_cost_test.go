package main

import (
	"bytes"
	"context"
	"encoding/json"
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

type directoryFixture struct {
	referenceFixture
	token store.SCIMToken
	teams []string
	rec   *telemetry.Recorder
}

func seedDirectory(t *testing.T, issues, projects, people int) directoryFixture {
	t.Helper()
	useProductionAggregateLookups(t)
	var f directoryFixture
	f.referenceFixture = seedReferenceRows(t, issues, projects, people, referenceSeedOptions{seedWorkspace: func(d *domain.Bootstrap, _ domain.User, _ []string) {
		d.WorkspaceSettings.SCIMEnabled = true
		if d.TeamSettings == nil {
			d.TeamSettings = map[string]domain.TeamSettings{}
		}
		for i := range 101 {
			id := fmt.Sprintf("join-%03d", i)
			d.Teams = append(d.Teams, domain.Team{ID: id, Name: id, Key: fmt.Sprintf("J%03d", i)})
			if i > 0 {
				d.TeamSettings[id] = domain.TeamSettings{TeamID: id, ParentTeamID: "join-000"}
				f.teams = append(f.teams, id)
			}
		}
	}})
	f.service.agent.Enabled = true
	ws := f.data.Workspace
	slices.Sort(f.people)
	if _, err := f.db.Exec("INSERT INTO auth_identities(id,user_id,provider,issuer,subject,identity_key,username,claims_json,created_at,last_login_at) SELECT user_id,user_id,'scim',workspace_id,user_id,user_id,user_id,'{}',joined_at,joined_at FROM workspace_memberships WHERE workspace_id=?", ws.ID); err != nil {
		t.Fatal(err)
	}
	var err error
	f.token, err = f.repository.CreateSCIMToken(t.Context(), ws.ID, "Directory test")
	if err != nil {
		t.Fatal(err)
	}
	f.rec, err = telemetry.New(telemetry.Options{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	f.rec.Start()
	t.Cleanup(func() { f.rec.Close(context.Background()) })
	return f
}

func (f directoryFixture) group(t *testing.T, n int) (store.SCIMGroup, []string, []string) {
	t.Helper()
	var before, after []string
	for i, id := range f.people[:n] {
		if i%2 == 0 {
			after = append(after, id)
		} else {
			before = append(before, id)
		}
	}
	ctx, ws := t.Context(), f.data.Workspace
	g, _, err := f.repository.CreateSCIMGroupWithMembers(ctx, ws.ID, "", fmt.Sprintf("Directory %d", n), "", before)
	if err != nil || len(g.Members) != len(before) {
		t.Fatalf("seed group: %v", err)
	}
	if f.db.driver == "postgres" {
		if _, err := f.db.Exec("ANALYZE auth_identities, scim_groups, scim_group_memberships, team_memberships, workspace_invitations, application_installations"); err != nil {
			t.Fatal(err)
		}
	}
	return g, before, after
}

func (f directoryFixture) put(t *testing.T, g store.SCIMGroup, ids []string) *http.Request {
	payload := scimGroupPayload{DisplayName: g.DisplayName, Members: []scimMemberValue{}}
	for _, id := range ids {
		payload.Members = append(payload.Members, scimMemberValue{Value: id})
	}
	r := httptest.NewRequest("PUT", "/scim/v2/"+f.data.Workspace.URLKey+"/Groups/"+g.ID, bytes.NewReader(mustJSON(t, payload)))
	r.Header.Set("Authorization", "Bearer "+f.token.Secret)
	r.Header.Set("Content-Type", "application/scim+json")
	return r
}

type directoryWriteCounts struct {
	statements, rows map[string]int
	wall, held       time.Duration
}

// Start the hold interval at the next statement after the group, membership
// or installer lock returned. On SQLite the transaction already owns the writer.
func (f directoryFixture) measureWrite(t *testing.T, r *http.Request) (*httptest.ResponseRecorder, directoryWriteCounts) {
	t.Helper()
	c := directoryWriteCounts{statements: map[string]int{}, rows: map[string]int{}}
	ctx := f.rec.BeginRequest(t.Context(), r.URL.Path, r.Method)
	stages := reflect.ValueOf(telemetry.Begin(ctx, telemetry.SQL)).FieldByName("request").Elem().FieldByName("stages")
	elapsed := func(s telemetry.Stage) time.Duration {
		return time.Duration(stages.Index(int(s)).FieldByName("total").Int())
	}
	var mu sync.Mutex
	var tx atomic.Int64
	var acquired time.Time
	var last time.Duration
	driver := map[string]time.Duration{}
	group := "other"
	split := func() { total := elapsed(telemetry.SQL); driver[group] += total - last; last = total }
	ctx = store.WithSQLTransactionCountForTesting(ctx, &tx)
	ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		mu.Lock()
		defer mu.Unlock()
		split()
		group = "other"
		switch {
		case strings.HasPrefix(q, "SELECT user_id FROM scim_group_memberships WHERE workspace_id=? AND group_id=? ORDER BY user_id"),
			strings.HasPrefix(q, "SELECT email FROM auth_users WHERE id=? AND active=1 AND deleted_at IS NULL"):
			acquired = time.Now()
		case strings.HasPrefix(q, "INSERT INTO scim_group_memberships"):
			group = "add"
			c.rows[group] += len(args) - 3
		case strings.HasPrefix(q, "DELETE FROM scim_group_memberships"):
			group = "remove"
			c.rows[group] += len(args) - 2
		case strings.HasPrefix(q, "SELECT role FROM team_memberships WHERE workspace_id=? AND team_id=? AND user_id=?"):
			group = "parent"
			// Each invitation starts without the parent. Later probes hit it.
			if c.statements[group] > 0 {
				c.rows[group]++
			}
		case strings.HasPrefix(q, "INSERT INTO team_memberships("):
			group = "join"
			c.rows[group]++
		case strings.Contains(q, " FROM workspace_metadata_records WHERE workspace_key=? AND field='teams' AND record_key") && strings.HasPrefix(q, "SELECT ") && r.URL.Path == "/api/application-installations":
			if acquired.IsZero() {
				acquired = time.Now()
			}
			group = "team"
			c.rows[group] += len(args) - 1
		case strings.Contains(q, " FOR UPDATE") || strings.Contains(q, " FOR SHARE"):
			group = "locking"
		}
		c.statements[group]++
	})
	restore := f.repository.SetObservedCommitAnswerForTesting(func() error {
		mu.Lock()
		defer mu.Unlock()
		if !acquired.IsZero() && c.held == 0 {
			c.held = time.Since(acquired)
		}
		return nil
	})
	defer restore()
	w, start := httptest.NewRecorder(), time.Now()
	f.host.Config.Handler.ServeHTTP(w, r.WithContext(ctx))
	mu.Lock()
	defer mu.Unlock()
	c.wall = time.Since(start)
	split()
	f.rec.EndRequest(ctx, w.Code, false, 0)
	wait := elapsed(telemetry.WriteLockWait) + elapsed(telemetry.WriteWorkWait) + elapsed(telemetry.ColdSlotWait) + elapsed(telemetry.MetadataReadQueue)
	t.Logf("%s tx=%d statements=%v rows=%v driverSQL=%v admissionWait=%v serverLessSQLAndWait=%v wall=%v heldToCommit=%v", r.URL.Path, tx.Load(), c.statements, c.rows, driver, wait, c.wall-last-wait, c.wall, c.held)
	if w.Code != 200 || c.held <= 0 {
		t.Fatalf("HTTP %d hold %s", w.Code, c.held)
	}
	return w, c
}

func (f directoryFixture) replace(t *testing.T, g store.SCIMGroup, before, after []string) directoryWriteCounts {
	t.Helper()
	w, c := f.measureWrite(t, f.put(t, g, after))
	var got scimGroupPayload
	if json.Unmarshal(w.Body.Bytes(), &got) != nil || !slices.Equal(slices.Sorted(slices.Values(got.memberValues())), after) || c.rows["add"] != len(after) || c.rows["remove"] != len(before) {
		t.Fatalf("replacement of %d people: response has %d, writes %v", len(before)+len(after), len(got.Members), c.rows)
	}
	return c
}

func (f directoryFixture) join(t *testing.T, app bool, n int) directoryWriteCounts {
	t.Helper()
	ws, ids := f.data.Workspace, f.teams[:n]
	var r *http.Request
	user := f.viewer.ID
	if app {
		f.admin = f.owner
		r = f.request(t, "POST", "/api/application-installations", domain.ApplicationInstallation{Builtin: true, TeamIDs: ids, Active: true})
	} else {
		if _, err := f.db.Exec("DELETE FROM team_memberships WHERE workspace_id=? AND user_id=? AND team_id LIKE 'join-%'", ws.ID, user); err != nil {
			t.Fatal(err)
		}
		repairFixtureJournal(t, f.repository)
		invite, err := f.repository.Invite(t.Context(), ws.ID, f.data.Viewer.ID, f.viewer.Email, "member", ids)
		if err != nil {
			t.Fatal(err)
		}
		r = f.request(t, "POST", "/api/invitations/accept", map[string]string{"token": invite.Token})
	}
	w, c := f.measureWrite(t, r)
	if app {
		var got struct {
			Application domain.ApplicationInstallation
		}
		if json.Unmarshal(w.Body.Bytes(), &got) != nil || !slices.Equal(got.Application.TeamIDs, ids) || c.rows["team"] != n {
			t.Fatal("installation teams")
		}
		user = got.Application.UserID
		account := struct{ workspace, id string }{ws.URLKey, user}
		if !slices.Contains(f.resources.appUsers, account) {
			f.resources.appUsers = append(f.resources.appUsers, account)
		}
	} else {
		var got domain.WorkspaceMembership
		if json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Workspace.ID != ws.ID {
			t.Fatal("invitation workspace")
		}
		ids = append([]string{"join-000"}, ids...)
	}
	rows, err := f.db.Query("SELECT team_id FROM team_memberships WHERE workspace_id=? AND user_id=? AND team_id LIKE 'join-%' ORDER BY team_id", ws.ID, user)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var saved []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		saved = append(saved, id)
	}
	if rows.Err() != nil || !slices.Equal(saved, ids) || c.rows["join"] != len(ids) {
		t.Fatalf("saved %d of %d teams: %v", len(saved), len(ids), rows.Err())
	}
	return c
}

func TestDirectoryMembersCost(t *testing.T) {
	if flag.Lookup("test.run").Value.String() != "^TestDirectoryMembersCost$" {
		t.Skip("opt in by exact name")
	}
	f := seedDirectory(t, 20_000, 2_500, 800)
	measure := func(name string, n int, run func() directoryWriteCounts) {
		var wall, held []time.Duration
		for range 7 {
			c := run()
			wall, held = append(wall, c.wall), append(held, c.held)
		}
		slices.Sort(wall)
		slices.Sort(held)
		t.Logf("%s %s size=%d n=7 p50 request=%s lockHeld=%s", f.db.driver, name, n, wall[3], held[3])
	}
	for _, n := range []int{5, 800} {
		g, before, after := f.group(t, n)
		measure("directory", n, func() directoryWriteCounts {
			c := f.replace(t, g, before, after)
			before, after = after, before
			return c
		})
	}
	for _, n := range []int{1, 100} {
		measure("invitation", n, func() directoryWriteCounts { return f.join(t, false, n) })
		measure("application", n, func() directoryWriteCounts { return f.join(t, true, n) })
	}
}
