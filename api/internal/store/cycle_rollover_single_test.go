package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Keep the single-write control runnable on the original scoped writer.
func TestCycleRolloverSingleWork(t *testing.T) {
	for _, scenario := range []string{"merge-only", "mixed"} {
		t.Run(scenario, func(t *testing.T) { checkCycleRolloverWork(t, scenario, nil) })
	}
}

type rolloverWorkIndex struct {
	prepare  func(*sqlTx, context.Context, *SQLiteStore, map[string][]domain.ActivityEvent, map[string][]domain.ActivityEvent, map[string]domain.Issue) func()
	retained func(*sqlTx) bool
}

func checkCycleRolloverWork(t *testing.T, scenario string, index *rolloverWorkIndex) {
	mixed := scenario == "mixed"
	f := journalScaleDatabase(t)
	s := &SQLiteStore{db: f.db, dialect: f.dialect, metadataResidency: newMetadataResidency()}
	ws := f.data.Workspace.URLKey
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	next := at.Add(time.Hour)
	oldCycle, newCycle := "old", "new"
	ids := []string{"merge"}
	if mixed {
		ids = []string{"first", "fresh", "merge", "tail"}
	} else if scenario == "single-packet" {
		ids = []string{"merge", strings.Repeat("a", 160)}
	}
	keys := slices.Clone(ids)
	if mixed {
		// Finish a page before the mixed chunk, regardless of map iteration.
		keys = slices.Clone(ids[:2])
		for len(keys) < 500 {
			keys = append(keys, fmt.Sprintf("gap-%03d", len(keys)))
		}
		keys = append(keys, ids[2:]...)
	}
	data := f.data
	data.Issues, data.Comments = nil, nil
	data.Notifications, data.NotificationDeliveries = nil, nil
	data.Activities = map[string][]domain.ActivityEvent{}
	for i, id := range ids {
		issue := domain.Issue{ID: id, Identifier: fmt.Sprintf("MOVE-%d", i+1), Number: i + 1, Title: id,
			Team: data.Teams[0], State: data.States[0], Creator: data.Viewer, Version: 3, CycleID: &oldCycle, CreatedAt: at, UpdatedAt: at}
		if scenario == "merge-only" {
			issue.Description = strings.Repeat("x", 128<<10)
		}
		data.Issues = append(data.Issues, issue)
		if id != "merge" {
			data.Activities[id] = []domain.ActivityEvent{{ID: "add-" + id, Type: "issue.updated", Actor: data.Viewer, CreatedAt: next,
				Metadata: domain.ActivityMetadata{"cycleBefore": oldCycle, "cycle": newCycle}}}
			if scenario == "single-packet" {
				data.Activities[id][0].Metadata["initialCycle"] = "initial"
			}
		}
	}
	if err := f.ImportIssues(t.Context(), ws, data.Issues); err != nil {
		t.Fatal(err)
	}
	for i := range data.Issues {
		data.Issues[i].CycleID, data.Issues[i].UpdatedAt = &newCycle, next
	}
	var timeline []domain.ActivityEvent
	for i := range 96 {
		timeline = append(timeline, domain.ActivityEvent{ID: fmt.Sprintf("old-%03d", i), Type: "issue.updated", Actor: data.Viewer, CreatedAt: at.Add(time.Duration(i) * time.Second)})
	}
	last := len(timeline) - 1
	timeline[last].Metadata = domain.ActivityMetadata{"cycle": oldCycle}
	if mixed {
		// The old row alone needs more than a page to transfer and decode.
		timeline[last].Metadata["detail"] = strings.Repeat("x", 384<<10)
	}
	before := map[string][]domain.ActivityEvent{"merge": timeline}
	data.Activities["merge"] = slices.Clone(timeline)
	data.Activities["merge"][last].UpdatedAt = &next
	data.Activities["merge"][last].Metadata = domain.ActivityMetadata{"cycle": newCycle}
	seed, err := f.db.BeginTx(t.Context(), f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer seed.Rollback()
	var rows []contentRecordRow
	for _, a := range timeline {
		row, err := contentRecordRowFor(ws, "activity", "merge", a)
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	if err := writeContentRecordRows(t.Context(), seed, rows); err != nil {
		t.Fatal(err)
	}
	if err := seed.Commit(); err != nil {
		t.Fatal(err)
	}
	head := func() [2]int64 {
		event, err := f.WorkspaceChangeHead(t.Context(), ws)
		if err != nil {
			t.Fatal(err)
		}
		journal, err := strconv.ParseInt(scaleHead(t, f), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		return [2]int64{event, journal}
	}
	initial := head()
	indexBytes := 1024 * (1 + len(ids))
	for _, image := range []map[string][]domain.ActivityEvent{before, data.Activities} {
		for _, events := range image {
			for _, a := range events {
				indexBytes += 320 + 8*len(a.ID)
			}
		}
	}
	const eventType = "cycles.automatically_maintained"
	type result struct {
		charge                         int
		issues, content, links, actors [][]string
	}
	run := func(mode string, limit int) (result, int) {
		t.Helper()
		ctx := withIssueRecordWriteAdmission(withCriticalAdmission(t.Context()), s)
		ctx = context.WithValue(trackMetadataWorkDemand(ctx), legacyContentWriteBudgetKey{}, s)
		tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		records, err := s.loadIssueRecordsByID(ctx, tx, ws, ids, true)
		if err != nil {
			t.Fatal(err)
		}
		loaded, raw := map[string]domain.Issue{}, map[string][]byte{}
		for id, r := range records {
			loaded[id], raw[id] = r.issue, r.raw
		}
		tx.beginIssueInbox()
		useIndex := index != nil && mode != "single"
		if scenario == "single-packet" {
			tx.importPacket = 256 << 10
		}
		links := 0
		peak, scans, writes, grouped, reloads := 0, 0, 0, 0, 0
		indexed, denied, page, retry := false, false, false, false
		defer s.SetMetadataWorkLimitForTesting(limit)()
		stop := s.ObserveMetadataWorkForTesting(func(held, requested int, refused bool) {
			if !refused {
				peak = max(peak, held+requested)
			}
			switch requested {
			case indexBytes:
				indexed, denied = !refused, refused
			case issueContentPageBytes:
				page = !refused
			default:
				if scans == 2 && refused {
					retry = true
				}
			}
		})
		defer stop()
		restore := func() {}
		defer func() { restore() }()
		ctx = WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
			restore()
			restore = func() {}
			switch {
			case strings.HasPrefix(q, activityCycleInsert):
				links++
			case strings.HasPrefix(q, "SELECT id,collection_order,data FROM issue_records"):
				reloads++
			case strings.HasPrefix(q, "SELECT resource_id,id,data FROM workspace_content_records") && args[1] == "comment" && scans == 0 && mode == "refuse":
				restore = s.SetMetadataWorkLimitForTesting(s.MetadataWorkUsedForTesting() + indexBytes - 1)
			case strings.HasPrefix(q, "SELECT resource_id,id,data FROM workspace_content_records") && args[1] == "activity":
				scans++
				if mode == "rollback" {
					tx.maxTransactionBytes = tx.writtenBytes + 1
				} else if mode == "no-page" && scans == 2 {
					restore = s.SetMetadataWorkLimitForTesting(s.MetadataWorkUsedForTesting() + issueContentPageBytes - 1)
				}
			case strings.HasPrefix(q, contentRecordUpsertPrefix) && args[1] == "activity":
				writes += len(args) / 10
				if len(args) > 10 {
					grouped++
				}
				if retry && index != nil && index.retained(tx) {
					t.Error("activity index retained on single retry")
				}
			}
		})
		err = func() error {
			release, err := reserveIssueBatchContentEncoding(ctx, s, data)
			if err != nil {
				return err
			}
			defer release()
			// The control uses the original scoped history reload and point writes.
			if useIndex {
				tx.batchImportJournal = true
				defer index.prepare(tx, ctx, s, before, data.Activities, loaded)()
			}
			_, err = s.persistScopedRecords(ctx, tx, ws, eventType, data, loaded, raw, false, keys)
			return err
		}()
		stop()
		checkReleased := func() {
			t.Helper()
			if index != nil && index.retained(tx) || s.MetadataWorkUsedForTesting() != 0 {
				t.Errorf("%s retained activity work after records", mode)
			}
		}
		checkReleased()
		if mode == "rollback" {
			if !indexed || !errors.Is(err, ErrTransactionWriteBudget) {
				t.Fatalf("forced rollback indexed=%t err=%v", indexed, err)
			}
		} else if err != nil || writes != len(ids) {
			t.Fatalf("%s limit=%d writes=%d err=%v", mode, limit, writes, err)
		}
		if useIndex && (reloads != 0 || !tx.batchImportJournal) || !useIndex && reloads != 1 {
			t.Fatalf("%s history reloads=%d journal=%t", mode, reloads, tx.batchImportJournal)
		}
		if mode == "refuse" && (!denied || grouped != 0) {
			t.Errorf("index refused=%t grouped=%d", denied, grouped)
		}
		if useIndex && (mode == "commit" || mode == "no-page") && (!indexed || mixed && (!retry || grouped != 1 || page != (mode == "commit"))) {
			t.Fatalf("%s indexed=%t page=%t retry=%t groups=%d", mode, indexed, page, retry, grouped)
		}
		if mode == "commit" && scenario == "single-packet" {
			want := 2 // One edited link and one three-link insert.
			if tx.dialect == "mysql" {
				want = 4
			}
			if !page || links != want {
				t.Fatalf("page admitted=%t link statements=%d want %d", page, links, want)
			}
		}
		var got result
		if mode != "rollback" {
			got = result{tx.writtenBytes,
				noticeResultRows(t, tx, ws, "SELECT id,data FROM issue_records WHERE workspace_key=? ORDER BY id"),
				noticeResultRows(t, tx, ws, "SELECT kind,resource_id,id,data FROM workspace_content_records WHERE workspace_key=? ORDER BY kind,resource_id,id"),
				noticeResultRows(t, tx, ws, "SELECT activity_id,cycle_id,issue_id FROM issue_activity_cycles WHERE workspace_key=? ORDER BY activity_id,cycle_id"),
				noticeResultRows(t, tx, ws, "SELECT issue_id,user_id,last_at FROM issue_actor_records WHERE workspace_key=? ORDER BY issue_id,user_id")}
			history, err := scopedContentChunked[issueFieldHistory](ctx, tx, ws, issueFieldHistoryKind, ids)
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range ids {
				if h := history[id]; len(h) != 1 || h[0].Version != 3 || h[0].Fields["cycleId"] != 3 {
					t.Fatal("cycle history", id, h)
				}
			}
		}
		if mode == "commit" {
			if _, err := insertDomainEvent(ctx, tx, domainEventRow{ID: "evt_" + ws, WorkspaceKey: ws, WorkspaceID: data.Workspace.ID,
				Type: eventType, AggregateID: "cycles", Payload: []byte("null"), CreatedAt: next.Format(time.RFC3339Nano)}); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if got := head(); got != [2]int64{initial[0] + 1, initial[1] + 1} {
				t.Fatal("rollover heads", initial, got)
			}
		} else {
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			checkReleased()
			if got := head(); got != initial {
				t.Fatal("rollback heads", initial, got)
			}
		}
		return got, peak
	}
	normal := s.MetadataWorkLimitForTesting()
	want, peak := run("single", normal)
	t.Logf("single-write peak=%d record charge=%d", peak, want.charge)
	compare := func(mode string, limit int) {
		t.Helper()
		got, _ := run(mode, limit)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s differs from single writes at %d bytes, charge %d want %d", mode, limit, got.charge, want.charge)
		}
	}
	if index == nil {
		compare("commit", peak)
		return
	}
	if scenario == "single-packet" {
		compare("commit", normal)
		return
	}
	run("rollback", normal)
	if mixed {
		compare("no-page", peak)
	}
	for _, mode := range []string{"single", "refuse", "commit"} {
		compare(mode, peak)
	}
}
