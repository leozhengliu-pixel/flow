package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

const rolloverEvent = "cycles.automatically_maintained"

func seedRollover(t *testing.T, n int, now time.Time, edits ...func(*domain.Bootstrap)) automationCycleScheduleFixture {
	t.Helper()
	f := automationCycleScheduleSetup(t)
	err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), f.data.Workspace.URLKey, "test.seed", "", nil, func(d *domain.Bootstrap) error {
		start := cycleDay(now)
		d.Teams = []domain.Team{{ID: f.team, Key: "TICK", Name: "Ticker"}}
		d.TeamSettings = map[string]domain.TeamSettings{f.team: {TeamID: f.team, Access: "public", DetailedHistory: true}}
		d.CycleSettings = map[string]domain.CycleSettings{f.team: {Enabled: true, AutoCreate: true, AutoMigrate: true, DurationWeeks: 1, UpcomingCount: 1}}
		d.Cycles = nil
		for i, id := range []string{"previous", "next", "future"} {
			at := start.AddDate(0, 0, 7*(i-1))
			d.Cycles = append(d.Cycles, domain.Cycle{ID: id, TeamID: f.team, Number: i + 1, Status: "upcoming", StartsAt: at, EndsAt: at.AddDate(0, 0, 6), CreatedAt: start, UpdatedAt: start})
		}
		d.Cycles[0].Status = "current"
		d.Issues = make([]domain.Issue, n)
		d.Comments, d.Activities = map[string][]domain.Comment{}, map[string][]domain.ActivityEvent{}
		for i := range d.Issues {
			id, at := fmt.Sprintf("move-%04d", i), d.Cycles[0].StartsAt
			d.Issues[i] = domain.Issue{ID: id, Title: id, Identifier: fmt.Sprintf("TICK-%d", i+1), Number: i + 1, Version: 3,
				Team: d.Teams[0], State: domain.WorkflowState{ID: "todo", TeamID: f.team, Type: "unstarted"},
				Creator: d.Viewer, CycleID: stringPointer("previous"), CreatedAt: at, UpdatedAt: at}
		}
		for _, edit := range edits {
			edit(d)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func rolloverShape(q string, args []any) string {
	switch {
	case q == "SELECT @@SESSION.max_allowed_packet":
		return "packet"
	case strings.HasPrefix(q, "SELECT resource_id,id,data FROM workspace_content_records") && len(args) > 1 && args[1] == "activity":
		return "scan"
	case strings.HasPrefix(q, "SELECT ") && strings.Contains(q, "FROM workspace_content_records WHERE workspace_key=? AND kind=? AND resource_id=? AND id=?") && len(args) == 4 && args[1] == "activity":
		return "lookup"
	case strings.HasPrefix(q, "INSERT INTO workspace_content_records") && len(args) > 1 && args[1] == "activity":
		return "activity"
	case strings.HasPrefix(q, "INSERT INTO issue_actor_records"):
		return "actor"
	case strings.HasPrefix(q, "DELETE FROM issue_activity_cycles"):
		return "unlink"
	case strings.HasPrefix(q, "INSERT INTO issue_activity_cycles"):
		return "link"
	case strings.HasPrefix(q, "DELETE") && strings.Contains(q, "FROM record_journal_dirty"):
		if strings.Contains(q, "record_key>=?") {
			return "range"
		}
		return "delete"
	case strings.HasPrefix(q, "INSERT INTO record_journal_commit_v3("):
		return "small-journal"
	case strings.Contains(q, "FROM record_journal_dirty d LEFT JOIN"):
		return "journal"
	case strings.HasPrefix(q, "INSERT INTO domain_events"):
		return "event"
	case strings.HasPrefix(q, "SELECT id,collection_order,data FROM issue_records"):
		return "history-read"
	case strings.HasPrefix(q, "INSERT INTO issue_records"):
		return "issue"
	case strings.HasPrefix(q, "INSERT INTO workspace_content_records") && len(args) > 1 && args[1] == "issue_field_history":
		return "history"
	default:
		return "other"
	}
}

// Read both postimages at the commit boundary, before independent numbering.
// Keep the stored bytes, including JSON field order. Match generated activity
// IDs and clocks by issue, including their references in the journal and indexes.
func rolloverRows(t *testing.T, f automationCycleScheduleFixture, tx *sql.Tx, n int) map[string][][]sql.NullString {
	t.Helper()
	read := func(q, key string) [][]sql.NullString {
		if strings.HasPrefix(f.reader.config.Driver, "postgres") {
			q = strings.Replace(q, "?", "$1", 1)
		}
		rows, err := tx.QueryContext(t.Context(), q, key)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		cols, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		var out [][]sql.NullString
		for rows.Next() {
			row := make([]sql.NullString, len(cols))
			args := make([]any, len(cols))
			for i := range row {
				args[i] = &row[i]
			}
			if err := rows.Scan(args...); err != nil {
				t.Fatal(err)
			}
			out = append(out, row)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	key := f.data.Workspace.URLKey
	rows := map[string][][]sql.NullString{}
	for table, order := range map[string]string{
		"issue_records": "id", "workspace_content_records": "kind,resource_id,id",
		"issue_actor_records": "issue_id,user_id", "issue_activity_cycles": "issue_id,cycle_id,activity_id",
		"workspace_metadata_records": "field,record_key", "record_versions": "field,record_key",
		"metadata_field_versions": "field", "metadata_catalog": "field,record_key",
		"metadata_catalog_relations": "field,record_key,relation,value_hash",
		"issue_scope_counts":         "scope_type,scope_id,state_id,state_type,priority,archived",
	} {
		rows[table] = read("SELECT * FROM "+table+" WHERE workspace_key=? ORDER BY "+order, key)
	}
	rows["root"] = read("SELECT workspace_id,data FROM workspace_states WHERE workspace_key=?", key)
	// Revision increments choose a random shard. Readers sum all shards.
	rows["revisions"] = read("SELECT kind,SUM(revision) FROM workspace_cache_revisions WHERE workspace_key=? GROUP BY kind ORDER BY kind", key)
	if dirty := read("SELECT field,record_key FROM record_journal_dirty WHERE workspace_key=?", key); len(dirty) != 0 {
		t.Fatal("undrained journal keys", len(dirty))
	}
	link := "JOIN record_journal_events r ON r.event_id=e.id JOIN record_journal j ON r.journal_id=j.id"
	if f.reader.config.Driver == "sqlite" {
		link = "LEFT JOIN record_journal_events r ON r.event_id=e.id JOIN record_journal j ON j.id=COALESCE(r.journal_id,'rje:'||e.id)"
	}
	events := read(`SELECT e.id,e.event_type,e.aggregate_id,e.payload,e.previous_values,e.actor_id,e.aggregate_field,e.seq,
		j.id,j.seq,j.authz_epoch,j.payload FROM domain_events e `+link+` WHERE e.workspace_id=? AND e.event_type='cycles.automatically_maintained'`, f.data.Workspace.ID)
	if len(events) != 1 || events[0][2].String != "cycles" || !strings.Contains(events[0][11].String, events[0][8].String) {
		t.Fatal("expected one journaled rollover event")
	}
	rows["event"] = events
	pairs := []string{events[0][0].String, "<event>", events[0][8].String, "<transaction>"}
	activities := read(`SELECT a.resource_id,a.id,a.created_at,a.data,b.user_id,b.last_at FROM workspace_content_records a
		LEFT JOIN issue_actor_records b ON b.workspace_key=a.workspace_key AND b.issue_id=a.resource_id
		WHERE a.workspace_key=? AND a.kind='activity' ORDER BY a.resource_id`, key)
	if len(activities) != n || len(rows["issue_records"]) != n || len(rows["issue_activity_cycles"]) != 2*n || len(rows["issue_actor_records"]) != n {
		t.Fatal("unexpected rollover row counts", len(activities), len(rows["issue_activity_cycles"]), len(rows["issue_actor_records"]))
	}
	histories := read("SELECT resource_id,id,data FROM workspace_content_records WHERE workspace_key=? AND kind='issue_field_history' ORDER BY resource_id", key)
	if len(histories) != n {
		t.Fatalf("history rows=%d want %d", len(histories), n)
	}
	for i, row := range histories {
		var h struct {
			ID                   string
			Version, BaseVersion int64
			Fields               map[string]int64
		}
		id := fmt.Sprintf("move-%04d", i)
		if json.Unmarshal([]byte(row[2].String), &h) != nil || row[0].String != id || row[1].String != id || h.ID != id || h.Version != 3 || h.BaseVersion != 3 || h.Fields["cycleId"] != 3 {
			t.Fatalf("history for %s: %+v", id, h)
		}
	}
	for i, r := range activities {
		var a domain.ActivityEvent
		if json.Unmarshal([]byte(r[3].String), &a) != nil || a.ID == "" || a.ID != r[1].String || a.Actor.ID == "" || a.Actor.ID != r[4].String || r[2] != r[5] ||
			r[2].String != a.CreatedAt.Format("2006-01-02T15:04:05.000000000Z") || a.Metadata["cycle"] != "next" || a.Metadata["cycleBefore"] != "previous" || r[0].String != fmt.Sprintf("move-%04d", i) {
			t.Fatalf("inconsistent activity or actor at %d", i)
		}
		pairs = append(pairs, a.ID, "activity-"+r[0].String, r[2].String, "<clock>", a.CreatedAt.Format(time.RFC3339Nano), "<clock>")
	}
	replace := strings.NewReplacer(pairs...)
	for _, values := range rows {
		for _, row := range values {
			for i := range row {
				row[i].String = replace.Replace(row[i].String)
			}
		}
	}
	return rows
}

func checkRolloverWrites(t *testing.T, n int) {
	now := time.Now().UTC()
	f := seedRollover(t, n, now, func(d *domain.Bootstrap) {
		// Complete the move during cooldown. Starting next samples a separate
		// wall clock that would change both the stored JSON and its digest.
		d.Cycles[1].StartsAt = cycleDay(now).AddDate(0, 0, 1)
	})
	s, key := &server{store: f.repository}, f.data.Workspace.URLKey
	before := readRolloverState(t, f)
	var reference map[string][][]sql.NullString
	single := true
	f.repository.SetWriteCommitForTesting(t, true, nil, func(tx *sql.Tx) error {
		rows := rolloverRows(t, f, tx, n)
		if single {
			reference = rows
			if err := tx.Rollback(); err != nil {
				return err
			}
			return driver.ErrBadConn
		}
		for table, values := range rows {
			if !reflect.DeepEqual(values, reference[table]) {
				t.Errorf("%s differs from single-row write", table)
			}
		}
		return tx.Commit()
	}, false)
	run := func() map[string]int {
		count := map[string]int{}
		var mu sync.Mutex
		var refusals atomic.Int64
		stop := f.repository.ObserveMetadataWorkForTesting(func(_, requested int, refused bool) {
			if refused && requested == 5<<20+2048*200 {
				refusals.Add(1)
			}
		})
		defer stop()
		restore := func() {}
		defer func() { restore() }()
		// Withhold only the optional page between the comparison scan and
		// the first single-row query. Repeat for each 500-resource scope.
		ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
			mu.Lock()
			defer mu.Unlock()
			restore()
			restore = func() {}
			shape := rolloverShape(q, args)
			count[shape]++
			if single && shape == "scan" {
				restore = f.repository.SetMetadataWorkLimitForTesting(f.repository.MetadataWorkUsedForTesting() + 1<<20)
			}
		})
		err := s.maintainCycleSchedule(ctx, key, now)
		if single && (!errors.Is(err, store.ErrCommitOutcomeUnknown) || reference == nil) || !single && err != nil {
			t.Fatal("maintenance", err)
		}
		count["refused"] = int(refusals.Load())
		return count
	}
	control := run()
	if control["activity"] != n || control["lookup"] != n || control["link"] != 2*n || control["event"] != 1 || control["packet"] != 0 {
		t.Fatal("single-row control", control)
	}
	single = false
	if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	got := run()
	page := 100
	if f.reader.config.Driver == "sqlite" {
		page = 90
	}
	packets := 0
	if f.reader.config.Driver == "mysql" {
		packets = 1
	}
	pages := 0
	for left := n; left > 0; left -= 500 {
		pages += (min(left, 500) + page - 1) / page
	}
	t.Logf("moves=%d single=%v actual=%v", n, control, got)
	for shape, want := range map[string]int{
		"packet": packets, "scan": (n + 499) / 500, "lookup": 0, "activity": pages, "actor": pages, "unlink": pages, "link": pages,
		"event": 1, "issue": (n + 99) / 100, "history": (n + 199) / 200, "history-read": 0,
	} {
		if got[shape] != want {
			t.Errorf("%s statements=%d want %d", shape, got[shape], want)
		}
	}
	if control["refused"] != control["scan"] || got["refused"] != 0 {
		t.Errorf("optional page refusals single=%d actual=%d", control["refused"], got["refused"])
	}
	if got["history"] != control["history"] || got["issue"] != control["issue"] {
		t.Error("single and grouped issue or history counts differ")
	}
	journal := "journal"
	if n == 1 && f.reader.config.Driver == "sqlite" {
		journal = "small-journal"
	}
	if got[journal] == 0 || got[journal] != control[journal] || got["range"]+got["delete"] > got["journal"]+8 || n >= 100 && got["range"] == 0 {
		t.Errorf("journal cleanup %v", got)
	}
	after := before.checkCommit(t, f)
	if again := run(); again["event"]+again["issue"]+again["activity"]+again["journal"]+again["small-journal"] != 0 || !reflect.DeepEqual(readRolloverState(t, f), after) {
		t.Fatal("repeat maintenance wrote rows", again)
	}
}

func TestCycleRolloverWrites(t *testing.T) {
	for _, n := range []int{1, 10, 100, 101, 300, 501, 1000} {
		t.Run(fmt.Sprint(n), func(t *testing.T) { checkRolloverWrites(t, n) })
	}
	for _, keys := range []int{127, 128, 129} {
		t.Run(fmt.Sprintf("dirty-%d", keys), func(t *testing.T) { rolloverDirtyKeys(t, keys) })
	}
	t.Run("flush-retry", rolloverFlushRetry)
	t.Run("mixed", func(t *testing.T) {
		f := automationCycleScheduleSetup(t)
		now := time.Now().UTC()
		test := automationCycleScheduleCase{minimal: true, bulk: 10}
		automationCycleScheduleSeed(t, f, test, now, false)
		before := readRolloverState(t, f)
		var writes []int
		ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
			if rolloverShape(q, args) == "activity" {
				writes = append(writes, len(args)/10)
			}
		})
		if err := (&server{store: f.repository}).maintainCycleSchedule(ctx, f.data.Workspace.URLKey, now); err != nil {
			t.Fatal(err)
		}
		after := before.checkCommit(t, f)
		if !slices.ContainsFunc(after.changesSince(before), func(d store.RecordDelta) bool {
			return d.Deleted && d.Key.Kind == "activities" && strings.Contains(d.Key.ID, f.prefix+"delete-history")
		}) {
			t.Fatal("missing cancelled activity tombstone")
		}
		automationCycleScheduleHistory(t, f, automationCycleScheduleRun{After: discussionWriteSql(t, f.notificationsFixture)}, test)
		if !slices.Contains(writes, 1) || !slices.ContainsFunc(writes, func(n int) bool { return n > 1 }) {
			t.Errorf("mixed activity writes %v", writes)
		}
	})
	t.Run("catch-up", func(t *testing.T) {
		now := time.Now().UTC()
		f := seedRollover(t, 10, now)
		key := f.data.Workspace.URLKey
		if err := (&server{store: f.repository}).maintainCycleSchedule(t.Context(), key, now.AddDate(0, 0, 7)); err != nil {
			t.Fatal(err)
		}
		entries := 0
		for _, r := range discussionWriteSql(t, f.notificationsFixture).Content {
			if r.Kind != "activity" {
				continue
			}
			var a domain.ActivityEvent
			if json.Unmarshal(r.Data, &a) != nil || a.UpdatedAt == nil || a.Metadata["cycleBefore"] != "previous" || a.Metadata["cycle"] != "future" {
				t.Fatal("catch-up history", r.Resource)
			}
			entries++
		}
		if entries != 10 {
			t.Fatal("catch-up activities", entries)
		}
	})
	t.Run("lost-reply", func(t *testing.T) {
		now := time.Now().UTC()
		f := seedRollover(t, 10, now)
		key := f.data.Workspace.URLKey
		attempts := 0
		f.repository.SetWriteCommitForTesting(t, true, nil, func(tx *sql.Tx) error {
			attempts++
			if err := tx.Commit(); err != nil {
				return err
			}
			return driver.ErrBadConn
		}, false)
		if err := (&server{store: f.repository}).maintainCycleSchedule(t.Context(), key, now); !errors.Is(err, store.ErrCommitOutcomeUnknown) || attempts != 1 {
			t.Fatal(attempts, err)
		}
		if err := (&server{store: reopenRecurringFixture(t, f)}).maintainCycleSchedule(t.Context(), key, now); err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, e := range automationCycleScheduleEvents(t, f) {
			if e.Type == rolloverEvent {
				count++
			}
		}
		if count != 1 {
			t.Fatal("durable events", count)
		}
	})
	t.Run("peer-edit", rolloverPeerEdit)
	t.Run("deleted-target", func(t *testing.T) { checkSettingsRepairRollover(t, false, true) })
	t.Run("activity-keys", func(t *testing.T) { rolloverActivityKeys(t, false) })
	t.Run("activity-nul", func(t *testing.T) { rolloverActivityKeys(t, true) })
	for _, refused := range []bool{false, true} {
		t.Run(fmt.Sprintf("shared-link/refused=%t", refused), func(t *testing.T) { rolloverSharedLink(t, refused) })
		t.Run(fmt.Sprintf("accent/refused=%t", refused), func(t *testing.T) { rolloverAccent(t, refused) })
	}
}

// Exercise input shapes that the scheduler's generated actor and IDs do
// not produce, using the same scoped resolver and transaction.
func rolloverCallback(t *testing.T, f automationCycleScheduleFixture, now time.Time, refused bool, observe func(string, []any), edit func(*domain.Bootstrap)) {
	t.Helper()
	ctx, closeOutputs := beginIndependentMetadataOutputReads(t.Context())
	defer closeOutputs()
	ctx = store.ContextWithCycleScheduleMaintenance(ctx, now)
	ctx = store.WithMutationScope(ctx, store.MutationScope{Resolve: func(d domain.Bootstrap) store.MutationScope {
		scope, _ := cycleScheduleScope(d, now)
		return scope
	}})
	restore := func() {}
	defer func() { restore() }()
	ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		restore()
		restore = func() {}
		shape := rolloverShape(q, args)
		if refused && shape == "scan" {
			restore = f.repository.SetMetadataWorkLimitForTesting(f.repository.MetadataWorkUsedForTesting() + 1<<20)
		}
		observe(shape, args)
	})
	err := f.repository.MutateWorkspace(ctx, f.data.Workspace.URLKey, rolloverEvent, "cycles", nil, func(d *domain.Bootstrap) error {
		advanceCycleSchedule(d, f.team, now)
		edit(d)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func rolloverSharedLink(t *testing.T, refused bool) {
	now := time.Now().UTC()
	f := seedRollover(t, 4, now)
	refs := map[string]string{"move-0000": "next", "move-0001": "future"}
	var order []string
	rolloverCallback(t, f, now, refused, func(shape string, args []any) {
		if shape == "lookup" && args[3] == "repeat" {
			order = append(order, args[2].(string))
		}
	}, func(d *domain.Bootstrap) {
		for issue, cycle := range refs {
			a := &d.Activities[issue][0]
			a.ID = "repeat"
			a.Metadata = domain.ActivityMetadata{"cycle": cycle}
		}
	})
	if len(order) != 2 || order[0] == order[1] {
		t.Fatal("shared activity lookups", order)
	}
	rows := f.reader.query(t, "SELECT issue_id,cycle_id FROM issue_activity_cycles WHERE workspace_key=? AND activity_id='repeat'", f.data.Workspace.URLKey)
	defer rows.Close()
	var owner, cycle string
	if !rows.Next() || rows.Scan(&owner, &cycle) != nil || owner != order[1] || cycle != refs[owner] || rows.Next() || rows.Err() != nil {
		t.Fatal("shared activity link", order, owner, cycle, rows.Err())
	}
}

func rolloverAccent(t *testing.T, refused bool) {
	now := time.Now().UTC()
	f := seedRollover(t, 2, now, func(d *domain.Bootstrap) {
		d.Activities["move-0000"] = []domain.ActivityEvent{{ID: "café", Type: "issue.created", Actor: d.Viewer, CreatedAt: now.Add(-2 * time.Hour)}}
	})
	lookups := 0
	rolloverCallback(t, f, now, refused, func(shape string, args []any) {
		if shape == "lookup" && args[3] != "café" {
			lookups++
		}
	}, func(d *domain.Bootstrap) {
		d.Activities["move-0000"][1].ID = "cafe"
	})
	want := 0
	if refused || f.reader.config.Driver == "mysql" {
		want = 2
	}
	if lookups != want {
		t.Errorf("fresh activity lookups=%d want %d", lookups, want)
	}
	rows := f.reader.query(t, "SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='activity' AND resource_id='move-0000'", f.data.Workspace.URLKey)
	defer rows.Close()
	fresh := 0
	for rows.Next() {
		var raw []byte
		var event domain.ActivityEvent
		if rows.Scan(&raw) != nil || json.Unmarshal(raw, &event) != nil {
			t.Fatal("activity data")
		}
		if event.ID == "cafe" && event.Metadata["cycle"] == "next" {
			fresh++
		}
	}
	if err := rows.Err(); err != nil || fresh != 1 {
		t.Fatal("fresh activity", fresh, err)
	}
}

func rolloverActivityKeys(t *testing.T, nul bool) {
	now := time.Now().UTC()
	f := seedRollover(t, 501, now)
	var single []string
	rolloverCallback(t, f, now, false, func(shape string, args []any) {
		if shape == "lookup" {
			single = append(single, args[2].(string))
		}
	}, func(d *domain.Bootstrap) {
		d.Activities["move-0000"][0].ID = "alias"
		d.Activities["move-0500"][0].ID = "ALIAS"
		d.Activities["move-0002"][0].ID = "repeat"
		d.Activities["move-0003"][0].ID = "repeat"
		if nul {
			d.Activities["move-0004"][0].ID = "nul\x00pair"
			d.Activities["move-0005"][0].ID = "nulpair"
		}
		d.Activities["move-0001"][0].Actor = domain.User{}
		delete(d.Activities["move-0001"][0].Metadata, "cycleBefore")
	})
	slices.Sort(single)
	want := []string{"move-0000", "move-0002", "move-0003", "move-0500"}
	if nul {
		want = []string{"move-0000", "move-0002", "move-0003", "move-0004", "move-0005", "move-0500"}
		if f.reader.config.Driver == "mysql" {
			want = nil
			for i := range 501 {
				want = append(want, fmt.Sprintf("move-%04d", i))
			}
		}
	}
	if !slices.Equal(single, want) {
		t.Errorf("single rows=%d want %d", len(single), len(want))
	}
	for table, want := range map[string]int{"issue_actor_records": 0, "issue_activity_cycles": 1} {
		rows := f.reader.query(t, "SELECT COUNT(*) FROM "+table+" WHERE workspace_key=? AND issue_id='move-0001'", f.data.Workspace.URLKey)
		var got int
		if !rows.Next() || rows.Scan(&got) != nil || got != want {
			t.Errorf("%s rows=%d want %d", table, got, want)
		}
		rows.Close()
	}
}

func rolloverPeerEdit(t *testing.T) {
	cfg := platformDatabaseFixtureScaleDatabaseConfig(t)
	f := settingsRepairFixture(t, cfg, true, false)
	key, now := f.data.Workspace.URLKey, cycleDay(time.Now().UTC())
	if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), key, "test.seed", "", nil, func(d *domain.Bootstrap) error {
		d.CycleSettings["planning"] = domain.CycleSettings{Enabled: true, AutoCreate: true, AutoMigrate: true, DurationWeeks: 1, UpcomingCount: 1}
		for i := range d.Cycles {
			c := &d.Cycles[i]
			switch c.ID {
			case "planning-now":
				c.StartsAt, c.EndsAt = now.AddDate(0, 0, -7), now.AddDate(0, 0, -1)
			case "planning-next":
				c.StartsAt, c.EndsAt = now, now.AddDate(0, 0, 6)
			}
		}
		for i := range d.Issues {
			if d.Issues[i].ID == "retained" {
				d.Issues[i].CreatedAt = now.AddDate(0, 0, -7)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ticker := &server{store: openScaleServerTestStore(t, cfg)}
	var err error
	var status int
	tick := func(ctx context.Context) { err = ticker.maintainCycleSchedule(ctx, key, now) }
	edit := func(ctx context.Context) {
		status = settingsRepairRequest(ctx, f, f.host.Config.Handler, http.MethodPatch, "/api/issue-records/retained", `{"priority":2}`)
	}
	if cfg.Driver == "sqlite" {
		tick(t.Context())
		edit(t.Context())
	} else {
		db := &scaleDatabase{config: cfg}
		defer db.sqlDB(t).Close()
		holdIssueReferenceWrite(t, db, tick, edit, func(q string) bool { return strings.HasPrefix(q, "INSERT INTO issue_records(") }, func(string, []any) {}, nil)
	}
	issue, readErr := f.repository.IssueRecord(t.Context(), key, "retained")
	if err != nil || status != 200 || readErr != nil || issue.Priority != 2 || optionalID(issue.CycleID) != "planning-next" {
		t.Fatal("peer edit", err, status, readErr, issue.Priority, optionalID(issue.CycleID))
	}
}

type rolloverState struct {
	event, journal int64
	versions       []store.RecordDelta
}

func readRolloverState(t *testing.T, f automationCycleScheduleFixture) rolloverState {
	t.Helper()
	ws := f.data.Workspace
	head, err := f.repository.WorkspaceChangeHead(t.Context(), ws.URLKey)
	if err != nil {
		t.Fatal(err)
	}
	cursor, err := f.repository.RecordJournalHead(t.Context(), ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	seq, err := strconv.ParseInt(cursor, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	state := rolloverState{event: head, journal: seq}
	rows := f.reader.query(t, "SELECT field,record_key,version,deleted FROM record_versions WHERE workspace_key=? ORDER BY field,record_key", ws.URLKey)
	defer rows.Close()
	for rows.Next() {
		var d store.RecordDelta
		var deleted int
		if err := rows.Scan(&d.Key.Kind, &d.Key.ID, &d.Version, &deleted); err != nil {
			t.Fatal(err)
		}
		d.Deleted = deleted != 0
		state.versions = append(state.versions, d)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return state
}

func (after rolloverState) changesSince(before rolloverState) []store.RecordDelta {
	previous := map[store.RecordKey]store.RecordDelta{}
	for _, d := range before.versions {
		previous[d.Key] = d
	}
	var changed []store.RecordDelta
	for _, d := range after.versions {
		if previous[d.Key] != d {
			changed = append(changed, d)
		}
	}
	return changed
}

func (before rolloverState) checkCommit(t *testing.T, f automationCycleScheduleFixture) rolloverState {
	t.Helper()
	after := readRolloverState(t, f)
	if after.event != before.event+1 || after.journal != before.journal+1 {
		t.Fatalf("heads event %d -> %d, journal %d -> %d", before.event, after.event, before.journal, after.journal)
	}
	id := f.data.Workspace.ID
	events, err := f.repository.WorkspaceChanges(t.Context(), id, before.event, 2)
	if err != nil || events.Head != after.event || len(events.Records) != 1 || events.Records[0].Seq != after.event || events.Records[0].Event.Type != rolloverEvent {
		t.Fatal("numbered rollover event", len(events.Records), err)
	}
	seq, err := f.repository.RecordJournalEventSeq(t.Context(), events.Records[0].Event.ID)
	page := recurringOccurrenceJournal(t, f.repository, id, strconv.FormatInt(before.journal, 10))
	if err != nil || seq != strconv.FormatInt(after.journal, 10) || page.Head != seq || len(page.Transactions) != 1 || page.Transactions[0].Seq != seq {
		t.Fatal("numbered rollover journal", seq, page.Head, len(page.Transactions), err)
	}
	change := page.Transactions[0]
	want := after.changesSince(before)
	// Large move sets exceed the journal payload bound and invalidate the workspace.
	size := 0
	for _, d := range want {
		encoded, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		size += len(encoded) + 1
	}
	if size > (64<<10)-1024 {
		if len(change.Records) != 0 || !slices.Equal(change.Invalidations, []string{"workspace"}) {
			t.Fatal("large rollover invalidations", change.Invalidations)
		}
	} else if len(want) == 0 || !slices.Equal(change.Records, want) {
		t.Fatalf("ordered journal differs from stored versions, got %d records want %d", len(change.Records), len(want))
	}
	return after
}

func rolloverDirtyKeys(t *testing.T, keys int) {
	// Both cycle statuses change. Every issue contributes an issue and history
	// key, plus an activity unless the creator is still in the initial window.
	n := keys / 3
	now := time.Now().UTC()
	f := seedRollover(t, n, now, func(d *domain.Bootstrap) {
		for i := range 3*n + 2 - keys {
			d.Issues[i].CreatedAt = now
		}
	})
	before := readRolloverState(t, f)
	counts := map[string]int{}
	ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) { counts[rolloverShape(q, args)]++ })
	if err := (&server{store: f.repository}).maintainCycleSchedule(ctx, f.data.Workspace.URLKey, now); err != nil {
		t.Fatal(err)
	}
	after := before.checkCommit(t, f)
	if got := len(after.changesSince(before)); got != keys || counts["journal"] != 1+keys/128 || (counts["range"] > 0) != (keys >= 128) {
		t.Fatalf("dirty keys=%d want %d, cleanup %v", got, keys, counts)
	}
}

func rolloverFlushRetry(t *testing.T) {
	now := time.Now().UTC()
	f := seedRollover(t, 101, now)
	s := &server{store: f.repository}
	before := readRolloverState(t, f)
	initial := discussionWriteSql(t, f.notificationsFixture)
	failure := errors.New("stop after activity flush")
	fail := true
	f.repository.SetWriteCommitForTesting(t, true, func() error {
		if fail {
			return failure
		}
		return nil
	}, nil, false)
	pages := 0
	ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
		if rolloverShape(q, args) == "activity" {
			pages++
		}
	})
	run := func() error { return s.maintainCycleSchedule(ctx, f.data.Workspace.URLKey, now) }
	if err := run(); !errors.Is(err, failure) || pages != 2 {
		t.Fatal("failed rollover", pages, err)
	}
	if !reflect.DeepEqual(initial, discussionWriteSql(t, f.notificationsFixture)) || !reflect.DeepEqual(before, readRolloverState(t, f)) {
		t.Fatal("rollback changed rollover rows or heads")
	}
	fail, pages = false, 0
	if err := run(); err != nil || pages != 2 {
		t.Fatal("retried rollover", pages, err)
	}
	after := before.checkCommit(t, f)
	if got := len(after.changesSince(before)); got != 3*101+2 {
		t.Fatal("retried keys", got)
	}
}

func TestCycleRolloverMixedPages(t *testing.T) {
	f := automationCycleScheduleSetup(t)
	now := time.Now().UTC()
	tc := automationCycleScheduleCase{minimal: true, stableHistory: true, bulk: 97}
	automationCycleScheduleSeed(t, f, tc, now, false)
	before := readRolloverState(t, f)
	var first []string
	var sizes []int
	ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(sql string, args []any) {
		if rolloverShape(sql, args) == "activity" {
			sizes = append(sizes, len(args)/10)
			first = append(first, args[2].(string))
		}
	})
	s := &server{store: f.repository}
	if err := s.maintainCycleSchedule(ctx, f.data.Workspace.URLKey, now); err != nil {
		t.Fatal(err)
	}
	after := before.checkCommit(t, f)
	page, tail := 100, "recent"
	if f.reader.config.Driver == "sqlite" {
		page, tail = 90, "bulk-0090"
	}
	if !slices.Equal(first, []string{f.prefix + "merge", f.prefix + "bulk-0000", f.prefix + tail}) || !slices.Equal(sizes, []int{1, page, 101 - page}) {
		t.Fatal(sizes, first)
	}
	automationCycleScheduleHistory(t, f, automationCycleScheduleRun{After: discussionWriteSql(t, f.notificationsFixture)}, tc)
	if err := s.maintainCycleSchedule(ctx, f.data.Workspace.URLKey, now); err != nil || len(sizes) != 3 || !reflect.DeepEqual(after, readRolloverState(t, f)) {
		t.Fatal("repeat", sizes, err)
	}
}
